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

package mpijob

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	kfmpi "github.com/kubeflow/mpi-operator/pkg/apis/kubeflow/v2beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingmpijob "sigs.k8s.io/kueue/pkg/util/testingjobs/mpijob"
)

const (
	TestNamespace = "ns"
)

func TestMultiKueueAdapter(t *testing.T) {
	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.EquateEmpty(),
	}

	mpiJobBuilder := utiltestingmpijob.MakeMPIJob("mpijob1", TestNamespace).Suspend(false)

	cases := map[string]struct {
		managersMpiJobs []kfmpi.MPIJob
		workerMpiJobs   []kfmpi.MPIJob

		operation func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error

		wantError           error
		wantManagersMpiJobs []kfmpi.MPIJob
		wantWorkerMpiJobs   []kfmpi.MPIJob
		featureGates        map[featuregate.Feature]bool
	}{
		"sync creates missing remote mpijob": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "mpijob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.DeepCopy(),
			},
			wantWorkerMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"sync status from remote mpijob": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.DeepCopy(),
			},
			workerMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					StatusConditions(kfmpi.JobCondition{Type: kfmpi.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "mpijob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					StatusConditions(kfmpi.JobCondition{Type: kfmpi.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
			wantWorkerMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					StatusConditions(kfmpi.JobCondition{Type: kfmpi.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
		},
		"sync status from remote while local mpijob is suspended": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					Suspend(true).
					Obj(),
			},
			workerMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Suspend(true).
					StatusConditions(kfmpi.JobCondition{Type: kfmpi.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "mpijob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},
			wantManagersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					Suspend(true).
					StatusConditions(kfmpi.JobCondition{Type: kfmpi.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
			wantWorkerMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Suspend(true).
					StatusConditions(kfmpi.JobCondition{Type: kfmpi.JobSucceeded, Status: corev1.ConditionTrue}).
					Obj(),
			},
		},
		"remote mpijob is deleted": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			workerMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				return adapter.DeleteRemoteObject(ctx, managerClient, workerClient, types.NamespacedName{Name: "mpijob1", Namespace: TestNamespace})
			},
		},
		"job with wrong managedBy is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					ManagedBy("some-other-controller").
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "mpijob1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
			wantManagersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					ManagedBy("some-other-controller").
					Obj(),
			},
		},

		"job managedBy multikueue": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					ManagedBy(kueue.MultiKueueControllerName).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "mpijob1", Namespace: TestNamespace}); !isManged {
					return errors.New("expecting true")
				}
				return nil
			},
			wantManagersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					ManagedBy(kueue.MultiKueueControllerName).
					Obj(),
			},
		},
		"missing job is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "mpijob1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
		},
		"sync creates missing remote mpijob, WorkloadIdentifierAnnotations enabled": {
			managersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "mpijob1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},
			wantManagersMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.DeepCopy(),
			},
			wantWorkerMpiJobs: []kfmpi.MPIJob{
				*mpiJobBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			managerBuilder := utiltesting.NewClientBuilder(kfmpi.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			managerBuilder = managerBuilder.WithLists(&kfmpi.MPIJobList{Items: tc.managersMpiJobs})
			managerBuilder = managerBuilder.WithStatusSubresource(slices.Map(tc.managersMpiJobs, func(w *kfmpi.MPIJob) client.Object { return w })...)
			managerClient := managerBuilder.Build()

			workerBuilder := utiltesting.NewClientBuilder(kfmpi.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			workerBuilder = workerBuilder.WithLists(&kfmpi.MPIJobList{Items: tc.workerMpiJobs})
			workerClient := workerBuilder.Build()

			ctx, _ := utiltesting.ContextWithLog(t)

			adapter := &multiKueueAdapter{}

			gotErr := tc.operation(ctx, adapter, managerClient, workerClient)

			if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}

			gotManagersMpiJobs := &kfmpi.MPIJobList{}
			if err := managerClient.List(ctx, gotManagersMpiJobs); err != nil {
				t.Errorf("unexpected list manager's mpijobs error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantManagersMpiJobs, gotManagersMpiJobs.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected manager's mpijobs (-want/+got):\n%s", diff)
				}
			}

			gotWorkerMpiJobs := &kfmpi.MPIJobList{}
			if err := workerClient.List(ctx, gotWorkerMpiJobs); err != nil {
				t.Errorf("unexpected list worker's mpijobs error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantWorkerMpiJobs, gotWorkerMpiJobs.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected worker's mpijobs (-want/+got):\n%s", diff)
				}
			}
		})
	}
}

