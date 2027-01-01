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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/log"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/fairsharing"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	"sigs.k8s.io/kueue/pkg/util/logging"
	"sigs.k8s.io/kueue/pkg/util/priority"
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
		targetsInPreemptorCQ := false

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
					"targets", logging.GetObjectReferences(yieldedCandidates),
					"retryCandidates", workload.References(retryCandidates))
			}
			cont = iterateWithSecondFsStrategy(log, preemptionCtx, retryCandidates, yieldWithoutSimulatedUsage)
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
		verify := withVerify(func(targets []*Target) (bool, string) {
			valid, reason := verifyFairSharingTargets(ctx, preemptor, preemptionCtx, targets, fsStrategies)
			if !valid {
				fairTargetsRejected = true
			}
			return valid, reason
		})
		if !yieldStrategy(newPreemptionStrategy(candidatesFor(candidateWls), allowBorrowing, preemptionCtx, verify)) {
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
		yieldStrategy(newPreemptionStrategy(candidatesFor(ownCandidates), allowBorrowing, preemptionCtx, verify))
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
func verifyFairSharingTargets(ctx context.Context, preemptor *Preemptor, preemptionCtx *preemptionCtx, targets []*Target, fsStrategies []fairsharing.Strategy) (bool, string) {
	if !features.Enabled(features.FairSharingVerifyFinalTargets) {
		return true, ""
	}

	revertSimulation := preemptionCtx.preemptorCQ.SimulateUsageAddition(preemptionCtx.workloadUsage)
	defer revertSimulation()

	var requestedFrs sets.Set[resources.FlavorResource]
	if features.Enabled(features.FairSharingPreemptWithinNominal) {
		requestedFrs = requestedFlavorResources(preemptionCtx)
	}

	for _, t := range targets {
		if passed, reason := verifyFairSharingTarget(preemptionCtx, t, fsStrategies, requestedFrs); !passed {
			return false, reason
		}
	}
	if preemptionCtx.skipAncestorInflationCheck {
		return true, ""
	}
	return verifyNoAncestorShareInflationCounterPreemption(ctx, preemptor, preemptionCtx, targets, fsStrategies)
}

var preemptionResourceFormatter = resources.NewResourceFormatter()

type noPreemptionOracle struct{}

func (noPreemptionOracle) SimulatePreemption(
	_ context.Context,
	_ *schdcache.ClusterQueueSnapshot,
	_ workload.Info,
	_ resources.FlavorResource,
	_ resources.Amount,
) (policy.PreemptionPossibility, int) {
	return policy.NoCandidates, 0
}

type ancestorSubtree struct {
	name      string
	almostLCA fairsharing.AlmostLCA
	parentLCA *schdcache.CohortSnapshot
	cq        *schdcache.ClusterQueueSnapshot
	cohort    *schdcache.CohortSnapshot
}

func (a ancestorSubtree) containsCQ(cq *schdcache.ClusterQueueSnapshot) bool {
	if a.cq != nil {
		return cq == a.cq
	}
	for anc := range cq.PathParentToRoot() {
		if anc == a.cohort {
			return true
		}
	}
	return false
}

// verifyNoAncestorShareInflationCounterPreemption rejects a preemption plan whose
// targets all lie inside an ancestor subtree u of preemptorCQ when the plan
// strictly increases u's DominantResourceShare and allows a runnable waiting
// workload in a sibling subtree under parent(u) to immediately counter-preempt u.
func verifyNoAncestorShareInflationCounterPreemption(
	ctx context.Context,
	preemptor *Preemptor,
	preemptionCtx *preemptionCtx,
	targets []*Target,
	strategies []fairsharing.Strategy,
) (bool, string) {
	if preemptionCtx.pendingWorkloads == nil || !preemptionCtx.preemptorCQ.HasParent() {
		return true, ""
	}

	var ancestors []ancestorSubtree
	ancestors = append(ancestors, ancestorSubtree{
		name:      string(preemptionCtx.preemptorCQ.Name),
		almostLCA: preemptionCtx.preemptorCQ,
		parentLCA: preemptionCtx.preemptorCQ.Parent(),
		cq:        preemptionCtx.preemptorCQ,
	})
	for cohort := range preemptionCtx.preemptorCQ.PathParentToRoot() {
		if !cohort.HasParent() {
			break
		}
		ancestors = append(ancestors, ancestorSubtree{
			name:      string(cohort.GetName()),
			almostLCA: cohort,
			parentLCA: cohort.Parent(),
			cohort:    cohort,
		})
	}

	afterDRS := make([]schdcache.DRS, len(ancestors))
	for i, anc := range ancestors {
		afterDRS[i] = anc.almostLCA.DominantResourceShare()
	}

	beforeDRS := computeBeforePreemptionDRS(preemptionCtx, targets, ancestors)

	for i, anc := range ancestors {
		drsCmp := schdcache.CompareDRS(afterDRS[i], beforeDRS[i])
		if !afterDRS[i].IsBorrowing() || drsCmp < 0 {
			continue
		}
		if !allTargetsInSubtree(targets, anc) {
			continue
		}
		if drsCmp == 0 {
			if !replacesBetterEqualShareTarget(preemptionCtx, targets) {
				continue
			}
			if counterWl, counterCQ := findNewlyUnlockedEqualShareCounterPreemptor(ctx, preemptor, preemptionCtx, anc, afterDRS[i], targets, strategies); counterWl != nil {
				reason := fmt.Sprintf(
					"preemption in %s keeps share at %s while worsening equal-share tie-break, allowing waiting workload %s in %s to counter-preempt",
					anc.name,
					afterDRS[i].PreciseWeightedShareSerialized(),
					klog.KObj(counterWl.Obj),
					klog.KRef("", string(counterCQ)),
				)
				return false, reason
			}
			continue
		}
		if counterWl, counterCQ := findCounterPreemptingSiblingWorkload(ctx, preemptor, preemptionCtx, anc, afterDRS[i], strategies); counterWl != nil {
			reason := fmt.Sprintf(
				"preemption inflates share of %s from %s to %s, allowing waiting workload %s in %s to counter-preempt",
				anc.name,
				beforeDRS[i].PreciseWeightedShareSerialized(),
				afterDRS[i].PreciseWeightedShareSerialized(),
				klog.KObj(counterWl.Obj),
				klog.KRef("", string(counterCQ)),
			)
			return false, reason
		}
	}
	return true, ""
}

func replacesBetterEqualShareTarget(pCtx *preemptionCtx, targets []*Target) bool {
	for _, t := range targets {
		if preemptorWinsEqualShareTieBreak(pCtx.log, t.WorkloadInfo.Obj, pCtx.preemptor.Obj, pCtx.workloadOrdering) {
			return true
		}
	}
	return false
}

func findNewlyUnlockedEqualShareCounterPreemptor(
	ctx context.Context,
	preemptor *Preemptor,
	pCtx *preemptionCtx,
	inflated ancestorSubtree,
	inflatedAfterDRS schdcache.DRS,
	targets []*Target,
	strategies []fairsharing.Strategy,
) (*workload.Info, kueue.ClusterQueueReference) {
	counterWl, counterCQ := findCounterPreemptingSiblingWorkload(ctx, preemptor, pCtx, inflated, inflatedAfterDRS, strategies)
	if counterWl == nil {
		return nil, ""
	}
	// When DRS is unchanged, only reject if counterWl wins on equal-share tie-break
	// against the new preemptor where it would not have beaten an evicted target.
	if !preemptorWinsEqualShareTieBreak(pCtx.log, counterWl.Obj, pCtx.preemptor.Obj, pCtx.workloadOrdering) {
		return nil, ""
	}
	for _, t := range targets {
		if !preemptorWinsEqualShareTieBreak(pCtx.log, counterWl.Obj, t.WorkloadInfo.Obj, pCtx.workloadOrdering) {
			return counterWl, counterCQ
		}
	}
	return nil, ""
}

func unwindReverts(reverts []func()) {
	for _, revert := range slices.Backward(reverts) {
		revert()
	}
}

func computeBeforePreemptionDRS(
	preemptionCtx *preemptionCtx,
	targets []*Target,
	ancestors []ancestorSubtree,
) []schdcache.DRS {
	reverts := make([]func(), 0, len(targets)+1)
	reverts = append(reverts, preemptionCtx.preemptorCQ.SimulateUsageRemoval(preemptionCtx.workloadUsage))
	for _, t := range targets {
		reverts = append(reverts, t.WorkloadCq.SimulateUsageAddition(t.PreemptedUsage()))
	}
	before := make([]schdcache.DRS, len(ancestors))
	for i, anc := range ancestors {
		before[i] = anc.almostLCA.DominantResourceShare()
	}
	unwindReverts(reverts)
	return before
}

func allTargetsInSubtree(targets []*Target, anc ancestorSubtree) bool {
	for _, t := range targets {
		if !anc.containsCQ(t.WorkloadCq) {
			return false
		}
	}
	return true
}

func findStrongerWaitingSiblingForFit(
	ctx context.Context,
	preemptor *Preemptor,
	pCtx *preemptionCtx,
	inflated ancestorSubtree,
	inflatedAfterDRS schdcache.DRS,
	strategies []fairsharing.Strategy,
) (*workload.Info, kueue.ClusterQueueReference) {
	if wl, cq := findCounterPreemptingSiblingWorkload(ctx, preemptor, pCtx, inflated, inflatedAfterDRS, strategies); wl != nil {
		return wl, cq
	}
	lca := inflated.parentLCA
	for _, childCQ := range lca.ChildCQs() {
		if childCQ == inflated.cq {
			continue
		}
		if wl := findEqualShareTieBreakWinnerInSubtree(ctx, pCtx, inflatedAfterDRS, childCQ, []*schdcache.ClusterQueueSnapshot{childCQ}); wl != nil {
			return wl, childCQ.Name
		}
	}
	for _, childCohort := range lca.ChildCohorts() {
		if childCohort == inflated.cohort {
			continue
		}
		for _, leafCQ := range childCohort.SubtreeClusterQueues() {
			if wl := findEqualShareTieBreakWinnerInSubtree(ctx, pCtx, inflatedAfterDRS, childCohort, []*schdcache.ClusterQueueSnapshot{leafCQ}); wl != nil {
				return wl, leafCQ.Name
			}
		}
	}
	return nil, ""
}

func findEqualShareTieBreakWinnerInSubtree(
	ctx context.Context,
	pCtx *preemptionCtx,
	inflatedAfterDRS schdcache.DRS,
	siblingAlmostLCA fairsharing.AlmostLCA,
	leafCQs []*schdcache.ClusterQueueSnapshot,
) *workload.Info {
	for _, siblingCQ := range leafCQs {
		if pCtx.snapshot.InactiveClusterQueueSets.Has(siblingCQ.Name) {
			continue
		}
		pending, queueingStrategy := pCtx.pendingWorkloads(siblingCQ.Name)
		for _, candWl := range pending {
			if candWl == nil || candWl.Obj == nil {
				continue
			}
			if siblingCQ.Workloads[workload.Key(candWl.Obj)] != nil || workload.HasQuotaReservation(candWl.Obj) {
				continue
			}
			if workload.HasRetryChecks(candWl.Obj) || workload.HasRejectedChecks(candWl.Obj) {
				continue
			}
			if pCtx.client != nil {
				if err := workload.ValidateAdmissibility(ctx, pCtx.client, candWl, siblingCQ.NamespaceSelector); err != nil {
					continue
				}
			}
			if !preemptorWinsEqualShareTieBreak(pCtx.log, candWl.Obj, pCtx.preemptor.Obj, pCtx.workloadOrdering) {
				if queueingStrategy == kueue.StrictFIFO {
					break
				}
				continue
			}
			if tryEqualShareTieBreakWithCounts(ctx, pCtx, inflatedAfterDRS, siblingAlmostLCA, siblingCQ, candWl, nil) {
				return candWl
			}
			if workload.MinCountsUsable(candWl.Obj) {
				reducer := flavorassigner.NewOrderedPodSetReducer(candWl.Obj.Spec.PodSets, func(nextCounts workload.PodSetsCounts) bool {
					return tryEqualShareTieBreakWithCounts(ctx, pCtx, inflatedAfterDRS, siblingAlmostLCA, siblingCQ, candWl, nextCounts)
				})
				if _, found := reducer.Reduce(false); found {
					return candWl
				}
			}
			if queueingStrategy == kueue.StrictFIFO {
				break
			}
		}
	}
	return nil
}

func tryEqualShareTieBreakWithCounts(
	ctx context.Context,
	pCtx *preemptionCtx,
	inflatedAfterDRS schdcache.DRS,
	siblingAlmostLCA fairsharing.AlmostLCA,
	siblingCQ *schdcache.ClusterQueueSnapshot,
	candWl *workload.Info,
	counts workload.PodSetsCounts,
) bool {
	// If candWl fits alongside pCtx.preemptor at these counts, they do not conflict.
	if concurrent := assignWithoutPreemption(ctx, pCtx, candWl, siblingCQ, counts); concurrent.RepresentativeMode() == flavorassigner.Fit {
		return false
	}
	revertPreemptor := pCtx.preemptorCQ.SimulateUsageRemoval(pCtx.workloadUsage)
	candAssignment := assignWithoutPreemption(ctx, pCtx, candWl, siblingCQ, counts)
	revertPreemptor()
	if candAssignment.RepresentativeMode() != flavorassigner.Fit {
		return false
	}
	revertCand := siblingCQ.SimulateUsageAddition(candAssignment.Usage)
	siblingDRS := siblingAlmostLCA.DominantResourceShare()
	revertCand()
	return schdcache.CompareDRS(siblingDRS, inflatedAfterDRS) <= 0
}

func findCounterPreemptingSiblingWorkload(
	ctx context.Context,
	preemptor *Preemptor,
	preemptionCtx *preemptionCtx,
	inflated ancestorSubtree,
	inflatedAfterDRS schdcache.DRS,
	strategies []fairsharing.Strategy,
) (*workload.Info, kueue.ClusterQueueReference) {
	lca := inflated.parentLCA
	for _, childCQ := range lca.ChildCQs() {
		if childCQ == inflated.cq {
			continue
		}
		if wl := checkSiblingSubtreeForCounterPreemption(ctx, preemptor, preemptionCtx, inflated, inflatedAfterDRS, []*schdcache.ClusterQueueSnapshot{childCQ}, strategies); wl != nil {
			return wl, childCQ.Name
		}
	}
	for _, childCohort := range lca.ChildCohorts() {
		if childCohort == inflated.cohort {
			continue
		}
		for _, leafCQ := range childCohort.SubtreeClusterQueues() {
			if wl := checkSiblingSubtreeForCounterPreemption(ctx, preemptor, preemptionCtx, inflated, inflatedAfterDRS, []*schdcache.ClusterQueueSnapshot{leafCQ}, strategies); wl != nil {
				return wl, leafCQ.Name
			}
		}
	}
	return nil, ""
}

func checkSiblingSubtreeForCounterPreemption(
	ctx context.Context,
	preemptor *Preemptor,
	preemptionCtx *preemptionCtx,
	inflated ancestorSubtree,
	inflatedAfterDRS schdcache.DRS,
	leafCQs []*schdcache.ClusterQueueSnapshot,
	strategies []fairsharing.Strategy,
) *workload.Info {
	for _, siblingCQ := range leafCQs {
		if siblingCQ.Preemption.ReclaimWithinCohort == kueue.PreemptionPolicyNever {
			continue
		}
		if preemptionCtx.snapshot.InactiveClusterQueueSets.Has(siblingCQ.Name) {
			continue
		}
		pending, queueingStrategy := preemptionCtx.pendingWorkloads(siblingCQ.Name)
		for _, candWl := range pending {
			if candWl == nil || candWl.Obj == nil {
				continue
			}
			if siblingCQ.Workloads[workload.Key(candWl.Obj)] != nil || workload.HasQuotaReservation(candWl.Obj) {
				continue
			}
			if workload.HasRetryChecks(candWl.Obj) || workload.HasRejectedChecks(candWl.Obj) {
				continue
			}
			if preemptionCtx.client != nil {
				if err := workload.ValidateAdmissibility(ctx, preemptionCtx.client, candWl, siblingCQ.NamespaceSelector); err != nil {
					continue
				}
			}
			if siblingWorkloadWouldCounterPreempt(ctx, preemptor, preemptionCtx, inflated, inflatedAfterDRS, siblingCQ, candWl, strategies) {
				return candWl
			}
			if queueingStrategy == kueue.StrictFIFO {
				break
			}
		}
	}
	return nil
}

func assignWithoutPreemption(
	ctx context.Context,
	preemptionCtx *preemptionCtx,
	wl *workload.Info,
	cq *schdcache.ClusterQueueSnapshot,
	counts workload.PodSetsCounts,
) flavorassigner.Assignment {
	quotaStrategy := preemptionCtx.quotaCheckStrategy
	if quotaStrategy == "" {
		quotaStrategy = config.QuotaCheckBlockUndeclared
	}
	formatter := preemptionCtx.resourceFormatter
	if formatter == nil {
		formatter = preemptionResourceFormatter
	}
	fa := flavorassigner.New(
		wl,
		cq,
		preemptionCtx.snapshot.ResourceFlavors,
		true,
		noPreemptionOracle{},
		nil,
		quotaStrategy,
		formatter,
		0,
	)
	return fa.AssignFlavors(ctx, preemptionCtx.log, counts)
}

// isEqualShareNoDrop reports whether preempting the target leaves the target's
// DRS unchanged and equal to the preemptor's new DRS (e.g. contention on a
// non-dominant resource). Without a deterministic tie-breaker, LessThanOrEqualToFinalShare
// would permit reciprocal preemptions between the two workloads.
func isEqualShareNoDrop(
	preemptorNew fairsharing.PreemptorNewShare,
	targetOld fairsharing.TargetOldShare,
	targetNew fairsharing.TargetNewShare,
) bool {
	return schdcache.CompareDRS(schdcache.DRS(targetNew), schdcache.DRS(targetOld)) == 0 &&
		schdcache.CompareDRS(schdcache.DRS(preemptorNew), schdcache.DRS(targetNew)) == 0
}

// preemptorWinsEqualShareTieBreak defines a strict total order consistent with
// fairSharingIterator's admission tie-breaking (priority when enabled, then
// FIFO queue-order timestamp, then workload key).
func preemptorWinsEqualShareTieBreak(log logr.Logger, preemptor, target *kueue.Workload, wo workload.Ordering) bool {
	if features.Enabled(features.PrioritySortingWithinCohort) {
		p1 := priority.EffectivePriority(log, preemptor)
		p2 := priority.EffectivePriority(log, target)
		if p1 != p2 {
			return p1 > p2
		}
	}
	t1 := wo.GetQueueOrderTimestamp(preemptor)
	t2 := wo.GetQueueOrderTimestamp(target)
	if !t1.Equal(t2) {
		return t1.Before(t2)
	}
	return workload.Key(preemptor) < workload.Key(target)
}

func simulatedAdmittedPreemptor(pCtx *preemptionCtx) *workload.Info {
	sim := pCtx.preemptor
	sim.ClusterQueue = pCtx.preemptorCQ.Name
	totalReqs := make([]workload.PodSetResources, 0, len(pCtx.preemptor.TotalRequests))
	for _, ps := range pCtx.preemptor.TotalRequests {
		psAssignment := pCtx.assignment.PodSetAssignmentByName(ps.Name)
		if psAssignment == nil {
			continue
		}
		psCopy := *ps.ScaledTo(psAssignment.Count)
		flavors := make(map[corev1.ResourceName]kueue.ResourceFlavorReference, len(psAssignment.Flavors))
		for res, fa := range psAssignment.Flavors {
			flavors[res] = fa.Name
		}
		psCopy.Flavors = flavors
		if psAssignment.Flavors[corev1.ResourcePods] != nil && psAssignment.Count > 0 {
			if psCopy.Requests == nil {
				psCopy.Requests = resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
					corev1.ResourcePods: int64(psAssignment.Count),
				})
			} else {
				psCopy.Requests = psCopy.Requests.Clone()
				psCopy.Requests.Set(corev1.ResourcePods, resources.NewAmount(int64(psAssignment.Count)))
			}
		}
		totalReqs = append(totalReqs, psCopy)
	}
	sim.TotalRequests = totalReqs
	return &sim
}

