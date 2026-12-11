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
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

const (
	treeTestBlockLabel = "cloud.provider.com/topology-block"
	treeTestRackLabel  = "cloud.provider.com/topology-rack"
)

// The virtual hostname level must identify nodes by name: hostname labels
// are neither unique nor immutable, and two nodes sharing one label must
// not merge into a single leaf with pooled capacity.
func TestTreeVirtualLevelKeyedByNodeName(t *testing.T) {
	labeledNode := testingnode.MakeNode("").
		Label(treeTestBlockLabel, "b1").
		Label(treeTestRackLabel, "r1").
		StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}).
		Ready()
	testCases := map[string]struct {
		hostnameLabels []string
	}{
		"distinct hostname labels": {
			hostnameLabels: []string{"node-a", "node-b"},
		},
		"duplicate hostname labels": {
			hostnameLabels: []string{"dup", "dup"},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			tree := newTopologyTree(
				[]string{treeTestBlockLabel, treeTestRackLabel},
				[]*corev1.Node{
					labeledNode.Clone().Name("node-a").Label(corev1.LabelHostname, tc.hostnameLabels[0]).Obj(),
					labeledNode.Clone().Name("node-b").Label(corev1.LabelHostname, tc.hostnameLabels[1]).Obj(),
				},
				0,
			)
			if len(tree.leaves) != 2 {
				t.Fatalf("expected one leaf per node, got %d leaves for 2 nodes", len(tree.leaves))
			}
			nodeNames := sets.New[string]()
			for _, leaf := range tree.leaves {
				nodeNames.Insert(leaf.node.Name)
			}
			if !nodeNames.HasAll("node-a", "node-b") {
				t.Errorf("leaves must be backed by node-a and node-b, got %v", sets.List(nodeNames))
			}
		})
	}
}

func treeTestBalancedRequests(name kueue.PodSetReference) FlavorTASRequests {
	return FlavorTASRequests{{
		PodSet: &kueue.PodSet{
			Name: name,
			TopologyRequest: &kueue.PodSetTopologyRequest{
				Preferred: new(treeTestRackLabel),
			},
		},
		SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
		Count:             6,
	}}
}

func TestNewTopologyTreeCopiesAndRightSizesNodeSlice(t *testing.T) {
	readyTreeNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}).
		Ready()
	nodes := make([]*corev1.Node, 1, 100)
	nodes[0] = readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj()

	tree := newTopologyTree([]string{corev1.LabelHostname}, nodes, 0)
	if got, want := cap(tree.nodes), len(tree.nodes); got != want {
		t.Errorf("tree.nodes capacity = %d, want %d", got, want)
	}

	nodes[0] = nil
	if tree.nodes[0] == nil {
		t.Error("topology tree retained the input node slice")
	}
}

// domainKey identifies a domain in the dumps below. A leaf and root can share
// an ID, so the level is part of the key.
type domainKey struct {
	Level int
	ID    utiltas.TopologyDomainID
}

func domainKeyOf(dom *domain) domainKey {
	return domainKey{Level: len(dom.levelValues) - 1, ID: dom.id}
}

func (k domainKey) compare(other domainKey) int {
	if k.Level != other.Level {
		return k.Level - other.Level
	}
	return strings.Compare(string(k.ID), string(other.ID))
}

// snapshotDomainDump is a comparison representation of one domain of a
// TASFlavorSnapshot, used to verify that snapshots sharing a cached topology
// tree behave exactly like snapshots built from scratch.
type snapshotDomainDump struct {
	Parent       domainKey
	Children     []domainKey
	LevelValues  []string
	Root         bool
	Leaf         bool
	NodeName     string
	FreeCapacity resources.Requests
	TASUsage     resources.Requests
}

