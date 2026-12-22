//go:build !exclude_scheduler_library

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

package was

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

func newTestClusterStateAdapter(t *testing.T) *clusterStateAdapter {
	t.Helper()
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)
	cs, err := newWASClusterStateAdapter(t.Context(), nil)
	if err != nil {
		t.Fatalf("newWASClusterStateAdapter() unexpected error: %v", err)
	}
	return cs
}

func makeTestNode(name, zone, cpu, pods string) *corev1.Node {
	return testingnode.MakeNode(name).
		Label(corev1.LabelHostname, name).
		Label(corev1.LabelTopologyZone, zone).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse(cpu),
			corev1.ResourcePods: resource.MustParse(pods),
		}).
		Ready().
		Obj()
}

func assertStateContents(t *testing.T, stateName string, ms *managedState, wantNodes []*corev1.Node, wantPods []*corev1.Pod) {
	t.Helper()

	if got := ms.Cache.NodeCount(); got != len(wantNodes) {
		t.Errorf("%s: NodeCount() = %d, want %d", stateName, got, len(wantNodes))
	}
	for _, wantNode := range wantNodes {
		nodeInfo, err := ms.Cache.GetNode(wantNode.Name)
		if err != nil {
			t.Errorf("%s: GetNode(%q) unexpected error: %v", stateName, wantNode.Name, err)
			continue
		}
		if diff := cmp.Diff(wantNode, nodeInfo.Node()); diff != "" {
			t.Errorf("%s: GetNode(%q) mismatch (-want +got):\n%s", stateName, wantNode.Name, diff)
		}
	}

	gotPodCount, err := ms.Cache.PodCount()
	if err != nil {
		t.Fatalf("%s: PodCount() unexpected error: %v", stateName, err)
	}
	if gotPodCount != len(wantPods) {
		t.Errorf("%s: PodCount() = %d, want %d", stateName, gotPodCount, len(wantPods))
	}
	for _, wantPod := range wantPods {
		gotPod, err := ms.Cache.GetPod(wantPod)
		if err != nil {
			t.Errorf("%s: GetPod(%s, uid=%s) unexpected error: %v", stateName, client.ObjectKeyFromObject(wantPod), wantPod.UID, err)
			continue
		}
		if diff := cmp.Diff(wantPod, gotPod); diff != "" {
			t.Errorf("%s: GetPod(%s) mismatch (-want +got):\n%s", stateName, client.ObjectKeyFromObject(wantPod), diff)
		}
	}
}

func assertAdapterState(t *testing.T, cs *clusterStateAdapter, wantNodes []*corev1.Node, wantExternalPods, wantManagedPods []*corev1.Pod) {
	t.Helper()

	wantAllPods := slices.Concat(wantExternalPods, wantManagedPods)
	if len(cs.nodes) != len(wantNodes) {
		t.Errorf("cs.nodes len = %d, want %d", len(cs.nodes), len(wantNodes))
	}
	if len(cs.pods) != len(wantAllPods) {
		t.Errorf("cs.pods len = %d, want %d", len(cs.pods), len(wantAllPods))
	}

	assertStateContents(t, "deepState", cs.deepState, wantNodes, wantAllPods)
	assertStateContents(t, "shallowState", cs.shallowState, wantNodes, wantAllPods)
	assertStateContents(t, "emptyState", cs.emptyState, wantNodes, wantExternalPods)
}

func assertNodeRequestedCPU(t *testing.T, stateName string, ms *managedState, wantMilliCPU map[string]int64) {
	t.Helper()
	for nodeName, want := range wantMilliCPU {
		nodeInfo, err := ms.Cache.GetNode(nodeName)
		if err != nil {
			t.Fatalf("%s: GetNode(%q) unexpected error: %v", stateName, nodeName, err)
		}
		if got := nodeInfo.Requested.MilliCPU; got != want {
			t.Errorf("%s: node %q Requested.MilliCPU = %d, want %d", stateName, nodeName, got, want)
		}
	}
}