func anyTargetInSubtree(targets []*Target, anc ancestorSubtree) bool {
	for _, t := range targets {
		if anc.containsCQ(t.WorkloadCq) {
			return true
		}
	}
	return false
}

func siblingWorkloadWouldCounterPreempt(
	ctx context.Context,
	preemptor *Preemptor,
	pCtx *preemptionCtx,
	inflated ancestorSubtree,
	inflatedAfterDRS schdcache.DRS,
	siblingCQ *schdcache.ClusterQueueSnapshot,
	candWl *workload.Info,
	strategies []fairsharing.Strategy,
) bool {
	// If candWl already fits alongside the inflated subtree without evicting anything,
	// it will admit concurrently rather than counter-preempt.
	if concurrent := assignWithoutPreemption(ctx, pCtx, candWl, siblingCQ, nil); concurrent.RepresentativeMode() == flavorassigner.Fit {
		return false
	}

	// Temporarily expose the incoming preemptor as an admitted workload in preemptorCQ
	// (its usage is already added in the snapshot) so the standard deterministic
	// fair-sharing candidate selection and per-target verification evaluate it directly.
	// If this workload is replacing an existing workload slice, temporarily hide the
	// predecessor from the simulated workload map while preserving the delta-based
	// quota accounting already applied to preemptorCQ.
	if pCtx.replacedWorkload != nil {
		replacedKey := workload.Key(pCtx.replacedWorkload.Obj)
		if prev, ok := pCtx.preemptorCQ.Workloads[replacedKey]; ok {
			delete(pCtx.preemptorCQ.Workloads, replacedKey)
			defer func() {
				pCtx.preemptorCQ.Workloads[replacedKey] = prev
			}()
		}
	}
	simPreemptor := simulatedAdmittedPreemptor(pCtx)
	preemptorKey := workload.Key(simPreemptor.Obj)
	_, alreadyInCQ := pCtx.preemptorCQ.Workloads[preemptorKey]
	if !alreadyInCQ {
		pCtx.preemptorCQ.Workloads[preemptorKey] = simPreemptor
		defer delete(pCtx.preemptorCQ.Workloads, preemptorKey)
	}

	if tryCounterPreemptionWithCounts(ctx, preemptor, pCtx, inflated, inflatedAfterDRS, siblingCQ, candWl, strategies, nil) {
		return true
	}

	if workload.MinCountsUsable(candWl.Obj) {
		reducer := flavorassigner.NewOrderedPodSetReducer(candWl.Obj.Spec.PodSets, func(nextCounts workload.PodSetsCounts) bool {
			return tryCounterPreemptionWithCounts(ctx, preemptor, pCtx, inflated, inflatedAfterDRS, siblingCQ, candWl, strategies, nextCounts)
		})
		if _, found := reducer.Reduce(false); found {
			return true
		}
	}
	return false
}

