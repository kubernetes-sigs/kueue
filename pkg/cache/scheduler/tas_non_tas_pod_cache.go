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

package scheduler

import (
	"maps"
	"sync"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
)

// nonTasUsageCache caches pod usage, to avoid
// the hot path documented in kueue#8449.
type nonTasUsageCache struct {
	podUsage    map[types.NamespacedName]podUsageValue
	nodeUsage   map[string]resources.Requests // pre-aggregated per-node totals
	tasPodUsage map[types.NamespacedName]*tasPodUsageValue
	// tasPodsByWorkload indexes the bound TAS Pods by the Workload reference from
	// their Workload annotation. The empty reference ("") holds the Pods where
	// this annotation is missing or empty. These Pods can belong to different
	// Workloads, so no reservation is looked up under the empty reference.
	tasPodsByWorkload      map[workload.Reference]map[types.NamespacedName]*tasPodUsageValue
	tasPodsBySliceWorkload map[workload.Reference]map[types.NamespacedName]*tasPodUsageValue
	releasingTASWorkloads  map[releasedTASWorkloadKey]releasedTASWorkload
	deletedWorkloadsByPod  map[client.ObjectKey]map[releasedTASWorkloadKey]types.UID
	// reservations lists the Workloads that hold usage in the TAS flavor
	// caches. It stays empty while TASResidualPodAccounting is disabled, and
	// like the tracked Pods, it does not catch up when the gate changes at runtime.
	reservations tasReservations
	// pendingRemovals lists the reservations that removeTASReservation
	// unlisted, until addTASReservation lists them again or a snapshot
	// applies the removal. Until then, they still cover their Pods.
	pendingRemovals tasReservations
	// residualTASPods holds the tracked Pods that no reservation covers, and
	// residualTASNodeUsage their usage per node. Pod and reservation events
	// keep them up to date, so a snapshot does not check every Pod.
	residualTASPods      map[client.ObjectKey]tasPodUsageValue
	residualTASNodeUsage map[string]resources.Requests
	// partialNonHostnameRefs lists Workloads whose active reservation is partial
	// and retains at least one non-hostname-leaf PodSet, requiring snapshot-time
	// domain resolution for Pods not already marked residual at event time.
	partialNonHostnameRefs sets.Set[workload.Reference]
	lock                   sync.RWMutex
}

type podUsageValue struct {
	node  string
	usage resources.Requests
}

type tasPodUsageValue struct {
	podKey               client.ObjectKey
	node                 string
	usage                resources.Requests
	workload             workload.Reference
	sliceWorkload        workload.Reference
	workloadRefs         [2]workload.Reference
	nodeSelectorHostname string
	podSet               kueue.PodSetReference
	podUID               types.UID
	ownerUID             types.UID
	ownerKind            string
	ownerAPIVersion      string
	deleting             bool
	releasing            bool
}

type releasedTASWorkload struct {
	owners  tasReservationOwnerIndex
	aliases []workload.Reference
	deleted bool
	pods    map[client.ObjectKey]types.UID
}

type releasedTASWorkloadKey struct {
	ref workload.Reference
	uid types.UID
}

// observeWorkload preserves eviction/deactivation intent across reservation/Pod event
// ordering. It never releases physical capacity: snapshots only use this
// information to defer admission instead of choosing additional victims.
func (n *nonTasUsageCache) observeWorkload(wl *kueue.Workload) {
	if !features.Enabled(features.TASResidualPodAccounting) {
		return
	}
	n.lock.Lock()
	defer n.lock.Unlock()
	ref := workload.Key(wl)
	key := releasedTASWorkloadKey{ref: ref, uid: wl.UID}
	// Deactivation releases quota before Reconcile records Evicted=True.
	if workload.HasActiveQuotaReservation(wl) ||
		(workload.IsActive(wl) && !apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted)) {
		delete(n.releasingTASWorkloads, key)
		return
	}
	if n.releasingTASWorkloads == nil {
		n.releasingTASWorkloads = make(map[releasedTASWorkloadKey]releasedTASWorkload)
	}
	n.releasingTASWorkloads[key] = releasedTASWorkload{
		owners:  newTASReservationOwnerIndex(wl),
		aliases: workload.Aliases(wl),
	}
}

