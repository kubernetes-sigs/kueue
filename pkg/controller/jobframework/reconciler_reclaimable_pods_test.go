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

package jobframework_test

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestReconcilePartiallyAdmittedJobReclaimablePods(t *testing.T) {
	baseJob := testingjob.MakeJob("job", "ns").UID("job").Queue("queue").
		Parallelism(9).Completions(9).Succeeded(4).Active(1).
		SetAnnotation(workloadjob.JobMinParallelismAnnotation, "3")
	cases := map[string]struct {
		parallelism     int32
		disabled        bool
		evicted         bool
		wantReclaimable int32
	}{
		"running partial admission uses the original request": {parallelism: 6, wantReclaimable: 4},
		"restored parallelism preserves completed work":       {parallelism: 9, wantReclaimable: 4},
		"different admission preserves completed work":        {parallelism: 5, wantReclaimable: 4},
		"disabled reclamation retains the previous count":     {parallelism: 6, disabled: true, wantReclaimable: 1},
		"eviction while holding quota retains the previous count": {
			parallelism: 6, evicted: true, wantReclaimable: 1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ReclaimablePods, !tc.disabled)
			ctx, _ := utiltesting.ContextWithLog(t)
			podSets, err := (*workloadjob.Job)(baseJob.Clone().Obj()).PodSets(ctx, nil)
			if err != nil {
				t.Fatalf("getting original PodSets: %v", err)
			}
			job := baseJob.Clone().Parallelism(tc.parallelism).Suspend(false).Obj()
			gvk := batchv1.SchemeGroupVersion.WithKind("Job")
			wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("queue").
				ControllerReference(gvk, job.Name, string(job.UID)).PodSets(podSets...).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(kueue.PodSetAssignment{
					Name: kueue.DefaultPodSetName, Count: new(tc.parallelism),
				}).Obj(), time.Now()).
				Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue}).Obj()
			if tc.evicted {
				wl.Status.Conditions = append(wl.Status.Conditions, metav1.Condition{
					Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: kueue.WorkloadEvictedByPreemption,
				})
			}
			cl := utiltesting.NewClientBuilder().WithObjects(job, wl, utiltesting.MakeNamespace("ns")).
				WithStatusSubresource(job, wl).
				WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk)).Build()
			if err := workload.UpdateReclaimablePods(ctx, cl, wl, []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}}); err != nil {
				t.Fatalf("seeding reclaimable Pods: %v", err)
			}
			r := jobframework.NewReconciler(cl, &utiltesting.EventRecorder{})
			if _, err := r.ReconcileGenericJob(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}, (*workloadjob.Job)(job)); err != nil {
				t.Fatalf("reconciling Job: %v", err)
			}
			got := &kueue.Workload{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), got); err != nil {
				t.Fatalf("getting Workload: %v", err)
			}
			want := []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: tc.wantReclaimable}}
			if diff := cmp.Diff(want, got.Status.ReclaimablePods); diff != "" {
				t.Errorf("reclaimable Pods mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
