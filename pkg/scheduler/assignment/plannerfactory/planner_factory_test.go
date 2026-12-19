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

package plannerfactory

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/klog/v2/ktesting"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schedcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	schddra "sigs.k8s.io/kueue/pkg/cache/scheduler/dra"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	wassim "sigs.k8s.io/kueue/pkg/cache/scheduler/was"
	"sigs.k8s.io/kueue/pkg/scheduler/assignment/native"
	"sigs.k8s.io/kueue/pkg/scheduler/assignment/was"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

type stubNodeFeasibilityEvaluator struct {
	simulator.NodeFeasibilityEvaluator
}

type stubSchedulerSimulator struct {
	simulator.SchedulerSimulator
}

func TestNewPlanner(t *testing.T) {
	nativeType := reflect.TypeOf(native.NewPlanner(nil, nil, nil, nil, nil))
	wasType := reflect.TypeOf(was.NewPlanner(nil, nil, nil))
	nativeEval := &stubNodeFeasibilityEvaluator{}
	shallowSim := &stubSchedulerSimulator{}
	// Not used directly - it's here to fail the wantEvaluator check in case of a bug on the shallow or native path.
	deepSim := &stubSchedulerSimulator{}
	draChecker := schddra.NewChecker(nil, nil, false, schddra.SnapshotState{})
	nonDRAWL := &workload.Info{Obj: utiltestingapi.MakeWorkload("wl", "default").Obj()}
	draWL := &workload.Info{
		Obj: utiltestingapi.MakeWorkload("wl-dra", "default").
			PodSets(*utiltestingapi.MakePodSet("main", 1).
				ResourceClaimTemplate("gpu", "gpu-template").
				Obj()).
			Obj(),
	}

	const usingPlannerLog = "Using Planner"

	cases := map[string]struct {
		cqPlanner               kueue.AssignmentPlannerName
		wl                      *workload.Info
		snapshot                *schedcache.Snapshot
		wantType                reflect.Type
		wantEvaluator           simulator.NodeFeasibilityEvaluator
		wantErrSubstr           string
		wantUnsupportableReason wassim.UnsupportableReason
	}{
		"KueueNative returns native planner with NativeNodeEvaluator": {
			cqPlanner:     kueue.KueueNative,
			snapshot:      &schedcache.Snapshot{NativeNodeEvaluator: nativeEval},
			wantType:      nativeType,
			wantEvaluator: nativeEval,
		},
		"KueueNative returns native planner with NativeNodeEvaluator even when the simulators are set": {
			cqPlanner: kueue.KueueNative,
			snapshot: &schedcache.Snapshot{
				NativeNodeEvaluator: nativeEval,
				ShallowSimulator:    shallowSim,
				DeepSimulator:       deepSim,
			},
			wantType:      nativeType,
			wantEvaluator: nativeEval,
		},
		"KubeSchedulerShallowIntegration returns native planner with ShallowSimulator": {
			cqPlanner: kueue.KubeSchedulerShallowIntegration,
			snapshot: &schedcache.Snapshot{
				NativeNodeEvaluator: nativeEval,
				ShallowSimulator:    shallowSim,
				DeepSimulator:       deepSim,
			},
			wantType:      nativeType,
			wantEvaluator: shallowSim,
		},
		"KubeSchedulerDeepIntegration returns was planner": {
			cqPlanner: kueue.KubeSchedulerDeepIntegration,
			snapshot: &schedcache.Snapshot{
				NativeNodeEvaluator: nativeEval,
				DeepSimulator:       deepSim,
			},
			wantType: wasType,
		},
		"KubeSchedulerDeepIntegration returns error when workload uses DRA devices": {
			cqPlanner: kueue.KubeSchedulerDeepIntegration,
			wl:        draWL,
			snapshot: &schedcache.Snapshot{
				NativeNodeEvaluator: nativeEval,
				DeepSimulator:       deepSim,
				DRAChecker:          draChecker,
			},
			wantUnsupportableReason: wassim.ReasonDRADevicesNotSupported,
			wantErrSubstr: "workload using DRA devices cannot be admitted by ClusterQueue with " +
				kueue.PreferredAssignmentPlannerAnnotation + "=" + string(kueue.KubeSchedulerDeepIntegration),
		},
		"KubeSchedulerDeepIntegration returns was planner for non-DRA workload when DRAChecker is set": {
			cqPlanner: kueue.KubeSchedulerDeepIntegration,
			wl:        nonDRAWL,
			snapshot: &schedcache.Snapshot{
				NativeNodeEvaluator: nativeEval,
				DeepSimulator:       deepSim,
				DRAChecker:          draChecker,
			},
			wantType: wasType,
		},
		"KueueNative allows DRA workload when DRAChecker is set": {
			cqPlanner: kueue.KueueNative,
			wl:        draWL,
			snapshot: &schedcache.Snapshot{
				NativeNodeEvaluator: nativeEval,
				ShallowSimulator:    shallowSim,
				DRAChecker:          draChecker,
			},
			wantType:      nativeType,
			wantEvaluator: nativeEval,
		},
		"KubeSchedulerShallowIntegration allows DRA workload when DRAChecker is set": {
			cqPlanner: kueue.KubeSchedulerShallowIntegration,
			wl:        draWL,
			snapshot: &schedcache.Snapshot{
				NativeNodeEvaluator: nativeEval,
				ShallowSimulator:    shallowSim,
				DRAChecker:          draChecker,
			},
			wantType:      nativeType,
			wantEvaluator: shallowSim,
		},
		"unknown planner returns error": {
			cqPlanner:     kueue.AssignmentPlannerName("UnknownPlanner"),
			snapshot:      &schedcache.Snapshot{},
			wantErrSubstr: "unknown assignment planner requested: UnknownPlanner",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cq := &schedcache.ClusterQueueSnapshot{
				Name:              "cq",
				AssignmentPlanner: tc.cqPlanner,
			}
			wl := tc.wl
			if wl == nil {
				wl = nonDRAWL
			}

			plannerLog := ktesting.NewLogger(t, ktesting.NewConfig(ktesting.BufferLogs(true), ktesting.Verbosity(3)))
			got, err := NewPlanner(plannerLog, wl, cq, tc.snapshot, nil, nil)
			if tc.wantErrSubstr != "" || tc.wantUnsupportableReason != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErrSubstr)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Errorf("unexpected error %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				unsupported, ok := errors.AsType[*wassim.ErrUnsupportableWorkload](err)
				if tc.wantUnsupportableReason != "" {
					if !ok {
						t.Fatalf("expected *wassim.ErrUnsupportableWorkload, got %T: %v", err, err)
					}
					if diff := cmp.Diff(tc.wantUnsupportableReason, unsupported.Reason); diff != "" {
						t.Errorf("unexpected unsupportable reason (-want,+got):\n%s", diff)
					}
				} else if ok {
					t.Errorf("unexpected unsupportable workload error: %v", err)
				}
				if gotLogs := plannerLog.GetSink().(ktesting.Underlier).GetBuffer().Data(); len(gotLogs) != 0 {
					t.Errorf("expected no logs on error, got %v", gotLogs)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewPlanner unexpected error: %v", err)
			}
			if gotType := reflect.TypeOf(got); gotType != tc.wantType {
				t.Errorf("NewPlanner returned %v, want %v", gotType, tc.wantType)
			}
			if tc.wantEvaluator != nil {
				gotEval := reflect.ValueOf(got).Elem().FieldByName("nodeFeasibilityEvaluator")
				if !gotEval.IsValid() || gotEval.IsNil() {
					t.Fatalf("NewPlanner returned planner with nil nodeFeasibilityEvaluator, want %T", tc.wantEvaluator)
				}
				if gotPtr, wantPtr := gotEval.Elem().Pointer(), reflect.ValueOf(tc.wantEvaluator).Pointer(); gotPtr != wantPtr {
					t.Errorf("NewPlanner evaluator pointer = %#x (%v), want %#x (%T)", gotPtr, gotEval.Elem().Type(), wantPtr, tc.wantEvaluator)
				}
			}

			var gotLogMsgs []string
			var gotPlanner any
			for _, entry := range plannerLog.GetSink().(ktesting.Underlier).GetBuffer().Data() {
				gotLogMsgs = append(gotLogMsgs, entry.Message)
				if entry.Message == usingPlannerLog {
					for i := 0; i+1 < len(entry.ParameterKVList); i += 2 {
						if k, ok := entry.ParameterKVList[i].(string); ok && k == "planner" {
							gotPlanner = entry.ParameterKVList[i+1]
						}
					}
				}
			}
			if diff := cmp.Diff([]string{usingPlannerLog}, gotLogMsgs); diff != "" {
				t.Errorf("Unexpected NewPlanner logs (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.cqPlanner, gotPlanner); diff != "" {
				t.Errorf("Unexpected planner log value (-want,+got):\n%s", diff)
			}
		})
	}
}
