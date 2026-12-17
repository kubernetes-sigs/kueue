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

package patching

import (
	"context"
	"fmt"
	"maps"
	"slices"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
)

var (
	admissionManagedConditions = []string{
		kueue.WorkloadQuotaReserved,
		kueue.WorkloadBlockedOnPreemptionGates,
		kueue.WorkloadEvicted,
		kueue.WorkloadAdmitted,
		kueue.WorkloadPreempted,
		kueue.WorkloadPartiallyPreempted,
		kueue.WorkloadRequeued,
		kueue.WorkloadDeactivationTarget,
		kueue.WorkloadFinished,
		kueue.WorkloadPodsReady,
	}
)

// baseSSAWorkload creates a new object based on the input workload that
// only contains the fields necessary to identify the original object.
// The object can be used in as a base for Server-Side-Apply.
func baseSSAWorkload(w *kueue.Workload, strict bool) *kueue.Workload {
	wlCopy := &kueue.Workload{
		UID:         w.UID,
		Name:        w.Name,
		Namespace:   w.Namespace,
		Generation:  w.Generation, // Produce a conflict if there was a change in the spec.
		Annotations: maps.Clone(w.Annotations),
		Labels:      maps.Clone(w.Labels),
		TypeMeta:    w.TypeMeta,
	}
	if wlCopy.APIVersion == "" {
		wlCopy.APIVersion = kueue.SchemeGroupVersion.String()
	}
	if wlCopy.Kind == "" {
		wlCopy.Kind = "Workload"
	}
	if strict {
		wlCopy.ResourceVersion = w.ResourceVersion
	}
	return wlCopy
}

// SetAdmissionCheckState - adds or updates newCheck in the provided checks list.
func SetAdmissionCheckState(checks *[]kueue.AdmissionCheckState, newCheck kueue.AdmissionCheckState, clock clock.Clock) bool {
	if checks == nil {
		return false
	}
	existingCondition := admissioncheck.FindAdmissionCheck(*checks, newCheck.Name)
	if existingCondition == nil {
		if newCheck.LastTransitionTime.IsZero() {
			newCheck.LastTransitionTime = metav1.NewTime(clock.Now())
		}
		*checks = append(*checks, newCheck)
		return true
	}

	if existingCondition.State != newCheck.State {
		existingCondition.State = newCheck.State
		if !newCheck.LastTransitionTime.IsZero() {
			existingCondition.LastTransitionTime = newCheck.LastTransitionTime
		} else {
			existingCondition.LastTransitionTime = metav1.NewTime(clock.Now())
		}
	}
	existingCondition.Message = newCheck.Message
	existingCondition.PodSetUpdates = newCheck.PodSetUpdates
	existingCondition.RequeueAfterSeconds = newCheck.RequeueAfterSeconds
	return true
}

// admissionStatusPatch creates a new object based on the input workload that contains
// the admission and related conditions. The object can be used in Server-Side-Apply.
// If strict is true, resourceVersion will be part of the patch.
func admissionStatusPatch(w *kueue.Workload, wlCopy *kueue.Workload) {
	wlCopy.Status.Admission = w.Status.Admission.DeepCopy()
	// Only include RequeueState in the patch if it has meaningful content.
	if w.Status.RequeueState != nil && (w.Status.RequeueState.Count != nil || w.Status.RequeueState.RequeueAt != nil) {
		wlCopy.Status.RequeueState = w.Status.RequeueState.DeepCopy()
	}
	if wlCopy.Status.Admission != nil {
		// Clear ResourceRequests; Assignment.PodSetAssignment[].ResourceUsage supercedes it
		wlCopy.Status.ResourceRequests = []kueue.PodSetRequest{}
	} else {
		for _, rr := range w.Status.ResourceRequests {
			wlCopy.Status.ResourceRequests = append(wlCopy.Status.ResourceRequests, *rr.DeepCopy())
		}
	}
	for _, conditionName := range admissionManagedConditions {
		if existing := apimeta.FindStatusCondition(w.Status.Conditions, conditionName); existing != nil {
			wlCopy.Status.Conditions = append(wlCopy.Status.Conditions, *existing.DeepCopy())
		}
	}
	wlCopy.Status.AccumulatedPastExecutionTimeSeconds = w.Status.AccumulatedPastExecutionTimeSeconds
	if w.Status.SchedulingStats != nil {
		if wlCopy.Status.SchedulingStats == nil {
			wlCopy.Status.SchedulingStats = &kueue.SchedulingStats{}
		}
		wlCopy.Status.SchedulingStats.Evictions = append(wlCopy.Status.SchedulingStats.Evictions, w.Status.SchedulingStats.Evictions...)
	}
	wlCopy.Status.ClusterName = w.Status.ClusterName
	wlCopy.Status.NominatedClusterNames = w.Status.NominatedClusterNames
	wlCopy.Status.UnhealthyNodes = w.Status.UnhealthyNodes
	wlCopy.Status.PreemptionGates = w.Status.PreemptionGates
}