func dumpSnapshotTree(t *testing.T, s *TASFlavorSnapshot) map[domainKey]snapshotDomainDump {
	t.Helper()
	perLevelCount := 0
	for _, level := range s.domainsPerLevel {
		perLevelCount += len(level)
	}
	if perLevelCount != s.domainCount {
		t.Errorf("domainsPerLevel holds %d domains, want %d", perLevelCount, s.domainCount)
	}
	dump := make(map[domainKey]snapshotDomainDump, perLevelCount)
	for _, level := range s.domainsPerLevel {
		for id, dom := range level {
			d := snapshotDomainDump{
				LevelValues: dom.levelValues,
				Root:        s.roots[id] == dom,
			}
			if dom.parent != nil {
				d.Parent = domainKeyOf(dom.parent)
			}
			for _, child := range dom.children {
				d.Children = append(d.Children, domainKeyOf(child))
			}
			slices.SortFunc(d.Children, domainKey.compare)
			if leaf, found := s.leaves[id]; found && &leaf.domain == dom {
				d.Leaf = true
				leafCapacity := s.leafCapacityOf(leaf)
				if leafCapacity.freeCapacity != nil {
					d.FreeCapacity = leafCapacity.freeCapacity.Clone()
				}
				if leafCapacity.tasUsage != nil {
					d.TASUsage = leafCapacity.tasUsage.Clone()
				}
				if leaf.node != nil {
					d.NodeName = leaf.node.Name
				}
			}
			dump[domainKeyOf(dom)] = d
		}
	}
	return dump
}

func TestSnapshotWithReusedTreeMatchesColdBuild(t *testing.T) {
	testCases := map[string]struct {
		levels         []string
		tasUsageValues []string
	}{
		"lowest level is hostname": {
			levels:         []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname},
			tasUsageValues: []string{"b1", "r1", "n1"},
		},
		"lowest level is not hostname": {
			levels:         []string{treeTestBlockLabel, treeTestRackLabel},
			tasUsageValues: []string{"b1", "r1"},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			readyTreeNode := testingnode.MakeNode("").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("16Gi"),
					corev1.ResourcePods:   resource.MustParse("110"),
				}).
				Ready()
			ctx, log := utiltesting.ContextWithLog(t)
			tasCache := NewTASCache(nil, resources.NewResourceFormatter())
			for _, n := range []*corev1.Node{
				readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n2").Obj(),
				readyTreeNode.Clone().Name("n3").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n3").Obj(),
				readyTreeNode.Clone().Name("n4").Label(treeTestBlockLabel, "b2").Label(treeTestRackLabel, "r3").Label(corev1.LabelHostname, "n4").Obj(),
			} {
				tasCache.SyncNode(n)
			}
			tasCache.UpdateNonTASUsage(testingpod.MakePod("bg-1", "default").
				NodeName("n1").
				Request(corev1.ResourceCPU, "500m").
				StatusPhase(corev1.PodRunning).
				Obj(), log)
			fc := tasCache.NewTASFlavorCache(
				topologyInformation{Levels: tc.levels},
				flavorInformation{TopologyName: "default"},
			)
			fc.addUsage(log, "wl", []workload.TopologyDomainRequests{{
				Values:            tc.tasUsageValues,
				SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
				Count:             2,
			}})

			cold, err := fc.snapshot(ctx, log, tasCache.nodesCache.snapshot(), nil)
			if err != nil {
				t.Fatalf("cold snapshot failed: %v", err)
			}
			tree := fc.cachedTree()
			if tree == nil {
				t.Fatal("expected the cold build to store the topology tree")
			}
			reused, err := fc.snapshot(ctx, log, tasCache.nodesCache.snapshot(), nil)
			if err != nil {
				t.Fatalf("second snapshot failed: %v", err)
			}
			if fc.cachedTree() != tree {
				t.Error("expected the second snapshot to reuse the cached tree, but it was rebuilt")
			}
			if reused.topologyTree != tree {
				t.Error("expected the second snapshot to share the cached tree")
			}
			if diff := cmp.Diff(dumpSnapshotTree(t, cold), dumpSnapshotTree(t, reused), cmp.Comparer(resources.Equal)); diff != "" {
				t.Errorf("unexpected difference between cold-built and tree-reusing snapshots (-cold,+reused):\n%s", diff)
			}
		})
	}
}