func TestClusterStateAdapter_SyncNodes(t *testing.T) {
	node1 := makeTestNode("node-1", "zone-a", "4", "10")
	node1Updated := makeTestNode("node-1", "zone-c", "16", "20")
	node2 := makeTestNode("node-2", "zone-b", "8", "10")
	unnamedNode := makeTestNode("", "zone-a", "4", "10")

	cases := map[string]struct {
		initialNodes []*corev1.Node
		syncNodes    []*corev1.Node

		wantNodes []*corev1.Node
		wantErr   error
	}{
		"add batch of nodes": {
			syncNodes: []*corev1.Node{node1, node2},
			wantNodes: []*corev1.Node{node1, node2},
		},
		"update existing node including zone and allocatable": {
			initialNodes: []*corev1.Node{node1, node2},
			syncNodes:    []*corev1.Node{node1Updated},
			wantNodes:    []*corev1.Node{node1Updated, node2},
		},
		"node without name fails without mutating state": {
			syncNodes: []*corev1.Node{unnamedNode},
			wantErr:   errNodeWithoutName,
		},
		"batch with valid and unnamed node commits valid nodes and returns error": {
			syncNodes: []*corev1.Node{node1, unnamedNode, node2},
			wantNodes: []*corev1.Node{node1, node2},
			wantErr:   errNodeWithoutName,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cs := newTestClusterStateAdapter(t)

			if len(tc.initialNodes) > 0 {
				if err := cs.SyncNodes(ctx, tc.initialNodes...); err != nil {
					t.Fatalf("SyncNodes(initial) unexpected error: %v", err)
				}
			}
			err := cs.SyncNodes(ctx, tc.syncNodes...)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("SyncNodes() error = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("SyncNodes() unexpected error: %v", err)
			}

			assertAdapterState(t, cs, tc.wantNodes, nil, nil)
		})
	}
}

func TestClusterStateAdapter_DeleteNodes(t *testing.T) {
	node1 := makeTestNode("node-1", "zone-a", "4", "10")
	node2 := makeTestNode("node-2", "zone-b", "8", "10")

	cases := map[string]struct {
		initialNodes []*corev1.Node
		deleteNodes  []string
		wantNodes    []*corev1.Node
	}{
		"delete present node": {
			initialNodes: []*corev1.Node{node1, node2},
			deleteNodes:  []string{"node-1"},
			wantNodes:    []*corev1.Node{node2},
		},
		"delete missing node": {
			initialNodes: []*corev1.Node{node1, node2},
			deleteNodes:  []string{"non-existent"},
			wantNodes:    []*corev1.Node{node1, node2},
		},
		"delete existing and missing nodes": {
			initialNodes: []*corev1.Node{node1, node2},
			deleteNodes:  []string{"node-1", "non-existent"},
			wantNodes:    []*corev1.Node{node2},
		},
		"delete all nodes (mixed with missing)": {
			initialNodes: []*corev1.Node{node1, node2},
			deleteNodes:  []string{"node-1", "node-2", "non-existent"},
			wantNodes:    nil,
		},
		"delete missing node on empty adapter is a no-op": {
			deleteNodes: []string{"node-1"},
			wantNodes:   nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cs := newTestClusterStateAdapter(t)

			if len(tc.initialNodes) > 0 {
				if err := cs.SyncNodes(ctx, tc.initialNodes...); err != nil {
					t.Fatalf("SyncNodes(initial) unexpected error: %v", err)
				}
			}
			if err := cs.DeleteNodes(ctx, tc.deleteNodes...); err != nil {
				t.Fatalf("DeleteNodes() unexpected error: %v", err)
			}

			assertAdapterState(t, cs, tc.wantNodes, nil, nil)
		})
	}
}

