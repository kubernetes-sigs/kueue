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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/component-base/featuregate"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
)

const (
	monotonicityBlockLabel = "cloud.provider.com/topology-block"
	monotonicityRackLabel  = "cloud.provider.com/topology-rack"
	monotonicityFlavor     = kueue.ResourceFlavorReference("tas-flavor")
)

type monotonicityNode struct {
	block, rack, host int
	cpu               int64
}

func (n monotonicityNode) name() string {
	return fmt.Sprintf("b%d-r%d-h%d", n.block, n.rack, n.host)
}

func makeMonotonicityNodes(specs []monotonicityNode) []corev1.Node {
	nodes := make([]corev1.Node, 0, len(specs))
	for _, spec := range specs {
		block := fmt.Sprintf("b%d", spec.block)
		rack := fmt.Sprintf("%s-r%d", block, spec.rack)
		host := spec.name()
		nodes = append(nodes, *testingnode.MakeNode(host).
			Label(monotonicityBlockLabel, block).
			Label(monotonicityRackLabel, rack).
			Label(corev1.LabelHostname, host).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  *resource.NewQuantity(spec.cpu, resource.DecimalSI),
				corev1.ResourcePods: resource.MustParse("110"),
			}).
			Ready().
			Obj())
	}
	return nodes
}

func monotonicitySnapshot(t *testing.T, nodes []corev1.Node, levels []string) (*TASFlavorSnapshot, simulator.NodeFeasibilityEvaluator) {
	t.Helper()
	ctx, log := utiltesting.ContextWithLog(t)
	tasCache := NewTASCache(nil, resources.NewResourceFormatter())
	for i := range nodes {
		tasCache.SyncNode(&nodes[i])
	}
	flavorCache := tasCache.NewTASFlavorCache(
		topologyInformation{Levels: levels},
		flavorInformation{TopologyName: "default"},
	)
	nodesSnapshot := tasCache.nodesCache.snapshot()
	snapshot, err := flavorCache.snapshot(ctx, log, nodesSnapshot, nil)
	if err != nil {
		t.Fatalf("TASFlavorSnapshot creation failed: %v", err)
	}
	return snapshot, newNativeNodeEvaluator(nodesSnapshot)
}

func monotonicityRequest(count int32, topologyRequest *kueue.PodSetTopologyRequest) TASPodSetRequests {
	return TASPodSetRequests{
		PodSet: &kueue.PodSet{
			Name:            "main",
			Count:           count,
			TopologyRequest: topologyRequest,
		},
		SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
			corev1.ResourceCPU: 1000,
		}),
		Count:  count,
		Flavor: monotonicityFlavor,
	}
}

