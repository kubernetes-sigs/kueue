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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/kueue/pkg/features"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
)

// nodesSnapshot is a read-only snapshot of nodesCache, taken at one moment.
// Later changes to nodesCache do not change the snapshot.
type nodesSnapshot struct {
	// generation is the generation of nodesCache when the snapshot was taken.
	// TASFlavorCache compares it with the generation of its cached
	// topologyTree to decide whether the tree can be reused.
	generation int64

	// nodes are all the nodes that nodesCache held when the snapshot was
	// taken, in their stripped form (see copyAndStripNode). Do not modify the
	// slice or the Nodes.
	nodes []*corev1.Node

	// unschedulableOrNotReadyNodes are the names of the nodes in nodes that
	// were unschedulable or not Ready when the snapshot was taken. It is nil
	// when all nodes in the snapshot were schedulable and Ready.
	unschedulableOrNotReadyNodes sets.Set[string]
}

// isSchedulableAndReady reports whether a node in the snapshot was schedulable
// and Ready when the snapshot was taken. Callers must pass names of nodes that
// belong to this snapshot. It returns false if the snapshot is nil.
func (s *nodesSnapshot) isSchedulableAndReady(nodeName string) bool {
	return s != nil && !s.unschedulableOrNotReadyNodes.Has(nodeName)
}

// find returns the nodes of the snapshot that belong to a TAS flavor: the
// nodes that have all the given nodeLabels with the same values, and a label
// for every topology level. With SchedulerLibraryIntegration, nodes that are
// unschedulable or not Ready are skipped, unless the lowest level is the
// hostname.
func (s *nodesSnapshot) find(nodeLabels map[string]string, levels []string) []*corev1.Node {
	filteredNodes := make([]*corev1.Node, 0, len(s.nodes))
	shouldExcludeUnschedulableAndNotReadyNodes :=
		features.Enabled(features.SchedulerLibraryIntegration) &&
			(len(levels) == 0 || !utiltas.IsLowestLevelHostname(levels))

	for _, node := range s.nodes {
		if shouldExcludeUnschedulableAndNotReadyNodes && s.unschedulableOrNotReadyNodes.Has(node.Name) {
			continue
		}
		if utiltas.NodeMatchesFlavor(node.Labels, nodeLabels, levels) {
			filteredNodes = append(filteredNodes, node)
		}
	}
	return filteredNodes
}

type nodesCache struct {
	lock sync.RWMutex

	// nodes stores stripped Node views that nodesCache treats as immutable. sync
	// replaces an entry rather than mutating it. The views share Labels, Taints,
	// and Allocatable with the input Node, so callers must not mutate those fields
	// after sync.
	nodes map[string]*corev1.Node

	// generation increments when a node is added or removed, when its labels,
	// taints, allocatable resources, or unschedulable flag change, or when it
	// turns Ready or not Ready - not on every Node update event.
	generation int64

	// unschedulableOrNotReadyNodes tracks names of cached nodes that are
	// unschedulable or not Ready. It stays empty when
	// SchedulerLibraryIntegration is disabled.
	unschedulableOrNotReadyNodes sets.Set[string]
}

func newNodesCache() *nodesCache {
	return &nodesCache{
		nodes:                        make(map[string]*corev1.Node),
		unschedulableOrNotReadyNodes: sets.New[string](),
	}
}

func (t *nodesCache) sync(node *corev1.Node) {
	unschedulableOrNotReady := node.Spec.Unschedulable ||
		!utiltas.IsNodeStatusConditionTrue(node.Status.Conditions, corev1.NodeReady)
	t.lock.Lock()
	defer t.lock.Unlock()

	if !features.Enabled(features.SchedulerLibraryIntegration) && unschedulableOrNotReady {
		t.deleteWithoutLock(node.Name)
		return
	}

	availabilityChanged := t.unschedulableOrNotReadyNodes.Has(node.Name) != unschedulableOrNotReady
	if unschedulableOrNotReady {
		t.unschedulableOrNotReadyNodes.Insert(node.Name)
	} else {
		t.unschedulableOrNotReadyNodes.Delete(node.Name)
	}

	stripped := copyAndStripNode(node)
	existing, found := t.nodes[node.Name]
	nodeChanged := !found || !strippedNodesEqual(existing, stripped)

	if !nodeChanged && !availabilityChanged {
		return
	}

	if nodeChanged {
		t.nodes[node.Name] = stripped
	}
	t.generation++
}

func (t *nodesCache) delete(nodeName string) {
	t.lock.Lock()
	defer t.lock.Unlock()
	t.deleteWithoutLock(nodeName)
}

func (t *nodesCache) deleteWithoutLock(nodeName string) {
	if _, found := t.nodes[nodeName]; found {
		delete(t.nodes, nodeName)
		t.unschedulableOrNotReadyNodes.Delete(nodeName)
		t.generation++
	}
}

// snapshot returns a nodesSnapshot with the current content of the cache.
func (t *nodesCache) snapshot() *nodesSnapshot {
	t.lock.RLock()
	defer t.lock.RUnlock()

	nodes := make([]*corev1.Node, 0, len(t.nodes))
	for _, n := range t.nodes {
		nodes = append(nodes, n)
	}
	var unschedulableOrNotReadyNodes sets.Set[string]
	if len(t.unschedulableOrNotReadyNodes) > 0 {
		unschedulableOrNotReadyNodes = t.unschedulableOrNotReadyNodes.Clone()
	}
	return &nodesSnapshot{
		generation:                   t.generation,
		nodes:                        nodes,
		unschedulableOrNotReadyNodes: unschedulableOrNotReadyNodes,
	}
}

// copyAndStripNode creates a minimal copy of the Node object containing only the
// fields required for TAS scheduling (Name, Labels, Taints, and Allocatable).
// This reduces the memory footprint and, more importantly, minimizes the number
// of pointer fields the garbage collector needs to traverse in a large cluster
// with frequent scheduling activity.
func copyAndStripNode(node *corev1.Node) *corev1.Node {
	return &corev1.Node{
		Name:   node.Name,
		Labels: node.Labels,
		Spec: corev1.NodeSpec{
			Unschedulable: node.Spec.Unschedulable,
			Taints:        node.Spec.Taints,
		},
		Status: corev1.NodeStatus{
			Allocatable: node.Status.Allocatable,
		},
	}
}

// strippedNodesEqual reports whether two stripped nodes carry semantically
// identical scheduling-relevant information. It is used to avoid bumping the
// nodesCache generation for Node updates that do not affect TAS scheduling,
// such as kubelet heartbeats.
func strippedNodesEqual(a, b *corev1.Node) bool {
	return maps.Equal(a.Labels, b.Labels) &&
		a.Spec.Unschedulable == b.Spec.Unschedulable &&
		equality.Semantic.DeepEqual(a.Spec.Taints, b.Spec.Taints) &&
		equality.Semantic.DeepEqual(a.Status.Allocatable, b.Status.Allocatable)
}
