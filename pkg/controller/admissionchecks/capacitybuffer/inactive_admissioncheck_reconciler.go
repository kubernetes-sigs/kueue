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
	"context"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
)

// inactiveACReconciler marks the CapacityBuffer AdmissionChecks inactive while
// the CapacityBufferACC feature gate is disabled. acReconciler, which otherwise
// sets their Active condition, does not run then, so a check that it left
// active would keep its ClusterQueues active.
type inactiveACReconciler struct {
	client client.Client
}

var _ reconcile.Reconciler = (*inactiveACReconciler)(nil)

// SetupInactiveAdmissionCheckReconciler sets up the reconciler that marks the
// CapacityBuffer AdmissionChecks inactive while the CapacityBufferACC feature
// gate is disabled. It does nothing when the gate is enabled.
func SetupInactiveAdmissionCheckReconciler(mgr ctrl.Manager, roleTracker *roletracker.RoleTracker) error {
	if features.Enabled(features.CapacityBufferACC) {
		return nil
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("capacitybuffer_inactive_admissioncheck").
		For(&kueue.AdmissionCheck{}).
		WithOptions(controller.Options{
			LogConstructor: roletracker.NewLogConstructor(roleTracker, "capacitybuffer-inactive-admissioncheck-reconciler"),
		}).
		Complete(&inactiveACReconciler{client: mgr.GetClient()})
}

func (r *inactiveACReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	ac := &kueue.AdmissionCheck{}
	if err := r.client.Get(ctx, req.NamespacedName, ac); err != nil || ac.Spec.ControllerName != kueuealpha.CapacityBufferControllerName {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	if !apimeta.SetStatusCondition(&ac.Status.Conditions, metav1.Condition{
		Type:               kueue.AdmissionCheckActive,
		Status:             metav1.ConditionFalse,
		Reason:             "FeatureGateDisabled",
		Message:            "The CapacityBufferACC feature gate is disabled",
		ObservedGeneration: ac.Generation,
	}) {
		return reconcile.Result{}, nil
	}
	if err := r.client.Status().Update(ctx, ac); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	ctrl.LoggerFrom(ctx).V(3).Info("Marked the admission check inactive because the CapacityBufferACC feature gate is disabled")
	return reconcile.Result{}, nil
}