func TestSnapshotsSharingTreeAreIsolated(t *testing.T) {
	readyTreeNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}).
		Ready()
	ctx, log := utiltesting.ContextWithLog(t)
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	tasCache.SyncNode(readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj())
	tasCache.SyncNode(readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n2").Obj())
	fc := tasCache.NewTASFlavorCache(
		topologyInformation{Levels: []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}},
		flavorInformation{TopologyName: "default"},
	)

	nodesSnapshot := tasCache.nodesCache.snapshot()
	first, err := fc.snapshot(ctx, log, nodesSnapshot, nil)
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	second, err := fc.snapshot(ctx, log, nodesSnapshot, nil)
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	leafID := utiltas.TopologyDomainID("n1")
	if first.leaves[leafID] != second.leaves[leafID] {
		t.Fatal("expected both snapshots to share the tree's leaf domain")
	}
	firstDump := dumpSnapshotTree(t, first)

	// Mutating one snapshot, as the scheduler does during a cycle, must not
	// leak into snapshots of other cycles.
	second.addTASUsage(leafID, resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}))
	second.addNonTASUsage(leafID, resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 500}))
	third, err := fc.snapshot(ctx, log, nodesSnapshot, nil)
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}
	if diff := cmp.Diff(firstDump, dumpSnapshotTree(t, third), cmp.Comparer(resources.Equal)); diff != "" {
		t.Errorf("usage applied to one snapshot leaked into another (-first,+third):\n%s", diff)
	}
}

func TestSnapshotsDoNotShareTreeWhenCachingDisabled(t *testing.T) {
	readyTreeNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}).
		Ready()
	features.SetFeatureGateDuringTest(t, features.TASCacheTopologyTree, false)
	ctx, log := utiltesting.ContextWithLog(t)
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	tasCache.SyncNode(readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj())
	tasCache.SyncNode(readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n2").Obj())
	fc := tasCache.NewTASFlavorCache(
		topologyInformation{Levels: []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}},
		flavorInformation{TopologyName: "default"},
	)

	nodesSnapshot := tasCache.nodesCache.snapshot()
	first, err := fc.snapshot(ctx, log, nodesSnapshot, nil)
	if err != nil {
		t.Fatalf("first snapshot failed: %v", err)
	}
	second, err := fc.snapshot(ctx, log, nodesSnapshot, nil)
	if err != nil {
		t.Fatalf("second snapshot failed: %v", err)
	}
	if first.topologyTree == second.topologyTree {
		t.Error("snapshots share a topology tree while TASCacheTopologyTree is disabled")
	}
	if fc.cachedTree() != nil {
		t.Error("the flavor cache retained a topology tree while TASCacheTopologyTree is disabled")
	}
}

func TestSnapshotReuseAfterBalancedPlacement(t *testing.T) {
	readyTreeNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}).
		Ready()
	features.SetFeatureGateDuringTest(t, features.TASBalancedPlacement, true)
	ctx, log := utiltesting.ContextWithLog(t)
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	tasCache.SyncNode(readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj())
	tasCache.SyncNode(readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n2").Obj())
	fc := tasCache.NewTASFlavorCache(
		topologyInformation{Levels: []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}},
		flavorInformation{TopologyName: "default"},
	)
	nodesSnapshot := tasCache.nodesCache.snapshot()
	snapshot, err := fc.snapshot(ctx, log, nodesSnapshot, nil)
	if err != nil {
		t.Fatalf("snapshot failed: %v", err)
	}

	requests := treeTestBalancedRequests("workers")
	evaluator := newNativeNodeEvaluator(nodesSnapshot)
	first := snapshot.FindTopologyAssignmentsForFlavor(ctx, requests, WithNodeFeasibilityEvaluator(evaluator))
	if failure := first.Failure(); failure != nil {
		t.Fatalf("first assignment failed: %s", failure.Reason)
	}
	if len(snapshot.domainStates) <= snapshot.domainCount {
		t.Fatalf("balanced placement created %d state slots for %d base domains, want clone state", len(snapshot.domainStates), snapshot.domainCount)
	}

	second := snapshot.FindTopologyAssignmentsForFlavor(ctx, requests, WithNodeFeasibilityEvaluator(evaluator))
	if failure := second.Failure(); failure != nil {
		t.Fatalf("second assignment failed: %s", failure.Reason)
	}
	if diff := cmp.Diff(first, second); diff != "" {
		t.Errorf("assignment changed after resetting clone state (-first,+second):\n%s", diff)
	}
}

