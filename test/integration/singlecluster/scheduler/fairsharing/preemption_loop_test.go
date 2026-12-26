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
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("Scheduler with fair sharing LessThanInitialShare cycle prevention", ginkgo.Label("feature:fairsharing"), func() {
	var (
		ns            *corev1.Namespace
		defaultFlavor *kueue.ResourceFlavor
		cohorts       []*kueue.Cohort
		clusterQueues []*kueue.ClusterQueue
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetupWithFairSharing(&config.FairSharing{
			PreemptionStrategies: []config.PreemptionStrategy{
				config.LessThanOrEqualToFinalShare,
				config.LessThanInitialShare,
			},
		}, nil))

		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "fs-loop-")
		cohorts = nil
		clusterQueues = nil
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		for _, cq := range clusterQueues {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		}
		for _, cohort := range cohorts {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
		}
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
	})

	ginkgo.It("converges without looping in hierarchical cohorts when sibling weight differs from parent cohort weight", func() {
		rootCohort := utiltestingapi.MakeCohort(kueue.CohortReference("loop-root-" + ns.Name)).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
			Obj()
		xCohort := utiltestingapi.MakeCohort(kueue.CohortReference("loop-x-" + ns.Name)).
			Parent(kueue.CohortReference(rootCohort.Name)).
			FairWeight(resource.MustParse("1")).
			Obj()
		cohorts = []*kueue.Cohort{rootCohort, xCohort}
		for _, cohort := range cohorts {
			behavioral.MustCreate(ctx, k8sClient, cohort)
		}

		cqX1 := utiltestingapi.MakeClusterQueue("loop-x1-" + ns.Name).
			Cohort(kueue.CohortReference(xCohort.Name)).
			FairWeight(resource.MustParse("1")).
			Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj()
		cqX2 := utiltestingapi.MakeClusterQueue("loop-x2-" + ns.Name).
			Cohort(kueue.CohortReference(xCohort.Name)).
			FairWeight(resource.MustParse("2")).
			Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj()
		cqY := utiltestingapi.MakeClusterQueue("loop-y-" + ns.Name).
			Cohort(kueue.CohortReference(rootCohort.Name)).
			FairWeight(resource.MustParse("1")).
			Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj()
		clusterQueues = []*kueue.ClusterQueue{cqX1, cqX2, cqY}
		for _, cq := range clusterQueues {
			behavioral.MustCreate(ctx, k8sClient, cq)
		}
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cqX1, cqX2, cqY)

		lqX1 := utiltestingapi.MakeLocalQueue("lq-x1", ns.Name).ClusterQueue(cqX1.Name).Obj()
		lqX2 := utiltestingapi.MakeLocalQueue("lq-x2", ns.Name).ClusterQueue(cqX2.Name).Obj()
		lqY := utiltestingapi.MakeLocalQueue("lq-y", ns.Name).ClusterQueue(cqY.Name).Obj()
		for _, lq := range []*kueue.LocalQueue{lqX1, lqX2, lqY} {
			behavioral.MustCreate(ctx, k8sClient, lq)
		}

		w2 := utiltestingapi.MakeWorkload("w2", ns.Name).Queue(kueue.LocalQueueName(lqX2.Name)).Request(corev1.ResourceCPU, "8").Obj()
		w1 := utiltestingapi.MakeWorkload("w1", ns.Name).Queue(kueue.LocalQueueName(lqX1.Name)).Request(corev1.ResourceCPU, "6").Obj()
		wy := utiltestingapi.MakeWorkload("wy", ns.Name).Queue(kueue.LocalQueueName(lqY.Name)).Request(corev1.ResourceCPU, "7").Obj()

		ginkgo.By("Admitting w2 first, then submitting w1 and wy", func() {
			behavioral.MustCreate(ctx, k8sClient, w2)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, w2)
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cqX2.Name), 1)

			behavioral.MustCreate(ctx, k8sClient, w1)
			behavioral.MustCreate(ctx, k8sClient, wy)
		})

		ginkgo.By("Completing evictions until w1 is admitted", func() {
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, w2)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, w2)
			gomega.Eventually(func(g gomega.Gomega) {
				var gotWY kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wy), &gotWY)).To(gomega.Succeed())
				if apimeta.IsStatusConditionTrue(gotWY.Status.Conditions, kueue.WorkloadEvicted) {
					behavioral.FinishEvictionForWorkloads(ctx, k8sClient, &gotWY)
				}
				var gotW1 kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(w1), &gotW1)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(&gotW1)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cqX1.Name), 1)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, w2, wy)
		})

		ginkgo.By("Keeping w1 admitted without further preemptions", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				var got kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(w1), &got)).To(gomega.Succeed())
				g.Expect(got.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(got.Status.Conditions).NotTo(gomega.ContainElement(gomega.HaveField("Type", kueue.WorkloadPreempted)))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("Deleting waiting wy so w2 recovers and preempts w1", func() {
			gomega.Expect(k8sClient.Delete(ctx, wy)).To(gomega.Succeed())
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, w1)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, w1)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, w2)
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cqX2.Name), 1)
		})
	})

	ginkgo.It("converges without looping when within-ClusterQueue priority preemption competes with cohort fair sharing", func() {
		rootCohort := utiltestingapi.MakeCohort(kueue.CohortReference("loop-flat-root-" + ns.Name)).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
			Obj()
		cohorts = []*kueue.Cohort{rootCohort}
		behavioral.MustCreate(ctx, k8sClient, rootCohort)

		cqA := utiltestingapi.MakeClusterQueue("loop-a-" + ns.Name).
			Cohort(kueue.CohortReference(rootCohort.Name)).
			FairWeight(resource.MustParse("1")).
			Preemption(kueue.ClusterQueuePreemption{
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
			}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj()
		cqB := utiltestingapi.MakeClusterQueue("loop-b-" + ns.Name).
			Cohort(kueue.CohortReference(rootCohort.Name)).
			FairWeight(resource.MustParse("1")).
			Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj()
		clusterQueues = []*kueue.ClusterQueue{cqA, cqB}
		for _, cq := range clusterQueues {
			behavioral.MustCreate(ctx, k8sClient, cq)
		}
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cqA, cqB)

		lqA := utiltestingapi.MakeLocalQueue("lq-a", ns.Name).ClusterQueue(cqA.Name).Obj()
		lqB := utiltestingapi.MakeLocalQueue("lq-b", ns.Name).ClusterQueue(cqB.Name).Obj()
		for _, lq := range []*kueue.LocalQueue{lqA, lqB} {
			behavioral.MustCreate(ctx, k8sClient, lq)
		}

		b1 := utiltestingapi.MakeWorkload("b1", ns.Name).Queue(kueue.LocalQueueName(lqB.Name)).Priority(0).Request(corev1.ResourceCPU, "7").Obj()
		aHigh := utiltestingapi.MakeWorkload("a-high", ns.Name).Queue(kueue.LocalQueueName(lqA.Name)).Priority(1).Request(corev1.ResourceCPU, "8").Obj()
		aLow := utiltestingapi.MakeWorkload("a-low", ns.Name).Queue(kueue.LocalQueueName(lqA.Name)).Priority(0).Request(corev1.ResourceCPU, "6").Obj()

		ginkgo.By("Admitting b1 first, then submitting a-high and a-low", func() {
			behavioral.MustCreate(ctx, k8sClient, b1)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, b1)
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cqB.Name), 1)

			behavioral.MustCreate(ctx, k8sClient, aHigh)
			behavioral.MustCreate(ctx, k8sClient, aLow)
		})

		ginkgo.By("Allowing a-low to preempt b1 while blocking a-high from inflating ClusterQueue a above waiting b1", func() {
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, b1)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, b1)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, aLow)
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cqA.Name), 1)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, aHigh, b1)
		})

		ginkgo.By("Keeping a-low admitted without further preemptions", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				var got kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(aLow), &got)).To(gomega.Succeed())
				g.Expect(got.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(got.Status.Conditions).NotTo(gomega.ContainElement(gomega.HaveField("Type", kueue.WorkloadPreempted)))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("Deleting waiting b1 so a-high recovers and preempts a-low", func() {
			gomega.Expect(k8sClient.Delete(ctx, b1)).To(gomega.Succeed())
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, aLow)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, aLow)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, aHigh)
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cqA.Name), 1)
		})
	})
})
