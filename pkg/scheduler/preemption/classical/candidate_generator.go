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

package classical

import (
	"context"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/workload"
)

// Phase is a run of the iterator over a subset of the candidates. Every phase
// offers its candidates in the order of the candidates.
type Phase int

const (
	// PhaseEviction walks every candidate.
	PhaseEviction Phase = iota
	// PhaseInProgress walks the candidates whose eviction or partial
	// preemption is already in progress.
	PhaseInProgress
	// PhaseShrink walks the candidates that the shrink pass may take from: the
	// candidates of PhaseInProgress, and the candidates that partial preemption
	// may shrink.
	PhaseShrink
	numPhases
)

// CandidateIterator is the common interface for iterating over preemption
// candidates. Two implementations exist: the flat-list iterator and the
// cache-based segment/bucket iterator.
type CandidateIterator interface {
	NoCandidateFromOtherQueues() bool
	NoCandidateForHierarchicalReclaim() bool
	// Reset rewinds the run of the phase.
	Reset(phase Phase)
	// Next returns the next candidate of the run of the phase, its eviction
	// reason, and its rank in the order of the candidates.
	Next(phase Phase, borrow bool) (*workload.Info, string, int)
	// Compare orders two candidates that share a rank, the way the iterator
	// offers them: negative when a comes first.
	Compare(a, b *workload.Info) int
}

type candidateIterator struct {
	candidates []*candidateElem
	// borrowCandidates holds the order used by the borrowing pass when
	// AdmissionFairSharing is enabled. A nil value means the borrowing pass uses
	// the same order as candidates.
	borrowCandidates                  []*candidateElem
	frsNeedPreemption                 sets.Set[resources.FlavorResource]
	snapshot                          *schdcache.Snapshot
	noCandidateFromOtherQueues        bool
	noCandidateForHierarchicalReclaim bool
	hierarchicalReclaimCtx            *HierarchicalPreemptionCtx
	// runs holds the run of every phase: the ranks of the candidates of the
	// phase in the run over every candidate. PhaseEviction walks every
	// candidate, the other phases walk their ranks.
	runs [numPhases]candidateRun
}

// candidateRun is the state of the run of one phase of a candidateIterator.
// ranks and borrowRanks are the ranks of the candidates of the phase in the
// run over every candidate; PhaseEviction leaves them out, it walks them all.
type candidateRun struct {
	ranks       []int
	borrowRanks []int
	index       int
}

func (c *candidateIterator) NoCandidateFromOtherQueues() bool {
	return c.noCandidateFromOtherQueues
}

func (c *candidateIterator) NoCandidateForHierarchicalReclaim() bool {
	return c.noCandidateForHierarchicalReclaim
}

type candidateElem struct {
	wl *workload.Info
	// lca of this queue and cq (queue to which the new workload is submitted)
	lca *schdcache.CohortSnapshot
	// candidates above priority threshold cannot be preempted if at the same time
	// cq would borrow from other queues/cohorts
	preemptionVariant preemptionVariant
}

func WorkloadUsesResources(wl *workload.Info, frsNeedPreemption sets.Set[resources.FlavorResource]) bool {
	for _, ps := range wl.TotalRequests {
		for res, flv := range ps.Flavors {
			if frsNeedPreemption.Has(resources.FlavorResource{Flavor: flv, Resource: res}) {
				return true
			}
		}
	}
	return false
}

// canShrink tells whether partial preemption may shrink the workload: it has
// more Pods of a shrinkable PodSet than the retention floor.
func canShrink(wl *workload.Info) bool {
	_, ok := workload.PartialPreemptionPodSet(wl.Obj, wl.TotalRequests)
	return ok
}

// isInProgressCandidate tells whether an eviction or a partial preemption of
// the workload is already in progress.
func isInProgressCandidate(wl *workload.Info) bool {
	return workload.IsPreemptionInProgress(wl.Obj)
}

// phaseRanks returns the ranks of the candidates of every phase, in one pass
// over the candidates.
func phaseRanks(candidates []*candidateElem) (inProgress, shrink []int) {
	for i, c := range candidates {
		if isInProgressCandidate(c.wl) {
			inProgress = append(inProgress, i)
			shrink = append(shrink, i)
		} else if canShrink(c.wl) {
			shrink = append(shrink, i)
		}
	}
	return inProgress, shrink
}

// assume a prefix of the elements has condition WorkloadEvicted = true
func splitEvicted(workloads []*candidateElem) ([]*candidateElem, []*candidateElem) {
	firstFalse := sort.Search(len(workloads), func(i int) bool {
		return !workload.IsEvicted(workloads[i].wl.Obj)
	})
	return workloads[:firstFalse], workloads[firstFalse:]
}