func TestSnapshotsSharingTreeCanAssignConcurrently(t *testing.T) {
	readyTreeNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}).
		Ready()
	features.SetFeatureGateDuringTest(t, features.TASBalancedPlacement, true)
	ctx, log := utiltesting.ContextWithLog(t)
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	tasCache.SyncNode(readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj())
	tasCache.SyncNode(readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n2").Obj())
	fc := tasCache.NewTASFlavorCache(
		topologyInformation{Levels: []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}},
		flavorInformation{TopologyName: "default"},
	)

	nodesSnapshot := tasCache.nodesCache.snapshot()
	snapshots := make([]*TASFlavorSnapshot, 2)
	for i := range snapshots {
		var err error
		snapshots[i], err = fc.snapshot(ctx, log, nodesSnapshot, nil)
		if err != nil {
			t.Fatalf("snapshot %d failed: %v", i, err)
		}
	}
	if snapshots[0].topologyTree != snapshots[1].topologyTree {
		t.Fatal("expected snapshots to share the cached topology tree")
	}

	start := make(chan struct{})
	results := make(chan TASAssignmentsResult, len(snapshots))
	for _, snapshot := range snapshots {
		go func(snapshot *TASFlavorSnapshot) {
			<-start
			var result TASAssignmentsResult
			for range 20 {
				result = snapshot.FindTopologyAssignmentsForFlavor(ctx, treeTestBalancedRequests("workers"), WithNodeFeasibilityEvaluator(newNativeNodeEvaluator(nodesSnapshot)))
				if result.Failure() != nil {
					break
				}
			}
			results <- result
		}(snapshot)
	}
	close(start)

	got := make([]TASAssignmentsResult, 0, len(snapshots))
	for range snapshots {
		result := <-results
		if failure := result.Failure(); failure != nil {
			t.Fatalf("concurrent assignment failed: %s", failure.Reason)
		}
		got = append(got, result)
	}
	if diff := cmp.Diff(got[0], got[1]); diff != "" {
		t.Errorf("concurrent snapshots produced different assignments (-first,+second):\n%s", diff)
	}
}

