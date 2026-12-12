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

package preemption

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"slices"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/log"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/fairsharing"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	"sigs.k8s.io/kueue/pkg/util/logging"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	"sigs.k8s.io/kueue/pkg/workload"
)

// fairPreemptionStrategy finds workloads to preempt using fair sharing rules.
//
// While picking candidates, it adds the incoming workload's usage to the
// preemptor queue so share comparisons reflect the state after admission. It
// temporarily removes this usage each time it yields a candidate so the caller
// can test if the workload fits.
//
// It yields candidates in up to three steps:
//  1. First fair sharing rule (usually LessThanOrEqualToFinalShare). If an own
//     workload is evicted and lowers the preemptor's share, this step can run
//     again when FairSharingReevaluatePreemptionCandidates is enabled.
//  2. Second fair sharing rule (LessThanInitialShare), if configured, for
//     candidates skipped in step 1.
//  3. Configurable preemption rules, if enabled.
//
// The returned strategy provides a validate function. Callers can use it to
// verify that a proposed set of preemption targets still satisfies at least one
// fair sharing rule against the snapshot state.
// With FairSharingPreemptWithinClusterQueueFallback, a rejected plan that fits is retried with the same search over the preemptor ClusterQueue's own candidates.
func fairPreemptionStrategy(
	ctx context.Context,
	preemptor *Preemptor,
	preemptionCtx *preemptionCtx,
	fsStrategies []fairsharing.Strategy,
) iter.Seq[PreemptionStrategy] {
	log := log.FromContext(ctx)
	allowBorrowing := true

	candidateWls := preemptor.findCandidates(log, preemptionCtx.preemptor.Obj, preemptionCtx.preemptorCQ, preemptionCtx.frsNeedPreemption)
	if noCandidates(preemptionCtx, candidateWls) {
		return func(yieldStrategy func(PreemptionStrategy) bool) {}
	}
	// With AdmissionFairSharing, candidatesOrdering compares LocalQueue usage
	// only between Workloads of the same ClusterQueue, so it can't order
	// candidates from different ClusterQueues consistently. Only the order
	// within each ClusterQueue matters here, so group them by ClusterQueue.
	candidatesOrdering := preemptor.candidatesOrdering(log, preemptionCtx.preemptorCQ.Name)
	slices.SortFunc(candidateWls, func(a, b *workload.Info) int {
		return cmp.Or(cmp.Compare(a.ClusterQueue, b.ClusterQueue), candidatesOrdering(a, b))
	})
	if logV := log.V(5); logV.Enabled() {
		logV.Info(
			"Simulating fair preemption",
			"candidates",
			workload.References(candidateWls),
			"resourcesRequiringPreemption",
			preemptionCtx.frsNeedPreemption.UnsortedList(),
			"preemptingWorkload",
			klog.KObj(preemptionCtx.preemptor.Obj),
		)
	}

	iterateCandidates := func(candidateWls []*workload.Info, yieldCandidate func(*Target) bool) {
		var cont bool

		yieldedCandidates := make([]*Target, 0)
		yieldAndRecord := func(t *Target) bool {
			yieldedCandidates = append(yieldedCandidates, t)
			return yieldCandidate(t)
		}

		// The incoming Workload's usage stays simulated while the candidates are
		// picked, because the DominantResourceShare values have to account for it.
		// This is hidden from the consumer, as we revert the simulated addition for the duration of the yield.
		yieldWithoutSimulatedUsage := func(t *Target) bool {
			revert := preemptionCtx.preemptorCQ.SimulateUsageRemoval(preemptionCtx.workloadUsage)
			defer revert()
			return yieldAndRecord(t)
		}

		revertSimulation := preemptionCtx.preemptorCQ.SimulateUsageAddition(preemptionCtx.workloadUsage)

		if preemptor.fsReclaimOnly {
			cont = iterateReclaimOnly(log, preemptionCtx, candidateWls, yieldWithoutSimulatedUsage)
		} else {
			cont = iterateFsStrategies(log, preemptionCtx, candidateWls, fsStrategies, yieldWithoutSimulatedUsage, func() []*Target { return yieldedCandidates })
		}

		revertSimulation()

		if cont && features.Enabled(features.ConfigurablePreemptions) {
			interrupted := preemptionCtx.configurableEvaluator.FindCandidates(
				preemptionCtx.snapshot,
				preemptionCtx.frsNeedPreemption,
				func() bool { return workloadQuotaFits(preemptionCtx, allowBorrowing) },
				yieldAndRecord,
			)
			cont = !interrupted
		}

		if cont && log.V(6).Enabled() {
			log.V(6).Info("All fair sharing candidates exhausted",
				"preemptingWorkload", klog.KObj(preemptionCtx.preemptor.Obj),
				"targets", logging.GetObjectReferences(yieldedCandidates))
		}
	}

	candidatesFor := func(wls []*workload.Info) iter.Seq[*Target] {
		return func(yield func(*Target) bool) { iterateCandidates(wls, yield) }
	}
	return func(yieldStrategy func(PreemptionStrategy) bool) {
		// The fallback below can still admit the preemptor, so remember the rejection.
		var fairTargetsRejected bool
		opts := []strategyOption{
			withVerify(func(targets []*Target) (bool, string) {
				valid, reason := verifyFairSharingTargets(preemptionCtx, targets, fsStrategies, preemptor.fsReclaimOnly)
				if !valid {
					fairTargetsRejected = true
				}
				return valid, reason
			}),
		}
		if preemptor.fsReclaimOnly {
			// A ReclaimOnly target may only be valid because of the targets
			// preempted before it, so the fill back must not drop those. It
			// uses the plain check, so only the final check sets fairTargetsRejected.
			opts = append(opts, withFillBackVerify(func(targets []*Target) (bool, string) {
				return verifyFairSharingTargets(preemptionCtx, targets, fsStrategies, preemptor.fsReclaimOnly)
			}))
		}
		if !yieldStrategy(newPreemptionStrategy(candidatesFor(candidateWls), allowBorrowing, preemptionCtx, opts...)) {
			return
		}
		if !features.Enabled(features.FairSharingPreemptWithinClusterQueueFallback) || !fairTargetsRejected {
			return
		}
		ownCandidates := utilslices.Pick(candidateWls, func(wl **workload.Info) bool {
			return (*wl).ClusterQueue == preemptionCtx.preemptorCQ.Name
		})
		if len(ownCandidates) == 0 {
			if logV := log.V(4); logV.Enabled() {
				logV.Info("Skipping within-ClusterQueue preemption fallback, no candidates in the ClusterQueue",
					"preemptingWorkload", klog.KObj(preemptionCtx.preemptor.Obj))
			}
			return
		}
		// Evicting all of them frees the most quota, so if that is not enough, no subset is.
		revert := preemptionCtx.snapshot.SimulateWorkloadUsageRemoval(ownCandidates)
		fits := workloadQuotaFits(preemptionCtx, allowBorrowing)
		revert()
		if !fits {
			return
		}
		if logV := log.V(4); logV.Enabled() {
			logV.Info("Attempting within-ClusterQueue preemption fallback",
				"preemptingWorkload", klog.KObj(preemptionCtx.preemptor.Obj),
				"candidates", workload.References(ownCandidates))
		}
		// The fallback is the same search, with the same check, over the preemptor's own candidates.
		yieldStrategy(newPreemptionStrategy(candidatesFor(ownCandidates), allowBorrowing, preemptionCtx, opts...))
	}
}

