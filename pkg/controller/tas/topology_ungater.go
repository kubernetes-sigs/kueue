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

package tas

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utilclient "sigs.k8s.io/kueue/pkg/util/client"
	"sigs.k8s.io/kueue/pkg/util/expectations"
	utillogging "sigs.k8s.io/kueue/pkg/util/logging"
	"sigs.k8s.io/kueue/pkg/util/parallelize"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltasranks "sigs.k8s.io/kueue/pkg/util/tas/ranks"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	errPendingUngateOps   = errors.New("pending ungate operations")
	errShrinkNodeNotFound = errors.New("survivor Node not found during elastic shrink")
	errNoPodIndexLabel    = errors.New("no Pod index label on the PodSet")
	errRankNotBelowLimit  = errors.New("rank is not below the kept slots")
)

type topologyUngaterOptions struct {
	clock clock.Clock
}

type topologyUngaterOption func(options *topologyUngaterOptions)

func WithClock(clock clock.Clock) topologyUngaterOption {
	return func(opts *topologyUngaterOptions) {
		opts.clock = clock
	}
}

var defaultOptions = topologyUngaterOptions{
	clock: clock.RealClock{},
}

type topologyUngater struct {
	client            client.Client
	clock             clock.Clock
	expectationsStore *expectations.Store
	roleTracker       *roletracker.RoleTracker
	customLabels      *metrics.CustomLabels
}

type podWithUngateInfo struct {
	pod        *corev1.Pod
	nodeLabels map[string]string
}

type podWithDomain struct {
	pod      *corev1.Pod
	domainID utiltas.TopologyDomainID
}

var _ reconcile.Reconciler = (*topologyUngater)(nil)
var _ predicate.TypedPredicate[*kueue.Workload] = (*topologyUngater)(nil)

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/status,verbs=get;patch

func newTopologyUngater(c client.Client, roleTracker *roletracker.RoleTracker, customLabels *metrics.CustomLabels, opts ...topologyUngaterOption) *topologyUngater {
	options := defaultOptions
	for _, opt := range opts {
		opt(&options)
	}
	return &topologyUngater{
		client:            c,
		clock:             options.clock,
		expectationsStore: expectations.NewStore(TASTopologyUngater),
		roleTracker:       roleTracker,
		customLabels:      customLabels,
	}
}

func (r *topologyUngater) setupWithManager(mgr ctrl.Manager, cfg *configapi.Configuration) (string, error) {
	podHandler := podHandler{
		expectationsStore: r.expectationsStore,
	}
	return TASTopologyUngater, builder.TypedControllerManagedBy[reconcile.Request](mgr).
		Named("tas_topology_ungater").
		WatchesRawSource(source.TypedKind(
			mgr.GetCache(),
			&kueue.Workload{},
			handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, wl *kueue.Workload) []reconcile.Request {
				return []reconcile.Request{{
					Namespace: wl.Namespace,
					Name:      podsSliceName(wl)}}
			}),
			r,
		)).
		Watches(&corev1.Pod{}, &podHandler).
		WithOptions(controller.Options{
			NeedLeaderElection:      new(false),
			MaxConcurrentReconciles: mgr.GetControllerOptions().GroupKindConcurrency[kueue.SchemeGroupVersion.WithKind("Workload").GroupKind().String()],
		}).
		WithLogConstructor(roletracker.NewLogConstructor(r.roleTracker, TASTopologyUngater)).
		Complete(core.WithLeadingManager(mgr, r, &kueue.Workload{}, cfg))
}

var _ handler.EventHandler = (*podHandler)(nil)

type podHandler struct {
	expectationsStore *expectations.Store
}

func (h *podHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForPod(ctx, e.Object, false, q)
}

func (h *podHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForPod(ctx, e.ObjectNew, false, q)
}

func (h *podHandler) Delete(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.queueReconcileForPod(ctx, e.Object, true, q)
}

func (h *podHandler) Generic(context.Context, event.GenericEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *podHandler) queueReconcileForPod(ctx context.Context, object client.Object, deleted bool, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	pod, isPod := object.(*corev1.Pod)
	if !isPod {
		return
	}
	if !utiltas.IsTAS(pod) {
		// skip non-TAS pods
		return
	}
	key := workloadslicing.KeyForPod(pod)
	if key == nil {
		return
	}
	// Observe and enqueue by the stable chain identity, even after slice rollover.
	if !utilpod.HasGate(pod, kueue.TopologySchedulingGate) || deleted {
		h.expectationsStore.ObservedUID(ctrl.LoggerFrom(ctx), *key, pod.UID)
	}
	q.AddAfter(reconcile.Request{NamespacedName: *key}, constants.UpdatesBatchPeriod)
}