func TestClusterStateAdapter_SyncPods(t *testing.T) {
	node1 := makeTestNode("node-1", "zone-a", "8", "10")
	node2 := makeTestNode("node-2", "zone-a", "8", "10")
	nodes := []*corev1.Node{node1, node2}

	unmanagedPod := testingpod.MakePod("unmanaged", "default").
		UID("uid-unmanaged").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()

	unmanagedUpdated := testingpod.MakePod("unmanaged", "default").
		UID("uid-unmanaged").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "3").
		Obj()

	unmanagedRecreated := testingpod.MakePod("unmanaged", "default").
		UID("uid-unmanaged-v2").
		NodeName("node-2").
		Request(corev1.ResourceCPU, "1").
		Obj()

	emptyAnnotationPod := testingpod.MakePod("empty-anno", "default").
		UID("uid-empty-anno").
		Annotation(kueue.WorkloadAnnotation, "").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()

	kueuePod := testingpod.MakePod("kueue-pod", "default").
		UID("uid-kueue").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "2").
		Obj()

	kueueMoved := testingpod.MakePod("kueue-pod", "default").
		UID("uid-kueue").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		NodeName("node-2").
		Request(corev1.ResourceCPU, "2").
		Obj()

	invalidPod := testingpod.MakePod("invalid", "default").
		NodeName("node-1").
		Obj()

	cases := map[string]struct {
		initialPods []*corev1.Pod
		syncPods    []*corev1.Pod

		wantErr          error
		wantExternalPods []*corev1.Pod
		wantManagedPods  []*corev1.Pod
		wantRemovedPods  []*corev1.Pod
		wantMainNodeCPU  map[string]int64
		wantEmptyNodeCPU map[string]int64
	}{
		"add only unmanaged pods": {
			syncPods:         []*corev1.Pod{unmanagedPod, emptyAnnotationPod},
			wantExternalPods: []*corev1.Pod{unmanagedPod, emptyAnnotationPod},
			wantMainNodeCPU:  map[string]int64{"node-1": 2000, "node-2": 0},
			wantEmptyNodeCPU: map[string]int64{"node-1": 2000, "node-2": 0},
		},
		"add only kueue-managed pods": {
			syncPods:         []*corev1.Pod{kueuePod},
			wantManagedPods:  []*corev1.Pod{kueuePod},
			wantMainNodeCPU:  map[string]int64{"node-1": 2000, "node-2": 0},
			wantEmptyNodeCPU: map[string]int64{"node-1": 0, "node-2": 0},
		},
		"add unmanaged and kueue-managed pods": {
			syncPods:         []*corev1.Pod{unmanagedPod, emptyAnnotationPod, kueuePod},
			wantExternalPods: []*corev1.Pod{unmanagedPod, emptyAnnotationPod},
			wantManagedPods:  []*corev1.Pod{kueuePod},
			wantMainNodeCPU:  map[string]int64{"node-1": 4000, "node-2": 0},
			wantEmptyNodeCPU: map[string]int64{"node-1": 2000, "node-2": 0},
		},
		"in-place update with same node and UID": {
			initialPods:      []*corev1.Pod{unmanagedPod, kueuePod},
			syncPods:         []*corev1.Pod{unmanagedUpdated},
			wantExternalPods: []*corev1.Pod{unmanagedUpdated},
			wantManagedPods:  []*corev1.Pod{kueuePod},
			wantMainNodeCPU:  map[string]int64{"node-1": 5000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 3000},
		},
		"update with NodeName change replaces pod across nodes": {
			initialPods:      []*corev1.Pod{unmanagedPod, kueuePod},
			syncPods:         []*corev1.Pod{kueueMoved},
			wantExternalPods: []*corev1.Pod{unmanagedPod},
			wantManagedPods:  []*corev1.Pod{kueueMoved},
			wantMainNodeCPU:  map[string]int64{"node-1": 1000, "node-2": 2000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 1000, "node-2": 0},
		},
		"update with UID change replaces old pod": {
			initialPods:      []*corev1.Pod{unmanagedPod},
			syncPods:         []*corev1.Pod{unmanagedRecreated},
			wantExternalPods: []*corev1.Pod{unmanagedRecreated},
			wantRemovedPods:  []*corev1.Pod{unmanagedPod},
			wantMainNodeCPU:  map[string]int64{"node-1": 0, "node-2": 1000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 0, "node-2": 1000},
		},
		"add pod with empty UID fails without mutating state": {
			syncPods:         []*corev1.Pod{invalidPod},
			wantErr:          errPodWithoutUID,
			wantMainNodeCPU:  map[string]int64{"node-1": 0},
			wantEmptyNodeCPU: map[string]int64{"node-1": 0},
		},
		"batch with valid and invalid pod commits valid pod and returns error": {
			syncPods:         []*corev1.Pod{unmanagedPod, invalidPod},
			wantErr:          errPodWithoutUID,
			wantExternalPods: []*corev1.Pod{unmanagedPod},
			wantMainNodeCPU:  map[string]int64{"node-1": 1000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 1000},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cs := newTestClusterStateAdapter(t)

			if err := cs.SyncNodes(ctx, nodes...); err != nil {
				t.Fatalf("SyncNodes() unexpected error: %v", err)
			}
			if len(tc.initialPods) > 0 {
				if err := cs.SyncPods(ctx, tc.initialPods...); err != nil {
					t.Fatalf("SyncPods(initial) unexpected error: %v", err)
				}
			}
			err := cs.SyncPods(ctx, tc.syncPods...)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("SyncPods() error = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("SyncPods() unexpected error: %v", err)
			}

			assertAdapterState(t, cs, nodes, tc.wantExternalPods, tc.wantManagedPods)
			assertNodeRequestedCPU(t, "deepState", cs.deepState, tc.wantMainNodeCPU)
			assertNodeRequestedCPU(t, "shallowState", cs.shallowState, tc.wantMainNodeCPU)
			assertNodeRequestedCPU(t, "emptyState", cs.emptyState, tc.wantEmptyNodeCPU)

			for _, removed := range tc.wantRemovedPods {
				if _, err := cs.deepState.Cache.GetPod(removed); err == nil {
					t.Errorf("deepState: old UID %q should have been removed", removed.UID)
				}
				if _, err := cs.emptyState.Cache.GetPod(removed); err == nil {
					t.Errorf("emptyState: old UID %q should have been removed", removed.UID)
				}
			}
		})
	}
}

