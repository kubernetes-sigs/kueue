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

package configurablepreemptions

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/clock"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueuetestalpha1 "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("ConfigurablePreemptions with TimeConstraints", ginkgo.Label("feature:configurablepreemptions"), func() {
	var (
		ns     *corev1.Namespace
		flavor *kueue.ResourceFlavor
		cq     *kueue.ClusterQueue
		lq     *kueue.LocalQueue
		config *kueuealpha.PreemptionConfig
	)

	const configName = "time-constraints-config"

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(clock.RealClock{}))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "configurablepreemptions-")

		flavor = utiltestingapi.MakeResourceFlavor("flavor").Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, config, true)
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.When("Execution constraint is configured to allow preemptions after a small delay", func() {
		ginkgo.BeforeEach(func() {
			config = kueuetestalpha1.MakePreemptionConfig(configName).
				Rule("execution-constraint",
					kueuealpha.Always,
					kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).
						Priority(kueuealpha.Base, kueuealpha.LessThan).
						Execution(kueuetestalpha1.MakeDurationConstraint().MinSeconds(1).Obj()).
						Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, config)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).
					Resource(corev1.ResourceCPU, "1").Obj()).
				Annotation(kueuealpha.PreemptionConfigNameAnnotation, configName).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.It("should evict a workload after it reaches the minimum execution duration", func() {
			var workload *kueue.Workload

			ginkgo.By("Creating and admitting workload", func() {
				workload = utiltestingapi.MakeWorkload("workload", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Priority(10).
					Request(corev1.ResourceCPU, "1").
					Obj()

				behavioral.MustCreate(ctx, k8sClient, workload)
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, workload)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, workload)
			})

			ginkgo.By("Preempting existing workload that satisfies Execution time constraint", func() {
				preemptor := utiltestingapi.MakeWorkload("preemptor", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Priority(20).
					Request(corev1.ResourceCPU, "1").
					Obj()

				behavioral.MustCreate(ctx, k8sClient, preemptor)
				behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, workload)
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, workload)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, workload)
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, preemptor)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, preemptor)
				behavioral.ExpectWorkloadsNotEvictedConsistently(ctx, k8sClient, preemptor)
			})
		})
	})

	ginkgo.When("Execution constraint is configured to allow preemptions after a 60-second delay", func() {
		ginkgo.BeforeEach(func() {
			config = kueuetestalpha1.MakePreemptionConfig(configName).
				Rule("execution-constraint",
					kueuealpha.Always,
					kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).
						Priority(kueuealpha.Base, kueuealpha.LessThan).
						Execution(kueuetestalpha1.MakeDurationConstraint().MinSeconds(60).Obj()).
						Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, config)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).
					Resource(corev1.ResourceCPU, "1").Obj()).
				Annotation(kueuealpha.PreemptionConfigNameAnnotation, configName).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.It("should not evict a newly admitted workload before the minimum execution duration is reached", func() {
			var workload *kueue.Workload

			ginkgo.By("Creating and admitting workload", func() {
				workload = utiltestingapi.MakeWorkload("workload", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Priority(10).
					Request(corev1.ResourceCPU, "1").
					Obj()

				behavioral.MustCreate(ctx, k8sClient, workload)
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, workload)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, workload)
			})

			ginkgo.By("Checking that workload cannot be preempted because it doesn't satisfy Execution time constraint", func() {
				preemptor := utiltestingapi.MakeWorkload("preemptor", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Priority(20).
					Request(corev1.ResourceCPU, "1").
					Obj()

				behavioral.MustCreate(ctx, k8sClient, preemptor)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, preemptor)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, workload)
				behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
				behavioral.ExpectWorkloadsNotEvictedConsistently(ctx, k8sClient, workload)
			})
		})
	})

	ginkgo.When("SinceCreation constraint is configured to allow preemptions after a small delay", func() {
		ginkgo.BeforeEach(func() {
			config = kueuetestalpha1.MakePreemptionConfig(configName).
				Rule("since-creation-constraint", kueuealpha.Always,
					kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).
						Priority(kueuealpha.Base, kueuealpha.LessThan).
						SinceCreation(kueuetestalpha1.MakeDurationConstraint().MinSeconds(1).Obj()).
						Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, config)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).
					Resource(corev1.ResourceCPU, "1").Obj()).
				Annotation(kueuealpha.PreemptionConfigNameAnnotation, configName).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.It("should evict a workload after it reaches the minimum duration since creation", func() {
			var workload *kueue.Workload

			ginkgo.By("Creating and admitting workload", func() {
				workload = utiltestingapi.MakeWorkload("workload", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Priority(10).
					Request(corev1.ResourceCPU, "1").
					Obj()

				behavioral.MustCreate(ctx, k8sClient, workload)
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, workload)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, workload)
			})

			ginkgo.By("Preempting existing workload that satisfies SinceCreation time constraint", func() {
				preemptor := utiltestingapi.MakeWorkload("preemptor", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Priority(20).
					Request(corev1.ResourceCPU, "1").
					Obj()

				behavioral.MustCreate(ctx, k8sClient, preemptor)
				behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, workload)
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, workload)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, workload)
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, preemptor)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, preemptor)
				behavioral.ExpectWorkloadsNotEvictedConsistently(ctx, k8sClient, preemptor)
			})
		})
	})

	ginkgo.When("SinceCreation constraint is configured to allow preemptions after a 60-second delay", func() {
		ginkgo.BeforeEach(func() {
			config = kueuetestalpha1.MakePreemptionConfig(configName).
				Rule("since-creation-constraint", kueuealpha.Always,
					kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).
						Priority(kueuealpha.Base, kueuealpha.LessThan).
						SinceCreation(kueuetestalpha1.MakeDurationConstraint().MinSeconds(60).Obj()).
						Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, config)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).
					Resource(corev1.ResourceCPU, "1").Obj()).
				Annotation(kueuealpha.PreemptionConfigNameAnnotation, configName).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.It("should not evict a newly admitted workload before it reaches the minimum duration since creation", func() {
			var workload *kueue.Workload

			ginkgo.By("Creating and admitting workload", func() {
				workload = utiltestingapi.MakeWorkload("workload", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Priority(10).
					Request(corev1.ResourceCPU, "1").
					Obj()

				behavioral.MustCreate(ctx, k8sClient, workload)
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, workload)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, workload)
			})

			ginkgo.By("Checking that workload cannot be preempted because it doesn't satisfy SinceCreation time constraint", func() {
				preemptor := utiltestingapi.MakeWorkload("preemptor", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Priority(20).
					Request(corev1.ResourceCPU, "1").
					Obj()

				behavioral.MustCreate(ctx, k8sClient, preemptor)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, preemptor)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, workload)
				behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
				behavioral.ExpectWorkloadsNotEvictedConsistently(ctx, k8sClient, workload)
			})
		})
	})
})
