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

package dra

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilcache "k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	dracel "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/dynamic-resource-allocation/resourceclaim"
	"k8s.io/dynamic-resource-allocation/structured"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	schedulerfeature "k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utilpodset "sigs.k8s.io/kueue/pkg/util/podset"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
)

const (
	// countCacheSize is the most Pod counts kept, for all nodes together.
	countCacheSize = 100_000
	// countCacheTTL is how long a count is read before the Pods are counted again, so it
	// bounds how long a kept count can differ from a new one.
	countCacheTTL = time.Minute
)

// CELCache holds the compiled device selectors, keyed by the expression, so one survives
// the Checker that compiled it and is compiled once for the process rather than once
// per scheduling cycle. The zero value is ready to use and safe to share.
type CELCache struct {
	once  sync.Once
	value *dracel.Cache
}

func (c *CELCache) get() *dracel.Cache {
	c.once.Do(func() {
		// Read on first use, not at construction, so the gates are parsed by now.
		fts := schedulerfeature.NewSchedulerFeaturesFromGates(utilfeature.DefaultFeatureGate)
		// The same size kube-scheduler's dynamicresources plugin uses.
		c.value = dracel.NewCache(10, dracel.Features{
			EnableConsumableCapacity: fts.EnableDRAConsumableCapacity,
			EnableListTypeAttributes: fts.EnableDRAListTypeAttributes,
		})
	})
	return c.value
}

// CountCache keeps how many Pods fit on each node, so a snapshot does not count again on
// a node whose devices are as an earlier snapshot saw them. The zero value is ready to
// use and safe to share.
type CountCache struct {
	once  sync.Once
	value *utilcache.LRUExpireCache
}

func (c *CountCache) get() *utilcache.LRUExpireCache {
	c.once.Do(func() {
		c.value = utilcache.NewLRUExpireCache(countCacheSize)
	})
	return c.value
}

// countKey names a count: Pods with these claims, next to a leader with these, on a node,
// for the devices the node can use and the ones that are taken.
type countKey struct {
	node, claims, leader                string
	deviceFingerprint, takenFingerprint uint64
}

type countEntry struct {
	fit int32
	// exact is whether fit is all that fit, rather than the limit it stopped at.
	exact bool
}

// lookup returns the count kept for key, if it answers a check for limit Pods.
func (c *CountCache) lookup(key countKey, limit int32) (int32, bool) {
	kept, found := c.get().Get(key)
	if !found {
		return 0, false
	}
	if e := kept.(countEntry); e.exact || e.fit >= limit {
		return min(e.fit, limit), true
	}
	return 0, false
}

// store keeps fit as the count for key, from a check for limit Pods.
func (c *CountCache) store(key countKey, fit, limit int32) {
	c.get().Add(key, countEntry{fit: fit, exact: fit < limit}, countCacheTTL)
}

// snapshotDevices is the device side of one snapshot, which simulations change in place
// and undo. A hold is the devices of one claim or one Pod. A promise is a hold for a Pod
// of an admitted Workload whose claims kube-scheduler has not allocated yet.
type snapshotDevices struct {
	// log reports a simulation that undoes what it did not do, which is a bug.
	log        logr.Logger
	allocators *nodeAllocators
	state      *deviceState
	// byWorkload are the holds of each Workload, promises included.
	byWorkload map[workload.Reference][]*deviceHold
	// admitted are the Workloads that preemption can remove. Other holds stay taken when
	// every Workload is preempted, such as those placed in this cycle or the claim of a
	// Pod whose Workload left.
	admitted sets.Set[workload.Reference]
	// promised are the promises of each Workload, the part of its holds that placing it
	// again gives back. Its bound Pods keep the devices of their claims.
	promised map[workload.Reference][]*deviceHold
	// bound counts the bound Pods of each admitted Workload that use devices, by PodSet
	// and node.
	bound map[workload.Reference]map[kueue.PodSetReference]map[string]int32
	// allocatedClaims are the claims whose allocation is seen, by namespace and name.
	allocatedClaims sets.Set[client.ObjectKey]
	// byPod is what the allocated claims of each Pod hold, by Pod UID.
	byPod map[types.UID][]*deviceHold
	// consumers counts the Pods each claim's hold is reserved for, so that a claim is freed
	// only when all of them are preempted.
	consumers map[*deviceHold]int
	// freeing is what claims hold whose Pods are gone: the resourceclaim controller
	// deallocates them next.
	freeing []*deviceHold
	// released counts the simulations that gave each hold back, since one hold can
	// belong to more than one Workload, and a Workload and its Pods can be given back
	// at once.
	released map[*deviceHold]int

	// pools are the pools whose devices each node can use.
	pools *slicePools
	// counts are how many Pods fit on each node, in this snapshot and in earlier ones, so
	// Workloads with the same claims do not count them again on a node that is as it was.
	counts *CountCache
}

