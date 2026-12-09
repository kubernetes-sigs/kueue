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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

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
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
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

	// WorkloadSliceDeactivatedForHandover marks a replacement that Kueue deactivates to carry over the deactivation of the slice that it replaces.
	// The mark is written before the deactivation, so a later reconcile can tell that deactivation from one by a user.
	WorkloadSliceDeactivatedForHandover = constants.WorkloadSliceDeactivatedForHandoverAnnotation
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

// PreviousAdmittedPodSetCounts returns the effective PodSet counts of the
// latest admitted, non-evicted slice in wl's chain other than wl itself, or
// nil when there is none. Finished (replaced) slices are included because
// their pods remain the running capacity baseline while a successor waits.
// Counts are the granted counts capped by the count after reclaim, so a
// predecessor admitted for 3 with 1 pod reclaimed is a baseline of 2, the
// same way quota accounting sees it.
//
// This is the baseline an incremental scale-up (e.g. a ProvisioningRequest or
// a partial atomic scale-up) should subtract from wl's own counts.
func PreviousAdmittedPodSetCounts(ctx context.Context, c client.Client, wl *kueue.Workload) (workload.PodSetsCounts, error) {
	prev, err := FindLatestAdmittedWorkloadForSlice(ctx, c, wl.Namespace, SliceName(wl), WithFinishedWorkloads())
	if err != nil || prev == nil || prev.Name == wl.Name {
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
// If one of them is deactivated, the slices that replace it are deactivated first, see finishReplacedSlice.
// wl is updated when it is one of them, so the caller does not start the job on it.
func FinishReplacedWorkloadSlices(ctx context.Context, clnt client.Client, clk clock.Clock, wl *kueue.Workload) error {
	wls, err := listMatchingWorkloadSlices(ctx, clnt, wl.Namespace, SliceName(wl), func(candidate *kueue.Workload) bool {
		return !workload.IsFinished(candidate)
	})
	if err != nil {
		return fmt.Errorf("failed to find prebuilt workload slices: %w", err)
	}
	log := ctrl.LoggerFrom(ctx)
	replaced := sets.New[workload.Reference]()
	for i := range wls {
		if key := replacementTarget(&wls[i]); key != nil {
			replaced.Insert(*key)
		}
	}
	for _, i := range predecessorsFirst(wls) {
		predecessor := &wls[i]
		if !replaced.Has(workload.Key(predecessor)) {
			continue
		}
		// The job refers to its newest prebuilt slice by name, so the predecessor cannot become its workload again, and the handover is not stopped.
		if err := finishReplacedSlice(ctx, clnt, clk, predecessor, "Replaced to accommodate a new workload slice", wls, false); err != nil {
			return err
		}
		log.V(3).Info("Finished workload slice that was not finished by the scheduler", "workload", klog.KObj(predecessor))
	}
	if i := slices.IndexFunc(wls, func(listed kueue.Workload) bool { return workload.Key(&listed) == workload.Key(wl) }); i >= 0 && !workload.IsActive(&wls[i]) {
		wl.Spec.Active = new(false)
	}
	return nil
}

// handoverStoppedError is returned by finishReplacedSlice when predecessor was reactivated before it was finished.
type handoverStoppedError struct {
	// gone holds the cancelled slices that no longer exist.
	gone sets.Set[workload.Reference]
}

func (e *handoverStoppedError) Error() string {
	return "the deactivated workload slice was reactivated before it was finished"
}

const (
	// handoverFinishAttempts is how many times finishFromCurrentCopy tries to finish a workload slice.
	handoverFinishAttempts = 5
	// handoverFinishInitialDelay is the delay before the first retry of that finish, and it doubles after each retry.
	handoverFinishInitialDelay = 10 * time.Millisecond
)

// finishReplacedSlice finishes predecessor as replaced by its replacements, the workloads in workloads that name it as the slice they replace.
// A replacement can reserve quota after predecessor was deactivated, when the deactivation lands after the scheduler nominated the replacement.
// The scheduler then fails to finish predecessor, because that finish is conditioned on a copy read before the deactivation.
// Finishing predecessor here makes the replacement the job's workload, so every active replacement is deactivated first.
// Otherwise the job would run against the deactivation, and reactivating the finished predecessor would have no effect.
// The finish is conditioned on the resourceVersion of predecessor.
// A deactivation that lands after the finish is ignored, because a finished slice no longer represents the job.
// When keepReactivated is set and predecessor is reactivated before it is finished, the handover stops, see stopHandover.
// That also holds when the reactivation lands after an earlier reconcile started the handover, see handoverStarted.
// The retries of the finish are described in finishFromCurrentCopy.
func finishReplacedSlice(ctx context.Context, clnt client.Client, clk clock.Clock, predecessor *kueue.Workload, message string, workloads []kueue.Workload, keepReactivated bool) error {
	if workload.IsActive(predecessor) {
		// A handover from predecessor started in an earlier reconcile, which did not finish predecessor, and a user then reactivated predecessor.
		// Until predecessor is finished, a marked replacement is never evidence that an active predecessor was replaced, whatever writes of the handover landed.
		// The handover stops as if the reactivation had landed during it.
		// A replacement that a user deactivated carries no mark, and predecessor is finished as replaced, as before.
		if keepReactivated && slices.ContainsFunc(replacementsOf(workloads, predecessor), handoverStarted) {
			return stopHandover(ctx, clnt, clk, predecessor, descendantsOf(workloads, predecessor))
		}
		return workload.Finish(ctx, clnt, predecessor, kueue.WorkloadSliceReplaced, message, clk)
	}
	if err := deactivateReplacements(ctx, clnt, clk, predecessor, replacementsOf(workloads, predecessor)); err != nil {
		return err
	}
	// The workload controller usually evicts predecessor in the meantime, so a Conflict is retried from a current copy.
	// Left unfinished, predecessor would stay the job's workload, and its deactivated replacement would be deleted as a cancelled probe.
	finished, err := finishFromCurrentCopy(ctx, clnt, clk, predecessor, kueue.WorkloadSliceReplaced, message, func(predecessor *kueue.Workload) bool {
		return !keepReactivated || !workload.IsActive(predecessor)
	})
	if err != nil || finished {
		return err
	}
	return stopHandover(ctx, clnt, clk, predecessor, descendantsOf(workloads, predecessor))
}

// finishFromCurrentCopy finishes wl, and retries a Conflict from a current copy of wl.
// The retries wait on clk, 10ms before the first one, and twice as long before each next one.
// Before each retry, stillToFinish reports whether the current copy must still be finished.
// It returns false, without an error, when it no longer must be.
// A current copy with another UID is a workload created again under the same name, which is not finished; an error is returned instead.
func finishFromCurrentCopy(ctx context.Context, clnt client.Client, clk clock.Clock, wl *kueue.Workload, reason, message string, stillToFinish func(*kueue.Workload) bool) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	uid := wl.UID
	delay := handoverFinishInitialDelay
	for attempt := 1; ; attempt++ {
		err := workload.Finish(ctx, clnt, wl, reason, message, clk)
		if !apierrors.IsConflict(err) {
			return err == nil, err
		}
		if attempt == handoverFinishAttempts {
			return false, fmt.Errorf("failed to finish the workload slice after %d attempts: %w", attempt, err)
		}
		log.V(5).Info("Retrying the finish of a workload slice from a current copy after a conflict",
			"workload", klog.KObj(wl), "reason", reason, "attempt", attempt, "retryAfter", delay)
		clk.Sleep(delay)
		delay *= 2
		if err := clnt.Get(ctx, client.ObjectKeyFromObject(wl), wl); err != nil {
			return false, err
		}
		if wl.UID != uid {
			// The workload was deleted and created again under the same name; the new one is not the slice to finish.
			return false, fmt.Errorf("workload slice %s was created again while it was being finished: %w", klog.KObj(wl), err)
		}
		if !stillToFinish(wl) {
			return false, nil
		}
	}
}

// stopHandover keeps predecessor, which was reactivated before it was finished, as the job's workload.
// The slices that descend from it, including the replacements that the handover deactivated, are cancelled, see cancelReplacement.
// A deactivated replacement left in place would take over predecessor at the next reconcile, and the reactivation would be lost.
// The job is scaled up again with a new replacement, computed from predecessor.
// It returns a *handoverStoppedError.
func stopHandover(ctx context.Context, clnt client.Client, clk clock.Clock, predecessor *kueue.Workload, descendants []*kueue.Workload) error {
	stopped := &handoverStoppedError{gone: sets.New[workload.Reference]()}
	// The deepest slices are cancelled first.
	// If a cancellation fails, the slices closer to predecessor still link the rest of the chain to it, so the next reconcile stops the handover again.
	for _, descendant := range slices.Backward(descendants) {
		gone, err := cancelReplacement(ctx, clnt, clk, descendant)
		if err != nil {
			return fmt.Errorf("failed to cancel the workload slice of a stopped handover: %w", err)
		}
		if gone {
			stopped.gone.Insert(workload.Key(descendant))
		}
		ctrl.LoggerFrom(ctx).V(3).Info("Cancelled the workload slice of a handover that a reactivation stopped",
			"workload", klog.KObj(descendant), "keptWorkload", klog.KObj(predecessor))
	}
	return stopped
}

// cancelReplacement deletes wl, and reports whether wl no longer exists.
// The job creates its next replacement with the same name when the job did not change, so a finished wl would block it.
// The deletion keeps the finalizer of wl.
// The job reconciler then stops the job and removes the finalizer, as for any deleted workload, so Pods that wl admitted stop before its quota is released.
// A deactivated replacement whose deletion started no longer replaces its slice, see deactivatedReplacementTarget and normalizeActiveSlices.
// The deletion is conditioned on the UID and resourceVersion of wl, and a Conflict is retried from a current copy, as in finishFromCurrentCopy.
// An active wl, further down a chain of replacements, is deactivated first.
// A wl that a user reactivated in the meantime is left as it is.
// A current copy with another UID is a workload created again under the same name: wl counts as gone, and the new one is left as it is.
func cancelReplacement(ctx context.Context, clnt client.Client, clk clock.Clock, wl *kueue.Workload) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	if workload.IsActive(wl) {
		// A descendant further down the chain is still active; it is deactivated first, so that it does not take over predecessor while it is being deleted.
		err := clientutil.Patch(ctx, clnt, wl, func() (bool, error) {
			wl.Spec.Active = new(false)
			return true, nil
		})
		if err != nil {
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		}
	}
	uid := wl.UID
	delay := handoverFinishInitialDelay
	for attempt := 1; ; attempt++ {
		err := clnt.Delete(ctx, wl, client.Preconditions{UID: new(uid), ResourceVersion: new(wl.ResourceVersion)})
		if err == nil {
			break
		}
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if !apierrors.IsConflict(err) {
			return false, err
		}
		if attempt == handoverFinishAttempts {
			return false, fmt.Errorf("failed to delete the workload slice after %d attempts: %w", attempt, err)
		}
		log.V(5).Info("Retrying the deletion of a workload slice from a current copy after a conflict",
			"workload", klog.KObj(wl), "attempt", attempt, "retryAfter", delay)
		clk.Sleep(delay)
		delay *= 2
		if err := clnt.Get(ctx, client.ObjectKeyFromObject(wl), wl); err != nil {
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		}
		if wl.UID != uid {
			// The workload was deleted and created again under the same name, so the slice to cancel is gone, and the new one is left as it is.
			return true, nil
		}
		if workload.IsActive(wl) {
			log.V(3).Info("Keeping the workload slice that a user reactivated", "workload", klog.KObj(wl))
			return false, nil
		}
	}
	// A read after the deletion can come from a cache that has not observed it, so the outcome is recorded on wl instead.
	// With its finalizer, wl is being deleted; without it, wl is gone.
	if !controllerutil.ContainsFinalizer(wl, kueue.ResourceInUseFinalizerName) {
		return true, nil
	}
	wl.DeletionTimestamp = new(metav1.NewTime(clk.Now()))
	return false, nil
}

