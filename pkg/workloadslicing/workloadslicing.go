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
	"maps"
	"slices"
	"strings"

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

// sortWorkloads returns a copy of workloads sorted oldest-first, breaking
// same-second ties by UID for stable ordering.
func sortWorkloads(workloads []kueue.Workload) []kueue.Workload {
	workloads = slices.Clone(workloads)
	slices.SortFunc(workloads, func(a, b kueue.Workload) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return cmp.Compare(a.UID, b.UID)
	})
	return workloads
}

// filterNotFinishedWorkloads returns a copy of workloads without those that
// have the "Finished" condition set to true.
func filterNotFinishedWorkloads(workloads []kueue.Workload) []kueue.Workload {
	return slices.DeleteFunc(slices.Clone(workloads), func(w kueue.Workload) bool {
		return workload.IsFinished(&w)
	})
}

// FindWorkloads returns every workload "owned by" the provided job object/gvk
// combination, finished ones included, sorted oldest-first.
func FindWorkloads(ctx context.Context, clnt client.Client, jobObject client.Object, jobObjectGVK schema.GroupVersionKind) ([]kueue.Workload, error) {
	list := &kueue.WorkloadList{}
	if err := clnt.List(ctx, list, client.InNamespace(jobObject.GetNamespace()), indexer.OwnerReferenceIndexFieldMatcher(jobObjectGVK, jobObject.GetName())); err != nil {
		return nil, err
	}
	return sortWorkloads(list.Items), nil
}

// FindNotFinishedWorkloads returns a sorted list of workloads "owned by" the provided job object/gvk combination and
// without "Finished" condition with status = "True".
func FindNotFinishedWorkloads(ctx context.Context, clnt client.Client, jobObject client.Object, jobObjectGVK schema.GroupVersionKind) ([]kueue.Workload, error) {
	workloads, err := FindWorkloads(ctx, clnt, jobObject, jobObjectGVK)
	if err != nil {
		return nil, err
	}
	return filterNotFinishedWorkloads(workloads), nil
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
	wls = sortWorkloads(wls)
	chain := newSliceChain(wls)
	replaced := sets.New[*kueue.Workload]()
	for i := range wls {
		if predecessor := chain.predecessorOf(&wls[i]); predecessor != nil && ReplacementSupersedes(&wls[i], predecessor) {
			replaced.Insert(predecessor)
		}
	}
	for i := range wls {
		predecessor := &wls[i]
		if !replaced.Has(predecessor) {
			continue
		}
		if err := workload.Finish(ctx, clnt, predecessor, kueue.WorkloadSliceReplaced, "Replaced to accommodate a new workload slice", clk); err != nil {
			return err
		}
		log.V(3).Info("Finished workload slice that was not finished by the scheduler", "workload", klog.KObj(predecessor))
	}
	return nil
}

// ReplacementSupersedes reports whether replacement retires predecessor (nil
// when unknown). With ElasticJobsViaWorkloadSlicesReplaceAtAdmission disabled
// it does as soon as it holds quota. With the gate enabled an admitted
// predecessor is kept until the replacement is admitted: one that only holds
// quota can still be rejected by an admission check or fail its delayed
// topology request, and the predecessor keeps the job running if that happens.
// A predecessor that was never admitted owns no Pods and is retired at quota
// reservation.
//
// Admitted is the takeover: a replacement evicted after it was admitted still
// retires its predecessor (Admitted stays true until its quota is released,
// which the job reconciler does only after finishing the predecessor).
func ReplacementSupersedes(replacement, predecessor *kueue.Workload) bool {
	if !workload.HasQuotaReservation(replacement) || workload.IsFinished(replacement) {
		return false
	}
	if !features.Enabled(features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission) {
		return !workload.IsEvicted(replacement)
	}
	if workload.IsAdmitted(replacement) {
		return true
	}
	return !workload.IsEvicted(replacement) && predecessor != nil && !workload.IsAdmitted(predecessor)
}

// finishSupersededBy finishes, with WorkloadSliceReplaced, every slice in
// workloads that wl supersedes. It is used for an evicted wl that may own Pods:
// the slices it replaced must be finished before the job is stopped and wl's
// quota released, after which wl is no longer Admitted.
func finishSupersededBy(ctx context.Context, clnt client.Client, clk clock.Clock, workloads []kueue.Workload, wl *kueue.Workload) error {
	chain := newSliceChain(workloads)
	for i := range workloads {
		predecessor := &workloads[i]
		if predecessor == wl || workload.IsFinished(predecessor) || !chain.descendsFrom(wl, predecessor) || !ReplacementSupersedes(wl, predecessor) {
			continue
		}
		if err := workload.Finish(ctx, clnt, predecessor, kueue.WorkloadSliceReplaced, "Replaced to accommodate a new workload slice", clk); err != nil {
			return err
		}
		ctrl.LoggerFrom(ctx).V(3).Info("Finished slice superseded by an admitted replacement that was evicted", "workload", klog.KObj(predecessor), "replacement", klog.KObj(wl))
	}
	return nil
}

