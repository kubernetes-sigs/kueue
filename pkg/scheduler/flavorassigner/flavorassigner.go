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

package flavorassigner

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/klog/v2"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/classical"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	utilmaps "sigs.k8s.io/kueue/pkg/util/maps"
	"sigs.k8s.io/kueue/pkg/util/orderedgroups"
	"sigs.k8s.io/kueue/pkg/util/podset"
	"sigs.k8s.io/kueue/pkg/util/resourcegroups"
	utiltaints "sigs.k8s.io/kueue/pkg/util/taints"
	"sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
)

func IgnoreUndeclaredResources(quotaCheckStrategy configapi.QuotaCheckStrategy) bool {
	return features.Enabled(features.QuotaCheckStrategy) && quotaCheckStrategy == configapi.QuotaCheckIgnoreUndeclared
}

func mostSevereReason(a, b string) string {
	if reasonSeverity(a) >= reasonSeverity(b) {
		return a
	}
	return b
}

const (
	reasonSeverityNone int = iota
	reasonSeveritySimulationFailed
	reasonSeverityTopologyPlacementFailed
	reasonSeverityWaitingForQuota
	reasonSeverityExceedsMaxQuota
	reasonSeverityUnrecordableResourceUsage
	reasonSeverityNoMatchingFlavor
)

func reasonSeverity(reason string) int {
	switch reason {
	case kueue.WorkloadQuotaReservedReasonNoMatchingFlavor:
		return reasonSeverityNoMatchingFlavor
	case kueue.WorkloadQuotaReservedReasonExceedsMaxQuota:
		return reasonSeverityExceedsMaxQuota
	case kueue.WorkloadQuotaReservedReasonUnrecordableResourceUsage:
		return reasonSeverityUnrecordableResourceUsage
	case kueue.WorkloadQuotaReservedReasonWaitingForQuota:
		return reasonSeverityWaitingForQuota
	case kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed:
		return reasonSeverityTopologyPlacementFailed
	case kueue.WorkloadQuotaReservedReasonSimulationFailed:
		return reasonSeveritySimulationFailed
	default:
		return reasonSeverityNone
	}
}

// borrowingLevel represents how locally the quota can be sourced. 0
// indicates that quota is available within the ClusterQueue, while
// progressively higher numbers indicate capacity comes from a more
// distant cohort.  Please note that while this number is
// monotonically increasing, it is not necessarily sequential.
type borrowingLevel int

// betterThan indicates that Flavor represented by b has NominalQuota
// available more locally than the flavor represented by other.
func (b borrowingLevel) betterThan(other borrowingLevel) bool {
	return b < other
}

// optimal indicates that capacity is available at the ClusterQueue
// level, i.e. no borrowing.
func (b borrowingLevel) optimal() bool {
	return b == 0
}

// granularMode is the FlavorAssignmentMode internal to
// FlavorAssigner, which lets us distinguish priority based
// preemption, reclamation within Cohort and borrowing.
type granularMode struct {
	preemptionMode preemptionMode
	borrowingLevel borrowingLevel
}

func worstGranularMode() granularMode {
	return granularMode{preemptionMode: noFit, borrowingLevel: math.MaxInt}
}

func bestGranularMode() granularMode {
	return granularMode{preemptionMode: fit, borrowingLevel: 0}
}

type preemptionMode int

const (
	noFit preemptionMode = iota
	// noPreemptionCandidates indicates that admission is possible with
	// preemption, but simulation found no preemption targets.
	noPreemptionCandidates
	preempt
	reclaim
	fit
)

type tasMode struct {
	PreemptionMode preemptionMode
	Reasons        []string
}

type tasFlavorKey struct {
	GroupKey tas.PodSetGroupKey
	Flavor   kueue.ResourceFlavorReference
}

// TASFlavorModes tracks TAS mode downgrades keyed by PodSet group and flavor name.
type TASFlavorModes map[tasFlavorKey]tasMode

func (m TASFlavorModes) modeForGroup(groupKey tas.PodSetGroupKey, flavor kueue.ResourceFlavorReference) (tasMode, bool) {
	if m == nil {
		return tasMode{}, false
	}
	mode, ok := m[tasFlavorKey{GroupKey: groupKey, Flavor: flavor}]
	return mode, ok
}

// isPreferred returns true if mode a is better than b according to the selected policy
func isPreferred(a, b granularMode, fungibilityConfig kueue.FlavorFungibility) bool {
	if a.preemptionMode == noFit {
		return false
	}
	if b.preemptionMode == noFit {
		return true
	}

	// A flavor without preemption candidates cannot be admitted in this
	// scheduling attempt. Rank it below viable modes before applying the
	// configured fungibility preference, while retaining noFit as the worst mode.
	aHasNoCandidates := a.preemptionMode == noPreemptionCandidates
	bHasNoCandidates := b.preemptionMode == noPreemptionCandidates
	if aHasNoCandidates != bHasNoCandidates {
		return !aHasNoCandidates
	}

	borrowingOverPreemption := func() bool {
		if a.preemptionMode != b.preemptionMode {
			return a.preemptionMode > b.preemptionMode
		}
		return a.borrowingLevel.betterThan(b.borrowingLevel)
	}
	preemptionOverBorrowing := func() bool {
		if a.borrowingLevel != b.borrowingLevel {
			return a.borrowingLevel.betterThan(b.borrowingLevel)
		}
		return a.preemptionMode > b.preemptionMode
	}

	if fungibilityConfig.Preference != nil {
		switch *fungibilityConfig.Preference {
		case kueue.BorrowingOverPreemption:
			return borrowingOverPreemption()
		case kueue.PreemptionOverBorrowing:
			return preemptionOverBorrowing()
		}
	}

	return borrowingOverPreemption()
}

func fromPreemptionPossibility(preemptionPossibility policy.PreemptionPossibility) preemptionMode {
	switch preemptionPossibility {
	case policy.NoCandidates:
		return noPreemptionCandidates
	case policy.Preempt:
		return preempt
	case policy.Reclaim:
		return reclaim
	}
	panic(fmt.Sprintf("illegal PreemptionPossibility: %d", preemptionPossibility))
}

func (mode preemptionMode) preemptionPossibility() *policy.PreemptionPossibility {
	switch mode {
	case noPreemptionCandidates:
		return new(policy.NoCandidates)
	case preempt:
		return new(policy.Preempt)
	case reclaim:
		return new(policy.Reclaim)
	case fit, noFit:
		return nil
	default:
		panic(fmt.Sprintf("illegal preemptionMode: %d", mode))
	}
}

func (mode preemptionMode) flavorAssignmentMode() FlavorAssignmentMode {
	switch mode {
	case noFit:
		return NoFit
	case noPreemptionCandidates:
		return Preempt
	case preempt:
		return Preempt
	case reclaim:
		return Preempt
	case fit:
		return Fit
	default:
		panic(fmt.Sprintf("illegal granularMode: %d", mode))
	}
}

// isPreemptMode indicates a mode where preemption targets were found.
func (mode granularMode) isPreemptMode() bool {
	return mode.preemptionMode == preempt || mode.preemptionMode == reclaim
}

type preemptionOracle interface {
	SimulatePreemption(
		ctx context.Context,
		cq *schdcache.ClusterQueueSnapshot,
		wl workload.Info,
		fr resources.FlavorResource,
		quantity resources.Amount,
	) (policy.PreemptionPossibility, int)
}

type FlavorAssigner struct {
	wl                *workload.Info
	cq                *schdcache.ClusterQueueSnapshot
	resourceFlavors   map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor
	enableFairSharing bool
	oracle            preemptionOracle

	// replaceWorkloadSlice identifies the workload slice that will be replaced by this workload.
	// It must be considered during flavor computation and included in the preemption targets.
	//
	// Note: This value may be nil in the following cases:
	//   - Workload slicing is not enabled (either globally or for this specific workload).
	//   - The current workload does not represent a scale-up slice.
	// In these scenarios, flavor assignment proceeds as in the original flow—i.e., as for regular,
	// non-sliced workloads.
	replaceWorkloadSlice *workload.Info
	quotaCheckStrategy   configapi.QuotaCheckStrategy
	resourceFormatter    *resources.ResourceFormatter

	// schedulingCycle is the cycle this assignment is being computed in. It is recorded
	// on the assignment so that a later cycle can tell how old the assignment is.
	schedulingCycle int64
}