// deletingDeactivatedReplacement returns the first deactivated replacement in workloads whose deletion started, or nil.
// Such a replacement no longer replaces its slice, and is returned to the job reconciler before any other workload.
// The job reconciler then stops the job and removes its finalizer, as for any deleted workload.
func deletingDeactivatedReplacement(workloads []kueue.Workload) *kueue.Workload {
	for i := range workloads {
		wl := &workloads[i]
		if ReplacementForKey(wl) != nil && !workload.IsActive(wl) && !wl.DeletionTimestamp.IsZero() {
			return wl
		}
	}
	return nil
}

// handoverStarted reports whether a handover from the slice that wl replaces has started, which its first write records on wl.
// Every later write of the handover, and the workload controller's deactivation that a DeactivationTarget condition triggers, comes after that mark.
// So every partial state of the handover is marked, whether wl is still active, has a pending deactivation target, or is deactivated.
// The state alone cannot tell this: a user can deactivate a replacement while the slice it replaces is unfinished, and the two states look the same.
func handoverStarted(wl *kueue.Workload) bool {
	_, marked := wl.Annotations[WorkloadSliceDeactivatedForHandover]
	return marked
}

// descendantsOf returns the workloads in workloads that replace predecessor, directly or through other listed workloads.
func descendantsOf(workloads []kueue.Workload, predecessor *kueue.Workload) []*kueue.Workload {
	var descendants []*kueue.Workload
	seen := sets.New(workload.Key(predecessor))
	for pending := []*kueue.Workload{predecessor}; len(pending) > 0; pending = pending[1:] {
		for _, replacement := range replacementsOf(workloads, pending[0]) {
			if seen.Has(workload.Key(replacement)) {
				continue
			}
			seen.Insert(workload.Key(replacement))
			descendants = append(descendants, replacement)
			pending = append(pending, replacement)
		}
	}
	return descendants
}

