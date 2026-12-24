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

// Package workloadslicing contains definitions to support workload slicing functionality.
package workloadslicing

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	slicesutil "sigs.k8s.io/kueue/pkg/util/slices"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
)

// Workload slicing refers to a specialized Kueue feature designed to support workload scaling up.
// A workload slice represents a logical grouping of two workloads:
// the "old slice" (preemptible workload) and the "new slice" (preemptor workload).

// Workload slicing can be enabled for a specific integration job instance,
// provided that the integration supports workload slicing.
const (
	// EnabledAnnotationKey refers to the annotation key present on Job's that support
	// workload slicing.
	EnabledAnnotationKey = constants.ElasticJobAnnotation
	// EnabledAnnotationValue refers to the annotation value. To enable
	// workload slicing for a given job, we match both annotation key and value.
	EnabledAnnotationValue = "true"
)

// Enabled returns true if a provided job has slicing annotation indicator.
// Indicator matched on both annotation key and value.
func Enabled(object metav1.Object) bool {
	if object == nil {
		return false
	}
	return features.Enabled(features.ElasticJobsViaWorkloadSlices) && object.GetAnnotations()[EnabledAnnotationKey] == EnabledAnnotationValue
}

// IsElasticWorkload returns true if ElasticJobsViaWorkloadSlices feature gate is enabled
// and the given Workload is marked as elastic (e.g., via annotations or other criteria).
func IsElasticWorkload(workload *kueue.Workload) bool {
	if workload == nil {
		return false
	}
	return Enabled(workload)
}

// IsEnabledForProvisioningRequests reports whether wl is an elastic workload
// and elastic ProvisioningRequest support is enabled. Both feature gates are
// required: the ProvisioningRequest gate depends on ElasticJobsViaWorkloadSlices.
func IsEnabledForProvisioningRequests(wl *kueue.Workload) bool {
	return features.Enabled(features.ElasticJobsViaWorkloadSlicesForProvisioningRequests) && IsElasticWorkload(wl)
}

const (
	// WorkloadSliceReplacementFor is the annotation key set on a new workload slice to indicate
	// the key of the workload slice it is intended to replace (i.e., the "old" slice being preempted).
	WorkloadSliceReplacementFor = constants.WorkloadSliceReplacementForAnnotation
)

// ReplacementForKey returns a value for workload "WorkloadSliceReplacementFor" annotation
func ReplacementForKey(wl *kueue.Workload) *workload.Reference {
	key, found := wl.GetAnnotations()[WorkloadSliceReplacementFor]
	if !found {
		return nil
	}
	return new(workload.Reference(key))
}

// SliceName returns the workload slice name for the given workload.
// This is the original workload name in the slice chain, used to identify pods
// across workload slice replacements. If the workload has the WorkloadSliceNameAnnotation,
// that value is returned; otherwise the workload's own name is returned.
func SliceName(wl *kueue.Workload) string {
	if sliceName, found := wl.Annotations[kueue.WorkloadSliceNameAnnotation]; found {
		return sliceName
	}
	return wl.Name
}

func FindActiveWorkload(ctx context.Context, c client.Client, key types.NamespacedName, excludeVariants bool) (*kueue.Workload, error) {
	wl := &kueue.Workload{}
	if err := c.Get(ctx, key, wl); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		wl = nil
	}
	// The slice index is only registered when elastic jobs are enabled.
	if !features.Enabled(features.ElasticJobsViaWorkloadSlices) ||
		(wl != nil && !IsElasticWorkload(wl)) {
		return wl, nil
	}
	if wl != nil {
		if sliceName, found := wl.Annotations[kueue.WorkloadSliceNameAnnotation]; found {
			key.Name = sliceName
		}
	}
	var opts []FindLatestAdmittedWorkloadSliceOption
	if excludeVariants {
		opts = append(opts, WithExcludedConcurrentAdmissionVariants())
	}
	active, err := FindLatestAdmittedWorkloadForSlice(ctx, c, key.Namespace, key.Name, opts...)
	if err != nil || active != nil {
		return active, err
	}
	return wl, nil
}

type findLatestAdmittedWorkloadSliceOptions struct {
	excludeVariants bool
	includeFinished bool
}

