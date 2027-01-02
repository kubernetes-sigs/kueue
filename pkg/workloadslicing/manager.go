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
	ctrl "sigs.k8s.io/controller-runtime"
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

// Decision holds the outcome of evaluating a job's workload slices without
// performing any API writes.
type Decision struct {
	// Compatible is false when the job's PodSet keys do not match the selected
	// slice, indicating the caller should fall back to the regular matching path
	// after applying any planned cleanup.
	Compatible bool
	// Selected is the workload slice for the caller to use, or nil when a new
	// workload slice should be created.
	Selected *kueue.Workload
	// Retained is the live, non-evicted quota-reserved slice kept by this
	// decision, if any. It may equal Selected (when a single quota-reserved
	// slice is selected) or differ from Selected (when a pending replacement is
	// selected or a new slice is to be created to replace Retained).
	Retained *kueue.Workload
	// UpdatedPodSetCounts is non-nil when Selected's PodSet counts should be
	// updated in place to match the job.
	UpdatedPodSetCounts workload.PodSetsCounts
	// ToDelete lists withdrawn pending replacement slices to delete.
	ToDelete []*kueue.Workload
	// ToFinish lists superseded, out-of-sync, or evicted slices to mark Finished.
	ToFinish []SliceFinish
}

// Plan evaluates the job's workload slices and returns a single Decision
// describing the selected slice, any retained quota-reserved slice, and the
// writes needed, without mutating the cluster.
func (r *Manager) Plan(
	ctx context.Context,
	jobPodSets []kueue.PodSet,
	jobObject client.Object,
	jobObjectGVK schema.GroupVersionKind,
) (*Decision, error) {
	jobPodSetsCounts := workload.ExtractPodSetCounts(jobPodSets)

	workloads, err := FindNotFinishedWorkloads(ctx, r.Client, jobObject, jobObjectGVK)
	if err != nil {
		return nil, fmt.Errorf("failed to find active workload slices: %w", err)
	}

	if wl := evictedSliceOwningPods(workloads); wl != nil {
		return &Decision{
			Compatible: true,
			Selected:   wl,
			Retained:   latestActiveWorkload(workloads),
		}, nil
	}

	var (
		wl       *kueue.Workload
		retained *kueue.Workload
		toDelete []*kueue.Workload
		toFinish []SliceFinish
	)
	switch len(workloads) {
	case 0:
		// No existing slices found — new slice should be created.
		return &Decision{Compatible: true}, nil
	case 1:
		wl = &workloads[0]
		retained = latestActiveWorkload(workloads)
	default:
		norm := classifyActiveSlices(ctx, workloads)
		wl = norm.selected
		retained = norm.retained
		toDelete = norm.toDelete
		toFinish = norm.toFinish
		if wl == nil {
			return &Decision{
				Compatible: true,
				Retained:   retained,
				ToDelete:   toDelete,
				ToFinish:   toFinish,
			}, nil
		}
	}

	wlCounts := workload.ExtractPodSetCountsFromWorkload(wl)

	if !jobPodSetsCounts.HasSamePodSetKeys(wlCounts) {
		return &Decision{
			Compatible: false,
			ToDelete:   toDelete,
			ToFinish:   toFinish,
		}, nil
	}
	if !jobPodSetsCounts.EqualTo(wlCounts) {
		selected, updatedCounts := planResizeExistingSlice(ctx, wl, wlCounts, jobPodSetsCounts)
		return &Decision{
			Compatible:          true,
			Selected:            selected,
			Retained:            retained,
			UpdatedPodSetCounts: updatedCounts,
			ToDelete:            toDelete,
			ToFinish:            toFinish,
		}, nil
	}
	// With several slices, normalization first finishes the slices the
	// selected one replaced. A partially admitted slice gets its scale-up probe
	// on the next reconcile, when it is the only slice left.
	if len(workloads) == 1 && isPartiallyAdmitted(wl, wlCounts) {
		if workload.HasPendingPreemptionRetainedCount(wl) {
			klog.FromContext(ctx).V(3).Info("Deferring scale-up probe while a partial-preemption request is pending", "workload", klog.KObj(wl))
			return &Decision{
				Compatible: true,
				Selected:   wl,
				Retained:   retained,
			}, nil
		}
		// The workload was partially admitted, create the full scale up probe
		return &Decision{
			Compatible: true,
			Retained:   retained,
		}, nil
	}

	return &Decision{
		Compatible: true,
		Selected:   wl,
		Retained:   retained,
		ToDelete:   toDelete,
		ToFinish:   toFinish,
	}, nil
}

// ApplyCleanup deletes withdrawn replacement slices and finishes superseded,
// out-of-sync, or evicted slices recorded in d.
func (r *Manager) ApplyCleanup(ctx context.Context, d *Decision) error {
	log := ctrl.LoggerFrom(ctx)
	for _, wl := range d.ToDelete {
		log.V(2).Info("Deleting withdrawn scale-up replacement", "workload", workload.Key(wl))
		if _, err := workload.Delete(ctx, r.Client, wl); err != nil {
			return err
		}
	}
	for _, item := range d.ToFinish {
		if err := workload.Finish(ctx, r.Client, item.Workload, item.Reason, item.Message, r.Clock); err != nil {
			return err
		}
		log.V(3).Info("Finished workload slice", "workload", klog.KObj(item.Workload), "reason", item.Reason)
	}
	return nil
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

// planResizeExistingSlice decides whether to update wl's counts in place (when unadmitted
// or scaled down), keep it while a partial-preemption reclaim is pending, or return nil
// so the caller creates a new slice.
func planResizeExistingSlice(
	ctx context.Context,
	wl *kueue.Workload,
	wlCounts, jobCounts workload.PodSetsCounts,
) (*kueue.Workload, workload.PodSetsCounts) {
	// Allow updating the existing slice if:
	// a. It hasn't been admitted (no quota reserved), or
	// b. It's a scale-down event.
	if !workload.HasQuotaReservation(wl) || ScaledDown(wlCounts, jobCounts) {
		return wl, jobCounts
	}

	// Scale-up on an admitted workload. A pending partial-preemption reclaim target means a
	// preemptor already asked this workload to scale down; keep the current slice until the
	// reclaim completes instead of creating a larger one.
	if workload.HasPendingPreemptionRetainedCount(wl) {
		klog.FromContext(ctx).V(3).Info("Deferring workload slice scale-up while a partial-preemption reclaim target is still pending", "workload", klog.KObj(wl))
		return wl, nil
	}

	// Scale-up on an admitted workload -> create a new slice.
	return nil, nil
}

// isPartiallyAdmitted reports whether wl is admitted with fewer Pods than it requests in some pod set.
func isPartiallyAdmitted(wl *kueue.Workload, counts workload.PodSetsCounts) bool {
	return workload.IsAdmitted(wl) &&
		slices.ContainsFunc(wl.Status.Admission.PodSetAssignments, func(psa kueue.PodSetAssignment) bool { return counts[psa.Name] > *psa.Count })
}