// deactivateReplacements deactivates the active replacements of predecessor, which is deactivated.
// The copy of predecessor must be current before its deactivation is carried over.
// A stale copy could carry over a deactivation that a reactivation already undid.
// A patch that changes nothing, conditioned on the resourceVersion of the copy, fails with Conflict on a stale copy.
// If Kueue deactivated predecessor, each replacement gets a DeactivationTarget condition with the same cause.
// Its eviction then has a deactivation reason with that cause, so the afterDeactivatedByKueue retention policy applies to it.
// Each write is conditioned on the resourceVersion of the replacement, so a stale copy cannot undo a later reactivation.
func deactivateReplacements(ctx context.Context, clnt client.Client, clk clock.Clock, predecessor *kueue.Workload, replacements []*kueue.Workload) error {
	active := slicesutil.Pick(replacements, func(wl **kueue.Workload) bool { return workload.IsActive(*wl) })
	if len(active) == 0 {
		return nil
	}
	if err := clientutil.Patch(ctx, clnt, predecessor, func() (bool, error) { return true, nil }); err != nil {
		return fmt.Errorf("failed to confirm that the deactivated workload slice is current: %w", err)
	}
	log := ctrl.LoggerFrom(ctx)
	cause, deactivatedByKueue := kueueDeactivationCause(predecessor)
	for _, replacement := range active {
		// The mark goes first, in a write that changes nothing else.
		// The workload controller deactivates a workload by itself once its DeactivationTarget condition is set, which can land before the deactivation below.
		// A replacement deactivated that way is still marked, so a later reconcile does not take it for one that a user deactivated.
		err := clientutil.Patch(ctx, clnt, replacement, func() (bool, error) {
			metav1.SetMetaDataAnnotation(&replacement.ObjectMeta, WorkloadSliceDeactivatedForHandover, string(workload.Key(predecessor)))
			return true, nil
		})
		if err != nil {
			return fmt.Errorf("failed to mark the workload slice that replaced a deactivated slice: %w", err)
		}
		if deactivatedByKueue {
			err = workloadpatching.PatchAdmissionStatus(ctx, clnt, replacement, clk, func(wl *kueue.Workload) (bool, error) {
				return workload.SetDeactivationTarget(wl, cause, "the deactivation of the workload slice that it replaces"), nil
			})
			if err != nil {
				return fmt.Errorf("failed to set the deactivation target of the workload slice that replaced a deactivated slice: %w", err)
			}
		}
		err = clientutil.Patch(ctx, clnt, replacement, func() (bool, error) {
			replacement.Spec.Active = new(false)
			return true, nil
		})
		if err != nil {
			return fmt.Errorf("failed to deactivate the workload slice that replaced a deactivated slice: %w", err)
		}
		log.V(3).Info("Deactivated the workload slice that replaced a deactivated slice",
			"workload", klog.KObj(replacement), "replacementFor", klog.KObj(predecessor), "deactivatedByKueue", deactivatedByKueue)
	}
	return nil
}