type FindLatestAdmittedWorkloadSliceOption func(*findLatestAdmittedWorkloadSliceOptions)

// WithExcludedConcurrentAdmissionVariants excludes child variant Workloads
// when selecting the latest admitted slice.
func WithExcludedConcurrentAdmissionVariants() FindLatestAdmittedWorkloadSliceOption {
	return func(opts *findLatestAdmittedWorkloadSliceOptions) {
		opts.excludeVariants = true
	}
}

// WithFinishedWorkloads includes admitted slices that were marked Finished.
func WithFinishedWorkloads() FindLatestAdmittedWorkloadSliceOption {
	return func(opts *findLatestAdmittedWorkloadSliceOptions) {
		opts.includeFinished = true
	}
}

func listMatchingWorkloadSlices(
	ctx context.Context,
	c client.Client,
	namespace, sliceName string,
	keep func(*kueue.Workload) bool,
) ([]kueue.Workload, error) {
	list := &kueue.WorkloadList{}
	if err := c.List(ctx, list, client.InNamespace(namespace),
		client.MatchingFields{indexer.WorkloadSliceNameKey: sliceName}); err != nil {
		return nil, err
	}
	return slicesutil.Pick(list.Items, keep), nil
}

func FindLatestAdmittedWorkloadForSlice(ctx context.Context, c client.Client, namespace, sliceName string, options ...FindLatestAdmittedWorkloadSliceOption) (*kueue.Workload, error) {
	opts := findLatestAdmittedWorkloadSliceOptions{}
	for _, option := range options {
		option(&opts)
	}
	wls, err := listMatchingWorkloadSlices(ctx, c, namespace, sliceName, func(wl *kueue.Workload) bool {
		return workload.IsAdmitted(wl) && (opts.includeFinished || !workload.IsFinished(wl)) && !workload.IsEvicted(wl) &&
			(!opts.excludeVariants || !features.Enabled(features.ConcurrentAdmission) || !concurrentadmission.IsVariant(wl))
	})
	if err != nil {
		return nil, err
	}
	var latestAdmittedWl *kueue.Workload
	for i := range wls {
		wl := &wls[i]
		if latestAdmittedWl == nil || wl.CreationTimestamp.After(latestAdmittedWl.CreationTimestamp.Time) ||
			(wl.CreationTimestamp.Equal(&latestAdmittedWl.CreationTimestamp) && cmp.Compare(wl.UID, latestAdmittedWl.UID) > 0) {
			latestAdmittedWl = wl
		}
	}
	return latestAdmittedWl, nil
}

// PreviousAdmittedSlice returns the latest admitted, non-evicted slice in wl's
// chain, or nil when there is none or it is wl itself. Finished (replaced)
// slices are included because their pods remain the running capacity baseline
// while a successor waits.
func PreviousAdmittedSlice(ctx context.Context, c client.Client, wl *kueue.Workload) (*kueue.Workload, error) {
	prev, err := FindLatestAdmittedWorkloadForSlice(ctx, c, wl.Namespace, SliceName(wl), WithFinishedWorkloads())
	if err != nil || prev == nil || prev.Name == wl.Name {
		return nil, err
	}
	return prev, nil
}

// PreviousAdmittedPodSetCounts returns the effective PodSet counts of the
// slice that PreviousAdmittedSlice returns, or nil when there is none.
// Counts are the granted counts capped by the count after reclaim, so a
// predecessor admitted for 3 with 1 pod reclaimed is a baseline of 2, the
// same way quota accounting sees it.
//
// This is the baseline an incremental scale-up (e.g. a ProvisioningRequest or
// a partial atomic scale-up) should subtract from wl's own counts.
func PreviousAdmittedPodSetCounts(ctx context.Context, c client.Client, wl *kueue.Workload) (workload.PodSetsCounts, error) {
	prev, err := PreviousAdmittedSlice(ctx, c, wl)
	if err != nil || prev == nil {
		return nil, err
	}
	return workload.ExtractGrantedPodSetCountsAfterReclaim(prev), nil
}

func sortAndFilterNotFinishedWorkloads(workloads []kueue.Workload) []kueue.Workload {
	workloads = slices.Clone(workloads)

	// Sort oldest-first; break same-second ties by UID for stable ordering.
	slices.SortFunc(workloads, func(a, b kueue.Workload) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return cmp.Compare(a.UID, b.UID)
	})

	// Filter out workloads with activated "Finished" condition.
	return slices.DeleteFunc(workloads, func(w kueue.Workload) bool {
		return workload.IsFinished(&w)
	})
}

