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

package filters

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingalpha "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestNewExecutionFilter(t *testing.T) {
	tests := map[string]struct {
		constraint kueuealpha.PreemptionConfigDurationConstraint
		preemptor  *kueue.Workload
		wantErr    *FilterBuildError
	}{
		"valid constraint returns no error": {
			constraint: *utiltestingalpha.MakeDurationConstraint().
				Comparison(kueuealpha.LessThan).
				Obj(),
			preemptor: utiltestingapi.MakeWorkload("preemptor", "ns").Obj(),
		},
		"unsupported Execution comparison returns build error": {
			constraint: *utiltestingalpha.MakeDurationConstraint().
				Comparison(kueuealpha.NumericComparison("InvalidComparison")).
				Obj(),
			preemptor: utiltestingapi.MakeWorkload("preemptor", "ns").Obj(),
			wantErr: &FilterBuildError{
				Filter: FilterTimeConstraintsExecution,
				Reason: ReasonUnsupportedComparison,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			workloadInfo := workload.NewInfo(log, tc.preemptor)

			_, gotErr := NewExecutionFilter(log, time.Now(), tc.constraint, workloadInfo)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("NewExecutionFilter() error mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestExecutionFilterMatches(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	baseWl := utiltestingapi.MakeWorkload("test-workload", "ns")

	type TestCase struct {
		candidate   *kueue.Workload
		wantMatch   bool
		wantRetryAt *time.Time
	}

	tests := []struct {
		constraint kueuealpha.PreemptionConfigDurationConstraint
		preemptor  *kueue.Workload
		testCases  map[string]TestCase
	}{
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().MinSeconds(10).Obj(),
			preemptor:  utiltestingapi.MakeWorkload("preemptor", "ns").Obj(),
			testCases: map[string]TestCase{
				"MinSeconds: Candidate with less cumulative execution duration": {
					candidate:   baseWl.Clone().Creation(now.Add(-5*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-4*time.Second)).Obj(),
					wantMatch:   false,
					wantRetryAt: new(now.Add(5 * time.Second)),
				},
				"MinSeconds: Candidate with equal cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-10*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-9*time.Second)).Obj(),
					wantMatch: true,
				},
				"MinSeconds: Candidate with more cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-15*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-14*time.Second)).Obj(),
					wantMatch: true,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().MaxSeconds(10).Obj(),
			preemptor:  utiltestingapi.MakeWorkload("preemptor", "ns").Obj(),
			testCases: map[string]TestCase{
				"MaxSeconds: Candidate with less cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-5*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-4*time.Second)).Obj(),
					wantMatch: true,
				},
				"MaxSeconds: Candidate with equal cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-10*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-9*time.Second)).Obj(),
					wantMatch: true,
				},
				"MaxSeconds: Candidate with more cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-15*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-14*time.Second)).Obj(),
					wantMatch: false,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().Comparison(kueuealpha.LessThan).Obj(),
			preemptor:  utiltestingapi.MakeWorkload("preemptor", "ns").PastAdmittedTime(10).Obj(),
			testCases: map[string]TestCase{
				"Comparison LessThan: Candidate with less cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-5*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-4*time.Second)).Obj(),
					wantMatch: true,
				},
				"Comparison LessThan: Candidate with equal cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-10*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-9*time.Second)).Obj(),
					wantMatch: false,
				},
				"Comparison LessThan: Candidate with more cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-15*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-14*time.Second)).Obj(),
					wantMatch: false,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().Comparison(kueuealpha.LessThanOrEqual).Obj(),
			preemptor:  utiltestingapi.MakeWorkload("preemptor", "ns").PastAdmittedTime(10).Obj(),
			testCases: map[string]TestCase{
				"Comparison LessThanOrEqual: Candidate with less cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-5*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-4*time.Second)).Obj(),
					wantMatch: true,
				},
				"Comparison LessThanOrEqual: Candidate with equal cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-10*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-9*time.Second)).Obj(),
					wantMatch: true,
				},
				"Comparison LessThanOrEqual: Candidate with more cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-15*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-14*time.Second)).Obj(),
					wantMatch: false,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().Comparison(kueuealpha.GreaterThan).Obj(),
			preemptor:  utiltestingapi.MakeWorkload("preemptor", "ns").PastAdmittedTime(10).Obj(),
			testCases: map[string]TestCase{
				"Comparison GreaterThan: Candidate with less cumulative execution duration": {
					candidate:   baseWl.Clone().Creation(now.Add(-5*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-4*time.Second)).Obj(),
					wantMatch:   false,
					wantRetryAt: new(now.Add(5*time.Second + time.Millisecond)),
				},
				// In the case when executionDuration for the candidate isn't increasing
				// (meaning Quota reserved but not Admitted yet), we still retry as candidate will be
				// Admitted any time soon in most cases.
				"Comparison GreaterThan: Not Admitted candidate retried on comparison": {
					candidate:   utiltestingapi.MakeWorkload("test-workload", "ns").PastAdmittedTime(5).Obj(),
					wantMatch:   false,
					wantRetryAt: new(now.Add(5*time.Second + time.Millisecond)),
				},
				"Comparison GreaterThan: Candidate with equal cumulative execution duration": {
					candidate:   baseWl.Clone().Creation(now.Add(-10*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-9*time.Second)).Obj(),
					wantMatch:   false,
					wantRetryAt: new(now.Add(time.Millisecond)),
				},
				"Comparison GreaterThan: Candidate with more cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-15*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-14*time.Second)).Obj(),
					wantMatch: true,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().Comparison(kueuealpha.GreaterThanOrEqual).Obj(),
			preemptor:  utiltestingapi.MakeWorkload("preemptor", "ns").PastAdmittedTime(10).Obj(),
			testCases: map[string]TestCase{
				"Comparison GreaterThanOrEqual: Candidate with less cumulative execution duration": {
					candidate:   baseWl.Clone().Creation(now.Add(-5*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-4*time.Second)).Obj(),
					wantMatch:   false,
					wantRetryAt: new(now.Add(5 * time.Second)),
				},
				// In the case when executionDuration for the candidate isn't increasing
				// (meaning Quota reserved but not Admitted yet), we still retry as candidate will be
				// Admitted any time soon in most cases.
				"Comparison GreaterThanOrEqual: Not Admitted candidate retried on comparison": {
					candidate:   utiltestingapi.MakeWorkload("test-workload", "ns").PastAdmittedTime(5).Obj(),
					wantMatch:   false,
					wantRetryAt: new(now.Add(5 * time.Second)),
				},
				"Comparison GreaterThanOrEqual: Candidate with equal cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-10*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-9*time.Second)).Obj(),
					wantMatch: true,
				},
				"Comparison GreaterThanOrEqual: Candidate with more cumulative execution duration": {
					candidate: baseWl.Clone().Creation(now.Add(-15*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-14*time.Second)).Obj(),
					wantMatch: true,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().
				MinSeconds(5).
				MaxSeconds(10).
				Comparison(kueuealpha.LessThan).
				Obj(),
			preemptor: utiltestingapi.MakeWorkload("preemptor", "ns").PastAdmittedTime(10).Obj(),
			testCases: map[string]TestCase{
				"Multiple constraints, all satisfied": {
					candidate: baseWl.Clone().Creation(now.Add(-5*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-4*time.Second)).Obj(),
					wantMatch: true,
				},
				"Multiple constraints, MinSeconds isn't satisfied": {
					candidate:   baseWl.Clone().Creation(now.Add(-3*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-2*time.Second)).Obj(),
					wantMatch:   false,
					wantRetryAt: new(now.Add(2 * time.Second)),
				},
				"Multiple constraints, MaxSeconds isn't satisfied": {
					candidate: baseWl.Clone().Creation(now.Add(-15*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-14*time.Second)).Obj(),
					wantMatch: false,
				},
				"Multiple constraints for candidate with first execution, all satisfied": {
					candidate: baseWl.Clone().Creation(now.Add(-5*time.Second)).AdmittedAt(true, now.Add(-5*time.Second)).Obj(),
					wantMatch: true,
				},
				"Multiple constraints for candidate with first execution, MinSeconds isn't satisfied": {
					candidate:   baseWl.Clone().Creation(now.Add(-3*time.Second)).AdmittedAt(true, now.Add(-3*time.Second)).Obj(),
					wantMatch:   false,
					wantRetryAt: new(now.Add(2 * time.Second)),
				},
				"Multiple constraints for candidate with first execution, MaxSeconds isn't satisfied": {
					candidate: baseWl.Clone().Creation(now.Add(-15*time.Second)).AdmittedAt(true, now.Add(-15*time.Second)).Obj(),
					wantMatch: false,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().
				MinSeconds(10).
				Comparison(kueuealpha.LessThan).
				Obj(),
			preemptor: utiltestingapi.MakeWorkload("preemptor", "ns").PastAdmittedTime(5).Obj(),
			testCases: map[string]TestCase{
				"Comparison which cannot be satisfied invalidates potential retry from MinSeconds": {
					candidate: baseWl.Clone().Creation(now.Add(-7*time.Second)).PastAdmittedTime(1).AdmittedAt(true, now.Add(-6*time.Second)).Obj(),
					wantMatch: false,
				},
			},
		},
	}

	for _, group := range tests {
		for name, tc := range group.testCases {
			t.Run(name, func(t *testing.T) {
				_, log := utiltesting.ContextWithLog(t)

				preemptorWlInfo := workload.NewInfo(log, group.preemptor)
				filter, err := NewExecutionFilter(log, now, group.constraint, preemptorWlInfo)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				wlInfo := workload.NewInfo(log, tc.candidate)
				gotRetryAt, gotMatch := filter.Matches(wlInfo)
				if gotMatch != tc.wantMatch {
					t.Errorf("Unexpected match = %v, want %v", gotMatch, tc.wantMatch)
				}
				if diff := cmp.Diff(tc.wantRetryAt, gotRetryAt); diff != "" {
					t.Errorf("Unexpected retryAt (-want +got):\n%s", diff)
				}
			})
		}
	}
}

func TestNewSinceCreationFilter(t *testing.T) {
	tests := map[string]struct {
		constraint kueuealpha.PreemptionConfigDurationConstraint
		preemptor  *kueue.Workload
		wantErr    *FilterBuildError
	}{
		"valid constraint returns no error": {
			constraint: *utiltestingalpha.MakeDurationConstraint().
				Comparison(kueuealpha.LessThan).
				Obj(),
			preemptor: utiltestingapi.MakeWorkload("preemptor", "ns").Obj(),
		},
		"unsupported SinceCreation comparison returns build error": {
			constraint: *utiltestingalpha.MakeDurationConstraint().
				Comparison(kueuealpha.NumericComparison("InvalidComparison")).
				Obj(),
			preemptor: utiltestingapi.MakeWorkload("preemptor", "ns").Obj(),
			wantErr: &FilterBuildError{
				Filter: FilterTimeConstraintsSinceCreation,
				Reason: ReasonUnsupportedComparison,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			workloadInfo := workload.NewInfo(log, tc.preemptor)

			_, gotErr := NewSinceCreationFilter(log, time.Now(), tc.constraint, workloadInfo)
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("NewSinceCreationFilter() error mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSinceCreationFilterMatches(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	makeWorkload := utiltestingapi.MakeWorkload

	type TestCase struct {
		candidate   *kueue.Workload
		wantMatch   bool
		wantRetryAt *time.Time
	}

	tests := []struct {
		constraint kueuealpha.PreemptionConfigDurationConstraint
		preemptor  *kueue.Workload
		testCases  map[string]TestCase
	}{
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().MinSeconds(10).Obj(),
			preemptor:  makeWorkload("preemptor", "ns").Obj(),
			testCases: map[string]TestCase{
				"MinSeconds: Candidate with less since creation duration": {
					candidate:   makeWorkload("candidate", "ns").Creation(now.Add(-5 * time.Second)).Obj(),
					wantMatch:   false,
					wantRetryAt: new(now.Add(5 * time.Second)),
				},
				"MinSeconds: Candidate with equal since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
					wantMatch: true,
				},
				"MinSeconds: Candidate with more since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-15 * time.Second)).Obj(),
					wantMatch: true,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().MaxSeconds(10).Obj(),
			preemptor:  makeWorkload("preemptor", "ns").Obj(),
			testCases: map[string]TestCase{
				"MaxSeconds: Candidate with less since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-5 * time.Second)).Obj(),
					wantMatch: true,
				},
				"MaxSeconds: Candidate with equal since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
					wantMatch: true,
				},
				"MaxSeconds: Candidate with more since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-15 * time.Second)).Obj(),
					wantMatch: false,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().Comparison(kueuealpha.LessThan).Obj(),
			preemptor:  makeWorkload("preemptor", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
			testCases: map[string]TestCase{
				"Comparison LessThan: Candidate with smaller since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-5 * time.Second)).Obj(),
					wantMatch: true,
				},
				"Comparison LessThan: Candidate with equal since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
					wantMatch: false,
				},
				"Comparison LessThan: Candidate with bigger since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-15 * time.Second)).Obj(),
					wantMatch: false,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().Comparison(kueuealpha.LessThanOrEqual).Obj(),
			preemptor:  makeWorkload("preemptor", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
			testCases: map[string]TestCase{
				"Comparison LessThanOrEqual: Candidate with smaller since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-5 * time.Second)).Obj(),
					wantMatch: true,
				},
				"Comparison LessThanOrEqual: Candidate with equal since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
					wantMatch: true,
				},
				"Comparison LessThanOrEqual: Candidate with bigger since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-15 * time.Second)).Obj(),
					wantMatch: false,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().Comparison(kueuealpha.GreaterThan).Obj(),
			preemptor:  makeWorkload("preemptor", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
			testCases: map[string]TestCase{
				"Comparison GreaterThan: Candidate with smaller since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-5 * time.Second)).Obj(),
					wantMatch: false,
				},
				"Comparison GreaterThan: Candidate with equal since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
					wantMatch: false,
				},
				"Comparison GreaterThan: Candidate with bigger since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-15 * time.Second)).Obj(),
					wantMatch: true,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().Comparison(kueuealpha.GreaterThanOrEqual).Obj(),
			preemptor:  makeWorkload("preemptor", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
			testCases: map[string]TestCase{
				"Comparison GreaterThanOrEqual: Candidate with smaller since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-5 * time.Second)).Obj(),
					wantMatch: false,
				},
				"Comparison GreaterThanOrEqual: Candidate with equal since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
					wantMatch: true,
				},
				"Comparison GreaterThanOrEqual: Candidate with bigger since creation duration": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-15 * time.Second)).Obj(),
					wantMatch: true,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().
				MinSeconds(5).
				MaxSeconds(15).
				Comparison(kueuealpha.LessThan).Obj(),
			preemptor: makeWorkload("preemptor", "ns").Creation(now.Add(-10 * time.Second)).Obj(),
			testCases: map[string]TestCase{
				"Multiple constraints, all satisfied": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-5 * time.Second)).Obj(),
					wantMatch: true,
				},
				"Multiple constraints, MinSeconds isn't satisfied": {
					candidate:   makeWorkload("candidate", "ns").Creation(now.Add(-3 * time.Second)).Obj(),
					wantMatch:   false,
					wantRetryAt: new(now.Add(2 * time.Second)),
				},
				"Multiple constraints, Comparison isn't satisfied": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-11 * time.Second)).Obj(),
					wantMatch: false,
				},
			},
		},
		{
			constraint: *utiltestingalpha.MakeDurationConstraint().
				MinSeconds(10).
				Comparison(kueuealpha.LessThan).
				Obj(),
			preemptor: makeWorkload("preemptor", "ns").Creation(now.Add(-5 * time.Second)).Obj(),
			testCases: map[string]TestCase{
				"Comparison which cannot be satisfied invalidates potential retry from MinSeconds": {
					candidate: makeWorkload("candidate", "ns").Creation(now.Add(-7 * time.Second)).Obj(),
					wantMatch: false,
				},
			},
		},
	}

	for _, group := range tests {
		for name, tc := range group.testCases {
			t.Run(name, func(t *testing.T) {
				_, log := utiltesting.ContextWithLog(t)

				preemptorWlInfo := workload.NewInfo(log, group.preemptor)
				filter, err := NewSinceCreationFilter(log, now, group.constraint, preemptorWlInfo)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				wlInfo := workload.NewInfo(log, tc.candidate)
				gotRetryAt, gotMatch := filter.Matches(wlInfo)
				if gotMatch != tc.wantMatch {
					t.Errorf("Unexpected match = %v, want %v", gotMatch, tc.wantMatch)
				}
				if diff := cmp.Diff(tc.wantRetryAt, gotRetryAt); diff != "" {
					t.Errorf("Unexpected retryAt (-want +got):\n%s", diff)
				}
			})
		}
	}
}
