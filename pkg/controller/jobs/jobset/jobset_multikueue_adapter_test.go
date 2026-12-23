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

package jobset

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	jobsetapi "sigs.k8s.io/jobset/api/jobset/v1alpha2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingjobset "sigs.k8s.io/kueue/pkg/util/testingjobs/jobset"
)

const (
	TestNamespace = "ns"
)

func TestMultiKueueAdapter(t *testing.T) {
	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.EquateEmpty(),
	}

	baseJobSetBuilder := utiltestingjobset.MakeJobSet("jobset1", TestNamespace).Suspend(false)
	baseJobSetManagedByKueueBuilder := baseJobSetBuilder.Clone().ManagedBy(kueue.MultiKueueControllerName)

	cases := map[string]struct {
		managersJobSets []jobsetapi.JobSet
		workerJobSets   []jobsetapi.JobSet

		operation func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error

		wantError           error
		wantManagersJobSets []jobsetapi.JobSet
		wantWorkerJobSets   []jobsetapi.JobSet
		featureGates        map[featuregate.Feature]bool
	}{

		"sync creates missing remote jobset": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobSets: []jobsetapi.JobSet{
				*baseJobSetManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "jobset1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersJobSets: []jobsetapi.JobSet{
				*baseJobSetManagedByKueueBuilder.DeepCopy(),
			},
			wantWorkerJobSets: []jobsetapi.JobSet{
				*baseJobSetBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"sync status from remote jobset": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobSets: []jobsetapi.JobSet{
				*baseJobSetManagedByKueueBuilder.DeepCopy(),
			},
			workerJobSets: []jobsetapi.JobSet{
				*baseJobSetBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					JobsStatus(
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-1",
							Ready:     1,
							Succeeded: 1,
						},
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-2",
							Ready:     3,
							Succeeded: 0,
						},
					).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "jobset1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersJobSets: []jobsetapi.JobSet{
				*baseJobSetManagedByKueueBuilder.Clone().
					JobsStatus(
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-1",
							Ready:     1,
							Succeeded: 1,
						},
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-2",
							Ready:     3,
							Succeeded: 0,
						},
					).
					Obj(),
			},
			wantWorkerJobSets: []jobsetapi.JobSet{
				*baseJobSetBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					JobsStatus(
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-1",
							Ready:     1,
							Succeeded: 1,
						},
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-2",
							Ready:     3,
							Succeeded: 0,
						},
					).
					Obj(),
			},
		},
		"sync status from remote while local jobset is suspended": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobSets: []jobsetapi.JobSet{
				*baseJobSetManagedByKueueBuilder.Clone().
					Suspend(true).
					Obj(),
			},
			workerJobSets: []jobsetapi.JobSet{
				*baseJobSetBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Suspend(true).
					JobsStatus(
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-1",
							Ready:     1,
							Succeeded: 1,
						},
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-2",
							Ready:     3,
							Succeeded: 0,
						},
					).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "jobset1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersJobSets: []jobsetapi.JobSet{
				*baseJobSetManagedByKueueBuilder.Clone().
					Suspend(true).
					JobsStatus(
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-1",
							Ready:     1,
							Succeeded: 1,
						},
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-2",
							Ready:     3,
							Succeeded: 0,
						},
					).
					Obj(),
			},
			wantWorkerJobSets: []jobsetapi.JobSet{
				*baseJobSetBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Suspend(true).
					JobsStatus(
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-1",
							Ready:     1,
							Succeeded: 1,
						},
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-2",
							Ready:     3,
							Succeeded: 0,
						},
					).
					Obj(),
			},
		},
		"remote jobset is deleted": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			workerJobSets: []jobsetapi.JobSet{
				*baseJobSetBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					JobsStatus(
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-1",
							Ready:     1,
							Succeeded: 1,
						},
						jobsetapi.ReplicatedJobStatus{
							Name:      "replicated-job-2",
							Ready:     3,
							Succeeded: 0,
						},
					).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				return adapter.DeleteRemoteObject(ctx, managerClient, workerClient, types.NamespacedName{Name: "jobset1", Namespace: TestNamespace})
			},
		},
		"missing jobset is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "jobset1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
		},
		"job with wrong managedBy is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobSets: []jobsetapi.JobSet{
				*baseJobSetBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "jobset1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
			wantManagersJobSets: []jobsetapi.JobSet{
				*baseJobSetBuilder.DeepCopy(),
			},
		},

		"job managedBy multikueue": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersJobSets: []jobsetapi.JobSet{
				*baseJobSetManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "jobset1", Namespace: TestNamespace}); !isManged {
					return errors.New("expecting true")
				}
				return nil
			},
			wantManagersJobSets: []jobsetapi.JobSet{
				*baseJobSetManagedByKueueBuilder.DeepCopy(),
			},
		},
		"sync creates missing remote jobset, WorkloadIdentifierAnnotations enabled": {
			managersJobSets: []jobsetapi.JobSet{
				*baseJobSetManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "jobset1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},
			wantManagersJobSets: []jobsetapi.JobSet{
				*baseJobSetManagedByKueueBuilder.DeepCopy(),
			},
			wantWorkerJobSets: []jobsetapi.JobSet{
				*baseJobSetBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			managerBuilder := utiltesting.NewClientBuilder(jobsetapi.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			managerBuilder = managerBuilder.WithLists(&jobsetapi.JobSetList{Items: tc.managersJobSets})
			managerBuilder = managerBuilder.WithStatusSubresource(slices.Map(tc.managersJobSets, func(w *jobsetapi.JobSet) client.Object { return w })...)
			managerClient := managerBuilder.Build()

			workerBuilder := utiltesting.NewClientBuilder(jobsetapi.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			workerBuilder = workerBuilder.WithLists(&jobsetapi.JobSetList{Items: tc.workerJobSets})
			workerClient := workerBuilder.Build()

			ctx, _ := utiltesting.ContextWithLog(t)

			adapter := &multiKueueAdapter{}

			gotErr := tc.operation(ctx, adapter, managerClient, workerClient)

			if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}

			gotManagersJobSets := &jobsetapi.JobSetList{}
			if err := managerClient.List(ctx, gotManagersJobSets); err != nil {
				t.Errorf("unexpected list manager's jobsets error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantManagersJobSets, gotManagersJobSets.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected manager's jobsets (-want/+got):\n%s", diff)
				}
			}

			gotWorkerJobSets := &jobsetapi.JobSetList{}
			if err := workerClient.List(ctx, gotWorkerJobSets); err != nil {
				t.Errorf("unexpected list worker's jobsets error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantWorkerJobSets, gotWorkerJobSets.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected worker's jobsets (-want/+got):\n%s", diff)
				}
			}
		})
	}
}

