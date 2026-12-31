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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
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

// drainPhase returns the names of the candidates of a phase, and the rank of
// every one of them.
func drainPhase(it CandidateIterator, phase Phase, borrow bool) (names []string, ranks []int) {
	for {
		wl, _, rank := it.Next(phase, borrow)
		if wl == nil {
			return names, ranks
		}
		names = append(names, wl.Obj.Name)
		ranks = append(ranks, rank)
	}
}

func TestPhaseRanks(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)
	_, log := utiltesting.ContextWithLog(t)
	evicted := workload.NewInfo(log, utiltestingapi.MakeWorkload("a-evicted", "ns").
		Priority(1).
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").Obj()).
		Obj())
	evicted.ClusterQueue = preemptorCQName
	evicted.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	workload.SetEvictedCondition(evicted.Obj, time.Now(), "test", "")
	partial := workload.NewInfo(log, utiltestingapi.MakeWorkload("b-partial", "ns").
		Priority(1).
		Annotation(constants.PartialPreemptionAnnotation, "true").
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").PartialPreemptionMinRetainedCount(1).Obj()).
		Obj())
	partial.ClusterQueue = preemptorCQName
	partial.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	workload.SetPartiallyPreemptedCondition(partial.Obj, time.Now(), true, "test", "")
	shrinkable := workload.NewInfo(log, utiltestingapi.MakeWorkload("c-shrinkable", "ns").
		Priority(1).
		Annotation(constants.PartialPreemptionAnnotation, "true").
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").PartialPreemptionMinRetainedCount(1).Obj()).
		Obj())
	shrinkable.ClusterQueue = preemptorCQName
	shrinkable.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	fixed := workload.NewInfo(log, utiltestingapi.MakeWorkload("d-fixed", "ns").
		Priority(1).
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").Obj()).
		Obj())
	fixed.ClusterQueue = preemptorCQName
	fixed.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}

	cases := map[string]struct {
		candidates     []*candidateElem
		wantInProgress []int
		wantShrink     []int
	}{
		"no candidate": {},
		"the candidates of PhaseInProgress are the ones of PhaseShrink": {
			candidates:     []*candidateElem{{wl: evicted}, {wl: partial}},
			wantInProgress: []int{0, 1},
			wantShrink:     []int{0, 1},
		},
		"a shrinkable candidate is not in progress": {
			candidates: []*candidateElem{{wl: shrinkable}, {wl: fixed}},
			wantShrink: []int{0},
		},
		"the ranks keep the order of the candidates": {
			candidates:     []*candidateElem{{wl: fixed}, {wl: shrinkable}, {wl: evicted}, {wl: partial}},
			wantInProgress: []int{2, 3},
			wantShrink:     []int{1, 2, 3},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotInProgress, gotShrink := phaseRanks(tc.candidates)
			if !slices.Equal(gotInProgress, tc.wantInProgress) {
				t.Errorf("in-progress ranks = %v, want %v", gotInProgress, tc.wantInProgress)
			}
			if !slices.Equal(gotShrink, tc.wantShrink) {
				t.Errorf("shrink ranks = %v, want %v", gotShrink, tc.wantShrink)
			}
		})
	}
}

