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
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
)

// usageOp indicates whether we should add or subtract the usage.
type usageOp int

const (
	// add usage to the cache
	add usageOp = iota
	// subtract usage from the cache
	subtract
)

func (u usageOp) asSignedOne() int {
	if u == add {
		return 1
	}
	return -1
}

type flavorInformation struct {
	// Name indicates the name of the topology specified in the
	// ResourceFlavor spec.topologyName field.
	TopologyName kueue.TopologyReference

	// nodeLabels is a map of nodeLabels defined in the ResourceFlavor object.
	NodeLabels map[string]string
	// tolerations represents the list of tolerations specified for the resource
	// flavor
	Tolerations []corev1.Toleration
}

type topologyInformation struct {
	// levels is a list of levels defined in the Topology object referenced
	// by the flavor corresponding to the cache.
	Levels []string
}

type TASFlavorCache struct {
	sync.RWMutex

	client client.Client

	// topology represents the part of the Topology specification, e.g. the list
	// of topology levels, relevant for TAS-scheduling.
	topology topologyInformation

	// flavor represents the part of the ResourceFlavor specification, e.g. the
	// list of node labels and tolerations, relevant for TAS-scheduling.
	flavor flavorInformation

	// usage maintains the usage per topology domain
	usage map[utiltas.TopologyDomainID]resources.Requests

	// wlUsage tracks the usage coming from workloads, so that we can make the
	// usage removal indempotent - skip if it was not added.
	// The lock of tasCache guards it: tasCache.updateWorkloadUsage changes it
	// together with the reservations that tasCache lists for the same workloads.
	wlUsage map[workload.Reference][]workload.TopologyDomainRequests

	// nonTasUsageCache maintains the usage coming from non-TAS pods,
	// e.g. static Pods or DaemonSet pods.
	nonTasUsageCache *nonTasUsageCache

	resourceFormatter *resources.ResourceFormatter

	// treeLock guards tree. It is separate from the embedded RWMutex because
	// snapshot() holds only the read lock, but must store the tree it built.
	treeLock sync.Mutex

	// tree caches the static topology structure derived from the node set at
	// tree.generation. It is shared read-only by the snapshots of the flavor
	// and reused across scheduling cycles until the node set changes.
	tree *topologyTree
}

func (t *tasCache) NewTASFlavorCache(topologyInfo topologyInformation,
	flavorInfo flavorInformation) *TASFlavorCache {
	return &TASFlavorCache{
		client:            t.client,
		topology:          topologyInfo,
		flavor:            flavorInfo,
		usage:             make(map[utiltas.TopologyDomainID]resources.Requests),
		wlUsage:           make(map[workload.Reference][]workload.TopologyDomainRequests),
		nonTasUsageCache:  t.nonTasUsageCache,
		resourceFormatter: t.resourceFormatter,
	}
}

func (c *TASFlavorCache) updateTolerations(tolerations []corev1.Toleration) {
	c.Lock()
	defer c.Unlock()
	c.flavor.Tolerations = tolerations
}

func (c *TASFlavorCache) updateNodeLabels(nodeLabels map[string]string) {
	c.Lock()
	defer c.Unlock()
	if maps.Equal(c.flavor.NodeLabels, nodeLabels) {
		return
	}
	c.flavor.NodeLabels = nodeLabels
	c.treeLock.Lock()
	defer c.treeLock.Unlock()
	c.tree = nil
}

func (c *TASFlavorCache) updateTopology(topology topologyInformation) {
	c.Lock()
	defer c.Unlock()
	levelsChanged := !slices.Equal(c.topology.Levels, topology.Levels)
	c.topology = topology
	if !levelsChanged {
		return
	}
	c.treeLock.Lock()
	defer c.treeLock.Unlock()
	c.tree = nil
}

// NodeLabels returns the node labels of the flavor. The returned map is safe to
// read without holding the lock, because updateNodeLabels always replaces the
// whole map with a copy owned by the cache, and never mutates it in place.
func (c *TASFlavorCache) NodeLabels() map[string]string {
	c.RLock()
	defer c.RUnlock()
	return c.flavor.NodeLabels
}

func (c *TASFlavorCache) Topology() kueue.TopologyReference {
	return c.flavor.TopologyName
}

// TopologyLevels returns the levels of the topology referenced by the flavor.
// The returned slice is safe to read without holding the lock, because
// updateTopology always replaces the whole topologyInformation with one owning
// a freshly built slice, and never mutates it in place.
func (c *TASFlavorCache) TopologyLevels() []string {
	c.RLock()
	defer c.RUnlock()
	return c.topology.Levels
}

// assignmentLevelsMatchFlavor reports whether a TopologyAssignment's Levels
// match the domain key space of a flavor with flavorLevels. For topologies
// declaring kubernetes.io/hostname as the lowest level, TopologyAssignments
// publish only [kubernetes.io/hostname]; otherwise they publish all declared
// levels of the Topology.
func assignmentLevelsMatchFlavor(assignmentLevels, flavorLevels []string) bool {
	if len(flavorLevels) == 0 {
		return false
	}
	if utiltas.IsLowestLevelHostname(flavorLevels) {
		return len(assignmentLevels) == 1 && assignmentLevels[0] == corev1.LabelHostname
	}
	return slices.Equal(assignmentLevels, flavorLevels)
}

func (c *TASFlavorCache) matchesAssignmentLevels(assignmentLevels []string) bool {
	return assignmentLevelsMatchFlavor(assignmentLevels, c.TopologyLevels())
}