func TestClusterStateAdapter_DeletePods(t *testing.T) {
	node1 := makeTestNode("node-1", "zone-a", "8", "10")
	nodes := []*corev1.Node{node1}

	unmanagedPod1 := testingpod.MakePod("unmanaged-1", "default").
		UID("uid-unmanaged-1").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()

	unmanagedPod2 := testingpod.MakePod("unmanaged-2", "default").
		UID("uid-unmanaged-2").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()

	kueuePod := testingpod.MakePod("kueue-pod", "default").
		UID("uid-kueue").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "2").
		Obj()

	cases := map[string]struct {
		initialPods      []*corev1.Pod
		deletePods       []client.ObjectKey
		wantExternalPods []*corev1.Pod
		wantManagedPods  []*corev1.Pod
		wantMainNodeCPU  map[string]int64
		wantEmptyNodeCPU map[string]int64
	}{
		"delete managed pod": {
			initialPods:      []*corev1.Pod{unmanagedPod1, unmanagedPod2, kueuePod},
			deletePods:       []client.ObjectKey{client.ObjectKeyFromObject(kueuePod)},
			wantExternalPods: []*corev1.Pod{unmanagedPod1, unmanagedPod2},
			wantMainNodeCPU:  map[string]int64{"node-1": 2000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 2000},
		},
		"delete unmanaged pod": {
			initialPods:      []*corev1.Pod{unmanagedPod1, unmanagedPod2, kueuePod},
			deletePods:       []client.ObjectKey{client.ObjectKeyFromObject(unmanagedPod1)},
			wantExternalPods: []*corev1.Pod{unmanagedPod2},
			wantManagedPods:  []*corev1.Pod{kueuePod},
			wantMainNodeCPU:  map[string]int64{"node-1": 3000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 1000},
		},
		"delete missing pod": {
			initialPods:      []*corev1.Pod{unmanagedPod1, unmanagedPod2, kueuePod},
			deletePods:       []client.ObjectKey{{Namespace: "default", Name: "missing"}},
			wantExternalPods: []*corev1.Pod{unmanagedPod1, unmanagedPod2},
			wantManagedPods:  []*corev1.Pod{kueuePod},
			wantMainNodeCPU:  map[string]int64{"node-1": 4000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 2000},
		},
		"delete kueue-managed, unmanaged, and missing pods": {
			initialPods: []*corev1.Pod{unmanagedPod1, unmanagedPod2, kueuePod},
			deletePods: []client.ObjectKey{
				client.ObjectKeyFromObject(kueuePod),
				client.ObjectKeyFromObject(unmanagedPod1),
				{Namespace: "default", Name: "missing"},
			},
			wantExternalPods: []*corev1.Pod{unmanagedPod2},
			wantMainNodeCPU:  map[string]int64{"node-1": 1000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 1000},
		},
		"delete all pods (mixed with missing)": {
			initialPods: []*corev1.Pod{unmanagedPod1, unmanagedPod2, kueuePod},
			deletePods: []client.ObjectKey{
				client.ObjectKeyFromObject(kueuePod),
				client.ObjectKeyFromObject(unmanagedPod1),
				client.ObjectKeyFromObject(unmanagedPod2),
				{Namespace: "default", Name: "missing"},
			},
			wantMainNodeCPU:  map[string]int64{"node-1": 0},
			wantEmptyNodeCPU: map[string]int64{"node-1": 0},
		},
		"delete missing pod on empty adapter is a no-op": {
			deletePods:       []client.ObjectKey{{Namespace: "default", Name: "missing"}},
			wantMainNodeCPU:  map[string]int64{"node-1": 0},
			wantEmptyNodeCPU: map[string]int64{"node-1": 0},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cs := newTestClusterStateAdapter(t)

			if err := cs.SyncNodes(ctx, nodes...); err != nil {
				t.Fatalf("SyncNodes() unexpected error: %v", err)
			}
			if len(tc.initialPods) > 0 {
				if err := cs.SyncPods(ctx, tc.initialPods...); err != nil {
					t.Fatalf("SyncPods(initial) unexpected error: %v", err)
				}
			}
			if err := cs.DeletePods(ctx, tc.deletePods...); err != nil {
				t.Fatalf("DeletePods() unexpected error: %v", err)
			}

			assertAdapterState(t, cs, nodes, tc.wantExternalPods, tc.wantManagedPods)
			assertNodeRequestedCPU(t, "deepState", cs.deepState, tc.wantMainNodeCPU)
			assertNodeRequestedCPU(t, "shallowState", cs.shallowState, tc.wantMainNodeCPU)
			assertNodeRequestedCPU(t, "emptyState", cs.emptyState, tc.wantEmptyNodeCPU)
		})
	}
}