func (r *topologyUngater) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile Topology Ungater")

	// Pods may still reference the initial slice after a replacement is admitted.
	// Resolve on every reconcile so late Pod events and retries use current capacity.
	wl, err := workloadslicing.FindActiveWorkload(ctx, r.client, req.NamespacedName, true)
	if err != nil || wl == nil {
		return reconcile.Result{}, err
	}
	if workload.IsFinished(wl) || workload.IsEvicted(wl) || !shouldReconcileWorkload(wl) {
		return reconcile.Result{}, nil
	}
	admittedVariant, err := r.admittedVariant(ctx, wl)
	if err != nil {
		return reconcile.Result{}, err
	}
	workloadSliceName := workloadslicing.SliceName(wl)
	sliceKey := types.NamespacedName{Namespace: wl.Namespace, Name: workloadSliceName}
	if !r.expectationsStore.Satisfied(log, sliceKey) {
		log.V(3).Info("There are pending ungate operations")
		return reconcile.Result{}, errPendingUngateOps
	}

	var shrinkErr error
	if features.Enabled(features.ElasticJobsViaWorkloadSlicesWithTAS) && workload.IsElasticWorkload(wl) {
		var updated bool
		updated, shrinkErr = r.reconcileElasticShrink(ctx, wl, admittedVariant)
		// Retry a missing Node without blocking other PodSets from ungating.
		if updated || (shrinkErr != nil && !errors.Is(shrinkErr, errShrinkNodeNotFound)) {
			return reconcile.Result{}, shrinkErr
		}
	}

	psNameToTopologyRequest := workload.PodSetNameToTopologyRequest(wl)
	allToUngate := make([]podWithUngateInfo, 0)
	rankOffsets := utiltasranks.PodSetRankOffsets(wl.Status.Admission.PodSetAssignments, psNameToTopologyRequest)
	lendFreeCapacity := features.Enabled(features.ElasticJobsViaWorkloadSlicesWithTAS) && workload.IsElasticWorkload(wl)
	for _, psa := range wl.Status.Admission.PodSetAssignments {
		toUngate, err := r.podsToUngateForPodSet(ctx, wl, admittedVariant, workloadSliceName, &psa,
			psNameToTopologyRequest[psa.Name], rankOffsets[psa.Name], lendFreeCapacity)
		if err != nil {
			return reconcile.Result{}, err
		}
		allToUngate = append(allToUngate, toUngate...)
	}

	if len(allToUngate) == 0 {
		return reconcile.Result{}, shrinkErr
	}

	log.V(4).Info("Identified pods to ungate", "count", len(allToUngate))
	return reconcile.Result{}, errors.Join(shrinkErr, r.ungatePods(ctx, wl, sliceKey, allToUngate))
}

func (r *topologyUngater) podsToUngateForPodSet(
	ctx context.Context,
	wl *kueue.Workload,
	admittedVariant *kueue.Workload,
	workloadSliceName string,
	psa *kueue.PodSetAssignment,
	psReq *kueue.PodSetTopologyRequest,
	rankOffset int32,
	lendFreeCapacity bool) ([]podWithUngateInfo, error) {
	if psa.TopologyAssignment == nil {
		return nil, nil
	}
	log := ctrl.LoggerFrom(ctx)

	pods, err := r.podsForPodSet(ctx, wl.Namespace, workloadSliceName, psa)
	if err != nil {
		err = fmt.Errorf("listing Pods for PodSet %s: %w", psa.Name, err)
		return nil, utillogging.ErrorWithValues(err, "podSet", psa.Name)
	}
	gatedPodsToDomains, err := assignGatedPodsToDomains(log, psa, pods, psReq, rankOffset, lendFreeCapacity)
	if err != nil {
		return nil, err
	}
	gatedPodsToDomains = withoutPodsOnUnhealthyNodes(log, wl, admittedVariant, psa, gatedPodsToDomains)
	if len(gatedPodsToDomains) == 0 {
		return nil, nil
	}
	toUngate := podsToUngateInfo(psa, gatedPodsToDomains)
	log.V(4).Info("Identified pods to ungate for podSet", "podSet", psa.Name, "count", len(toUngate))
	return toUngate, nil
}

// withoutPodsOnUnhealthyNodes drops the pods assigned to a node that is
// recorded in Status.UnhealthyNodes.
// While a node is recorded in Status.UnhealthyNodes the assignment still
// points at it until the scheduler's second pass swaps in a replacement
// domain. Gated pods must not be ungated onto such a node in the
// meantime: they can never schedule there, and the node controller then
// terminates them with UnschedulableOnAssignedNode, so every recreated
// pod is killed again immediately. Leaving them gated lets them wait for
// the replacement domain and be ungated onto a healthy node instead.
//
// A ConcurrentAdmission Parent copies the topology assignment of its admitted
// Variant, but a failed node is recorded and replaced only on the Variant.
// For a Parent, the pods assigned to a node recorded on the admitted Variant,
// or to a domain the Variant has already replaced and the Parent has not
// copied yet, are left gated too.
func withoutPodsOnUnhealthyNodes(
	log logr.Logger,
	wl *kueue.Workload,
	admittedVariant *kueue.Workload,
	psa *kueue.PodSetAssignment,
	gatedPodsToDomains []podWithDomain) []podWithDomain {
	replaced := replacedDomains(psa, admittedVariant)
	if !workload.HasUnhealthyNodes(wl) && !workload.HasUnhealthyNodes(admittedVariant) && len(replaced) == 0 {
		return gatedPodsToDomains
	}
	levels := psa.TopologyAssignment.Levels
	return slices.DeleteFunc(gatedPodsToDomains, func(pd podWithDomain) bool {
		if replaced.Has(pd.domainID) {
			log.V(3).Info("Skipping ungate; the domain is replaced in the admitted Variant and not yet in the Parent",
				"pod", klog.KObj(pd.pod), "domainID", pd.domainID, "variant", klog.KObj(admittedVariant))
			return true
		}
		nodeName, ok := utiltas.NodeNameFromDomainID(levels, pd.domainID)
		if !ok {
			return false
		}
		if !workload.HasUnhealthyNode(wl, nodeName) &&
			(admittedVariant == nil || !workload.HasUnhealthyNode(admittedVariant, nodeName)) {
			return false
		}
		log.V(3).Info("Skipping ungate; the assigned node is unhealthy and awaiting replacement",
			"pod", klog.KObj(pd.pod), "domainID", pd.domainID, "nodeHostname", nodeName)
		return true
	})
}