// countKeyOf names the count of Pods with these claims, next to a leader with these, on
// node as it is now.
func (d *snapshotDevices) countKeyOf(node *corev1.Node, claims, leader string) countKey {
	devices := d.pools.devicesOf(node)
	return countKey{
		node:              node.Name,
		claims:            claims,
		leader:            leader,
		deviceFingerprint: devices.fingerprint,
		takenFingerprint:  d.state.takenIn(devices.pools),
	}
}

// cachedCount returns count(limit) for key, computed once while the node can use the same
// devices and the same ones are taken. A check of the empty cluster gives devices back for
// its duration, so it has counts of its own.
func (d *snapshotDevices) cachedCount(key countKey, limit int32, emptyCluster bool, count func(limit int32) (int32, error)) (int32, error) {
	// countPods tries one Pod even at a limit of zero, so a cached count must too.
	limit = max(limit, 1)
	if fit, found := d.counts.lookup(key, limit); found {
		return fit, nil
	}
	endProbe := func() {}
	if !emptyCluster {
		// Counting gives back all it takes, so the generations it changes are put back. A
		// check of the empty cluster is inside the probe that its caller opened.
		endProbe = d.state.beginProbe()
	}
	fit, err := count(limit)
	endProbe()
	if err != nil {
		return fit, err
	}
	d.counts.store(key, fit, limit)
	return fit, nil
}

func (d *snapshotDevices) giveBack(holds []*deviceHold) {
	for _, hold := range holds {
		if d.released[hold] == 0 {
			d.state.release(*hold)
		}
		d.released[hold]++
	}
}

func (d *snapshotDevices) takeBack(holds []*deviceHold) {
	for _, hold := range holds {
		if d.released[hold] == 0 {
			d.log.Info("Taking back devices that were not given back")
			continue
		}
		d.released[hold]--
		if d.released[hold] == 0 {
			delete(d.released, hold)
			d.state.take(*hold)
		}
	}
}

// giveBackTemporarily gives back holds and returns the function that takes them back.
func (d *snapshotDevices) giveBackTemporarily(holds []*deviceHold) (takeBack func()) {
	d.giveBack(holds)
	return func() { d.takeBack(holds) }
}

// workloadHolds returns every hold of an admitted Workload.
func (d *snapshotDevices) workloadHolds() []*deviceHold {
	var holds []*deviceHold
	for wlKey, wlHolds := range d.byWorkload {
		if d.admitted.Has(wlKey) {
			holds = append(holds, wlHolds...)
		}
	}
	return holds
}

// drop removes holds for good. A hold that ReplacePods took can be given back already,
// when the Workload is placed again or a simulation removes it.
func (d *snapshotDevices) drop(holds []*deviceHold) {
	for _, hold := range holds {
		if d.released[hold] == 0 {
			d.state.release(*hold)
		}
		delete(d.released, hold)
	}
}

// lazyDevices builds the snapshot's devices on first use.
type lazyDevices struct {
	build func(context.Context) (*snapshotDevices, error)
	once  sync.Once
	value *snapshotDevices
	err   error
}

func (l *lazyDevices) get(ctx context.Context) (*snapshotDevices, error) {
	l.once.Do(func() {
		l.value, l.err = l.build(ctx)
	})
	return l.value, l.err
}

// built returns the devices if they are built already, else nil.
func (l *lazyDevices) built() *snapshotDevices {
	return l.value
}

