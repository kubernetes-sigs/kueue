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

// CandidateIterator is the common interface for iterating over preemption
// candidates. Two implementations exist: the flat-list iterator and the
// cache-based segment/bucket iterator.
type CandidateIterator interface {
	NoCandidateFromOtherQueues() bool
	NoCandidateForHierarchicalReclaim() bool
	Reset()
	Next(borrow bool) (*workload.Info, string)
}

type candidateIterator struct {
	// groups holds the candidates in the order in which the groups are consumed.
	// The output of a group is the ordered merge of its queues.
	groups                            [][]*candidateQueue
	groupIndex                        int
	cmp                               func(a, b *candidateElem) int
	frsNeedPreemption                 sets.Set[resources.FlavorResource]
	snapshot                          *schdcache.Snapshot
	noCandidateFromOtherQueues        bool
	noCandidateForHierarchicalReclaim bool
	hierarchicalReclaimCtx            *HierarchicalPreemptionCtx
}

func (c *candidateIterator) NoCandidateFromOtherQueues() bool {
	return c.noCandidateFromOtherQueues
}

func (c *candidateIterator) NoCandidateForHierarchicalReclaim() bool {
	return c.noCandidateForHierarchicalReclaim
}

// candidateQueue is a sorted list of candidates with a forward cursor.
type candidateQueue struct {
	candidates []*candidateElem
	idx        int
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

	sameQueueCandidates := collectSameQueueCandidates(hierarchicalReclaimCtx)
	hierarchyCandidates, priorityCandidates := collectCandidatesForHierarchicalReclaim(hierarchicalReclaimCtx)

	// All evicted candidates come first, in the same order of categories.
	var evicted, nonEvicted [][]*candidateQueue
	for _, candidates := range [][]*candidateElem{hierarchyCandidates, priorityCandidates, sameQueueCandidates} {
		evictedQueues, nonEvictedQueues := buildCandidateQueues(candidates, enabledAfs, cmp)
		evicted = append(evicted, evictedQueues)
		nonEvicted = append(nonEvicted, nonEvictedQueues)
	}

	return &candidateIterator{
		groups:                            append(evicted, nonEvicted...),
		cmp:                               cmp,
		frsNeedPreemption:                 frsNeedPreemption,
		snapshot:                          snapshot,
		noCandidateFromOtherQueues:        len(hierarchyCandidates) == 0 && len(priorityCandidates) == 0,
		noCandidateForHierarchicalReclaim: len(hierarchyCandidates) == 0,
		hierarchicalReclaimCtx:            hierarchicalReclaimCtx,
	}
}

// buildCandidateQueues sorts one category of candidates and splits it into the
// queues of its evicted and of its non-evicted group.
// With AdmissionFairSharing the comparator is not transitive across
// ClusterQueues, so every ClusterQueue gets its own queue.
// Otherwise one queue is enough.
func buildCandidateQueues(candidates []*candidateElem, enabledAfs bool, cmp func(a, b *candidateElem) int) (evicted, nonEvicted []*candidateQueue) {
	lists := [][]*candidateElem{candidates}
	if enabledAfs {
		lists = splitPerClusterQueue(candidates)
	}
	for _, list := range lists {
		slices.SortFunc(list, cmp)
		evictedPrefix, rest := splitEvicted(list)
		if len(evictedPrefix) > 0 {
			evicted = append(evicted, &candidateQueue{candidates: evictedPrefix})
		}
		if len(rest) > 0 {
			nonEvicted = append(nonEvicted, &candidateQueue{candidates: rest})
		}
	}
	return evicted, nonEvicted
}

// splitPerClusterQueue groups the candidates by ClusterQueue.
// The lists are ordered by ClusterQueue name, so the merge is independent of map
// iteration order.
func splitPerClusterQueue(candidates []*candidateElem) [][]*candidateElem {
	byCQ := make(map[kueue.ClusterQueueReference][]*candidateElem, len(candidates))
	for _, candidate := range candidates {
		byCQ[candidate.wl.ClusterQueue] = append(byCQ[candidate.wl.ClusterQueue], candidate)
	}
	lists := make([][]*candidateElem, 0, len(byCQ))
	for _, cq := range slices.Sorted(maps.Keys(byCQ)) {
		lists = append(lists, byCQ[cq])
	}
	return lists
}

// popFirst removes and returns the first valid candidate across the queues, or
// nil if there is none.
// Invalid candidates are skipped before the heads are compared, like in the
// cache-backed iterator, otherwise an invalid head hides the next valid
// candidate of its ClusterQueue during the merge.
func popFirst(queues []*candidateQueue, cmp func(a, b *candidateElem) int, isValid func(*candidateElem) bool) *candidateElem {
	var first *candidateElem
	var firstQueue *candidateQueue
	for _, q := range queues {
		for q.idx < len(q.candidates) && !isValid(q.candidates[q.idx]) {
			q.idx++
		}
		if q.idx < len(q.candidates) && (first == nil || cmp(q.candidates[q.idx], first) < 0) {
			first, firstQueue = q.candidates[q.idx], q
		}
	}
	if first != nil {
		firstQueue.idx++
	}
	return first
}

// Next allows to iterate over the ordered sequence of candidates, with the reason
// for eviction returned together with a candidate.
func (c *candidateIterator) Next(borrow bool) (*workload.Info, string) {
	isValid := func(candidate *candidateElem) bool {
		return c.candidateIsValid(candidate, borrow)
	}
	for ; c.groupIndex < len(c.groups); c.groupIndex++ {
		if candidate := popFirst(c.groups[c.groupIndex], c.cmp, isValid); candidate != nil {
			return candidate.wl, candidate.preemptionVariant.PreemptionReason()
		}
	}
	return nil, ""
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
	return isReclaimable(cq, candidate.lca, candidate.wl, c.frsNeedPreemption)
}

// isReclaimable tells whether wl, admitted in cq, uses at least one of the given
// resources in which cq is above its nominal quota.
// The same has to hold for every cohort between cq and its ancestor.
// Each of these levels is checked on its own, so the resource may differ between them.
func isReclaimable(cq *schdcache.ClusterQueueSnapshot, ancestor *schdcache.CohortSnapshot, wl *workload.Info, frs sets.Set[resources.FlavorResource]) bool {
	if !usesBorrowedResource(wl, cq, frs) {
		return false
	}
	for node := range cq.PathParentToRoot() {
		if node == ancestor {
			break
		}
		if !usesBorrowedResource(wl, node, frs) {
			return false
		}
	}
	return true
}

// usesBorrowedResource tells whether wl uses at least one of the given resources
// in which node is above its nominal quota.
// The flavors stay assigned after all pods of a PodSet become reclaimable, so
// only a positive request counts as usage.
func usesBorrowedResource(wl *workload.Info, node interface {
	Borrowing(resources.FlavorResource) bool
}, frs sets.Set[resources.FlavorResource]) bool {
	for _, ps := range wl.TotalRequests {
		if ps.Requests == nil {
			continue
		}
		for res, flv := range ps.Flavors {
			fr := resources.FlavorResource{Flavor: flv, Resource: res}
			if frs.Has(fr) && ps.Requests.ResourceValue(res).Sign() > 0 && node.Borrowing(fr) {
				return true
			}
		}
	}
	return false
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

// Reset moves the candidate iterator back to the starting position.
// It is required to reset the iterator before each run.
func (c *candidateIterator) Reset() {
	c.groupIndex = 0
	for _, queues := range c.groups {
		for _, q := range queues {
			q.idx = 0
		}
	}
}