// verifyFairSharingTargets checks that every cross-ClusterQueue target in targets
// still satisfies at least one configured FairSharing strategy when evaluated
// against the final post-fill-back state (incoming workload admitted, all
// surviving targets removed).
//
// During candidate selection, preempting an intra-CQ workload lowers the
// preemptor's simulated DominantResourceShare, which can make a cross-CQ
// target appear fair. If fillBackWorkloads later restores that intra-CQ workload
// (or if it is immediately re-admitted in the next scheduling cycle), the
// preemptor's actual post-preemption share is higher than the share used to
// justify the cross-CQ preemption, causing a preemption loop between queues (#14543).
func verifyFairSharingTargets(preemptionCtx *preemptionCtx, targets []*Target, fsStrategies []fairsharing.Strategy, reclaimOnly bool) (bool, string) {
	// ReclaimOnly always verifies its targets, as the fill back relies on it.
	if !reclaimOnly && !features.Enabled(features.FairSharingVerifyFinalTargets) {
		return true, ""
	}

	revertSimulation := preemptionCtx.preemptorCQ.SimulateUsageAddition(preemptionCtx.workloadUsage)
	defer revertSimulation()

	var requestedFrs sets.Set[resources.FlavorResource]
	if reclaimOnly || features.Enabled(features.FairSharingPreemptWithinNominal) {
		requestedFrs = requestedFlavorResources(preemptionCtx)
	}

	for _, t := range targets {
		if passed, reason := verifyFairSharingTarget(preemptionCtx, t, fsStrategies, requestedFrs, reclaimOnly); !passed {
			return false, reason
		}
	}
	return true, ""
}

