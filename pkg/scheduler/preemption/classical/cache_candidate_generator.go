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
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utilheap "sigs.k8s.io/kueue/pkg/util/heap"
	"sigs.k8s.io/kueue/pkg/workload"
)

const numSegments = 6

// cacheCandidateIterator is the cache-backed implementation of CandidateIterator.
// It consumes a per-CQ sorted order from CandidateOrderCache through a
// lazy segment/bucket k-way merge.
type cacheCandidateIterator struct {
	// runs holds the run of every phase over the segments of the iterator.
	runs [numPhases]segmentRun
	cmp  schdcache.CandidateOrderComparator

	frsNeedPreemption                 sets.Set[resources.FlavorResource]
	noCandidateFromOtherQueues        bool
	noCandidateForHierarchicalReclaim bool
	hierarchicalReclaimCtx            *HierarchicalPreemptionCtx
}

// segmentRun is the state of one run over the segments of an iterator. For each
// of the numSegments consumption stages it holds the list of per-ClusterQueue
// buckets that contribute candidates to that stage. Within a segment every
// bucket belongs to the same category, so the segment's output is the ordered
// merge of its buckets.
type segmentRun struct {
	segments     [numSegments][]*bucket
	segmentIndex int
	segmentHeap  *utilheap.Heap[bucket, int]
	// pending is the last returned bucket, whose next eligible head must be
	// found after the caller has updated the snapshot. Callers remove yielded
	// workloads; quota changes in other buckets are checked when they are popped.
	pending *bucket
}

func (c *cacheCandidateIterator) NoCandidateFromOtherQueues() bool {
	return c.noCandidateFromOtherQueues
}

func (c *cacheCandidateIterator) NoCandidateForHierarchicalReclaim() bool {
	return c.noCandidateForHierarchicalReclaim
}

// bucket is a single ClusterQueue's contribution to one segment: its
// per-ClusterQueue classification (cq, lca, isSameQueue,
// hasHierarchicalAdvantage) plus a forward cursor over that CQ's cycle-level
// ordered candidates.
//
// bucket is used only by cacheCandidateIterator.
type bucket struct {
	cq                       *schdcache.ClusterQueueSnapshot
	lca                      *schdcache.CohortSnapshot
	isSameQueue              bool
	hasHierarchicalAdvantage bool
	sortedWorkloads          []*workload.Info
	idx                      int
	// heapOrder is the bucket's position in its segment. It keys the bucket in
	// segmentHeap and breaks ties between equal heads.
	heapOrder int
}

func bucketHeapOrder(b *bucket) int {
	return b.heapOrder
}

func (b *bucket) empty() bool {
	return b.idx >= len(b.sortedWorkloads)
}

// top returns the workload at the current cursor position. Callers must ensure
// idx points to a workload that is still present in the snapshot.
func (b *bucket) top() *workload.Info {
	return b.sortedWorkloads[b.idx]
}

// advance moves the bucket cursor to the next cached workload.
// Snapshot membership and eligibility are checked by advanceToEligible.
func (b *bucket) advance() {
	b.idx++
}

// drain marks the bucket exhausted (used by whole-bucket pruning).
func (b *bucket) drain() {
	b.idx = len(b.sortedWorkloads)
}

// reset rewinds to the starting position for the next borrow run.
func (b *bucket) reset() {
	b.idx = 0
}

// buildBuckets turns a list of classified ClusterQueues into their evicted and
// non-evicted buckets, one bucket each per CQ.
func buildBuckets(classes []classifiedClusterQueue) (evicted, nonEvicted []*bucket) {
	for _, cc := range classes {
		ev, nonEv := buckets(cc, cc.eviction)
		evicted = append(evicted, ev...)
		nonEvicted = append(nonEvicted, nonEv...)
	}
	return evicted, nonEvicted
}

func newBucket(cc classifiedClusterQueue, sortedWorkloads []*workload.Info) *bucket {
	return &bucket{
		cq:                       cc.cq,
		lca:                      cc.lca,
		isSameQueue:              cc.isSameQueue,
		hasHierarchicalAdvantage: cc.hasHierarchicalAdvantage,
		sortedWorkloads:          sortedWorkloads,
	}
}

// buckets splits a ClusterQueue's ordered candidates into evicted and
// non-evicted buckets.
func buckets(cc classifiedClusterQueue, candidates schdcache.PhaseCandidates) (evicted, nonEvicted []*bucket) {
	workloads, evictedCount := candidates.Workloads, candidates.EvictedCount
	if len(workloads) == 0 {
		return nil, nil
	}
	if evictedCount > 0 {
		evicted = append(evicted, newBucket(cc, workloads[:evictedCount]))
	}
	if evictedCount < len(workloads) {
		nonEvicted = append(nonEvicted, newBucket(cc, workloads[evictedCount:]))
	}
	return evicted, nonEvicted
}

