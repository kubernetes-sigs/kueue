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

package pytorchjob

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	kftraining "github.com/kubeflow/training-operator/pkg/apis/kubeflow.org/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/kubeflow/kubeflowjob"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	kfutiltesting "sigs.k8s.io/kueue/pkg/util/testingjobs/pytorchjob"
)

const (
	TestNamespace = "ns"
)

func TestMultiKueueAdapter(t *testing.T) {
	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.EquateEmpty(),
	}

	pyTorchJobBuilder := kfutiltesting.MakePyTorchJob("pytorchjob1", TestNamespace).Queue("queue").Suspend(false)
	pyTorchJobManagedByKueueBuilder := pyTorchJobBuilder.Clone().ManagedBy(kueue.MultiKueueControllerName)

	cases := map[string]struct {
		managersPyTorchJobs []kftraining.PyTorchJob
		workerPyTorchJobs   []kftraining.PyTorchJob

		operation func(ctx context.Context, adapter jobframework.MultiKueueAdapter, managerClient, workerClient client.Client) error

		wantError               error
		wantManagersPyTorchJobs []kftraining.PyTorchJob
		wantWorkerPyTorchJobs   []kftraining.PyTorchJob
		featureGates            map[featuregate.Feature]bool
	}{
		"sync creates missing remote pytorchjob": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter jobframework.MultiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "pytorchjob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.DeepCopy(),
			},
			wantWorkerPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"sync status from remote pytorchjob": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.DeepCopy(),
			},
			workerPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					StatusConditions(kftraining.JobCondition{Type: kftraining.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
			operation: func(ctx context.Context, adapter jobframework.MultiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "pytorchjob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.Clone().
					StatusConditions(kftraining.JobCondition{Type: kftraining.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
			wantWorkerPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					StatusConditions(kftraining.JobCondition{Type: kftraining.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
		},
		"sync status from remote while local pytorchjob is suspended": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.Clone().
					Suspend(true).
					Obj(),
			},
			workerPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Suspend(true).
					StatusConditions(kftraining.JobCondition{Type: kftraining.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
			operation: func(ctx context.Context, adapter jobframework.MultiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "pytorchjob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},
			wantManagersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.Clone().
					Suspend(true).
					StatusConditions(kftraining.JobCondition{Type: kftraining.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
			wantWorkerPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Suspend(true).
					StatusConditions(kftraining.JobCondition{Type: kftraining.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
		},
		"remote pytorchjob is deleted": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			workerPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
			operation: func(ctx context.Context, adapter jobframework.MultiKueueAdapter, managerClient, workerClient client.Client) error {
				return adapter.DeleteRemoteObject(ctx, managerClient, workerClient, types.NamespacedName{Name: "pytorchjob1", Namespace: TestNamespace})
			},
		},
		"missing job is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			operation: func(ctx context.Context, adapter jobframework.MultiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "pytorchjob1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
		},
		"job with wrong managedBy is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter jobframework.MultiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "pytorchjob1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
			wantManagersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.DeepCopy(),
			},
		},
		"job managedBy multikueue": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter jobframework.MultiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "pytorchjob1", Namespace: TestNamespace}); !isManged {
					return errors.New("expecting true")
				}
				return nil
			},
			wantManagersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobManagedByKueueBuilder.DeepCopy(),
			},
		},
		"sync creates missing remote pytorchjob, WorkloadIdentifierAnnotations enabled": {
			managersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter jobframework.MultiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "pytorchjob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},
			wantManagersPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.DeepCopy(),
			},
			wantWorkerPyTorchJobs: []kftraining.PyTorchJob{
				*pyTorchJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			managerBuilder := utiltesting.NewClientBuilder(kftraining.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			managerBuilder = managerBuilder.WithLists(&kftraining.PyTorchJobList{Items: tc.managersPyTorchJobs})
			managerBuilder = managerBuilder.WithStatusSubresource(slices.Map(tc.managersPyTorchJobs, func(w *kftraining.PyTorchJob) client.Object { return w })...)
			managerClient := managerBuilder.Build()

			workerBuilder := utiltesting.NewClientBuilder(kftraining.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			workerBuilder = workerBuilder.WithLists(&kftraining.PyTorchJobList{Items: tc.workerPyTorchJobs})
			workerClient := workerBuilder.Build()

			ctx, _ := utiltesting.ContextWithLog(t)

			adapter := kubeflowjob.NewMKAdapter(copyJobSpec, copyJobStatus, getEmptyList, gvk, fromObject)

			gotErr := tc.operation(ctx, adapter, managerClient, workerClient)

			if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}

			gotManagersPyTorchJob := &kftraining.PyTorchJobList{}
			if err := managerClient.List(ctx, gotManagersPyTorchJob); err != nil {
				t.Errorf("unexpected list manager's pytorchjobs error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantManagersPyTorchJobs, gotManagersPyTorchJob.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected manager's pytorchjobs (-want/+got):\n%s", diff)
				}
			}

			gotWorkerPyTorchJobs := &kftraining.PyTorchJobList{}
			if err := workerClient.List(ctx, gotWorkerPyTorchJobs); err != nil {
				t.Errorf("unexpected list worker's pytorchjobs error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantWorkerPyTorchJobs, gotWorkerPyTorchJobs.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected worker's pytorchjobs (-want/+got):\n%s", diff)
				}
			}
		})
	}
}