func TestClusterStateAdapter_KueueOwnershipFlip(t *testing.T) {
	node1 := makeTestNode("node-1", "zone-a", "8", "10")
	node2 := makeTestNode("node-2", "zone-a", "8", "10")
	nodes := []*corev1.Node{node1, node2}

	unmanaged := testingpod.MakePod("flip-pod", "default").
		UID("uid-flip").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()

	managed := testingpod.MakePod("flip-pod", "default").
		UID("uid-flip").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()

	unmanagedUpdated := testingpod.MakePod("flip-pod", "default").
		UID("uid-flip").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "2").
		Obj()

	managedMoved := testingpod.MakePod("flip-pod", "default").
		UID("uid-flip").
		Annotation(kueue.WorkloadAnnotation, "wl-2").
		NodeName("node-2").
		Request(corev1.ResourceCPU, "2").
		Obj()

	cases := map[string]struct {
		initialPod       *corev1.Pod
		syncPod          *corev1.Pod
		wantExternalPods []*corev1.Pod
		wantManagedPods  []*corev1.Pod
		wantMainNodeCPU  map[string]int64
		wantEmptyNodeCPU map[string]int64
	}{
		"unmanaged to kueue-managed removes from emptyState": {
			initialPod:       unmanaged,
			syncPod:          managed,
			wantManagedPods:  []*corev1.Pod{managed},
			wantMainNodeCPU:  map[string]int64{"node-1": 1000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 0},
		},
		"kueue-managed to unmanaged adds back to emptyState": {
			initialPod:       managed,
			syncPod:          unmanagedUpdated,
			wantExternalPods: []*corev1.Pod{unmanagedUpdated},
			wantMainNodeCPU:  map[string]int64{"node-1": 2000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 2000},
		},
		"unmanaged to kueue-managed with NodeName change": {
			initialPod:       unmanaged,
			syncPod:          managedMoved,
			wantManagedPods:  []*corev1.Pod{managedMoved},
			wantMainNodeCPU:  map[string]int64{"node-1": 0, "node-2": 2000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 0, "node-2": 0},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cs := newTestClusterStateAdapter(t)

			if err := cs.SyncNodes(ctx, nodes...); err != nil {
				t.Fatalf("SyncNodes() unexpected error: %v", err)
			}
			if err := cs.SyncPods(ctx, tc.initialPod); err != nil {
				t.Fatalf("SyncPods(initial) unexpected error: %v", err)
			}
			if err := cs.SyncPods(ctx, tc.syncPod); err != nil {
				t.Fatalf("SyncPods() unexpected error: %v", err)
			}

			assertAdapterState(t, cs, nodes, tc.wantExternalPods, tc.wantManagedPods)
			assertNodeRequestedCPU(t, "deepState", cs.deepState, tc.wantMainNodeCPU)
			assertNodeRequestedCPU(t, "shallowState", cs.shallowState, tc.wantMainNodeCPU)
			assertNodeRequestedCPU(t, "emptyState", cs.emptyState, tc.wantEmptyNodeCPU)
		})
	}
}