func TestCandidateIteratorPhases(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)
	ctx := preemptorCtx(t, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil)
	_, log := utiltesting.ContextWithLog(t)
	evicted := workload.NewInfo(log, utiltestingapi.MakeWorkload("a-evicted", "ns").
		Priority(1).
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").Obj()).
		Obj())
	evicted.ClusterQueue = preemptorCQName
	evicted.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	workload.SetEvictedCondition(evicted.Obj, time.Now(), "test", "")
	partial := workload.NewInfo(log, utiltestingapi.MakeWorkload("b-partial", "ns").
		Priority(1).
		Annotation(constants.PartialPreemptionAnnotation, "true").
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").PartialPreemptionMinRetainedCount(1).Obj()).
		Obj())
	partial.ClusterQueue = preemptorCQName
	partial.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	workload.SetPartiallyPreemptedCondition(partial.Obj, time.Now(), true, "test", "")
	shrinkable := workload.NewInfo(log, utiltestingapi.MakeWorkload("c-shrinkable", "ns").
		Priority(1).
		Annotation(constants.PartialPreemptionAnnotation, "true").
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").PartialPreemptionMinRetainedCount(1).Obj()).
		Obj())
	shrinkable.ClusterQueue = preemptorCQName
	shrinkable.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	fixed := workload.NewInfo(log, utiltestingapi.MakeWorkload("d-fixed", "ns").
		Priority(1).
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").Obj()).
		Obj())
	fixed.ClusterQueue = preemptorCQName
	fixed.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	candidates := []*candidateElem{
		{wl: evicted, preemptionVariant: WithinCQ},
		{wl: partial, preemptionVariant: WithinCQ},
		{wl: shrinkable, preemptionVariant: WithinCQ},
		{wl: fixed, preemptionVariant: WithinCQ},
	}
	it := &candidateIterator{candidates: candidates, hierarchicalReclaimCtx: ctx}
	it.runs[PhaseInProgress].ranks, it.runs[PhaseShrink].ranks = phaseRanks(candidates)
	// The borrowing pass walks its own order: the fixed candidate before the
	// shrinkable one.
	borrowCandidates := []*candidateElem{candidates[3], candidates[2]}
	it.borrowCandidates = borrowCandidates
	it.runs[PhaseInProgress].borrowRanks, it.runs[PhaseShrink].borrowRanks = phaseRanks(borrowCandidates)

	cases := map[string]struct {
		phase     Phase
		borrow    bool
		want      []string
		wantRanks []int
	}{
		"PhaseInProgress":                     {phase: PhaseInProgress, want: []string{"a-evicted", "b-partial"}, wantRanks: []int{0, 1}},
		"PhaseShrink":                         {phase: PhaseShrink, want: []string{"a-evicted", "b-partial", "c-shrinkable"}, wantRanks: []int{0, 1, 2}},
		"PhaseEviction":                       {phase: PhaseEviction, want: []string{"a-evicted", "b-partial", "c-shrinkable", "d-fixed"}, wantRanks: []int{0, 1, 2, 3}},
		"a borrow run walks the borrow ranks": {phase: PhaseShrink, borrow: true, want: []string{"c-shrinkable"}, wantRanks: []int{1}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			it.Reset(tc.phase)
			got, ranks := drainPhase(it, tc.phase, tc.borrow)
			if !slices.Equal(got, tc.want) {
				t.Errorf("candidates = %v, want %v", got, tc.want)
			}
			if !slices.Equal(ranks, tc.wantRanks) {
				t.Errorf("ranks = %v, want %v", ranks, tc.wantRanks)
			}
			if wl, _, _ := it.Next(tc.phase, tc.borrow); wl != nil {
				t.Errorf("exhausted phase offered %q", wl.Obj.Name)
			}
		})
	}

	t.Run("Reset rewinds only its phase", func(t *testing.T) {
		it.Reset(PhaseShrink)
		if got, _ := drainPhase(it, PhaseShrink, false); !slices.Equal(got, []string{"a-evicted", "b-partial", "c-shrinkable"}) {
			t.Errorf("shrink candidates after Reset = %v", got)
		}
		if wl, _, _ := it.Next(PhaseInProgress, false); wl != nil {
			t.Errorf("PhaseInProgress offered %q after the Reset of PhaseShrink", wl.Obj.Name)
		}
	})
}

