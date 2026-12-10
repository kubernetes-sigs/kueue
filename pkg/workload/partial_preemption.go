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

package workload

import (
	"slices"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/api"
	"sigs.k8s.io/kueue/pkg/util/tas"
)

// IsPartialPreemptionJob reports the cheap eligibility gate for partial preemption:
//   - the PartialPreemption feature gate is enabled, and
//   - the job explicitly opted in via the partial-preemption annotation (propagated to the
//     Workload).
func IsPartialPreemptionJob(wl *kueue.Workload) bool {
	return features.Enabled(features.PartialPreemption) &&
		wl.GetAnnotations()[constants.PartialPreemptionAnnotation] == "true"
}

// PartialPreemptionPodSet returns the single PodSet that can be shrunk.
//
// In Alpha, two kinds of Workloads are evicted whole:
//   - a Workload with the MultiKueue origin label, which MultiKueue dispatched
//     to a worker cluster: the manager cannot learn about a partial release on
//     the worker yet;
//   - with waitForPodsReady enabled, a Workload that has not reached PodsReady
//     for the first time. Only the first time matters: a Workload that was
//     ready before (PodsReady is True, or False with the WaitForRecovery reason)
//     stays shrinkable. A Workload without the PodsReady condition, where
//     readiness is not tracked, stays shrinkable too.
func PartialPreemptionPodSet(wl *kueue.Workload, requests []PodSetResources) (kueue.PodSetReference, bool) {
	if !IsPartialPreemptionJob(wl) || IsEvicted(wl) || isMultiKueueWorker(wl) || !hasReachedPodsReady(wl) {
		return "", false
	}

	var shrinkablePodSet kueue.PodSetReference
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		if ps.PartialPreemption == nil || ps.PartialPreemption.MinRetainedCount == nil {
			continue
		}
		for j := range requests {
			psr := &requests[j]
			if psr.Name != ps.Name || psr.Count <= *ps.PartialPreemption.MinRetainedCount {
				continue
			}
			if psr.TopologyRequest != nil && !canShrinkTopology(ps) || shrinkablePodSet != "" {
				return "", false
			}
			shrinkablePodSet = ps.Name
		}
	}
	return shrinkablePodSet, shrinkablePodSet != ""
}

func isMultiKueueWorker(wl *kueue.Workload) bool {
	_, found := wl.Labels[kueue.MultiKueueOriginLabel]
	return found
}

func hasReachedPodsReady(wl *kueue.Workload) bool {
	cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsReady)
	return cond == nil ||
		cond.Status == metav1.ConditionTrue ||
		cond.Reason == kueue.WorkloadWaitForRecovery
}

// canShrinkTopology reports whether partial preemption can shrink a PodSet with a topology
// assignment. The topology ungater releases the domains of the Pods that leave, as it does for
// an elastic scale-down, but not for Pods placed in slices.
func canShrinkTopology(ps *kueue.PodSet) bool {
	return features.Enabled(features.ElasticJobsViaWorkloadSlicesWithTAS) &&
		!slices.ContainsFunc(tas.PodSetSliceRequiredTopologyConstraints(ps.TopologyRequest),
			func(c kueue.PodsetSliceRequiredTopologyConstraint) bool { return c.Size > 1 })
}

// ReleasePodSetQuota lowers the admitted count of psa to count and scales its resource usage
// with it.
func ReleasePodSetQuota(psa *kueue.PodSetAssignment, count int32) {
	req := resources.NewRequestsFromResourceList(psa.ResourceUsage)
	req.Divide(int64(ptr.Deref(psa.Count, count)))
	req.Mul(int64(count))
	psa.ResourceUsage = req.ToResourceList(resources.NewResourceFormatter())
	psa.Count = new(count)
}

// HasPendingPreemptionRetainedCount reports whether any admitted PodSet still has an in-flight
// partial-preemption request above its current effective count.
func HasPendingPreemptionRetainedCount(wl *kueue.Workload) bool {
	if wl.Status.Admission == nil {
		return false
	}
	for i := range wl.Status.Admission.PodSetAssignments {
		if _, pending := PendingPreemptionRetainedCount(wl, wl.Status.Admission.PodSetAssignments[i].Name); pending {
			return true
		}
	}
	return false
}

// PendingPreemptionRetainedCount returns the partial-preemption target of the named PodSet, and
// whether the PodSet still has an in-flight request above its current effective count.
func PendingPreemptionRetainedCount(wl *kueue.Workload, podSetName kueue.PodSetReference) (int32, bool) {
	if !IsPartialPreemptionJob(wl) || wl.Status.Admission == nil {
		return 0, false
	}
	for i := range wl.Status.Admission.PodSetAssignments {
		psa := &wl.Status.Admission.PodSetAssignments[i]
		if psa.Name != podSetName || psa.PartialPreemption == nil || psa.PartialPreemption.RetainedCount == nil {
			continue
		}
		count := podSetsCountsAfterReclaim(wl)[psa.Name]
		target := *psa.PartialPreemption.RetainedCount
		return target, min(count, ptr.Deref(psa.Count, count)) > target
	}
	return 0, false
}

// PreemptionRetainedCount returns the requested partial-preemption target count for the named PodSet.
func PreemptionRetainedCount(wl *kueue.Workload, podSetName kueue.PodSetReference) (int32, bool) {
	if wl.Status.Admission == nil {
		return 0, false
	}
	for i := range wl.Status.Admission.PodSetAssignments {
		psa := &wl.Status.Admission.PodSetAssignments[i]
		if psa.Name == podSetName && psa.PartialPreemption != nil && psa.PartialPreemption.RetainedCount != nil {
			return *psa.PartialPreemption.RetainedCount, true
		}
	}
	return 0, false
}

// PreemptionMinRetainedCount returns the configured partial-preemption floor for the named PodSet.
func PreemptionMinRetainedCount(wl *kueue.Workload, podSetName kueue.PodSetReference) (int32, bool) {
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		if ps.Name == podSetName && ps.PartialPreemption != nil && ps.PartialPreemption.MinRetainedCount != nil {
			return *ps.PartialPreemption.MinRetainedCount, true
		}
	}
	return 0, false
}

func SetPartiallyPreemptedCondition(w *kueue.Workload, now time.Time, active bool, reason, message string) bool {
	status := metav1.ConditionFalse
	if active {
		status = metav1.ConditionTrue
	}
	condition := metav1.Condition{
		Type:               kueue.WorkloadPartiallyPreempted,
		Status:             status,
		LastTransitionTime: metav1.NewTime(now),
		Reason:             reason,
		Message:            api.TruncateConditionMessage(message),
		ObservedGeneration: w.Generation,
	}
	return apimeta.SetStatusCondition(&w.Status.Conditions, condition)
}

func MarkPartialPreemptionSatisfied(wl *kueue.Workload, now time.Time) bool {
	if !IsPartialPreemptionJob(wl) || wl.Status.Admission == nil || !apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadPartiallyPreempted) {
		return false
	}
	if HasPendingPreemptionRetainedCount(wl) {
		return false
	}
	SetPartiallyPreemptedCondition(wl, now, false,
		kueue.WorkloadPartiallyPreemptedReasonQuotaReleased,
		"Partial-preemption request satisfied; quota released")
	return true
}
