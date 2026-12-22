//go:build !exclude_scheduler_library

/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package was

import (
	"context"
	"errors"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	schedLibSimulator "sigs.k8s.io/scheduler-library/pkg/simulator"
	schedlibstate "sigs.k8s.io/scheduler-library/pkg/state"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
)

var (
	errNodeWithoutName = errors.New("node without name found")
	errPodWithoutName  = errors.New("pod without name found")
	errPodWithoutUID   = errors.New("pod without UID found")
)

var _ simulator.ClusterState = (*clusterStateAdapter)(nil)

// clusterStateAdapter for the scheduler-library ClusterState.
// Manages separate, synchronized instances of ClusterState.
//
// Because the state objects can be accessed only by clusterStateAdapter and under a mutex lock,
// the states should never become out-of-sync with respect to the Nodes and Pods shared between them.
type clusterStateAdapter struct {
	mx sync.Mutex

	deepState    *managedState
	shallowState *managedState
	emptyState   *managedState

	nodes map[string]*corev1.Node
	pods  map[client.ObjectKey]*corev1.Pod
}

type managedState struct {
	*schedlibstate.ClusterState
	simulateEmpty bool
}

// NewWASClusterStateAdapter returns a simulator.ClusterState serving
// as an adapter for scheduler-library's state.ClusterState.
// The adapter holds up to three instances of state.ClusterState:
//   - shallow, approximating the cluster for shallow integration,
//   - deep (created only when SchedulerLibraryDeepIntegration is enabled), approximating the cluster for deep integration, and
//   - empty, simulating the state of the cluster without any Kueue-managed workloads, shared by both integration modes.
//
// Each is used to maintain a reusable snapshot of the state of the cluster,
// synced on demand when NewSimulators is called.
//
// The adapter considers Pods as managed by Kueue only if they hold a non-empty
// reference to their owner Workload via the kueue.WorkloadAnnotation.
func NewWASClusterStateAdapter(
	ctx context.Context,
	restConfig *rest.Config,
) (simulator.ClusterState, error) {
	if adapter, err := newWASClusterStateAdapter(ctx, restConfig); err != nil {
		// Return interface-typed ClusterState to enable nil-safe operations.
		return nil, err
	} else {
		return adapter, nil
	}
}

func newWASClusterStateAdapter(
	ctx context.Context,
	restConfig *rest.Config,
	opts ...schedLibSimulator.SimulatorOption,
) (newAdapter *clusterStateAdapter, err error) {
	var schedSim *schedLibSimulator.SchedulingSimulator
	schedSim, err = newSchedulingSimulator(ctx, restConfig, newWASSchedulerConfig(), opts...)
	if err != nil {
		return
	}
	newAdapter = &clusterStateAdapter{
		nodes: make(map[string]*corev1.Node),
		pods:  make(map[client.ObjectKey]*corev1.Pod),
	}
	if features.Enabled(features.SchedulerLibraryDeepIntegration) {
		if newAdapter.deepState, err = newManagedState(ctx, schedSim); err != nil {
			return
		}
	}
	if newAdapter.shallowState, err = newManagedState(ctx, schedSim); err != nil {
		return
	}
	if newAdapter.emptyState, err = newManagedState(ctx, schedSim); err != nil {
		return
	}
	newAdapter.emptyState.simulateEmpty = true
	return
}

func newManagedState(ctx context.Context, sim *schedLibSimulator.SchedulingSimulator) (*managedState, error) {
	clusterState, err := sim.NewClusterState(withWASLogger(ctx))
	if err != nil {
		return nil, err
	}
	return &managedState{
		ClusterState: clusterState,
	}, nil
}

func (cs *clusterStateAdapter) NewSimulators(ctx context.Context, options ...simulator.Option) (simulator.Simulators, error) {
	// TODO(#20928): implement once the adapter is populated via pkg/cache/scheduler.Cache from
	// the TAS Node (SyncNodes/DeleteNodes) and PodUsage (SyncPods/DeletePods for real Pods)
	// controllers, as well as the Workload and ClusterQueue controllers and Scheduler
	// (SyncPods/DeletePods for virtual Pods).
	return simulator.Simulators{}, errors.ErrUnsupported
}

