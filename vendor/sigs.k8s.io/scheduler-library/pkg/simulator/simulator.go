// Copyright The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package simulator

import (
	"context"
	"fmt"

	"sigs.k8s.io/scheduler-library/pkg/framework"
	"sigs.k8s.io/scheduler-library/pkg/preemption"
	"sigs.k8s.io/scheduler-library/pkg/state"
	"sigs.k8s.io/scheduler-library/pkg/upstreamsync"
	"sigs.k8s.io/scheduler-library/pkg/upstreamsync/snapshot"

	v1 "k8s.io/api/core/v1"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/informers"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/scheduler"
	schedulerapi "k8s.io/kubernetes/pkg/scheduler/apis/config"
	"k8s.io/kubernetes/pkg/scheduler/backend/cache"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
)

// Simulator is the set of "what-if" operations that run against a single in-memory view of the
// cluster. It is implemented by *snapshot.ClusterSnapshot — what SchedulingSimulator.NewClusterSnapshot
// returns and what state.ClusterState.GetAssociatedSnapshot hands out — and exists to make the entry points of a
// simulation visible from this package; consumers are not expected to implement it.
type Simulator interface {
	// MakePlacement turns node names into the *fwk.Placement that the other methods restrict the simulation to.
	MakePlacement(candidateNodeNames []string) (*fwk.Placement, error)

	// CanSchedulePod reports which of the nodes in the placement fit a single pod, leaving the
	// snapshot untouched. The returned snapshot.FeasibilityResult carries those node names, the
	// cycle state of the pod after the filtering phase, and the diagnosis explaining why the
	// remaining nodes were rejected.
	CanSchedulePod(ctx context.Context, pod *v1.Pod, placement *fwk.Placement) (snapshot.FeasibilityResult, error)

	// SchedulePods schedules the given pods one by one onto the placement and, unless opts.DryRun is
	// set, keeps the result in the snapshot. The pods passed in are left untouched; the returned
	// slice holds one result per attempted pod, each carrying a copy of the pod the attempt was made
	// for, with the selected node set when it was scheduled. On a pod that was not scheduled
	// Spec.NodeName is left as it came in, so it is empty unless the caller already set one.
	// It reuses one SchedulingAlgorithm across the batch, so each pod starts scanning from where the
	// previous pod left off and takes the first feasible node found. Score plugins are not used, and
	// PercentageOfNodesToScore only matters when filter extenders are configured.
	SchedulePods(ctx context.Context, pods []*v1.Pod, placement *fwk.Placement, opts snapshot.SchedulePodsOptions) ([]snapshot.SchedulingResult, error)

	// SchedulePodsByTemplate schedules as many pods created from the template as fit, up to maxPods.
	// It stops at the first pod that does not fit, as the next identical one would not fit either;
	// each SchedulingResult carries the generated pod, which is the only way to learn what was
	// scheduled. Like SchedulePods, it reuses one SchedulingAlgorithm across the batch, rotating
	// the starting node so each pod takes the first feasible node found from where the previous pod left off.
	SchedulePodsByTemplate(ctx context.Context, template *v1.PodTemplateSpec, placement *fwk.Placement, maxPods int, opts snapshot.SchedulePodsByTemplateOptions) ([]snapshot.SchedulingResult, error)

	// ScheduleWorkload schedules the given pods belonging to the same hierarchy using the workload-aware scheduling algorithm.
	// If the pods do not belong to the same hierarchy, it returns an error status.
	// The order of WorkloadSchedulingResult.PodResults is not guaranteed to match the order of input pods.
	//
	// Unlike SchedulePods, it scores nodes like kube-scheduler: each pod's search stops once enough
	// feasible nodes are found for the profile's PercentageOfNodesToScore (or else the global one),
	// and the pod goes to the best-scoring of them.
	//
	// See [snapshot.ClusterSnapshot.ScheduleWorkload] for more details.
	ScheduleWorkload(ctx context.Context, pods []*v1.Pod, opts snapshot.ScheduleWorkloadOptions) snapshot.WorkloadSchedulingResult

	// PreemptPods removes the given running pods from the snapshot and returns the handle that puts
	// them back. The handle is single-use and is invalidated by any later permanent mutation of the
	// snapshot. If any pod fails to be preempted, the ones already removed by this call are restored
	// and an error is returned.
	PreemptPods(ctx context.Context, pods []*v1.Pod) (_ *snapshot.Unpreemption, err error)

	// Transaction groups any of the above and commits or reverts them as a whole: the mutations are
	// kept if transactionFn returns snapshot.Commit, and undone if it returns snapshot.Revert or an
	// error. Transactions cannot be nested.
	Transaction(ctx context.Context, transactionFn func() (snapshot.TransactionResult, error)) error

	// Unpreempt undoes the preemption the handle was returned for and reports the pods that were put
	// back. It fails if the handle has already been used, or if the snapshot has moved on since the
	// preemption.
	Unpreempt(u *snapshot.Unpreemption) ([]*v1.Pod, error)

	// AddPodGroup adds a pod group to the snapshot.
	AddPodGroup(ctx context.Context, pg *schedulingv1beta1.PodGroup) error

	// RemovePodGroup removes a pod group from the snapshot.
	RemovePodGroup(ctx context.Context, pg *schedulingv1beta1.PodGroup) error

	// AddCompositePodGroup adds a composite pod group to the snapshot.
	AddCompositePodGroup(ctx context.Context, cpg *schedulingv1beta1.CompositePodGroup) error

	// RemoveCompositePodGroup removes a composite pod group from the snapshot.
	RemoveCompositePodGroup(ctx context.Context, cpg *schedulingv1beta1.CompositePodGroup) error
}

