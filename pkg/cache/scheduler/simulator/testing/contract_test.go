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

package testing

import (
	"context"
	"errors"
	"iter"
	"testing"

	corev1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

// fakeCandidate implements simulator.MatchedCandidate.
type fakeCandidate struct {
	id    utiltas.TopologyDomainID
	node  *corev1.Node
	score int64
}

func (f *fakeCandidate) GetID() utiltas.TopologyDomainID            { return f.id }
func (f *fakeCandidate) GetNode() *corev1.Node                      { return f.node }
func (f *fakeCandidate) GetAffinityScore() int64                    { return f.score }
func (f *fakeCandidate) SetAffinityScore(s int64)                   { f.score = s }
func (f *fakeCandidate) SetDevicePodLimit(simulator.DevicePodLimit) {}

// fakeSimulator is a programmable implementation used to exercise the checker.
type fakeSimulator struct {
	simulateSkipFn bool
	simulateErr    error
	findResult     []simulator.MatchedCandidate
	findErr        error
	preemptRevert  func() error
	preemptErr     error
	scheduleResult simulator.SchedulingResult
}

func (f *fakeSimulator) Simulate(_ context.Context, fn func()) error {
	if !f.simulateSkipFn {
		fn()
	}
	return f.simulateErr
}

func (f *fakeSimulator) FindFeasibleNodes(
	_ context.Context,
	candidates iter.Seq[simulator.Candidate],
	_ *simulator.PodRequirements,
	_ *simulator.NodeExclusionStats,
) ([]simulator.MatchedCandidate, error) {
	// Drain like a real implementation so the checker records every input ID.
	for range candidates {
	}
	return f.findResult, f.findErr
}

func (f *fakeSimulator) PreemptWorkload(context.Context, workload.Reference) (func() error, error) {
	return f.preemptRevert, f.preemptErr
}

func (f *fakeSimulator) PreemptPods(context.Context, []simulator.PodRef) (func() error, error) {
	return nil, nil
}

func (f *fakeSimulator) ScheduleWorkload(context.Context, []*corev1.Pod, ...simulator.ScheduleOption) simulator.SchedulingResult {
	return f.scheduleResult
}

func (f *fakeSimulator) AddPodGroup(context.Context, *schedulingv1beta1.PodGroup) error {
	return nil
}

func (f *fakeSimulator) RemovePodGroup(context.Context, *schedulingv1beta1.PodGroup) error {
	return nil
}

func (f *fakeSimulator) AddCompositePodGroup(context.Context, *schedulingv1alpha3.CompositePodGroup) error {
	return nil
}

func (f *fakeSimulator) RemoveCompositePodGroup(context.Context, *schedulingv1alpha3.CompositePodGroup) error {
	return nil
}

func candidatesSeq(cs ...simulator.Candidate) iter.Seq[simulator.Candidate] {
	return func(yield func(simulator.Candidate) bool) {
		for _, c := range cs {
			if !yield(c) {
				return
			}
		}
	}
}

func pod(ns, name string) *corev1.Pod {
	return testingpod.MakePod(name, ns).Obj()
}

func key(ns, name string) client.ObjectKey {
	return client.ObjectKey{Namespace: ns, Name: name}
}

// countingReporter counts Helper calls so tests can check that violations
// are attributed to the caller's line rather than to the harness.
type countingReporter struct {
	helperCalls int
	errors      int
}

func (c *countingReporter) Helper()               { c.helperCalls++ }
func (c *countingReporter) Errorf(string, ...any) { c.errors++ }

// fakeFactory returns sim, or err when set.
type fakeFactory struct {
	sim simulator.SchedulerSimulator
	err error
}

func (f *fakeFactory) NewSimulator(context.Context, []*corev1.Node, *podtracker.Tracker, ...simulator.Option) (simulator.SchedulerSimulator, error) {
	return f.sim, f.err
}

func TestWrapFactoryForTest(t *testing.T) {
	errBoom := errors.New("boom")
	cases := map[string]struct {
		factory        *fakeFactory
		wantErr        error
		wantViolations int
	}{
		"wraps created simulators": {
			factory:        &fakeFactory{sim: &fakeSimulator{simulateSkipFn: true}},
			wantViolations: 1,
		},
		"passes factory errors through": {
			factory: &fakeFactory{err: errBoom},
			wantErr: errBoom,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tb := &countingReporter{}
			sim, err := WrapFactoryForTest(tb, tc.factory).NewSimulator(t.Context(), nil, nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("NewSimulator() error = %v, want %v", err, tc.wantErr)
			}
			if err == nil {
				_ = sim.Simulate(t.Context(), func() {})
			} else if sim != nil {
				t.Errorf("NewSimulator() simulator = %v, want nil", sim)
			}
			if tb.errors != tc.wantViolations {
				t.Errorf("contract violations = %d, want %d", tb.errors, tc.wantViolations)
			}
		})
	}
}

func TestViolationMarksHarnessFramesAsHelpers(t *testing.T) {
	// One Helper call from the enforcer method and one from Recorder.Errorf,
	// both on the caller's reporter.
	tb := &countingReporter{}
	sim, _ := WrapForTest(tb, &fakeSimulator{simulateSkipFn: true})
	_ = sim.Simulate(t.Context(), func() {})
	if tb.errors != 1 || tb.helperCalls != 2 {
		t.Errorf("expected 1 error and 2 Helper calls on the caller's reporter, got errors=%d helperCalls=%d", tb.errors, tb.helperCalls)
	}
}