// NewCandidateIterator creates a new iterator that yields candidate workloads for preemption
// The iterator can be used to perform two independent runs over the list of candidates:
// with and without borrowing. The runs are independent which means that the same candidates
// might be returned for both, but note that the candidates with borrowing are a subset of
// candidates without borrowing.
func NewCandidateIterator(
	ctx context.Context,
	hierarchicalReclaimCtx *HierarchicalPreemptionCtx,
	enabledAfs bool,
	frsNeedPreemption sets.Set[resources.FlavorResource],
	snapshot *schdcache.Snapshot,
	clock clock.Clock,
	ordering func(logr.Logger, bool, *workload.Info, *workload.Info, kueue.ClusterQueueReference, time.Time) int,
) CandidateIterator {
	if features.Enabled(features.ClassicalPreemptionCandidateOrderCache) {
		return newCacheCandidateIterator(ctx, hierarchicalReclaimCtx, enabledAfs, frsNeedPreemption, snapshot, clock, ordering)
	}
	return newCandidateIterator(hierarchicalReclaimCtx, enabledAfs, frsNeedPreemption, snapshot, clock, ordering)
}

func newCandidateIterator(
	hierarchicalReclaimCtx *HierarchicalPreemptionCtx,
	enabledAfs bool,
	frsNeedPreemption sets.Set[resources.FlavorResource],
	snapshot *schdcache.Snapshot,
	clock clock.Clock,
	ordering func(logr.Logger, bool, *workload.Info, *workload.Info, kueue.ClusterQueueReference, time.Time) int,
) *candidateIterator {
	// Use a single timestamp for all comparisons, like the cache-backed
	// iterator does, so that quotaReservationTime is evaluated consistently.
	now := clock.Now()
	preemptorCQ := hierarchicalReclaimCtx.Cq.Name
	cmp := func(a, b *candidateElem) int {
		return ordering(hierarchicalReclaimCtx.Log, enabledAfs, a.wl, b.wl, preemptorCQ, now)
	}
	sortCandidates := func(candidates []*candidateElem) []*candidateElem {
		return sortCandidateGroup(candidates, enabledAfs, cmp)
	}

	sameQueueCandidates := collectSameQueueCandidates(hierarchicalReclaimCtx)
	hierarchyCandidates, priorityCandidates := collectCandidatesForHierarchicalReclaim(hierarchicalReclaimCtx)

	candidates := evictedFirst(
		sortCandidates(hierarchyCandidates),
		sortCandidates(priorityCandidates),
		sortCandidates(sameQueueCandidates),
	)

	// One pass over the candidates fills the ranks of every phase. Without
	// partial preemption only PhaseEviction is walked, so no phase is built.
	partialPreemption := features.Enabled(features.PartialPreemption)
	var runs [numPhases]candidateRun
	if partialPreemption {
		runs[PhaseInProgress].ranks, runs[PhaseShrink].ranks = phaseRanks(candidates)
	}

	var borrowCandidates []*candidateElem
	if enabledAfs {
		// Only priorityCandidates can be ReclaimWithoutBorrowing: same-CQ
		// candidates are WithinCQ and hierarchy candidates are
		// HierarchicalReclaim. The cache-backed iterator skips them before
		// comparing the heads of the per-ClusterQueue buckets, so do the same
		// here, otherwise an ineligible head hides the next eligible candidate
		// of its ClusterQueue during the merge. Most cycles have no such
		// candidate, so avoid building a second order unless one is present.
		borrowPriorityCandidates := slices.DeleteFunc(slices.Clone(priorityCandidates), func(c *candidateElem) bool {
			return c.preemptionVariant == ReclaimWithoutBorrowing
		})
		if len(borrowPriorityCandidates) != len(priorityCandidates) {
			borrowCandidates = evictedFirst(
				hierarchyCandidates,
				sortCandidates(borrowPriorityCandidates),
				sameQueueCandidates,
			)
			if partialPreemption {
				runs[PhaseInProgress].borrowRanks, runs[PhaseShrink].borrowRanks = phaseRanks(borrowCandidates)
			}
		}
	}

	return &candidateIterator{
		frsNeedPreemption:                 frsNeedPreemption,
		snapshot:                          snapshot,
		candidates:                        candidates,
		borrowCandidates:                  borrowCandidates,
		runs:                              runs,
		noCandidateFromOtherQueues:        len(hierarchyCandidates) == 0 && len(priorityCandidates) == 0,
		noCandidateForHierarchicalReclaim: len(hierarchyCandidates) == 0,
		hierarchicalReclaimCtx:            hierarchicalReclaimCtx,
	}
}

// evictedFirst concatenates the groups with all evicted candidates first,
// preserving the relative order of the groups within each part.
func evictedFirst(groups ...[]*candidateElem) []*candidateElem {
	var evicted, nonEvicted []*candidateElem
	for _, group := range groups {
		evictedPrefix, rest := splitEvicted(group)
		evicted = append(evicted, evictedPrefix...)
		nonEvicted = append(nonEvicted, rest...)
	}
	return append(evicted, nonEvicted...)
}

