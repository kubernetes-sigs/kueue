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
	"fmt"
	"slices"
	"sync"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	schedlibsim "sigs.k8s.io/scheduler-library/pkg/simulator"
	"sigs.k8s.io/scheduler-library/pkg/state"

	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
)

var (
	errNodeWithoutName = errors.New("expected all nodes to have name")
	errPodWithoutName  = errors.New("pod without name found")
	errPodWithoutUID   = errors.New("pod without UID found")
)

var _ simulator.ClusterState = (*clusterStateAdapter)(nil)

// clusterStateAdapter adapts scheduler-library's state.ClusterState by managing
// separate, synchronized instances under a mutex lock.
type clusterStateAdapter struct {
	mu sync.Mutex

	deepState    *managedState
	shallowState *managedState
	emptyState   *managedState

	nodes map[string]*corev1.Node
	pods  map[client.ObjectKey]*corev1.Pod
}

type managedState struct {
	*state.ClusterState
	simulateEmpty bool
}

// NewWASClusterStateAdapter returns a simulator.ClusterState serving
// as an adapter for scheduler-library's state.ClusterState.
// A nil restConfig means there is no API server to talk to, e.g. in unit tests.
//
// The adapter holds up to three instances of state.ClusterState:
//   - shallow, approximating the cluster for shallow integration,
//   - deep (created only when SchedulerLibraryDeepIntegration is enabled), approximating the cluster for deep integration, and
//   - empty, simulating the state of the cluster without any Kueue-managed Workloads, shared by both integration modes.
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
	adapter, err := newWASClusterStateAdapter(ctx, restConfig)
	if err != nil {
		// Avoid returning a typed-nil *clusterStateAdapter in the interface.
		return nil, err
	}
	return adapter, nil
}