// kueueDeactivationCause returns the cause with which Kueue deactivated wl, and false if a user deactivated it.
// Kueue sets the DeactivationTarget condition before it deactivates a workload.
// The eviction that follows consumes the condition, and records the cause in its reason.
func kueueDeactivationCause(wl *kueue.Workload) (string, bool) {
	if cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadDeactivationTarget); cond != nil && cond.Status == metav1.ConditionTrue {
		return cond.Reason, true
	}
	if workload.IsEvictedDueToDeactivationByKueue(wl) {
		cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
		return strings.TrimPrefix(cond.Reason, workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, "")), true
	}
	return "", false
}

// replacementsOf returns the workloads in workloads that name predecessor as the slice they replace.
func replacementsOf(workloads []kueue.Workload, predecessor *kueue.Workload) []*kueue.Workload {
	var replacements []*kueue.Workload
	for i := range workloads {
		if key := ReplacementForKey(&workloads[i]); key != nil && *key == workload.Key(predecessor) {
			replacements = append(replacements, &workloads[i])
		}
	}
	return replacements
}

// predecessorsFirst returns the indexes of workloads, ordered so that each workload comes after the listed workload that it replaces.
// The order of creation does not give this, because workloads created in the same second are ordered by UID.
// Finishing in this order carries a deactivation down a chain of replacements before any slice in the chain is finished.
func predecessorsFirst(workloads []kueue.Workload) []int {
	index := make(map[workload.Reference]int, len(workloads))
	for i := range workloads {
		index[workload.Key(&workloads[i])] = i
	}
	depth := make([]int, len(workloads))
	for i := range workloads {
		// A chain is at most as long as the list, which also ends a cycle of references.
		for current := i; depth[i] < len(workloads); depth[i]++ {
			key := ReplacementForKey(&workloads[current])
			if key == nil {
				break
			}
			predecessor, listed := index[*key]
			if !listed {
				break
			}
			current = predecessor
		}
	}
	order := make([]int, len(workloads))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(depth[a], depth[b]) })
	return order
}

