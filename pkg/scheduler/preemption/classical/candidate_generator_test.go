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
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func evictedInfo(t *testing.T, name string, evicted bool) *workload.Info {
	t.Helper()
	_, log := utiltesting.ContextWithLog(t)
	wl := utiltestingapi.MakeWorkload(name, "ns")
	if evicted {
		wl = wl.Condition(metav1.Condition{
			Type:               kueue.WorkloadEvicted,
			Status:             metav1.ConditionTrue,
			Reason:             "test",
			LastTransitionTime: metav1.NewTime(time.Now()),
		})
	}
	return workload.NewInfo(log, wl.Obj())
}

func byName(a, b *workload.Info) int {
	return strings.Compare(a.Obj.Name, b.Obj.Name)
}

func byNameWithBTie(a, b *workload.Info) int {
	if strings.HasPrefix(a.Obj.Name, "b") && strings.HasPrefix(b.Obj.Name, "b") {
		return 0
	}
	return strings.Compare(a.Obj.Name, b.Obj.Name)
}

func makeWorkloadCQ(infos []*workload.Info) *schdcache.ClusterQueueSnapshot {
	cq := &schdcache.ClusterQueueSnapshot{
		Workloads: make(map[workload.Reference]*workload.Info, len(infos)),
	}
	for _, wl := range infos {
		cq.Workloads[workload.Key(wl.Obj)] = wl
	}
	return cq
}

func segmentBucket(sortedWorkloads []*workload.Info, advantage bool) *bucket {
	b := &bucket{
		cq:                       makeWorkloadCQ(sortedWorkloads),
		isSameQueue:              true,
		hasHierarchicalAdvantage: advantage,
		sortedWorkloads:          sortedWorkloads,
	}
	return b
}

func drainIter(it CandidateIterator, borrow bool) []string {
	var got []string
	for {
		wl, _ := it.Next(borrow)
		if wl == nil {
			break
		}
		got = append(got, wl.Obj.Name)
	}
	return got
}

func BenchmarkCacheCandidateIteratorDrain(b *testing.B) {
	for name, tc := range map[string]struct {
		clusterQueues   int
		candidatesPerCQ int
	}{
		"clusterQueues=1/candidatesPerCQ=1":    {clusterQueues: 1, candidatesPerCQ: 1},
		"clusterQueues=2/candidatesPerCQ=1":    {clusterQueues: 2, candidatesPerCQ: 1},
		"clusterQueues=4/candidatesPerCQ=1":    {clusterQueues: 4, candidatesPerCQ: 1},
		"clusterQueues=8/candidatesPerCQ=1":    {clusterQueues: 8, candidatesPerCQ: 1},
		"clusterQueues=10/candidatesPerCQ=1":   {clusterQueues: 10, candidatesPerCQ: 1},
		"clusterQueues=16/candidatesPerCQ=1":   {clusterQueues: 16, candidatesPerCQ: 1},
		"clusterQueues=100/candidatesPerCQ=1":  {clusterQueues: 100, candidatesPerCQ: 1},
		"clusterQueues=1/candidatesPerCQ=10":   {clusterQueues: 1, candidatesPerCQ: 10},
		"clusterQueues=2/candidatesPerCQ=10":   {clusterQueues: 2, candidatesPerCQ: 10},
		"clusterQueues=4/candidatesPerCQ=10":   {clusterQueues: 4, candidatesPerCQ: 10},
		"clusterQueues=8/candidatesPerCQ=10":   {clusterQueues: 8, candidatesPerCQ: 10},
		"clusterQueues=10/candidatesPerCQ=10":  {clusterQueues: 10, candidatesPerCQ: 10},
		"clusterQueues=16/candidatesPerCQ=10":  {clusterQueues: 16, candidatesPerCQ: 10},
		"clusterQueues=100/candidatesPerCQ=10": {clusterQueues: 100, candidatesPerCQ: 10},
	} {
		b.Run(name, func(b *testing.B) {
			for name, newIterator := range map[string]func(*testing.B, int, int) CandidateIterator{
				"linear": newBenchmarkLinearCacheCandidateIterator,
				"heap":   newBenchmarkHeapCacheCandidateIterator,
			} {
				b.Run(name, func(b *testing.B) {
					it := newIterator(b, tc.clusterQueues, tc.candidatesPerCQ)
					candidates := tc.clusterQueues * tc.candidatesPerCQ

					b.ReportAllocs()
					for b.Loop() {
						it.Reset()
						for range candidates {
							if wl, _ := it.Next(false); wl == nil {
								b.Fatal("iterator exhausted before all candidates were returned")
							}
						}
					}
					b.ReportMetric(float64(candidates), "candidates/op")
				})
			}
		})
	}
}