func TestTopologyTreeInvalidation(t *testing.T) {
	readyTreeNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}).
		Ready()
	baseNode := testingnode.MakeNode("n3").
		Label(treeTestBlockLabel, "b3").
		Label(treeTestRackLabel, "r3").
		StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")})

	tests := map[string]struct {
		featureGates      map[featuregate.Feature]bool
		levels            []string
		extraNodes        []*corev1.Node
		initialNodeLabels map[string]string
		mutate            func(*tasCache, *TASFlavorCache)
		wantTreeReused    bool
		validate          func(*testing.T, *TASFlavorSnapshot)
	}{
		"heartbeat-only update": {
			levels: []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname},
			mutate: func(tasCache *tasCache, _ *TASFlavorCache) {
				tasCache.SyncNode(readyTreeNode.Clone().
					Name("n1").
					Label(treeTestBlockLabel, "b1").
					Label(treeTestRackLabel, "r1").
					Label(corev1.LabelHostname, "n1").
					ResourceVersion("2").
					ConditionHeartbeat(corev1.NodeReady, metav1.Now()).
					Obj())
			},
			wantTreeReused: true,
		},
		"allocatable change": {
			levels: []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname},
			mutate: func(tasCache *tasCache, _ *TASFlavorCache) {
				tasCache.SyncNode(readyTreeNode.Clone().
					Name("n1").
					Label(treeTestBlockLabel, "b1").
					Label(treeTestRackLabel, "r1").
					Label(corev1.LabelHostname, "n1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}).
					Obj())
			},
			validate: func(t *testing.T, snapshot *TASFlavorSnapshot) {
				n1Capacity := snapshot.leafCapacityOf(snapshot.leaves[utiltas.TopologyDomainID("n1")])
				if gotCapacity := n1Capacity.freeCapacity.ResourceValue(corev1.ResourceCPU); gotCapacity.CmpInt64(8000) != 0 {
					t.Errorf("snapshot has cpu capacity %s, want 8000", gotCapacity)
				}
			},
		},
		"node added": {
			levels: []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname},
			mutate: func(tasCache *tasCache, _ *TASFlavorCache) {
				tasCache.SyncNode(readyTreeNode.Clone().Name("n3").Label(treeTestBlockLabel, "b3").Label(treeTestRackLabel, "r3").Label(corev1.LabelHostname, "n3").Obj())
			},
			validate: func(t *testing.T, snapshot *TASFlavorSnapshot) {
				if _, found := snapshot.domainsPerLevel[0][utiltas.DomainID([]string{"b3"})]; !found {
					t.Error("snapshot does not contain the added node's block domain")
				}
			},
		},
		"node deletion": {
			levels: []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname},
			mutate: func(tasCache *tasCache, _ *TASFlavorCache) {
				tasCache.DeleteNodeByName("n2")
			},
			validate: func(t *testing.T, snapshot *TASFlavorSnapshot) {
				if _, found := snapshot.domainsPerLevel[0][utiltas.DomainID([]string{"b2"})]; found {
					t.Error("snapshot still contains the deleted node's block domain")
				}
			},
		},
		"flavor node selector change": {
			levels:            []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname},
			initialNodeLabels: map[string]string{treeTestBlockLabel: "b1"},
			mutate: func(_ *tasCache, fc *TASFlavorCache) {
				fc.updateNodeLabels(map[string]string{treeTestBlockLabel: "b2"})
			},
			validate: func(t *testing.T, snapshot *TASFlavorSnapshot) {
				if _, found := snapshot.leaves[utiltas.TopologyDomainID("n2")]; !found {
					t.Error("snapshot does not contain n2, newly selected by the flavor")
				}
				if _, found := snapshot.leaves[utiltas.TopologyDomainID("n1")]; found {
					t.Error("snapshot still contains n1, no longer selected by the flavor")
				}
			},
		},
		// Without a declared hostname level, the tree leaves out nodes that are not Ready.
		"node that becomes not Ready leaves the tree": {
			featureGates: map[featuregate.Feature]bool{features.SchedulerLibraryIntegration: true},
			levels:       []string{treeTestBlockLabel, treeTestRackLabel},
			extraNodes:   []*corev1.Node{baseNode.Clone().Ready().Obj()},
			mutate: func(tasCache *tasCache, _ *TASFlavorCache) {
				tasCache.SyncNode(baseNode.Clone().NotReady().Obj())
			},
			validate: func(t *testing.T, snapshot *TASFlavorSnapshot) {
				if diff := cmp.Diff(sets.New[utiltas.TopologyDomainID]("b1", "b2"), sets.KeySet(snapshot.domainsPerLevel[0])); diff != "" {
					t.Errorf("unexpected block domains (-want,+got):\n%s", diff)
				}
			},
		},
		"node that becomes Ready joins the tree": {
			featureGates: map[featuregate.Feature]bool{features.SchedulerLibraryIntegration: true},
			levels:       []string{treeTestBlockLabel, treeTestRackLabel},
			extraNodes:   []*corev1.Node{baseNode.Clone().NotReady().Obj()},
			mutate: func(tasCache *tasCache, _ *TASFlavorCache) {
				tasCache.SyncNode(baseNode.Clone().Ready().Obj())
			},
			validate: func(t *testing.T, snapshot *TASFlavorSnapshot) {
				if diff := cmp.Diff(sets.New[utiltas.TopologyDomainID]("b1", "b2", "b3"), sets.KeySet(snapshot.domainsPerLevel[0])); diff != "" {
					t.Errorf("unexpected block domains (-want,+got):\n%s", diff)
				}
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, log := utiltesting.ContextWithLog(t)
			tasCache := NewTASCache(nil, resources.NewResourceFormatter())
			tasCache.SyncNode(readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj())
			tasCache.SyncNode(readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b2").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n2").Obj())
			for _, node := range tc.extraNodes {
				tasCache.SyncNode(node)
			}
			fc := tasCache.NewTASFlavorCache(
				topologyInformation{Levels: tc.levels},
				flavorInformation{TopologyName: "default", NodeLabels: tc.initialNodeLabels},
			)

			if _, err := fc.snapshot(ctx, log, tasCache.nodesCache.snapshot(), nil); err != nil {
				t.Fatalf("initial snapshot failed: %v", err)
			}
			tree := fc.cachedTree()
			if tree == nil {
				t.Fatal("expected the cold build to store the topology tree")
			}

			tc.mutate(&tasCache, fc)
			snapshot, err := fc.snapshot(ctx, log, tasCache.nodesCache.snapshot(), nil)
			if err != nil {
				t.Fatalf("snapshot after cache mutation failed: %v", err)
			}
			if gotTreeReused := fc.cachedTree() == tree; gotTreeReused != tc.wantTreeReused {
				t.Errorf("cached tree reused = %t, want %t", gotTreeReused, tc.wantTreeReused)
			}
			if tc.validate != nil {
				tc.validate(t, snapshot)
			}
		})
	}
}

