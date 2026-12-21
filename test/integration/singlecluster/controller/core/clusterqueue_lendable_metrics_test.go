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

package core

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("ClusterQueue lendable unused quota metrics", ginkgo.Label("controller:clusterqueue", "area:core"), func() {
	var (
		ns           *corev1.Namespace
		flavor       *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.MetricsForCohorts, true)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-clusterqueue-lendable-")
		ginkgo.DeferCleanup(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})

		flavor = utiltestingapi.MakeResourceFlavor("lendable-flavor").Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
		})

		clusterQueue = utiltestingapi.MakeClusterQueue("lendable-cq").
			Cohort("lendable-cohort").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("lendable-flavor").Resource(corev1.ResourceCPU, "10", "", "6").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		})
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("lendable-lq", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
		})
	})

	ginkgo.It("tracks lendable unused quota across reservation and stop", framework.SlowSpec, func() {
		ginkgo.By("Expecting initial lendable unused quota to match lendingLimit")
		behavioral.ExpectCQLendableUnusedQuota(clusterQueue, "lendable-flavor", string(corev1.ResourceCPU), 6)

		wl := utiltestingapi.MakeWorkload("lendable-wl", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "6").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		})

		ginkgo.By("Reserving 6 CPU consumes 2 CPU of lendable quota")
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, "lendable-flavor", "6").Obj()).Obj()
		integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl), admission)

		behavioral.ExpectCQLendableUnusedQuota(clusterQueue, "lendable-flavor", string(corev1.ResourceCPU), 4)

		ginkgo.By("Deleting the workload restores lendable quota")
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		behavioral.ExpectCQLendableUnusedQuota(clusterQueue, "lendable-flavor", string(corev1.ResourceCPU), 6)

		ginkgo.By("Stopping the ClusterQueue should force lendable to zero", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var cq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), &cq)).To(gomega.Succeed())
				cq.Spec.StopPolicy = new(kueue.Hold)
				g.Expect(k8sClient.Update(ctx, &cq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectCQLendableUnusedQuota(clusterQueue, "lendable-flavor", string(corev1.ResourceCPU), 0)
		})
	})

	ginkgo.It("tracks cohort lendable unused quota across multiple clusterqueues", framework.SlowSpec, func() {
		secondCQ := utiltestingapi.MakeClusterQueue("lendable-cq-2").
			Cohort("lendable-cohort").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("lendable-flavor").Resource(corev1.ResourceCPU, "8", "", "5").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, secondCQ)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, secondCQ, true)
		})
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, secondCQ)

		secondLQ := utiltestingapi.MakeLocalQueue("lendable-lq-2", ns.Name).ClusterQueue(secondCQ.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, secondLQ)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, secondLQ, true)
		})

		ginkgo.By("Expecting cohort lendable metric to aggregate both clusterqueues", func() {
			behavioral.ExpectCohortLendableUnusedQuota("lendable-cohort", "lendable-flavor", string(corev1.ResourceCPU), 11)
		})

		wl1 := utiltestingapi.MakeWorkload("lendable-wl-1", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "6").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl1)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl1, true)
		})

		wl2 := utiltestingapi.MakeWorkload("lendable-wl-2", ns.Name).
			Queue(kueue.LocalQueueName(secondLQ.Name)).
			Request(corev1.ResourceCPU, "4").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl2)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl2, true)
		})

		ginkgo.By("Admitting workloads in both clusterqueues updates the cohort lendable total", func() {
			admission1 := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "lendable-flavor", "6").Obj()).Obj()
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl1), admission1)

			admission2 := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(secondCQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "lendable-flavor", "4").Obj()).Obj()
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl2), admission2)

			behavioral.ExpectCQLendableUnusedQuota(clusterQueue, "lendable-flavor", string(corev1.ResourceCPU), 4)
			behavioral.ExpectCQLendableUnusedQuota(secondCQ, "lendable-flavor", string(corev1.ResourceCPU), 4)

			behavioral.ExpectCohortLendableUnusedQuota("lendable-cohort", "lendable-flavor", string(corev1.ResourceCPU), 8)
		})

		ginkgo.By("Stopping one clusterqueue removes its lendable contribution from the cohort", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var cq2 kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secondCQ), &cq2)).To(gomega.Succeed())
				cq2.Spec.StopPolicy = new(kueue.Hold)
				g.Expect(k8sClient.Update(ctx, &cq2)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectCQLendableUnusedQuota(secondCQ, "lendable-flavor", string(corev1.ResourceCPU), 0)
			behavioral.ExpectCohortLendableUnusedQuota("lendable-cohort", "lendable-flavor", string(corev1.ResourceCPU), 4)
		})

		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl1, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl2, true)
		behavioral.ExpectCohortLendableUnusedQuota("lendable-cohort", "lendable-flavor", string(corev1.ResourceCPU), 6)
	})

	ginkgo.It("keeps cohort lendable unused quota when holding a clusterqueue that uses only its own quota", framework.SlowSpec, func() {
		heldCQ := utiltestingapi.MakeClusterQueue("lendable-cq-held").
			Cohort("lendable-cohort").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("lendable-flavor").Resource(corev1.ResourceCPU, "4").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, heldCQ)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, heldCQ, true)
		})
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, heldCQ)

		heldLQ := utiltestingapi.MakeLocalQueue("lendable-lq-held", ns.Name).ClusterQueue(heldCQ.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, heldLQ)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, heldLQ, true)
		})

		wl := utiltestingapi.MakeWorkload("lendable-wl-held", ns.Name).
			Queue(kueue.LocalQueueName(heldLQ.Name)).
			Request(corev1.ResourceCPU, "4").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		})

		ginkgo.By("Reserving the whole nominal quota of the clusterqueue", func() {
			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(heldCQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "lendable-flavor", "4").Obj()).Obj()
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl), admission)
			behavioral.ExpectCohortLendableUnusedQuota("lendable-cohort", "lendable-flavor", string(corev1.ResourceCPU), 6)
		})

		ginkgo.By("Holding the clusterqueue keeps the cohort lendable unused quota", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var cq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(heldCQ), &cq)).To(gomega.Succeed())
				cq.Spec.StopPolicy = new(kueue.Hold)
				g.Expect(k8sClient.Update(ctx, &cq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// Reconcile records the cohort metrics before it writes the status.
			gomega.Eventually(func(g gomega.Gomega) {
				var cq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(heldCQ), &cq)).To(gomega.Succeed())
				g.Expect(cq.Status.Conditions).To(utiltesting.HaveConditionStatusFalseAndReason(kueue.ClusterQueueActive, kueue.ClusterQueueActiveReasonStopped))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectCohortLendableUnusedQuota("lendable-cohort", "lendable-flavor", string(corev1.ResourceCPU), 6)
		})
	})

	ginkgo.It("reports zero lendable unused quota for a terminating clusterqueue", framework.SlowSpec, func() {
		deletedCQ := utiltestingapi.MakeClusterQueue("lendable-cq-deleted").
			Cohort("lendable-cohort").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("lendable-flavor").Resource(corev1.ResourceCPU, "4").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, deletedCQ)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deletedCQ, true)
		})
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, deletedCQ)

		deletedLQ := utiltestingapi.MakeLocalQueue("lendable-lq-deleted", ns.Name).ClusterQueue(deletedCQ.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, deletedLQ)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deletedLQ, true)
		})

		wl := utiltestingapi.MakeWorkload("lendable-wl-deleted", ns.Name).
			Queue(kueue.LocalQueueName(deletedLQ.Name)).
			Request(corev1.ResourceCPU, "2").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		})

		ginkgo.By("Reserving part of the quota of the clusterqueue", func() {
			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(deletedCQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "lendable-flavor", "2").Obj()).Obj()
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl), admission)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectCQLendableUnusedQuota(deletedCQ, "lendable-flavor", string(corev1.ResourceCPU), 2)
			behavioral.ExpectCohortLendableUnusedQuota("lendable-cohort", "lendable-flavor", string(corev1.ResourceCPU), 8)
		})

		ginkgo.By("Deleting the clusterqueue while the workload holds its finalizer", func() {
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, deletedCQ)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				var cq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deletedCQ), &cq)).To(gomega.Succeed())
				g.Expect(cq.GetFinalizers()).Should(gomega.Equal([]string{kueue.ResourceInUseFinalizerName}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectCQLendableUnusedQuota(deletedCQ, "lendable-flavor", string(corev1.ResourceCPU), 0)
			behavioral.ExpectCohortLendableUnusedQuota("lendable-cohort", "lendable-flavor", string(corev1.ResourceCPU), 6)
		})
	})

	ginkgo.It("refreshes lendable unused quota in every ancestor cohort while a clusterqueue in a nested cohort is terminating", framework.SlowSpec, func() {
		childCohort := utiltestingapi.MakeCohort("lendable-child").
			Parent("lendable-cohort").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("lendable-flavor").Resource(corev1.ResourceCPU, "3").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, childCohort)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, childCohort, true)
		})

		nestedCQ := utiltestingapi.MakeClusterQueue("lendable-cq-nested").
			Cohort(kueue.CohortReference(childCohort.Name)).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("lendable-flavor").Resource(corev1.ResourceCPU, "4").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, nestedCQ)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nestedCQ, true)
		})
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, nestedCQ)

		nestedLQ := utiltestingapi.MakeLocalQueue("lendable-lq-nested", ns.Name).ClusterQueue(nestedCQ.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, nestedLQ)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nestedLQ, true)
		})

		wl := utiltestingapi.MakeWorkload("lendable-wl-nested", ns.Name).
			Queue(kueue.LocalQueueName(nestedLQ.Name)).
			Request(corev1.ResourceCPU, "2").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		})

		ginkgo.By("Admitting a workload within the nominal quota of the clusterqueue", func() {
			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(nestedCQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "lendable-flavor", "2").Obj()).Obj()
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl), admission)
			// A workload that only reserves quota loses it once its ClusterQueue is terminating.
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectCQLendableUnusedQuota(nestedCQ, "lendable-flavor", string(corev1.ResourceCPU), 2)
			behavioral.ExpectCohortLendableUnusedQuota("lendable-child", "lendable-flavor", string(corev1.ResourceCPU), 5)
			behavioral.ExpectCohortLendableUnusedQuota("lendable-cohort", "lendable-flavor", string(corev1.ResourceCPU), 11)
		})

		ginkgo.By("Deleting the clusterqueue while the workload holds its finalizer", func() {
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, nestedCQ)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				var cq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nestedCQ), &cq)).To(gomega.Succeed())
				g.Expect(cq.GetFinalizers()).Should(gomega.Equal([]string{kueue.ResourceInUseFinalizerName}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectCQLendableUnusedQuota(nestedCQ, "lendable-flavor", string(corev1.ResourceCPU), 0)
			behavioral.ExpectCohortLendableUnusedQuota("lendable-child", "lendable-flavor", string(corev1.ResourceCPU), 3)
			behavioral.ExpectCohortLendableUnusedQuota("lendable-cohort", "lendable-flavor", string(corev1.ResourceCPU), 9)
		})
	})
})
