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
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

func TestCheckerListsClusterStateOncePerSnapshot(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegrationDeviceTaints, true)
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = resourceapi.AddToScheme(scheme)

	node := &corev1.Node{Name: "gpu-node"}
	deviceClass := &resourceapi.DeviceClass{Name: "gpu.example.com"}
	claimTemplate := &resourceapi.ResourceClaimTemplate{
		Name: "gpu-template", Namespace: "default",
		Spec: resourceapi.ResourceClaimTemplateSpec{
			Spec: resourceapi.ResourceClaimSpec{
				Devices: resourceapi.DeviceClaim{
					Requests: []resourceapi.DeviceRequest{{
						Name:    "gpu",
						Exactly: &resourceapi.ExactDeviceRequest{DeviceClassName: "gpu.example.com"},
					}},
				},
			},
		},
	}
	slice := testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
		NodeName("gpu-node").
		Pool("gpu-node", 1, 1).
		Device("gpu-0").
		Obj()

	var listCalls int
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithRuntimeObjects(node, deviceClass, claimTemplate, slice).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				listCalls++
				return c.List(ctx, list, opts...)
			},
		}).Build()

	checker := NewChecker(cl, &CELCache{}, true, SnapshotState{}).WrapNodeFeasibilityEvaluator(&passthroughChecker{})
	requirements := &simulator.PodRequirements{
		PodTemplate: &corev1.PodTemplateSpec{
			Namespace: "default",
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "c", Image: "busybox"}},
				ResourceClaims: []corev1.PodResourceClaim{
					{Name: "gpu", ResourceClaimTemplateName: new("gpu-template")},
				},
			},
		},
	}

	const calls = 10
	for range calls {
		stats := &simulator.NodeExclusionStats{}
		candidateSeq := func(yield func(simulator.Candidate) bool) {
			yield(&testCandidate{node: node, id: "gpu-node"})
		}
		if _, err := checker.FindFeasibleNodes(t.Context(), candidateSeq, requirements, stats); err != nil {
			t.Fatalf("FindFeasibleNodes returned error: %v", err)
		}
	}

	// ResourceSlices, DeviceTaintRules, ResourceClaims and DeviceClasses, once for
	// the snapshot. The DeviceTaintRule list is skipped when KueueDRAIntegrationDeviceTaints or its
	// Kubernetes gate is off.
	const wantListCalls = 4
	if listCalls != wantListCalls {
		t.Errorf("cluster-wide List calls over %d assignment attempts = %d, want %d", calls, listCalls, wantListCalls)
	}
}

func TestCELCacheIsSharedAcrossCheckers(t *testing.T) {
	cl := fake.NewClientBuilder().Build()
	shared := &CELCache{}

	// A Checker is built per scheduling cycle, so two of them stand for two cycles.
	first := NewChecker(cl, shared, true, SnapshotState{}).celCache.get()
	second := NewChecker(cl, shared, true, SnapshotState{}).celCache.get()
	if first != second {
		t.Error("the shared CELCache compiled a second cache, so selectors are not reused across cycles")
	}
	if first == nil {
		t.Fatal("CELCache.get() = nil, want a compiled cache")
	}

	if other := (&CELCache{}).get(); other == first {
		t.Error("two CELCaches returned the same cache, so the value is not per-CELCache")
	}
}

