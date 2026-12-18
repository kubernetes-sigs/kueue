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
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/api"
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
//   - a Workload whose Pods run on a MultiKueue worker cluster: the manager
//     cannot learn about a partial release on the worker yet, and the worker
//     cannot shrink Pods the manager does not count. Both copies are covered:
//     the worker's own, which carries the MultiKueue origin label, and the
//     manager's, which names the worker cluster in status.clusterName;
//   - with waitForPodsReady enabled, a Workload that has not reached PodsReady
//     for the first time. Only the first time matters: a Workload that was
//     ready before (PodsReady is True, or False with the WaitForRecovery reason)
//     stays shrinkable. A Workload without the PodsReady condition, where
//     readiness is not tracked, stays shrinkable too.
func PartialPreemptionPodSet(wl *kueue.Workload, requests []PodSetResources) (kueue.PodSetReference, bool) {
	if !IsPartialPreemptionJob(wl) || IsEvicted(wl) || runsOnMultiKueueWorker(wl) || !hasReachedPodsReady(wl) {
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
			if psr.TopologyRequest != nil || shrinkablePodSet != "" {
				return "", false
			}
			shrinkablePodSet = ps.Name
		}
	}
	return shrinkablePodSet, shrinkablePodSet != ""
}

// runsOnMultiKueueWorker reports whether the Workload's Pods run on a worker cluster of a
// MultiKueue setup. The worker's own copy carries the MultiKueue origin label. The manager's copy
// does not: it names the worker cluster it was dispatched to in status.clusterName. Shrinking the
// manager's copy releases quota without any Pod giving it back, because the Pods that run are on
// the worker and keep the count they were admitted for there.
func runsOnMultiKueueWorker(wl *kueue.Workload) bool {
	if _, found := wl.Labels[kueue.MultiKueueOriginLabel]; found {
		return true
	}
	return ptr.Deref(wl.Status.ClusterName, "") != ""
}

func hasReachedPodsReady(wl *kueue.Workload) bool {
	cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsReady)
	return cond == nil ||
		cond.Status == metav1.ConditionTrue ||
		cond.Reason == kueue.WorkloadWaitForRecovery
}

// HasPendingPreemptionRetainedCount reports whether any admitted PodSet still has an in-flight
// partial-preemption request above its current effective count.
func HasPendingPreemptionRetainedCount(wl *kueue.Workload) bool {
	if !IsPartialPreemptionJob(wl) || wl.Status.Admission == nil {
		return false
	}
	effectiveCounts := PodSetsCountsAfterReclaim(wl)
	for i := range wl.Status.Admission.PodSetAssignments {
		psa := &wl.Status.Admission.PodSetAssignments[i]
		if psa.PartialPreemption == nil || psa.PartialPreemption.RetainedCount == nil {
			continue
		}
		effective := min(effectiveCounts[psa.Name], ptr.Deref(psa.Count, effectiveCounts[psa.Name]))
		if effective > *psa.PartialPreemption.RetainedCount {
			return true
		}
	}
	return false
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
