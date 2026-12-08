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

package v1beta1

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

func TestWorkloadConvertTo(t *testing.T) {
	defaultObjectMeta := metav1.ObjectMeta{
		Name:      "test-workload",
		Namespace: "default",
	}

	testCases := map[string]struct {
		input    *Workload
		expected *kueue.Workload
	}{
		"nil AccumulatedPastExexcutionTimeSeconds": {
			input: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					AccumulatedPastExexcutionTimeSeconds: nil,
				},
			},
			expected: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					AccumulatedPastExecutionTimeSeconds: nil,
				},
			},
		},
		"zero AccumulatedPastExexcutionTimeSeconds": {
			input: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					AccumulatedPastExexcutionTimeSeconds: new(int32(0)),
				},
			},
			expected: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					AccumulatedPastExecutionTimeSeconds: new(int32(0)),
				},
			},
		},
		"non-zero AccumulatedPastExexcutionTimeSeconds": {
			input: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					AccumulatedPastExexcutionTimeSeconds: new(int32(3600)),
				},
			},
			expected: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					AccumulatedPastExecutionTimeSeconds: new(int32(3600)),
				},
			},
		},
		"with conditions and other fields": {
			input: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "Admitted",
							Status: metav1.ConditionTrue,
							Reason: "AdmittedByClusterQueue",
						},
					},
					AccumulatedPastExexcutionTimeSeconds: new(int32(7200)),
				},
			},
			expected: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "Admitted",
							Status: metav1.ConditionTrue,
							Reason: "AdmittedByClusterQueue",
						},
					},
					AccumulatedPastExecutionTimeSeconds: new(int32(7200)),
				},
			},
		},
		"with PodPriorityClassSource": {
			input: &Workload{
				ObjectMeta: defaultObjectMeta,
				Spec: WorkloadSpec{
					Priority:            new(int32(100)),
					PriorityClassSource: PodPriorityClassSource,
					PriorityClassName:   "low",
				},
			},
			expected: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Spec: kueue.WorkloadSpec{
					Priority: new(int32(100)),
					PriorityClassRef: &kueue.PriorityClassRef{
						Group: kueue.PodPriorityClassGroup,
						Kind:  kueue.PodPriorityClassKind,
						Name:  "low",
					},
				},
			},
		},
		"with WorkloadPriorityClassSource": {
			input: &Workload{
				ObjectMeta: defaultObjectMeta,
				Spec: WorkloadSpec{
					Priority:            new(int32(100)),
					PriorityClassSource: WorkloadPriorityClassSource,
					PriorityClassName:   "low",
				},
			},
			expected: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Spec: kueue.WorkloadSpec{
					Priority: new(int32(100)),
					PriorityClassRef: &kueue.PriorityClassRef{
						Group: kueue.WorkloadPriorityClassGroup,
						Kind:  kueue.WorkloadPriorityClassKind,
						Name:  "low",
					},
				},
			},
		},
		"with TopologyAssignment": {
			input: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					Admission: &Admission{
						PodSetAssignments: []PodSetAssignment{
							{
								TopologyAssignment: &TopologyAssignment{
									Levels: []string{"a", "b"},
									Domains: []TopologyDomainAssignment{
										{
											Values: []string{"a1", "b1"},
											Count:  10,
										},
										{
											Values: []string{"a1", "b2"},
											Count:  20,
										},
									},
								},
							},
						},
					},
				},
			},
			expected: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								TopologyAssignment: &kueue.TopologyAssignment{
									Levels: []string{"a", "b"},
									Slices: []kueue.TopologyAssignmentSlice{
										{
											DomainCount: 2,
											ValuesPerLevel: []kueue.TopologyAssignmentSliceLevelValues{
												{
													Universal: new("a1"),
												},
												{
													Individual: &kueue.TopologyAssignmentSliceLevelIndividualValues{
														Prefix: new("b"),
														Roots:  []string{"1", "2"},
													},
												},
											},
											PodCounts: kueue.TopologyAssignmentSlicePodCounts{
												Individual: []int32{10, 20},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			result := &kueue.Workload{}
			if err := tc.input.ConvertTo(result); err != nil {
				t.Fatalf("ConvertTo failed: %v", err)
			}
			if diff := cmp.Diff(tc.expected, result); diff != "" {
				t.Errorf("unexpected conversion result (-want +got):\n%s", diff)
			}
		})
	}
}