// replacedDomains returns the domains of the Parent's PodSet assignment psa
// that its admitted Variant no longer has, because the Variant got a
// replacement that is not copied to the Parent yet.
func replacedDomains(psa *kueue.PodSetAssignment, admittedVariant *kueue.Workload) sets.Set[utiltas.TopologyDomainID] {
	if admittedVariant == nil || admittedVariant.Status.Admission == nil {
		return nil
	}
	variantAssignments := admittedVariant.Status.Admission.PodSetAssignments
	i := slices.IndexFunc(variantAssignments, func(a kueue.PodSetAssignment) bool { return a.Name == psa.Name })
	if i < 0 || !maps.Equal(psa.Flavors, variantAssignments[i].Flavors) || variantAssignments[i].TopologyAssignment == nil {
		return nil
	}
	variantDomains := sets.New(slices.Collect(utiltas.DomainIDs(variantAssignments[i].TopologyAssignment))...)
	return sets.New(slices.Collect(utiltas.DomainIDs(psa.TopologyAssignment))...).Difference(variantDomains)
}

// admittedVariant returns the admitted Variant whose flavors the ConcurrentAdmission
// Parent wl is admitted with, or nil when wl is not a Parent or no such Variant
// is admitted. During a migration two Variants can be admitted at the same time.
func (r *topologyUngater) admittedVariant(ctx context.Context, wl *kueue.Workload) (*kueue.Workload, error) {
	if !features.Enabled(features.ConcurrentAdmission) || !concurrentadmission.IsParent(wl) {
		return nil, nil
	}
	var variants kueue.WorkloadList
	if err := r.client.List(ctx, &variants, client.InNamespace(wl.Namespace),
		client.MatchingFields{coreindexer.OwnerReferenceUID: string(wl.UID)}); err != nil {
		return nil, err
	}
	for i := range variants.Items {
		v := &variants.Items[i]
		if workload.IsAdmitted(v) && sameFlavors(wl.Status.Admission, v.Status.Admission) {
			return v, nil
		}
	}
	return nil, nil
}

// sameFlavors reports whether every PodSet of parent is assigned the same
// flavors in variant.
func sameFlavors(parent, variant *kueue.Admission) bool {
	if parent == nil || variant == nil {
		return false
	}
	for _, p := range parent.PodSetAssignments {
		i := slices.IndexFunc(variant.PodSetAssignments, func(a kueue.PodSetAssignment) bool { return a.Name == p.Name })
		if i < 0 || !maps.Equal(p.Flavors, variant.PodSetAssignments[i].Flavors) {
			return false
		}
	}
	return true
}

func (r *topologyUngater) ungatePods(ctx context.Context, wl *kueue.Workload, sliceKey types.NamespacedName, allToUngate []podWithUngateInfo) error {
	log := ctrl.LoggerFrom(ctx)
	podsToUngateUIDs := utilslices.Map(allToUngate, func(p *podWithUngateInfo) types.UID { return p.pod.UID })
	r.expectationsStore.ExpectUIDs(log, sliceKey, podsToUngateUIDs)

	errs := make([]error, len(allToUngate))
	_ = parallelize.Until(ctx, len(allToUngate), func(i int) error {
		podWithUngateInfo := &allToUngate[i]
		var ungated bool
		e := utilclient.Patch(ctx, r.client, podWithUngateInfo.pod, func() (bool, error) {
			ungated = utilpod.Ungate(podWithUngateInfo.pod, kueue.TopologySchedulingGate)
			if ungated {
				if podWithUngateInfo.pod.Spec.NodeSelector == nil {
					podWithUngateInfo.pod.Spec.NodeSelector = make(map[string]string)
				}
				maps.Copy(podWithUngateInfo.pod.Spec.NodeSelector, podWithUngateInfo.nodeLabels)
			}
			return ungated, nil
		})
		if e != nil {
			// We won't observe this cleanup in the event handler.
			r.expectationsStore.ObservedUID(log, sliceKey, podWithUngateInfo.pod.UID)
			e = fmt.Errorf("ungating pod %s: %w", klog.KObj(podWithUngateInfo.pod), e)
			errs[i] = utillogging.ErrorWithValues(e, "pod", klog.KObj(podWithUngateInfo.pod))
			return nil
		}
		if !ungated {
			// We don't expect an event in this case.
			r.expectationsStore.ObservedUID(log, sliceKey, podWithUngateInfo.pod.UID)
		} else {
			log.V(3).Info("Ungated pod", "pod", klog.KObj(podWithUngateInfo.pod), "nodeLabels", podWithUngateInfo.nodeLabels)
			utilpod.RecordPodSchedulingGateRemovalSeconds(r.clock, kueue.TopologySchedulingGate, wl, utilpod.IsPodGroup(podWithUngateInfo.pod), r.customLabels, r.roleTracker)
		}
		return nil
	})
	return errors.Join(errs...)
}