func (c *Checker) buildDevices(ctx context.Context) (*snapshotDevices, error) {
	deviceSlices, err := c.listDeviceSlices(ctx)
	if err != nil {
		return nil, err
	}
	draFeatures := allocatorFeatures()
	devices := &snapshotDevices{
		log:             log.FromContext(ctx),
		state:           newDeviceState(draFeatures.ConsumableCapacity),
		byWorkload:      make(map[workload.Reference][]*deviceHold),
		admitted:        sets.New[workload.Reference](),
		promised:        make(map[workload.Reference][]*deviceHold),
		allocatedClaims: sets.New[client.ObjectKey](),
		byPod:           make(map[types.UID][]*deviceHold),
		consumers:       make(map[*deviceHold]int),
		released:        make(map[*deviceHold]int),
		counts:          c.counts,
	}
	claims, err := c.addAllocatedClaims(ctx, devices)
	if err != nil {
		return nil, fmt.Errorf("building allocated device state: %w", err)
	}

	classLister, err := newDeviceClassCache(ctx, c.cl)
	if err != nil {
		return nil, fmt.Errorf("listing DeviceClasses: %w", err)
	}
	devices.pools = newSlicePools(deviceSlices, classLister.all)

	devices.allocators, err = newNodeAllocators(ctx, draFeatures, devices.state, classLister, deviceSlices, c.celCache.get(), devices.pools)
	if err != nil {
		return nil, fmt.Errorf("creating DRA allocator: %w", err)
	}

	// Promises go in after the allocator exists, because they are allocated by it. The
	// Workloads a simulation removed before the devices were built promise last, from what
	// the others leave, so that giving their devices back frees none the others need.
	devices.bound = c.owners.boundPods(c.UsesDevices, devices.claimsAllocated, c.bindingPods(ctx, claims))
	for _, removed := range []bool{false, true} {
		for _, wl := range c.assumedWorkloads {
			if c.removed.Has(workload.Key(wl)) != removed {
				continue
			}
			devices.admitted.Insert(workload.Key(wl))
			if err := c.addPromises(ctx, devices, wl); err != nil {
				return nil, err
			}
		}
	}
	// Workloads a simulation removed before the devices were built stay removed.
	for wlKey := range c.removed {
		devices.giveBack(devices.byWorkload[wlKey])
	}
	return devices, nil
}

// listDeviceSlices lists the ResourceSlices with the DeviceTaintRules applied.
func (c *Checker) listDeviceSlices(ctx context.Context) ([]*resourceapi.ResourceSlice, error) {
	var sliceList resourceapi.ResourceSliceList
	if err := c.cl.List(ctx, &sliceList); err != nil {
		return nil, fmt.Errorf("listing ResourceSlices: %w", err)
	}
	deviceSlices := make([]*resourceapi.ResourceSlice, len(sliceList.Items))
	for i := range sliceList.Items {
		deviceSlices[i] = &sliceList.Items[i]
	}
	return applyDeviceTaintRules(ctx, c.cl, c.deviceTaintRules, deviceSlices)
}

// allocatorFeatures reads the Kubernetes DRA gates by the call kube-scheduler makes, so
// the two allocators stay in step. Device taints also need KueueDRAIntegrationDeviceTaints.
func allocatorFeatures() structured.Features {
	draFeatures := dynamicresources.AllocatorFeatures(schedulerfeature.NewSchedulerFeaturesFromGates(utilfeature.DefaultFeatureGate))
	draFeatures.DeviceTaints = draFeatures.DeviceTaints && features.Enabled(features.KueueDRAIntegrationDeviceTaints)
	return draFeatures
}