func TestCheckerReusesCounts(t *testing.T) {
	podTemplate := &corev1.PodTemplateSpec{
		Namespace: "default",
		Spec: corev1.PodSpec{
			Containers:     []corev1.Container{{Name: "c", Image: "busybox"}},
			ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimTemplateName: new("gpu-template")}},
		},
	}
	onePod := DevicePlacement{PodTemplate: podTemplate, NodeCounts: map[string]int32{"gpu-node": 1}}
	// An admitted Workload holds one of the three GPUs, which a check of the empty
	// cluster gives back for its duration.
	held := utiltestingapi.MakeWorkload("held", "default").
		PodSets(*utiltestingapi.MakePodSet("main", 1).PodSpec(podTemplate.Spec).Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment("main").Count(1).Obj()).Obj(), time.Now()).
		Obj()
	heldPod := testingpod.MakePod("held-0", "default").
		UID("held-0").
		Annotation(kueue.WorkloadAnnotation, "held").
		NodeName("gpu-node").
		Obj()

	// The first check counts 2 Pods, and 1 next to a leader. The test then marks every
	// count that found all that fit as 4, so a second check that gives 4 read its counts
	// from the cache.
	cases := map[string]struct {
		leader bool
		// firstPodCount is how many Pods the first check asks for, 4 when unset.
		firstPodCount int32
		// What the snapshot does between the two checks.
		checkEmptyCluster bool
		checkFit          []DevicePlacement
		reserve           []DevicePlacement
		// removeHeld removes the held Workload, as a preemption simulation does.
		removeHeld bool
		wantLimit  simulator.DevicePodLimit
	}{
		"nothing between: reused": {
			wantLimit: simulator.DevicePodLimit{Pods: 4, PodsWithLeader: 4},
		},
		"next to a leader: reused": {
			leader:    true,
			wantLimit: simulator.DevicePodLimit{Pods: 4, PodsWithLeader: 4},
		},
		"after a check of the empty cluster: reused": {
			checkEmptyCluster: true,
			wantLimit:         simulator.DevicePodLimit{Pods: 4, PodsWithLeader: 4},
		},
		"after a check that Pods fit: reused": {
			checkFit:  []DevicePlacement{onePod},
			wantLimit: simulator.DevicePodLimit{Pods: 4, PodsWithLeader: 4},
		},
		"after a Pod takes a device on the node: counted again": {
			reserve:   []DevicePlacement{onePod},
			wantLimit: simulator.DevicePodLimit{Pods: 1, PodsWithLeader: 1},
		},
		"after a preemption simulation gives a Workload's devices back: counted again": {
			removeHeld: true,
			wantLimit:  simulator.DevicePodLimit{Pods: 3, PodsWithLeader: 3},
		},
		"a count that stopped at fewer Pods than asked now: counted again": {
			firstPodCount: 1,
			wantLimit:     simulator.DevicePodLimit{Pods: 2, PodsWithLeader: 2},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = resourceapi.AddToScheme(scheme)
			node := testingnode.MakeNode("gpu-node").Obj()
			cl := fake.NewClientBuilder().WithScheme(scheme).
				WithRuntimeObjects(
					node,
					testingdra.MakeDeviceClass("gpu.example.com").Obj(),
					utiltesting.MakeResourceClaimTemplate("gpu-template", "default").
						DeviceRequest("gpu", "gpu.example.com", 1).
						Obj(),
					testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
						NodeName("gpu-node").
						Pool("gpu-node", 1, 1).
						Device("gpu-0").
						Device("gpu-1").
						Device("gpu-2").
						Obj(),
					utiltesting.MakeResourceClaim("held-0-gpu", "default").
						DeviceRequest("gpu", "gpu.example.com", 1).
						Allocated("gpu", "gpu.example.com", "gpu-node", "gpu-0").
						ReservedFor("held-0").
						Obj(),
				).
				Build()
			pods := &podtracker.Tracker{}
			pods.Track(heldPod)
			checker := NewChecker(cl, &CELCache{}, true, SnapshotState{
				Nodes:            []*corev1.Node{node},
				Pods:             pods,
				AssumedWorkloads: []*kueue.Workload{held},
			})
			checkerNodeEvaluator := checker.WrapNodeFeasibilityEvaluator(&passthroughChecker{})
			requirements := &simulator.PodRequirements{PodTemplate: podTemplate, PodCount: 4}
			if tc.leader {
				requirements.LeaderPodTemplate = podTemplate
			}

			first := *requirements
			if tc.firstPodCount != 0 {
				first.PodCount = tc.firstPodCount
			}
			candidates := []*testCandidate{{node: node, id: "gpu-node"}}
			if _, err := checkerNodeEvaluator.FindFeasibleNodes(t.Context(), simulator.AsCandidates(slices.Values(candidates)), &first, &simulator.NodeExclusionStats{}); err != nil {
				t.Fatalf("FindFeasibleNodes returned error: %v", err)
			}
			counts := checker.counts.get()
			for _, key := range counts.Keys() {
				if cached, found := counts.Get(key); found && cached.(countEntry).exact {
					counts.Add(key, countEntry{fit: 4, exact: true}, countCacheTTL)
				}
			}

			if tc.checkEmptyCluster {
				empty := &simulator.PodRequirements{PodTemplate: podTemplate, PodCount: 4, SimulateEmpty: true}
				if _, err := checkerNodeEvaluator.FindFeasibleNodes(
					t.Context(),
					simulator.AsCandidates(slices.Values([]*testCandidate{{node: node, id: "gpu-node"}})),
					empty,
					&simulator.NodeExclusionStats{},
				); err != nil {
					t.Fatalf("FindFeasibleNodes of the empty cluster returned error: %v", err)
				}
			}
			if tc.checkFit != nil {
				if fits, err := checker.PodsFit(t.Context(), "default/other", nil, tc.checkFit); err != nil || !fits {
					t.Fatalf("PodsFit = %v, %v, want true", fits, err)
				}
			}
			if tc.removeHeld {
				checker.RemoveWorkload("default/held")
			}
			for _, placement := range tc.reserve {
				if _, ok, err := checker.ReservePods(t.Context(), placement); err != nil || !ok {
					t.Fatalf("ReservePods = %v, %v, want ok", ok, err)
				}
			}

			candidates = []*testCandidate{{node: node, id: "gpu-node"}}
			if _, err := checkerNodeEvaluator.FindFeasibleNodes(t.Context(), simulator.AsCandidates(slices.Values(candidates)), requirements, &simulator.NodeExclusionStats{}); err != nil {
				t.Fatalf("FindFeasibleNodes returned error: %v", err)
			}
			if diff := cmp.Diff(tc.wantLimit, candidates[0].devicePodLimit); diff != "" {
				t.Errorf("device Pod limit (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestCheckerCountsAcrossSnapshots(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = resourceapi.AddToScheme(scheme)

	podSpec := corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "c", Image: "busybox"}},
		ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimTemplateName: new("gpu-template")}},
	}
	podTemplate := &corev1.PodTemplateSpec{Namespace: "default", Spec: podSpec}
	// Admitted onto gpu-node with two Pods that each take one GPU.
	admitted := utiltestingapi.MakeWorkload("admitted", "default").
		PodSets(*utiltestingapi.MakePodSet("main", 2).PodSpec(podSpec).Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment("main").Count(2).
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"gpu-node"}, 2).Obj()).
					Obj()).
				Obj(),
		).Obj(), time.Now()).
		Obj()

	gpuNode := testingnode.MakeNode("gpu-node").Obj()
	nodeInZoneA := testingnode.MakeNode("gpu-node").Label("zone", "a").Obj()
	nodeInZoneB := testingnode.MakeNode("gpu-node").Label("zone", "b").Obj()

	gpuClass := testingdra.MakeDeviceClass("gpu.example.com").Obj()
	classForOtherDriver := testingdra.MakeDeviceClass("gpu.example.com").CELSelector("device.driver == 'other.example.com'").Obj()
	fourGPUs := testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
		NodeName("gpu-node").
		Pool("gpu-pool", 1, 1).
		Device("gpu-0").Device("gpu-1").Device("gpu-2").Device("gpu-3").
		Obj()
	fiveGPUs := testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
		NodeName("gpu-node").
		Pool("gpu-pool", 1, 1).
		Device("gpu-0").Device("gpu-1").Device("gpu-2").Device("gpu-3").Device("gpu-4").
		Obj()
	threeGPUs := testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
		NodeName("gpu-node").
		Pool("gpu-pool", 1, 1).
		Device("gpu-0").Device("gpu-1").Device("gpu-2").
		Obj()
	fourGPUsOneTainted := testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
		NodeName("gpu-node").
		Pool("gpu-pool", 1, 1).
		Device("gpu-0").DeviceTaint("k", resourceapi.DeviceTaintEffectNoSchedule).
		Device("gpu-1").Device("gpu-2").Device("gpu-3").
		Obj()
	// One device shared by capacity: four 20Gi shares of 80Gi.
	sharedGPU := testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
		NodeName("gpu-node").
		Pool("gpu-pool", 1, 1).
		Device("gpu-0").
		AllowMultipleAllocations(true).
		DeviceCapacity("memory", "80Gi", nil).
		Obj()
	shareTemplate := utiltesting.MakeResourceClaimTemplate("gpu-template", "default").
		DeviceRequest("gpu", "gpu.example.com", 1).
		WithCapacityRequests(map[string]string{"memory": "20Gi"}).
		Obj()
	// Four partitions of one GPU, each taking 40Gi of its 80Gi: only two fit at once.
	gpuCounters := testingdra.MakeResourceSlice("gpu-node-counters", "gpu.example.com").
		NodeName("gpu-node").
		Pool("gpu-pool", 1, 2).
		CounterSet("gpu-0", "memory", "80Gi").
		Obj()
	gpuPartitions := testingdra.MakeResourceSlice("gpu-node-partitions", "gpu.example.com").
		NodeName("gpu-node").
		Pool("gpu-pool", 1, 2).
		Device("part-0").CounterConsumption("gpu-0", "memory", "40Gi").
		Device("part-1").CounterConsumption("gpu-0", "memory", "40Gi").
		Device("part-2").CounterConsumption("gpu-0", "memory", "40Gi").
		Device("part-3").CounterConsumption("gpu-0", "memory", "40Gi").
		Obj()
	// A claim of another Pod that holds one share of the device, of 60Gi or of 20Gi.
	shareOf60Gi := &resourceapi.ResourceClaim{
		Name: "shared-claim", Namespace: "other",
		Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
			Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{{
				Request: "gpu", Driver: "gpu.example.com", Pool: "gpu-pool", Device: "gpu-0",
				ShareID:          new(types.UID("share-1")),
				ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{"memory": resource.MustParse("60Gi")},
			}}},
		}},
	}
	shareOf20Gi := shareOf60Gi.DeepCopy()
	shareOf20Gi.Status.Allocation.Devices.Results[0].ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{"memory": resource.MustParse("20Gi")}
	gpuTemplate := utiltesting.MakeResourceClaimTemplate("gpu-template", "default").DeviceRequest("gpu", "gpu.example.com", 1).Obj()
	// A pool that every node can use, not one node's own.
	threeGPUsOnAllNodes := testingdra.MakeResourceSlice("shared-slice", "gpu.example.com").
		AllNodes().
		Pool("shared-pool", 1, 1).
		Device("gpu-0").Device("gpu-1").Device("gpu-2").
		Obj()
	twoGPUsOnAllNodes := testingdra.MakeResourceSlice("shared-slice", "gpu.example.com").
		AllNodes().
		Pool("shared-pool", 1, 1).
		Device("gpu-0").Device("gpu-1").
		Obj()
	// gpu-0 is the only device of model a. A claim of another Pod holds two devices.
	oneModelA := testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
		NodeName("gpu-node").
		Pool("gpu-pool", 1, 1).
		Device("gpu-0").Attribute("model", "a").
		Device("gpu-1").Attribute("model", "b").
		Device("gpu-2").Attribute("model", "b").
		Device("gpu-3").Attribute("model", "b").
		Obj()
	modelATemplate := utiltesting.MakeResourceClaimTemplate("gpu-template", "default").DeviceRequest("gpu", "gpu.example.com", 1).Obj()
	modelATemplate.Spec.Spec.Devices.Requests[0].Exactly.Selectors = []resourceapi.DeviceSelector{{
		CEL: &resourceapi.CELDeviceSelector{Expression: "device.attributes['gpu.example.com'].model == 'a'"},
	}}
	holdsGPU1And2 := utiltesting.MakeResourceClaim("held", "other").
		DeviceRequest("gpu", "gpu.example.com", 2).
		Allocated("gpu", "gpu.example.com", "gpu-pool", "gpu-1", "gpu-2").
		Obj()
	holdsGPU0And3 := utiltesting.MakeResourceClaim("held", "other").
		DeviceRequest("gpu", "gpu.example.com", 2).
		Allocated("gpu", "gpu.example.com", "gpu-pool", "gpu-0", "gpu-3").
		Obj()
	// Two pools of two drivers, each with a device named gpu-0, and a claim for driver a.
	driverAGPU := testingdra.MakeResourceSlice("slice-a", "a.example.com").
		NodeName("gpu-node").
		Pool("pool-a", 1, 1).
		Device("gpu-0").
		Obj()
	driverBGPU := testingdra.MakeResourceSlice("slice-b", "b.example.com").
		NodeName("gpu-node").
		Pool("pool-b", 1, 1).
		Device("gpu-0").
		Obj()
	driverATemplate := utiltesting.MakeResourceClaimTemplate("gpu-template", "default").DeviceRequest("gpu", "gpu.example.com", 1).Obj()
	driverATemplate.Spec.Spec.Devices.Requests[0].Exactly.Selectors = []resourceapi.DeviceSelector{{
		CEL: &resourceapi.CELDeviceSelector{Expression: "device.driver == 'a.example.com'"},
	}}
	nodeWithZeros := testingnode.MakeNode("gpu-node").Label("key-0", "0").Label("key-1", "0").Obj()
	nodeWithOnes := testingnode.MakeNode("gpu-node").Label("key-0", "1").Label("key-1", "1").Obj()
	fourGPUsForKey0Zero := fourGPUs.DeepCopy()
	fourGPUsForKey0Zero.Spec.NodeName = nil
	fourGPUsForKey0Zero.Spec.NodeSelector = &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "key-0", Operator: corev1.NodeSelectorOpIn, Values: []string{"0"}}},
	}}}
	fourGPUsInZoneA := fourGPUs.DeepCopy()
	fourGPUsInZoneA.Spec.NodeName = nil
	fourGPUsInZoneA.Spec.NodeSelector = &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}},
	}}}

	// A snapshot is what one scheduling cycle sees, and what it does before the check.
	type snapshot struct {
		node          *corev1.Node
		assumed       []*kueue.Workload
		reserve       int32
		simulateEmpty bool
	}
	// Each case takes the first snapshot twice and then the last one, all with the same
	// CountCache, so the last one can read the counts of the first two.
	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		// objects are the slices and the ResourceClaimTemplate that the Pods use.
		objects []client.Object
		first   snapshot
		// update and create change the cluster before the last snapshot.
		update []client.Object
		create []client.Object
		last   snapshot
		// wantFirst and wantLast are the Pod limits on gpu-node, 0 when it is infeasible.
		wantFirst, wantLast int32
	}{
		"nothing changes": {
			objects:   []client.Object{fourGPUs, gpuTemplate},
			first:     snapshot{node: gpuNode},
			last:      snapshot{node: gpuNode},
			wantFirst: 4, wantLast: 4,
		},
		"the slice gains a device": {
			objects:   []client.Object{fourGPUs, gpuTemplate},
			first:     snapshot{node: gpuNode},
			update:    []client.Object{fiveGPUs},
			last:      snapshot{node: gpuNode},
			wantFirst: 4, wantLast: 5,
		},
		"the slice loses a device": {
			objects:   []client.Object{fourGPUs, gpuTemplate},
			first:     snapshot{node: gpuNode},
			update:    []client.Object{threeGPUs},
			last:      snapshot{node: gpuNode},
			wantFirst: 4, wantLast: 3,
		},
		"a device gets a taint": {
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationDeviceTaints: true},
			objects:      []client.Object{fourGPUs, gpuTemplate},
			first:        snapshot{node: gpuNode},
			update:       []client.Object{fourGPUsOneTainted},
			last:         snapshot{node: gpuNode},
			wantFirst:    4, wantLast: 3,
		},
		"a DeviceTaintRule taints a device": {
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationDeviceTaints: true},
			objects:      []client.Object{fourGPUs, gpuTemplate},
			first:        snapshot{node: gpuNode},
			create:       []client.Object{utiltesting.MakeDeviceTaintRule("rule", "k").Driver("gpu.example.com").Device("gpu-0").Obj()},
			last:         snapshot{node: gpuNode},
			wantFirst:    4, wantLast: 3,
		},
		"the DeviceClass stops matching the devices": {
			objects:   []client.Object{fourGPUs, gpuTemplate},
			first:     snapshot{node: gpuNode},
			update:    []client.Object{classForOtherDriver},
			last:      snapshot{node: gpuNode},
			wantFirst: 4, wantLast: 0,
		},
		"a placement takes a device": {
			objects:   []client.Object{fourGPUs, gpuTemplate},
			first:     snapshot{node: gpuNode},
			last:      snapshot{node: gpuNode, reserve: 1},
			wantFirst: 4, wantLast: 3,
		},
		"an admitted Workload holds devices": {
			objects:   []client.Object{fourGPUs, gpuTemplate},
			first:     snapshot{node: gpuNode},
			last:      snapshot{node: gpuNode, assumed: []*kueue.Workload{admitted}},
			wantFirst: 4, wantLast: 2,
		},
		"an admitted Workload no longer holds devices": {
			objects:   []client.Object{fourGPUs, gpuTemplate},
			first:     snapshot{node: gpuNode, assumed: []*kueue.Workload{admitted}},
			last:      snapshot{node: gpuNode},
			wantFirst: 2, wantLast: 4,
		},
		"a check of the empty cluster, then the slice loses a device": {
			objects:   []client.Object{fourGPUs, gpuTemplate},
			first:     snapshot{node: gpuNode, assumed: []*kueue.Workload{admitted}, simulateEmpty: true},
			update:    []client.Object{threeGPUs},
			last:      snapshot{node: gpuNode, assumed: []*kueue.Workload{admitted}, simulateEmpty: true},
			wantFirst: 4, wantLast: 3,
		},
		"a placement takes a share of a device": {
			objects:   []client.Object{sharedGPU, shareTemplate},
			first:     snapshot{node: gpuNode},
			last:      snapshot{node: gpuNode, reserve: 1},
			wantFirst: 4, wantLast: 3,
		},
		"an admitted Workload holds shares of a device": {
			objects:   []client.Object{sharedGPU, shareTemplate},
			first:     snapshot{node: gpuNode},
			last:      snapshot{node: gpuNode, assumed: []*kueue.Workload{admitted}},
			wantFirst: 4, wantLast: 2,
		},
		"a share of a device gets smaller": {
			objects:   []client.Object{sharedGPU, shareTemplate, shareOf60Gi},
			first:     snapshot{node: gpuNode},
			update:    []client.Object{shareOf20Gi},
			last:      snapshot{node: gpuNode},
			wantFirst: 1, wantLast: 3,
		},
		"a placement takes a partition and its counters": {
			objects:   []client.Object{gpuCounters, gpuPartitions, gpuTemplate},
			first:     snapshot{node: gpuNode},
			last:      snapshot{node: gpuNode, reserve: 1},
			wantFirst: 2, wantLast: 1,
		},
		"a placement takes a device of a pool for all nodes": {
			objects:   []client.Object{threeGPUsOnAllNodes, gpuTemplate},
			first:     snapshot{node: gpuNode},
			last:      snapshot{node: gpuNode, reserve: 1},
			wantFirst: 3, wantLast: 2,
		},
		"a pool for all nodes loses a device": {
			objects:   []client.Object{threeGPUsOnAllNodes, gpuTemplate},
			first:     snapshot{node: gpuNode},
			update:    []client.Object{twoGPUsOnAllNodes},
			last:      snapshot{node: gpuNode},
			wantFirst: 3, wantLast: 2,
		},
		// The three cases below have equal sums of FNV hashes before and after the change.
		"other devices are taken, as many as before": {
			objects:   []client.Object{oneModelA, modelATemplate, holdsGPU1And2},
			first:     snapshot{node: gpuNode},
			update:    []client.Object{holdsGPU0And3},
			last:      snapshot{node: gpuNode},
			wantFirst: 1, wantLast: 0,
		},
		"a DeviceTaintRule moves to a device of the same name in another pool": {
			featureGates: map[featuregate.Feature]bool{features.KueueDRAIntegrationDeviceTaints: true},
			objects: []client.Object{driverAGPU, driverBGPU, driverATemplate,
				utiltesting.MakeDeviceTaintRule("rule", "k").Driver("a.example.com").Device("gpu-0").Obj()},
			first:     snapshot{node: gpuNode},
			update:    []client.Object{utiltesting.MakeDeviceTaintRule("rule", "k").Driver("b.example.com").Device("gpu-0").Obj()},
			last:      snapshot{node: gpuNode},
			wantFirst: 0, wantLast: 1,
		},
		"two labels of the node change": {
			objects:   []client.Object{fourGPUsForKey0Zero, gpuTemplate},
			first:     snapshot{node: nodeWithZeros},
			last:      snapshot{node: nodeWithOnes},
			wantFirst: 4, wantLast: 0,
		},
		"the node leaves the zone that the slice selects": {
			objects:   []client.Object{fourGPUsInZoneA, gpuTemplate},
			first:     snapshot{node: nodeInZoneA},
			last:      snapshot{node: nodeInZoneB},
			wantFirst: 4, wantLast: 0,
		},
		"the node joins the zone that the slice selects": {
			objects:   []client.Object{fourGPUsInZoneA, gpuTemplate},
			first:     snapshot{node: nodeInZoneB},
			last:      snapshot{node: nodeInZoneA},
			wantFirst: 0, wantLast: 4,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			objects := []client.Object{gpuClass.DeepCopy()}
			for _, obj := range tc.objects {
				objects = append(objects, obj.DeepCopyObject().(client.Object))
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(objects...).
				WithIndex(&resourceapi.DeviceClass{}, indexer.DeviceClassExtendedResourceNameIndex, indexer.IndexDeviceClassExtendedResourceName).
				Build()
			counts := &CountCache{}
			steps := []struct {
				snapshot snapshot
				counts   *CountCache
				want     int32
			}{
				{snapshot: tc.first, counts: counts, want: tc.wantFirst},
				{snapshot: tc.first, counts: counts, want: tc.wantFirst},
				{snapshot: tc.last, counts: counts, want: tc.wantLast},
				// The last snapshot with no earlier counts gives the reference.
				{snapshot: tc.last, counts: &CountCache{}, want: tc.wantLast},
			}
			for i, step := range steps {
				if i == 2 {
					for _, obj := range tc.update {
						updated := obj.DeepCopyObject().(client.Object)
						if err := cl.Get(t.Context(), client.ObjectKeyFromObject(obj), updated); err != nil {
							t.Fatalf("Getting %s: %v", obj.GetName(), err)
						}
						version := updated.GetResourceVersion()
						updated = obj.DeepCopyObject().(client.Object)
						updated.SetResourceVersion(version)
						if err := cl.Update(t.Context(), updated); err != nil {
							t.Fatalf("Updating %s: %v", obj.GetName(), err)
						}
					}
					for _, obj := range tc.create {
						if err := cl.Create(t.Context(), obj.DeepCopyObject().(client.Object)); err != nil {
							t.Fatalf("Creating %s: %v", obj.GetName(), err)
						}
					}
				}
				checker := NewChecker(cl, &CELCache{}, true, SnapshotState{
					Nodes:            []*corev1.Node{step.snapshot.node},
					Pods:             &podtracker.Tracker{},
					AssumedWorkloads: step.snapshot.assumed,
					Counts:           step.counts,
				})
				eval := checker.WrapNodeFeasibilityEvaluator(&passthroughChecker{})
				if step.snapshot.reserve > 0 {
					placement := DevicePlacement{PodTemplate: podTemplate, NodeCounts: map[string]int32{"gpu-node": step.snapshot.reserve}}
					if _, ok, err := checker.ReservePods(t.Context(), placement); err != nil || !ok {
						t.Fatalf("Snapshot %d: ReservePods = %v, %v, want ok", i, ok, err)
					}
				}
				requirements := &simulator.PodRequirements{PodTemplate: podTemplate, PodCount: 6, SimulateEmpty: step.snapshot.simulateEmpty}
				candidates := []*testCandidate{{node: step.snapshot.node, id: "gpu-node"}}
				feasible, err := eval.FindFeasibleNodes(t.Context(), simulator.AsCandidates(slices.Values(candidates)), requirements, &simulator.NodeExclusionStats{})
				if err != nil {
					t.Fatalf("Snapshot %d: FindFeasibleNodes returned error: %v", i, err)
				}
				if step.want == 0 {
					if len(feasible) != 0 {
						t.Errorf("Snapshot %d: got %d feasible nodes, want none", i, len(feasible))
					}
					continue
				}
				if len(feasible) != 1 {
					t.Fatalf("Snapshot %d: got %d feasible nodes, want 1", i, len(feasible))
				}
				want := simulator.DevicePodLimit{Pods: step.want, PodsWithLeader: step.want}
				if diff := cmp.Diff(want, feasible[0].(*testCandidate).devicePodLimit); diff != "" {
					t.Errorf("Snapshot %d: unexpected Pod limit (-want,+got):\n%s", i, diff)
				}
			}
		})
	}
}