// reconcileElasticShrink releases domains only after the remaining Pods account
// for the requested size after reclaim.
func (r *topologyUngater) reconcileElasticShrink(ctx context.Context, wl *kueue.Workload, admittedVariant *kueue.Workload) (bool, error) {
	// Node recovery needs the assignment to find and clear unhealthyNodes entries.
	if workload.HasUnhealthyNodes(wl) || workload.HasUnhealthyNodes(admittedVariant) {
		return false, nil
	}
	before := wl
	wl = wl.DeepCopy()
	counts := workload.PodSetsCountsAfterReclaim(wl)
	psNameToTopologyRequest := workload.PodSetNameToTopologyRequest(wl)
	rankOffsets := utiltasranks.PodSetRankOffsets(wl.Status.Admission.PodSetAssignments, psNameToTopologyRequest)
	changed := false
	var nodeNotFoundErr error
	for i := range wl.Status.Admission.PodSetAssignments {
		psa := &wl.Status.Admission.PodSetAssignments[i]
		if psa.TopologyAssignment == nil {
			continue
		}
		trimmed, err := r.trimPodSetTopologyAssignment(ctx, wl, psa, counts[psa.Name], psNameToTopologyRequest[psa.Name], rankOffsets[psa.Name])
		if errors.Is(err, errShrinkNodeNotFound) {
			// A PodSet whose survivor Node is gone stays whole, and the error requests a retry.
			nodeNotFoundErr = errors.Join(nodeNotFoundErr, err)
			continue
		}
		if err != nil {
			// A hard error is returned alone, so Reconcile exits before ungating.
			return false, err
		}
		changed = changed || trimmed
	}
	if !changed {
		return false, nodeNotFoundErr
	}
	if admittedVariant != nil {
		// The admitted Variant owns the reservation of a ConcurrentAdmission Parent,
		// and its topology assignment is copied to the Parent, so shrink the Variant.
		shrunk := false
		err := workloadpatching.PatchAdmissionStatus(ctx, r.client, admittedVariant, r.clock, func(current *kueue.Workload) (bool, error) {
			shrunk = shrinkTopologyAssignments(current, before.Status.Admission.PodSetAssignments, wl.Status.Admission.PodSetAssignments)
			return shrunk, nil
		})
		return err == nil && shrunk, err
	}
	// A concurrent resize or readmission invalidates the Pod observation.
	err := workloadpatching.PatchAdmissionStatus(ctx, r.client, before, r.clock, func(current *kueue.Workload) (bool, error) {
		current.Status.Admission = wl.Status.Admission
		return true, nil
	})
	return err == nil, cmp.Or(err, nodeNotFoundErr)
}

// trimPodSetTopologyAssignment releases the topology capacity that the remaining Pods of psa no longer need.
// It keeps psa whole while its Pods cannot be accounted to the assignment, and reports whether it trimmed psa.
func (r *topologyUngater) trimPodSetTopologyAssignment(ctx context.Context, wl *kueue.Workload, psa *kueue.PodSetAssignment,
	count int32, psReq *kueue.PodSetTopologyRequest, rankOffset int32) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	sliceSize := utiltas.OutermostSliceSize(psReq)
	// A slice PodSet keeps whole slices, so it rounds the count up to the slice size.
	// An unset slice size (0) is treated as unsliced.
	sliced := count > 0 && sliceSize > 1
	keep := count
	if sliced {
		keep = (count + sliceSize - 1) / sliceSize * sliceSize
	}
	total := utiltas.TotalPodCount(psa.TopologyAssignment)
	if keep >= total {
		return false, nil
	}
	pods, err := workloadslicing.ListPodsForWorkloadSlice(ctx, r.client, wl.Namespace, workloadslicing.SliceName(wl),
		client.MatchingLabels{constants.PodSetLabel: string(psa.Name)})
	if err != nil {
		return false, err
	}
	pods = slices.DeleteFunc(pods, utilpod.IsTerminated)
	// Include terminating Pods until they disappear or become terminal.
	// Fewer Pods may be a transient observation before replacements arrive.
	if len(pods) != int(count) {
		return false, nil
	}
	if sliced {
		// Ranks are required by design: without them nothing is released,
		// even when the kept slices would already cover every remaining Pod.
		if err := checkRanksBelow(psa, pods, psReq, rankOffset, keep); err != nil {
			log.V(3).Info("Keeping the topology slices of a PodSet without usable Pod ranks", "podSet", psa.Name, "error", err)
			return false, nil
		}
	}
	assignment := utiltas.InternalFrom(psa.TopologyAssignment)
	podCounts, ok, err := r.podCountsPerDomain(ctx, assignment, pods)
	if err != nil || !ok {
		return false, err
	}
	if !releaseUnusedSlices(assignment, podCounts, sliceSize) {
		return false, nil
	}
	if count == 0 {
		psa.TopologyAssignment = nil
	} else {
		psa.TopologyAssignment = utiltas.V1Beta2From(assignment)
	}
	return true, nil
}