func New(
	wl *workload.Info,
	cq *schdcache.ClusterQueueSnapshot,
	resourceFlavors map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor,
	enableFairSharing bool,
	oracle preemptionOracle,
	preemptWorkloadSlice *workload.Info,
	quotaCheckStrategy configapi.QuotaCheckStrategy,
	resourceFormatter *resources.ResourceFormatter,
	schedulingCycle int64,
) *FlavorAssigner {
	return &FlavorAssigner{
		wl:                   wl,
		cq:                   cq,
		resourceFlavors:      resourceFlavors,
		enableFairSharing:    enableFairSharing,
		oracle:               oracle,
		replaceWorkloadSlice: preemptWorkloadSlice,
		quotaCheckStrategy:   quotaCheckStrategy,
		resourceFormatter:    resourceFormatter,
		schedulingCycle:      schedulingCycle,
	}
}

type indexedPodSet struct {
	originalIndex    int
	podSet           *workload.PodSetResources
	podSetAssignment *PodSetAssignment
}

// AssignFlavors assigns flavors to the Workload's PodSets. A PodSet present in counts is
// scaled to that count; one that is not keeps its current count.
func (a *FlavorAssigner) AssignFlavors(
	ctx context.Context,
	log logr.Logger,
	counts workload.PodSetsCounts,
) Assignment {
	return a.AssignFlavorsWithTASModes(ctx, log, counts, nil)
}

// AssignFlavorsWithTASModes performs quota-based flavor selection, applying any TAS
// mode downgrades in tasModes to allow TryNextFlavor fallback.
func (a *FlavorAssigner) AssignFlavorsWithTASModes(
	ctx context.Context,
	log logr.Logger,
	counts workload.PodSetsCounts,
	tasModes TASFlavorModes,
) Assignment {
	requests := a.scaledRequests(counts)
	assignment := a.newAssignment(len(requests))
	groupedRequests := a.groupPodSets(requests)

	// The probe needs the earlier PodSets' full requests. Quota usage may only
	// contain replacement deltas, including negative values for shrinking PodSets.
	assignedRequests := make(resources.FlavorResourceQuantities)
	unvisitedShrinkingUsage := a.shrinkingQuotaDeltas(groupedRequests)
	quotaMode := Fit
	for _, podSets := range groupedRequests.InOrder {
		for fr, delta := range a.groupShrinkingQuotaDeltas(podSets) {
			unvisitedShrinkingUsage[fr] = unvisitedShrinkingUsage[fr].Sub(delta)
		}
		quotaUsage := withShrinkingUsage(assignment.Usage.Quota.Assigned, unvisitedShrinkingUsage)

		groupFlavors, groupStatus, consideredFlavors, groupQuotaMode := a.assignGroupFlavors(ctx, log, &assignment, podSets, quotaUsage, assignedRequests, tasModes)
		quotaMode = min(quotaMode, groupQuotaMode)

		// The quota check kept this total exactly. resourceUsage is a Quantity,
		// which cannot hold it, so writing the cap would make the cache account
		// for less than was admitted. An even Pod count then fails the workload
		// webhook, and the scheduler would retry the same admission.
		// The flavor that fit is still recorded as Fit. ResolveNoFitReason skips
		// those attempts, so a worse NoFit attempt in the same resource group
		// would replace UnrecordableResourceUsage on the Workload.
		if status := unrecordableUsage(podSets, groupFlavors, a.resourceFormatter); status != nil {
			downgradeUnrecordableFlavorAttempts(consideredFlavors, podSets, groupFlavors, a.resourceFormatter, status)
			groupFlavors = nil
			groupStatus = *status
		}

		finalConsidered := finalizeFlavorAssignmentAttempts(consideredFlavors)
		if a.recordGroupAssignment(log, &assignment, podSets, groupFlavors, groupStatus, finalConsidered, assignedRequests) {
			if assignment.RepresentativeMode() == NoFit {
				quotaMode = NoFit
			}
			assignment.quotaMode = &quotaMode
			if assignment.RepresentativeMode() == Preempt && quotaMode == Fit {
				assignment.RecordPreemptionReason(kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed)
			}
			a.resolveNoFitReason(&assignment)
			return assignment
		}
	}
	assignment.quotaMode = &quotaMode
	if assignment.RepresentativeMode() == Preempt && quotaMode == Fit {
		// Quota fit for all PodSets, so preemption is required solely due to
		// TAS mode downgrades recorded in tasModes.
		assignment.RecordPreemptionReason(kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed)
	}
	if assignment.RepresentativeMode() == NoFit {
		a.resolveNoFitReason(&assignment)
	}
	return assignment
}

// resolveNoFitReason records why the Workload did not fit, when observability is enabled.
func (a *FlavorAssigner) resolveNoFitReason(assignment *Assignment) {
	if features.Enabled(features.UnadmittedWorkloadsObservability) {
		assignment.ResolveNoFitReason(a.cq)
	}
}

// scaledRequests returns a copy of the Workload's PodSet requests, scaled to the
// count given in counts for the PodSets present there.
func (a *FlavorAssigner) scaledRequests(counts workload.PodSetsCounts) []workload.PodSetResources {
	requests := make([]workload.PodSetResources, len(a.wl.TotalRequests))
	for i, ps := range a.wl.TotalRequests {
		if c, ok := counts[ps.Name]; ok {
			requests[i] = *ps.ScaledTo(c)
			continue
		}
		requests[i] = ps
		if ps.Requests != nil {
			requests[i].Requests = ps.Requests.Clone()
		}
	}
	return requests
}

func (a *FlavorAssigner) newAssignment(podSetsCount int) Assignment {
	return Assignment{
		PodSets:            make([]PodSetAssignment, 0, podSetsCount),
		quotaCheckStrategy: a.quotaCheckStrategy,
		Usage: workload.Usage{
			Quota: workload.ResourceUsage{
				Assigned:   make(resources.FlavorResourceQuantities),
				Unassigned: make(resources.MapRequests),
			},
		},
		FlavorScanState: workload.NewFlavorScanState(
			podSetsCount,
			a.cq.AllocatableResourceGeneration,
			a.schedulingCycle,
			a.wl.SchedulingHash,
		),
		replaceWorkloadSlice: a.replaceWorkloadSlice,
	}
}

// groupPodSets groups the PodSets by their TAS group key, preserving the order of first appearance.
func (a *FlavorAssigner) groupPodSets(requests []workload.PodSetResources) *orderedgroups.OrderedGroups[tas.PodSetGroupKey, indexedPodSet] {
	// Second-pass requests follow admission order, while flavor scan state follows
	// spec order. Use the request's spec index for the lookups below.
	specIndexes := podset.SpecIndexes(a.wl.Obj.Spec.PodSets, a.wl.TotalRequests,
		func(ps *workload.PodSetResources) kueue.PodSetReference { return ps.Name })
	for i := range specIndexes {
		if specIndexes[i] == -1 {
			specIndexes[i] = i
		}
	}

	groupedRequests := orderedgroups.NewOrderedGroups[tas.PodSetGroupKey, indexedPodSet]()
	for i, podSet := range requests {
		psAssignment := a.newPodSetAssignment(i, &podSet)

		psIdx := specIndexes[i]
		groupKey := tas.GroupKeyForPodSet(&a.wl.Obj.Spec.PodSets[psIdx])

		groupedRequests.Insert(groupKey, indexedPodSet{originalIndex: psIdx, podSet: &podSet, podSetAssignment: &psAssignment})
	}
	return groupedRequests
}

// newPodSetAssignment builds the initial assignment of the i-th PodSet. It adds
// the Pods resource to podSet's requests when the ClusterQueue manages it.
func (a *FlavorAssigner) newPodSetAssignment(i int, podSet *workload.PodSetResources) PodSetAssignment {
	if a.cq.RGByResource(corev1.ResourcePods) != nil {
		if podSet.Requests != nil {
			podSet.Requests.Set(corev1.ResourcePods, resources.NewAmount(int64(podSet.Count)))
		} else {
			podSet.Requests = resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourcePods: int64(podSet.Count)})
		}
	}

	flavorsLen := 0
	var resList corev1.ResourceList
	if podSet.Requests != nil {
		flavorsLen = podSet.Requests.Len()
		resList = podSet.Requests.ToResourceList(a.resourceFormatter)
	}

	psAssignment := PodSetAssignment{
		Name:     podSet.Name,
		Flavors:  make(ResourceAssignment, flavorsLen),
		Requests: resList,
		Count:    podSet.Count,
	}

	if features.Enabled(features.TopologyAwareScheduling) {
		// Respect preexisting assignments. The PodSet assignments may be
		// already set if this is the second pass of scheduler.
		for resName, fName := range podSet.Flavors {
			psAssignment.Flavors[resName] = &FlavorAssignment{
				Name: fName,
				Mode: Fit,
			}
		}
		if podSet.DelayedTopologyRequest != nil {
			psAssignment.DelayedTopologyRequest = new(*podSet.DelayedTopologyRequest)
		}
		if podSet.TopologyRequest != nil {
			psAssignment.TopologyAssignment = tas.InternalFrom(a.wl.Obj.Status.Admission.PodSetAssignments[i].TopologyAssignment)
		}
	}
	return psAssignment
}

