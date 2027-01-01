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

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/workload"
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

	workloads, err := FindNotFinishedWorkloads(ctx, r.Client, jobObject, jobObjectGVK)
	if err != nil {
		return nil, true, fmt.Errorf("failed to find active workload slices: %w", err)
	}

	workloads, err = dropCancelledProbes(ctx, r.Client, workloads)
	if err != nil {
		return nil, true, err
	}

	// dropCancelledProbes runs first, because a probe that is already being deleted is still a pending replacement.
	// This call would otherwise delete it again and drop it, so its finalizer would stay while the slice stays deactivated.
	if workloads, err = deleteReplacementsOfDeactivatedSlices(ctx, r.Client, workloads); err != nil {
		return nil, true, err
	}

	if wl := evictedSliceOwningPods(workloads); wl != nil {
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
		if wl, err = normalizeActiveSlices(ctx, r.Client, r.Clock, workloads); err != nil || wl == nil {
			return nil, true, err
		}
	}

	wlCounts := workload.ExtractPodSetCountsFromWorkload(wl)

	if !jobPodSetsCounts.HasSamePodSetKeys(wlCounts) {
		return nil, false, nil
	}
	if !jobPodSetsCounts.EqualTo(wlCounts) {
		wl, err = r.resizeExistingSlice(ctx, wl, wlCounts, jobPodSetsCounts)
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
		if !workload.IsActive(wl) {
			// A deactivated slice is not scaled up until it is reactivated.
			return wl, true, nil
		}
		// The workload was partially admitted, create the full scale up probe
		return nil, true, nil
	}

	return wl, true, nil
}

// evictedSliceOwningPods returns the first evicted slice that still holds quota, since it
// can own running Pods, skipping slices already replaced by an admitted slice.
func evictedSliceOwningPods(workloads []kueue.Workload) *kueue.Workload {
	for i := range workloads {
		wl := &workloads[i]
		if !workload.IsEvicted(wl) || !workload.HasQuotaReservation(wl) {
			continue
		}
		replaced := slices.ContainsFunc(workloads, func(candidate kueue.Workload) bool {
			key := ReplacementForKey(&candidate)
			return key != nil && *key == workload.Key(wl) && workload.IsAdmitted(&candidate) && !workload.IsEvicted(&candidate)
		})
		if !replaced {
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

	if !workload.IsActive(wl) {
		// A deactivated slice is not scaled up until it is reactivated.
		return wl, nil
	}

	// Scale-up on an admitted workload -> create a new slice.
	return nil, nil
}

// deleteReplacementsOfDeactivatedSlices deletes the pending scale-up replacements of deactivated slices and returns the other workloads.
// Left in the queue, such a replacement could be admitted into the quota that the deactivated slice releases, and replace that slice.
// The deactivated slice stays the job's workload, so reactivating it requeues the job.
// A replacement that already reserved quota is kept.
// The deletion is conditioned on the listed copy, see deletePendingReplacement, so a reservation that lands after the list keeps the replacement.
// The deleted replacement keeps its finalizer until dropCancelledProbes removes it, on the reconcile that its deletion timestamp triggers.
// A Conflict means the replacement changed after the list, so the error is returned and the next reconcile decides from a fresh copy.
func deleteReplacementsOfDeactivatedSlices(ctx context.Context, clnt client.Client, workloads []kueue.Workload) ([]kueue.Workload, error) {
	remaining := make([]kueue.Workload, 0, len(workloads))
	for i := range workloads {
		wl := &workloads[i]
		if key := ReplacementForKey(wl); IsPendingReplacement(wl) && slices.ContainsFunc(workloads, func(candidate kueue.Workload) bool {
			return workload.Key(&candidate) == *key && !workload.IsActive(&candidate)
		}) {
			klog.FromContext(ctx).V(3).Info("Deleting the pending replacement of a deactivated workload slice", "workload", klog.KObj(wl), "replacementFor", *key)
			if err := deletePendingReplacement(ctx, clnt, wl); client.IgnoreNotFound(err) != nil {
				return nil, fmt.Errorf("failed to delete the pending replacement of a deactivated workload slice: %w", err)
			}
			continue
		}
		remaining = append(remaining, *wl)
	}
	return remaining, nil
}

// isPartiallyAdmitted reports whether wl is admitted with fewer Pods than it requests in some pod set.
func isPartiallyAdmitted(wl *kueue.Workload, counts workload.PodSetsCounts) bool {
	return workload.IsAdmitted(wl) &&
		slices.ContainsFunc(wl.Status.Admission.PodSetAssignments, func(psa kueue.PodSetAssignment) bool { return counts[psa.Name] > *psa.Count })
}

// dropCancelledProbes finishes the cancellation of pending scale-up probes and returns the other workloads.
// A pending probe that is already being deleted, by the job reconciler or by anyone else, has its finalizer removed.
// That finishes a deletion that deletePendingReplacement started with the finalizer kept.
// Such a probe is not returned, so the job never takes a probe that is being deleted as its workload.
func dropCancelledProbes(ctx context.Context, clnt client.Client, workloads []kueue.Workload) ([]kueue.Workload, error) {
	log := klog.FromContext(ctx)
	remaining := make([]kueue.Workload, 0, len(workloads))
	for i := range workloads {
		wl := &workloads[i]
		switch {
		case IsPendingReplacementBeingDeleted(wl):
			log.V(4).Info("Removing the finalizer of a deleted scale-up probe", "workload", klog.KObj(wl))
			if err := workload.RemoveFinalizer(ctx, clnt, wl); client.IgnoreNotFound(err) != nil {
				return nil, fmt.Errorf("failed to remove the finalizer of a deleted scale-up probe: %w", err)
			}
		default:
			remaining = append(remaining, *wl)
		}
	}
	return remaining, nil
}