func (n *nonTasUsageCache) deleteWorkload(ref workload.Reference, uid types.UID) {
	if !features.Enabled(features.TASResidualPodAccounting) {
		return
	}
	n.lock.Lock()
	defer n.lock.Unlock()
	key := releasedTASWorkloadKey{ref: ref, uid: uid}
	entry, found := n.releasingTASWorkloads[key]
	if !found || entry.deleted {
		return
	}
	entry.deleted = true
	// Once the Workload disappears, freeze exact Pod identities rather
	// than attributing a future same-name Workload's Pods to this intent.
	entry.pods = make(map[client.ObjectKey]types.UID)
	for _, alias := range append([]workload.Reference{ref}, entry.aliases...) {
		for _, pods := range []map[types.NamespacedName]*tasPodUsageValue{n.tasPodsByWorkload[alias], n.tasPodsBySliceWorkload[alias]} {
			for _, pod := range pods {
				if entry.owners.covers(pod) {
					entry.pods[pod.podKey] = pod.podUID
				}
			}
		}
	}
	if len(entry.pods) == 0 {
		delete(n.releasingTASWorkloads, key)
		return
	}
	if n.deletedWorkloadsByPod == nil {
		n.deletedWorkloadsByPod = make(map[client.ObjectKey]map[releasedTASWorkloadKey]types.UID)
	}
	for podKey, uid := range entry.pods {
		if n.deletedWorkloadsByPod[podKey] == nil {
			n.deletedWorkloadsByPod[podKey] = make(map[releasedTASWorkloadKey]types.UID)
		}
		n.deletedWorkloadsByPod[podKey][key] = uid
	}
	n.releasingTASWorkloads[key] = entry
}

// removeDeletedPodIntent prunes only the intents attached to this exact Pod.
// This avoids scanning a PodGroup's remaining members on every Pod deletion.
// Must be called under the write lock.
func (n *nonTasUsageCache) removeDeletedPodIntent(podKey client.ObjectKey, podUID types.UID) {
	for key, uid := range n.deletedWorkloadsByPod[podKey] {
		if uid != podUID {
			continue
		}
		entry := n.releasingTASWorkloads[key]
		delete(entry.pods, podKey)
		delete(n.deletedWorkloadsByPod[podKey], key)
		if len(entry.pods) == 0 {
			delete(n.releasingTASWorkloads, key)
		}
	}
	if len(n.deletedWorkloadsByPod[podKey]) == 0 {
		delete(n.deletedWorkloadsByPod, podKey)
	}
}

func (n *nonTasUsageCache) updateTAS(pod *corev1.Pod, log logr.Logger) string {
	if !features.Enabled(features.TASResidualPodAccounting) {
		return ""
	}
	n.lock.Lock()
	defer n.lock.Unlock()
	if utilpod.IsTerminated(pod) || pod.Spec.NodeName == "" {
		return n.removeTASPod(client.ObjectKeyFromObject(pod), log)
	}
	return n.updateTASPodUsage(pod, log)
}

// updateTASPodUsage replaces accounting without discarding an unchanged Pod's
// frozen release intent. Must be called under the write lock.
func (n *nonTasUsageCache) updateTASPodUsage(pod *corev1.Pod, log logr.Logger) string {
	key := client.ObjectKeyFromObject(pod)
	old, hadOld := n.tasPodUsage[key]
	oldNode := n.removeTASPodUsage(key, log)
	value := newTASPodUsageValue(pod)
	n.addTASPodIndexes(value)
	identityChanged := hadOld && !old.sameReservationIdentity(value)
	if identityChanged {
		n.removeDeletedPodIntent(key, old.podUID)
	}
	n.markResidualTASPod(*value)
	if oldNode != value.node || identityChanged ||
		(hadOld && (old.deleting != value.deleting || old.podSet != value.podSet ||
			old.nodeSelectorHostname != value.nodeSelectorHostname || requestsDecreased(old.usage, value.usage))) {
		return oldNode
	}
	return ""
}

