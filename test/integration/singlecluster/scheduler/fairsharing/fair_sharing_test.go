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

package fairsharing

import (
	"math"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/metrics/testutil"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Scheduler", ginkgo.Label("feature:fairsharing"), func() {
	var (
		defaultFlavor *kueue.ResourceFlavor
		flavor1       *kueue.ResourceFlavor
		flavor2       *kueue.ResourceFlavor
		ns            *corev1.Namespace

		cohorts []*kueue.Cohort
		cqs     []*kueue.ClusterQueue
		lqs     []*kueue.LocalQueue
		wls     []*kueue.Workload
	)

	var createCohort = func(cohort *kueue.Cohort) *kueue.Cohort {
		behavioral.MustCreate(ctx, k8sClient, cohort)
		cohorts = append(cohorts, cohort)
		return cohort
	}

	var createQueue = func(cq *kueue.ClusterQueue) *kueue.ClusterQueue {
		behavioral.MustCreate(ctx, k8sClient, cq)
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)
		cqs = append(cqs, cq)

		lq := utiltestingapi.MakeLocalQueue(cq.Name, ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
		behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
		lqs = append(lqs, lq)
		return cq
	}

	var createWorkloadWithPriority = func(queue string, cpuRequests string, priority int32) *kueue.Workload {
		wl := utiltestingapi.MakeWorkloadWithGeneratedName("workload-", ns.Name).
			Priority(priority).
			Queue(kueue.LocalQueueName(queue)).
			Request(corev1.ResourceCPU, cpuRequests).Obj()
		wls = append(wls, wl)
		behavioral.MustCreate(ctx, k8sClient, wl)
		return wl
	}

	var createWorkload = func(queue string, cpuRequests string) *kueue.Workload {
		return createWorkloadWithPriority(queue, cpuRequests, 0)
	}

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(
			&config.AdmissionFairSharing{
				UsageHalfLifeTime: metav1.Duration{
					Duration: 1 * time.Second,
				},
				UsageSamplingInterval: metav1.Duration{
					Duration: 1 * time.Second,
				},
			},
		))
		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
		flavor1 = utiltestingapi.MakeResourceFlavor("flavor1").Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor1)
		flavor2 = utiltestingapi.MakeResourceFlavor("flavor2").Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor2)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})

	ginkgo.AfterEach(func() {
		for _, wl := range wls {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		}
		for _, lq := range lqs {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
		}
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		for _, cq := range cqs {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		}
		for _, cohort := range cohorts {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
		}
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor1, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor2, true)
	})

	ginkgo.When("Preemption is disabled", func() {
		var (
			cqA      *kueue.ClusterQueue
			cqB      *kueue.ClusterQueue
			cqShared *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			cqA = createQueue(utiltestingapi.MakeClusterQueue("a").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj(),
				).Obj())

			cqB = createQueue(utiltestingapi.MakeClusterQueue("b").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj(),
				).Obj())

			cqShared = createQueue(utiltestingapi.MakeClusterQueue("shared").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj(),
				).Obj())
		})

		ginkgo.It("Admits workloads respecting fair share", framework.SlowSpec, func() {
			ginkgo.By("Saturating cq-a")

			for range 10 {
				createWorkload("a", "1")
			}
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 8)
			behavioral.ExpectPendingWorkloadsMetric(cqA, 0, 2)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqA, 625.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqB, 0.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqShared, 0.0)

			ginkgo.By("Creating newer workloads in cq-b")
			behavioral.WaitForNextSecondAfterCreation(wls[len(wls)-1])
			for range 5 {
				createWorkload("b", "1")
			}
			behavioral.ExpectPendingWorkloadsMetric(cqB, 0, 5)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqA, 625.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqB, 0.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqShared, 0.0)

			// Admits 1 from cqA and 3 from cqB.
			ginkgo.By("Terminating 4 running workloads in cqA: shared quota is fair-shared")

			// Admit cqB workload.
			integration.FinishRunningWorkloadsInCQ(ctx, k8sClient, cqA, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqB, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 7)

			// Admit cqB workload.
			integration.FinishRunningWorkloadsInCQ(ctx, k8sClient, cqA, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqB, 2)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 6)

			// Admit cqB workload.
			integration.FinishRunningWorkloadsInCQ(ctx, k8sClient, cqA, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqB, 3)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 5)

			// Admit cqA workload.
			integration.FinishRunningWorkloadsInCQ(ctx, k8sClient, cqA, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqB, 3)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 5)

			behavioral.ExpectPendingWorkloadsMetric(cqA, 0, 1)
			behavioral.ExpectPendingWorkloadsMetric(cqB, 0, 2)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqA, 250.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqB, 250.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqShared, 0.0)

			ginkgo.By("Terminating 2 more running workloads in cqA: cqB starts to take over shared quota")
			integration.FinishRunningWorkloadsInCQ(ctx, k8sClient, cqA, 2)

			// Admits last 1 from cqA and 1 from cqB.
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 4)
			behavioral.ExpectPendingWorkloadsMetric(cqA, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqB, 4)
			behavioral.ExpectPendingWorkloadsMetric(cqB, 0, 1)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqA, 125.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqB, 375.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqShared, 0.0)

			ginkgo.By("Checking that weight share status changed")
			cqAKey := client.ObjectKeyFromObject(cqA)
			createdCqA := &kueue.ClusterQueue{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, cqAKey, createdCqA)).Should(gomega.Succeed())
				g.Expect(createdCqA.Status.FairSharing).Should(gomega.BeComparableTo(&kueue.FairSharingStatus{WeightedShare: 125}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Shouldn't reserve quota because not enough resources", framework.SlowSpec, func() {
			wl := createWorkload("a", "10")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
						Message: "couldn't assign flavors to pod set main: insufficient quota for cpu in flavor default, previously considered podsets requests (0) + current podset request (10) > maximum capacity (8)",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Preemption is enabled", func() {
		var (
			cqA *kueue.ClusterQueue
			cqB *kueue.ClusterQueue
			cqC *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			cqA = createQueue(utiltestingapi.MakeClusterQueue("a").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).
				Obj())

			cqB = createQueue(utiltestingapi.MakeClusterQueue("b").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).
				Obj())

			cqC = createQueue(utiltestingapi.MakeClusterQueue("c").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).
				Obj())
		})

		ginkgo.It("Admits workloads respecting fair share", framework.SlowSpec, func() {
			ginkgo.By("Saturating cq-a")
			for range 10 {
				createWorkload("a", "1")
			}
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 9)
			behavioral.ExpectPendingWorkloadsMetric(cqA, 0, 1)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqA, 6.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqB, 0.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqC, 0.0)

			ginkgo.By("Creating newer workloads in cq-b")
			for range 5 {
				createWorkload("b", "1")
			}
			behavioral.ExpectPendingWorkloadsMetric(cqB, 5, 0)

			ginkgo.By("Finishing eviction of 4 running workloads in cqA: shared quota is fair-shared")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cqA, 4)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqB, 4)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqA, 2.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqB, 1.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqC, 0.0)

			ginkgo.By("cq-c reclaims one unit, preemption happens in cq-a")
			cWorkload := utiltestingapi.MakeWorkload("c0", ns.Name).Queue("c").Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, cWorkload)
			behavioral.ExpectPendingWorkloadsMetric(cqC, 1, 0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqA, 2.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqB, 1.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqC, 0.0)

			ginkgo.By("Finishing eviction of 1 running workloads in the CQ with highest usage: cqA")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cqA, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqC, 1)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqA, 1.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqB, 1.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqC, 0.0)

			ginkgo.By("Checking that weight share status changed")
			cqAKey := client.ObjectKeyFromObject(cqA)
			createdCqA := &kueue.ClusterQueue{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, cqAKey, createdCqA)).Should(gomega.Succeed())
				g.Expect(createdCqA.Status.FairSharing).ShouldNot(gomega.BeNil())
				g.Expect(createdCqA.Status.FairSharing).Should(gomega.BeComparableTo(&kueue.FairSharingStatus{WeightedShare: 112}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Intra-clusterqueue candidates would temporarily lower preemptor DRS to preempt cross-clusterqueue workload", func() {
		var (
			cqP *kueue.ClusterQueue
			cqT *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("loop-cohort").Obj())

			cqP = createQueue(utiltestingapi.MakeClusterQueue("cq-p-" + ns.Name).
				Cohort("loop-cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "50").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				FairWeight(resource.MustParse("1")).
				Obj())

			cqT = createQueue(utiltestingapi.MakeClusterQueue("cq-t-" + ns.Name).
				Cohort("loop-cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "50").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerOrNewerEqualPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				FairWeight(resource.MustParse("1")).
				Obj())
		})

		ginkgo.It("should prevent cross-clusterqueue preemption when total preemptor demand DRS exceeds target DRS", func() {
			ginkgo.By("Step 1: Admitting p-small (30 CPU) in cq-p and t-hero (70 CPU) in cq-t")
			pSmall := utiltestingapi.MakeWorkload("p-small", ns.Name).
				Queue(kueue.LocalQueueName(cqP.Name)).
				Request(corev1.ResourceCPU, "30").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, pSmall)
			wls = append(wls, pSmall)

			tHero := utiltestingapi.MakeWorkload("t-hero", ns.Name).
				Queue(kueue.LocalQueueName(cqT.Name)).
				Request(corev1.ResourceCPU, "70").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, tHero)
			wls = append(wls, tHero)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pSmall, tHero)

			ginkgo.By("Step 2: Creating p-hero (60 CPU) with higher priority in cq-p")
			pHero := utiltestingapi.MakeWorkload("p-hero", ns.Name).
				Queue(kueue.LocalQueueName(cqP.Name)).
				Request(corev1.ResourceCPU, "60").
				Priority(10).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, pHero)
			wls = append(wls, pHero)

			ginkgo.By("Step 3: Ensuring p-hero cannot preempt t-hero or cause a preemption loop")
			// Preemptor's total demand with p-hero would be 30 + 60 = 90 CPU (borrowing 40),
			// which exceeds t-hero's borrowing (20 CPU, 70 - 50).
			// Therefore, t-hero should not be preempted, p-small should not be evicted,
			// and p-hero should remain pending.
			gomega.Consistently(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tHero), &wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(&wl)).To(gomega.BeTrue(), "t-hero should remain admitted")
				g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadPreempted)).To(gomega.BeFalse(), "t-hero should not be preempted")

				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pSmall), &wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(&wl)).To(gomega.BeTrue(), "p-small should remain admitted")
				g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadPreempted)).To(gomega.BeFalse(), "p-small should not be preempted")

				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pHero), &wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(&wl)).To(gomega.BeFalse(), "p-hero should not be admitted")
			}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("ClusterQueue is borrowing on an uncontested flavor", func() {
		var (
			cqPreemptor *kueue.ClusterQueue
			cqVictim    *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("uncontested-cohort").Obj())

			cqPreemptor = createQueue(utiltestingapi.MakeClusterQueue("cq-preemptor-" + ns.Name).
				Cohort("uncontested-cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavor1.Name).Resource(corev1.ResourceCPU, "4").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				FairWeight(resource.MustParse("1")).
				Obj())

			cqVictim = createQueue(utiltestingapi.MakeClusterQueue("cq-victim-"+ns.Name).
				Cohort("uncontested-cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavor1.Name).Resource(corev1.ResourceCPU, "2").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavor2.Name).Resource(corev1.ResourceCPU, "2").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				FairWeight(resource.MustParse("1")).
				Obj())

			createQueue(utiltestingapi.MakeClusterQueue("cq-lender-" + ns.Name).
				Cohort("uncontested-cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavor2.Name).Resource(corev1.ResourceCPU, "8").Obj(),
				).
				FairWeight(resource.MustParse("1")).
				Obj())
		})

		ginkgo.It("does not preempt workloads within nominal quota when CQ is borrowing on an uncontested flavor", func() {
			ginkgo.By("Admitting 3 workloads (1 CPU each) on contested flavor in victim CQ (borrowing 1 CPU)")
			vContested1 := utiltestingapi.MakeWorkload("v-contested-1", ns.Name).
				Queue(kueue.LocalQueueName(cqVictim.Name)).
				Request(corev1.ResourceCPU, "1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, vContested1)
			wls = append(wls, vContested1)

			vContested2 := utiltestingapi.MakeWorkload("v-contested-2", ns.Name).
				Queue(kueue.LocalQueueName(cqVictim.Name)).
				Request(corev1.ResourceCPU, "1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, vContested2)
			wls = append(wls, vContested2)

			vContested3 := utiltestingapi.MakeWorkload("v-contested-3", ns.Name).
				Queue(kueue.LocalQueueName(cqVictim.Name)).
				Request(corev1.ResourceCPU, "1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, vContested3)
			wls = append(wls, vContested3)

			ginkgo.By("Admitting 1 workload (10 CPU) on uncontested flavor in victim CQ (borrowing 8 CPU from lender)")
			vUncontested := utiltestingapi.MakeWorkload("v-uncontested", ns.Name).
				Queue(kueue.LocalQueueName(cqVictim.Name)).
				Request(corev1.ResourceCPU, "10").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, vUncontested)
			wls = append(wls, vUncontested)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, vContested1, vContested2, vContested3, vUncontested)

			ginkgo.By("Creating incoming workload in preemptor CQ requesting 5 CPU on contested flavor")
			pIncoming := utiltestingapi.MakeWorkload("p-incoming", ns.Name).
				Queue(kueue.LocalQueueName(cqPreemptor.Name)).
				Request(corev1.ResourceCPU, "5").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, pIncoming)
			wls = append(wls, pIncoming)

			ginkgo.By("Ensuring victim workloads are not preempted beyond nominal and incoming remains pending")
			gomega.Consistently(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vContested1), &wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(&wl)).To(gomega.BeTrue(), "v-contested-1 should remain admitted")
				g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadPreempted)).To(gomega.BeFalse(), "v-contested-1 should not be preempted")

				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vContested2), &wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(&wl)).To(gomega.BeTrue(), "v-contested-2 should remain admitted")
				g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadPreempted)).To(gomega.BeFalse(), "v-contested-2 should not be preempted")

				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vContested3), &wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(&wl)).To(gomega.BeTrue(), "v-contested-3 should remain admitted")
				g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadPreempted)).To(gomega.BeFalse(), "v-contested-3 should not be preempted")

				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pIncoming), &wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(&wl)).To(gomega.BeFalse(), "p-incoming should not be admitted")
			}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Preemption is enabled and CQs have 0 weight", func() {
		var (
			cqA *kueue.ClusterQueue
			cqB *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("top-cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "8").Obj(),
				).Obj())

			cqA = createQueue(utiltestingapi.MakeClusterQueue("best-effort-cq-a-" + ns.Name).
				Cohort("top-cohort").
				FairWeight(resource.MustParse("0")).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj())

			cqB = createQueue(utiltestingapi.MakeClusterQueue("best-effort-cq-b-" + ns.Name).
				Cohort("top-cohort").
				FairWeight(resource.MustParse("0")).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj())
		})

		ginkgo.It("should not cause an infinite preemption cycle", func() {
			ginkgo.By("Creating two workloads in cqA")
			wlA1 := createWorkloadWithPriority(cqA.Name, "4", 9001)
			wlA2 := createWorkloadWithPriority(cqA.Name, "4", 100)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1, wlA2)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqA, "", 2)
			// Sanity check asserting reserving_active_workloads to verify metric correctness after update
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 2)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqB, "", 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqB, 0)

			ginkgo.By("Creating a workload in cqB that should preempt one from cqA")
			wlB1 := createWorkloadWithPriority(cqB.Name, "4", 100)

			ginkgo.By("Check Preemptions")
			behavioral.ExpectPreemptedWorkloadsTotalMetric(cqA.Name, "InCohortFairSharing", 0)
			behavioral.ExpectPreemptedWorkloadsTotalMetric(cqB.Name, "InCohortFairSharing", 1)

			ginkgo.By("Waiting for preemption and eviction")
			// wlA2 will be preempted as it is lower priority than wlA1
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlA2)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlA2)
			behavioral.ExpectEvictedWorkloadsTotalMetric(cqA.Name, kueue.WorkloadEvictedByPreemption, "", "", 1)

			ginkgo.By("Check Admission")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB1)

			ginkgo.By("Verify both workloads running")
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqB, 1)

			ginkgo.By("Checking that there are no more preemptions")
			behavioral.ExpectPreemptedWorkloadsTotalMetric(cqA.Name, "InCohortFairSharing", 0)
			behavioral.ExpectPreemptedWorkloadsTotalMetric(cqB.Name, "InCohortFairSharing", 1)
			behavioral.ExpectEvictedWorkloadsTotalMetric(cqA.Name, kueue.WorkloadEvictedByPreemption, "", "", 1)
			behavioral.ExpectEvictedWorkloadsTotalMetric(cqB.Name, kueue.WorkloadEvictedByPreemption, "", "", 0)
		})

		ginkgo.It("Should prevent other workloads from stealing quota when preemptor is waiting for multiple evictions", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PrioritizePreemptorWorkloads, true)

			cohort := createCohort(utiltestingapi.MakeCohort(kueue.CohortReference("thrash-cohort-" + ns.Name)).Obj())

			cq1 := createQueue(utiltestingapi.MakeClusterQueue("cq-1-" + ns.Name).
				Cohort(kueue.CohortReference(cohort.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").
						Resource(corev1.ResourceMemory, "10").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj())

			cq2 := createQueue(utiltestingapi.MakeClusterQueue("cq-2-" + ns.Name).
				Cohort(kueue.CohortReference(cohort.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").
						Resource(corev1.ResourceMemory, "10").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj())

			createWorkloadWithCPUAndMemory := func(queue string, cpu, memory string, priority int32) *kueue.Workload {
				ginkgo.GinkgoHelper()
				wl := utiltestingapi.MakeWorkloadWithGeneratedName("wl-", ns.Name).
					Priority(priority).
					Queue(kueue.LocalQueueName(queue)).
					Request(corev1.ResourceCPU, cpu).
					Request(corev1.ResourceMemory, memory).Obj()
				wls = append(wls, wl)
				behavioral.MustCreate(ctx, k8sClient, wl)
				return wl
			}

			ginkgo.By("Creating wlA in cq-2")
			wlA := createWorkloadWithCPUAndMemory(cq2.Name, "1", "0", 100)

			ginkgo.By("Creating wlB in cq-2")
			wlB := createWorkloadWithCPUAndMemory(cq2.Name, "1", "0", 100)

			ginkgo.By("Waiting for wlA and wlB to be admitted")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA, wlB)

			ginkgo.By("Creating preemptor-wl in cq-1")
			preemptorWl := createWorkloadWithCPUAndMemory(cq1.Name, "10", "10", 0)

			ginkgo.By("Waiting for wlA and wlB to be preempted/evicted")
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlA, wlB)

			ginkgo.By("Finishing eviction for wlA")
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlA)

			ginkgo.By("Ensuring wlA is not re-admitted in the interim")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlA), wlA)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(wlA)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Finishing eviction for wlB")
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlB)

			ginkgo.By("Waiting for preemptorWl to be re-admitted")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, preemptorWl)
		})

		ginkgo.It("Should not reclaim quota when preemptor borrows another requested resource", func() {
			cohort := createCohort(utiltestingapi.MakeCohort(kueue.CohortReference("partial-borrowing-cohort-" + ns.Name)).Obj())

			preemptorCQ := createQueue(utiltestingapi.MakeClusterQueue("preemptor-cq-" + ns.Name).
				Cohort(kueue.CohortReference(cohort.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "2Gi").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj())

			borrowerCQ := createQueue(utiltestingapi.MakeClusterQueue("borrower-cq-" + ns.Name).
				Cohort(kueue.CohortReference(cohort.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").
						Resource(corev1.ResourceMemory, "0").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj())

			createQueue(utiltestingapi.MakeClusterQueue("memory-lender-cq-" + ns.Name).
				Cohort(kueue.CohortReference(cohort.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceMemory, "10Gi").Obj(),
				).
				Obj())

			saturatedCQ := createQueue(utiltestingapi.MakeClusterQueue("saturated-cq-" + ns.Name).
				Cohort(kueue.CohortReference(cohort.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "20").Obj(),
				).
				Obj())

			ginkgo.By("Creating a workload that borrows CPU from the preemptor ClusterQueue")
			borrowerWl := utiltestingapi.MakeWorkloadWithGeneratedName("wl-", ns.Name).
				Queue(kueue.LocalQueueName(borrowerCQ.Name)).
				Request(corev1.ResourceCPU, "4").
				Request(corev1.ResourceMemory, "0").Obj()
			wls = append(wls, borrowerWl)
			behavioral.MustCreate(ctx, k8sClient, borrowerWl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, borrowerWl)

			ginkgo.By("Creating a workload in another ClusterQueue with a higher share")
			saturatedWl := utiltestingapi.MakeWorkloadWithGeneratedName("wl-", ns.Name).
				Queue(kueue.LocalQueueName(saturatedCQ.Name)).
				Request(corev1.ResourceCPU, "20").Obj()
			wls = append(wls, saturatedWl)
			behavioral.MustCreate(ctx, k8sClient, saturatedWl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, saturatedWl)

			ginkgo.By("Creating a preemptor that is within nominal CPU but borrows memory")
			preemptorWl := utiltestingapi.MakeWorkloadWithGeneratedName("wl-", ns.Name).
				Queue(kueue.LocalQueueName(preemptorCQ.Name)).
				Request(corev1.ResourceCPU, "4").
				Request(corev1.ResourceMemory, "6Gi").Obj()
			wls = append(wls, preemptorWl)
			behavioral.MustCreate(ctx, k8sClient, preemptorWl)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, preemptorWl)

			ginkgo.By("Ensuring fair-sharing preemption does not reclaim the CPU-borrowing workload")
			behavioral.ExpectPreemptedWorkloadsTotalMetric(preemptorCQ.Name, kueue.InCohortReclamationReason, 0)
			gomega.Consistently(func(g gomega.Gomega) {
				createdBorrower := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(borrowerWl), createdBorrower)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdBorrower)).To(gomega.BeTrue())

				preemptedCond := apimeta.FindStatusCondition(createdBorrower.Status.Conditions, kueue.WorkloadEvicted)
				if preemptedCond != nil && preemptedCond.Reason == kueue.WorkloadPreempted {
					g.Expect(preemptedCond.Status).ToNot(gomega.Equal(metav1.ConditionTrue))
				}

				createdSaturated := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(saturatedWl), createdSaturated)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdSaturated)).To(gomega.BeTrue())

				createdPreemptor := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(preemptorWl), createdPreemptor)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdPreemptor)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("should have NaN weighted share metric", func() {
			ginkgo.By("Creating a workload in cqA")
			wlA1 := createWorkloadWithPriority(cqA.Name, "4", 100)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqA, "", 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 1)

			ginkgo.By("checking the weighted share metric")
			gomega.Eventually(func(g gomega.Gomega) {
				lvs := []string{cqA.Name, string(cqA.Spec.CohortName), roletracker.RoleStandalone}
				metric := metrics.ClusterQueueWeightedShare.WithLabelValues(lvs...)
				v, err := testutil.GetGaugeMetricValue(metric)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				g.Expect(math.IsNaN(v)).Should(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("A flavor is removed from a ClusterQueue while its workloads keep running", func() {
		var (
			cohortName kueue.CohortReference
			cqA        *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			cohortName = kueue.CohortReference("removed-flavor-" + ns.Name)
			createCohort(utiltestingapi.MakeCohort(cohortName).Obj())

			cqA = createQueue(utiltestingapi.MakeClusterQueue("removed-flavor-cq-a-"+ns.Name).
				Cohort(cohortName).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "4").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj())
		})

		ginkgo.It("lets a ClusterQueue that got the flavor's quota reclaim it", func() {
			ginkgo.By("Admitting a workload on flavor1 in cqA")
			wlA := createWorkload(cqA.Name, "4")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA)

			ginkgo.By("Removing flavor1 from cqA while the workload stays admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				createdCqA := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqA), createdCqA)).Should(gomega.Succeed())
				createdCqA.Spec.ResourceGroups[0].Flavors = createdCqA.Spec.ResourceGroups[0].Flavors[1:]
				g.Expect(k8sClient.Update(ctx, createdCqA)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Giving flavor1's quota to cqB")
			cqB := createQueue(utiltestingapi.MakeClusterQueue("removed-flavor-cq-b-" + ns.Name).
				Cohort(cohortName).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "4").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj())

			ginkgo.By("Reclaiming cqB's nominal quota from the workload in cqA")
			wlB := createWorkload(cqB.Name, "4")
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlA)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlA)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB)
		})
	})

	ginkgo.When("A ClusterQueue with 0 weight borrows a resource its Cohort has nothing lendable for", func() {
		var cqA *kueue.ClusterQueue
		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("top-cohort").Obj())

			cqA = createQueue(utiltestingapi.MakeClusterQueue("best-effort-cq-a-" + ns.Name).
				Cohort("top-cohort").
				FairWeight(resource.MustParse("0")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj(),
				).Obj())
		})

		ginkgo.It("should report the maximum weighted share once its nominal quota is withdrawn", func() {
			ginkgo.By("Admitting a workload within the nominal quota of cqA")
			wlA1 := createWorkloadWithPriority(cqA.Name, "4", 100)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1)
			gomega.Eventually(func(g gomega.Gomega) {
				createdCqA := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqA), createdCqA)).Should(gomega.Succeed())
				g.Expect(createdCqA.Status.FairSharing).Should(gomega.BeComparableTo(&kueue.FairSharingStatus{WeightedShare: 0}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Withdrawing the nominal quota of cqA while the workload stays admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				createdCqA := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqA), createdCqA)).Should(gomega.Succeed())
				createdCqA.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("0")
				g.Expect(k8sClient.Update(ctx, createdCqA)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Checking the weighted share of cqA")
			gomega.Eventually(func(g gomega.Gomega) {
				createdCqA := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqA), createdCqA)).Should(gomega.Succeed())
				g.Expect(createdCqA.Status.FairSharing).Should(gomega.BeComparableTo(&kueue.FairSharingStatus{WeightedShare: math.MaxInt64}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("A ClusterQueue with a small weight borrows far more than its Cohort can lend", func() {
		var cqA *kueue.ClusterQueue
		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("top-cohort").Obj())

			cqA = createQueue(utiltestingapi.MakeClusterQueue("small-weight-cq-a-" + ns.Name).
				Cohort("top-cohort").
				FairWeight(resource.MustParse("2n")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "30000").Obj(),
				).Obj())
			createQueue(utiltestingapi.MakeClusterQueue("lending-cq-b-" + ns.Name).
				Cohort("top-cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1m").Obj(),
				).Obj())
		})

		// 30000 CPU borrowed against 1m lendable is 3e10 per thousand, and
		// 3e10 / 2e-9 = 1.5e19 is past the int64 range.
		ginkgo.It("should report the maximum weighted share once its nominal quota is withdrawn", func() {
			ginkgo.By("Admitting a workload within the nominal quota of cqA")
			wlA1 := createWorkloadWithPriority(cqA.Name, "30000", 100)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1)
			gomega.Eventually(func(g gomega.Gomega) {
				createdCqA := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqA), createdCqA)).Should(gomega.Succeed())
				g.Expect(createdCqA.Status.FairSharing).Should(gomega.BeComparableTo(&kueue.FairSharingStatus{WeightedShare: 0}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Withdrawing the nominal quota of cqA while the workload stays admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				createdCqA := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqA), createdCqA)).Should(gomega.Succeed())
				createdCqA.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("0")
				g.Expect(k8sClient.Update(ctx, createdCqA)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Checking the weighted share of cqA")
			gomega.Eventually(func(g gomega.Gomega) {
				createdCqA := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqA), createdCqA)).Should(gomega.Succeed())
				g.Expect(createdCqA.Status.FairSharing).Should(gomega.BeComparableTo(&kueue.FairSharingStatus{WeightedShare: math.MaxInt64}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("RecomputeAssignmentUponPreemptionTargetsOverlap with multiple flavors", func() {
		var (
			cqHero *kueue.ClusterQueue
			cqTiny *kueue.ClusterQueue
			cqRest *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("cohort-a").Obj())

			cqHero = createQueue(utiltestingapi.MakeClusterQueue("cq-hero").
				Cohort("cohort-a").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavor1.Name).
						Resource(corev1.ResourceCPU, "100").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavor2.Name).
						Resource(corev1.ResourceCPU, "100").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).Obj())

			cqTiny = createQueue(utiltestingapi.MakeClusterQueue("cq-tiny").
				Cohort("cohort-a").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavor1.Name).
						Resource(corev1.ResourceCPU, "50").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavor2.Name).
						Resource(corev1.ResourceCPU, "50").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).Obj())
			cqRest = createQueue(utiltestingapi.MakeClusterQueue("cq-rest").
				Cohort("cohort-a").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavor1.Name).
						Resource(corev1.ResourceCPU, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavor2.Name).
						Resource(corev1.ResourceCPU, "0").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).Obj())
		})

		ginkgo.It("hero workload sticks to preferred flavor if overlap resolved", framework.SlowSpec, func() {
			ginkgo.By("Admitting initial workloads")
			wlA := createWorkloadWithPriority(cqRest.Name, "150", 10) // flavor1
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA)

			wlB := createWorkloadWithPriority(cqRest.Name, "150", 10) // flavor2
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB)

			ginkgo.By("Creating competing workloads")
			wlHero := createWorkloadWithPriority(cqHero.Name, "100", 100)
			wlTiny := createWorkloadWithPriority(cqTiny.Name, "50", 50)

			ginkgo.By("Waiting for preemption and eviction")
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlA)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlA)

			ginkgo.By("Hero and Tiny workloads are admitted in preferred flavor")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlHero, wlTiny)

			// Verify that wlB was NOT preempted (flavor2 untouched)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlB), wlB)).To(gomega.Succeed())
			gomega.Expect(wlB.Status.Conditions).NotTo(gomega.ContainElement(gomega.HaveField("Type", kueue.WorkloadPreempted)))
		})
	})

	ginkgo.When("using hierarchical cohorts", func() {
		ginkgo.It("admits workloads respecting fair share", func() {
			//         root
			//        /    \
			//       fl     fr
			//     /   \     \
			//    sl   sr    bank
			//    /     \
			//   cqL    cqR
			cohortFirstLeft := createCohort(utiltestingapi.MakeCohort("first-left").Parent("root").Obj())
			cohortFirstRight := createCohort(utiltestingapi.MakeCohort("first-right").Parent("root").Obj())
			cohortSecondLeft := createCohort(utiltestingapi.MakeCohort("second-left").Parent("first-left").Obj())
			cohortSecondRight := createCohort(utiltestingapi.MakeCohort("second-right").Parent("first-left").Obj())
			cohortBank := createCohort(utiltestingapi.MakeCohort("bank").Parent("first-right").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj())

			cqSecondLeft := createQueue(utiltestingapi.MakeClusterQueue("second-left").
				Cohort("second-left").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "2").Obj(),
				).Obj())

			cqSecondRight := createQueue(utiltestingapi.MakeClusterQueue("second-right").
				Cohort("second-right").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "2").Obj(),
				).Obj())
			expectCohortWeightedShare(cohortFirstLeft.Name, 0.0)
			expectCohortWeightedShare(cohortFirstRight.Name, 0.0)
			expectCohortWeightedShare(cohortBank.Name, 0.0)

			ginkgo.By("Adding workloads to cqSecondLeft and cqSecondRight in round-robin fashion")
			for range 5 {
				createWorkload("second-left", "1")
				createWorkload("second-right", "1")
			}

			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqSecondLeft, "", 5)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqSecondLeft, 5)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqSecondRight, "", 5)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqSecondRight, 5)
			expectCohortWeightedShare(cohortFirstLeft.Name, 6.0*1000.0/14.0)
			expectCohortWeightedShare(cohortFirstRight.Name, 0.0)
			expectCohortWeightedShare(cohortSecondLeft.Name, 3.0*1000.0/14.0)
			expectCohortWeightedShare(cohortSecondRight.Name, 3.0*1000.0/14.0)
			expectCohortWeightedShare(cohortBank.Name, 0.0)
		})
		ginkgo.It("preempts workloads to enforce fair share", framework.SlowSpec, func() {
			// below are Cohorts and their fair
			// weights. 12 CPUs are provided by the root
			// Cohort
			//            root
			//          /      \
			//        /          \
			// best-effort(0.5)  research
			//                   /   |    \
			//                  /    |     \
			//          chemistry  physics   llm(2.0)
			createCohort(utiltestingapi.MakeCohort("root").ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "12").Obj()).Obj())
			createCohort(utiltestingapi.MakeCohort("research").Parent("root").Obj())
			createCohort(utiltestingapi.MakeCohort("chemistry").Parent("research").Obj())
			createCohort(utiltestingapi.MakeCohort("physics").Parent("research").Obj())
			createCohort(utiltestingapi.MakeCohort("llm").FairWeight(resource.MustParse("2.0")).Parent("research").Obj())
			createCohort(utiltestingapi.MakeCohort("best-effort").FairWeight(resource.MustParse("0.5")).Parent("root").Obj())

			preemptionPolicy := kueue.ClusterQueuePreemption{
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
			}
			zeroQuota := *utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()

			chemistryQueue := createQueue(utiltestingapi.MakeClusterQueue("chemistry-queue").Cohort("chemistry").ResourceGroup(zeroQuota).Preemption(preemptionPolicy).Obj())
			physicsQueue := createQueue(utiltestingapi.MakeClusterQueue("physics-queue").Cohort("physics").ResourceGroup(zeroQuota).Preemption(preemptionPolicy).Obj())
			llmQueue := createQueue(utiltestingapi.MakeClusterQueue("llm-queue").Cohort("llm").ResourceGroup(zeroQuota).Preemption(preemptionPolicy).Obj())
			bestEffortQueue := createQueue(utiltestingapi.MakeClusterQueue("best-effort-queue").Cohort("best-effort").ResourceGroup(zeroQuota).Obj())

			ginkgo.By("all capacity used")
			for range 6 {
				createWorkloadWithPriority(bestEffortQueue.GetName(), "1", -1)
				createWorkloadWithPriority(physicsQueue.GetName(), "1", -1)
			}
			expectCohortWeightedShare("best-effort", 1000.0)
			expectCohortWeightedShare("physics", 500.0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(bestEffortQueue, "", 6)
			behavioral.ExpectReservingActiveWorkloadsMetric(bestEffortQueue, 6)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(physicsQueue, "", 6)
			behavioral.ExpectReservingActiveWorkloadsMetric(physicsQueue, 6)

			ginkgo.By("create high priority workloads")
			for range 6 {
				for _, cq := range cqs {
					createWorkloadWithPriority(cq.GetName(), "1", 100)
				}
			}

			ginkgo.By("preempt workloads")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, bestEffortQueue, 2)
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, physicsQueue, 4)

			ginkgo.By("share is fair with respect to each parent")
			// parent root
			expectCohortWeightedShare("best-effort", 4.0*1000.0/12.0/0.5)
			expectCohortWeightedShare("research", 8.0*1000.0/12.0)
			// parent research
			expectCohortWeightedShare("chemistry", 2.0*1000.0/12.0)
			expectCohortWeightedShare("physics", 2.0*1000.0/12.0)
			expectCohortWeightedShare("llm", 4.0*1000.0/12.0/2.0)

			ginkgo.By("number workloads admitted proportional to share at each level")
			behavioral.ExpectReservingActiveWorkloadsMetric(bestEffortQueue, 4)
			behavioral.ExpectReservingActiveWorkloadsMetric(chemistryQueue, 2)
			behavioral.ExpectReservingActiveWorkloadsMetric(physicsQueue, 2)
			behavioral.ExpectReservingActiveWorkloadsMetric(llmQueue, 4)
		})

		ginkgo.It("should have NaN weighted share metric for a 0-weight borrowing cohort", func() {
			createCohort(utiltestingapi.MakeCohort("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
				Obj())
			childCohort := createCohort(utiltestingapi.MakeCohort("child").
				Parent("root").
				FairWeight(resource.MustParse("0")).
				Obj())
			cq := createQueue(utiltestingapi.MakeClusterQueue("best-effort-cq").
				Cohort("child").
				FairWeight(resource.MustParse("0")).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
				Obj())

			wl := createWorkload(cq.Name, "2")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			// A zero-weight borrowing Cohort has a +Inf weighted share, which is
			// reported as MaxInt64 in the status and as NaN in the metric, matching
			// the ClusterQueue behaviour and the metric help text.
			expectCohortWeightedShare(childCohort.Name, math.Inf(1))
		})
	})

	ginkgo.When("using hierarchical cohorts with several flavors", func() {
		var (
			cqp1 *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("root-cohort").Obj())
			createCohort(utiltestingapi.MakeCohort("cohort-a").
				Parent("root-cohort").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "0", "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "0", "10").Obj(),
				).
				Obj())
			createCohort(utiltestingapi.MakeCohort("cohort-b").
				Parent("root-cohort").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "0", "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "0", "10").Obj(),
				).
				Obj())

			fungibility := kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
			}
			preemption := kueue.ClusterQueuePreemption{
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
			}

			cqp1 = createQueue(utiltestingapi.MakeClusterQueue("cq-p1").
				Cohort("cohort-a").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "3", "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "3", "10").Obj(),
				).
				FlavorFungibility(fungibility).
				Preemption(preemption).
				Obj())

			createQueue(utiltestingapi.MakeClusterQueue("cq-p2").
				Cohort("cohort-a").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "3", "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "3", "10").Obj(),
				).
				FlavorFungibility(fungibility).
				Preemption(preemption).
				Obj())

			createQueue(utiltestingapi.MakeClusterQueue("cq-p3").
				Cohort("cohort-a").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "2", "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "4", "10").Obj(),
				).
				FlavorFungibility(fungibility).
				Preemption(preemption).
				Obj())

			createQueue(utiltestingapi.MakeClusterQueue("cq-p4").
				Cohort("cohort-b").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "2", "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "0", "10").Obj(),
				).
				FlavorFungibility(fungibility).
				Preemption(preemption).
				Obj())
		})

		// Since CohortA has 18CPU quota, we expect that
		// all 18 CPUs scheduled are within this guarantee.
		// On the otherhand, cq-p1 only has 6 quota, and
		// has to borrow 12. There are 20 cpus are available from
		// perspective of CohortA, and root, which serve as denominators.
		//
		// WeightedShare(CohortA) = 0/20 * 1000 = 0
		// WeightedShare(cq-p1)  = 12/20 * 1000 = 600
		ginkgo.It("Prefers flavor with remaining guarantees at Cohort level", framework.SlowSpec, func() {
			ginkgo.By("Creating workloads")
			for range 18 {
				createWorkload("cq-p1", "1")
			}
			ginkgo.By("Workloads active")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp1, "", 18)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqp1, 18)

			ginkgo.By("Expected Weighted Shares")
			behavioral.ExpectClusterQueueWeightedShareMetric(cqp1, 600.0)
			expectCohortWeightedShare("cohort-a", 0.0)
		})
	})

	// kueue#7101
	ginkgo.When("ClusterQueue head is ineligible for admission due to DominantResourceShare", func() {
		var (
			cqp1 *kueue.ClusterQueue
			cqp2 *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("cohort-a").
				Parent("root-cohort").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "9").Obj(),
				).
				Obj())

			fungibility := kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
			}
			preemption := kueue.ClusterQueuePreemption{
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
			}

			cqp1 = createQueue(utiltestingapi.MakeClusterQueue("cq-p1").
				Cohort("cohort-a").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "0").Obj(),
				).
				FlavorFungibility(fungibility).
				Preemption(preemption).
				Obj())

			cqp2 = createQueue(utiltestingapi.MakeClusterQueue("cq-p2").
				Cohort("cohort-a").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "0").Obj(),
				).
				FlavorFungibility(fungibility).
				Preemption(preemption).
				Obj())
		})

		// The first workload preempted satisfies
		// LessThanOrEqualToFinalShare: 5 <= 6
		// while the second workload preempted satisfies
		// LessThanInitialShare policy: 5 < 6
		ginkgo.It("workload of size 5 preempts using LessThanInitialShare policy and admits", func() {
			ginkgo.By("Create workloads in queue1")
			for range 4 {
				createWorkload("cq-p1", "2")
			}
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp1, "", 4)

			ginkgo.By("Create workload in queue2")
			createWorkload("cq-p2", "5")

			ginkgo.By("Complete preemption")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cqp1, 2)

			ginkgo.By("Expected Total Admitted Workloads and Weighted Share")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp1, "", 4)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp2, "", 1)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqp1, 4.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqp2, 5.0*1000.0/9.0)
		})

		// The larger workload, size 6, satisfies
		// LessThanOrEqualToInitialShare: 6 <= 6
		// while not satisfying either policies for the 2nd workload:
		// LessThanOrEqualToFinalShare: 6 <= 4 (FALSE)
		// LessThanInitialShare: 6 < 6 (FALSE)
		// Therefore, the workload of size 6 can't
		// find enough preemption targets.
		ginkgo.It("workload of size 5 admits with inadmissible higher priority workload at ClusterQueue head", func() {
			ginkgo.By("Create workloads in queue1")
			for range 4 {
				createWorkload("cq-p1", "2")
			}
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp1, "", 4)

			ginkgo.By("Create workloads in queue2")
			createWorkloadWithPriority("cq-p2", "6", 999)

			ginkgo.By("Verify doesn't admit")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp2, "", 0)

			ginkgo.By("Create admissible workload in queue2")
			createWorkloadWithPriority("cq-p2", "5", 0)

			ginkgo.By("Complete preemption")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cqp1, 2)

			ginkgo.By("Expected Total Admitted Workloads and Weighted Share")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp1, "", 4)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp2, "", 1)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqp1, 4.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqp2, 5.0*1000.0/9.0)
		})

		ginkgo.It("workload of size 4 admits with inadmissible higher priority workload at ClusterQueue head", func() {
			ginkgo.By("Create workloads in queue1")
			for range 4 {
				createWorkload("cq-p1", "2")
			}
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp1, "", 4)

			ginkgo.By("Create workload in queue2")
			createWorkloadWithPriority("cq-p2", "6", 999)

			ginkgo.By("Verify doesn't admit")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp2, "", 0)

			ginkgo.By("Create admissible workload in queue2")
			createWorkloadWithPriority("cq-p2", "4", 0)

			ginkgo.By("Complete preemption")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cqp1, 2)

			ginkgo.By("Expected Total Admitted Workloads and Weighted Share")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp1, "", 4)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp2, "", 1)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqp1, 4.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqp2, 4.0*1000.0/9.0)
		})

		ginkgo.It("workload admits when several higher priority blocking workloads in front", func() {
			ginkgo.By("Create workloads in queue1")
			for range 4 {
				createWorkload("cq-p1", "2")
			}
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp1, "", 4)

			ginkgo.By("Create workloads in queue2")
			createWorkloadWithPriority("cq-p2", "7", 999)
			createWorkloadWithPriority("cq-p2", "6", 999)

			ginkgo.By("Verify don't admit")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp2, "", 0)

			ginkgo.By("Create admissible workload in queue2")
			createWorkloadWithPriority("cq-p2", "5", 0)

			ginkgo.By("Complete preemption")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cqp1, 2)

			ginkgo.By("Expected Total Admitted Workloads and Weighted Share")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp1, "", 4)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqp2, "", 1)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqp1, 4.0*1000.0/9.0)
			behavioral.ExpectClusterQueueWeightedShareMetric(cqp2, 5.0*1000.0/9.0)
		})
	})

	// kueue#6929
	ginkgo.When("ClusterQueue head has inadmissible workload", func() {
		var (
			cq1     *kueue.ClusterQueue
			cq2     *kueue.ClusterQueue
			cohortA *kueue.Cohort
		)
		ginkgo.BeforeEach(func() {
			fungibility := kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
			}
			preemption := kueue.ClusterQueuePreemption{
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
			}

			cohortA = createCohort(utiltestingapi.MakeCohort("cohort-a").
				Parent("root").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "3").Obj(),
				).Obj())

			cq1 = createQueue(utiltestingapi.MakeClusterQueue("cq1").
				Cohort("cohort-a").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "0").Obj(),
				).
				FlavorFungibility(fungibility).
				Preemption(preemption).
				Obj())

			cq2 = createQueue(utiltestingapi.MakeClusterQueue("cq2").
				Cohort("root").
				FairWeight(resource.MustParse("1")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "0").Obj(),
				).
				FlavorFungibility(fungibility).
				Preemption(preemption).
				Obj())
		})

		ginkgo.It("workload which fits behind ClusterQueue head is able to admit", func() {
			ginkgo.By("Creating borrowing workloads in queue2")
			createWorkload("cq2", "1")
			createWorkload("cq2", "1")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq2, "", 2)

			ginkgo.By("Create inadmissible workload in queue2")
			createWorkloadWithPriority("cq1", "4", 999)

			ginkgo.By("Verify doesn't admit")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 0)

			ginkgo.By("Create admissible workload in queue2")
			createWorkloadWithPriority("cq1", "3", 0)

			ginkgo.By("Complete preemption")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cq2, 2)

			ginkgo.By("Expected Total Admitted Workloads and Weighted Share")
			behavioral.ExpectAdmittedWorkloadsTotalMetricWithTimeout(cq1, "", 1, behavioral.MediumTimeout)
			behavioral.ExpectAdmittedWorkloadsTotalMetricWithTimeout(cq2, "", 2, behavioral.MediumTimeout)

			behavioral.ExpectClusterQueueWeightedShareMetric(cq1, 1000)
			behavioral.ExpectClusterQueueWeightedShareMetric(cq2, 0.0)
		})

		ginkgo.It("sticky workload becomes inadmissible. next workload admits", func() {
			ginkgo.By("Creating borrowing workloads in queue2")
			createWorkload("cq2", "1")
			createWorkload("cq2", "1")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq2, "", 2)

			ginkgo.By("Create admissible workload in queue1")
			highPriorityWl := createWorkloadWithPriority("cq1", "3", 99)

			ginkgo.By("Wait until scheduler attempts to schedule priority=99 wl")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(highPriorityWl), highPriorityWl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(highPriorityWl.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Message).To(gomega.ContainSubstring("insufficient unused quota"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Create another admissible workload in queue1")
			secondAdmissibleWorkload := createWorkloadWithPriority("cq1", "2", 9)

			ginkgo.By("Validate pending workloads")
			behavioral.ExpectPendingWorkloadsMetric(cq1, 2, 0)

			ginkgo.By("Decreasing cluster capacity, making 99 priority workload inadmissible")
			updatedCohort := &kueue.Cohort{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohortA), updatedCohort)).Should(gomega.Succeed())
				updatedCohort.Spec.ResourceGroups[0].Flavors[0].Resources[0] = kueue.ResourceQuota{
					Name:         corev1.ResourceCPU,
					NominalQuota: resource.MustParse("2"),
				}
				g.Expect(k8sClient.Update(ctx, updatedCohort)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Wait until schedule considers priority=99 wl as NoFit")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(highPriorityWl), highPriorityWl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(highPriorityWl.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Message).To(gomega.ContainSubstring("insufficient quota"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Complete preemption")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cq2, 2)

			ginkgo.By("Expected Total Admitted Workloads and Weighted Share")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 1)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, secondAdmissibleWorkload)
			behavioral.ExpectClusterQueueWeightedShareMetric(cq1, 1000)
			behavioral.ExpectClusterQueueWeightedShareMetric(cq2, 0.0)
		})

		ginkgo.It("sticky workload deleted, next workload can admit", func() {
			ginkgo.By("Creating borrowing workloads in queue2")
			createWorkloadWithPriority("cq2", "1", 0)
			createWorkloadWithPriority("cq2", "1", 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq2, "", 2)

			ginkgo.By("Create admissible workloads in queue1")
			stickyWorkload := createWorkloadWithPriority("cq1", "3", 99)

			ginkgo.By("Verify the workload is counted as pending active")
			behavioral.ExpectPendingWorkloadsMetric(cq1, 1, 0)

			ginkgo.By("Another admissible workload in queue1")
			createWorkloadWithPriority("cq1", "3", 0)

			ginkgo.By("Validate pending workloads")
			behavioral.ExpectPendingWorkloadsMetric(cq1, 2, 0)

			ginkgo.By("Delete sticky workload")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, stickyWorkload, true)

			ginkgo.By("Validate pending workloads")
			behavioral.ExpectPendingWorkloadsMetric(cq1, 1, 0)

			ginkgo.By("Complete preemption")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cq2, 2)

			ginkgo.By("Expected Total Admitted Workloads and Weighted Share")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq2, "", 2)
			behavioral.ExpectClusterQueueWeightedShareMetric(cq1, 1000)
			behavioral.ExpectClusterQueueWeightedShareMetric(cq2, 0.0)
		})
	})

	ginkgo.When("Using AdmissionFairSharing at ClusterQueue level", ginkgo.Label("feature:admissionfairsharing"), func() {
		var (
			cq1 *kueue.ClusterQueue
			lqA *kueue.LocalQueue
			lqB *kueue.LocalQueue
			lqC *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq1 = utiltestingapi.MakeClusterQueue("cq1").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "8").Obj()).
				AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
				Obj()
			cqs = append(cqs, cq1)
			behavioral.MustCreate(ctx, k8sClient, cq1)

			lqA = utiltestingapi.MakeLocalQueue("lq-a", ns.Name).
				FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
				ClusterQueue(cq1.Name).Obj()
			lqB = utiltestingapi.MakeLocalQueue("lq-b", ns.Name).
				FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
				ClusterQueue(cq1.Name).Obj()
			lqC = utiltestingapi.MakeLocalQueue("lq-c", ns.Name).
				FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
				ClusterQueue(cq1.Name).Obj()
			lqs = append(lqs, lqA)
			lqs = append(lqs, lqB)
			lqs = append(lqs, lqC)

			behavioral.MustCreate(ctx, k8sClient, lqA)
			behavioral.MustCreate(ctx, k8sClient, lqB)
			behavioral.MustCreate(ctx, k8sClient, lqC)
		})

		ginkgo.It("admits one workload from each LocalQueue when quota is limited", framework.SlowSpec, func() {
			ginkgo.By("Pausing admissions to CQ")
			behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq1, kueue.Hold)

			// this sync step is to stop a (rare, 2/1024 runs) race, where one of the
			// workloads admits before the CQ is stoppped.
			ginkgo.By("Wait for CQ to stop")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq1), cq1)).To(gomega.Succeed())
				activeCond := apimeta.FindStatusCondition(cq1.Status.Conditions, kueue.ClusterQueueActive)
				g.Expect(activeCond).NotTo(gomega.BeNil())
				g.Expect(activeCond.Status).To(gomega.Equal(metav1.ConditionFalse))
				g.Expect(activeCond.Reason).To(gomega.Equal(kueue.ClusterQueueActiveReasonStopped))
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Creating two pending workloads for each lq")
			lqAWls := []*kueue.Workload{
				createWorkload("lq-a", "4"),
				createWorkload("lq-a", "4"),
			}
			lqBWls := []*kueue.Workload{
				createWorkload("lq-b", "4"),
				createWorkload("lq-b", "4"),
			}
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 4)

			ginkgo.By("Resuming admissions to CQ")
			behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq1, kueue.None)

			ginkgo.By("Verifying one workload from each lq is admitted")
			behavioral.ExpectWorkloadsToBeAdmittedCount(ctx, k8sClient, 1, lqAWls...)
			behavioral.ExpectWorkloadsToBeAdmittedCount(ctx, k8sClient, 1, lqBWls...)
		})

		ginkgo.It("prioritizes workloads from less active LocalQueues to maintain fairness", framework.SlowSpec, func() {
			ginkgo.By("Saturating the cq with lq-a")
			initialWls := []*kueue.Workload{
				createWorkload("lq-a", "4"),
				createWorkload("lq-a", "4"),
			}
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 2)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 2)

			ginkgo.By("Creating pending workloads for lq-a")
			_ = createWorkload("lq-a", "4")
			_ = createWorkload("lq-a", "4")
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 2)

			ginkgo.By("Creating a pending workload for lq-b")
			wlB := createWorkload("lq-b", "4")
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 3)

			ginkgo.By("Checking that LQ's resource usage is updated")
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqA), ">", 7_500)
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqB), "==", 0)

			ginkgo.By("Releasing quota")
			integration.FinishWorkloads(ctx, k8sClient, initialWls...)

			ginkgo.By("Verifying workload from lq-b is admitted")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB)
		})

		ginkgo.It("admits workload from new LocalQueue when all others have high usage", framework.SlowSpec, func() {
			ginkgo.By("Saturating the cq with lq-a and lq-b")
			initialWls := []*kueue.Workload{
				createWorkload("lq-a", "4"),
				createWorkload("lq-b", "4"),
			}
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 2)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 2)

			ginkgo.By("Creating pending workloads for lq-a and lq-b")
			createWorkload("lq-a", "4")
			createWorkload("lq-a", "4")
			createWorkload("lq-b", "4")
			createWorkload("lq-b", "4")
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 4)

			ginkgo.By("Creating a pending workload for lq-c")
			wlC := createWorkload("lq-c", "4")
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 5)

			ginkgo.By("Checking that LQ's resource usage is updated")
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqA), ">", 3_900)
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqB), ">", 3_900)
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqC), "==", 0)

			ginkgo.By("Releasing quota")
			integration.FinishWorkloads(ctx, k8sClient, initialWls...)

			ginkgo.By("Verifying workload from lq-c is admitted")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlC)
		})

		ginkgo.It("admits workloads from less active LocalQueues after quota is released", framework.SlowSpec, func() {
			ginkgo.By("Saturating the cq with lq-a")
			wl1 := createWorkload("lq-a", "4")
			wl2 := createWorkload("lq-a", "4")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 2)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 2)

			ginkgo.By("Creating pending workloads for lq-b")
			lqBWls := []*kueue.Workload{
				createWorkload("lq-b", "4"),
				createWorkload("lq-b", "4"),
			}
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 2)

			ginkgo.By("Creating a pending workload for lq-c")
			wlC := createWorkload("lq-c", "4")
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 3)

			ginkgo.By("Checking that LQ's resource usage is updated")
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqA), ">", 7_500)
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqB), "==", 0)
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqC), "==", 0)

			ginkgo.By("Release wl1 quota")
			integration.FinishWorkloads(ctx, k8sClient, wl1)

			ginkgo.By("Workload admits")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 3)

			ginkgo.By("Release wl2 quota")
			integration.FinishWorkloads(ctx, k8sClient, wl2)

			ginkgo.By("Workload admits")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 4)

			ginkgo.By("Verifying one workload from lq-b and one from lq-c to be admitted")
			behavioral.ExpectWorkloadsToBeAdmittedCount(ctx, k8sClient, 1, lqBWls...)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlC)
		})

		ginkgo.It("should update consumed resources and subtract entry penalties on workload admission", func() {
			lqAKey := utilqueue.NewLocalQueueReference(ns.Name, kueue.LocalQueueName(lqA.Name))

			ginkgo.By("Admitting a workload on lq-a to trigger updateAfsConsumedUsage")
			wlA1 := createWorkload("lq-a", "4")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1)

			ginkgo.By("Verifying consumed resources for lq-a are non-zero after admission")
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqA), ">", 0)

			ginkgo.By("Verifying no entry penalty exists after workload admission")
			gomega.Eventually(func(g gomega.Gomega) {
				penalty := qManager.AfsUsageLedger.HasPendingPenalty(lqAKey)
				g.Expect(penalty).To(gomega.BeFalse(), "entry penalty should be absent for lq-a")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Saturating the CQ with a second lq-a workload")
			wlA2 := createWorkload("lq-a", "4")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA2)

			ginkgo.By("Verifying lq-a consumed resources increased after second admission")
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqA), ">", 3_900)

			ginkgo.By("Verifying no entry penalty exists after second admission")
			gomega.Eventually(func(g gomega.Gomega) {
				penalty := qManager.AfsUsageLedger.HasPendingPenalty(lqAKey)
				g.Expect(penalty).To(gomega.BeFalse(), "entry penalty should be absent for lq-a")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("keeps sampling AFS usage while the ClusterQueue is held", func() {
			ginkgo.By("Admitting a workload so the LocalQueue accrues AFS consumed usage")
			wl := createWorkload("lq-a", "4")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqA), ">", 0)

			ginkgo.By("Holding the ClusterQueue so admitted workloads keep running")
			behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq1, kueue.Hold)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), lqA)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionFalse(lqA.Status.Conditions, kueue.LocalQueueActive)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			ginkgo.By("Finishing the workload while the ClusterQueue is held")
			heldLq := &kueue.LocalQueue{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), heldLq)).To(gomega.Succeed())
			lastUpdateAtFinish := heldLq.Status.FairSharing.AdmissionFairSharingStatus.LastUpdate.Time
			integration.FinishWorkloads(ctx, k8sClient, wl)

			// The status can lag the ledger by the entry penalty settled at
			// admission until the next sample, so compare later samples with
			// each other rather than with the status read before the finish.
			ginkgo.By("Checking the usage is sampled while the ClusterQueue is held")
			var usageAtFirstSample int64
			gomega.Eventually(func(g gomega.Gomega) {
				updatedLq := &kueue.LocalQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), updatedLq)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionFalse(updatedLq.Status.Conditions, kueue.LocalQueueActive)).To(gomega.BeTrue())
				afsStatus := updatedLq.Status.FairSharing.AdmissionFairSharingStatus
				g.Expect(afsStatus.LastUpdate.Time).To(gomega.BeTemporally(">", lastUpdateAtFinish),
					"AFS usage was not sampled while the ClusterQueue was held")
				usage := afsStatus.ConsumedResources[corev1.ResourceCPU]
				usageAtFirstSample = usage.MilliValue()
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Checking the usage decays before the ClusterQueue resumes")
			gomega.Eventually(func(g gomega.Gomega) {
				updatedLq := &kueue.LocalQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), updatedLq)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionFalse(updatedLq.Status.Conditions, kueue.LocalQueueActive)).To(gomega.BeTrue())
				afsStatus := updatedLq.Status.FairSharing.AdmissionFairSharingStatus
				usage := afsStatus.ConsumedResources[corev1.ResourceCPU]
				g.Expect(usage.MilliValue()).To(gomega.BeNumerically("<", usageAtFirstSample),
					"usage of the finished workload did not decay while the ClusterQueue was held")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("keeps sampling AFS usage while the LocalQueue is held", func() {
			ginkgo.By("Admitting a workload so the LocalQueue accrues AFS consumed usage")
			wl := createWorkload("lq-a", "4")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqA), ">", 0)

			ginkgo.By("Stopping the LocalQueue with Hold so admitted workloads keep running")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), lqA)).To(gomega.Succeed())
				lqA.Spec.StopPolicy = new(kueue.Hold)
				g.Expect(k8sClient.Update(ctx, lqA)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Waiting for the LocalQueue to become inactive")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), lqA)).To(gomega.Succeed())
				g.Expect(lqA.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.LocalQueueActive,
						Status:  metav1.ConditionFalse,
						Reason:  core.StoppedReason,
						Message: "LocalQueue is stopped",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
				g.Expect(lqA.Status.AdmittedWorkloads).To(gomega.Equal(int32(1)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			ginkgo.By("Recording AFS status after the LocalQueue is held")
			heldLq := &kueue.LocalQueue{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), heldLq)).To(gomega.Succeed())
			gomega.Expect(heldLq.Status.FairSharing).NotTo(gomega.BeNil())
			gomega.Expect(heldLq.Status.FairSharing.AdmissionFairSharingStatus).NotTo(gomega.BeNil())
			usageAtHold := heldLq.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources[corev1.ResourceCPU]
			lastUpdateAtHold := heldLq.Status.FairSharing.AdmissionFairSharingStatus.LastUpdate.Time
			gomega.Expect(usageAtHold.MilliValue()).To(gomega.BeNumerically(">", 0))

			ginkgo.By("Waiting for a sampling tick while held")
			gomega.Eventually(func(g gomega.Gomega) {
				updatedLq := &kueue.LocalQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), updatedLq)).To(gomega.Succeed())
				afsStatus := updatedLq.Status.FairSharing.AdmissionFairSharingStatus
				g.Expect(afsStatus).NotTo(gomega.BeNil())
				// LastUpdate is second-granular; a tick after Hold must advance it.
				g.Expect(afsStatus.LastUpdate.Time).To(gomega.BeTemporally(">", lastUpdateAtHold),
					"AFS usage history was not sampled while the LocalQueue was held")
				usage := afsStatus.ConsumedResources[corev1.ResourceCPU]
				// Running usage must keep being folded in. If the tick treated the
				// queue as idle, ConsumedResources would decay toward zero.
				g.Expect(usage.MilliValue()).To(gomega.BeNumerically(">", usageAtHold.MilliValue()*7/10),
					"consumed usage decayed as idle while the LocalQueue was held")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Finishing the workload while the LocalQueue is still held")
			heldLq = &kueue.LocalQueue{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), heldLq)).To(gomega.Succeed())
			usageAtFinish := heldLq.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources[corev1.ResourceCPU]
			integration.FinishWorkloads(ctx, k8sClient, wl)

			ginkgo.By("Checking the usage decays before the LocalQueue resumes")
			gomega.Eventually(func(g gomega.Gomega) {
				updatedLq := &kueue.LocalQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), updatedLq)).To(gomega.Succeed())
				g.Expect(updatedLq.Spec.StopPolicy).To(gomega.HaveValue(gomega.Equal(kueue.Hold)))
				usage := updatedLq.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources[corev1.ResourceCPU]
				g.Expect(usage.MilliValue()).To(gomega.BeNumerically("<", usageAtFinish.MilliValue()),
					"usage of the finished workload was not sampled while the LocalQueue was held")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Using AdmissionFairSharing with AdmissionChecks", ginkgo.Label("feature:admissionfairsharing"), func() {
		var (
			check *kueue.AdmissionCheck
			cq    *kueue.ClusterQueue
			lq    *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			check = utiltestingapi.MakeAdmissionCheck("check1").ControllerName("ctrl").Obj()
			behavioral.MustCreate(ctx, k8sClient, check)
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, check, metav1.ConditionTrue)

			cq = utiltestingapi.MakeClusterQueue("cq-with-check").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "8").Obj()).
				AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
				AdmissionChecks(kueue.AdmissionCheckReference(check.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq-a", ns.Name).
				FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
				ClusterQueue(cq.Name).Obj()
			lqs = append(lqs, lq)
			behavioral.MustCreate(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			// Delete in dependency order so the in-use finalizers can be
			// removed: workloads -> ClusterQueue -> AdmissionCheck.
			for _, wl := range wls {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
			}
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, check, true)
		})

		ginkgo.It("should subtract the entry penalty when the workload is admitted via an AdmissionCheck", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.AdmissionFairSharingAnchorAtQuotaReservation, false)
			lqKey := utilqueue.NewLocalQueueReference(ns.Name, kueue.LocalQueueName(lq.Name))

			ginkgo.By("Creating a workload which reserves quota and waits for the admission check")
			wl := createWorkload("lq-a", "4")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)

			ginkgo.By("Verifying the entry penalty is pending while the workload is in QuotaReserved")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(qManager.AfsUsageLedger.HasPendingPenalty(lqKey)).To(gomega.BeTrue(), "entry penalty should be pending for lq-a")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Marking the admission check Ready so the workload transitions from QuotaReserved to Admitted")
			behavioral.SetWorkloadsAdmissionCheck(ctx, k8sClient, wl, kueue.AdmissionCheckReference(check.Name), kueue.CheckStateReady, true)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			ginkgo.By("Verifying the entry penalty is subtracted after admission")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(qManager.AfsUsageLedger.HasPendingPenalty(lqKey)).To(gomega.BeFalse(), "entry penalty should be subtracted for lq-a after admission via admission check")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should settle the entry penalty at quota reservation when the accounting anchor moves there", func() {
			lqKey := utilqueue.NewLocalQueueReference(ns.Name, kueue.LocalQueueName(lq.Name))

			ginkgo.By("Creating a workload which reserves quota and waits for the admission check")
			wl := createWorkload("lq-a", "4")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)

			ginkgo.By("Verifying the entry penalty is settled before the admission check completes")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(qManager.AfsUsageLedger.HasPendingPenalty(lqKey)).To(gomega.BeFalse(), "entry penalty should settle at quota reservation for lq-a")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the still unadmitted workload's quota, not just its settled penalty, reaches the consumed usage")
			// The penalty alone contributes 2 CPU here; exceeding 2.5 proves that
			// reserved live usage is also being sampled.
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lq), ">", 2_500)

			behavioral.SetWorkloadsAdmissionCheck(ctx, k8sClient, wl, kueue.AdmissionCheckReference(check.Name), kueue.CheckStateReady, true)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		})

		ginkgo.It("should drop the entry penalty when the workload is deleted while waiting for the admission check", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.AdmissionFairSharingAnchorAtQuotaReservation, false)
			lqKey := utilqueue.NewLocalQueueReference(ns.Name, kueue.LocalQueueName(lq.Name))

			ginkgo.By("Creating a workload which reserves quota and waits for the admission check")
			wl := createWorkload("lq-a", "4")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)

			ginkgo.By("Verifying the entry penalty is pending while the workload is in QuotaReserved")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(qManager.AfsUsageLedger.HasPendingPenalty(lqKey)).To(gomega.BeTrue(), "entry penalty should be pending for lq-a")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Deleting the workload before the admission check approves it")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)

			ginkgo.By("Verifying the entry penalty is dropped instead of pending forever")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(qManager.AfsUsageLedger.HasPendingPenalty(lqKey)).To(gomega.BeFalse(), "entry penalty should be dropped when the workload is deleted before admission")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should not stack entry penalties when an evicted workload reserves quota again", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.AdmissionFairSharingAnchorAtQuotaReservation, false)
			lqKey := utilqueue.NewLocalQueueReference(ns.Name, kueue.LocalQueueName(lq.Name))

			ginkgo.By("Creating a workload which reserves quota and waits for the admission check")
			wl := createWorkload("lq-a", "4")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)

			ginkgo.By("Capturing the single pushed entry penalty")
			var firstPenalty corev1.ResourceList
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(qManager.AfsUsageLedger.HasPendingPenalty(lqKey)).To(gomega.BeTrue(), "entry penalty should be pending for lq-a")
				firstPenalty = qManager.AfsUsageLedger.PeekPenalty(lqKey).AsResourceList()
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Retrying the admission check so the workload is evicted and reserves quota again")
			behavioral.SetWorkloadsAdmissionCheck(ctx, k8sClient, wl, kueue.AdmissionCheckReference(check.Name), kueue.CheckStateRetry, true)
			behavioral.ExpectAdmissionCheckRetried(ctx, k8sClient, client.ObjectKeyFromObject(wl), check.Name, 1)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)

			ginkgo.By("Verifying the re-push replaced the record instead of stacking a second penalty")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(qManager.AfsUsageLedger.PeekPenalty(lqKey).AsResourceList()).To(gomega.BeComparableTo(firstPenalty),
					"re-reserving quota for the same workload must not accumulate entry penalties")
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Preemption is enabled in fairsharing and there are large values of quota and weights", func() {
		var (
			cqA *kueue.ClusterQueue
			cqB *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			cqA = createQueue(utiltestingapi.MakeClusterQueue("a").
				Cohort("all").FairWeight(resource.MustParse("300")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "600").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).Obj())

			cqB = createQueue(utiltestingapi.MakeClusterQueue("b").
				Cohort("all").FairWeight(resource.MustParse("300")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "600").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).Obj())
		})

		ginkgo.It("Queue can reclaim its nominal quota", framework.SlowSpec, func() {
			ginkgo.By("Adding so many workloads in cqA that it borrows some quota from cqB")
			for range 10 {
				createWorkload("a", "100")
			}
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqA, "", 10)
			ginkgo.By("Creating a newer workload in cqB that needs only nominal quota")
			createWorkload("b", "500")
			ginkgo.By("Evict the some workloads in cqA and reclaim the nominal quota in cqB")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cqA, 3)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqA, 7)
			behavioral.ExpectReservingActiveWorkloadsMetric(cqB, 1)
		})
	})

	ginkgo.When("A ClusterQueue with a weight near the float64 limit borrows a little", func() {
		var cqA *kueue.ClusterQueue
		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("top-cohort").Obj())

			cqA = createQueue(utiltestingapi.MakeClusterQueue("large-weight-cq-a-" + ns.Name).
				Cohort("top-cohort").
				FairWeight(resource.MustParse("1e308")).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj())
			createQueue(utiltestingapi.MakeClusterQueue("lending-cq-b-" + ns.Name).
				Cohort("top-cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "9000000000000000").Obj(),
				).Obj())
		})

		// 1m borrowed against 9e15 lendable CPU gives a per-thousand ratio of
		// 1000 / 9e18, and dividing it by 1e308 gives about 1.1e-324, which
		// float64 rounds to 0.
		ginkgo.It("should report a positive weighted share", func() {
			ginkgo.By("Admitting a workload that borrows 1m of CPU")
			wlA := createWorkload(cqA.Name, "1m")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA)

			ginkgo.By("Checking the weighted share of cqA")
			gomega.Eventually(func(g gomega.Gomega) {
				createdCqA := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqA), createdCqA)).Should(gomega.Succeed())
				g.Expect(createdCqA.Status.FairSharing).Should(gomega.BeComparableTo(&kueue.FairSharingStatus{WeightedShare: 1}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Preemption is enabled in fairsharing and the preemptor's cohort has nominal quota", func() {
		// Hierarchy:
		//
		//                    root
		//                 /        \
		//   cohort-a (1 flavor1)    b (0 flavor1, 6 flavor2)
		//        /        \
		//   a (flavor1)   a-noisy (flavor2)
		//
		// CQ "a" has no nominal quota of its own — the 1 CPU of flavor1 it
		// draws on belongs to its parent cohort "cohort-a". Sibling
		// "a-noisy" borrows flavor2 heavily from "b", which inflates
		// cohort-a's aggregate DominantResourceShare far above "b"'s.
		//
		// A workload in "a" requesting flavor1 is borrowing at the
		// ClusterQueue level, but stays within cohort-a's nominal flavor1
		// quota (0 used + 1 requested <= 1). It should therefore reclaim
		// that CPU from "b" — which holds it only by borrowing cohort-a's
		// lendable flavor1 quota — regardless of cohort-a's high DRS from
		// borrowing flavor2.
		var (
			cqA      *kueue.ClusterQueue
			cqANoisy *kueue.ClusterQueue
			cqB      *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("cohort-a").
				Parent("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "1").Obj(),
				).Obj())

			cqA = createQueue(utiltestingapi.MakeClusterQueue("a").
				Cohort("cohort-a").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "0").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj())

			// Only offers flavor2, so its workloads cannot consume the
			// flavor1 quota that cqA is meant to reclaim.
			cqANoisy = createQueue(utiltestingapi.MakeClusterQueue("a-noisy").
				Cohort("cohort-a").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj())

			cqB = createQueue(utiltestingapi.MakeClusterQueue("b").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "6").Obj(),
				).
				Obj())
		})

		ginkgo.It("Should preempt a workload borrowing cohort nominal quota, despite the preemptor's high aggregate DRS", func() {
			ginkgo.By("Admitting a workload in cqB that borrows cohort-a's nominal flavor1 quota")
			wlB := createWorkload("b", "1")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqB, "", 1)

			ginkgo.By("Admitting workloads in cq-a-noisy that borrow flavor2 from cqB, inflating cohort-a's DRS")
			for range 5 {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, createWorkload("a-noisy", "1"))
			}
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqANoisy, "", 5)

			ginkgo.By("Creating a workload in cqA that needs flavor1, within cohort-a's nominal 1 CPU")
			wlA := createWorkload("a", "1")

			ginkgo.By("The workload in cqB should be preempted to reclaim cohort-a's nominal flavor1 quota")
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlB)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlB)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqA, "", 1)
		})
	})

	ginkgo.When("Preemption is enabled in fairsharing and the preemptor exceeds its cohort's nominal quota", func() {
		// The boundary counterpart of the case above. Hierarchy:
		//
		//                 root-over (1 flavor1)
		//                 /              \
		//   cohort-a (1 flavor1)          b (0 flavor1, 6 flavor2)
		//        /        \
		//   a (flavor1)   a-noisy (flavor2)
		//
		// "a" first takes cohort-a's whole nominal flavor1 CPU, so a
		// second workload in "a" would put cohort-a at 2 against a nominal
		// of 1. cohort-a is a's AlmostLCA with "b", so "a" has no nominal
		// claim and the preemption must win on DRS alone - which
		// cohort-a's flavor2 borrowing loses. The flavor1 CPU that "b"
		// borrows from root-over must therefore stay put.
		var (
			cqA      *kueue.ClusterQueue
			cqANoisy *kueue.ClusterQueue
			cqB      *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			createCohort(utiltestingapi.MakeCohort("root-over").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "1").Obj(),
				).Obj())

			createCohort(utiltestingapi.MakeCohort("cohort-a").
				Parent("root-over").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "1").Obj(),
				).Obj())

			cqA = createQueue(utiltestingapi.MakeClusterQueue("a").
				Cohort("cohort-a").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "0").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj())

			cqANoisy = createQueue(utiltestingapi.MakeClusterQueue("a-noisy").
				Cohort("cohort-a").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj())

			cqB = createQueue(utiltestingapi.MakeClusterQueue("b").
				Cohort("root-over").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor1").Resource(corev1.ResourceCPU, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor2").Resource(corev1.ResourceCPU, "6").Obj(),
				).
				Obj())
		})

		ginkgo.It("Should not preempt once the preemptor's cohort is past its nominal quota", func() {
			ginkgo.By("Admitting a workload in cqB that borrows root-over's flavor1 quota")
			wlB := createWorkload("b", "1")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB)

			ginkgo.By("Admitting a workload in cqA that consumes cohort-a's whole nominal flavor1 quota")
			wlA1 := createWorkload("a", "1")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1)

			ginkgo.By("Admitting workloads in cq-a-noisy that borrow flavor2 from cqB, inflating cohort-a's DRS")
			for range 5 {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, createWorkload("a-noisy", "1"))
			}
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqANoisy, "", 5)

			ginkgo.By("Creating a second workload in cqA, which would push cohort-a past its nominal 1 CPU")
			wlA2 := createWorkload("a", "1")

			ginkgo.By("The workload in cqB should be left alone and the new workload should stay pending")
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlA2)
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlB), wlB)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wlB.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(cond == nil || cond.Reason != kueue.WorkloadPreempted).To(gomega.BeTrue(),
					"a preemptor past its cohort's nominal quota must not reclaim on DRS alone")
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqA, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cqB, "", 1)
		})
	})

	ginkgo.When("Preemption is enabled in fairsharing and there are best effort and guaranteed workloads", func() {
		var (
			bestEffortCQA *kueue.ClusterQueue
			bestEffortCQB *kueue.ClusterQueue
		)
		ginkgo.BeforeEach(func() {
			bestEffortCQA = createQueue(utiltestingapi.MakeClusterQueue("best-effort-a").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj())

			bestEffortCQB = createQueue(utiltestingapi.MakeClusterQueue("best-effort-b").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj())

			createQueue(utiltestingapi.MakeClusterQueue("guaranteed").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "8").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
				Obj())

			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.AdmissionFairSharing, false)
		})

		ginkgo.It("Guaranteed workloads cause preemption of a single best effort workload", framework.SlowSpec, func() {
			ginkgo.By("Creating two best effort workloads in each best effort CQ")
			wlBestEffortA := createWorkloadWithPriority("best-effort-a", "4", 2)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlBestEffortA)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(bestEffortCQA, "", 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(bestEffortCQA, 1)
			wlBestEffortB := createWorkloadWithPriority("best-effort-b", "4", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(bestEffortCQB, "", 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(bestEffortCQB, 1)

			ginkgo.By("Creating a guaranteed workload in the guaranteed CQ, that should reclaim quota")
			wlGuaranteed := createWorkload("guaranteed", "4")

			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlBestEffortB)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlBestEffortB)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlGuaranteed)

			behavioral.ExpectEvictedWorkloadsTotalMetric(bestEffortCQA.Name, kueue.WorkloadEvictedByPreemption, "", "", 0)
			behavioral.ExpectEvictedWorkloadsTotalMetric(bestEffortCQB.Name, kueue.WorkloadEvictedByPreemption, "", "", 1)
		})
	})
})