// FindNotFinishedWorkloads returns a sorted list of workloads "owned by" the provided job object/gvk combination and
// without "Finished" condition with status = "True".
func FindNotFinishedWorkloads(ctx context.Context, clnt client.Client, jobObject client.Object, jobObjectGVK schema.GroupVersionKind) ([]kueue.Workload, error) {
	list := &kueue.WorkloadList{}
	if err := clnt.List(ctx, list, client.InNamespace(jobObject.GetNamespace()), indexer.OwnerReferenceIndexFieldMatcher(jobObjectGVK, jobObject.GetName())); err != nil {
		return nil, err
	}

	return sortAndFilterNotFinishedWorkloads(list.Items), nil
}

// FindLatestAdmittedWorkload returns the latest admitted slice in wl's chain,
// or nil if wl is nil or the chain has no admitted slice.
// excludeVariants lets scheduling observation select only Parent slices.
func FindLatestAdmittedWorkload(ctx context.Context, clnt client.Client, wl *kueue.Workload, excludeVariants bool) (*kueue.Workload, error) {
	if wl == nil {
		return nil, nil
	}
	var opts []FindLatestAdmittedWorkloadSliceOption
	if excludeVariants {
		opts = append(opts, WithExcludedConcurrentAdmissionVariants())
	}
	return FindLatestAdmittedWorkloadForSlice(ctx, clnt, wl.Namespace, SliceName(wl), opts...)
}

// FindLatestActiveWorkload returns the newest non-finished, non-evicted workload
// slice owned by the provided job object/gvk that holds a quota reservation, or
// nil if none qualifies. This is the chain's "active" slice: its granted PodSet
// counts define the admitted capacity.
//
// Eviction is two writes: the condition is set first, and the reservation is
// released after. A slice in between still reports a reservation while its
// capacity is on the way out, so it is not the one to measure against.
//
// Quota reservation alone does not mean every AdmissionCheck is Ready: callers
// that must not act before full admission (e.g. releasing an elastic scheduling
// gate) need an additional workload.IsAdmitted check on the result.
func FindLatestActiveWorkload(ctx context.Context, clnt client.Client, jobObject client.Object, jobObjectGVK schema.GroupVersionKind) (*kueue.Workload, error) {
	workloads, err := FindNotFinishedWorkloads(ctx, clnt, jobObject, jobObjectGVK)
	if err != nil {
		return nil, err
	}
	for i := range slices.Backward(workloads) {
		if workload.HasQuotaReservation(&workloads[i]) && !workload.IsEvicted(&workloads[i]) {
			return &workloads[i], nil
		}
	}
	return nil, nil
}

// ScaledDown returns true if the new pod sets represent a scale-down operation.
// This is determined by checking whether at least one new pod set has fewer replicas
// than its corresponding old pod set, and none of the old pod sets have fewer replicas
// than their corresponding new pod sets.
func ScaledDown(oldCounts, newCounts workload.PodSetsCounts) bool {
	return newCounts.HasFewerReplicasThan(oldCounts) && !oldCounts.HasFewerReplicasThan(newCounts)
}

// ScaledUp returns true if the given workload has the
// WorkloadSliceReplacementFor annotation, indicating that
// this workload is a scaled-up replacement for another.
func ScaledUp(workload *kueue.Workload) bool {
	return ReplacementForKey(workload) != nil
}