// verifyFairSharingTarget checks if evicting target t from its ClusterQueue is justified under
// at least one of the configured fair sharing strategies in the final state.
// It computes the preemptor's final share, the target queue's final share (TargetNew),
// and temporarily simulates restoring t's usage to compute TargetOld.
func verifyFairSharingTarget(
	preemptionCtx *preemptionCtx,
	t *Target,
	strategies []fairsharing.Strategy,
	requestedFrs sets.Set[resources.FlavorResource],
	reclaimOnly bool,
) (bool, string) {
	if t.Reason == kueue.InClusterQueueReason ||
		t.Reason == kueue.ConfigurablePreemptionReason ||
		(t.Reason == kueue.InCohortReclamationReason && requestedFrs != nil &&
			fairsharing.PreemptorWithinNominal(preemptionCtx.preemptorCQ, t.WorkloadCq, requestedFrs)) {
		return true, ""
	}
	if reclaimOnly {
		// ReclaimOnly targets are only justified by reclaiming nominal
		// quota, so no shares are compared.
		return false, fmt.Sprintf("target %s in %s doesn't reclaim nominal quota, as the preemptor would borrow at its AlmostLCA",
			klog.KObj(t.WorkloadInfo.Obj),
			klog.KRef("", string(t.WorkloadCq.Name)))
	}

	preemptorNode, targetNode := fairsharing.AlmostLCAs(preemptionCtx.preemptorCQ, t.WorkloadCq)
	preemptorShare := fairsharing.PreemptorNewShare(preemptorNode.DominantResourceShare())
	newShare := fairsharing.TargetNewShare(targetNode.DominantResourceShare())

	revert := t.WorkloadCq.SimulateUsageAddition(t.PreemptedUsage())
	oldShare := fairsharing.TargetOldShare(targetNode.DominantResourceShare())
	revert()

	for _, strategy := range strategies {
		if strategy(preemptorShare, oldShare, newShare) {
			return true, ""
		}
	}

	reason := fmt.Sprintf("target %s in %s violates fair sharing (preemptorShare=%s, targetOldShare=%s, targetNewShare=%s)",
		klog.KObj(t.WorkloadInfo.Obj),
		klog.KRef("", string(t.WorkloadCq.Name)),
		schdcache.DRS(preemptorShare).PreciseWeightedShareSerialized(),
		schdcache.DRS(oldShare).PreciseWeightedShareSerialized(),
		schdcache.DRS(newShare).PreciseWeightedShareSerialized())
	return false, reason
}