func TestCheckerReadsCountsOfEarlierSnapshot(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = resourceapi.AddToScheme(scheme)

	podTemplate := &corev1.PodTemplateSpec{Namespace: "default", Spec: corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "c", Image: "busybox"}},
		ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimTemplateName: new("gpu-template")}},
	}}
	gpuNode := testingnode.MakeNode("gpu-node").Obj()
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(
			testingdra.MakeDeviceClass("gpu.example.com").Obj(),
			testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
				NodeName("gpu-node").
				Pool("gpu-pool", 1, 1).
				Device("gpu-0").Device("gpu-1").Device("gpu-2").Device("gpu-3").
				Obj(),
			utiltesting.MakeResourceClaimTemplate("gpu-template", "default").DeviceRequest("gpu", "gpu.example.com", 1).Obj(),
		).
		WithIndex(&resourceapi.DeviceClass{}, indexer.DeviceClassExtendedResourceNameIndex, indexer.IndexDeviceClassExtendedResourceName).
		Build()
	counts := &CountCache{}

	// The first snapshot counts 4 Pods. The test then marks every count as 1, so a later
	// snapshot that gives 1 read its count from the cache.
	for i, want := range []int32{4, 1} {
		checker := NewChecker(cl, &CELCache{}, true, SnapshotState{Nodes: []*corev1.Node{gpuNode}, Pods: &podtracker.Tracker{}, Counts: counts})
		eval := checker.WrapNodeFeasibilityEvaluator(&passthroughChecker{})
		requirements := &simulator.PodRequirements{PodTemplate: podTemplate, PodCount: 6}
		candidates := []*testCandidate{{node: gpuNode, id: "gpu-node"}}
		feasible, err := eval.FindFeasibleNodes(t.Context(), simulator.AsCandidates(slices.Values(candidates)), requirements, &simulator.NodeExclusionStats{})
		if err != nil {
			t.Fatalf("Snapshot %d: FindFeasibleNodes returned error: %v", i, err)
		}
		if len(feasible) != 1 {
			t.Fatalf("Snapshot %d: got %d feasible nodes, want 1", i, len(feasible))
		}
		wantLimit := simulator.DevicePodLimit{Pods: want, PodsWithLeader: want}
		if diff := cmp.Diff(wantLimit, feasible[0].(*testCandidate).devicePodLimit); diff != "" {
			t.Errorf("Snapshot %d: unexpected Pod limit (-want,+got):\n%s", i, diff)
		}
		for _, key := range counts.get().Keys() {
			counts.get().Add(key, countEntry{fit: 1, exact: true}, countCacheTTL)
		}
	}
}