func TestClusterStateAdapter_SyncPodsRollbackOnFailedReplacement(t *testing.T) {
	ctx := t.Context()
	cs := newTestClusterStateAdapter(t)

	node1 := makeTestNode("node-1", "zone-a", "8", "10")
	nodes := []*corev1.Node{node1}
	if err := cs.SyncNodes(ctx, nodes...); err != nil {
		t.Fatalf("SyncNodes() unexpected error: %v", err)
	}

	origPod := testingpod.MakePod("pod-a", "default").
		UID("uid-a").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "2").
		Obj()
	otherPod := testingpod.MakePod("pod-b", "default").
		UID("uid-b").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()
	if err := cs.SyncPods(ctx, origPod, otherPod); err != nil {
		t.Fatalf("SyncPods(initial) unexpected error: %v", err)
	}

	// Same ObjectKey with a UID colliding with another unmanaged pod forces
	// RemovePod(origPod) followed by a failing AddPod(badReplacement) and rollback to origPod.
	badReplacement := testingpod.MakePod("pod-a", "default").
		UID("uid-b").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "4").
		Obj()
	if err := cs.SyncPods(ctx, badReplacement); err == nil {
		t.Fatal("SyncPods(badReplacement) expected error, got nil")
	}

	// origPod must be restored across all three states and remain tracked in cs.pods.
	assertAdapterState(t, cs, nodes, []*corev1.Pod{origPod, otherPod}, nil)
	assertNodeRequestedCPU(t, "deepState", cs.deepState, map[string]int64{"node-1": 3000})
	assertNodeRequestedCPU(t, "shallowState", cs.shallowState, map[string]int64{"node-1": 3000})
	assertNodeRequestedCPU(t, "emptyState", cs.emptyState, map[string]int64{"node-1": 3000})

	// Deleting both pods must succeed cleanly, proving cs.pods did not drift from caches.
	if err := cs.DeletePods(ctx, client.ObjectKeyFromObject(origPod), client.ObjectKeyFromObject(otherPod)); err != nil {
		t.Fatalf("DeletePods() after rollback unexpected error: %v", err)
	}
	assertAdapterState(t, cs, nodes, nil, nil)
}

