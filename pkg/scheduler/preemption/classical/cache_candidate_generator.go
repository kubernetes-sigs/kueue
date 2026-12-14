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
	"iter"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/resources"
	utilheap "sigs.k8s.io/kueue/pkg/util/heap"
	"sigs.k8s.io/kueue/pkg/workload"
)

const numSegments = 6

// cacheCandidateIterator is the cache-backed implementation of CandidateIterator.
// It consumes a per-CQ sorted order from CandidateOrderCache through a
// lazy segment/bucket k-way merge.
type cacheCandidateIterator struct {
	// segments holds, for each of the numSegments consumption stages, the list
	// of per-ClusterQueue buckets that contribute candidates to that stage.
	// Within a segment every bucket belongs to the same category, so the
	// segment's output is the ordered merge of its buckets.
	segments     [numSegments][]*bucket
	segmentIndex int
	segmentHeap  *utilheap.Heap[bucket, int]
	cmp          schdcache.CandidateOrderComparator
	// pending is the bucket of the candidate that top returned, whose next
	// eligible head must be found after the caller has updated the snapshot.
	// Callers remove yielded workloads; quota changes in other buckets are
	// checked when they are popped.
	pending *bucket
	// current is the candidate that top returned and next has not consumed yet.
	current    bandMember
	hasCurrent bool

	frsNeedPreemption                 sets.Set[resources.FlavorResource]
	noCandidateFromOtherQueues        bool
	noCandidateForHierarchicalReclaim bool
	hierarchicalReclaimCtx            *HierarchicalPreemptionCtx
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
		if len(cc.sortedWorkloads) == 0 {
			continue
		}
		ev, nonEv := cc.sortedWorkloads[:cc.evictedCount], cc.sortedWorkloads[cc.evictedCount:]
		if len(ev) > 0 {
			evicted = append(evicted, newBucket(cc, ev))
		}
		if len(nonEv) > 0 {
			nonEvicted = append(nonEvicted, newBucket(cc, nonEv))
		}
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

// noRealCandidate reports whether none of these classes holds a preemptible
// workload, i.e. every workload classifies as Never.
func noRealCandidate(ctx *HierarchicalPreemptionCtx, classes []classifiedClusterQueue) bool {
	for _, cc := range classes {
		for _, cachedWl := range cc.sortedWorkloads {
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

	return &cacheCandidateIterator{
		segments: [numSegments][]*bucket{
			evictedHierarchy, evictedPriority, evictedSameQueue,
			nonEvictedHierarchy, nonEvictedPriority, nonEvictedSameQueue,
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

func (c *cacheCandidateIterator) Next(borrow bool) (*workload.Info, string) {
	m, ok := c.top(borrow)
	if !ok {
		return nil, ""
	}
	c.next(borrow)
	return m.wl, m.reason
}

// top returns the candidate at the cursor without consuming it. It implements
// segmentCursor. The bucket of the candidate stays in pending, so that the
// caller can update the snapshot before next is called.
func (c *cacheCandidateIterator) top(borrow bool) (bandMember, bool) {
	if c.hasCurrent {
		return c.current, true
	}
	if c.pending != nil {
		if _, ok := c.advanceToEligible(c.pending, borrow); ok {
			c.segmentHeap.PushOrUpdate(c.pending)
		}
		c.pending = nil
	}
	for c.segmentIndex < numSegments {
		if len(c.segments[c.segmentIndex]) == 0 {
			c.segmentIndex++
			continue
		}
		if c.segmentHeap == nil {
			c.initSegmentHeap(borrow)
		}
		for c.segmentHeap.Len() > 0 {
			b := c.segmentHeap.Pop()
			variant, ok := c.advanceToEligible(b, borrow)
			if !ok {
				continue
			}

			// A bucket's head can change while earlier preemptions update the
			// snapshot. Reinsert it when its new head is no longer the minimum.
			if head := c.segmentHeap.Peek(); head != nil && c.lessBuckets(head, b) {
				c.segmentHeap.PushOrUpdate(b)
				continue
			}

			// Push the bucket back in the next top(), keyed by its next eligible
			// head. With AFS, the ordering is not transitive across ClusterQueues,
			// so keying the bucket by an ineligible head could misplace it.
			c.pending = b
			c.current = bandMember{wl: b.top(), reason: variant.PreemptionReason(), segment: c.segmentIndex}
			c.hasCurrent = true
			return c.current, true
		}
		c.segmentIndex++
		c.segmentHeap = nil
	}
	return bandMember{}, false
}

// next consumes the candidate that top returned. It implements segmentCursor.
func (c *cacheCandidateIterator) next(borrow bool) {
	if !c.hasCurrent {
		if _, ok := c.top(borrow); !ok {
			return
		}
	}
	c.hasCurrent = false
	c.pending.advance()
	if c.pending.empty() {
		c.pending = nil
	}
}

func (c *cacheCandidateIterator) Bands(borrow bool) iter.Seq[Band] {
	return iterBands(c, c.hierarchicalReclaimCtx.Log, borrow)
}

// cursorState is a position of the iterator. Next moves the segment index, the
// pending bucket, the heap and the bucket cursors, so save copies all four.
type cursorState struct {
	segmentIndex int
	pending      *bucket
	// heap holds the buckets of segmentHeap, nil if there is no segment heap.
	heap []*bucket
	// cursors holds the idx of every bucket, in segments order.
	cursors []int
}

// save returns a function restoring the current position of the iterator. It
// implements segmentCursor.
func (c *cacheCandidateIterator) save() func() {
	state := cursorState{segmentIndex: c.segmentIndex, pending: c.pending}
	if c.segmentHeap != nil {
		state.heap = c.segmentHeap.List()
	}
	for _, seg := range c.segments {
		for _, b := range seg {
			state.cursors = append(state.cursors, b.idx)
		}
	}
	return func() {
		c.segmentIndex, c.pending = state.segmentIndex, state.pending
		// Drop the memoized candidate so that top re-checks eligibility against
		// the snapshot as it is now, which may have changed since the save.
		c.hasCurrent = false
		i := 0
		for _, seg := range c.segments {
			for _, b := range seg {
				b.idx = state.cursors[i]
				i++
			}
		}
		c.segmentHeap = nil
		if state.heap != nil {
			c.segmentHeap = utilheap.New(bucketHeapOrder, c.lessBuckets)
			for _, b := range state.heap {
				c.segmentHeap.PushOrUpdate(b)
			}
		}
	}
}

// peek returns the candidate that Next would return and the function that
// consumes it, leaving the position unchanged. It implements segmentCursor.
func (c *cacheCandidateIterator) peek(borrow bool) (bandMember, func(), bool) {
	restore := c.save()
	wl, reason := c.Next(borrow)
	if wl == nil {
		restore()
		return bandMember{}, nil, false
	}
	// Next returns the workload of the segment it stopped at.
	member := bandMember{wl: wl, reason: reason, segment: c.segmentIndex}
	restore()
	return member, func() { c.Next(borrow) }, true
}

func (c *cacheCandidateIterator) initSegmentHeap(borrow bool) {
	c.segmentHeap = utilheap.New(bucketHeapOrder, c.lessBuckets)
	for i, b := range c.segments[c.segmentIndex] {
		b.heapOrder = i
		if _, ok := c.advanceToEligible(b, borrow); ok {
			c.segmentHeap.PushOrUpdate(b)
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

func (c *cacheCandidateIterator) Reset() {
	c.segmentIndex = 0
	c.segmentHeap = nil
	c.pending = nil
	c.hasCurrent = false
	for _, seg := range c.segments {
		for _, b := range seg {
			b.reset()
		}
	}
}

// attachSortedWorkloads warms the cycle-level ordering for every distinct
// classified ClusterQueue concurrently, then fills in each class's
// sortedWorkloads slice from the cache. Warming first makes the subsequent Get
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
			g[i].sortedWorkloads, g[i].evictedCount = cache.Get(g[i].cq, cmp)
		}
	}
}