// podCountsPerDomain counts the Pods in each domain of the assignment. It reports false while a Pod cannot be
// accounted to the assignment: it is unbound, or its Node lacks a topology label, is outside the assignment or
// is in a domain that is already full.
func (r *topologyUngater) podCountsPerDomain(ctx context.Context, assignment *utiltas.TopologyAssignment, pods []*corev1.Pod) ([]int32, bool, error) {
	domainIndexes := make(map[utiltas.TopologyDomainID]int, len(assignment.Domains))
	for i, domain := range assignment.Domains {
		domainIndexes[utiltas.DomainID(domain.Values)] = i
	}
	podCounts := make([]int32, len(assignment.Domains))
	for _, pod := range pods {
		if pod.Spec.NodeName == "" {
			return nil, false, nil
		}
		node := &corev1.Node{}
		if err := r.client.Get(ctx, types.NamespacedName{Name: pod.Spec.NodeName}, node); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, false, errors.Join(errShrinkNodeNotFound, err)
			}
			return nil, false, err
		}
		for _, level := range assignment.Levels {
			if _, found := node.Labels[level]; !found {
				return nil, false, nil
			}
		}
		i, found := domainIndexes[utiltas.DomainID(utiltas.LevelValues(assignment.Levels, node.Labels))]
		if !found || podCounts[i] == assignment.Domains[i].Count {
			return nil, false, nil
		}
		podCounts[i]++
	}
	return podCounts, true, nil
}

// checkRanksBelow returns why the Pods cannot be kept by rank: a Pod without a rank, or a rank not below limit.
func checkRanksBelow(psa *kueue.PodSetAssignment, pods []*corev1.Pod, psReq *kueue.PodSetTopologyRequest, rankOffset, limit int32) error {
	if psReq.PodIndexLabel == nil {
		return errNoPodIndexLabel
	}
	// ReadRanksForLabels applies the Pods' index offset annotation over rankOffset.
	ranks, err := utiltasranks.ReadRanksForLabels(psa, pods, psReq, rankOffset)
	if err != nil {
		return err
	}
	for rank, pod := range ranks {
		if rank >= int(limit) {
			return fmt.Errorf("%w: rank %d of Pod %s, limit %d", errRankNotBelowLimit, rank, klog.KObj(pod), limit)
		}
	}
	return nil
}

// releaseUnusedSlices lowers the domain counts of the assignment to the slots that podCounts needs. With a
// sliceSize above 1, it keeps each slice of sliceSize slots, in assignment order, that holds a needed slot,
// so the kept slices need not lead the assignment after a regrow. It reports whether it released any slot.
func releaseUnusedSlices(assignment *utiltas.TopologyAssignment, podCounts []int32, sliceSize int32) bool {
	keptSlots := podCounts
	if sliceSize > 1 {
		// The index of the domain of each slot.
		slotDomains := make([]int, 0, utiltas.CountPodsInAssignment(assignment))
		for i, domain := range assignment.Domains {
			for range domain.Count {
				slotDomains = append(slotDomains, i)
			}
		}
		keptSlots = make([]int32, len(assignment.Domains))
		for sliceDomains := range slices.Chunk(slotDomains, int(sliceSize)) {
			if slices.ContainsFunc(sliceDomains, func(i int) bool { return keptSlots[i] < podCounts[i] }) {
				for _, i := range sliceDomains {
					keptSlots[i]++
				}
			}
		}
	}
	released := false
	for i := range assignment.Domains {
		if keptSlots[i] < assignment.Domains[i].Count {
			assignment.Domains[i].Count = keptSlots[i]
			released = true
		}
	}
	if !released {
		return false
	}
	assignment.Domains = slices.DeleteFunc(assignment.Domains, func(domain utiltas.TopologyDomainAssignment) bool { return domain.Count == 0 })
	return true
}

// shrinkTopologyAssignments replaces the topology assignments of variant that
// the Parent shrank from original to shrunk. It does nothing while a changed
// assignment of variant differs from original, because the Variant may have
// replaced a node that is not copied to the Parent yet.
func shrinkTopologyAssignments(variant *kueue.Workload, original, shrunk []kueue.PodSetAssignment) bool {
	if variant.Status.Admission == nil {
		return false
	}
	variantAssignments := variant.Status.Admission.PodSetAssignments
	changed := make(map[int]*kueue.TopologyAssignment)
	for i := range shrunk {
		if equality.Semantic.DeepEqual(original[i].TopologyAssignment, shrunk[i].TopologyAssignment) {
			continue
		}
		j := slices.IndexFunc(variantAssignments, func(a kueue.PodSetAssignment) bool { return a.Name == shrunk[i].Name })
		if j < 0 || !maps.Equal(variantAssignments[j].Flavors, shrunk[i].Flavors) ||
			!equality.Semantic.DeepEqual(variantAssignments[j].TopologyAssignment, original[i].TopologyAssignment) {
			return false
		}
		changed[j] = shrunk[i].TopologyAssignment
	}
	for j, ta := range changed {
		variantAssignments[j].TopologyAssignment = ta.DeepCopy()
	}
	return len(changed) > 0
}

