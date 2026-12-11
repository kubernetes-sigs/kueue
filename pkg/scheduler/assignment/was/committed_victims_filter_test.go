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

package was

import (
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/workload"
)

// recordingFilter records the calls of the wrapped PreemptionFilter.
type recordingFilter struct {
	calls  []string
	mayFit bool
}

var _ simulator.PreemptionFilter = (*recordingFilter)(nil)

func (f *recordingFilter) PreemptWorkload(wlKey workload.Reference) {
	f.calls = append(f.calls, "preempt "+string(wlKey))
}

func (f *recordingFilter) UnpreemptWorkload(wlKey workload.Reference) {
	f.calls = append(f.calls, "unpreempt "+string(wlKey))
}

func (f *recordingFilter) MayFit() bool {
	return f.mayFit
}

func TestCommittedVictimsFilter(t *testing.T) {
	victimKey := workload.NewReference(testNamespace, victimName)
	otherKey := workload.NewReference(testNamespace, "other")

	type step struct {
		op    string // "preempt", "unpreempt" or "reset"
		wlKey workload.Reference
	}
	cases := map[string]struct {
		steps            []step
		wantInSnapshot   bool
		wantWrappedCalls []string
	}{
		"committed victim starts removed": {},
		"unpreempting the committed victim puts it back": {
			steps:          []step{{"unpreempt", victimKey}},
			wantInSnapshot: true,
		},
		"unpreempting the committed victim twice puts it back once": {
			steps: []step{{"unpreempt", victimKey}, {"unpreempt", victimKey}, {"preempt", victimKey}},
		},
		"reset removes the committed victim left unpreempted": {
			steps: []step{{"unpreempt", victimKey}, {"reset", ""}},
		},
		"other workloads go to the wrapped filter": {
			steps:            []step{{"preempt", otherKey}, {"unpreempt", otherKey}},
			wantWrappedCalls: []string{"preempt " + string(otherKey), "unpreempt " + string(otherKey)},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)
			log := testr.New(t)
			ctx := ctrllog.IntoContext(t.Context(), log)
			snapshot := newTestSnapshot(ctx, t, log, cpuQuota(testFlavor, "4"))
			cq := snapshot.ClusterQueue(testCQ)
			usageBefore := cq.ResourceNode.Usage.Clone()
			snapshot.AddCommittedVictims(ctx, cq.Workloads[victimKey])
			// As in the search for preemption targets.
			revert := snapshot.SimulateCommittedVictimsRemoval()
			wrapped := &recordingFilter{}
			filter := withCommittedVictims(snapshot, wrapped)

			for _, s := range tc.steps {
				switch s.op {
				case "preempt":
					filter.PreemptWorkload(s.wlKey)
				case "unpreempt":
					filter.UnpreemptWorkload(s.wlKey)
				case "reset":
					filter.Reset()
				}
			}
			if _, got := cq.Workloads[victimKey]; got != tc.wantInSnapshot {
				t.Errorf("Committed victim in the snapshot = %v, want %v", got, tc.wantInSnapshot)
			}
			if diff := cmp.Diff(tc.wantWrappedCalls, wrapped.calls); diff != "" {
				t.Errorf("Unexpected calls of the wrapped filter (-want,+got):\n%s", diff)
			}
			for _, mayFit := range []bool{true, false} {
				wrapped.mayFit = mayFit
				if got := filter.MayFit(); got != mayFit {
					t.Errorf("MayFit() = %v, want %v from the wrapped filter", got, mayFit)
				}
			}

			filter.Reset()
			revert()
			if diff := cmp.Diff(usageBefore, cq.ResourceNode.Usage); diff != "" {
				t.Errorf("Unexpected usage after reverting (-want,+got):\n%s", diff)
			}
			if _, found := cq.Workloads[victimKey]; !found {
				t.Error("The committed victim is missing from the snapshot after reverting")
			}
		})
	}
}