func TestTopologyFitIsEvidentlyMonotonic(t *testing.T) {
	hostnameLevels := []string{monotonicityBlockLabel, monotonicityRackLabel, corev1.LabelHostname}
	rackLevels := []string{monotonicityBlockLabel, monotonicityRackLabel}
	nodes := makeMonotonicityNodes([]monotonicityNode{{block: 0, rack: 0, host: 0, cpu: 4}})

	required := func(level string) *kueue.PodSetTopologyRequest {
		return &kueue.PodSetTopologyRequest{Required: &level}
	}
	preferred := func(level string) *kueue.PodSetTopologyRequest {
		return &kueue.PodSetTopologyRequest{Preferred: &level}
	}
	withSlices := func(tr *kueue.PodSetTopologyRequest, level string, size int32) *kueue.PodSetTopologyRequest {
		tr.PodSetSliceRequiredTopology = &level
		tr.PodSetSliceSize = &size
		return tr
	}

	cases := map[string]struct {
		levels       []string
		featureGates map[featuregate.Feature]bool
		wl           *workload.Info
		requests     WorkloadTASRequests
		want         bool
	}{
		"no TAS requests": {
			levels: hostnameLevels,
			want:   true,
		},
		"single PodSet with a required level": {
			levels: hostnameLevels,
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, required(monotonicityRackLabel)),
			}},
			want: true,
		},
		"single PodSet with a preferred level": {
			levels: hostnameLevels,
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, preferred(monotonicityRackLabel)),
			}},
			want: true,
		},
		"single unconstrained PodSet": {
			levels: hostnameLevels,
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, &kueue.PodSetTopologyRequest{Unconstrained: new(true)}),
			}},
			want: true,
		},
		"single PodSet made of whole slices": {
			levels: hostnameLevels,
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, withSlices(required(monotonicityBlockLabel), monotonicityRackLabel, 2)),
			}},
			want: true,
		},
		"single PodSet with a partial slice": {
			levels: hostnameLevels,
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(5, withSlices(required(monotonicityBlockLabel), monotonicityRackLabel, 2)),
			}},
			want: false,
		},
		"single PodSet with a partial slice while TASPartialSlices is disabled": {
			levels:       hostnameLevels,
			featureGates: map[featuregate.Feature]bool{features.TASPartialSlices: false},
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(5, withSlices(required(monotonicityBlockLabel), monotonicityRackLabel, 2)),
			}},
			want: true,
		},
		"single PodSet with several slice layers": {
			levels: hostnameLevels,
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, &kueue.PodSetTopologyRequest{
					Required: new(monotonicityBlockLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: monotonicityRackLabel, Size: 4},
						{Topology: corev1.LabelHostname, Size: 2},
					},
				}),
			}},
			want: false,
		},
		"two PodSets": {
			levels: hostnameLevels,
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(2, required(monotonicityRackLabel)),
				monotonicityRequest(2, required(monotonicityRackLabel)),
			}},
			want: false,
		},
		"single PodSet with a preferred level while TASBalancedPlacement is enabled": {
			levels:       hostnameLevels,
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, preferred(monotonicityRackLabel)),
			}},
			want: false,
		},
		"single PodSet with a required level while TASBalancedPlacement is enabled": {
			levels:       hostnameLevels,
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, required(monotonicityRackLabel)),
			}},
			want: true,
		},
		"scheduler library integration": {
			levels:       hostnameLevels,
			featureGates: map[featuregate.Feature]bool{features.SchedulerLibraryIntegration: true},
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, required(monotonicityRackLabel)),
			}},
			want: false,
		},
		"workload with unhealthy nodes": {
			levels: hostnameLevels,
			wl: &workload.Info{Obj: &kueue.Workload{Status: kueue.WorkloadStatus{
				UnhealthyNodes: []kueue.UnhealthyNode{{Name: "b0-r0-h0"}},
			}}},
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, required(monotonicityRackLabel)),
			}},
			want: false,
		},
		"workload with topology spreading": {
			levels: hostnameLevels,
			wl: &workload.Info{
				Obj:               &kueue.Workload{},
				TopologySpreading: map[utiltas.PodSetGroupKey]*utiltas.SpreadingSpec{"main": {}},
			},
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, required(monotonicityRackLabel)),
			}},
			want: false,
		},
		"replacement of a Workload slice": {
			levels: hostnameLevels,
			requests: WorkloadTASRequests{monotonicityFlavor: {
				func() TASPodSetRequests {
					request := monotonicityRequest(4, required(monotonicityRackLabel))
					request.PreviousAssignment = &kueue.TopologyAssignment{}
					return request
				}(),
			}},
			want: false,
		},
		"PodSet with a DRA delegation": {
			levels: hostnameLevels,
			requests: WorkloadTASRequests{monotonicityFlavor: {
				func() TASPodSetRequests {
					request := monotonicityRequest(4, required(monotonicityRackLabel))
					request.DRADelegation = &DRADelegation{}
					return request
				}(),
			}},
			want: false,
		},
		"topology without a hostname level": {
			levels: rackLevels,
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, required(monotonicityRackLabel)),
			}},
			want: false,
		},
		"topology without a hostname level, with TASNodeFeasibilityForAllLevels disabled": {
			levels:       rackLevels,
			featureGates: map[featuregate.Feature]bool{features.TASNodeFeasibilityForAllLevels: false},
			requests: WorkloadTASRequests{monotonicityFlavor: {
				monotonicityRequest(4, required(monotonicityRackLabel)),
			}},
			want: false,
		},
		"flavor missing from the snapshot": {
			levels: hostnameLevels,
			requests: WorkloadTASRequests{"other-flavor": {
				func() TASPodSetRequests {
					request := monotonicityRequest(4, required(monotonicityRackLabel))
					request.Flavor = "other-flavor"
					return request
				}(),
			}},
			want: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for gate, enabled := range tc.featureGates {
				features.SetFeatureGateDuringTest(t, gate, enabled)
			}
			flavorSnapshot, _ := monotonicitySnapshot(t, nodes, tc.levels)
			cq := &ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{monotonicityFlavor: flavorSnapshot},
			}

			got := cq.TopologyFitIsEvidentlyMonotonic(tc.wl, tc.requests, nil)

			if got != tc.want {
				t.Errorf("TopologyFitIsEvidentlyMonotonic() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestFindTopologyAssignmentsForFlavor_SeveralPodSetsLoseFitOnRelease
// provides a concrete example of TAS fit _not_ being monotonic in free capacity.
// (That is: releasing more capacity may close existence of a fit).
func TestFindTopologyAssignmentsForFlavor_SeveralPodSetsLoseFitOnRelease(t *testing.T) {
	levels := []string{monotonicityBlockLabel, monotonicityRackLabel, corev1.LabelHostname}
	nodes := makeMonotonicityNodes([]monotonicityNode{
		{block: 0, rack: 0, host: 0, cpu: 4},
		{block: 0, rack: 1, host: 0, cpu: 2},
		{block: 0, rack: 1, host: 1, cpu: 3},
	})
	rackLevel := monotonicityRackLabel
	small := monotonicityRequest(2, &kueue.PodSetTopologyRequest{Required: &rackLevel})
	small.PodSet.Name = "small"
	large := monotonicityRequest(1, &kueue.PodSetTopologyRequest{Required: &rackLevel})
	large.PodSet.Name = "large"
	large.SinglePodRequests = resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 4000})
	requests := FlavorTASRequests{small, large}

	ctx, _ := utiltesting.ContextWithLog(t)
	flavorSnapshot, evaluator := monotonicitySnapshot(t, nodes, levels)
	fits := func() bool {
		return flavorSnapshot.FindTopologyAssignmentsForFlavor(ctx, requests, WithNodeFeasibilityEvaluator(evaluator)).Failure() == nil
	}
	cq := &ClusterQueueSnapshot{
		TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{monotonicityFlavor: flavorSnapshot},
	}
	if cq.TopologyFitIsEvidentlyMonotonic(nil, WorkloadTASRequests{monotonicityFlavor: requests}, nil) {
		t.Fatalf("TopologyFitIsEvidentlyMonotonic() = true, want false")
	}

	// With the 3-CPU node of the second rack fully used, that rack is the
	// tightest fit for the small PodSet, and the large one takes the first rack.
	occupied := resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 3000})
	flavorSnapshot.updateTASUsage("b0-r1-h1", occupied, add, 3)
	if !fits() {
		t.Fatalf("The PodSets are expected to fit while the node is used")
	}

	// Once that node is released, the first rack becomes the tightest fit for
	// the small PodSet, and no node is left with 4 free CPUs for the large one.
	flavorSnapshot.updateTASUsage("b0-r1-h1", occupied, subtract, 3)
	if fits() {
		t.Fatalf("The PodSets are expected not to fit once the node is released")
	}
}