func TestCacheCandidateIteratorPhases(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)
	ctx := preemptorCtx(t, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil)
	_, log := utiltesting.ContextWithLog(t)
	evicted := workload.NewInfo(log, utiltestingapi.MakeWorkload("a-evicted", "ns").
		Priority(1).
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").Obj()).
		Obj())
	evicted.ClusterQueue = preemptorCQName
	evicted.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	workload.SetEvictedCondition(evicted.Obj, time.Now(), "test", "")
	partial := workload.NewInfo(log, utiltestingapi.MakeWorkload("b-partial", "ns").
		Priority(1).
		Annotation(constants.PartialPreemptionAnnotation, "true").
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").PartialPreemptionMinRetainedCount(1).Obj()).
		Obj())
	partial.ClusterQueue = preemptorCQName
	partial.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	workload.SetPartiallyPreemptedCondition(partial.Obj, time.Now(), true, "test", "")
	shrinkable := workload.NewInfo(log, utiltestingapi.MakeWorkload("c-shrinkable", "ns").
		Priority(1).
		Annotation(constants.PartialPreemptionAnnotation, "true").
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").PartialPreemptionMinRetainedCount(1).Obj()).
		Obj())
	shrinkable.ClusterQueue = preemptorCQName
	shrinkable.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	fixed := workload.NewInfo(log, utiltestingapi.MakeWorkload("d-fixed", "ns").
		Priority(1).
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").Obj()).
		Obj())
	fixed.ClusterQueue = preemptorCQName
	fixed.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	all := []*workload.Info{evicted, partial, shrinkable, fixed}
	cc := classifiedClusterQueue{cq: makeWorkloadCQ(all), isSameQueue: true}
	// The segments of a phase: the evicted candidates of the first segment,
	// the others of the segment of the non-evicted candidates.
	segments := func(workloads []*workload.Info) [numSegments][]*bucket {
		evictedBuckets, nonEvictedBuckets := buckets(cc, schdcache.PhaseCandidates{Workloads: workloads, EvictedCount: 1})
		var segments [numSegments][]*bucket
		segments[0] = evictedBuckets
		segments[numSegments/2] = nonEvictedBuckets
		return segments
	}
	it := &cacheCandidateIterator{
		runs: [numPhases]segmentRun{
			PhaseEviction:   {segments: segments(all)},
			PhaseInProgress: {segments: segments([]*workload.Info{evicted, partial})},
			PhaseShrink:     {segments: segments([]*workload.Info{evicted, partial, shrinkable})},
		},
		cmp:                    byName,
		hierarchicalReclaimCtx: ctx,
	}

	// The rank of a candidate is the segment that offered it.
	cases := map[string]struct {
		phase     Phase
		want      []string
		wantRanks []int
	}{
		"PhaseInProgress": {phase: PhaseInProgress, want: []string{"a-evicted", "b-partial"}, wantRanks: []int{0, 3}},
		"PhaseShrink":     {phase: PhaseShrink, want: []string{"a-evicted", "b-partial", "c-shrinkable"}, wantRanks: []int{0, 3, 3}},
		"PhaseEviction":   {phase: PhaseEviction, want: []string{"a-evicted", "b-partial", "c-shrinkable", "d-fixed"}, wantRanks: []int{0, 3, 3, 3}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			it.Reset(tc.phase)
			got, ranks := drainPhase(it, tc.phase, false)
			if !slices.Equal(got, tc.want) {
				t.Errorf("candidates = %v, want %v", got, tc.want)
			}
			if !slices.Equal(ranks, tc.wantRanks) {
				t.Errorf("ranks = %v, want %v", ranks, tc.wantRanks)
			}
		})
	}

	t.Run("Reset rewinds only its phase", func(t *testing.T) {
		it.Reset(PhaseShrink)
		if got, _ := drainPhase(it, PhaseShrink, false); !slices.Equal(got, []string{"a-evicted", "b-partial", "c-shrinkable"}) {
			t.Errorf("shrink candidates after Reset = %v", got)
		}
		if wl, _, _ := it.Next(PhaseInProgress, false); wl != nil {
			t.Errorf("PhaseInProgress offered %q after the Reset of PhaseShrink", wl.Obj.Name)
		}
	})
}

func TestBuckets(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	evicted := workload.NewInfo(log, utiltestingapi.MakeWorkload("a-evicted", "ns").
		Priority(1).
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").Obj()).
		Obj())
	evicted.ClusterQueue = preemptorCQName
	evicted.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	workload.SetEvictedCondition(evicted.Obj, time.Now(), "test", "")
	shrinkable := workload.NewInfo(log, utiltestingapi.MakeWorkload("c-shrinkable", "ns").
		Priority(1).
		Annotation(constants.PartialPreemptionAnnotation, "true").
		PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").PartialPreemptionMinRetainedCount(1).Obj()).
		Obj())
	shrinkable.ClusterQueue = preemptorCQName
	shrinkable.TotalRequests[0].Flavors = map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: testFlavor}
	cc := classifiedClusterQueue{cq: makeWorkloadCQ([]*workload.Info{evicted, shrinkable}), isSameQueue: true}

	cases := map[string]struct {
		phase          schdcache.PhaseCandidates
		wantEvicted    []string
		wantNonEvicted []string
	}{
		"no candidate": {},
		"only evicted candidates": {
			phase:       schdcache.PhaseCandidates{Workloads: []*workload.Info{evicted}, EvictedCount: 1},
			wantEvicted: []string{"a-evicted"},
		},
		"only non-evicted candidates": {
			phase:          schdcache.PhaseCandidates{Workloads: []*workload.Info{shrinkable}},
			wantNonEvicted: []string{"c-shrinkable"},
		},
		"the evicted prefix goes to the evicted buckets": {
			phase:          schdcache.PhaseCandidates{Workloads: []*workload.Info{evicted, shrinkable}, EvictedCount: 1},
			wantEvicted:    []string{"a-evicted"},
			wantNonEvicted: []string{"c-shrinkable"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			evictedBuckets, nonEvictedBuckets := buckets(cc, tc.phase)
			if got := bucketNames(evictedBuckets); !slices.Equal(got, tc.wantEvicted) {
				t.Errorf("evicted buckets = %v, want %v", got, tc.wantEvicted)
			}
			if got := bucketNames(nonEvictedBuckets); !slices.Equal(got, tc.wantNonEvicted) {
				t.Errorf("non-evicted buckets = %v, want %v", got, tc.wantNonEvicted)
			}
		})
	}
}