// replacementTarget returns the slice that wl replaced once wl holds quota,
// which is the state the scheduler leaves behind when finishing the
// predecessor failed. It matches the scheduler's quota-reservation boundary,
// not full admission.
func replacementTarget(wl *kueue.Workload) *workload.Reference {
	key := ReplacementForKey(wl)
	if key == nil || !workload.HasQuotaReservation(wl) || workload.IsEvicted(wl) || workload.IsFinished(wl) {
		return deactivatedReplacementTarget(wl)
	}
	return key
}

// deactivatedReplacementTarget returns the slice that wl replaced if wl holds quota and is deactivated, also after its eviction.
// The job reconciler deactivates such a replacement before it finishes the slice, see finishReplacedSlice.
// If that finish fails, the workload controller can evict the replacement before the next attempt.
// The slice must still be finished, so that the deactivated replacement stays the job's workload.
// Otherwise the replacement would release its quota, and then be deleted as a cancelled probe of the deactivated slice.
// A replacement whose deletion started was cancelled, and replaces nothing.
func deactivatedReplacementTarget(wl *kueue.Workload) *workload.Reference {
	key := ReplacementForKey(wl)
	if key == nil || !workload.HasQuotaReservation(wl) || workload.IsActive(wl) || !wl.DeletionTimestamp.IsZero() {
		return nil
	}
	return key
}