// SyncNodes adds/updates the state of the Nodes in all cluster state instances.
// Nodes are identified by their Name.
// Callers must pass non-nil Nodes and must not mutate them after syncing.
func (cs *clusterStateAdapter) SyncNodes(ctx context.Context, nodes ...*corev1.Node) error {
	cs.mx.Lock()
	defer cs.mx.Unlock()

	errs := make([]error, 0, len(nodes))
	for _, node := range nodes {
		oldNode := cs.nodes[node.Name]
		if err := cs.syncNodeOnAll(ctx, oldNode, node); err == nil {
			cs.nodes[node.Name] = node
		} else {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// DeleteNodes removes the specified Nodes from all cluster state instances.
func (cs *clusterStateAdapter) DeleteNodes(ctx context.Context, nodes ...string) error {
	cs.mx.Lock()
	defer cs.mx.Unlock()

	errs := make([]error, 0, len(nodes))
	for _, nodeName := range nodes {
		node := cs.nodes[nodeName]
		if err := cs.syncNodeOnAll(ctx, node, nil); err == nil {
			delete(cs.nodes, nodeName)
		} else {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (cs *clusterStateAdapter) syncNodeOnAll(ctx context.Context, oldNode, newNode *corev1.Node) error {
	if newNode != nil && newNode.Name == "" {
		return errNodeWithoutName
	}
	return errors.Join(
		cs.deepState.syncNode(ctx, oldNode, newNode),
		cs.shallowState.syncNode(ctx, oldNode, newNode),
		cs.emptyState.syncNode(ctx, oldNode, newNode),
	)
}

// SyncPods adds/updates the state of the Pods in all cluster state instances.
// The "empty" state only tracks Pods that are not managed by Kueue.
// It remains clean of Kueue-managed Pods.
// Callers must pass non-nil Pods and must not mutate them after syncing.
func (cs *clusterStateAdapter) SyncPods(ctx context.Context, pods ...*corev1.Pod) error {
	cs.mx.Lock()
	defer cs.mx.Unlock()

	errs := make([]error, 0, len(pods))
	for _, pod := range pods {
		podKey := client.ObjectKeyFromObject(pod)
		oldPod := cs.pods[podKey]
		if err := cs.syncPodOnAll(ctx, oldPod, pod); err == nil {
			cs.pods[podKey] = pod
		} else {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// DeletePods deletes the specified Pods from all cluster state instances,
// modifying the "empty" state only for Pods that are not managed by Kueue.
func (cs *clusterStateAdapter) DeletePods(ctx context.Context, pods ...client.ObjectKey) error {
	cs.mx.Lock()
	defer cs.mx.Unlock()

	errs := make([]error, 0, len(pods))
	for _, podKey := range pods {
		pod := cs.pods[podKey]
		if err := cs.syncPodOnAll(ctx, pod, nil); err == nil {
			delete(cs.pods, podKey)
		} else {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (cs *clusterStateAdapter) syncPodOnAll(ctx context.Context, oldPod, newPod *corev1.Pod) error {
	if newPod != nil {
		if err := validatePod(newPod); err != nil {
			return err
		}
	}
	return errors.Join(
		cs.deepState.syncPod(ctx, oldPod, newPod),
		cs.shallowState.syncPod(ctx, oldPod, newPod),
		cs.emptyState.syncPod(ctx, oldPod, newPod),
	)
}

func validatePod(pod *corev1.Pod) error {
	if pod.Name == "" {
		return errPodWithoutName
	}
	if pod.UID == "" {
		return errPodWithoutUID
	}
	return nil
}

func (ms *managedState) syncNode(ctx context.Context, old, new *corev1.Node) (err error) {
	if ms == nil {
		return nil
	}
	log := ctrl.LoggerFrom(ctx)
	switch {
	case old != nil && new != nil:
		ms.ClusterState.Cache.UpdateNode(log, old, new)
	case old == nil && new != nil:
		ms.ClusterState.Cache.AddNode(log, new)
	case old != nil && new == nil:
		err = ms.ClusterState.Cache.RemoveNode(log, old)
	}
	return
}

func (ms *managedState) syncPod(ctx context.Context, old, new *corev1.Pod) error {
	if ms == nil {
		return nil
	}
	log := ctrl.LoggerFrom(ctx)
	// When simulateEmpty, the manager does not track Pods managed by Kueue.
	if ms.simulateEmpty && old != nil && managedByKueue(old) {
		old = nil
	}
	if ms.simulateEmpty && new != nil && managedByKueue(new) {
		new = nil
	}
	if old != nil && new != nil && old.Spec.NodeName == new.Spec.NodeName && old.UID == new.UID {
		return ms.ClusterState.Cache.UpdatePod(log, old, new)
	}

	if old != nil {
		if err := ms.ClusterState.Cache.RemovePod(log, old); err != nil {
			return err
		}
	}
	if new != nil {
		if err := ms.ClusterState.Cache.AddPod(log, new); err != nil {
			if old != nil {
				// Re-adding old should never fail due to
				// - ClusterState access restrictions on clusterStateAdapter,
				// - the fact that at this point the removal of old has succeeded.
				err = errors.Join(err, ms.ClusterState.Cache.AddPod(log, old))
			}
			return err
		}
	}
	return nil
}

func managedByKueue(pod *corev1.Pod) bool {
	wl, hasWl := pod.Annotations[kueue.WorkloadAnnotation]
	return hasWl && wl != ""
}