// FinishReplacedWorkloadSlices finds the workload slices that should have been
// replaced and finishes them.
func FinishReplacedWorkloadSlices(ctx context.Context, clnt client.Client, clk clock.Clock, wl *kueue.Workload) error {
	wls, err := listMatchingWorkloadSlices(ctx, clnt, wl.Namespace, SliceName(wl), func(candidate *kueue.Workload) bool {
		return !workload.IsFinished(candidate)
	})
	if err != nil {
		return fmt.Errorf("failed to find prebuilt workload slices: %w", err)
	}
	log := ctrl.LoggerFrom(ctx)
	replaced := sets.New[workload.Reference]()
	// A slice finished below passes its deactivation to every slice that replaces it, not only to those holding quota.
	// The scheduler can still admit a pending or evicted one, and the Job would then run on it.
	replacements := make(map[workload.Reference][]*kueue.Workload)
	for i := range wls {
		if key := replacementTarget(&wls[i]); key != nil {
			replaced.Insert(*key)
		}
		if key := ReplacementForKey(&wls[i]); key != nil {
			replacements[*key] = append(replacements[*key], &wls[i])
		}
	}
	err = copyDeactivationDownChains(ctx, clnt, wls, func(wl *kueue.Workload) []*kueue.Workload {
		if !replaced.Has(workload.Key(wl)) {
			return nil
		}
		return replacements[workload.Key(wl)]
	})
	if err != nil {
		return err
	}
	for i := range wls {
		predecessor := &wls[i]
		if !replaced.Has(workload.Key(predecessor)) {
			continue
		}
		if err := workload.Finish(ctx, clnt, predecessor, kueue.WorkloadSliceReplaced, "Replaced to accommodate a new workload slice", clk); err != nil {
			return err
		}
		log.V(3).Info("Finished workload slice that was not finished by the scheduler", "workload", klog.KObj(predecessor))
	}
	// The caller goes on with its own copy of wl, so it must see a deactivation copied to wl above.
	if i := slices.IndexFunc(wls, func(listed kueue.Workload) bool { return workload.Key(&listed) == workload.Key(wl) }); i >= 0 && !workload.IsActive(&wls[i]) {
		wl.Spec.Active = new(false)
	}
	return nil
}