func (r *topologyUngater) Create(event event.TypedCreateEvent[*kueue.Workload]) bool {
	return shouldReconcileWorkload(event.Object)
}

func (r *topologyUngater) Delete(event event.TypedDeleteEvent[*kueue.Workload]) bool {
	return shouldReconcileWorkload(event.Object)
}

func (r *topologyUngater) Update(event event.TypedUpdateEvent[*kueue.Workload]) bool {
	// The Parent's Pods stay gated while a node is unhealthy on the admitted Variant,
	// and the Parent is not updated when the node recovers without a replacement.
	if features.Enabled(features.ConcurrentAdmission) && concurrentadmission.IsVariant(event.ObjectNew) {
		return workload.IsAdmittedByTAS(event.ObjectNew) &&
			!equality.Semantic.DeepEqual(event.ObjectOld.Status.UnhealthyNodes, event.ObjectNew.Status.UnhealthyNodes)
	}
	return shouldReconcileWorkload(event.ObjectNew)
}

func (r *topologyUngater) Generic(event.TypedGenericEvent[*kueue.Workload]) bool {
	return false
}

// podsSliceName returns the slice name that the Pods of wl are indexed by.
// The Pods of a ConcurrentAdmission Variant belong to its Parent.
func podsSliceName(wl *kueue.Workload) string {
	if _, found := wl.Annotations[kueue.WorkloadSliceNameAnnotation]; !found && features.Enabled(features.ConcurrentAdmission) {
		if parent := concurrentadmission.GetParentWorkloadName(wl); parent != "" {
			return parent
		}
	}
	return workloadslicing.SliceName(wl)
}

func shouldReconcileWorkload(wl *kueue.Workload) bool {
	if features.Enabled(features.ConcurrentAdmission) {
		return workload.IsAdmittedByTAS(wl) && !concurrentadmission.IsVariant(wl)
	}
	return workload.IsAdmittedByTAS(wl)
}

func (r *topologyUngater) podsForPodSet(ctx context.Context, ns, workloadSliceName string, psa *kueue.PodSetAssignment) ([]*corev1.Pod, error) {
	log := ctrl.LoggerFrom(ctx)
	pods, err := workloadslicing.ListPodsForWorkloadSlice(ctx, r.client, ns, workloadSliceName,
		client.MatchingLabels{constants.PodSetLabel: string(psa.Name)})
	if err != nil {
		return nil, err
	}
	assignedDomains := sets.New(slices.Collect(utiltas.DomainIDs(psa.TopologyAssignment))...)
	result := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if utilpod.IsTerminated(pod) {
			// ignore failed or succeeded pods as they need to be replaced, and
			// so we don't want to count them as already ungated Pods.
			continue
		}
		if utilpod.HasGate(pod, kueue.TopologySchedulingGate) && utilpod.HasGate(pod, kueue.ElasticJobSchedulingGate) {
			// ElasticJobUngater selects the pods first. Wait for it, so both ungaters pick the same pod.
			log.V(4).Info("Skipping pod that still has the elastic job scheduling gate", "pod", klog.KObj(pod))
			continue
		}
		if !utilpod.HasGate(pod, kueue.TopologySchedulingGate) {
			domainID := utiltas.DomainID(utiltas.LevelValues(psa.TopologyAssignment.Levels, pod.Spec.NodeSelector))
			if !assignedDomains.Has(domainID) {
				// ignore ungated pods assigned to domains outside the current
				// TopologyAssignment (e.g. pods stuck terminating on a failed node
				// after node replacement or workload re-admission).
				log.V(3).Info("Ignoring ungated pod assigned to a domain outside the current TopologyAssignment",
					"pod", klog.KObj(pod), "domainID", domainID)
				continue
			}
		}
		result = append(result, pod)
	}
	return result, nil
}

func podsToUngateInfo(
	psa *kueue.PodSetAssignment,
	podToUngateWithDomain []podWithDomain) []podWithUngateInfo {
	domainIDToLabelValues := make(map[utiltas.TopologyDomainID][]string)
	for psaDomain := range utiltas.InternalSeqFrom(psa.TopologyAssignment) {
		domainID := utiltas.DomainID(psaDomain.Values)
		domainIDToLabelValues[domainID] = psaDomain.Values
	}
	toUngate := make([]podWithUngateInfo, len(podToUngateWithDomain))
	for i, pd := range podToUngateWithDomain {
		domainValues := domainIDToLabelValues[pd.domainID]
		nodeLabels := utiltas.NodeLabelsFromKeysAndValues(psa.TopologyAssignment.Levels, domainValues)
		toUngate[i] = podWithUngateInfo{
			pod:        pd.pod,
			nodeLabels: nodeLabels,
		}
	}
	return toUngate
}

