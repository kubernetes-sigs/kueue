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
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	batchjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

// Only the optional batching interface is stubbed; reconciliation uses a real Job.
type scaleUpBatchingJob struct {
	*batchjob.Job
}

func (*scaleUpBatchingJob) ScaleUpBatchSize() (int32, bool) {
	return 8, true
}

func TestReconcileScaleUpBatching(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, false)
	now := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	gvk := batchv1.SchemeGroupVersion.WithKind("Job")
	baseJob := testingjob.MakeJob("batching", "ns").UID("job-uid").Queue("queue").
		SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Generation(2).Completions(100).Active(10).Ready(10).Suspend(false)
	podSpec := baseJob.Spec.Template.Spec
	baseWorkload := utiltestingapi.MakeWorkload("active", "ns").
		Queue("queue").Priority(0).
		Label(controllerconstants.JobUIDLabel, "job-uid").
		Finalizers(kueue.ResourceInUseFinalizerName).
		ControllerReference(gvk, "batching", "job-uid").
		Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
		Annotation(kueue.WorkloadSliceNameAnnotation, "active").
		PodSets(*utiltestingapi.MakePodSet("main", 10).PodSpec(podSpec).Obj())
	active := baseWorkload.Clone().Creation(now.Add(-time.Hour)).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment("main").Count(10).Obj()).Obj(), now.Add(-15*time.Second)).
		AdmittedAt(true, now.Add(-5*time.Second))
	replacement := baseWorkload.Clone().
		Name(jobframework.GenerateWorkloadNameWithExtra("batching", "job-uid", gvk, "2")).
		Annotation(workloadslicing.WorkloadSliceReplacementFor, "ns/active")
	cases := map[string]struct {
		parallelism       int32
		featureGates      map[featuregate.Feature]bool
		reconcilerOptions []jobframework.Option
		withoutBatching   bool
		workloads         []kueue.Workload
		wantWorkloads     []kueue.Workload
		wantResult        ctrl.Result
	}{
		"small scale-up before the deadline updates readiness and requeues": {
			parallelism: 11,
			reconcilerOptions: []jobframework.Option{
				jobframework.WithWaitForPodsReady(&configapi.WaitForPodsReady{}),
			},
			workloads: []kueue.Workload{*active.Clone().Obj()},
			wantWorkloads: []kueue.Workload{*active.Clone().Condition(metav1.Condition{
				Type:               kueue.WorkloadPodsReady,
				Status:             metav1.ConditionTrue,
				Reason:             kueue.WorkloadStarted,
				Message:            "All pods reached readiness and the workload is running",
				LastTransitionTime: metav1.NewTime(now),
			}).Obj()},
			wantResult: ctrl.Result{RequeueAfter: 45 * time.Second},
		},
		"disabled gate creates a slice immediately": {
			parallelism: 11,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithScaleUpBatching: false,
			},
			workloads: []kueue.Workload{*active.Clone().Obj()},
			wantWorkloads: []kueue.Workload{
				*active.Clone().Obj(),
				*replacement.Clone().PodSets(*utiltestingapi.MakePodSet("main", 11).PodSpec(podSpec).Obj()).Obj(),
			},
		},
		"job without the optional interface creates a slice immediately": {
			parallelism:     11,
			withoutBatching: true,
			workloads:       []kueue.Workload{*active.Clone().Obj()},
			wantWorkloads: []kueue.Workload{
				*active.Clone().Obj(),
				*replacement.Clone().PodSets(*utiltestingapi.MakePodSet("main", 11).PodSpec(podSpec).Obj()).Obj(),
			},
		},
		"small scale-up after the deadline creates a slice immediately": {
			parallelism: 11,
			workloads:   []kueue.Workload{*active.Clone().QuotaReservedTime(now.Add(-2 * time.Minute)).Obj()},
			wantWorkloads: []kueue.Workload{
				*active.Clone().QuotaReservedTime(now.Add(-2 * time.Minute)).Obj(),
				*replacement.Clone().PodSets(*utiltestingapi.MakePodSet("main", 11).PodSpec(podSpec).Obj()).Obj(),
			},
		},
		"increment from the reserved count reaches the threshold": {
			parallelism: 18,
			workloads:   []kueue.Workload{*active.Clone().PodSets(*utiltestingapi.MakePodSet("main", 17).PodSpec(podSpec).SetMinimumCount(10).Obj()).Obj()},
			wantWorkloads: []kueue.Workload{
				*active.Clone().PodSets(*utiltestingapi.MakePodSet("main", 17).PodSpec(podSpec).SetMinimumCount(10).Obj()).Obj(),
				*replacement.Clone().PodSets(*utiltestingapi.MakePodSet("main", 18).PodSpec(podSpec).Obj()).Obj(),
			},
		},
		"initial workload is created without waiting": {
			parallelism: 11,
			wantWorkloads: []kueue.Workload{*baseWorkload.Clone().
				Name(jobframework.GenerateWorkloadNameWithExtra("batching", "job-uid", gvk, "2")).
				Annotation(kueue.WorkloadSliceNameAnnotation, jobframework.GenerateWorkloadNameWithExtra("batching", "job-uid", gvk, "2")).
				PodSets(*utiltestingapi.MakePodSet("main", 11).PodSpec(podSpec).Obj()).Obj()},
		},
		"existing pending replacement is updated without waiting": {
			parallelism: 12,
			workloads: []kueue.Workload{
				*active.Clone().Obj(),
				*replacement.Clone().Creation(now).PodSets(*utiltestingapi.MakePodSet("main", 11).PodSpec(podSpec).Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*active.Clone().Obj(),
				*replacement.Clone().Creation(now).PodSets(*utiltestingapi.MakePodSet("main", 12).PodSpec(podSpec).Obj()).Obj(),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithScaleUpBatching, true)
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			obj := baseJob.Clone().Parallelism(tc.parallelism).Obj()
			objs := []client.Object{obj, utiltesting.MakeNamespaceWrapper("ns").Obj()}
			for i := range tc.workloads {
				objs = append(objs, &tc.workloads[i])
			}
			cl := utiltesting.NewClientBuilder().
				WithObjects(objs...).
				WithStatusSubresource(&kueue.Workload{}, &batchv1.Job{}).
				WithIndex(&kueue.Workload{}, indexer.OwnerReferenceIndexKey(gvk), indexer.WorkloadOwnerIndexFunc(gvk)).
				WithIndex(&kueue.Workload{}, indexer.WorkloadSliceNameKey, indexer.IndexWorkloadSliceName).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration}).
				Build()
			var job jobframework.GenericJob = &scaleUpBatchingJob{Job: (*batchjob.Job)(obj)}
			if tc.withoutBatching {
				job = (*batchjob.Job)(obj)
			}
			options := append(tc.reconcilerOptions,
				jobframework.WithClock(testingclock.NewFakeClock(now)),
				jobframework.WithCache(schdcache.New(cl)))
			r := jobframework.NewReconciler(cl, &utiltesting.EventRecorder{}, options...)
			result, err := r.ReconcileGenericJob(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}, job)
			if err != nil {
				t.Fatalf("ReconcileGenericJob() returned error: %v", err)
			}
			if diff := cmp.Diff(tc.wantResult, result); diff != "" {
				t.Errorf("reconcile result (-want,+got):\n%s", diff)
			}
			var got kueue.WorkloadList
			if err := cl.List(ctx, &got); err != nil {
				t.Fatalf("listing workloads: %v", err)
			}
			if diff := cmp.Diff(tc.wantWorkloads, got.Items,
				cmpopts.EquateEmpty(),
				cmpopts.IgnoreFields(kueue.Workload{}, "TypeMeta"),
				cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
				cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
				cmpopts.SortSlices(func(a, b kueue.Workload) bool { return a.Name < b.Name }),
			); diff != "" {
				t.Errorf("workloads after reconcile (-want,+got):\n%s", diff)
			}
		})
	}
}