func newTASPodUsageValue(pod *corev1.Pod) *tasPodUsageValue {
	value := &tasPodUsageValue{
		podKey: client.ObjectKeyFromObject(pod), node: pod.Spec.NodeName,
		usage: resources.NewRequestsFromPodSpec(&pod.Spec), podUID: pod.UID,
		deleting: pod.DeletionTimestamp != nil,
		podSet:   utilpod.PodSetName(pod), nodeSelectorHostname: utiltas.PodNodeSelectorHostname(pod),
	}
	if name := pod.Annotations[kueue.WorkloadAnnotation]; name != "" {
		value.workload = workload.NewReference(pod.Namespace, name)
	}
	if name := pod.Annotations[kueue.WorkloadSliceNameAnnotation]; name != "" {
		value.sliceWorkload = workload.NewReference(pod.Namespace, name)
	}
	value.workloadRefs[0] = value.workload
	if value.sliceWorkload != value.workload {
		value.workloadRefs[1] = value.sliceWorkload
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Controller != nil && *owner.Controller {
			value.ownerUID = owner.UID
			value.ownerKind = owner.Kind
			value.ownerAPIVersion = owner.APIVersion
			break
		}
	}
	return value
}

func (p *tasPodUsageValue) sameReservationIdentity(other *tasPodUsageValue) bool {
	return p.podUID == other.podUID && p.workload == other.workload && p.sliceWorkload == other.sliceWorkload &&
		p.ownerUID == other.ownerUID && p.ownerKind == other.ownerKind && p.ownerAPIVersion == other.ownerAPIVersion
}

// addTASPodIndexes stores pod in the direct Pod, Workload, and slice-alias
// indexes so snapshots can iterate per-Workload Pods without copying or extra
// lookups. Must be called under the write lock.
func (n *nonTasUsageCache) addTASPodIndexes(pod *tasPodUsageValue) {
	if n.tasPodUsage == nil {
		n.tasPodUsage = make(map[types.NamespacedName]*tasPodUsageValue)
	}
	n.tasPodUsage[pod.podKey] = pod
	if n.tasPodsByWorkload == nil {
		n.tasPodsByWorkload = make(map[workload.Reference]map[types.NamespacedName]*tasPodUsageValue)
	}
	if n.tasPodsByWorkload[pod.workload] == nil {
		n.tasPodsByWorkload[pod.workload] = make(map[types.NamespacedName]*tasPodUsageValue)
	}
	n.tasPodsByWorkload[pod.workload][pod.podKey] = pod
	if pod.sliceWorkload == "" {
		return
	}
	if n.tasPodsBySliceWorkload == nil {
		n.tasPodsBySliceWorkload = make(map[workload.Reference]map[types.NamespacedName]*tasPodUsageValue)
	}
	if n.tasPodsBySliceWorkload[pod.sliceWorkload] == nil {
		n.tasPodsBySliceWorkload[pod.sliceWorkload] = make(map[types.NamespacedName]*tasPodUsageValue)
	}
	n.tasPodsBySliceWorkload[pod.sliceWorkload][pod.podKey] = pod
}

func (n *nonTasUsageCache) removeTASPodIndexes(pod *tasPodUsageValue) {
	delete(n.tasPodUsage, pod.podKey)
	delete(n.tasPodsByWorkload[pod.workload], pod.podKey)
	if len(n.tasPodsByWorkload[pod.workload]) == 0 {
		delete(n.tasPodsByWorkload, pod.workload)
	}
	delete(n.tasPodsBySliceWorkload[pod.sliceWorkload], pod.podKey)
	if len(n.tasPodsBySliceWorkload[pod.sliceWorkload]) == 0 {
		delete(n.tasPodsBySliceWorkload, pod.sliceWorkload)
	}
}

// GreaterKeys does not report a resource whose key disappeared entirely.
func requestsDecreased(old, current resources.Requests) bool {
	decreased := false
	old.ForEach(func(name corev1.ResourceName, amount resources.Amount) {
		if amount.Sign() > 0 && current.ResourceValue(name).Cmp(amount) < 0 {
			decreased = true
		}
	})
	return decreased
}