func assignGatedPodsToDomains(
	log logr.Logger,
	psa *kueue.PodSetAssignment,
	pods []*corev1.Pod,
	psReq *kueue.PodSetTopologyRequest,
	offset int32,
	lendFreeCapacity bool) ([]podWithDomain, error) {
	rankToDomainID := rankToDomainID(psa.TopologyAssignment)
	rankToPod, ok, err := readRanksIfAvailable(log, psa, pods, psReq, offset, rankToDomainID, lendFreeCapacity)
	if err != nil {
		return nil, err
	}
	if ok {
		if lendFreeCapacity {
			return assignGatedPodsToDomainsByRanksLendingFreeCapacity(log, psa, pods, rankToPod, rankToDomainID), nil
		}
		return assignGatedPodsToDomainsByRanks(rankToPod, rankToDomainID), nil
	}
	return assignGatedPodsToDomainsGreedy(log, psa, pods), nil
}

func assignGatedPodsToDomainsByRanks(
	rankToGatedPod map[int]*corev1.Pod,
	rankToDomainID []utiltas.TopologyDomainID) []podWithDomain {
	toUngate := make([]podWithDomain, 0)
	for rank, pod := range rankToGatedPod {
		toUngate = append(toUngate, podWithDomain{
			pod:      pod,
			domainID: rankToDomainID[rank],
		})
	}
	return toUngate
}

// assignGatedPodsToDomainsByRanksLendingFreeCapacity places gated pods when some
// ranks may have no domain: an elastic scale-down truncates the assignment to the
// lowest ranks while the pods above the new count still exist, and an Indexed Job
// with completions above parallelism creates pods at higher completion indexes.
// A gated pod goes to its rank's domain only while that domain has free capacity,
// because a pod without a domain may still occupy it.
// The capacity left after that is lent in ascending rank order, first to the gated
// pods whose rank's domain is full, then to the gated pods without a domain.
func assignGatedPodsToDomainsByRanksLendingFreeCapacity(
	log logr.Logger,
	psa *kueue.PodSetAssignment,
	pods []*corev1.Pod,
	rankToPod map[int]*corev1.Pod,
	rankToDomainID []utiltas.TopologyDomainID) []podWithDomain {
	levelKeys := psa.TopologyAssignment.Levels
	freeCapacity := make(map[utiltas.TopologyDomainID]int32)
	for psaDomain := range utiltas.InternalSeqFrom(psa.TopologyAssignment) {
		freeCapacity[utiltas.DomainID(psaDomain.Values)] += psaDomain.Count
	}
	for _, pod := range pods {
		if !utilpod.HasGate(pod, kueue.TopologySchedulingGate) {
			freeCapacity[utiltas.DomainID(utiltas.LevelValues(levelKeys, pod.Spec.NodeSelector))]--
		}
	}
	toUngate := make([]podWithDomain, 0)
	var podsWithoutDomain, podsWithoutCapacity []*corev1.Pod
	for _, rank := range slices.Sorted(maps.Keys(rankToPod)) {
		pod := rankToPod[rank]
		if !utilpod.HasGate(pod, kueue.TopologySchedulingGate) {
			continue
		}
		if rank >= len(rankToDomainID) {
			podsWithoutDomain = append(podsWithoutDomain, pod)
			continue
		}
		domainID := rankToDomainID[rank]
		if freeCapacity[domainID] <= 0 {
			podsWithoutCapacity = append(podsWithoutCapacity, pod)
			continue
		}
		freeCapacity[domainID]--
		toUngate = append(toUngate, podWithDomain{pod: pod, domainID: domainID})
	}
	if len(podsWithoutDomain) == 0 && len(podsWithoutCapacity) == 0 {
		return toUngate
	}
	// Ranks without a domain are above every rank with one, so this keeps rank order.
	podsToLend := slices.Concat(podsWithoutCapacity, podsWithoutDomain)
	lentPodCount := 0
	// Assignment order is also the order of each domain's lowest rank.
	for psaDomain := range utiltas.InternalSeqFrom(psa.TopologyAssignment) {
		domainID := utiltas.DomainID(psaDomain.Values)
		for ; freeCapacity[domainID] > 0 && lentPodCount < len(podsToLend); lentPodCount++ {
			freeCapacity[domainID]--
			toUngate = append(toUngate, podWithDomain{pod: podsToLend[lentPodCount], domainID: domainID})
		}
	}
	log.V(3).Info("rank-based ordering left some pods without a domain or free capacity",
		"podsWithoutDomainCount", len(podsWithoutDomain), "lentPodCount", lentPodCount,
		"podsWithoutCapacityCount", len(podsWithoutCapacity), "assignedPodCount", len(rankToDomainID))
	return toUngate
}