func TestClusterStateAdapter_SyncPodsValidation(t *testing.T) {
	node1 := makeTestNode("node-1", "zone-a", "8", "10")
	nodes := []*corev1.Node{node1}

	unmanagedPod := testingpod.MakePod("pod-a", "default").
		UID("uid-a").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "2").
		Obj()

	managedPod := testingpod.MakePod("pod-managed", "default").
		UID("uid-managed").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()

	unnamedPod := testingpod.MakePod("", "default").
		UID("uid-unnamed").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()

	badManagedEmptyUID := testingpod.MakePod("pod-a", "default").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "4").
		Obj()

	cases := map[string]struct {
		deepEnabled bool
		initialPods []*corev1.Pod
		syncPods    []*corev1.Pod

		wantErrs         []error
		wantExternalPods []*corev1.Pod
		wantManagedPods  []*corev1.Pod
		wantMainNodeCPU  map[string]int64
		wantEmptyNodeCPU map[string]int64
	}{
		"pod without name fails without mutating state for that pod while committing valid pods": {
			deepEnabled:      true,
			initialPods:      []*corev1.Pod{unmanagedPod},
			syncPods:         []*corev1.Pod{managedPod, unnamedPod},
			wantErrs:         []error{errPodWithoutName},
			wantExternalPods: []*corev1.Pod{unmanagedPod},
			wantManagedPods:  []*corev1.Pod{managedPod},
			wantMainNodeCPU:  map[string]int64{"node-1": 3000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 2000},
		},
		"unmanaged to managed with empty UID preserves emptyState": {
			deepEnabled:      true,
			initialPods:      []*corev1.Pod{unmanagedPod},
			syncPods:         []*corev1.Pod{badManagedEmptyUID},
			wantErrs:         []error{errPodWithoutUID},
			wantExternalPods: []*corev1.Pod{unmanagedPod},
			wantMainNodeCPU:  map[string]int64{"node-1": 2000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 2000},
		},
		"unmanaged to managed with empty UID when deep integration disabled preserves emptyState": {
			deepEnabled:      false,
			initialPods:      []*corev1.Pod{unmanagedPod},
			syncPods:         []*corev1.Pod{badManagedEmptyUID},
			wantErrs:         []error{errPodWithoutUID},
			wantExternalPods: []*corev1.Pod{unmanagedPod},
			wantMainNodeCPU:  map[string]int64{"node-1": 2000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 2000},
		},
		"batch with multiple invalid pods joins all validation errors and commits valid pods": {
			deepEnabled:      true,
			initialPods:      []*corev1.Pod{unmanagedPod},
			syncPods:         []*corev1.Pod{unnamedPod, managedPod, badManagedEmptyUID},
			wantErrs:         []error{errPodWithoutName, errPodWithoutUID},
			wantExternalPods: []*corev1.Pod{unmanagedPod},
			wantManagedPods:  []*corev1.Pod{managedPod},
			wantMainNodeCPU:  map[string]int64{"node-1": 3000},
			wantEmptyNodeCPU: map[string]int64{"node-1": 2000},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, tc.deepEnabled)
			cs, err := newWASClusterStateAdapter(ctx, nil)
			if err != nil {
				t.Fatalf("newWASClusterStateAdapter() unexpected error: %v", err)
			}

			if err := cs.SyncNodes(ctx, nodes...); err != nil {
				t.Fatalf("SyncNodes() unexpected error: %v", err)
			}
			if len(tc.initialPods) > 0 {
				if err := cs.SyncPods(ctx, tc.initialPods...); err != nil {
					t.Fatalf("SyncPods(initial) unexpected error: %v", err)
				}
			}

			err = cs.SyncPods(ctx, tc.syncPods...)
			for _, wantErr := range tc.wantErrs {
				if !errors.Is(err, wantErr) {
					t.Fatalf("SyncPods() error = %v, want %v", err, wantErr)
				}
			}

			wantAllPods := slices.Concat(tc.wantExternalPods, tc.wantManagedPods)
			if len(cs.pods) != len(wantAllPods) {
				t.Errorf("cs.pods len = %d, want %d", len(cs.pods), len(wantAllPods))
			}
			if tc.deepEnabled {
				assertStateContents(t, "deepState", cs.deepState, nodes, wantAllPods)
				assertNodeRequestedCPU(t, "deepState", cs.deepState, tc.wantMainNodeCPU)
			}
			assertStateContents(t, "shallowState", cs.shallowState, nodes, wantAllPods)
			assertNodeRequestedCPU(t, "shallowState", cs.shallowState, tc.wantMainNodeCPU)
			assertStateContents(t, "emptyState", cs.emptyState, nodes, tc.wantExternalPods)
			assertNodeRequestedCPU(t, "emptyState", cs.emptyState, tc.wantEmptyNodeCPU)

			// Deleting every tracked pod must succeed cleanly, proving no state drifted.
			keys := make([]client.ObjectKey, 0, len(wantAllPods))
			for _, p := range wantAllPods {
				keys = append(keys, client.ObjectKeyFromObject(p))
			}
			if err := cs.DeletePods(ctx, keys...); err != nil {
				t.Fatalf("DeletePods() after rejected SyncPods unexpected error: %v", err)
			}
			if tc.deepEnabled {
				assertStateContents(t, "deepState", cs.deepState, nodes, nil)
			}
			assertStateContents(t, "shallowState", cs.shallowState, nodes, nil)
			assertStateContents(t, "emptyState", cs.emptyState, nodes, nil)
		})
	}
}

func TestClusterStateAdapter_ConcurrentAccess(t *testing.T) {
	ctx := t.Context()
	cs := newTestClusterStateAdapter(t)

	const workers = 4
	const iterations = 25

	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			nodeName := fmt.Sprintf("node-%d", w)
			for i := range iterations {
				node := makeTestNode(nodeName, "zone-a", strconv.Itoa(i+1), "10")
				if err := cs.SyncNodes(ctx, node); err != nil {
					t.Errorf("SyncNodes() unexpected error: %v", err)
				}

				pod := testingpod.MakePod(fmt.Sprintf("pod-%d-%d", w, i), "default").
					UID(fmt.Sprintf("uid-%d-%d", w, i)).
					NodeName(nodeName).
					Request(corev1.ResourceCPU, "1").
					Obj()
				if i%2 == 0 {
					pod.Annotations = map[string]string{kueue.WorkloadAnnotation: fmt.Sprintf("wl-%d", w)}
				}
				if err := cs.SyncPods(ctx, pod); err != nil {
					t.Errorf("SyncPods() unexpected error: %v", err)
				}
				if err := cs.DeletePods(ctx, client.ObjectKeyFromObject(pod)); err != nil {
					t.Errorf("DeletePods() unexpected error: %v", err)
				}
			}
			if err := cs.DeleteNodes(ctx, nodeName); err != nil {
				t.Errorf("DeleteNodes() unexpected error: %v", err)
			}
		})
	}
	wg.Wait()

	assertAdapterState(t, cs, nil, nil, nil)
}