// shrinkingQuotaDeltas sums the quota freed by all shrinking PodSet groups, so that
// growing PodSet groups evaluated earlier in Spec.PodSets order can use the released quota.
func (a *FlavorAssigner) shrinkingQuotaDeltas(groupedRequests *orderedgroups.OrderedGroups[tas.PodSetGroupKey, indexedPodSet]) resources.FlavorResourceQuantities {
	unvisitedShrinkingUsage := make(resources.FlavorResourceQuantities)
	for _, podSets := range groupedRequests.InOrder {
		for fr, delta := range a.groupShrinkingQuotaDeltas(podSets) {
			unvisitedShrinkingUsage[fr] = unvisitedShrinkingUsage[fr].Add(delta)
		}
	}
	return unvisitedShrinkingUsage
}

// withShrinkingUsage returns the assigned quota usage including the quota that is
// still to be freed by the shrinking PodSet groups not visited yet.
func withShrinkingUsage(assigned, unvisitedShrinkingUsage resources.FlavorResourceQuantities) resources.FlavorResourceQuantities {
	if len(unvisitedShrinkingUsage) == 0 {
		return assigned
	}
	quotaUsage := maps.Clone(assigned)
	for fr, delta := range unvisitedShrinkingUsage {
		if delta.Sign() != 0 {
			quotaUsage[fr] = quotaUsage[fr].Add(delta)
		}
	}
	return quotaUsage
}

// assignGroupFlavors finds the flavors for all the resources requested by the PodSets of
// a single group. On failure, the returned flavors are nil and the status carries the reason.
// It also returns the flavor attempts considered for every resource.
func (a *FlavorAssigner) assignGroupFlavors(
	ctx context.Context,
	log logr.Logger,
	assignment *Assignment,
	podSets []indexedPodSet,
	quotaUsage resources.FlavorResourceQuantities,
	assignedRequests resources.FlavorResourceQuantities,
	tasModes TASFlavorModes,
) (ResourceAssignment, Status, map[kueue.ResourceFlavorReference]FlavorAssignmentAttempt, FlavorAssignmentMode) {
	groupRequests := resources.NewRequests()
	psIDs := make([]int, len(podSets))
	for idx, podset := range podSets {
		psIDs[idx] = podset.originalIndex
		groupRequests.Add(podset.podSet.Requests)
	}
	probeRequests := a.probeRequestsFor(podSets)

	consideredFlavors := make(map[kueue.ResourceFlavorReference]FlavorAssignmentAttempt)

	groupFlavors := make(ResourceAssignment)
	for _, ips := range podSets {
		// Seed the dedup memo with every prior-pass assignment, not just one.
		maps.Copy(groupFlavors, ips.podSetAssignment.Flavors)
	}
	var groupStatus Status
	groupQuotaMode := Fit
	for resName, quantity := range groupRequests.Iter() {
		// Skip zero-quantity requests for resources not defined in the ClusterQueue (#8079) or
		// If quotaCheckStrategy is IgnoreUndeclared, skip resources not declared in the ClusterQueue.
		if a.cq.RGByResource(resName) == nil {
			if quantity.Sign() == 0 {
				continue
			}
			if IgnoreUndeclaredResources(a.quotaCheckStrategy) {
				log.V(5).Info("Skipping resource not declared in the ClusterQueue", "resource", resName)
				continue
			}
		}

		if _, found := groupFlavors[resName]; found {
			// This resource got assigned the same flavor as its resource group.
			// No need to compute again.
			continue
		}

		flavors, status, considered, fallback, resQuotaMode := a.findFlavorWithProbeFallback(ctx, log, psIDs, groupRequests, probeRequests, resName, quotaUsage, assignedRequests, tasModes)
		groupQuotaMode = min(groupQuotaMode, resQuotaMode)
		if fallback != nil && len(flavors) > 0 && !status.IsError() {
			if assignment.ZeroCountFlavorFallback != "" {
				assignment.ZeroCountFlavorFallback += " "
			}
			assignment.ZeroCountFlavorFallback += a.zeroCountFallbackMessage(podSets, flavors, resName, fallback.probeReason)
		}
		mergeFlavorAttemptsForResource(consideredFlavors, considered, resName, a.cq)
		if status.IsError() || (len(flavors) == 0 && groupRequests.Len() > 0) {
			return nil, *status, consideredFlavors, NoFit
		}
		maps.Copy(groupFlavors, flavors)
		if status != nil {
			groupStatus.reasons = append(groupStatus.reasons, status.reasons...)
		}
	}
	return groupFlavors, groupStatus, consideredFlavors, groupQuotaMode
}

// probeFallback records that the search for flavors fitting the probe requests
// found none, and why.
type probeFallback struct {
	probeReason string
}

// findFlavorWithProbeFallback finds the flavors for resName, preferring the ones that fit
// the probe requests. The probe is a preference, not an admission barrier for zero-count
// PodSets, so when no flavor fits it the search is repeated without it. In that case
// the returned probeFallback is non-nil and holds the reason the probe failed.
func (a *FlavorAssigner) findFlavorWithProbeFallback(
	ctx context.Context,
	log logr.Logger,
	psIDs []int,
	groupRequests resources.Requests,
	probeRequests resources.Requests,
	resName corev1.ResourceName,
	quotaUsage resources.FlavorResourceQuantities,
	assignedRequests resources.FlavorResourceQuantities,
	tasModes TASFlavorModes,
) (ResourceAssignment, *Status, FlavorAssignmentAttempts, *probeFallback, FlavorAssignmentMode) {
	zeroCount := probeRequests != nil
	flavors, status, considered, quotaMode := a.findFlavorForPodSets(ctx, log, psIDs, groupRequests, probeRequests, zeroCount, resName, quotaUsage, assignedRequests, tasModes)
	if !zeroCount || len(flavors) != 0 || status.IsError() {
		return flavors, status, considered, nil, quotaMode
	}
	fallback := &probeFallback{probeReason: status.Message()}
	flavors, status, considered, quotaMode = a.findFlavorForPodSets(ctx, log, psIDs, groupRequests, nil, zeroCount, resName, quotaUsage, assignedRequests, tasModes)
	return flavors, status, considered, fallback, quotaMode
}

// recordGroupAssignment writes the group's result into the assignment and accounts
// the assigned requests. It returns true if at least one PodSet of the group failed
// to get its flavors.
func (a *FlavorAssigner) recordGroupAssignment(
	log logr.Logger,
	assignment *Assignment,
	podSets []indexedPodSet,
	groupFlavors ResourceAssignment,
	groupStatus Status,
	finalConsidered []FlavorAssignmentAttempt,
	assignedRequests resources.FlavorResourceQuantities,
) bool {
	atLeastOnePodsAssignmentFailed := false
	for _, podSet := range podSets {
		podSet.podSetAssignment.Flavors = a.resolvePodSetFlavors(log, podSet, groupFlavors)
		podSet.podSetAssignment.Status = groupStatus
		podSet.podSetAssignment.FlavorAssignmentAttempts = finalConsidered

		assignment.append(podSet.originalIndex, podSet.podSet.Requests, podSet.podSetAssignment)
		if podSet.podSet.Requests != nil {
			for resName, flavor := range podSet.podSetAssignment.Flavors {
				fr := resources.FlavorResource{Flavor: flavor.Name, Resource: resName}
				assignedRequests[fr] = assignedRequests[fr].Add(podSet.podSet.Requests.ResourceValue(resName))
			}
		}
		if podSet.podSetAssignment.Status.IsError() || (podSet.podSet.Requests != nil && podSet.podSet.Requests.Len() > 0 && len(podSet.podSetAssignment.Flavors) == 0) {
			atLeastOnePodsAssignmentFailed = true
		}
	}
	return atLeastOnePodsAssignmentFailed
}

// AssignTopology updates the assignment based on topology requirements.
func (a *FlavorAssigner) AssignTopology(ctx context.Context, log logr.Logger, assignment *Assignment, opts ...schdcache.FindTopologyAssignmentsOption) {
	a.AssignTopologyWithModes(ctx, log, assignment, nil, opts...)
}

