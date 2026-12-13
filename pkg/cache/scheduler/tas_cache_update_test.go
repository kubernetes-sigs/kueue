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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestTASCacheUpdateFlavorTolerationsPreservesUsage(t *testing.T) {
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	topology := utiltestingapi.MakeDefaultOneLevelTopology("default")
	tasCache.AddTopology(topology)

	flavor := utiltestingapi.MakeResourceFlavor("tas-flavor").
		NodeLabel("node-group", "tas").
		TopologyName(topology.Name).
		Obj()
	tasCache.AddOrUpdateFlavor(flavor)

	const wlKey = workload.Reference("default/wl")
	topologyRequests := []workload.TopologyDomainRequests{{
		Values: []string{"x1"},
		Count:  1,
		SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
			corev1.ResourceCPU: 1,
		}),
	}}
	_, log := utiltesting.ContextWithLog(t)
	originalFlavorCache := tasCache.Get("tas-flavor")
	originalFlavorCache.addUsage(log, wlKey, topologyRequests)

	toleration := corev1.Toleration{
		Key:      "example.com/dedicated",
		Operator: corev1.TolerationOpEqual,
		Value:    "tas",
		Effect:   corev1.TaintEffectNoSchedule,
	}
	flavor.Spec.Tolerations = []corev1.Toleration{toleration}
	tasCache.AddOrUpdateFlavor(flavor)

	updatedFlavorCache := tasCache.Get("tas-flavor")
	if updatedFlavorCache != originalFlavorCache {
		t.Fatal("TAS flavor cache was replaced while updating tolerations")
	}

	wantUsage := map[utiltas.TopologyDomainID]resources.Requests{
		"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
			corev1.ResourceCPU:  1,
			corev1.ResourcePods: 1,
		}),
	}
	if diff := cmp.Diff([]corev1.Toleration{toleration}, updatedFlavorCache.flavor.Tolerations); diff != "" {
		t.Errorf("Unexpected tolerations after update (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(wantUsage, updatedFlavorCache.usage, cmp.Comparer(resources.Equal)); diff != "" {
		t.Errorf("Unexpected usage after adding toleration (-want +got):\n%s", diff)
	}
	if _, found := updatedFlavorCache.wlUsage[wlKey]; !found {
		t.Error("Workload usage was removed after adding toleration")
	}

	flavor.Spec.Tolerations = nil
	tasCache.AddOrUpdateFlavor(flavor)

	if len(updatedFlavorCache.flavor.Tolerations) != 0 {
		t.Errorf("Expected tolerations to be empty after removal, got %v", updatedFlavorCache.flavor.Tolerations)
	}
	if diff := cmp.Diff(wantUsage, updatedFlavorCache.usage, cmp.Comparer(resources.Equal)); diff != "" {
		t.Errorf("Unexpected usage after removing toleration (-want +got):\n%s", diff)
	}
	if _, found := updatedFlavorCache.wlUsage[wlKey]; !found {
		t.Error("Workload usage was removed after removing toleration")
	}
}

func TestTASCacheUpdateFlavorNodeLabelsPreservesUsage(t *testing.T) {
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	topology := utiltestingapi.MakeDefaultOneLevelTopology("default")
	tasCache.AddTopology(topology)

	flavor := utiltestingapi.MakeResourceFlavor("tas-flavor").
		NodeLabel("node-group", "tas").
		TopologyName(topology.Name).
		Obj()
	tasCache.AddOrUpdateFlavor(flavor)

	const wlKey = workload.Reference("default/wl")
	topologyRequests := []workload.TopologyDomainRequests{{
		Values: []string{"x1"},
		Count:  1,
		SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
			corev1.ResourceCPU: 1,
		}),
	}}
	_, log := utiltesting.ContextWithLog(t)
	originalFlavorCache := tasCache.Get("tas-flavor")
	originalTree, _ := originalFlavorCache.cachedOrBuiltTree(tasCache.nodesCache.snapshot())
	originalFlavorCache.addUsage(log, wlKey, topologyRequests)

	updatedNodeLabels := map[string]string{"node-group": "other"}
	flavor.Spec.NodeLabels = updatedNodeLabels
	tasCache.AddOrUpdateFlavor(flavor)

	updatedFlavorCache := tasCache.Get("tas-flavor")
	if updatedFlavorCache != originalFlavorCache {
		t.Fatal("TAS flavor cache was replaced while updating nodeLabels")
	}
	updatedTree, _ := updatedFlavorCache.cachedOrBuiltTree(tasCache.nodesCache.snapshot())
	if updatedTree == originalTree {
		t.Error("Topology tree was reused after updating nodeLabels")
	}

	wantUsage := map[utiltas.TopologyDomainID]resources.Requests{
		"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
			corev1.ResourceCPU:  1,
			corev1.ResourcePods: 1,
		}),
	}
	if diff := cmp.Diff(updatedNodeLabels, updatedFlavorCache.flavor.NodeLabels); diff != "" {
		t.Errorf("Unexpected nodeLabels after update (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(wantUsage, updatedFlavorCache.usage, cmp.Comparer(resources.Equal)); diff != "" {
		t.Errorf("Unexpected usage after updating nodeLabels (-want +got):\n%s", diff)
	}
	if _, found := updatedFlavorCache.wlUsage[wlKey]; !found {
		t.Error("Workload usage was removed after updating nodeLabels")
	}
}

func TestTASCacheUpdateTopologyLevelsPreservesUsage(t *testing.T) {
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	topology := utiltestingapi.MakeTopology("default").
		Levels(utiltesting.DefaultRackTopologyLevel, corev1.LabelHostname).
		Obj()
	tasCache.AddTopology(topology)

	flavor := utiltestingapi.MakeResourceFlavor("tas-flavor").
		NodeLabel("node-group", "tas").
		TopologyName(topology.Name).
		Obj()
	tasCache.AddOrUpdateFlavor(flavor)

	const wlKey = workload.Reference("default/wl")
	topologyRequests := []workload.TopologyDomainRequests{{
		Values: []string{"x1"},
		Count:  1,
		SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
			corev1.ResourceCPU: 1,
		}),
	}}
	_, log := utiltesting.ContextWithLog(t)
	originalFlavorCache := tasCache.Get("tas-flavor")
	originalTree, _ := originalFlavorCache.cachedOrBuiltTree(tasCache.nodesCache.snapshot())
	originalFlavorCache.addUsage(log, wlKey, topologyRequests)

	updatedTopology := utiltestingapi.MakeTopology("default").
		Levels(utiltesting.DefaultBlockTopologyLevel, corev1.LabelHostname).
		Obj()
	tasCache.AddTopology(updatedTopology)

	updatedFlavorCache := tasCache.Get("tas-flavor")
	if updatedFlavorCache != originalFlavorCache {
		t.Fatal("TAS flavor cache was replaced while updating topology levels")
	}
	updatedTree, _ := updatedFlavorCache.cachedOrBuiltTree(tasCache.nodesCache.snapshot())
	if updatedTree == originalTree {
		t.Error("Topology tree was reused after updating topology levels")
	}

	wantLevels := []string{utiltesting.DefaultBlockTopologyLevel, corev1.LabelHostname}
	if diff := cmp.Diff(wantLevels, updatedFlavorCache.TopologyLevels()); diff != "" {
		t.Errorf("Unexpected levels after update (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(wantLevels, updatedTree.levelKeys); diff != "" {
		t.Errorf("Unexpected topology tree levels after update (-want +got):\n%s", diff)
	}
	wantUsage := map[utiltas.TopologyDomainID]resources.Requests{
		"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
			corev1.ResourceCPU:  1,
			corev1.ResourcePods: 1,
		}),
	}
	if diff := cmp.Diff(wantUsage, updatedFlavorCache.usage, cmp.Comparer(resources.Equal)); diff != "" {
		t.Errorf("Unexpected usage after updating topology levels (-want +got):\n%s", diff)
	}
	if _, found := updatedFlavorCache.wlUsage[wlKey]; !found {
		t.Error("Workload usage was removed after updating topology levels")
	}

	tasCache.AddTopology(updatedTopology)
	resyncedTree, _ := updatedFlavorCache.cachedOrBuiltTree(tasCache.nodesCache.snapshot())
	if resyncedTree != updatedTree {
		t.Error("Topology tree was rebuilt after re-applying unchanged topology levels")
	}
}

