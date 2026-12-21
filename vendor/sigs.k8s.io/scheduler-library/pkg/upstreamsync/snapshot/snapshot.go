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

package snapshot

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"

	v1 "k8s.io/api/core/v1"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/types"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/klog/v2"

	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/scheduler"
	"k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"sigs.k8s.io/scheduler-library/pkg/preemption"
	"sigs.k8s.io/scheduler-library/pkg/upstreamsync"
)

// unimplementedCache satisfies cache.Cache for SchedulingAlgorithm instances that only
// operate on the in-memory snapshot and never touch the scheduler cache.
// scheduler.NewSchedulingAlgorithm requires a non-nil cache.Cache argument; any method
// call on this type panics because the embedded interface is nil.
type unimplementedCache struct {
	cache.Cache
}

// ClusterSnapshot wraps a scheduler snapshot and its associated frameworks.
// The ClusterSnapshot of a ClusterState (state.ClusterState.GetAssociatedSnapshot) shares its
// underlying cache.Snapshot with that ClusterState. ClusterState.SyncSnapshot updates that shared
// snapshot in-place and reverts the mutations made through the ClusterSnapshot since the previous
// sync.
// A ClusterSnapshot is not safe for concurrent use.
type ClusterSnapshot struct {
	// profiles holds the scheduling framework per scheduler name. All of them share
	// schedulerSnapshot as their SnapshotSharedLister, so the plugins always see the mutations
	// performed here.
	profiles *upstreamsync.ProfileMap
	// schedulerSnapshot is the upstream snapshot holding the actual node and pod data.
	schedulerSnapshot *cache.Snapshot
	// percentageOfNodesToScore is the global KubeSchedulerConfiguration.PercentageOfNodesToScore
	// used when scheduling; per-profile values override it. SchedulePods and SchedulePodsByTemplate
	// use first-fit scheduling, so it only affects them when filter extenders are configured.
	percentageOfNodesToScore int32
	// undoLog records how to undo every mutation applied to schedulerSnapshot, so that a dry run
	// or a reverted transaction can restore the state it started from.
	undoLog undoLog
	// transactionInProgress guards against nested transactions and tells the mutating methods to
	// leave the undo log alone, as the enclosing transaction owns it.
	transactionInProgress bool
	// stateVersionForPreemption is bumped whenever a mutation makes the outstanding Unpreemption
	// handles unusable, i.e. whenever the state they would be restoring into is no longer the one
	// they were taken from. Unpreempt compares it with the value recorded in the handle.
	stateVersionForPreemption uint64
}

// undoLog is a stack of the operations reverting the mutations applied to the snapshot, most
// recent last. Every mutation pushes its revert function, and rolling back means popping and
// running them until the recorded state version is reached again.
type undoLog struct {
	// undoOperations are the revert functions, in the order their mutations were applied.
	undoOperations []func()
	// stateVersion is incremented by every registered operation and decremented by every undone
	// one. A caller records it before mutating and passes it to restoreState afterwards to undo
	// exactly its own mutations.
	stateVersion uint64
}

// registerOperation pushes the revert function of a mutation that has just been applied.
// A nil undoOperation is ignored, so that callers can pass the result of an operation that
// did not change anything.
func (ul *undoLog) registerOperation(undoOperation func()) {
	if undoOperation != nil {
		ul.undoOperations = append(ul.undoOperations, undoOperation)
		ul.stateVersion++
	}
}

// restoreState undoes the operations registered after the given state version was observed,
// in the reverse order of their registration.
func (ul *undoLog) restoreState(stateVersion uint64) {
	for ul.stateVersion != stateVersion {
		ul.undo()
	}
}

// undo pops the most recently registered operation and runs it.
func (ul *undoLog) undo() {
	last := len(ul.undoOperations) - 1
	undoOp := ul.undoOperations[last]
	ul.undoOperations[last] = nil
	ul.undoOperations = ul.undoOperations[:last]
	undoOp()
	ul.stateVersion--
}

// New creates a new ClusterSnapshot stub wrapping the provided scheduler snapshot and frameworks.
// percentageOfNodesToScore is the global percentage of nodes to score, in [0, 100]; 0 selects the
// adaptive policy.
//
// Consumers should obtain a ClusterSnapshot from simulator.SchedulingSimulator instead, either via
// NewClusterSnapshot or via NewClusterState followed by state.ClusterState.GetAssociatedSnapshot: those build
// the full plugin chain out of the KubeSchedulerConfiguration and initialize the scheduler metrics,
// which this constructor expects to have been done already.
func New(s *cache.Snapshot, profiles *upstreamsync.ProfileMap, percentageOfNodesToScore int32) *ClusterSnapshot {
	return &ClusterSnapshot{
		profiles:                 profiles,
		schedulerSnapshot:        s,
		percentageOfNodesToScore: percentageOfNodesToScore,
	}
}

