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
	"slices"
	"sync"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
)

type tasCache struct {
	sync.RWMutex
	client            client.Client
	flavors           map[kueue.ResourceFlavorReference]flavorInformation
	topologies        map[kueue.TopologyReference]topologyInformation
	flavorCache       map[kueue.ResourceFlavorReference]*TASFlavorCache
	resourceFormatter *resources.ResourceFormatter

	nonTasUsageCache *nonTasUsageCache
	nodesCache       *nodesCache
}

func NewTASCache(client client.Client, resourceFormatter *resources.ResourceFormatter) tasCache {
	return tasCache{
		client:            client,
		flavors:           make(map[kueue.ResourceFlavorReference]flavorInformation),
		topologies:        make(map[kueue.TopologyReference]topologyInformation),
		flavorCache:       make(map[kueue.ResourceFlavorReference]*TASFlavorCache),
		resourceFormatter: resourceFormatter,
		nonTasUsageCache: &nonTasUsageCache{
			podUsage:               make(map[types.NamespacedName]podUsageValue),
			nodeUsage:              make(map[string]resources.Requests),
			tasPodUsage:            make(map[types.NamespacedName]*tasPodUsageValue),
			tasPodsByWorkload:      make(map[workload.Reference]map[types.NamespacedName]*tasPodUsageValue),
			tasPodsBySliceWorkload: make(map[workload.Reference]map[types.NamespacedName]*tasPodUsageValue),
			lock:                   sync.RWMutex{},
		},
		nodesCache: newNodesCache(),
	}
}

func (t *tasCache) Get(name kueue.ResourceFlavorReference) *TASFlavorCache {
	t.RLock()
	defer t.RUnlock()
	return t.flavorCache[name]
}

// Clone returns a shallow copy of the map
func (t *tasCache) Clone() map[kueue.ResourceFlavorReference]*TASFlavorCache {
	t.RLock()
	defer t.RUnlock()
	return maps.Clone(t.flavorCache)
}

// AddOrUpdateFlavor registers or updates a TAS flavor in the cache.
// If flavor.Spec.TopologyName is nil, any existing entry for the flavor is removed.
// It reports whether a new TASFlavorCache entry was created for the flavor.
func (t *tasCache) AddOrUpdateFlavor(flavor *kueue.ResourceFlavor) bool {
	name := kueue.ResourceFlavorReference(flavor.Name)
	if flavor.Spec.TopologyName == nil {
		t.DeleteFlavor(name)
		return false
	}
	t.Lock()
	defer t.Unlock()
	tolerations := slices.Clone(flavor.Spec.Tolerations)
	nodeLabels := maps.Clone(flavor.Spec.NodeLabels)
	if flavorInfo, ok := t.flavors[name]; ok {
		if flavorInfo.TopologyName == *flavor.Spec.TopologyName {
			flavorInfo.Tolerations = tolerations
			flavorInfo.NodeLabels = nodeLabels
			t.flavors[name] = flavorInfo
			if flavorCache, ok := t.flavorCache[name]; ok {
				flavorCache.updateTolerations(tolerations)
				flavorCache.updateNodeLabels(nodeLabels)
			}
			return false
		}
		t.deleteFlavorCache(name)
	}
	flavorInfo := flavorInformation{
		TopologyName: *flavor.Spec.TopologyName,
		NodeLabels:   nodeLabels,
		Tolerations:  tolerations,
	}
	t.flavors[name] = flavorInfo
	if tInfo, ok := t.topologies[flavorInfo.TopologyName]; ok {
		t.flavorCache[name] = t.NewTASFlavorCache(tInfo, flavorInfo)
		return true
	}
	return false
}

// AddTopology registers or updates a Topology in the cache and returns the
// flavors for which a new TASFlavorCache entry was created.
func (t *tasCache) AddTopology(topology *kueue.Topology) []kueue.ResourceFlavorReference {
	t.Lock()
	defer t.Unlock()
	name := kueue.TopologyReference(topology.Name)
	tInfo := topologyInformation{
		Levels: utiltas.Levels(topology),
	}
	t.topologies[name] = tInfo
	var created []kueue.ResourceFlavorReference
	for fName, flavorInfo := range t.flavors {
		if flavorInfo.TopologyName != name {
			continue
		}
		if c, ok := t.flavorCache[fName]; ok {
			// Update the levels in place: rebuilding the cache entry would drop
			// the usage accumulated from admitted workloads.
			c.updateTopology(tInfo)
		} else {
			t.flavorCache[fName] = t.NewTASFlavorCache(tInfo, flavorInfo)
			created = append(created, fName)
		}
	}
	return created
}

