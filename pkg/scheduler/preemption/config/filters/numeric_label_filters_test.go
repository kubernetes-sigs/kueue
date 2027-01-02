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

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestNumericLabelFilterMatches(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	cases := map[string]struct {
		constraint kueuealpha.PreemptionConfigNumericLabelConstraint
		preemptor  *kueue.Workload
		candidate  *kueue.Workload
		wantMatch  bool
	}{
		// 1. Numeric comparisons (LessThanOrEqual, LessThan, GreaterThan, GreaterThanOrEqual)
		"LessThanOrEqual: candidate strictly smaller than preemptor matches": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "4").Obj(),
			wantMatch: true,
		},
		"LessThanOrEqual: candidate equal to preemptor matches": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			wantMatch: true,
		},
		"LessThanOrEqual: candidate greater than preemptor rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "16").Obj(),
			wantMatch: false,
		},
		"LessThan: candidate strictly smaller matches": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThan),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "4").Obj(),
			wantMatch: true,
		},
		"LessThan: candidate equal to preemptor rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThan),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			wantMatch: false,
		},
		"LessThan: candidate strictly greater rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThan),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "16").Obj(),
			wantMatch: false,
		},
		"GreaterThan: candidate strictly greater matches": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.GreaterThan),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "16").Obj(),
			wantMatch: true,
		},
		"GreaterThan: candidate equal to preemptor rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.GreaterThan),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			wantMatch: false,
		},
		"GreaterThan: candidate strictly smaller rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.GreaterThan),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "4").Obj(),
			wantMatch: false,
		},
		"GreaterThanOrEqual: candidate strictly greater matches": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.GreaterThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "16").Obj(),
			wantMatch: true,
		},
		"GreaterThanOrEqual: candidate equal matches": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.GreaterThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			wantMatch: true,
		},
		"GreaterThanOrEqual: candidate strictly smaller rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.GreaterThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "4").Obj(),
			wantMatch: false,
		},

		// 2. Candidate Label Resolution & Defaults
		"Fallback value: candidate missing label uses the fallback value satisfying the comparison": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(4)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("other", "123").Obj(),
			wantMatch: true,
		},
		"Fallback value: candidate missing label uses the fallback value failing the comparison": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(16)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("other", "123").Obj(),
			wantMatch: false,
		},
		"Candidate missing label with nil fallback is excluded": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("other", "123").Obj(),
			wantMatch: false,
		},
		"Candidate valid label takes precedence over fallback value": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(2)),
				Comparison:    new(kueuealpha.GreaterThan),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "5").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "10").Obj(),
			wantMatch: true,
		},
		"Malformed candidate label falls back to the fallback value": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(4)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "invalid-int").Obj(),
			wantMatch: true,
		},
		"Malformed candidate label with nil fallback is excluded": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "invalid-int").Obj(),
			wantMatch: false,
		},
		"Candidate with nil labels map falls back to the fallback value": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(4)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Obj(),
			wantMatch: true,
		},
		"Candidate with nil labels map and nil fallback is excluded": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Obj(),
			wantMatch: false,
		},

		// 3. Preemptor Label Resolution & Fallbacks
		"Preemptor missing label with nil fallback rejects preemption when a comparison is required": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("other", "123").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "4").Obj(),
			wantMatch: false,
		},
		"Preemptor missing label falls back to the fallback value satisfying the comparison": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(8)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("other-key", "123").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "4").Obj(),
			wantMatch: true,
		},
		"Preemptor missing label falls back to the fallback value failing the comparison": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(4)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("other-key", "123").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			wantMatch: false,
		},
		"Preemptor malformed label with nil fallback rejects preemption when a comparison is required": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "invalid-int").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "4").Obj(),
			wantMatch: false,
		},
		"Preemptor malformed label falls back to the fallback value satisfying the comparison": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(8)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "invalid-int").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "4").Obj(),
			wantMatch: true,
		},
		"Preemptor with nil labels map falls back to the fallback value": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(8)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "4").Obj(),
			wantMatch: true,
		},
		"Both preemptor and candidate missing label use fallback value": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(4)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Obj(),
			wantMatch: true,
		},
		"Both preemptor and candidate missing label use the fallback value failing the strict comparison": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(4)),
				Comparison:    new(kueuealpha.LessThan),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Obj(),
			wantMatch: false,
		},

		// 4. Absolute Bounds (MinValue & MaxValue)
		"MinValue bound: candidate below MinValue rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:      "priority-boost",
				MinValue: new(int32(10)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("priority-boost", "5").Obj(),
			wantMatch: false,
		},
		"MinValue bound: candidate exactly equal to MinValue permitted": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:      "priority-boost",
				MinValue: new(int32(10)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("priority-boost", "10").Obj(),
			wantMatch: true,
		},
		"MinValue bound: candidate strictly greater than MinValue permitted": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:      "priority-boost",
				MinValue: new(int32(10)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("priority-boost", "15").Obj(),
			wantMatch: true,
		},
		"MaxValue bound: candidate above MaxValue rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:      "priority-boost",
				MaxValue: new(int32(10)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("priority-boost", "15").Obj(),
			wantMatch: false,
		},
		"MaxValue bound: candidate exactly equal to MaxValue permitted": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:      "priority-boost",
				MaxValue: new(int32(10)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("priority-boost", "10").Obj(),
			wantMatch: true,
		},
		"MaxValue bound: candidate strictly smaller than MaxValue permitted": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:      "priority-boost",
				MaxValue: new(int32(10)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("priority-boost", "5").Obj(),
			wantMatch: true,
		},
		"Range bounds (MinValue and MaxValue): candidate strictly inside range permitted": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:      "size",
				MinValue: new(int32(4)),
				MaxValue: new(int32(16)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			wantMatch: true,
		},
		"Range bounds (MinValue and MaxValue): candidate strictly below MinValue rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:      "size",
				MinValue: new(int32(4)),
				MaxValue: new(int32(16)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "2").Obj(),
			wantMatch: false,
		},
		"Range bounds (MinValue and MaxValue): candidate strictly above MaxValue rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:      "size",
				MinValue: new(int32(4)),
				MaxValue: new(int32(16)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "32").Obj(),
			wantMatch: false,
		},

		// 5. Unconstrained Label Key Checks (No comparison, no bounds - verifies integer label presence)
		"Unconstrained label: candidate with valid integer label matches": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key: "size",
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			wantMatch: true,
		},
		"Unconstrained label: candidate missing label without fallback rejected": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key: "size",
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("other", "123").Obj(),
			wantMatch: false,
		},
		"Unconstrained label: candidate missing label with fallback matches": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(8)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("other", "123").Obj(),
			wantMatch: true,
		},

		// 6. Non-standard & Edge Numbers (FallbackValue edge cases, parsing)
		"Negative FallbackValue: unlabeled candidate compares smaller than labeled preemptor with 0": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "prio",
				FallbackValue: new(int32(-1)),
				Comparison:    new(kueuealpha.LessThan),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("prio", "0").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Obj(),
			wantMatch: true,
		},
		"Malformed label: float string fails integer parsing and falls back to fallback value": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(4)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "9.14").Obj(),
			wantMatch: true,
		},
		"Malformed label: integer overflow string fails parsing and falls back to fallback value": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(4)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "999999999999999999").Obj(),
			wantMatch: true,
		},

		// 7. Composite Constraints & Error Handling
		"Unsupported comparison constraint rejects": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.NumericComparison("UnknownScope")),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "4").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "2").Obj(),
			wantMatch: false,
		},
		"Composite constraint: candidate passes all bounds, comparison, and fallback value": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(4)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
				MinValue:      new(int32(2)),
				MaxValue:      new(int32(8)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "6").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("distraction", "100").Obj(),
			wantMatch: true,
		},
		"Composite constraint: candidate rejected by the comparison despite passing bounds": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:           "size",
				FallbackValue: new(int32(4)),
				Comparison:    new(kueuealpha.LessThanOrEqual),
				MinValue:      new(int32(2)),
				MaxValue:      new(int32(8)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "6").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			wantMatch: false,
		},
		"Composite constraint: candidate rejected by MinValue despite passing the comparison": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.LessThan),
				MinValue:   new(int32(4)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "2").Obj(),
			wantMatch: false,
		},
		"Composite constraint: candidate rejected by MaxValue despite passing the comparison": {
			constraint: kueuealpha.PreemptionConfigNumericLabelConstraint{
				Key:        "size",
				Comparison: new(kueuealpha.GreaterThan),
				MaxValue:   new(int32(16)),
			},
			preemptor: utiltestingapi.MakeWorkload("wl", "").Label("size", "8").Obj(),
			candidate: utiltestingapi.MakeWorkload("wl", "").Label("size", "32").Obj(),
			wantMatch: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			filter := NewNumericLabelFilter(log, tc.constraint, workload.NewInfo(log, tc.preemptor))
			gotMatch := filter.Matches(workload.NewInfo(log, tc.candidate))
			if gotMatch != tc.wantMatch {
				t.Errorf("Matches() = %v, want %v", gotMatch, tc.wantMatch)
			}
		})
	}
}