func TestFlavorSnapshotFromOlderNodesSnapshot(t *testing.T) {
	readyTreeNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}).
		Ready()
	ctx, log := utiltesting.ContextWithLog(t)
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	tasCache.SyncNode(readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj())
	olderNodesSnapshot := tasCache.nodesCache.snapshot()

	tasCache.SyncNode(readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b2").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n2").Obj())
	newerNodesSnapshot := tasCache.nodesCache.snapshot()

	fc := tasCache.NewTASFlavorCache(
		topologyInformation{Levels: []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}},
		flavorInformation{TopologyName: "default"},
	)

	// First cache a tree built from the newer nodesSnapshot.
	newerFlavorSnapshot, err := fc.snapshot(ctx, log, newerNodesSnapshot, nil)
	if err != nil {
		t.Fatalf("newer snapshot failed: %v", err)
	}
	cachedNewerTree := fc.cachedTree()
	if cachedNewerTree == nil || cachedNewerTree.generation != newerNodesSnapshot.generation {
		t.Fatalf("cached tree generation = %v, want %d", cachedNewerTree, newerNodesSnapshot.generation)
	}

	// A caller that still holds the older nodesSnapshot must get a tree built
	// from that snapshot, and must not replace the newer tree in the cache.
	olderFlavorSnapshot, err := fc.snapshot(ctx, log, olderNodesSnapshot, nil)
	if err != nil {
		t.Fatalf("older snapshot failed: %v", err)
	}
	if olderFlavorSnapshot.generation != olderNodesSnapshot.generation {
		t.Errorf("older flavor snapshot generation = %d, want %d", olderFlavorSnapshot.generation, olderNodesSnapshot.generation)
	}
	if _, found := olderFlavorSnapshot.leaves[utiltas.TopologyDomainID("n2")]; found {
		t.Error("older flavor snapshot unexpectedly contains node from newer generation")
	}
	if fc.cachedTree() != cachedNewerTree {
		t.Error("older snapshot regressed the cached topology tree")
	}
	if newerFlavorSnapshot.topologyTree != cachedNewerTree {
		t.Error("newer flavor snapshot does not reference the cached tree")
	}
}

type topologyTreeDomainDump struct {
	LevelValues []string
	Parent      domainKey
	Children    []domainKey
	Root        bool
	Leaf        bool
	NodeName    string
	CPUCapacity int64
}

func dumpTopologyTree(tree *topologyTree) map[domainKey]topologyTreeDomainDump {
	dump := make(map[domainKey]topologyTreeDomainDump, tree.domainCount)
	for _, levelDomains := range tree.domainsPerLevel {
		for id, dom := range levelDomains {
			d := topologyTreeDomainDump{
				LevelValues: dom.levelValues,
				Root:        tree.roots[id] == dom,
			}
			if dom.parent != nil {
				d.Parent = domainKeyOf(dom.parent)
			}
			for _, child := range dom.children {
				d.Children = append(d.Children, domainKeyOf(child))
			}
			slices.SortFunc(d.Children, domainKey.compare)
			if leaf, found := tree.leaves[id]; found && &leaf.domain == dom {
				d.Leaf = true
				d.CPUCapacity, _ = leaf.capacity.ResourceValue(corev1.ResourceCPU).Int64()
				if leaf.node != nil {
					d.NodeName = leaf.node.Name
				}
			}
			dump[domainKeyOf(dom)] = d
		}
	}
	return dump
}