func expectCohortWeightedShare(cohortName string, weightedShare float64) {
	ginkgo.GinkgoHelper()
	// check Status
	gomega.Eventually(func(g gomega.Gomega) {
		cohort := &kueue.Cohort{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: cohortName}, cohort)).Should(gomega.Succeed())
		g.Expect(cohort.Status.FairSharing).ShouldNot(gomega.BeNil())
		g.Expect(cohort.Status.FairSharing.WeightedShare).Should(gomega.Equal(core.WeightedShare(weightedShare)))
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

	// check Metric (for a 0-weight borrowing cohort, +Inf maps to MaxInt64 in status and NaN in metric)
	lvs := []string{cohortName, roletracker.RoleStandalone}
	metric := metrics.CohortWeightedShare.WithLabelValues(lvs...)
	gomega.Eventually(func(g gomega.Gomega) {
		v, err := testutil.GetGaugeMetricValue(metric)
		g.Expect(err).ToNot(gomega.HaveOccurred())
		if math.IsInf(weightedShare, 1) {
			g.Expect(math.IsNaN(v)).Should(gomega.BeTrue())
		} else {
			g.Expect(v).Should(gomega.Equal(weightedShare))
		}
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

var _ = ginkgo.Describe("Scheduler", ginkgo.Label("feature:fairsharing", "feature:admissionfairsharing"), func() {
	var (
		defaultFlavor *kueue.ResourceFlavor
		ns            *corev1.Namespace

		cohorts []*kueue.Cohort
		cqs     []*kueue.ClusterQueue
		lqs     []*kueue.LocalQueue
		wls     []*kueue.Workload
	)

	var createWorkloadWithPriority = func(queue string, cpuRequests string, priority int32) *kueue.Workload {
		wl := utiltestingapi.MakeWorkloadWithGeneratedName("workload-", ns.Name).
			Priority(priority).
			Queue(kueue.LocalQueueName(queue)).
			Request(corev1.ResourceCPU, cpuRequests).Obj()
		wls = append(wls, wl)
		behavioral.MustCreate(ctx, k8sClient, wl)
		return wl
	}

	var createWorkload = func(queue string, cpuRequests string) *kueue.Workload {
		return createWorkloadWithPriority(queue, cpuRequests, 0)
	}

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(
			&config.AdmissionFairSharing{
				UsageHalfLifeTime: metav1.Duration{
					Duration: 2 * time.Second,
				},
				UsageSamplingInterval: metav1.Duration{
					Duration: 1 * time.Second,
				},
			},
		))
		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})

	ginkgo.AfterEach(func() {
		for _, wl := range wls {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		}
		for _, lq := range lqs {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
		}
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		for _, cq := range cqs {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		}
		for _, cohort := range cohorts {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
		}
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
	})

	ginkgo.When("Using AdmissionFairSharing at Cohort level", func() {
		var (
			cq1 *kueue.ClusterQueue
			cq2 *kueue.ClusterQueue
			lqA *kueue.LocalQueue
			lqB *kueue.LocalQueue
			lqC *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq1 = utiltestingapi.MakeClusterQueue("cq1").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "16").Obj()).
				Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyNever}).
				QueueingStrategy(kueue.StrictFIFO).
				AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq1)
			cqs = append(cqs, cq1)

			cq2 = utiltestingapi.MakeClusterQueue("cq2").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "16").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq2)
			cqs = append(cqs, cq2)

			lqA = utiltestingapi.MakeLocalQueue("lq-a", ns.Name).
				FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
				ClusterQueue(cq1.Name).Obj()
			lqB = utiltestingapi.MakeLocalQueue("lq-b", ns.Name).
				FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
				ClusterQueue(cq1.Name).Obj()
			lqC = utiltestingapi.MakeLocalQueue("lq-c", ns.Name).
				FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
				ClusterQueue(cq2.Name).Obj()
			lqs = append(lqs, lqA)
			lqs = append(lqs, lqB)
			lqs = append(lqs, lqC)
			behavioral.MustCreate(ctx, k8sClient, lqA)
			behavioral.MustCreate(ctx, k8sClient, lqB)
			behavioral.MustCreate(ctx, k8sClient, lqC)
		})

		ginkgo.It("should promote a workload from LQ with lower recent usage", framework.SlowSpec, func() {
			ginkgo.By("Creating a workload")
			wl := createWorkload("lq-a", "32")

			ginkgo.By("Admitting the workload")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 1)

			ginkgo.By("Checking that LQ's resource usage is updated")
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqA), ">", 0)

			ginkgo.By("Creating two pending workloads")
			wlA := createWorkload("lq-a", "32")
			wlB := createWorkload("lq-b", "32")

			ginkgo.By("Finish the previous workload")
			integration.FinishWorkloads(ctx, k8sClient, wl)

			ginkgo.By("Admitting the workload from LQ-b, which has lower recent usage")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlA)
		})

		ginkgo.It("should preempt a workload from LQ with higher recent usage", func() {
			ginkgo.By("Creating workloads in CQ1 that borrow from CQ2")
			wlHighA := createWorkloadWithPriority("lq-a", "20", 10)
			wlLowB := createWorkloadWithPriority("lq-b", "12", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 2)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 2)

			wlHighAInfo := workload.NewInfo(ctrl.LoggerFrom(ctx), wlHighA)
			wlLowBInfo := workload.NewInfo(ctrl.LoggerFrom(ctx), wlLowB)
			ginkgo.By("Checking that the scheduler sees higher recent usage for lq-a")
			gomega.Eventually(func(g gomega.Gomega) {
				lqAUsage, err := wlHighAInfo.CalcLocalQueueFSUsage(
					ctx,
					k8sClient,
					nil,
					qManager.AfsUsageLedger,
				)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				lqBUsage, err := wlLowBInfo.CalcLocalQueueFSUsage(
					ctx,
					k8sClient,
					nil,
					qManager.AfsUsageLedger,
				)
				g.Expect(err).NotTo(gomega.HaveOccurred())
				g.Expect(lqAUsage).To(gomega.BeNumerically(">", lqBUsage),
					"expected scheduler usage for lq-a (%v) > lq-b usage (%v) before creating reclaiming workload",
					lqAUsage, lqBUsage)
			}, behavioral.Timeout, behavioral.Interval).MustPassRepeatedly(int(time.Second/behavioral.Interval) + 2).Should(gomega.Succeed())

			ginkgo.By("Creating a workload in CQ2 that reclaims the quota")
			_ = createWorkload("lq-c", "10")

			ginkgo.By("Checking that the workload from lq-A is preempted despite having bigger priority")
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlHighA)
		})

		ginkgo.It("admits from the LocalQueue whose weight is raised through the API", framework.SlowSpec, func() {
			// This exercises the controller update path: changing
			// spec.fairSharing.weight reconciles the LocalQueue, which reheapifies
			// the ClusterQueue so the next admission reflects the new weight.
			ginkgo.By("Accumulating recent usage on lq-b")
			wlBUsage := createWorkload("lq-b", "32")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlBUsage)
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lqB), ">", 0)
			integration.FinishWorkloads(ctx, k8sClient, wlBUsage)

			ginkgo.By("Admitting a blocker on lq-a that holds the whole cohort quota")
			// The blocker keeps both pending workloads waiting (so no admission
			// happens before the weight change) and gives lq-a high recent usage,
			// so at weight 1 lq-b would be preferred.
			wlBlocker := createWorkload("lq-a", "32")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlBlocker)

			ginkgo.By("Creating two competing pending workloads, one per LocalQueue")
			wlA := createWorkload("lq-a", "32")
			wlB := createWorkload("lq-b", "32")
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlA, wlB)

			ginkgo.By("Raising lq-a's fair-sharing weight through the Kubernetes API")
			// A large weight drives lq-a's effective usage (usage/weight) below
			// lq-b's, so the admission order must flip to lq-a.
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), lqA)).To(gomega.Succeed())
				lqA.Spec.FairSharing.Weight = new(resource.MustParse("1000000"))
				g.Expect(k8sClient.Update(ctx, lqA)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Releasing the quota so the scheduler picks with the new weight")
			integration.FinishWorkloads(ctx, k8sClient, wlBlocker)

			ginkgo.By("Admitting lq-a's workload and keeping lq-b's pending")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlB)
		})
	})

	ginkgo.When("Restarting the manager", func() {
		var (
			cq *kueue.ClusterQueue
			lq *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("cq-restart").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "16").Obj()).
				AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			cqs = append(cqs, cq)

			lq = utiltestingapi.MakeLocalQueue("lq-restart", ns.Name).
				FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
				ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
			lqs = append(lqs, lq)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)
		})

		ginkgo.It("should retain the LocalQueue's historical usage across a restart", func() {
			ginkgo.By("Accumulating usage on the LocalQueue")
			wl1 := createWorkload("lq-restart", "8")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
			behavioral.ExpectLocalQueueFairSharingUsageToBe(ctx, k8sClient, client.ObjectKeyFromObject(lq), ">", 7_000)

			ginkgo.By("Finishing the workload and stopping the manager")
			integration.FinishWorkloads(ctx, k8sClient, wl1)
			fwk.StopManager(ctx)

			ginkgo.By("Reading the persisted usage frozen by the shutdown")
			frozenLq := &kueue.LocalQueue{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), frozenLq)).To(gomega.Succeed())
			gomega.Expect(frozenLq.Status.FairSharing).NotTo(gomega.BeNil())
			gomega.Expect(frozenLq.Status.FairSharing.AdmissionFairSharingStatus).NotTo(gomega.BeNil())
			frozenUsage := frozenLq.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources[corev1.ResourceCPU]
			gomega.Expect(frozenUsage.MilliValue()).To(gomega.BeNumerically(">", 2_000),
				"persisted usage decayed too much before the manager stopped")

			// The long half-life freezes the accounting for the assertion
			// window, and the finished workload is gone from live usage: a
			// status written after the restart can only stay near the frozen
			// value if the seed recovered the persisted history.
			ginkgo.By("Restarting the manager with a long half-life")
			restartTime := time.Now()
			fwk.StartManager(ctx, cfg, managerAndSchedulerSetup(
				afsConfig(metav1.Duration{Duration: time.Second}, metav1.Duration{Duration: time.Hour}),
			))

			ginkgo.By("Admitting a new workload right after the restart")
			wl2 := createWorkload("lq-restart", "1")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)

			ginkgo.By("Checking that a status written after the restart retains the historical usage")
			gomega.Eventually(func(g gomega.Gomega) {
				updatedLq := &kueue.LocalQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), updatedLq)).To(gomega.Succeed())
				afsStatus := updatedLq.Status.FairSharing.AdmissionFairSharingStatus
				g.Expect(afsStatus).NotTo(gomega.BeNil())
				// LastUpdate is second-granular, so writes within restartTime's
				// own second are rejected here; the 1s ticks converge right after.
				g.Expect(afsStatus.LastUpdate.Time).To(gomega.BeTemporally(">", restartTime),
					"the status was not written by the restarted manager yet")
				usage := afsStatus.ConsumedResources[corev1.ResourceCPU]
				g.Expect(usage.MilliValue()).To(gomega.BeNumerically(">", frozenUsage.MilliValue()*7/10))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Checking that the recovered usage is retained rather than overwritten later")
			gomega.Consistently(func(g gomega.Gomega) {
				updatedLq := &kueue.LocalQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), updatedLq)).To(gomega.Succeed())
				usage := updatedLq.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources[corev1.ResourceCPU]
				g.Expect(usage.MilliValue()).To(gomega.BeNumerically(">", frozenUsage.MilliValue()*7/10))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Self-triggered reconciles do not truncate CPU", func() {
		ginkgo.It("should maintain non-zero CPU ConsumedResources across sampling intervals", func() {
			ginkgo.By("Creating a ClusterQueue and LocalQueue with AFS enabled")
			cq := utiltestingapi.MakeClusterQueue("cq-afs-cpu").
				Cohort("cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)
			cqs = append(cqs, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-afs-cpu", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
			lqs = append(lqs, lq)

			ginkgo.By("Admitting a workload with 500m CPU")
			wl := createWorkload("lq-afs-cpu", "500m")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			ginkgo.By("Waiting for ConsumedResources CPU to become non-zero")
			gomega.Eventually(func(g gomega.Gomega) {
				var lqObj kueue.LocalQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), &lqObj)).To(gomega.Succeed())
				g.Expect(lqObj.Status.FairSharing).NotTo(gomega.BeNil())
				g.Expect(lqObj.Status.FairSharing.AdmissionFairSharingStatus).NotTo(gomega.BeNil())
				consumed := lqObj.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources
				g.Expect(consumed).To(gomega.HaveKey(corev1.ResourceCPU))
				cpu := consumed[corev1.ResourceCPU]
				g.Expect(cpu.Cmp(resource.MustParse("0"))).To(gomega.BeNumerically(">", 0),
					"ConsumedResources CPU should be > 0, got %v", cpu.String())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying CPU stays non-zero across multiple sampling intervals")
			gomega.Consistently(func(g gomega.Gomega) {
				var lqObj kueue.LocalQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), &lqObj)).To(gomega.Succeed())
				cpu := lqObj.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources[corev1.ResourceCPU]
				g.Expect(cpu.Cmp(resource.MustParse("0"))).To(gomega.BeNumerically(">", 0),
					"ConsumedResources CPU should remain > 0, got %v", cpu.String())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Scheduler with AdmissionFairSharing = nil", ginkgo.Label("feature:fairsharing"), func() {
	var (
		defaultFlavor *kueue.ResourceFlavor
		ns            *corev1.Namespace

		cohorts []*kueue.Cohort
		cqs     []*kueue.ClusterQueue
		lqs     []*kueue.LocalQueue
		wls     []*kueue.Workload
	)

	var createWorkloadWithPriority = func(queue string, cpuRequests string, priority int32) *kueue.Workload {
		wl := utiltestingapi.MakeWorkloadWithGeneratedName("workload-", ns.Name).
			Priority(priority).
			Queue(kueue.LocalQueueName(queue)).
			Request(corev1.ResourceCPU, cpuRequests).Obj()
		wls = append(wls, wl)
		behavioral.MustCreate(ctx, k8sClient, wl)
		return wl
	}

	var createWorkload = func(queue string, cpuRequests string) *kueue.Workload {
		return createWorkloadWithPriority(queue, cpuRequests, 0)
	}

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(nil))
		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})

	ginkgo.AfterEach(func() {
		for _, wl := range wls {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		}
		for _, lq := range lqs {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
		}
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		for _, cq := range cqs {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		}
		for _, cohort := range cohorts {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
		}
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
	})

	ginkgo.When("A ClusterQueue borrows from a Cohort tree whose lendable quota changes", func() {
		var (
			cqA *kueue.ClusterQueue
			cqB *kueue.ClusterQueue
			cqC *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			treeRoot := utiltestingapi.MakeCohort("tree-root").Obj()
			treeLeft := utiltestingapi.MakeCohort("tree-left").Parent("tree-root").Obj()
			treeRight := utiltestingapi.MakeCohort("tree-right").Parent("tree-root").Obj()
			for _, cohort := range []*kueue.Cohort{treeRoot, treeLeft, treeRight} {
				behavioral.MustCreate(ctx, k8sClient, cohort)
			}
			cohorts = append(cohorts, treeRoot, treeLeft, treeRight)

			cqA = utiltestingapi.MakeClusterQueue("borrowing-cq-a").
				Cohort("tree-left").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "0").Obj()).
				Obj()
			cqB = utiltestingapi.MakeClusterQueue("lending-cq-b").
				Cohort("tree-right").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "10").Obj()).
				Obj()
			cqC = utiltestingapi.MakeClusterQueue("lending-cq-c").
				Cohort("tree-root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "10").Obj()).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cqA, cqB, cqC)
			cqs = append(cqs, cqA, cqB, cqC)

			lqA := utiltestingapi.MakeLocalQueue(cqA.Name, ns.Name).ClusterQueue(cqA.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lqA)
			lqs = append(lqs, lqA)
		})

		// The weighted share divides borrowing by the tree's lendable quota,
		// so a quota change anywhere in the tree changes it.
		ginkgo.It("should update the borrowing ClusterQueue's weighted share", func() {
			ginkgo.By("Admitting a workload in cqA that borrows 5 of the tree's 20 CPUs")
			wlA1 := createWorkloadWithPriority(cqA.Name, "5", 100)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1)
			behavioral.ExpectClusterQueueWeightedShare(ctx, k8sClient, cqA, 250)
			// Outlast the batched requeues the admission left behind, so only
			// the changes below can refresh the status.
			gomega.Consistently(func(g gomega.Gomega) {
				createdCqA := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqA), createdCqA)).Should(gomega.Succeed())
				g.Expect(createdCqA.Status.FairSharing).Should(gomega.BeComparableTo(&kueue.FairSharingStatus{WeightedShare: 250}))
			}, 3*constants.UpdatesBatchPeriod, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Raising the nominal quota of cqB in the other branch to 20 CPUs")
			gomega.Eventually(func(g gomega.Gomega) {
				createdCqB := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqB), createdCqB)).Should(gomega.Succeed())
				g.Expect(k8sClient.Update(ctx, behavioral.SetResourceNominalQuota(createdCqB, corev1.ResourceCPU, "20"))).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectClusterQueueWeightedShare(ctx, k8sClient, cqA, 167)

			ginkgo.By("Giving the other branch's Cohort 10 CPUs of its own")
			gomega.Eventually(func(g gomega.Gomega) {
				createdCohort := &kueue.Cohort{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "tree-right"}, createdCohort)).Should(gomega.Succeed())
				createdCohort.Spec.ResourceGroups = utiltestingapi.MakeCohort("tree-right").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "10").Obj()).
					Obj().Spec.ResourceGroups
				g.Expect(k8sClient.Update(ctx, createdCohort)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectClusterQueueWeightedShare(ctx, k8sClient, cqA, 125)

			ginkgo.By("Raising the nominal quota of cqC, directly under the root, to 20 CPUs")
			gomega.Eventually(func(g gomega.Gomega) {
				createdCqC := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cqC), createdCqC)).Should(gomega.Succeed())
				g.Expect(k8sClient.Update(ctx, behavioral.SetResourceNominalQuota(createdCqC, corev1.ResourceCPU, "20"))).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectClusterQueueWeightedShare(ctx, k8sClient, cqA, 100)

			ginkgo.By("Moving the other branch's Cohort, with its 30 CPUs, to another tree")
			gomega.Eventually(func(g gomega.Gomega) {
				createdCohort := &kueue.Cohort{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "tree-right"}, createdCohort)).Should(gomega.Succeed())
				createdCohort.Spec.ParentName = "other-root"
				g.Expect(k8sClient.Update(ctx, createdCohort)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectClusterQueueWeightedShare(ctx, k8sClient, cqA, 250)
		})
	})

	ginkgo.When("Using AdmissionFairSharing at Cohort level", func() {
		var (
			cq1 *kueue.ClusterQueue
			lqA *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq1 = utiltestingapi.MakeClusterQueue("cq1").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "32").Obj()).
				Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyNever}).
				QueueingStrategy(kueue.StrictFIFO).
				AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq1)
			cqs = append(cqs, cq1)

			lqA = utiltestingapi.MakeLocalQueue("lq-a", ns.Name).
				FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
				ClusterQueue(cq1.Name).Obj()
			lqs = append(lqs, lqA)
			behavioral.MustCreate(ctx, k8sClient, lqA)
		})

		ginkgo.It("should ignore FairSharing", framework.SlowSpec, func() {
			ginkgo.By("Creating a workload")
			wl := createWorkload(lqA.Name, "32")

			ginkgo.By("Admitting the workload")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 1)

			ginkgo.By("Checking that FairSharing status is nil")
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lqA), lqA)).To(gomega.Succeed())
			gomega.Expect(lqA.Status.FairSharing).Should(gomega.BeNil())
		})
	})
})

