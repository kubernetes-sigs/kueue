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

package concurrentadmission

import (
	"context"
	"slices"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
)

// syncCreationDelays holds Variants until their deadline and returns the first outstanding deadline.
func (r *variantReconciler) syncCreationDelays(
	ctx context.Context, parent *kueue.Workload, variants []kueue.Workload, desired []kueue.ConcurrentAdmissionExplicitVariant,
) (sets.Set[kueue.ResourceFlavorReference], time.Time, error) {
	if !slices.ContainsFunc(desired, func(v kueue.ConcurrentAdmissionExplicitVariant) bool {
		return ptr.Deref(v.CreateDelaySeconds, 0) > 0
	}) {
		return nil, time.Time{}, nil
	}

	start := parent.CreationTimestamp
	if t := parent.Status.LastVariantPreemptionTime; t != nil && t.After(start.Time) {
		start = *t
	}
	// Record the eviction time before releasing quota. Readmission can clear
	// the eviction condition, and the preempted Variant itself may disappear.
	latest := start
	for i := range variants {
		c := apimeta.FindStatusCondition(variants[i].Status.Conditions, kueue.WorkloadEvicted)
		if c != nil && c.Status == metav1.ConditionTrue && c.Reason == kueue.WorkloadEvictedByPreemption && c.LastTransitionTime.After(latest.Time) {
			latest = c.LastTransitionTime
		}
	}
	if latest.After(start.Time) {
		if err := clientutil.PatchStatus(ctx, r.client, parent, func() (bool, error) {
			parent.Status.LastVariantPreemptionTime = &latest
			return true, nil
		}); err != nil {
			return nil, time.Time{}, err
		}
	}

	now := r.clock.Now()
	waiting := sets.New[kueue.ResourceFlavorReference]()
	var next time.Time
	for _, v := range desired {
		delay := time.Duration(ptr.Deref(v.CreateDelaySeconds, 0)) * time.Second
		if deadline := latest.Add(delay); delay > 0 && now.Before(deadline) {
			waiting.Insert(v.AllowedResourceFlavors[0])
			if next.IsZero() || deadline.Before(next) {
				next = deadline
			}
		}
	}
	// Keep charging a running job until its parent releases quota. Then hold
	// the Variant before clearing its reservation, so it cannot requeue.
	for i := range variants {
		v := &variants[i]
		if !waiting.Has(concurrentadmission.GetVariantFlavor(v)) || (workload.HasQuotaReservation(parent) && workload.HasQuotaReservation(v)) {
			continue
		}
		if err := r.deactivateWl(ctx, v, "Variant creation delay"); err != nil {
			return nil, time.Time{}, err
		}
	}
	return waiting, next, nil
}
