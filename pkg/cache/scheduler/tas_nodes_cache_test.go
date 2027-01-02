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
	"fmt"
	"strconv"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/testingjobs/node"
)

func TestNodesCache(t *testing.T) {
	nodeWrapper := node.MakeNode("test")

	testCases := map[string]struct {
		nodes     []corev1.Node
		op        func(nc *nodesCache)
		wantNodes []corev1.Node
	}{
		"sync not ready": {
			op: func(nc *nodesCache) {
				nc.sync(nodeWrapper.DeepCopy())
			},
		},
		"sync unschedulable and not ready": {
			op: func(nc *nodesCache) {
				nc.sync(nodeWrapper.Clone().Unschedulable().Obj())
			},
		},
		"sync ready and unschedulable": {
			op: func(nc *nodesCache) {
				nc.sync(nodeWrapper.Clone().Ready().Unschedulable().Obj())
			},
		},
		"sync ready": {
			op: func(nc *nodesCache) {
				nc.sync(nodeWrapper.Clone().Ready().Obj())
			},
			wantNodes: []corev1.Node{*nodeWrapper.Clone().Ready().Obj()},
		},
		"sync ready to not ready": {
			nodes: []corev1.Node{*nodeWrapper.Clone().Ready().Obj()},
			op: func(nc *nodesCache) {
				nc.sync(nodeWrapper.DeepCopy())
			},
		},
		"sync ready to unschedulable": {
			nodes: []corev1.Node{*nodeWrapper.Clone().Ready().Obj()},
			op: func(nc *nodesCache) {
				nc.sync(nodeWrapper.Clone().Unschedulable().Obj())
			},
		},
		"delete": {
			nodes: []corev1.Node{*nodeWrapper.Clone().Ready().Obj()},
			op: func(nc *nodesCache) {
				nc.delete(nodeWrapper.Node.Name)
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			// With SchedulerLibraryIntegration enabled, sync keeps unready and
			// unschedulable nodes in the cache; TestNodesCacheSync covers that path.
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, false)
			nc := newNodesCache()

			for i := range tc.nodes {
				nc.nodes[tc.nodes[i].Name] = copyAndStripNode(&tc.nodes[i])
			}

			tc.op(nc)

			wantNodesMap := make(map[string]*corev1.Node, len(tc.wantNodes))
			for i := range tc.wantNodes {
				wantNodesMap[tc.wantNodes[i].Name] = copyAndStripNode(&tc.wantNodes[i])
			}

			if diff := cmp.Diff(wantNodesMap, nc.nodes); diff != "" {
				t.Errorf("Unexpected nodes (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestNodesCacheFind(t *testing.T) {
	node1 := node.MakeNode("test1").Ready().Obj()
	node2 := node.MakeNode("test2").Label("cloud.provider.com/zone", "us-east-1a").Ready().Obj()
	node3 := node.MakeNode("test3").
		Label("cloud.provider.com/zone", "us-east-1a").
		Label("cloud.provider.com/topology-block", "b1").
		Ready().
		Obj()
	node4 := node.MakeNode("test4").Label("cloud.provider.com/zone", "us-east-1").Ready().Obj()
	node5 := node.MakeNode("test5").Label("cloud.provider.com/zone", "").Ready().Obj()
	// notReadyNode is only retained in the cache with SchedulerLibraryIntegration enabled.
	notReadyNode := node.MakeNode("test6").
		Label("cloud.provider.com/zone", "us-east-1a").
		Label("cloud.provider.com/topology-block", "b1").
		Label(corev1.LabelHostname, "test6").
		NotReady().
		Obj()

	nodes := []corev1.Node{*node1, *node2, *node3, *node4, *node5, *notReadyNode}

	testCases := map[string]struct {
		enableSchedulerLibraryIntegration bool
		nodeLabels                        map[string]string
		levels                            []string
		wantNodes                         []*corev1.Node
	}{
		"no nodeLabels and levels": {
			wantNodes: []*corev1.Node{
				copyAndStripNode(node1),
				copyAndStripNode(node2),
				copyAndStripNode(node3),
				copyAndStripNode(node4),
				copyAndStripNode(node5),
			},
		},
		"match labels": {
			nodeLabels: map[string]string{"cloud.provider.com/zone": "us-east-1a"},
			wantNodes:  []*corev1.Node{copyAndStripNode(node2), copyAndStripNode(node3)},
		},
		"empty label value matches only nodes with the label set to empty": {
			nodeLabels: map[string]string{"cloud.provider.com/zone": ""},
			wantNodes:  []*corev1.Node{copyAndStripNode(node5)},
		},
		"match levels": {
			levels:    []string{"cloud.provider.com/topology-block"},
			wantNodes: []*corev1.Node{copyAndStripNode(node3)},
		},
		"match labels and levels": {
			nodeLabels: map[string]string{"cloud.provider.com/zone": "us-east-1a"},
			levels:     []string{"cloud.provider.com/topology-block"},
			wantNodes:  []*corev1.Node{copyAndStripNode(node3)},
		},
		"FG enabled: no levels excludes the not-ready node": {
			enableSchedulerLibraryIntegration: true,
			wantNodes: []*corev1.Node{
				copyAndStripNode(node1),
				copyAndStripNode(node2),
				copyAndStripNode(node3),
				copyAndStripNode(node4),
				copyAndStripNode(node5),
			},
		},
		"FG enabled: non-hostname lowest level excludes the not-ready node": {
			enableSchedulerLibraryIntegration: true,
			levels:                            []string{"cloud.provider.com/topology-block"},
			wantNodes:                         []*corev1.Node{copyAndStripNode(node3)},
		},
		"FG enabled: hostname lowest level keeps the not-ready node for the scheduler library": {
			enableSchedulerLibraryIntegration: true,
			levels:                            []string{"cloud.provider.com/topology-block", corev1.LabelHostname},
			wantNodes:                         []*corev1.Node{copyAndStripNode(notReadyNode)},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, tc.enableSchedulerLibraryIntegration)
			nc := newNodesCache()
			for i := range nodes {
				nc.sync(&nodes[i])
			}

			gotNodes := nc.snapshot().find(tc.nodeLabels, tc.levels)
			if diff := cmp.Diff(tc.wantNodes, gotNodes, cmpopts.SortSlices(func(a, b *corev1.Node) bool {
				return a.Name < b.Name
			})); diff != "" {
				t.Errorf("Unexpected nodes (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestNodesCacheGeneration(t *testing.T) {
	baseNode := node.MakeNode("gen-test").
		Label("cloud.provider.com/zone", "us-east-1a").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
		}).
		Ready()

	testCases := map[string]struct {
		enableSchedulerLibraryIntegration bool
		prime                             []*corev1.Node
		op                                func(nc *nodesCache)
		wantDelta                         int64
	}{
		"sync of a new ready node bumps": {
			op: func(nc *nodesCache) {
				nc.sync(baseNode.Clone().Obj())
			},
			wantDelta: 1,
		},
		"re-sync of an identical node does not bump": {
			prime: []*corev1.Node{baseNode.Clone().Obj()},
			op: func(nc *nodesCache) {
				nc.sync(baseNode.Clone().Obj())
			},
			wantDelta: 0,
		},
		"heartbeat-only update does not bump": {
			prime: []*corev1.Node{baseNode.Clone().Obj()},
			op: func(nc *nodesCache) {
				nc.sync(baseNode.Clone().
					ResourceVersion("2").
					ConditionHeartbeat(corev1.NodeReady, metav1.Now()).
					Obj())
			},
			wantDelta: 0,
		},
		"equivalent allocatable expressed in different units does not bump": {
			prime: []*corev1.Node{baseNode.Clone().Obj()},
			op: func(nc *nodesCache) {
				nc.sync(baseNode.Clone().StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4000m"),
					corev1.ResourceMemory: resource.MustParse("16Gi"),
				}).Obj())
			},
			wantDelta: 0,
		},
		"label change bumps": {
			prime: []*corev1.Node{baseNode.Clone().Obj()},
			op: func(nc *nodesCache) {
				nc.sync(baseNode.Clone().Label("cloud.provider.com/zone", "us-east-1b").Obj())
			},
			wantDelta: 1,
		},
		"allocatable change bumps": {
			prime: []*corev1.Node{baseNode.Clone().Obj()},
			op: func(nc *nodesCache) {
				nc.sync(baseNode.Clone().StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("8"),
					corev1.ResourceMemory: resource.MustParse("16Gi"),
				}).Obj())
			},
			wantDelta: 1,
		},
		"taint change bumps": {
			prime: []*corev1.Node{baseNode.Clone().Obj()},
			op: func(nc *nodesCache) {
				nc.sync(baseNode.Clone().Taints(corev1.Taint{
					Key:    "example.com/gpu",
					Effect: corev1.TaintEffectNoSchedule,
				}).Obj())
			},
			wantDelta: 1,
		},
		"transition to unschedulable removes the node and bumps": {
			prime: []*corev1.Node{baseNode.Clone().Obj()},
			op: func(nc *nodesCache) {
				nc.sync(baseNode.Clone().Unschedulable().Obj())
			},
			wantDelta: 1,
		},
		"sync of an absent not-ready node does not bump": {
			op: func(nc *nodesCache) {
				nc.sync(node.MakeNode("gen-test").Obj())
			},
			wantDelta: 0,
		},
		"FG enabled: sync of an absent not-ready node adds it and bumps": {
			enableSchedulerLibraryIntegration: true,
			op: func(nc *nodesCache) {
				nc.sync(node.MakeNode("gen-test").Obj())
			},
			wantDelta: 1,
		},
		"FG enabled: transition to unschedulable keeps the node and bumps": {
			enableSchedulerLibraryIntegration: true,
			prime:                             []*corev1.Node{baseNode.Clone().Obj()},
			op: func(nc *nodesCache) {
				nc.sync(baseNode.Clone().Unschedulable().Obj())
			},
			wantDelta: 1,
		},
		"delete of an existing node bumps": {
			prime: []*corev1.Node{baseNode.Clone().Obj()},
			op: func(nc *nodesCache) {
				nc.delete("gen-test")
			},
			wantDelta: 1,
		},
		"delete of an absent node does not bump": {
			op: func(nc *nodesCache) {
				nc.delete("other")
			},
			wantDelta: 0,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, tc.enableSchedulerLibraryIntegration)
			nc := newNodesCache()
			for _, n := range tc.prime {
				nc.sync(n)
			}
			beforeNodesSnapshot := nc.snapshot()
			tc.op(nc)
			afterNodesSnapshot := nc.snapshot()
			if delta := afterNodesSnapshot.generation - beforeNodesSnapshot.generation; delta != tc.wantDelta {
				t.Errorf("unexpected generation delta: got %d, want %d", delta, tc.wantDelta)
			}
		})
	}
}

