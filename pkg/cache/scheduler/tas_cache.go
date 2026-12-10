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

	// reservations lists the Workloads that hold usage in flavorCache. Only the
	// accounting for bound Pods reads it, so it stays empty while
	// TASResidualPodAccounting is disabled. Like the Pods that nonTasUsageCache
	// tracks, it does not catch up when the gate changes at runtime.
	reservations tasReservations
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
			tasNodeUsage:           make(map[workload.Reference]map[string]resources.Requests),
			lock:                   sync.RWMutex{},
		},
		nodesCache:   newNodesCache(),
		reservations: make(tasReservations),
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

func (t *tasCache) AddOrUpdateFlavor(flavor *kueue.ResourceFlavor) {
	t.Lock()
	defer t.Unlock()
	name := kueue.ResourceFlavorReference(flavor.Name)
	tolerations := slices.Clone(flavor.Spec.Tolerations)
	nodeLabels := maps.Clone(flavor.Spec.NodeLabels)
	if flavorInfo, ok := t.flavors[name]; ok {
		flavorInfo.Tolerations = tolerations
		flavorInfo.NodeLabels = nodeLabels
		t.flavors[name] = flavorInfo
		if flavorCache, ok := t.flavorCache[name]; ok {
			flavorCache.updateTolerations(tolerations)
			flavorCache.updateNodeLabels(nodeLabels)
		}
		return
	}
	flavorInfo := flavorInformation{
		TopologyName: *flavor.Spec.TopologyName,
		NodeLabels:   nodeLabels,
		Tolerations:  tolerations,
	}
	t.flavors[name] = flavorInfo
	if tInfo, ok := t.topologies[flavorInfo.TopologyName]; ok {
		t.flavorCache[name] = t.NewTASFlavorCache(tInfo, flavorInfo)
	}
}

func (t *tasCache) AddTopology(topology *kueue.Topology) {
	t.Lock()
	defer t.Unlock()
	name := kueue.TopologyReference(topology.Name)
	tInfo := topologyInformation{
		Levels: utiltas.Levels(topology),
	}
	t.topologies[name] = tInfo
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
		}
	}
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
// holds, and the reservations of the Workloads that hold usage in no other
// flavor. Must be called under the write lock.
func (t *tasCache) deleteFlavorCache(name kueue.ResourceFlavorReference) {
	deleted := t.flavorCache[name]
	delete(t.flavorCache, name)
	if deleted == nil || len(t.reservations) == 0 {
		return
	}
	for ref := range deleted.wlUsage {
		if !t.holdsWorkloadUsage(ref) {
			t.reservations.remove(ref)
		}
	}
}

// holdsWorkloadUsage reports whether a flavor cache holds usage of the
// Workload. Must be called under the lock.
func (t *tasCache) holdsWorkloadUsage(ref workload.Reference) bool {
	for _, flavorCache := range t.flavorCache {
		if _, found := flavorCache.wlUsage[ref]; found {
			return true
		}
	}
	return false
}

// updateWorkloadUsage adds the TAS usage of the Workload to the caches of its
// flavors, or removes it from them, and lists or unlists its reservation with
// it, so that the two cannot diverge.
func (t *tasCache) updateWorkloadUsage(log logr.Logger, wi *workload.Info, op usageOp) {
	key := workload.Key(wi.Obj)
	usage := wi.TASUsage()
	t.Lock()
	defer t.Unlock()
	holdsUsage := false
	for tasFlavor, tasUsage := range usage {
		tasFlvCache := t.flavorCache[tasFlavor]
		switch {
		case tasFlvCache == nil:
			log.V(3).Info("TAS flavor used by workload not found in cache", "resourceFlavor", klog.KRef("", string(tasFlavor)))
		case op == add:
			tasFlvCache.addUsage(log, key, tasUsage)
			holdsUsage = true
		case op == subtract:
			tasFlvCache.removeUsage(log, key)
		}
	}
	if holdsUsage && features.Enabled(features.TASResidualPodAccounting) {
		t.reservations.add(wi)
	} else {
		t.reservations.remove(key)
	}
}

func (t *tasCache) unreservedTASUsageAndPods() (map[string]resources.Requests, []tasPodUsageValue) {
	if !features.Enabled(features.TASResidualPodAccounting) {
		return nil, nil
	}
	t.RLock()
	defer t.RUnlock()
	return t.nonTasUsageCache.unreservedTASUsageAndPods(t.reservations)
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
