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
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/rest"
	"k8s.io/component-base/featuregate"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/ktesting"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

func TestNewWASClusterStateAdapter(t *testing.T) {
	t.Run("valid config returns non-nil ClusterState and unimplemented NewSimulators error", func(t *testing.T) {
		ctx := newTestContext(t)
		features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)

		cs, err := NewWASClusterStateAdapter(ctx, nil)
		if err != nil {
			t.Fatalf("NewWASClusterStateAdapter() unexpected error: %v", err)
		}
		if cs == nil {
			t.Fatal("NewWASClusterStateAdapter() = nil, want non-nil ClusterState")
		}

		sims, err := cs.NewSimulators(ctx)
		if diff := cmp.Diff(errors.ErrUnsupported, err, cmpopts.EquateErrors()); diff != "" {
			t.Errorf("NewSimulators() error mismatch (-want,+got):\n%s", diff)
		}
		if diff := cmp.Diff(simulator.Simulators{}, sims); diff != "" {
			t.Errorf("NewSimulators() result mismatch (-want,+got):\n%s", diff)
		}
	})

	t.Run("invalid restConfig returns untyped nil ClusterState", func(t *testing.T) {
		ctx := newTestContext(t)

		cs, err := NewWASClusterStateAdapter(ctx, &rest.Config{Host: "["})
		if _, ok := errors.AsType[*url.Error](err); !ok {
			t.Errorf("NewWASClusterStateAdapter() error = %v, want *url.Error", err)
		}
		if cs != nil {
			t.Errorf("NewWASClusterStateAdapter() = %#v, want untyped nil", cs)
		}
	})
}

func TestClusterStateAdapter_SyncNodes(t *testing.T) {
	baseNode := testingnode.MakeNode("node-1").
		Label(corev1.LabelHostname, "node-1").
		Label(corev1.LabelTopologyZone, "zone-a").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready()

	node1 := baseNode.Clone().Obj()
	node1Updated := baseNode.Clone().
		Label(corev1.LabelTopologyZone, "zone-c").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("16"),
			corev1.ResourcePods: resource.MustParse("20"),
		}).
		Obj()
	node2 := baseNode.Clone().
		Name("node-2").
		Label(corev1.LabelHostname, "node-2").
		Label(corev1.LabelTopologyZone, "zone-b").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("8"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Obj()
	unnamedNode := baseNode.Clone().
		Name("").
		Label(corev1.LabelHostname, "").
		Obj()

	cases := map[string]struct {
		initialNodes []*corev1.Node
		syncNodes    []*corev1.Node

		wantNodes []*corev1.Node
		wantErrs  []error
	}{
		"empty batch is a no-op": {
			initialNodes: []*corev1.Node{node1},

			wantNodes: []*corev1.Node{node1},
		},
		"add batch of nodes": {
			syncNodes: []*corev1.Node{node1, node2},

			wantNodes: []*corev1.Node{node1, node2},
		},
		"update existing node including zone and allocatable": {
			initialNodes: []*corev1.Node{node1, node2},
			syncNodes:    []*corev1.Node{node1Updated},

			wantNodes: []*corev1.Node{node1Updated, node2},
		},
		"duplicate node name within one batch applies sequentially": {
			syncNodes: []*corev1.Node{node1, node1Updated},

			wantNodes: []*corev1.Node{node1Updated},
		},
		"node without name fails without mutating state": {
			syncNodes: []*corev1.Node{unnamedNode},

			wantErrs: []error{errNodeWithoutName},
		},
		"batch with valid and unnamed node commits valid nodes and returns error": {
			syncNodes: []*corev1.Node{node1, unnamedNode, node2},

			wantNodes: []*corev1.Node{node1, node2},
			wantErrs:  []error{errNodeWithoutName},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := newTestContext(t)
			cs := newTestClusterStateAdapter(t, ctx, map[featuregate.Feature]bool{
				features.SchedulerLibraryDeepIntegration: true,
			})

			if len(tc.initialNodes) > 0 {
				if err := cs.SyncNodes(ctx, deepCopyNodes(tc.initialNodes)...); err != nil {
					t.Fatalf("SyncNodes(initial) unexpected error: %v", err)
				}
			}
			err := cs.SyncNodes(ctx, deepCopyNodes(tc.syncNodes)...)
			if diff := cmp.Diff(tc.wantErrs, unwrapErrors(err), cmpopts.EquateErrors(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("SyncNodes() errors mismatch (-want,+got):\n%s", diff)
			}

			assertAdapterState(t, cs, true, tc.wantNodes, nil, nil)

			// Deleting all tracked nodes validates nodeTree consistency (including after zone updates).
			names := make([]string, 0, len(tc.wantNodes))
			for _, n := range tc.wantNodes {
				names = append(names, n.Name)
			}
			if err := cs.DeleteNodes(ctx, names...); err != nil {
				t.Errorf("DeleteNodes() cleanup unexpected error: %v", err)
			}
			assertAdapterState(t, cs, true, nil, nil, nil)
		})
	}
}