func admissionChecksStatusPatch(w *kueue.Workload, wlCopy *kueue.Workload, c clock.Clock) {
	if wlCopy.Status.AdmissionChecks == nil && w.Status.AdmissionChecks != nil {
		wlCopy.Status.AdmissionChecks = make([]kueue.AdmissionCheckState, 0)
	}
	for _, ac := range w.Status.AdmissionChecks {
		SetAdmissionCheckState(&wlCopy.Status.AdmissionChecks, ac, c)
	}
}

func prepareWorkloadPatch(w *kueue.Workload, strict bool, clk clock.Clock) *kueue.Workload {
	wlCopy := baseSSAWorkload(w, strict)
	admissionStatusPatch(w, wlCopy)
	admissionChecksStatusPatch(w, wlCopy, clk)
	return wlCopy
}

type UpdateFunc func(*kueue.Workload) (bool, error)

// PatchStatusOption defines a functional option for customizing PatchStatusOptions.
// It follows the functional options pattern, allowing callers to configure
// patch behavior at call sites without directly manipulating PatchStatusOptions.
type PatchStatusOption func(*patchStatusOptions)

// patchStatusOptions contains configuration parameters that control how patches
// are generated and applied.
//
// Fields:
//   - StrictPatch: Controls whether ResourceVersion should always be cleared
//     from the "original" object to ensure its inclusion in the generated
//     patch. Defaults to true. Setting StrictPatch=false preserves the current
//     ResourceVersion.
//   - StrictApply: When using Patch Apply, controls whether ResourceVersion should always be cleared
//     from the "original" object to ensure its inclusion in the generated
//     patch. Defaults to true. Setting StrictApply=false preserves the current
//     ResourceVersion.
//
// Typically, patchStatusOptions are constructed via default options and
// modified using PatchStatusOption functions (e.g., WithLooseOnApply).
type patchStatusOptions struct {
	StrictPatch             bool
	StrictApply             bool
	RetryOnConflictForPatch bool
	ForceApply              bool
	ClearPodSetUpdates      []kueue.AdmissionCheckReference
}

// defaultPatchStatusOptions returns a new patchStatusOptions instance configured with default settings.
//
// By default, StrictPatch and StrictApply is set to true, meaning ResourceVersion is cleared
// from the original object so it will always be included in the generated
// patch. This ensures stricter version handling during patch application.
func defaultPatchStatusOptions() *patchStatusOptions {
	return &patchStatusOptions{
		StrictPatch: true, // default is strict
		StrictApply: true, // default is strict
	}
}

// WithLooseOnApply returns a PatchStatusOption that resets the StrictApply field on patchStatusOptions.
//
// When using Patch Apply, setting StrictApply to false enforces looser
// version handling only for Patch Apply.
// This is useful when the update function already handles version conflicts
// and we want to avoid additional conflicts during Patch Apply.
//
// Example:
//
//	err := PatchAdmissionStatus(ctx, c, w, clk, func(wl *kueue.Workload) (bool, error) {
//	    return updateFn(wl), nil
//	}, WithLooseOnApply()) // disables strict mode for Patch Apply
func WithLooseOnApply() PatchStatusOption {
	return func(o *patchStatusOptions) {
		o.StrictApply = false
	}
}

// WithStrictApply sets StrictApply, so Patch Apply sends the workload's resourceVersion and fails with Conflict on a newer object.
// It is the default, but lets callers state that intent explicitly.
func WithStrictApply() PatchStatusOption {
	return func(o *patchStatusOptions) {
		o.StrictApply = true
	}
}

// WithStrictPatch sets StrictPatch, so a merge patch sends the workload's resourceVersion and fails with Conflict on a newer object.
// It is the default, but lets callers state that intent explicitly.
func WithStrictPatch() PatchStatusOption {
	return func(o *patchStatusOptions) {
		o.StrictPatch = true
	}
}

// WithRetryOnConflict configures patchStatusOptions to enable retry logic on conflicts.
// Note: This only works with merge patches.
func WithRetryOnConflict() PatchStatusOption {
	return func(o *patchStatusOptions) {
		o.RetryOnConflictForPatch = true
	}
}

// WithForceApply is a PatchStatusOption that forces the use of the apply patch.
func WithForceApply() PatchStatusOption {
	return func(o *patchStatusOptions) {
		o.ForceApply = true
	}
}

// WithClearPodSetUpdatesOnApply explicitly clears PodSetUpdates for the listed
// checks when the apply patch omits an empty list. Merge patches are unchanged.
func WithClearPodSetUpdatesOnApply(checks ...kueue.AdmissionCheckReference) PatchStatusOption {
	return func(o *patchStatusOptions) {
		o.ClearPodSetUpdates = append(o.ClearPodSetUpdates, checks...)
	}
}

func convertPatchStatusOptions(options []PatchStatusOption) *patchStatusOptions {
	opts := defaultPatchStatusOptions()
	for _, opt := range options {
		opt(opts)
	}
	return opts
}