func TestNodesCacheSync(t *testing.T) {
	nodeWrapper := node.MakeNode("test")

	testCases := map[string]struct {
		enableSchedulerLibraryIntegration bool
		prime                             []corev1.Node
		node                              *corev1.Node
		wantNodes                         []corev1.Node
		wantUnschedulableOrNotReady       []string
	}{
		"FG disabled: sync not ready removes node": {
			node: nodeWrapper.DeepCopy(),
		},
		"FG disabled: sync ready adds node": {
			node:      nodeWrapper.Clone().Ready().Obj(),
			wantNodes: []corev1.Node{*nodeWrapper.Clone().Ready().Obj()},
		},
		"FG enabled: sync not ready keeps node in cache and marks it unschedulable or not ready": {
			enableSchedulerLibraryIntegration: true,
			node:                              nodeWrapper.DeepCopy(),
			wantNodes:                         []corev1.Node{*nodeWrapper.DeepCopy()},
			wantUnschedulableOrNotReady:       []string{"test"},
		},
		"FG enabled: sync unschedulable keeps node in cache and marks it unschedulable or not ready": {
			enableSchedulerLibraryIntegration: true,
			node:                              nodeWrapper.Clone().Ready().Unschedulable().Obj(),
			wantNodes:                         []corev1.Node{*nodeWrapper.Clone().Ready().Unschedulable().Obj()},
			wantUnschedulableOrNotReady:       []string{"test"},
		},
		"FG enabled: sync ready adds node to cache without marking it unschedulable or not ready": {
			enableSchedulerLibraryIntegration: true,
			node:                              nodeWrapper.Clone().Ready().Obj(),
			wantNodes:                         []corev1.Node{*nodeWrapper.Clone().Ready().Obj()},
		},
		"FG enabled: sync ready clears previous unschedulable or not ready mark": {
			enableSchedulerLibraryIntegration: true,
			prime:                             []corev1.Node{*nodeWrapper.DeepCopy()},
			node:                              nodeWrapper.Clone().Ready().Obj(),
			wantNodes:                         []corev1.Node{*nodeWrapper.Clone().Ready().Obj()},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, tc.enableSchedulerLibraryIntegration)
			nc := newNodesCache()
			for i := range tc.prime {
				nc.sync(&tc.prime[i])
			}
			nc.sync(tc.node)

			wantNodeNameNodes := make(map[string]*corev1.Node, len(tc.wantNodes))
			for i := range tc.wantNodes {
				wantNodeNameNodes[tc.wantNodes[i].Name] = copyAndStripNode(&tc.wantNodes[i])
			}
			if diff := cmp.Diff(wantNodeNameNodes, nc.nodes, cmpopts.SortMaps(func(a, b string) bool {
				return a < b
			})); diff != "" {
				t.Errorf("Unexpected nodes (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(sets.New(tc.wantUnschedulableOrNotReady...), nc.unschedulableOrNotReadyNodes); diff != "" {
				t.Errorf("Unexpected unschedulableOrNotReadyNodes (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestNodesCacheSnapshot(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)

	nc := newNodesCache()
	readyNode := node.MakeNode("n-ready").
		Label("cloud.provider.com/zone", "us-east-1a").
		Label(corev1.LabelHostname, "n-ready").
		Ready().
		Obj()
	nc.sync(readyNode)
	if allHealthySnapshot := nc.snapshot(); allHealthySnapshot.unschedulableOrNotReadyNodes != nil {
		t.Errorf("Expected nil unschedulableOrNotReadyNodes when all nodes are healthy, got %v", allHealthySnapshot.unschedulableOrNotReadyNodes)
	}
	nc.sync(node.MakeNode("n-not-ready").
		Label("cloud.provider.com/zone", "us-east-1a").
		Label(corev1.LabelHostname, "n-not-ready").
		NotReady().
		Obj())
	nc.sync(node.MakeNode("n-unschedulable").
		Label("cloud.provider.com/zone", "us-east-1a").
		Label(corev1.LabelHostname, "n-unschedulable").
		Ready().
		Unschedulable().
		Obj())

	initialNodesSnapshot := nc.snapshot()
	gotAllNames := sets.New[string]()
	for _, n := range initialNodesSnapshot.nodes {
		gotAllNames.Insert(n.Name)
	}
	if diff := cmp.Diff(sets.New("n-ready", "n-not-ready", "n-unschedulable"), gotAllNames); diff != "" {
		t.Errorf("Unexpected all nodes (-want,+got):\n%s", diff)
	}
	if !initialNodesSnapshot.isSchedulableAndReady("n-ready") {
		t.Errorf("Expected n-ready to be schedulable and ready")
	}
	for _, name := range []string{"n-not-ready", "n-unschedulable"} {
		if initialNodesSnapshot.isSchedulableAndReady(name) {
			t.Errorf("Expected %q not to be schedulable and ready", name)
		}
	}
	var nilNodesSnapshot *nodesSnapshot
	if nilNodesSnapshot.isSchedulableAndReady("n-ready") {
		t.Errorf("Expected nil snapshot to report node as not schedulable and ready")
	}

	// With SchedulerLibraryIntegration, find keeps the unschedulable and not
	// Ready nodes when the lowest level is the hostname, and skips them otherwise.
	gotHostNames := sets.New[string]()
	for _, n := range initialNodesSnapshot.find(nil, []string{corev1.LabelHostname}) {
		gotHostNames.Insert(n.Name)
	}
	if diff := cmp.Diff(sets.New("n-ready", "n-not-ready", "n-unschedulable"), gotHostNames); diff != "" {
		t.Errorf("Unexpected hostname-level find nodes (-want,+got):\n%s", diff)
	}
	gotZoneNames := sets.New[string]()
	for _, n := range initialNodesSnapshot.find(nil, []string{"cloud.provider.com/zone"}) {
		gotZoneNames.Insert(n.Name)
	}
	if diff := cmp.Diff(sets.New("n-ready"), gotZoneNames); diff != "" {
		t.Errorf("Unexpected non-hostname find nodes (-want,+got):\n%s", diff)
	}

	// A sync that changes only the heartbeat does not change the generation.
	heartbeat := node.MakeNode("n-ready").
		Label("cloud.provider.com/zone", "us-east-1a").
		Label(corev1.LabelHostname, "n-ready").
		Ready().
		ResourceVersion("2").
		ConditionHeartbeat(corev1.NodeReady, metav1.Now()).
		Obj()
	nc.sync(heartbeat)
	if afterHeartbeatNodesSnapshot := nc.snapshot(); afterHeartbeatNodesSnapshot.generation != initialNodesSnapshot.generation {
		t.Errorf("Expected heartbeat-only sync to keep generation %d, got %d", initialNodesSnapshot.generation, afterHeartbeatNodesSnapshot.generation)
	}

	// A later sync must not change a snapshot that was taken before it.
	nc.sync(node.MakeNode("n-not-ready-2").NotReady().Obj())
	afterSyncNodesSnapshot := nc.snapshot()
	if afterSyncNodesSnapshot.generation != initialNodesSnapshot.generation+1 {
		t.Errorf("Unexpected snapshot generation: got %d, want %d", afterSyncNodesSnapshot.generation, initialNodesSnapshot.generation+1)
	}
	if initialNodesSnapshot.unschedulableOrNotReadyNodes.Has("n-not-ready-2") || len(initialNodesSnapshot.nodes) != 3 {
		t.Errorf("Previous snapshot observed subsequent sync: unschedulableOrNotReady=%t, len=%d",
			initialNodesSnapshot.unschedulableOrNotReadyNodes.Has("n-not-ready-2"), len(initialNodesSnapshot.nodes))
	}
	if afterSyncNodesSnapshot.isSchedulableAndReady("n-not-ready-2") || len(afterSyncNodesSnapshot.nodes) != 4 {
		t.Errorf("New snapshot missing synced not-ready node: ready=%t, len=%d",
			afterSyncNodesSnapshot.isSchedulableAndReady("n-not-ready-2"), len(afterSyncNodesSnapshot.nodes))
	}

	// A later delete must not change a snapshot that was taken before it.
	nc.delete("n-not-ready")
	afterDeleteNodesSnapshot := nc.snapshot()
	if afterDeleteNodesSnapshot.generation != afterSyncNodesSnapshot.generation+1 {
		t.Errorf("Unexpected snapshot generation after delete: got %d, want %d", afterDeleteNodesSnapshot.generation, afterSyncNodesSnapshot.generation+1)
	}
	if afterSyncNodesSnapshot.isSchedulableAndReady("n-not-ready") || len(afterSyncNodesSnapshot.nodes) != 4 {
		t.Errorf("Previous snapshot observed subsequent delete")
	}
	if afterDeleteNodesSnapshot.unschedulableOrNotReadyNodes.Has("n-not-ready") || len(afterDeleteNodesSnapshot.nodes) != 3 {
		t.Errorf("New snapshot still contains deleted node: unschedulableOrNotReady=%t, len=%d",
			afterDeleteNodesSnapshot.unschedulableOrNotReadyNodes.Has("n-not-ready"), len(afterDeleteNodesSnapshot.nodes))
	}
}

func TestNodesCacheSnapshotConcurrentAccess(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)

	const (
		nodeCount  = 16
		iterations = 300
		readers    = 4
	)
	nc := newNodesCache()
	for i := range nodeCount {
		nc.sync(node.MakeNode(fmt.Sprintf("node-%d", i)).
			Label("cloud.provider.com/zone", "us-east-1a").
			Label(corev1.LabelHostname, fmt.Sprintf("node-%d", i)).
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}).
			Ready().
			Obj())
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range iterations {
			name := fmt.Sprintf("node-%d", i%nodeCount)
			switch i % 4 {
			case 0:
				// Change the allocatable resources.
				nc.sync(node.MakeNode(name).
					Label("cloud.provider.com/zone", "us-east-1a").
					Label(corev1.LabelHostname, name).
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse(strconv.Itoa(4 + (i % 3))),
					}).
					Ready().
					Obj())
			case 1:
				// Make the node not Ready.
				nc.sync(node.MakeNode(name).
					Label("cloud.provider.com/zone", "us-east-1a").
					Label(corev1.LabelHostname, name).
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}).
					NotReady().
					Obj())
			case 2:
				// Change only the heartbeat.
				nc.sync(node.MakeNode(name).
					Label("cloud.provider.com/zone", "us-east-1a").
					Label(corev1.LabelHostname, name).
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}).
					Ready().
					ResourceVersion(strconv.Itoa(i)).
					ConditionHeartbeat(corev1.NodeReady, metav1.Now()).
					Obj())
			case 3:
				nc.delete(name)
			}
		}
	})

	for range readers {
		wg.Go(func() {
			var lastGeneration int64
			for range iterations {
				nodesSnapshot := nc.snapshot()
				if nodesSnapshot.generation < lastGeneration {
					t.Errorf("observed non-monotonic generation: %d < %d", nodesSnapshot.generation, lastGeneration)
					return
				}
				lastGeneration = nodesSnapshot.generation

				nodeNames := sets.New[string]()
				for _, n := range nodesSnapshot.nodes {
					nodeNames.Insert(n.Name)
					_ = nodesSnapshot.isSchedulableAndReady(n.Name)
				}
				for unavailableName := range nodesSnapshot.unschedulableOrNotReadyNodes {
					if !nodeNames.Has(unavailableName) {
						t.Errorf("inconsistent snapshot: unschedulable or not-ready node %q is missing from nodes", unavailableName)
						return
					}
				}
				_ = nodesSnapshot.find(map[string]string{"cloud.provider.com/zone": "us-east-1a"}, []string{corev1.LabelHostname})
				for _, n := range nodesSnapshot.find(map[string]string{"cloud.provider.com/zone": "us-east-1a"}, []string{"cloud.provider.com/zone"}) {
					if !nodesSnapshot.isSchedulableAndReady(n.Name) {
						t.Errorf("non-hostname find returned unhealthy node %q", n.Name)
						return
					}
				}
			}
		})
	}

	wg.Wait()
}
