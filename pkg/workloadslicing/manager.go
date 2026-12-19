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

package workloadslicing

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
)

const (
	// ScaleUpRejectedEventReason is the reason of the event recorded on the job
	// object when a scale-up replacement slice is rejected before admission.
	ScaleUpRejectedEventReason = "ScaleUpRejected"
)

// Manager holds the dependencies for managing workload slices.
type Manager struct {
	Client       client.Client
	Clock        clock.Clock
	Recorder     events.EventRecorder
	CustomLabels *metrics.CustomLabels
	RoleTracker  *roletracker.RoleTracker
}

// EnsureWorkloadSlices processes the Job object and returns the appropriate workload slice.
//
// Returns:
// - *Workload, true, nil: when a compatible workload exists or a new slice is needed.
// - nil, false, nil: when an incompatible workload exists and no update is performed.
// - error: on failure to fetch, update, or deactivate a workload slice.
func (r *Manager) EnsureWorkloadSlices(
	ctx context.Context,
	jobPodSets []kueue.PodSet,
	jobObject client.Object,
	jobObjectGVK schema.GroupVersionKind,
) (*kueue.Workload, bool, error) {
	jobPodSetsCounts := workload.ExtractPodSetCounts(jobPodSets)

	all, err := FindWorkloads(ctx, r.Client, jobObject, jobObjectGVK)
	if err != nil {
		return nil, true, fmt.Errorf("failed to find active workload slices: %w", err)
	}
	workloads := filterNotFinishedWorkloads(all)

	if wl := evictedSliceOwningPods(workloads); wl != nil {
		if err := finishSupersededBy(ctx, r.Client, r.Clock, workloads, wl); err != nil {
			return nil, true, err
		}
		return wl, true, nil
	}

	var wl *kueue.Workload
	switch len(workloads) {
	case 0:
		// No existing slices found — new slice should be created.
		return nil, true, nil
	case 1:
		wl = &workloads[0]
	default:
		if wl, err = normalizeActiveSlices(ctx, r.Client, r.Clock, workloads, jobPodSetsCounts, func(replacement *kueue.Workload) {
			r.reportScaleUpRejected(jobObject, replacement)
		}); err != nil || wl == nil {
			return nil, true, err
		}
	}

	wlCounts := workload.ExtractPodSetCountsFromWorkload(wl)

	if !jobPodSetsCounts.HasSamePodSetKeys(wlCounts) {
		return nil, false, nil
	}

	// A replacement evicted before admission that is still active waits for its
	// requeue while wl keeps the job running. Its reservation is released here,
	// since the job reconciler only does so after stopping the job.
	if retrying := retryingReplacementOf(wl, workloads); retrying != nil {
		return wl, true, r.releaseRetryingReplacementQuota(ctx, retrying)
	}

	// Finished slices record rejected scale-ups (see RejectedScaleUpOf). One
	// finished by normalizeActiveSlices above is up to date only in workloads.
	records := slices.Concat(all, workloads)
	if !jobPodSetsCounts.EqualTo(wlCounts) {
		wl, err = r.resizeExistingSlice(ctx, wl, wlCounts, jobPodSetsCounts, records)
		return wl, true, err
	}
	// With several slices, normalizeActiveSlices first finishes the slices the
	// selected one replaced. A partially admitted slice gets its scale-up probe
	// on the next reconcile, when it is the only slice left.
	if len(workloads) == 1 && isPartiallyAdmitted(wl, wlCounts) {
		if workload.HasPendingPreemptionRetainedCount(wl) {
			klog.FromContext(ctx).V(3).Info("Deferring scale-up probe while a partial-preemption request is pending", "workload", klog.KObj(wl))
			return wl, true, nil
		}
		if held, err := r.holdRejectedScaleUp(ctx, wl, jobPodSetsCounts, records); held || err != nil {
			return wl, true, err
		}
		// The workload was partially admitted, create the full scale up probe
		return nil, true, nil
	}

	return wl, true, nil
}

// evictedSliceOwningPods returns the first evicted slice that still holds quota, since it
// can own running Pods, skipping slices already replaced by an admitted slice and
// replacements evicted before admission whose predecessor is kept: those never owned
// a Pod, and returning them would stop the running job.
func evictedSliceOwningPods(workloads []kueue.Workload) *kueue.Workload {
	chain := newSliceChain(workloads)
	for i := range workloads {
		wl := &workloads[i]
		if !workload.IsEvicted(wl) || !workload.HasQuotaReservation(wl) || chain.keptPredecessorOf(wl) != nil {
			continue
		}
		if !chain.supersededIn(wl) {
			return wl
		}
	}
	return nil
}