func newBenchmarkHeapCacheCandidateIterator(b *testing.B, clusterQueues, candidatesPerCQ int) CandidateIterator {
	return benchmarkCacheCandidateIterator(b, clusterQueues, candidatesPerCQ)
}

func newBenchmarkLinearCacheCandidateIterator(b *testing.B, clusterQueues, candidatesPerCQ int) CandidateIterator {
	return &linearCacheCandidateIterator{cacheCandidateIterator: benchmarkCacheCandidateIterator(b, clusterQueues, candidatesPerCQ)}
}

func benchmarkCacheCandidateIterator(b *testing.B, clusterQueues, candidatesPerCQ int) *cacheCandidateIterator {
	b.Helper()
	segments := [numSegments][]*bucket{}
	segments[0] = make([]*bucket, 0, clusterQueues)
	for cq := range clusterQueues {
		workloads := make([]*workload.Info, 0, candidatesPerCQ)
		for candidate := range candidatesPerCQ {
			workloads = append(workloads, candidateInfo(b,
				fmt.Sprintf("cq-%04d-workload-%04d", cq, candidate), preemptorCQName, 1))
		}
		segments[0] = append(segments[0], segmentBucket(workloads, false))
	}
	return &cacheCandidateIterator{
		segments:               segments,
		cmp:                    byName,
		hierarchicalReclaimCtx: preemptorCtx(b, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil),
	}
}

// linearCacheCandidateIterator is the pre-heap implementation, kept in test
// code as a benchmark baseline for the heap-backed production iterator.
type linearCacheCandidateIterator struct{ *cacheCandidateIterator }

func (c *linearCacheCandidateIterator) Next(borrow bool) (*workload.Info, string) {
	for c.segmentIndex < numSegments {
		if wl, variant, ok := c.nextFromSegment(c.segments[c.segmentIndex], borrow); ok {
			return wl, variant.PreemptionReason()
		}
		c.segmentIndex++
	}
	return nil, ""
}

func (c *linearCacheCandidateIterator) nextFromSegment(buckets []*bucket, borrow bool) (*workload.Info, preemptionVariant, bool) {
	var bestBucket *bucket
	var bestVariant preemptionVariant
	for _, b := range buckets {
		variant, ok := c.advanceToEligible(b, borrow)
		if !ok {
			continue
		}
		if bestBucket == nil || c.cmp(b.top(), bestBucket.top()) < 0 {
			bestBucket = b
			bestVariant = variant
		}
	}
	if bestBucket == nil {
		return nil, Never, false
	}
	wl := bestBucket.top()
	bestBucket.advance()
	return wl, bestVariant, true
}

func cloneSegments(segments [numSegments][]*bucket) [numSegments][]*bucket {
	var cloned [numSegments][]*bucket
	for i, segment := range segments {
		cloned[i] = make([]*bucket, len(segment))
		for j, bucket := range segment {
			bucketCopy := *bucket
			cloned[i][j] = &bucketCopy
		}
	}
	return cloned
}