func TestMultiKueueAdapterResetLocalStatus(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	baseMPIJob := utiltestingmpijob.MakeMPIJob("mpijob1", TestNamespace).ManagedBy(kueue.MultiKueueControllerName)

	withReplicas := func(b *utiltestingmpijob.MPIJobWrapper, statuses map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus) *kfmpi.MPIJob {
		job := b.Clone().Obj()
		job.Status.ReplicaStatuses = statuses
		return job
	}

	deletingMPIJob := withReplicas(baseMPIJob, map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus{
		kfmpi.MPIReplicaTypeWorker: {Active: 1},
	})
	deletingMPIJob.Finalizers = []string{"test/finalizer"}
	deletingMPIJob.DeletionTimestamp = &metav1.Time{Time: now}

	matchingMPIJob := withReplicas(baseMPIJob.Clone().Suspend(true), map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus{
		kfmpi.MPIReplicaTypeLauncher: {Active: 1, Succeeded: 0},
		kfmpi.MPIReplicaTypeWorker:   {Active: 2, Failed: 1},
	})
	matchingMPIJob.UID = "uid-1"
	matchingWantMPIJob := withReplicas(baseMPIJob.Clone().Suspend(true), map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus{
		kfmpi.MPIReplicaTypeLauncher: {Active: 0, Succeeded: 0},
		kfmpi.MPIReplicaTypeWorker:   {Active: 0, Failed: 1},
	})
	matchingWantMPIJob.UID = "uid-1"
	recreatedMPIJob := withReplicas(baseMPIJob.Clone().Suspend(true), map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus{
		kfmpi.MPIReplicaTypeWorker: {Active: 2, Failed: 1},
	})
	recreatedMPIJob.UID = "uid-2"

	cases := map[string]struct {
		localMPIJob *kfmpi.MPIJob
		expectedUID types.UID
		wantMPIJob  *kfmpi.MPIJob
		wantPatches int
	}{
		"MPIJob with active replicas copied from remote": {
			localMPIJob: matchingMPIJob.DeepCopy(),
			expectedUID: "uid-1",
			wantMPIJob:  matchingWantMPIJob.DeepCopy(),
			wantPatches: 1,
		},
		"MPIJob with mismatched UID": {
			localMPIJob: recreatedMPIJob.DeepCopy(),
			expectedUID: "uid-1",
			wantMPIJob:  recreatedMPIJob.DeepCopy(),
		},
		"nothing to reset": {
			localMPIJob: withReplicas(baseMPIJob.Clone().Suspend(true), map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus{
				kfmpi.MPIReplicaTypeWorker: {Active: 0, Succeeded: 2},
			}),
			wantMPIJob: withReplicas(baseMPIJob.Clone().Suspend(true), map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus{
				kfmpi.MPIReplicaTypeWorker: {Active: 0, Succeeded: 2},
			}),
		},
		"finished MPIJob": {
			localMPIJob: withReplicas(
				baseMPIJob.Clone().StatusConditions(kfmpi.JobCondition{Type: kfmpi.JobSucceeded, Status: corev1.ConditionTrue}),
				map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus{kfmpi.MPIReplicaTypeWorker: {Active: 1}},
			),
			wantMPIJob: withReplicas(
				baseMPIJob.Clone().StatusConditions(kfmpi.JobCondition{Type: kfmpi.JobSucceeded, Status: corev1.ConditionTrue}),
				map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus{kfmpi.MPIReplicaTypeWorker: {Active: 1}},
			),
		},
		"MPIJob being deleted": {
			localMPIJob: deletingMPIJob.DeepCopy(),
			wantMPIJob:  deletingMPIJob.DeepCopy(),
		},
		"MPIJob not managed by MultiKueue": {
			localMPIJob: withReplicas(baseMPIJob.Clone().ManagedBy("other-controller"), map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus{
				kfmpi.MPIReplicaTypeWorker: {Active: 1},
			}),
			wantMPIJob: withReplicas(baseMPIJob.Clone().ManagedBy("other-controller"), map[kfmpi.MPIReplicaType]*kfmpi.ReplicaStatus{
				kfmpi.MPIReplicaTypeWorker: {Active: 1},
			}),
		},
		"missing MPIJob": {},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder(kfmpi.AddToScheme).WithStatusSubresource(&kfmpi.MPIJob{})
			if tc.localMPIJob != nil {
				builder = builder.WithObjects(tc.localMPIJob)
			}
			patches := 0
			localClient := builder.WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			key := types.NamespacedName{Name: "mpijob1", Namespace: TestNamespace}
			if err := (&multiKueueAdapter{}).ResetLocalStatus(ctx, localClient, key, tc.expectedUID); err != nil {
				t.Fatalf("ResetLocalStatus() unexpected error = %v", err)
			}
			if patches != tc.wantPatches {
				t.Errorf("ResetLocalStatus() status patches = %d, want %d", patches, tc.wantPatches)
			}
			if tc.wantMPIJob == nil {
				return
			}
			gotMPIJob := &kfmpi.MPIJob{}
			if err := localClient.Get(ctx, key, gotMPIJob); err != nil {
				t.Fatalf("Get() unexpected error = %v", err)
			}
			if diff := cmp.Diff(tc.wantMPIJob.Status, gotMPIJob.Status, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Status mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