// ResetMutations restores the snapshot to its state prior to any mutations,
// executing all accumulated undo operations in reverse order.
func (s *ClusterSnapshot) ResetMutations() error {
	if s.transactionInProgress {
		return fmt.Errorf("transaction is in progress, cannot reset mutations")
	}
	if s.undoLog.stateVersion > 0 {
		s.undoLog.restoreState(0)
		s.stateVersionForPreemption++
	}
	return nil
}

// Transaction executes the provided function within a transaction.
// It rolls back operations if the function returns Revert or an error.
// Only a single active transaction is supported at any given time;
// attempting to start a nested transaction will return an error.
// Committed operations or operations made outside of transaction scope
// can only be reverted by [ClusterSnapshot.ResetMutations].
func (s *ClusterSnapshot) Transaction(ctx context.Context, transactionFn func() (TransactionResult, error)) error {
	if s.transactionInProgress {
		return fmt.Errorf("a transaction is already in progress")
	}

	s.transactionInProgress = true
	defer func() { s.transactionInProgress = false }()

	initialStateVersion := s.undoLog.stateVersion
	initialStateVersionForPreemption := s.stateVersionForPreemption
	s.stateVersionForPreemption++

	result, err := transactionFn()

	if err != nil || result == Revert {
		s.undoLog.restoreState(initialStateVersion)
		s.stateVersionForPreemption = initialStateVersionForPreemption
	} else {
		// invalidate preemptions done within the transaction
		s.stateVersionForPreemption++
	}

	if err != nil {
		return fmt.Errorf("transaction failed: %w", err)
	}
	return nil
}

// CanSchedulePod checks feasibility of a single pod on the specified nodes by running
// PreFilter and Filter plugins, leaving the snapshot untouched. See FeasibilityResult for
// what it reports; its CycleState is what state.ClusterState.AssumeAndReserve needs to reserve
// one of the feasible nodes.
func (s *ClusterSnapshot) CanSchedulePod(ctx context.Context, pod *v1.Pod, placement *fwk.Placement) (FeasibilityResult, error) {
	if placement == nil || len(placement.Nodes) == 0 {
		return FeasibilityResult{}, nil
	}
	schedFramework, err := s.profiles.FrameworkForPod(pod)
	if err != nil {
		return FeasibilityResult{}, fmt.Errorf("failed to get framework: %w", err)
	}
	state := framework.NewCycleState()
	podInfo, err := framework.NewPodInfo(pod)
	if err != nil {
		return FeasibilityResult{}, fmt.Errorf("failed to create pod info: %w", err)
	}
	alg, err := scheduler.NewSchedulingAlgorithm(s.schedulerSnapshot, unimplementedCache{})
	if err != nil {
		return FeasibilityResult{}, fmt.Errorf("failed to create scheduling algorithm: %w", err)
	}
	err = s.schedulerSnapshot.AssumePlacement(placement)
	if err != nil {
		return FeasibilityResult{}, fmt.Errorf("failed to assume placement: %w", err)
	}
	defer s.schedulerSnapshot.ForgetPlacement()
	nodes, diagnosis, err := alg.FindAllNodesThatFitPod(ctx, state, schedFramework, &framework.QueuedPodInfo{PodInfo: podInfo})
	if err != nil {
		return FeasibilityResult{Diagnosis: diagnosis}, fmt.Errorf("failed to find nodes that fit pod: %w", err)
	}
	feasibleNodes := make([]string, 0, len(nodes))
	for _, node := range nodes {
		feasibleNodes = append(feasibleNodes, node.Node().Name)
	}

	return FeasibilityResult{FeasibleNodeNames: feasibleNodes, CycleState: state, Diagnosis: diagnosis}, nil
}

// SchedulePods schedules the given pods onto the specified placement using PreFilter and Filter plugins.
// It reuses one SchedulingAlgorithm across the batch, so each pod starts scanning from where the
// previous pod left off and takes the first feasible node found. Score plugins are not used, and
// PercentageOfNodesToScore only matters when filter extenders are configured (see scheduler.WithFirstFit).
// StopOnFailure controls whether the first unschedulable pod stops the loop. Note that
// All unexpected execution errors always propagate immediately regardless of StopOnFailure, as they
// indicate a programming error rather than a scheduling failure.
// The pods passed in are left untouched. Each result carries the library's own copy of the pod the
// attempt was made for, with Spec.NodeName set to the selected node when it was scheduled; that
// copy is what PreemptPods takes to remove the pod again. On a pod that was not scheduled
// Spec.NodeName is left as it came in, so it is empty unless the caller already set one.
func (s *ClusterSnapshot) SchedulePods(ctx context.Context, pods []*v1.Pod, placement *fwk.Placement, opts SchedulePodsOptions) ([]SchedulingResult, error) {
	return s.schedulePods(ctx, ownedCopies(pods), placement, opts)
}

// ownedCopies yields a copy of every pod, so that the simulation records the placement it made on a
// pod of its own rather than on one the caller passed in and still owns. The pods generated from a
// template need no such copy, as nothing outside the library holds them.
// The pods are copied one at a time rather than the whole slice up front, so a run that stops early
// never copies the pods it does not attempt.
func ownedCopies(pods []*v1.Pod) iter.Seq[*v1.Pod] {
	return func(yield func(*v1.Pod) bool) {
		for _, pod := range pods {
			if !yield(pod.DeepCopy()) {
				return
			}
		}
	}
}

