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

package deepintegration

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

const (
	excludedFlavorLabel = "tas-node"
	excludedFitNode     = "excluded-fit"
	excludedOutNode     = "excluded-out"
	excludedFlavor      = "excluded-flavor"
	excludedCQ          = "excluded-cq"
	excludedLQ          = "excluded-lq"
	excludedTopology    = "excluded-topology"
)

func nodeCapacity(cpu string) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:  resource.MustParse(cpu),
		corev1.ResourcePods: resource.MustParse("10"),
	}
}

var _ = ginkgo.Describe("Excluded topology nodes", func() {
	var (
		ns       *corev1.Namespace
		topology *kueue.Topology
		flavor   *kueue.ResourceFlavor
		cq       *kueue.ClusterQueue
		nodes    []*corev1.Node
	)

	ginkgo.BeforeEach(func() {
		nodes = nil
		cq = nil
		flavor = nil
		topology = nil
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "was-excluded-node-")
	})

	ginkgo.AfterEach(func() {
		if ns != nil {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		}
		if cq != nil {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		}
		if flavor != nil {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
		}
		for _, n := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, n, true)
		}
		if topology != nil {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		}
	})

	// runExcludedNode admits a 1 CPU Workload on the ready topology Node and
	// leaves a 4 CPU Workload pending. The larger Node is outside the snapshot.
	// Four CPU fits only that Node, so the pending message is Insufficient cpu
	// plus the topology filter. A placement on the excluded Node is reported as
	// "pod placement includes nodes outside the flavor topology".
	runExcludedNode := func(levels []string, requestLevel string, fit, outside func(*testingnode.NodeWrapper) *testingnode.NodeWrapper, tolerations ...corev1.Toleration) {
		topology = utiltestingapi.MakeTopology(excludedTopology).Levels(levels...).Obj()
		behavioral.MustCreate(ctx, k8sClient, topology)

		created := []corev1.Node{
			*fit(testingnode.MakeNode(excludedFitNode).
				Label(excludedFlavorLabel, "true").
				Label(corev1.LabelHostname, excludedFitNode).
				StatusAllocatable(nodeCapacity("2"))).
				Obj(),
			*outside(testingnode.MakeNode(excludedOutNode).
				Label(excludedFlavorLabel, "true").
				Label(corev1.LabelHostname, excludedOutNode).
				StatusAllocatable(nodeCapacity("8"))).
				Obj(),
		}
		for i := range created {
			nodes = append(nodes, &created[i])
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, created)

		flavor = utiltestingapi.MakeResourceFlavor(excludedFlavor).
			NodeLabel(excludedFlavorLabel, "true").
			TopologyName(topology.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)
		cq = utiltestingapi.MakeClusterQueue(excludedCQ).
			Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(excludedFlavor).
				Resource(corev1.ResourceCPU, "50").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)
		behavioral.MustCreate(ctx, k8sClient, utiltestingapi.MakeLocalQueue(excludedLQ, ns.Name).ClusterQueue(excludedCQ).Obj())
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

		podSet := func(cpu string) *kueue.PodSet {
			ps := utiltestingapi.MakePodSet("main", 1).
				RequiredTopologyRequest(requestLevel).
				Request(corev1.ResourceCPU, cpu)
			for _, toleration := range tolerations {
				ps = ps.Toleration(toleration)
			}
			return ps.Obj()
		}
		unplaceable := utiltestingapi.MakeWorkload("wl-unplaceable", ns.Name).
			Queue(excludedLQ).
			PodSets(*podSet("4")).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, unplaceable)

		expectSimulatorRejectedPlacement := func(g gomega.Gomega) {
			read := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unplaceable), read)).To(gomega.Succeed())
			g.Expect(read.Status.Conditions).To(utiltesting.HaveConditionStatusFalseAndReason(
				kueue.WorkloadQuotaReserved,
				kueue.WorkloadQuotaReservedReasonSimulationFailed,
			))
			cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
			g.Expect(cond).NotTo(gomega.BeNil())
			g.Expect(cond.Message).To(gomega.ContainSubstring("Insufficient cpu"))
			g.Expect(cond.Message).To(gomega.ContainSubstring("node(s) were outside the flavor topology"))
			g.Expect(cond.Message).NotTo(gomega.ContainSubstring("pod placement includes nodes outside the flavor topology"))
		}

		ginkgo.By("reporting a simulator CPU failure while the Workload stays pending", func() {
			gomega.Eventually(expectSimulatorRejectedPlacement, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("admitting a Workload that fits the remaining topology node", func() {
			placeable := utiltestingapi.MakeWorkload("wl-placeable", ns.Name).
				Queue(excludedLQ).
				PodSets(*podSet("1")).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, placeable)
			expectWorkloadAdmittedOnNode(placeable, excludedCQ, excludedFlavor, excludedFitNode)
		})

		ginkgo.By("keeping the unplaceable Workload pending after another Workload is admitted", func() {
			gomega.Consistently(expectSimulatorRejectedPlacement, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	}

	ginkgo.It("leaves a Workload pending when the only node that fits is outside the topology", func() {
		runExcludedNode(
			[]string{utiltesting.DefaultBlockTopologyLevel, corev1.LabelHostname},
			corev1.LabelHostname,
			func(n *testingnode.NodeWrapper) *testingnode.NodeWrapper {
				return n.Label(utiltesting.DefaultBlockTopologyLevel, "b1").Ready()
			},
			func(n *testingnode.NodeWrapper) *testingnode.NodeWrapper {
				return n.Ready()
			},
		)
	})

	// The lowest level is the rack, not kubernetes.io/hostname, so a NotReady
	// or unschedulable Node is left out of the flavor snapshot even though it
	// has the level label. The Workload tolerates that Node's taint, so the
	// rejection has to come from TASTopologyNodes.
	ginkgo.It("leaves a Workload pending when the only node that fits is NotReady", func() {
		runExcludedNode(
			[]string{utiltesting.DefaultRackTopologyLevel},
			utiltesting.DefaultRackTopologyLevel,
			func(n *testingnode.NodeWrapper) *testingnode.NodeWrapper {
				return n.Label(utiltesting.DefaultRackTopologyLevel, excludedFitNode).Ready()
			},
			func(n *testingnode.NodeWrapper) *testingnode.NodeWrapper {
				return n.Label(utiltesting.DefaultRackTopologyLevel, excludedOutNode).NotReady().Taints(corev1.Taint{
					Key:    corev1.TaintNodeNotReady,
					Effect: corev1.TaintEffectNoSchedule,
				})
			},
			corev1.Toleration{
				Key:      corev1.TaintNodeNotReady,
				Operator: corev1.TolerationOpExists,
				Effect:   corev1.TaintEffectNoSchedule,
			},
		)
	})

	ginkgo.It("leaves a Workload pending when the only node that fits is unschedulable", func() {
		runExcludedNode(
			[]string{utiltesting.DefaultRackTopologyLevel},
			utiltesting.DefaultRackTopologyLevel,
			func(n *testingnode.NodeWrapper) *testingnode.NodeWrapper {
				return n.Label(utiltesting.DefaultRackTopologyLevel, excludedFitNode).Ready()
			},
			func(n *testingnode.NodeWrapper) *testingnode.NodeWrapper {
				return n.Label(utiltesting.DefaultRackTopologyLevel, excludedOutNode).Unschedulable().Ready().Taints(corev1.Taint{
					Key:    corev1.TaintNodeUnschedulable,
					Effect: corev1.TaintEffectNoSchedule,
				})
			},
			corev1.Toleration{
				Key:      corev1.TaintNodeUnschedulable,
				Operator: corev1.TolerationOpExists,
				Effect:   corev1.TaintEffectNoSchedule,
			},
		)
	})
})