func (t *tasCache) DeleteFlavor(name kueue.ResourceFlavorReference) {
	t.Lock()
	defer t.Unlock()
	delete(t.flavors, name)
	t.deleteFlavorCache(name)
}

func (t *tasCache) DeleteTopology(name kueue.TopologyReference) {
	t.Lock()
	defer t.Unlock()
	delete(t.topologies, name)
	for flavor, c := range t.flavorCache {
		if c.flavor.TopologyName == name {
			t.deleteFlavorCache(flavor)
		}
	}
}

// deleteFlavorCache drops the cache of the flavor with the usage that it
// holds, and drops the flavor from the reservations of affected Workloads
// (removing a reservation when no other flavor still holds usage).
// Must be called under the write lock.
func (t *tasCache) deleteFlavorCache(name kueue.ResourceFlavorReference) {
	deleted := t.flavorCache[name]
	delete(t.flavorCache, name)
	if deleted == nil || !features.Enabled(features.TASResidualPodAccounting) {
		return
	}
	for ref := range deleted.wlUsage {
		t.nonTasUsageCache.dropFlavorFromTASReservation(ref, name)
	}
}

func podSetUsesFlavor(flavors map[corev1.ResourceName]kueue.ResourceFlavorReference, target kueue.ResourceFlavorReference) bool {
	for _, flv := range flavors {
		if flv == target {
			return true
		}
	}
	return false
}

// matchingTASFlavorRequests returns the DomainRequests of wi's active TAS
// PodSets assigned to flavor whose TopologyRequest.Levels match flavorLevels,
// without copying for the common single-PodSet case.
func matchingTASFlavorRequests(wi *workload.Info, flavor kueue.ResourceFlavorReference, flavorLevels []string) (matching []workload.TopologyDomainRequests, usedFlavor bool) {
	reclaimable := features.Enabled(features.ReclaimablePods)
	var owned bool
	for _, ps := range wi.TotalRequests {
		if ps.TopologyRequest == nil || (reclaimable && ps.Count == 0) {
			continue
		}
		if !podSetUsesFlavor(ps.Flavors, flavor) {
			continue
		}
		usedFlavor = true
		if !assignmentLevelsMatchFlavor(ps.TopologyRequest.Levels, flavorLevels) {
			continue
		}
		if matching == nil {
			matching = ps.TopologyRequest.DomainRequests
			continue
		}
		if !owned {
			combined := make([]workload.TopologyDomainRequests, len(matching), len(matching)+len(ps.TopologyRequest.DomainRequests))
			copy(combined, matching)
			matching = combined
			owned = true
		}
		matching = append(matching, ps.TopologyRequest.DomainRequests...)
	}
	return matching, usedFlavor
}

// syncFlavorWorkloadUsage restores the Workload's TAS usage for flavor when
// flavor is cached, the Workload does not already hold usage in it, and its
// TopologyAssignment levels match the flavor's Topology, updating reservations
// atomically under the write lock.
func (t *tasCache) syncFlavorWorkloadUsage(log logr.Logger, flavor kueue.ResourceFlavorReference, wi *workload.Info) {
	if !features.Enabled(features.TopologyAwareScheduling) || !wi.IsUsingTAS() {
		return
	}
	key := workload.Key(wi.Obj)
	t.Lock()
	defer t.Unlock()
	tasFlvCache := t.flavorCache[flavor]
	if tasFlvCache == nil {
		return
	}
	if _, found := tasFlvCache.wlUsage[key]; found {
		return
	}
	flavorLevels := tasFlvCache.TopologyLevels()
	matching, usedFlavor := matchingTASFlavorRequests(wi, flavor, flavorLevels)
	if !usedFlavor {
		return
	}
	if len(matching) == 0 {
		log.V(3).Info("Skipping TAS usage restoration because TopologyAssignment levels do not match flavor topology",
			"resourceFlavor", klog.KRef("", string(flavor)),
			"flavorLevels", flavorLevels)
		return
	}
	tasFlvCache.addUsage(log, key, matching)
	if features.Enabled(features.TASResidualPodAccounting) {
		t.nonTasUsageCache.addTASReservationForFlavors(wi, t.flavorCache)
	}
}