// AssignTopologyWithModes runs TAS placement for the given assignment. When a flavor
// was selected purely on quota but fails topology placement and
// whenCanPreempt: TryNextFlavor is set, the failure is recorded in tasModes
// and the function returns true, signalling the caller to retry quota-based
// flavor selection with the downgrade taken into account.
func (a *FlavorAssigner) AssignTopologyWithModes(
	ctx context.Context,
	log logr.Logger,
	assignment *Assignment,
	tasModes TASFlavorModes,
	opts ...schdcache.FindTopologyAssignmentsOption,
) bool {
	if !features.Enabled(features.TopologyAwareScheduling) {
		return false
	}
	tasRequests := assignment.WorkloadsTopologyRequests(log, a.wl, a.cq)
	if assignment.RepresentativeMode() == Fit {
		findOpts := append([]schdcache.FindTopologyAssignmentsOption{schdcache.WithWorkloadInfo(a.wl)}, opts...)
		result := assignment.FindTopologyAssignments(ctx, a.cq, tasRequests, findOpts...)
		if failure := result.Failure(); failure != nil {
			// Flavor fit quota but cannot fit TAS without preemption; if
			// TryNextFlavor is in effect, record the downgrade and retry.
			if a.ShouldRetryTASFlavorAssignment() &&
				a.downgradeTASFlavorMode(tasModes, failure, preempt) {
				return true
			}
			// There is at least one PodSet which does not fit
			assignment.RecordPreemptionReason(kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed)
			assignment.ResolvePodSetFailure(
				failure.PodSetName,
				Preempt,
				NewStatus(failure.Reason).WithNoFitReason(kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed),
			)
		} else {
			// All PodSets fit, we just update the TopologyAssignments
			assignment.UpdateForTASResult(log, a.cq, a.wl, result)
		}
	}
	if assignment.RepresentativeMode() == Preempt && !workload.HasUnhealthyNodes(a.wl.Obj) {
		// When another PodSet forced the overall mode to Preempt (e.g. quota
		// preemption), a PodSet whose own flavor fit quota may still need TAS
		// preemption. Probe non-empty placement first so its flavor can fall back
		// under TryNextFlavor.
		if tasModes != nil && a.ShouldRetryTASFlavorAssignment() {
			fitRequests := make(schdcache.WorkloadTASRequests)
			for flavor, reqs := range tasRequests {
				var fitReqs schdcache.FlavorTASRequests
				for _, req := range reqs {
					if psAsgn := assignment.PodSetAssignmentByName(req.PodSet.Name); psAsgn != nil && psAsgn.RepresentativeMode() == Fit {
						fitReqs = append(fitReqs, req)
					}
				}
				if len(fitReqs) > 0 {
					fitRequests[flavor] = fitReqs
				}
			}
			if len(fitRequests) > 0 {
				nonEmptyOpts := append([]schdcache.FindTopologyAssignmentsOption{schdcache.WithWorkloadInfo(a.wl)}, opts...)
				nonEmptyResult := assignment.FindTopologyAssignments(ctx, a.cq, fitRequests, nonEmptyOpts...)
				if failure := nonEmptyResult.Failure(); failure != nil &&
					a.downgradeTASFlavorMode(tasModes, failure, preempt) {
					return true
				}
			}
		}
		// Don't preempt other workloads if looking for a failed node replacement
		findOpts := append([]schdcache.FindTopologyAssignmentsOption{
			schdcache.WithSimulateEmpty(true),
			schdcache.WithWorkloadInfo(a.wl),
		}, opts...)
		result := assignment.FindTopologyAssignments(
			ctx,
			a.cq,
			tasRequests,
			findOpts...,
		)
		if failure := result.Failure(); failure != nil {
			// There is at least one PodSet which does not fit even if
			// all workloads are preempted.
			if a.ShouldRetryTASFlavorAssignment() &&
				a.downgradeTASFlavorMode(tasModes, failure, noFit) {
				return true
			}
			psAssignment := assignment.PodSetAssignmentByName(failure.PodSetName)
			if features.Enabled(features.UnadmittedWorkloadsObservability) {
				psAssignment.MarkFlavorAttempt(failure.Flavor, NoFit, kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed)
			}
			// Record the failure on the PodSet Status as well, not only on the flavor
			// attempt. An empty Status reads as Fit, which would hide this failure both
			// from ResolveNoFitReason and from the reported message whenever another
			// PodSet is the one that is short of quota.
			assignment.ResolvePodSetFailure(
				failure.PodSetName,
				NoFit,
				NewStatus(failure.Reason).
					WithNoFitReason(kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed),
			)
		} else {
			// Update TAS-related assignments to Preempt because preemptions might be needed
			// in resources in which total unused quota is sufficient (Fit), but the
			// quota is fragmented.
			assignment.updateModeForTASRequests(tasRequests, Preempt)
		}
	}
	return false
}

// downgradeTASFlavorMode records a TAS failure for the failing flavor in tasModes
// at targetMode, only if the mode would be a downgrade from whatever is already
// recorded. Returns true when a new downgrade was recorded (triggering a retry).
func (a *FlavorAssigner) downgradeTASFlavorMode(
	tasModes TASFlavorModes,
	failure *schdcache.FailureInfo,
	targetMode preemptionMode,
) bool {
	if failure == nil || tasModes == nil {
		return false
	}
	psIdx := slices.IndexFunc(a.wl.Obj.Spec.PodSets, func(s kueue.PodSet) bool {
		return s.Name == failure.PodSetName
	})
	if psIdx == -1 {
		return false
	}
	groupKey := tas.GroupKeyForPodSet(&a.wl.Obj.Spec.PodSets[psIdx])
	key := tasFlavorKey{GroupKey: groupKey, Flavor: failure.Flavor}
	current, exists := tasModes[key]
	if !exists || current.PreemptionMode > targetMode {
		tasModes[key] = tasMode{
			PreemptionMode: targetMode,
			Reasons:        []string{failure.Reason},
		}
		return true
	}
	return false
}

// ShouldRetryTASFlavorAssignment returns true when same-cycle TAS flavor retry
// is enabled and applicable: TopologyAwareScheduling, FlavorFungibility, and
// TASFlavorRetryOnPreemption are enabled, the workload uses TAS, the
// ClusterQueue has WhenCanPreempt: TryNextFlavor with multiple flavors in at
// least one ResourceGroup, and this is neither a nomination-mapping run nor a
// failed-node replacement.
func (a *FlavorAssigner) ShouldRetryTASFlavorAssignment() bool {
	if !features.Enabled(features.TopologyAwareScheduling) ||
		!features.Enabled(features.FlavorFungibility) ||
		!features.Enabled(features.TASFlavorRetryOnPreemption) {
		return false
	}
	if a.cq == nil || a.cq.FlavorFungibility.WhenCanPreempt != kueue.TryNextFlavor {
		return false
	}
	if a.shouldRespectNominationMapping() || workload.HasUnhealthyNodes(a.wl.Obj) {
		return false
	}
	if !workload.IsExplicitlyRequestingTAS(a.wl.Obj.Spec.PodSets...) && !a.cq.IsTASOnly() {
		return false
	}
	for _, rg := range a.cq.ResourceGroups {
		if len(rg.Flavors) > 1 {
			return true
		}
	}
	return false
}

// resolvePodSetFlavors returns the flavors podSet should be assigned, given the flavors
// already resolved for its whole PodSet group (groupFlavors). Normally this is just
// groupFlavors filtered down to the resources podSet itself requests. A PodSet requesting
// none of the group's managed resources (e.g. an LWS leader) would otherwise end up with no
// flavor and be rejected from TAS, so such a PodSet instead falls back to the group's TAS
// flavor(s) if it belongs to a topology group. A ClusterQueue-wide fallback can be revisited
// later if users request it.
func (a *FlavorAssigner) resolvePodSetFlavors(log logr.Logger, idxPodSet indexedPodSet, groupFlavors ResourceAssignment) ResourceAssignment {
	// For PodSets with requests, keep only flavors for resources this PodSet requests.
	if idxPodSet.podSet.Requests != nil && idxPodSet.podSet.Requests.Len() != 0 {
		var reqKeys []corev1.ResourceName
		idxPodSet.podSet.Requests.ForEach(func(name corev1.ResourceName, _ resources.Amount) {
			reqKeys = append(reqKeys, name)
		})
		podSetFlavors := utilmaps.FilterKeys(groupFlavors, reqKeys)
		log.V(5).Info("Resolved PodSet flavors from group flavors",
			"podSet", idxPodSet.podSet.Name,
			"requestedResources", idxPodSet.podSet.Requests.Len(),
			"resolvedFlavors", len(podSetFlavors))
		return podSetFlavors
	}

	// For PodSets without requests, reuse TAS flavors from the topology group when available.
	if groupName := podSetGroupName(&a.wl.Obj.Spec.PodSets[idxPodSet.originalIndex]); groupName != nil {
		// A PodSet with no resource requests in a topology group (e.g. an LWS leader) still needs a
		// resolved TAS flavor so it can be placed; keep the group's TAS flavor(s) instead
		// of filtering the group's resolution down to nothing.
		podSetFlavors := tasFlavorsOnly(groupFlavors, a.cq.TASFlavors)
		if len(podSetFlavors) > 0 {
			log.V(5).Info("Using TAS flavors from topology group for PodSet with no resource requests", "podSet", idxPodSet.podSet.Name, "flavors", podSetFlavors)
			return podSetFlavors
		}
	}

	return nil
}

