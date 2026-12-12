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

package job

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	TestNamespace = "ns"
)

func TestMultiKueueAdapter(t *testing.T) {
	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.EquateEmpty(),
	}

	baseJobBuilder := utiltestingjob.MakeJob("job1", TestNamespace).Suspend(false)
	baseJobManagedByKueueBuilder := baseJobBuilder.Clone().ManagedBy(kueue.MultiKueueControllerName)

	cases := map[string]struct {
		managersJobs []batchv1.Job
		workerJobs   []batchv1.Job

		operation func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error

		wantError        error
		wantManagersJobs []batchv1.Job
		wantWorkerJobs   []batchv1.Job
		featureGates     map[featuregate.Feature]bool
	}{
		"sync creates missing remote job": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorkerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"sync does not propagate ttl seconds after finished to remote job when clearing is enabled": {
			featureGates: map[featuregate.Feature]bool{
				features.MultiKueueBatchJobClearingTTLSecondsAfterFinishedOnWorkerCluster: true,
				features.WorkloadIdentifierAnnotations:                                    false,
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().
					TTLSecondsAfterFinished(0).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().
					TTLSecondsAfterFinished(0).
					Obj(),
			},
			wantWorkerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"sync propagates ttl seconds after finished to remote job when clearing is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.MultiKueueBatchJobClearingTTLSecondsAfterFinishedOnWorkerCluster: false,
				features.WorkloadIdentifierAnnotations:                                    false,
			},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().
					TTLSecondsAfterFinished(0).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().
					TTLSecondsAfterFinished(0).
					Obj(),
			},
			wantWorkerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					TTLSecondsAfterFinished(0).
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"sync intermediate status from remote job": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			workerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Active(2).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().Active(2).Obj(),
			},
			wantWorkerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Active(2).
					Obj(),
			},
		},
		"sync intermediate status from remote suspended job": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().
					Suspend(true).
					Obj(),
			},
			workerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Suspend(true).
					Active(2).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().
					Suspend(true).
					Active(2).
					Obj(),
			},
			wantWorkerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Suspend(true).
					Active(2).
					Obj(),
			},
		},
		"sync final status from remote job": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			workerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.Clone().
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},
			wantWorkerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Condition(batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}).
					Obj(),
			},
		},
		"remote job is deleted": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			workerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Active(2).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				return adapter.DeleteRemoteObject(ctx, managerClient, workerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace})
			},
		},
		"missing job is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
		},
		"job with wrong managedBy is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobBuilder.DeepCopy(),
			},
		},
		"job managedBy multikueue": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace}); !isManged {
					return errors.New("expecting true")
				}
				return nil
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
		},
		"sync creates missing remote job, WorkloadIdentifierAnnotations enabled": {
			managersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "job1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},
			wantManagersJobs: []batchv1.Job{
				*baseJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorkerJobs: []batchv1.Job{
				*baseJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			managerBuilder := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			managerBuilder = managerBuilder.WithLists(&batchv1.JobList{Items: tc.managersJobs})
			managerBuilder = managerBuilder.WithStatusSubresource(slices.Map(tc.managersJobs, func(w *batchv1.Job) client.Object { return w })...)
			managerClient := managerBuilder.Build()

			workerBuilder := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			workerBuilder = workerBuilder.WithLists(&batchv1.JobList{Items: tc.workerJobs})
			workerClient := workerBuilder.Build()

			ctx, _ := utiltesting.ContextWithLog(t)

			adapter := &multiKueueAdapter{}

			gotErr := tc.operation(ctx, adapter, managerClient, workerClient)

			if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}

			gotManagersJobs := &batchv1.JobList{}
			if err := managerClient.List(ctx, gotManagersJobs); err != nil {
				t.Errorf("unexpected list manager's jobs error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantManagersJobs, gotManagersJobs.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected manager's jobs (-want/+got):\n%s", diff)
				}
			}

			gotWorkerJobs := &batchv1.JobList{}
			if err := workerClient.List(ctx, gotWorkerJobs); err != nil {
				t.Errorf("unexpected list worker's jobs error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantWorkerJobs, gotWorkerJobs.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected worker's jobs (-want/+got):\n%s", diff)
				}
			}
		})
	}
}