// addAllocatedClaims takes the devices of every allocated ResourceClaim, records which
// Pods and which Workload hold them, and returns the allocated claims.
func (c *Checker) addAllocatedClaims(ctx context.Context, devices *snapshotDevices) ([]*resourceapi.ResourceClaim, error) {
	var claims resourceapi.ResourceClaimList
	if err := c.cl.List(ctx, &claims); err != nil {
		return nil, fmt.Errorf("listing ResourceClaims: %w", err)
	}
	var allocated []*resourceapi.ResourceClaim
	for i := range claims.Items {
		claim := &claims.Items[i]
		if claim.Status.Allocation == nil {
			continue
		}
		allocated = append(allocated, claim)
		devices.allocatedClaims.Insert(client.ObjectKeyFromObject(claim))
		hold := devices.state.holdOf(claim.Status.Allocation.Devices.Results)
		devices.state.take(hold)
		pods := claimPods(claim)
		for _, pod := range pods {
			devices.byPod[pod.UID] = append(devices.byPod[pod.UID], &hold)
		}
		devices.consumers[&hold] = len(pods)
		if c.owners.claimIsFreeing(claim, pods) && c.podsGone(ctx, claim.Namespace, pods) {
			devices.freeing = append(devices.freeing, &hold)
		}
		for _, wlKey := range c.owners.claimWorkloads(claim.Namespace, pods) {
			devices.byWorkload[wlKey] = append(devices.byWorkload[wlKey], &hold)
		}
	}
	return allocated, nil
}

// bindingPods returns the Pods the claims are reserved for that the tracker does not show
// bound, placed on the node of their claim's devices. kube-scheduler reserves the claims
// of a Pod before it binds the Pod, so the claims already hold the Pod's devices. A Pod
// that cannot be read, or one whose claim is not restricted to one node, is left out, so
// its promise stays.
func (c *Checker) bindingPods(ctx context.Context, claims []*resourceapi.ResourceClaim) []*corev1.Pod {
	var pods []*corev1.Pod
	for _, claim := range claims {
		node := allocatedNode(claim.Status.Allocation)
		if node == "" {
			continue
		}
		for _, ref := range claim.Status.ReservedFor {
			if pod := c.untrackedPod(ctx, claim.Namespace, ref, node); pod != nil {
				pods = append(pods, pod)
			}
		}
	}
	return pods
}

// untrackedPod returns the Pod that the claim consumer names, when the tracker does not
// show it bound, placed on node unless it has one. It returns nil for another consumer, or
// a Pod that cannot be read.
func (c *Checker) untrackedPod(ctx context.Context, namespace string, ref resourceapi.ResourceClaimConsumerReference, node string) *corev1.Pod {
	key := client.ObjectKey{Namespace: namespace, Name: ref.Name}
	if ref.Resource != "pods" || ref.APIGroup != "" || c.owners.pods.Pod(key) != nil {
		return nil
	}
	var pod corev1.Pod
	if err := c.cl.Get(ctx, key, &pod); err != nil {
		if !apierrors.IsNotFound(err) {
			log.FromContext(ctx).V(3).Info("Could not read the Pod a claim is reserved for", "pod", klog.KRef(namespace, ref.Name), "error", err)
		}
		return nil
	}
	if pod.UID != ref.UID {
		return nil
	}
	if pod.Spec.NodeName == "" {
		pod.Spec.NodeName = node
	}
	return &pod
}

// allocatedNode returns the node that the allocation is restricted to, as the allocator
// writes it for devices local to one node, or "" for any other node selector.
func allocatedNode(allocation *resourceapi.AllocationResult) string {
	if allocation.NodeSelector == nil || len(allocation.NodeSelector.NodeSelectorTerms) != 1 {
		return ""
	}
	term := allocation.NodeSelector.NodeSelectorTerms[0]
	if len(term.MatchExpressions) != 0 || len(term.MatchFields) != 1 {
		return ""
	}
	field := term.MatchFields[0]
	if field.Key != metav1.ObjectNameField || field.Operator != corev1.NodeSelectorOpIn || len(field.Values) != 1 {
		return ""
	}
	return field.Values[0]
}

