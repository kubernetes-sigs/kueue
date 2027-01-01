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

package jobframework

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func shouldHandleDeletionOfDeactivatedWorkload(wl *kueue.Workload, retention WorkloadRetentionPolicy) bool {
	return retention.AfterDeactivatedByKueue != nil && !workload.IsActive(wl) && workload.IsEvictedDueToDeactivationByKueue(wl)
}

func deactivationRetentionRemaining(wl *kueue.Workload, retention WorkloadRetentionPolicy, now time.Time) time.Duration {
	evCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
	return evCond.LastTransitionTime.Add(*retention.AfterDeactivatedByKueue).Sub(now)
}

// EvaluateOwnerDeactivationRetention reports whether the owner can be deleted,
// or how soon to recheck when all its Workloads are waiting for retention to expire.
func EvaluateOwnerDeactivationRetention(ownerWorkloads []kueue.Workload, expectedWorkloadsMissing bool, retention WorkloadRetentionPolicy, now time.Time) (bool, time.Duration) {
	if expectedWorkloadsMissing || len(ownerWorkloads) == 0 {
		return false, 0
	}
	var requeueAfter time.Duration
	for i := range ownerWorkloads {
		wl := &ownerWorkloads[i]
		if workload.IsFinished(wl) || !wl.DeletionTimestamp.IsZero() || !shouldHandleDeletionOfDeactivatedWorkload(wl, retention) {
			return false, 0
		}
		remaining := deactivationRetentionRemaining(wl, retention, now)
		if remaining > 0 && (requeueAfter == 0 || remaining < requeueAfter) {
			requeueAfter = remaining
		}
	}
	return requeueAfter == 0, requeueAfter
}

// CanDeleteOwnerAfterDeactivation reports whether all owner Workloads have exceeded
// the deactivation retention period and no expected Workload is missing.
func CanDeleteOwnerAfterDeactivation(ownerWorkloads []kueue.Workload, expectedWorkloadsMissing bool, retention WorkloadRetentionPolicy, now time.Time) bool {
	deleteOwner, _ := EvaluateOwnerDeactivationRetention(ownerWorkloads, expectedWorkloadsMissing, retention, now)
	return deleteOwner
}

// OwnerHasDeactivationRetentionReconciler reports whether the owner's reconciler
// handles deletion after deactivation retention.
func OwnerHasDeactivationRetentionReconciler(gvk schema.GroupVersionKind) bool {
	switch gvk.Kind {
	case "StatefulSet", "LeaderWorkerSet", "DisaggregatedSet":
		return true
	default:
		return false
	}
}

// DeleteOwnerAfterDeactivation deletes an owner whose deactivation retention period expired.
func DeleteOwnerAfterDeactivation(ctx context.Context, c client.Client, owner client.Object, recorder events.EventRecorder) error {
	gvk, err := apiutil.GVKForObject(owner, c.Scheme())
	if err != nil {
		return err
	}
	ctrl.LoggerFrom(ctx).V(4).Info(
		"Deleting job: deactivation retention period expired",
		"object", klog.KObj(owner),
		"objectKind", gvk.Kind,
	)
	if err := c.Delete(ctx, owner,
		client.PropagationPolicy(metav1.DeletePropagationBackground),
		client.Preconditions{UID: new(owner.GetUID()), ResourceVersion: new(owner.GetResourceVersion())},
	); err != nil {
		return client.IgnoreNotFound(err)
	}
	recorder.Eventf(owner, nil, corev1.EventTypeNormal, ReasonDeleted, "Deleted",
		"Deleted: deactivation retention period expired")
	return nil
}
