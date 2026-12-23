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

package appwrapper

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	awv1beta2 "github.com/project-codeflare/appwrapper/api/v1beta2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingaw "sigs.k8s.io/kueue/pkg/util/testingjobs/appwrapper"
	utiltestingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
)

const (
	TestNamespace = "ns"
)

func TestMultiKueueAdapter(t *testing.T) {
	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.IgnoreFields(awv1beta2.AppWrapperComponent{}, "Template"),
		cmpopts.EquateEmpty(),
	}

	baseAppWrapperBuilder := utiltestingaw.MakeAppWrapper("aw1", TestNamespace).
		Component(utiltestingaw.Component{
			Template: utiltestingjob.MakeJob("job", "ns").SetTypeMeta().Parallelism(2).Obj(),
		})
	baseAppWrapperManagedByKueueBuilder := baseAppWrapperBuilder.Clone().ManagedBy(kueue.MultiKueueControllerName)

	cases := map[string]struct {
		managersAppWrappers []awv1beta2.AppWrapper
		workerAppWrappers   []awv1beta2.AppWrapper

		operation func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error

		wantError               error
		wantManagersAppWrappers []awv1beta2.AppWrapper
		wantWorkerAppWrappers   []awv1beta2.AppWrapper
		featureGates            map[featuregate.Feature]bool
	}{

		"sync creates missing remote appwrapper": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "aw1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperManagedByKueueBuilder.DeepCopy(),
			},
			wantWorkerAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"sync status from remote appwrapper": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperManagedByKueueBuilder.Clone().Suspend(false).Obj(),
			},
			workerAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetPhase(awv1beta2.AppWrapperSuspended).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "aw1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperManagedByKueueBuilder.Clone().
					Suspend(false).
					SetPhase(awv1beta2.AppWrapperSuspended).
					Obj(),
			},
			wantWorkerAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetPhase(awv1beta2.AppWrapperSuspended).
					Obj(),
			},
		},
		"sync status from remote while local appwrapper is suspended": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperManagedByKueueBuilder.Clone().Suspend(true).Obj(),
			},
			workerAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetPhase(awv1beta2.AppWrapperSuspended).
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "aw1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},

			wantManagersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperManagedByKueueBuilder.Clone().
					Suspend(true).
					SetPhase(awv1beta2.AppWrapperSuspended).
					Obj(),
			},
			wantWorkerAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					SetPhase(awv1beta2.AppWrapperSuspended).
					Obj(),
			},
		},
		"remote appwrapper is deleted": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			workerAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperBuilder.Clone().
					PrebuiltWorkloadLabel("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				return adapter.DeleteRemoteObject(ctx, managerClient, workerClient, types.NamespacedName{Name: "aw1", Namespace: TestNamespace})
			},
		},
		"missing appwrapper is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "aw1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
		},
		"job with wrong managedBy is not considered managed": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "aw1", Namespace: TestNamespace}); isManged {
					return errors.New("expecting false")
				}
				return nil
			},
			wantManagersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperBuilder.DeepCopy(),
			},
		},

		"job managedBy multikueue": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				if isManged, _, _ := adapter.IsJobManagedByKueue(ctx, managerClient, types.NamespacedName{Name: "aw1", Namespace: TestNamespace}); !isManged {
					return errors.New("expecting true")
				}
				return nil
			},
			wantManagersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperManagedByKueueBuilder.DeepCopy(),
			},
		},
		"sync creates missing remote appwrapper, WorkloadIdentifierAnnotations enabled": {
			managersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperManagedByKueueBuilder.DeepCopy(),
			},
			operation: func(ctx context.Context, adapter *multiKueueAdapter, managerClient, workerClient client.Client) error {
				_, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "aw1", Namespace: TestNamespace}, "wl1", "origin1")
				return err
			},
			wantManagersAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperManagedByKueueBuilder.DeepCopy(),
			},
			wantWorkerAppWrappers: []awv1beta2.AppWrapper{
				*baseAppWrapperBuilder.Clone().
					PrebuiltWorkloadAnnotation("wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			managerBuilder := utiltesting.NewClientBuilder(awv1beta2.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			managerBuilder = managerBuilder.WithLists(&awv1beta2.AppWrapperList{Items: tc.managersAppWrappers})
			managerBuilder = managerBuilder.WithStatusSubresource(slices.Map(tc.managersAppWrappers, func(w *awv1beta2.AppWrapper) client.Object { return w })...)
			managerClient := managerBuilder.Build()

			workerBuilder := utiltesting.NewClientBuilder(awv1beta2.AddToScheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
			})
			workerBuilder = workerBuilder.WithLists(&awv1beta2.AppWrapperList{Items: tc.workerAppWrappers})
			workerClient := workerBuilder.Build()

			ctx, _ := utiltesting.ContextWithLog(t)

			adapter := &multiKueueAdapter{}

			gotErr := tc.operation(ctx, adapter, managerClient, workerClient)

			if diff := cmp.Diff(tc.wantError, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error (-want/+got):\n%s", diff)
			}

			gotManagersAppWrappers := &awv1beta2.AppWrapperList{}
			if err := managerClient.List(ctx, gotManagersAppWrappers); err != nil {
				t.Errorf("unexpected list manager's appwrapper error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantManagersAppWrappers, gotManagersAppWrappers.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected manager's appwrapper (-want/+got):\n%s", diff)
				}
			}

			gotWorkerAppWrappers := &awv1beta2.AppWrapperList{}
			if err := workerClient.List(ctx, gotWorkerAppWrappers); err != nil {
				t.Errorf("unexpected list worker's appwrapper error %s", err)
			} else {
				if diff := cmp.Diff(tc.wantWorkerAppWrappers, gotWorkerAppWrappers.Items, objCheckOpts...); diff != "" {
					t.Errorf("unexpected worker's appwrapper (-want/+got):\n%s", diff)
				}
			}
		})
	}
}