// noRealCandidate reports whether none of these classes holds a preemptible
// workload, i.e. every workload classifies as Never.
func noRealCandidate(ctx *HierarchicalPreemptionCtx, classes []classifiedClusterQueue) bool {
	for _, cc := range classes {
		for _, cachedWl := range cc.eviction.Workloads {
			wl, ok := cc.cq.Workloads[workload.Key(cachedWl.Obj)]
			if !ok {
				continue
			}
			if classifyPreemptionVariant(ctx, wl, cc.hasHierarchicalAdvantage) != Never {
				return false
			}
		}
	}
	return true
}

func newCacheCandidateIterator(
	ctx context.Context,
	hierarchicalReclaimCtx *HierarchicalPreemptionCtx,
	enabledAfs bool,
	frsNeedPreemption sets.Set[resources.FlavorResource],
	snapshot *schdcache.Snapshot,
	clock clock.Clock,
	ordering func(logr.Logger, bool, *workload.Info, *workload.Info, kueue.ClusterQueueReference, time.Time) int,
) *cacheCandidateIterator {
	now := clock.Now()
	preemptorCQ := hierarchicalReclaimCtx.Cq.Name
	cmp := func(a, b *workload.Info) int {
		return ordering(hierarchicalReclaimCtx.Log, enabledAfs, a, b, preemptorCQ, now)
	}
	cache := snapshot.CandidateOrder()

	sameQueueClasses := collectSameQueueCQ(hierarchicalReclaimCtx)
	hierarchyClasses, priorityClasses := collectHierarchicalReclaimCQs(hierarchicalReclaimCtx)
	attachSortedWorkloads(ctx, cache, cmp, sameQueueClasses, hierarchyClasses, priorityClasses)

	evictedHierarchy, nonEvictedHierarchy := buildBuckets(hierarchyClasses)
	evictedPriority, nonEvictedPriority := buildBuckets(priorityClasses)
	evictedSameQueue, nonEvictedSameQueue := buildBuckets(sameQueueClasses)

	noHierarchyCandidate := noRealCandidate(hierarchicalReclaimCtx, hierarchyClasses)

	segments := [numSegments][]*bucket{
		evictedHierarchy, evictedPriority, evictedSameQueue,
		nonEvictedHierarchy, nonEvictedPriority, nonEvictedSameQueue,
	}
	// Without partial preemption only PhaseEviction is walked, so no phase is
	// built. The candidates of a phase come from the cached order of every
	// ClusterQueue, so that a phase is built once per scheduling cycle.
	var inProgressSegments, shrinkSegments [numSegments][]*bucket
	if features.Enabled(features.PartialPreemption) {
		groups := [numSegments / 2][]classifiedClusterQueue{hierarchyClasses, priorityClasses, sameQueueClasses}
		for i, classes := range groups {
			for _, cc := range classes {
				evicted, nonEvicted := buckets(cc, cc.inProgress)
				inProgressSegments[i] = append(inProgressSegments[i], evicted...)
				inProgressSegments[i+numSegments/2] = append(inProgressSegments[i+numSegments/2], nonEvicted...)
				evicted, nonEvicted = buckets(cc, cc.shrink)
				shrinkSegments[i] = append(shrinkSegments[i], evicted...)
				shrinkSegments[i+numSegments/2] = append(shrinkSegments[i+numSegments/2], nonEvicted...)
			}
		}
	}

	return &cacheCandidateIterator{
		runs: [numPhases]segmentRun{
			PhaseEviction:   {segments: segments},
			PhaseInProgress: {segments: inProgressSegments},
			PhaseShrink:     {segments: shrinkSegments},
		},
		cmp:                               cmp,
		frsNeedPreemption:                 frsNeedPreemption,
		noCandidateFromOtherQueues:        noHierarchyCandidate && noRealCandidate(hierarchicalReclaimCtx, priorityClasses),
		noCandidateForHierarchicalReclaim: noHierarchyCandidate,
		hierarchicalReclaimCtx:            hierarchicalReclaimCtx,
	}
}

// lessBuckets orders buckets by their heads, and keeps the segment order of
// buckets whose heads compare equal.
func (c *cacheCandidateIterator) lessBuckets(a, b *bucket) bool {
	if cmp := c.cmp(a.top(), b.top()); cmp != 0 {
		return cmp < 0
	}
	return a.heapOrder < b.heapOrder
}