// claimsAllocated reports whether every claim of the Pod is seen allocated. Pods and
// claims come from different informers, so a Pod can be seen bound before its claims
// are. Until then, it counts as not bound, so that its promise keeps its devices taken.
func (d *snapshotDevices) claimsAllocated(pod *corev1.Pod) bool {
	for i := range pod.Spec.ResourceClaims {
		name, _, err := resourceclaim.Name(pod, &pod.Spec.ResourceClaims[i])
		if err != nil {
			// The claim is not created yet, so it is not allocated either.
			return false
		}
		if name != nil && !d.allocatedClaims.Has(client.ObjectKey{Namespace: pod.Namespace, Name: *name}) {
			return false
		}
	}
	if status := pod.Status.ExtendedResourceClaimStatus; status != nil {
		return d.allocatedClaims.Has(client.ObjectKey{Namespace: pod.Namespace, Name: status.ResourceClaimName})
	}
	return true
}

// podsGone reports whether the Pods are gone or finished. The tracker knows only Pods
// that run on a node, so a Pod that kube-scheduler is binding is missing from it while
// it already reserves the claim. A Pod that cannot be read keeps its devices.
func (c *Checker) podsGone(ctx context.Context, namespace string, pods []resourceapi.ResourceClaimConsumerReference) bool {
	for _, ref := range pods {
		var pod corev1.Pod
		if err := c.cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, &pod); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false
		}
		if pod.UID == ref.UID && !utilpod.IsTerminated(&pod) {
			return false
		}
	}
	return true
}

// addPromises takes the devices of an admitted Workload's Pods that are not bound yet,
// on their assigned nodes. Bound Pods hold theirs through allocated claims, and the
// Pods of an evicted Workload are going away.
func (c *Checker) addPromises(ctx context.Context, devices *snapshotDevices, wl *kueue.Workload) error {
	if wl == nil || wl.Status.Admission == nil || workload.IsFinished(wl) || workload.IsEvicted(wl) {
		return nil
	}
	wlKey := workload.Key(wl)
	reclaimable := workload.ReclaimableCounts(wl)
	granted := workload.ExtractGrantedPodSetCounts(wl)
	for _, psa := range wl.Status.Admission.PodSetAssignments {
		ps := utilpodset.FindPodSetByName(wl.Spec.PodSets, psa.Name)
		if ps == nil || !c.UsesDevices(&ps.Template.Spec) {
			continue
		}
		// A PodSet whose Pods all finished frees its devices, as TAS frees its topology
		// usage. A partly finished PodSet keeps both, since its nodes are not recorded.
		if features.Enabled(features.ReclaimablePods) && reclaimable[psa.Name] >= granted[psa.Name] {
			continue
		}
		nodeCounts := utiltas.NodePodCounts(utiltas.InternalFrom(psa.TopologyAssignment))
		if len(nodeCounts) == 0 {
			continue
		}
		// Pods and claims come from different informers, so a Pod seen bound before its
		// claim allocation is seen is counted by neither, until the next snapshot. A claim
		// allocated before its Pod is seen bound is counted twice, which only delays.
		placement := c.unboundPods(devices, NewDevicePlacement(ps, wl.Namespace, nodeCounts), wlKey)
		holds, err := c.reserve(ctx, devices, placement, true)
		devices.byWorkload[wlKey] = append(devices.byWorkload[wlKey], holds...)
		devices.promised[wlKey] = append(devices.promised[wlKey], holds...)
		if isContextError(err) {
			return err
		}
		if err != nil {
			// These devices can be admitted onto again, until the next snapshot, or
			// kube-scheduler at binding, sees them taken.
			log.FromContext(ctx).V(2).Info("Could not reserve the devices of an admitted Workload", "workload", klog.KObj(wl), "podSet", psa.Name, "error", err)
		}
	}
	return nil
}

// reserve allocates the claims of the placement's Pods on their nodes and takes the devices.
// It stops at the first Pod that does not fit, returning what it took so far, unless
// bestEffort, which goes on with the next node and returns the errors joined.
func (c *Checker) reserve(ctx context.Context, devices *snapshotDevices, placement DevicePlacement, bestEffort bool) ([]*deviceHold, error) {
	nodeCounts := c.byNodeName(placement.NodeCounts)
	// Sorted so that the same placement always takes the same devices.
	var nodeNames []string
	for _, nodeName := range slices.Sorted(maps.Keys(nodeCounts)) {
		if nodeCounts[nodeName] > 0 {
			nodeNames = append(nodeNames, nodeName)
		}
	}
	if len(nodeNames) == 0 {
		return nil, nil
	}
	claims, err := c.newResourceClaimsForPod(ctx, placement.PodTemplate)
	if err != nil || claims.isEmpty() {
		return nil, err
	}
	var holds []*deviceHold
	var errs []error
	for _, nodeName := range nodeNames {
		nodeHolds, err := c.reserveOnNode(ctx, devices, claims, nodeName, nodeCounts[nodeName])
		holds = append(holds, nodeHolds...)
		if err != nil {
			if !bestEffort || isContextError(err) {
				return holds, err
			}
			errs = append(errs, err)
		}
	}
	return holds, errors.Join(errs...)
}