func TestMultiKueueAdapterResetLocalStatus(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	baseJobSet := utiltestingjobset.MakeJobSet("jobset1", TestNamespace).ManagedBy(kueue.MultiKueueControllerName)
	deletingJobSet := baseJobSet.Clone().
		JobsStatus(jobsetapi.ReplicatedJobStatus{Name: "rj1", Active: 1}).
		Obj()
	deletingJobSet.Finalizers = []string{"test/finalizer"}
	deletingJobSet.DeletionTimestamp = &metav1.Time{Time: now}

	matchingJobSet := baseJobSet.Clone().Suspend(true).
		JobsStatus(
			jobsetapi.ReplicatedJobStatus{Name: "rj1", Active: 2, Ready: 1, Failed: 1},
			jobsetapi.ReplicatedJobStatus{Name: "rj2", Succeeded: 1},
		).Obj()
	matchingJobSet.UID = "uid-1"
	matchingWantJobSet := baseJobSet.Clone().Suspend(true).
		JobsStatus(
			jobsetapi.ReplicatedJobStatus{Name: "rj1", Active: 0, Ready: 1, Failed: 1},
			jobsetapi.ReplicatedJobStatus{Name: "rj2", Succeeded: 1},
		).Obj()
	matchingWantJobSet.UID = "uid-1"
	recreatedJobSet := baseJobSet.Clone().Suspend(true).
		JobsStatus(jobsetapi.ReplicatedJobStatus{Name: "rj1", Active: 2, Ready: 1, Failed: 1}).Obj()
	recreatedJobSet.UID = "uid-2"

	cases := map[string]struct {
		localJobSet *jobsetapi.JobSet
		expectedUID types.UID
		wantJobSet  *jobsetapi.JobSet
		wantPatches int
	}{
		"JobSet with active status copied from remote": {
			localJobSet: matchingJobSet.DeepCopy(),
			expectedUID: "uid-1",
			wantJobSet:  matchingWantJobSet.DeepCopy(),
			wantPatches: 1,
		},
		"JobSet with mismatched UID": {
			localJobSet: recreatedJobSet.DeepCopy(),
			expectedUID: "uid-1",
			wantJobSet:  recreatedJobSet.DeepCopy(),
		},
		"nothing to reset": {
			localJobSet: baseJobSet.Clone().Suspend(true).
				JobsStatus(jobsetapi.ReplicatedJobStatus{Name: "rj1", Ready: 1, Succeeded: 1}).Obj(),
			wantJobSet: baseJobSet.Clone().Suspend(true).
				JobsStatus(jobsetapi.ReplicatedJobStatus{Name: "rj1", Ready: 1, Succeeded: 1}).Obj(),
		},
		"finished JobSet": {
			localJobSet: baseJobSet.Clone().
				Condition(metav1.Condition{Type: string(jobsetapi.JobSetCompleted), Status: metav1.ConditionTrue}).
				JobsStatus(jobsetapi.ReplicatedJobStatus{Name: "rj1", Active: 1}).Obj(),
			wantJobSet: baseJobSet.Clone().
				Condition(metav1.Condition{Type: string(jobsetapi.JobSetCompleted), Status: metav1.ConditionTrue}).
				JobsStatus(jobsetapi.ReplicatedJobStatus{Name: "rj1", Active: 1}).Obj(),
		},
		"JobSet being deleted": {
			localJobSet: deletingJobSet.DeepCopy(),
			wantJobSet:  deletingJobSet.DeepCopy(),
		},
		"JobSet not managed by MultiKueue": {
			localJobSet: baseJobSet.Clone().ManagedBy("other-controller").
				JobsStatus(jobsetapi.ReplicatedJobStatus{Name: "rj1", Active: 1}).Obj(),
			wantJobSet: baseJobSet.Clone().ManagedBy("other-controller").
				JobsStatus(jobsetapi.ReplicatedJobStatus{Name: "rj1", Active: 1}).Obj(),
		},
		"missing JobSet": {},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder(jobsetapi.AddToScheme).WithStatusSubresource(&jobsetapi.JobSet{})
			if tc.localJobSet != nil {
				builder = builder.WithObjects(tc.localJobSet)
			}
			patches := 0
			localClient := builder.WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			key := types.NamespacedName{Name: "jobset1", Namespace: TestNamespace}
			if err := (&multiKueueAdapter{}).ResetLocalStatus(ctx, localClient, key, tc.expectedUID); err != nil {
				t.Fatalf("ResetLocalStatus() unexpected error = %v", err)
			}
			if patches != tc.wantPatches {
				t.Errorf("ResetLocalStatus() status patches = %d, want %d", patches, tc.wantPatches)
			}
			if tc.wantJobSet == nil {
				return
			}
			gotJobSet := &jobsetapi.JobSet{}
			if err := localClient.Get(ctx, key, gotJobSet); err != nil {
				t.Fatalf("Get() unexpected error = %v", err)
			}
			if diff := cmp.Diff(tc.wantJobSet.Status, gotJobSet.Status, cmpopts.EquateEmpty(), cmpopts.EquateApproxTime(time.Second)); diff != "" {
				t.Errorf("Status mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
