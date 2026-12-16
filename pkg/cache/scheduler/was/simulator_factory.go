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
	"cmp"
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	schedulerconfig "k8s.io/kubernetes/pkg/scheduler/apis/config"
	"k8s.io/kubernetes/pkg/scheduler/apis/config/scheme"
	"k8s.io/kubernetes/pkg/scheduler/apis/config/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	schedLibSimulator "sigs.k8s.io/scheduler-library/pkg/simulator"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/workload"
)

var _ simulator.Factory = (*wasSimulatorFactory)(nil)

// offlineHost is the API server address used when no rest config is given, e.g. in
// unit tests. Nothing is expected to contact it: the informers are backed by a fake
// clientset (see newWASSimulatorFactory), and the simulation does not otherwise read
// through the client. As safety nets, the ".invalid" TLD never resolves, and the
// read-only client rejects mutating requests before they leave the process.
const offlineHost = "https://no-apiserver.invalid"

type wasSimulatorFactory struct {
	schedSim       *schedLibSimulator.SchedulingSimulator
	virtualPods    *virtualPodsPerWorkload
	customProfiles []string
}

const (
	feasibilityProfileScheduler = "feasibilityProfileScheduler"
	placementProfileScheduler   = "placementProfileScheduler"
)

// newWASSimulatorFactory builds the factory for the given scheduler configuration.
// A nil restConfig means there is no API server to talk to, e.g. in unit tests.
func newWASSimulatorFactory(
	ctx context.Context,
	restConfig *rest.Config,
	cfg *schedulerconfig.KubeSchedulerConfiguration,
	opts ...schedLibSimulator.SimulatorOption,
) (*wasSimulatorFactory, error) {
	if restConfig == nil {
		restConfig = &rest.Config{Host: offlineHost}
	}
	roClient, err := schedLibSimulator.NewReadonlyClient(restConfig)
	if err != nil {
		return nil, err
	}
	// The enabled plugins read the cluster from the snapshot rather than from the
	// informers, so back the factory with a fake client to keep the scheduler-library
	// from watching the cluster on its own.
	// TODO(#13534): when DRA plugins are enabled, give them the real cluster state,
	// e.g. through a real-client informer factory or schedLibSimulator.WithSharedDRAManager.
	informerFactory := informers.NewSharedInformerFactory(fake.NewClientset(), 0)
	schedSim, err := schedLibSimulator.NewSchedulingSimulator(withWASLogger(ctx), cfg, roClient, informerFactory, opts...)
	if err != nil {
		return nil, err
	}
	return &wasSimulatorFactory{
		schedSim:    schedSim,
		virtualPods: newVirtualPodsPerWorkload(),
	}, nil
}

func (s *wasSimulatorFactory) newSnapshot(
	ctx context.Context,
	pods []*corev1.Pod,
	nodes []*corev1.Node,
	podGroups []*schedulingv1beta1.PodGroup,
) (schedLibSimulator.Simulator, error) {
	return s.schedSim.NewClusterSnapshot(withWASLogger(ctx), pods, nodes, podGroups, nil)
}

func newWASSchedulerConfig() *schedulerconfig.KubeSchedulerConfiguration {
	feasibilityProfile := newProfileBuilder(feasibilityProfileScheduler).
		withQueueSort().
		withDefaultBinder().
		withNodeUnschedulable().
		withTaintToleration().
		withNodeAffinity().
		withNodePorts().
		withGangScheduling().
		build()

	placementProfile := newProfileBuilder(placementProfileScheduler).
		withQueueSort().
		withDefaultBinder().
		withNodeUnschedulable().
		withTaintToleration().
		withNodeAffinity().
		withNodePorts().
		withGangScheduling().
		withNodeResourcesFit(schedulerconfig.LeastAllocated).
		withTopologyAware().
		withDefaultPreemption(10, 100).
		build()

	return &schedulerconfig.KubeSchedulerConfiguration{
		Profiles: []schedulerconfig.KubeSchedulerProfile{
			feasibilityProfile,
			placementProfile,
		},
	}
}

type factoryOptions struct {
	schedulerConfigMap *configapi.ConfigMapReference
	kubeClient         kubernetes.Interface
}

// Option configures NewWASSimulatorFactory.
type Option func(*factoryOptions)

// WithSchedulerConfigMap configures the factory to load KubeSchedulerConfiguration
// from the referenced ConfigMap. When ref is nil, the default simulator configuration is used.
func WithSchedulerConfigMap(ref *configapi.ConfigMapReference) Option {
	return func(o *factoryOptions) {
		o.schedulerConfigMap = ref
	}
}

func withKubeClient(c kubernetes.Interface) Option {
	return func(o *factoryOptions) {
		o.kubeClient = c
	}
}