func validateTopologyTreeStateIndexes(t *testing.T, tree *topologyTree) {
	t.Helper()
	_, log := utiltesting.ContextWithLog(t)
	// Validate each domain's index against the per-snapshot domain state addressed
	// by domain.idx.
	snapshot := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "default"}, tree)
	seen := make(map[int]*domain, tree.domainCount)
	for _, levelDomains := range tree.domainsPerLevel {
		for _, dom := range levelDomains {
			if dom.idx < 0 || dom.idx >= len(snapshot.domainStates) {
				t.Errorf("domain %q has state index %d, outside [0, %d)", dom.levelValues, dom.idx, len(snapshot.domainStates))
				continue
			}
			if other, found := seen[dom.idx]; found {
				t.Errorf("domains %q and %q share state index %d", other.levelValues, dom.levelValues, dom.idx)
			}
			seen[dom.idx] = dom
		}
	}
	if got := len(seen); got != tree.domainCount {
		t.Errorf("domains with state indexes = %d, want %d", got, tree.domainCount)
	}
}

func TestNewTopologyTree(t *testing.T) {
	readyTreeNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}).
		Ready()
	tests := map[string]struct {
		nodeFeasibility bool
		levels          []string
		nodes           []*corev1.Node
		want            map[domainKey]topologyTreeDomainDump
	}{
		"lowest level is hostname": {
			levels: []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname},
			nodes: []*corev1.Node{
				readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n2").Obj(),
				readyTreeNode.Clone().Name("n3").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n3").Obj(),
			},
			want: map[domainKey]topologyTreeDomainDump{
				{Level: 0, ID: "b1"}: {
					LevelValues: []string{"b1"},
					Children:    []domainKey{{Level: 1, ID: "b1,r1"}, {Level: 1, ID: "b1,r2"}},
					Root:        true,
				},
				{Level: 1, ID: "b1,r1"}: {
					LevelValues: []string{"b1", "r1"},
					Parent:      domainKey{Level: 0, ID: "b1"},
					Children:    []domainKey{{Level: 2, ID: "n1"}, {Level: 2, ID: "n2"}},
				},
				{Level: 1, ID: "b1,r2"}: {
					LevelValues: []string{"b1", "r2"},
					Parent:      domainKey{Level: 0, ID: "b1"},
					Children:    []domainKey{{Level: 2, ID: "n3"}},
				},
				{Level: 2, ID: "n1"}: {
					LevelValues: []string{"b1", "r1", "n1"},
					Parent:      domainKey{Level: 1, ID: "b1,r1"},
					Leaf:        true,
					NodeName:    "n1",
					CPUCapacity: 4000,
				},
				{Level: 2, ID: "n2"}: {
					LevelValues: []string{"b1", "r1", "n2"},
					Parent:      domainKey{Level: 1, ID: "b1,r1"},
					Leaf:        true,
					NodeName:    "n2",
					CPUCapacity: 4000,
				},
				{Level: 2, ID: "n3"}: {
					LevelValues: []string{"b1", "r2", "n3"},
					Parent:      domainKey{Level: 1, ID: "b1,r2"},
					Leaf:        true,
					NodeName:    "n3",
					CPUCapacity: 4000,
				},
			},
		},
		"lowest level is not hostname; feature gate off": {
			// Without the gate the lowest declared level stays the leaf, so a
			// rack aggregates its nodes' capacity and carries no node of its own.
			levels: []string{treeTestBlockLabel, treeTestRackLabel},
			nodes: []*corev1.Node{
				readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n2").Obj(),
				readyTreeNode.Clone().Name("n3").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n3").Obj(),
			},
			want: map[domainKey]topologyTreeDomainDump{
				{Level: 0, ID: "b1"}: {
					LevelValues: []string{"b1"},
					Children:    []domainKey{{Level: 1, ID: "b1,r1"}, {Level: 1, ID: "b1,r2"}},
					Root:        true,
				},
				{Level: 1, ID: "b1,r1"}: {
					LevelValues: []string{"b1", "r1"},
					Parent:      domainKey{Level: 0, ID: "b1"},
					Leaf:        true,
					CPUCapacity: 8000,
				},
				{Level: 1, ID: "b1,r2"}: {
					LevelValues: []string{"b1", "r2"},
					Parent:      domainKey{Level: 0, ID: "b1"},
					Leaf:        true,
					CPUCapacity: 4000,
				},
			},
		},
		"lowest level is not hostname": {
			nodeFeasibility: true,
			levels:          []string{treeTestBlockLabel, treeTestRackLabel},
			nodes: []*corev1.Node{
				readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n2").Obj(),
				readyTreeNode.Clone().Name("n3").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n3").Obj(),
			},
			want: map[domainKey]topologyTreeDomainDump{
				{Level: 0, ID: "b1"}: {
					LevelValues: []string{"b1"},
					Children:    []domainKey{{Level: 1, ID: "b1,r1"}, {Level: 1, ID: "b1,r2"}},
					Root:        true,
				},
				{Level: 1, ID: "b1,r1"}: {
					LevelValues: []string{"b1", "r1"},
					Parent:      domainKey{Level: 0, ID: "b1"},
					Children:    []domainKey{{Level: 2, ID: "n1"}, {Level: 2, ID: "n2"}},
				},
				{Level: 1, ID: "b1,r2"}: {
					LevelValues: []string{"b1", "r2"},
					Parent:      domainKey{Level: 0, ID: "b1"},
					Children:    []domainKey{{Level: 2, ID: "n3"}},
				},
				{Level: 2, ID: "n1"}: {
					LevelValues: []string{"b1", "r1", "n1"},
					Parent:      domainKey{Level: 1, ID: "b1,r1"},
					Leaf:        true,
					NodeName:    "n1",
					CPUCapacity: 4000,
				},
				{Level: 2, ID: "n2"}: {
					LevelValues: []string{"b1", "r1", "n2"},
					Parent:      domainKey{Level: 1, ID: "b1,r1"},
					Leaf:        true,
					NodeName:    "n2",
					CPUCapacity: 4000,
				},
				{Level: 2, ID: "n3"}: {
					LevelValues: []string{"b1", "r2", "n3"},
					Parent:      domainKey{Level: 1, ID: "b1,r2"},
					Leaf:        true,
					NodeName:    "n3",
					CPUCapacity: 4000,
				},
			},
		},
		"node without hostname label on a non-hostname topology falls back to node name": {
			nodeFeasibility: true,
			levels:          []string{treeTestBlockLabel, treeTestRackLabel},
			nodes: []*corev1.Node{
				testingnode.MakeNode("n1").
					Label(treeTestBlockLabel, "b1").
					Label(treeTestRackLabel, "r1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					}).
					Ready().
					Obj(),
			},
			want: map[domainKey]topologyTreeDomainDump{
				{Level: 0, ID: "b1"}: {
					LevelValues: []string{"b1"},
					Children:    []domainKey{{Level: 1, ID: "b1,r1"}},
					Root:        true,
				},
				{Level: 1, ID: "b1,r1"}: {
					LevelValues: []string{"b1", "r1"},
					Parent:      domainKey{Level: 0, ID: "b1"},
					Children:    []domainKey{{Level: 2, ID: "n1"}},
				},
				{Level: 2, ID: "n1"}: {
					LevelValues: []string{"b1", "r1", "n1"},
					Parent:      domainKey{Level: 1, ID: "b1,r1"},
					Leaf:        true,
					NodeName:    "n1",
					CPUCapacity: 4000,
				},
			},
		},
		"leaf and root IDs collide": {
			levels: []string{treeTestBlockLabel, corev1.LabelHostname},
			nodes: []*corev1.Node{
				readyTreeNode.Clone().Name("b1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "b1").Obj(),
			},
			want: map[domainKey]topologyTreeDomainDump{
				{Level: 0, ID: "b1"}: {
					LevelValues: []string{"b1"},
					Children:    []domainKey{{Level: 1, ID: "b1"}},
					Root:        true,
				},
				{Level: 1, ID: "b1"}: {
					LevelValues: []string{"b1", "b1"},
					Parent:      domainKey{Level: 0, ID: "b1"},
					Leaf:        true,
					NodeName:    "b1",
					CPUCapacity: 4000,
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.TASNodeFeasibilityForAllLevels, tc.nodeFeasibility)
			tree := newTopologyTree(tc.levels, tc.nodes, 0)
			validateTopologyTreeStateIndexes(t, tree)
			if diff := cmp.Diff(tc.want, dumpTopologyTree(tree)); diff != "" {
				t.Errorf("unexpected topology tree (-want,+got):\n%s", diff)
			}
		})
	}
}