func TestCacheIterator(t *testing.T) {
	// shared workloads
	a := candidateInfo(t, "a", preemptorCQName, 1)
	b := candidateInfo(t, "b", preemptorCQName, 1)
	c := candidateInfo(t, "c", preemptorCQName, 1)
	d := candidateInfo(t, "d", preemptorCQName, 1)
	e := candidateInfo(t, "e", preemptorCQName, 1)
	f := candidateInfo(t, "f", preemptorCQName, 1)
	g := candidateInfo(t, "g", preemptorCQName, 1)
	h := candidateInfo(t, "h", preemptorCQName, 1)
	a0 := candidateInfo(t, "a0", preemptorCQName, 1)
	a1 := candidateInfo(t, "a1", preemptorCQName, 1)
	b0 := candidateInfo(t, "b0", preemptorCQName, 1)
	b1 := candidateInfo(t, "b1", preemptorCQName, 1)
	c0 := candidateInfo(t, "c0", preemptorCQName, 1)
	z := candidateInfo(t, "z", preemptorCQName, 1)
	real1 := candidateInfo(t, "real1", preemptorCQName, 1)
	real2 := candidateInfo(t, "real2", preemptorCQName, 1)
	fake := candidateInfo(t, "fake", preemptorCQName, 1)
	for i := range fake.TotalRequests {
		fake.TotalRequests[i].Flavors = nil
	}
	c1 := candidateInfo(t, "c1", otherCQName, 1)
	c2 := candidateInfo(t, "c2", otherCQName, 1)

	// ctxWithin: reclaim=Never, so cross-CQ candidates are not filtered by
	// policy; used for pure iteration-order cases.
	ctxWithin := preemptorCtx(t, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil)
	// ctxReclaim: reclaim=Any but borrow forbidden; other-CQ candidates
	// classify as ReclaimWithoutBorrowing and are skipped on a borrow run.
	ctxReclaim := preemptorCtx(t, 10, kueue.PreemptionPolicyNever, kueue.PreemptionPolicyAny, nil)

	cases := map[string]struct {
		ctx      *HierarchicalPreemptionCtx
		segments [numSegments][]*bucket
		cmp      schdcache.CandidateOrderComparator
		// first pass
		borrow           bool
		removeAfterFirst *workload.Info
		resetAfterFirst  bool
		wantFirst        string
		want             []string // nil means expect no results
		// optional Reset + second pass
		doReset        bool
		resetBorrow    bool
		wantAfterReset []string
	}{
		"heap merges buckets from the same segment in comparator order": {
			ctx: ctxWithin,
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				s[0] = []*bucket{
					segmentBucket([]*workload.Info{a, c}, false),
					segmentBucket([]*workload.Info{b, d}, false),
					segmentBucket([]*workload.Info{e, g}, false),
					segmentBucket([]*workload.Info{f, h}, false),
				}
				return s
			}(),
			borrow:         false,
			want:           []string{"a", "b", "c", "d", "e", "f", "g", "h"},
			doReset:        true,
			resetBorrow:    false,
			wantAfterReset: []string{"a", "b", "c", "d", "e", "f", "g", "h"},
		},
		"reset restores the full order while the heap still has candidates": {
			ctx: ctxWithin,
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				s[0] = []*bucket{
					segmentBucket([]*workload.Info{a, c}, false),
					segmentBucket([]*workload.Info{b, d}, false),
				}
				return s
			}(),
			resetAfterFirst: true,
			wantFirst:       "a",
			doReset:         true,
			wantAfterReset:  []string{"a", "b", "c", "d"},
		},
		"heap reinserts a bucket after a snapshot change while preserving tie order": {
			// a0 is returned first. Removing a1 then exposes b1, which ties
			// with b0 and must yield to bucket 0's stable ordering.
			ctx: ctxWithin,
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				s[0] = []*bucket{
					segmentBucket([]*workload.Info{b0}, false),
					segmentBucket([]*workload.Info{a1, b1}, false),
					segmentBucket([]*workload.Info{a0}, false),
					segmentBucket([]*workload.Info{c0}, false),
				}
				return s
			}(),
			cmp:              byNameWithBTie,
			borrow:           false,
			removeAfterFirst: a1,
			wantFirst:        "a0",
			want:             []string{"b0", "b1", "c0"},
		},
		"heap skips a bucket removed from the snapshot between calls": {
			ctx: ctxWithin,
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				s[0] = []*bucket{
					segmentBucket([]*workload.Info{a}, false),
					segmentBucket([]*workload.Info{b}, false),
					segmentBucket([]*workload.Info{c}, false),
				}
				return s
			}(),
			removeAfterFirst: b,
			wantFirst:        "a",
			want:             []string{"c"},
		},
		"earlier segment always precedes a later segment regardless of element order": {
			// "z" sits in segment 2, "a" in segment 3: segment index must win over cmp.
			ctx: ctxWithin,
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				s[2] = []*bucket{segmentBucket([]*workload.Info{z}, false)}
				s[3] = []*bucket{segmentBucket([]*workload.Info{a}, false)}
				return s
			}(),
			borrow: false,
			want:   []string{"z", "a"},
		},
		"Never candidates are silently skipped": {
			// fake uses no contested flavor -> classifies as Never; real1/real2 pass.
			ctx: ctxWithin,
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				s[0] = []*bucket{segmentBucket([]*workload.Info{real1, fake, real2}, false)}
				return s
			}(),
			borrow: false,
			want:   []string{"real1", "real2"},
		},
		"workloads removed from the Snapshot are silently skipped": {
			ctx: ctxWithin,
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				bkt := segmentBucket([]*workload.Info{a, b, c}, false)
				delete(bkt.cq.Workloads, workload.Key(b.Obj))
				s[0] = []*bucket{bkt}
				return s
			}(),
			borrow: false,
			want:   []string{"a", "c"},
		},
		"first workload removed from the Snapshot is skipped": {
			ctx: ctxWithin,
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				bkt := segmentBucket([]*workload.Info{a, b, c}, false)
				delete(bkt.cq.Workloads, workload.Key(a.Obj))
				s[0] = []*bucket{bkt}
				return s
			}(),
			borrow: false,
			want:   []string{"b", "c"},
		},
		"bucket with all workloads removed from the Snapshot is exhausted": {
			ctx: ctxWithin,
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				bkt := segmentBucket([]*workload.Info{a, b, c}, false)
				clear(bkt.cq.Workloads)
				s[0] = []*bucket{bkt}
				return s
			}(),
			borrow: false,
			want:   nil,
		},
		"borrow run skips ReclaimWithoutBorrowing; non-borrow run after Reset sees them": {
			ctx: ctxReclaim,
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				s[0] = []*bucket{segmentBucket([]*workload.Info{c1, c2}, false)}
				return s
			}(),
			borrow:         true,
			want:           nil,
			doReset:        true,
			resetBorrow:    false,
			wantAfterReset: []string{"c1", "c2"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cmp := tc.cmp
			if cmp == nil {
				cmp = byName
			}
			it := &cacheCandidateIterator{segments: tc.segments, cmp: cmp, hierarchicalReclaimCtx: tc.ctx}
			linear := &linearCacheCandidateIterator{cacheCandidateIterator: &cacheCandidateIterator{
				segments:               cloneSegments(tc.segments),
				cmp:                    cmp,
				hierarchicalReclaimCtx: tc.ctx,
			}}
			if tc.removeAfterFirst != nil || tc.resetAfterFirst {
				for _, iterator := range []CandidateIterator{it, linear} {
					wl, _ := iterator.Next(tc.borrow)
					got := "<nil>"
					if wl != nil {
						got = wl.Obj.Name
					}
					if got != tc.wantFirst {
						t.Fatalf("first candidate = %q, want %q", got, tc.wantFirst)
					}
				}
				if tc.removeAfterFirst != nil {
					for _, segment := range tc.segments {
						for _, bkt := range segment {
							delete(bkt.cq.Workloads, workload.Key(tc.removeAfterFirst.Obj))
						}
					}
				}
			}
			if !tc.resetAfterFirst {
				if got := drainIter(it, tc.borrow); !slices.Equal(got, tc.want) {
					t.Errorf("first pass = %v, want %v", got, tc.want)
				}
				if got := drainIter(linear, tc.borrow); !slices.Equal(got, tc.want) {
					t.Errorf("linear first pass = %v, want %v", got, tc.want)
				}
			}
			if tc.doReset {
				it.Reset()
				linear.Reset()
				if got := drainIter(it, tc.resetBorrow); !slices.Equal(got, tc.wantAfterReset) {
					t.Errorf("after Reset = %v, want %v", got, tc.wantAfterReset)
				}
				if got := drainIter(linear, tc.resetBorrow); !slices.Equal(got, tc.wantAfterReset) {
					t.Errorf("linear after Reset = %v, want %v", got, tc.wantAfterReset)
				}
			}
		})
	}
}