func (n *nonTasUsageCache) deleteTAS(key client.ObjectKey, log logr.Logger) string {
	if !features.Enabled(features.TASResidualPodAccounting) {
		return ""
	}
	n.lock.Lock()
	defer n.lock.Unlock()
	return n.removeTASPod(key, log)
}

// removeTASPod removes both intent and accounting for a departed Pod.
// Must be called under the write lock.
func (n *nonTasUsageCache) removeTASPod(key client.ObjectKey, log logr.Logger) string {
	if old, found := n.tasPodUsage[key]; found {
		n.removeDeletedPodIntent(key, old.podUID)
	}
	return n.removeTASPodUsage(key, log)
}

// removeTASPodUsage must be called under the write lock.
func (n *nonTasUsageCache) removeTASPodUsage(key client.ObjectKey, log logr.Logger) string {
	old, found := n.tasPodUsage[key]
	if !found {
		return ""
	}
	n.removeTASPodIndexes(old)
	if node, pods := n.unmarkResidualTASPod(key); pods.Sign() < 0 {
		log.V(1).Info("Unexpected negative TAS pod count", "node", klog.KRef("", node), "podCount", pods)
	}
	return old.node
}

// addTASReservation lists the reservation of wi in place of the one that its
// reference had, listed or pending removal. It checks again the Pods that
// either one can cover, unless both cover the same Pods.
func (n *nonTasUsageCache) addTASReservation(wi *workload.Info) {
	if wi == nil || wi.Obj == nil {
		return
	}
	n.addPreparedTASReservation(tasReservation{
		ref:               workload.Key(wi.Obj),
		aliases:           workload.Aliases(wi.Obj),
		owners:            newTASReservationOwnerIndex(wi.Obj),
		hostnamesByPodSet: reservationHostnames(wi.TotalRequests),
	})
}

// addTASReservationForFlavors lists the reservation of wi restricted to active
// TAS PodSets backed by a compatible entry in flavorCache. If no active TAS
// PodSet is backed, any existing reservation for wi is removed.
func (n *nonTasUsageCache) addTASReservationForFlavors(wi *workload.Info, flavorCache map[kueue.ResourceFlavorReference]*TASFlavorCache) {
	if wi == nil || wi.Obj == nil {
		return
	}
	hostnamesByPodSet, singleFlavor, multi := reservationForFlavors(wi.TotalRequests, flavorCache)
	ref := workload.Key(wi.Obj)
	if len(hostnamesByPodSet) == 0 {
		n.removeTASReservation(ref)
		return
	}
	n.addPreparedTASReservation(tasReservation{
		ref:               ref,
		aliases:           workload.Aliases(wi.Obj),
		owners:            newTASReservationOwnerIndex(wi.Obj),
		hostnamesByPodSet: hostnamesByPodSet,
		flavor:            singleFlavor,
		multiFlavor:       multi,
	})
}

func (n *nonTasUsageCache) addPreparedTASReservation(res tasReservation) {
	n.lock.Lock()
	defer n.lock.Unlock()
	if n.reservations == nil {
		n.reservations = make(tasReservations)
	}
	ref := res.ref
	old, found := n.reservations.get(ref)
	oldRefs := n.reservations.listedUnder(ref)
	if !found {
		old, found = n.pendingRemovals.get(ref)
		oldRefs = n.pendingRemovals.listedUnder(ref)
		n.pendingRemovals.remove(ref)
	}
	n.reservations.remove(ref)
	n.reservations.list(res)
	n.syncPartialNonHostnameRef(ref)
	if found && res.coversSamePods(old) {
		return
	}
	n.refreshResidualTASPods(oldRefs)
	n.refreshResidualTASPods(n.reservations.listedUnder(ref))
}

