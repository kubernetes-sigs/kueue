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

package list

import (
	"bytes"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestClusterQueuePrint(t *testing.T) {
	testStartTime := time.Now()
	creationTime := testStartTime.Add(-time.Hour).Truncate(time.Second)

	testCases := map[string]struct {
		in  *kueue.ClusterQueueList
		out []metav1.TableRow
	}{
		"should print active cluster queue": {
			in: &kueue.ClusterQueueList{
				Items: []kueue.ClusterQueue{
					*utiltestingapi.MakeClusterQueue("cq1").
						Cohort("cohort1").
						Creation(creationTime).
						PendingWorkloads(3).
						AdmittedWorkloads(2).
						Active(metav1.ConditionTrue).
						Obj(),
				},
			},
			out: []metav1.TableRow{
				{
					Cells: []any{"cq1", kueue.CohortReference("cohort1"), int32(3), int32(2), true, "60m"},
					Object: runtime.RawExtension{
						Object: utiltestingapi.MakeClusterQueue("cq1").
							Cohort("cohort1").
							Creation(creationTime).
							PendingWorkloads(3).
							AdmittedWorkloads(2).
							Active(metav1.ConditionTrue).
							Obj(),
					},
				},
			},
		},
		"should print inactive cluster queue": {
			in: &kueue.ClusterQueueList{
				Items: []kueue.ClusterQueue{
					*utiltestingapi.MakeClusterQueue("cq2").
						Cohort("cohort2").
						Creation(creationTime).
						Active(metav1.ConditionFalse).
						Obj(),
				},
			},
			out: []metav1.TableRow{
				{
					Cells: []any{"cq2", kueue.CohortReference("cohort2"), int32(0), int32(0), false, "60m"},
					Object: runtime.RawExtension{
						Object: utiltestingapi.MakeClusterQueue("cq2").
							Cohort("cohort2").
							Creation(creationTime).
							Active(metav1.ConditionFalse).
							Obj(),
					},
				},
			},
		},
		"should print cluster queue without active condition as inactive": {
			in: &kueue.ClusterQueueList{
				Items: []kueue.ClusterQueue{
					*utiltestingapi.MakeClusterQueue("cq3").
						Creation(creationTime).
						Obj(),
				},
			},
			out: []metav1.TableRow{
				{
					Cells: []any{"cq3", kueue.CohortReference(""), int32(0), int32(0), false, "60m"},
					Object: runtime.RawExtension{
						Object: utiltestingapi.MakeClusterQueue("cq3").
							Creation(creationTime).
							Obj(),
					},
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			p := newClusterQueueTablePrinter().WithClock(testingclock.NewFakeClock(testStartTime))
			out := p.printClusterQueueList(tc.in)
			if diff := cmp.Diff(tc.out, out, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime")); diff != "" {
				t.Errorf("Unexpected result (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestClusterQueuePrintObj(t *testing.T) {
	testStartTime := time.Now()
	creationTime := testStartTime.Add(-time.Hour).Truncate(time.Second)

	t.Run("should print table output", func(t *testing.T) {
		cq := utiltestingapi.MakeClusterQueue("cq1").
			Cohort("cohort1").
			Creation(creationTime).
			Active(metav1.ConditionTrue).
			Obj()

		var buf bytes.Buffer
		p := newClusterQueueTablePrinter().WithClock(testingclock.NewFakeClock(testStartTime)).WithHeaders(true)
		if err := p.PrintObj(&kueue.ClusterQueueList{Items: []kueue.ClusterQueue{*cq}}, &buf); err != nil {
			t.Fatalf("PrintObj returned unexpected error: %v", err)
		}
		want := `NAME   COHORT    PENDING WORKLOADS   ADMITTED WORKLOADS   ACTIVE   AGE
cq1    cohort1   0                   0                    true     60m
`
		if diff := cmp.Diff(want, buf.String()); diff != "" {
			t.Errorf("Unexpected output (-want,+got):\n%s", diff)
		}
	})

	t.Run("should return error on invalid object type", func(t *testing.T) {
		var buf bytes.Buffer
		p := newClusterQueueTablePrinter()
		if err := p.PrintObj(&kueue.LocalQueueList{}, &buf); err == nil {
			t.Fatal("Expected error for invalid object type, got nil")
		}
	})
}