// resizeExistingSlice updates the slice in place if unadmitted or scaled down, keeps it
// while a partial-preemption reclaim is pending, and otherwise returns nil to create a new slice.
func (r *Manager) resizeExistingSlice(
	ctx context.Context,
	wl *kueue.Workload,
	wlCounts, jobCounts workload.PodSetsCounts,
	records []kueue.Workload,
) (*kueue.Workload, error) {
	// Allow updating the existing slice if:
	// a. It hasn't been admitted (no quota reserved), or
	// b. It's a scale-down event.
	if !workload.HasQuotaReservation(wl) || ScaledDown(wlCounts, jobCounts) {
		workload.ApplyPodSetCounts(wl, jobCounts)
		if err := r.Client.Update(ctx, wl); err != nil {
			return nil, fmt.Errorf("failed to update workload's pod set counts: %w", err)
		}
		return wl, nil
	}

	// Scale-up on an admitted workload. A pending partial-preemption reclaim target means a
	// preemptor already asked this workload to scale down; keep the current slice until the
	// reclaim completes instead of creating a larger one.
	if workload.HasPendingPreemptionRetainedCount(wl) {
		klog.FromContext(ctx).V(3).Info("Deferring workload slice scale-up while a partial-preemption reclaim target is still pending", "workload", klog.KObj(wl))
		return wl, nil
	}

	if held, err := r.holdRejectedScaleUp(ctx, wl, jobCounts, records); held || err != nil {
		return wl, err
	}

	// Scale-up on an admitted workload -> create a new slice.
	return nil, nil
}

// holdRejectedScaleUp reports whether records hold a rejected scale-up of wl to
// jobCounts (see RejectedScaleUpOf), in which case wl is kept as it is. A
// replacement for an unchanged job reuses the record's name, so the record's
// resource-in-use finalizer is removed: deleting it then completes at once and
// the delete event makes the job reconciler create the replacement.
func (r *Manager) holdRejectedScaleUp(ctx context.Context, wl *kueue.Workload, jobCounts workload.PodSetsCounts, records []kueue.Workload) (bool, error) {
	rejected := RejectedScaleUpOf(wl, jobCounts, records)
	if rejected == nil {
		return false, nil
	}
	klog.FromContext(ctx).V(3).Info("Not recreating a rejected scale-up replacement", "workload", klog.KObj(wl), "rejected", klog.KObj(rejected), "counts", formatPodSetCounts(jobCounts))
	if err := workload.RemoveFinalizer(ctx, r.Client, rejected); client.IgnoreNotFound(err) != nil {
		return true, fmt.Errorf("removing the finalizer of the rejected scale-up replacement: %w", err)
	}
	return true, nil
}

// releaseRetryingReplacementQuota completes the eviction of a replacement that
// was evicted before it was admitted and is still active. The job reconciler
// does this after stopping the job, which must not happen here. The workload
// controller requeues the replacement once its backoff ends.
func (r *Manager) releaseRetryingReplacementQuota(ctx context.Context, wl *kueue.Workload) error {
	evCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
	if !workload.HasQuotaReservation(wl) || evCond == nil || evCond.Status != metav1.ConditionTrue {
		return nil
	}
	klog.FromContext(ctx).V(3).Info("Releasing the quota reservation of a scale-up replacement evicted before admission", "workload", klog.KObj(wl))
	return workloadpatching.PatchAdmissionStatus(ctx, r.Client, wl, r.Clock, func(wl *kueue.Workload) (bool, error) {
		return workload.ReleaseQuotaAfterEviction(wl, evCond, workload.IsRequeuedOnEviction(evCond.Reason), r.Clock.Now()), nil
	})
}

// reportScaleUpRejected records the ScaleUpRejected event on the job object and
// increments the rejected scale-ups metric for the replacement's ClusterQueue.
func (r *Manager) reportScaleUpRejected(jobObject client.Object, replacement *kueue.Workload) {
	if r.Recorder != nil {
		counts := formatPodSetCounts(workload.ExtractPodSetCountsFromWorkload(replacement))
		r.Recorder.Eventf(jobObject, nil, corev1.EventTypeWarning, ScaleUpRejectedEventReason, "ScaleUpRejected",
			"Scale-up to %s was rejected before admission (workload %s); "+
				"the admitted slice is kept and the same size is not retried while that workload exists",
			counts, klog.KObj(replacement))
	}
	if replacement.Status.Admission != nil {
		cq := replacement.Status.Admission.ClusterQueue
		metrics.ReportWorkloadSliceScaleUpRejected(cq, r.CustomLabels.CQGet(cq), r.RoleTracker)
	}
}

// isPartiallyAdmitted reports whether wl is admitted with fewer Pods than it requests in some pod set.
func isPartiallyAdmitted(wl *kueue.Workload, counts workload.PodSetsCounts) bool {
	return workload.IsAdmitted(wl) &&
		slices.ContainsFunc(wl.Status.Admission.PodSetAssignments, func(psa kueue.PodSetAssignment) bool { return counts[psa.Name] > *psa.Count })
}