// applyWorkloadStatus applies the status carried by wlPatch with Server-Side Apply and refreshes
// wl with the object returned by the API server. That response is decoded on top of wlPatch, so
// that fields the API server leaves out keep the value the update function set.
func applyWorkloadStatus(ctx context.Context, c client.Client, wlPatch, wl *kueue.Workload, owner client.FieldOwner, clearUpdates []kueue.AdmissionCheckReference) error {
	request, err := json.Marshal(wlPatch)
	if err != nil {
		return fmt.Errorf("failed to marshal workload status: %w", err)
	}
	wlPatchContent := &unstructured.Unstructured{}
	if err := json.Unmarshal(request, wlPatchContent); err != nil {
		return fmt.Errorf("failed to unmarshal workload status: %w", err)
	}
	if len(clearUpdates) > 0 {
		// An omitted field remains in the API server if another manager still
		// owns it. Emit an empty list only for checks explicitly being cleared.
		checks, found, err := unstructured.NestedSlice(wlPatchContent.Object, "status", "admissionChecks")
		if err != nil {
			return err
		}
		changed := false
		for _, rawCheck := range checks {
			check, ok := rawCheck.(map[string]any)
			if !ok {
				continue
			}
			name, _ := check["name"].(string)
			if _, hasUpdates := check["podSetUpdates"]; !hasUpdates && slices.Contains(clearUpdates, kueue.AdmissionCheckReference(name)) {
				check["podSetUpdates"] = []any{}
				changed = true
			}
		}
		if found && changed {
			if err := unstructured.SetNestedSlice(wlPatchContent.Object, checks, "status", "admissionChecks"); err != nil {
				return err
			}
		}
	}
	if err := c.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(wlPatchContent), owner, client.ForceOwnership); err != nil {
		return err
	}
	response, err := json.Marshal(wlPatchContent.Object)
	if err != nil {
		return fmt.Errorf("failed to marshal applied workload: %w", err)
	}
	if err := json.Unmarshal(response, wlPatch); err != nil {
		return fmt.Errorf("failed to decode applied workload: %w", err)
	}
	wlPatch.DeepCopyInto(wl)
	return nil
}

// patchStatus updates the status of a workload.
// If the WorkloadRequestUseMergePatch feature is enabled, it uses a Merge Patch with update function.
// Otherwise, it runs the update function and, if updated, applies the SSA Patch status.
func patchStatus(ctx context.Context, c client.Client, wl *kueue.Workload, owner client.FieldOwner, update UpdateFunc, opts *patchStatusOptions) error {
	wlCopy := wl.DeepCopy()
	if !opts.ForceApply && features.Enabled(features.WorkloadRequestUseMergePatch) {
		patchOptions := make([]clientutil.PatchOption, 0, 2)
		if !opts.StrictPatch {
			patchOptions = append(patchOptions, clientutil.WithLoose())
		}
		if opts.RetryOnConflictForPatch {
			patchOptions = append(patchOptions, clientutil.WithRetryOnConflict())
		}
		err := clientutil.PatchStatus(ctx, c, wlCopy, func() (bool, error) {
			return update(wlCopy)
		}, patchOptions...)
		if err != nil {
			return err
		}
		wlCopy.DeepCopyInto(wl)
		return nil
	}
	if updated, err := update(wlCopy); err != nil || !updated {
		return err
	}
	return applyWorkloadStatus(ctx, c, wlCopy, wl, owner, opts.ClearPodSetUpdates)
}

func PatchStatus(ctx context.Context, c client.Client, wl *kueue.Workload, owner client.FieldOwner, update UpdateFunc, options ...PatchStatusOption) error {
	opts := convertPatchStatusOptions(options)
	return patchStatus(ctx, c, wl, owner, func(wl *kueue.Workload) (bool, error) {
		if opts.ForceApply || !features.Enabled(features.WorkloadRequestUseMergePatch) {
			wlPatch := baseSSAWorkload(wl, opts.StrictApply)
			wlPatch.DeepCopyInto(wl)
		}
		return update(wl)
	}, opts)
}

func PatchAdmissionStatus(ctx context.Context, c client.Client, wl *kueue.Workload, clk clock.Clock, update UpdateFunc, options ...PatchStatusOption) error {
	opts := convertPatchStatusOptions(options)
	return patchStatus(ctx, c, wl, constants.AdmissionName, func(wl *kueue.Workload) (bool, error) {
		if updated, err := update(wl); err != nil || !updated {
			return updated, err
		}
		if opts.ForceApply || !features.Enabled(features.WorkloadRequestUseMergePatch) {
			wlPatch := prepareWorkloadPatch(wl, opts.StrictApply, clk)
			wlPatch.DeepCopyInto(wl)
		}
		return true, nil
	}, opts)
}

func PriorityClassName(wl *kueue.Workload) string {
	if wl.Spec.PriorityClassRef != nil {
		return wl.Spec.PriorityClassRef.Name
	}
	return ""
}

func ReasonWithCause(reason, underlyingCause string) string {
	return fmt.Sprintf("%sDueTo%s", reason, underlyingCause)
}