func (c *TASFlavorCache) snapshot(
	ctx context.Context,
	log logr.Logger,
	nodesSnapshot *nodesSnapshot,
	aggregatedDomainUsages map[utiltas.TopologyDomainID]resources.Requests,
) (*TASFlavorSnapshot, error) {
	c.RLock()
	defer c.RUnlock()

	tree, treeReused := c.cachedOrBuiltTree(nodesSnapshot)

	if logV := log.V(3); logV.Enabled() {
		logV.Info("Constructing TAS snapshot",
			"nodeLabels", c.flavor.NodeLabels,
			"levels", c.topology.Levels,
			"nodeCount", len(tree.nodes),
			"treeReused", treeReused,
			"crossFlavorAggregation", aggregatedDomainUsages != nil,
		)
	}

	snapshot := newTASFlavorSnapshot(log, c.flavor, tree, withResourceFormatter(c.resourceFormatter))
	tasDomainUsages := c.usage
	if aggregatedDomainUsages != nil {
		tasDomainUsages = aggregatedDomainUsages
	}
	snapshot.addTASUsageForHeldDomains(tasDomainUsages)
	c.nonTasUsageCache.forEachNodeUsage(func(nodeName string, usage resources.Requests) {
		if domainID, ok := tree.nodeToDomain[nodeName]; ok {
			snapshot.addNonTASUsage(domainID, usage)
		}
	})
	return snapshot, nil
}

// cachedOrBuiltTree returns the cached topology tree when its nodesCache
// generation matches nodesSnapshot. Otherwise, it builds a tree from
// nodesSnapshot, stores it if the cache is empty or holds an older tree, and
// returns a tree for nodesSnapshot.generation. If a concurrent caller already
// stored a tree for the same generation, it returns that cached tree instead.
// The bool result is true only when no tree was built. The returned tree must
// not be mutated.
//
// With TASCacheTopologyTree disabled the cache is neither read nor written, so
// every snapshot gets a tree of its own and no tree is ever shared. Note that
// storeTree must be skipped too: it returns the cached tree for equal
// generations, which a concurrent caller may have stored, and that would share
// a tree.
func (c *TASFlavorCache) cachedOrBuiltTree(nodesSnapshot *nodesSnapshot) (*topologyTree, bool) {
	cacheTree := features.Enabled(features.TASCacheTopologyTree)
	if cacheTree {
		if tree := c.cachedTree(); tree != nil && tree.generation == nodesSnapshot.generation {
			return tree, true
		}
	}
	// snapshot already holds c.RLock. Do not use c.NodeLabels here: a recursive
	// RLock can deadlock if a writer is waiting between the two acquisitions.
	nodes := nodesSnapshot.find(c.flavor.NodeLabels, c.topology.Levels)
	tree := newTopologyTree(c.topology.Levels, nodes, nodesSnapshot.generation)
	if !cacheTree {
		return tree, false
	}
	return c.storeTree(tree), false
}

func (c *TASFlavorCache) cachedTree() *topologyTree {
	c.treeLock.Lock()
	defer c.treeLock.Unlock()
	return c.tree
}

func (c *TASFlavorCache) storeTree(tree *topologyTree) *topologyTree {
	c.treeLock.Lock()
	defer c.treeLock.Unlock()
	// Concurrent snapshot callers may race to store a rebuilt tree; keep the
	// newest one so the cache cannot regress to an older generation.
	switch {
	case c.tree == nil || tree.generation > c.tree.generation:
		c.tree = tree
		return tree
	case tree.generation == c.tree.generation:
		return c.tree
	default:
		// A newer generation is already cached. Return the tree built for the
		// caller's nodesSnapshot so it stays consistent with the snapshot's evaluators.
		return tree
	}
}

func (c *TASFlavorCache) addUsage(log logr.Logger, key workload.Reference, topologyRequests []workload.TopologyDomainRequests) {
	if _, found := c.wlUsage[key]; found {
		log.V(3).Info("Workload usage already exists in TAS flavor cache, self-healing by replacing it")
		c.removeUsage(log, key)
	}
	c.wlUsage[key] = slices.Clone(topologyRequests)
	c.updateUsage(topologyRequests, add)
}

func (c *TASFlavorCache) removeUsage(log logr.Logger, key workload.Reference) {
	value, found := c.wlUsage[key]
	if !found {
		log.V(3).Info("Workload usage not found during removal from TAS flavor cache")
		return
	}
	c.updateUsage(value, subtract)
	delete(c.wlUsage, key)
}

func (c *TASFlavorCache) updateUsage(topologyRequests []workload.TopologyDomainRequests, op usageOp) {
	c.Lock()
	defer c.Unlock()
	for _, tr := range topologyRequests {
		domainID := utiltas.DomainID(tr.Values)
		_, found := c.usage[domainID]
		if !found {
			c.usage[domainID] = resources.NewRequests()
		}
		if op == subtract {
			c.usage[domainID].Sub(tr.TotalRequests())
			c.usage[domainID].Sub(
				resources.NewRequestsFromMap(
					map[corev1.ResourceName]int64{corev1.ResourcePods: int64(tr.Count)},
				),
			)
		} else {
			c.usage[domainID].Add(tr.TotalRequests())
			c.usage[domainID].Add(
				resources.NewRequestsFromMap(
					map[corev1.ResourceName]int64{corev1.ResourcePods: int64(tr.Count)},
				),
			)
		}
	}
}