// markedReplacementTarget returns the slice that wl replaced if a handover marked wl, also while wl is active or evicted.
// The deactivation of wl can fail after its mark, so wl can still be active, see deactivateReplacements.
// Evicted, wl would be handed to the job reconciler as a slice that owns Pods, see evictedSliceOwningPods, before normalizeActiveSlices reads its mark.
// Its quota would then be released, and normalizeActiveSlices would no longer count it as a replacement of its slice.
// If the slice was reactivated, wl would be finished as out of sync instead of cancelled, and keep the name of the job's next replacement.
// So the handover is resumed or stopped first, see finishReplacedSlice.
// A replacement whose deletion started was cancelled, and replaces nothing.
func markedReplacementTarget(wl *kueue.Workload) *workload.Reference {
	if !handoverStarted(wl) || !wl.DeletionTimestamp.IsZero() {
		return nil
	}
	return ReplacementForKey(wl)
}

// finishSlicesOfDeactivatedReplacements finishes the slices that deactivated replacements holding quota replace, see deactivatedReplacementTarget.
// It also finishes the slices that marked replacements replace, or stops their handover, see markedReplacementTarget.
// It returns the workloads that are not finished and still exist.
func finishSlicesOfDeactivatedReplacements(ctx context.Context, clnt client.Client, clk clock.Clock, workloads []kueue.Workload) ([]kueue.Workload, error) {
	replaced := sets.New[workload.Reference]()
	for i := range workloads {
		if key := deactivatedReplacementTarget(&workloads[i]); key != nil {
			replaced.Insert(*key)
		}
		if key := markedReplacementTarget(&workloads[i]); key != nil {
			replaced.Insert(*key)
		}
	}
	log := ctrl.LoggerFrom(ctx)
	cancelled := sets.New[workload.Reference]()
	gone := sets.New[workload.Reference]()
	for _, i := range predecessorsFirst(workloads) {
		predecessor := &workloads[i]
		if !replaced.Has(workload.Key(predecessor)) || cancelled.Has(workload.Key(predecessor)) {
			continue
		}
		err := finishReplacedSlice(ctx, clnt, clk, predecessor, "Replaced to accommodate a new workload slice", workloads, true)
		if stopped, ok := errors.AsType[*handoverStoppedError](err); ok {
			log.V(3).Info("Kept the workload slice that was reactivated before it was finished", "workload", klog.KObj(predecessor))
			for _, descendant := range descendantsOf(workloads, predecessor) {
				cancelled.Insert(workload.Key(descendant))
			}
			gone = gone.Union(stopped.gone)
			continue
		}
		if err != nil {
			return nil, err
		}
		log.V(3).Info("Finished workload slice replaced by a deactivated workload slice", "workload", klog.KObj(predecessor))
	}
	// A cancelled slice that still exists is being deleted, and is kept, see deletingDeactivatedReplacement.
	return slices.DeleteFunc(slices.Clone(workloads), func(wl kueue.Workload) bool {
		return workload.IsFinished(&wl) || gone.Has(workload.Key(&wl))
	}), nil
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

	if deleting := deletingDeactivatedReplacement(workloads); deleting != nil {
		log.V(3).Info("Returning the deactivated workload slice whose deletion started", "workload", klog.KObj(deleting))
		return deleting, nil
	}

	// Index replacements by the workload they replace. On duplicate claims
	// (race-created forks), prefer the admitted one.
	replacements := make(map[workload.Reference]*kueue.Workload)
	for i := range workloads {
		wl := &workloads[i]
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

	cancelled := sets.New[workload.Reference]()
	for _, i := range predecessorsFirst(workloads) {
		wl := &workloads[i]
		if wl == selectedWorkload || wl == latestWithQuotaReservation || cancelled.Has(workload.Key(wl)) {
			continue
		}
		if cancelPendingReplacement && wl == pendingReplacement {
			log.V(2).Info("Deleting withdrawn scale-up replacement", "workload", workload.Key(wl))
			if err := deletePendingReplacement(ctx, clnt, wl); client.IgnoreNotFound(err) != nil {
				return nil, err
			}
			continue
		}
		if _, replaced := replacements[workload.Key(wl)]; replaced {
			err := finishReplacedSlice(ctx, clnt, clk, wl, "Replaced to accommodate a new workload slice", workloads, true)
			if _, ok := errors.AsType[*handoverStoppedError](err); ok {
				log.V(3).Info("Kept the workload slice that was reactivated before it was finished", "workload", klog.KObj(wl))
				// A cancelled replacement that no longer exists was not refreshed, so it has no deletion timestamp and is not returned.
				if deleting := deletingDeactivatedReplacement(workloads); deleting != nil {
					return deleting, nil
				}
				selectedWorkload = wl
				for _, descendant := range descendantsOf(workloads, wl) {
					cancelled.Insert(workload.Key(descendant))
				}
				continue
			}
			if err != nil {
				return nil, err
			}
			log.V(3).Info("Finished workload slice", "workload", klog.KObj(wl), "reason", kueue.WorkloadSliceReplaced)
			continue
		}
		if err := workload.Finish(ctx, clnt, wl, kueue.WorkloadFinishedReasonOutOfSync, "The workload slice is out of sync with its parent job", clk); err != nil {
			return nil, err
		}
		log.V(3).Info("Finished workload slice", "workload", klog.KObj(wl), "reason", kueue.WorkloadFinishedReasonOutOfSync)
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

// PendingReplacementOfDeactivatedSlice reports whether wl is a pending scale-up replacement whose predecessor is deactivated.
// The scheduler cache drops a deactivated workload as soon as it observes spec.active=false, before its quota reservation is cleared.
// The replacement would then be admitted on its own into the quota the predecessor gave up, against the deactivation.
// The predecessor is read from the client, because it is no longer in the scheduler snapshot.
// A predecessor that was preempted or drained is still active, so its replacement stays admissible.
// A finished predecessor is ignored: it was already replaced and holds no quota, so deactivating it releases nothing.
// The replacement then owns the job, and must be admissible again, for example after it is evicted and requeued.
// A replacement that already holds a reservation, such as one taking a second pass, was admitted against the predecessor before.
// The admission routine finishes the predecessor right after that reservation, so the check would only catch a failed finish.
// Rejecting it there would fail its second pass, or unset a reservation it already owns.
// The scheduler calls this at nomination.
// A deactivation that lands between nomination and the asynchronous admission patch is not caught, as before this check existed.
func PendingReplacementOfDeactivatedSlice(ctx context.Context, clnt client.Client, wl *kueue.Workload) (bool, error) {
	if !IsPendingReplacement(wl) {
		return false, nil
	}
	return ReplacesDeactivatedSlice(ctx, clnt, wl)
}

// ReplacesDeactivatedSlice reports whether wl replaces a workload slice that is deactivated and not finished.
// The replaced slice is read from the client.
// A finished slice no longer represents the job, so its deactivation does not count.
// A replacement can reserve quota after the slice it replaces was deactivated, and the job reconciler then deactivates it.
// Until then, its Pods must not start.
func ReplacesDeactivatedSlice(ctx context.Context, clnt client.Client, wl *kueue.Workload) (bool, error) {
	predecessor, err := unfinishedReplacedSlice(ctx, clnt, wl)
	if err != nil || predecessor == nil {
		return false, err
	}
	return !workload.IsActive(predecessor), nil
}

// AwaitsHandover reports whether the Pods of wl must wait for the job reconciler to hand over the slice that wl replaces.
// That holds while the slice is deactivated and not finished, see ReplacesDeactivatedSlice.
// It also holds while a handover marked wl and the slice is not finished, even if the slice is active.
// The deactivation of wl can fail after its mark, and a user can then reactivate the slice.
// The job reconciler then keeps the slice and cancels wl, see finishReplacedSlice, so the Pods must not start on the grant of wl.
// Once the slice is finished, wl is the job's workload, and its mark no longer holds back its Pods.
func AwaitsHandover(ctx context.Context, clnt client.Client, wl *kueue.Workload) (bool, error) {
	predecessor, err := unfinishedReplacedSlice(ctx, clnt, wl)
	if err != nil || predecessor == nil {
		return false, err
	}
	return !workload.IsActive(predecessor) || handoverStarted(wl), nil
}

// unfinishedReplacedSlice reads the slice that wl replaces from the client, and returns it if it is not finished.
// It returns nil if wl replaces no slice in its namespace, or if that slice is gone or finished.
func unfinishedReplacedSlice(ctx context.Context, clnt client.Client, wl *kueue.Workload) (*kueue.Workload, error) {
	key := ReplacementForKey(wl)
	if key == nil {
		return nil, nil
	}
	namespace, name, found := strings.Cut(string(*key), "/")
	if !found || namespace != wl.Namespace {
		return nil, nil
	}
	predecessor := &kueue.Workload{}
	if err := clnt.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, predecessor); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if workload.IsFinished(predecessor) {
		return nil, nil
	}
	return predecessor, nil
}

// IsPendingReplacement reports whether wl is a scale-up replacement that holds no quota reservation.
// Such a replacement is admitted with a write conditioned on the resourceVersion the scheduler nominated, without retry.
// The job reconciler may delete it at any time, and the condition keeps an admission computed before that deletion from landing on it.
func IsPendingReplacement(wl *kueue.Workload) bool {
	return features.Enabled(features.ElasticJobsViaWorkloadSlices) && ReplacementForKey(wl) != nil && !workload.HasQuotaReservation(wl)
}

// IsPendingReplacementBeingDeleted reports whether wl is a pending scale-up replacement whose deletion has started.
// The job reconciler requests that deletion only with a precondition on a copy without a quota reservation.
// The scheduler must not admit such a replacement, because its finalizer is about to be removed.
// A deletion cannot be undone, so this holds even if the replacement or the slice it replaces is reactivated.
func IsPendingReplacementBeingDeleted(wl *kueue.Workload) bool {
	return IsPendingReplacement(wl) && !wl.DeletionTimestamp.IsZero()
}

// deletePendingReplacement requests the deletion of a pending scale-up replacement, and keeps its finalizer.
// The request is conditioned on the UID and resourceVersion of wl, which must hold no quota reservation.
// If the scheduler admitted the replacement after wl was read, the request fails with Conflict and the reservation stays protected.
// Otherwise the replacement gets a deletion timestamp, after which the scheduler no longer admits it.
// The job reconciler removes the finalizer when it next gets the replacement, see dropCancelledProbes.
func deletePendingReplacement(ctx context.Context, clnt client.Client, wl *kueue.Workload) error {
	return clnt.Delete(ctx, wl, client.Preconditions{UID: new(wl.UID), ResourceVersion: new(wl.ResourceVersion)})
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