// sliceChain resolves the replacement links among a job's not-finished
// slices, given oldest-first as returned by FindNotFinishedWorkloads.
type sliceChain struct {
	workloads []kueue.Workload
	byKey     map[workload.Reference]*kueue.Workload
	index     map[*kueue.Workload]int
	// jobCounts, when known, breaks ties between replacements of the same
	// slice: the one sized like the job is the current scale-up.
	jobCounts workload.PodSetsCounts
}

func newSliceChain(workloads []kueue.Workload) sliceChain {
	c := sliceChain{
		workloads: workloads,
		byKey:     make(map[workload.Reference]*kueue.Workload, len(workloads)),
		index:     make(map[*kueue.Workload]int, len(workloads)),
	}
	for i := range workloads {
		c.byKey[workload.Key(&workloads[i])] = &workloads[i]
		c.index[&workloads[i]] = i
	}
	return c
}

// predecessorOf returns the slice wl replaced, or nil when wl replaces
// nothing. When the slice wl names is gone (finished: an in-flight
// replacement that a later scale-up superseded) the link is carried over to
// the nearest older admitted slice, which is the one still running the job's
// Pods; a job has a single chain, so an older admitted slice is an ancestor.
func (c sliceChain) predecessorOf(wl *kueue.Workload) *kueue.Workload {
	key := ReplacementForKey(wl)
	if key == nil {
		return nil
	}
	if predecessor, ok := c.byKey[*key]; ok {
		return predecessor
	}
	// Slices created in the same second are ordered by UID, so a descendant of
	// wl can sort before it; it must not be taken for wl's predecessor.
	for i := c.index[wl] - 1; i >= 0; i-- {
		if candidate := &c.workloads[i]; workload.IsAdmitted(candidate) && !c.linksTo(candidate, wl) {
			return candidate
		}
	}
	return nil
}

// linksTo reports whether desc reaches base by following the replacement
// annotations alone, without the fallback predecessorOf applies.
func (c sliceChain) linksTo(desc, base *kueue.Workload) bool {
	for p, steps := desc, 0; p != nil && steps <= len(c.workloads); steps++ {
		key := ReplacementForKey(p)
		if key == nil {
			return false
		}
		if p = c.byKey[*key]; p == base {
			return true
		}
	}
	return false
}

// descendsFrom reports whether desc replaces base, directly or through other
// not-finished slices.
func (c sliceChain) descendsFrom(desc, base *kueue.Workload) bool {
	for p, steps := c.predecessorOf(desc), 0; p != nil && steps <= len(c.workloads); p, steps = c.predecessorOf(p), steps+1 {
		if p == base {
			return true
		}
	}
	return false
}

// admittedAncestorOf returns the nearest admitted, non-evicted slice wl
// descends from, or nil.
func (c sliceChain) admittedAncestorOf(wl *kueue.Workload) *kueue.Workload {
	for p, steps := c.predecessorOf(wl), 0; p != nil && steps <= len(c.workloads); p, steps = c.predecessorOf(p), steps+1 {
		if workload.IsAdmitted(p) && !workload.IsEvicted(p) {
			return p
		}
	}
	return nil
}

// newer reports whether a supersedes b as the pending scale-up when both
// replace the same slice: the one sized like the job wins, since Workloads
// created in the same second only have the UID to order them; otherwise the
// later one in creation order.
func (c sliceChain) newer(a, b *kueue.Workload) bool {
	if c.jobCounts != nil {
		aMatches := c.jobCounts.EqualTo(workload.ExtractPodSetCountsFromWorkload(a))
		bMatches := c.jobCounts.EqualTo(workload.ExtractPodSetCountsFromWorkload(b))
		if aMatches != bMatches {
			return aMatches
		}
	}
	return c.index[a] > c.index[b]
}

// replacedBy reports whether some non-evicted slice replaces wl: it descends
// from wl, directly or through other not-finished slices, or it is a newer
// replacement of the same slice, which supersedes wl as the pending scale-up.
func (c sliceChain) replacedBy(wl *kueue.Workload) bool {
	return slices.ContainsFunc(workloadPtrs(c.workloads), func(desc *kueue.Workload) bool {
		if desc == wl || workload.IsEvicted(desc) {
			return false
		}
		if c.descendsFrom(desc, wl) {
			return true
		}
		p := c.predecessorOf(wl)
		return p != nil && c.predecessorOf(desc) == p && c.newer(desc, wl)
	})
}