// dropFlavorFromTASReservation removes flavor from the reservation of ref. If
// no PodSet remains backed by a TAS flavor cache, the reservation moves to
// pendingRemovals; otherwise it is marked partial and its Pods are refreshed.
func (n *nonTasUsageCache) dropFlavorFromTASReservation(ref workload.Reference, flavor kueue.ResourceFlavorReference) {
	n.lock.Lock()
	defer n.lock.Unlock()
	res, found := n.reservations.get(ref)
	if !found {
		return
	}
	if res.multiFlavor == nil {
		if res.flavor == flavor || res.flavor == "" {
			n.removeTASReservationLocked(ref)
		}
		return
	}
	updated := maps.Clone(res.multiFlavor.podSets)
	updatedHostnames := maps.Clone(res.hostnamesByPodSet)
	dropped := false
	for psName, ps := range updated {
		if !ps.flavors.Has(flavor) {
			continue
		}
		dropped = true
		if ps.flavors.Len() == 1 {
			delete(updated, psName)
			delete(updatedHostnames, psName)
			continue
		}
		ps.flavors = maps.Clone(ps.flavors)
		ps.flavors.Delete(flavor)
		updated[psName] = ps
	}
	if !dropped {
		return
	}
	if len(updated) == 0 {
		n.removeTASReservationLocked(ref)
		return
	}
	materializeNonHostnameDomains(updated)
	res.hostnamesByPodSet = updatedHostnames
	res.multiFlavor = &multiFlavorTASReservation{
		podSets:        updated,
		partial:        true,
		hasNonHostname: hasNonHostnamePodSet(updated),
	}
	n.reservations.replace(res)
	n.syncPartialNonHostnameRef(ref)
	n.refreshResidualTASPods(n.reservations.listedUnder(ref))
}

// removeTASReservation unlists the reservation of the Workload, if any, and
// keeps it pending removal. An update of the Workload removes and adds its
// reservation, so its Pods are checked again only if the reservation changes,
// or when a snapshot applies the removal.
func (n *nonTasUsageCache) removeTASReservation(ref workload.Reference) {
	n.lock.Lock()
	defer n.lock.Unlock()
	n.removeTASReservationLocked(ref)
}

func (n *nonTasUsageCache) removeTASReservationLocked(ref workload.Reference) {
	reservation, found := n.reservations.get(ref)
	if !found {
		return
	}
	n.reservations.remove(ref)
	delete(n.partialNonHostnameRefs, ref)
	if n.pendingRemovals == nil {
		n.pendingRemovals = make(tasReservations)
	}
	n.pendingRemovals.list(reservation)
}

func (n *nonTasUsageCache) syncPartialNonHostnameRef(ref workload.Reference) {
	if res, found := n.reservations.get(ref); found && res.hasPartialNonHostname() {
		if n.partialNonHostnameRefs == nil {
			n.partialNonHostnameRefs = make(sets.Set[workload.Reference])
		}
		n.partialNonHostnameRefs.Insert(ref)
		return
	}
	delete(n.partialNonHostnameRefs, ref)
}

// unreservedTASUsage returns the residual physical usage that Pod and
// reservation events keep up to date. On the scheduling path, it checks again
// only the Pods of the reservations whose removal is pending.
func (n *nonTasUsageCache) unreservedTASUsage() map[string]resources.Requests {
	usage, _ := n.unreservedTASUsageAndPods()
	return usage
}

func (n *nonTasUsageCache) unreservedTASUsageAndPods() (map[string]resources.Requests, []tasPodUsageValue) {
	return n.unreservedTASUsageAndPodsForSnapshots(nil)
}

func (n *nonTasUsageCache) unreservedTASUsageAndPodsForSnapshots(
	tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
) (map[string]resources.Requests, []tasPodUsageValue) {
	if !features.Enabled(features.TASResidualPodAccounting) {
		return nil, nil
	}
	n.lock.Lock()
	defer n.lock.Unlock()
	n.applyPendingTASRemovals()
	// Copy the usage, since events change the cached values in place.
	result := make(map[string]resources.Requests, len(n.residualTASNodeUsage))
	for node, usage := range n.residualTASNodeUsage {
		result[node] = usage.Clone()
	}
	releasing := make(tasReservations, len(n.releasingTASWorkloads))
	releasingPods := make(map[client.ObjectKey]types.UID)
	for key, entry := range n.releasingTASWorkloads {
		if entry.deleted {
			maps.Copy(releasingPods, entry.pods)
			continue
		}
		releasing.list(tasReservation{ref: key.ref, aliases: entry.aliases, owners: entry.owners})
	}
	var residualPods []tasPodUsageValue
	for _, pod := range n.residualTASPods {
		uid, known := releasingPods[pod.podKey]
		pod.releasing = (known && uid == pod.podUID) || releasing.covers(&pod)
		residualPods = append(residualPods, pod)
	}
	if len(n.partialNonHostnameRefs) > 0 && tasSnapshots != nil {
		n.appendUncoveredPartialNonHostnamePods(tasSnapshots, releasing, releasingPods, result, &residualPods)
	}
	return result, residualPods
}