func tryCounterPreemptionWithCounts(
	ctx context.Context,
	preemptor *Preemptor,
	pCtx *preemptionCtx,
	inflated ancestorSubtree,
	inflatedAfterDRS schdcache.DRS,
	siblingCQ *schdcache.ClusterQueueSnapshot,
	candWl *workload.Info,
	strategies []fairsharing.Strategy,
	counts workload.PodSetsCounts,
) bool {
	// Simulate removing all policy-eligible workloads across the cohort tree
	// (not only inside inflated) so multi-queue victim combinations are discovered.
	reclaimPolicy := siblingCQ.Preemption.ReclaimWithinCohort
	withinPolicy := siblingCQ.Preemption.WithinClusterQueue
	var evictReverts []func()
	for _, cohortCQ := range siblingCQ.Parent().Root().SubtreeClusterQueues() {
		pol := reclaimPolicy
		if cohortCQ == siblingCQ {
			pol = withinPolicy
		}
		if pol == kueue.PreemptionPolicyNever {
			continue
		}
		for _, w := range cohortCQ.Workloads {
			if policy.SatisfiesPreemptionPolicy(pCtx.log, candWl.Obj, w.Obj, pCtx.workloadOrdering, pol) {
				evictReverts = append(evictReverts, cohortCQ.SimulateUsageRemoval(w.Usage()))
			}
		}
	}
	candAssignment := assignWithoutPreemption(ctx, pCtx, candWl, siblingCQ, counts)
	unwindReverts(evictReverts)

	if candAssignment.RepresentativeMode() != flavorassigner.Fit {
		return false
	}
	if !inflatedAfterDRS.IsBorrowingOn(candAssignment.Usage.Quota.Assigned) {
		return false
	}

	frsNeedPreemption := sets.New[resources.FlavorResource]()
	for fr, q := range candAssignment.Usage.Quota.Assigned {
		if q.Cmp(siblingCQ.Available(fr)) > 0 {
			frsNeedPreemption.Insert(fr)
		}
	}
	if len(frsNeedPreemption) == 0 {
		return false
	}

	candCopy := *candWl
	candCopy.ClusterQueue = siblingCQ.Name
	counterCtx := preemptor.buildContext(ctx, candCopy, candAssignment, pCtx.snapshot, WithNodeFeasibilityEvaluator(pCtx.nodeFeasibilityEvaluator))
	counterCtx.frsNeedPreemption = frsNeedPreemption
	counterCtx.skipAncestorInflationCheck = true

	counterTargets := preemptor.getTargets(ctx, fairPreemptionStrategy(ctx, preemptor, counterCtx, strategies))
	return anyTargetInSubtree(counterTargets, inflated)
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
) (bool, string) {
	if t.Reason == kueue.InClusterQueueReason ||
		t.Reason == kueue.ConfigurablePreemptionReason ||
		(t.Reason == kueue.InCohortReclamationReason && requestedFrs != nil &&
			fairsharing.PreemptorWithinNominal(preemptionCtx.preemptorCQ, t.WorkloadCq, requestedFrs)) {
		return true, ""
	}

	preemptorNode, targetNode := fairsharing.AlmostLCAs(preemptionCtx.preemptorCQ, t.WorkloadCq)
	preemptorShare := fairsharing.PreemptorNewShare(preemptorNode.DominantResourceShare())
	newShare := fairsharing.TargetNewShare(targetNode.DominantResourceShare())

	revert := t.WorkloadCq.SimulateUsageAddition(t.PreemptedUsage())
	oldShare := fairsharing.TargetOldShare(targetNode.DominantResourceShare())
	revert()

	for _, strategy := range strategies {
		if strategy(preemptorShare, oldShare, newShare) {
			if isEqualShareNoDrop(preemptorShare, oldShare, newShare) &&
				!preemptorWinsEqualShareTieBreak(preemptionCtx.log, preemptionCtx.preemptor.Obj, t.WorkloadInfo.Obj, preemptionCtx.workloadOrdering) {
				continue
			}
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
			if passed && isEqualShareNoDrop(preemptorNewShare, targetOldShare, targetNewShare) &&
				!preemptorWinsEqualShareTieBreak(log, preemptionCtx.preemptor.Obj, candWl.Obj, preemptionCtx.workloadOrdering) {
				passed = false
			}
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