// tasFlavorsOnly returns the subset of resourceAssignment whose flavor is a TAS flavor.
func tasFlavorsOnly(resourceAssignment ResourceAssignment, tasFlavors map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot) ResourceAssignment {
	result := make(ResourceAssignment, len(resourceAssignment))
	for resName, flavorAssignment := range resourceAssignment {
		if _, isTAS := tasFlavors[flavorAssignment.Name]; isTAS {
			result[resName] = flavorAssignment
		}
	}
	return result
}

func findRGIndicesByFlavor(cq *schdcache.ClusterQueueSnapshot, flavor kueue.ResourceFlavorReference) []int {
	var indices []int
	for i, rg := range cq.ResourceGroups {
		if slices.Contains(rg.Flavors, flavor) {
			indices = append(indices, i)
		}
	}
	return indices
}

func podSetResourcesByName(podSets []workload.PodSetResources, name kueue.PodSetReference) *workload.PodSetResources {
	if idx := slices.IndexFunc(podSets, func(ps workload.PodSetResources) bool { return ps.Name == name }); idx != -1 {
		return &podSets[idx]
	}
	return nil
}

// groupShrinkingQuotaDeltas returns the negative (new - old) quota deltas for
// resources where this PodSet group shrinks relative to the replaced slice.
func (a *FlavorAssigner) groupShrinkingQuotaDeltas(podSets []indexedPodSet) resources.FlavorResourceQuantities {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlices) || a.replaceWorkloadSlice == nil {
		return nil
	}
	var deltas resources.FlavorResourceQuantities
	for _, ips := range podSets {
		oldPS := podSetResourcesByName(a.replaceWorkloadSlice.TotalRequests, ips.podSet.Name)
		if oldPS == nil || oldPS.Requests == nil {
			continue
		}
		if features.Enabled(features.ElasticJobsViaWorkloadSlicesFlavorChangeFromZero) && oldPS.Count == 0 {
			continue
		}
		oldPS.Requests.ForEach(func(rName corev1.ResourceName, oldVal resources.Amount) {
			oldFlavor, ok := oldPS.Flavors[rName]
			if !ok {
				return
			}
			var newVal resources.Amount
			if ips.podSet.Requests != nil {
				newVal = ips.podSet.Requests.ResourceValue(rName)
			}
			if deltas == nil {
				deltas = make(resources.FlavorResourceQuantities)
			}
			fr := resources.FlavorResource{Flavor: oldFlavor, Resource: rName}
			deltas[fr] = deltas[fr].Add(newVal.Sub(oldVal))
		})
	}
	for fr, delta := range deltas {
		if delta.Sign() >= 0 {
			delete(deltas, fr)
		}
	}
	return deltas
}

// probeRequestsFor checks one pod per PodSet only when the entire group is empty.
// Otherwise, actual requests drive flavor selection: zero-count PodSets may
// represent completed, reclaimed pods that will not run again.
func (a *FlavorAssigner) probeRequestsFor(podSets []indexedPodSet) resources.Requests {
	if slices.ContainsFunc(podSets, func(ps indexedPodSet) bool { return ps.podSet.Count != 0 }) {
		return nil
	}
	probeRequests := resources.NewRequests()
	for _, podSet := range podSets {
		requests := podSet.podSet.PerPodRequests
		if requests != nil {
			probeRequests.Add(requests)
		}
	}
	if a.cq.RGByResource(corev1.ResourcePods) != nil {
		probeRequests.Set(corev1.ResourcePods, resources.NewAmount(int64(len(podSets))))
	}
	return probeRequests
}

// unrecordableUsage reports a NoFit status when a total that would be copied into
// resourceUsage does not survive a Quantity. Only resources that received a
// flavor are written there; a total the quota check rejected never reaches this.
func unrecordableUsage(podSets []indexedPodSet, groupFlavors ResourceAssignment, formatter *resources.ResourceFormatter) *Status {
	if len(groupFlavors) == 0 {
		return nil
	}
	var status *Status
	for _, ps := range podSets {
		if ps.podSet.Requests == nil {
			continue
		}
		ps.podSet.Requests.ForEach(func(name corev1.ResourceName, val resources.Amount) {
			if _, assigned := groupFlavors[name]; !assigned || formatter.HoldsAmount(name, val) {
				return
			}
			if status == nil {
				status = NewStatus()
				status.noFitReason = kueue.WorkloadQuotaReservedReasonUnrecordableResourceUsage
			}
			status.appendf("resourceUsage cannot store the admitted total for %s (%s)", name, formatter.ExactAmountString(name, val))
		})
	}
	return status
}

// downgradeUnrecordableFlavorAttempts records flavors that fit quota, but whose
// totals cannot be stored, as NoFit. ResolveNoFitReason only consults NoFit
// attempts, and within a resource group it keeps the least severe one.
func downgradeUnrecordableFlavorAttempts(
	considered map[kueue.ResourceFlavorReference]FlavorAssignmentAttempt,
	podSets []indexedPodSet,
	assigned ResourceAssignment,
	formatter *resources.ResourceFormatter,
	status *Status,
) {
	flavors := sets.New[kueue.ResourceFlavorReference]()
	for _, ps := range podSets {
		if ps.podSet.Requests == nil {
			continue
		}
		ps.podSet.Requests.ForEach(func(name corev1.ResourceName, val resources.Amount) {
			flavor, ok := assigned[name]
			if !ok || flavor == nil || formatter.HoldsAmount(name, val) {
				return
			}
			flavors.Insert(flavor.Name)
		})
	}
	for flavor := range flavors {
		attempt, ok := considered[flavor]
		if !ok {
			continue
		}
		attempt.Mode = NoFit
		attempt.PreemptionPossibility = nil
		attempt.Reasons = mergeUnique(attempt.Reasons, status.reasons)
		slices.Sort(attempt.Reasons)
		if features.Enabled(features.UnadmittedWorkloadsObservability) {
			attempt.NoFitReason = status.noFitReason
		}
		considered[flavor] = attempt
	}
}

func (a *FlavorAssigner) zeroCountFallbackMessage(podSets []indexedPodSet, flavors ResourceAssignment, resName corev1.ResourceName, probeReason string) string {
	podSetNames := make([]kueue.PodSetReference, 0, len(podSets))
	for _, ps := range podSets {
		if ps.podSet.Count == 0 {
			podSetNames = append(podSetNames, ps.podSet.Name)
		}
	}
	return fmt.Sprintf("Assigned flavor %s to zero-count PodSets %v for resources %v in ClusterQueue %s. "+
		"No considered flavor could satisfy one pod per PodSet: %s. "+
		"Review capacity and flavor constraints before scaling up.",
		flavors[resName].Name, podSetNames, slices.Sorted(maps.Keys(flavors)), a.cq.Name, probeReason)
}