type tasOwnerType struct {
	apiVersion string
	kind       string
}

type tasOwnerIdentity struct {
	tasOwnerType
	uid types.UID
}

type tasReservationOwnerIndex struct {
	valid       bool
	hasPodOwner bool
	types       map[tasOwnerType]struct{}
	identities  map[tasOwnerIdentity]struct{}
}

// Build the index once per reservation, not per Pod. OwnerReferences can change
// with an update of the Workload, so build it again then, and do not retain it
// per Pod.
func newTASReservationOwnerIndex(wl *kueue.Workload) tasReservationOwnerIndex {
	if wl == nil {
		return tasReservationOwnerIndex{}
	}
	index := tasReservationOwnerIndex{valid: true}
	if len(wl.OwnerReferences) == 0 {
		return index
	}
	index.types = make(map[tasOwnerType]struct{}, len(wl.OwnerReferences))
	index.identities = make(map[tasOwnerIdentity]struct{}, len(wl.OwnerReferences))
	for _, owner := range wl.OwnerReferences {
		ownerType := tasOwnerType{apiVersion: owner.APIVersion, kind: owner.Kind}
		index.types[ownerType] = struct{}{}
		index.identities[tasOwnerIdentity{tasOwnerType: ownerType, uid: owner.UID}] = struct{}{}
		if ownerType == (tasOwnerType{apiVersion: corev1.SchemeGroupVersion.String(), kind: "Pod"}) {
			index.hasPodOwner = true
		}
	}
	return index
}

// equal reports whether both indexes cover the same Pods.
func (index tasReservationOwnerIndex) equal(other tasReservationOwnerIndex) bool {
	return index.valid == other.valid &&
		index.hasPodOwner == other.hasPodOwner &&
		maps.Equal(index.types, other.types) &&
		maps.Equal(index.identities, other.identities)
}

// Different owner kinds can be part of one controller chain, so only a
// comparable owner mismatch proves that an active reservation is unrelated.
// Without a Pod owner or comparable controller owner, treat the Pod as covered
// to avoid double-counting ambiguous ownership.
func (index tasReservationOwnerIndex) covers(pod *tasPodUsageValue) bool {
	if !index.valid {
		return false
	}
	if index.hasPodOwner {
		_, found := index.identities[tasOwnerIdentity{
			apiVersion: corev1.SchemeGroupVersion.String(), kind: "Pod",
			uid: pod.podUID,
		}]
		return found
	}
	if pod.ownerUID == "" {
		return true
	}
	ownerType := tasOwnerType{apiVersion: pod.ownerAPIVersion, kind: pod.ownerKind}
	if _, comparable := index.types[ownerType]; !comparable {
		return true
	}
	_, found := index.identities[tasOwnerIdentity{tasOwnerType: ownerType, uid: pod.ownerUID}]
	return found
}

// owns returns true only for a comparable, exact owner match. An ambiguous
// controller chain is safe for avoiding double-accounting against an active
// reservation, but not for crediting physical capacity to a new admission.
func (index tasReservationOwnerIndex) owns(pod *tasPodUsageValue) bool {
	if !index.valid {
		return false
	}
	if index.hasPodOwner {
		_, found := index.identities[tasOwnerIdentity{
			apiVersion: corev1.SchemeGroupVersion.String(), kind: "Pod",
			uid: pod.podUID,
		}]
		return found
	}
	if pod.ownerUID == "" {
		return false
	}
	_, found := index.identities[tasOwnerIdentity{
		apiVersion: pod.ownerAPIVersion, kind: pod.ownerKind,
		uid: pod.ownerUID,
	}]
	return found
}