// iterateFsStrategies yields candidates using the configured DominantResourceShare
// based strategies (rules S2-a and S2-b).
func iterateFsStrategies(
	log logr.Logger,
	preemptionCtx *preemptionCtx,
	candidateWls []*workload.Info,
	fsStrategies []fairsharing.Strategy,
	yieldWithoutSimulatedUsage func(*Target) bool,
	yieldedCandidates func() []*Target,
) bool {
	targetsInPreemptorCQ := false
	retryCandidates, cont := iterateWithFirstFsStrategy(log, preemptionCtx, candidateWls, fsStrategies[0], func(t *Target) bool {
		if t.WorkloadInfo.ClusterQueue == preemptionCtx.preemptorCQ.Name {
			targetsInPreemptorCQ = true
		}
		return yieldWithoutSimulatedUsage(t)
	})

	if cont && features.Enabled(features.FairSharingReevaluatePreemptionCandidates) && targetsInPreemptorCQ {
		// If "targets" contains workload from the same CQ as the preemptor, it means
		// that DRS of the preemptor was decreased during the first run, and we can run
		// the same strategy again with remaining candidates as they have chance to
		// succeed now.
		// No need to run the strategy a third time as first run already iterated
		// though whole tree and removed all the preemptor's workloads.
		retryCandidates, cont = iterateWithFirstFsStrategy(log, preemptionCtx, retryCandidates, fsStrategies[0], yieldWithoutSimulatedUsage)
	}

	if cont && len(fsStrategies) > 1 {
		if logV := log.V(6); logV.Enabled() {
			logV.Info("First fair sharing strategy failed, trying second strategy",
				"preemptingWorkload", klog.KObj(preemptionCtx.preemptor.Obj),
				"targets", logging.GetObjectReferences(yieldedCandidates()),
				"retryCandidates", workload.References(retryCandidates))
		}
		cont = iterateWithSecondFsStrategy(log, preemptionCtx, retryCandidates, yieldWithoutSimulatedUsage)
	}
	return cont
}

// iterateReclaimOnly yields candidates for the ReclaimOnly strategy (rule S1
// in KEP-1714): a workload from another ClusterQueue is only a target if
// preempting it reclaims nominal quota. The preemptor's AlmostLCA with the
// target ClusterQueue, with the preemptor workload admitted, has to be
// within nominal quota, and every node on the path from the target
// ClusterQueue up to its AlmostLCA has to be borrowing. A ClusterQueue or
// Cohort within its nominal quota at any level protects all the workloads
// below it.
//
// The LeastCommonAncestors on the preemptor's path are visited starting
// from the root, so quota is reclaimed from the ClusterQueues farthest from
// the preemptor first, and the preemptor's closest neighbours are preempted
// last. Within a LeastCommonAncestor, targets are ordered by
// DominantResourceShare, as in the other strategies.
//
// Reclaiming from a closer subtree lowers the usage of the preemptor's
// Cohorts, which can bring the preemptor's AlmostLCA with a farther
// ClusterQueue back within nominal quota. So after every target the search
// restarts from the farthest LeastCommonAncestor, until none of them yields
// a target.
//
// Candidates in the preemptor's own ClusterQueue are considered once the
// other ClusterQueues yield nothing more, matching the preference of the
// other strategies for reclaiming borrowed quota first. If any of them is a
// target, the search restarts from the farthest LeastCommonAncestor after
// each of them, as the preemptor's usage went down.
func iterateReclaimOnly(
	log logr.Logger,
	preemptionCtx *preemptionCtx,
	candidates []*workload.Info,
	yield func(*Target) bool,
) bool {
	yield = policy.YieldFromSnapshot(preemptionCtx.snapshot, yield)
	preemptorCQ := preemptionCtx.preemptorCQ
	preemptorFrs := requestedFlavorResources(preemptionCtx)

	var own, others []*workload.Info
	for _, wl := range candidates {
		if wl.ClusterQueue == preemptorCQ.Name {
			own = append(own, wl)
		} else {
			others = append(others, wl)
		}
	}
	ordering := fairsharing.MakeClusterQueueOrdering(preemptorCQ, others, preemptionCtx.frsNeedPreemption, log, preemptionCtx.clock)

	// The LeastCommonAncestors on the preemptor's path, farthest first.
	lcas := slices.Collect(preemptorCQ.PathParentToRoot())
	slices.Reverse(lcas)

	// reclaimAtLCA yields the next target whose LeastCommonAncestor with
	// the preemptor is lca, if the preemptor stays within nominal quota at
	// its AlmostLCA.
	reclaimAtLCA := func(lca *schdcache.CohortSnapshot) (found, cont bool) {
		for candCQ := range ordering.IterAtLCA(lca) {
			if !candCQ.PreemptorWithinNominal(preemptorFrs) {
				if logV := log.V(4); logV.Enabled() {
					logV.Info("Skipping ReclaimOnly targets, the preemptor would borrow at its AlmostLCA",
						"leastCommonAncestor", lca.GetName(),
						"targetClusterQueue", klog.KRef("", string(candCQ.GetTargetCq().Name)))
				}
				return false, true
			}
			candWl := candCQ.PopWorkload()
			if logV := log.V(4); logV.Enabled() {
				logV.Info("Selected ReclaimOnly target",
					"leastCommonAncestor", lca.GetName(),
					"targetClusterQueue", klog.KRef("", string(candCQ.GetTargetCq().Name)),
					"targetWorkload", klog.KObj(candWl.Obj))
			}
			return true, yield(&Target{WorkloadInfo: candWl, Reason: kueue.InCohortReclamationReason, WorkloadCq: candCQ.GetTargetCq()})
		}
		return false, true
	}
	// reclaim restarts from the farthest LeastCommonAncestor after every
	// target, as each target lowers the usage of the preemptor's Cohorts
	// and can bring a farther AlmostLCA back within nominal quota.
	reclaim := func() bool {
		for {
			found := false
			for _, lca := range lcas {
				var cont bool
				found, cont = reclaimAtLCA(lca)
				if !cont {
					return false
				}
				if found {
					break
				}
			}
			if !found {
				return true
			}
		}
	}

	if !reclaim() {
		return false
	}
	for _, wl := range own {
		if !yield(&Target{WorkloadInfo: wl, Reason: kueue.InClusterQueueReason, WorkloadCq: preemptorCQ}) {
			return false
		}
		if !reclaim() {
			return false
		}
	}
	return true
}
func noCandidates(preemptionCtx *preemptionCtx, candidates []*workload.Info) bool {
	// TODO(#15893): remove the configurable candidates phase from the Fair Sharing
	// algorithm once ConfigurablePreemption covers Fair Sharing and the two become
	// mutually exclusive.
	//
	// The configurable candidates are only evaluated once the strategies failed, so
	// their emptiness isn't known here; the presence of a rule is enough to keep going.
	return len(candidates) == 0 && (!features.Enabled(features.ConfigurablePreemptions) || !preemptionCtx.configurableEvaluator.HasRules())
}