// supersededIn reports whether a non-evicted descendant of wl supersedes it
// (see ReplacementSupersedes).
func (c sliceChain) supersededIn(wl *kueue.Workload) bool {
	return slices.ContainsFunc(workloadPtrs(c.workloads), func(desc *kueue.Workload) bool {
		return desc != wl && !workload.IsEvicted(desc) && c.descendsFrom(desc, wl) && ReplacementSupersedes(desc, wl)
	})
}

// takenOverIn reports whether an admitted, non-evicted descendant of wl has
// taken over its Pods. It is stricter than supersededIn in both gate states: a
// replacement that only holds quota may still wait for admission checks, and
// the eviction of wl must reach the job reconciler until then.
func (c sliceChain) takenOverIn(wl *kueue.Workload) bool {
	return slices.ContainsFunc(workloadPtrs(c.workloads), func(desc *kueue.Workload) bool {
		return desc != wl && workload.IsAdmitted(desc) && !workload.IsEvicted(desc) && c.descendsFrom(desc, wl)
	})
}

// head returns the slice no other slice replaces. Several such slices is
// invalid, since a job has one scale-up in flight at a time.
func (c sliceChain) head() (*kueue.Workload, error) {
	replaced := sets.New[*kueue.Workload]()
	for i := range c.workloads {
		if p := c.predecessorOf(&c.workloads[i]); p != nil {
			replaced.Insert(p)
		}
	}
	var head *kueue.Workload
	for i := range c.workloads {
		wl := &c.workloads[i]
		if replaced.Has(wl) {
			continue
		}
		if head != nil {
			return nil, fmt.Errorf("unexpected workload-slices count: %d", len(c.workloads))
		}
		head = wl
	}
	if head == nil {
		return nil, fmt.Errorf("no workload slice heads the replacement chain of %d slices", len(c.workloads))
	}
	return head, nil
}

func workloadPtrs(workloads []kueue.Workload) []*kueue.Workload {
	ptrs := make([]*kueue.Workload, len(workloads))
	for i := range workloads {
		ptrs[i] = &workloads[i]
	}
	return ptrs
}

// ReplacementChainHead returns the slice a new scale-up slice replaces. That
// is the latest admitted, non-evicted slice when there is one: its Pods and
// topology assignment are what the new slice takes over, and a replacement of
// it still waiting for admission when the job scales again is superseded by
// the new slice and finished by normalizeActiveSlices. Otherwise it is the
// slice no other slice replaces.
func ReplacementChainHead(workloads []kueue.Workload) (*kueue.Workload, error) {
	chain := newSliceChain(workloads)
	var latest *kueue.Workload
	for i := len(workloads) - 1; i >= 0; i-- {
		wl := &workloads[i]
		if !workload.IsAdmitted(wl) || workload.IsEvicted(wl) {
			continue
		}
		// Two admitted slices exist briefly after the replacement is admitted
		// and before the predecessor is finished; the predecessor is the one the
		// other links to, whatever their order within the same second.
		if latest == nil || chain.linksTo(wl, latest) {
			latest = wl
		}
	}
	if latest != nil {
		return latest, nil
	}
	return chain.head()
}

// keptPredecessorOf returns the admitted, non-evicted slice that wl descends
// from when wl was evicted before it was ever admitted, or nil. Such a
// replacement never owned a Pod and its predecessor keeps the job running, so
// its eviction must not reach the job reconciler, which would stop the job.
// Always nil with ElasticJobsViaWorkloadSlicesReplaceAtAdmission disabled.
func (c sliceChain) keptPredecessorOf(wl *kueue.Workload) *kueue.Workload {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission) || !workload.IsEvicted(wl) || workload.IsAdmitted(wl) {
		return nil
	}
	return c.admittedAncestorOf(wl)
}

// isRetrying reports whether an evicted slice is still active (an admission
// check Retry or a preemption) rather than deactivated.
func isRetrying(wl *kueue.Workload) bool {
	return workload.IsActive(wl) && !workload.IsEvictedByDeactivation(wl)
}

// retryingReplacementOf returns the replacement among workloads that keeps
// predecessor (see keptPredecessorOf) and is still active, or nil. It is kept
// pending rather than finished so that its admission check retry count and
// backoff survive.
func retryingReplacementOf(predecessor *kueue.Workload, workloads []kueue.Workload) *kueue.Workload {
	chain := newSliceChain(workloads)
	for i := range workloads {
		if wl := &workloads[i]; isRetrying(wl) && chain.keptPredecessorOf(wl) == predecessor {
			return wl
		}
	}
	return nil
}