var _ = ginkgo.Describe("Scheduler with AdmissionFairSharing long sampling interval", ginkgo.Label("feature:fairsharing", "feature:admissionfairsharing"), func() {
	var (
		defaultFlavor *kueue.ResourceFlavor
		ns            *corev1.Namespace
		check         *kueue.AdmissionCheck
		cq            *kueue.ClusterQueue
		lqA           *kueue.LocalQueue
		lqB           *kueue.LocalQueue
		wls           []*kueue.Workload
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(
			&config.AdmissionFairSharing{
				UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
				UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
			},
		))
		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		check = utiltestingapi.MakeAdmissionCheck("afs-heap-check").ControllerName("test-controller").Obj()
		behavioral.MustCreate(ctx, k8sClient, check)
		behavioral.SetAdmissionCheckActive(ctx, k8sClient, check, metav1.ConditionTrue)

		cq = utiltestingapi.MakeClusterQueue("cq-afs-heap").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "4").Obj()).
			Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyNever}).
			QueueingStrategy(kueue.StrictFIFO).
			AdmissionChecks(kueue.AdmissionCheckReference(check.Name)).
			AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		lqA = utiltestingapi.MakeLocalQueue("lq-a", ns.Name).
			FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
			ClusterQueue(cq.Name).Obj()
		lqB = utiltestingapi.MakeLocalQueue("lq-b", ns.Name).
			FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
			ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lqA)
		behavioral.MustCreate(ctx, k8sClient, lqB)
		wls = nil
	})

	ginkgo.AfterEach(func() {
		for _, wl := range wls {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		}
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lqA, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lqB, true)
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, check, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
	})

	ginkgo.It("rebuilds heap order when a pending entry penalty is dropped before admission", framework.SlowSpec, func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.AdmissionFairSharingAnchorAtQuotaReservation, false)
		lqAKey := utilqueue.Key(lqA)

		ginkgo.By("Reserving quota for an initial workload on lq-a so an entry penalty is pending")
		wlInit := utiltestingapi.MakeWorkload("wl-init", ns.Name).
			Queue(kueue.LocalQueueName(lqA.Name)).
			Request(corev1.ResourceCPU, "4").Obj()
		wls = append(wls, wlInit)
		behavioral.MustCreate(ctx, k8sClient, wlInit)
		behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wlInit)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(qManager.AfsUsageLedger.HasPendingPenalty(lqAKey)).To(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("Holding the ClusterQueue and enqueueing pending workloads while lq-a carries the penalty")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
			cq.Spec.StopPolicy = new(kueue.Hold)
			g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
		behavioral.ExpectClusterQueueStatusMetric(cq, metrics.CQStatusPending)

		wlHighPrio := utiltestingapi.MakeWorkload("wl-high-prio", ns.Name).
			Queue(kueue.LocalQueueName(lqA.Name)).
			Priority(100).
			Request(corev1.ResourceCPU, "4").Obj()
		wlLowPrio := utiltestingapi.MakeWorkload("wl-low-prio", ns.Name).
			Queue(kueue.LocalQueueName(lqB.Name)).
			Priority(0).
			Request(corev1.ResourceCPU, "4").Obj()
		wls = append(wls, wlHighPrio, wlLowPrio)
		behavioral.MustCreate(ctx, k8sClient, wlHighPrio)
		behavioral.MustCreate(ctx, k8sClient, wlLowPrio)
		// Holding the ClusterQueue unreserves wl-init while keeping its pending entry
		// penalty on lq-a, so all three workloads sit in the active heap (reported as
		// inadmissible in metrics while the ClusterQueue is inactive).
		behavioral.ExpectPendingWorkloadsMetric(cq, 0, 3)

		ginkgo.By("Verifying wl-low-prio is ordered first while lq-a carries the pending penalty")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(qManager.AfsUsageLedger.HasPendingPenalty(lqAKey)).To(gomega.BeTrue())
			pending := qManager.PendingWorkloadsInfo(kueue.ClusterQueueReference(cq.Name))
			g.Expect(pending).To(gomega.HaveLen(3))
			g.Expect(workload.Key(pending[0].Obj)).To(gomega.Equal(workload.Key(wlLowPrio)))
		}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("Deleting wl-init before admission so lq-a's pending penalty is dropped")
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wlInit, true)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(qManager.AfsUsageLedger.HasPendingPenalty(lqAKey)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
		behavioral.ExpectPendingWorkloadsMetric(cq, 0, 2)
		behavioral.ExpectReservingActiveWorkloadsMetric(cq, 0)

		ginkgo.By("Unholding the ClusterQueue and verifying higher-priority wl-high-prio is admitted first")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
			cq.Spec.StopPolicy = new(kueue.None)
			g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

		behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wlHighPrio)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlLowPrio)
	})
})
