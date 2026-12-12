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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("Scheduler with the ReclaimOnly FairSharing preemption strategy", ginkgo.Label("feature:fairsharing"), func() {
	var (
		defaultFlavor *kueue.ResourceFlavor
		ns            *corev1.Namespace
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.FairSharingReclaimOnly, true)
		fwk.StartManager(ctx, cfg, managerAndSchedulerSetupWithFairSharing(&config.FairSharing{
			PreemptionStrategies: []config.PreemptionStrategy{config.ReclaimOnly},
		}, nil))
		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		fwk.StopManager(ctx)
	})

	ginkgo.When("using hierarchical cohorts", func() {
		// root
		// ├── cohort-c   (no quota)
		// │   ├── a      10 CPU
		// │   └── s       0 CPU
		// └── t           0 CPU
		var (
			rootCohort *kueue.Cohort
			cohortC    *kueue.Cohort
			cqA        *kueue.ClusterQueue
			cqS        *kueue.ClusterQueue
			cqT        *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			rootCohort = utiltestingapi.MakeCohort("root").Obj()
			behavioral.MustCreate(ctx, k8sClient, rootCohort)
			cohortC = utiltestingapi.MakeCohort("cohort-c").Parent("root").Obj()
			behavioral.MustCreate(ctx, k8sClient, cohortC)

			cqA = utiltestingapi.MakeClusterQueue("a").
				Cohort("cohort-c").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cqA)
			cqS = utiltestingapi.MakeClusterQueue("s").
				Cohort("cohort-c").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cqS)
			cqT = utiltestingapi.MakeClusterQueue("t").
				Cohort("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cqT)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cqA, cqS, cqT)

			behavioral.MustCreate(ctx, k8sClient, utiltestingapi.MakeLocalQueue("a", ns.Name).ClusterQueue("a").Obj())
			behavioral.MustCreate(ctx, k8sClient, utiltestingapi.MakeLocalQueue("s", ns.Name).ClusterQueue("s").Obj())
			behavioral.MustCreate(ctx, k8sClient, utiltestingapi.MakeLocalQueue("t", ns.Name).ClusterQueue("t").Obj())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqA, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqS, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqT, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohortC, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootCohort, true)
		})

		ginkgo.It("should reclaim the nominal quota from the farthest ClusterQueue first, then from the closer one", func() {
			ginkgo.By("Admitting workloads that borrow the quota of a")
			wlS := utiltestingapi.MakeWorkload("s1", ns.Name).Queue("s").Request(corev1.ResourceCPU, "4").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlS)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlS)
			wlT := utiltestingapi.MakeWorkload("t1", ns.Name).Queue("t").Request(corev1.ResourceCPU, "6").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlT)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlT)

			ginkgo.By("Creating a workload in a that fits once t alone is reclaimed")
			wlA1 := utiltestingapi.MakeWorkload("a1", ns.Name).Queue("a").Request(corev1.ResourceCPU, "6").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlA1)

			ginkgo.By("Only the workload in the farthest ClusterQueue t should be preempted")
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlT)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlT)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlS)
			behavioral.ExpectPreemptedWorkloadsTotalMetric("a", kueue.InCohortReclamationReason, 1)

			ginkgo.By("Creating a workload in a that needs the rest of its nominal quota")
			wlA2 := utiltestingapi.MakeWorkload("a2", ns.Name).Queue("a").Request(corev1.ResourceCPU, "4").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlA2)

			ginkgo.By("The workload in the closer ClusterQueue s should be preempted next")
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlS)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlS)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1, wlA2)
			behavioral.ExpectPreemptedWorkloadsTotalMetric("a", kueue.InCohortReclamationReason, 2)
		})
	})

	ginkgo.When("the preemptor would borrow", func() {
		var (
			allCohort *kueue.Cohort
			cqA       *kueue.ClusterQueue
			cqB       *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			allCohort = utiltestingapi.MakeCohort("all").Obj()
			behavioral.MustCreate(ctx, k8sClient, allCohort)

			cqA = utiltestingapi.MakeClusterQueue("a").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cqA)
			cqB = utiltestingapi.MakeClusterQueue("b").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cqB)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cqA, cqB)

			behavioral.MustCreate(ctx, k8sClient, utiltestingapi.MakeLocalQueue("a", ns.Name).ClusterQueue("a").Obj())
			behavioral.MustCreate(ctx, k8sClient, utiltestingapi.MakeLocalQueue("b", ns.Name).ClusterQueue("b").Obj())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqA, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqB, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, allCohort, true)
		})

		ginkgo.It("should admit a workload that fits by borrowing free quota without preemption", func() {
			ginkgo.By("Admitting a workload in b within its nominal quota")
			wlB := utiltestingapi.MakeWorkload("b1", ns.Name).Queue("b").Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlB)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB)

			ginkgo.By("Creating a workload in a that borrows the free quota of b")
			wlA := utiltestingapi.MakeWorkload("a1", ns.Name).Queue("a").Request(corev1.ResourceCPU, "8").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlA)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA)

			ginkgo.By("The workload in b should stay admitted")
			gomega.Consistently(func(g gomega.Gomega) {
				got := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlB), got)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(got)).To(gomega.BeTrue())
				g.Expect(apimeta.IsStatusConditionTrue(got.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("should not preempt to balance shares", func() {
			ginkgo.By("Admitting workloads in a that borrow from b")
			wlA1 := utiltestingapi.MakeWorkload("a1", ns.Name).Queue("a").Request(corev1.ResourceCPU, "4").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlA1)
			wlA2 := utiltestingapi.MakeWorkload("a2", ns.Name).Queue("a").Request(corev1.ResourceCPU, "4").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlA2)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1, wlA2)

			ginkgo.By("Creating a workload in b that would make b borrow")
			wlB := utiltestingapi.MakeWorkload("b1", ns.Name).Queue("b").Request(corev1.ResourceCPU, "6").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlB)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlB)

			gomega.Consistently(func(g gomega.Gomega) {
				for _, wl := range []*kueue.Workload{wlA1, wlA2} {
					got := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), got)).To(gomega.Succeed())
					g.Expect(workload.HasQuotaReservation(got)).To(gomega.BeTrue())
					g.Expect(apimeta.IsStatusConditionTrue(got.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
				}
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("should reclaim when the preemptor stays within its nominal quota", func() {
			ginkgo.By("Admitting workloads in a that borrow from b")
			wlA1 := utiltestingapi.MakeWorkload("a1", ns.Name).Queue("a").Request(corev1.ResourceCPU, "4").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlA1)
			wlA2 := utiltestingapi.MakeWorkload("a2", ns.Name).Queue("a").Request(corev1.ResourceCPU, "4").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlA2)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA1, wlA2)

			ginkgo.By("Creating a workload in b within its nominal quota")
			wlB := utiltestingapi.MakeWorkload("b1", ns.Name).Queue("b").Request(corev1.ResourceCPU, "5").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlB)

			ginkgo.By("One workload of a should be preempted")
			var evicted []*kueue.Workload
			gomega.Eventually(func(g gomega.Gomega) {
				evicted = nil
				for _, wl := range []*kueue.Workload{wlA1, wlA2} {
					got := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), got)).To(gomega.Succeed())
					if apimeta.IsStatusConditionTrue(got.Status.Conditions, kueue.WorkloadEvicted) {
						evicted = append(evicted, wl)
					}
				}
				g.Expect(evicted).To(gomega.HaveLen(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, evicted...)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB)
		})
	})
})