type simulatorOptions struct {
	outOfTreeRegistry frameworkruntime.Registry
}

// SimulatorOption configures a SchedulingSimulator.
type SimulatorOption func(*simulatorOptions)

// WithOutOfTreeRegistry configures the simulator to use the provided out-of-tree plugin registry.
func WithOutOfTreeRegistry(registry frameworkruntime.Registry) SimulatorOption {
	return func(o *simulatorOptions) {
		o.outOfTreeRegistry = registry
	}
}

// SchedulingSimulator is the entry point of the library: it owns the scheduler configuration and
// the informers, and creates the objects the simulation is run against (see NewClusterState and
// NewClusterSnapshot). It is meant to be created once and reused; every state and snapshot it
// creates gets its own scheduling profiles built from the same configuration.
// Note that initializing states and snapshots (NewClusterState and NewClusterSnapshot) is not
// safe for concurrent use on the same SchedulingSimulator instance.
type SchedulingSimulator struct {
	comps                    *upstreamsync.FrameworkComponents
	informerFactory          informers.SharedInformerFactory
	percentageOfNodesToScore int32

	// informerCtx is what the informers run under. The factory is shared by every state and
	// snapshot the simulator creates, so their lifetime is the simulator's, not any one call's.
	informerCtx context.Context
}