func (c *cacheCandidateIterator) next(run *segmentRun, borrow bool) (*workload.Info, string, int) {
	if run.pending != nil {
		if _, ok := c.advanceToEligible(run.pending, borrow); ok {
			run.segmentHeap.PushOrUpdate(run.pending)
		}
		run.pending = nil
	}
	for run.segmentIndex < numSegments {
		if len(run.segments[run.segmentIndex]) == 0 {
			run.segmentIndex++
			continue
		}
		if run.segmentHeap == nil {
			c.initSegmentHeap(run, borrow)
		}
		for run.segmentHeap.Len() > 0 {
			b := run.segmentHeap.Pop()
			variant, ok := c.advanceToEligible(b, borrow)
			if !ok {
				continue
			}

			// A bucket's head can change while earlier preemptions update the
			// snapshot. Reinsert it when its new head is no longer the minimum.
			if head := run.segmentHeap.Peek(); head != nil && c.lessBuckets(head, b) {
				run.segmentHeap.PushOrUpdate(b)
				continue
			}

			wl := b.top()
			b.advance()
			if !b.empty() {
				// Push the bucket back in the next Next(), keyed by its next eligible
				// head. With AFS, the ordering is not transitive across ClusterQueues,
				// so keying the bucket by an ineligible head could misplace it.
				run.pending = b
			}
			return wl, variant.PreemptionReason(), run.segmentIndex
		}
		run.segmentIndex++
		run.segmentHeap = nil
	}
	return nil, "", 0
}

// Next returns the next candidate of the run of the phase, its eviction reason,
// and the rank of the segment that offered it.
func (c *cacheCandidateIterator) Next(phase Phase, borrow bool) (*workload.Info, string, int) {
	return c.next(&c.runs[phase], borrow)
}

func (c *cacheCandidateIterator) initSegmentHeap(run *segmentRun, borrow bool) {
	run.segmentHeap = utilheap.New(bucketHeapOrder, c.lessBuckets)
	for i, b := range run.segments[run.segmentIndex] {
		b.heapOrder = i
		if _, ok := c.advanceToEligible(b, borrow); ok {
			run.segmentHeap.PushOrUpdate(b)
		}
	}
}

// advanceToEligible skips candidates that cannot be returned in the current run
// and leaves the first eligible candidate at the bucket head.
func (c *cacheCandidateIterator) advanceToEligible(b *bucket, borrow bool) (preemptionVariant, bool) {
	if b.empty() {
		return Never, false
	}
	// Whole-bucket pruning: once a target CQ (or a node on its path up
	// to the lca) is back within nominal, none of its remaining
	// candidates can be preempted, so drop the entire bucket.
	if !b.isSameQueue && isAnyNodeBelowAncestorWithinNominal(b.cq, b.lca, c.frsNeedPreemption) {
		b.drain()
		return Never, false
	}

	for !b.empty() {
		cachedWorkload := b.top()
		if _, ok := b.cq.Workloads[workload.Key(cachedWorkload.Obj)]; !ok {
			b.advance()
			continue
		}
		variant := classifyPreemptionVariant(c.hierarchicalReclaimCtx, cachedWorkload, b.hasHierarchicalAdvantage)
		if variant != Never && (!borrow || variant != ReclaimWithoutBorrowing) {
			return variant, true
		}
		b.advance()
	}
	return Never, false
}

// Reset rewinds the run of the phase.
func (c *cacheCandidateIterator) Reset(phase Phase) {
	resetRun(&c.runs[phase])
}

func resetRun(run *segmentRun) {
	run.segmentIndex = 0
	run.segmentHeap = nil
	run.pending = nil
	for _, seg := range run.segments {
		for _, b := range seg {
			b.reset()
		}
	}
}

// Compare orders two candidates that share a rank, the way the iterator
// offers them: negative when a comes first.
//
// With AdmissionFairSharing the ordering is not transitive across
// ClusterQueues, so the merge can offer two candidates that compare equal here
// in another order.
func (c *cacheCandidateIterator) Compare(a, b *workload.Info) int {
	return c.cmp(a, b)
}

// attachSortedWorkloads warms the cycle-level ordering for every distinct
// classified ClusterQueue concurrently, then fills in each class's
// phase candidate sets from the cache. Warming first makes the subsequent Get
// calls cache hits.
func attachSortedWorkloads(ctx context.Context, cache *schdcache.CandidateOrderCache, cmp schdcache.CandidateOrderComparator, groups ...[]classifiedClusterQueue) {
	seen := sets.New[kueue.ClusterQueueReference]()
	var cqs []*schdcache.ClusterQueueSnapshot
	add := func(cq *schdcache.ClusterQueueSnapshot) {
		if seen.Has(cq.Name) {
			return
		}
		seen.Insert(cq.Name)
		cqs = append(cqs, cq)
	}
	for _, g := range groups {
		for i := range g {
			add(g[i].cq)
		}
	}
	cache.Warm(ctx, cqs, cmp)

	for _, g := range groups {
		for i := range g {
			g[i].eviction, g[i].inProgress, g[i].shrink = cache.Get(g[i].cq, cmp)
		}
	}
}