func TestTASCacheUpdateFlavorTopology(t *testing.T) {
	topoA := utiltestingapi.MakeDefaultOneLevelTopology("topo-a")
	topoB := utiltestingapi.MakeTopology("topo-b").
		Levels(utiltesting.DefaultRackTopologyLevel, corev1.LabelHostname).
		Obj()

	cases := map[string]struct {
		addTopoBBeforeUpdate bool
	}{
		"changing topologyName rebuilds flavor cache when target topology exists": {
			addTopoBBeforeUpdate: true,
		},
		"changing topologyName clears stale cache until target topology is added": {
			addTopoBBeforeUpdate: false,
		},
	}

	wantLevels := []string{utiltesting.DefaultRackTopologyLevel, corev1.LabelHostname}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tasCache := NewTASCache(nil, resources.NewResourceFormatter())
			tasCache.AddTopology(topoA)
			if tc.addTopoBBeforeUpdate {
				tasCache.AddTopology(topoB)
			}

			flavor := utiltestingapi.MakeResourceFlavor("tas-flavor").
				NodeLabel("node-group", "tas").
				TopologyName(topoA.Name).
				Obj()
			tasCache.AddOrUpdateFlavor(flavor)
			originalFlavorCache := tasCache.Get("tas-flavor")
			if originalFlavorCache == nil {
				t.Fatal("expected TASFlavorCache to be created initially")
			}

			updatedFlavor := flavor.DeepCopy()
			updatedFlavor.Spec.TopologyName = new(kueue.TopologyReference(topoB.Name))
			tasCache.AddOrUpdateFlavor(updatedFlavor)

			if !tc.addTopoBBeforeUpdate {
				if got := tasCache.Get("tas-flavor"); got != nil {
					t.Fatalf("TASCache.Get(%q) = %+v, want nil before target topology exists", "tas-flavor", got)
				}
				tasCache.AddTopology(topoB)
			}

			got := tasCache.Get("tas-flavor")
			if got == nil {
				t.Fatal("expected TASFlavorCache to exist after update")
			}
			if got == originalFlavorCache {
				t.Fatal("expected TASFlavorCache pointer to be rebuilt when topologyName changes")
			}
			if diff := cmp.Diff(wantLevels, got.TopologyLevels()); diff != "" {
				t.Errorf("Unexpected topology levels (-want +got):\n%s", diff)
			}
		})
	}
}

func TestTASCacheAddOrUpdateFlavorNilTopology(t *testing.T) {
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	topo := utiltestingapi.MakeDefaultOneLevelTopology("topo-a")
	tasCache.AddTopology(topo)

	flavor := utiltestingapi.MakeResourceFlavor("tas-flavor").
		NodeLabel("node-group", "tas").
		TopologyName(topo.Name).
		Obj()
	tasCache.AddOrUpdateFlavor(flavor)
	if tasCache.Get("tas-flavor") == nil {
		t.Fatal("expected TASFlavorCache to exist before unsetting topologyName")
	}

	unsetFlavor := flavor.DeepCopy()
	unsetFlavor.Spec.TopologyName = nil
	tasCache.AddOrUpdateFlavor(unsetFlavor)
	if got := tasCache.Get("tas-flavor"); got != nil {
		t.Fatalf("TASCache.Get(%q) = %+v, want nil", "tas-flavor", got)
	}
}

func newTASCacheTestClient(t *testing.T) client.Client {
	t.Helper()
	ctx := t.Context()
	clientBuilder := utiltesting.NewClientBuilder()
	if err := utiltesting.AsIndexer(clientBuilder).IndexField(ctx, &corev1.LimitRange{},
		coreindexer.LimitRangeHasContainerOrPodType, coreindexer.IndexLimitRangeHasContainerOrPodType); err != nil {
		t.Fatalf("setting up LimitRange index: %v", err)
	}
	if err := tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder)); err != nil {
		t.Fatalf("setting up TAS indexes: %v", err)
	}
	return clientBuilder.Build()
}

