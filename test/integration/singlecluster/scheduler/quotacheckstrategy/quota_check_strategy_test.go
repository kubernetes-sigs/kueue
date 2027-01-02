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

package quotacheckstrategy

import (
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("Quota check strategy", ginkgo.Label("feature:quotacheckstrategy"), func() {
	ginkgo.When("quota check strategy and admission fair sharing are enabled", func() {
		var (
			ns            *corev1.Namespace
			defaultFlavor *kueue.ResourceFlavor
			cq            *kueue.ClusterQueue
			lq            *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(
				configapi.QuotaCheckIgnoreUndeclared,
				&configapi.AdmissionFairSharing{
					UsageSamplingInterval: metav1.Duration{Duration: 100 * time.Millisecond},
					UsageHalfLifeTime:     metav1.Duration{Duration: time.Hour},
				},
			))

			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "quota-check-strategy-")

			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)

			cq = utiltestingapi.MakeClusterQueue("test-cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("test-lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should ignore undeclared resources and not use them to calculate entry penalty", func() {
			ginkgo.By("Creating a workload that requests a declared and an undeclared resource")
			wl := utiltestingapi.MakeWorkload("undeclared-penalty-wl", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "2").
				Request("example.com/gpu", "100").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			wlKey := types.NamespacedName{Name: wl.Name, Namespace: ns.Name}

			ginkgo.By("Verifying the workload is admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the undeclared resource is not in admission resource usage")
			gomega.Expect(wl.Status.Admission).NotTo(gomega.BeNil())
			gomega.Expect(wl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
			resourceUsage := wl.Status.Admission.PodSetAssignments[0].ResourceUsage
			gomega.Expect(resourceUsage).To(gomega.HaveKey(corev1.ResourceCPU))
			gomega.Expect(resourceUsage).NotTo(gomega.HaveKey(corev1.ResourceName("example.com/gpu")))

			ginkgo.By("Verifying the ClusterQueue usage only accounts for declared resources")
			var updatedCQ kueue.ClusterQueue
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), &updatedCQ)).To(gomega.Succeed())
				g.Expect(updatedCQ.Status.ReservingWorkloads).To(gomega.Equal(int32(1)))
				g.Expect(updatedCQ.Status.FlavorsReservation).Should(gomega.BeComparableTo([]kueue.FlavorUsage{{
					Name: "default",
					Resources: []kueue.ResourceUsage{
						{
							Name:  corev1.ResourceCPU,
							Total: resource.MustParse("2"),
						},
					},
				}}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the entry penalty does not include the undeclared resource")
			lqKey := utilqueue.NewLocalQueueReference(ns.Name, kueue.LocalQueueName(lq.Name))
			gomega.Eventually(func(g gomega.Gomega) {
				penalty := qManager.AfsUsageLedger.PeekPenalty(lqKey)
				g.Expect(penalty).NotTo(gomega.HaveKey(corev1.ResourceName("example.com/gpu")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
		ginkgo.It("should admit a workload whose first PodSet requests only undeclared resources", func() {
			ginkgo.By("Creating a workload whose first PodSet requests only an undeclared resource")
			wl := utiltestingapi.MakeWorkload("undeclared-first-podset-wl", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("head", 1).Request("example.com/gpu", "1").Obj(),
					*utiltestingapi.MakePodSet("workers", 3).Request(corev1.ResourceCPU, "2").Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying the workload is admitted with an assignment for every PodSet")
			wlKey := client.ObjectKeyFromObject(wl)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
				g.Expect(wl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(2))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the ClusterQueue usage counts the declared resource of the later PodSet")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCQ kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), &updatedCQ)).To(gomega.Succeed())
				g.Expect(updatedCQ.Status.FlavorsReservation).Should(gomega.BeComparableTo([]kueue.FlavorUsage{{
					Name: "default",
					Resources: []kueue.ResourceUsage{
						{
							Name:  corev1.ResourceCPU,
							Total: resource.MustParse("6"),
						},
					},
				}}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
		ginkgo.It("should admit workload when nominalQuota is 1E for cpu", func() {
			updatedCq := &kueue.ClusterQueue{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), updatedCq)).To(gomega.Succeed())
				updatedCq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("1E")
				g.Expect(k8sClient.Update(ctx, updatedCq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			wl := utiltestingapi.MakeWorkload("wl-1", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "3").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			wlKey := client.ObjectKeyFromObject(wl)
			behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
		})
	})
	ginkgo.When("quota check strategy is set to IgnoreUndeclared and feature gate is disabled", func() {
		var (
			ns            *corev1.Namespace
			defaultFlavor *kueue.ResourceFlavor
			cq            *kueue.ClusterQueue
			lq            *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(configapi.QuotaCheckIgnoreUndeclared, nil))

			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.QuotaCheckStrategy, false)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "quota-check-gate-off-")

			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)

			cq = utiltestingapi.MakeClusterQueue("test-cq-gate-off").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("test-lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should not admit workload with undeclared resources", func() {
			wl := utiltestingapi.MakeWorkload("gate-off-wl", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "2").
				Request("example.com/gpu", "100").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
		})
	})
})
