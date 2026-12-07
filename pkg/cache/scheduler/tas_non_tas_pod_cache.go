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
	"iter"
	"maps"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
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
	tasPodUsage map[types.NamespacedName]tasPodUsageValue
	// Hold lock before accessing tasPods so observations and derived usage agree.
	tasPods                podtracker.Tracker
	tasPodsBySliceWorkload map[workload.Reference]map[types.NamespacedName]tasPodUsageValue
	tasNodeUsage           map[workload.Reference]map[string]resources.Requests
	releasingTASWorkloads  map[releasedTASWorkloadKey]releasedTASWorkload
	deletedWorkloadsByPod  map[client.ObjectKey]map[releasedTASWorkloadKey]types.UID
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
	// deletionDeadline is the Pod's deletionTimestamp, the end of its grace period.
	deletionDeadline time.Time
	releasing        bool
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
		for _, pods := range []iter.Seq[tasPodUsageValue]{n.tasPodsForWorkload(alias), maps.Values(n.tasPodsBySliceWorkload[alias])} {
			for pod := range pods {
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
	n.tasPods.Track(pod)
	n.addTASPodIndexes(value)
	identityChanged := hadOld && !old.sameReservationIdentity(value)
	if identityChanged {
		n.removeDeletedPodIntent(key, old.podUID)
	}
	n.addTASNodeUsage(value)
	// A shortened grace period makes the Pod count as stuck sooner, so the
	// Workloads waiting for it are retried sooner.
	deadlineMovedEarlier := hadOld && value.deletionDeadline.Before(old.deletionDeadline)
	if oldNode != value.node || identityChanged || deadlineMovedEarlier ||
		(hadOld && (old.deleting != value.deleting || old.podSet != value.podSet ||
			old.nodeSelectorHostname != value.nodeSelectorHostname || requestsDecreased(old.usage, value.usage))) {
		return oldNode
	}
	return ""
}

func newTASPodUsageValue(pod *corev1.Pod) tasPodUsageValue {
	value := tasPodUsageValue{
		podKey: client.ObjectKeyFromObject(pod), node: pod.Spec.NodeName,
		usage: resources.NewRequestsFromPodSpec(&pod.Spec), podUID: pod.UID,
		deleting: !pod.DeletionTimestamp.IsZero(),
		podSet:   utilpod.PodSetName(pod), nodeSelectorHostname: utiltas.PodNodeSelectorHostname(pod),
	}
	if value.deleting {
		value.deletionDeadline = pod.DeletionTimestamp.Time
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

func (p tasPodUsageValue) sameReservationIdentity(other tasPodUsageValue) bool {
	return p.podUID == other.podUID && p.workload == other.workload && p.sliceWorkload == other.sliceWorkload &&
		p.ownerUID == other.ownerUID && p.ownerKind == other.ownerKind && p.ownerAPIVersion == other.ownerAPIVersion
}

// addTASNodeUsage updates the pre-aggregated physical usage under the write lock.
func (n *nonTasUsageCache) addTASNodeUsage(pod tasPodUsageValue) {
	if n.tasNodeUsage == nil {
		n.tasNodeUsage = make(map[workload.Reference]map[string]resources.Requests)
	}
	if n.tasNodeUsage[pod.workload] == nil {
		n.tasNodeUsage[pod.workload] = make(map[string]resources.Requests)
	}
	nodes := n.tasNodeUsage[pod.workload]
	if nodes[pod.node] == nil {
		nodes[pod.node] = resources.NewRequests()
	}
	nodes[pod.node].Add(pod.usage)
	nodes[pod.node].Add(resources.OnePodRequest)
}

// These derived indexes retain accounting deltas and slice aliases that the
// shared tracker's primary Workload-annotation index does not provide.
// Must be called under the write lock.
func (n *nonTasUsageCache) addTASPodIndexes(pod tasPodUsageValue) {
	if n.tasPodUsage == nil {
		n.tasPodUsage = make(map[types.NamespacedName]tasPodUsageValue)
	}
	n.tasPodUsage[pod.podKey] = pod
	if pod.sliceWorkload == "" {
		return
	}
	if n.tasPodsBySliceWorkload == nil {
		n.tasPodsBySliceWorkload = make(map[workload.Reference]map[types.NamespacedName]tasPodUsageValue)
	}
	if n.tasPodsBySliceWorkload[pod.sliceWorkload] == nil {
		n.tasPodsBySliceWorkload[pod.sliceWorkload] = make(map[types.NamespacedName]tasPodUsageValue)
	}
	n.tasPodsBySliceWorkload[pod.sliceWorkload][pod.podKey] = pod
}

func (n *nonTasUsageCache) removeTASPodIndexes(pod tasPodUsageValue) {
	delete(n.tasPodUsage, pod.podKey)
	n.tasPods.Untrack(pod.podKey)
	delete(n.tasPodsBySliceWorkload[pod.sliceWorkload], pod.podKey)
	if len(n.tasPodsBySliceWorkload[pod.sliceWorkload]) == 0 {
		delete(n.tasPodsBySliceWorkload, pod.sliceWorkload)
	}
}

// tasPodsForWorkload uses the shared primary index, then returns derived usage.
// The empty reference is deliberately outside that index: unannotated Pods,
// including slice-only Pods, still occupy physical capacity.
// Must be called and iterated under lock.
func (n *nonTasUsageCache) tasPodsForWorkload(ref workload.Reference) iter.Seq[tasPodUsageValue] {
	return func(yield func(tasPodUsageValue) bool) {
		if ref == "" {
			for _, pod := range n.tasPodUsage {
				if pod.workload == "" && !yield(pod) {
					return
				}
			}
			return
		}
		for _, pod := range n.tasPods.PodsForWorkload(ref) {
			if !yield(n.tasPodUsage[client.ObjectKeyFromObject(pod)]) {
				return
			}
		}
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
	nodes := n.tasNodeUsage[old.workload]
	if usage := nodes[old.node]; usage != nil {
		usage.Sub(old.usage)
		usage.Sub(resources.OnePodRequest)
		if pods := usage.ResourceValue(corev1.ResourcePods); pods.Sign() <= 0 {
			if pods.Sign() < 0 {
				log.V(1).Info("Unexpected negative TAS pod count", "node", klog.KRef("", old.node), "podCount", pods)
			}
			delete(nodes, old.node)
		}
	}
	if len(nodes) == 0 {
		delete(n.tasNodeUsage, old.workload)
	}
	return old.node
}

// unreservedTASUsage builds the residual physical usage from the Pod event
// cache. It never lists Pods on the scheduling path. Reservation changes are
// reflected in the next snapshot even when no Pod event follows them.
func (n *nonTasUsageCache) unreservedTASUsage(reserved map[workload.Reference]*workload.Info) map[string]resources.Requests {
	usage, _ := n.unreservedTASUsageAndPods(reserved)
	return usage
}

func (n *nonTasUsageCache) unreservedTASUsageAndPods(reserved map[workload.Reference]*workload.Info) (map[string]resources.Requests, []tasPodUsageValue) {
	if !features.Enabled(features.TASResidualPodAccounting) {
		return nil, nil
	}
	n.lock.RLock()
	defer n.lock.RUnlock()
	result := make(map[string]resources.Requests)
	var residualPods []tasPodUsageValue
	releasingOwners := make(map[workload.Reference][]tasReservation, len(n.releasingTASWorkloads))
	releasingPods := make(map[client.ObjectKey]types.UID)
	for key, entry := range n.releasingTASWorkloads {
		if entry.deleted {
			maps.Copy(releasingPods, entry.pods)
			continue
		}
		reservation := tasReservation{owners: entry.owners}
		releasingOwners[key.ref] = append(releasingOwners[key.ref], reservation)
		for _, alias := range entry.aliases {
			releasingOwners[alias] = append(releasingOwners[alias], reservation)
		}
	}
	addPod := func(pod tasPodUsageValue) {
		usage := resources.NewRequests()
		usage.Add(pod.usage)
		usage.Add(resources.OnePodRequest)
		addResidualTASUsage(result, pod.node, usage)
		uid, known := releasingPods[pod.podKey]
		pod.releasing = (known && uid == pod.podUID) || reservationCoversPod(releasingOwners, pod)
		residualPods = append(residualPods, pod)
	}
	// A reservation can be named after a replacement slice or a concurrent
	// admission variant, while its Pods still carry the original Workload name.
	// Build aliases once per snapshot; never resolve them through the API on the
	// scheduling path.
	activeReservations := make(map[workload.Reference][]tasReservation, len(reserved))
	for ref, info := range reserved {
		if info == nil || info.Obj == nil {
			continue
		}
		reservation := tasReservation{
			owners:            newTASReservationOwnerIndex(info.Obj),
			hostnamesByPodSet: reservationHostnames(info.TotalRequests),
		}
		activeReservations[ref] = append(activeReservations[ref], reservation)
		for _, alias := range workload.Aliases(info.Obj) {
			activeReservations[alias] = append(activeReservations[alias], reservation)
		}
	}
	for ref, nodeUsages := range n.tasNodeUsage {
		// Count physical usage if the active reservation belongs to another owner
		// or if its hostname assignment no longer includes the Pod's node.
		// A Pod may have an old Workload annotation but a slice-chain name
		// pointing at the admitted replacement.
		hasReservation := ref != "" && len(activeReservations[ref]) != 0
		if !hasReservation {
			for pod := range n.tasPodsForWorkload(ref) {
				if len(activeReservations[pod.sliceWorkload]) != 0 {
					hasReservation = true
					break
				}
			}
		}
		if hasReservation {
			for pod := range n.tasPodsForWorkload(ref) {
				if !reservationCoversPod(activeReservations, pod) {
					addPod(pod)
				}
			}
			continue
		}
		for node, usage := range nodeUsages {
			addResidualTASUsage(result, node, usage)
		}
		for pod := range n.tasPodsForWorkload(ref) {
			uid, known := releasingPods[pod.podKey]
			pod.releasing = (known && uid == pod.podUID) || reservationCoversPod(releasingOwners, pod)
			residualPods = append(residualPods, pod)
		}
	}
	return result, residualPods
}

func reservationCoversPod(reservations map[workload.Reference][]tasReservation, pod tasPodUsageValue) bool {
	for _, ref := range pod.workloadRefs {
		for _, reservation := range reservations[ref] {
			if reservation.covers(pod) {
				return true
			}
		}
	}
	return false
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

// tasReservation identifies a reservation's Pods and the hostnames accounting
// for their usage. Hostnames are omitted from releasing reservations.
type tasReservation struct {
	owners tasReservationOwnerIndex
	// A nil set means the PodSet has no hostname-level assignment.
	hostnamesByPodSet map[kueue.PodSetReference]sets.Set[string]
}

func (r tasReservation) covers(pod tasPodUsageValue) bool {
	return r.owners.covers(pod) && !r.assignedElsewhere(pod)
}

// assignedElsewhere reports whether the assignment excludes the hostname
// recorded by TAS in the Pod's node selector.
func (r tasReservation) assignedElsewhere(pod tasPodUsageValue) bool {
	hostname := pod.nodeSelectorHostname
	if hostname == "" || len(r.hostnamesByPodSet) == 0 {
		return false
	}
	if hostnames, found := r.hostnamesByPodSet[pod.podSet]; found {
		return hostnames != nil && !hostnames.Has(hostname)
	}
	// Older Pods or slice aliases may not identify the PodSet. Only exclude
	// the hostname if every candidate PodSet has an assignment elsewhere.
	for _, hostnames := range r.hostnamesByPodSet {
		if hostnames == nil || hostnames.Has(hostname) {
			return false
		}
	}
	return true
}

func reservationHostnames(podSets []workload.PodSetResources) map[kueue.PodSetReference]sets.Set[string] {
	if len(podSets) == 0 {
		return nil
	}
	byPodSet := make(map[kueue.PodSetReference]sets.Set[string], len(podSets))
	for _, podSet := range podSets {
		byPodSet[podSet.Name] = assignedHostnames(podSet.TopologyRequest)
	}
	return byPodSet
}

// assignedHostnames returns the hostnames assigned at least one Pod. A nil
// result means the request does not identify individual hostnames.
func assignedHostnames(req *workload.TopologyRequest) sets.Set[string] {
	if req == nil || len(req.Levels) == 0 || !utiltas.IsLowestLevelHostname(req.Levels) {
		return nil
	}
	hostnames := make(sets.Set[string], len(req.DomainRequests))
	for _, domain := range req.DomainRequests {
		if domain.Count > 0 && len(domain.Values) > 0 {
			hostnames.Insert(domain.Values[len(domain.Values)-1])
		}
	}
	return hostnames
}

// Build the index once per reservation, not per Pod. OwnerReferences can change
// between snapshots, so it must not be retained in the Pod usage cache.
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

// Different owner kinds can be part of one controller chain, so only a
// comparable owner mismatch proves that an active reservation is unrelated.
// Without a Pod owner or comparable controller owner, treat the Pod as covered
// to avoid double-counting ambiguous ownership.
func (index tasReservationOwnerIndex) covers(pod tasPodUsageValue) bool {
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
func (index tasReservationOwnerIndex) owns(pod tasPodUsageValue) bool {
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

func addResidualTASUsage(result map[string]resources.Requests, node string, usage resources.Requests) {
	if result[node] == nil {
		result[node] = resources.NewRequests()
	}
	result[node].Add(usage)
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