func TestCacheResourceFlavorTopologyMutation(t *testing.T) {
	topoA := utiltestingapi.MakeDefaultOneLevelTopology("topo-a")
	topoB := utiltestingapi.MakeDefaultOneLevelTopology("topo-b")

	otherTASRF := utiltestingapi.MakeResourceFlavor("other-tas").
		NodeLabel("node-group", "other").
		TopologyName(topoA.Name).
		Obj()
	nonTASRF := utiltestingapi.MakeResourceFlavor("non-tas").
		NodeLabel("pool", "plain").
		Obj()

	wl1Assignment := utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
		Assignment(corev1.ResourceCPU, "tas-flavor", "2").
		TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
			Domain(utiltas.TopologyDomainAssignment{Count: 1, Values: []string{"node-a"}}).
			Obj()).
		Obj()
	wl1 := utiltestingapi.MakeWorkload("wl1", "ns").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "2").
			RequiredTopologyRequest(corev1.LabelHostname).
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(wl1Assignment).Obj(), time.Now()).
		Obj()
	wl1Pod := testingpod.MakePod("wl1-pod", "ns").
		NodeName("node-a").
		Request(corev1.ResourceCPU, "2").
		Annotation(kueue.WorkloadAnnotation, wl1.Name).
		Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
		Obj()

	wl2 := utiltestingapi.MakeWorkload("wl2", "ns").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, "tas-flavor", "1").
				Obj(),
		).Obj(), time.Now()).
		Obj()
	wl2Pod := testingpod.MakePod("wl2-pod", "ns").
		NodeName("node-a").
		Request(corev1.ResourceCPU, "1").
		Annotation(kueue.WorkloadAnnotation, wl2.Name).
		Obj()

	const (
		wantOnlyWl1Capacity = `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"2","pods":"1"}}}`
		wantWl1AndNonTASCap = `{"node-a":{"freeCapacity":{"cpu":"3","pods":"9"},"tasUsage":{"cpu":"2","pods":"1"}}}`
		tasFlavorName       = kueue.ResourceFlavorReference("tas-flavor")
		otherTASFlavorName  = kueue.ResourceFlavorReference("other-tas")
		clusterQueueName    = kueue.ClusterQueueReference("cq")
	)

	cases := map[string]struct {
		featureGates               map[featuregate.Feature]bool
		extraTopologies            []*kueue.Topology
		initialWorkloads           []*kueue.Workload
		initialTASPods             []*corev1.Pod
		workloadsAfterFirstUpdate  []*kueue.Workload
		nonTASPodsAfterFirstUpdate []*corev1.Pod
		flavorUpdates              []*kueue.ResourceFlavor
		wantTASCachePresent        bool
		wantTopology               kueue.TopologyReference
		wantReadinessStatus        metav1.ConditionStatus
		wantReadinessReason        string
		wantCQInactiveInSnapshot   bool
		wantIsTASOnly              bool
		wantFlavorInSnapshot       bool
		wantSerializedCapacity     string
	}{
		"unsetting topologyName drops TAS cache and keeps CQ active and workload admitted": {
			initialWorkloads:     []*kueue.Workload{wl1},
			flavorUpdates:        []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").Obj()},
			wantTASCachePresent:  false,
			wantReadinessStatus:  metav1.ConditionTrue,
			wantReadinessReason:  kueue.ClusterQueueActiveReasonReady,
			wantIsTASOnly:        false,
			wantFlavorInSnapshot: false,
		},
		"unsetting and re-setting topologyName restores TAS usage with TASResidualPodAccounting disabled": {
			featureGates:     map[featuregate.Feature]bool{features.TASResidualPodAccounting: false},
			initialWorkloads: []*kueue.Workload{wl1},
			initialTASPods:   []*corev1.Pod{wl1Pod},
			flavorUpdates: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").Obj(),
				utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").TopologyName(topoA.Name).Obj(),
			},
			wantTASCachePresent:    true,
			wantTopology:           kueue.TopologyReference(topoA.Name),
			wantReadinessStatus:    metav1.ConditionTrue,
			wantReadinessReason:    kueue.ClusterQueueActiveReasonReady,
			wantIsTASOnly:          true,
			wantFlavorInSnapshot:   true,
			wantSerializedCapacity: wantOnlyWl1Capacity,
		},
		"unsetting and re-setting topologyName restores TAS usage without double counting when TASResidualPodAccounting enabled": {
			initialWorkloads: []*kueue.Workload{wl1},
			initialTASPods:   []*corev1.Pod{wl1Pod},
			flavorUpdates: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").Obj(),
				utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").TopologyName(topoA.Name).Obj(),
			},
			wantTASCachePresent:    true,
			wantTopology:           kueue.TopologyReference(topoA.Name),
			wantReadinessStatus:    metav1.ConditionTrue,
			wantReadinessReason:    kueue.ClusterQueueActiveReasonReady,
			wantIsTASOnly:          true,
			wantFlavorInSnapshot:   true,
			wantSerializedCapacity: wantOnlyWl1Capacity,
		},
		"re-setting topologyName accounts earlier TAS reservation and bound non-TAS pod": {
			initialWorkloads:           []*kueue.Workload{wl1},
			initialTASPods:             []*corev1.Pod{wl1Pod},
			workloadsAfterFirstUpdate:  []*kueue.Workload{wl2},
			nonTASPodsAfterFirstUpdate: []*corev1.Pod{wl2Pod},
			flavorUpdates: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").Obj(),
				utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").TopologyName(topoA.Name).Obj(),
			},
			wantTASCachePresent:    true,
			wantTopology:           kueue.TopologyReference(topoA.Name),
			wantReadinessStatus:    metav1.ConditionTrue,
			wantReadinessReason:    kueue.ClusterQueueActiveReasonReady,
			wantIsTASOnly:          true,
			wantFlavorInSnapshot:   true,
			wantSerializedCapacity: wantWl1AndNonTASCap,
		},
		"direct topologyName change rebuilds flavor cache and resyncs workload usage": {
			extraTopologies:        []*kueue.Topology{topoB},
			initialWorkloads:       []*kueue.Workload{wl1},
			flavorUpdates:          []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").TopologyName(topoB.Name).Obj()},
			wantTASCachePresent:    true,
			wantTopology:           kueue.TopologyReference(topoB.Name),
			wantReadinessStatus:    metav1.ConditionTrue,
			wantReadinessReason:    kueue.ClusterQueueActiveReasonReady,
			wantIsTASOnly:          true,
			wantFlavorInSnapshot:   true,
			wantSerializedCapacity: wantOnlyWl1Capacity,
		},
		"direct topologyName change to missing topology marks CQ inactive": {
			initialWorkloads:         []*kueue.Workload{wl1},
			flavorUpdates:            []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").TopologyName("missing-topo").Obj()},
			wantTASCachePresent:      false,
			wantReadinessStatus:      metav1.ConditionFalse,
			wantReadinessReason:      kueue.ClusterQueueActiveReasonTopologyNotFound,
			wantCQInactiveInSnapshot: true,
			wantIsTASOnly:            true,
			wantFlavorInSnapshot:     false,
		},
		"unsetting missing topologyName restores Ready": {
			initialWorkloads: []*kueue.Workload{wl1},
			flavorUpdates: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").TopologyName("missing-topo").Obj(),
				utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").Obj(),
			},
			wantTASCachePresent:  false,
			wantReadinessStatus:  metav1.ConditionTrue,
			wantReadinessReason:  kueue.ClusterQueueActiveReasonReady,
			wantIsTASOnly:        false,
			wantFlavorInSnapshot: false,
		},
		"updating unrelated non-TAS flavor leaves TAS flavor cache untouched": {
			initialWorkloads:       []*kueue.Workload{wl1},
			flavorUpdates:          []*kueue.ResourceFlavor{nonTASRF},
			wantTASCachePresent:    true,
			wantTopology:           kueue.TopologyReference(topoA.Name),
			wantReadinessStatus:    metav1.ConditionTrue,
			wantReadinessReason:    kueue.ClusterQueueActiveReasonReady,
			wantIsTASOnly:          true,
			wantFlavorInSnapshot:   true,
			wantSerializedCapacity: wantOnlyWl1Capacity,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, log := utiltesting.ContextWithLog(t)

			c := New(newTASCacheTestClient(t))
			c.AddOrUpdateTopology(log, topoA.DeepCopy())
			for _, topo := range tc.extraTopologies {
				c.AddOrUpdateTopology(log, topo.DeepCopy())
			}

			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("tas-flavor").NodeLabel("node-group", "tas").TopologyName(topoA.Name).Obj())
			c.AddOrUpdateResourceFlavor(log, otherTASRF.DeepCopy())
			otherBefore := c.TASCache().Get(otherTASFlavorName)
			if otherBefore == nil {
				t.Fatal("expected other-tas cache entry")
			}

			c.TASCache().SyncNode(testingnode.MakeNode("node-a").
				Label("node-group", "tas").
				Label(corev1.LabelHostname, "node-a").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj())

			cq := utiltestingapi.MakeClusterQueue(string(clusterQueueName)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(string(tasFlavorName)).Resource(corev1.ResourceCPU, "10").Obj()).
				Obj()
			if err := c.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("adding ClusterQueue: %v", err)
			}

			for _, wl := range tc.initialWorkloads {
				if !c.AddOrUpdateWorkload(ctx, log, wl.DeepCopy()) {
					t.Fatalf("expected workload %s to be added to cache", wl.Name)
				}
			}
			for _, pod := range tc.initialTASPods {
				c.TASCache().UpdateTASPodUsage(pod.DeepCopy(), log)
			}

			for i, rf := range tc.flavorUpdates {
				c.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
				if i == 0 {
					for _, wl := range tc.workloadsAfterFirstUpdate {
						if !c.AddOrUpdateWorkload(ctx, log, wl.DeepCopy()) {
							t.Fatalf("expected workload %s to be added to cache after first flavor update", wl.Name)
						}
					}
					for _, pod := range tc.nonTASPodsAfterFirstUpdate {
						c.TASCache().UpdateNonTASUsage(pod.DeepCopy(), log)
					}
				}
			}

			gotFlavorCache := c.TASCache().Get(tasFlavorName)
			if (gotFlavorCache != nil) != tc.wantTASCachePresent {
				t.Fatalf("TASCache().Get(%q) != nil is %t, want %t", tasFlavorName, gotFlavorCache != nil, tc.wantTASCachePresent)
			}
			if tc.wantTASCachePresent {
				if diff := cmp.Diff(tc.wantTopology, gotFlavorCache.Topology()); diff != "" {
					t.Errorf("Unexpected TASCache().Get(%q).Topology() (-want +got):\n%s", tasFlavorName, diff)
				}
			}
			if c.TASCache().Get(otherTASFlavorName) != otherBefore {
				t.Error("expected unrelated TASFlavorCache pointer to remain unchanged")
			}

			gotStatus, gotReason, _ := c.ClusterQueueReadiness(clusterQueueName)
			if diff := cmp.Diff(tc.wantReadinessStatus, gotStatus); diff != "" {
				t.Errorf("Unexpected ClusterQueueReadiness status (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantReadinessReason, gotReason); diff != "" {
				t.Errorf("Unexpected ClusterQueueReadiness reason (-want +got):\n%s", diff)
			}
			cqObj := c.hm.ClusterQueue(clusterQueueName)
			if cqObj.isTASOnly() != tc.wantIsTASOnly {
				t.Errorf("cq.isTASOnly() = %t, want %t", cqObj.isTASOnly(), tc.wantIsTASOnly)
			}
			for _, wl := range tc.initialWorkloads {
				if _, ok := cqObj.Workloads[workload.Key(wl)]; !ok {
					t.Errorf("expected workload %s to remain in cq.Workloads", wl.Name)
				}
			}
			for _, wl := range tc.workloadsAfterFirstUpdate {
				if _, ok := cqObj.Workloads[workload.Key(wl)]; !ok {
					t.Errorf("expected workload %s to remain in cq.Workloads", wl.Name)
				}
			}

			snap, err := c.Snapshot(ctx)
			if err != nil {
				t.Fatalf("building snapshot: %v", err)
			}
			if gotInactive := snap.InactiveClusterQueueSets.Has(clusterQueueName); gotInactive != tc.wantCQInactiveInSnapshot {
				t.Fatalf("InactiveClusterQueueSets.Has(%q) = %t, want %t", clusterQueueName, gotInactive, tc.wantCQInactiveInSnapshot)
			}
			if tc.wantCQInactiveInSnapshot {
				return
			}

			cqSnap := snap.ClusterQueue(clusterQueueName)
			if cqSnap.IsTASOnly() != tc.wantIsTASOnly {
				t.Errorf("cqSnapshot.IsTASOnly() = %t, want %t", cqSnap.IsTASOnly(), tc.wantIsTASOnly)
			}
			tasSnap, present := cqSnap.TASFlavors[tasFlavorName]
			if present != tc.wantFlavorInSnapshot {
				t.Fatalf("cqSnapshot.TASFlavors[%q] present = %t, want %t", tasFlavorName, present, tc.wantFlavorInSnapshot)
			}
			if tc.wantFlavorInSnapshot {
				gotCapacity, err := tasSnap.SerializeFreeCapacityPerDomain()
				if err != nil {
					t.Fatalf("serializing free capacity: %v", err)
				}
				if diff := cmp.Diff(tc.wantSerializedCapacity, gotCapacity); diff != "" {
					t.Errorf("Unexpected capacity per domain (-want +got):\n%s", diff)
				}
			}
		})
	}
}