// updateWorkloadUsage adds the TAS usage of the Workload to the caches of its
// flavors, or removes it from them, and lists or unlists its reservation with
// it, so that the two cannot diverge.
func (t *tasCache) updateWorkloadUsage(log logr.Logger, wi *workload.Info, op usageOp) {
	key := workload.Key(wi.Obj)
	t.Lock()
	defer t.Unlock()
	holdsUsage := false
	if features.Enabled(features.TopologyAwareScheduling) && wi.IsUsingTAS() {
		reclaimable := features.Enabled(features.ReclaimablePods)
		var singleFlavor kueue.ResourceFlavorReference
		var seenFlavors sets.Set[kueue.ResourceFlavorReference]
		for _, ps := range wi.TotalRequests {
			if ps.TopologyRequest == nil || (reclaimable && ps.Count == 0) {
				continue
			}
			for _, tasFlavor := range ps.Flavors {
				if tasFlavor == singleFlavor {
					continue
				}
				if singleFlavor == "" {
					singleFlavor = tasFlavor
				} else {
					if seenFlavors == nil {
						seenFlavors = sets.New(singleFlavor)
					}
					if seenFlavors.Has(tasFlavor) {
						continue
					}
					seenFlavors.Insert(tasFlavor)
				}
				tasFlvCache := t.flavorCache[tasFlavor]
				switch {
				case tasFlvCache == nil:
					log.V(3).Info("TAS flavor used by workload not found in cache", "resourceFlavor", klog.KRef("", string(tasFlavor)))
				case op == add:
					flavorLevels := tasFlvCache.TopologyLevels()
					matching, _ := matchingTASFlavorRequests(wi, tasFlavor, flavorLevels)
					if len(matching) == 0 {
						log.V(3).Info("Skipping TAS usage because TopologyAssignment levels do not match flavor topology",
							"resourceFlavor", klog.KRef("", string(tasFlavor)),
							"flavorLevels", flavorLevels)
						if _, found := tasFlvCache.wlUsage[key]; found {
							tasFlvCache.removeUsage(log, key)
						}
						continue
					}
					tasFlvCache.addUsage(log, key, matching)
					holdsUsage = true
				case op == subtract:
					tasFlvCache.removeUsage(log, key)
				}
			}
		}
	}
	if !features.Enabled(features.TASResidualPodAccounting) {
		return
	}
	if holdsUsage {
		t.nonTasUsageCache.addTASReservationForFlavors(wi, t.flavorCache)
	} else {
		t.nonTasUsageCache.removeTASReservation(key)
	}
}

func (t *tasCache) unreservedTASUsageAndPods() (map[string]resources.Requests, []tasPodUsageValue) {
	return t.nonTasUsageCache.unreservedTASUsageAndPods()
}

func (t *tasCache) unreservedTASUsageAndPodsForSnapshots(tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot) (map[string]resources.Requests, []tasPodUsageValue) {
	return t.nonTasUsageCache.unreservedTASUsageAndPodsForSnapshots(tasSnapshots)
}

// UpdateNonTASUsage updates the non-TAS resource usage cache for the pod.
// Returns the node name when capacity may have been freed on a node.
func (t *tasCache) UpdateNonTASUsage(pod *corev1.Pod, log logr.Logger) string {
	return t.nonTasUsageCache.update(pod, log)
}

// DeleteNonTASUsageByKey removes the pod from the non-TAS resource usage cache.
// Returns the node name when an entry is removed.
func (t *tasCache) DeleteNonTASUsageByKey(key client.ObjectKey, log logr.Logger) string {
	return t.nonTasUsageCache.delete(key, log)
}

// UpdateTASPodUsage tracks a bound TAS Pod until it terminates or is deleted.
func (t *tasCache) UpdateTASPodUsage(pod *corev1.Pod, log logr.Logger) string {
	return t.nonTasUsageCache.updateTAS(pod, log)
}

// DeleteTASPodUsageByKey removes a TAS Pod's physical usage from the cache.
func (t *tasCache) DeleteTASPodUsageByKey(key client.ObjectKey, log logr.Logger) string {
	return t.nonTasUsageCache.deleteTAS(key, log)
}

func (t *tasCache) SyncNode(node *corev1.Node) {
	t.nodesCache.sync(node)
}

func (t *tasCache) DeleteNodeByName(nodeName string) {
	t.nodesCache.delete(nodeName)
}