func TestClusterStateAdapter_DeleteNodes(t *testing.T) {
	baseNode := testingnode.MakeNode("node-1").
		Label(corev1.LabelHostname, "node-1").
		Label(corev1.LabelTopologyZone, "zone-a").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready()

	node1 := baseNode.Clone().Obj()
	node2 := baseNode.Clone().
		Name("node-2").
		Label(corev1.LabelHostname, "node-2").
		Label(corev1.LabelTopologyZone, "zone-b").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("8"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Obj()

	cases := map[string]struct {
		initialNodes []*corev1.Node
		deleteNodes  []string

		wantNodes []*corev1.Node
	}{
		"empty batch is a no-op": {
			initialNodes: []*corev1.Node{node1},

			wantNodes: []*corev1.Node{node1},
		},
		"delete present node": {
			initialNodes: []*corev1.Node{node1, node2},
			deleteNodes:  []string{"node-1"},

			wantNodes: []*corev1.Node{node2},
		},
		"delete missing node": {
			initialNodes: []*corev1.Node{node1, node2},
			deleteNodes:  []string{"non-existent"},

			wantNodes: []*corev1.Node{node1, node2},
		},
		"delete existing and missing nodes": {
			initialNodes: []*corev1.Node{node1, node2},
			deleteNodes:  []string{"node-1", "non-existent"},

			wantNodes: []*corev1.Node{node2},
		},
		"delete all nodes (mixed with missing)": {
			initialNodes: []*corev1.Node{node1, node2},
			deleteNodes:  []string{"node-1", "node-2", "non-existent"},

			wantNodes: nil,
		},
		"delete missing node on empty adapter is a no-op": {
			deleteNodes: []string{"node-1"},

			wantNodes: nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := newTestContext(t)
			cs := newTestClusterStateAdapter(t, ctx, map[featuregate.Feature]bool{
				features.SchedulerLibraryDeepIntegration: true,
			})

			if len(tc.initialNodes) > 0 {
				if err := cs.SyncNodes(ctx, deepCopyNodes(tc.initialNodes)...); err != nil {
					t.Fatalf("SyncNodes(initial) unexpected error: %v", err)
				}
			}
			if err := cs.DeleteNodes(ctx, tc.deleteNodes...); err != nil {
				t.Fatalf("DeleteNodes() unexpected error: %v", err)
			}

			assertAdapterState(t, cs, true, tc.wantNodes, nil, nil)
		})
	}
}