func TestMultiKueueAdapterResetLocalStatus(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	baseAW := utiltestingaw.MakeAppWrapper("aw1", TestNamespace).ManagedBy(kueue.MultiKueueControllerName)
	quotaReservedTrue := metav1.Condition{Type: string(awv1beta2.QuotaReserved), Status: metav1.ConditionTrue}
	resourcesDeployedTrue := metav1.Condition{Type: string(awv1beta2.ResourcesDeployed), Status: metav1.ConditionTrue}

	deletingAW := baseAW.Clone().
		SetCondition(quotaReservedTrue).
		Obj()
	deletingAW.Finalizers = []string{"test/finalizer"}
	deletingAW.DeletionTimestamp = &metav1.Time{Time: now}

	recreatedAW := baseAW.Clone().Suspend(true).
		SetPhase(awv1beta2.AppWrapperRunning).
		SetCondition(quotaReservedTrue).
		SetCondition(resourcesDeployedTrue).
		Obj()
	recreatedAW.UID = "uid-2"

	matchingAW := baseAW.Clone().Suspend(true).
		SetPhase(awv1beta2.AppWrapperRunning).
		SetCondition(quotaReservedTrue).
		SetCondition(resourcesDeployedTrue).
		Obj()
	matchingAW.UID = "uid-1"

	matchingWantAW := baseAW.Clone().Suspend(true).
		SetPhase(awv1beta2.AppWrapperRunning).
		SetCondition(resourcesDeployedTrue).
		Obj()
	matchingWantAW.UID = "uid-1"

	cases := map[string]struct {
		localAW     *awv1beta2.AppWrapper
		expectedUID types.UID
		wantAW      *awv1beta2.AppWrapper
		wantPatches int
	}{
		"AppWrapper with QuotaReserved condition copied from remote": {
			localAW:     matchingAW.DeepCopy(),
			expectedUID: "uid-1",
			wantAW:      matchingWantAW.DeepCopy(),
			wantPatches: 1,
		},
		"AppWrapper with mismatched UID": {
			localAW:     recreatedAW.DeepCopy(),
			expectedUID: "uid-1",
			wantAW:      recreatedAW.DeepCopy(),
		},
		"nothing to reset": {
			localAW: baseAW.Clone().Suspend(true).
				SetPhase(awv1beta2.AppWrapperSuspended).
				SetCondition(metav1.Condition{Type: string(awv1beta2.QuotaReserved), Status: metav1.ConditionFalse}).
				Obj(),
			wantAW: baseAW.Clone().Suspend(true).
				SetPhase(awv1beta2.AppWrapperSuspended).
				SetCondition(metav1.Condition{Type: string(awv1beta2.QuotaReserved), Status: metav1.ConditionFalse}).
				Obj(),
		},
		"finished AppWrapper": {
			localAW: baseAW.Clone().
				SetPhase(awv1beta2.AppWrapperSucceeded).
				SetCondition(quotaReservedTrue).
				Obj(),
			wantAW: baseAW.Clone().
				SetPhase(awv1beta2.AppWrapperSucceeded).
				SetCondition(quotaReservedTrue).
				Obj(),
		},
		"AppWrapper being deleted": {
			localAW: deletingAW.DeepCopy(),
			wantAW:  deletingAW.DeepCopy(),
		},
		"AppWrapper not managed by MultiKueue": {
			localAW: baseAW.Clone().ManagedBy(awv1beta2.AppWrapperControllerName).
				SetCondition(quotaReservedTrue).
				Obj(),
			wantAW: baseAW.Clone().ManagedBy(awv1beta2.AppWrapperControllerName).
				SetCondition(quotaReservedTrue).
				Obj(),
		},
		"missing AppWrapper": {},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder(awv1beta2.AddToScheme).WithStatusSubresource(&awv1beta2.AppWrapper{})
			if tc.localAW != nil {
				builder = builder.WithObjects(tc.localAW)
			}
			patches := 0
			localClient := builder.WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			}).Build()

			key := types.NamespacedName{Name: "aw1", Namespace: TestNamespace}
			if err := (&multiKueueAdapter{}).ResetLocalStatus(ctx, localClient, key, tc.expectedUID); err != nil {
				t.Fatalf("ResetLocalStatus() unexpected error = %v", err)
			}
			if patches != tc.wantPatches {
				t.Errorf("ResetLocalStatus() status patches = %d, want %d", patches, tc.wantPatches)
			}
			if tc.wantAW == nil {
				return
			}
			gotAW := &awv1beta2.AppWrapper{}
			if err := localClient.Get(ctx, key, gotAW); err != nil {
				t.Fatalf("Get() unexpected error = %v", err)
			}
			if diff := cmp.Diff(tc.wantAW.Status, gotAW.Status, cmpopts.EquateEmpty(), cmpopts.EquateApproxTime(time.Second)); diff != "" {
				t.Errorf("Status mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