func TestWorkloadConvertFrom(t *testing.T) {
	defaultObjectMeta := metav1.ObjectMeta{
		Name:      "test-workload",
		Namespace: "default",
	}

	testCases := map[string]struct {
		input    *kueue.Workload
		expected *Workload
	}{
		"nil AccumulatedPastExecutionTimeSeconds": {
			input: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					AccumulatedPastExecutionTimeSeconds: nil,
				},
			},
			expected: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					AccumulatedPastExexcutionTimeSeconds: nil,
				},
			},
		},
		"zero AccumulatedPastExecutionTimeSeconds": {
			input: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					AccumulatedPastExecutionTimeSeconds: new(int32(0)),
				},
			},
			expected: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					AccumulatedPastExexcutionTimeSeconds: new(int32(0)),
				},
			},
		},
		"non-zero AccumulatedPastExecutionTimeSeconds": {
			input: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					AccumulatedPastExecutionTimeSeconds: new(int32(3600)),
				},
			},
			expected: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					AccumulatedPastExexcutionTimeSeconds: new(int32(3600)),
				},
			},
		},
		"with conditions and other fields": {
			input: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "Finished",
							Status: metav1.ConditionTrue,
							Reason: "JobFinished",
						},
					},
					AccumulatedPastExecutionTimeSeconds: new(int32(1800)),
				},
			},
			expected: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "Finished",
							Status: metav1.ConditionTrue,
							Reason: "JobFinished",
						},
					},
					AccumulatedPastExexcutionTimeSeconds: new(int32(1800)),
				},
			},
		},
		"with PodPriorityClassRef": {
			input: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Spec: kueue.WorkloadSpec{
					Priority: new(int32(100)),
					PriorityClassRef: &kueue.PriorityClassRef{
						Group: kueue.PodPriorityClassGroup,
						Kind:  kueue.PodPriorityClassKind,
						Name:  "low",
					},
				},
			},
			expected: &Workload{
				ObjectMeta: defaultObjectMeta,
				Spec: WorkloadSpec{
					Priority:            new(int32(100)),
					PriorityClassSource: PodPriorityClassSource,
					PriorityClassName:   "low",
				},
			},
		},
		"with WorkloadPriorityClassRef": {
			input: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Spec: kueue.WorkloadSpec{
					Priority: new(int32(100)),
					PriorityClassRef: &kueue.PriorityClassRef{
						Group: kueue.WorkloadPriorityClassGroup,
						Kind:  kueue.WorkloadPriorityClassKind,
						Name:  "low",
					},
				},
			},
			expected: &Workload{
				ObjectMeta: defaultObjectMeta,
				Spec: WorkloadSpec{
					Priority:            new(int32(100)),
					PriorityClassSource: WorkloadPriorityClassSource,
					PriorityClassName:   "low",
				},
			},
		},
		"with TopologyAssignment": {
			input: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								TopologyAssignment: &kueue.TopologyAssignment{
									Levels: []string{"a", "b"},
									Slices: []kueue.TopologyAssignmentSlice{
										{
											DomainCount: 2,
											ValuesPerLevel: []kueue.TopologyAssignmentSliceLevelValues{
												{
													Universal: new("a1"),
												},
												{
													Individual: &kueue.TopologyAssignmentSliceLevelIndividualValues{
														Prefix: new("b"),
														Roots:  []string{"1", "2"},
													},
												},
											},
											PodCounts: kueue.TopologyAssignmentSlicePodCounts{
												Individual: []int32{10, 20},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expected: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					Admission: &Admission{
						PodSetAssignments: []PodSetAssignment{
							{
								TopologyAssignment: &TopologyAssignment{
									Levels: []string{"a", "b"},
									Domains: []TopologyDomainAssignment{
										{
											Values: []string{"a1", "b1"},
											Count:  10,
										},
										{
											Values: []string{"a1", "b2"},
											Count:  20,
										},
									},
								},
							},
						},
					},
				},
			},
		},
		"with TopologyAssignment, multiple slices": {
			input: &kueue.Workload{
				ObjectMeta: defaultObjectMeta,
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{
						PodSetAssignments: []kueue.PodSetAssignment{
							{
								TopologyAssignment: &kueue.TopologyAssignment{
									Levels: []string{"a", "b"},
									Slices: []kueue.TopologyAssignmentSlice{
										{
											DomainCount: 2,
											ValuesPerLevel: []kueue.TopologyAssignmentSliceLevelValues{
												{
													Universal: new("a1"),
												},
												{
													Individual: &kueue.TopologyAssignmentSliceLevelIndividualValues{
														Prefix: new("b"),
														Roots:  []string{"1", "2"},
													},
												},
											},
											PodCounts: kueue.TopologyAssignmentSlicePodCounts{
												Individual: []int32{10, 20},
											},
										},
										{
											DomainCount: 2,
											ValuesPerLevel: []kueue.TopologyAssignmentSliceLevelValues{
												{
													Universal: new("a2"),
												},
												{
													Individual: &kueue.TopologyAssignmentSliceLevelIndividualValues{
														Roots:  []string{"first", "second"},
														Suffix: new("-in-a2"),
													},
												},
											},
											PodCounts: kueue.TopologyAssignmentSlicePodCounts{
												Universal: new(int32(50)),
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expected: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					Admission: &Admission{
						PodSetAssignments: []PodSetAssignment{
							{
								TopologyAssignment: &TopologyAssignment{
									Levels: []string{"a", "b"},
									Domains: []TopologyDomainAssignment{
										{
											Values: []string{"a1", "b1"},
											Count:  10,
										},
										{
											Values: []string{"a1", "b2"},
											Count:  20,
										},
										{
											Values: []string{"a2", "first-in-a2"},
											Count:  50,
										},
										{
											Values: []string{"a2", "second-in-a2"},
											Count:  50,
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			result := &Workload{}
			if err := result.ConvertFrom(tc.input); err != nil {
				t.Fatalf("ConvertFrom failed: %v", err)
			}
			if diff := cmp.Diff(tc.expected, result); diff != "" {
				t.Errorf("unexpected conversion result (-want +got):\n%s", diff)
			}
		})
	}
}

func TestWorkloadConversion_RoundTrip(t *testing.T) {
	defaultObjectMeta := metav1.ObjectMeta{
		Name:      "test-workload",
		Namespace: "default",
	}

	testCases := map[string]struct {
		v1beta1Obj *Workload
	}{
		"complete Workload with AccumulatedPastExexcutionTimeSeconds": {
			v1beta1Obj: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "Admitted",
							Status: metav1.ConditionTrue,
							Reason: "AdmittedByClusterQueue",
						},
					},
					AccumulatedPastExexcutionTimeSeconds: new(int32(5400)),
				},
			},
		},
		"Workload with nil AccumulatedPastExexcutionTimeSeconds": {
			v1beta1Obj: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					AccumulatedPastExexcutionTimeSeconds: nil,
				},
			},
		},
		"Workload with zero AccumulatedPastExexcutionTimeSeconds": {
			v1beta1Obj: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					AccumulatedPastExexcutionTimeSeconds: new(int32(0)),
				},
			},
		},
		"Workload with PodPriorityClassSource": {
			v1beta1Obj: &Workload{
				ObjectMeta: defaultObjectMeta,
				Spec: WorkloadSpec{
					Priority:            new(int32(100)),
					PriorityClassSource: PodPriorityClassSource,
					PriorityClassName:   "low",
				},
			},
		},
		"Workload with WorkloadPriorityClassSource": {
			v1beta1Obj: &Workload{
				ObjectMeta: defaultObjectMeta,
				Spec: WorkloadSpec{
					Priority:            new(int32(100)),
					PriorityClassSource: WorkloadPriorityClassSource,
					PriorityClassName:   "low",
				},
			},
		},
		"Workload with TopologyAssignment": {
			v1beta1Obj: &Workload{
				ObjectMeta: defaultObjectMeta,
				Status: WorkloadStatus{
					Admission: &Admission{
						PodSetAssignments: []PodSetAssignment{
							{
								TopologyAssignment: &TopologyAssignment{
									Levels: []string{"a", "b"},
									Domains: []TopologyDomainAssignment{
										{
											Values: []string{"a1", "b1"},
											Count:  10,
										},
										{
											Values: []string{"a1", "b2"},
											Count:  20,
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			// Convert v1beta1 -> v1beta2
			v1beta2Obj := &kueue.Workload{}
			if err := tc.v1beta1Obj.ConvertTo(v1beta2Obj); err != nil {
				t.Fatalf("ConvertTo failed: %v", err)
			}

			// Convert v1beta2 -> v1beta1 (round-trip)
			roundTripped := &Workload{}
			if err := roundTripped.ConvertFrom(v1beta2Obj); err != nil {
				t.Fatalf("ConvertFrom failed: %v", err)
			}

			// Verify round-trip
			if diff := cmp.Diff(tc.v1beta1Obj, roundTripped); diff != "" {
				t.Errorf("round-trip conversion produced diff (-original +roundtripped):\n%s", diff)
			}
		})
	}
}