func TestClusterStateAdapter_SyncPods(t *testing.T) {
	baseNode := testingnode.MakeNode("node-1").
		Label(corev1.LabelHostname, "node-1").
		Label(corev1.LabelTopologyZone, "zone-a").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("8"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready()

	node1 := baseNode.Clone().Obj()
	node2 := baseNode.Clone().
		Name("node-2").
		Label(corev1.LabelHostname, "node-2").
		Obj()
	nodes := []*corev1.Node{node1, node2}

	unmanagedBase := testingpod.MakePod("unmanaged", "default").
		UID("uid-unmanaged").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1")

	unmanagedPod := unmanagedBase.Clone().Obj()
	unmanagedUpdated := unmanagedBase.Clone().
		Request(corev1.ResourceCPU, "3").
		Obj()
	unmanagedSameNodeNewUID := unmanagedBase.Clone().
		UID("uid-unmanaged-v2").
		Request(corev1.ResourceCPU, "2").
		Obj()
	unmanagedMovedNewUID := unmanagedBase.Clone().
		UID("uid-unmanaged-v2").
		NodeName("node-2").
		Obj()
	unmanagedOtherNS := unmanagedBase.Clone().
		Namespace("other-ns").
		UID("uid-unmanaged-other-ns").
		Request(corev1.ResourceCPU, "2").
		Obj()
	unmanagedDeleting := unmanagedBase.Clone().
		DeletionTimestamp(time.Date(2026, time.December, 22, 12, 0, 0, 0, time.UTC)).
		StatusPhase(corev1.PodRunning).
		Obj()
	unmanagedBecameUnbound := unmanagedBase.Clone().
		NodeName("").
		Obj()
	unmanagedBecameSucceeded := unmanagedBase.Clone().
		StatusPhase(corev1.PodSucceeded).
		Obj()
	unmanagedToManaged := unmanagedBase.Clone().
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		Obj()
	unmanagedToManagedMoved := unmanagedBase.Clone().
		Annotation(kueue.WorkloadAnnotation, "wl-2").
		NodeName("node-2").
		Request(corev1.ResourceCPU, "2").
		Obj()
	unmanagedToManagedEmptyUID := unmanagedBase.Clone().
		UID("").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		Request(corev1.ResourceCPU, "4").
		Obj()

	emptyAnnotationPod := testingpod.MakePod("empty-anno", "default").
		UID("uid-empty-anno").
		Annotation(kueue.WorkloadAnnotation, "").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()

	kueueBase := testingpod.MakePod("kueue-pod", "default").
		UID("uid-kueue").
		Annotation(kueue.WorkloadAnnotation, "wl-1").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "2")

	kueuePod := kueueBase.Clone().Obj()
	kueueUpdated := kueueBase.Clone().
		Request(corev1.ResourceCPU, "4").
		Obj()
	kueueMoved := kueueBase.Clone().
		NodeName("node-2").
		Obj()
	kueueToUnmanaged := kueueBase.Clone().
		Annotation(kueue.WorkloadAnnotation, "").
		Request(corev1.ResourceCPU, "3").
		Obj()
	kueueToUnmanagedMoved := kueueBase.Clone().
		Annotation(kueue.WorkloadAnnotation, "").
		NodeName("node-2").
		Request(corev1.ResourceCPU, "3").
		Obj()

	unboundPod := testingpod.MakePod("unbound", "default").
		UID("uid-unbound").
		Request(corev1.ResourceCPU, "1").
		Obj()
	succeededPod := testingpod.MakePod("succeeded", "default").
		UID("uid-succeeded").
		NodeName("node-1").
		StatusPhase(corev1.PodSucceeded).
		Request(corev1.ResourceCPU, "1").
		Obj()
	failedPod := testingpod.MakePod("failed", "default").
		UID("uid-failed").
		NodeName("node-1").
		StatusPhase(corev1.PodFailed).
		Request(corev1.ResourceCPU, "1").
		Obj()
	unnamedPod := testingpod.MakePod("", "default").
		UID("uid-unnamed").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()
	emptyUIDPod := testingpod.MakePod("empty-uid", "default").
		NodeName("node-1").
		Request(corev1.ResourceCPU, "1").
		Obj()

	deepEnabled := map[featuregate.Feature]bool{
		features.SchedulerLibraryDeepIntegration: true,
	}

	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		initialPods  []*corev1.Pod
		syncPods     []*corev1.Pod

		wantErrs              []error
		wantExternalPods      []*corev1.Pod
		wantManagedPods       []*corev1.Pod
		wantRemovedPods       []*corev1.Pod
		wantFullNodeMilliCPU  map[string]int64
		wantEmptyNodeMilliCPU map[string]int64
	}{
		"empty batch is a no-op": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod},

			wantExternalPods:      []*corev1.Pod{unmanagedPod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 1000, "node-2": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000, "node-2": 0},
		},
		"add only unmanaged pods": {
			featureGates: deepEnabled,
			syncPods:     []*corev1.Pod{unmanagedPod, emptyAnnotationPod},

			wantExternalPods:      []*corev1.Pod{unmanagedPod, emptyAnnotationPod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 2000, "node-2": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 2000, "node-2": 0},
		},
		"add only kueue-managed pods": {
			featureGates: deepEnabled,
			syncPods:     []*corev1.Pod{kueuePod},

			wantManagedPods:       []*corev1.Pod{kueuePod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 2000, "node-2": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 0, "node-2": 0},
		},
		"add unmanaged and kueue-managed pods": {
			featureGates: deepEnabled,
			syncPods:     []*corev1.Pod{unmanagedPod, emptyAnnotationPod, kueuePod},

			wantExternalPods:      []*corev1.Pod{unmanagedPod, emptyAnnotationPod},
			wantManagedPods:       []*corev1.Pod{kueuePod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 4000, "node-2": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 2000, "node-2": 0},
		},
		"same pod name in different namespaces tracked independently": {
			featureGates: deepEnabled,
			syncPods:     []*corev1.Pod{unmanagedPod, unmanagedOtherNS},

			wantExternalPods:      []*corev1.Pod{unmanagedPod, unmanagedOtherNS},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 3000, "node-2": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 3000, "node-2": 0},
		},
		"in-place update of unmanaged pod with same node and UID": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod, kueuePod},
			syncPods:     []*corev1.Pod{unmanagedUpdated},

			wantExternalPods:      []*corev1.Pod{unmanagedUpdated},
			wantManagedPods:       []*corev1.Pod{kueuePod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 5000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 3000},
		},
		"in-place update of kueue-managed pod with same node and UID": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod, kueuePod},
			syncPods:     []*corev1.Pod{kueueUpdated},

			wantExternalPods:      []*corev1.Pod{unmanagedPod},
			wantManagedPods:       []*corev1.Pod{kueueUpdated},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 5000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000},
		},
		"update with NodeName change replaces pod across nodes": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod, kueuePod},
			syncPods:     []*corev1.Pod{kueueMoved},

			wantExternalPods:      []*corev1.Pod{unmanagedPod},
			wantManagedPods:       []*corev1.Pod{kueueMoved},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 1000, "node-2": 2000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000, "node-2": 0},
		},
		"update with UID change on same node replaces old pod": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod},
			syncPods:     []*corev1.Pod{unmanagedSameNodeNewUID},

			wantExternalPods:      []*corev1.Pod{unmanagedSameNodeNewUID},
			wantRemovedPods:       []*corev1.Pod{unmanagedPod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 2000, "node-2": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 2000, "node-2": 0},
		},
		"update with UID and NodeName change replaces old pod": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod},
			syncPods:     []*corev1.Pod{unmanagedMovedNewUID},

			wantExternalPods:      []*corev1.Pod{unmanagedMovedNewUID},
			wantRemovedPods:       []*corev1.Pod{unmanagedPod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 0, "node-2": 1000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 0, "node-2": 1000},
		},
		"duplicate pod key within one batch applies sequentially": {
			featureGates: deepEnabled,
			syncPods:     []*corev1.Pod{unmanagedPod, unmanagedUpdated},

			wantExternalPods:      []*corev1.Pod{unmanagedUpdated},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 3000, "node-2": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 3000, "node-2": 0},
		},
		"unmanaged to kueue-managed removes from emptyState": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod},
			syncPods:     []*corev1.Pod{unmanagedToManaged},

			wantManagedPods:       []*corev1.Pod{unmanagedToManaged},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 1000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 0},
		},
		"kueue-managed to unmanaged adds back to emptyState": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{kueuePod},
			syncPods:     []*corev1.Pod{kueueToUnmanaged},

			wantExternalPods:      []*corev1.Pod{kueueToUnmanaged},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 3000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 3000},
		},
		"unmanaged to kueue-managed with NodeName change": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod},
			syncPods:     []*corev1.Pod{unmanagedToManagedMoved},

			wantManagedPods:       []*corev1.Pod{unmanagedToManagedMoved},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 0, "node-2": 2000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 0, "node-2": 0},
		},
		"kueue-managed to unmanaged with NodeName change": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{kueuePod},
			syncPods:     []*corev1.Pod{kueueToUnmanagedMoved},

			wantExternalPods:      []*corev1.Pod{kueueToUnmanagedMoved},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 0, "node-2": 3000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 0, "node-2": 3000},
		},
		"deleting non-terminated pod remains tracked": {
			featureGates: deepEnabled,
			syncPods:     []*corev1.Pod{unmanagedDeleting},

			wantExternalPods:      []*corev1.Pod{unmanagedDeleting},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 1000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000},
		},
		"unbound pod is filtered without mutating state": {
			featureGates: deepEnabled,
			syncPods:     []*corev1.Pod{unboundPod},

			wantFullNodeMilliCPU:  map[string]int64{"node-1": 0, "node-2": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 0, "node-2": 0},
		},
		"terminated pods are filtered without mutating state": {
			featureGates: deepEnabled,
			syncPods:     []*corev1.Pod{succeededPod, failedPod},

			wantFullNodeMilliCPU:  map[string]int64{"node-1": 0, "node-2": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 0, "node-2": 0},
		},
		"filtered updates for tracked pod skip without evicting existing entry": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod},
			syncPods:     []*corev1.Pod{unmanagedBecameUnbound, unmanagedBecameSucceeded},

			wantExternalPods:      []*corev1.Pod{unmanagedPod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 1000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000},
		},
		"pod without name fails without mutating state while committing valid pods": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod},
			syncPods:     []*corev1.Pod{kueuePod, unnamedPod},

			wantErrs:              []error{errPodWithoutName},
			wantExternalPods:      []*corev1.Pod{unmanagedPod},
			wantManagedPods:       []*corev1.Pod{kueuePod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 3000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000},
		},
		"unmanaged to managed with empty UID preserves emptyState": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod},
			syncPods:     []*corev1.Pod{unmanagedToManagedEmptyUID},

			wantErrs:              []error{errPodWithoutUID},
			wantExternalPods:      []*corev1.Pod{unmanagedPod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 1000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000},
		},
		"unmanaged to managed with empty UID when deep integration disabled preserves emptyState": {
			initialPods: []*corev1.Pod{unmanagedPod},
			syncPods:    []*corev1.Pod{unmanagedToManagedEmptyUID},

			wantErrs:              []error{errPodWithoutUID},
			wantExternalPods:      []*corev1.Pod{unmanagedPod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 1000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000},
		},
		"batch with invalid, filtered, and valid pods joins errors and commits only valid supported pods": {
			featureGates: deepEnabled,
			initialPods:  []*corev1.Pod{unmanagedPod},
			syncPods:     []*corev1.Pod{unnamedPod, unboundPod, kueuePod, succeededPod, emptyUIDPod, failedPod},

			wantErrs:              []error{errPodWithoutName, errPodWithoutUID},
			wantExternalPods:      []*corev1.Pod{unmanagedPod},
			wantManagedPods:       []*corev1.Pod{kueuePod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 3000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := newTestContext(t)
			wantDeep := tc.featureGates[features.SchedulerLibraryDeepIntegration]
			cs := newTestClusterStateAdapter(t, ctx, tc.featureGates)

			if err := cs.SyncNodes(ctx, deepCopyNodes(nodes)...); err != nil {
				t.Fatalf("SyncNodes() unexpected error: %v", err)
			}
			if len(tc.initialPods) > 0 {
				if err := cs.SyncPods(ctx, deepCopyPods(tc.initialPods)...); err != nil {
					t.Fatalf("SyncPods(initial) unexpected error: %v", err)
				}
			}

			err := cs.SyncPods(ctx, deepCopyPods(tc.syncPods)...)
			if diff := cmp.Diff(tc.wantErrs, unwrapErrors(err), cmpopts.EquateErrors(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("SyncPods() errors mismatch (-want,+got):\n%s", diff)
			}

			assertAdapterState(t, cs, wantDeep, nodes, tc.wantExternalPods, tc.wantManagedPods)
			if wantDeep {
				assertNodeRequestedCPU(t, "deepState", cs.deepState, tc.wantFullNodeMilliCPU)
			}
			assertNodeRequestedCPU(t, "shallowState", cs.shallowState, tc.wantFullNodeMilliCPU)
			assertNodeRequestedCPU(t, "emptyState", cs.emptyState, tc.wantEmptyNodeMilliCPU)

			for _, removed := range tc.wantRemovedPods {
				if wantDeep {
					if _, err := cs.deepState.Cache.GetPod(removed); err == nil {
						t.Errorf("deepState: old UID %q should have been removed", removed.UID)
					}
				}
				if _, err := cs.shallowState.Cache.GetPod(removed); err == nil {
					t.Errorf("shallowState: old UID %q should have been removed", removed.UID)
				}
				if _, err := cs.emptyState.Cache.GetPod(removed); err == nil {
					t.Errorf("emptyState: old UID %q should have been removed", removed.UID)
				}
			}

			// Deleting every tracked pod must succeed cleanly, proving no state drifted.
			wantAllPods := slices.Concat(tc.wantExternalPods, tc.wantManagedPods)
			keys := make([]client.ObjectKey, 0, len(wantAllPods))
			for _, p := range wantAllPods {
				keys = append(keys, client.ObjectKeyFromObject(p))
			}
			if err := cs.DeletePods(ctx, keys...); err != nil {
				t.Errorf("DeletePods() cleanup unexpected error: %v", err)
			}
			assertAdapterState(t, cs, wantDeep, nodes, nil, nil)
		})
	}
}

