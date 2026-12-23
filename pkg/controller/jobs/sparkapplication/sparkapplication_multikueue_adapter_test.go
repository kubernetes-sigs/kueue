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

package sparkapplication

import (
	"context"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	sparkappv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	sparkcommon "github.com/kubeflow/spark-operator/v2/pkg/common"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	sparkapplicationtesting "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
)

func TestMultiKueueAdapterSyncJob(t *testing.T) {
	objCheckOpts := cmp.Options{
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
		cmpopts.EquateEmpty(),
	}

	baseSparkApp := sparkapplicationtesting.MakeSparkApplication("sparkapp1", "ns").Suspend(true)
	baseSparkAppManagedByKueue := baseSparkApp.Clone().ManagedBy(kueue.MultiKueueControllerName)

	cases := map[string]struct {
		featureGates      map[featuregate.Feature]bool
		managersSparkApps []sparkappv1beta2.SparkApplication
		workerSparkApps   []sparkappv1beta2.SparkApplication

		wantManagersSparkApps []sparkappv1beta2.SparkApplication
		wantWorkerSparkApps   []sparkappv1beta2.SparkApplication
	}{
		"creates the missing remote SparkApplication without managedBy": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkAppManagedByKueue.DeepCopy(),
			},
			wantManagersSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkAppManagedByKueue.DeepCopy(),
			},
			wantWorkerSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkApp.Clone().
					Label(controllerconstants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"creates the missing remote SparkApplication, WorkloadIdentifierAnnotations enabled": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: true},
			managersSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkAppManagedByKueue.DeepCopy(),
			},
			wantManagersSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkAppManagedByKueue.DeepCopy(),
			},
			wantWorkerSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkApp.Clone().
					Annotation(controllerconstants.PrebuiltWorkloadAnnotation, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"copies the status of the remote SparkApplication": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkAppManagedByKueue.Clone().Suspend(false).Obj(),
			},
			workerSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkApp.Clone().
					Suspend(false).
					Label(controllerconstants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					AppState(sparkappv1beta2.ApplicationStateRunning).
					SubmissionID("submission1").
					Obj(),
			},
			wantManagersSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkAppManagedByKueue.Clone().
					Suspend(false).
					AppState(sparkappv1beta2.ApplicationStateRunning).
					SubmissionID("submission1").
					Obj(),
			},
			wantWorkerSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkApp.Clone().
					Suspend(false).
					Label(controllerconstants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					AppState(sparkappv1beta2.ApplicationStateRunning).
					SubmissionID("submission1").
					Obj(),
			},
		},
		"copies the status of the remote SparkApplication while the local one is suspended": {
			featureGates: map[featuregate.Feature]bool{features.WorkloadIdentifierAnnotations: false},
			managersSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkAppManagedByKueue.DeepCopy(),
			},
			workerSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkApp.Clone().
					Suspend(false).
					Label(controllerconstants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					AppState(sparkappv1beta2.ApplicationStateSubmitted).
					SubmissionID("submission1").
					Obj(),
			},
			wantManagersSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkAppManagedByKueue.Clone().
					AppState(sparkappv1beta2.ApplicationStateSubmitted).
					SubmissionID("submission1").
					Obj(),
			},
			wantWorkerSparkApps: []sparkappv1beta2.SparkApplication{
				*baseSparkApp.Clone().
					Suspend(false).
					Label(controllerconstants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					AppState(sparkappv1beta2.ApplicationStateSubmitted).
					SubmissionID("submission1").
					Obj(),
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)

			managerClient := utiltesting.NewClientBuilder(sparkappv1beta2.AddToScheme).
				WithLists(&sparkappv1beta2.SparkApplicationList{Items: tc.managersSparkApps}).
				WithStatusSubresource(slices.Map(tc.managersSparkApps, func(a *sparkappv1beta2.SparkApplication) client.Object { return a })...).
				Build()
			workerClient := utiltesting.NewClientBuilder(sparkappv1beta2.AddToScheme).
				WithLists(&sparkappv1beta2.SparkApplicationList{Items: tc.workerSparkApps}).
				Build()

			adapter := &multiKueueAdapter{}
			deferred, err := adapter.SyncJob(ctx, managerClient, workerClient, types.NamespacedName{Name: "sparkapp1", Namespace: "ns"}, "wl1", "origin1")
			if err != nil {
				t.Errorf("SyncJob() unexpected error: %v", err)
			}
			if deferred {
				t.Error("SyncJob() deferred = true, want false")
			}

			gotManagersSparkApps := &sparkappv1beta2.SparkApplicationList{}
			if err := managerClient.List(ctx, gotManagersSparkApps); err != nil {
				t.Fatalf("Listing the manager's SparkApplications: %v", err)
			}
			if diff := cmp.Diff(tc.wantManagersSparkApps, gotManagersSparkApps.Items, objCheckOpts...); diff != "" {
				t.Errorf("Unexpected manager's SparkApplications (-want/+got):\n%s", diff)
			}

			gotWorkerSparkApps := &sparkappv1beta2.SparkApplicationList{}
			if err := workerClient.List(ctx, gotWorkerSparkApps); err != nil {
				t.Fatalf("Listing the worker's SparkApplications: %v", err)
			}
			if diff := cmp.Diff(tc.wantWorkerSparkApps, gotWorkerSparkApps.Items, objCheckOpts...); diff != "" {
				t.Errorf("Unexpected worker's SparkApplications (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestMultiKueueAdapterDeleteRemoteObject(t *testing.T) {
	cases := map[string]struct {
		workerSparkApps []sparkappv1beta2.SparkApplication
	}{
		"deletes the remote SparkApplication": {
			workerSparkApps: []sparkappv1beta2.SparkApplication{
				*sparkapplicationtesting.MakeSparkApplication("sparkapp1", "ns").
					Label(controllerconstants.PrebuiltWorkloadLabel, "wl1").
					Label(kueue.MultiKueueOriginLabel, "origin1").
					Obj(),
			},
		},
		"the remote SparkApplication is already gone": {},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			managerClient := utiltesting.NewClientBuilder(sparkappv1beta2.AddToScheme).Build()
			workerClient := utiltesting.NewClientBuilder(sparkappv1beta2.AddToScheme).
				WithLists(&sparkappv1beta2.SparkApplicationList{Items: tc.workerSparkApps}).
				Build()

			adapter := &multiKueueAdapter{}
			if err := adapter.DeleteRemoteObject(ctx, managerClient, workerClient, types.NamespacedName{Name: "sparkapp1", Namespace: "ns"}); err != nil {
				t.Errorf("DeleteRemoteObject() unexpected error: %v", err)
			}

			gotWorkerSparkApps := &sparkappv1beta2.SparkApplicationList{}
			if err := workerClient.List(ctx, gotWorkerSparkApps); err != nil {
				t.Fatalf("Listing the worker's SparkApplications: %v", err)
			}
			if diff := cmp.Diff([]sparkappv1beta2.SparkApplication(nil), gotWorkerSparkApps.Items, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected worker's SparkApplications (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestMultiKueueAdapterIsJobManagedByKueue(t *testing.T) {
	baseSparkApp := sparkapplicationtesting.MakeSparkApplication("sparkapp1", "ns")

	cases := map[string]struct {
		sparkApp    *sparkappv1beta2.SparkApplication
		wantManaged bool
		wantReason  string
	}{
		"managedBy is not set": {
			sparkApp:   baseSparkApp.DeepCopy(),
			wantReason: `Expecting spec.managedBy to be "kueue.x-k8s.io/multikueue" not ""`,
		},
		"managed by the Spark Operator": {
			sparkApp:   baseSparkApp.Clone().ManagedBy(sparkcommon.SparkOperatorManagerName).Obj(),
			wantReason: `Expecting spec.managedBy to be "kueue.x-k8s.io/multikueue" not "sparkoperator.k8s.io/spark-operator"`,
		},
		"managed by MultiKueue": {
			sparkApp:    baseSparkApp.Clone().ManagedBy(kueue.MultiKueueControllerName).Obj(),
			wantManaged: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			managerClient := utiltesting.NewClientBuilder(sparkappv1beta2.AddToScheme).WithObjects(tc.sparkApp).Build()

			adapter := &multiKueueAdapter{}
			gotManaged, gotReason, err := adapter.IsJobManagedByKueue(ctx, managerClient, client.ObjectKeyFromObject(tc.sparkApp))
			if err != nil {
				t.Errorf("IsJobManagedByKueue() unexpected error: %v", err)
			}
			if gotManaged != tc.wantManaged {
				t.Errorf("IsJobManagedByKueue() managed = %v, want %v", gotManaged, tc.wantManaged)
			}
			if diff := cmp.Diff(tc.wantReason, gotReason); diff != "" {
				t.Errorf("IsJobManagedByKueue() reason mismatch (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestMultiKueueAdapterWorkloadKeysFor(t *testing.T) {
	baseSparkApp := sparkapplicationtesting.MakeSparkApplication("sparkapp1", "ns")

	cases := map[string]struct {
		sparkApp *sparkappv1beta2.SparkApplication
		wantKeys []types.NamespacedName
		wantErr  bool
	}{
		"with the prebuilt workload label": {
			sparkApp: baseSparkApp.Clone().Label(controllerconstants.PrebuiltWorkloadLabel, "wl1").Obj(),
			wantKeys: []types.NamespacedName{{Name: "wl1", Namespace: "ns"}},
		},
		"without a prebuilt workload": {
			sparkApp: baseSparkApp.DeepCopy(),
			wantErr:  true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			adapter := &multiKueueAdapter{}
			gotKeys, err := adapter.WorkloadKeysFor(tc.sparkApp)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("WorkloadKeysFor() error = %v, wantErr %v", err, tc.wantErr)
			}
			if diff := cmp.Diff(tc.wantKeys, gotKeys); diff != "" {
				t.Errorf("WorkloadKeysFor() keys mismatch (-want/+got):\n%s", diff)
			}
		})
	}
}

func TestMultiKueueAdapterResetLocalStatus(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	baseSparkApp := sparkapplicationtesting.MakeSparkApplication("sparkapp1", "ns").ManagedBy(kueue.MultiKueueControllerName)
	deletingSparkApp := baseSparkApp.Clone().
		AppState(sparkappv1beta2.ApplicationStateRunning).
		Obj()
	deletingSparkApp.Finalizers = []string{"test/finalizer"}
	deletingSparkApp.DeletionTimestamp = &metav1.Time{Time: now}

	matchingSparkApp := baseSparkApp.Clone().Suspend(true).AppState(sparkappv1beta2.ApplicationStateRunning).Obj()
	matchingSparkApp.UID = "uid-1"
	matchingWantSparkApp := baseSparkApp.Clone().Suspend(true).AppState(sparkappv1beta2.ApplicationStateNew).Obj()
	matchingWantSparkApp.UID = "uid-1"
	recreatedSparkApp := baseSparkApp.Clone().Suspend(true).AppState(sparkappv1beta2.ApplicationStateRunning).Obj()
	recreatedSparkApp.UID = "uid-2"

	cases := map[string]struct {
		localSparkApp *sparkappv1beta2.SparkApplication
		expectedUID   types.UID
		wantSparkApp  *sparkappv1beta2.SparkApplication
		wantUpdates   int
	}{
		"SparkApplication with running state copied from remote": {
			localSparkApp: matchingSparkApp.DeepCopy(),
			expectedUID:   "uid-1",
			wantSparkApp:  matchingWantSparkApp.DeepCopy(),
			wantUpdates:   1,
		},
		"SparkApplication with mismatched UID": {
			localSparkApp: recreatedSparkApp.DeepCopy(),
			expectedUID:   "uid-1",
			wantSparkApp:  recreatedSparkApp.DeepCopy(),
		},
		"nothing to reset": {
			localSparkApp: baseSparkApp.Clone().Suspend(true).AppState(sparkappv1beta2.ApplicationStateSubmitted).Obj(),
			wantSparkApp:  baseSparkApp.Clone().Suspend(true).AppState(sparkappv1beta2.ApplicationStateSubmitted).Obj(),
		},
		"finished SparkApplication": {
			localSparkApp: baseSparkApp.Clone().AppState(sparkappv1beta2.ApplicationStateCompleted).Obj(),
			wantSparkApp:  baseSparkApp.Clone().AppState(sparkappv1beta2.ApplicationStateCompleted).Obj(),
		},
		"SparkApplication being deleted": {
			localSparkApp: deletingSparkApp.DeepCopy(),
			wantSparkApp:  deletingSparkApp.DeepCopy(),
		},
		"SparkApplication not managed by MultiKueue": {
			localSparkApp: baseSparkApp.Clone().ManagedBy(sparkcommon.SparkOperatorManagerName).AppState(sparkappv1beta2.ApplicationStateRunning).Obj(),
			wantSparkApp:  baseSparkApp.Clone().ManagedBy(sparkcommon.SparkOperatorManagerName).AppState(sparkappv1beta2.ApplicationStateRunning).Obj(),
		},
		"missing SparkApplication": {},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder(sparkappv1beta2.AddToScheme).WithStatusSubresource(&sparkappv1beta2.SparkApplication{})
			if tc.localSparkApp != nil {
				builder = builder.WithObjects(tc.localSparkApp)
			}
			updates := 0
			localClient := builder.WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					updates++
					return c.SubResource(subResourceName).Update(ctx, obj, opts...)
				},
			}).Build()

			key := types.NamespacedName{Name: "sparkapp1", Namespace: "ns"}
			if err := (&multiKueueAdapter{}).ResetLocalStatus(ctx, localClient, key, tc.expectedUID); err != nil {
				t.Fatalf("ResetLocalStatus() unexpected error = %v", err)
			}
			if updates != tc.wantUpdates {
				t.Errorf("ResetLocalStatus() status updates = %d, want %d", updates, tc.wantUpdates)
			}
			if tc.wantSparkApp == nil {
				return
			}
			gotSparkApp := &sparkappv1beta2.SparkApplication{}
			if err := localClient.Get(ctx, key, gotSparkApp); err != nil {
				t.Fatalf("Get() unexpected error = %v", err)
			}
			if diff := cmp.Diff(tc.wantSparkApp.Status, gotSparkApp.Status, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Status mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