func TestCacheSharedTASFlavorRebuildRestoresInactiveCQUsage(t *testing.T) {
	topoF := utiltestingapi.MakeDefaultOneLevelTopology("topo-f")
	topoG := utiltestingapi.MakeDefaultOneLevelTopology("topo-g")

	const (
		flavorF = kueue.ResourceFlavorReference("flavor-f")
		flavorG = kueue.ResourceFlavorReference("flavor-g")
		cqAName = kueue.ClusterQueueReference("cq-a")
		cqBName = kueue.ClusterQueueReference("cq-b")
	)

	cases := map[string]struct {
		rebuildViaTopology bool
	}{
		"unset and re-set shared flavor restores inactive CQ usage": {
			rebuildViaTopology: false,
		},
		"delete and re-add shared flavor topology restores inactive CQ usage": {
			rebuildViaTopology: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			c := New(newTASCacheTestClient(t))
			c.AddOrUpdateTopology(log, topoF.DeepCopy())
			c.AddOrUpdateTopology(log, topoG.DeepCopy())
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("node-group", "tas").
				TopologyName(topoF.Name).
				Obj())
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorG)).
				NodeLabel("node-group", "other").
				TopologyName(topoG.Name).
				Obj())

			c.TASCache().SyncNode(testingnode.MakeNode("node-a").
				Label("node-group", "tas").
				Label(corev1.LabelHostname, "node-a").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj())

			cqA := utiltestingapi.MakeClusterQueue(string(cqAName)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(string(flavorF)).Resource(corev1.ResourceCPU, "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas(string(flavorG)).Resource(corev1.ResourceCPU, "10").Obj(),
				).
				Obj()
			cqB := utiltestingapi.MakeClusterQueue(string(cqBName)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(string(flavorF)).Resource(corev1.ResourceCPU, "10").Obj()).
				Obj()
			for _, cq := range []*kueue.ClusterQueue{cqA, cqB} {
				if err := c.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("adding ClusterQueue %s: %v", cq.Name, err)
				}
			}

			wlA := utiltestingapi.MakeWorkload("wl-a", "ns").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "3").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission(cqAName).PodSets(
					utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, flavorF, "3").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltas.TopologyDomainAssignment{Count: 1, Values: []string{"node-a"}}).
							Obj()).
						Obj(),
				).Obj(), time.Now()).
				Obj()
			if !c.AddOrUpdateWorkload(ctx, log, wlA) {
				t.Fatal("expected wl-a to be added to cache")
			}

			// Make cq-a inactive by deleting flavor-g's topology while keeping cq-b active on flavor-f.
			c.DeleteTopology(log, kueue.TopologyReference(topoG.Name))

			if tc.rebuildViaTopology {
				c.DeleteTopology(log, kueue.TopologyReference(topoF.Name))
				c.AddOrUpdateTopology(log, topoF.DeepCopy())
			} else {
				c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
					NodeLabel("node-group", "tas").
					Obj())
				c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
					NodeLabel("node-group", "tas").
					TopologyName(topoF.Name).
					Obj())
			}

			gotStatusA, gotReasonA, _ := c.ClusterQueueReadiness(cqAName)
			if diff := cmp.Diff(metav1.ConditionFalse, gotStatusA); diff != "" {
				t.Errorf("Unexpected ClusterQueueReadiness(%q) status (-want +got):\n%s", cqAName, diff)
			}
			if diff := cmp.Diff(kueue.ClusterQueueActiveReasonTopologyNotFound, gotReasonA); diff != "" {
				t.Errorf("Unexpected ClusterQueueReadiness(%q) reason (-want +got):\n%s", cqAName, diff)
			}
			gotStatusB, gotReasonB, _ := c.ClusterQueueReadiness(cqBName)
			if diff := cmp.Diff(metav1.ConditionTrue, gotStatusB); diff != "" {
				t.Errorf("Unexpected ClusterQueueReadiness(%q) status (-want +got):\n%s", cqBName, diff)
			}
			if diff := cmp.Diff(kueue.ClusterQueueActiveReasonReady, gotReasonB); diff != "" {
				t.Errorf("Unexpected ClusterQueueReadiness(%q) reason (-want +got):\n%s", cqBName, diff)
			}

			snap, err := c.Snapshot(ctx)
			if err != nil {
				t.Fatalf("building snapshot: %v", err)
			}
			if !snap.InactiveClusterQueueSets.Has(cqAName) {
				t.Errorf("expected %q to remain inactive in snapshot", cqAName)
			}
			if snap.InactiveClusterQueueSets.Has(cqBName) {
				t.Fatalf("expected %q to be active in snapshot", cqBName)
			}
			tasSnap := snap.ClusterQueue(cqBName).TASFlavors[flavorF]
			if tasSnap == nil {
				t.Fatalf("expected %q TASFlavorSnapshot in %q", flavorF, cqBName)
			}
			gotCapacity, err := tasSnap.SerializeFreeCapacityPerDomain()
			if err != nil {
				t.Fatalf("serializing free capacity: %v", err)
			}
			wantCapacity := `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"3","pods":"1"}}}`
			if diff := cmp.Diff(wantCapacity, gotCapacity); diff != "" {
				t.Errorf("Unexpected capacity per domain (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCacheIncompatibleTopologySwitchFallsBackToResidualPodAccounting(t *testing.T) {
	topoHost := utiltestingapi.MakeDefaultOneLevelTopology("topo-host")
	topoRack := utiltestingapi.MakeTopology("topo-rack").
		Levels(utiltesting.DefaultRackTopologyLevel).
		Obj()

	const (
		tasFlavorName      = kueue.ResourceFlavorReference("tas-flavor")
		overlappingHostFlv = kueue.ResourceFlavorReference("overlapping-host-flavor")
		cqName             = kueue.ClusterQueueReference("cq")
	)

	cases := map[string]struct {
		initialTopology        *kueue.Topology
		targetTopology         *kueue.Topology
		nodeName               string
		rackLabelValue         string
		initialAssignmentLevel string
		initialDomainValue     string
		wantSerializedCapacity string
		wantOverlappingHostCap string
	}{
		"hostname to rack switch falls back to residual pod accounting for bound pods": {
			initialTopology:        topoHost,
			targetTopology:         topoRack,
			nodeName:               "node-a",
			rackLabelValue:         "rack-1",
			initialAssignmentLevel: corev1.LabelHostname,
			initialDomainValue:     "node-a",
			wantSerializedCapacity: `{"node-a":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}},"rack-1":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
			wantOverlappingHostCap: `{"node-a":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
		},
		"rack to hostname switch falls back to residual pod accounting for bound pods": {
			initialTopology:        topoRack,
			targetTopology:         topoHost,
			nodeName:               "node-a",
			rackLabelValue:         "rack-1",
			initialAssignmentLevel: utiltesting.DefaultRackTopologyLevel,
			initialDomainValue:     "rack-1",
			wantSerializedCapacity: `{"node-a":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
			wantOverlappingHostCap: `{"node-a":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
		},
		"rack to hostname switch with colliding domain value skips mismatched levels and avoids polluting aggregated usage": {
			initialTopology:        topoRack,
			targetTopology:         topoHost,
			nodeName:               "r1",
			rackLabelValue:         "r1",
			initialAssignmentLevel: utiltesting.DefaultRackTopologyLevel,
			initialDomainValue:     "r1",
			wantSerializedCapacity: `{"r1":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
			wantOverlappingHostCap: `{"r1":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
		},
		"hostname to rack switch with colliding domain value skips mismatched levels": {
			initialTopology:        topoHost,
			targetTopology:         topoRack,
			nodeName:               "r1",
			rackLabelValue:         "r1",
			initialAssignmentLevel: corev1.LabelHostname,
			initialDomainValue:     "r1",
			wantSerializedCapacity: `{"r1":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
			wantOverlappingHostCap: `{"r1":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			c := New(newTASCacheTestClient(t))
			c.AddOrUpdateTopology(log, tc.initialTopology.DeepCopy())
			c.AddOrUpdateTopology(log, tc.targetTopology.DeepCopy())
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(tasFlavorName)).
				NodeLabel("node-group", "tas").
				TopologyName(tc.initialTopology.Name).
				Obj())
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(overlappingHostFlv)).
				NodeLabel("node-group", "tas").
				TopologyName(topoHost.Name).
				Obj())

			c.TASCache().SyncNode(testingnode.MakeNode(tc.nodeName).
				Label("node-group", "tas").
				Label(utiltesting.DefaultRackTopologyLevel, tc.rackLabelValue).
				Label(corev1.LabelHostname, tc.nodeName).
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj())

			cq := utiltestingapi.MakeClusterQueue(string(cqName)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(string(tasFlavorName)).Resource(corev1.ResourceCPU, "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas(string(overlappingHostFlv)).Resource(corev1.ResourceCPU, "10").Obj(),
				).
				Obj()
			if err := c.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("adding ClusterQueue: %v", err)
			}

			wl := utiltestingapi.MakeWorkload("wl1", "ns").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					RequiredTopologyRequest(tc.initialAssignmentLevel).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission(cqName).PodSets(
					utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, tasFlavorName, "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{tc.initialAssignmentLevel}).
							Domain(utiltas.TopologyDomainAssignment{Count: 1, Values: []string{tc.initialDomainValue}}).
							Obj()).
						Obj(),
				).Obj(), time.Now()).
				Obj()
			if !c.AddOrUpdateWorkload(ctx, log, wl) {
				t.Fatal("expected wl1 to be added to cache")
			}

			pod := testingpod.MakePod("wl1-pod", "ns").
				NodeName(tc.nodeName).
				Request(corev1.ResourceCPU, "2").
				Annotation(kueue.WorkloadAnnotation, wl.Name).
				Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
				Obj()
			c.TASCache().UpdateTASPodUsage(pod, log)

			// Switch to the incompatible target Topology via unset -> set while wl1 is still running.
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(tasFlavorName)).
				NodeLabel("node-group", "tas").
				Obj())
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(tasFlavorName)).
				NodeLabel("node-group", "tas").
				TopologyName(tc.targetTopology.Name).
				Obj())

			if flvCache := c.TASCache().Get(tasFlavorName); flvCache == nil {
				t.Fatalf("expected %q TASFlavorCache to exist after switch", tasFlavorName)
			} else if _, found := flvCache.wlUsage[workload.Key(wl)]; found {
				t.Errorf("expected mismatched-level workload %q to be excluded from %q wlUsage", workload.Key(wl), tasFlavorName)
			}

			snap, err := c.Snapshot(ctx)
			if err != nil {
				t.Fatalf("building snapshot: %v", err)
			}
			cqSnap := snap.ClusterQueue(cqName)
			tasSnap := cqSnap.TASFlavors[tasFlavorName]
			if tasSnap == nil {
				t.Fatalf("expected %q TASFlavorSnapshot in %q", tasFlavorName, cqName)
			}
			gotCapacity, err := tasSnap.SerializeFreeCapacityPerDomain()
			if err != nil {
				t.Fatalf("serializing free capacity: %v", err)
			}
			if diff := cmp.Diff(tc.wantSerializedCapacity, gotCapacity); diff != "" {
				t.Errorf("Unexpected capacity per domain (-want +got):\n%s", diff)
			}
			gotOverlappingCap, err := cqSnap.TASFlavors[overlappingHostFlv].SerializeFreeCapacityPerDomain()
			if err != nil {
				t.Fatalf("serializing overlapping flavor capacity: %v", err)
			}
			if diff := cmp.Diff(tc.wantOverlappingHostCap, gotOverlappingCap); diff != "" {
				t.Errorf("Unexpected overlapping host flavor capacity (-want +got):\n%s", diff)
			}

			// Snapshot-level AddUsage/RemoveUsage and UsesTASNodesOf must also skip mismatched levels.
			wlInfo := cqSnap.Workloads[workload.Key(wl)]
			if wlInfo == nil {
				t.Fatalf("expected %q in ClusterQueue snapshot", workload.Key(wl))
			}
			snap.AddUsage(cqSnap, wlInfo.Usage())
			gotAfterAdd, err := tasSnap.SerializeFreeCapacityPerDomain()
			if err != nil {
				t.Fatalf("serializing free capacity after AddUsage: %v", err)
			}
			if diff := cmp.Diff(tc.wantSerializedCapacity, gotAfterAdd); diff != "" {
				t.Errorf("Unexpected capacity after mismatched AddUsage (-want +got):\n%s", diff)
			}
			restore := snap.SimulateWorkloadUsageRemoval([]*workload.Info{wlInfo})
			defer restore()
			gotAfterRemove, err := tasSnap.SerializeFreeCapacityPerDomain()
			if err != nil {
				t.Fatalf("serializing free capacity after RemoveUsage: %v", err)
			}
			if diff := cmp.Diff(tc.wantSerializedCapacity, gotAfterRemove); diff != "" {
				t.Errorf("Unexpected capacity after mismatched RemoveUsage (-want +got):\n%s", diff)
			}
			if snap.UsesTASNodesOf(wlInfo, sets.New(overlappingHostFlv)) {
				t.Errorf("expected UsesTASNodesOf to ignore mismatched-level assignment on %q", tasFlavorName)
			}
		})
	}
}

