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

package trainjob

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	kftrainerapi "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobs/trainjob/runtimepatch"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingtrainjob "sigs.k8s.io/kueue/pkg/util/testingjobs/trainjob"
)

const (
	TestNamespace = "ns"
)

func TestMultiKueueAdapter(t *testing.T) {
	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.EquateEmpty(),
	}

	baseTrainJobBuilder := testingtrainjob.MakeTrainJob("trainjob1", TestNamespace).Suspend(false)
	baseTrainJobManagedByKueueBuilder := baseTrainJobBuilder.Clone().ManagedBy(kueue.MultiKueueControllerName)

	cases := map[string]struct {
		managersTrainJobs []kftrainerapi.TrainJob
		workerTrainJobs   []kftrainerapi.TrainJob

		operation func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error

		wantError             error
		wantManagersTrainJobs []kftrainerapi.TrainJob
		wantWorkerTrainJobs   []kftrainerapi.TrainJob
		featureGates          map[featuregate.Feature]bool
	}{

		"sync creates missing remote TrainJob": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "trainjob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorkerTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"sync creates remote TrainJob stripping kueue runtime patch": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.Clone().
					RuntimePatches([]kftrainerapi.RuntimePatch{
						testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).Obj(),
					}).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "trainjob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.Clone().
					RuntimePatches([]kftrainerapi.RuntimePatch{
						testingtrainjob.MakeRuntimePatch(runtimepatch.KueueManagerName).Obj(),
					}).
					Obj(),
			},
			wantWorkerTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"sync status from remote trainjob": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.DeepCopy(),
			},
			workerTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					JobsStatus(
						testingtrainjob.MakeJobStatus("replicated-job-1").
							Ready(1).
							Succeeded(1).
							Obj(),
						testingtrainjob.MakeJobStatus("replicated-job-2").
							Ready(3).
							Succeeded(0).
							Obj(),
					).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "trainjob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.Clone().
					JobsStatus(
						testingtrainjob.MakeJobStatus("replicated-job-1").
							Ready(1).
							Succeeded(1).
							Obj(),
						testingtrainjob.MakeJobStatus("replicated-job-2").
							Ready(3).
							Succeeded(0).
							Obj(),
					).
					Obj(),
			},
			wantWorkerTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					JobsStatus(
						testingtrainjob.MakeJobStatus("replicated-job-1").
							Ready(1).
							Succeeded(1).
							Obj(),
						testingtrainjob.MakeJobStatus("replicated-job-2").
							Ready(3).
							Succeeded(0).
							Obj(),
					).
					Obj(),
			},
		},
		"sync status from remote while local trainjob is suspended": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.Clone().
					Suspend(true).
					Obj(),
			},
			workerTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Suspend(true).
					JobsStatus(
						testingtrainjob.MakeJobStatus("replicated-job-1").
							Ready(1).
							Succeeded(1).
							Obj(),
						testingtrainjob.MakeJobStatus("replicated-job-2").
							Ready(3).
							Succeeded(0).
							Obj(),
					).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "trainjob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.Clone().
					Suspend(true).
					JobsStatus(
						testingtrainjob.MakeJobStatus("replicated-job-1").
							Ready(1).
							Succeeded(1).
							Obj(),
						testingtrainjob.MakeJobStatus("replicated-job-2").
							Ready(3).
							Succeeded(0).
							Obj(),
					).
					Obj(),
			},
			wantWorkerTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Suspend(true).
					JobsStatus(
						testingtrainjob.MakeJobStatus("replicated-job-1").
							Ready(1).
							Succeeded(1).
							Obj(),
						testingtrainjob.MakeJobStatus("replicated-job-2").
							Ready(3).
							Succeeded(0).
							Obj(),
					).
					Obj(),
			},
		},
		"remote trainjob is deleted": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			workerTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					JobsStatus(
						testingtrainjob.MakeJobStatus("replicated-job-1").
							Ready(1).
							Succeeded(1).
							Obj(),
						testingtrainjob.MakeJobStatus("replicated-job-2").
							Ready(3).
							Succeeded(0).
							Obj(),
					).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				return adapter.DeleteRemoteObject(ctx, managerClient, workerClient, types.NamespacedName{Name: "trainjob1", Namespace: TestNamespace})
			},
		},
		"missing trainjob is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "trainjob1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
		},
		"job with wrong managedBy is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "trainbjo1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
			wantManagersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobBuilder.DeepCopy(),
			},
		},

		"job managedBy multikueue": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "trainjob1", Namespace: TestNamespace}); !isManged {
					return errors.New("expecting true")
				}
				return nil
			},
			wantManagersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.DeepCopy(),
			},
		},
		"sync creates missing remote trainjob, WorkloadIdentifierAnnotations enabled": {
			managersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "trainjob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},
			wantManagersTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobManagedByKueueBuilder.DeepCopy(),
			},
			wantWorkerTrainJobs: []kftrainerapi.TrainJob{
				*baseTrainJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			managerBuilder := utiltesting.NewClientBuilder(kftrainerapi.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			managerBuilder = managerBuilder.WithLists(&kftrainerapi.TrainJobList{Items: tc.managersTrainJobs})
			managerBuilder = managerBuilder.WithStatusSubresource(slices.Map(tc.managersTrainJobs, func(w *kftrainerapi.TrainJob) client.Object { return w })...)
			managerClient := managerBuilder.Build()

			workerBuilder := utiltesting.NewClientBuilder(kftrainerapi.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			workerBuilder = workerBuilder.WithLists(&kftrainerapi.TrainJobList{Items: tc.workerTrainJobs})
			workerClient := workerBuilder.Build()

			ctx, _ := utiltesting.ContextWithLog(t)

			adapter := &multiKueueAdapter{}

			gotErr := tc.operation(ctx, adapter, managerClient, workerClient)

			if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}

			gotManagersTrainJobs := &kftrainerapi.TrainJobList{}
			if err := managerClient.List(ctx, gotManagersTrainJobs); err != nil {
				t.Errorf("unexpected list manager's trainjobs error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantManagersTrainJobs, gotManagersTrainJobs.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected manager's trainjobs (-want/+got):\n%s", diff)
				}
			}

			gotWorkerTrainJobs := &kftrainerapi.TrainJobList{}
			if err := workerClient.List(ctx, gotWorkerTrainJobs); err != nil {
				t.Errorf("unexpected list worker's trainjobs error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantWorkerTrainJobs, gotWorkerTrainJobs.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected worker's trainjobs (-want/+got):\n%s", diff)
				}
			}
		})
	}
}

