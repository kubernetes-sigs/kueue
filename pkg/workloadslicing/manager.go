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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconsts "sigs.k8s.io/kueue/pkg/controller/constants"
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

	// Scale-up on an admitted workload -> create a new slice.
	return nil, nil
}

// isPartiallyAdmitted reports whether wl is admitted with fewer Pods than it requests in some pod set.
func isPartiallyAdmitted(wl *kueue.Workload, counts workload.PodSetsCounts) bool {
	return workload.IsAdmitted(wl) &&
		slices.ContainsFunc(wl.Status.Admission.PodSetAssignments, func(psa kueue.PodSetAssignment) bool { return counts[psa.Name] > *psa.Count })
}

// FinishReplacedWorkloadSlices finishes predecessors referenced by status.replaces
// only if they are present in the workloads argument. Referenced workloads absent
// from the argument are not finished to avoid finishing a slice with the same name
// that does not belong to this job. The caller is responsible for supplying
// workload slices belonging to the job being reconciled.
func (r *Manager) FinishReplacedWorkloadSlices(ctx context.Context, workloads []kueue.Workload) error {
	byName := make(map[types.NamespacedName]*kueue.Workload, len(workloads))
	for i := range workloads {
		wl := &workloads[i]
		byName[client.ObjectKeyFromObject(wl)] = wl
	}
	for i := range workloads {
		newSlice := &workloads[i]
		replaces := newSlice.Status.Replaces
		if replaces == nil || replaces.Name == newSlice.Name {
			continue
		}
		oldSlice := byName[types.NamespacedName{Namespace: newSlice.Namespace, Name: replaces.Name}]
		if oldSlice == nil {
			// Only finish predecessors in the supplied slice workloads. Do not fetch a
			// missing predecessor by name: it may have been deleted and an unrelated
			// Workload may now have the same name.
			continue
		}
		if workload.IsFinished(oldSlice) {
			continue
		}
		message := fmt.Sprintf("Replaced to accommodate a workload (UID: %s, JobUID: %s) due to workload slice aggregation", newSlice.UID, newSlice.Labels[controllerconsts.JobUIDLabel])
		if err := workload.Finish(ctx, r.Client, oldSlice, kueue.WorkloadSliceReplaced, message, r.Clock); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("finishing replaced workload slice: %w", err)
		}
		r.Recorder.Eventf(oldSlice, nil, corev1.EventTypeNormal, kueue.WorkloadSliceReplaced, "Replaced", message)
		if oldSlice.Status.Admission != nil {
			cq := oldSlice.Status.Admission.ClusterQueue
			metrics.ReportReplacedWorkloadSlices(cq, r.CustomLabels.CQGet(cq), r.RoleTracker)
		}
	}
	return nil
}