func TestCacheMultiPodSetUnsetFlavorPreservesPhysicalUsage(t *testing.T) {
	const (
		flavorF = kueue.ResourceFlavorReference("flavor-f")
		flavorG = kueue.ResourceFlavorReference("flavor-g")
		cqName  = kueue.ClusterQueueReference("cq")
	)

	cases := map[string]struct {
		psFCPU                string
		psGNode               string
		setPodSetLabels       bool
		sliceAlias            string
		wantAfterUnset        string
		wantAfterReset        string
		probeNodeAOverflowCPU int64
		probeNodeAFitCPU      int64
	}{
		"distinct nodes with PodSet labels": {
			psFCPU:                "3",
			psGNode:               "node-b",
			setPodSetLabels:       true,
			wantAfterUnset:        `{"node-a":{"freeCapacity":{"cpu":"1","pods":"9"},"tasUsage":{}},"node-b":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"1","pods":"1"}}}`,
			wantAfterReset:        `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"3","pods":"1"}},"node-b":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"1","pods":"1"}}}`,
			probeNodeAOverflowCPU: 2000,
			probeNodeAFitCPU:      1000,
		},
		"replacement slice alias updates partial reservation on unset": {
			psFCPU:                "2",
			psGNode:               "node-a",
			setPodSetLabels:       true,
			sliceAlias:            "origin-wl",
			wantAfterUnset:        `{"node-a":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{"cpu":"1","pods":"1"}},"node-b":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{}}}`,
			wantAfterReset:        `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"3","pods":"2"}},"node-b":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{}}}`,
			probeNodeAOverflowCPU: 2000,
			probeNodeAFitCPU:      1000,
		},
		"distinct nodes without PodSet labels falls back to domain coverage": {
			psFCPU:                "3",
			psGNode:               "node-b",
			setPodSetLabels:       false,
			wantAfterUnset:        `{"node-a":{"freeCapacity":{"cpu":"1","pods":"9"},"tasUsage":{}},"node-b":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"1","pods":"1"}}}`,
			wantAfterReset:        `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"3","pods":"1"}},"node-b":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"1","pods":"1"}}}`,
			probeNodeAOverflowCPU: 2000,
			probeNodeAFitCPU:      1000,
		},
		"same node with PodSet labels accounts unset PodSet without double-counting surviving PodSet": {
			psFCPU:                "2",
			psGNode:               "node-a",
			setPodSetLabels:       true,
			wantAfterUnset:        `{"node-a":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{"cpu":"1","pods":"1"}},"node-b":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{}}}`,
			wantAfterReset:        `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"3","pods":"2"}},"node-b":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{}}}`,
			probeNodeAOverflowCPU: 2000,
			probeNodeAFitCPU:      1000,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			c := New(newTASCacheTestClient(t))
			topo := utiltestingapi.MakeDefaultOneLevelTopology("topo-a")
			c.AddOrUpdateTopology(log, topo.DeepCopy())
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("pool-f", "true").
				TopologyName(topo.Name).
				Obj())
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorG)).
				NodeLabel("pool-g", "true").
				TopologyName(topo.Name).
				Obj())

			c.TASCache().SyncNode(testingnode.MakeNode("node-a").
				Label("pool-f", "true").
				Label("pool-g", "true").
				Label(corev1.LabelHostname, "node-a").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj())
			c.TASCache().SyncNode(testingnode.MakeNode("node-b").
				Label("pool-g", "true").
				Label(corev1.LabelHostname, "node-b").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj())

			cq := utiltestingapi.MakeClusterQueue(string(cqName)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(string(flavorF)).Resource(corev1.ResourceCPU, "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas(string(flavorG)).Resource(corev1.ResourceCPU, "10").Obj(),
				).
				Obj()
			if err := c.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("adding ClusterQueue: %v", err)
			}

			wlBuilder := utiltestingapi.MakeWorkload("multi-ps-wl", "ns").
				PodSets(
					*utiltestingapi.MakePodSet("ps-f", 1).
						Request(corev1.ResourceCPU, tc.psFCPU).
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj(),
					*utiltestingapi.MakePodSet("ps-g", 1).
						Request(corev1.ResourceCPU, "1").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission(cqName).PodSets(
					utiltestingapi.MakePodSetAssignment("ps-f").
						Assignment(corev1.ResourceCPU, flavorF, tc.psFCPU).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltas.TopologyDomainAssignment{Count: 1, Values: []string{"node-a"}}).
							Obj()).
						Obj(),
					utiltestingapi.MakePodSetAssignment("ps-g").
						Assignment(corev1.ResourceCPU, flavorG, "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltas.TopologyDomainAssignment{Count: 1, Values: []string{tc.psGNode}}).
							Obj()).
						Obj(),
				).Obj(), time.Now())
			if tc.sliceAlias != "" {
				wlBuilder = wlBuilder.Annotation(kueue.WorkloadSliceNameAnnotation, tc.sliceAlias)
			}
			wl := wlBuilder.Obj()
			if !c.AddOrUpdateWorkload(ctx, log, wl) {
				t.Fatal("expected multi-ps-wl to be added to cache")
			}

			podWorkloadName := wl.Name
			if tc.sliceAlias != "" {
				podWorkloadName = tc.sliceAlias
			}
			podF := testingpod.MakePod("pod-f", "ns").
				NodeName("node-a").
				Request(corev1.ResourceCPU, tc.psFCPU).
				Annotation(kueue.WorkloadAnnotation, podWorkloadName).
				Annotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname)
			podG := testingpod.MakePod("pod-g", "ns").
				NodeName(tc.psGNode).
				Request(corev1.ResourceCPU, "1").
				Annotation(kueue.WorkloadAnnotation, podWorkloadName).
				Annotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname)
			if tc.setPodSetLabels {
				podF = podF.Label(constants.PodSetLabel, "ps-f")
				podG = podG.Label(constants.PodSetLabel, "ps-g")
			}
			c.TASCache().UpdateTASPodUsage(podF.Obj(), log)
			c.TASCache().UpdateTASPodUsage(podG.Obj(), log)

			// Unset topologyName on flavor-f while flavor-g still reserves ps-g.
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("pool-f", "true").
				Obj())

			snap, err := c.Snapshot(ctx)
			if err != nil {
				t.Fatalf("building snapshot after unset: %v", err)
			}
			tasSnap := snap.ClusterQueue(cqName).TASFlavors[flavorG]
			if tasSnap == nil {
				t.Fatalf("expected %q TASFlavorSnapshot in %q", flavorG, cqName)
			}
			gotAfterUnset, err := tasSnap.SerializeFreeCapacityPerDomain()
			if err != nil {
				t.Fatalf("serializing free capacity after unset: %v", err)
			}
			if diff := cmp.Diff(tc.wantAfterUnset, gotAfterUnset); diff != "" {
				t.Errorf("Unexpected capacity after unsetting flavor-f (-want +got):\n%s", diff)
			}

			overflowProbe := FlavorTASRequests{{
				PodSet: utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					NodeSelector(map[string]string{corev1.LabelHostname: "node-a"}).
					Obj(),
				Count:  1,
				Flavor: flavorG,
				SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
					corev1.ResourceCPU: tc.probeNodeAOverflowCPU,
				}),
			}}
			if res := tasSnap.FindTopologyAssignmentsForFlavor(ctx, overflowProbe, WithNodeFeasibilityEvaluator(snap.NativeNodeEvaluator)); res.Failure() == nil {
				t.Fatalf("expected %dm CPU explicit-TAS probe on node-a to fail after unsetting flavor-f, got assignment %+v", tc.probeNodeAOverflowCPU, res)
			}
			fitProbe := FlavorTASRequests{{
				PodSet: utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					NodeSelector(map[string]string{corev1.LabelHostname: "node-a"}).
					Obj(),
				Count:  1,
				Flavor: flavorG,
				SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
					corev1.ResourceCPU: tc.probeNodeAFitCPU,
				}),
			}}
			if res := tasSnap.FindTopologyAssignmentsForFlavor(ctx, fitProbe, WithNodeFeasibilityEvaluator(snap.NativeNodeEvaluator)); res.Failure() != nil {
				t.Fatalf("expected %dm CPU explicit-TAS probe on node-a to fit after unsetting flavor-f, got failure %v", tc.probeNodeAFitCPU, res.Failure())
			}

			// Re-set topologyName on flavor-f and verify TAS usage is restored without double-counting.
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("pool-f", "true").
				TopologyName(topo.Name).
				Obj())
			snapAfterReset, err := c.Snapshot(ctx)
			if err != nil {
				t.Fatalf("building snapshot after re-set: %v", err)
			}
			gotAfterReset, err := snapAfterReset.ClusterQueue(cqName).TASFlavors[flavorG].SerializeFreeCapacityPerDomain()
			if err != nil {
				t.Fatalf("serializing free capacity after re-set: %v", err)
			}
			if diff := cmp.Diff(tc.wantAfterReset, gotAfterReset); diff != "" {
				t.Errorf("Unexpected capacity after re-setting flavor-f (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCachePropagatedHostnameTASUsageNotDoubleCounted(t *testing.T) {
	const (
		cqName  = kueue.ClusterQueueReference("cq")
		flavorF = kueue.ResourceFlavorReference("flavor-f")
		flavorG = kueue.ResourceFlavorReference("flavor-g")
	)

	topoHost := utiltestingapi.MakeDefaultOneLevelTopology("topo-host")

	cases := map[string]struct {
		residualAccounting bool
		bindPod            bool
		flavorFUpdate      *kueue.ResourceFlavor
		wantFlavorG        string
		checkReset         bool
		wantFlavorGReset   string
	}{
		"selector stops matching node while topologyName stays set": {
			residualAccounting: true,
			bindPod:            true,
			flavorFUpdate: utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("pool-f", "other").
				TopologyName(topoHost.Name).
				Obj(),
			wantFlavorG: `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"2","pods":"1"}}}`,
		},
		"unsetting topologyName stops propagation and charges bound Pod as physical usage": {
			residualAccounting: true,
			bindPod:            true,
			flavorFUpdate: utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("pool-f", "true").
				Obj(),
			wantFlavorG: `{"node-a":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
		},
		"unsetting topologyName with unbound Pod releases reservation until re-set": {
			residualAccounting: true,
			bindPod:            false,
			flavorFUpdate: utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("pool-f", "true").
				Obj(),
			wantFlavorG:      `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{}}}`,
			checkReset:       true,
			wantFlavorGReset: `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"2","pods":"1"}}}`,
		},
		"unsetting topologyName with TASResidualPodAccounting disabled omits residual usage on overlapping flavor": {
			residualAccounting: false,
			bindPod:            true,
			flavorFUpdate: utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("pool-f", "true").
				Obj(),
			wantFlavorG: `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{}}}`,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if !tc.residualAccounting {
				features.SetFeatureGateDuringTest(t, features.TASResidualPodAccounting, false)
			}
			ctx, log := utiltesting.ContextWithLog(t)

			c := New(newTASCacheTestClient(t))
			c.AddOrUpdateTopology(log, topoHost.DeepCopy())
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("pool-f", "true").
				TopologyName(topoHost.Name).
				Obj())
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorG)).
				NodeLabel("pool-g", "true").
				TopologyName(topoHost.Name).
				Obj())

			c.TASCache().SyncNode(testingnode.MakeNode("node-a").
				Label("pool-f", "true").
				Label("pool-g", "true").
				Label(corev1.LabelHostname, "node-a").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj())

			cq := utiltestingapi.MakeClusterQueue(string(cqName)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(string(flavorF)).Resource(corev1.ResourceCPU, "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas(string(flavorG)).Resource(corev1.ResourceCPU, "10").Obj(),
				).
				Obj()
			if err := c.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("adding ClusterQueue: %v", err)
			}

			wl := utiltestingapi.MakeWorkload("wl", "ns").
				PodSets(*utiltestingapi.MakePodSet("worker", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission(cqName).PodSets(
					utiltestingapi.MakePodSetAssignment("worker").
						Assignment(corev1.ResourceCPU, flavorF, "2").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 1).Obj()).
							Obj()).
						Obj(),
				).Obj(), time.Now()).
				Obj()
			if !c.AddOrUpdateWorkload(ctx, log, wl) {
				t.Fatal("expected workload to be added to cache")
			}

			if tc.bindPod {
				pod := testingpod.MakePod("pod-a", "ns").
					NodeName("node-a").
					Request(corev1.ResourceCPU, "2").
					Annotation(kueue.WorkloadAnnotation, wl.Name).
					Label(constants.PodSetLabel, "worker").
					Obj()
				c.TASCache().UpdateTASPodUsage(pod, log)
			} else {
				// Before unsetting flavor-f, flavor-g observes the propagated reservation
				// even while wl's Pod is still unbound.
				snapBefore, err := c.Snapshot(ctx)
				if err != nil {
					t.Fatalf("building snapshot before unset: %v", err)
				}
				gotBefore, err := snapBefore.ClusterQueue(cqName).TASFlavors[flavorG].SerializeFreeCapacityPerDomain()
				if err != nil {
					t.Fatalf("serializing flavor-g capacity before unset: %v", err)
				}
				wantBefore := `{"node-a":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"2","pods":"1"}}}`
				if diff := cmp.Diff(wantBefore, gotBefore); diff != "" {
					t.Errorf("Unexpected flavor-g capacity before unset (-want +got):\n%s", diff)
				}
			}

			c.AddOrUpdateResourceFlavor(log, tc.flavorFUpdate.DeepCopy())

			snap, err := c.Snapshot(ctx)
			if err != nil {
				t.Fatalf("building snapshot: %v", err)
			}
			gotFlavorG, err := snap.ClusterQueue(cqName).TASFlavors[flavorG].SerializeFreeCapacityPerDomain()
			if err != nil {
				t.Fatalf("serializing flavor-g capacity: %v", err)
			}
			if diff := cmp.Diff(tc.wantFlavorG, gotFlavorG); diff != "" {
				t.Errorf("Unexpected flavor-g capacity (-want +got):\n%s", diff)
			}

			if tc.checkReset {
				c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
					NodeLabel("pool-f", "true").
					TopologyName(topoHost.Name).
					Obj())
				snapReset, err := c.Snapshot(ctx)
				if err != nil {
					t.Fatalf("building snapshot after re-set: %v", err)
				}
				gotReset, err := snapReset.ClusterQueue(cqName).TASFlavors[flavorG].SerializeFreeCapacityPerDomain()
				if err != nil {
					t.Fatalf("serializing flavor-g capacity after re-set: %v", err)
				}
				if diff := cmp.Diff(tc.wantFlavorGReset, gotReset); diff != "" {
					t.Errorf("Unexpected flavor-g capacity after re-set (-want +got):\n%s", diff)
				}
			}
		})
	}
}

func TestCacheMultiPodSetRackLevelCoverageUsesUsageDomain(t *testing.T) {
	const (
		cqName     = kueue.ClusterQueueReference("cq")
		flavorF    = kueue.ResourceFlavorReference("flavor-f")
		flavorRack = kueue.ResourceFlavorReference("flavor-rack")
	)

	cases := map[string]struct {
		virtualHostname bool
		labelPodSet     bool
		wantRackCap     string
	}{
		"virtual hostname leaf with unlabeled Pods avoids double-counting rack reservation": {
			virtualHostname: true,
			labelPodSet:     false,
			wantRackCap:     `{"node-a":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}},"node-b":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{}},"rack-1":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"1","pods":"1"}},"rack-2":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
		},
		"virtual hostname leaf with labeled Pods avoids double-counting rack reservation": {
			virtualHostname: true,
			labelPodSet:     true,
			wantRackCap:     `{"node-a":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}},"node-b":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{}},"rack-1":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"1","pods":"1"}},"rack-2":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
		},
		"direct rack leaf with unlabeled Pods avoids double-counting rack reservation": {
			virtualHostname: false,
			labelPodSet:     false,
			wantRackCap:     `{"rack-1":{"freeCapacity":{"cpu":"4","pods":"10"},"tasUsage":{"cpu":"1","pods":"1"}},"rack-2":{"freeCapacity":{"cpu":"2","pods":"9"},"tasUsage":{}}}`,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if !tc.virtualHostname {
				features.SetFeatureGateDuringTest(t, features.TASNodeFeasibilityForAllLevels, false)
			}
			ctx, log := utiltesting.ContextWithLog(t)

			c := New(newTASCacheTestClient(t))
			topoHost := utiltestingapi.MakeDefaultOneLevelTopology("topo-host")
			topoRack := utiltestingapi.MakeTopology("topo-rack").
				Levels(utiltesting.DefaultRackTopologyLevel).
				Obj()
			c.AddOrUpdateTopology(log, topoHost)
			c.AddOrUpdateTopology(log, topoRack)

			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("pool-f", "true").
				TopologyName(topoHost.Name).
				Obj())
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorRack)).
				NodeLabel("pool-rack", "true").
				TopologyName(topoRack.Name).
				Obj())

			c.TASCache().SyncNode(testingnode.MakeNode("node-a").
				Label("pool-f", "true").
				Label("pool-rack", "true").
				Label(utiltesting.DefaultRackTopologyLevel, "rack-2").
				Label(corev1.LabelHostname, "node-a").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj())
			c.TASCache().SyncNode(testingnode.MakeNode("node-b").
				Label("pool-rack", "true").
				Label(utiltesting.DefaultRackTopologyLevel, "rack-1").
				Label(corev1.LabelHostname, "node-b").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj())

			cq := utiltestingapi.MakeClusterQueue(string(cqName)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(string(flavorF)).Resource(corev1.ResourceCPU, "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas(string(flavorRack)).Resource(corev1.ResourceCPU, "10").Obj(),
				).
				Obj()
			if err := c.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("adding ClusterQueue: %v", err)
			}

			wl := utiltestingapi.MakeWorkload("wl", "ns").
				PodSets(
					*utiltestingapi.MakePodSet("ps-f", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj(),
					*utiltestingapi.MakePodSet("ps-g", 1).
						RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
						Request(corev1.ResourceCPU, "1").
						Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission(cqName).PodSets(
					utiltestingapi.MakePodSetAssignment("ps-f").
						Assignment(corev1.ResourceCPU, flavorF, "2").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 1).Obj()).
							Obj()).
						Obj(),
					utiltestingapi.MakePodSetAssignment("ps-g").
						Assignment(corev1.ResourceCPU, flavorRack, "1").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{utiltesting.DefaultRackTopologyLevel}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"rack-1"}, 1).Obj()).
							Obj()).
						Obj(),
				).Obj(), time.Now()).
				Obj()
			if !c.AddOrUpdateWorkload(ctx, log, wl) {
				t.Fatal("expected multi-PodSet workload to be added to cache")
			}

			podF := testingpod.MakePod("pod-f", "ns").
				NodeName("node-a").
				Request(corev1.ResourceCPU, "2").
				Annotation(kueue.WorkloadAnnotation, wl.Name)
			podG := testingpod.MakePod("pod-g", "ns").
				NodeName("node-b").
				Request(corev1.ResourceCPU, "1").
				Annotation(kueue.WorkloadAnnotation, wl.Name)
			if tc.labelPodSet {
				podF = podF.Label(constants.PodSetLabel, "ps-f")
				podG = podG.Label(constants.PodSetLabel, "ps-g")
			}
			c.TASCache().UpdateTASPodUsage(podF.Obj(), log)
			c.TASCache().UpdateTASPodUsage(podG.Obj(), log)

			// Unset topologyName on flavor-f while flavor-rack still reserves ps-g on rack-1.
			c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
				NodeLabel("pool-f", "true").
				Obj())

			snap, err := c.Snapshot(ctx)
			if err != nil {
				t.Fatalf("building snapshot: %v", err)
			}
			gotRackCap, err := snap.ClusterQueue(cqName).TASFlavors[flavorRack].SerializeFreeCapacityPerDomain()
			if err != nil {
				t.Fatalf("serializing flavor-rack capacity: %v", err)
			}
			if diff := cmp.Diff(tc.wantRackCap, gotRackCap); diff != "" {
				t.Errorf("Unexpected flavor-rack capacity (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCacheSinglePodSetMultipleTASFlavorsPreservesReservationOnPartialUnset(t *testing.T) {
	const (
		cqName  = kueue.ClusterQueueReference("cq")
		flavorF = kueue.ResourceFlavorReference("flavor-f")
		flavorG = kueue.ResourceFlavorReference("flavor-g")
	)

	ctx, log := utiltesting.ContextWithLog(t)
	c := New(newTASCacheTestClient(t))
	topo := utiltestingapi.MakeDefaultOneLevelTopology("topo-host")
	c.AddOrUpdateTopology(log, topo)

	// Start with flavor-f as TAS and flavor-g as non-TAS.
	c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
		NodeLabel("pool", "shared").
		TopologyName(topo.Name).
		Obj())
	c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorG)).
		NodeLabel("pool", "shared").
		Obj())

	c.TASCache().SyncNode(testingnode.MakeNode("node-a").
		Label("pool", "shared").
		Label(corev1.LabelHostname, "node-a").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("4Gi"),
			corev1.ResourcePods:   resource.MustParse("10"),
		}).
		Ready().
		Obj())

	cq := utiltestingapi.MakeClusterQueue(string(cqName)).
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas(string(flavorF)).Resource(corev1.ResourceCPU, "10").Obj()).
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas(string(flavorG)).Resource(corev1.ResourceMemory, "10Gi").Obj()).
		Obj()
	if err := c.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	wl := utiltestingapi.MakeWorkload("wl", "ns").
		PodSets(*utiltestingapi.MakePodSet("worker", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "2").
			Request(corev1.ResourceMemory, "1Gi").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(cqName).PodSets(
			utiltestingapi.MakePodSetAssignment("worker").
				Assignment(corev1.ResourceCPU, flavorF, "2").
				Assignment(corev1.ResourceMemory, flavorG, "1Gi").
				Count(1).
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 1).Obj()).
					Obj()).
				Obj(),
		).Obj(), time.Now()).
		Obj()
	if !c.AddOrUpdateWorkload(ctx, log, wl) {
		t.Fatal("AddOrUpdateWorkload() = false, want true")
	}

	pod := testingpod.MakePod("pod-a", "ns").
		NodeName("node-a").
		Request(corev1.ResourceCPU, "2").
		Request(corev1.ResourceMemory, "1Gi").
		Annotation(kueue.WorkloadAnnotation, wl.Name).
		Label(constants.PodSetLabel, "worker").
		Obj()
	c.TASCache().UpdateTASPodUsage(pod, log)

	// Enabling TAS on flavor-g adds wl to flavor-g as well, so the single PodSet
	// now records TAS usage in both flavor-f and flavor-g.
	c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorG)).
		NodeLabel("pool", "shared").
		TopologyName(topo.Name).
		Obj())

	// Unsetting topologyName on flavor-f must keep the reservation while flavor-g
	// still accounts for wl's TAS usage (no double-counting of pod-a on flavor-g).
	c.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(flavorF)).
		NodeLabel("pool", "shared").
		Obj())

	snap, err := c.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}
	gotCap, err := snap.ClusterQueue(cqName).TASFlavors[flavorG].SerializeFreeCapacityPerDomain()
	if err != nil {
		t.Fatalf("serializing flavor-g capacity: %v", err)
	}
	wantCap := `{"node-a":{"freeCapacity":{"cpu":"4","memory":"4Gi","pods":"10"},"tasUsage":{"cpu":"2","memory":"1Gi","pods":"1"}}}`
	if diff := cmp.Diff(wantCap, gotCap); diff != "" {
		t.Errorf("Unexpected flavor-g capacity after unsetting flavor-f (-want +got):\n%s", diff)
	}
}