func TestMultiKueueAdapterResetLocalStatus(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	baseTrainJob := testingtrainjob.MakeTrainJob("trainjob1", TestNamespace).ManagedBy(kueue.MultiKueueControllerName)
	deletingTrainJob := baseTrainJob.Clone().
		JobsStatus(testingtrainjob.MakeJobStatus("node").Active(1).Obj()).
		Obj()
	deletingTrainJob.Finalizers = []string{"test/finalizer"}
	deletingTrainJob.DeletionTimestamp = &metav1.Time{Time: now}

	finishedTrainJob := baseTrainJob.Clone().
		JobsStatus(testingtrainjob.MakeJobStatus("node").Active(1).Obj()).
		Obj()
	finishedTrainJob.Status.Conditions = []metav1.Condition{{Type: kftrainerapi.TrainJobComplete, Status: metav1.ConditionTrue}}

	matchingTrainJob := baseTrainJob.Clone().Suspend(true).
		JobsStatus(
			testingtrainjob.MakeJobStatus("node").Active(2).Ready(1).Succeeded(0).Obj(),
			testingtrainjob.MakeJobStatus("launcher").Succeeded(1).Obj(),
		).Obj()
	matchingTrainJob.UID = "uid-1"
	matchingWantTrainJob := baseTrainJob.Clone().Suspend(true).
		JobsStatus(
			testingtrainjob.MakeJobStatus("node").Active(0).Ready(1).Succeeded(0).Obj(),
			testingtrainjob.MakeJobStatus("launcher").Succeeded(1).Obj(),
		).Obj()
	matchingWantTrainJob.UID = "uid-1"
	recreatedTrainJob := baseTrainJob.Clone().Suspend(true).
		JobsStatus(testingtrainjob.MakeJobStatus("node").Active(2).Ready(1).Succeeded(0).Obj()).Obj()
	recreatedTrainJob.UID = "uid-2"

	cases := map[string]struct {
		localTrainJob *kftrainerapi.TrainJob
		expectedUID   types.UID
		wantTrainJob  *kftrainerapi.TrainJob
		wantPatches   int
	}{
		"TrainJob with active status copied from remote": {
			localTrainJob: matchingTrainJob.DeepCopy(),
			expectedUID:   "uid-1",
			wantTrainJob:  matchingWantTrainJob.DeepCopy(),
			wantPatches:   1,
		},
		"TrainJob with mismatched UID": {
			localTrainJob: recreatedTrainJob.DeepCopy(),
			expectedUID:   "uid-1",
			wantTrainJob:  recreatedTrainJob.DeepCopy(),
		},
		"nothing to reset": {
			localTrainJob: baseTrainJob.Clone().Suspend(true).
				JobsStatus(testingtrainjob.MakeJobStatus("node").Active(0).Ready(1).Obj()).Obj(),
			wantTrainJob: baseTrainJob.Clone().Suspend(true).
				JobsStatus(testingtrainjob.MakeJobStatus("node").Active(0).Ready(1).Obj()).Obj(),
		},
		"finished TrainJob": {
			localTrainJob: finishedTrainJob.DeepCopy(),
			wantTrainJob:  finishedTrainJob.DeepCopy(),
		},
		"TrainJob being deleted": {
			localTrainJob: deletingTrainJob.DeepCopy(),
			wantTrainJob:  deletingTrainJob.DeepCopy(),
		},
		"TrainJob not managed by MultiKueue": {
			localTrainJob: baseTrainJob.Clone().ManagedBy("other-controller").
				JobsStatus(testingtrainjob.MakeJobStatus("node").Active(1).Obj()).Obj(),
			wantTrainJob: baseTrainJob.Clone().ManagedBy("other-controller").
				JobsStatus(testingtrainjob.MakeJobStatus("node").Active(1).Obj()).Obj(),
		},
		"missing TrainJob": {},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder(kftrainerapi.AddToScheme).WithStatusSubresource(&kftrainerapi.TrainJob{})
			if tc.localTrainJob != nil {
				builder = builder.WithObjects(tc.localTrainJob)
			}
			patches := 0
			localClient := builder.WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			key := types.NamespacedName{Name: "trainjob1", Namespace: TestNamespace}
			if err := (&multiKueueAdapter{}).ResetLocalStatus(ctx, localClient, key, tc.expectedUID); err != nil {
				t.Fatalf("ResetLocalStatus() unexpected error = %v", err)
			}
			if patches != tc.wantPatches {
				t.Errorf("ResetLocalStatus() status patches = %d, want %d", patches, tc.wantPatches)
			}
			if tc.wantTrainJob == nil {
				return
			}
			gotTrainJob := &kftrainerapi.TrainJob{}
			if err := localClient.Get(ctx, key, gotTrainJob); err != nil {
				t.Fatalf("Get() unexpected error = %v", err)
			}
			if diff := cmp.Diff(tc.wantTrainJob.Status, gotTrainJob.Status, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Status mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