func TestMultiKueueAdapterResetLocalStatus(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	basePyTorchJob := kfutiltesting.MakePyTorchJob("pytorchjob1", TestNamespace).ManagedBy(kueue.MultiKueueControllerName)

	withReplicas := func(b *kfutiltesting.PyTorchJobWrapper, statuses map[kftraining.ReplicaType]*kftraining.ReplicaStatus) *kftraining.PyTorchJob {
		job := b.Clone().Obj()
		job.Status.ReplicaStatuses = statuses
		return job
	}

	deletingPyTorchJob := withReplicas(basePyTorchJob, map[kftraining.ReplicaType]*kftraining.ReplicaStatus{
		kftraining.PyTorchJobReplicaTypeWorker: {Active: 1},
	})
	deletingPyTorchJob.Finalizers = []string{"test/finalizer"}
	deletingPyTorchJob.DeletionTimestamp = &metav1.Time{Time: now}

	matchingPyTorchJob := withReplicas(basePyTorchJob.Clone().Suspend(true), map[kftraining.ReplicaType]*kftraining.ReplicaStatus{
		kftraining.PyTorchJobReplicaTypeMaster: {Active: 1},
		kftraining.PyTorchJobReplicaTypeWorker: {Active: 3, Failed: 1},
	})
	matchingPyTorchJob.UID = "uid-1"
	matchingWantPyTorchJob := withReplicas(basePyTorchJob.Clone().Suspend(true), map[kftraining.ReplicaType]*kftraining.ReplicaStatus{
		kftraining.PyTorchJobReplicaTypeMaster: {Active: 0},
		kftraining.PyTorchJobReplicaTypeWorker: {Active: 0, Failed: 1},
	})
	matchingWantPyTorchJob.UID = "uid-1"
	recreatedPyTorchJob := withReplicas(basePyTorchJob.Clone().Suspend(true), map[kftraining.ReplicaType]*kftraining.ReplicaStatus{
		kftraining.PyTorchJobReplicaTypeWorker: {Active: 3, Failed: 1},
	})
	recreatedPyTorchJob.UID = "uid-2"

	cases := map[string]struct {
		localPyTorchJob *kftraining.PyTorchJob
		expectedUID     types.UID
		wantPyTorchJob  *kftraining.PyTorchJob
		wantPatches     int
	}{
		"PyTorchJob with active replicas copied from remote": {
			localPyTorchJob: matchingPyTorchJob.DeepCopy(),
			expectedUID:     "uid-1",
			wantPyTorchJob:  matchingWantPyTorchJob.DeepCopy(),
			wantPatches:     1,
		},
		"PyTorchJob with mismatched UID": {
			localPyTorchJob: recreatedPyTorchJob.DeepCopy(),
			expectedUID:     "uid-1",
			wantPyTorchJob:  recreatedPyTorchJob.DeepCopy(),
		},
		"nothing to reset": {
			localPyTorchJob: withReplicas(basePyTorchJob.Clone().Suspend(true), map[kftraining.ReplicaType]*kftraining.ReplicaStatus{
				kftraining.PyTorchJobReplicaTypeWorker: {Active: 0, Succeeded: 2},
			}),
			wantPyTorchJob: withReplicas(basePyTorchJob.Clone().Suspend(true), map[kftraining.ReplicaType]*kftraining.ReplicaStatus{
				kftraining.PyTorchJobReplicaTypeWorker: {Active: 0, Succeeded: 2},
			}),
		},
		"finished PyTorchJob": {
			localPyTorchJob: withReplicas(
				basePyTorchJob.Clone().StatusConditions(kftraining.JobCondition{Type: kftraining.JobSucceeded, Status: corev1.ConditionTrue}),
				map[kftraining.ReplicaType]*kftraining.ReplicaStatus{kftraining.PyTorchJobReplicaTypeWorker: {Active: 1}},
			),
			wantPyTorchJob: withReplicas(
				basePyTorchJob.Clone().StatusConditions(kftraining.JobCondition{Type: kftraining.JobSucceeded, Status: corev1.ConditionTrue}),
				map[kftraining.ReplicaType]*kftraining.ReplicaStatus{kftraining.PyTorchJobReplicaTypeWorker: {Active: 1}},
			),
		},
		"PyTorchJob being deleted": {
			localPyTorchJob: deletingPyTorchJob.DeepCopy(),
			wantPyTorchJob:  deletingPyTorchJob.DeepCopy(),
		},
		"PyTorchJob not managed by MultiKueue": {
			localPyTorchJob: withReplicas(basePyTorchJob.Clone().ManagedBy("other-controller"), map[kftraining.ReplicaType]*kftraining.ReplicaStatus{
				kftraining.PyTorchJobReplicaTypeWorker: {Active: 1},
			}),
			wantPyTorchJob: withReplicas(basePyTorchJob.Clone().ManagedBy("other-controller"), map[kftraining.ReplicaType]*kftraining.ReplicaStatus{
				kftraining.PyTorchJobReplicaTypeWorker: {Active: 1},
			}),
		},
		"missing PyTorchJob": {},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder(kftraining.AddToScheme).WithStatusSubresource(&kftraining.PyTorchJob{})
			if tc.localPyTorchJob != nil {
				builder = builder.WithObjects(tc.localPyTorchJob)
			}
			patches := 0
			localClient := builder.WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			adapter := kubeflowjob.NewMKAdapter(copyJobSpec, copyJobStatus, getEmptyList, gvk, fromObject)
			key := types.NamespacedName{Name: "pytorchjob1", Namespace: TestNamespace}
			if err := adapter.ResetLocalStatus(ctx, localClient, key, tc.expectedUID); err != nil {
				t.Fatalf("ResetLocalStatus() unexpected error = %v", err)
			}
			if patches != tc.wantPatches {
				t.Errorf("ResetLocalStatus() status patches = %d, want %d", patches, tc.wantPatches)
			}
			if tc.wantPyTorchJob == nil {
				return
			}
			gotPyTorchJob := &kftraining.PyTorchJob{}
			if err := localClient.Get(ctx, key, gotPyTorchJob); err != nil {
				t.Fatalf("Get() unexpected error = %v", err)
			}
			if diff := cmp.Diff(tc.wantPyTorchJob.Status, gotPyTorchJob.Status, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Status mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