func bucketNames(buckets []*bucket) []string {
	var names []string
	for _, b := range buckets {
		for _, wl := range b.sortedWorkloads {
			names = append(names, wl.Obj.Name)
		}
	}
	return names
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
						it.Reset(PhaseEviction)
						for range candidates {
							if wl, _, _ := it.Next(PhaseEviction, false); wl == nil {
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
		runs:                   [numPhases]segmentRun{PhaseEviction: {segments: segments}},
		cmp:                    byName,
		hierarchicalReclaimCtx: preemptorCtx(b, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil),
	}
}

// linearCacheCandidateIterator is the pre-heap implementation, kept in test
// code as a benchmark baseline for the heap-backed production iterator.
type linearCacheCandidateIterator struct{ *cacheCandidateIterator }

func (c *linearCacheCandidateIterator) Next(phase Phase, borrow bool) (*workload.Info, string, int) {
	run := &c.runs[phase]
	for run.segmentIndex < numSegments {
		if wl, variant, ok := c.nextFromSegment(run.segments[run.segmentIndex], borrow); ok {
			return wl, variant.PreemptionReason(), run.segmentIndex
		}
		run.segmentIndex++
	}
	return nil, "", 0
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
			it := &cacheCandidateIterator{runs: [numPhases]segmentRun{PhaseEviction: {segments: tc.segments}}, cmp: cmp, hierarchicalReclaimCtx: tc.ctx}
			linear := &linearCacheCandidateIterator{cacheCandidateIterator: &cacheCandidateIterator{
				runs:                   [numPhases]segmentRun{PhaseEviction: {segments: cloneSegments(tc.segments)}},
				cmp:                    cmp,
				hierarchicalReclaimCtx: tc.ctx,
			}}
			if tc.removeAfterFirst != nil || tc.resetAfterFirst {
				for _, iterator := range []CandidateIterator{it, linear} {
					wl, _, _ := iterator.Next(PhaseEviction, tc.borrow)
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
				if got, _ := drainPhase(it, PhaseEviction, tc.borrow); !slices.Equal(got, tc.want) {
					t.Errorf("first pass = %v, want %v", got, tc.want)
				}
				if got, _ := drainPhase(linear, PhaseEviction, tc.borrow); !slices.Equal(got, tc.want) {
					t.Errorf("linear first pass = %v, want %v", got, tc.want)
				}
			}
			if tc.doReset {
				it.Reset(PhaseEviction)
				linear.Reset(PhaseEviction)
				if got, _ := drainPhase(it, PhaseEviction, tc.resetBorrow); !slices.Equal(got, tc.wantAfterReset) {
					t.Errorf("after Reset = %v, want %v", got, tc.wantAfterReset)
				}
				if got, _ := drainPhase(linear, PhaseEviction, tc.resetBorrow); !slices.Equal(got, tc.wantAfterReset) {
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
		runs: [numPhases]segmentRun{PhaseEviction: {segments: [numSegments][]*bucket{
			{bucketWithTail, segmentBucket([]*workload.Info{other}, false)},
		}}},
		cmp:                    byName,
		hierarchicalReclaimCtx: preemptorCtx(t, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil),
	}

	got, _, _ := it.Next(PhaseEviction, false)
	if got == nil || got.Obj.Name != "a" {
		t.Fatalf("first candidate = %v, want a", got)
	}
	if bucketWithTail.idx != 1 {
		t.Errorf("bucket cursor after first candidate = %d, want 1", bucketWithTail.idx)
	}
	if got, _ := drainPhase(it, PhaseEviction, false); !slices.Equal(got, []string{"c", "d"}) {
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
				runs:                   [numPhases]segmentRun{PhaseEviction: {segments: [numSegments][]*bucket{{bkt}}}},
				cmp:                    byName,
				hierarchicalReclaimCtx: preemptorCtx(t, 10, kueue.PreemptionPolicyAny, kueue.PreemptionPolicyNever, nil),
			}

			got, _ := drainPhase(it, PhaseEviction, false)
			if want := []string{"a", "b", "c"}; !slices.Equal(got, want) {
				t.Fatalf("first pass = %v, want %v", got, want)
			}

			for _, removed := range tc.removed {
				delete(bkt.cq.Workloads, workload.Key(workloadsByName[removed].Obj))
			}
			it.Reset(PhaseEviction)
			if got, _ := drainPhase(it, PhaseEviction, false); !slices.Equal(got, tc.want) {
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
				{cq: cqA, eviction: schdcache.PhaseCandidates{Workloads: []*workload.Info{e, n1}, EvictedCount: 1}},
				// cqB has only a non-evicted workload.
				{cq: cqB, eviction: schdcache.PhaseCandidates{Workloads: []*workload.Info{n2}}},
				// cqEmpty contributes nothing.
				{cq: cqEmpty, eviction: schdcache.PhaseCandidates{}},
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