// findFlavorForPodSets finds the flavor which can satisfy all the PodSet requests
// for all resources in the same group as resName.
// Returns the chosen flavor, along with the information about resources that need to be borrowed
// and the list of flavors that were also considered.
// If the flavor cannot be immediately assigned, it returns a status with
// reasons or failure.
func (a *FlavorAssigner) findFlavorForPodSets(
	ctx context.Context,
	log logr.Logger,
	psIDs []int,
	requests resources.Requests,
	probeRequests resources.Requests,
	zeroCount bool,
	resName corev1.ResourceName,
	assignmentUsage resources.FlavorResourceQuantities,
	assignedRequests resources.FlavorResourceQuantities,
	tasModes TASFlavorModes,
) (ResourceAssignment, *Status, FlavorAssignmentAttempts, FlavorAssignmentMode) {
	resourceGroup := a.cq.RGByResource(resName)
	if resourceGroup == nil {
		status := NewStatus(fmt.Sprintf("resource %s unavailable in ClusterQueue", resName))
		status.noFitReason = kueue.WorkloadQuotaReservedReasonNoMatchingFlavor
		return nil, status, nil, NoFit
	}

	status := NewStatus()
	requests = filterRequestedResources(requests, resourceGroup.CoveredResources)
	if probeRequests != nil {
		probeRequests = filterRequestedResources(probeRequests, resourceGroup.CoveredResources)
	}

	podSets := make([]*kueue.PodSet, len(psIDs))
	for idx, psID := range psIDs {
		podSets[idx] = &a.wl.Obj.Spec.PodSets[psID]
	}

	best := flavorEvaluation{mode: worstGranularMode()}
	consideredFlavors := newFlavorAssignmentAttempts(len(resourceGroup.Flavors))

	// Zero-count groups restart both the capacity probe and fallback on every attempt.
	triedFlavors := sets.New[kueue.ResourceFlavorReference]()
	if !zeroCount {
		triedFlavors = a.wl.FlavorScanState.TriedFlavorsForGroup(psIDs, resName, resourceGroup.Flavors)
	}

	// We will only check against the flavors' labels for the resource.
	for _, fName := range resourceGroup.Flavors {
		if a.skipFlavor(log, fName, psIDs, resName, triedFlavors, status) {
			continue
		}

		fits, err := a.flavorFitsPodSets(log, fName, psIDs, podSets, resourceGroup, status, &consideredFlavors)
		if err != nil {
			return nil, status, consideredFlavors, NoFit
		}
		if !fits {
			continue
		}

		if probeRequests != nil {
			if probeStatus := a.probeFlavorCapacity(fName, probeRequests, assignedRequests); !probeStatus.IsFit() {
				status.reasons = append(status.reasons, probeStatus.reasons...)
				consideredFlavors.AddNoFitFlavorAttempt(fName, probeStatus)
				continue
			}
		}

		result := a.evaluateFlavorResources(ctx, log, fName, psIDs, requests, assignmentUsage)
		result.quotaMode = result.mode.preemptionMode
		// Apply any TAS mode downgrade recorded from a previous attempt for this
		// flavor. When flavor-a fit quota (mode=fit) but later failed TAS
		// placement, downgradeTASFlavorMode recorded it as preempt/noFit.
		// Capping result.mode here makes shouldTryNextFlavor return true
		// (when whenCanPreempt: TryNextFlavor is set), so the loop keeps going
		// and evaluates flavor-b.
		a.applyTASModeDowngrade(&result, fName, psIDs, tasModes)
		status.reasons = append(status.reasons, result.quotaReasons...)
		if result.mode.preemptionMode > noPreemptionCandidates {
			triedFlavors.Delete(fName)
		}
		consideredFlavors.AddRepresentativeModeFlavorAttempt(fName, result.mode.preemptionMode, result.maxBorrow, result.quotaReasons, result.noFitReason)

		if a.updateBestAssignment(&best, result) {
			break
		}
	}

	if !features.Enabled(features.FlavorFungibility) {
		if best.mode.preemptionMode == fit {
			// All the resources fit in the cohort, no need to check more flavors.
			return best.assignments, nil, consideredFlavors, best.quotaMode.flavorAssignmentMode()
		}
		return best.assignments, status, consideredFlavors, best.quotaMode.flavorAssignmentMode()
	}

	recordTriedFlavors(best, resName, triedFlavors, zeroCount, resourceGroup.Flavors)
	if best.mode.preemptionMode == fit {
		return best.assignments, nil, consideredFlavors, best.quotaMode.flavorAssignmentMode()
	}
	return best.assignments, status, consideredFlavors, best.quotaMode.flavorAssignmentMode()
}

// applyTASModeDowngrade caps result.mode if a TAS placement downgrade was
// recorded for fName in tasModes.
func (a *FlavorAssigner) applyTASModeDowngrade(
	result *flavorEvaluation,
	fName kueue.ResourceFlavorReference,
	psIDs []int,
	tasModes TASFlavorModes,
) {
	if result.mode.preemptionMode <= noFit || len(psIDs) == 0 {
		return
	}
	groupKey := tas.GroupKeyForPodSet(&a.wl.Obj.Spec.PodSets[psIDs[0]])
	tasM, ok := tasModes.modeForGroup(groupKey, fName)
	if !ok || tasM.PreemptionMode >= result.mode.preemptionMode {
		return
	}
	result.mode.preemptionMode = tasM.PreemptionMode
	for _, asgn := range result.assignments {
		asgn.Mode = tasM.PreemptionMode.flavorAssignmentMode()
	}
	for _, r := range tasM.Reasons {
		result.quotaReasons = append(result.quotaReasons, fmt.Sprintf("in flavor %s: %s", fName, r))
	}
	if tasM.PreemptionMode == noFit {
		result.noFitReason = mostSevereReason(result.noFitReason, kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed)
	}
}

// flavorEvaluation is the result of assigning one flavor to every resource
// requested by a group of PodSets.
type flavorEvaluation struct {
	assignments ResourceAssignment
	// mode is the worst mode among all the requested resources.
	mode         granularMode
	quotaMode    preemptionMode
	maxBorrow    int
	quotaReasons []string
	noFitReason  string
}

// skipFlavor reports whether fName should not be evaluated for the PodSets,
// recording the reason in status. It marks fName as tried unless the flavor
// was already tried or is not found in the nomination mapping.
func (a *FlavorAssigner) skipFlavor(
	log logr.Logger,
	fName kueue.ResourceFlavorReference,
	psIDs []int,
	resName corev1.ResourceName,
	triedFlavors sets.Set[kueue.ResourceFlavorReference],
	status *Status,
) bool {
	if triedFlavors.Has(fName) {
		return true
	}
	if a.shouldRespectNominationMapping() && a.shouldSkipBasedOnNominationMapping(log, fName, psIDs, resName) {
		status.appendf("skipping flavor %s as it is not found in the nomination mapping for resource %s", fName, resName)
		return true
	}

	triedFlavors.Insert(fName)

	if features.Enabled(features.ConcurrentAdmission) && !concurrentadmission.IsFlavorAllowedForVariant(a.wl.Obj, fName) {
		status.appendf("skipping flavor %s due to WorkloadAllowedResourceFlavorAnnotation annotation", fName)
		return true
	}
	return false
}

// flavorFitsPodSets reports whether fName matches the PodSets. When it does
// not, the reasons are added to status and the attempt to consideredFlavors.
// A non-nil error is also stored in status.
func (a *FlavorAssigner) flavorFitsPodSets(
	log logr.Logger,
	fName kueue.ResourceFlavorReference,
	psIDs []int,
	podSets []*kueue.PodSet,
	resourceGroup *resourcegroups.ResourceGroup,
	status *Status,
	consideredFlavors *FlavorAssignmentAttempts,
) (bool, error) {
	flavorStatus := a.checkFlavorForPodSets(log, fName, psIDs, podSets, resourceGroup)
	if flavorStatus.IsFit() {
		return true, nil
	}
	flavorStatus.noFitReason = kueue.WorkloadQuotaReservedReasonNoMatchingFlavor
	status.reasons = append(status.reasons, flavorStatus.reasons...)
	consideredFlavors.AddNoFitFlavorAttempt(fName, flavorStatus)
	if flavorStatus.err != nil {
		status.err = flavorStatus.err
		return false, flavorStatus.err
	}
	return false, nil
}

// probeFlavorCapacity checks probeRequests against the maximum capacity of fName,
// considering the requests already assigned to the flavor.
func (a *FlavorAssigner) probeFlavorCapacity(
	fName kueue.ResourceFlavorReference,
	probeRequests resources.Requests,
	assignedRequests resources.FlavorResourceQuantities,
) *Status {
	probeStatus := NewStatus()
	probeRequests.ForEach(func(rName corev1.ResourceName, val resources.Amount) {
		fr := resources.FlavorResource{Flavor: fName, Resource: rName}
		if s := a.fitsMaxCapacity(fr, assignedRequests[fr], val); s != nil {
			probeStatus.reasons = append(probeStatus.reasons, s.reasons...)
			probeStatus.noFitReason = s.noFitReason
		}
	})
	return probeStatus
}