func TestCacheIteratorDefersFilteringUntilNext(t *testing.T) {
	first := candidateInfo(t, "a", preemptorCQName, 1)
	ineligible := candidateInfo(t, "b", preemptorCQName, 1)
	for i := range ineligible.TotalRequests {
		ineligible.TotalRequests[i].Flavors = nil
	}
	other := candidateInfo(t, "c", preemptorCQName, 1)
	last := candidateInfo(t, "d", preemptorCQName, 1)
	bucketWithTail := segmentBucket([]*workload.Info{first, ineligible, last}, false)
	it := &cacheCandidateIterator{
		segments: [numSegments][]*bucket{
			{bucketWithTail, segmentBucket([]*workload.Info{other}, false)},
		},
		cmp:                    byName,
		hierarchicalReclaimCtx: preemptorCtx(t, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil),
	}

	got, _ := it.Next(false)
	if got == nil || got.Obj.Name != "a" {
		t.Fatalf("first candidate = %v, want a", got)
	}
	if bucketWithTail.idx != 1 {
		t.Errorf("bucket cursor after first candidate = %d, want 1", bucketWithTail.idx)
	}
	if got := drainIter(it, false); !slices.Equal(got, []string{"c", "d"}) {
		t.Errorf("remaining candidates = %v, want [c d]", got)
	}
}