func decodeSchedulerConfig(data []byte) (*schedulerconfig.KubeSchedulerConfiguration, error) {
	obj, gvk, err := scheme.Codecs.UniversalDecoder().Decode(data, nil, nil)
	if err != nil {
		return nil, err
	}
	cfg, ok := obj.(*schedulerconfig.KubeSchedulerConfiguration)
	if !ok {
		return nil, fmt.Errorf("expected KubeSchedulerConfiguration, got %s", gvk)
	}
	cfg.APIVersion = gvk.GroupVersion().String()
	if err := validation.ValidateKubeSchedulerConfiguration(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func loadSchedulerConfigFromConfigMap(ctx context.Context, kubeClient kubernetes.Interface, ref *configapi.ConfigMapReference) (*schedulerconfig.KubeSchedulerConfiguration, error) {
	ns := cmp.Or(ref.Namespace, configapi.DefaultNamespace)
	key := cmp.Or(ref.Key, configapi.DefaultKubeSchedulerConfigMapKey)
	cm, err := kubeClient.CoreV1().ConfigMaps(ns).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting scheduler ConfigMap %s/%s: %w", ns, ref.Name, err)
	}
	raw, ok := cm.Data[key]
	if !ok {
		return nil, fmt.Errorf("key %q not found in scheduler ConfigMap %s/%s", key, ns, ref.Name)
	}
	cfg, err := decodeSchedulerConfig([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("decoding scheduler ConfigMap %s/%s[%s]: %w", ns, ref.Name, key, err)
	}
	return cfg, nil
}

// NewWASSimulatorFactory creates the scheduler-library backed simulator factory.
// A nil restConfig means there is no API server to talk to, e.g. in unit tests.
func NewWASSimulatorFactory(ctx context.Context, restConfig *rest.Config, opts ...Option) (*wasSimulatorFactory, error) {
	var o factoryOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	cfg := newWASSchedulerConfig()
	var customProfiles []string
	if o.schedulerConfigMap != nil {
		kubeClient := o.kubeClient
		if kubeClient == nil {
			if restConfig == nil {
				return nil, errors.New("restConfig is required when kubeScheduler.configMap is set")
			}
			var err error
			kubeClient, err = kubernetes.NewForConfig(restConfig)
			if err != nil {
				return nil, err
			}
		}
		var err error
		cfg, err = loadSchedulerConfigFromConfigMap(ctx, kubeClient, o.schedulerConfigMap)
		if err != nil {
			return nil, err
		}
		customProfiles = make([]string, len(cfg.Profiles))
		for i, p := range cfg.Profiles {
			customProfiles[i] = p.SchedulerName
		}
	}
	factory, err := newWASSimulatorFactory(ctx, restConfig, cfg)
	if err != nil {
		return nil, err
	}
	factory.customProfiles = customProfiles
	return factory, nil
}

func (s *wasSimulatorFactory) NewSimulator(ctx context.Context, nodes []*corev1.Node, pods *podtracker.Tracker, options ...simulator.Option) (simulator.SchedulerSimulator, error) {
	tracker := pods.Clone()

	assumedWls := simulator.AssumedWorkloads(options...)
	activeUIDs := sets.New[types.UID]()

	for _, wl := range assumedWls {
		activeUIDs.Insert(wl.UID)

		vPods := s.getVirtualPods(wl)
		if len(vPods) == 0 {
			continue
		}

		wlKey := workload.Key(wl)
		tracker.RemoveWorkload(wlKey)

		for _, vPod := range vPods {
			tracker.Track(vPod)
		}
	}

	// Prune workloads that are no longer assumed active
	s.virtualPods.prune(activeUIDs)

	allPods := tracker.Pods()
	clusterSnap, err := s.newSnapshot(ctx, allPods, nodes, nil)
	if err != nil {
		return nil, err
	}
	snapshot := &wasSimulator{
		wasSnapshot:        clusterSnap,
		pods:               tracker,
		customProfiles:     s.customProfiles,
		podGroups:          make(map[client.ObjectKey]*schedulingv1beta1.PodGroup),
		compositePodGroups: make(map[client.ObjectKey]*schedulingv1alpha3.CompositePodGroup),
	}
	snapshot.emptyCluster.build = func(ctx context.Context) (schedLibSimulator.Simulator, error) {
		return s.newSnapshot(ctx, podsNotManagedByKueue(allPods), nodes, nil)
	}

	return snapshot, nil
}

// podsNotManagedByKueue returns the Pods that belong to no Workload. Preemption
// cannot remove them, so they keep occupying their node even when the caller assumes
// every Workload is gone.
func podsNotManagedByKueue(allPods []*corev1.Pod) []*corev1.Pod {
	var kept []*corev1.Pod
	for _, pod := range allPods {
		if pod.Annotations[kueue.WorkloadAnnotation] == "" {
			kept = append(kept, pod)
		}
	}
	return kept
}

func (s *wasSimulatorFactory) getVirtualPods(wl *kueue.Workload) []*corev1.Pod {
	if cached, ok := s.virtualPods.get(wl.UID); ok && cached.workloadResourceVersion == wl.ResourceVersion {
		return cached.pods
	}

	vPods := VirtualPodsForWorkload(wl)

	// TODO: Explicit invalidation will be needed for node hotswap (UpdateWorkloadIfUnchanged)
	if vPods.Pods() == nil {
		s.virtualPods.delete(wl.UID)
	} else {
		s.virtualPods.set(wl.UID, vPods)
	}

	return vPods.Pods()
}

func withWASLogger(ctx context.Context) context.Context {
	return ctrl.LoggerInto(ctx, ctrl.LoggerFrom(ctx).WithName("was"))
}