// iterateWithFirstFsStrategy returns preemption candidates in an order based on
// the first configured FairSharing strategy,
// retryCandidates may be used if rule S2-b is configured.
func iterateWithFirstFsStrategy(
	log logr.Logger,
	preemptionCtx *preemptionCtx,
	candidates []*workload.Info,
	fsStrategy fairsharing.Strategy,
	yield func(*Target) bool,
) (retryCandidates []*workload.Info, cont bool) {
	yield = policy.YieldFromSnapshot(preemptionCtx.snapshot, yield)
	ordering := fairsharing.MakeClusterQueueOrdering(preemptionCtx.preemptorCQ, candidates, preemptionCtx.frsNeedPreemption, log, preemptionCtx.clock)
	var requestedFrs sets.Set[resources.FlavorResource]
	if features.Enabled(features.FairSharingPreemptWithinNominal) {
		requestedFrs = requestedFlavorResources(preemptionCtx)
	}
	for candCQ := range ordering.Iter() {
		if candCQ.InClusterQueuePreemption() {
			candWl := candCQ.PopWorkload()
			if !yield(&Target{WorkloadInfo: candWl, Reason: kueue.InClusterQueueReason, WorkloadCq: candCQ.GetTargetCq()}) {
				return
			}
			continue
		}

		// A nominal claim at the preemptor's AlmostLCA with the target bypasses DRS.
		if requestedFrs != nil && candCQ.PreemptorWithinNominal(requestedFrs) {
			candWl := candCQ.PopWorkload()
			if !yield(&Target{WorkloadInfo: candWl, Reason: kueue.InCohortReclamationReason, WorkloadCq: candCQ.GetTargetCq()}) {
				return
			}
			continue
		}

		preemptorNewShare, targetOldShare := candCQ.ComputeShares()
		if fsStrategyUnsatisfiable(preemptorNewShare, targetOldShare) {
			// No candidate in this ClusterQueue can pass the strategy, so
			// skip the per-candidate simulation. The candidates are still
			// collected for rule S2-b, which recomputes the shares on a
			// snapshot that this loop may have changed in the meantime.
			if logV := log.V(4); logV.Enabled() {
				logV.Info("Skipping FairSharing strategy evaluation, no candidate can pass",
					"preemptorNewShare", schdcache.DRS(preemptorNewShare).PreciseWeightedShareSerialized(),
					"targetClusterQueue", klog.KRef("", string(candCQ.GetTargetCq().Name)),
					"targetOldShare", schdcache.DRS(targetOldShare).PreciseWeightedShareSerialized())
			}
			for candCQ.HasWorkload() {
				retryCandidates = append(retryCandidates, candCQ.PopWorkload())
			}
			continue
		}
		strategyLog := newFsStrategyLog(log, candCQ, preemptorNewShare, targetOldShare)
		for candCQ.HasWorkload() {
			candWl := candCQ.PopWorkload()
			targetNewShare := candCQ.ComputeTargetShareAfterRemoval(candWl.Usage())
			passed := fsStrategy(preemptorNewShare, targetOldShare, targetNewShare)
			strategyLog.record(candWl, targetNewShare, passed)
			if passed {
				if !yield(&Target{WorkloadInfo: candWl, Reason: kueue.InCohortFairSharingReason, WorkloadCq: candCQ.GetTargetCq()}) {
					strategyLog.flush()
					return
				}
				// Might need to pick a different CQ due to changing values.
				break
			} else {
				retryCandidates = append(retryCandidates, candWl)
			}
		}
		strategyLog.flush()
	}
	return retryCandidates, true
}