// evaluateFlavorResources assigns fName to every resource in requests and
// computes the mode for the flavor as the worst mode among all requests.
func (a *FlavorAssigner) evaluateFlavorResources(
	ctx context.Context,
	log logr.Logger,
	fName kueue.ResourceFlavorReference,
	psIDs []int,
	requests resources.Requests,
	assignmentUsage resources.FlavorResourceQuantities,
) flavorEvaluation {
	result := flavorEvaluation{
		assignments: make(ResourceAssignment, requests.Len()),
		mode:        bestGranularMode(),
	}

	requests.ForEach(func(rName corev1.ResourceName, val resources.Amount) {
		// Ensure the same resource flavor is used for the workload slice as in the original admitted slice.
		if features.Enabled(features.ElasticJobsViaWorkloadSlices) && a.replaceWorkloadSlice != nil {
			var mismatch string
			val, mismatch = a.replacedSliceRequest(log, fName, psIDs, rName, val)
			if mismatch != "" {
				// Flavor mismatch. Skip further checks for this resource.
				result.mode = worstGranularMode()
				result.quotaReasons = append(result.quotaReasons, mismatch)
				result.noFitReason = mostSevereReason(result.noFitReason, kueue.WorkloadQuotaReservedReasonNoMatchingFlavor)
			}
		}

		resQuota := a.cq.QuotaFor(resources.FlavorResource{Flavor: fName, Resource: rName})
		// Check considering the flavor usage by previous pod sets.
		fr := resources.FlavorResource{Flavor: fName, Resource: rName}

		preemptionMode, borrow, s := a.fitsResourceQuota(ctx, fr, assignmentUsage[fr], val, resQuota)
		if s != nil {
			result.quotaReasons = append(result.quotaReasons, s.reasons...)
			result.noFitReason = mostSevereReason(result.noFitReason, s.noFitReason)
		}
		result.maxBorrow = max(result.maxBorrow, borrow)
		// The flavor needs whatever any of its resources needs: the worst
		// preemption mode and the deepest borrowing, combined per component.
		result.mode = granularMode{
			preemptionMode: min(result.mode.preemptionMode, preemptionMode),
			borrowingLevel: max(result.mode.borrowingLevel, borrowingLevel(borrow)),
		}
		if result.mode.preemptionMode == noFit {
			// The flavor doesn't fit, no need to check other resources.
			return
		}

		result.assignments[rName] = &FlavorAssignment{
			Name:   fName,
			Mode:   preemptionMode.flavorAssignmentMode(),
			borrow: borrow,
		}
	})
	return result
}

// replacedSliceRequest adjusts val, the request of rName, for a workload slice
// that replaces an admitted slice. It returns the request reduced by the usage
// of the replaced slice, or a message when fName differs from the flavor
// assigned to the replaced slice.
func (a *FlavorAssigner) replacedSliceRequest(
	log logr.Logger,
	fName kueue.ResourceFlavorReference,
	psIDs []int,
	rName corev1.ResourceName,
	val resources.Amount,
) (resources.Amount, string) {
	for _, psID := range psIDs {
		// The replaced slice's requests come from its admission, which is in group order.
		preemptWorkloadRequests := podSetResourcesByName(a.replaceWorkloadSlice.TotalRequests, a.wl.Obj.Spec.PodSets[psID].Name)
		if preemptWorkloadRequests == nil {
			log.V(1).Info("PodSet not found in the replaced workload slice", "podSet", a.wl.Obj.Spec.PodSets[psID].Name)
			continue
		}

		// Enforce consistent resource flavor assignment between slices, but,
		// when the feature gate is enabled, only while the replaced slice still
		// has pods in this PodSet. A PodSet scaled to zero has nothing running
		// on the old flavor, so the new slice may pick any flavor (E.g. fall
		// through to a flex flavor when the reserved one is full) without
		// splitting one PodSet across flavors. The old slice's requests are
		// zero in that case, so the usage delta below stays correct.
		if features.Enabled(features.ElasticJobsViaWorkloadSlicesFlavorChangeFromZero) && preemptWorkloadRequests.Count == 0 {
			continue
		}
		if originalFlavor := preemptWorkloadRequests.Flavors[rName]; originalFlavor != fName {
			return val, fmt.Sprintf("could not assign %s flavor since the original workload is assigned: %s", fName, originalFlavor)
		}

		// Subtract the resource usage of the preempted slice to request only the delta needed.
		if preemptWorkloadRequests.Requests != nil {
			val = val.Sub(preemptWorkloadRequests.Requests.ResourceValue(rName))
		}
	}
	return val, ""
}

// updateBestAssignment stores candidate in best when it is preferred over best.
// It returns true when no more flavors need to be tried.
func (a *FlavorAssigner) updateBestAssignment(best *flavorEvaluation, candidate flavorEvaluation) bool {
	if features.Enabled(features.FlavorFungibility) {
		if !shouldTryNextFlavor(candidate.mode, a.cq.FlavorFungibility) {
			*best = candidate
			return true
		}
		if isPreferred(candidate.mode, best.mode, a.cq.FlavorFungibility) {
			*best = candidate
		}
		return false
	}
	if candidate.mode.preemptionMode > best.mode.preemptionMode {
		*best = candidate
		return best.mode.preemptionMode == fit
	}
	return false
}

// recordTriedFlavors stores the flavors tried for the group in the best
// assignment, so the next scheduling cycle continues the scan from them.
// The scan restarts from the first flavor for zero-count groups, and once
// the scan is complete.
func recordTriedFlavors(
	best flavorEvaluation,
	resName corev1.ResourceName,
	triedFlavors sets.Set[kueue.ResourceFlavorReference],
	zeroCount bool,
	flavors []kueue.ResourceFlavorReference,
) {
	if best.mode.preemptionMode > noPreemptionCandidates {
		triedFlavors.Insert(best.assignments[resName].Name)
	}
	// Check HasAll so a flavor removed from the ClusterQueue between cycles
	// does not count toward exhaustion.
	if zeroCount || best.mode.preemptionMode <= noPreemptionCandidates || triedFlavors.HasAll(flavors...) {
		// Zero-count groups must not trigger more retries while another PodSet is blocked.
		// Completed scans also restart from the first flavor next time.
		triedFlavors = nil
	}
	for _, assignment := range best.assignments {
		assignment.TriedFlavors = triedFlavors
	}
}

func (a *FlavorAssigner) checkFlavorForPodSets(
	log logr.Logger,
	flavorName kueue.ResourceFlavorReference,
	psIDs []int,
	podSets []*kueue.PodSet,
	rg *resourcegroups.ResourceGroup,
) *Status {
	status := NewStatus()

	flavor, exist := a.resourceFlavors[flavorName]
	if !exist {
		log.Error(nil, "Flavor not found", "resourceFlavor", klog.KRef("", string(flavorName)))
		status.appendf("flavor %s not found", flavorName)
		return status
	}

	// Use only this flavor's own label keys (not the union across all flavors in
	// the resource group) so that affinity terms referencing keys from other
	// flavors are correctly ignored when evaluating this flavor.
	flavorLabelKeys := sets.KeySet(flavor.Spec.NodeLabels)

	for psIdx, psID := range psIDs {
		if features.Enabled(features.TopologyAwareScheduling) {
			ps := &a.wl.Obj.Spec.PodSets[psID]
			if message := checkPodSetAndFlavorMatchForTAS(a.cq, a.wl.TopologySpreading, ps, a.wl.PodSpec(psID), flavor, rg); message != nil {
				log.V(5).Info("Flavor does not match TAS requirements", "reason", *message)
				status.appendf("%s", *message)
				return status
			}
		}
		podSpec := podSets[psIdx].Template.Spec
		// The PodSpec is shared, so build a new slice rather than appending to its Tolerations.
		tolerations := slices.Concat(podSpec.Tolerations, flavor.Spec.Tolerations)
		if taint := utiltaints.FindUntoleratedSchedulingTaint(log, flavor.Spec.NodeTaints, tolerations, true); taint != nil {
			status.appendf("untolerated taint %s in flavor %s", *taint, flavorName)
			return status
		}
		selector := FlavorSelector(&podSpec, flavorLabelKeys)
		if match, err := selector.Match(&corev1.Node{Labels: flavor.Spec.NodeLabels}); !match || err != nil {
			if err != nil {
				status.err = err
				return status
			}
			status.appendf("flavor %s doesn't match node affinity", flavorName)
			return status
		}
	}
	return status
}

func shouldTryNextFlavor(representativeMode granularMode, flavorFungibility kueue.FlavorFungibility) bool {
	policyPreempt := flavorFungibility.WhenCanPreempt
	policyBorrow := flavorFungibility.WhenCanBorrow

	if representativeMode.preemptionMode == noFit || representativeMode.preemptionMode == noPreemptionCandidates {
		return true
	}

	if representativeMode.isPreemptMode() && policyPreempt == kueue.TryNextFlavor {
		return true
	}

	if !representativeMode.borrowingLevel.optimal() && policyBorrow == kueue.TryNextFlavor {
		return true
	}

	return false
}

