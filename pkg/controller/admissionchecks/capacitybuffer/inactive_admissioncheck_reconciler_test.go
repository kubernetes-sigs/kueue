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

package capacitybuffer

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

func TestInactiveACReconcile(t *testing.T) {
	previousTransition := metav1.NewTime(time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC))

	cases := map[string]struct {
		checks           []kueue.AdmissionCheck
		reconcileFor     string
		wantChecks       []kueue.AdmissionCheck
		wantStatusWrites int
	}{
		"active check becomes inactive": {
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("buffer-check").
					ControllerName(kueuealpha.CapacityBufferControllerName).
					Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", "config-a").
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionTrue,
						Reason:             "Active",
						Message:            "The admission check is active",
						ObservedGeneration: 1,
						LastTransitionTime: previousTransition,
					}).
					Obj(),
			},
			reconcileFor: "buffer-check",
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("buffer-check").
					ControllerName(kueuealpha.CapacityBufferControllerName).
					Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", "config-a").
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionFalse,
						Reason:             "FeatureGateDisabled",
						Message:            "The CapacityBufferACC feature gate is disabled",
						ObservedGeneration: 1,
					}).
					Obj(),
			},
			wantStatusWrites: 1,
		},
		"check without conditions becomes inactive": {
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("buffer-check").
					ControllerName(kueuealpha.CapacityBufferControllerName).
					Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", "config-a").
					Generation(1).
					Obj(),
			},
			reconcileFor: "buffer-check",
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("buffer-check").
					ControllerName(kueuealpha.CapacityBufferControllerName).
					Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", "config-a").
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionFalse,
						Reason:             "FeatureGateDisabled",
						Message:            "The CapacityBufferACC feature gate is disabled",
						ObservedGeneration: 1,
					}).
					Obj(),
			},
			wantStatusWrites: 1,
		},
		"check of another controller is not changed": {
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("provisioning-check").
					ControllerName(kueue.ProvisioningRequestControllerName).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionTrue,
						Reason:             "Active",
						Message:            "The admission check is active",
						ObservedGeneration: 1,
						LastTransitionTime: previousTransition,
					}).
					Obj(),
			},
			reconcileFor: "provisioning-check",
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("provisioning-check").
					ControllerName(kueue.ProvisioningRequestControllerName).
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionTrue,
						Reason:             "Active",
						Message:            "The admission check is active",
						ObservedGeneration: 1,
					}).
					Obj(),
			},
		},
		"check that is already inactive because of the gate is not updated": {
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("buffer-check").
					ControllerName(kueuealpha.CapacityBufferControllerName).
					Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", "config-a").
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionFalse,
						Reason:             "FeatureGateDisabled",
						Message:            "The CapacityBufferACC feature gate is disabled",
						ObservedGeneration: 1,
						LastTransitionTime: previousTransition,
					}).
					Obj(),
			},
			reconcileFor: "buffer-check",
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("buffer-check").
					ControllerName(kueuealpha.CapacityBufferControllerName).
					Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", "config-a").
					Generation(1).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionFalse,
						Reason:             "FeatureGateDisabled",
						Message:            "The CapacityBufferACC feature gate is disabled",
						ObservedGeneration: 1,
					}).
					Obj(),
			},
		},
		"inactive check with a new generation gets the new observed generation": {
			checks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("buffer-check").
					ControllerName(kueuealpha.CapacityBufferControllerName).
					Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", "config-b").
					Generation(2).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionFalse,
						Reason:             "FeatureGateDisabled",
						Message:            "The CapacityBufferACC feature gate is disabled",
						ObservedGeneration: 1,
						LastTransitionTime: previousTransition,
					}).
					Obj(),
			},
			reconcileFor: "buffer-check",
			wantChecks: []kueue.AdmissionCheck{
				*utiltestingapi.MakeAdmissionCheck("buffer-check").
					ControllerName(kueuealpha.CapacityBufferControllerName).
					Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", "config-b").
					Generation(2).
					Condition(metav1.Condition{
						Type:               kueue.AdmissionCheckActive,
						Status:             metav1.ConditionFalse,
						Reason:             "FeatureGateDisabled",
						Message:            "The CapacityBufferACC feature gate is disabled",
						ObservedGeneration: 2,
					}).
					Obj(),
			},
			wantStatusWrites: 1,
		},
		"check that no longer exists is ignored": {
			reconcileFor: "buffer-check",
		},
	}

	// SetStatusCondition sets the transition time of a changed status to now.
	cmpOpts := cmp.Options{cmpopts.EquateEmpty(), behavioral.IgnoreConditionTimestamps, behavioral.IgnoreObjectMetaResourceVersion}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			statusWrites := 0
			k8sClient := utiltesting.NewClientBuilder().
				WithLists(&kueue.AdmissionCheckList{Items: tc.checks}).
				WithStatusSubresource(&kueue.AdmissionCheck{}).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: utiltesting.CountSubResourceUpdates(&statusWrites)}).
				Build()
			r := &inactiveACReconciler{client: k8sClient}
			if _, err := r.Reconcile(ctx, reconcile.Request{Name: tc.reconcileFor}); err != nil {
				t.Fatalf("Reconciling admission check: %v", err)
			}
			if diff := cmp.Diff(tc.wantStatusWrites, statusWrites); diff != "" {
				t.Errorf("Status writes after reconciliation (-want,+got):\n%s", diff)
			}

			got := &kueue.AdmissionCheckList{}
			if err := k8sClient.List(ctx, got); err != nil {
				t.Fatalf("Listing admission checks: %v", err)
			}
			if diff := cmp.Diff(tc.wantChecks, got.Items, cmpOpts...); diff != "" {
				t.Errorf("AdmissionChecks after reconcile (-want,+got):\n%s", diff)
			}
		})
	}
}