// copyDeactivationDownChains calls copyDeactivation for each of workloads, before the caller finishes any of them.
// The workloads are not in chain order, so a single pass could finish a slice before the deactivation of the slice it replaces reaches it.
// A chain is no longer than the list, so as many passes carry a deactivation to the end of the chain.
func copyDeactivationDownChains(ctx context.Context, clnt client.Client, workloads []kueue.Workload, replacementsOf func(*kueue.Workload) []*kueue.Workload) error {
	for range workloads {
		for i := range workloads {
			if err := copyDeactivation(ctx, clnt, &workloads[i], replacementsOf(&workloads[i])...); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyDeactivation deactivates replacements if predecessor is deactivated, before the caller finishes predecessor.
// A replacement can reserve quota after predecessor was deactivated, and the finish makes it the Job's Workload.
// Without the copy, the Job would run on the replacement against the deactivation.
// The finish sends the resourceVersion of predecessor, so it fails if predecessor changed after it was read.
func copyDeactivation(ctx context.Context, clnt client.Client, predecessor *kueue.Workload, replacements ...*kueue.Workload) error {
	if workload.IsActive(predecessor) {
		return nil
	}
	for _, replacement := range replacements {
		if !workload.IsActive(replacement) {
			continue
		}
		if err := clientutil.Patch(ctx, clnt, replacement, func() (bool, error) {
			replacement.Spec.Active = new(false)
			return true, nil
		}); err != nil {
			return fmt.Errorf("failed to deactivate the replacement of a deactivated workload slice: %w", err)
		}
		ctrl.LoggerFrom(ctx).V(3).Info("Deactivated the replacement of a deactivated workload slice",
			"workload", klog.KObj(replacement), "replacementFor", klog.KObj(predecessor))
	}
	return nil
}

// replacementTarget returns the slice that wl replaced once wl holds quota,
// which is the state the scheduler leaves behind when finishing the
// predecessor failed. It matches the scheduler's quota-reservation boundary,
// not full admission.
func replacementTarget(wl *kueue.Workload) *workload.Reference {
	key := ReplacementForKey(wl)
	if key == nil || !workload.HasQuotaReservation(wl) || workload.IsEvicted(wl) || workload.IsFinished(wl) {
		return nil
	}
	return key
}

// normalizeActiveSlices enforces the workload slice invariant:
//   - One non-evicted admitted workload (latestWithQuotaReservation)
//   - At most one non-evicted pending replacement that directly replaces it
//   - When no non-evicted admitted workload exists, the newest non-evicted
//     workload is kept
//   - Evicted workloads are always finished (they hold quota that must be released)
func normalizeActiveSlices(
	ctx context.Context,
	clnt client.Client,
	clk clock.Clock,
	workloads []kueue.Workload,
) (*kueue.Workload, error) {
	log := ctrl.LoggerFrom(ctx)

	// Index replacements by the workload they replace. On duplicate claims
	// (race-created forks), prefer the admitted one.
	replacements := make(map[workload.Reference]*kueue.Workload)
	// A slice finished below passes its deactivation to every slice that replaces it, evicted ones included.
	// The fork kept below need not be the one indexed in replacements, and an evicted fork is requeued while active if its finish fails.
	forks := make(map[workload.Reference][]*kueue.Workload)
	for i := range workloads {
		wl := &workloads[i]
		if replKey := ReplacementForKey(wl); replKey != nil {
			forks[*replKey] = append(forks[*replKey], wl)
		}
		if replKey := ReplacementForKey(wl); replKey != nil && !workload.IsEvicted(wl) {
			if existing, ok := replacements[*replKey]; !ok || (!workload.HasQuotaReservation(existing) && workload.HasQuotaReservation(wl)) {
				replacements[*replKey] = wl
			}
		}
	}

	// Find the admitted workload at the head of the replacement chain: the one
	// whose replacement (if any) is not itself admitted.
	var latestWithQuotaReservation, pendingReplacement, latestNonEvicted *kueue.Workload
	for i := range workloads {
		wl := &workloads[i]
		if workload.IsEvicted(wl) {
			continue
		}
		// The input is already sorted oldest-first with a UID tie-break, so the
		// last one seen is the latest. Comparing timestamps here would keep the
		// first of two created in the same second instead.
		latestNonEvicted = wl
		if !workload.HasQuotaReservation(wl) {
			continue
		}
		// Skip if replaced by another admitted workload.
		if repl, ok := replacements[workload.Key(wl)]; ok && workload.HasQuotaReservation(repl) {
			continue
		}
		latestWithQuotaReservation = wl
	}

	if latestWithQuotaReservation != nil {
		if repl, ok := replacements[workload.Key(latestWithQuotaReservation)]; ok {
			if !workload.HasQuotaReservation(repl) {
				pendingReplacement = repl
			}
		}
	}

	// A partial-preemption request landing on the admitted slice after the
	// replacement was created makes that replacement stale: the scale-up it
	// represents should be retracted so reconcilePartialPreemption sees (and can
	// shrink) the slice that actually owns the excess Pods, instead of the
	// quota-less replacement.
	cancelPendingReplacement := pendingReplacement != nil &&
		latestWithQuotaReservation != nil &&
		workload.HasPendingPreemptionRetainedCount(latestWithQuotaReservation)

	log.V(4).Info("Classified workload slices",
		"total", len(workloads),
		"latestWithQuotaReservation", klog.KObj(latestWithQuotaReservation),
		"pendingReplacement", klog.KObj(pendingReplacement),
		"latestNonEvicted", klog.KObj(latestNonEvicted),
		"cancelPendingReplacement", cancelPendingReplacement)

	var selectedWorkload *kueue.Workload
	switch {
	case cancelPendingReplacement:
		selectedWorkload = latestWithQuotaReservation
	case pendingReplacement != nil:
		selectedWorkload = pendingReplacement
	case latestWithQuotaReservation != nil:
		selectedWorkload = latestWithQuotaReservation
	default:
		selectedWorkload = latestNonEvicted
	}

	// Only the slices finished below pass their deactivation on.
	err := copyDeactivationDownChains(ctx, clnt, workloads, func(wl *kueue.Workload) []*kueue.Workload {
		if wl == selectedWorkload || wl == latestWithQuotaReservation || (cancelPendingReplacement && wl == pendingReplacement) {
			return nil
		}
		return forks[workload.Key(wl)]
	})
	if err != nil {
		return nil, err
	}
	for i := range workloads {
		wl := &workloads[i]
		if wl == selectedWorkload || wl == latestWithQuotaReservation {
			continue
		}
		if cancelPendingReplacement && wl == pendingReplacement {
			log.V(2).Info("Deleting withdrawn scale-up replacement", "workload", workload.Key(wl))
			if _, err := workload.Delete(ctx, clnt, wl); err != nil {
				return nil, err
			}
			continue
		}
		reason, message := kueue.WorkloadFinishedReasonOutOfSync, "The workload slice is out of sync with its parent job"
		if _, replaced := replacements[workload.Key(wl)]; replaced {
			reason, message = kueue.WorkloadSliceReplaced, "Replaced to accommodate a new workload slice"
		}
		if err := workload.Finish(ctx, clnt, wl, reason, message, clk); err != nil {
			return nil, err
		}
		log.V(3).Info("Finished workload slice", "workload", klog.KObj(wl), "reason", reason)
	}

	return selectedWorkload, nil
}

// ReplacedWorkloadSlice returns the replacement workload slice for the given workload `wl`
// if it has been marked as replaced by another slice. This is determined using the
// `ReplacementForKey` annotation or metadata.
//
// It returns a slice containing the corresponding preemption.Target for the replacement,
// as well as a pointer to the replacement workload.Info object.
//
// Returns nil if:
// - The ElasticJobsViaWorkloadSlices feature gate is not enabled
// - The input workload or snapshot is nil
// - The workload has no replacement slice key
// - The referenced replacement workload is not found in the ClusterQueue snapshot
func ReplacedWorkloadSlice(wl *workload.Info, snap *schdcache.Snapshot) ([]*preemption.Target, *workload.Info) {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlices) || wl == nil || snap == nil {
		return nil, nil
	}

	sliceKey := ReplacementForKey(wl.Obj)
	if sliceKey == nil {
		return nil, nil
	}

	// Retrieve cluster queue.
	queue := snap.ClusterQueue(wl.ClusterQueue)
	if queue == nil {
		return nil, nil
	}

	replaced, found := queue.Workloads[*sliceKey]
	if !found {
		return nil, nil
	}

	if replaced.Obj.Namespace != wl.Obj.Namespace {
		return nil, nil
	}

	return []*preemption.Target{{WorkloadInfo: replaced}}, replaced
}

// IsReplaced returns true if the workload status contains active WorkloadFinish condition
// with WorkloadSliceReplaced reason.
func IsReplaced(status kueue.WorkloadStatus) bool {
	finishedCondition := apimeta.FindStatusCondition(status.Conditions, kueue.WorkloadFinished)
	return finishedCondition != nil && finishedCondition.Status == metav1.ConditionTrue &&
		finishedCondition.Reason == kueue.WorkloadSliceReplaced
}

// ReplacedSliceTarget finds the workload slice the preemptor replaces among
// targets. Unlike FindReplacedSliceTarget, it leaves targets untouched.
func ReplacedSliceTarget(preemptor *kueue.Workload, targets []*preemption.Target) *preemption.Target {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlices) {
		return nil
	}
	sliceKey := ReplacementForKey(preemptor)
	if sliceKey == nil {
		return nil
	}
	for _, target := range targets {
		if *sliceKey == workload.Key(target.WorkloadInfo.Obj) {
			return target
		}
	}
	return nil
}

// FindReplacedSliceTarget identifies and removes a preempted workload slice target from the given list of targets.
// The function checks if Elastic Jobs via Workload Slices feature is enabled and if so, attempts to find a matching
// workload slice in the target list for the provided preemptor. If a matching slice is found, it is removed from the list
// and returned alongside the original target list.
//
// This function performs the following:
// 1. It checks if the feature `ElasticJobsViaWorkloadSlices` is enabled. If not, it returns the target list unchanged with `nil` as the second return value.
// 2. It generates a replacement key for the preemptor workload slice. If no replacement key is found, it returns the original target list unchanged with `nil`.
// 3. It iterates over the list of preemption targets, looking for a target that matches the replacement key.
// 4. If a matching target is found, it removes it from the list and returns the updated list and the removed target.
// 5. If no matching target is found, it returns the original target list and `nil`.
func FindReplacedSliceTarget(preemptor *kueue.Workload, targets []*preemption.Target) ([]*preemption.Target, *preemption.Target) {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlices) {
		return targets, nil
	}
	sliceKey := ReplacementForKey(preemptor)
	if sliceKey == nil {
		return targets, nil
	}
	for i := range targets {
		if *sliceKey == workload.Key(targets[i].WorkloadInfo.Obj) {
			return append(targets[:i], targets[i+1:]...), targets[i]
		}
	}
	return targets, nil
}