// normalizeActiveSlices enforces the workload slice invariant:
//   - One non-evicted admitted workload (latestWithQuotaReservation)
//   - At most one non-evicted pending replacement that directly replaces it
//   - When no non-evicted admitted workload exists, the newest non-evicted
//     workload is kept
//   - Evicted workloads are finished (they hold quota that must be released),
//     except a replacement evicted before admission whose predecessor is kept
//     (see keptPredecessorOf): if still active it stays pending, otherwise it is
//     finished with WorkloadSliceScaleUpRejected and reported to
//     onScaleUpRejected (if not nil).
func normalizeActiveSlices(
	ctx context.Context,
	clnt client.Client,
	clk clock.Clock,
	workloads []kueue.Workload,
	jobCounts workload.PodSetsCounts,
	onScaleUpRejected func(replacement *kueue.Workload),
) (*kueue.Workload, error) {
	log := ctrl.LoggerFrom(ctx)

	chain := newSliceChain(workloads)
	chain.jobCounts = jobCounts

	// Find the admitted slice at the base of the replacement chain and the
	// pending replacement at its head.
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
		// A replacement that holds quota but does not supersede its admitted
		// ancestor yet (admission checks or a delayed topology request are
		// pending) is picked up as pendingReplacement below and must not displace
		// the ancestor here.
		if ancestor := chain.admittedAncestorOf(wl); ancestor != nil && !ReplacementSupersedes(wl, ancestor) {
			continue
		}
		// Skip if superseded by a replacement.
		if chain.supersededIn(wl) {
			continue
		}
		latestWithQuotaReservation = wl
	}

	if latestWithQuotaReservation != nil {
		// The newest non-evicted slice descending from it. Intermediate links
		// and older siblings (superseded by a later scale-up) are finished below.
		for i := range workloads {
			wl := &workloads[i]
			if workload.IsEvicted(wl) || wl == latestWithQuotaReservation || !chain.descendsFrom(wl, latestWithQuotaReservation) {
				continue
			}
			if pendingReplacement == nil || chain.newer(wl, pendingReplacement) {
				pendingReplacement = wl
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
		if chain.replacedBy(wl) {
			reason, message = kueue.WorkloadSliceReplaced, "Replaced to accommodate a new workload slice"
		}
		if predecessor := chain.keptPredecessorOf(wl); predecessor != nil && predecessor == selectedWorkload {
			if isRetrying(wl) {
				log.V(3).Info("Keeping scale-up replacement evicted before admission", "workload", klog.KObj(wl), "predecessor", klog.KObj(predecessor))
				continue
			}
			// The finished replacement is the record of the rejection (see RejectedScaleUpOf).
			reason, message = WorkloadSliceScaleUpRejected, "The scale-up replacement was rejected before admission; the admitted slice is kept"
		}
		if err := workload.Finish(ctx, clnt, wl, reason, message, clk); err != nil {
			return nil, err
		}
		log.V(3).Info("Finished workload slice", "workload", klog.KObj(wl), "reason", reason)
		if reason == WorkloadSliceScaleUpRejected && onScaleUpRejected != nil {
			onScaleUpRejected(wl)
		}
	}

	return selectedWorkload, nil
}

// WorkloadSliceScaleUpRejected is the Finished reason of a replacement slice
// that was rejected before it was admitted (see RejectedScaleUpOf).
const WorkloadSliceScaleUpRejected = "WorkloadSliceScaleUpRejected"

// formatPodSetCounts renders counts as "<podset>=<count>,..." sorted by name,
// for events and logs.
func formatPodSetCounts(counts workload.PodSetsCounts) string {
	parts := make([]string, 0, len(counts))
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%s=%d", name, counts[name]))
	}
	return strings.Join(parts, ",")
}

// RejectedScaleUpOf returns a slice among workloads that is finished with
// WorkloadSliceScaleUpRejected, replaces admitted and has PodSet counts equal
// to counts, or nil. It records that this scale-up was rejected before
// admission, and the scale-up is not requested again until the record is gone
// (deleted by hand or through objectRetentionPolicies.workloads); one being
// deleted still counts, since a replacement for an unchanged job reuses its
// name. Always nil with ElasticJobsViaWorkloadSlicesReplaceAtAdmission disabled.
func RejectedScaleUpOf(admitted *kueue.Workload, counts workload.PodSetsCounts, workloads []kueue.Workload) *kueue.Workload {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlicesReplaceAtAdmission) || admitted == nil {
		return nil
	}
	admittedKey := workload.Key(admitted)
	for i := range workloads {
		wl := &workloads[i]
		finished := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadFinished)
		replaced := ReplacementForKey(wl)
		if finished != nil && finished.Status == metav1.ConditionTrue && finished.Reason == WorkloadSliceScaleUpRejected &&
			replaced != nil && *replaced == admittedKey && counts.EqualTo(workload.ExtractPodSetCountsFromWorkload(wl)) {
			return wl
		}
	}
	return nil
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