// NewSchedulingSimulator creates a new SchedulingSimulator.
// The cfg may be nil, in which case the default kube-scheduler profile is used, and so may the
// informerFactory, in which case one is created from the client. The informers are started and
// synced before returning, so the call blocks until the cluster state has been read.
// The ctx bounds their lifetime, including the informers that NewClusterState and
// NewClusterSnapshot later register on the same factory.
//
// Out-of-tree plugins can be registered by passing WithOutOfTreeRegistry in opts. The read-only
// rest config from client is automatically exposed to plugins via fwk.Handle.KubeConfig().
func NewSchedulingSimulator(
	ctx context.Context,
	cfg *schedulerapi.KubeSchedulerConfiguration,
	client ReadonlyClient,
	informerFactory informers.SharedInformerFactory,
	opts ...SimulatorOption,
) (*SchedulingSimulator, error) {
	if client.client == nil {
		return nil, fmt.Errorf("client needs to be provided, got nil")
	}

	framework.InitMetricsOnce()

	if informerFactory == nil {
		informerFactory = scheduler.NewInformerFactory(client.client, 0, nil)
	}
	_ = informerFactory.Core().V1().Nodes().Informer()
	_ = informerFactory.Core().V1().Pods().Informer()

	var simOpts simulatorOptions
	for _, opt := range opts {
		opt(&simOpts)
	}

	if cfg != nil {
		if err := ValidateKubeSchedulerConfiguration(cfg); err != nil {
			return nil, fmt.Errorf("schedlib: %w", err)
		}
	}

	cfg, err := framework.UpdateSimulatorConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("schedlib: updating simulator config: %w", err)
	}

	var frameworkOpts []upstreamsync.Option
	frameworkOpts = append(frameworkOpts, upstreamsync.WithProfiles(cfg.Profiles...))
	if cfg.Parallelism > 0 {
		frameworkOpts = append(frameworkOpts, upstreamsync.WithParallelism(cfg.Parallelism))
	}
	percentageOfNodesToScore := int32(0)
	if cfg.PercentageOfNodesToScore != nil {
		percentageOfNodesToScore = *cfg.PercentageOfNodesToScore
	}

	r, err := framework.SimulatorRegistry()
	if err != nil {
		return nil, fmt.Errorf("schedlib: building simulator registry: %w", err)
	}
	if len(simOpts.outOfTreeRegistry) > 0 {
		if err := r.Merge(simOpts.outOfTreeRegistry); err != nil {
			return nil, fmt.Errorf("schedlib: merging out-of-tree plugin registry: %w", err)
		}
	}
	frameworkOpts = append(frameworkOpts, upstreamsync.WithFrameworkOutOfTreeRegistry(r))
	if client.config != nil {
		frameworkOpts = append(frameworkOpts, upstreamsync.WithKubeConfig(client.config))
	}

	comps, err := upstreamsync.NewFrameworkComponents(ctx, client.client, informerFactory, frameworkOpts...)
	if err != nil {
		return nil, fmt.Errorf("schedlib: initializing framework components: %w", err)
	}

	informerFactory.StartWithContext(ctx)
	res := informerFactory.WaitForCacheSyncWithContext(ctx)
	if res.Err != nil {
		return nil, res.Err
	}
	if err := comps.WaitForHandlersSync(ctx); err != nil {
		return nil, fmt.Errorf("schedlib: waiting for framework component handlers to sync: %w", err)
	}

	return &SchedulingSimulator{
		comps:                    comps,
		informerFactory:          informerFactory,
		percentageOfNodesToScore: percentageOfNodesToScore,
		informerCtx:              ctx,
	}, nil
}

// Option configures the scheduling profiles a ClusterState or ClusterSnapshot is built with.
type Option = upstreamsync.FrameworkMapOption

// WithSharedDRAManager makes the plugins read DRA objects through the given manager. A nil
// manager keeps the informer-backed one.
func WithSharedDRAManager(m fwk.SharedDRAManager) Option {
	return upstreamsync.WithSharedDRAManager(m)
}

// NewClusterState initializes a new runtime cluster state.
// Objects of the ClusterSnapshot associated with a ClusterState will be in insertion order.
// The opts are applied when its scheduling profiles are built; see WithSharedDRAManager.
// It is not safe to call concurrently with other NewClusterState or NewClusterSnapshot calls.
func (s *SchedulingSimulator) NewClusterState(ctx context.Context, opts ...Option) (*state.ClusterState, error) {
	snap := cache.NewEmptySnapshot()
	internalCache := cache.New(ctx, nil, utilfeature.DefaultFeatureGate.Enabled(features.GenericWorkload), utilfeature.DefaultFeatureGate.Enabled(features.CompositePodGroup))
	profiles, err := s.buildProfileMap(ctx, snap, opts...)
	if err != nil {
		return nil, err
	}

	return state.New(internalCache, profiles, snap, s.percentageOfNodesToScore), nil
}