func TestClusterStateAdapter_SyncPods_FilteredLogs(t *testing.T) {
	boundPod := testingpod.MakePod("bound", "default").
		UID("uid-bound").
		NodeName("node-1").
		Obj()
	unboundPod := testingpod.MakePod("unbound", "default").
		UID("uid-unbound").
		Obj()
	succeededPod := testingpod.MakePod("succeeded", "default").
		UID("uid-succeeded").
		NodeName("node-1").
		StatusPhase(corev1.PodSucceeded).
		Obj()
	failedPod := testingpod.MakePod("failed", "ns-2").
		UID("uid-failed").
		NodeName("node-1").
		StatusPhase(corev1.PodFailed).
		Obj()
	// Both unbound and terminated: included once in filtered output.
	unboundAndFailedPod := testingpod.MakePod("unbound-failed", "default").
		UID("uid-unbound-failed").
		StatusPhase(corev1.PodFailed).
		Obj()

	cases := map[string]struct {
		verbosity int
		syncPods  []*corev1.Pod

		wantLogCount int
		wantPods     string
	}{
		"V(5) logs filtered pods under was logger": {
			verbosity: 5,
			syncPods:  []*corev1.Pod{boundPod, unboundPod, succeededPod, failedPod, unboundAndFailedPod},

			wantLogCount: 1,
			wantPods:     "[default/unbound default/succeeded ns-2/failed default/unbound-failed]",
		},
		"V(4) suppresses filtered-pod log": {
			verbosity: 4,
			syncPods:  []*corev1.Pod{unboundPod, succeededPod},

			wantLogCount: 0,
		},
		"V(5) emits no filtered-pod log when all pods are supported": {
			verbosity: 5,
			syncPods:  []*corev1.Pod{boundPod},

			wantLogCount: 0,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			initCtx := newTestContext(t)
			cs := newTestClusterStateAdapter(t, initCtx, map[featuregate.Feature]bool{
				features.SchedulerLibraryDeepIntegration: true,
			})

			logger := ktesting.NewLogger(t, ktesting.NewConfig(ktesting.BufferLogs(true), ktesting.Verbosity(tc.verbosity)))
			syncCtx := ctrl.LoggerInto(initCtx, logger)

			if err := cs.SyncPods(syncCtx, deepCopyPods(tc.syncPods)...); err != nil {
				t.Fatalf("SyncPods() unexpected error: %v", err)
			}

			var filteredEntries []ktesting.LogEntry
			for _, entry := range logger.GetSink().(ktesting.Underlier).GetBuffer().Data() {
				if entry.Message == "Filtered out unsupported pods from ClusterState" {
					filteredEntries = append(filteredEntries, entry)
				}
			}
			if diff := cmp.Diff(tc.wantLogCount, len(filteredEntries)); diff != "" {
				t.Fatalf("filtered log entry count mismatch (-want,+got):\n%s", diff)
			}
			if tc.wantLogCount == 0 {
				return
			}

			entry := filteredEntries[0]
			if diff := cmp.Diff("was", entry.Prefix); diff != "" {
				t.Errorf("log logger prefix mismatch (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(5, entry.Verbosity); diff != "" {
				t.Errorf("log verbosity mismatch (-want,+got):\n%s", diff)
			}
			gotKVs := make(map[string]string, len(entry.ParameterKVList)/2)
			for i := 0; i+1 < len(entry.ParameterKVList); i += 2 {
				if key, ok := entry.ParameterKVList[i].(string); ok {
					gotKVs[key] = fmt.Sprint(entry.ParameterKVList[i+1])
				}
			}
			wantKVs := map[string]string{
				"pods": tc.wantPods,
			}
			if diff := cmp.Diff(wantKVs, gotKVs); diff != "" {
				t.Errorf("filtered log fields mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestClusterStateAdapter_DeletePods(t *testing.T) {
	node1 := testingnode.MakeNode("node-1").
		Label(corev1.LabelHostname, "node-1").
		Label(corev1.LabelTopologyZone, "zone-a").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("8"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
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
		initialPods []*corev1.Pod
		deletePods  []client.ObjectKey

		wantExternalPods      []*corev1.Pod
		wantManagedPods       []*corev1.Pod
		wantFullNodeMilliCPU  map[string]int64
		wantEmptyNodeMilliCPU map[string]int64
	}{
		"empty batch is a no-op": {
			initialPods: []*corev1.Pod{unmanagedPod1, kueuePod},

			wantExternalPods:      []*corev1.Pod{unmanagedPod1},
			wantManagedPods:       []*corev1.Pod{kueuePod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 3000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000},
		},
		"delete managed pod": {
			initialPods: []*corev1.Pod{unmanagedPod1, unmanagedPod2, kueuePod},
			deletePods:  []client.ObjectKey{client.ObjectKeyFromObject(kueuePod)},

			wantExternalPods:      []*corev1.Pod{unmanagedPod1, unmanagedPod2},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 2000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 2000},
		},
		"delete unmanaged pod": {
			initialPods: []*corev1.Pod{unmanagedPod1, unmanagedPod2, kueuePod},
			deletePods:  []client.ObjectKey{client.ObjectKeyFromObject(unmanagedPod1)},

			wantExternalPods:      []*corev1.Pod{unmanagedPod2},
			wantManagedPods:       []*corev1.Pod{kueuePod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 3000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000},
		},
		"delete missing pod": {
			initialPods: []*corev1.Pod{unmanagedPod1, unmanagedPod2, kueuePod},
			deletePods:  []client.ObjectKey{{Namespace: "default", Name: "missing"}},

			wantExternalPods:      []*corev1.Pod{unmanagedPod1, unmanagedPod2},
			wantManagedPods:       []*corev1.Pod{kueuePod},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 4000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 2000},
		},
		"delete kueue-managed, unmanaged, and missing pods": {
			initialPods: []*corev1.Pod{unmanagedPod1, unmanagedPod2, kueuePod},
			deletePods: []client.ObjectKey{
				client.ObjectKeyFromObject(kueuePod),
				client.ObjectKeyFromObject(unmanagedPod1),
				{Namespace: "default", Name: "missing"},
			},

			wantExternalPods:      []*corev1.Pod{unmanagedPod2},
			wantFullNodeMilliCPU:  map[string]int64{"node-1": 1000},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 1000},
		},
		"delete all pods (mixed with missing)": {
			initialPods: []*corev1.Pod{unmanagedPod1, unmanagedPod2, kueuePod},
			deletePods: []client.ObjectKey{
				client.ObjectKeyFromObject(kueuePod),
				client.ObjectKeyFromObject(unmanagedPod1),
				client.ObjectKeyFromObject(unmanagedPod2),
				{Namespace: "default", Name: "missing"},
			},

			wantFullNodeMilliCPU:  map[string]int64{"node-1": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 0},
		},
		"delete missing pod on empty adapter is a no-op": {
			deletePods: []client.ObjectKey{{Namespace: "default", Name: "missing"}},

			wantFullNodeMilliCPU:  map[string]int64{"node-1": 0},
			wantEmptyNodeMilliCPU: map[string]int64{"node-1": 0},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := newTestContext(t)
			cs := newTestClusterStateAdapter(t, ctx, map[featuregate.Feature]bool{
				features.SchedulerLibraryDeepIntegration: true,
			})

			if err := cs.SyncNodes(ctx, deepCopyNodes(nodes)...); err != nil {
				t.Fatalf("SyncNodes() unexpected error: %v", err)
			}
			if len(tc.initialPods) > 0 {
				if err := cs.SyncPods(ctx, deepCopyPods(tc.initialPods)...); err != nil {
					t.Fatalf("SyncPods(initial) unexpected error: %v", err)
				}
			}
			if err := cs.DeletePods(ctx, tc.deletePods...); err != nil {
				t.Fatalf("DeletePods() unexpected error: %v", err)
			}

			assertAdapterState(t, cs, true, nodes, tc.wantExternalPods, tc.wantManagedPods)
			assertNodeRequestedCPU(t, "deepState", cs.deepState, tc.wantFullNodeMilliCPU)
			assertNodeRequestedCPU(t, "shallowState", cs.shallowState, tc.wantFullNodeMilliCPU)
			assertNodeRequestedCPU(t, "emptyState", cs.emptyState, tc.wantEmptyNodeMilliCPU)
		})
	}
}

func TestClusterStateAdapter_DeepIntegrationDisabled(t *testing.T) {
	ctx := newTestContext(t)
	cs := newTestClusterStateAdapter(t, ctx, nil)

	if cs.deepState != nil {
		t.Fatalf("deepState = %v, want nil when SchedulerLibraryDeepIntegration is disabled", cs.deepState)
	}
	if cs.shallowState == nil || cs.emptyState == nil {
		t.Fatalf("shallowState and emptyState must be non-nil (shallowState=%v, emptyState=%v)", cs.shallowState, cs.emptyState)
	}

	node1 := testingnode.MakeNode("node-1").
		Label(corev1.LabelHostname, "node-1").
		Label(corev1.LabelTopologyZone, "zone-a").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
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

	if err := cs.SyncNodes(ctx, node1.DeepCopy()); err != nil {
		t.Fatalf("SyncNodes() unexpected error: %v", err)
	}
	if err := cs.SyncPods(ctx, managedPod.DeepCopy(), unmanagedPod.DeepCopy()); err != nil {
		t.Fatalf("SyncPods() unexpected error: %v", err)
	}

	assertAdapterState(t, cs, false, []*corev1.Node{node1}, []*corev1.Pod{unmanagedPod}, []*corev1.Pod{managedPod})

	if err := cs.DeletePods(ctx, client.ObjectKeyFromObject(managedPod), client.ObjectKeyFromObject(unmanagedPod)); err != nil {
		t.Fatalf("DeletePods() unexpected error: %v", err)
	}
	if err := cs.DeleteNodes(ctx, node1.Name); err != nil {
		t.Fatalf("DeleteNodes() unexpected error: %v", err)
	}

	assertAdapterState(t, cs, false, nil, nil, nil)
}

func TestClusterStateAdapter_ConcurrentAccess(t *testing.T) {
	ctx := newTestContext(t)
	cs := newTestClusterStateAdapter(t, ctx, map[featuregate.Feature]bool{
		features.SchedulerLibraryDeepIntegration: true,
	})

	baseNode := testingnode.MakeNode("node").
		Label(corev1.LabelTopologyZone, "zone-a").
		Ready()

	const workers = 4
	const iterations = 25

	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			nodeName := fmt.Sprintf("node-%d", w)
			for i := range iterations {
				node := baseNode.Clone().
					Name(nodeName).
					Label(corev1.LabelHostname, nodeName).
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse(strconv.Itoa(i + 1)),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Obj()
				if err := cs.SyncNodes(ctx, node); err != nil {
					t.Errorf("SyncNodes() unexpected error: %v", err)
				}

				podWrapper := testingpod.MakePod(fmt.Sprintf("pod-%d-%d", w, i), "default").
					UID(fmt.Sprintf("uid-%d-%d", w, i)).
					NodeName(nodeName).
					Request(corev1.ResourceCPU, "1")
				if i%2 == 0 {
					podWrapper = podWrapper.Annotation(kueue.WorkloadAnnotation, fmt.Sprintf("wl-%d", w))
				}
				pod := podWrapper.Obj()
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

	assertAdapterState(t, cs, true, nil, nil, nil)
}

func newTestContext(t *testing.T) context.Context {
	t.Helper()
	return klog.NewContext(t.Context(), logr.Discard())
}

func newTestClusterStateAdapter(t *testing.T, ctx context.Context, featureGates map[featuregate.Feature]bool) *clusterStateAdapter {
	t.Helper()
	if len(featureGates) > 0 {
		features.SetFeatureGatesDuringTest(t, featureGates)
	}
	cs, err := newWASClusterStateAdapter(ctx, nil)
	if err != nil {
		t.Fatalf("newWASClusterStateAdapter() unexpected error: %v", err)
	}
	return cs
}

func assertAdapterState(t *testing.T, cs *clusterStateAdapter, wantDeep bool, wantNodes []*corev1.Node, wantExternalPods, wantManagedPods []*corev1.Pod) {
	t.Helper()

	wantNodesMap := make(map[string]*corev1.Node, len(wantNodes))
	for _, n := range wantNodes {
		wantNodesMap[n.Name] = n
	}
	if diff := cmp.Diff(wantNodesMap, cs.nodes, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("cs.nodes mismatch (-want,+got):\n%s", diff)
	}

	wantAllPods := slices.Concat(wantExternalPods, wantManagedPods)
	wantPodsMap := make(map[client.ObjectKey]*corev1.Pod, len(wantAllPods))
	for _, p := range wantAllPods {
		wantPodsMap[client.ObjectKeyFromObject(p)] = p
	}
	if diff := cmp.Diff(wantPodsMap, cs.pods, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("cs.pods mismatch (-want,+got):\n%s", diff)
	}

	if wantDeep {
		if cs.deepState == nil {
			t.Errorf("deepState = nil, want non-nil")
		} else {
			assertStateContents(t, "deepState", cs.deepState, wantNodes, wantAllPods)
		}
	} else if cs.deepState != nil {
		t.Errorf("deepState = %v, want nil when SchedulerLibraryDeepIntegration is disabled", cs.deepState)
	}
	assertStateContents(t, "shallowState", cs.shallowState, wantNodes, wantAllPods)
	assertStateContents(t, "emptyState", cs.emptyState, wantNodes, wantExternalPods)
}

func assertStateContents(t *testing.T, stateName string, ms *managedState, wantNodes []*corev1.Node, wantPods []*corev1.Pod) {
	t.Helper()

	if diff := cmp.Diff(len(wantNodes), ms.Cache.NodeCount()); diff != "" {
		t.Errorf("%s: NodeCount() mismatch (-want,+got):\n%s", stateName, diff)
	}
	for _, wantNode := range wantNodes {
		nodeInfo, err := ms.Cache.GetNode(wantNode.Name)
		if err != nil {
			t.Errorf("%s: GetNode(%q) unexpected error: %v", stateName, wantNode.Name, err)
			continue
		}
		if diff := cmp.Diff(wantNode, nodeInfo.Node()); diff != "" {
			t.Errorf("%s: GetNode(%q) mismatch (-want,+got):\n%s", stateName, wantNode.Name, diff)
		}
	}

	gotPodCount, err := ms.Cache.PodCount()
	if err != nil {
		t.Errorf("%s: PodCount() unexpected error: %v", stateName, err)
	} else if diff := cmp.Diff(len(wantPods), gotPodCount); diff != "" {
		t.Errorf("%s: PodCount() mismatch (-want,+got):\n%s", stateName, diff)
	}
	for _, wantPod := range wantPods {
		gotPod, err := ms.Cache.GetPod(wantPod)
		if err != nil {
			t.Errorf("%s: GetPod(%s, uid=%s) unexpected error: %v", stateName, client.ObjectKeyFromObject(wantPod), wantPod.UID, err)
			continue
		}
		if diff := cmp.Diff(wantPod, gotPod); diff != "" {
			t.Errorf("%s: GetPod(%s) mismatch (-want,+got):\n%s", stateName, client.ObjectKeyFromObject(wantPod), diff)
		}
	}
}

func assertNodeRequestedCPU(t *testing.T, stateName string, ms *managedState, wantMilliCPU map[string]int64) {
	t.Helper()

	gotMilliCPU := make(map[string]int64, len(wantMilliCPU))
	for nodeName := range wantMilliCPU {
		nodeInfo, err := ms.Cache.GetNode(nodeName)
		if err != nil {
			t.Errorf("%s: GetNode(%q) unexpected error: %v", stateName, nodeName, err)
			continue
		}
		gotMilliCPU[nodeName] = nodeInfo.Requested.MilliCPU
	}
	if diff := cmp.Diff(wantMilliCPU, gotMilliCPU, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("%s: node Requested.MilliCPU mismatch (-want,+got):\n%s", stateName, diff)
	}
}

func unwrapErrors(err error) []error {
	if err == nil {
		return nil
	}
	if joined, ok := errors.AsType[interface {
		error
		Unwrap() []error
	}](err); ok {
		return joined.Unwrap()
	}
	return []error{err}
}

func deepCopyNodes(nodes []*corev1.Node) []*corev1.Node {
	if nodes == nil {
		return nil
	}
	out := make([]*corev1.Node, len(nodes))
	for i, n := range nodes {
		out[i] = n.DeepCopy()
	}
	return out
}

func deepCopyPods(pods []*corev1.Pod) []*corev1.Pod {
	if pods == nil {
		return nil
	}
	out := make([]*corev1.Pod, len(pods))
	for i, p := range pods {
		out[i] = p.DeepCopy()
	}
	return out
}
