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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	visibility "sigs.k8s.io/kueue/apis/visibility/v1beta2"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestWorkloadPrint(t *testing.T) {
	testStartTime := time.Now()
	creationTime := testStartTime.Add(-time.Hour).Truncate(time.Second)
	admittedTime := testStartTime.Add(-30 * time.Minute).Truncate(time.Second)
	finishedTime := testStartTime.Add(-10 * time.Minute).Truncate(time.Second)

	testCases := map[string]struct {
		in        *kueue.WorkloadList
		resources *listWorkloadResources
		out       []metav1.TableRow
	}{
		"should print pending workload with owner crd and queue position": {
			in: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl-pending", "ns1").
						Queue("lq1").
						Creation(creationTime).
						OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid-1").
						Obj(),
				},
			},
			resources: &listWorkloadResources{
				localQueues: map[string]*kueue.LocalQueue{
					"ns1/lq1": utiltestingapi.MakeLocalQueue("lq1", "ns1").
						ClusterQueue("cq-from-lq").
						Obj(),
				},
				pendingWorkloads: map[workload.Reference]*visibility.PendingWorkload{
					workload.NewReference("ns1", "wl-pending"): {
						PositionInLocalQueue: 4,
					},
				},
				apiResourceLists: map[string]*metav1.APIResourceList{
					"batch/v1": {
						APIResources: []metav1.APIResource{
							{Kind: "Job", SingularName: "job"},
						},
					},
				},
			},
			out: []metav1.TableRow{
				{
					Cells: []any{
						"wl-pending",
						"job.batch",
						"job1",
						kueue.LocalQueueName("lq1"),
						"cq-from-lq",
						"PENDING",
						"4",
						"",
						"60m",
					},
					Object: runtime.RawExtension{
						Object: utiltestingapi.MakeWorkload("wl-pending", "ns1").
							Queue("lq1").
							Creation(creationTime).
							OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job1", "uid-1").
							Obj(),
					},
				},
			},
		},
		"should print admitted workload with running exec time": {
			in: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl-admitted", "ns1").
						Queue("lq1").
						Creation(creationTime).
						ReserveQuotaAt(utiltestingapi.MakeAdmission("cq1").Obj(), admittedTime).
						AdmittedAt(true, admittedTime).
						Obj(),
				},
			},
			out: []metav1.TableRow{
				{
					Cells: []any{
						"wl-admitted",
						"",
						"",
						kueue.LocalQueueName("lq1"),
						"cq1",
						"ADMITTED",
						"",
						"30m",
						"60m",
					},
					Object: runtime.RawExtension{
						Object: utiltestingapi.MakeWorkload("wl-admitted", "ns1").
							Queue("lq1").
							Creation(creationTime).
							ReserveQuotaAt(utiltestingapi.MakeAdmission("cq1").Obj(), admittedTime).
							AdmittedAt(true, admittedTime).
							Obj(),
					},
				},
			},
		},
		"should print finished workload with bounded exec time": {
			in: &kueue.WorkloadList{
				Items: []kueue.Workload{
					*utiltestingapi.MakeWorkload("wl-finished", "ns1").
						Queue("lq1").
						Creation(creationTime).
						ReserveQuotaAt(utiltestingapi.MakeAdmission("cq1").Obj(), admittedTime).
						AdmittedAt(true, admittedTime).
						FinishedAt(finishedTime).
						Obj(),
				},
			},
			out: []metav1.TableRow{
				{
					Cells: []any{
						"wl-finished",
						"",
						"",
						kueue.LocalQueueName("lq1"),
						"cq1",
						"FINISHED",
						"",
						"20m",
						"60m",
					},
					Object: runtime.RawExtension{
						Object: utiltestingapi.MakeWorkload("wl-finished", "ns1").
							Queue("lq1").
							Creation(creationTime).
							ReserveQuotaAt(utiltestingapi.MakeAdmission("cq1").Obj(), admittedTime).
							AdmittedAt(true, admittedTime).
							FinishedAt(finishedTime).
							Obj(),
					},
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			p := newWorkloadTablePrinter().
				WithClock(testingclock.NewFakeClock(testStartTime)).
				WithResources(tc.resources)
			out := p.printWorkloadList(tc.in)
			if diff := cmp.Diff(tc.out, out); diff != "" {
				t.Errorf("Unexpected result (-want,+got):\n%s", diff)
			}
		})
	}
}