// sortCandidateGroup orders one group of candidates for a single iterator pass.
// With AdmissionFairSharing the comparator is not transitive across
// ClusterQueues, so the candidates are merged per ClusterQueue instead of being
// sorted as one flat list. Otherwise a plain sort is enough.
func sortCandidateGroup(candidates []*candidateElem, enabledAfs bool, cmp func(a, b *candidateElem) int) []*candidateElem {
	if enabledAfs {
		sortPerClusterQueue(candidates, cmp)
		return candidates
	}
	slices.SortFunc(candidates, cmp)
	return candidates
}

// sortPerClusterQueue orders candidates across ClusterQueues while keeping the
// LocalQueue usage ordering within each of them. ClusterQueue names break ties
// between heads, so the merge is independent of map iteration order.
func sortPerClusterQueue(candidates []*candidateElem, cmp func(a, b *candidateElem) int) {
	byCQ := make(map[kueue.ClusterQueueReference][]*candidateElem, len(candidates))
	for _, candidate := range candidates {
		byCQ[candidate.wl.ClusterQueue] = append(byCQ[candidate.wl.ClusterQueue], candidate)
	}
	queues := make([][]*candidateElem, 0, len(byCQ))
	for _, cq := range slices.Sorted(maps.Keys(byCQ)) {
		slices.SortFunc(byCQ[cq], cmp)
		queues = append(queues, byCQ[cq])
	}
	for i := range candidates {
		best := 0
		for j := range queues {
			if cmp(queues[j][0], queues[best][0]) < 0 {
				best = j
			}
		}
		candidates[i] = queues[best][0]
		queues[best] = queues[best][1:]
		if len(queues[best]) == 0 {
			queues = slices.Delete(queues, best, best+1)
		}
	}
}

// Next returns the next candidate of the run of the phase, with the reason for
// eviction and its rank in the order of the candidates.
func (c *candidateIterator) Next(phase Phase, borrow bool) (*workload.Info, string, int) {
	candidates, ranks := c.candidates, c.runs[phase].ranks
	if borrow && c.borrowCandidates != nil {
		candidates, ranks = c.borrowCandidates, c.runs[phase].borrowRanks
	}
	run := &c.runs[phase]
	var rank int
	switch {
	case phase == PhaseEviction:
		// The eviction phase walks every candidate.
		if run.index >= len(candidates) {
			return nil, "", 0
		}
		rank = run.index
	case run.index < len(ranks):
		rank = ranks[run.index]
	default:
		return nil, "", 0
	}
	candidate := candidates[rank]
	run.index++
	if !c.candidateIsValid(candidate, borrow) {
		return c.Next(phase, borrow)
	}
	return candidate.wl, candidate.preemptionVariant.PreemptionReason(), rank
}

// candidateIsValid checks if candidate is valid,
// as eg. some candidates can only be considered without borrowing
// Also, preemption of candidates might invalidate other candidates
func (c *candidateIterator) candidateIsValid(candidate *candidateElem, borrow bool) bool {
	if c.hierarchicalReclaimCtx.Cq.Name == candidate.wl.ClusterQueue {
		return true
	}
	if borrow && candidate.preemptionVariant == ReclaimWithoutBorrowing {
		return false
	}
	cq := c.snapshot.ClusterQueue(candidate.wl.ClusterQueue)
	// The candidate cannot be preempted once its ClusterQueue, or a cohort
	// between it and the lca, is back within its nominal quota.
	return !isAnyNodeBelowAncestorWithinNominal(cq, candidate.lca, c.frsNeedPreemption)
}

// isAnyNodeBelowAncestorWithinNominal tells whether cq, or a cohort between cq
// and its ancestor, is within its nominal quota in the given resources. The
// ancestor itself is not checked.
func isAnyNodeBelowAncestorWithinNominal(cq *schdcache.ClusterQueueSnapshot, ancestor *schdcache.CohortSnapshot, frs sets.Set[resources.FlavorResource]) bool {
	if schdcache.IsWithinNominalInResources(cq, frs) {
		return true
	}
	// we don't go all the way to the root but only to the ancestor
	for node := range cq.PathParentToRoot() {
		if node == ancestor {
			break
		}
		if schdcache.IsWithinNominalInResources(node, frs) {
			return true
		}
	}
	return false
}

// Reset rewinds the run of the phase. It is required to reset the iterator
// before each run.
func (c *candidateIterator) Reset(phase Phase) {
	c.runs[phase].index = 0
}

// Compare orders two candidates that share a rank. This iterator gives every
// candidate a rank of its own, so no two candidates share one.
func (c *candidateIterator) Compare(a, b *workload.Info) int {
	return 0
}