// FlavorSelector returns the required node affinity of spec (its node selector
// and required node affinity terms), restricted to the label keys in allowedKeys.
func FlavorSelector(spec *corev1.PodSpec, allowedKeys sets.Set[string]) nodeaffinity.RequiredNodeAffinity {
	// This function generally replicates the implementation of kube-scheduler's NodeAffinity
	// Filter plugin as of v1.24.
	var specCopy corev1.PodSpec

	// Remove affinity constraints with irrelevant keys.
	if len(spec.NodeSelector) != 0 {
		specCopy.NodeSelector = map[string]string{}
		for k, v := range spec.NodeSelector {
			if allowedKeys.Has(k) {
				specCopy.NodeSelector[k] = v
			}
		}
	}

	affinity := spec.Affinity
	if affinity != nil && affinity.NodeAffinity != nil && affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		var termsCopy []corev1.NodeSelectorTerm
		for _, t := range affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
			var expCopy []corev1.NodeSelectorRequirement
			for _, e := range t.MatchExpressions {
				if allowedKeys.Has(e.Key) {
					expCopy = append(expCopy, e)
				}
			}
			// If a term becomes empty, it means node affinity matches any flavor since those terms are ORed,
			// and so matching gets reduced to spec.NodeSelector
			if len(expCopy) == 0 {
				termsCopy = nil
				break
			}
			termsCopy = append(termsCopy, corev1.NodeSelectorTerm{MatchExpressions: expCopy})
		}
		if len(termsCopy) != 0 {
			specCopy.Affinity = &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: termsCopy,
					},
				},
			}
		}
	}
	return nodeaffinity.GetRequiredNodeAffinity(&corev1.Pod{Spec: specCopy})
}

// fitsMaxCapacity checks potential capacity without considering current usage
// or whether preemption is possible.
func (a *FlavorAssigner) fitsMaxCapacity(fr resources.FlavorResource, assumedUsage resources.Amount, requestUsage resources.Amount) *Status {
	maxCapacity := a.cq.PotentialAvailable(fr)
	if assumedUsage.Add(requestUsage).Cmp(maxCapacity) <= 0 {
		return nil
	}
	status := NewStatus()
	status.noFitReason = kueue.WorkloadQuotaReservedReasonExceedsMaxQuota
	status.appendf(
		"insufficient quota for %s in flavor %s, previously considered podsets requests (%s) + current podset request (%s) > maximum capacity (%s)",
		fr.Resource,
		fr.Flavor,
		a.resourceFormatter.ExactAmountString(fr.Resource, assumedUsage),
		a.resourceFormatter.ExactAmountString(fr.Resource, requestUsage),
		a.resourceFormatter.ExactAmountString(fr.Resource, maxCapacity),
	)
	return status
}

// fitsResourceQuota returns how this flavor could be assigned to the resource,
// according to the remaining quota in the ClusterQueue and cohort.
// If it fits, also returns if borrowing required. Similarly, it returns information
// if borrowing is required when preempting.
// If the flavor doesn't satisfy limits immediately (when waiting or preemption
// could help), it returns a Status with reasons.
func (a *FlavorAssigner) fitsResourceQuota(
	ctx context.Context,
	fr resources.FlavorResource,
	assumedUsage resources.Amount,
	requestUsage resources.Amount,
	rQuota schdcache.ResourceQuota,
) (preemptionMode, int, *Status) {
	if status := a.fitsMaxCapacity(fr, assumedUsage, requestUsage); status != nil {
		return noFit, 0, status
	}
	status := Status{
		noFitReason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
	}

	available := a.cq.Available(fr)
	val := assumedUsage.Add(requestUsage)

	borrow, mayReclaimInHierarchy := classical.FindHeightOfLowestSubtreeThatFits(a.cq, fr, val)
	// Fit
	if val.Cmp(available) <= 0 {
		return fit, borrow, nil
	}

	// Preempt
	status.appendf("insufficient unused quota for %s in flavor %s, %s more needed",
		fr.Resource, fr.Flavor, a.resourceFormatter.ExactAmountString(fr.Resource, val.Sub(available)))

	if rQuota.Nominal.Cmp(val) >= 0 || mayReclaimInHierarchy || a.canPreemptWhileBorrowing() {
		preemptionPossiblity, borrowAfterPreemptions := a.oracle.SimulatePreemption(ctx, a.cq, *a.wl, fr, val)
		mode := fromPreemptionPossibility(preemptionPossiblity)
		if mode != noFit {
			status.noFitReason = ""
		}
		return mode, borrowAfterPreemptions, &status
	}
	// The Workload needs to borrow and cannot preempt in other ClusterQueues, but
	// lower-priority Workloads in its own ClusterQueue may still make room. Without
	// such candidates keep NoFit, so the Workload doesn't hold capacity in the cohort.
	if a.canPreemptWithinClusterQueue() {
		preemptionPossibility, borrowAfterPreemptions := a.oracle.SimulatePreemption(ctx, a.cq, *a.wl, fr, val)
		if preemptionPossibility != policy.NoCandidates {
			status.noFitReason = ""
			return fromPreemptionPossibility(preemptionPossibility), borrowAfterPreemptions, &status
		}
	}
	return noFit, borrow, &status
}

func (a *FlavorAssigner) canPreemptWithinClusterQueue() bool {
	return a.cq.Preemption.WithinClusterQueue != "" && a.cq.Preemption.WithinClusterQueue != kueue.PreemptionPolicyNever
}

func (a *FlavorAssigner) canPreemptWhileBorrowing() bool {
	return (a.cq.Preemption.BorrowWithinCohort != nil && a.cq.Preemption.BorrowWithinCohort.Policy != kueue.BorrowWithinCohortPolicyNever) ||
		(a.enableFairSharing && a.cq.Preemption.ReclaimWithinCohort != kueue.PreemptionPolicyNever) ||
		a.usesConfigurablePreemption()
}

// usesConfigurablePreemption returns true if the ClusterQueue references a
// PreemptionConfig. The rules of a PreemptionConfig may select candidates
// independently of the quota-based restrictions, so preemption might be
// possible even if the ClusterQueue would borrow afterwards, and the classical
// preemption policies don't allow it. Whether any rule is actually triggered is
// determined by the preemption algorithm itself.
// TODO(#15893): stop widening canPreemptWhileBorrowing, leaving the borrowing
// relaxation to the ConfigurablePreemption rules alone, once ConfigurablePreemption
// covers the classical and Fair Sharing preemption and the three become mutually
// exclusive.
func (a *FlavorAssigner) usesConfigurablePreemption() bool {
	return features.Enabled(features.ConfigurablePreemptions) && a.cq.PreemptionConfigName != nil
}

func filterRequestedResources(req resources.Requests, allowList sets.Set[corev1.ResourceName]) resources.Requests {
	filtered := resources.NewRequests()
	req.ForEach(func(resName corev1.ResourceName, quantity resources.Amount) {
		if allowList.Has(resName) {
			filtered.Set(resName, quantity)
		}
	})
	return filtered
}

// NominationMapping pins the initial flavors during TAS and preemption-target-overlap
// recomputation. Keep that pin scoped to whichever recomputation is enabled.
func (a *FlavorAssigner) shouldRespectNominationMapping() bool {
	return len(a.wl.NominationMapping) > 0 &&
		(features.Enabled(features.RecomputeAssignmentUponPreemptionTargetsOverlap) ||
			(features.Enabled(features.TopologyAwareScheduling) &&
				features.Enabled(features.TASRecomputeAssignmentWithinSchedulingCycle)))
}

// shouldSkipBasedOnNominationMapping returns true if the flavor should be skipped to enforce stickiness.
// We stick to nominated flavors from the initial attempt to avoid flavor switching during recomputation.
//
// Note: Assumes NominationMapping is complete. If a resource is not requested by a pod set in the group,
// it returns "" which won't match fName. We rely on the upstream guarantee that at least one pod set
// in the group requests the resource and has a nominated flavor, otherwise it would incorrectly skip.
func (a *FlavorAssigner) shouldSkipBasedOnNominationMapping(log logr.Logger,
	fName kueue.ResourceFlavorReference,
	psIDs []int,
	resName corev1.ResourceName,
) bool {
	for _, psID := range psIDs {
		psName := a.wl.Obj.Spec.PodSets[psID].Name
		if fName == a.wl.NominationMapping[psName][resName] {
			log.V(5).Info("Found flavor in the nomination mapping - cannot skip", "podSet", psName, "resource", resName, "resourceFlavor", klog.KRef("", string(fName)))
			return false
		}
	}
	log.V(5).Info("Didn't find the flavor in the nomination mapping - skipping", "resource", resName, "resourceFlavor", klog.KRef("", string(fName)))
	return true
}