// iterateWithSecondFsStrategy returns preemption candidates in an order
// based on the Fair Sharing Rule S2-b.
func iterateWithSecondFsStrategy(
	log logr.Logger,
	preemptionCtx *preemptionCtx,
	retryCandidates []*workload.Info,
	yield func(*Target) bool,
) bool {
	yield = policy.YieldFromSnapshot(preemptionCtx.snapshot, yield)
	ordering := fairsharing.MakeClusterQueueOrdering(preemptionCtx.preemptorCQ, retryCandidates, preemptionCtx.frsNeedPreemption, log, preemptionCtx.clock)
	for candCQ := range ordering.Iter() {
		preemptorNewShare, targetOldShare := candCQ.ComputeShares()
		passed := fairsharing.LessThanInitialShare(preemptorNewShare, targetOldShare, fairsharing.TargetNewShare{})
		// Rule S2-b uses the current shares of the two queues.
		candWl := candCQ.PopWorkload()
		if logV := log.V(4); logV.Enabled() {
			logV.Info("Evaluating FairSharing strategy",
				"preemptorNewShare", schdcache.DRS(preemptorNewShare).PreciseWeightedShareSerialized(),
				"targetClusterQueue", klog.KRef("", string(candCQ.GetTargetCq().Name)),
				"targetWorkload", klog.KObj(candWl.Obj),
				"targetOldShare", schdcache.DRS(targetOldShare).PreciseWeightedShareSerialized(),
				"strategyPassed", passed)
		}
		// Due to API validation, we can only reach here if the second strategy is LessThanInitialShare,
		// in which case the last parameter for the strategy function is irrelevant.
		if passed {
			if !yield(&Target{WorkloadInfo: candWl, Reason: kueue.InCohortFairSharingReason, WorkloadCq: candCQ.GetTargetCq()}) {
				return false
			}
			// In the shrink pass the candidate is not evicted: it shrinks, or stays
			// as it is if it cannot shrink. Its ClusterQueue may still be above the
			// preemptor then, so choose the ClusterQueue again, with the shares as
			// they are now. PopWorkload took the candidate off the list, so the
			// loop makes progress.
			if preemptionCtx.shrinkingPlan != nil {
				continue
			}
		}
		// The whole-eviction search offers at most one candidate of a
		// ClusterQueue with this rule.
		ordering.DropQueue(candCQ)
	}
	return true
}