func newWASClusterStateAdapter(
	ctx context.Context,
	restConfig *rest.Config,
	opts ...schedlibsim.SimulatorOption,
) (newAdapter *clusterStateAdapter, err error) {
	var schedSim *schedlibsim.SchedulingSimulator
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

func newManagedState(ctx context.Context, sim *schedlibsim.SchedulingSimulator) (*managedState, error) {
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

func (cs *clusterStateAdapter) SyncNodes(ctx context.Context, nodes ...*corev1.Node) error {
	validNodes, verifyErr := verifyNodes(nodes)
	if len(validNodes) == 0 {
		return verifyErr
	}

	log := wasLogger(ctx)
	cs.mu.Lock()
	defer cs.mu.Unlock()

	var errs []error
	if verifyErr != nil {
		errs = append(errs, verifyErr)
	}
	for _, node := range validNodes {
		oldNode := cs.nodes[node.Name]
		if err := cs.syncNodeOnAll(log, oldNode, node); err != nil {
			errs = append(errs, fmt.Errorf("node %q: %w", node.Name, err))
			continue
		}
		cs.nodes[node.Name] = node
	}
	return errors.Join(errs...)
}

func (cs *clusterStateAdapter) DeleteNodes(ctx context.Context, nodeNames ...string) error {
	if len(nodeNames) == 0 {
		return nil
	}

	log := wasLogger(ctx)
	cs.mu.Lock()
	defer cs.mu.Unlock()

	var errs []error
	for _, nodeName := range nodeNames {
		node := cs.nodes[nodeName]
		if err := cs.syncNodeOnAll(log, node, nil); err != nil {
			errs = append(errs, fmt.Errorf("node %q: %w", nodeName, err))
			continue
		}
		delete(cs.nodes, nodeName)
	}
	return errors.Join(errs...)
}

func (cs *clusterStateAdapter) SyncPods(ctx context.Context, pods ...*corev1.Pod) error {
	validPods, errs := verifyPods(pods)
	supportedPods, filteredPods := filterPods(validPods, isUnboundPod, utilpod.IsTerminated)
	log := wasLogger(ctx)
	if len(filteredPods) > 0 && log.V(5).Enabled() {
		log.V(5).Info("Filtered out unsupported pods from ClusterState",
			"pods", klog.KObjSlice(filteredPods),
		)
	}
	if len(supportedPods) == 0 {
		return errors.Join(errs...)
	}

	cs.mu.Lock()
	defer cs.mu.Unlock()

	for _, pod := range supportedPods {
		podKey := client.ObjectKeyFromObject(pod)
		oldPod := cs.pods[podKey]
		if err := cs.syncPodOnAll(log, oldPod, pod); err != nil {
			errs = append(errs, fmt.Errorf("pod %s: %w", podKey, err))
			continue
		}
		cs.pods[podKey] = pod
	}
	return errors.Join(errs...)
}

func (cs *clusterStateAdapter) DeletePods(ctx context.Context, podKeys ...client.ObjectKey) error {
	if len(podKeys) == 0 {
		return nil
	}

	log := wasLogger(ctx)
	cs.mu.Lock()
	defer cs.mu.Unlock()

	var errs []error
	for _, podKey := range podKeys {
		pod := cs.pods[podKey]
		if err := cs.syncPodOnAll(log, pod, nil); err != nil {
			errs = append(errs, fmt.Errorf("pod %s: %w", podKey, err))
			continue
		}
		delete(cs.pods, podKey)
	}
	return errors.Join(errs...)
}

// verifyNodes validates all input Nodes, returning the valid subset and an error if any are unnamed.
func verifyNodes(nodes []*corev1.Node) (valid []*corev1.Node, err error) {
	invalidCount := 0
	for _, node := range nodes {
		if node.Name == "" {
			invalidCount++
			continue
		}
		valid = append(valid, node)
	}
	if invalidCount > 0 {
		err = fmt.Errorf("%w, found %d unnamed nodes", errNodeWithoutName, invalidCount)
	}
	return
}

// verifyPods validates all input Pods, returning the valid subset and any validation errors.
func verifyPods(pods []*corev1.Pod) (valid []*corev1.Pod, errs []error) {
	for _, pod := range pods {
		if err := verifyPod(pod); err != nil {
			errs = append(errs, err)
			continue
		}
		valid = append(valid, pod)
	}
	return valid, errs
}

func verifyPod(pod *corev1.Pod) error {
	if pod.Name == "" {
		return errPodWithoutName
	}
	if pod.UID == "" {
		return fmt.Errorf("pod %s: %w", klog.KObj(pod), errPodWithoutUID)
	}
	return nil
}

// filterPods partitions pods into those matching none of the filters and those excluded by any filter.
func filterPods(pods []*corev1.Pod, filters ...func(*corev1.Pod) bool) (supported, filtered []*corev1.Pod) {
	for _, pod := range pods {
		if slices.ContainsFunc(filters, func(f func(*corev1.Pod) bool) bool { return f(pod) }) {
			filtered = append(filtered, pod)
			continue
		}
		supported = append(supported, pod)
	}
	return supported, filtered
}

func isUnboundPod(pod *corev1.Pod) bool {
	return pod.Spec.NodeName == ""
}

func (cs *clusterStateAdapter) syncNodeOnAll(log logr.Logger, oldNode, newNode *corev1.Node) error {
	return errors.Join(
		wrapStateErr("deepState", cs.deepState.syncNode(log, oldNode, newNode)),
		wrapStateErr("shallowState", cs.shallowState.syncNode(log, oldNode, newNode)),
		wrapStateErr("emptyState", cs.emptyState.syncNode(log, oldNode, newNode)),
	)
}

func (cs *clusterStateAdapter) syncPodOnAll(log logr.Logger, oldPod, newPod *corev1.Pod) error {
	return errors.Join(
		wrapStateErr("deepState", cs.deepState.syncPod(log, oldPod, newPod)),
		wrapStateErr("shallowState", cs.shallowState.syncPod(log, oldPod, newPod)),
		wrapStateErr("emptyState", cs.emptyState.syncPod(log, oldPod, newPod)),
	)
}

func wrapStateErr(stateName string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", stateName, err)
}

func (ms *managedState) syncNode(log logr.Logger, oldNode, newNode *corev1.Node) error {
	if ms == nil {
		return nil
	}
	switch {
	case oldNode != nil && newNode != nil:
		ms.Cache.UpdateNode(log, oldNode, newNode)
	case oldNode == nil && newNode != nil:
		ms.Cache.AddNode(log, newNode)
	case oldNode != nil && newNode == nil:
		return ms.Cache.RemoveNode(log, oldNode)
	}
	return nil
}

func (ms *managedState) syncPod(log logr.Logger, oldPod, newPod *corev1.Pod) error {
	if ms == nil {
		return nil
	}
	// When simulateEmpty is set, ignore Kueue-managed Pods.
	if ms.simulateEmpty && oldPod != nil && isManagedByKueue(oldPod) {
		oldPod = nil
	}
	if ms.simulateEmpty && newPod != nil && isManagedByKueue(newPod) {
		newPod = nil
	}
	if oldPod != nil && newPod != nil && oldPod.Spec.NodeName == newPod.Spec.NodeName && oldPod.UID == newPod.UID {
		return ms.Cache.UpdatePod(log, oldPod, newPod)
	}

	if oldPod != nil {
		if err := ms.Cache.RemovePod(log, oldPod); err != nil {
			return err
		}
	}
	if newPod != nil {
		return ms.Cache.AddPod(log, newPod)
	}
	return nil
}
