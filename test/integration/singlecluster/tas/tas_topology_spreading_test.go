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

package tas

import (
	"fmt"
	"maps"
	"slices"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

// nodeBlocks maps each fixture node's name to the block it belongs to, for
// tests in this file that need to recover a Workload's block even when its
// TopologyAssignment collapsed all the way down to a single hostname (e.g.
// because the whole PodSet fit on one node).
var nodeBlocks = map[string]string{"b1-r1": "b1", "b1-r2": "b1", "b1-r3": "b1", "b2-r1": "b2", "b2-r2": "b2"}

// blockFromAssignment returns the block a single-domain TopologyAssignment
// landed on. The assignment reports the value at the block level directly
// when the topology request stayed at block granularity, but collapses to
// the node hostname when the whole PodSet group fit on a single node - in
// that case the block is recovered via nodeBlocks.
func blockFromAssignment(g gomega.Gomega, ta *utiltas.TopologyAssignment) string {
	ginkgo.GinkgoHelper()
	g.Expect(ta.Domains).To(gomega.HaveLen(1))
	if idx := slices.Index(ta.Levels, utiltesting.DefaultBlockTopologyLevel); idx >= 0 {
		return ta.Domains[0].Values[idx]
	}
	hostIdx := slices.Index(ta.Levels, corev1.LabelHostname)
	g.Expect(hostIdx).To(gomega.BeNumerically(">=", 0), "assignment has neither a block nor a hostname level: %v", ta.Levels)
	host := ta.Domains[0].Values[hostIdx]
	block, found := nodeBlocks[host]
	g.Expect(found).To(gomega.BeTrue(), "unknown fixture node %q", host)
	return block
}

// groupSelectorLabel/groupSelectorValue tag the Workloads created in this file
// so that their topology-spreading annotation's workloadLabelSelectors can
// match them without accidentally also matching an unrelated Workload
// created elsewhere in this namespace.
const (
	groupSelectorLabel = "wl-group"
	groupSelectorValue = "true"
)

// blockSpreadingAnnotation returns the value of the
// kueue.x-k8s.io/podset-topology-spreading annotation for a single rule at the
// block topology level. maxShare is the rule's maxShareAllowingPlacement, a
// quantity in (0, 1).
func blockSpreadingAnnotation(maxShare string, enforcementMode utiltas.TopologySpreadingEnforcementMode) string {
	return fmt.Sprintf(
		`{"workloadLabelSelectors":[{"key":%q,"operator":"In","values":[%q]}],`+
			`"rules":[{"topologyKey":%q,"maxShareAllowingPlacement":%q,"enforcementMode":%q}]}`,
		groupSelectorLabel, groupSelectorValue,
		utiltesting.DefaultBlockTopologyLevel, maxShare, enforcementMode,
	)
}

// blockAndRackSpreadingAnnotation returns the annotation value for two rules
// in one annotation, one at the block level and one at the rack level, so that
// both caps apply to the same placement.
func blockAndRackSpreadingAnnotation(blockMaxShare, rackMaxShare string, enforcementMode utiltas.TopologySpreadingEnforcementMode) string {
	return fmt.Sprintf(
		`{"workloadLabelSelectors":[{"key":%q,"operator":"In","values":[%q]}],`+
			`"rules":[{"topologyKey":%q,"maxShareAllowingPlacement":%q,"enforcementMode":%q},`+
			`{"topologyKey":%q,"maxShareAllowingPlacement":%q,"enforcementMode":%q}]}`,
		groupSelectorLabel, groupSelectorValue,
		utiltesting.DefaultBlockTopologyLevel, blockMaxShare, enforcementMode,
		utiltesting.DefaultRackTopologyLevel, rackMaxShare, enforcementMode,
	)
}

var _ = ginkgo.Describe("TAS topology spreading", func() {
	var ns *corev1.Namespace

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup())
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-topology-spreading-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.When("two blocks, each with enough spare capacity to bin-pack every group", func() {
		var (
			nodes        []corev1.Node
			topology     *kueue.Topology
			tasFlavor    *kueue.ResourceFlavor
			localQueue   *kueue.LocalQueue
			clusterQueue *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, true)

			// hostname is the lowest topology level (rather than rack) so
			// that a Workload's nodeSelector pin is actually honored when
			// TAS picks a domain - candidate-node filtering by nodeSelector
			// only applies when the lowest topology level is the node's
			// hostname.
			//
			// b1 gets one extra, smaller node (1 CPU instead of 2) beyond
			// b2's two nodes, so that once a single pinned Workload (1 CPU)
			// lands in b1, both blocks are left with the same amount of free
			// capacity (4 CPU) - isolating the spreading rule as the only
			// signal that can still steer an unpinned Preferred-spread
			// Workload's placement; otherwise a plain capacity/best-fit
			// preference for b1's spare room would mask the rule's effect.
			nodeRacks := map[string]string{"b1-r1": "r1", "b1-r2": "r2", "b1-r3": "r3", "b2-r1": "r1", "b2-r2": "r2"}
			nodeCPU := map[string]string{"b1-r1": "2", "b1-r2": "2", "b1-r3": "1", "b2-r1": "2", "b2-r2": "2"}
			nodes = nil
			for _, name := range slices.Sorted(maps.Keys(nodeBlocks)) {
				nodes = append(nodes, *testingnode.MakeNode(name).
					Label("node-group", "tas").
					Label(utiltesting.DefaultBlockTopologyLevel, nodeBlocks[name]).
					Label(utiltesting.DefaultRackTopologyLevel, nodeRacks[name]).
					Label(corev1.LabelHostname, name).
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse(nodeCPU[name]),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj())
			}
			integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

			topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
			behavioral.MustCreate(ctx, k8sClient, topology)

			tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
				NodeLabel("node-group", "tas").
				TopologyName(topology.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, tasFlavor)

			clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "10").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
			for i := range nodes {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
			}
		})

		// pinnedGroupPodSet builds a single-Pod "main" PodSet for the group
		// being spread. When pinToBlock is non-empty, a node-selector forces
		// it onto that specific block regardless of spreading or
		// bin-packing, so the first Workload of a group can be landed
		// deterministically before the behaviour under test - a second
		// Workload's placement - is exercised freely.
		pinnedGroupPodSet := func(maxShare string, enforcementMode utiltas.TopologySpreadingEnforcementMode, pinToBlock string) kueue.PodSet {
			ps := utiltestingapi.MakePodSet("main", 1).
				RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
				Annotations(map[string]string{
					kueue.PodSetTopologySpreadingAnnotation: blockSpreadingAnnotation(maxShare, enforcementMode),
				}).
				Request(corev1.ResourceCPU, "1")
			if pinToBlock != "" {
				ps = ps.NodeSelector(map[string]string{utiltesting.DefaultBlockTopologyLevel: pinToBlock})
			}
			return *ps.Obj()
		}

		createGroupWorkload := func(name, maxShare string, enforcementMode utiltas.TopologySpreadingEnforcementMode, pinToBlock string) *kueue.Workload {
			ginkgo.GinkgoHelper()
			wl := utiltestingapi.MakeWorkload(name, ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Label(groupSelectorLabel, groupSelectorValue).
				PodSets(pinnedGroupPodSet(maxShare, enforcementMode, pinToBlock)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			return wl
		}

		admitGroupWorkload := func(name, maxShare string, enforcementMode utiltas.TopologySpreadingEnforcementMode, pinToBlock string) *kueue.Workload {
			ginkgo.GinkgoHelper()
			wl := createGroupWorkload(name, maxShare, enforcementMode, pinToBlock)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			return wl
		}

		blockOf := func(wl *kueue.Workload) string {
			ginkgo.GinkgoHelper()
			var block string
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				ta := topologyAssignmentByName(g, wl, "main")
				block = blockFromAssignment(g, ta)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			return block
		}

		// assignedDomainOf returns the identity of the single domain a
		// one-Pod Workload landed in, as the assignment itself spells it.
		// Comparing these is level-agnostic: whether the assignment names a
		// rack or the hostname below it, each fixture rack holds exactly one
		// node, so two Workloads share a value only if they share a rack.
		assignedDomainOf := func(wl *kueue.Workload) utiltas.TopologyDomainID {
			ginkgo.GinkgoHelper()
			var id utiltas.TopologyDomainID
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				ta := topologyAssignmentByName(g, wl, "main")
				g.Expect(ta.Domains).To(gomega.HaveLen(1))
				id = utiltas.DomainID(ta.Domains[0].Values)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			return id
		}

		ginkgo.It("should ban the over-allowance block once a Required rule's allowance is exceeded", func() {
			var wl1, wl2 *kueue.Workload

			ginkgo.By("admitting the first Workload of the group, pinned to a block", func() {
				wl1 = admitGroupWorkload("wl1", "0.5", utiltas.TopologySpreadingEnforcementModeRequired, "b1")
			})
			gomega.Expect(blockOf(wl1)).To(gomega.Equal("b1"))

			ginkgo.By("admitting a second, unpinned Workload of the group", func() {
				// wl1 alone already accounts for 100% of the 1 matching
				// Workload placed so far, over the 50% allowance, so b1 is
				// banned outright - no grace period for a lone occupant.
				wl2 = admitGroupWorkload("wl2", "0.5", utiltas.TopologySpreadingEnforcementModeRequired, "")
			})

			ginkgo.By("verifying the second Workload was forced onto the other block", func() {
				gomega.Expect(blockOf(wl2)).To(gomega.Equal("b2"))
			})
		})

		ginkgo.It("should admit a Workload from a different default spreading group", func() {
			// The integration suite drives Workloads directly and supplies no
			// Job controller. Keep its synthetic Workloads out of orphan cleanup.
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.FinishOrphanedWorkloads, false)

			// Pin every Workload to b1. A's first replica fits, and b1 still has
			// room for B, whose default selector does not count A's replicas.
			podSet := utiltestingapi.MakePodSet("main", 1).
				RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
				NodeSelector(map[string]string{utiltesting.DefaultBlockTopologyLevel: "b1"}).
				Request(corev1.ResourceCPU, "1").
				Annotations(map[string]string{
					kueue.PodSetTopologySpreadingAnnotation: fmt.Sprintf(`{"rules":[{"topologyKey":%q,"maxShareAllowingPlacement":"0.5"}]}`, utiltesting.DefaultBlockTopologyLevel),
				})
			base := utiltestingapi.MakeWorkload("a-1", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*podSet.Obj()).JobUID("job-a")
			first := base.Clone().Obj()
			behavioral.MustCreate(ctx, k8sClient, first)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, first)

			blocked := base.Clone().Name("a-2").Obj()
			behavioral.MustCreate(ctx, k8sClient, blocked)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(blocked), blocked)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(blocked.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
				g.Expect(cond.Message).To(gomega.ContainSubstring("topology spreading excluded 1 topology domain"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// This arrives after the queue has stored the first group's no-fit hash.
			other := base.Clone().Name("b-1").JobUID("job-b").Obj()
			behavioral.MustCreate(ctx, k8sClient, other)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, other)
			gomega.Expect(blockOf(other)).To(gomega.Equal("b1"))
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(blocked), blocked)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(blocked)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("should still admit a Preferred-spread Workload into the over-allowance block if that block still has room", func() {
			var wl1, wl2 *kueue.Workload

			ginkgo.By("admitting the first Workload of the group, pinned to a block", func() {
				wl1 = admitGroupWorkload("wl1", "0.5", utiltas.TopologySpreadingEnforcementModePreferred, "b1")
			})
			gomega.Expect(blockOf(wl1)).To(gomega.Equal("b1"))

			ginkgo.By("admitting a second, unpinned, Preferred-spread Workload", func() {
				wl2 = admitGroupWorkload("wl2", "0.5", utiltas.TopologySpreadingEnforcementModePreferred, "")
			})

			ginkgo.By("verifying the second Workload was steered to the other, under-allowance block", func() {
				// Unlike a Required rule, a Preferred rule only deprioritizes
				// the over-allowance block - it does not exclude it. With
				// spare capacity in both blocks, placement still steers away
				// from the over-allowance one.
				gomega.Expect(blockOf(wl2)).To(gomega.Equal("b2"))
			})
		})

		ginkgo.It("should count a multi-PodSet group (e.g. leader+worker) as a single spreading unit across Workloads", func() {
			leaderWorkerPodSets := func(pinToBlock string) []kueue.PodSet {
				spreadingAnno := map[string]string{
					kueue.PodSetTopologySpreadingAnnotation: blockSpreadingAnnotation("0.5", utiltas.TopologySpreadingEnforcementModeRequired),
				}
				leader := utiltestingapi.MakePodSet("leader", 1).
					RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
					PodSetGroup("replica-group").
					Annotations(spreadingAnno).
					Request(corev1.ResourceCPU, "1")
				worker := utiltestingapi.MakePodSet("worker", 1).
					RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
					PodSetGroup("replica-group").
					Annotations(spreadingAnno).
					Request(corev1.ResourceCPU, "1")
				if pinToBlock != "" {
					leader = leader.NodeSelector(map[string]string{utiltesting.DefaultBlockTopologyLevel: pinToBlock})
					worker = worker.NodeSelector(map[string]string{utiltesting.DefaultBlockTopologyLevel: pinToBlock})
				}
				return []kueue.PodSet{*leader.Obj(), *worker.Obj()}
			}

			admitGroup := func(name, pinToBlock string) *kueue.Workload {
				ginkgo.GinkgoHelper()
				wl := utiltestingapi.MakeWorkload(name, ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Label(groupSelectorLabel, groupSelectorValue).
					PodSets(leaderWorkerPodSets(pinToBlock)...).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
				return wl
			}

			groupBlock := func(wl *kueue.Workload) string {
				ginkgo.GinkgoHelper()
				var leaderBlock, workerBlock string
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					leaderTA := topologyAssignmentByName(g, wl, "leader")
					workerTA := topologyAssignmentByName(g, wl, "worker")
					leaderBlock = blockFromAssignment(g, leaderTA)
					workerBlock = blockFromAssignment(g, workerTA)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				// Required topology at the block level pins the whole group -
				// leader and worker alike - to the same block.
				gomega.Expect(workerBlock).To(gomega.Equal(leaderBlock))
				return leaderBlock
			}

			var wl1, wl2 *kueue.Workload
			ginkgo.By("admitting the first replica group, pinned to a block", func() {
				wl1 = admitGroup("wl1", "b1")
			})
			gomega.Expect(groupBlock(wl1)).To(gomega.Equal("b1"))

			ginkgo.By("admitting a second, unpinned replica group", func() {
				wl2 = admitGroup("wl2", "")
			})

			ginkgo.By("verifying the second group was forced onto the other block, as a whole", func() {
				gomega.Expect(groupBlock(wl2)).To(gomega.Equal("b2"))
			})
		})

		ginkgo.It("should hold a Required-spread Workload pending until a block frees up", func() {
			var wl1, wl3 *kueue.Workload

			ginkgo.By("filling both blocks, one pinned Workload each", func() {
				// With 2 matching Workloads placed, the 40% allowance leaves
				// each block's single occupant over its share, so neither
				// block may take a third one.
				wl1 = admitGroupWorkload("wl1", "0.4", utiltas.TopologySpreadingEnforcementModeRequired, "b1")
				admitGroupWorkload("wl2", "0.4", utiltas.TopologySpreadingEnforcementModeRequired, "b2")
			})

			ginkgo.By("creating a third, unpinned Workload", func() {
				wl3 = createGroupWorkload("wl3", "0.4", utiltas.TopologySpreadingEnforcementModeRequired, "")
			})

			ginkgo.By("verifying it stays pending while every block is over its allowance", func() {
				// Quota is not the constraint here - the ClusterQueue has room
				// for ten such Workloads - so only spreading can hold it back.
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl3)
			})

			ginkgo.By("deleting the Workload occupying the first block", func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl1, true)
			})

			ginkgo.By("verifying the pending Workload is then admitted into the freed block", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl3)
				gomega.Expect(blockOf(wl3)).To(gomega.Equal("b1"))
			})
		})

		ginkgo.It("should allow a high-priority workload to preempt a lower-priority workload when topology spreading is required", func() {
			var wl1, wl2, highWl *kueue.Workload

			ginkgo.By("admitting two low-priority workloads across both blocks", func() {
				// With 2 matching workloads placed (one on each block), each block's
				// single occupant (50%) exceeds the 40% allowance, banning both blocks
				// from admitting an additional workload without preemption.
				wl1 = utiltestingapi.MakeWorkload("low-wl-1", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Priority(10).
					Label(groupSelectorLabel, groupSelectorValue).
					PodSets(pinnedGroupPodSet("0.4", utiltas.TopologySpreadingEnforcementModeRequired, "b1")).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl1)

				wl2 = utiltestingapi.MakeWorkload("low-wl-2", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Priority(10).
					Label(groupSelectorLabel, groupSelectorValue).
					PodSets(pinnedGroupPodSet("0.4", utiltas.TopologySpreadingEnforcementModeRequired, "b2")).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl2)

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)
			})
			gomega.Expect(blockOf(wl1)).To(gomega.Equal("b1"))
			gomega.Expect(blockOf(wl2)).To(gomega.Equal("b2"))

			ginkgo.By("creating a high-priority workload requesting the same spread group", func() {
				highWl = utiltestingapi.MakeWorkload("high-wl", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Priority(100).
					Label(groupSelectorLabel, groupSelectorValue).
					PodSets(pinnedGroupPodSet("0.4", utiltas.TopologySpreadingEnforcementModeRequired, "")).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, highWl)
			})

			var victim, survivor *kueue.Workload
			var vacatedBlock string
			ginkgo.By("verifying that exactly one of the low-priority workloads is preempted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var w1, w2 kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &w1)).To(gomega.Succeed())
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &w2)).To(gomega.Succeed())
					w1Preempted := apimeta.IsStatusConditionTrue(w1.Status.Conditions, kueue.WorkloadEvicted)
					w2Preempted := apimeta.IsStatusConditionTrue(w2.Status.Conditions, kueue.WorkloadEvicted)
					g.Expect(w1Preempted).ToNot(gomega.Equal(w2Preempted), "exactly one low-priority workload should be preempted")
					if w1Preempted {
						victim = &w1
						survivor = &w2
						vacatedBlock = "b1"
					} else {
						victim = &w2
						survivor = &w1
						vacatedBlock = "b2"
					}
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("finishing eviction of the preempted workload", func() {
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, victim)
			})

			ginkgo.By("verifying the high-priority workload is admitted into the vacated block", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, highWl)
				gomega.Expect(blockOf(highWl)).To(gomega.Equal(vacatedBlock))
				gomega.Expect(blockOf(survivor)).NotTo(gomega.Equal(blockOf(highWl)))
			})

			ginkgo.By("verifying the surviving low-priority workload is not preempted", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, survivor)
				gomega.Consistently(func(g gomega.Gomega) {
					var w kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(survivor), &w)).To(gomega.Succeed())
					g.Expect(apimeta.IsStatusConditionTrue(w.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should admit a Preferred-spread Workload into an over-allowance block with no spreading condition", func() {
			var wl3 *kueue.Workload

			ginkgo.By("filling both blocks, one pinned Workload each", func() {
				admitGroupWorkload("wl1", "0.4", utiltas.TopologySpreadingEnforcementModePreferred, "b1")
				admitGroupWorkload("wl2", "0.4", utiltas.TopologySpreadingEnforcementModePreferred, "b2")
			})

			ginkgo.By("admitting a third, unpinned Workload once no block is under its allowance", func() {
				// The same setup that leaves a Required rule with nowhere to
				// go: Preferred admits anyway, which is the whole point of the
				// mode.
				wl3 = admitGroupWorkload("wl3", "0.4", utiltas.TopologySpreadingEnforcementModePreferred, "")
			})

			ginkgo.By("verifying no condition reports the over-allowance placement", func() {
				// Preferred semantics allow a crowded-domain placement
				// silently: a user who asked for best-effort spreading is not
				// told the effort failed.
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl3), wl3)).To(gomega.Succeed())
					for _, cond := range wl3.Status.Conditions {
						g.Expect(cond.Reason).NotTo(gomega.ContainSubstring("Spread"), "condition %s", cond.Type)
						g.Expect(cond.Message).NotTo(gomega.ContainSubstring("spreading"), "condition %s", cond.Type)
					}
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should ignore the annotation when the feature gate is disabled", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, false)

			ginkgo.By("filling both blocks, one pinned Workload each", func() {
				admitGroupWorkload("wl1", "0.4", utiltas.TopologySpreadingEnforcementModeRequired, "b1")
				admitGroupWorkload("wl2", "0.4", utiltas.TopologySpreadingEnforcementModeRequired, "b2")
			})

			ginkgo.By("verifying a third Workload is admitted regardless", func() {
				// The very setup that keeps a Required-spread Workload pending
				// while the gate is on, so admission here can only mean the
				// annotation was not acted on.
				admitGroupWorkload("wl3", "0.4", utiltas.TopologySpreadingEnforcementModeRequired, "")
			})
		})

		ginkgo.It("should count a matching Workload that carries no spreading annotation", func() {
			var wl1, wl2 *kueue.Workload

			ginkgo.By("admitting a Workload with the group label but no spreading annotation", func() {
				// Its PodSet is named "main" like the annotated ones, so it
				// falls into the same spreading group: the group key comes
				// from the PodSet, and the label is what makes it count.
				wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Label(groupSelectorLabel, groupSelectorValue).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
						NodeSelector(map[string]string{utiltesting.DefaultBlockTopologyLevel: "b1"}).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl1)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
			})
			gomega.Expect(blockOf(wl1)).To(gomega.Equal("b1"))

			ginkgo.By("admitting an annotated Workload of the same group", func() {
				wl2 = admitGroupWorkload("wl2", "0.5", utiltas.TopologySpreadingEnforcementModeRequired, "")
			})

			ginkgo.By("verifying the unannotated Workload still filled b1's allowance", func() {
				gomega.Expect(blockOf(wl2)).To(gomega.Equal("b2"))
			})
		})

		ginkgo.It("should apply two rules at two topology levels simultaneously", func() {
			admitTwoLevelWorkload := func(name, pinToBlock, pinToRack string) *kueue.Workload {
				ginkgo.GinkgoHelper()
				// The topology request has to be at the rack level, the
				// finest level any rule names: a rule below the requested
				// level would make the flavor unusable, since a group placed
				// above a rule's level spans every domain there and so cannot
				// be counted against one.
				ps := utiltestingapi.MakePodSet("main", 1).
					RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
					Annotations(map[string]string{
						kueue.PodSetTopologySpreadingAnnotation: blockAndRackSpreadingAnnotation("0.5", "0.5", utiltas.TopologySpreadingEnforcementModeRequired),
					}).
					Request(corev1.ResourceCPU, "1")
				pin := map[string]string{}
				if pinToBlock != "" {
					pin[utiltesting.DefaultBlockTopologyLevel] = pinToBlock
				}
				if pinToRack != "" {
					pin[utiltesting.DefaultRackTopologyLevel] = pinToRack
				}
				if len(pin) > 0 {
					ps = ps.NodeSelector(pin)
				}
				wl := utiltestingapi.MakeWorkload(name, ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Label(groupSelectorLabel, groupSelectorValue).
					PodSets(*ps.Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
				return wl
			}

			var wl1, wl2, wl3 *kueue.Workload

			ginkgo.By("admitting the first Workload, pinned to one rack of the first block", func() {
				wl1 = admitTwoLevelWorkload("wl1", "b1", "r1")
			})
			gomega.Expect(blockOf(wl1)).To(gomega.Equal("b1"))

			ginkgo.By("verifying the block rule sends the second Workload to the other block", func() {
				// b1 holds the only placed Workload, over the 50% block
				// allowance, so the block rule alone decides this one.
				wl2 = admitTwoLevelWorkload("wl2", "", "")
				gomega.Expect(blockOf(wl2)).To(gomega.Equal("b2"))
			})

			ginkgo.By("verifying the rack rule then steers the third Workload off both occupied racks", func() {
				// With one Workload per block, neither block is over the 50%
				// allowance any more, so the block rule permits both. The rack
				// rule is what is left to decide: each occupied rack holds all
				// of its block's Workloads, over its own allowance, so the
				// third Workload has to open a rack of its own.
				wl3 = admitTwoLevelWorkload("wl3", "", "")
				gomega.Expect(assignedDomainOf(wl3)).NotTo(gomega.BeElementOf(assignedDomainOf(wl1), assignedDomainOf(wl2)))
			})
		})

		// The annotation with no workloadLabelSelectors at all, which is how a
		// user asks for the default: the group becomes every Workload sharing
		// the parent job's UID - all the groups of one LeaderWorkerSet, say.
		// The default is resolved when the Workload's spreading spec is built,
		// so the annotation itself is never rewritten.
		ginkgo.It("should default workloadLabelSelectors to the job UID when they are omitted", func() {
			const jobUID = "shared-job-uid"
			spreadingWithoutSelector := fmt.Sprintf(
				`{"rules":[{"topologyKey":%q,"maxShareAllowingPlacement":"0.5","enforcementMode":%q}]}`,
				utiltesting.DefaultBlockTopologyLevel, utiltas.TopologySpreadingEnforcementModeRequired,
			)

			// Labelled with the job UID the way the job controllers label the
			// Workloads they build, and carrying no selector of its own.
			admitDefaultedWorkload := func(name, pinToBlock string) *kueue.Workload {
				ginkgo.GinkgoHelper()
				ps := utiltestingapi.MakePodSet("main", 1).
					RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
					Annotations(map[string]string{
						kueue.PodSetTopologySpreadingAnnotation: spreadingWithoutSelector,
					}).
					Request(corev1.ResourceCPU, "1")
				if pinToBlock != "" {
					ps = ps.NodeSelector(map[string]string{utiltesting.DefaultBlockTopologyLevel: pinToBlock})
				}
				wl := utiltestingapi.MakeWorkload(name, ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Label(controllerconstants.JobUIDLabel, jobUID).
					PodSets(*ps.Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
				return wl
			}

			var wl1, wl2 *kueue.Workload

			ginkgo.By("admitting the first Workload of the job, pinned to a block", func() {
				wl1 = admitDefaultedWorkload("wl1", "b1")
			})
			gomega.Expect(blockOf(wl1)).To(gomega.Equal("b1"))

			ginkgo.By("verifying the stored annotation is left exactly as written", func() {
				// The default is a property of how the spreading spec is
				// built, not state written into the object: nothing mutates
				// the user's annotation, so the share they wrote reads back
				// unchanged.
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
				gomega.Expect(wl1.Spec.PodSets[0].Template.Annotations).To(gomega.HaveKeyWithValue(
					kueue.PodSetTopologySpreadingAnnotation, spreadingWithoutSelector))
			})

			ginkgo.By("verifying the defaulted selector makes the job's Workloads spread against each other", func() {
				// Only reachable through the defaulted selector: with no
				// selector of its own, wl2 would otherwise match nothing and
				// b1 would still look empty to it.
				wl2 = admitDefaultedWorkload("wl2", "")
				gomega.Expect(blockOf(wl2)).To(gomega.Equal("b2"))
			})
		})

		// The prebuilt-Workload sequence: the Workload is created before any
		// job adopts it, so it carries no job-uid label at creation and the
		// create-only mutating webhook has nothing it could default. The label
		// arrives with the later update EnsurePrebuiltWorkloadOwnership makes,
		// and the spreading group has to start applying from then on.
		ginkgo.It("should default workloadLabelSelectors for a Workload labelled after creation", func() {
			const jobUID = "adopted-job-uid"
			spreadingWithoutSelector := fmt.Sprintf(
				`{"rules":[{"topologyKey":%q,"maxShareAllowingPlacement":"0.5","enforcementMode":%q}]}`,
				utiltesting.DefaultBlockTopologyLevel, utiltas.TopologySpreadingEnforcementModeRequired,
			)

			// queueName is set to a LocalQueue that does not exist, so the
			// Workload stays pending until the same update that labels it
			// points it at the real queue. Otherwise it could be admitted
			// before the label lands, and where it went would say nothing.
			unadoptedWorkload := func(name, pinToBlock string) *kueue.Workload {
				ginkgo.GinkgoHelper()
				ps := utiltestingapi.MakePodSet("main", 1).
					RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
					Annotations(map[string]string{
						kueue.PodSetTopologySpreadingAnnotation: spreadingWithoutSelector,
					}).
					Request(corev1.ResourceCPU, "1")
				if pinToBlock != "" {
					ps = ps.NodeSelector(map[string]string{utiltesting.DefaultBlockTopologyLevel: pinToBlock})
				}
				wl := utiltestingapi.MakeWorkload(name, ns.Name).
					Queue("not-yet-adopted").
					PodSets(*ps.Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				return wl
			}
			adoptWorkload := func(wl *kueue.Workload) {
				ginkgo.GinkgoHelper()
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					if wl.Labels == nil {
						wl.Labels = make(map[string]string, 1)
					}
					wl.Labels[controllerconstants.JobUIDLabel] = jobUID
					wl.Spec.QueueName = kueue.LocalQueueName(localQueue.Name)
					g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			}

			var wl1, wl2 *kueue.Workload

			ginkgo.By("adopting the first Workload, pinned to a block", func() {
				wl1 = unadoptedWorkload("wl1", "b1")
				adoptWorkload(wl1)
				gomega.Expect(blockOf(wl1)).To(gomega.Equal("b1"))
			})

			ginkgo.By("verifying the second Workload spreads against the first once it is adopted too", func() {
				wl2 = unadoptedWorkload("wl2", "")
				adoptWorkload(wl2)
				gomega.Expect(blockOf(wl2)).To(gomega.Equal("b2"))
			})
		})
	})
})

var _ = ginkgo.Describe("TAS topology spreading with fair sharing refill", func() {
	var (
		ns           *corev1.Namespace
		nodes        []corev1.Node
		topology     *kueue.Topology
		tasFlavor    *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, true)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.FairSharingRefill, true)

		fwk.StartManagerForSpec(ctx, cfg, managerSetupWithConfig(&config.Configuration{
			FairSharing: &config.FairSharing{},
		}))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-spreading-refill-")

		nodes = nil
		for _, name := range slices.Sorted(maps.Keys(nodeBlocks)) {
			nodes = append(nodes, *testingnode.MakeNode(name).
				Label("node-group", "tas").
				Label(utiltesting.DefaultBlockTopologyLevel, nodeBlocks[name]).
				Label(utiltesting.DefaultRackTopologyLevel, name).
				Label(corev1.LabelHostname, name).
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("2"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj())
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel("node-group", "tas").
			TopologyName(topology.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		// Quota holds the spread Workloads back, so freeing it admits both in
		// one cycle, the second through refill.
		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "2").Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
		gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for i := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
		}
		gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("should spread a refilled successor away from the block its predecessor took in the same cycle", func() {
		var blocker *kueue.Workload
		ginkgo.By("using up the quota", func() {
			blocker = utiltestingapi.MakeWorkload("blocker", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, blocker)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, blocker)
		})

		spread := make([]*kueue.Workload, 0, 2)
		ginkgo.By("queueing two Workloads allowed at most half of the group per block", func() {
			for _, name := range []string{"spread-a", "spread-b"} {
				wl := utiltestingapi.MakeWorkload(name, ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Label(groupSelectorLabel, groupSelectorValue).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
						Annotations(map[string]string{
							kueue.PodSetTopologySpreadingAnnotation: blockSpreadingAnnotation("0.5", utiltas.TopologySpreadingEnforcementModeRequired),
						}).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				spread = append(spread, wl)
			}
			// Same-shape Workloads may share one evaluation, so check the
			// metric rather than each Workload's condition.
			behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 2)
		})

		ginkgo.By("freeing the quota in a single step", func() {
			metrics.AdmissionAttemptsTotal.Reset()
			integration.FinishWorkloads(ctx, k8sClient, blocker)
		})

		ginkgo.By("checking the two Workloads landed in different blocks", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, spread...)
			behavioral.ExpectSuccessfulAdmissionAttempts(1, "==")
			blocks := make([]string, 0, len(spread))
			gomega.Eventually(func(g gomega.Gomega) {
				blocks = blocks[:0]
				for _, wl := range spread {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					blocks = append(blocks, blockFromAssignment(g, topologyAssignmentByName(g, wl, "main")))
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(blocks[0]).NotTo(gomega.Equal(blocks[1]), "both Workloads of the group took block %s", blocks[0])
		})
	})
})