// SchedulePodsByTemplate attempts to schedule as many pods matching the template as possible.
// It reuses one SchedulingAlgorithm across the batch, so each pod starts scanning from where the
// previous pod left off and takes the first feasible node found.
// As in SchedulePods, Score plugins are not used and PercentageOfNodesToScore only matters when filter
// extenders are configured.
func (s *ClusterSnapshot) SchedulePodsByTemplate(ctx context.Context, template *v1.PodTemplateSpec, placement *fwk.Placement, maxPods int, opts SchedulePodsByTemplateOptions) ([]SchedulingResult, error) {
	if maxPods <= 0 {
		return nil, nil
	}

	podIterator := func(yield func(*v1.Pod) bool) {
		for i := range maxPods {
			pod := createPodFromTemplate(template, i)
			if !yield(pod) {
				return
			}
		}
	}

	scheduleOptions := SchedulePodsOptions{
		CommonSchedulingOptions: opts.CommonSchedulingOptions,
		StopOnFailure:           true,
	}

	return s.schedulePods(ctx, podIterator, placement, scheduleOptions)
}

func (s *ClusterSnapshot) schedulePods(ctx context.Context, pods iter.Seq[*v1.Pod], placement *fwk.Placement, opts SchedulePodsOptions) (_ []SchedulingResult, err error) {
	if placement == nil || len(placement.Nodes) == 0 {
		return nil, nil
	}

	initialStateVersion := s.undoLog.stateVersion

	defer func() {
		if err != nil || opts.DryRun {
			s.undoLog.restoreState(initialStateVersion)
		}
		if initialStateVersion != s.undoLog.stateVersion {
			s.stateVersionForPreemption++
		}
	}()

	result := make([]SchedulingResult, 0)

	err = s.schedulerSnapshot.AssumePlacement(placement)
	if err != nil {
		return nil, fmt.Errorf("error assuming placement: %w", err)
	}
	defer s.schedulerSnapshot.ForgetPlacement()
	alg, err := scheduler.NewSchedulingAlgorithm(
		s.schedulerSnapshot,
		unimplementedCache{},
		scheduler.WithFirstFit(),
		scheduler.WithAlgorithmPercentageOfNodesToScore(s.percentageOfNodesToScore),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create scheduling algorithm: %w", err)
	}

	for pod := range pods {
		res, revertFn, err := scheduleOnePod(ctx, s.profiles, alg, pod)

		if err != nil {
			return result, err
		}

		if res.Status.IsSuccess() {
			// The pod object is a copy made within the simulation library. It is not modified by
			// scheduleOnePod, but it is returned in the result object. To make the result placement
			// visible to the caller, pod.Spec.NodeName needs to be set.
			pod.Spec.NodeName = res.SelectedNodeName
		}

		if revertFn != nil {
			s.undoLog.registerOperation(revertFn)
		}
		result = append(result, res)

		if !res.Status.IsSuccess() {
			if opts.StopOnFailure {
				return result, nil
			}
		}
	}

	return result, nil
}

// MakePlacement creates a framework.Placement containing NodeInfo structures for each candidate node name.
func (s *ClusterSnapshot) MakePlacement(candidateNodeNames []string) (*fwk.Placement, error) {
	nodes := make([]fwk.NodeInfo, 0, len(candidateNodeNames))
	for _, name := range candidateNodeNames {
		ni, err := s.schedulerSnapshot.NodeInfos().Get(name)
		if err != nil {
			return nil, fmt.Errorf("error getting %s from snapshot: %w", name, err)
		}
		nodes = append(nodes, ni)
	}
	return &fwk.Placement{Nodes: nodes}, nil
}