func TestSimulateMustRunFn(t *testing.T) {
	ctx := t.Context()

	t.Run("fn executed passes", func(t *testing.T) {
		ran := false
		sim, r := WrapForTest(nil, &fakeSimulator{})
		_ = sim.Simulate(ctx, func() { ran = true })
		if !ran {
			t.Fatal("inner fn should have run")
		}
		if r.Count() != 0 {
			t.Errorf("expected no failures, got %d", r.Count())
		}
	})

	t.Run("fn skipped flags", func(t *testing.T) {
		sim, r := WrapForTest(nil, &fakeSimulator{simulateSkipFn: true})
		_ = sim.Simulate(ctx, func() {})
		if r.Count() != 1 || !r.Contains("did not execute the provided function") {
			t.Errorf("expected a single fn-not-executed violation, got %v", r.Messages)
		}
	})

	t.Run("fn skipped with error passes", func(t *testing.T) {
		sim, r := WrapForTest(nil, &fakeSimulator{simulateSkipFn: true, simulateErr: errors.New("a transaction is already in progress")})
		_ = sim.Simulate(ctx, func() {})
		if r.Count() != 0 {
			t.Errorf("expected no failures, got %v", r.Messages)
		}
	})
}

func TestFindFeasibleNodesSubset(t *testing.T) {
	ctx := t.Context()
	in := &fakeCandidate{id: "a"}
	foreign := &fakeCandidate{id: "ghost"}
	tests := map[string]struct {
		result []simulator.MatchedCandidate
		err    error
		count  int
		want   string
	}{
		"subset passes": {
			result: []simulator.MatchedCandidate{in},
		},
		"foreign candidate flags": {
			result: []simulator.MatchedCandidate{foreign},
			count:  1, want: `candidate "ghost" not present in inputs`,
		},
		"foreign candidate flags even with error": {
			result: []simulator.MatchedCandidate{foreign},
			err:    errors.New("boom"),
			count:  1, want: `candidate "ghost" not present in inputs`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sim, r := WrapForTest(nil, &fakeSimulator{findResult: tc.result, findErr: tc.err})
			_, _ = sim.FindFeasibleNodes(ctx, candidatesSeq(in), &simulator.PodRequirements{}, &simulator.NodeExclusionStats{})
			if r.Count() != tc.count {
				t.Errorf("expected %d failures, got %v", tc.count, r.Messages)
			}
			if tc.want != "" && !r.Contains(tc.want) {
				t.Errorf("expected failure containing %q, got %v", tc.want, r.Messages)
			}
		})
	}
}

func TestPreemptWorkloadRevert(t *testing.T) {
	ctx := t.Context()

	t.Run("nil revert without error flags", func(t *testing.T) {
		sim, r := WrapForTest(nil, &fakeSimulator{})
		_, _ = sim.PreemptWorkload(ctx, workload.NewReference("ns", "wl"))
		if r.Count() != 1 || !r.Contains("nil revert function without an error") {
			t.Errorf("expected a single nil-revert violation, got %v", r.Messages)
		}
	})

	t.Run("nil revert with error passes", func(t *testing.T) {
		sim, r := WrapForTest(nil, &fakeSimulator{preemptErr: errors.New("boom")})
		_, _ = sim.PreemptWorkload(ctx, workload.NewReference("ns", "wl"))
		if r.Count() != 0 {
			t.Errorf("expected no failures, got %d", r.Count())
		}
	})
}

func TestPreemptPodsNilRevertAllowed(t *testing.T) {
	sim, r := WrapForTest(nil, &fakeSimulator{})
	if _, err := sim.PreemptPods(t.Context(), nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r.Count() != 0 {
		t.Errorf("expected no failures, got %v", r.Messages)
	}
}

func TestScheduleWorkloadContract(t *testing.T) {
	ctx := t.Context()
	p := pod("ns", "p0")
	tests := map[string]struct {
		pods         []*corev1.Pod
		result       simulator.SchedulingResult
		failures     int
		messageParts []string
	}{
		"matching success passes": {
			pods: []*corev1.Pod{p},
			result: simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				key("ns", "p0"): {Node: types.NodeName("node-1")},
			}},
		},
		"error with placements flags": {
			pods: []*corev1.Pod{p},
			result: simulator.SchedulingResult{
				Error: errors.New("boom"), PodPlacements: simulator.PodPlacements{key("ns", "p0"): {}},
			},
			failures: 1, messageParts: []string{"placements alongside an error"},
		},
		"foreign key and count mismatch flags": {
			pods: []*corev1.Pod{p, pod("ns", "p1")},
			result: simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				key("ns", "other"): {Node: "n"},
			}},
			failures: 2, messageParts: []string{"placements for", "not present in inputs"},
		},
		"node set with reasons flags": {
			pods: []*corev1.Pod{p},
			result: simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				key("ns", "p0"): {Node: "n", Reasons: []string{"dirty"}},
			}},
			failures: 1, messageParts: []string{"not a clean success"},
		},
		"failed placement passes": {
			pods: []*corev1.Pod{p},
			result: simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				key("ns", "p0"): {Error: errors.New("no node")},
			}},
		},
		"nil placement flags": {
			pods: []*corev1.Pod{p},
			result: simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				key("ns", "p0"): nil,
			}},
			failures: 1, messageParts: []string{"nil placement for pod"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sim, r := WrapForTest(nil, &fakeSimulator{scheduleResult: tc.result})
			_ = sim.ScheduleWorkload(ctx, tc.pods)
			if r.Count() != tc.failures {
				t.Errorf("expected %d failures, got %v", tc.failures, r.Messages)
			}
			for _, part := range tc.messageParts {
				if !r.Contains(part) {
					t.Errorf("expected failure containing %q, got %v", part, r.Messages)
				}
			}
		})
	}
}