func TestManagedByKueue(t *testing.T) {
	cases := map[string]struct {
		pod  *corev1.Pod
		want bool
	}{
		"no annotations": {
			pod:  testingpod.MakePod("p", "default").Obj(),
			want: false,
		},
		"unrelated annotation": {
			pod:  testingpod.MakePod("p", "default").Annotation("other", "val").Obj(),
			want: false,
		},
		"empty workload annotation": {
			pod:  testingpod.MakePod("p", "default").Annotation(kueue.WorkloadAnnotation, "").Obj(),
			want: false,
		},
		"non-empty workload annotation": {
			pod:  testingpod.MakePod("p", "default").Annotation(kueue.WorkloadAnnotation, "wl-1").Obj(),
			want: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := managedByKueue(tc.pod); got != tc.want {
				t.Errorf("managedByKueue() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClusterStateAdapter_DeepIntegrationDisabled(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, false)

	cs, err := newWASClusterStateAdapter(t.Context(), nil)
	if err != nil {
		t.Fatalf("newWASClusterStateAdapter() unexpected error: %v", err)
	}
	if cs.deepState != nil {
		t.Fatalf("deepState = %v, want nil when SchedulerLibraryDeepIntegration is disabled", cs.deepState)
	}
	if cs.shallowState == nil || cs.emptyState == nil {
		t.Fatalf("shallowState and emptyState must be non-nil (shallowState=%v, emptyState=%v)", cs.shallowState, cs.emptyState)
	}

	ctx := t.Context()
	node1 := makeTestNode("node-1", "zone-a", "4", "10")
	managedPod := testingpod.MakePod("managed-1", "default").
		UID("uid-managed-1").
		NodeName("node-1").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		Request(corev1.ResourceCPU, "1").
		Obj()
	unmanagedPod := testingpod.MakePod("unmanaged-1", "default").
		UID("uid-unmanaged-1").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "2").
		Obj()

	if err := cs.SyncNodes(ctx, node1); err != nil {
		t.Fatalf("SyncNodes() unexpected error: %v", err)
	}
	if err := cs.SyncPods(ctx, managedPod, unmanagedPod); err != nil {
		t.Fatalf("SyncPods() unexpected error: %v", err)
	}

	assertStateContents(t, "shallowState", cs.shallowState, []*corev1.Node{node1}, []*corev1.Pod{managedPod, unmanagedPod})
	assertStateContents(t, "emptyState", cs.emptyState, []*corev1.Node{node1}, []*corev1.Pod{unmanagedPod})

	if err := cs.DeletePods(ctx, client.ObjectKeyFromObject(managedPod), client.ObjectKeyFromObject(unmanagedPod)); err != nil {
		t.Fatalf("DeletePods() unexpected error: %v", err)
	}
	if err := cs.DeleteNodes(ctx, node1.Name); err != nil {
		t.Fatalf("DeleteNodes() unexpected error: %v", err)
	}

	assertStateContents(t, "shallowState", cs.shallowState, nil, nil)
	assertStateContents(t, "emptyState", cs.emptyState, nil, nil)
}

func TestNewWASClusterStateAdapter(t *testing.T) {
	t.Run("valid config returns non-nil ClusterState and unimplemented NewSimulators error", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
		features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)

		cs, err := NewWASClusterStateAdapter(t.Context(), nil)
		if err != nil {
			t.Fatalf("NewWASClusterStateAdapter() unexpected error: %v", err)
		}
		if cs == nil {
			t.Fatal("NewWASClusterStateAdapter() = nil, want non-nil ClusterState")
		}

		if _, err := cs.NewSimulators(t.Context()); !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("NewSimulators() error = %v, want %v", err, errors.ErrUnsupported)
		}
	})

	t.Run("invalid restConfig returns untyped nil ClusterState", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)

		cs, err := NewWASClusterStateAdapter(t.Context(), &rest.Config{Host: "://invalid"})
		if err == nil {
			t.Fatal("NewWASClusterStateAdapter() expected error, got nil")
		}
		if cs != nil {
			t.Errorf("NewWASClusterStateAdapter() = %#v, want untyped nil", cs)
		}
	})
}