// PreemptPods removes pods from the snapshot.
// It supports transaction rollbacks if called inside a transaction.
// If any pod fails to be preempted, all previously preempted pods in this call
// are automatically restored and an error is returned.
func (s *ClusterSnapshot) PreemptPods(ctx context.Context, pods []*v1.Pod) (_ *Unpreemption, err error) {
	// Validate all pods before making any changes.
	for _, pod := range pods {
		if pod.Spec.NodeName == "" {
			return nil, fmt.Errorf("pod %s has no node name", klog.KObj(pod))
		}
	}

	initialStateVersion := s.undoLog.stateVersion

	defer func() {
		if err != nil {
			s.undoLog.restoreState(initialStateVersion)
		}
	}()

	mutatingSnapshot := upstreamsync.NewMutatingSnapshot(s.schedulerSnapshot)

	unpreemptFns := []func() error{}

	for _, pod := range pods {
		revertFn, err := removePodFromNode(ctx, mutatingSnapshot, pod)
		if err != nil {
			return nil, fmt.Errorf("failed to unreserve and forget pod %s: %w", klog.KObj(pod), err)
		}
		s.undoLog.registerOperation(revertFn)
		// Putting the pod back is a snapshot mutation like any other, so it goes through
		// addPodToNode and registers its own revert function, undoing it re-preempts the pod.
		unpreemptFns = append(unpreemptFns, func() error {
			repreemptFn, err := addPodToNode(ctx, mutatingSnapshot, pod, pod.Spec.NodeName)
			if err != nil {
				return fmt.Errorf("failed to unpreempt pod %s: %w", klog.KObj(pod), err)
			}
			s.undoLog.registerOperation(repreemptFn)
			return nil
		})
	}

	unpreemptFn := func() error {
		var errs []error
		for _, unpreempt := range slices.Backward(unpreemptFns) {
			// Keep going on failure, so that as many pods as possible are put back.
			if err := unpreempt(); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	return &Unpreemption{
		pods:                   pods,
		revertFn:               unpreemptFn,
		validPreemptionVersion: s.stateVersionForPreemption,
	}, nil
}

// Unpreempt undos the preemption done by the PreemptPods.
// The handle is consumed even if putting some of the pods back fails, in which case the pods that
// were restored are still registered in the undo log and are rolled back with the transaction.
func (s *ClusterSnapshot) Unpreempt(u *Unpreemption) ([]*v1.Pod, error) {
	if u == nil {
		return nil, fmt.Errorf("preemption handle is nil")
	}
	if s.stateVersionForPreemption != u.validPreemptionVersion {
		return nil, fmt.Errorf("preemption handle is invalid: snapshot has been permanently mutated since preemption")
	}
	if u.reverted {
		return nil, fmt.Errorf("preemption handle is invalid: already unpreempted")
	}

	defer func() {
		u.reverted = true
	}()

	err := u.revertFn()
	if err != nil {
		return nil, err
	}

	return u.pods, nil
}

// ScheduleWorkload schedules the given pods belonging to the same hierarchy using the workload-aware scheduling algorithm.
// If the pods do not belong to the same hierarchy, it returns an error status.
// The order of WorkloadSchedulingResult.PodResults is not guaranteed to match the order of input pods.
//
// Unlike SchedulePods, it scores nodes like kube-scheduler: each pod's search stops once enough
// feasible nodes are found for the profile's PercentageOfNodesToScore (or else the global one),
// and the pod goes to the best-scoring of them.
//
// ScheduleWorkload evaluates up to three passes depending on opts.CommittedVictims and opts.PotentialVictims:
//  1. Fit without preemption: attempts scheduling with nodes occupied by opts.CommittedVictims filtered out
//     and opts.CommittedVictims temporarily excluded from opts.PreemptionFilter (if set). On success, returns
//     Status: Success, WaitingForPreemption: false, and empty PreemptionVictims.
//  2. Fit waiting for CommittedVictims: if pass 1 returns Unschedulable and opts.CommittedVictims is non-empty,
//     retries scheduling across all nodes with opts.CommittedVictims active in opts.PreemptionFilter. On success,
//     returns Status: Unschedulable, WaitingForPreemption: true, empty PreemptionVictims, and the proposed PodResults.
//  3. Fit via new preemption: if still Unschedulable and opts.PotentialVictims is non-nil, evaluates preemption over
//     opts.PotentialVictims. On success, returns Status: Unschedulable, WaitingForPreemption: true, the newly required
//     victims in PreemptionVictims (excluding opts.CommittedVictims), and the proposed PodResults.
//
// Snapshot rollback asymmetry:
//   - Pass 1 (Status: Success) keeps the scheduled pods assumed in the snapshot and updates each scheduled pod's
//     Spec.NodeName unless opts.DryRun is true.
//   - Pass 2, Pass 3, and all failure outcomes return a non-Success Status and roll back every snapshot mutation made
//     during the call (leaving input pods' Spec.NodeName untouched).
//
// Incremental multi-workload simulation:
// When simulating workload w1 followed by workload w2 and committing w1's preemption (WaitingForPreemption: true),
// the caller must:
//   - remove w1's PreemptionVictims from the snapshot via PreemptPods and append them to the
//     CommittedVictims slice passed to w2;
//   - explicitly place w1's scheduled pods onto their selected nodes in the snapshot before
//     scheduling w2 (for example by calling SchedulePods with MakePlacement([]string{pRes.SelectedNodeName})
//     for each entry in w1's PodResults), because ScheduleWorkload does not update the snapshot when
//     preemption is needed even if DryRun is false;
//   - ensure opts.PreemptionFilter (if specified) considers CommittedVictims as initially preempted
//     and allows them to be temporarily unpreempted ([preemption.PreemptionFilter.UnpreemptVictim])
//     and re-preempted ([preemption.PreemptionFilter.PreemptVictim]).
//
// All PodGroup and CompositePodGroup objects in the hierarchy must exist in the snapshot before calling this method.
// Callers can register virtual groups (groups not present in the cluster) with AddPodGroup and AddCompositePodGroup.
//
// Callers are expected to pass pods that are not yet tracked in the snapshot's pod group states, because
// ScheduleWorkload adds each input pod to its pod group state as an unscheduled member. If an input pod is already
// tracked (for example, added through Cache.AddPodGroupMember or passed to SchedulingSimulator.NewClusterSnapshot),
// ScheduleWorkload returns an error status.
//
// Callers must enable the GenericWorkload feature gate (plus TopologyAwareWorkloadScheduling and
// CompositePodGroup when using topology-aware scheduling or composite hierarchies). Custom scheduler
// profiles should keep the GangScheduling plugin enabled (via MultiPoint or Permit, which registers its
// PlacementFeasible extension point) for gang and basic quorum enforcement.
func (s *ClusterSnapshot) ScheduleWorkload(ctx context.Context, pods []*v1.Pod, opts ScheduleWorkloadOptions) (result WorkloadSchedulingResult) {
	if len(pods) == 0 {
		return WorkloadSchedulingResult{Status: fwk.NewStatus(fwk.Success)}
	}

	initialStateVersion := s.undoLog.stateVersion
	var unscheduledPodsRevertFns map[types.UID]func()

	defer func() {
		if !result.Status.IsSuccess() || opts.DryRun {
			s.undoLog.restoreState(initialStateVersion)
		} else {
			for _, r := range result.PodResults {
				if r.SelectedNodeName != "" && r.Pod != nil {
					r.Pod.Spec.NodeName = r.SelectedNodeName
					delete(unscheduledPodsRevertFns, r.Pod.UID)
				}
			}
			for _, revertUnscheduledPod := range unscheduledPodsRevertFns {
				revertUnscheduledPod()
			}
		}
		if initialStateVersion != s.undoLog.stateVersion {
			s.stateVersionForPreemption++
		}
	}()

	queuedPodGroupInfo, err := buildPodGroupHierarchy(s.schedulerSnapshot, pods)
	if err != nil {
		return WorkloadSchedulingResult{Status: fwk.AsStatus(fmt.Errorf("failed to build pod group hierarchy: %w", err))}
	}
	podGroupInfo := queuedPodGroupInfo.PodGroupInfo

	schedFramework, err := s.profiles.FrameworkForPodGroup(podGroupInfo)
	if err != nil {
		return WorkloadSchedulingResult{Status: fwk.AsStatus(fmt.Errorf("failed to get framework for pod group: %w", err))}
	}

	unscheduledPodsRevertFns, err = s.addUnscheduledPodGroupMembers(ctx, pods)
	if err != nil {
		return WorkloadSchedulingResult{Status: fwk.AsStatus(err)}
	}

	// First, try scheduling without preemption with the nodes occupied by committed victims filtered out.
	// Fit here means the workload doesn't need to wait for preemption.
	podAlg, err := scheduler.NewSchedulingAlgorithm(
		s.schedulerSnapshot,
		unimplementedCache{},
		scheduler.WithAlgorithmPercentageOfNodesToScore(s.percentageOfNodesToScore),
	)
	if err != nil {
		return WorkloadSchedulingResult{Status: fwk.AsStatus(fmt.Errorf("failed to create scheduling algorithm: %w", err))}
	}
	// TODO: forward global KubeSchedulerConfiguration.PercentageOfPlacementsToScore through the
	// constructors via scheduler.WithAlgorithmPercentageOfPlacementsToScore.
	pgAlg := scheduler.NewPodGroupAlgorithm(s.schedulerSnapshot, podAlg)
	rootCycleState := framework.NewCycleState()
	err = preemption.SetCommittedVictimsInCycleState(rootCycleState, opts.CommittedVictims)
	if err != nil {
		return WorkloadSchedulingResult{Status: fwk.AsStatus(fmt.Errorf("failed to set committed victims: %w", err))}
	}

	// To correctly check `PreemptionFilter.MayFit` in the first pass, we need to pretend the committed victims are present in the cluster.
	if opts.PreemptionFilter != nil {
		for _, v := range slices.Backward(opts.CommittedVictims) {
			opts.PreemptionFilter.UnpreemptVictim(v)
		}
	}
	initialResult := s.scheduleWorkloadWithoutPreemption(ctx, podAlg, pgAlg, schedFramework, rootCycleState, queuedPodGroupInfo, opts, !opts.DryRun)
	if opts.PreemptionFilter != nil {
		for _, v := range opts.CommittedVictims {
			opts.PreemptionFilter.PreemptVictim(v)
		}
	}
	if initialResult.Status.Code() != fwk.Unschedulable {
		return initialResult
	}

	// Second, try scheduling without preemption with all nodes available.
	// Fit here means the workload needs to wait for preemption of CommittedVictims.
	if len(opts.CommittedVictims) > 0 {
		rootCycleState = framework.NewCycleState()
		initialResult = s.scheduleWorkloadWithoutPreemption(ctx, podAlg, pgAlg, schedFramework, rootCycleState, queuedPodGroupInfo, opts, false /* assumeInSnapshot */)
		if initialResult.Status.IsSuccess() {
			initialResult.Status = fwk.NewStatus(fwk.Unschedulable, "waiting for preemption of committed victims")
			initialResult.WaitingForPreemption = true
			return initialResult
		}
		if initialResult.Status.Code() != fwk.Unschedulable {
			return initialResult
		}
	}

	if opts.PotentialVictims == nil {
		return initialResult
	}

	// Third, try scheduling with preemption of the provided potential victims.
	// Fit here means the workload needs to wait for new victims to be preempted.
	return s.workloadPreemption(ctx, pgAlg, schedFramework, rootCycleState, queuedPodGroupInfo, initialResult, opts)
}

// addUnscheduledPodGroupMembers adds a copy of each pod to its pod group state as an unscheduled member.
// For each pod, a revert function is created and registered in the undo log, and returned so that
// ScheduleWorkload can remove only the pods that weren't scheduled.
func (s *ClusterSnapshot) addUnscheduledPodGroupMembers(ctx context.Context, pods []*v1.Pod) (map[types.UID]func(), error) {
	logger := klog.FromContext(ctx)
	unscheduledPodsRevertFns := make(map[types.UID]func(), len(pods))
	for _, pod := range pods {
		// Store a copy, since the pod group state keeps it by reference and the input pod changes on success.
		podCopy := pod.DeepCopy()
		podCopy.Spec.NodeName = ""
		if err := s.schedulerSnapshot.AddPodGroupMember(podCopy); err != nil {
			return nil, fmt.Errorf("failed to add pod %s to its pod group state: %w", klog.KObj(pod), err)
		}

		// revertFn may run twice: from ScheduleWorkload for pods that weren't scheduled, and later from the
		// undo log (ResetMutations or a reverted Transaction). If the pod is already removed, the second call is a no-op.
		podRemoved := false
		revertFn := func() {
			if podRemoved {
				return
			}
			podRemoved = true
			if err := s.schedulerSnapshot.RemovePodGroupMember(podCopy); err != nil {
				logger.Error(err, "Failed to remove pod group member during state revert", "pod", klog.KObj(podCopy))
			}
		}
		unscheduledPodsRevertFns[podCopy.UID] = revertFn
		s.undoLog.registerOperation(revertFn)
	}
	return unscheduledPodsRevertFns, nil
}

func (s *ClusterSnapshot) scheduleWorkloadWithoutPreemption(
	ctx context.Context,
	podAlg *scheduler.SchedulingAlgorithm,
	pgAlg *scheduler.PodGroupSchedulingAlgorithm,
	schedFramework framework.Framework,
	podGroupCycleState *framework.CycleState,
	queuedPodGroupInfo *framework.QueuedPodGroupInfo,
	opts ScheduleWorkloadOptions,
	assumeInSnapshot bool,
) WorkloadSchedulingResult {
	if opts.PreemptionFilter != nil && !opts.PreemptionFilter.MayFit() {
		return WorkloadSchedulingResult{
			Status: fwk.NewStatus(fwk.Unschedulable, "preemption filter reported that workload cannot fit without preemption"),
		}
	}

	podGroupInfo := queuedPodGroupInfo.PodGroupInfo
	algResultsMap := pgAlg.RunRootSchedulingAlgorithm(ctx, schedFramework, podGroupCycleState, queuedPodGroupInfo)
	rootResult := algResultsMap[podGroupInfo.GetKey()]
	if rootResult.Status().IsError() {
		return WorkloadSchedulingResult{Status: rootResult.Status()}
	}
	if !rootResult.Status().IsSuccess() {
		return WorkloadSchedulingResult{
			Status:     rootResult.Status(),
			PodResults: buildFailedWorkloadPodResults(queuedPodGroupInfo, podGroupCycleState, algResultsMap),
		}
	}

	beforeAssumeVersion := s.undoLog.stateVersion
	var podResults []SchedulingResult
	for res := range scheduler.SuccessfulLeafResults(podGroupInfo, algResultsMap) {
		for _, pRes := range res.PodResults() {
			if !pRes.Status().IsSuccess() || pRes.GetNodeName() == "" {
				continue
			}
			// Clear pod group and placement cycle states before Reserve, matching upstream
			// submitPodGroupResult so IsPodGroupSchedulingCycle() returns false and callers
			// holding a pod's CycleState do not retain the full group or placement state.
			if cs, ok := pRes.GetCycleState().(*framework.CycleState); ok && cs != nil {
				cs.SetPodGroupCycleState(nil)
				cs.SetPlacementCycleState(nil)
			}
			if assumeInSnapshot {
				qpi := pRes.GetPodInfo().(*framework.QueuedPodInfo)
				assumeStatus, revertFn := podAlg.AssumeAndReserveInSnapshot(
					ctx,
					pRes.GetCycleState(),
					schedFramework,
					qpi,
					scheduler.ScheduleResult{SuggestedHost: pRes.GetNodeName()},
				)
				if revertFn != nil {
					s.undoLog.registerOperation(revertFn)
				}
				if !assumeStatus.IsSuccess() {
					// RunRootSchedulingAlgorithm already assumed and reserved these same pods
					// before reverting, so re-assumption should only fail on a plugin bug (e.g.
					// Reserve/Unreserve asymmetry), an assume-order mismatch with
					// PodGroupSchedulingAlgorithm, or context cancellation. Roll back earlier
					// pods and return Error so ScheduleWorkload does not enter preemption passes
					// with partial state.
					s.undoLog.restoreState(beforeAssumeVersion)
					return WorkloadSchedulingResult{
						Status: fwk.AsStatus(fmt.Errorf("failed to assume and reserve pod %s: %w", klog.KObj(qpi.Pod), assumeStatus.AsError())),
					}
				}
			}
			podResults = append(podResults, SchedulingResult{
				Pod:              pRes.GetPod(),
				Status:           pRes.Status(),
				SelectedNodeName: pRes.GetNodeName(),
				CycleState:       pRes.GetCycleState(),
			})
		}
	}
	return WorkloadSchedulingResult{
		Status:     rootResult.Status(),
		PodResults: podResults,
	}
}

func (s *ClusterSnapshot) workloadPreemption(
	ctx context.Context,
	pgAlg *scheduler.PodGroupSchedulingAlgorithm,
	schedFramework framework.Framework,
	podGroupCycleState *framework.CycleState,
	queuedPodGroupInfo *framework.QueuedPodGroupInfo,
	initialResult WorkloadSchedulingResult,
	opts ScheduleWorkloadOptions,
) WorkloadSchedulingResult {
	pgSchedulingFunc := pgAlg.BuildPodGroupSchedulingFunc(schedFramework, queuedPodGroupInfo)

	// Pull PotentialVictims and run PodGroup preemption with reprieval.
	// The results will not have CycleState but the caller shouldn't attempt to use CycleState when preemption is needed.
	postFilterResult, preemptedVictims, status := preemption.EvaluateWorkloadPreemption(
		ctx,
		schedFramework,
		podGroupCycleState,
		queuedPodGroupInfo.PodGroupInfo,
		pgSchedulingFunc,
		opts.WorkloadPreemptionOptions,
	)
	if status.IsError() {
		return WorkloadSchedulingResult{Status: status}
	}
	if !status.IsSuccess() {
		return initialResult
	}

	podResults := buildWorkloadPodResults(queuedPodGroupInfo.PodGroupInfo, postFilterResult)
	if len(podResults) == 0 {
		return WorkloadSchedulingResult{
			Status: fwk.NewStatus(fwk.Error, "pod group post-filter succeeded without nominating any pods"),
		}
	}

	return WorkloadSchedulingResult{
		Status:               initialResult.Status,
		PodResults:           podResults,
		WaitingForPreemption: true,
		PreemptionVictims:    preemptedVictims,
	}
}

// buildFailedWorkloadPodResults completes pod group results across the hierarchy and traverses
// the hierarchy in DFS order to collect results for all pods with SelectedNodeName cleared.
func buildFailedWorkloadPodResults(
	root *framework.QueuedPodGroupInfo,
	podGroupCycleState *framework.CycleState,
	algResultsMap map[fwk.EntityKey]*scheduler.PodGroupScheduledResult,
) []SchedulingResult {
	var completePGResults map[fwk.EntityKey]*upstreamsync.PodGroupScheduledResult
	if utilfeature.DefaultFeatureGate.Enabled(features.CompositePodGroup) && root.GetType() == fwk.CompositePodGroupKeyType {
		completePGResults = upstreamsync.CompleteCompositePodGroupAlgorithmResult(root, podGroupCycleState, algResultsMap)
	} else {
		queuedPodInfos := root.PodInfosForGroup(root.PodGroupInfo.GetKey())
		result := upstreamsync.CompletePodGroupAlgorithmResult(queuedPodInfos, podGroupCycleState, algResultsMap[root.PodGroupInfo.GetKey()])
		completePGResults = map[fwk.EntityKey]*upstreamsync.PodGroupScheduledResult{root.PodGroupInfo.GetKey(): result}
	}
	var results []SchedulingResult
	var walk func(pgi *framework.PodGroupInfo)
	walk = func(pgi *framework.PodGroupInfo) {
		if pgi == nil {
			return
		}
		for _, child := range pgi.Children() {
			walk(child)
		}
		groupResult, ok := completePGResults[pgi.GetKey()]
		if !ok || groupResult == nil {
			return
		}
		for _, pRes := range groupResult.PodResults() {
			results = append(results, SchedulingResult{
				Pod:              pRes.GetPod(),
				Status:           pRes.Status(),
				SelectedNodeName: "",
				CycleState:       pRes.GetCycleState(),
			})
		}
	}
	walk(root.PodGroupInfo)
	return results
}

// buildWorkloadPodResults converts PodGroupPostFilterResult to SchedulingResult.
// Since CycleState is not present in PodGroupPostFilterResult, it's not included in the SchedulingResult.
// This should be fine, as the only potential use case for CycleState would be to run Reserve,
// which can't happen on the current snapshot state when preemption is required, and updating the snapshot would invalidate the CycleState anyway.
func buildWorkloadPodResults(
	root fwk.PodGroupInfo,
	postFilterResult *fwk.PodGroupPostFilterResult,
) []SchedulingResult {
	if postFilterResult == nil {
		return nil
	}
	var results []SchedulingResult
	for _, pod := range root.GetAllUnscheduledPods() {
		podKey := types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
		ni := postFilterResult.NominatingInfos[podKey]
		if ni == nil {
			continue
		}
		nodeName := ni.NominatedNodeName
		if ni.Mode() == fwk.ModeNoop {
			nodeName = pod.Status.NominatedNodeName
		}
		if nodeName == "" {
			continue
		}
		results = append(results, SchedulingResult{
			Pod:              pod,
			Status:           nil,
			SelectedNodeName: nodeName,
		})
	}
	return results
}

// AddPodGroup adds a pod group object to the snapshot, linking it to its parent
// composite pod group if CompositePodGroup is enabled.
func (s *ClusterSnapshot) AddPodGroup(ctx context.Context, pg *schedulingv1beta1.PodGroup) error {
	if pg == nil {
		return fmt.Errorf("pod group is nil")
	}
	if !utilfeature.DefaultFeatureGate.Enabled(features.GenericWorkload) {
		return fmt.Errorf("generic workload feature gate is disabled")
	}
	pgCopy := pg.DeepCopy()
	gpg := fwk.NewGenericPodGroup(pgCopy)
	if err := s.schedulerSnapshot.AddGenericPodGroup(gpg); err != nil {
		return err
	}
	logger := klog.FromContext(ctx)
	s.undoLog.registerOperation(func() {
		if err := s.schedulerSnapshot.RemoveGenericPodGroup(gpg); err != nil {
			logger.Error(err, "failed to remove pod group during state revert", "podGroup", klog.KObj(pgCopy))
		}
	})
	s.stateVersionForPreemption++
	return nil
}

// RemovePodGroup removes a pod group object from the snapshot, unlinking it from its
// parent composite pod group if CompositePodGroup is enabled.
func (s *ClusterSnapshot) RemovePodGroup(ctx context.Context, pg *schedulingv1beta1.PodGroup) error {
	if pg == nil {
		return fmt.Errorf("pod group is nil")
	}
	existingPG, err := s.schedulerSnapshot.PodGroups().Get(pg.Namespace, pg.Name)
	if err != nil {
		return err
	}
	if err := s.schedulerSnapshot.RemoveGenericPodGroup(fwk.NewGenericPodGroup(existingPG)); err != nil {
		return err
	}
	removedPG := existingPG.DeepCopy()
	logger := klog.FromContext(ctx)
	s.undoLog.registerOperation(func() {
		if err := s.schedulerSnapshot.AddGenericPodGroup(fwk.NewGenericPodGroup(removedPG)); err != nil {
			logger.Error(err, "failed to restore pod group during state revert", "podGroup", klog.KObj(removedPG))
		}
	})
	s.stateVersionForPreemption++
	return nil
}

// AddCompositePodGroup adds a composite pod group object to the snapshot, linking it
// to its parent composite pod group if present.
func (s *ClusterSnapshot) AddCompositePodGroup(ctx context.Context, cpg *schedulingv1beta1.CompositePodGroup) error {
	if cpg == nil {
		return fmt.Errorf("composite pod group is nil")
	}
	if !utilfeature.DefaultFeatureGate.Enabled(features.CompositePodGroup) {
		return fmt.Errorf("composite pod group feature gate is disabled")
	}
	cpgCopy := cpg.DeepCopy()
	gpg := fwk.NewGenericCompositePodGroup(cpgCopy)
	if err := s.schedulerSnapshot.AddGenericPodGroup(gpg); err != nil {
		return err
	}
	logger := klog.FromContext(ctx)
	s.undoLog.registerOperation(func() {
		if err := s.schedulerSnapshot.RemoveGenericPodGroup(gpg); err != nil {
			logger.Error(err, "failed to remove composite pod group during state revert", "compositePodGroup", klog.KObj(cpgCopy))
		}
	})
	s.stateVersionForPreemption++
	return nil
}

// RemoveCompositePodGroup removes a composite pod group object from the snapshot,
// unlinking it from its parent composite pod group if present.
func (s *ClusterSnapshot) RemoveCompositePodGroup(ctx context.Context, cpg *schedulingv1beta1.CompositePodGroup) error {
	if cpg == nil {
		return fmt.Errorf("composite pod group is nil")
	}
	existingCPG, err := s.schedulerSnapshot.CompositePodGroups().Get(cpg.Namespace, cpg.Name)
	if err != nil {
		return err
	}
	if err := s.schedulerSnapshot.RemoveGenericPodGroup(fwk.NewGenericCompositePodGroup(existingCPG)); err != nil {
		return err
	}
	removedCPG := existingCPG.DeepCopy()
	logger := klog.FromContext(ctx)
	s.undoLog.registerOperation(func() {
		if err := s.schedulerSnapshot.AddGenericPodGroup(fwk.NewGenericCompositePodGroup(removedCPG)); err != nil {
			logger.Error(err, "failed to restore composite pod group during state revert", "compositePodGroup", klog.KObj(removedCPG))
		}
	})
	s.stateVersionForPreemption++
	return nil
}