// NewClusterSnapshot initializes a new snapshot with the provided pods, nodes, pod groups, and composite pod groups.
// Nodes are initially listed in the order of the nodes slice.
// The opts are applied when its scheduling profiles are built; see WithSharedDRAManager.
// It is not safe to call concurrently with other NewClusterState or NewClusterSnapshot calls.
func (s *SchedulingSimulator) NewClusterSnapshot(
	ctx context.Context,
	pods []*v1.Pod,
	nodes []*v1.Node,
	podGroups []*schedulingv1beta1.PodGroup,
	compositePodGroups []*schedulingv1beta1.CompositePodGroup,
	opts ...Option,
) (Simulator, error) {
	if len(podGroups) > 0 && !utilfeature.DefaultFeatureGate.Enabled(features.GenericWorkload) {
		return nil, fmt.Errorf("schedlib: generic workload feature gate is disabled")
	}
	if len(compositePodGroups) > 0 && !utilfeature.DefaultFeatureGate.Enabled(features.CompositePodGroup) {
		return nil, fmt.Errorf("schedlib: composite pod group feature gate is disabled")
	}
	snap := cache.NewSnapshot(pods, nodes)
	for _, cpg := range compositePodGroups {
		if cpg == nil {
			return nil, fmt.Errorf("schedlib: composite pod group is nil")
		}
		if err := snap.AddGenericPodGroup(fwk.NewGenericCompositePodGroup(cpg)); err != nil {
			return nil, fmt.Errorf("schedlib: adding composite pod group: %w", err)
		}
	}
	for _, pg := range podGroups {
		if pg == nil {
			return nil, fmt.Errorf("schedlib: pod group is nil")
		}
		if err := snap.AddGenericPodGroup(fwk.NewGenericPodGroup(pg)); err != nil {
			return nil, fmt.Errorf("schedlib: adding pod group: %w", err)
		}
	}
	profiles, err := s.buildProfileMap(ctx, snap, opts...)
	if err != nil {
		return nil, err
	}

	return snapshot.New(snap, profiles, s.percentageOfNodesToScore), nil
}

func (s *SchedulingSimulator) buildProfileMap(ctx context.Context, snap *cache.Snapshot, opts ...Option) (*upstreamsync.ProfileMap, error) {
	// The profiles need the PreemptionManager that preemption.EvaluateWorkloadPreemption drives.
	opts = append([]Option{upstreamsync.WithPreemptionManager(preemption.NewPrefixPreemptionManager)}, opts...)
	profiles, err := upstreamsync.NewFrameworkMap(ctx, s.comps, framework.DiscardRecorderFactory, snap, opts...)
	if err != nil {
		return nil, fmt.Errorf("schedlib: building scheduler: %w", err)
	}
	framework.ApplySimulationNeutralizers(profiles)

	// The informers the profiles registered belong to the simulator: a shared informer is started
	// once, and keeps the context of that first start for as long as it runs.
	s.informerFactory.StartWithContext(s.informerCtx)

	// Waiting for them is this call's business, but a shutting-down simulator leaves them unable
	// to sync, so the wait watches both contexts rather than only the caller's.
	waitCtx, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	stopWaitingOnShutdown := context.AfterFunc(s.informerCtx, stopWaiting)
	defer stopWaitingOnShutdown()

	if res := s.informerFactory.WaitForCacheSyncWithContext(waitCtx); res.Err != nil {
		if simErr := s.informerCtx.Err(); simErr != nil {
			return nil, fmt.Errorf("schedlib: the simulator's context is done: %w", simErr)
		}
		return nil, fmt.Errorf("schedlib: %w", res.AsError())
	}
	return profiles, nil
}
