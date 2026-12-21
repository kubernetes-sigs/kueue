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

package dynamicquotaorchestrator

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingalpha "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("DynamicQuotaOrchestrator subtree handoff", ginkgo.Label("controller:dynamicquotaorchestrator", "area:dynamicquotaorchestration"), func() {
	ginkgo.Context("ClusterQueue updates with an unrelated DQO subtree", func() {
		var (
			rootA, rootB      *kueue.Cohort
			cqA, cqMoved, cqB *kueue.ClusterQueue
			cpB               *kueuealpha.CapacityProvider
			dqoA, dqoB, dqoC  *kueuealpha.DynamicQuotaOrchestrator
			unrelatedBefore   int
		)

		ginkgo.BeforeEach(func() {
			name := func(s string) string { return "handoff-queue-implicit-" + s }
			rootA = utiltestingapi.MakeCohort(kueue.CohortReference(name("a"))).Parent(kueue.CohortReference(name("org"))).Obj()
			rootB = utiltestingapi.MakeCohort(kueue.CohortReference(name("b"))).Parent(kueue.CohortReference(name("org"))).Obj()
			rootC := utiltestingapi.MakeCohort(kueue.CohortReference(name("c"))).Obj()
			behavioral.MustCreate(ctx, k8sClient, rootA)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootA, true) })
			behavioral.MustCreate(ctx, k8sClient, rootB)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootB, true) })
			behavioral.MustCreate(ctx, k8sClient, rootC)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootC, true) })

			cqA = utiltestingapi.MakeClusterQueue(name("qa")).Cohort(kueue.CohortReference(rootA.Name)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj()).Obj()
			cqMoved = utiltestingapi.MakeClusterQueue(name("moved")).Cohort(kueue.CohortReference(rootA.Name)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj()).Obj()
			cqB = utiltestingapi.MakeClusterQueue(name("qb")).Cohort(kueue.CohortReference(rootB.Name)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj()).Obj()
			cqC := utiltestingapi.MakeClusterQueue(name("qc")).Cohort(kueue.CohortReference(rootC.Name)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj()).Obj()
			behavioral.MustCreate(ctx, k8sClient, cqA)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqA, true) })
			behavioral.MustCreate(ctx, k8sClient, cqMoved)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqMoved, true) })
			behavioral.MustCreate(ctx, k8sClient, cqB)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqB, true) })
			behavioral.MustCreate(ctx, k8sClient, cqC)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqC, true) })

			cpA := utiltestingalpha.MakeCapacityProvider(name("cpa")).ControllerName("example.com/test-provider").
				OrchestratedFlavors("f1").
				Capacity(utiltestingalpha.MakeNormalizedCapacity().Flavors(
					utiltestingalpha.MakeNormalizedCapacityFlavor("f1").Resource(corev1.ResourceCPU, "100").Obj(),
				).Obj()).
				Condition(metav1.Condition{
					Type:   kueuealpha.CapacityProviderCapacitySynchronized,
					Status: metav1.ConditionTrue,
					Reason: kueuealpha.CapacityProviderReasonSynchronized,
				}).Obj()
			cpB = utiltestingalpha.MakeCapacityProvider(name("cpb")).ControllerName("example.com/test-provider").
				OrchestratedFlavors("f1").
				Capacity(utiltestingalpha.MakeNormalizedCapacity().Flavors(
					utiltestingalpha.MakeNormalizedCapacityFlavor("f1").Resource(corev1.ResourceCPU, "100").Obj(),
				).Obj()).
				Condition(metav1.Condition{
					Type:   kueuealpha.CapacityProviderCapacitySynchronized,
					Status: metav1.ConditionTrue,
					Reason: kueuealpha.CapacityProviderReasonSynchronized,
				}).Obj()
			cpC := cpA.DeepCopy()
			cpC.Name = name("cpc")
			createCapacityProvider(ctx, k8sClient, cpA)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cpA, true) })
			createCapacityProvider(ctx, k8sClient, cpB)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cpB, true) })
			createCapacityProvider(ctx, k8sClient, cpC)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cpC, true) })

			dqoA = utiltestingalpha.MakeDynamicQuotaOrchestrator(name("dqoa")).DiscoveryProvider(cpA.Name, nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, rootA.Name).Obj()
			dqoB = utiltestingalpha.MakeDynamicQuotaOrchestrator(name("dqob")).DiscoveryProvider(cpB.Name, nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, rootB.Name).Obj()
			dqoC = utiltestingalpha.MakeDynamicQuotaOrchestrator(name("dqoc")).DiscoveryProvider(cpC.Name, nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, rootC.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, dqoA)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, dqoA, true) })
			behavioral.MustCreate(ctx, k8sClient, dqoB)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, dqoB, true) })
			behavioral.MustCreate(ctx, k8sClient, dqoC)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, dqoC, true) })

			ginkgo.By("waiting for all DQOs to distribute their initial capacity")
			gomega.Eventually(func(g gomega.Gomega) {
				for _, dqo := range []*kueuealpha.DynamicQuotaOrchestrator{dqoA, dqoB, dqoC} {
					var actual kueuealpha.DynamicQuotaOrchestrator
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dqo), &actual)).Should(gomega.Succeed())
					g.Expect(actual.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
						kueuealpha.DynamicQuotaOrchestratorDistributed, kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed))
				}
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqA), dqoA.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "50").Obj()))
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqMoved), dqoA.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "50").Obj()))
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqB), dqoB.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "100").Obj()))
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqC), dqoC.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "100").Obj()))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("waiting for the unrelated tree's setup reconciles to settle")
			unrelatedBefore = dqoReconcileCount(dqoC.Name)
			gomega.Expect(unrelatedBefore).To(gomega.BeNumerically(">", 0))
			gomega.Eventually(func(g gomega.Gomega) {
				count := dqoReconcileCount(dqoC.Name)
				stable := count == unrelatedBefore
				unrelatedBefore = count
				g.Expect(stable).Should(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).
				MustPassRepeatedly(int(behavioral.ShortTimeout/behavioral.Interval) + 1).Should(gomega.Succeed())
		})

		ginkgo.It("redistributes nominal quota within the affected DQO subtree", func() {
			ginkgo.By("changing one ClusterQueue's nominal quota and redistributing within A")
			gomega.Eventually(func(g gomega.Gomega) {
				var actual kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqA), &actual)).Should(gomega.Succeed())
				actual.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("30")
				g.Expect(k8sClient.Update(ctx, &actual)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqA), dqoA.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "75").Obj()))
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqMoved), dqoA.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "25").Obj()))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(dqoReconcileCount(dqoC.Name)-unrelatedBefore).Should(gomega.BeZero(), "unrelated reconciles after the nominal quota update")
			}, behavioral.ShortTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("watches a ClusterQueue handoff between DQO subtrees with an implicit parent", func() {
			ginkgo.By("moving the ClusterQueue to B without creating the shared parent Cohort")
			gomega.Eventually(func(g gomega.Gomega) {
				var actual kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqMoved), &actual)).Should(gomega.Succeed())
				actual.Spec.CohortName = kueue.CohortReference(rootB.Name)
				g.Expect(k8sClient.Update(ctx, &actual)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				for _, dqo := range []*kueuealpha.DynamicQuotaOrchestrator{dqoA, dqoB} {
					var actual kueuealpha.DynamicQuotaOrchestrator
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dqo), &actual)).Should(gomega.Succeed())
					g.Expect(actual.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
						kueuealpha.DynamicQuotaOrchestratorDistributed, kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed))
				}
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqA), dqoA.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "100").Obj()))
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqMoved), dqoB.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "50").Obj()))
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqB), dqoB.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "50").Obj()))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(dqoReconcileCount(dqoC.Name)-unrelatedBefore).Should(gomega.BeZero(), "unrelated reconciles after the ClusterQueue move")
			}, behavioral.ShortTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("shrinking B's capacity and checking the new owner redistributes")
			setCapacityProviderCapacity(ctx, k8sClient, cpB, utiltestingalpha.MakeNormalizedCapacity().Flavors(
				utiltestingalpha.MakeNormalizedCapacityFlavor("f1").Resource(corev1.ResourceCPU, "40").Obj()).Obj())
			gomega.Eventually(func(g gomega.Gomega) {
				for _, dqo := range []*kueuealpha.DynamicQuotaOrchestrator{dqoA, dqoB} {
					var actual kueuealpha.DynamicQuotaOrchestrator
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dqo), &actual)).Should(gomega.Succeed())
					g.Expect(actual.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
						kueuealpha.DynamicQuotaOrchestratorDistributed, kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed))
				}
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqA), dqoA.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "100").Obj()))
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqMoved), dqoB.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "20").Obj()))
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqB), dqoB.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "20").Obj()))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("moving the ClusterQueue back to A")
			gomega.Eventually(func(g gomega.Gomega) {
				var actual kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqMoved), &actual)).Should(gomega.Succeed())
				actual.Spec.CohortName = kueue.CohortReference(rootA.Name)
				g.Expect(k8sClient.Update(ctx, &actual)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				for _, dqo := range []*kueuealpha.DynamicQuotaOrchestrator{dqoA, dqoB} {
					var actual kueuealpha.DynamicQuotaOrchestrator
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dqo), &actual)).Should(gomega.Succeed())
					g.Expect(actual.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
						kueuealpha.DynamicQuotaOrchestratorDistributed, kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed))
				}
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqA), dqoA.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "50").Obj()))
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqMoved), dqoA.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "50").Obj()))
				expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqB), dqoB.Name,
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "40").Obj()))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("wakes an existing destination DQO when its previous owner retargets the subtree root", func() {
		name := func(s string) string { return "handoff-retarget-" + s }
		rootA := utiltestingapi.MakeCohort(kueue.CohortReference(name("root-a"))).Obj()
		rootB := utiltestingapi.MakeCohort(kueue.CohortReference(name("root-b"))).Obj()
		behavioral.MustCreate(ctx, k8sClient, rootA)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootA, true) })
		behavioral.MustCreate(ctx, k8sClient, rootB)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootB, true) })

		cqA := utiltestingapi.MakeClusterQueue(name("queue-a")).Cohort(kueue.CohortReference(rootA.Name)).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj()).Obj()
		cqB := utiltestingapi.MakeClusterQueue(name("queue-b")).Cohort(kueue.CohortReference(rootB.Name)).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj()).Obj()
		behavioral.MustCreate(ctx, k8sClient, cqA)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqA, true) })
		behavioral.MustCreate(ctx, k8sClient, cqB)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqB, true) })

		cpA := utiltestingalpha.MakeCapacityProvider(name("provider-a")).ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(utiltestingalpha.MakeNormalizedCapacity().Flavors(
				utiltestingalpha.MakeNormalizedCapacityFlavor("f1").Resource(corev1.ResourceCPU, "100").Obj(),
			).Obj()).
			Condition(metav1.Condition{
				Type:   kueuealpha.CapacityProviderCapacitySynchronized,
				Status: metav1.ConditionTrue,
				Reason: kueuealpha.CapacityProviderReasonSynchronized,
			}).Obj()
		cpB := utiltestingalpha.MakeCapacityProvider(name("provider-b")).ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(utiltestingalpha.MakeNormalizedCapacity().Flavors(
				utiltestingalpha.MakeNormalizedCapacityFlavor("f1").Resource(corev1.ResourceCPU, "40").Obj(),
			).Obj()).
			Condition(metav1.Condition{
				Type:   kueuealpha.CapacityProviderCapacitySynchronized,
				Status: metav1.ConditionTrue,
				Reason: kueuealpha.CapacityProviderReasonSynchronized,
			}).Obj()
		createCapacityProvider(ctx, k8sClient, cpA)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cpA, true) })
		createCapacityProvider(ctx, k8sClient, cpB)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cpB, true) })

		dqoA := utiltestingalpha.MakeDynamicQuotaOrchestrator(name("owner-a")).
			DiscoveryProvider(cpA.Name, nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, rootA.Name).Obj()
		// B is a descendant of A at first, so it cannot distribute to cqA.
		dqoB := utiltestingalpha.MakeDynamicQuotaOrchestrator(name("owner-b")).
			DiscoveryProvider(cpB.Name, nil).
			SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, cqA.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, dqoA)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, dqoA, true) })
		ginkgo.By("waiting for A to own the queue before creating B")
		gomega.Eventually(func(g gomega.Gomega) {
			expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqA), dqoA.Name, utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "100").Obj()))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.MustCreate(ctx, k8sClient, dqoB)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, dqoB, true) })

		ginkgo.By("verifying the already-existing destination is blocked by A's ancestor root")
		gomega.Eventually(func(g gomega.Gomega) {
			var latest kueuealpha.DynamicQuotaOrchestrator
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dqoB), &latest)).Should(gomega.Succeed())
			g.Expect(latest.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(
				kueuealpha.DynamicQuotaOrchestratorDistributed,
				kueuealpha.DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator,
			))
			expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqA), dqoA.Name, utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "100").Obj()))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Consistently(func(g gomega.Gomega) {
			var latest kueuealpha.DynamicQuotaOrchestrator
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dqoB), &latest)).Should(gomega.Succeed())
			g.Expect(latest.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(
				kueuealpha.DynamicQuotaOrchestratorDistributed,
				kueuealpha.DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator,
			))
			expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqA), dqoA.Name, utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "100").Obj()))
		}, behavioral.ShortTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("retargeting A without modifying either ClusterQueue, Cohort, or provider")
		gomega.Eventually(func(g gomega.Gomega) {
			var latest kueuealpha.DynamicQuotaOrchestrator
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dqoA), &latest)).Should(gomega.Succeed())
			latest.Spec.CapacityDistribution.SubtreeRootQuotaRef.Name = rootB.Name
			g.Expect(k8sClient.Update(ctx, &latest)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// There is deliberately no direct Reconcile call or other object update.
		// The DQO spec-generation watch must requeue B to take over A's stale quotas.
		ginkgo.By("waiting for the DQO watch to unblock B and hand over the old queue")
		gomega.Eventually(func(g gomega.Gomega) {
			for _, dqo := range []*kueuealpha.DynamicQuotaOrchestrator{dqoA, dqoB} {
				var latest kueuealpha.DynamicQuotaOrchestrator
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dqo), &latest)).Should(gomega.Succeed())
				g.Expect(latest.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorDistributed,
					kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
				))
			}
			expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqA), dqoB.Name, utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "40").Obj()))
			expectClusterQueueOwnedBy(g, client.ObjectKeyFromObject(cqB), dqoA.Name, utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "100").Obj()))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})