// removePodUsage removes a pod entry and its node usage from the cache.
// Returns the node name if the pod was found, empty string otherwise.
// Must be called under write lock.
func (n *nonTasUsageCache) removePodUsage(key client.ObjectKey, log logr.Logger) string {
	if old, found := n.podUsage[key]; found {
		n.removeNodeUsage(old.node, old.usage, log)
		delete(n.podUsage, key)
		return old.node
	}
	delete(n.podUsage, key)
	return ""
}

// update may add a pod to the cache, or delete a terminated pod.
// Returns the node name when capacity may have been freed on a node.
func (n *nonTasUsageCache) update(pod *corev1.Pod, log logr.Logger) string {
	n.lock.Lock()
	defer n.lock.Unlock()

	key := client.ObjectKeyFromObject(pod)

	if utilpod.IsTerminated(pod) {
		log.V(5).Info("Deleting terminated pod from the cache")
		return n.removePodUsage(key, log)
	}

	return n.updatePodUsage(key, pod, log)
}

// updatePodUsage replaces or inserts a pod's usage entry and adjusts node totals.
// Returns the old node name only when capacity may have been freed (node
// migration or a decrease in any resource request).
// Must be called under write lock.
func (n *nonTasUsageCache) updatePodUsage(key client.ObjectKey, pod *corev1.Pod, log logr.Logger) string {
	var oldNode string
	var oldUsage resources.Requests
	if old, found := n.podUsage[key]; found {
		n.removeNodeUsage(old.node, old.usage, log)
		oldNode = old.node
		oldUsage = old.usage
	}
	log.V(5).Info("Adding non-TAS pod to the cache")
	requests := resources.NewRequestsFromPodSpec(&pod.Spec)
	n.podUsage[key] = podUsageValue{
		node:  pod.Spec.NodeName,
		usage: requests,
	}
	n.addNodeUsage(pod.Spec.NodeName, requests)
	if oldNode == "" {
		return ""
	}
	// Coalesced delete/create events can replace a Pod with one that omits
	// a previously requested resource, which also frees capacity.
	if oldNode != pod.Spec.NodeName || requestsDecreased(oldUsage, requests) {
		return oldNode
	}
	return ""
}

// delete removes a pod from the cache.
// Returns the node name when an entry is removed.
func (n *nonTasUsageCache) delete(key client.ObjectKey, log logr.Logger) string {
	n.lock.Lock()
	defer n.lock.Unlock()
	return n.removePodUsage(key, log)
}

// forEachNodeUsage invokes fn for each node's usage while holding the read lock.
// usage is the live cache entry, not a copy: fn must only read it, and must not
// mutate or retain it beyond the call. Clone it if a longer-lived copy is needed.
func (n *nonTasUsageCache) forEachNodeUsage(fn func(node string, usage resources.Requests)) {
	n.lock.RLock()
	defer n.lock.RUnlock()
	for node, reqs := range n.nodeUsage {
		fn(node, reqs)
	}
}

// addNodeUsage increments the pre-aggregated per-node usage.
// Must be called under write lock.
func (n *nonTasUsageCache) addNodeUsage(node string, usage resources.Requests) {
	if _, found := n.nodeUsage[node]; !found {
		n.nodeUsage[node] = resources.NewRequests()
	}
	n.nodeUsage[node].Add(usage)
	n.nodeUsage[node].Add(resources.OnePodRequest)
}

// removeNodeUsage decrements the pre-aggregated per-node usage.
// Must be called under write lock.
func (n *nonTasUsageCache) removeNodeUsage(node string, usage resources.Requests, log logr.Logger) {
	existing, found := n.nodeUsage[node]
	if !found {
		return
	}
	existing.Sub(usage)
	existing.Sub(resources.OnePodRequest)
	if pods := existing.ResourceValue(corev1.ResourcePods); pods.Sign() <= 0 {
		if pods.Sign() < 0 {
			log.V(1).Info("Unexpected negative pod count in nodeUsage", "node", klog.KRef("", node), "podCount", pods)
		}
		delete(n.nodeUsage, node)
	}
}