// unboundPods leaves out of the placement the bound Pods of its owners, which hold
// their devices through their claims. A Pod can belong to more than one owner, as the
// slices of an elastic Job do, so the largest count on a node is left out.
func (c *Checker) unboundPods(devices *snapshotDevices, placement DevicePlacement, owners ...workload.Reference) DevicePlacement {
	counts := c.byNodeName(placement.NodeCounts)
	for node := range counts {
		var bound int32
		for _, owner := range owners {
			bound = max(bound, devices.bound[owner][placement.podSet][node])
		}
		counts[node] -= bound
	}
	placement.NodeCounts = counts
	return placement
}

// byNodeName keys Pod counts by node name. TAS keys them by node name for an injected
// hostname level, and by the hostname label for a declared one.
func (c *Checker) byNodeName(counts map[string]int32) map[string]int32 {
	byName := make(map[string]int32, len(counts))
	for value, count := range counts {
		if c.nodes[value] == nil {
			if node := c.byHostname[value]; node != nil {
				value = node.Name
			}
		}
		byName[value] += count
	}
	return byName
}

func (c *Checker) reserveOnNode(ctx context.Context, devices *snapshotDevices, claims resourceClaimsForPod, nodeName string, count int32) ([]*deviceHold, error) {
	node := c.nodes[nodeName]
	if node == nil {
		return nil, fmt.Errorf("node %q is not in the snapshot", nodeName)
	}
	var holds []*deviceHold
	for range count {
		allocator, err := devices.allocators.forNode(ctx, node)
		if err != nil {
			return holds, err
		}
		results, err := allocator.Allocate(ctx, node, claims.forNode(node))
		if err != nil {
			if isContextError(err) {
				return holds, err
			}
			return holds, fmt.Errorf("%w on node %q: %w", errDevicesDoNotFit, nodeName, err)
		}
		if results == nil {
			return holds, fmt.Errorf("%w on node %q", errDevicesDoNotFit, nodeName)
		}
		hold := devices.state.holdOfAllocations(results)
		devices.state.take(hold)
		holds = append(holds, &hold)
	}
	return holds, nil
}

// deviceClassCache serves the DeviceClasses read when the allocator was built. The
// upstream lister takes no context yet is called during allocation, so every class is
// resolved up front.
type deviceClassCache struct {
	all    []*resourceapi.DeviceClass
	byName map[string]*resourceapi.DeviceClass
}

func newDeviceClassCache(ctx context.Context, cl client.Client) (*deviceClassCache, error) {
	var deviceClasses resourceapi.DeviceClassList
	if err := cl.List(ctx, &deviceClasses); err != nil {
		return nil, err
	}
	cache := &deviceClassCache{
		all:    make([]*resourceapi.DeviceClass, len(deviceClasses.Items)),
		byName: make(map[string]*resourceapi.DeviceClass, len(deviceClasses.Items)),
	}
	for i := range deviceClasses.Items {
		dc := &deviceClasses.Items[i]
		cache.all[i] = dc
		cache.byName[dc.Name] = dc
	}
	return cache, nil
}

func (l *deviceClassCache) List() ([]*resourceapi.DeviceClass, error) {
	return l.all, nil
}

func (l *deviceClassCache) Get(className string) (*resourceapi.DeviceClass, error) {
	dc, found := l.byName[className]
	if !found {
		return nil, apierrors.NewNotFound(resourceapi.Resource("deviceclasses"), className)
	}
	return dc, nil
}