func Test_multiKueueAdapter_SyncJob(t *testing.T) {
	errPatch := apierrors.NewInternalError(errors.New("test-patch-error"))
	errGet := apierrors.NewInternalError(errors.New("test-error"))
	type fields struct {
		featureGates map[featuregate.Feature]bool
	}
	type args struct {
		localClient  client.Client
		remoteClient client.Client
		key          types.NamespacedName
		workloadName string
		origin       string
	}
	type want struct {
		err       *apierrors.StatusError
		deferred  bool
		localJob  *batchv1.Job
		remoteJob *batchv1.Job
	}

	schema := runtime.NewScheme()
	_ = scheme.AddToScheme(schema)
	_ = kueue.AddToScheme(schema)

	newJob := func() *utiltestingjob.JobWrapper {
		return utiltestingjob.MakeJob("test", TestNamespace).ResourceVersion("1")
	}
	startTime1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	startTime2 := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	completionTime1 := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	completionTime2 := time.Date(2026, 12, 1, 11, 30, 0, 0, time.UTC)
	runningJobCondition := batchv1.JobCondition{
		Type:   batchv1.JobSuccessCriteriaMet,
		Status: corev1.ConditionFalse,
	}

	tests := map[string]struct {
		fields fields
		args   args
		want   want
	}{
		"FailureToRetrieveLocalJob": {
			args: args{
				localClient: fake.NewClientBuilder().Build(),
			},
			want: want{
				err: apierrors.NewNotFound(batchv1.Resource("jobs"), ""),
			},
		},
		"FailureToRetrieveRemoteJob": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					ManagedBy("parent").Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
					Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
						return errGet
					},
				}).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				err:      errGet,
				localJob: newJob().ManagedBy("parent").Obj(),
			},
		},
		"RemoteJobNotFound": {
			fields: fields{
				featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			},
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					ManagedBy("parent").Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).Build(),
				key:          client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				localJob: newJob().ManagedBy("parent").Obj(),
				remoteJob: newJob().Label(kueue.MultiKueueOriginLabel, "").
					PrebuiltWorkloadLabel("").
					Obj(),
			},
		},
		"RemoteJobInProgress_LocalIsManagedButStillSuspended": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Condition(runningJobCondition).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				localJob: newJob().
					ResourceVersion("2").
					Condition(runningJobCondition).
					Obj(),
				remoteJob: newJob().
					Condition(runningJobCondition).
					Obj(),
			},
		},
		"RemoteJobInProgress_LocalIsManagedAndUnsuspended": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().Suspend(false).Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Condition(runningJobCondition).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				localJob: newJob().
					ResourceVersion("2").
					Suspend(false).
					Condition(runningJobCondition).
					Obj(),
				remoteJob: newJob().
					Condition(runningJobCondition).
					Obj(),
			},
		},
		"RemoteJobFinished_Completed": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().Suspend(false).Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				localJob: newJob().
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Suspend(false).
					ResourceVersion("2").
					Obj(),
			},
		},
		"RemoteJobFinished_Failed": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().Suspend(false).Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobFailed,
						Status: corev1.ConditionTrue,
					}).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				localJob: newJob().
					Suspend(false).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobFailed,
						Status: corev1.ConditionTrue,
					}).
					ResourceVersion("2").
					Obj(),
			},
		},
		"ElasticJob_RemoteInSync": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Condition(runningJobCondition).
					Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PrebuiltWorkloadLabel("test-workload").
					Condition(runningJobCondition).
					Obj()).Build(),
				key:          client.ObjectKeyFromObject(newJob().Obj()),
				workloadName: "test-workload",
			},
			want: want{
				localJob: newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Condition(runningJobCondition).
					Obj(),
				remoteJob: newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PrebuiltWorkloadLabel("test-workload").
					Condition(runningJobCondition).
					Obj(),
			},
		},
		"ElasticJob_LocalIsStale": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Parallelism(2).
					Condition(runningJobCondition).
					Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PrebuiltWorkloadLabel("test-workload").
					Condition(runningJobCondition).
					Obj()).Build(),
				key:          client.ObjectKeyFromObject(newJob().Obj()),
				workloadName: "test-workload",
			},
			want: want{
				localJob: newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Parallelism(2).
					Condition(runningJobCondition).
					Obj(),
				remoteJob: newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PrebuiltWorkloadLabel("test-workload").
					Condition(runningJobCondition).
					Obj(),
			},
		},
		"ElasticJob_WorkloadNameOnlyChange_EdgeCase": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Condition(runningJobCondition).
					Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Condition(runningJobCondition).
					Obj()).Build(),
				key:          client.ObjectKeyFromObject(newJob().Obj()),
				workloadName: "test-workload-new",
			},
			want: want{
				localJob: newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Condition(runningJobCondition).
					Obj(),
				remoteJob: newJob().
					ResourceVersion("2").
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					SetAnnotation(constants.PrebuiltWorkloadAnnotation, "test-workload-new").
					Condition(runningJobCondition).
					Obj(),
			},
		},
		"ElasticJob_RemoteOutOfSync": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Parallelism(22).
					Condition(runningJobCondition).
					Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PrebuiltWorkloadLabel("test-workload").
					Condition(runningJobCondition).
					Obj()).Build(),
				key:          client.ObjectKeyFromObject(newJob().Obj()),
				workloadName: jobframework.GetWorkloadNameForOwnerWithGVKAndGeneration("test", "", gvk, 0),
			},
			want: want{
				localJob: newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Parallelism(22).
					Condition(runningJobCondition).
					Obj(),
				remoteJob: newJob().
					ResourceVersion("2").
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PrebuiltWorkloadLabel("test-workload").
					SetAnnotation(constants.PrebuiltWorkloadAnnotation, "job-test-f53b2").
					Parallelism(22).
					Condition(runningJobCondition).
					Obj(),
			},
		},
		"ElasticJob_RemoteOutOfSync_PatchFailure": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Parallelism(22).
					Condition(runningJobCondition).
					Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PrebuiltWorkloadLabel("test-workload").
					Condition(runningJobCondition).
					Obj()).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							return errPatch
						},
					}).Build(),
				key:          client.ObjectKeyFromObject(newJob().Obj()),
				workloadName: jobframework.GetWorkloadNameForOwnerWithGVKAndGeneration("test", "", gvk, 0),
			},
			want: want{
				err: errPatch,
				localJob: newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Parallelism(22).
					Condition(runningJobCondition).
					Obj(),
				remoteJob: newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PrebuiltWorkloadLabel("test-workload").
					Condition(runningJobCondition).
					Obj(),
			},
		},
		// Workaround for Kubernetes 1.36.0/1.36.1 (kubernetes/kubernetes#139281):
		// when local is suspended and remote is unsuspended+not-finished,
		// the adapter must patch JobSuspended=True on the local Job so that
		// further spec updates (e.g. nodeSelector injection) are not blocked.
		"WorkaroundEnabled_PatchesJobSuspendedCondition": {
			fields: fields{
				featureGates: map[featuregate.Feature]bool{features.MultiKueueJobSuspendedWorkaroundDisabled: false},
			},
			args: args{
				// local: suspended (default), no JobSuspended condition yet.
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().Obj()).Build(),
				// remote: unsuspended and not finished.
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().Suspend(false).Active(1).Obj()).Build(),
				key:          client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				deferred: true,
				localJob: newJob().
					ResourceVersion("2").
					Condition(batchv1.JobCondition{
						Type:    batchv1.JobSuspended,
						Status:  corev1.ConditionTrue,
						Reason:  "MultiKueueAdapter",
						Message: "Set by MultiKueue adapter",
					}).
					Obj(),
			},
		},
		// When JobSuspended=True is already set, no additional patch should occur.
		"WorkaroundEnabled_AlreadyHasJobSuspendedCondition": {
			fields: fields{
				featureGates: map[featuregate.Feature]bool{features.MultiKueueJobSuspendedWorkaroundDisabled: false},
			},
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobSuspended,
						Status: corev1.ConditionTrue,
					}).
					Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().Suspend(false).Active(1).Obj()).Build(),
				key:          client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				deferred: true,
				localJob: newJob().
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobSuspended,
						Status: corev1.ConditionTrue,
					}).
					Obj(),
			},
		},
		// When MultiKueueJobSuspendedWorkaroundDisabled is enabled (Kubernetes 1.36.2+),
		// the adapter must NOT patch JobSuspended=True.
		"WorkaroundDisabled_SkipsJobSuspendedPatch": {
			fields: fields{
				featureGates: map[featuregate.Feature]bool{features.MultiKueueJobSuspendedWorkaroundDisabled: true},
			},
			args: args{
				localClient:  fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().Suspend(false).Active(1).Obj()).Build(),
				key:          client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				deferred: true,
				localJob: newJob().Obj(), // no conditions patched
			},
		},

		// Regression test for #11115: when an elastic sync is needed AND the local
		// Job is still suspended (remote unsuspended and not finished), SyncJob must
		// still report deferred=true — the deferred flag must not be dropped on the
		// elastic-sync return path.
		"ElasticJob_DeferredWhenLocalSuspended": {
			args: args{
				// local: suspended (default), elastic, parallelism 22.
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Parallelism(22).
					Condition(runningJobCondition).
					Obj()).Build(),
				// remote: unsuspended and not finished, elastic, parallelism unset
				// (mismatch with local -> needElasticJobSync is true).
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Suspend(false).
					PrebuiltWorkloadLabel("test-workload").
					Condition(runningJobCondition).
					Obj()).Build(),
				key:          client.ObjectKeyFromObject(newJob().Obj()),
				workloadName: jobframework.GetWorkloadNameForOwnerWithGVKAndGeneration("test", "", gvk, 0),
			},
			// localJob/remoteJob left nil: only the deferred flag is asserted here.
			want: want{
				deferred: true,
			},
		},
		// Regression tests for re-dispatch scenario where the worker Job restarts
		// with failed=0 but the manager already has non-zero failed counter.
		// The old wholesale status copy was rejected by the K8s 1.35+ API server
		// (RejectDecreasingFailedCounter). mergeJobStatus clamps it to max(local, remote).
		"RedispatchWithDecreasingFailed_LocalUnsuspended": {
			args: args{
				// Local (manager) Job is unsuspended, failed=1 from previous dispatch.
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					Failed(1).
					Obj()).Build(),
				// Remote (worker) Job is the NEW dispatch: failed=0, active=2.
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					Active(2).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				// Manager Job must keep failed=1 (not decrease to 0), and pick up active=2.
				localJob: newJob().
					Suspend(false).
					Failed(1).
					Active(2).
					Obj(),
				remoteJob: newJob().
					Suspend(false).
					Active(2).
					Obj(),
			},
		},
		"RedispatchWithDecreasingFailed_LocalSuspendedRemoteFinished": {
			args: args{
				// Local (manager) Job is suspended, failed=2.
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Failed(2).
					Obj()).Build(),
				// Remote Job finished successfully with failed=0.
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				// Manager keeps failed=2 (monotonic) but picks up the Complete condition.
				localJob: newJob().
					Failed(2).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj(),
			},
		},
		// Regression tests for #20446: after a quick worker-side preempt +
		// re-admit, the worker Job has a new (or cleared) status.startTime.
		// The API server rejects any startTime change on an unsuspended Job
		// (RejectStartTimeUpdateForUnsuspendedJob), so without keeping the
		// local startTime every status sync fails and the manager Job stays
		// active and holds quota.
		"RedispatchWithChangedStartTime_LocalUnsuspended": {
			args: args{
				// Local (manager) Job is unsuspended with the old startTime.
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime1).
					Active(1).
					Obj()).Build(),
				// Remote (worker) Job was re-admitted: new startTime.
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime2).
					Active(1).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				// The manager keeps its own startTime; the rest of the status is synced.
				localJob: newJob().
					Suspend(false).
					StartTime(startTime1).
					Active(1).
					Obj(),
			},
		},
		"WorkerEvicted_RemoteSuspended_LocalUnsuspendedKeepsStartTime": {
			args: args{
				// Local (manager) Job is unsuspended with a startTime.
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime1).
					Active(1).
					Obj()).Build(),
				// Remote (worker) Job was just evicted: suspended, startTime cleared.
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				// Removing the startTime would be rejected for an unsuspended Job;
				// the manager keeps it while the rest of the status is synced.
				localJob: newJob().
					Suspend(false).
					StartTime(startTime1).
					Obj(),
			},
		},
		"WorkerFinishedWithNewStartTime_LocalUnsuspended": {
			args: args{
				// Local (manager) Job is unsuspended with the old startTime.
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime1).
					Active(1).
					Obj()).Build(),
				// Remote (worker) Job finished after the re-admission, with a
				// K8s-valid terminal status: SuccessCriteriaMet=True and a
				// completionTime after both start times.
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime2).
					CompletionTime(completionTime2).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobSuccessCriteriaMet,
						Status: corev1.ConditionTrue,
					}).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				// The final sync must also succeed: Complete condition synced,
				// local startTime kept, and the completionTime (after the kept
				// startTime) is preserved rather than clamped.
				localJob: newJob().
					Suspend(false).
					StartTime(startTime1).
					CompletionTime(completionTime2).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobSuccessCriteriaMet,
						Status: corev1.ConditionTrue,
					}).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj(),
			},
		},
		"ManagerStartTimeNil_WorkerFinishedWithStartTime": {
			args: args{
				// The manager Job is unsuspended but has no startTime: Kueue
				// does not set it, so the first sync must take the worker's.
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					Obj()).Build(),
				// Remote (worker) Job finished with a startTime.
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime1).
					CompletionTime(completionTime1).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				// A nil-to-set transition is allowed, and a finished Job needs
				// a startTime (RejectFinishedJobWithoutStartTime).
				localJob: newJob().
					Suspend(false).
					StartTime(startTime1).
					CompletionTime(completionTime1).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj(),
			},
		},
		"WorkerCompletionTimeBeforeLocalStartTime": {
			args: args{
				// The manager remembers a startTime later than the worker's run.
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime2).
					Active(1).
					Obj()).Build(),
				// The worker finished before the manager's startTime (clocks
				// differ across clusters).
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime1).
					CompletionTime(completionTime1).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				// The manager startTime cannot change on an unsuspended Job, so
				// it is kept and the earlier completionTime is clamped up to it
				// (completionTime must not precede startTime).
				localJob: newJob().
					Suspend(false).
					StartTime(startTime2).
					CompletionTime(startTime2).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj(),
			},
		},
		"WorkerCompletionTimeEqualsLocalStartTime": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime1).
					Obj()).Build(),
				// The worker completionTime equals the manager startTime: the
				// boundary is legal, so nothing is clamped.
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime1).
					CompletionTime(startTime1).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				localJob: newJob().
					Suspend(false).
					StartTime(startTime1).
					CompletionTime(startTime1).
					Condition(batchv1.JobCondition{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					}).
					Obj(),
			},
		},
		"LocalRunning_WorkerReportsSameStartTime_StatusSyncs": {
			args: args{
				localClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime1).
					Obj()).Build(),
				remoteClient: fake.NewClientBuilder().WithScheme(schema).WithObjects(newJob().
					Suspend(false).
					StartTime(startTime1).
					Active(1).
					Obj()).Build(),
				key: client.ObjectKeyFromObject(newJob().Obj()),
			},
			want: want{
				// No mismatch: the sync behaves as before and picks up active=1.
				localJob: newJob().
					Suspend(false).
					StartTime(startTime1).
					Active(1).
					Obj(),
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// Setup feature gates if any provided.
			features.SetFeatureGatesDuringTest(t, tt.fields.featureGates)

			adapter := &multiKueueAdapter{}
			ctx, _ := utiltesting.ContextWithLog(t)

			origin := tt.args.origin
			if origin == "" {
				origin = "origin1"
			}

			if tt.args.remoteClient != nil {
				remoteJobs := &batchv1.JobList{}
				if err := tt.args.remoteClient.List(ctx, remoteJobs); err == nil {
					for i := range remoteJobs.Items {
						j := &remoteJobs.Items[i]
						if j.Labels == nil {
							j.Labels = make(map[string]string)
						}
						if j.Labels[kueue.MultiKueueOriginLabel] == "" {
							j.Labels[kueue.MultiKueueOriginLabel] = origin
							if err := tt.args.remoteClient.Update(ctx, j); err != nil {
								t.Fatalf("failed to prepare remote job origin label: %v", err)
							}
						}
					}
				}
			}

			if tt.want.remoteJob != nil {
				if tt.want.remoteJob.Labels == nil {
					tt.want.remoteJob.Labels = make(map[string]string)
				}
				if tt.want.remoteJob.Labels[kueue.MultiKueueOriginLabel] == "" {
					tt.want.remoteJob.Labels[kueue.MultiKueueOriginLabel] = origin
				}
			}

			// Function call under test with result (deferred, error) assertion.
			gotDeferred, gotErr := adapter.SyncJob(ctx, tt.args.localClient, tt.args.remoteClient, tt.args.key, tt.args.workloadName, origin)
			var statusErr *apierrors.StatusError
			if gotErr != nil && !errors.As(gotErr, &statusErr) {
				t.Fatalf("SyncJob() error = %v, want StatusError", gotErr)
			}
			if diff := cmp.Diff(tt.want.err, statusErr); diff != "" {
				t.Fatalf("SyncJob() error (-want,+got):\n%s", diff)
			}
			if gotDeferred != tt.want.deferred {
				t.Errorf("SyncJob() deferred = %v, want %v for case %q", gotDeferred, tt.want.deferred, name)
			}

			// Side effect assertion: changes to the local job. Must have (not nil) both the client and the job.
			if tt.args.localClient != nil && tt.want.localJob != nil {
				got := &batchv1.Job{}
				if err := tt.args.localClient.Get(ctx, client.ObjectKeyFromObject(tt.want.localJob), got); err != nil {
					t.Errorf("SyncJob() unexpected assertion error retrieving local job: %v", err)
				}
				if diff := cmp.Diff(tt.want.localJob, got,
					cmpopts.EquateEmpty(),
					cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
					cmpopts.IgnoreFields(batchv1.JobCondition{}, "LastTransitionTime", "LastProbeTime")); diff != "" {
					t.Errorf("SyncJob() localJob (-want,+got):\n%s", diff)
				}
			}
			// Side effect assertion: changes on the remote job. Must have (not nil) both the client and the job.
			if tt.args.remoteClient != nil && tt.want.remoteJob != nil {
				got := &batchv1.Job{}
				if err := tt.args.remoteClient.Get(ctx, client.ObjectKeyFromObject(tt.want.remoteJob), got); err != nil {
					t.Errorf("SyncJob() unexpected assertion error retrieving remote job: %v", err)
				}
				if diff := cmp.Diff(tt.want.remoteJob, got, cmpopts.EquateEmpty(), cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion")); diff != "" {
					t.Errorf("SyncJob() remoteJob (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

// Test_multiKueueAdapter_SyncJob_DeferredWhenLocalSuspended covers the race
// observed in https://github.com/kubernetes-sigs/kueue/issues/11115. When the
// remote Job is already unsuspended (and not finished) but the local Job is
// still suspended, SyncJob cannot propagate status.Active to the local Job
// without violating K8s 1.36 suspend-validation rules. In that case SyncJob
// must report deferred=true so the multikueue reconciler can requeue on a
// short timer; without that signal the workload reconciler waits its default
// workerLostTimeout requeue and the manager Job's status.Active never catches up.
func Test_multiKueueAdapter_SyncJob_DeferredWhenLocalSuspended(t *testing.T) {
	schema := runtime.NewScheme()
	_ = scheme.AddToScheme(schema)
	_ = kueue.AddToScheme(schema)

	newJob := func() *utiltestingjob.JobWrapper {
		return utiltestingjob.MakeJob("test", TestNamespace).ResourceVersion("1")
	}

	localJob := newJob().Obj() // Suspend defaults to true on JobWrapper
	const origin = "origin1"
	remoteJob := newJob().
		Label(kueue.MultiKueueOriginLabel, origin).
		Suspend(false).
		Active(1).
		Obj()

	localClient := fake.NewClientBuilder().WithScheme(schema).WithObjects(localJob).Build()
	remoteClient := fake.NewClientBuilder().WithScheme(schema).WithObjects(remoteJob).Build()

	adapter := &multiKueueAdapter{}
	ctx, _ := utiltesting.ContextWithLog(t)

	deferred, err := adapter.SyncJob(ctx, localClient, remoteClient,
		client.ObjectKeyFromObject(localJob), "" /*workloadName*/, origin)
	if err != nil {
		t.Fatalf("SyncJob() unexpected error = %v", err)
	}
	if !deferred {
		t.Fatalf("SyncJob() deferred = false; want true (local suspended, remote unsuspended and not finished)")
	}
}

func Test_multiKueueAdapter_ResetLocalStatus(t *testing.T) {
	startTime := time.Now().Truncate(time.Second)
	finishedCondition := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	baseJob := utiltestingjob.MakeJob("test", TestNamespace).ResourceVersion("1").ManagedBy(kueue.MultiKueueControllerName)

	cases := map[string]struct {
		localJob    *batchv1.Job
		wantJob     *batchv1.Job
		wantPatches int
	}{
		"Job with a status copied from the remote Job": {
			localJob:    baseJob.Clone().Suspend(true).StartTime(startTime).Active(1).Ready(1).Failed(2).Terminating(1).Obj(),
			wantJob:     baseJob.Clone().Suspend(true).StartTime(startTime).Active(0).Ready(0).Failed(2).Terminating(1).Obj(),
			wantPatches: 1,
		},
		"Job without a ready count": {
			localJob:    baseJob.Clone().Suspend(true).Active(1).Obj(),
			wantJob:     baseJob.Clone().Suspend(true).Active(0).Obj(),
			wantPatches: 1,
		},
		"Job with ready Pods and no active Pods": {
			localJob:    baseJob.Clone().Suspend(true).Active(0).Ready(1).Obj(),
			wantJob:     baseJob.Clone().Suspend(true).Active(0).Ready(0).Obj(),
			wantPatches: 1,
		},
		"Job being deleted": {
			localJob: baseJob.Clone().Suspend(true).Active(1).Ready(1).Finalizers("test/finalizer").DeletionTimestamp(startTime).Obj(),
			wantJob:  baseJob.Clone().Suspend(true).Active(1).Ready(1).Obj(),
		},
		"nothing to reset": {
			localJob: baseJob.Clone().Suspend(true).StartTime(startTime).Ready(0).Terminating(1).Obj(),
			wantJob:  baseJob.Clone().Suspend(true).StartTime(startTime).Ready(0).Terminating(1).Obj(),
		},
		"finished Job": {
			localJob: baseJob.Clone().Suspend(false).StartTime(startTime).Active(1).Condition(finishedCondition).Obj(),
			wantJob:  baseJob.Clone().Suspend(false).StartTime(startTime).Active(1).Condition(finishedCondition).Obj(),
		},
		"Job not managed by MultiKueue": {
			localJob: baseJob.Clone().ManagedBy(batchv1.JobControllerName).Suspend(true).StartTime(startTime).Active(1).Obj(),
			wantJob:  baseJob.Clone().ManagedBy(batchv1.JobControllerName).Suspend(true).StartTime(startTime).Active(1).Obj(),
		},
		"missing Job": {},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder().WithStatusSubresource(&batchv1.Job{})
			if tc.localJob != nil {
				builder = builder.WithObjects(tc.localJob)
			}
			patches := 0
			localClient := builder.WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			key := types.NamespacedName{Name: "test", Namespace: TestNamespace}
			if err := (&multiKueueAdapter{}).ResetLocalStatus(ctx, localClient, key); err != nil {
				t.Fatalf("ResetLocalStatus() unexpected error = %v", err)
			}
			if patches != tc.wantPatches {
				t.Errorf("ResetLocalStatus() status patches = %d, want %d", patches, tc.wantPatches)
			}
			if tc.wantJob == nil {
				return
			}
			gotJob := &batchv1.Job{}
			if err := localClient.Get(ctx, key, gotJob); err != nil {
				t.Fatalf("Get() unexpected error = %v", err)
			}
			if diff := cmp.Diff(tc.wantJob.Status, gotJob.Status, cmpopts.EquateApproxTime(time.Second)); diff != "" {
				t.Errorf("unexpected Job status (-want,+got):\n%s", diff)
			}
		})
	}
}