func assignGatedPodsToDomainsGreedy(
	log logr.Logger,
	psa *kueue.PodSetAssignment,
	pods []*corev1.Pod) []podWithDomain {
	levelKeys := psa.TopologyAssignment.Levels
	gatedPods := make([]*corev1.Pod, 0)
	domainIDToUngatedCnt := make(map[utiltas.TopologyDomainID]int32)
	for _, pod := range pods {
		if utilpod.HasGate(pod, kueue.TopologySchedulingGate) {
			gatedPods = append(gatedPods, pod)
		} else {
			levelValues := utiltas.LevelValues(levelKeys, pod.Spec.NodeSelector)
			domainID := utiltas.DomainID(levelValues)
			domainIDToUngatedCnt[domainID]++
		}
	}
	log.V(5).Info("Searching pods to ungate",
		"podSet", psa.Name,
		"podSetCount", psa.Count,
		"domainIDToUngatedCount", domainIDToUngatedCnt,
		"levelKeys", levelKeys)
	toUngate := make([]podWithDomain, 0)
	for psaDomain := range utiltas.InternalSeqFrom(psa.TopologyAssignment) {
		domainID := utiltas.DomainID(psaDomain.Values)
		ungatedInDomainCnt := domainIDToUngatedCnt[domainID]
		remainingUngatedInDomain := max(psaDomain.Count-ungatedInDomainCnt, 0)
		if remainingUngatedInDomain > 0 {
			remainingGatedCnt := int32(max(len(gatedPods)-len(toUngate), 0))
			toUngateCnt := min(remainingUngatedInDomain, remainingGatedCnt)
			if toUngateCnt > 0 {
				podsToUngateInDomain := gatedPods[len(toUngate) : int32(len(toUngate))+toUngateCnt]
				for i := range podsToUngateInDomain {
					toUngate = append(toUngate, podWithDomain{
						pod:      podsToUngateInDomain[i],
						domainID: domainID,
					})
				}
			}
		}
	}
	return toUngate
}

// readRanksIfAvailable returns false when the pods cannot be placed by their ranks.
// With lendFreeCapacity, neither a pod whose rank has no domain in the topology
// assignment nor an ungated pod outside its rank's domain makes the whole PodSet
// fall back to greedy assignment.
func readRanksIfAvailable(log logr.Logger,
	psa *kueue.PodSetAssignment,
	pods []*corev1.Pod,
	psReq *kueue.PodSetTopologyRequest,
	offset int32,
	rankToDomainID []utiltas.TopologyDomainID,
	lendFreeCapacity bool) (map[int]*corev1.Pod, bool, error) {
	if psReq == nil || psReq.PodIndexLabel == nil {
		return nil, false, nil
	}
	result, err := utiltasranks.ReadRanksForLabels(psa, pods, psReq, offset)
	if err != nil {
		switch {
		case errors.Is(err, utiltasranks.ErrParseOffsetAnnotation):
			return nil, false, err
		case errors.Is(err, utilpod.ErrLabelNotFound):
			log.V(5).Info("pods missing index label for rank ordering", "error", err)
		case errors.Is(err, utiltasranks.ErrInvalidSubGroupCount):
			log.V(3).Info("invalid subGroupCount, falling back to greedy assignment", "error", err)
		default:
			log.Error(err, "failed to read rank information from pods")
		}
		return nil, false, nil
	}

	for rank, pod := range result {
		if lendFreeCapacity && rank >= len(rankToDomainID) {
			continue
		}
		if rank >= int(*psa.Count) || rank >= len(rankToDomainID) {
			// The assignment can cover fewer pods than the PodSet count (e.g. a slice size
			// that does not evenly divide it), and an Indexed Job with completions above
			// parallelism creates pods at ranks above the count.
			log.V(3).Info("pod rank is out of range for the assigned topology domains, falling back to greedy assignment",
				"pod", klog.KObj(pod), "rank", rank, "podSetCount", *psa.Count, "assignedPodCount", len(rankToDomainID))
			return nil, false, nil
		}
		// Lending ungates a pod into another rank's domain when its own domain is full,
		// and it counts free capacity from where the ungated pods run, so it does not
		// need them in their ranks' domains.
		if lendFreeCapacity || utilpod.HasGate(pod, kueue.TopologySchedulingGate) {
			continue
		}
		expectedDomainID := rankToDomainID[rank]
		levelKeys := psa.TopologyAssignment.Levels
		podLevelValues := utiltas.LevelValues(levelKeys, pod.Spec.NodeSelector)
		podDomainID := utiltas.DomainID(podLevelValues)

		if expectedDomainID != podDomainID {
			log.V(3).
				Info("There is a mismatch for a running pod between the domain expected based on the rank-based ordering, and the actual node selectors", "pod", klog.KObj(pod), "rank", rank, "expectedDomainID", expectedDomainID, "actualDomainID", podDomainID)
			return nil, false, nil
		}
	}

	return result, true, nil
}

func rankToDomainID(ta *kueue.TopologyAssignment) []utiltas.TopologyDomainID {
	totalPodCount := 0
	for count := range utiltas.PodCounts(ta) {
		totalPodCount += int(count)
	}
	rankToDomainID := make([]utiltas.TopologyDomainID, totalPodCount)
	index := int32(0)
	for domain := range utiltas.InternalSeqFrom(ta) {
		for s := range domain.Count {
			rankToDomainID[index+s] = utiltas.DomainID(domain.Values)
		}
		index += domain.Count
	}
	return rankToDomainID
}
