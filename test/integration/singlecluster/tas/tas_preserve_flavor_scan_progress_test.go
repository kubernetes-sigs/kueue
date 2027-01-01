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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

// equalPriority is shared by both Workloads in these specs so that the
// WithinClusterQueue: LowerPriority policy finds no preemption victim, as happens in a
// ClusterQueue where every Workload runs at the same priority.
const equalPriority = 100

// These specs cover multi-flavor TAS fallback end to end (FlavorFungibilityPreserveScanProgress
// and TASFlavorRetryOnPreemption): a Workload whose TAS placement fails on the flavor selected
// by quota must still reach another flavor of the ResourceGroup and be admitted there.
var _ = ginkgo.Describe("Topology Aware Scheduling preserving flavor scan progress", func() {
	var (
		ns           *corev1.Namespace
		nodes        []corev1.Node
		topology     *kueue.Topology
		tasFlavor1   *kueue.ResourceFlavor
		tasFlavor2   *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		// Fair sharing on, so the fair-share entry iterator and preemption path drive
		// this spec rather than the classical ones.
		fwk.StartManagerForSpec(ctx, cfg, managerSetupWithConfig(&config.Configuration{
			FairSharing: &config.FairSharing{},
		}))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-preserve-flavor-scan-")

		// One node per flavor. The blocker Workload fills the flavor-1 node, so the
		// second Workload can only be placed on the flavor-2 node.
		nodes = []corev1.Node{
			*testingnode.MakeNode("preserve-f1").
				Label("node-group", "tas").
				Label("tas-flavor", "f1").
				Label(corev1.LabelHostname, "preserve-f1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("2"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj(),
			*testingnode.MakeNode("preserve-f2").
				Label("node-group", "tas").
				Label("tas-flavor", "f2").
				Label(corev1.LabelHostname, "preserve-f2").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("2"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj(),
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		topology = utiltestingapi.MakeDefaultOneLevelTopology("default")
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor1 = utiltestingapi.MakeResourceFlavor("tas-flavor-1").
			NodeLabel("node-group", "tas").
			NodeLabel("tas-flavor", "f1").
			TopologyName("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor1)

		tasFlavor2 = utiltestingapi.MakeResourceFlavor("tas-flavor-2").
			NodeLabel("node-group", "tas").
			NodeLabel("tas-flavor", "f2").
			TopologyName("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor2)

		// Quota on each flavor exceeds what its single node can host, so flavor-1 keeps
		// looking admissible to the quota-only flavor selection after its node is full.
		//
		// The ClusterQueue sets two preemption policies. For equal-priority Workloads,
		// neither policy offers flavor-1 a way forward: WithinClusterQueue: LowerPriority
		// finds no victim in the ClusterQueue, and no other ClusterQueue in the Cohort
		// is borrowing, so ReclaimWithinCohort has nothing to reclaim. That combination
		// leaves a Workload pinned to one flavor.
		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			Cohort("tas-cohort").
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
			}).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(tasFlavor1.Name).Resource(corev1.ResourceCPU, "4").Obj(),
				*utiltestingapi.MakeFlavorQuotas(tasFlavor2.Name).Resource(corev1.ResourceCPU, "4").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
		gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor1, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor2, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for _, node := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
		}
		gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	// Only the gate-enabled state is run. This spec cannot discriminate between the two
	// states: a settled ClusterQueue stops advancing AllocatableResourceGeneration, so the
	// recorded flavor progress is never discarded and the Workload escapes the first flavor
	// on its own with the gate off too. What it does cover is the gate-enabled path through
	// the full controller stack rather than the scheduler alone.
	//
	// The gate's own effect needs generation churn on every cycle, which is not something an
	// integration spec can sustain without a background mutator. That is asserted by
	// TestScheduleForPreserveFlavorScanProgress instead, which drives cycles directly and
	// covers both gate states under churn as well as the no-churn outcome.
	ginkgo.It("should admit the workload on the second flavor when the first flavor's topology cannot fit it", func() {
		var blocker, pending *kueue.Workload

		ginkgo.By("creating a workload that occupies the whole node of the first flavor", func() {
			blocker = utiltestingapi.MakeWorkload("blocker", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Priority(equalPriority).
				PodSets(*utiltestingapi.MakePodSet("worker", 1).
					NodeSelector(map[string]string{"tas-flavor": "f1"}).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, blocker)
		})

		ginkgo.By("verifying the blocker is admitted on the first flavor", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, blocker)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(blocker), blocker)).To(gomega.Succeed())
			gomega.Expect(blocker.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(
				gomega.Equal(kueue.ResourceFlavorReference(tasFlavor1.Name)))
		})

		ginkgo.By("creating a workload that needs a whole node and so cannot be placed on the first flavor", func() {
			pending = utiltestingapi.MakeWorkload("pending", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Priority(equalPriority).
				PodSets(*utiltestingapi.MakePodSet("worker", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, pending)
		})

		ginkgo.By("verifying it is eventually admitted on the second flavor", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pending)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pending), pending)).To(gomega.Succeed())
			gomega.Expect(pending.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(
				gomega.Equal(kueue.ResourceFlavorReference(tasFlavor2.Name)))
			ta := utiltas.InternalFrom(pending.Status.Admission.PodSetAssignments[0].TopologyAssignment)
			gomega.Expect(ta.Domains).To(gomega.HaveLen(1))
			gomega.Expect(ta.Domains[0].Values).To(gomega.Equal([]string{"preserve-f2"}))
		})
	})

	ginkgo.It("should fall back to preemption on the first flavor when the second flavor has ghost quota but fails TAS placement", func() {
		ginkgo.By("updating clusterQueue with WhenCanPreempt: TryNextFlavor and saturated quota on first flavor", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var cq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), &cq)).To(gomega.Succeed())
				cq.Spec.FlavorFungibility = &kueue.FlavorFungibility{
					WhenCanPreempt: kueue.TryNextFlavor,
				}
				cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("2")
				g.Expect(k8sClient.Update(ctx, &cq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("cordoning node of the second flavor to create ghost quota", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var node corev1.Node
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "preserve-f2"}, &node)).To(gomega.Succeed())
				node.Spec.Unschedulable = true
				g.Expect(k8sClient.Update(ctx, &node)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		var filler, pending *kueue.Workload

		ginkgo.By("creating a lower-priority filler workload on the first flavor", func() {
			filler = utiltestingapi.MakeWorkload("filler", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Priority(10).
				PodSets(*utiltestingapi.MakePodSet("worker", 1).
					NodeSelector(map[string]string{"tas-flavor": "f1"}).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, filler)
		})

		ginkgo.By("verifying the filler is admitted on the first flavor", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, filler)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(filler), filler)).To(gomega.Succeed())
			gomega.Expect(filler.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(
				gomega.Equal(kueue.ResourceFlavorReference(tasFlavor1.Name)))
		})

		ginkgo.By("creating a higher-priority workload that requires preemption on first flavor", func() {
			pending = utiltestingapi.MakeWorkload("pending", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Priority(100).
				PodSets(*utiltestingapi.MakePodSet("worker", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, pending)
		})

		ginkgo.By("verifying the scheduler attempted flavor 2 and recorded TAS placement failure", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var events []eventsv1.Event
				var err error
				events, err = behavioral.EventsForObject(ctx, k8sClient, client.ObjectKeyFromObject(pending))
				g.Expect(err).ShouldNot(gomega.HaveOccurred())
				g.Expect(events).Should(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", corev1.EventTypeWarning),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed),
					gomega.HaveField("Note", gomega.ContainSubstring("no topology domains at level: kubernetes.io/hostname")),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying the filler is preempted and the pending workload is admitted on the first flavor", func() {
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, filler)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, filler)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pending)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pending), pending)).To(gomega.Succeed())
			gomega.Expect(pending.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(
				gomega.Equal(kueue.ResourceFlavorReference(tasFlavor1.Name)))
			ta := utiltas.InternalFrom(pending.Status.Admission.PodSetAssignments[0].TopologyAssignment)
			gomega.Expect(ta.Domains).To(gomega.HaveLen(1))
			gomega.Expect(ta.Domains[0].Values).To(gomega.Equal([]string{"preserve-f1"}))
		})
	})

	ginkgo.When("TASFlavorRetryOnPreemption is enabled", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFlavorRetryOnPreemption, true)
		})

		ginkgo.It("should admit the workload on the second flavor without preempting a lower-priority blocker", func() {
			var blocker, pending *kueue.Workload

			ginkgo.By("creating a lower-priority workload that occupies the whole node of the first flavor", func() {
				blocker = utiltestingapi.MakeWorkload("blocker", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("worker", 1).
						NodeSelector(map[string]string{"tas-flavor": "f1"}).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, blocker)
			})

			ginkgo.By("verifying the blocker is admitted on the first flavor", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, blocker)
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(blocker), blocker)).To(gomega.Succeed())
				gomega.Expect(blocker.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(
					gomega.Equal(kueue.ResourceFlavorReference(tasFlavor1.Name)))
			})

			ginkgo.By("creating a higher-priority workload that needs a whole node and cannot fit on the first flavor without preemption", func() {
				pending = utiltestingapi.MakeWorkload("pending", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Priority(100).
					PodSets(*utiltestingapi.MakePodSet("worker", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, pending)
			})

			ginkgo.By("verifying pending is admitted on the second flavor and blocker is not preempted", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pending)
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pending), pending)).To(gomega.Succeed())
				gomega.Expect(pending.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(
					gomega.Equal(kueue.ResourceFlavorReference(tasFlavor2.Name)))
				ta := utiltas.InternalFrom(pending.Status.Admission.PodSetAssignments[0].TopologyAssignment)
				gomega.Expect(ta.Domains).To(gomega.HaveLen(1))
				gomega.Expect(ta.Domains[0].Values).To(gomega.Equal([]string{"preserve-f2"}))

				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(blocker), blocker)).To(gomega.Succeed())
				gomega.Expect(blocker.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				behavioral.ExpectWorkloadsNotEvictedConsistently(ctx, k8sClient, blocker)
			})
		})
	})
})
