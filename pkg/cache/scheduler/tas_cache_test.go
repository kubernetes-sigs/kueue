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
	"maps"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schddra "sigs.k8s.io/kueue/pkg/cache/scheduler/dra"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

// PodSetTestCase defines a test case for a single podset in the consolidated test.
type PodSetTestCase struct {
	podSetName      string
	topologyRequest *kueue.PodSetTopologyRequest
	requests        map[corev1.ResourceName]int64

	count              int32
	resourceClaims     []corev1.PodResourceClaim
	draBackedRequests  map[corev1.ResourceName]int64
	containerRequests  corev1.ResourceList
	tolerations        []corev1.Toleration
	nodeSelector       map[string]string
	nodeAffinity       *corev1.NodeAffinity
	podSetUpdates      []*kueue.PodSetUpdate
	podSetGroupName    *string
	previousAssignment *kueue.TopologyAssignment
	wantAssignment     *tas.TopologyAssignment
	wantReason         string
}

func TestFindTopologyAssignments(t *testing.T) {
	const (
		tasDataCenterLabel = "cloud.com/datacenter"
		tasAIZoneLabel     = "cloud.com/aizone"
		tasBlockLabel      = "cloud.com/topology-block"
		tasRackLabel       = "cloud.com/topology-rack"
		tasSubBlockLabel   = "cloud.com/topology-subblock"
		tasSwitchLabel     = "cloud.com/topology-switch"
	)

	//      b1                   b2
	//   /      \             /      \
	//  r1       r2          r1       r2
	//  |      /  |  \       |         |
	//  x3    x5  x1  x6     x2       x4
	defaultNodes := []corev1.Node{
		*testingnode.MakeNode("b1-r1-x3").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x3").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r2-x5").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x5").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r2-x1").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r2-x6").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x6").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r2-x2").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x2").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r2-x4").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x4").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
				corev1.ResourcePods:   resource.MustParse("40"),
			}).
			Ready().
			Obj(),
	}
	// A rack whose two nodes differ only by an untolerated taint.
	taintedRackNodes := []corev1.Node{
		*testingnode.MakeNode("n-ok").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "n-ok").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("n-tainted").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "n-tainted").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Taints(corev1.Taint{
				Key:    "example.com/gpu",
				Value:  "present",
				Effect: corev1.TaintEffectNoSchedule,
			}).
			Obj(),
	}

	//nolint:dupword // suppress duplicate r1 word
	//       b1           b2
	//       |             |
	//       r1           r1
	//     /  |  \       /  \
	//   x3  x5  x1     x6  x2
	scatteredNodes := []corev1.Node{
		*testingnode.MakeNode("b1-r1-x3").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x3").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r1-x5").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x5").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r1-x1").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r1-x6").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x6").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r1-x2").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x2").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	//		b1                b2
	//	   /     \           /     \
	//	 r1      r2        r1      r2
	//	 |    /  |  \      |        |
	//	x3  x5  x1  x6    x2       x4
	multipodNodeset := []corev1.Node{*testingnode.MakeNode("b1-r1-x3").
		Label(tasBlockLabel, "b1").
		Label(tasRackLabel, "r1").
		Label(corev1.LabelHostname, "x3").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("10"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
			corev1.ResourcePods:   resource.MustParse("10"),
		}).
		Ready().
		Obj(),
		*testingnode.MakeNode("b1-r2-x5").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x5").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r2-x1").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r2-x6").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x6").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r1-x2").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x2").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r2-x4").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x4").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("20"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
				corev1.ResourcePods:   resource.MustParse("40"),
			}).
			Ready().
			Obj(),
	}

	defaultOneLevel := []string{
		corev1.LabelHostname,
	}
	defaultTwoLevels := []string{
		tasBlockLabel,
		tasRackLabel,
	}
	defaultThreeLevels := []string{
		tasBlockLabel,
		tasRackLabel,
		corev1.LabelHostname,
	}

	//           b1                    b2
	//       /        \             /      \
	//      r1         r2          r1       r2
	//     /  \      /   \        /   \    /   \
	//    x3   x5   x1    x6     x2   x4  x7    x4
	binaryTreesNodes := []corev1.Node{
		*testingnode.MakeNode("b1-r1-x3").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x3").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r1-x5").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x5").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r2-x1").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r2-x6").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x6").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r1-x2").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x2").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r1-x4").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x4").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r2-x7").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x7").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r2-x8").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x8").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	// Topology spreading scenarios need three sibling domains at the level a
	// rule applies to, and identically sized nodes, so that capacity-driven
	// ordering degenerates into a lexicographic tie-break (b1, then b2, then
	// b3) and any deviation is attributable to spreading alone.
	//
	//        b1              b2              b3
	//      /    \          /    \          /    \
	//     r1     r2       r1     r2       r1     r2
	//     |      |        |      |        |      |
	//     x1     x2       x3     x4       x5     x6
	makeSpreadingNode := func(block, rack, host, cpu string) corev1.Node {
		return *testingnode.MakeNode(fmt.Sprintf("%s-%s-%s", block, rack, host)).
			Label(tasBlockLabel, block).
			Label(tasRackLabel, rack).
			Label(corev1.LabelHostname, host).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(cpu),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj()
	}
	spreadingNodes := []corev1.Node{
		makeSpreadingNode("b1", "r1", "x1", "2"),
		makeSpreadingNode("b1", "r2", "x2", "2"),
		makeSpreadingNode("b2", "r1", "x3", "2"),
		makeSpreadingNode("b2", "r2", "x4", "2"),
		makeSpreadingNode("b3", "r1", "x5", "2"),
		makeSpreadingNode("b3", "r2", "x6", "2"),
	}
	// Same topology, but b1 holds exactly one 1 CPU pod per node and the
	// other blocks hold two, so b1 is the tightest block that still fits a
	// 2-pod PodSet - the one BestFit prefers on capacity alone. It lets a
	// spreading rule and BestFit disagree, which identically sized nodes
	// cannot express.
	spreadingNodesB1Tightest := []corev1.Node{
		makeSpreadingNode("b1", "r1", "x1", "1"),
		makeSpreadingNode("b1", "r2", "x2", "1"),
		makeSpreadingNode("b2", "r1", "x3", "2"),
		makeSpreadingNode("b2", "r2", "x4", "2"),
		makeSpreadingNode("b3", "r1", "x5", "2"),
		makeSpreadingNode("b3", "r2", "x6", "2"),
	}
	// Same topology, but only b1's nodes can hold a 2 CPU pod, so b1 is the
	// only block a PodSet requesting 2 CPU per pod can be placed in.
	spreadingNodesOnlyB1Fits := []corev1.Node{
		makeSpreadingNode("b1", "r1", "x1", "2"),
		makeSpreadingNode("b1", "r2", "x2", "2"),
		makeSpreadingNode("b2", "r1", "x3", "1"),
		makeSpreadingNode("b2", "r2", "x4", "1"),
		makeSpreadingNode("b3", "r1", "x5", "1"),
		makeSpreadingNode("b3", "r2", "x6", "1"),
	}

	// x1 and x2 failed in r1; x5 survives there. A replacement must use r1/x3, not r2/x4.
	partialFailureNodes := []corev1.Node{
		*testingnode.MakeNode("x5").
			Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x5").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
			Ready().Obj(),
		*testingnode.MakeNode("x4").
			Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
			Ready().Obj(),
	}
	partialFailureWorkload := utiltestingapi.MakeWorkload("test-wl", "test-ns").
		Admission(utiltestingapi.MakeAdmission("test-cq", "main").
			PodSets(utiltestingapi.MakePodSetAssignment("main").
				Count(3).
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x2"}}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x5"}}).
					Obj()).
				Obj()).
			Obj()).
		UnhealthyNodes("x1", "x2")
	partialFailurePods := []corev1.Pod{
		*testingpod.MakePod("survivor-pod", "test-ns").NodeName("x5").Request(corev1.ResourceCPU, "1").Obj(),
	}

	// x1 failed and x2 is cordoned, so both are missing from the snapshot, but only x1 is recorded as unhealthy.
	// x2 is merged by its hostname alone, so it sorts after x3 and x4.
	cordonedNodeReplacementNodes := []corev1.Node{
		*testingnode.MakeNode("x1").
			Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
			NotReady().Obj(),
		*testingnode.MakeNode("x2").
			Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
			Taints(corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}).
			Ready().Unschedulable().Obj(),
		*testingnode.MakeNode("x3").
			Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x3").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
			Ready().Obj(),
		*testingnode.MakeNode("x4").
			Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x4").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
			Ready().Obj(),
	}
	cordonedNodeReplacementWorkload := utiltestingapi.MakeWorkload("test-wl", "test-ns").
		Admission(utiltestingapi.MakeAdmission("test-cq", "main").
			PodSets(utiltestingapi.MakePodSetAssignment("main").
				Count(3).
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x2"}}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x3"}}).
					Obj()).
				Obj()).
			Obj()).
		UnhealthyNodes("x1")
	cordonedNodeReplacementPods := []corev1.Pod{
		*testingpod.MakePod("pod-x2", "test-ns").NodeName("x2").Request(corev1.ResourceCPU, "1").Obj(),
		*testingpod.MakePod("pod-x3", "test-ns").NodeName("x3").Request(corev1.ResourceCPU, "1").Obj(),
	}

	// Multi pod-set fixtures: podset-a runs on node-1..3 (r1), podset-b on
	// node-4..5 (r2). node-1 and node-4 failed, so only the healthy nodes are
	// listed; node-6 is the only free one.
	multiPodSetNodes := []corev1.Node{
		*testingnode.MakeNode("node-2").
			Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "node-2").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
			Ready().Obj(),
		*testingnode.MakeNode("node-3").
			Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "node-3").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
			Ready().Obj(),
		*testingnode.MakeNode("node-5").
			Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "node-5").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
			Ready().Obj(),
		*testingnode.MakeNode("node-6").
			Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "node-6").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
			Ready().Obj(),
	}
	// Running pods fill node-2, node-3 and node-5.
	multiPodSetPods := []corev1.Pod{
		*testingpod.MakePod("podset-a-1", "test-ns").NodeName("node-2").Request(corev1.ResourceCPU, "1").Obj(),
		*testingpod.MakePod("podset-a-2", "test-ns").NodeName("node-3").Request(corev1.ResourceCPU, "1").Obj(),
		*testingpod.MakePod("podset-b-1", "test-ns").NodeName("node-5").Request(corev1.ResourceCPU, "1").Obj(),
	}
	multiPodSetWorkload := utiltestingapi.MakeWorkload("test-wl", "test-ns").
		Admission(utiltestingapi.MakeAdmission("test-cq").
			PodSets(
				utiltestingapi.MakePodSetAssignment("podset-a").
					Count(3).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
						Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-1"}}).
						Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-2"}}).
						Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-3"}}).
						Obj()).
					Obj(),
				utiltestingapi.MakePodSetAssignment("podset-b").
					Count(2).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
						Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-4"}}).
						Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-5"}}).
						Obj()).
					Obj(),
			).
			Obj())

	cases := map[string]struct {
		featureGates           map[featuregate.Feature]bool
		nodes                  []corev1.Node
		pods                   []corev1.Pod
		levels                 []string
		nodeLabels             map[string]string
		aggregatedDomainUsages map[tas.TopologyDomainID]resources.Requests
		priorFlavorUsage       []workload.TopologyDomainRequests
		priorOwnUsage          []workload.TopologyDomainRequests
		workload               *kueue.Workload
		// spreadingRules are the topology spreading rules of the Workload
		// being placed, per PodSet group key. Build the keys with
		// spreadKeyForGroupName or spreadKeyForPodSetName rather than writing
		// the key format out by hand.
		spreadingRules map[tas.PodSetGroupKey][]tas.SpreadingRule
		// spreadCounts is how many Workloads matching the spreading selector
		// already occupy each topology domain, per PodSet group key. The empty
		// domain ID holds the total number of matching Workloads. Computing it
		// is covered by TestTopologySpreadCounts.
		spreadCounts PodSetGroupNameToTreeCount
		// draObjects are the DeviceClasses, ResourceClaimTemplates and ResourceSlices
		// the per-node device check reads. Setting them puts a DRAChecker in front of
		// the simulator snapshot, the way main.go does under KueueDRADeviceFeasibility.
		draObjects []client.Object
		podSets    []PodSetTestCase
	}{
		"hostname required; enough total capacity but no single host fits": {
			nodes: []corev1.Node{
				*defaultNodes[0].DeepCopy(),
				*defaultNodes[1].DeepCopy(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(corev1.LabelHostname)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantReason: `topology "default" allows to fit only 1 out of 2 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain`,
			}},
		},
		// group-z is split around group-a in the request list. The block holds
		// two CPUs, and group-z's two PodSets take one each. First-seen order
		// places that group before group-a, so group-a finds no CPU left.
		// Placing group-a first admits group-a and rejects group-z. Placing
		// each PodSet on its own admits group-a and only the first member of
		// group-z.
		"interleaved PodSet groups are placed in first-seen order": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName:      "z-first",
					podSetGroupName: new("group-z"),
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x2"}}},
					},
				},
				{
					podSetName:      "a",
					podSetGroupName: new("group-a"),
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           1,
					wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain` +
						`. Total nodes: 2; excluded: resource "cpu": 2`,
				},
				{
					podSetName:      "z-second",
					podSetGroupName: new("group-z"),
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x1"}}},
					},
				},
			},
		},
		"node replacement skipped for single-Pod-owned workload; gate on": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().
					Obj(),
			},
			levels: []string{corev1.LabelHostname},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "owner-0", "uid-0").
				Admission(utiltestingapi.MakeAdmission("cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(corev1.LabelHostname)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           1,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x1"}}},
				},
			}},
		},
		"node replaced for Job-owned workload; gate on": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().
					Obj(),
			},
			levels: []string{corev1.LabelHostname},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				OwnerReference(schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, "owner-0", "uid-0").
				Admission(utiltestingapi.MakeAdmission("cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(corev1.LabelHostname)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           1,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x2"}}},
				},
			}},
		},
		"marked workload without admission gets fresh placement": {
			// Marks without an admission describe no reservation; placement must not be skipped.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().
					Obj(),
			},
			levels: []string{corev1.LabelHostname},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				UnhealthyNodes("x1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(corev1.LabelHostname)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           1,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x2"}}},
				},
			}},
		},
		"marked workload without admission fails with a reason when there is no room": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().
					Obj(),
			},
			levels: []string{corev1.LabelHostname},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				UnhealthyNodes("x1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(corev1.LabelHostname)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantReason: `topology "default" allows to fit only 1 out of 2 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain`,
			}},
		},
		"node replaced for pod-group workload with two Pod owners; gate on": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().
					Obj(),
			},
			levels: []string{corev1.LabelHostname},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "owner-0", "uid-0").
				OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "owner-1", "uid-1").
				Admission(utiltestingapi.MakeAdmission("cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(corev1.LabelHostname)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           1,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x2"}}},
				},
			}},
		},
		"node replaced for size-1 pod-group workload (is-group-workload annotation); gate on": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().
					Obj(),
			},
			levels: []string{corev1.LabelHostname},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "owner-0", "uid-0").
				Annotations(map[string]string{podconstants.IsGroupWorkloadAnnotationKey: podconstants.IsGroupWorkloadAnnotationValue}).
				Admission(utiltestingapi.MakeAdmission("cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(corev1.LabelHostname)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           1,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x2"}}},
				},
			}},
		},
		"node replaced for single-Pod-owned workload; gate off": {
			featureGates: map[featuregate.Feature]bool{features.SkipReassignmentForPodOwnedWorkloads: false},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().
					Obj(),
			},
			levels: []string{corev1.LabelHostname},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "owner-0", "uid-0").
				Admission(utiltestingapi.MakeAdmission("cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(corev1.LabelHostname)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           1,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x2"}}},
				},
			}},
		},
		"grouped leader and workers; the leader's own nodeSelector matches no node": {
			// The workers fit on either node. The leader asks for a label no node
			// carries, so no domain is leader-capable and the group cannot be placed.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           1,
					nodeSelector:    map[string]string{"accelerator": "true"},
					wantReason: `topology "default" allows to fit only 10 out of 2 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           2,
					wantReason: `topology "default" allows to fit only 10 out of 2 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
				},
			},
		},
		"grouped leader and workers; the leader's own required affinity matches no node": {
			// As above, but the leader states its requirement as node affinity
			// rather than a nodeSelector. Both reach the same node filters.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           1,
					nodeAffinity: &corev1.NodeAffinity{
						RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{{
								MatchExpressions: []corev1.NodeSelectorRequirement{{
									Key:      "accelerator",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"true"},
								}},
							}},
						},
					},
					wantReason: `topology "default" allows to fit only 10 out of 2 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           2,
					wantReason: `topology "default" allows to fit only 10 out of 2 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
				},
			},
		},
		"grouped leader and workers; the leader does not tolerate a taint the workers tolerate": {
			// Every node carries the taint. The workers tolerate it, the leader
			// does not, so no domain is leader-capable and the group is rejected.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().
					Taints(corev1.Taint{Key: "example.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}).
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().
					Taints(corev1.Taint{Key: "example.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}).
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantReason: `topology "default" allows to fit only 10 out of 2 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           2,
					tolerations: []corev1.Toleration{{
						Key:      "example.com/gpu",
						Operator: corev1.TolerationOpExists,
						Effect:   corev1.TaintEffectNoSchedule,
					}},
					wantReason: `topology "default" allows to fit only 10 out of 2 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
				},
			},
		},
		"grouped leader and workers; the leader's own nodeSelector is ignored with the gate off": {
			// Same shape as above. With TASLeaderPodSetFeasibility off the leader's
			// own filters are not consulted, so the group is placed as before.
			featureGates: map[featuregate.Feature]bool{features.TASLeaderPodSetFeasibility: false},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           1,
					nodeSelector:    map[string]string{"accelerator": "true"},
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x1"}}},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           2,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x1"}}},
					},
				},
			},
		},
		"grouped leader and workers; the leader and the workers need different nodes of the same rack": {
			// The topology stops at the rack, so the assignment names the rack and the
			// kube-scheduler picks the node inside it. The workers fit only on the GPU
			// node and the leader only on the CPU node, and both are in rack r1.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-gpu").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "gpu").
					Label("pool", "gpu").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-cpu").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "cpu").
					Label("pool", "cpu").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasRackLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           1,
					nodeSelector:    map[string]string{"pool": "cpu"},
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultTwoLevels,
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"b1", "r1"}}},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasRackLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           2,
					nodeSelector:    map[string]string{"pool": "gpu"},
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultTwoLevels,
						Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"b1", "r1"}}},
					},
				},
			},
		},
		"grouped leader and workers; with the hostname level each of them gets its own node": {
			// The same group with the hostname level declared: the assignment names the
			// nodes, the leader the CPU one and the workers the GPU one.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-gpu").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "gpu").
					Label("pool", "gpu").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-cpu").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "cpu").
					Label("pool", "cpu").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           1,
					nodeSelector:    map[string]string{"pool": "cpu"},
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"cpu"}}},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           2,
					nodeSelector:    map[string]string{"pool": "gpu"},
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"gpu"}}},
					},
				},
			},
		},
		"grouped with leader and sliced workers; hostname level slicing with lower leader requirement": {
			// Leader requests 1 CPU.
			// Workers request 2 CPU, sliceSize 2, sliceRequiredTopology hostname.
			// Each node has 5 CPU.
			// 1 leader + 2 workers = 1 + 2*2 = 5 CPU (fits on a node).
			// 3 workers = 6 CPU (does not fit on a node).
			// Total: 1 leader and 4 workers.
			// Result: leader on x1 (1 pod), workers on x1 (2 pods) and x2 (2 pods).
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(tasBlockLabel),
						PodSetSliceSize:             new(int32(2)),
						PodSetSliceRequiredTopology: new(string(corev1.LabelHostname)),
						PodSetGroupName:             new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000},
					podSetGroupName: new("sameGroup"),
					count:           4,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
							{Count: 2, Values: []string{"x2"}},
						},
					},
				},
			},
		},
		"grouped with leader and sliced workers; multi-layer slicing constraints on workers": {
			// Topology: block (b1) -> rack (r1, r2) -> hostname (x1, x2, x3, x4)
			// Nodes: x1, x2 on r1; x3, x4 on r2. Each node has 5 CPU.
			// Leader requests: 1 CPU (1 pod).
			// Workers request: 2 CPU per pod, 8 pods total.
			// Multi-layer constraints on workers:
			//   - rack level: size 4
			//   - hostname level: size 2
			// Both leader and workers share PodSetGroupName "sameGroup", requiring block b1.
			// Result:
			//   - Leader: 1 pod on x1
			//   - Workers: 2 pods on x1, 2 on x2 (satisfying rack r1 constraint of 4)
			//              2 pods on x3, 2 on x4 (satisfying rack r2 constraint of 4)
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:        new(tasBlockLabel),
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
						PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
							{Topology: tasRackLabel, Size: 4},
							{Topology: corev1.LabelHostname, Size: 2},
						},
						PodSetGroupName: new("sameGroup"),
					},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000},
					podSetGroupName: new("sameGroup"),
					count:           8,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
							{Count: 2, Values: []string{"x2"}},
							{Count: 2, Values: []string{"x3"}},
							{Count: 2, Values: []string{"x4"}},
						},
					},
				},
			},
		},
		"grouped with leader and sliced workers; replace unhealthy node with sliced workers": {
			//         b1
			//     /        \
			//    r1        r2
			//  / | \      /  \
			// x1 x2 x3   x4  x5
			//    ^(NotReady)
			// Leader on x1 (1 pod, 1 CPU).
			// Workers on x1 (2 pods, 2 CPU each) and x2 (2 pods, 2 CPU each).
			// Slicing at hostname level: sliceSize 2, sliceRequiredTopology hostname.
			// Node capacity: 5 CPU.
			// 1 leader + 2 workers = 5 CPU (fits on x1).
			// 3 workers = 6 CPU (does not fit on any node).
			// x2 becomes NotReady. Missing 2 worker pods (1 slice of size 2).
			// x1 has 500m CPU left (< 2000m request, cannot fit replacement).
			// x3 has 5 CPU (can fit 2 workers together on hostname).
			// x4 has 2 CPU, x5 has 2 CPU (each can only fit 1 worker, cannot fit a slice of 2).
			// Replacement must place both workers together on x3 to satisfy hostname-level slicing.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Admission(utiltestingapi.MakeAdmission("cq", "leader", "workers").
					PodSets(
						utiltestingapi.MakePodSetAssignment("leader").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("workers").
							Count(4).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x1"}}).
								Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x2"}}).
								Obj()).
							Obj(),
					).
					Obj()).
				UnhealthyNodes("x2").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "workers",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceSize:             new(int32(2)),
					PodSetSliceRequiredTopology: new(string(corev1.LabelHostname)),
					PodSetGroupName:             new("sameGroup"),
				},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000},
				podSetGroupName: new("sameGroup"),
				count:           4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 2, Values: []string{"x1"}},
						{Count: 2, Values: []string{"x3"}},
					},
				},
			}},
		},
		"minimize the number of used racks before optimizing the number of nodes; BestFit": {
			// Solution by optimizing the number of racks then nodes: [r3]: [x1,x6,x2,x4]
			// Solution by optimizing the number of nodes: [r1,r2]: [x3,x5]
			//
			//       b1
			//   /   |    \
			//  r1   r2   r3
			//  |     |    |   \   \     \
			// x3:2,x5:2,x1:1,x6:1,x2:1,x4:1
			//
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x6").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x2",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x4",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x6",
							},
						},
					},
				},
			}},
		},
		"choose the node that can accommodate all Pods": {
			//        b1
			//         |
			//        r1
			//    /    |    \
			// x3:2, x5:1, x1:1
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 2,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 2,
							Values: []string{
								"x3",
							},
						},
					},
				},
			}},
		},
		"no annotation; implied default to unconstrained; 6 pods fit into hosts scattered across the whole datacenter even they could fit into single rack; LeastFreeCapacity": {
			nodes:  scatteredNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x3"}},
						{Count: 1, Values: []string{"x5"}},
						{Count: 1, Values: []string{"x2"}},
						{Count: 2, Values: []string{"x6"}},
					},
				},
			}},
		},
		"a PodSet's DRA-backed extended resources are only satisfied by the node publishing the device": {
			// kube-scheduler creates the ResourceClaim for an extended resource after
			// Kueue admits, so the PodSet names no claim and the device check has to
			// derive one. Both hosts fit the CPU request and x1 sorts first, so an
			// assignment landing on x2 can only come from that check.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					Obj(),
				testingdra.MakeResourceSlice("x2-gpus", "gpu.example.com").
					NodeName("x2").
					Pool("x2-pool", 1, 1).
					Device("gpu-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:             1,
				containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
		},
		"a node advertising a DRA-backed extended resource counts it against its own capacity": {
			// x1 publishes one device through a device plugin, x2 through a DeviceClass.
			// x1 must take only the one Pod its allocatable covers, so the second goes to
			// x2. Without counting the resource on x1 it looks able to hold both.
			featureGates: map[featuregate.Feature]bool{features.KueueDRADeviceFeasibility: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					Obj(),
				testingdra.MakeResourceSlice("x2-gpus", "gpu.example.com").
					NodeName("x2").
					Pool("x2-pool", 1, 1).
					Device("gpu-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
				count:             2,
				containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
		},
		"a node publishing one of two DRA-backed extended resources takes the other from devices": {
			// Each node publishes one NIC through a device plugin and two GPUs through DRA.
			// The device check must look for GPUs only, and the NIC must count against the
			// node's allocatable, so each node holds one Pod.
			featureGates: map[featuregate.Feature]bool{features.KueueDRADeviceFeasibility: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/nic":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/nic":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					CELSelector(`device.driver == "gpu.example.com"`).
					Obj(),
				testingdra.MakeDeviceClass("nic.example.com").
					ExtendedResourceName("example.com/nic").
					CELSelector(`device.driver == "nic.example.com"`).
					Obj(),
				testingdra.MakeResourceSlice("x1-gpus", "gpu.example.com").
					NodeName("x1").
					Pool("x1-pool", 1, 1).
					Device("gpu-0").
					Device("gpu-1").
					Obj(),
				testingdra.MakeResourceSlice("x2-gpus", "gpu.example.com").
					NodeName("x2").
					Pool("x2-pool", 1, 1).
					Device("gpu-0").
					Device("gpu-1").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1, "example.com/nic": 1},
				count:             2,
				containerRequests: corev1.ResourceList{
					"example.com/gpu": resource.MustParse("1"),
					"example.com/nic": resource.MustParse("1"),
				},
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
		},
		"a leader counts a DRA-backed extended resource on a node advertising it": {
			// Each node publishes one device, so a node holds the leader or a worker but
			// not both. Without counting it for the leader, x1 looks able to take both.
			featureGates: map[featuregate.Feature]bool{features.KueueDRADeviceFeasibility: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained:   new(true),
						PodSetGroupName: new("sameGroup"),
					},
					requests:          map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					podSetGroupName:   new("sameGroup"),
					count:             1,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x2"}}},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained:   new(true),
						PodSetGroupName: new("sameGroup"),
					},
					requests:          map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					podSetGroupName:   new("sameGroup"),
					count:             1,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x1"}}},
					},
				},
			},
		},
		"a node advertising a DRA-backed extended resource itself passes the device check": {
			// x1 publishes the resource through a device plugin and x2 through a
			// DeviceClass. x1 has no ResourceSlice, so it only survives the device check
			// because it supplies the resource from its own allocatable. x1 sorts first.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					Obj(),
				testingdra.MakeResourceSlice("x2-gpus", "gpu.example.com").
					NodeName("x2").
					Pool("x2-pool", 1, 1).
					Device("gpu-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:             1,
				containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
					},
				},
			}},
		},
		"a second PodSet sees the device the first one took on a node advertising it": {
			// Each node publishes one device through a device plugin and x1 sorts first.
			// The first PodSet takes x1's device, so the second has to go to x2. Without
			// recording the device as used, x1 still looks free to the second.
			featureGates: map[featuregate.Feature]bool{features.KueueDRADeviceFeasibility: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{
				{
					podSetName: "first",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:             1,
					containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "second",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:             1,
					containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					},
				},
			},
		},
		"a second PodSet does not fit on a node whose only device the first one took": {
			// x1 is the only node and publishes one device through a device plugin, so
			// the second PodSet is rejected only if the device the first took is recorded.
			featureGates: map[featuregate.Feature]bool{features.KueueDRADeviceFeasibility: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{
				{
					podSetName: "first",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:             1,
					containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "second",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:             1,
					containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					wantReason:        `topology "default" doesn't allow to fit any of 1 pod(s). Total nodes: 1; excluded: resource "example.com/gpu": 1`,
				},
			},
		},
		"a second PodSet sees the device the first one took on a node advertising it, with a rack as the lowest level": {
			// The topology stops at the rack, so the node a Pod lands on is only known
			// within the cycle. Each rack has one node publishing one device and r1 sorts
			// first, so the second PodSet has to go to r2.
			featureGates: map[featuregate.Feature]bool{features.KueueDRADeviceFeasibility: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultTwoLevels,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{
				{
					podSetName: "first",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:             1,
					containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultTwoLevels,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"b1", "r1"}},
						},
					},
				},
				{
					podSetName: "second",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:             1,
					containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultTwoLevels,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"b1", "r2"}},
						},
					},
				},
			},
		},
		"elastic workload scale up: counts the device a previous Pod took on a node advertising it": {
			// Each node publishes one device through a device plugin. The previous Pod
			// holds x1's, so the added one has to go to x2.
			featureGates: map[featuregate.Feature]bool{
				features.KueueDRADeviceFeasibility:           true,
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					Obj(),
			},
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
				count:             2,
				containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
				previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
					},
				}),
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
		},
		"node replacement counts the device a replaced PodSet took on a node advertising it": {
			// x1 failed while running one Pod of each PodSet. Each healthy node publishes
			// one device through a device plugin, so once the first replacement takes x2's,
			// the second has to go to x3.
			featureGates: map[featuregate.Feature]bool{features.KueueDRADeviceFeasibility: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("2"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Admission(utiltestingapi.MakeAdmission("cq", "first", "second").
					PodSets(
						utiltestingapi.MakePodSetAssignment("first").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
								Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("second").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
								Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
								Obj()).
							Obj(),
					).
					Obj()).
				UnhealthyNodes("x1").
				Obj(),
			podSets: []PodSetTestCase{
				{
					podSetName: "first",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:             1,
					containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					},
				},
				{
					podSetName: "second",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:             1,
					containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x3"}},
						},
					},
				},
			},
		},
		"a PodSet's ResourceClaims are only satisfied by the node publishing the device": {
			// Both hosts fit the CPU request and x1 sorts first, so an assignment
			// landing on x2 can only come from the per-node device check.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").Obj(),
				utiltesting.MakeResourceClaimTemplate("gpu-claim", "ns").
					DeviceRequest("gpu", "gpu.example.com", 1).
					Obj(),
				testingdra.MakeResourceSlice("x2-gpus", "gpu.example.com").
					NodeName("x2").
					Pool("x2-pool", 1, 1).
					Device("gpu-0").
					Obj(),
			},
			// The claim templates are namespaced and the PodSet template is not, so
			// the namespace has to come from the Workload.
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				resourceClaims: []corev1.PodResourceClaim{
					{Name: "gpu", ResourceClaimTemplateName: new("gpu-claim")},
				},
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
		},
		"unconstrained; 6 pods fit into hosts scattered across the whole datacenter even they could fit into single rack; LeastFreeCapacity": {
			nodes:  scatteredNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x3"}},
						{Count: 1, Values: []string{"x5"}},
						{Count: 1, Values: []string{"x2"}},
						{Count: 2, Values: []string{"x6"}},
					},
				},
			}},
		},
		"unconstrained; a single pod fits into each host; LeastFreeCapacity": {
			nodes:  defaultNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x2",
							},
						},
					},
				},
			}},
		},
		"block required; 4 pods fit into one host each; BestFit": {
			nodes:  binaryTreesNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x3",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x5",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x6",
							},
						},
					},
				},
			}},
		},
		"host required; single Pod fits in the host; BestFit": {
			nodes:  defaultNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x2",
							},
						},
					},
				},
			}},
		},
		"host preferred; single Pod fits in the host; BestFit": {
			nodes:  defaultNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x2",
							},
						},
					},
				},
			}},
		},
		"rack required; single Pod fits in a rack; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"b2",
								"r1",
							},
						},
					},
				},
			}},
		},
		"rack required; multiple Pods fit in a rack; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 3,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 3,
							Values: []string{
								"b1",
								"r2",
							},
						},
					},
				},
			}},
		},
		"block preferred; Pods fit in 2 blocks; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1").
					Label(tasBlockLabel, "b1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2").
					Label(tasBlockLabel, "b2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b3").
					Label(tasBlockLabel, "b3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("40"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel},
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 5,
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{tasBlockLabel},
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"b2",
							},
						},
						{
							Count: 4,
							Values: []string{
								"b3",
							},
						},
					},
				},
			}},
		},
		"rack required; multiple Pods fit in some racks; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 2,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 2,
							Values: []string{
								"b2",
								"r2",
							},
						},
					},
				},
			}},
		},
		"rack required; too many pods to fit in any rack; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantReason: `topology "default" allows to fit only 3 out of 4 pod(s)` +
					`; all pods must fit in a single "cloud.com/topology-rack" topology domain`,
			}},
		},
		"block required; single Pod fits in a block and a single rack; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{
						tasBlockLabel,
						tasRackLabel,
					},
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"b2",
								"r1",
							},
						},
					},
				},
			}},
		},
		"block required; single Pod fits in a block spread across two racks; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{
						tasBlockLabel,
						tasRackLabel,
					},
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"b1",
								"r1",
							},
						},
						{
							Count: 3,
							Values: []string{
								"b1",
								"r2",
							},
						},
					},
				},
			}},
		},
		"block required; Pods fit in a block spread across two racks; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"b1",
								"r1",
							},
						},
						{
							Count: 3,
							Values: []string{
								"b1",
								"r2",
							},
						},
					},
				},
			}},
		},
		"block required; single Pod which cannot be split; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 4000,
				},
				count: 1,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "cloud.com/topology-block" topology domain` +
					`. Total nodes: 6; excluded: resource "cpu": 6`,
			}},
		},
		"hostname required on a topology which does not declare it; per-node feasibility": {
			// The injected level is internal. It must not turn
			// podset-required-topology: kubernetes.io/hostname into a valid
			// request on a Topology which never declared the level.
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      1,
				wantReason: "no requested topology level: kubernetes.io/hostname",
			}},
		},
		"podSetUpdate conflicts with the PodSet's own nodeSelector": {
			// podSetInfo merges each PodSetUpdate into the PodSet before the node
			// filters are built. A key present on both with a different value is a
			// conflict, and the PodSet cannot be placed.
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				podSetName: "worker",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:        1,
				nodeSelector: map[string]string{"example.com/pool": "a"},
				podSetUpdates: []*kueue.PodSetUpdate{{
					NodeSelector: map[string]string{"example.com/pool": "b"},
				}},
				wantReason: `invalid podSetUpdate for PodSet worker, error: invalid admission check PodSetUpdate: conflict for nodeSelector: conflict for key=example.com/pool, value1=a, value2=b`,
			}},
		},
		"rack required; untolerated taint inside the rack; feature gate off": {
			// The rack is the leaf, so its nodes' taints are never consulted and
			// both Pods are admitted. One of them cannot then be scheduled.
			featureGates: map[featuregate.Feature]bool{features.TASNodeFeasibilityForAllLevels: false},
			nodes:        taintedRackNodes,
			levels:       defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 2,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  2,
							Values: []string{"b1", "r1"},
						},
					},
				},
			}},
		},
		"rack required; untolerated taint inside the rack; per-node feasibility": {
			nodes:  taintedRackNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 2,
				wantReason: `topology "default" allows to fit only 1 out of 2 pod(s)` +
					`; all pods must fit in a single "cloud.com/topology-rack" topology domain` +
					`. Total nodes: 2; excluded: taint "example.com/gpu=present:NoSchedule": 1`,
			}},
		},
		"rack required; Pod fits in the rack's aggregated capacity but on no single node; feature gate off": {
			// Without per-node feasibility the rack's 3 CPU aggregate admits the
			// Pod, which is the behaviour every release so far has shipped.
			featureGates: map[featuregate.Feature]bool{features.TASNodeFeasibilityForAllLevels: false},
			nodes:        defaultNodes,
			levels:       defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 2500,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  1,
							Values: []string{"b1", "r2"},
						},
					},
				},
			}},
		},
		"rack required; Pod fits in the rack's aggregated capacity but on no single node; BestFit": {
			// Rack b1/r2 aggregates 3 CPU, but the largest node has 2 CPU.
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 2500,
				},
				count: 1,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "cloud.com/topology-rack" topology domain` +
					`. Total nodes: 6; excluded: resource "cpu": 6`,
			}},
		},
		"unconstrained; all nodes needed; non-hostname lowest level; LeastFreeCapacity": {
			// The assignment must be published at the user-specified levels
			// with per-rack counts summed over the underlying nodes.
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 7,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  1,
							Values: []string{"b1", "r1"},
						},
						{
							Count:  3,
							Values: []string{"b1", "r2"},
						},
						{
							Count:  1,
							Values: []string{"b2", "r1"},
						},
						{
							Count:  2,
							Values: []string{"b2", "r2"},
						},
					},
				},
			}},
		},
		"rack required; usage recorded on a rack bounds the rack, not its nodes; BestFit": {
			// Which node inside b1/r2 holds the 1 CPU is unknown, so the usage
			// bounds the rack: 3 CPU total less 1 CPU used fits both Pods. The
			// nodes themselves stay at 1 CPU each, so each can hold one Pod.
			// b2/r2 is bounded the other way: x4 has 2 CPU allocatable, but
			// only 0.5 CPU of the rack is left, so it takes no Pod at all.
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			priorOwnUsage: []workload.TopologyDomainRequests{
				{
					Values:            []string{"b1", "r2"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
					Count:             1,
				},
				{
					Values:            []string{"b2", "r2"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1500}),
					Count:             1,
				},
			},
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 2,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  2,
							Values: []string{"b1", "r2"},
						},
					},
				},
			}},
		},
		"block required; too many Pods to fit requested; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 5,
				wantReason: `topology "default" allows to fit only 4 out of 5 pod(s)` +
					`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
			}},
		},
		"rack required; single Pod requiring memory; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceMemory: 1024,
				},
				count: 4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 4,
							Values: []string{
								"b1",
								"r1",
							},
						},
					},
				},
			}},
		},
		"rack preferred; but only block can accommodate the workload; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"b1",
								"r1",
							},
						},
						{
							Count: 3,
							Values: []string{
								"b1",
								"r2",
							},
						},
					},
				},
			}},
		},
		"rack preferred; but only multiple blocks can accommodate the workload; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"b1",
								"r1",
							},
						},
						{
							Count: 3,
							Values: []string{
								"b1",
								"r2",
							},
						},
						{
							Count: 2,
							Values: []string{
								"b2",
								"r2",
							},
						},
					},
				},
			}},
		},
		"block preferred; but only multiple blocks can accommodate the workload; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultTwoLevels,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"b1",
								"r1",
							},
						},
						{
							Count: 3,
							Values: []string{
								"b1",
								"r2",
							},
						},
						{
							Count: 2,
							Values: []string{
								"b2",
								"r2",
							},
						},
					},
				},
			}},
		},
		"block preferred; but the workload cannot be accommodate in entire topology; BestFit": {
			nodes:  defaultNodes,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      10,
				wantReason: `topology "default" allows to fit only 7 out of 10 pod(s)`,
			}},
		},
		"only nodes with matching labels are considered; no matching node; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      1,
				wantReason: "no topology domains at level: kubernetes.io/hostname",
			}},
			nodeLabels: map[string]string{
				"zone": "zone-b",
			},
		},
		"only nodes with matching labels are considered; matching node is found; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x3",
							},
						},
					},
				},
			}},
			nodeLabels: map[string]string{
				"zone": "zone-a",
			},
		},
		"only nodes with matching levels are considered; no host label on node; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					// the node doesn't have the 'kubernetes.io/hostname' required by topology
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      1,
				wantReason: "no topology domains at level: cloud.com/topology-rack",
			}},
		},
		"don't consider unscheduled Pods when computing capacity; BestFit": {
			// the Pod is not scheduled (no NodeName set, so is not blocking capacity)
			nodes: []corev1.Node{
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("test-unscheduled", "test-ns").
					Request(corev1.ResourceCPU, "600m").
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 600,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x3",
							},
						},
					},
				},
			}},
		},
		"don't consider terminal pods when computing the capacity; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("test-failed", "test-ns").NodeName("x3").
					Request(corev1.ResourceCPU, "600m").
					StatusPhase(corev1.PodFailed).
					Obj(),
				*testingpod.MakePod("test-succeeded", "test-ns").NodeName("x3").
					Request(corev1.ResourceCPU, "600m").
					StatusPhase(corev1.PodSucceeded).
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 600,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x3",
							},
						},
					},
				},
			}},
		},
		"include usage from pending scheduled non-TAS pods, blocked assignment; BestFit": {
			// there is not enough free capacity on the only node x3
			nodes: []corev1.Node{
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("test-pending", "test-ns").NodeName("x3").
					StatusPhase(corev1.PodPending).
					Request(corev1.ResourceCPU, "600m").
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 600,
				},
				count: 1,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain` +
					`. Total nodes: 1; excluded: resource "cpu": 1`,
			}},
		},
		"include usage from running non-TAS pods, blocked assignment; BestFit": {
			// there is not enough free capacity on the only node x3
			nodes: []corev1.Node{
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("test-running", "test-ns").NodeName("x3").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "600m").
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 600,
				},
				count: 1,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain` +
					`. Total nodes: 1; excluded: resource "cpu": 1`,
			}},
		},
		"node allocatable capacity completely used by non-TAS pod; empty remainingCapacity": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("running1", "test-ns").NodeName("x3").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 100},

				count: 1,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain` +
					`. Total nodes: 1; excluded: resource "cpu": 1`,
			}},
		},

		"include usage from non-TAS pods; pod usage": {
			// this test case ensures we are counting pods properly
			// when aggregating non-tas pod usage by node.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("running1", "test-ns").NodeName("x3").
					StatusPhase(corev1.PodRunning).
					Obj(),
				*testingpod.MakePod("running2", "test-ns").NodeName("x3").
					StatusPhase(corev1.PodRunning).
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 0,
				},
				count: 9,
				wantReason: `topology "default" allows to fit only 8 out of 9 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain`,
			}},
		},
		"include usage from running non-TAS pods, found free capacity on another node; BestFit": {
			// there is not enough free capacity on the node x3 as the
			// assignments lends on the free x5
			nodes: []corev1.Node{
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x5").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("test-pod", "test-ns").NodeName("x3").
					Request(corev1.ResourceCPU, "600m").
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 600,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x5",
							},
						},
					},
				},
			}},
		},
		"no assignment as node is not ready; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					NotReady().
					StatusConditions(corev1.NodeCondition{
						Type:   corev1.NodeNetworkUnavailable,
						Status: corev1.ConditionTrue,
					}).
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      1,
				wantReason: "no topology domains at level: kubernetes.io/hostname",
			}},
			nodeLabels: map[string]string{
				"zone": "zone-a",
			},
		},
		"no assignment as node is unschedulable; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Unschedulable().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      1,
				wantReason: "no topology domains at level: kubernetes.io/hostname",
			}},
			nodeLabels: map[string]string{
				"zone": "zone-a",
			},
		},
		"skip node which has untolerated taint; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x3").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Taints(corev1.Taint{
						Key:    "example.com/gpu",
						Value:  "present",
						Effect: corev1.TaintEffectNoSchedule,
					}).
					Obj(),
			},
			nodeLabels: map[string]string{
				"zone": "zone-a",
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain` +
					`. Total nodes: 1; excluded: taint "example.com/gpu=present:NoSchedule": 1`,
			}},
		},
		"detailed failure message with exclusion stats": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					Taints(corev1.Taint{
						Key:    "key",
						Value:  "value",
						Effect: corev1.TaintEffectNoSchedule,
					}).
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					Label("zone", "zone-b"). // Wrong zone
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					Label("zone", "zone-b"). // Wrong zone for nodeSelector
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x4").
					Label(corev1.LabelHostname, "x4").
					Label("zone", "zone-a"). // Correct zone but insufficient CPU
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("100m"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				nodeSelector: map[string]string{
					"zone": "zone-a",
				},
				count: 1,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain` +
					`. Total nodes: 4; excluded: nodeSelector: 2, resource "cpu": 1, taint "key=value:NoSchedule": 1`,
			}},
		},
		"resource exclusion picks most restrictive resource": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("dual-shortage").
					Label(corev1.LabelHostname, "dual-shortage").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:                     resource.MustParse("500m"),
						corev1.ResourcePods:                    resource.MustParse("10"),
						corev1.ResourceName("example.com/gpu"): resource.MustParse("0"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU:                     1000,
					corev1.ResourceName("example.com/gpu"): 1,
				},
				count: 1,
				// When both resources give count=0, alphabetical tie-breaking picks "cpu"
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain` +
					`. Total nodes: 1; excluded: resource "cpu": 1`,
			}},
		},
		"allow to schedule on node with tolerated taint; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x3").
					Taints(corev1.Taint{
						Key:    "example.com/gpu",
						Value:  "present",
						Effect: corev1.TaintEffectNoSchedule,
					}).
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x3",
							},
						},
					},
				},
				tolerations: []corev1.Toleration{
					{
						Key:      "example.com/gpu",
						Value:    "present",
						Operator: corev1.TolerationOpEqual,
					},
				},
			}},
			nodeLabels: map[string]string{
				"zone": "zone-a",
			},
		},
		"no assignment as node does not have enough allocatable pods (.status.allocatable['pods']); BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1000m"),
						corev1.ResourcePods: resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("test-running", "test-ns").
					NodeName("b1-r1-x3").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "300m").
					Obj(),
			},
			nodeLabels: map[string]string{
				"zone": "zone-a",
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 300,
				},
				count: 1,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain` +
					`. Total nodes: 1; excluded: resource "pods": 1`,
			}},
		},
		"multiple PodSets account assumed pod usage against allocatable pods; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "one",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count: 1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Values: []string{"x1"},
								Count:  1,
							},
						},
					},
				},
				{
					podSetName: "two",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count: 1,
					wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
						`; all pods must fit in a single "kubernetes.io/hostname" topology domain` +
						`. Total nodes: 1; excluded: resource "pods": 1`,
				},
			},
		},
		"skip node which doesn't match node selector, missing label; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x3").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			nodeLabels: map[string]string{
				"zone": "zone-a",
			},
			levels: defaultOneLevel,

			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 300,
				},
				count: 1,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain` +
					`. Total nodes: 1; excluded: nodeSelector: 1`,
				nodeSelector: map[string]string{
					"custom-label-1": "custom-value-1",
				},
			}},
		},
		"skip node which doesn't match node selector, label exists, value doesn't match; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x3").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x3").
					Label("custom-label-1", "value-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			nodeLabels: map[string]string{
				"zone": "zone-a",
			},
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 300,
				},
				count: 1,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "kubernetes.io/hostname" topology domain` +
					`. Total nodes: 1; excluded: nodeSelector: 1`,
				nodeSelector: map[string]string{
					"custom-label-1": "value-2",
				},
			}},
		},
		"allow to schedule on node which matches node; BestFit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x3").
					Label("custom-label-1", "value-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label("zone", "zone-a").
					Label(corev1.LabelHostname, "x5").
					Label("custom-label-1", "value-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			nodeLabels: map[string]string{
				"zone": "zone-a",
			},

			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x5",
							},
						},
					},
				},
				nodeSelector: map[string]string{
					"custom-label-1": "value-2",
				},
			}},
		},
		"block required for podset; host required for slices; BestFit": {
			//        b1
			//         |
			//        r1
			//    /    |    \
			// x3:3, x5:3, x1:3
			//
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					PodSetSliceSize:             new(int32(2)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 2,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 2,
							Values: []string{
								"x3",
							},
						},
						{
							Count: 2,
							Values: []string{
								"x5",
							},
						},
					},
				},
			}},
		},
		"block required for podset; host required for slices; prioritize more free slice capacity first and then tight fit; BestFit": {
			//           b1
			//            |
			//           r1
			//    /    /    \    \
			// x3:6  x5:5   x1:4  x6:2
			//
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("6"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x6").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					PodSetSliceSize:             new(int32(2)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 12,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 4,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 6,
							Values: []string{
								"x3",
							},
						},
						{
							Count: 2,
							Values: []string{
								"x6",
							},
						},
					},
				},
			}},
		},
		"block required for podset; host required for slices; select domains with tight fit; BestFit": {
			//        b1
			//         |
			//        r1
			//    /    |    \
			// x3:3, x5:2, x1:2
			//
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					PodSetSliceSize:             new(int32(2)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 2,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 2,
							Values: []string{
								"x5",
							},
						},
					},
				},
			}},
		},
		"block required for podset; rack required for slices; BestFit": {

			//        b1            b2
			//    /       \          |
			//   r1        r2       r1
			//  / \     /  / \     /  \
			// x3 x5  x1 x6  x2   x4   x7
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x6").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r1-x4").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r1-x7").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(tasRackLabel),
					PodSetSliceSize:             new(int32(2)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x3",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x5",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x2",
							},
						},
					},
				},
			}},
		},
		"block preferred for podset; rack required for slices; BestFit": {
			nodes:  defaultNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(tasRackLabel),
					PodSetSliceSize:             new(int32(2)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x5",
							},
						},
						{
							Count: 2,
							Values: []string{
								"x4",
							},
						},
					},
				},
			}},
		},
		"block required for podset; host required for slices; optimize last domain; BestFit": {
			//        b1
			//         |
			//        r1
			//    /    |    \
			// x3:4, x5:3, x1:2
			//
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					PodSetSliceSize:             new(int32(2)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 2,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 4,
							Values: []string{
								"x3",
							},
						},
					},
				},
			}},
		},
		"block preferred for podset; host required for slices; 2 blocks with unbalanced subdomains; BestFit": {
			//nolint:dupword // suppress duplicate r1 word
			//        b1                b2
			//         |                 |
			//        r1                r1
			//    /    |    \            |
			// x3:3, x5:3, x1:3   		x6:6
			//
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r1-x6").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("6"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					PodSetSliceSize:             new(int32(3)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 12,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 3,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 3,
							Values: []string{
								"x3",
							},
						},
						{
							Count: 6,
							Values: []string{
								"x6",
							},
						},
					},
				},
			}},
		},
		//         b1
		//       /  |
		//     r1   r2
		//    /     |
		// x1:15   x2:15
		// request: 25
		// expected outcome: x1:13, x2:12
		"balanced placement; basic": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 25,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  13,
							Values: []string{"x1"},
						},
						{
							Count:  12,
							Values: []string{"x2"},
						},
					},
				},
			}},
		},
		//        b1
		//         |
		//        r1
		//    /    |    \
		// x1:15, x2:13, x3:10
		// request: 23
		// expected outcome: x1:12, x2:11
		"balanced placement; select optmial set of domains": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("23"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("13"),
						corev1.ResourcePods: resource.MustParse("23"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("10"),
						corev1.ResourcePods: resource.MustParse("23"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 23,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  12,
							Values: []string{"x1"},
						},
						{
							Count:  11,
							Values: []string{"x2"},
						},
					},
				},
			}},
		},
		//        b1
		//         |
		//        r1
		//    /    |    \
		// x1:20, x2:15, x3:10
		// request: 25
		// sliceSize: 5
		// expected outcome: x2:15, x3:10
		"balanced placement; select optmial set of domains; with slices": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("20"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("10"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new(tasRackLabel),
					PodSetSliceSize:             new(int32(5)),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 25,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  15,
							Values: []string{"x2"},
						},
						{
							Count:  10,
							Values: []string{"x3"},
						},
					},
				},
			}},
		},
		//         b1      b2
		//         |       |
		//        r1        r2
		//    /     |      |    \
		// x1:20   x2:10  x3:15   x4:15
		// request: 22
		// expected outcome: x3:11, x4:11
		"balanced placement; select correct block": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("20"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("10"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r2-x3").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r2-x4").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:       new(tasRackLabel),
					PodSetSliceSize: new(int32(1)),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 22,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  11,
							Values: []string{"x3"},
						},
						{
							Count:  11,
							Values: []string{"x4"},
						},
					},
				},
			}},
		},
		//         b1      b2
		//         |       |
		//        r1        r2
		//    /     |      |    \
		// x1:14   x2:11  x3:15   x4:10
		// request: 25
		// expected outcome: x1:14, x2:11
		"balanced placement; cannot chose domains from different blocks": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("14"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("11"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r2-x3").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r2-x4").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("10"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:       new(tasRackLabel),
					PodSetSliceSize: new(int32(1)),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 25,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  14,
							Values: []string{"x1"},
						},
						{
							Count:  11,
							Values: []string{"x2"},
						},
					},
				},
			}},
		},
		//          b1     b2
		//        / |      |
		//     r1   r2     r3
		//    /     |      |    \
		// x1:15   x2:15  x3:15   x4:15
		// request: 25
		// sizeSize: 5
		// expected outcome: x3:15, x4:10
		"balanced placement; select correct block; prefer blocks with single rack; with slices": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("25"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new(tasRackLabel),
					PodSetSliceSize:             new(int32(5)),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 25,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  15,
							Values: []string{"x3"},
						},
						{
							Count:  10,
							Values: []string{"x4"},
						},
					},
				},
			}},
		},
		//           b1
		//         /     \
		//        sb1     sb2
		//      /   |      |   \
		//     r1   r2     r3   r4
		//    /     |      |     |     \
		// x1:18   x2:8    x3:15 x4:9  x5:7
		// request: 20
		// sliceSize: 2
		// expected outcome: x3:10, x4:8, x5:2
		"balanced placement; four level topology; slice two levels below balanced level": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-sb1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("18"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r2-x2").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r3-x3").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r3-x4").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r3-x5").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("7"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel, tasSubBlockLabel, tasRackLabel, corev1.LabelHostname},
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new(string(tasSubBlockLabel)),
					PodSetSliceSize:             new(int32(2)),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 20,
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  10,
							Values: []string{"x3"},
						},
						{
							Count:  8,
							Values: []string{"x4"},
						},
						{
							Count:  2,
							Values: []string{"x5"},
						},
					},
				},
			}},
		},
		//           b1
		//         /     \
		//        sb1     sb2
		//      /   |      |   \
		//     r1   r2     r3   r4
		//    /     |      |     |     \
		// x1:18   x2:8    x3:15 x4:9  x5:7
		// request: 20
		// expected outcome: x3:10, x4:3, x5:7
		"balanced placement; four level topology; slice one level below balanced level": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-sb1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("18"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r2-x2").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r3-x3").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r3-x4").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r3-x5").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("7"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel, tasSubBlockLabel, tasRackLabel, corev1.LabelHostname},
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new(string(tasSubBlockLabel)),
					PodSetSliceSize:             new(int32(2)),
					PodSetSliceRequiredTopology: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 20,
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  10,
							Values: []string{"x3"},
						},
						{
							Count:  3,
							Values: []string{"x4"},
						},
						{
							Count:  7,
							Values: []string{"x5"},
						},
					},
				},
			}},
		},
		//           b1
		//         /     \
		//        sb1     sb2
		//      /   |      | \
		//     r1   r2     r3 r4
		//    /     |      |     \
		// x1:18   x2:8    x3:15 x4:15
		// request: 20
		// sliceSize: 2
		// expected outcome: x3:10, x4:10
		"balanced placement; four level topology; balance on rack level; slice not on the lowest level": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-sb1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("18"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r2-x2").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r3-x3").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-sb1-r3-x4").
					Label(tasBlockLabel, "b1").
					Label(tasSubBlockLabel, "sb2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel, tasSubBlockLabel, tasRackLabel},
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new(string(tasSubBlockLabel)),
					PodSetSliceSize:             new(int32(2)),
					PodSetSliceRequiredTopology: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 20,
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{tasBlockLabel, tasSubBlockLabel, tasRackLabel},
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  10,
							Values: []string{"b1", "sb2", "r3"},
						},
						{
							Count:  10,
							Values: []string{"b1", "sb2", "r4"},
						},
					},
				},
			}},
		},
		//        b1
		//         |        \
		//        r1             r2
		//    /    |    \         |     \
		// x1:15, x2:13, x3:10   x4:20   x5:8
		// request: 22
		// sliceSize: 2
		// expected outcome: x2:12, x3:10
		"balanced placement; three level topology; balance on the same level as slice": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("13"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("10"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("20"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new(string(corev1.LabelHostname)),
					PodSetSliceSize:             new(int32(2)),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 22,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  12,
							Values: []string{"x2"},
						},
						{
							Count:  10,
							Values: []string{"x3"},
						},
					},
				},
			}},
		},
		//        b1
		//         |        \
		//        r1             r2
		//    /    |        /     |     \
		// x1:20  x2:8  x3:15   x4:13   x5:10
		// request: 22
		// expected outcome: x3:11, x4:11
		"balanced placement; three level topology; balance on the lowest level": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("20"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("13"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("10"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(string(corev1.LabelHostname)),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 22,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  11,
							Values: []string{"x3"},
						},
						{
							Count:  11,
							Values: []string{"x4"},
						},
					},
				},
			}},
		},
		//        b1
		//         |
		//        r1
		//    /    |    \
		// x1:20, x2:15, x3:12
		// request: 25
		// sliceSize: 5
		// leaders: 1
		// expected outcome: x2:15, x3:10 + leader
		"balanced placement; leader worker set": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("20"),
						corev1.ResourcePods: resource.MustParse("24"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("15"),
						corev1.ResourcePods: resource.MustParse("24"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("12"),
						corev1.ResourcePods: resource.MustParse("24"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasRackLabel)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{
						"example.com/gpu": 1,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"x3"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasRackLabel)),
						PodSetSliceSize:             new(int32(5)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{
						"example.com/gpu": 1,
					},
					podSetGroupName: new("sameGroup"),
					count:           25,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  15,
								Values: []string{"x2"},
							},
							{
								Count:  10,
								Values: []string{"x3"},
							},
						},
					},
				},
			},
		},
		//                  b1
		//              /        \
		//            r1         r2
		//        /   |        /  |   \
		//     x1:10 x2:5  x3:5  x4:5  x5:5
		// request: 15
		// expected outcome: x3:5, x4:5, x5:5
		"balanced placement; prioritize (using entropy) balanced domains; second rack wins": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("10"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(string(tasRackLabel)),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 15,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  5,
							Values: []string{"x3"},
						},
						{
							Count:  5,
							Values: []string{"x4"},
						},
						{
							Count:  5,
							Values: []string{"x5"},
						},
					},
				},
			}},
		},
		//                  b1
		//              /        \
		//            r1          r2
		//        /   |    \     |   \
		//     x1:8 x2:8  x3:8  x4:16  x5:8
		// request: 24
		// expected outcome: x1:8, x2:8, x3:8
		"balanced placement; prioritize (using entropy) balanced domains; first rack wins": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("24"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("24"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("24"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("16"),
						corev1.ResourcePods: resource.MustParse("24"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("24"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(string(tasRackLabel)),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 24,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  8,
							Values: []string{"x1"},
						},
						{
							Count:  8,
							Values: []string{"x2"},
						},
						{
							Count:  8,
							Values: []string{"x3"},
						},
					},
				},
			}},
		},
		//        r1             r2
		//    /    |        /     |     \
		// x1:21  x2:9  x3:11   x4:10   x5:10
		// request: 23
		// expected outcome: x1:12, x3:11
		"balanced placement; two level topology; balance on the highest level": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("r1-x1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("21"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("r1-x2").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("r2-x3").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("11"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("r2-x4").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("10"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("r2-x5").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("10"),
						corev1.ResourcePods: resource.MustParse("22"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasRackLabel, corev1.LabelHostname},
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(string(tasRackLabel)),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 23,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  12,
							Values: []string{"x1"},
						},
						{
							Count:  11,
							Values: []string{"x3"},
						},
					},
				},
			}},
		},
		//          b1                                b2
		//        /      \                      /        |    \
		//     r1         r2                r3           r4    r5
		//    /  \       /   \        /   |    |    \     |    |
		// x1:5  x2:5  x3:5   x4:5  x5:10 x6:4 x7:4 x8:4  x9:5 x10:5
		// request: 20
		// expected outcome: x1:5, x2:5, x3:5, x4:5
		"balanced placement; select correct block taking into account pruning": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r3-x5").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("10"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r3-x6").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r3-x7").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r3-x8").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x8").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r4-x9").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x9").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r5-x10").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r5").
					Label(corev1.LabelHostname, "x10").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{
					"example.com/gpu": 1,
				},
				count: 20,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  5,
							Values: []string{"x1"},
						},
						{
							Count:  5,
							Values: []string{"x2"},
						},
						{
							Count:  5,
							Values: []string{"x3"},
						},
						{
							Count:  5,
							Values: []string{"x4"},
						},
					},
				},
			}},
		},
		//        b1
		//         |
		//        r1
		//    /    |
		// x1:6  x2:5
		// request: 10
		// leaders: 1
		// expected outcome: x1:5 + leader, x2:5
		"balanced placement; should not prune domain": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("6"),
						corev1.ResourcePods: resource.MustParse("24"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("24"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasRackLabel)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{
						"example.com/gpu": 1,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"x1"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred: new(string(tasRackLabel)),
					},
					requests: map[corev1.ResourceName]int64{
						"example.com/gpu": 1,
					},
					podSetGroupName: new("sameGroup"),
					count:           10,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  5,
								Values: []string{"x1"},
							},
							{
								Count:  5,
								Values: []string{"x2"},
							},
						},
					},
				},
			},
		},
		//        b1
		//         |
		//        r1
		//    /    |
		// x1:7  x2:5
		// request: 10
		// leaders: 1
		// expected outcome: x1:5 + leader, x2:5
		"balanced placement; leader worker set does not reserve leader space on every node": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("7"),
						corev1.ResourcePods: resource.MustParse("12"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("12"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasRackLabel)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{
						"example.com/gpu": 1,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"x1"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred: new(string(tasRackLabel)),
					},
					requests: map[corev1.ResourceName]int64{
						"example.com/gpu": 1,
					},
					podSetGroupName: new("sameGroup"),
					count:           10,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  5,
								Values: []string{"x1"},
							},
							{
								Count:  5,
								Values: []string{"x2"},
							},
						},
					},
				},
			},
		},
		//           b1           b2
		//      /    |    \       |
		//   r1     r2    r3     r1
		//   |      |     |      |
		//   x1:3  x2:3  x3:8   x4:11
		// request: 7
		// leaders: 1 (5 GPUs)
		// expected outcome: x1:3, x2:1, x3:3 + leader
		"balanced placement; fallback to BestFit when leader worker set cannot meet threshold": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("12"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("12"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("12"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r1-x4").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("11"),
						corev1.ResourcePods: resource.MustParse("12"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(tasBlockLabel),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{
						"example.com/gpu": 5,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"x3"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						"example.com/gpu": 1,
					},
					podSetGroupName: new("sameGroup"),
					count:           7,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  3,
								Values: []string{"x1"},
							},
							{
								Count:  1,
								Values: []string{"x2"},
							},
							{
								Count:  3,
								Values: []string{"x3"},
							},
						},
					},
				},
			},
		},
		//          b1
		//        /    \
		//      r1      r2
		//     /  \     |
		//   x1:3 x2:3  x3:2
		// request: 6 (slices: rack size 2, hostname size 2)
		// expected outcome: x1:2, x2:2, x3:2
		// Pruning recomputes the domain counts, and the inner slice layers have
		// to round them down there too, as they do when the counts are first
		// filled in. Otherwise r1 (six CPUs, but only four Pods in pairs per node)
		// looks large enough to take the PodSet alone, and the descent comes
		// back with fewer Pods than the PodSet has.
		"balanced placement; multi-layer slices; pruning rounds inner slice layers": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasBlockLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasRackLabel, Size: 2},
						{Topology: corev1.LabelHostname, Size: 2},
					},
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count:  2,
							Values: []string{"x1"},
						},
						{
							Count:  2,
							Values: []string{"x2"},
						},
						{
							Count:  2,
							Values: []string{"x3"},
						},
					},
				},
			}},
		},
		//                    b1                      b2
		//            /        |        \              |
		//          r1         r2        r3           r1
		//          |      /   |   \      |            |
		//        x1:5   x2:8 x3:1 x4:1  x5:2        x6:9
		// request: 18 workers (1 CPU each, slices: rack size 2, hostname size 2) + 1 leader (3 CPU)
		// expected outcome: x1:4, x2:8, x6:6 + leader
		// Initial pruning at threshold 2 clears b1/r3 and b1/r1's leader, so pruning
		// retries at threshold 1. Without inner-layer rounding on that retry, x3 and x4
		// inflate b1/r2 from 4 slices (2 with leader) to 5 slices (3 with leader),
		// causing descent to fail with remainingCount=1.
		"balanced placement; multi-layer slices; leader reservation retry rounds inner slice layers": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r1-x6").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("20"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 3000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"x6"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred: new(tasBlockLabel),
						PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
							{Topology: tasRackLabel, Size: 2},
							{Topology: corev1.LabelHostname, Size: 2},
						},
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           18,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  4,
								Values: []string{"x1"},
							},
							{
								Count:  8,
								Values: []string{"x2"},
							},
							{
								Count:  6,
								Values: []string{"x6"},
							},
						},
					},
				},
			},
		},
		"block required for podset; rack required for slices; podset fits in a block, but slices do not fit in racks": {

			//         b1
			//     /    |    \
			//   r1    r2    r3
			//   |      |     |
			//   x3:2  x5:2  x1:2
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(tasRackLabel),
					PodSetSliceSize:             new(int32(3)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantReason: `topology "default" doesn't allow to fit any of 2 slice(s)` +
					`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
			}},
		},
		"block required for podset; rack required for slices; only 1 out of 2 slices fit the topology": {

			//           b1:6
			//     /    /    \    \
			//   r1    r2    r3    r4
			//   |      |     |     |
			//   x3:3  x5:1  x1:1  x6:1
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r4-x6").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(tasRackLabel),
					PodSetSliceSize:             new(int32(3)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantReason: `topology "default" allows to fit only 1 out of 2 slice(s)` +
					`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
			}},
		},
		"block required for podset; rack required for slices; podset fits in both blocks, but slices fit in only one block": {

			//       b1:6          b2:6
			//    /    |    \      |    \
			//   r1    r2    r3    r4    r5
			//    |    |     |     |     |
			//   x3:2  x5:2  x1:2  x6:3  x2:3
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r4-x6").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r5-x2").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r5").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(tasRackLabel),
					PodSetSliceSize:             new(int32(3)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 3,
							Values: []string{
								"x6",
							},
						},
						{
							Count: 3,
							Values: []string{
								"x2",
							},
						},
					},
				},
			}},
		},
		"slice required topology level cannot be above the main required topology level": {
			nodes:  defaultNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(corev1.LabelHostname),
					PodSetSliceRequiredTopology: new(tasBlockLabel),
					PodSetSliceSize:             new(int32(1)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      1,
				wantReason: "podset slice topology cloud.com/topology-block is above the podset topology kubernetes.io/hostname",
			}},
		},
		"slice size is required when slice topology is requested": {
			nodes:  defaultNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      1,
				wantReason: "slice topology requested, but slice size not provided",
			}},
		},
		"cannot request not existing slice topology": {
			nodes:  defaultNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new("not-existing-topology-level"),
					PodSetSliceSize:             new(int32(1)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      1,
				wantReason: "no requested topology level for slices: not-existing-topology-level",
			}},
		},
		"no topology for podset; host required for slices; BestFit": {
			//        b1
			//         |
			//        r1
			//    /    |    \
			// x3:3, x5:3, x1:3
			//
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					PodSetSliceSize:             new(int32(2)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 2,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 2,
							Values: []string{
								"x3",
							},
						},
						{
							Count: 2,
							Values: []string{
								"x5",
							},
						},
					},
				},
			}},
		},
		"no topology for podset; host required for slices; multiple blocks; BestFit": {
			nodes:  scatteredNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					PodSetSliceSize:             new(int32(2)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 6,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 4,
							Values: []string{
								"x3",
							},
						},
						{
							Count: 2,
							Values: []string{
								"x6",
							},
						},
					},
				},
			}},
		},
		"no topology for podset; rack required for slices; multiple blocks; BestFit": {
			nodes:  defaultNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					PodSetSliceRequiredTopology: new(tasRackLabel),
					PodSetSliceSize:             new(int32(2)),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x1",
							},
						},
						{
							Count: 1,
							Values: []string{
								"x5",
							},
						},
						{
							Count: 2,
							Values: []string{
								"x4",
							},
						},
					},
				},
			}},
		},
		"find topology assignment for two podsets with overlapping domain": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1").
					Label(tasBlockLabel, "b1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2").
					Label(tasBlockLabel, "b2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b3").
					Label(tasBlockLabel, "b3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel},
			podSets: []PodSetTestCase{
				{
					podSetName: "podset1",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count: 3,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count: 2,
								Values: []string{
									"b1",
								},
							},
							{
								Count: 1,
								Values: []string{
									"b2",
								},
							},
						},
					},
				},
				{
					podSetName: "podset2",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count: 3,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count: 1,
								Values: []string{
									"b2",
								},
							},
							{
								Count: 2,
								Values: []string{
									"b3",
								},
							},
						},
					},
				},
			},
		},
		"find topology assignment for two podsets with the same group": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1").
					Label(tasBlockLabel, "b1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						"example.com/gpu":     resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2").
					Label(tasBlockLabel, "b2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("5"),
						"example.com/gpu":   resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b3").
					Label(tasBlockLabel, "b3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						"example.com/gpu":   resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count: 1,
								Values: []string{
									"b2",
								},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
						"example.com/gpu":  1,
					},
					podSetGroupName: new("sameGroup"),
					count:           4,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count: 4,
								Values: []string{
									"b2",
								},
							},
						},
					},
				},
			},
		},
		"find topology assignment for grouped podsets preserves worker capacity when placing leader": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("h1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "h1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("h2").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "h2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("h3").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "h3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasRackLabel, corev1.LabelHostname},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"h3"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2000,
					},
					podSetGroupName: new("sameGroup"),
					count:           4,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"h1"},
							},
							{
								Count:  2,
								Values: []string{"h2"},
							},
							{
								Count:  1,
								Values: []string{"h3"},
							},
						},
					},
				},
			},
		},
		"find topology assignment for sliced grouped podsets preserves worker capacity when placing leader": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("h1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "h1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("h2").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "h2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("h3").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "h3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasRackLabel, corev1.LabelHostname},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"h3"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(tasRackLabel),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
						PodSetSliceSize:             new(int32(2)),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           8,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  2,
								Values: []string{"h1"},
							},
							{
								Count:  4,
								Values: []string{"h2"},
							},
							{
								Count:  2,
								Values: []string{"h3"},
							},
						},
					},
				},
			},
		},
		"find topology assignment for preferred grouped podsets preserves capacity across domains": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("h1").
					Label(corev1.LabelHostname, "h1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("h2").
					Label(corev1.LabelHostname, "h2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"h2"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2000,
					},
					podSetGroupName: new("sameGroup"),
					count:           5,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  4,
								Values: []string{"h1"},
							},
							{
								Count:  1,
								Values: []string{"h2"},
							},
						},
					},
				},
			},
		},
		"find topology assignment for unconstrained grouped podsets spreads leader and worker across domains": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("h1").
					Label(corev1.LabelHostname, "h1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("h2").
					Label(corev1.LabelHostname, "h2").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"h1"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						"example.com/gpu": 1,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"h2"},
							},
						},
					},
				},
			},
		},
		"find topology assignment for grouped podsets preserves leader below the slice level": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("leader-host").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "leader-host").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("worker-host").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "worker-host").
					StatusAllocatable(corev1.ResourceList{
						"example.com/gpu":   resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasRackLabel, corev1.LabelHostname},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(tasRackLabel),
						PodSetSliceRequiredTopology: new(tasRackLabel),
						PodSetSliceSize:             new(int32(1)),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"leader-host"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(tasRackLabel),
						PodSetSliceRequiredTopology: new(tasRackLabel),
						PodSetSliceSize:             new(int32(1)),
					},
					requests: map[corev1.ResourceName]int64{
						"example.com/gpu": 1,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"worker-host"},
							},
						},
					},
				},
			},
		},
		"find topology assignment for two podsets with the same group with domains that can tightly fit leader and workers": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1").
					Label(tasBlockLabel, "b1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						"example.com/gpu":   resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2").
					Label(tasBlockLabel, "b2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b3").
					Label(tasBlockLabel, "b3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						"example.com/gpu":   resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"b2"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
						"example.com/gpu":  2,
					},
					podSetGroupName: new("sameGroup"),
					count:           4,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  4,
								Values: []string{"b2"},
							},
						},
					},
				},
			},
		},
		"find topology assignment for grouped podsets skips domain where only workers fit without leader": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("small-used").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "small").
					Label(corev1.LabelHostname, "small-used").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2800m"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("small-free").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "small").
					Label(corev1.LabelHostname, "small-free").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2800m"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("large-free").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "large").
					Label(corev1.LabelHostname, "large-free").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("6"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("filler", "test-ns").
					NodeName("small-used").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "2500m").
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2500,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"large-free"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2500,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"large-free"}},
						},
					},
				},
			},
		},
		"find topology assignment for grouped podsets skips domain where mixed-size workers only fit without leader": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("small-used").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "small").
					Label(corev1.LabelHostname, "small-used").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2800m"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("small-free").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "small").
					Label(corev1.LabelHostname, "small-free").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2800m"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("large-free").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "large").
					Label(corev1.LabelHostname, "large-free").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("6"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("filler", "test-ns").
					NodeName("small-used").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "2500m").
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2500,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"large-free"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 500,
					},
					podSetGroupName: new("sameGroup"),
					count:           2,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"large-free"}},
						},
					},
				},
			},
		},
		"find topology assignment for grouped podsets keeps tight domain when leader and workers fit together": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("small-used").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "small").
					Label(corev1.LabelHostname, "small-used").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2800m"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("small-free").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "small").
					Label(corev1.LabelHostname, "small-free").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2800m"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("large-free").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "large").
					Label(corev1.LabelHostname, "large-free").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("6"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("filler", "test-ns").
					NodeName("small-used").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "2500m").
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"small-free"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"small-free"}},
						},
					},
				},
			},
		},
		"find topology assignment for two podsets with the same group - no fit": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1").
					Label(tasBlockLabel, "b1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						"example.com/gpu":   resource.MustParse("0"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2").
					Label(tasBlockLabel, "b2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						"example.com/gpu":   resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment:  nil,
					wantReason: `topology "default" allows to fit only 4 out of 4 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain` +
						`. Total nodes: 2; excluded: resource "example.com/gpu": 1`,
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
						"example.com/gpu":  1,
					},
					podSetGroupName: new("sameGroup"),
					count:           4,
					wantAssignment:  nil,
					wantReason: `topology "default" allows to fit only 4 out of 4 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain` +
						`. Total nodes: 2; excluded: resource "example.com/gpu": 1`,
				},
			},
		},
		"find topology assignment for two podsets with the same group - optimizes domain for both leader and workers": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1").
					Label(tasBlockLabel, "b1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("11"),
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2").
					Label(tasBlockLabel, "b2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						"example.com/gpu":   resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count: 1,
								Values: []string{
									"b1",
								},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
						"example.com/gpu":  1,
					},
					podSetGroupName: new("sameGroup"),
					count:           4,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count: 4,
								Values: []string{
									"b1",
								},
							},
						},
					},
				},
			},
		},
		// Podset group where workers must spread across multiple domains.
		// Setup: 4 hosts with different GPU capacities.
		//        b1
		//         |
		//        r1
		//    /   |   |    \
		// x1:4  x2:2 x3:2  x4:2  (GPU capacity)
		//
		// Leader: 1 pod, CPU only
		// Workers: 6 pods, 1 GPU each, slice size=2 (need 3 slices)
		//
		// BestFit goes from largest to smallest: workers placed in x1 (2 slices), x2 (1 slice).
		"BestFit: podset group workers spread across hosts": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("20"),
						"example.com/gpu":   resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("20"),
						"example.com/gpu":   resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("20"),
						"example.com/gpu":   resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("20"),
						"example.com/gpu":   resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"x1"},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(tasBlockLabel),
						PodSetSliceSize:             new(int32(2)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
						"example.com/gpu":  1,
					},
					podSetGroupName: new("sameGroup"),
					count:           6,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  4,
								Values: []string{"x1"},
							},
							{
								Count:  2,
								Values: []string{"x2"},
							},
						},
					},
				},
			},
		},
		"find topology assignment for two podsets with the same group - leader does not fit anywhere": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1").
					Label(tasBlockLabel, "b1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						"example.com/gpu":   resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2").
					Label(tasBlockLabel, "b2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						"example.com/gpu":   resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 10000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantReason: `topology "default" allows to fit only 4 out of 4 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
						"example.com/gpu":  1,
					},
					podSetGroupName: new("sameGroup"),
					count:           4,
					wantReason: `topology "default" allows to fit only 4 out of 4 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-block" topology domain`,
				},
			},
		},
		"find topology assignment for two podsets with the same group - multiple hosts": {
			//       b1              b2
			//        |               |
			//       r1              r2
			//    /   |   \       /   |   \
			//  x3   x5   x1    x6   x2   x4
			//
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r4-x6").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r5-x2").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r5").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r6-x4").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r6").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel, tasRackLabel, corev1.LabelHostname},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2000,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count: 1,
								Values: []string{
									"x1",
								},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
						"example.com/gpu":  1,
					},
					podSetGroupName: new("sameGroup"),
					count:           2,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count: 1,
								Values: []string{
									"x3",
								},
							},
							{
								Count: 1,
								Values: []string{
									"x5",
								},
							},
						},
					},
				},
			},
		},
		"find topology assignment for two podsets with the same group requesting same resources and nodes in the same rack": {
			//         b1                 b2
			//        /   \             /    \
			//      r1     r2         r3     r4
			//    /  |     |  \     /  |     |  \
			//  x3  x5    x1  x6  x2   x4   x7   x8
			//
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x5").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x6").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r3-x2").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r3-x4").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r4-x7").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r4-x8").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x8").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
						"example.com/gpu":   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{tasBlockLabel, tasRackLabel, corev1.LabelHostname},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
						"example.com/gpu":  1,
					},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count: 1,
								Values: []string{
									"x3",
								},
							},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
						"example.com/gpu":  1,
					},
					podSetGroupName: new("sameGroup"),
					count:           2,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{
								Count: 1,
								Values: []string{
									"x5",
								},
							},
							{
								Count: 1,
								Values: []string{
									"x1",
								},
							},
						},
					},
				},
			},
		},
		"multiple podsets: rack required for both, different resource requests; BestFit": {
			nodes:  multipodNodeset,
			levels: defaultTwoLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "podset1",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count: 2,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultTwoLevels,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  2,
								Values: []string{"b2", "r1"},
							},
						},
					},
				},
				{
					podSetName: "podset2",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceMemory: 1024,
					},
					count: 1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultTwoLevels,
						Domains: []tas.TopologyDomainAssignment{
							{
								Count:  1,
								Values: []string{"b2", "r1"},
							},
						},
					},
				},
			},
		},
		"multiple podsets: block required for one, unconstrained for another": {
			nodes:  multipodNodeset,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "podset1",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count: 8,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 8, Values: []string{"x2"}},
						},
					},
				},
				{
					podSetName: "podset2",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count: 2,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x2"}},
						},
					},
				},
			},
		},
		// Proves cleanup necessity: the second PodSet excludes all nodes via selector.
		// Without resetting temporary per-domain state (e.g. podCount/sliceCount), stale
		// values from the first PodSet would leak and produce a bogus assignment instead of failure.
		"temporary state cleanup prevents leakage across PodSets": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("n1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("n2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: []string{corev1.LabelHostname},
			podSets: []PodSetTestCase{
				{
					podSetName: "ps1",
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU:    1000,
						corev1.ResourceMemory: 1000,
					},
					count: 1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName:   "ps2",
					nodeSelector: map[string]string{"never": "match"},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU:    1000,
						corev1.ResourceMemory: 1000,
					},
					count:      1,
					wantReason: `topology "default" doesn't allow to fit any of 1 pod(s). Total nodes: 2; excluded: nodeSelector: 2`,
				},
			},
		},
		"elastic workload scale up: delta-only placement preserves previous assignment": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 2, Values: []string{"x1"}},
					},
				}),
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 2, Values: []string{"x1"}},
						{Count: 2, Values: []string{"x2"}},
					},
				},
			}},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload scale up: spread across multiple nodes preserved": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
					},
				}),
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
						{Count: 2, Values: []string{"x3"}},
					},
				},
			}},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload scale down: truncates assignment": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 3,
				previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 3, Values: []string{"x1"}},
						{Count: 2, Values: []string{"x2"}},
					},
				}),
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 3, Values: []string{"x1"}},
					},
				},
			}},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload same count: reuses previous assignment exactly": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 3,
				previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 2, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
					},
				}),
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 2, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload scale down with leader: truncates workers, reuses leader": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           3,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 3, Values: []string{"x1"}},
							{Count: 2, Values: []string{"x2"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 3, Values: []string{"x1"}},
						},
					},
				},
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload scale up with leader: workers from zero to one keep the leader placement": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload same count with leader: reuses both assignments exactly": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           3,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
							{Count: 1, Values: []string{"x2"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
							{Count: 1, Values: []string{"x2"}},
						},
					},
				},
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload scale up with leader: places delta workers, preserves leader assignment": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           4,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
							{Count: 2, Values: []string{"x3"}},
						},
					},
				},
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload scale up with leader: workers from zero keep the leader placement": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           2,
					podSetGroupName: new("elastic-group"),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x2"}},
						},
					},
				},
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload scale up with leader: stale leader assignment falls back to fresh placement": {
			// Force fresh placement to differ from the workers' previous assignment:
			// after placing the leader, x1 can hold only one worker instead of two.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"deleted-node"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           4,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
							{Count: 3, Values: []string{"x2"}},
						},
					},
				},
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload same count with leader from zero: places the leader, keeps the workers": {
			// The workers fill x1, so the leader can only go to x2.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2000,
					},
					count:           2,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
						},
					},
				},
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload workers scale down with leader from zero: truncates workers, places the leader": {
			// The truncated workers leave 1 CPU on x1, so the 2 CPU leader can only go to x2.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           3,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 4, Values: []string{"x1"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 3, Values: []string{"x1"}},
						},
					},
				},
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload same count with leader from zero: a later group sees the leader's usage": {
			// The leader takes 1 of the 2 CPUs on x2, so the later 2 CPU Pod fits nowhere.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x2"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2000,
					},
					count:           2,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
						},
					}),
					wantAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "other",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2000,
					},
					count:      1,
					wantReason: `topology "default" doesn't allow to fit any of 1 pod(s). Total nodes: 2; excluded: resource "cpu": 2`,
				},
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"elastic workload same count with leader from zero: leader does not fit, fails both PodSets": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultOneLevel,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:           1,
					podSetGroupName: new("elastic-group"),
					wantReason:      `topology "default" doesn't allow to fit any of 1 pod(s). Total nodes: 1; excluded: resource "cpu": 1`,
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Unconstrained: new(true),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 2000,
					},
					count:           2,
					podSetGroupName: new("elastic-group"),
					previousAssignment: tas.V1Beta2From(&tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
						},
					}),
					wantReason: `topology "default" doesn't allow to fit any of 1 pod(s). Total nodes: 1; excluded: resource "cpu": 1`,
				},
			},
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
		},
		"multi-layer topology: block required; rack slices of 4; host slices of 2; TASMultiLayerTopology": {
			// 4-level topology: block → rack → hostname
			//              b1
			//       /             \
			//      r1             r2
			//   /      \        /    \
			//  x1(1)  x2(4)  x3(3)  x4(4)
			//
			// 8 pods total: 4 per rack, 2 per host
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasRackLabel, Size: 4},
						{Topology: corev1.LabelHostname, Size: 2},
					},
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 8,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 4, Values: []string{"x2"}},
						{Count: 2, Values: []string{"x3"}},
						{Count: 2, Values: []string{"x4"}},
					},
				},
			}},
		},
		"multi-layer topology: no feature gate; additional layers ignored": {
			// Without the feature gate, additional slice layers should be ignored
			// and the algorithm should behave as single-layer slicing.
			// 4-level topology: block → rack → hostname
			//              b1
			//       /             \
			//      r1             r2
			//   /      \        /    \
			//  x1(1)  x2(4)  x3(3)  x4(4)
			//
			// 8 pods total: 4 per rack
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceRequiredTopology: new(tasRackLabel),
					PodSetSliceSize:             new(int32(4)),
					// Without the feature gate, only two-level fields are used;
					// PodsetSliceRequiredTopologyConstraints would not be populated by the parser.
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 8,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 3, Values: []string{"x2"}},
						{Count: 3, Values: []string{"x3"}},
						{Count: 1, Values: []string{"x4"}},
					},
				},
			}},
		},
		"multi-layer topology: mimic a real-world GB200 cluster, with NVL36 arch (2GPUs/node); dc required; aizone slices of 48; rack slices of 16; TASMultiLayerTopology": {
			// Mimic a real-world GB200 cluster setup
			// organized as 1 dc × 2 aizones × 2 blocks × 2 racks = 8 racks,
			// 18 nodes per rack (18 × 2 GPU = 36 GPUs → 18 pods at 2 GPUs each).
			// 96 pods with constraints: 48 per aizone, 16 per rack.
			// Expected: 6 racks used, 16 pods each (3 per aizone).
			nodes: func() []corev1.Node {
				type rackDef struct {
					dc, az, block, rack string
				}
				racks := []rackDef{
					{"dc0", "aizone0", "block0", "r0"},
					{"dc0", "aizone0", "block0", "r1"},
					{"dc0", "aizone0", "block1", "r2"},
					{"dc0", "aizone0", "block1", "r3"},
					{"dc0", "aizone1", "block2", "r4"},
					{"dc0", "aizone1", "block2", "r5"},
					{"dc0", "aizone1", "block3", "r6"},
					{"dc0", "aizone1", "block3", "r7"},
				}
				var nodes []corev1.Node
				for _, r := range racks {
					for i := range 18 {
						name := fmt.Sprintf("%s-%s-%s-n%d", r.block, r.rack, r.az, i)
						nodes = append(nodes, *testingnode.MakeNode(name).
							Label(tasDataCenterLabel, r.dc).
							Label(tasAIZoneLabel, r.az).
							Label(tasBlockLabel, r.block).
							Label(tasRackLabel, r.rack).
							StatusAllocatable(corev1.ResourceList{
								"nvidia.com/gpu":    resource.MustParse("2"),
								corev1.ResourcePods: resource.MustParse("110"),
							}).
							Ready().
							Obj())
					}
				}
				return nodes
			}(),
			levels: []string{
				tasDataCenterLabel,
				tasAIZoneLabel,
				tasBlockLabel,
				tasRackLabel,
			},
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasDataCenterLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasAIZoneLabel, Size: 48},
						{Topology: tasRackLabel, Size: 16},
					},
				},
				requests: map[corev1.ResourceName]int64{
					"nvidia.com/gpu": 2,
				},
				count: 96,
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{
						tasDataCenterLabel,
						tasAIZoneLabel,
						tasBlockLabel,
						tasRackLabel,
					},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 16, Values: []string{"dc0", "aizone0", "block0", "r0"}},
						{Count: 16, Values: []string{"dc0", "aizone0", "block0", "r1"}},
						{Count: 16, Values: []string{"dc0", "aizone0", "block1", "r2"}},
						{Count: 16, Values: []string{"dc0", "aizone1", "block2", "r4"}},
						{Count: 16, Values: []string{"dc0", "aizone1", "block2", "r5"}},
						{Count: 16, Values: []string{"dc0", "aizone1", "block3", "r6"}},
					},
				},
			}},
		},
		"multi-layer topology: host slice rounding makes rack slice impossible": {
			// block → rack → hostname
			//          b1
			//          |
			//         r1
			//      /   |   \
			//   x1(3) x2(3) x3(0)
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("0"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasBlockLabel),
						PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
							{Topology: tasRackLabel, Size: 6},
							{Topology: corev1.LabelHostname, Size: 2},
						},
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:      6,
					wantReason: `topology "default" doesn't allow to fit; 0/1 slice(s) fit on level cloud.com/topology-rack; 2/3 slice(s) fit on level kubernetes.io/hostname. Total nodes: 3; excluded: resource "cpu": 1`,
				},
			},
		},
		"multi-layer topology: small host kills rack slices despite enough total capacity": {
			// block → rack → hostname
			//              b1
			//       /             \
			//      r1             r2
			//   /      \        /    \
			//  x1(7)  x2(4)  x3(7)  x4(3)
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("7"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("7"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasRackLabel, Size: 8},
						{Topology: corev1.LabelHostname, Size: 4},
					},
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      16,
				wantReason: `topology "default" doesn't allow to fit; 1/2 slice(s) fit on level cloud.com/topology-rack; 3/4 slice(s) fit on level kubernetes.io/hostname`,
			}},
		},
		"multi-layer topology: enough hostname slices but not enough rack slices": {
			// block → rack → hostname
			//            b1
			//       /    |     \
			//      r1    r2    r3
			//      |     |      |
			//    x1(4) x2(4)  x3(4)
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r3-x3").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasRackLabel, Size: 6},
						{Topology: corev1.LabelHostname, Size: 2},
					},
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count:      12,
				wantReason: `topology "default" doesn't allow to fit; 0/2 slice(s) fit on level cloud.com/topology-rack; 6/6 slice(s) fit on level kubernetes.io/hostname`,
			}},
		},
		"multi-layer topology: 3-layer negative case with small hosts cascading up": {
			// datacenter → block → rack → hostname
			//                         dc1
			//             /                        \
			//            b1                        b2
			//        /         \               /         \
			//     r1(8)        r2(8)         r3(8)        r4(2)
			//    /    \       /    \         /  \         /   \
			// x1(4)  x2(4)  x3(4)  x4(4)   x5(4) x6(4)  x7(1) x8(1)
			//
			// Each rack has 2 nodes; x7,x8 are weaker (1 CPU each).
			// The incoming workload requests 24 pods: hostname slice=3, rack slice=6, block slice=12.
			// x7,x8 too small for hostname slices → r4 loses slices → b2 can't fit.
			nodes: []corev1.Node{
				// b1 / r1
				*testingnode.MakeNode("dc1-b1-r1-x1").
					Label(tasDataCenterLabel, "dc1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("dc1-b1-r1-x2").
					Label(tasDataCenterLabel, "dc1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				// b1 / r2
				*testingnode.MakeNode("dc1-b1-r2-x3").
					Label(tasDataCenterLabel, "dc1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("dc1-b1-r2-x4").
					Label(tasDataCenterLabel, "dc1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				// b2 / r3
				*testingnode.MakeNode("dc1-b2-r3-x5").
					Label(tasDataCenterLabel, "dc1").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("dc1-b2-r3-x6").
					Label(tasDataCenterLabel, "dc1").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r3").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				// b2 / r4 — small rack
				*testingnode.MakeNode("dc1-b2-r4-x7").
					Label(tasDataCenterLabel, "dc1").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("dc1-b2-r4-x8").
					Label(tasDataCenterLabel, "dc1").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r4").
					Label(corev1.LabelHostname, "x8").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: append([]string{tasDataCenterLabel}, defaultThreeLevels...),
			podSets: []PodSetTestCase{
				{
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasDataCenterLabel),
						PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
							{Topology: tasBlockLabel, Size: 12},
							{Topology: tasRackLabel, Size: 6},
							{Topology: corev1.LabelHostname, Size: 3},
						},
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU: 1000,
					},
					count:      24,
					wantReason: `topology "default" doesn't allow to fit; 1/2 slice(s) fit on level cloud.com/topology-block; 3/4 slice(s) fit on level cloud.com/topology-rack; 6/8 slice(s) fit on level kubernetes.io/hostname`,
				},
			},
		},
		"with preferred affinity": {
			featureGates: map[featuregate.Feature]bool{features.TASRespectNodeAffinityPreferred: true},
			levels:       []string{"cloud.com/topology-rack", "kubernetes.io/hostname"},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-preferred").
					Label("cloud.com/topology-rack", "rack-preferred").
					Label("kubernetes.io/hostname", "node-preferred").
					Label("region", "us-west").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-other").
					Label("cloud.com/topology-rack", "rack-other").
					Label("kubernetes.io/hostname", "node-other").
					Label("region", "us-east").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new("cloud.com/topology-rack"),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().
						Term(10, "region", corev1.NodeSelectorOpIn, "us-west").
						Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{"kubernetes.io/hostname"}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-preferred"}}).
					TopologyAssignment,
			}},
		},
		"with preferred affinity, a node without DRA devices does not add to its rack's score": {
			// a1 matches the highest-weight term but has no device. Its score must not
			// lift rack-a above rack-b, so the Pod goes to b1, not to a2.
			featureGates: map[featuregate.Feature]bool{
				features.TASRespectNodeAffinityPreferred: true,
				features.KueueDRADeviceFeasibility:       true,
			},
			levels: []string{tasRackLabel, corev1.LabelHostname},
			nodes: []corev1.Node{
				*testingnode.MakeNode("a1").
					Label(tasRackLabel, "rack-a").
					Label(corev1.LabelHostname, "a1").
					Label("tier", "gold").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("a2").
					Label(tasRackLabel, "rack-a").
					Label(corev1.LabelHostname, "a2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1").
					Label(tasRackLabel, "rack-b").
					Label(corev1.LabelHostname, "b1").
					Label("tier", "silver").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					Obj(),
				testingdra.MakeResourceSlice("a2-gpus", "gpu.example.com").
					NodeName("a2").
					Pool("a2-pool", 1, 1).
					Device("gpu-0").
					Obj(),
				testingdra.MakeResourceSlice("b1-gpus", "gpu.example.com").
					NodeName("b1").
					Pool("b1-pool", 1, 1).
					Device("gpu-0").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasRackLabel),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().
						Term(100, "tier", corev1.NodeSelectorOpIn, "gold").
						Term(75, "tier", corev1.NodeSelectorOpIn, "silver").
						Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
				count:             1,
				containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"b1"}}).
					TopologyAssignment,
			}},
		},
		"with preferred affinity, a node whose DRA allocation fails does not add to its rack's score": {
			// a1's device lacks the attribute the DeviceClass selects on, so evaluating the
			// selector fails on a1 only. Its score must not lift rack-a above rack-b.
			featureGates: map[featuregate.Feature]bool{
				features.TASRespectNodeAffinityPreferred: true,
				features.KueueDRADeviceFeasibility:       true,
			},
			levels: []string{tasRackLabel, corev1.LabelHostname},
			nodes: []corev1.Node{
				*testingnode.MakeNode("a1").
					Label(tasRackLabel, "rack-a").
					Label(corev1.LabelHostname, "a1").
					Label("tier", "gold").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("a2").
					Label(tasRackLabel, "rack-a").
					Label(corev1.LabelHostname, "a2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1").
					Label(tasRackLabel, "rack-b").
					Label(corev1.LabelHostname, "b1").
					Label("tier", "silver").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			draObjects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").
					ExtendedResourceName("example.com/gpu").
					CELSelector(`device.attributes["gpu.example.com"].model == "h100"`).
					Obj(),
				testingdra.MakeResourceSlice("a1-gpus", "gpu.example.com").
					NodeName("a1").
					Pool("a1-pool", 1, 1).
					Device("gpu-0").
					Obj(),
				testingdra.MakeResourceSlice("a2-gpus", "gpu.example.com").
					NodeName("a2").
					Pool("a2-pool", 1, 1).
					Device("gpu-0").
					Attribute("model", "h100").
					Obj(),
				testingdra.MakeResourceSlice("b1-gpus", "gpu.example.com").
					NodeName("b1").
					Pool("b1-pool", 1, 1).
					Device("gpu-0").
					Attribute("model", "h100").
					Obj(),
			},
			workload: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasRackLabel),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().
						Term(100, "tier", corev1.NodeSelectorOpIn, "gold").
						Term(75, "tier", corev1.NodeSelectorOpIn, "silver").
						Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				draBackedRequests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
				count:             1,
				containerRequests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"b1"}}).
					TopologyAssignment,
			}},
		},
		"with preferred affinity, a node with no room does not add to its rack's score": {
			// a1 matches the highest-weight term but has no CPU left. Its score must not
			// lift rack-a above rack-b, so the Pod goes to b1, not to a2.
			featureGates: map[featuregate.Feature]bool{features.TASRespectNodeAffinityPreferred: true},
			levels:       []string{tasRackLabel, corev1.LabelHostname},
			nodes: []corev1.Node{
				*testingnode.MakeNode("a1").
					Label(tasRackLabel, "rack-a").
					Label(corev1.LabelHostname, "a1").
					Label("tier", "gold").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("0"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("a2").
					Label(tasRackLabel, "rack-a").
					Label(corev1.LabelHostname, "a2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1").
					Label(tasRackLabel, "rack-b").
					Label(corev1.LabelHostname, "b1").
					Label("tier", "silver").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new(tasRackLabel),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().
						Term(100, "tier", corev1.NodeSelectorOpIn, "gold").
						Term(75, "tier", corev1.NodeSelectorOpIn, "silver").
						Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"b1"}}).
					TopologyAssignment,
			}},
		},
		"with required and preferred affinity": {
			featureGates: map[featuregate.Feature]bool{features.TASRespectNodeAffinityPreferred: true},
			levels:       []string{"cloud.com/topology-rack", "kubernetes.io/hostname"},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-preferred").
					Label("cloud.com/topology-rack", "rack-preferred").
					Label("kubernetes.io/hostname", "node-preferred").
					Label("region", "us-west").
					Label("zone", "us").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-other").
					Label("cloud.com/topology-rack", "rack-other").
					Label("kubernetes.io/hostname", "node-other").
					Label("region", "us-east").
					Label("zone", "us").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-excluded").
					Label("cloud.com/topology-rack", "rack-excluded").
					Label("kubernetes.io/hostname", "node-excluded").
					Label("region", "us-west").
					Label("zone", "eu").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new("cloud.com/topology-rack"),
				},
				nodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: utiltesting.MakeNodeSelectorTerms().Term("zone", corev1.NodeSelectorOpIn, "us").Obj(),
					},
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().Term(10, "region", corev1.NodeSelectorOpIn, "us-west").Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{"kubernetes.io/hostname"}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-preferred"}}).
					TopologyAssignment,
			}},
		},
		"with multiple preferred affinities": {
			featureGates: map[featuregate.Feature]bool{features.TASRespectNodeAffinityPreferred: true},
			levels:       []string{"cloud.com/topology-block", "cloud.com/topology-rack", "kubernetes.io/hostname"},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-a").
					Label("cloud.com/topology-block", "b1").
					Label("cloud.com/topology-rack", "r1").
					Label("kubernetes.io/hostname", "node-a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-b").
					Label("cloud.com/topology-block", "b1").
					Label("cloud.com/topology-rack", "r2").
					Label("kubernetes.io/hostname", "node-b").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-c").
					Label("cloud.com/topology-block", "b2").
					Label("cloud.com/topology-rack", "r1").
					Label("kubernetes.io/hostname", "node-c").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new("cloud.com/topology-rack"),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().
						Term(10, "cloud.com/topology-block", corev1.NodeSelectorOpIn, "b1").
						Term(100, "cloud.com/topology-rack", corev1.NodeSelectorOpIn, "r1").
						Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{"kubernetes.io/hostname"}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-a"}}).
					TopologyAssignment,
			}},
		},
		"affinity takes precedence over best fit": {
			featureGates: map[featuregate.Feature]bool{features.TASRespectNodeAffinityPreferred: true},
			levels:       []string{"kubernetes.io/hostname"},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-better-fit").
					Label("kubernetes.io/hostname", "node-better-fit").
					Label("region", "us-east").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-has-affinity").
					Label("kubernetes.io/hostname", "node-has-affinity").
					Label("region", "us-west").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new("kubernetes.io/hostname"),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().Term(10, "region", corev1.NodeSelectorOpIn, "us-west").Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{"kubernetes.io/hostname"}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-has-affinity"}}).
					TopologyAssignment,
			}},
		},
		"affinity ordering with required topology level chooses secondary domain if primary is too small": {
			featureGates: map[featuregate.Feature]bool{features.TASRespectNodeAffinityPreferred: true},
			levels:       []string{"cloud.com/topology-rack", "kubernetes.io/hostname"},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-preferred-small").
					Label("cloud.com/topology-rack", "rack-preferred").
					Label("kubernetes.io/hostname", "node-preferred-small").
					Label("region", "us-west").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-secondary-large-1").
					Label("cloud.com/topology-rack", "rack-secondary").
					Label("kubernetes.io/hostname", "node-secondary-large-1").
					Label("region", "us-east").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-secondary-large-2").
					Label("cloud.com/topology-rack", "rack-secondary").
					Label("kubernetes.io/hostname", "node-secondary-large-2").
					Label("region", "us-east").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new("cloud.com/topology-rack"),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().Term(10, "region", corev1.NodeSelectorOpIn, "us-west").Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{"kubernetes.io/hostname"}).
					Domain(tas.TopologyDomainAssignment{Count: 4, Values: []string{"node-secondary-large-1"}}).
					TopologyAssignment,
			}},
		},
		"affinity ordering with preferred inner topology level bubbles up to parent level to avoid splitting across parent domains": {
			featureGates: map[featuregate.Feature]bool{features.TASRespectNodeAffinityPreferred: true},
			levels:       []string{"cloud.com/topology-rack", "cloud.com/topology-switch", "kubernetes.io/hostname"},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-preferred-small").
					Label("cloud.com/topology-rack", "r1").
					Label("cloud.com/topology-switch", "s1").
					Label("kubernetes.io/hostname", "node-preferred-small").
					Label("region", "us-west").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-secondary-large").
					Label("cloud.com/topology-rack", "r1").
					Label("cloud.com/topology-switch", "s2").
					Label("kubernetes.io/hostname", "node-secondary-large").
					Label("region", "us-east").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new("cloud.com/topology-switch"),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().Term(10, "region", corev1.NodeSelectorOpIn, "us-west").Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{"kubernetes.io/hostname"}).
					Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"node-preferred-small"}}).
					Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"node-secondary-large"}}).
					TopologyAssignment,
			}},
		},
		"flat topology, preferred mode, size 5 pods x 1": {
			featureGates: map[featuregate.Feature]bool{features.TASRespectNodeAffinityPreferred: true},
			levels:       []string{"kubernetes.io/hostname"},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1-pref-2").
					Label("kubernetes.io/hostname", "node-1-pref-2").
					Label("type", "preferred").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2-pref-1").
					Label("kubernetes.io/hostname", "node-2-pref-1").
					Label("type", "preferred").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-3-nonpref-2").
					Label("kubernetes.io/hostname", "node-3-nonpref-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-4-nonpref-1").
					Label("kubernetes.io/hostname", "node-4-nonpref-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred: new("kubernetes.io/hostname"),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().Term(10, "type", corev1.NodeSelectorOpIn, "preferred").Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 5,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{"kubernetes.io/hostname"}).
					Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"node-1-pref-2"}}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-2-pref-1"}}).
					Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"node-3-nonpref-2"}}).
					TopologyAssignment,
			}},
		},
		"flat topology, unconstrained mode, size 5 pods x 1": {
			featureGates: map[featuregate.Feature]bool{
				features.TASRespectNodeAffinityPreferred: true,
			},
			levels: []string{"kubernetes.io/hostname"},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1-pref-2").
					Label("kubernetes.io/hostname", "node-1-pref-2").
					Label("type", "preferred").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2-pref-1").
					Label("kubernetes.io/hostname", "node-2-pref-1").
					Label("type", "preferred").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-3-nonpref-2").
					Label("kubernetes.io/hostname", "node-3-nonpref-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-4-nonpref-1a").
					Label("kubernetes.io/hostname", "node-4-nonpref-1a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-5-nonpref-1b").
					Label("kubernetes.io/hostname", "node-5-nonpref-1b").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained: new(true),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().Term(10, "type", corev1.NodeSelectorOpIn, "preferred").Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 5,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{"kubernetes.io/hostname"}).
					Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"node-1-pref-2"}}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-2-pref-1"}}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-4-nonpref-1a"}}).
					Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-5-nonpref-1b"}}).
					TopologyAssignment,
			}},
		},
		"flat topology, preferred mode, size 2 pods x 2": {
			featureGates: map[featuregate.Feature]bool{features.TASRespectNodeAffinityPreferred: true},
			levels:       []string{"kubernetes.io/hostname"},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1-pref-2").
					Label("kubernetes.io/hostname", "node-1-pref-2").
					Label("type", "preferred").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2-pref-1").
					Label("kubernetes.io/hostname", "node-2-pref-1").
					Label("type", "preferred").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-3-nonpref-2a").
					Label("kubernetes.io/hostname", "node-3-nonpref-2a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-4-nonpref-2b").
					Label("kubernetes.io/hostname", "node-4-nonpref-2b").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-5-nonpref-1").
					Label("kubernetes.io/hostname", "node-5-nonpref-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new("kubernetes.io/hostname"),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					PodSetSliceSize:             new(int32(2)),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().Term(10, "type", corev1.NodeSelectorOpIn, "preferred").Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{"kubernetes.io/hostname"}).
					Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"node-1-pref-2"}}).
					Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"node-3-nonpref-2a"}}).
					TopologyAssignment,
			}},
		},
		"flat topology, unconstrained mode, size 2 pods x 2": {
			featureGates: map[featuregate.Feature]bool{
				features.TASRespectNodeAffinityPreferred: true,
			},
			levels: []string{"kubernetes.io/hostname"},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1-pref-2").
					Label("kubernetes.io/hostname", "node-1-pref-2").
					Label("type", "preferred").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2-pref-1").
					Label("kubernetes.io/hostname", "node-2-pref-1").
					Label("type", "preferred").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-3-nonpref-2a").
					Label("kubernetes.io/hostname", "node-3-nonpref-2a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-4-nonpref-2b").
					Label("kubernetes.io/hostname", "node-4-nonpref-2b").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-5-nonpref-1").
					Label("kubernetes.io/hostname", "node-5-nonpref-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained:               new(true),
					PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					PodSetSliceSize:             new(int32(2)),
				},
				nodeAffinity: &corev1.NodeAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().Term(10, "type", corev1.NodeSelectorOpIn, "preferred").Obj(),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 4,
				wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{"kubernetes.io/hostname"}).
					Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"node-1-pref-2"}}).
					Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"node-3-nonpref-2a"}}).
					TopologyAssignment,
			}},
		},
		"LWS with leader and workers; preferred affinity on workers; leader cannot fit on preferred zone": {
			featureGates: map[featuregate.Feature]bool{
				features.TASRespectNodeAffinityPreferred: true,
			},
			levels: []string{"cloud.com/topology-zone", corev1.LabelHostname},
			nodes: []corev1.Node{
				// us-west nodes (preferred by workers, but cannot fit leader CPU=16, Mem=64Gi)
				*testingnode.MakeNode("us-west-1").
					Label("cloud.com/topology-zone", "us-west").
					Label(corev1.LabelHostname, "us-west-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("32Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
						"nvidia.com/gpu":      resource.MustParse("8"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("us-west-2").
					Label("cloud.com/topology-zone", "us-west").
					Label(corev1.LabelHostname, "us-west-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("32Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
						"nvidia.com/gpu":      resource.MustParse("8"),
					}).
					Ready().
					Obj(),
				// us-east node (CPU-only master node, can fit leader but cannot fit GPU workers)
				*testingnode.MakeNode("us-east-1").
					Label("cloud.com/topology-zone", "us-east").
					Label(corev1.LabelHostname, "us-east-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("32"),
						corev1.ResourceMemory: resource.MustParse("128Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new("cloud.com/topology-zone"),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
						PodSetSliceSize:             new(int32(1)),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU:    16 * 1000,
						corev1.ResourceMemory: 64 * 1024 * 1024 * 1024,
					},
					podSetGroupName: new("llm-group"),
					count:           1,
					wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"us-east-1"}}).
						TopologyAssignment,
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new("cloud.com/topology-zone"),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
						PodSetSliceSize:             new(int32(1)),
					},
					nodeAffinity: &corev1.NodeAffinity{
						PreferredDuringSchedulingIgnoredDuringExecution: utiltesting.MakePreferredSchedulingTerms().Term(10, "cloud.com/topology-zone", corev1.NodeSelectorOpIn, "us-west").Obj(),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU:    4 * 1000,
						corev1.ResourceMemory: 32 * 1024 * 1024 * 1024,
						"nvidia.com/gpu":      8,
					},
					podSetGroupName: new("llm-group"),
					count:           2,
					wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"us-west-1"}}).
						Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"us-west-2"}}).
						TopologyAssignment,
				},
			},
		},
		"optimize the last domain for LWS using BestFit": {
			levels: []string{"cloud.com/topology-zone", "cloud.com/topology-rack", corev1.LabelHostname},
			nodes: []corev1.Node{
				*testingnode.MakeNode("dom1-node").
					Label("cloud.com/topology-zone", "dom1").
					Label("cloud.com/topology-rack", "rack1").
					Label(corev1.LabelHostname, "dom1-node").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10"),
						corev1.ResourceMemory: resource.MustParse("10Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("dom2-node").
					Label("cloud.com/topology-zone", "dom2").
					Label("cloud.com/topology-rack", "rack2").
					Label(corev1.LabelHostname, "dom2-node").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("6"),
						corev1.ResourceMemory: resource.MustParse("10Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new("cloud.com/topology-zone"),
						PodSetSliceRequiredTopology: new("cloud.com/topology-rack"),
						PodSetSliceSize:             new(int32(1)),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU:    1000,
						corev1.ResourceMemory: 1024 * 1024 * 1024,
					},
					podSetGroupName: new("lws"),
					count:           1,
					wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"dom2-node"}}).
						TopologyAssignment,
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new("cloud.com/topology-zone"),
						PodSetSliceRequiredTopology: new("cloud.com/topology-rack"),
						PodSetSliceSize:             new(int32(1)),
					},
					requests: map[corev1.ResourceName]int64{
						corev1.ResourceCPU:    1000,
						corev1.ResourceMemory: 1024 * 1024 * 1024,
					},
					podSetGroupName: new("lws"),
					count:           5,
					wantAssignment: &utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(tas.TopologyDomainAssignment{Count: 5, Values: []string{"dom2-node"}}).
						TopologyAssignment,
				},
			},
		},
		"sibling-flavor usage on the shared hostname reduces remaining capacity": {
			levels: []string{tasBlockLabel, corev1.LabelHostname},
			// Two nodes only, so the discrimination is unambiguous.
			// The x1's effective capacity is 0, so x2 is the only
			// candidate that can fit the request.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-x1").
					Label(tasBlockLabel, "b1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-x2").
					Label(tasBlockLabel, "b1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			nodeLabels: map[string]string{},
			priorFlavorUsage: []workload.TopologyDomainRequests{
				{
					Values:            []string{"x1"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
					Count:             1,
				},
			},
			podSets: []PodSetTestCase{
				{
					podSetName: "main",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:    1,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x2"}}},
					},
				},
			},
		},
		"non-hostname-leaf topology: nil aggregatedDomainUsages preserves per-flavor behavior": {
			// Topology lowest level is rack (not hostname). In the new model
			// topologyInformation.Usage is nil for such topologies, so
			// NewTASFlavorCache gives each flavor a private map. The harness
			// leaves tc.aggregatedDomainUsages nil. The snapshot() call then takes the
			// per-flavor branch and iterates c.usage (empty here).
			levels:     []string{tasBlockLabel, tasRackLabel},
			nodes:      defaultNodes,
			nodeLabels: map[string]string{},
			podSets: []PodSetTestCase{
				{
					podSetName: "main",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:    1,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  []string{tasBlockLabel, tasRackLabel},
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"b2", "r1"}}},
					},
				},
			},
		},
		"non-hostname-leaf topology: prior c.usage must be applied even when aggregatedDomainUsages is non-nil empty": {
			// Reproduces the integration regression: Cache.Snapshot allocates
			// aggregatedDomainUsages as a non-nil empty map and snapshotTopologyDomainUsages
			// returns early for non-hostname-leaf flavors, leaving the map empty.
			// snapshot() must still apply c.usage in this case.
			//
			//      b1            b2
			//     /  \          /  \
			//   r1    r2      r1    r2
			//   |     |       |     |
			//  b1-r1 b1-r2   b2-r1 b2-r2   (each 1 CPU)
			//
			// b1/r1 and b1/r2 are fully consumed by prior workloads of this flavor.
			// A 1-CPU, required-rack request must land on b2.
			levels: []string{tasBlockLabel, tasRackLabel},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b2-r1").
					Label(tasBlockLabel, "b2").Label(tasRackLabel, "r1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b2-r2").
					Label(tasBlockLabel, "b2").Label(tasRackLabel, "r2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			nodeLabels: map[string]string{},
			priorOwnUsage: []workload.TopologyDomainRequests{
				{Values: []string{"b1", "r1"}, SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}), Count: 1},
				{Values: []string{"b1", "r2"}, SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}), Count: 1},
			},
			podSets: []PodSetTestCase{
				{
					podSetName: "main",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:    1,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  []string{tasBlockLabel, tasRackLabel},
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"b2", "r1"}}},
					},
				},
			},
		},
		"stable tie break on identical nodes: TASBalancedPlacement enabled": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x1",
							},
						},
					},
				},
			}},
		},
		"stable tie break on identical nodes: TASBalancedPlacement disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: false},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x1",
							},
						},
					},
				},
			}},
		},
		"stable tie break on identical nodes: reversed order, TASBalancedPlacement enabled": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: true},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x1",
							},
						},
					},
				},
			}},
		},
		"stable tie break on identical nodes: reversed order, TASBalancedPlacement disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASBalancedPlacement: false},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(corev1.LabelHostname),
				},
				requests: map[corev1.ResourceName]int64{
					corev1.ResourceCPU: 1000,
				},
				count: 1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{
							Count: 1,
							Values: []string{
								"x1",
							},
						},
					},
				},
			}},
		},
		"multi-layer replacement: replacement does not cross a string-prefix sibling domain": {
			// rack-a and rack-ab are siblings. Once x1 becomes unhealthy, x2
			// keeps the replacement constrained to rack-a. Since x2 has no
			// spare capacity, x3 in rack-ab must not be used as the replacement.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-rack-a-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "rack-a").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("b1-rack-a-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "rack-a").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-rack-ab-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "rack-ab").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(2).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x2"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x1").
				Obj(),
			priorFlavorUsage: []workload.TopologyDomainRequests{
				{
					Values:            []string{"x2"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
					Count:             1,
				},
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    2,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "cloud.com/topology-rack" topology domain` +
					`. Total nodes: 2; excluded: resource "cpu": 1, topologyDomain: 1`,
			}},
		},
		"partial slice with a leader: the odd worker gets a second domain": {
			//        b1
			//        |
			//        r1
			//     /     \
			//   x1:3    x2:3
			// leader: 1, workers: 3, sliceSize: 2
			//
			// The LeaderWorkerSet shape. 3 workers is one whole slice plus one
			// trailing pod, so the group spreads over two hosts instead of
			// leaving the third worker unassigned.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("3"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("3"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasRackLabel)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests:        map[corev1.ResourceName]int64{"example.com/gpu": 1},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasRackLabel)),
						PodSetSliceSize:             new(int32(2)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests:        map[corev1.ResourceName]int64{"example.com/gpu": 1},
					podSetGroupName: new("sameGroup"),
					count:           3,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
							{Count: 1, Values: []string{"x2"}},
						},
					},
				},
			},
		},
		"partial slice with a leader: the odd worker is left unassigned when the feature is disabled": {
			// Same input as above with the feature off: 3 workers round down to
			// a single slice, so only 2 of them are assigned and the third pod
			// stays gated.
			featureGates: map[featuregate.Feature]bool{features.TASPartialSlices: false},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("3"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("3"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasRackLabel)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests:        map[corev1.ResourceName]int64{"example.com/gpu": 1},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasRackLabel)),
						PodSetSliceSize:             new(int32(2)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests:        map[corev1.ResourceName]int64{"example.com/gpu": 1},
					podSetGroupName: new("sameGroup"),
					count:           3,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x1"}},
						},
					},
				},
			},
		},
		"partial slice with a leader: the leader gives way to the partial slice": {
			//              b1
			//        /            \
			//       r1             r2
			//    /      \           |
			//  x1:4     x2:3       x3:2
			// leader: 1, workers: 7, sliceSize: 4, slices at the rack level
			//
			// r1 is the only rack that fits a whole slice, and the three pods
			// it has left over are also the only room for the partial
			// slice. The leader therefore has to take r2, even though r1 holds
			// the same number of whole slices with the leader as without it.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("3"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasBlockLabel)),
						PodSetSliceRequiredTopology: new(string(tasRackLabel)),
					},
					requests:        map[corev1.ResourceName]int64{"example.com/gpu": 1},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x3"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasBlockLabel)),
						PodSetSliceSize:             new(int32(4)),
						PodSetSliceRequiredTopology: new(string(tasRackLabel)),
					},
					requests:        map[corev1.ResourceName]int64{"example.com/gpu": 1},
					podSetGroupName: new("sameGroup"),
					count:           7,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 4, Values: []string{"x1"}},
							{Count: 3, Values: []string{"x2"}},
						},
					},
				},
			},
		},
		"partial slice with a leader: the group fits a topology with no spare room": {
			//        b1
			//        |
			//        r1
			//     /     \
			//   x1:2    x2:2
			// leader: 1, workers: 3, sliceSize: 2
			//
			// The 4 pods fit exactly. The whole slice and the trailing worker
			// are placed separately, so the trailing worker is charged for
			// itself rather than for a whole slice, and the group is admitted.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "leader",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasRackLabel)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests:        map[corev1.ResourceName]int64{"example.com/gpu": 1},
					podSetGroupName: new("sameGroup"),
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
				{
					podSetName: "workers",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasRackLabel)),
						PodSetSliceSize:             new(int32(2)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests:        map[corev1.ResourceName]int64{"example.com/gpu": 1},
					podSetGroupName: new("sameGroup"),
					count:           3,
					// x2 holds the whole slice and comes first, so the pods of
					// that slice get the lower ranks and the trailing pod on x1
					// is ranked last.
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x2"}},
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
			},
		},
		"partial slice: a rack with no room for the partial slice is skipped": {
			//            b1
			//        /        \
			//       r1         r2
			//     /    \        |
			//   x1:2   x2:2   x3:6
			// workers: 5, sliceSize: 2, required: rack
			//
			// r1 holds exactly the two whole slices and nothing more, so it
			// cannot hold the partial slice as well and its capacity counts
			// as one slice rather than two. r2 is the only rack that fits the
			// PodSet, and all 5 pods go there.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("6"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "worker",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(string(tasRackLabel)),
						PodSetSliceSize:             new(int32(2)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:    5,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 5, Values: []string{"x3"}},
						},
					},
				},
			},
		},
		"partial slice: descent from block to rack prefers the rack that also holds the partial slice": {
			//            b1
			//        /        \
			//       r1         r2
			//       |        /    \
			//     x1:4     x2:4   x3:2
			// workers: 6, sliceSize: 4, required: block, slices at hostname
			//
			// Both racks hold 1 whole slice, and r1 sorts before r2 because its
			// podCount is smaller (4 < 6). When descending from b1 to the rack
			// level, best-fit must look past r1 to r2 so all 6 pods stay in a
			// single rack rather than splitting across r1 and r2.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "worker",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(string(tasBlockLabel)),
						PodSetSliceSize:             new(int32(4)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:    6,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 4, Values: []string{"x2"}},
							{Count: 2, Values: []string{"x3"}},
						},
					},
				},
			},
		},
		"partial slice: descent from block to rack uses the tighter whole-slice closing rack when an earlier rack already hosts the partial slice": {
			//                 b1
			//          /      |       \
			//        r1       r2      r3
			//      /    \     |       |
			//    x1:8  x2:9  x3:8   x4:15
			// workers: 25, sliceSize: 8, required: block, slices at the rack level
			//
			// r1 takes 2 whole slices (16 pods) and still has room for the 1-pod
			// partial slice (sliceCount[obligationTail] = 2). For the remaining 1 whole
			// slice, best-fit should pick r2 (8 pods) rather than r3 (15 pods), and
			// place the partial slice in r1 (17 pods total, moved last).
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("20")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("9"), corev1.ResourcePods: resource.MustParse("20")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("20")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r3-x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r3").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("15"), corev1.ResourcePods: resource.MustParse("20")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "worker",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(string(tasBlockLabel)),
						PodSetSliceSize:             new(int32(8)),
						PodSetSliceRequiredTopology: new(string(tasRackLabel)),
					},
					requests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:    25,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 8, Values: []string{"x3"}},
							{Count: 8, Values: []string{"x1"}},
							{Count: 9, Values: []string{"x2"}},
						},
					},
				},
			},
		},
		"partial slice: best fit prefers a tighter whole-slice block when both hold the same number of slices with tail": {
			//               b1                        b2
			//        /      |      \             /    |    \
			//       r1      r2     r3           r4    r5   r6
			//       |       |      |            |     |    |
			//     x1:4    x2:4   x3:4         x4:4  x5:4  x6:2
			// workers: 10, sliceSize: 4, required: block, slices at the rack level
			//
			// Both blocks hold 2 whole slices alongside the 2-pod partial
			// slice (sliceCount[obligationTail] = 2), and b1 sorts first because it
			// holds 3 whole slices without the tail (sliceCount[obligationNone] = 3 > 2).
			// Best fit must prefer b2 (10 pods, 2 whole slices) over b1 (12 pods, 3
			// whole slices).
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r3-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r3").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b2-r4-x4").
					Label(tasBlockLabel, "b2").Label(tasRackLabel, "r4").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b2-r5-x5").
					Label(tasBlockLabel, "b2").Label(tasRackLabel, "r5").Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b2-r6-x6").
					Label(tasBlockLabel, "b2").Label(tasRackLabel, "r6").Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "worker",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(string(tasBlockLabel)),
						PodSetSliceSize:             new(int32(4)),
						PodSetSliceRequiredTopology: new(string(tasRackLabel)),
					},
					requests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:    10,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 4, Values: []string{"x4"}},
							{Count: 4, Values: []string{"x5"}},
							{Count: 2, Values: []string{"x6"}},
						},
					},
				},
			},
		},
		"partial slice: the block holding the partial slice is preferred over an equally large one": {
			//                b1                            b2
			//        /    /     \    \              /      |      \
			//      r1     r2    r3    r4          r5      r6      r7
			//      |      |      |     |           |       |       |
			//    x1:4   x2:4   x3:1  x4:1        x5:4    x6:4    x7:2
			// request: 10, sliceSize: 4, required: block, slices at the rack level
			//
			// Both blocks hold 10 pods and two whole slices, and b1 sorts
			// first, but only b2 has a rack with room for the 2 trailing pods.
			// Counting the whole slices alone would pick b1 and leave the
			// trailing pods stranded; reserving a third full slice would reject
			// both blocks, since neither has room for 12 pods in whole slices.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r3-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r3").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r4-x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r4").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b2-r5-x5").
					Label(tasBlockLabel, "b2").Label(tasRackLabel, "r5").Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b2-r6-x6").
					Label(tasBlockLabel, "b2").Label(tasRackLabel, "r6").Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b2-r7-x7").
					Label(tasBlockLabel, "b2").Label(tasRackLabel, "r7").Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "worker",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(string(tasBlockLabel)),
						PodSetSliceSize:             new(int32(4)),
						PodSetSliceRequiredTopology: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:    10,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 4, Values: []string{"x5"}},
							{Count: 4, Values: []string{"x6"}},
							{Count: 2, Values: []string{"x7"}},
						},
					},
				},
			},
		},
		"partial slice: a second block is opened for the partial slice alone": {
			//            b1                 b2
			//        /        \              |
			//       r1         r2            r3
			//       |          |             |
			//     x1:4       x2:4          x3:2
			// request: 10, sliceSize: 4, preferred: block, slices at the rack level
			//
			// b1 holds both whole slices and nothing else, so the partial
			// slice has to open b2. Charging it for a whole slice would need a
			// rack with 4 free slots, which b2 does not have.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b2-r3-x3").
					Label(tasBlockLabel, "b2").Label(tasRackLabel, "r3").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "worker",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasBlockLabel)),
						PodSetSliceSize:             new(int32(4)),
						PodSetSliceRequiredTopology: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:    10,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 4, Values: []string{"x1"}},
							{Count: 4, Values: []string{"x2"}},
							{Count: 2, Values: []string{"x3"}},
						},
					},
				},
			},
		},
		"partial slice: a block passed over by best fit still takes the partial slice": {
			//        b1          b2              b3
			//        |           |           /        \
			//        r1          r2         r3         r4
			//        |           |          |          |
			//      x1:2        x2:4       x3:4       x4:2
			// request: 9, sliceSize: 2, preferred: block, slices at the rack level
			//
			// The four whole slices are taken from b3 and b2, and best fit
			// closes the count with racks that end up exactly full, so neither
			// block has room left for the trailing pod. b1 is the only block
			// that can still take it, and it was passed over while the whole
			// slices were placed, so it is only found if the search for a home
			// for the partial slice looks at every block rather than at
			// those after the one that closed the count.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b2-r2-x2").
					Label(tasBlockLabel, "b2").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b3-r3-x3").
					Label(tasBlockLabel, "b3").Label(tasRackLabel, "r3").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b3-r4-x4").
					Label(tasBlockLabel, "b3").Label(tasRackLabel, "r4").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "worker",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Preferred:                   new(string(tasBlockLabel)),
						PodSetSliceSize:             new(int32(2)),
						PodSetSliceRequiredTopology: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:    9,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 4, Values: []string{"x2"}},
							{Count: 4, Values: []string{"x3"}},
							{Count: 1, Values: []string{"x1"}},
						},
					},
				},
			},
		},
		"partial slice: a PodSet shorter than a slice is placed as one partial slice": {
			//        b1
			//        |
			//        r1
			//        |
			//       x1:3
			// request: 3, sliceSize: 4
			//
			// There are no whole slices, so the PodSet is the partial slice
			// and is placed as a slice of its own size. Reserving a full slice
			// would need a fourth slot that the topology does not have.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("3"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "worker",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(string(tasRackLabel)),
						PodSetSliceSize:             new(int32(4)),
						PodSetSliceRequiredTopology: new(corev1.LabelHostname),
					},
					requests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:    3,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 3, Values: []string{"x1"}},
						},
					},
				},
			},
		},
		"partial slice: the partial slice is moved last when the slice level is above the hostname": {
			//            b1
			//        /        \
			//       r1         r2
			//       |        /    \
			//     x1:2     x2:2   x3:2
			// request: 6, sliceSize: 4, slices at the rack level
			//
			// The whole slice fills r2, and the trailing pods go to r1. r1 sorts
			// before r2, so without reordering the ranks of the whole slice
			// would be split across the two racks. The whole r2 group, which is
			// two assignment entries, has to move ahead of r1.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{"example.com/gpu": resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName: "worker",
					topologyRequest: &kueue.PodSetTopologyRequest{
						Required:                    new(string(tasBlockLabel)),
						PodSetSliceSize:             new(int32(4)),
						PodSetSliceRequiredTopology: new(tasRackLabel),
					},
					requests: map[corev1.ResourceName]int64{"example.com/gpu": 1},
					count:    6,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 2, Values: []string{"x2"}},
							{Count: 2, Values: []string{"x3"}},
							{Count: 2, Values: []string{"x1"}},
						},
					},
				},
			},
		},
		"partial slice: the trailing pods form a partial last slice": {
			//        b1
			//        |
			//        r1
			//    /   |    \
			//  x1:8 x2:4  x3:4
			// request: 10, sliceSize: 4
			//
			// 10 pods is 2 whole slices plus 2 trailing pods. The trailing
			// pods stay together in the last domain of the assignment, so the
			// rank ordering keeps every slice within a single domain.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new(tasBlockLabel),
					PodSetSliceSize:             new(int32(4)),
					PodSetSliceRequiredTopology: new(string(corev1.LabelHostname)),
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    10,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 8, Values: []string{"x1"}},
						{Count: 2, Values: []string{"x2"}},
					},
				},
			}},
		},
		"partial slice: the trailing pods are dropped when the feature is disabled": {
			// Same input as above with the feature off: the partial slice is
			// rounded away and only 8 of the 10 pods are assigned.
			featureGates: map[featuregate.Feature]bool{features.TASPartialSlices: false},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{
					Preferred:                   new(tasBlockLabel),
					PodSetSliceSize:             new(int32(4)),
					PodSetSliceRequiredTopology: new(string(corev1.LabelHostname)),
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    10,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 8, Values: []string{"x1"}},
					},
				},
			}},
		},
		"partial slice replacement: the damaged slice is repaired, not the partial one": {
			//                b1
			//      /         |         \
			//     r1         r2         r3
			//   / | \       /  \       /  \
			// x1 x2 x6     x3  x4     x5  x7
			// ^(NotReady)
			// request: 10, sliceSize: 4, slice topology: rack
			//
			// Racks hold 4 (x1+x2), 4 (x3+x4) and 2 (x5) pods, the last one
			// being the partial slice, while x6 (in r1) and x7 (in r3) are
			// empty spare nodes. Losing x1 leaves r1 two pods short, and both
			// r1 and r3 would satisfy the plain "count + missing is a multiple
			// of the slice size" test. Only r1 is actually damaged, so the
			// replacement pods must land on x6 (in r1) rather than x7 (in r3),
			// and normalizeTailLast keeps x5 (r3) at the end after merging x6.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x6").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r3-x5").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r3").Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r3-x7").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r3").Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			aggregatedDomainUsages: map[tas.TopologyDomainID]resources.Requests{
				"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
				"x2": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
				"x3": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
				"x4": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
				"x5": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
			},
			levels: defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(10).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x2"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x3"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x4"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x5"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required:                    new(tasBlockLabel),
					PodSetSliceSize:             new(int32(4)),
					PodSetSliceRequiredTopology: new(tasRackLabel),
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    10,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 2, Values: []string{"x2"}},
						{Count: 2, Values: []string{"x6"}},
						{Count: 2, Values: []string{"x3"}},
						{Count: 2, Values: []string{"x4"}},
						{Count: 2, Values: []string{"x5"}},
					},
				},
			}},
		},
		"slice-only replacement: replacement pods stay in the rack of the broken slice": {
			// r1: x1, x2, x7 (spare); r2: x3 (NotReady), x4, x5 (spare), x6 (spare)
			// Losing x3 leaves the slice in r2 two pods short. x7 could host both,
			// but is in another rack, so they are spread over x5 and x6.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x5").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x6").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x7").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			aggregatedDomainUsages: map[tas.TopologyDomainID]resources.Requests{
				"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
				"x2": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
				"x3": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
				"x4": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
			},
			levels: defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(8).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x2"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x3"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x4"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x3").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					PodSetSliceRequiredTopology: new(tasRackLabel),
					PodSetSliceSize:             new(int32(4)),
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    8,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 2, Values: []string{"x1"}},
						{Count: 2, Values: []string{"x2"}},
						{Count: 2, Values: []string{"x4"}},
						{Count: 1, Values: []string{"x5"}},
						{Count: 1, Values: []string{"x6"}},
					},
				},
			}},
		},
		"slice-only replacement: fails when the rack of the broken slice has no capacity": {
			// r1: x1, x2, x5 (spare); r2: x3 (NotReady), x4
			// The only spare node is outside the rack of the broken slice.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x5").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			aggregatedDomainUsages: map[tas.TopologyDomainID]resources.Requests{
				"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
				"x2": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
				"x3": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
				"x4": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2}),
			},
			levels: defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(8).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x2"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x3"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x4"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x3").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					PodSetSliceRequiredTopology: new(tasRackLabel),
					PodSetSliceSize:             new(int32(4)),
				},
				requests:   map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:      8,
				wantReason: `topology "default" doesn't allow to fit any of 2 pod(s). Total nodes: 4; excluded: resource "cpu": 1, topologyDomain: 3`,
			}},
		},
		"slice-only replacement: multi-layer slice is repaired in its innermost broken domain": {
			// b1/r1: x1, x2, x6 (spare); b1/r2: x3 (NotReady), x4, x5 (spare)
			// A single missing pod breaks both the block and the rack layer, so no
			// layer can group the replacement and it must stay in r2.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x5").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("x6").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			aggregatedDomainUsages: map[tas.TopologyDomainID]resources.Requests{
				"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1}),
				"x2": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1}),
				"x3": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1}),
				"x4": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1}),
			},
			levels: defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(4).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x2"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x3"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x4"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x3").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasBlockLabel, Size: 4},
						{Topology: tasRackLabel, Size: 2},
					},
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    4,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
						{Count: 1, Values: []string{"x4"}},
						{Count: 1, Values: []string{"x5"}},
					},
				},
			}},
		},
		"multi-layer replacement: replace unhealthy node in incomplete rack slice": {
			//       b1
			//   /        \
			//  r1        r2
			//  /  \    /  |  \
			// x1  x2  x3  x4 x5
			//          ^(NotReady)
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			// Existing assignment: 4 pods in block b1 (2 per rack).
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(4).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x2"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x3"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x4"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x3").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasRackLabel, Size: 2},
					},
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    4,
				// x3 is NotReady → replacement confined to rack r2. BestFit picks x4 (smaller allocatable = tighter fit).
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
						{Count: 2, Values: []string{"x4"}},
					},
				},
			}},
		},
		"multi-node replacement, multi pod-set: replaces the head node within its own pod set and keeps the other pod set": {
			// https://github.com/kubernetes-sigs/kueue/issues/16283
			// The head node-1 (podset-a) is replaced by the spare node-7 in r1.
			// podset-b does not hold the head and is kept, including node-4.
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			nodes: append(slices.Clone(multiPodSetNodes),
				*testingnode.MakeNode("node-7").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "node-7").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			),
			pods:     multiPodSetPods,
			levels:   defaultThreeLevels,
			workload: multiPodSetWorkload.Clone().UnhealthyNodes("node-1", "node-4").Obj(),
			podSets: []PodSetTestCase{
				{
					podSetName:      "podset-a",
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           3,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"node-2"}},
							{Count: 1, Values: []string{"node-3"}},
							{Count: 1, Values: []string{"node-7"}},
						},
					},
				},
				{
					podSetName:      "podset-b",
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           2,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"node-4"}},
							{Count: 1, Values: []string{"node-5"}},
						},
					},
				},
			},
		},
		"multi-node replacement, multi pod-set: replaces the head node in the second pod set and keeps the first": {
			// The head node-4 (podset-b) is replaced by node-6 in r2.
			// podset-a does not hold the head and is kept, including node-1.
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			nodes:        multiPodSetNodes,
			pods:         multiPodSetPods,
			levels:       defaultThreeLevels,
			workload:     multiPodSetWorkload.Clone().UnhealthyNodes("node-4", "node-1").Obj(),
			podSets: []PodSetTestCase{
				{
					podSetName:      "podset-a",
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           3,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"node-1"}},
							{Count: 1, Values: []string{"node-2"}},
							{Count: 1, Values: []string{"node-3"}},
						},
					},
				},
				{
					podSetName:      "podset-b",
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           2,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"node-5"}},
							{Count: 1, Values: []string{"node-6"}},
						},
					},
				},
			},
		},
		"multi-node replacement, multi pod-set: an unreplaceable head node blocks replacing a later node in another pod set": {
			// https://github.com/kubernetes-sigs/kueue/pull/12344#discussion_r4108013684
			// The head node-1 cannot be replaced since r1 is full, so node-4 is
			// not attempted even though node-6 in r2 would fit. podset-b is
			// listed first because a failing PodSet returns early.
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			nodes:        multiPodSetNodes,
			pods:         multiPodSetPods,
			levels:       defaultThreeLevels,
			workload:     multiPodSetWorkload.Clone().UnhealthyNodes("node-1", "node-4").Obj(),
			podSets: []PodSetTestCase{
				{
					podSetName:      "podset-b",
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           2,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"node-4"}},
							{Count: 1, Values: []string{"node-5"}},
						},
					},
				},
				{
					podSetName:      "podset-a",
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           3,
					wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
						`; all pods must fit in a single "cloud.com/topology-rack" topology domain` +
						`. Total nodes: 4; excluded: resource "cpu": 2, topologyDomain: 2`,
				},
			},
		},
		"multi-node replacement: reusing a node already in the assignment is allowed": {
			// https://github.com/kubernetes-sigs/kueue/pull/12344#discussion_r3457906799
			// The only replacement capacity spans an already assigned node and a new node.
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			levels:       []string{tasBlockLabel, corev1.LabelHostname},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1").
					Label(tasBlockLabel, "block-1").Label(corev1.LabelHostname, "node-1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("node-2").
					Label(tasBlockLabel, "block-1").Label(corev1.LabelHostname, "node-2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("6"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("node-3").
					Label(tasBlockLabel, "block-1").Label(corev1.LabelHostname, "node-3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("pod-0", "test-ns").NodeName("node-2").Request(corev1.ResourceCPU, "1").Obj(),
				*testingpod.MakePod("pod-1", "test-ns").NodeName("node-2").Request(corev1.ResourceCPU, "1").Obj(),
				*testingpod.MakePod("pod-2", "test-ns").NodeName("node-2").Request(corev1.ResourceCPU, "1").Obj(),
				*testingpod.MakePod("pod-3", "test-ns").NodeName("node-2").Request(corev1.ResourceCPU, "1").Obj(),
			},
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(8).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 4, Values: []string{"node-1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 4, Values: []string{"node-2"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("node-1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    8,
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 6, Values: []string{"node-2"}},
						{Count: 2, Values: []string{"node-3"}},
					},
				},
			}},
		},
		"multi-node replacement: rejects an unknown required rack before unhealthy status catches up": {
			// node-2 is absent from the snapshot before the node controller
			// appends it to UnhealthyNodes, so the required rack cannot be determined.
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			levels:       []string{tasRackLabel, corev1.LabelHostname},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1").
					Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "node-1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("node-2").
					Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "node-2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("node-3").
					Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "node-3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(2).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"node-2"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("node-1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasRackLabel),
				},
				requests:   map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:      2,
				wantReason: "cannot replace the node: required topology domain of the remaining assignment cannot be determined",
			}},
		},
		"multi-node replacement: surviving node pins replacement to its required rack": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			nodes: append([]corev1.Node{
				*testingnode.MakeNode("x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			}, partialFailureNodes...),
			levels:   defaultThreeLevels,
			workload: partialFailureWorkload.Clone().Obj(),
			pods:     partialFailurePods,
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           3,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x3"}},
						{Count: 1, Values: []string{"x5"}},
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
		},
		"multi-node replacement: surviving node prevents using capacity outside its required rack": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			nodes:        partialFailureNodes,
			levels:       defaultThreeLevels,
			workload:     partialFailureWorkload.Clone().Obj(),
			pods:         partialFailurePods,
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           3,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "cloud.com/topology-rack" topology domain` +
					`. Total nodes: 2; excluded: resource "cpu": 1, topologyDomain: 1`,
			}},
		},
		"multi-node replacement: missing tail still fails the stale check when gate is disabled": {
			// x2 is recorded as unhealthy, so it is not ignored like an unrecorded missing node.
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: false},
			nodes:        partialFailureNodes,
			levels:       defaultThreeLevels,
			workload:     partialFailureWorkload.Clone().Obj(),
			pods:         partialFailurePods,
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           3,
				wantReason:      "Cannot replace the node, because the existing topologyAssignment is invalid, as it contains the stale domain x2",
			}},
		},
		"node replacement: a cordoned node missing from the snapshot does not make the assignment stale when gate is disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: false},
			nodes:        cordonedNodeReplacementNodes,
			levels:       defaultThreeLevels,
			workload:     cordonedNodeReplacementWorkload.Clone().Obj(),
			pods:         cordonedNodeReplacementPods,
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           3,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x3"}},
						{Count: 1, Values: []string{"x4"}},
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
		},
		"node replacement: a cordoned node missing from the snapshot does not make the assignment stale when gate is enabled": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			nodes:        cordonedNodeReplacementNodes,
			levels:       defaultThreeLevels,
			workload:     cordonedNodeReplacementWorkload.Clone().Obj(),
			pods:         cordonedNodeReplacementPods,
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           3,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x3"}},
						{Count: 1, Values: []string{"x4"}},
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
		},
		"multi-node replacement: rejects an unknown required rack when all assigned nodes are unhealthy": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			nodes:        partialFailureNodes[1:],
			levels:       defaultThreeLevels,
			workload:     partialFailureWorkload.Clone().UnhealthyNodes("x1", "x2", "x5").Obj(),
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           3,
				wantReason:      "cannot replace the node: required topology domain of the remaining assignment cannot be determined",
			}},
		},
		"multi-node replacement: preferred rack allows replacement when all assigned nodes are missing": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			nodes:        partialFailureNodes[1:],
			levels:       defaultThreeLevels,
			workload:     partialFailureWorkload.Clone().UnhealthyNodes("x1", "x2", "x5").Obj(),
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Preferred: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           3,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x4"}},
						{Count: 1, Values: []string{"x2"}},
						{Count: 1, Values: []string{"x5"}},
					},
				},
			}},
		},
		"multi-node replacement: required rack allows moving the entire assignment": {
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: true},
			nodes:        partialFailureNodes[1:],
			levels:       defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x1").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           1,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x4"}},
					},
				},
			}},
		},
		"multi-layer replacement: replacement fails when no capacity in incomplete slice domain": {
			//       b1
			//   /        \
			//  r1        r2
			//  /  \    /    \
			// x1  x2  x3    x4
			//          ^(NotReady)
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(4).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x2"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x3"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x4"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x3").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasRackLabel, Size: 2},
					},
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    4,
				// x3 is NotReady, x4 has insufficient CPU (500m < 1000m request) → no node available in r2 for replacement.
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "cloud.com/topology-block" topology domain` +
					`. Total nodes: 3; excluded: resource "cpu": 1, topologyDomain: 2`,
			}},
		},
		"multi-layer replacement: 3-layer: innermost broken domain confines replacement to correct switch": {
			// Topology: block → rack → switch → hostname
			//                    b1
			//              /            \
			//            r1              r2
			//          /    \          /    \
			//        s1      s2      s3      s4
			//       / \     / \     / \     / \
			//      x1 x2  x3 x4  x5  x6  x7  x8
			//              ^(NotReady)
			//
			// Constraints: [{rack: 8}, {switch: 4}, {hostname: 2}], Required: block
			// Initial: 16 pods (2 per host). x3 dies → tr.Count = 2.
			//   2 % 8 ≠ 0 → rack constraint broken (outermost)
			//   2 % 4 ≠ 0 → switch constraint broken (innermost broken)
			//   2 % 2 = 0 → hostname constraint satisfied
			//
			// BUG without fix: requiredReplacementDomain uses outermost constraint
			// (rack, constraints[0]) → domain = rack r1 ("b1,r1").
			// belongsToRequiredDomain admits all hosts in r1 (x1, x2, x4).
			// x1 has tighter fit (allocatable=4) than x4
			// (allocatable=8) → BestFit picks x1 (in switch s1!) over x4 (in s2).
			// Result: x1(4) — replacement lands in WRONG switch. ✗
			//
			// With fix: uses innermost broken constraint (switch) → domain = switch s2
			// ("b1,r1,s2"). Only x4 is eligible. Result: x4(4). ✓
			levels: []string{tasBlockLabel, tasRackLabel, tasSwitchLabel, corev1.LabelHostname},
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-s1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(tasSwitchLabel, "s1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-s1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(tasSwitchLabel, "s1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-s2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(tasSwitchLabel, "s2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("b1-r1-s2-x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(tasSwitchLabel, "s2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-s3-x5").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(tasSwitchLabel, "s3").Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-s3-x6").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(tasSwitchLabel, "s3").Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-s4-x7").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(tasSwitchLabel, "s4").Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-s4-x8").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(tasSwitchLabel, "s4").Label(corev1.LabelHostname, "x8").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			// 16 pods: 2 per host. r1: s1(x1+x2)=4 + s2(x3+x4)=4 = 8.
			// r2: s3(x5+x6)=4 + s4(x7+x8)=4 = 8. All constraints satisfied.
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(16).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x2"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x3"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x4"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x5"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x6"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x7"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x8"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x3").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasRackLabel, Size: 8},
						{Topology: tasSwitchLabel, Size: 4},
						{Topology: corev1.LabelHostname, Size: 2},
					},
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    16,
				// With fix: domain = switch s2. Only x4 eligible. x4(4). ✓
				wantAssignment: &tas.TopologyAssignment{
					Levels: []string{corev1.LabelHostname},
					Domains: []tas.TopologyDomainAssignment{
						{Count: 2, Values: []string{"x1"}},
						{Count: 2, Values: []string{"x2"}},
						{Count: 4, Values: []string{"x4"}},
						{Count: 2, Values: []string{"x5"}},
						{Count: 2, Values: []string{"x6"}},
						{Count: 2, Values: []string{"x7"}},
						{Count: 2, Values: []string{"x8"}},
					},
				},
			}},
		},
		"multi-layer replacement: 2-layer: sliceSize=2 prevents scattered single-pod placement across hosts": {
			// Topology: block → rack → hostname
			//       b1
			//   /        \
			//  r1         r2
			//  /  \    /  |  \
			// x1  x2  x3 x4  x5
			//          ^(NotReady)
			//
			// Constraints: [{rack: 4}, {hostname: 2}], Required: block
			// Initial: 8 pods, 2 per host on x1-x4. After x3 dies → tr.Count = 2.
			//   2 % 4 ≠ 0 → rack constraint broken → domain = r2
			//   2 % 2 = 0 → hostname constraint satisfied
			//
			// x4 and x5 each have insufficient CPU to fit a pair of pods (2 CPU).
			//
			// BUG without fix: effectiveSliceSize hardcoded to 1.
			// sliceSize=1 places 2 individual pods. No single host fits 2,
			// so BestFit goes to rack level and scatters: x4(1), x5(1).
			// Hostname grouping constraint (size 2) is violated.
			//
			// With fix: effectiveSliceSize = 2. sliceSize=2 needs one host
			// that can fit 2 pods. Neither x4 nor x5 can. Replacement correctly
			// fails rather than silently violating the topology constraint.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x5").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(8).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x2"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x3"}}).
							Domain(tas.TopologyDomainAssignment{Count: 2, Values: []string{"x4"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x3").
				Obj(),
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasRackLabel, Size: 4},
						{Topology: corev1.LabelHostname, Size: 2},
					},
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    8,
				// With fix: sliceSize=2, no host in r2 can fit a pair → correctly fails.
				// Without fix: sliceSize=1, scatters x4(1)+x5(1) → wrongly succeeds.
				wantReason: `topology "default" doesn't allow to fit any of 1 slice(s)` +
					`; all pods must fit in a single "cloud.com/topology-block" topology domain` +
					`. Total nodes: 4; excluded: topologyDomain: 2`,
			}},
		},
		"multi-layer replacement: sibling-flavor aggregatedDomainUsages on replacement candidate blocks the replacement": {
			//       b1
			//   /        \
			//  r1        r2
			//  /  \    /    \
			// x1  x2  x3    x4
			//          ^(NotReady)
			//
			// x4 has 1 CPU allocatable. priorFlavorUsage drives a sibling
			// TASFlavorCache's addUsage that consumes 1 CPU on x4 through
			// the real write path. The harness clones the resulting shared
			// map into tc.aggregatedDomainUsages. x4 is the only candidate in r2 for
			// replacing x3, and its effective capacity is 0 CPU, so
			// replacement must fail with the no-capacity reason.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r1").Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					NotReady().Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label(tasBlockLabel, "b1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).
					Ready().Obj(),
			},
			levels: defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("test-wl", "test-ns").
				Admission(utiltestingapi.MakeAdmission("test-cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(4).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x2"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x3"}}).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x4"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x3").
				Obj(),
			priorFlavorUsage: []workload.TopologyDomainRequests{
				{
					Values:            []string{"x4"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
					Count:             1,
				},
			},
			podSets: []PodSetTestCase{{
				podSetName: "main",
				topologyRequest: &kueue.PodSetTopologyRequest{
					Required: new(tasBlockLabel),
					PodsetSliceRequiredTopologyConstraints: []kueue.PodsetSliceRequiredTopologyConstraint{
						{Topology: tasRackLabel, Size: 2},
					},
				},
				requests: map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:    4,
				wantReason: `topology "default" doesn't allow to fit any of 1 pod(s)` +
					`; all pods must fit in a single "cloud.com/topology-block" topology domain` +
					`. Total nodes: 3; excluded: resource "cpu": 1, topologyDomain: 2`,
			}},
		},

		// Topology spreading. The rules limit how many Workloads matching the
		// spreading selector may occupy one domain: a domain is over its
		// allowance once
		//
		//	count_in_domain >= maxShareAllowingPlacement * count_in_parent_domain + 1
		//
		// (the +1 is what lets the first Workloads of a set be placed while
		// every domain would otherwise look over its share). A Required rule
		// excludes such domains, a Preferred rule only deprioritizes them.
		"topology spreading: no rules, plain best-fit placement": {
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{{
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x1"}}},
				},
			}},
		},
		"topology spreading: cold start, no matching Workload placed yet": {
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x1"}}},
				},
			}},
		},
		"topology spreading: Required rule bans the over-allowance domain": {
			// b1 holds 3 of the 4 matching Workloads, over the 34% allowance;
			// b2 holds 1 and is still under it.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 4, ByDomain: map[tas.TopologyDomainID]int32{"b1": 3, "b2": 1}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x3"}}},
				},
			}},
		},
		"topology spreading: an over-allowance domain loses to an empty one": {
			// b2 alone accounts for 100% of the 1 matching Workload placed so
			// far, over the 50% allowance, so it is banned; b1 and b3 are
			// both still empty and tied, so placement picks the first empty
			// domain (b1) rather than opening b3.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.5"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 1, ByDomain: map[tas.TopologyDomainID]int32{"b2": 1}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x1"}}},
				},
			}},
		},
		"topology spreading: Required rule with every domain over its allowance fails": {
			// Each of the 3 matching Workloads spans all 3 blocks, so no block
			// may take another one. Required means the Workload waits.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 3, ByDomain: map[tas.TopologyDomainID]int32{"b1": 3, "b2": 3, "b3": 3}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantReason:      `topology spreading excludes all topology domains at level: cloud.com/topology-block`,
			}},
		},
		"topology spreading: Required rule fails when only the over-allowance domain has capacity": {
			// b1 is the only block that can hold 2 CPU pods, and it is over
			// its allowance, so the remaining domains cannot fit the PodSet.
			nodes:  spreadingNodesOnlyB1Fits,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 3, ByDomain: map[tas.TopologyDomainID]int32{"b1": 3}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000},
				count:           2,
				wantReason: `topology "default" doesn't allow to fit any of 2 pod(s)` +
					`; all pods must fit in a single "cloud.com/topology-block" topology domain` +
					`. Total nodes: 6; excluded: resource "cpu": 4` +
					`; topology spreading excluded 1 topology domain(s) at level: cloud.com/topology-block`,
			}},
		},
		"topology spreading: Preferred rule only deprioritizes the over-allowance domain": {
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModePreferred}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 4, ByDomain: map[tas.TopologyDomainID]int32{"b1": 3, "b2": 1}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x3"}}},
				},
			}},
		},
		"topology spreading: the least occupied domain wins once all of them are over the allowance": {
			// Preferred means placement happens anyway, but it should still
			// even out the skew: with all three blocks over the 20% allowance,
			// the one holding the fewest matching Workloads takes the PodSet,
			// rather than whichever the capacity-driven order puts first.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.2"), EnforcementMode: tas.TopologySpreadingEnforcementModePreferred}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 15, ByDomain: map[tas.TopologyDomainID]int32{"b1": 6, "b2": 5, "b3": 4}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x5"}}},
				},
			}},
		},
		"topology spreading: the least occupied domain wins over a tighter fitting one": {
			// As above, but the blocks are no longer identically sized: b1,
			// the most occupied block, is also the tightest fit for the
			// PodSet. BestFit alone would take it, which would place the next
			// group exactly where the rule is most strained. The spreading
			// order has to survive the capacity optimization, so b3 wins.
			nodes:  spreadingNodesB1Tightest,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.2"), EnforcementMode: tas.TopologySpreadingEnforcementModePreferred}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 15, ByDomain: map[tas.TopologyDomainID]int32{"b1": 6, "b2": 5, "b3": 4}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x5"}}},
				},
			}},
		},
		"topology spreading: BestFit still picks the tightest domain among equally ranked ones": {
			// The counterpart of the case above: all three blocks hold the
			// same number of matching Workloads, so spreading has no
			// preference between them and must not stand in the way of
			// packing. The tightest fitting block, b1, takes the PodSet.
			nodes:  spreadingNodesB1Tightest,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.2"), EnforcementMode: tas.TopologySpreadingEnforcementModePreferred}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 15, ByDomain: map[tas.TopologyDomainID]int32{"b1": 5, "b2": 5, "b3": 5}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
		},
		"topology spreading: Preferred rule still uses the over-allowance domain if it is the only one with capacity": {
			nodes:  spreadingNodesOnlyB1Fits,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModePreferred}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 3, ByDomain: map[tas.TopologyDomainID]int32{"b1": 3}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels: defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{
						{Count: 1, Values: []string{"x1"}},
						{Count: 1, Values: []string{"x2"}},
					},
				},
			}},
		},
		"topology spreading: rule above the requested topology level still constrains placement": {
			// The PodSet requires a rack while the rule spreads over blocks:
			// the racks of the banned b1 must not be considered either.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 4, ByDomain: map[tas.TopologyDomainID]int32{"b1": 3, "b2": 1}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x3"}}},
				},
			}},
		},
		"topology spreading: rule below the requested topology level is rejected": {
			// The whole PodSet group lands in a single block, so it takes
			// whichever racks it needs there - a rack rule cannot be honoured,
			// and the Workload must not be placed as if it were. This holds
			// for a Preferred rule too: a rule must never name a level below
			// the requested one.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasRackLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantReason:      "topology spreading level cloud.com/topology-rack is below the podset topology cloud.com/topology-block",
			}},
		},
		"topology spreading: rule naming a level absent from the topology is ignored": {
			// A fleet-wide annotation must not make a Workload unschedulable
			// on a flavor whose topology lacks the level it spreads over.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{
					TopologyKey:               "cloud.com/datacenter",
					MaxShareAllowingPlacement: resource.MustParse("0.01"),
					EnforcementMode:           tas.TopologySpreadingEnforcementModeRequired,
				}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 4, ByDomain: map[tas.TopologyDomainID]int32{"b1": 4}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x1"}}},
				},
			}},
		},
		"topology spreading: two rules constrain the block and the rack": {
			// b1 holds 6 of 10 matching Workloads, over the 50% block
			// allowance, so all of its racks are out - including b1/r1, which
			// is under the rack allowance and would otherwise be the tightest
			// fit. Within b2, rack r1 holds 3 of b2's 4 Workloads, over the
			// 50% rack allowance, so r2 takes the PodSet.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {
					{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.5"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired},
					{TopologyKey: tasRackLabel, MaxShareAllowingPlacement: resource.MustParse("0.5"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired},
				},
			},
			spreadCounts: PodSetGroupNameToTreeCount{
				spreadKeyForPodSetName("main"): {Total: 10, ByDomain: map[tas.TopologyDomainID]int32{"b1": 6, "b1,r1": 2, "b1,r2": 4, "b2": 4, "b2,r1": 3, "b2,r2": 1}},
			},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x4"}}},
				},
			}},
		},
		"topology spreading: a Required block rule combines with a Preferred rack rule": {
			// Same counts as above: b2/r1 is only deprioritized now, but b2/r2
			// still satisfies the preference, so the placement is unchanged.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {
					{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.5"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired},
					{TopologyKey: tasRackLabel, MaxShareAllowingPlacement: resource.MustParse("0.5"), EnforcementMode: tas.TopologySpreadingEnforcementModePreferred},
				},
			},
			spreadCounts: PodSetGroupNameToTreeCount{
				spreadKeyForPodSetName("main"): {Total: 10, ByDomain: map[tas.TopologyDomainID]int32{"b1": 6, "b1,r1": 2, "b1,r2": 4, "b2": 4, "b2,r1": 3, "b2,r2": 1}},
			},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x4"}}},
				},
			}},
		},
		"topology spreading: a Preferred rule above the requested topology level steers the placement": {
			// b1 is over its allowance, and a Preferred rule cannot exclude it,
			// so the racks of b1 must still lose to the racks of a block that
			// is within its allowance - even though no rule names the rack
			// level at all.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModePreferred}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 3, ByDomain: map[tas.TopologyDomainID]int32{"b1": 3}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x3"}}},
				},
			}},
		},
		"topology spreading: the block rule outranks the rack rule": {
			// The two rules disagree. Judged on racks alone, b1/r2 is unused
			// and would be taken first, but b1 is over its block allowance, so
			// the coarser rule picks the block: b2, which is within its
			// allowance and, unlike the untouched b3, already holds part of
			// the group (bin-packing). The rack rule then only chooses between
			// b2's own racks, and r1 is over its share of b2, leaving r2.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {
					{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModePreferred},
					{TopologyKey: tasRackLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModePreferred},
				},
			},
			spreadCounts: PodSetGroupNameToTreeCount{
				spreadKeyForPodSetName("main"): {Total: 10, ByDomain: map[tas.TopologyDomainID]int32{"b1": 6, "b1,r1": 6, "b2": 3, "b2,r1": 3}},
			},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           2,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x4"}}},
				},
			}},
		},
		"topology spreading: PodSet groups are constrained independently": {
			// group-a is banned from b1 and group-b from b2, so the two groups
			// end up in different blocks even though both would pick b1.
			nodes:  spreadingNodes,
			levels: defaultThreeLevels,
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForGroupName("group-a"): {
					{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired},
				},
				spreadKeyForGroupName("group-b"): {
					{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired},
				},
			},
			spreadCounts: PodSetGroupNameToTreeCount{
				spreadKeyForGroupName("group-a"): {Total: 3, ByDomain: map[tas.TopologyDomainID]int32{"b1": 3}},
				spreadKeyForGroupName("group-b"): {Total: 3, ByDomain: map[tas.TopologyDomainID]int32{"b2": 3}},
			},
			podSets: []PodSetTestCase{
				{
					podSetName:      "a",
					podSetGroupName: new("group-a"),
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           2,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x3"}}},
					},
				},
				{
					podSetName:      "b",
					podSetGroupName: new("group-b"),
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           2,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"x1"}}},
					},
				},
			},
		},
		"topology spreading: not applied when replacing a node of an admitted Workload": {
			// Spreading is a scheduling-time decision: an admitted Workload is
			// never pulled out of a domain that went over its allowance, so it
			// must not be denied a replacement node there either.
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			workload: utiltestingapi.MakeWorkload("wl", "ns").
				Admission(utiltestingapi.MakeAdmission("cq", "main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(defaultOneLevel).
							Domain(tas.TopologyDomainAssignment{Count: 1, Values: []string{"x1"}}).
							Obj()).
						Obj()).
					Obj()).
				UnhealthyNodes("x1").
				Obj(),
			spreadingRules: map[tas.PodSetGroupKey][]tas.SpreadingRule{
				spreadKeyForPodSetName("main"): {{TopologyKey: tasBlockLabel, MaxShareAllowingPlacement: resource.MustParse("0.34"), EnforcementMode: tas.TopologySpreadingEnforcementModeRequired}},
			},
			spreadCounts: PodSetGroupNameToTreeCount{spreadKeyForPodSetName("main"): {Total: 4, ByDomain: map[tas.TopologyDomainID]int32{"b1": 4}}},
			podSets: []PodSetTestCase{{
				podSetName:      "main",
				topologyRequest: &kueue.PodSetTopologyRequest{Required: new(corev1.LabelHostname)},
				requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
				count:           1,
				wantAssignment: &tas.TopologyAssignment{
					Levels:  defaultOneLevel,
					Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x2"}}},
				},
			}},
		},
		"rack required packs smaller parent block first, preserving larger block for block-required podset": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						"nvidia.com/gpu":    resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x2").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						"nvidia.com/gpu":    resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b2-r1-x3").
					Label(tasBlockLabel, "b2").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						"nvidia.com/gpu":    resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			levels: defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName:      "rack-job",
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
					requests:        map[corev1.ResourceName]int64{"nvidia.com/gpu": 1},
					count:           8,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 8, Values: []string{"x3"}}},
					},
				},
				{
					podSetName:      "block-job",
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasBlockLabel)},
					requests:        map[corev1.ResourceName]int64{"nvidia.com/gpu": 1},
					count:           12,
					wantAssignment: &tas.TopologyAssignment{
						Levels: defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{
							{Count: 8, Values: []string{"x1"}},
							{Count: 4, Values: []string{"x2"}},
						},
					},
				},
			},
		},
		"rack required falls back to alphabetical block order when TASAncestorCapacityTieBreak is disabled": {
			featureGates: map[featuregate.Feature]bool{features.TASAncestorCapacityTieBreak: false},
			nodes:        defaultNodes,
			levels:       defaultThreeLevels,
			podSets: []PodSetTestCase{
				{
					podSetName:      "rack-job",
					topologyRequest: &kueue.PodSetTopologyRequest{Required: new(tasRackLabel)},
					requests:        map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000},
					count:           1,
					wantAssignment: &tas.TopologyAssignment{
						Levels:  defaultOneLevel,
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x3"}}},
					},
				},
			},
		},
	}
	for name, tc := range cases {
		for _, enableVectorizedRequests := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				ctx, log := utiltesting.ContextWithLog(t)
				features.SetFeatureGateDuringTest(t, features.VectorizedResourceRequests, enableVectorizedRequests)
				features.SetFeatureGatesDuringTest(t, tc.featureGates)
				if len(tc.spreadingRules) > 0 {
					features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, true)
				}

				initialObjects := make([]client.Object, 0)
				for i := range tc.nodes {
					initialObjects = append(initialObjects, &tc.nodes[i])
				}
				for i := range tc.pods {
					initialObjects = append(initialObjects, &tc.pods[i])
				}
				initialObjects = append(initialObjects, tc.draObjects...)
				clientBuilder := utiltesting.NewClientBuilder()
				clientBuilder.WithObjects(initialObjects...)
				_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
				_ = utiltesting.AsIndexer(clientBuilder).IndexField(ctx, &resourcev1.DeviceClass{},
					coreindexer.DeviceClassExtendedResourceNameIndex, coreindexer.IndexDeviceClassExtendedResourceName)
				client := clientBuilder.Build()

				tasCache := NewTASCache(client, resources.NewResourceFormatter())
				for i := range tc.nodes {
					tasCache.SyncNode(&tc.nodes[i])
				}

				topologyInformation := topologyInformation{
					Levels: tc.levels,
				}
				flavorInformation := flavorInformation{
					TopologyName: "default",
					NodeLabels:   tc.nodeLabels,
				}
				for _, pod := range tc.pods {
					tasCache.UpdateNonTASUsage(&pod, log)
				}
				tasFlavorCache := tasCache.NewTASFlavorCache(topologyInformation, flavorInformation)
				if len(tc.priorOwnUsage) > 0 {
					tasFlavorCache.addUsage(log, "prior-wl", tc.priorOwnUsage)
				}

				siblingCache := tasCache.NewTASFlavorCache(topologyInformation, flavorInformation)
				if len(tc.priorFlavorUsage) > 0 {
					siblingCache.addUsage(log, "prior-wl", tc.priorFlavorUsage)
				}
				tc.aggregatedDomainUsages = maps.Clone(tc.aggregatedDomainUsages)
				if tc.aggregatedDomainUsages == nil {
					tc.aggregatedDomainUsages = make(map[tas.TopologyDomainID]resources.Requests, len(siblingCache.usage))
				}
				for domainID, usage := range siblingCache.usage {
					tc.aggregatedDomainUsages[domainID] = usage.Clone()
				}

				var aggregatedDomainUsage map[tas.TopologyDomainID]resources.Requests
				if tas.IsLowestLevelHostname(tasFlavorCache.topology.Levels) {
					aggregatedDomainUsage = tc.aggregatedDomainUsages
				}
				nodesSnapshot := tasCache.nodesCache.snapshot()
				nativeEvaluator := newNativeNodeEvaluator(nodesSnapshot)
				var draChecker *schddra.Checker
				if len(tc.draObjects) > 0 || features.Enabled(features.KueueDRADeviceFeasibility) {
					draChecker = schddra.NewChecker(client, &schddra.CELCache{}, true, schddra.SnapshotState{})
					nativeEvaluator = draChecker.WrapNodeFeasibilityEvaluator(nativeEvaluator)
				}
				snapshot, err := tasFlavorCache.snapshot(
					ctx,
					log,
					nodesSnapshot,
					aggregatedDomainUsage,
				)
				if err != nil {
					t.Fatalf("TASFlavorSnapshot creation failed: %v", err)
				}
				flavorTASRequests := make([]TASPodSetRequests, 0, len(tc.podSets))
				wantResult := make(TASAssignmentsResult)
				for _, ps := range tc.podSets {
					var affinity *corev1.Affinity
					if ps.nodeAffinity != nil {
						affinity = &corev1.Affinity{
							NodeAffinity: ps.nodeAffinity,
						}
					}
					// Mirror the group name onto the PodSet, as the flavor assigner
					// does: TASPodSetRequests.PodSetGroupName is a copy of the
					// PodSet's own group name, and grouping is keyed off the PodSet.
					topologyRequest := ps.topologyRequest
					if ps.podSetGroupName != nil {
						if topologyRequest == nil {
							topologyRequest = &kueue.PodSetTopologyRequest{}
						} else {
							topologyRequest = topologyRequest.DeepCopy()
						}
						topologyRequest.PodSetGroupName = ps.podSetGroupName
					}
					// Extended resources are read off the containers. They are absent
					// from SinglePodRequests because the flavor assigner delegates a
					// DRA-backed one to the device check before building these requests.
					var containers []corev1.Container
					if len(ps.containerRequests) > 0 {
						containers = []corev1.Container{{
							Name:      "c",
							Resources: corev1.ResourceRequirements{Requests: ps.containerRequests},
						}}
					}
					tasInput := TASPodSetRequests{
						PodSet: &kueue.PodSet{
							Name:            kueue.NewPodSetReference(ps.podSetName),
							TopologyRequest: topologyRequest,
							Template: corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Tolerations:    ps.tolerations,
									NodeSelector:   ps.nodeSelector,
									Affinity:       affinity,
									ResourceClaims: ps.resourceClaims,
									Containers:     containers,
								},
							},
						},
						PodSetUpdates:      ps.podSetUpdates,
						SinglePodRequests:  resources.NewRequestsFromMap(ps.requests),
						Count:              ps.count,
						PreviousAssignment: ps.previousAssignment,
					}
					if len(ps.draBackedRequests) > 0 {
						undelegated := resources.NewRequestsFromMap(ps.requests).Clone()
						names := slices.Sorted(maps.Keys(ps.draBackedRequests))
						for _, name := range names {
							undelegated.Set(name, resources.NewAmount(ps.draBackedRequests[name]))
						}
						tasInput.DRADelegation = &DRADelegation{Resources: names, Undelegated: undelegated}
					}
					if ps.podSetGroupName != nil {
						tasInput.PodSetGroupName = ps.podSetGroupName
					}
					if ps.topologyRequest == nil {
						tasInput.Implied = true
					}
					flavorTASRequests = append(flavorTASRequests, tasInput)

					wantPodSetResult := tasPodSetAssignmentResult{
						FailureReason: ps.wantReason,
					}
					if ps.wantAssignment != nil {
						wantPodSetResult.TopologyAssignment = ps.wantAssignment
					}
					wantResult[kueue.NewPodSetReference(ps.podSetName)] = wantPodSetResult
				}
				findOpts := []FindTopologyAssignmentsOption{WithNodeFeasibilityEvaluator(nativeEvaluator), WithDRAChecker(draChecker)}
				if tc.workload != nil || len(tc.spreadingRules) > 0 {
					wlObj := tc.workload
					if wlObj == nil {
						wlObj = utiltestingapi.MakeWorkload("wl", "ns").Obj()
					}
					wlInfo := workload.NewInfo(log, wlObj)
					for group, rules := range tc.spreadingRules {
						if wlInfo.TopologySpreading == nil {
							wlInfo.TopologySpreading = make(map[tas.PodSetGroupKey]*tas.SpreadingSpec, len(tc.spreadingRules))
						}
						wlInfo.TopologySpreading[group] = &tas.SpreadingSpec{Rules: rules}
					}
					findOpts = append(findOpts, WithWorkloadInfo(wlInfo))
				}
				if tc.spreadCounts != nil {
					findOpts = append(findOpts, WithTopologySpreadCounts(tc.spreadCounts))
				}
				gotResult := snapshot.FindTopologyAssignmentsForFlavor(ctx, flavorTASRequests, findOpts...)
				if diff := cmp.Diff(wantResult, gotResult); diff != "" {
					t.Errorf("unexpected topology assignment (-want,+got): %s", diff)
				}
			})
		}
	}
}