func TestResetSkipsWorkloadsRemovedFromSnapshot(t *testing.T) {
	cases := map[string]struct {
		removed []string
		want    []string
	}{
		"first workload": {
			removed: []string{"a"},
			want:    []string{"b", "c"},
		},
		"middle workload": {
			removed: []string{"b"},
			want:    []string{"a", "c"},
		},
		"last workload": {
			removed: []string{"c"},
			want:    []string{"a", "b"},
		},
		"all workloads": {
			removed: []string{"a", "b", "c"},
			want:    nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			workloads := []*workload.Info{
				candidateInfo(t, "a", preemptorCQName, 1),
				candidateInfo(t, "b", preemptorCQName, 1),
				candidateInfo(t, "c", preemptorCQName, 1),
			}
			workloadsByName := make(map[string]*workload.Info, len(workloads))
			for _, wl := range workloads {
				workloadsByName[wl.Obj.Name] = wl
			}
			bkt := segmentBucket(workloads, false)
			it := &cacheCandidateIterator{
				segments:               [numSegments][]*bucket{{bkt}},
				cmp:                    byName,
				hierarchicalReclaimCtx: preemptorCtx(t, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil),
			}

			if got, want := drainIter(it, false), []string{"a", "b", "c"}; !slices.Equal(got, want) {
				t.Fatalf("first pass = %v, want %v", got, want)
			}

			for _, removed := range tc.removed {
				delete(bkt.cq.Workloads, workload.Key(workloadsByName[removed].Obj))
			}
			it.Reset()
			if got := drainIter(it, false); !slices.Equal(got, tc.want) {
				t.Errorf("after Reset = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBucketCursor(t *testing.T) {
	w := []*workload.Info{
		{Obj: utiltestingapi.MakeWorkload("a", "ns").Obj()},
		{Obj: utiltestingapi.MakeWorkload("b", "ns").Obj()},
		{Obj: utiltestingapi.MakeWorkload("c", "ns").Obj()},
	}

	t.Run("forward consumption", func(t *testing.T) {
		b := segmentBucket(w, false)
		got := []string{}
		for !b.empty() {
			got = append(got, b.top().Obj.Name)
			b.advance()
		}
		if !slices.Equal(got, []string{"a", "b", "c"}) {
			t.Errorf("consumed %v, want [a b c]", got)
		}
		if !b.empty() {
			t.Error("bucket should be empty after full consumption")
		}
	})

	t.Run("empty slice", func(t *testing.T) {
		b := segmentBucket(nil, false)
		if !b.empty() {
			t.Error("nil-backed bucket should be empty")
		}
	})

	t.Run("drain exhausts immediately", func(t *testing.T) {
		b := segmentBucket(w, false)
		if b.empty() {
			t.Fatal("bucket should start non-empty")
		}
		b.drain()
		if !b.empty() {
			t.Error("bucket should be empty after drain()")
		}
	})

	t.Run("reset rewinds after cursor movement", func(t *testing.T) {
		b := segmentBucket(w, false)
		b.advance()
		b.advance()
		b.reset()
		if b.empty() || b.top().Obj.Name != "a" {
			t.Errorf("after reset top should be a, got empty=%v", b.empty())
		}
	})

	t.Run("reset rewinds after drain", func(t *testing.T) {
		b := segmentBucket(w, false)
		b.drain()
		b.reset()
		if b.empty() || b.top().Obj.Name != "a" {
			t.Error("reset must rewind a drained bucket so it participates in the next run")
		}
	})
}

func TestBuildBuckets(t *testing.T) {
	e := evictedInfo(t, "e", true)
	n1 := evictedInfo(t, "n1", false)
	n2 := evictedInfo(t, "n2", false)

	cqA := segmentBucket([]*workload.Info{e, n1}, false).cq
	cqA.Name = "cqA"
	cqB := segmentBucket([]*workload.Info{n2}, false).cq
	cqB.Name = "cqB"
	cqEmpty := segmentBucket(nil, false).cq
	cqEmpty.Name = "cqEmpty"

	cases := map[string]struct {
		classes           []classifiedClusterQueue
		wantEvicted       int
		wantNonEvicted    int
		wantEvictedCQ     string
		wantEvictedTop    string
		wantNonEvictedCQs []string
	}{
		"evicted bucket, non-evicted bucket, empty CQ skipped": {
			classes: []classifiedClusterQueue{
				// cqA has both an evicted prefix (evictedCount=1) and a non-evicted tail.
				// buildBuckets splits at the cache-computed evictedCount, not by re-probing
				// the workload conditions.
				{cq: cqA, sortedWorkloads: []*workload.Info{e, n1}, evictedCount: 1},
				// cqB has only a non-evicted workload.
				{cq: cqB, sortedWorkloads: []*workload.Info{n2}, evictedCount: 0},
				// cqEmpty contributes nothing.
				{cq: cqEmpty, sortedWorkloads: nil},
			},
			wantEvicted:       1,
			wantNonEvicted:    2,
			wantEvictedCQ:     "cqA",
			wantEvictedTop:    "e",
			wantNonEvictedCQs: []string{"cqA", "cqB"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			evicted, nonEvicted := buildBuckets(tc.classes)

			if len(evicted) != tc.wantEvicted {
				t.Fatalf("evicted buckets = %d, want %d", len(evicted), tc.wantEvicted)
			}
			if tc.wantEvicted > 0 {
				if evicted[0].cq.Name != kueue.ClusterQueueReference(tc.wantEvictedCQ) || evicted[0].top().Obj.Name != tc.wantEvictedTop {
					t.Errorf("evicted bucket = (%q, %q), want (%q, %q)", evicted[0].cq.Name, evicted[0].top().Obj.Name, tc.wantEvictedCQ, tc.wantEvictedTop)
				}
			}

			if len(nonEvicted) != tc.wantNonEvicted {
				t.Fatalf("non-evicted buckets = %d, want %d", len(nonEvicted), tc.wantNonEvicted)
			}
			gotCQs := make([]string, len(nonEvicted))
			for i, b := range nonEvicted {
				gotCQs[i] = string(b.cq.Name)
			}
			if !slices.Equal(gotCQs, tc.wantNonEvictedCQs) {
				t.Errorf("non-evicted bucket CQs = %v, want %v", gotCQs, tc.wantNonEvictedCQs)
			}
		})
	}
}

// TestCacheIteratorBands covers how the bucket cursors and the segments of the
// cache-backed iterator split the candidates into bands. The band rule itself is
// covered by TestIterBands, over a plain segmentCursor.
func TestCacheIteratorBands(t *testing.T) {
	cases := map[string]struct {
		segments [numSegments][]*bucket
		want     [][]string
	}{
		"a priority change inside a bucket starts a new band": {
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				s[0] = []*bucket{segmentBucket([]*workload.Info{
					candidateInfo(t, "a", preemptorCQName, 1),
					candidateInfo(t, "b", preemptorCQName, 2),
					candidateInfo(t, "c", preemptorCQName, 2),
				}, false)}
				return s
			}(),
			want: [][]string{{"a"}, {"b", "c"}},
		},
		"a later segment starts a new band with the same priority": {
			segments: func() [numSegments][]*bucket {
				var s [numSegments][]*bucket
				s[0] = []*bucket{segmentBucket([]*workload.Info{candidateInfo(t, "a", preemptorCQName, 1)}, false)}
				s[3] = []*bucket{segmentBucket([]*workload.Info{candidateInfo(t, "b", preemptorCQName, 1)}, false)}
				return s
			}(),
			want: [][]string{{"a"}, {"b"}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			it := &cacheCandidateIterator{
				segments:               tc.segments,
				cmp:                    byName,
				hierarchicalReclaimCtx: preemptorCtx(t, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil),
			}
			var flat []string
			for _, band := range collectBands(it, it.hierarchicalReclaimCtx.Log, false) {
				flat = append(flat, band...)
			}
			it.Reset()
			if got := drainIter(it, false); !slices.Equal(flat, got) {
				t.Errorf("banded candidates = %v, want the Next order %v", flat, got)
			}
			it.Reset()
			if got := collectBands(it, it.hierarchicalReclaimCtx.Log, false); !slices.EqualFunc(got, tc.want, slices.Equal) {
				t.Errorf("bands = %v, want %v", got, tc.want)
			}
		})
	}
}

// flatCandidate returns a candidate of the preemptor ClusterQueue in the segment.
func flatCandidate(t *testing.T, name string, priority int32, segment int) *candidateElem {
	t.Helper()
	return &candidateElem{
		wl:                candidateInfo(t, name, preemptorCQName, priority),
		preemptionVariant: WithinCQ,
		segment:           segment,
	}
}

// TestCandidateIteratorBands covers how the segments of the flat iterator split
// the candidates into bands. TestCacheIteratorBands covers the same for the
// cache-backed iterator, whose fixtures are per-segment bucket lists, so the two
// are kept apart.
func TestCandidateIteratorBands(t *testing.T) {
	cases := map[string]struct {
		candidates []*candidateElem
		want       [][]string
	}{
		"a priority change inside a segment starts a new band": {
			candidates: []*candidateElem{
				flatCandidate(t, "a", 1, 0),
				flatCandidate(t, "b", 2, 0),
				flatCandidate(t, "c", 2, 0),
			},
			want: [][]string{{"a"}, {"b", "c"}},
		},
		"a later segment starts a new band with the same priority": {
			candidates: []*candidateElem{
				flatCandidate(t, "a", 1, 0),
				flatCandidate(t, "b", 1, 3),
			},
			want: [][]string{{"a"}, {"b"}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			it := &candidateIterator{
				candidates:             tc.candidates,
				hierarchicalReclaimCtx: preemptorCtx(t, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil),
			}
			it.Reset()
			wantFlat := drainIter(it, false)

			it.Reset()
			var flat []string
			for _, band := range collectBands(it, it.hierarchicalReclaimCtx.Log, false) {
				flat = append(flat, band...)
			}
			if !slices.Equal(flat, wantFlat) {
				t.Errorf("banded candidates = %v, want the Next order %v", flat, wantFlat)
			}

			it.Reset()
			if got := collectBands(it, it.hierarchicalReclaimCtx.Log, false); !slices.EqualFunc(got, tc.want, slices.Equal) {
				t.Errorf("bands = %v, want %v", got, tc.want)
			}
		})
	}
}
