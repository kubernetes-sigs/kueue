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

package concurrentadmission

import (
	"fmt"
	"time"

	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/metrics/testutil"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	kueuemetrics "sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Concurrent Admission", func() {
	var (
		ns *corev1.Namespace
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ConcurrentAdmission, true)
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(&configapi.Configuration{}))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "concurrent-")
	})

	// Clean up the namespace before the nested AfterEach blocks delete ClusterQueues.
	ginkgo.JustAfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.When("Should assign flavors with respect to constraints", func() {
		var cq *kueue.ClusterQueue
		var lq *kueue.LocalQueue
		var flavorReservation *kueue.ResourceFlavor
		var flavorSpot *kueue.ResourceFlavor
		var additionalFlavor *kueue.ResourceFlavor

		ginkgo.BeforeEach(func() {
			additionalFlavor = nil
			flavorReservation = utiltestingapi.MakeResourceFlavor("reservation").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorReservation)

			flavorSpot = utiltestingapi.MakeResourceFlavor("spot").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorSpot)

			cq = utiltestingapi.MakeClusterQueue("cq-constraints").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorReservation.Name).Resource(corev1.ResourceCPU, "5").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorSpot.Name).Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			if additionalFlavor != nil {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, additionalFlavor, true)
			}
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorSpot, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorReservation, true)
		})

		ginkgo.It("Creates variants for all flavors in the ClusterQueue", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-constraints", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()

			ginkgo.By("Creating the parent workload", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying variants have correct flavor assigned", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())

					variantA := getVariantByFlavor(list, parentWl.Name, flavorReservation.Name)
					variantB := getVariantByFlavor(list, parentWl.Name, flavorSpot.Name)

					g.Expect(variantA).ToNot(gomega.BeNil(), "Variant for reservation not found")
					g.Expect(variantB).ToNot(gomega.BeNil(), "Variant for spot not found")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("does not persist the parent's scheduling observation when creating a new variant", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-scheduling", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()
			behavioral.MustCreate(ctx, k8sClient, parentWl)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("recording a scheduling observation before another flavor is added")
			observation := metav1.Condition{
				Type:               kueue.WorkloadPodsScheduled,
				Status:             metav1.ConditionTrue,
				Reason:             kueue.WorkloadAllRequiredPodsScheduled,
				LastTransitionTime: metav1.Now(),
			}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&parentWl.Status.Conditions, observation)
				g.Expect(k8sClient.Status().Update(ctx, parentWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			additionalFlavor = utiltestingapi.MakeResourceFlavor("additional").Obj()
			behavioral.MustCreate(ctx, k8sClient, additionalFlavor)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
				cq.Spec.ResourceGroups[0].Flavors = append(cq.Spec.ResourceGroups[0].Flavors,
					*utiltestingapi.MakeFlavorQuotas(additionalFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj())
				g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking that variant creation leaves the parent's observation only on the parent")
			gomega.Eventually(func(g gomega.Gomega) {
				wls := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, wls, client.InNamespace(ns.Name))).To(gomega.Succeed())
				variant := getVariantByFlavor(wls, parentWl.Name, additionalFlavor.Name)
				g.Expect(variant).NotTo(gomega.BeNil())
				g.Expect(apimeta.FindStatusCondition(variant.Status.Conditions, kueue.WorkloadPodsScheduled)).To(gomega.BeNil())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
				g.Expect(apimeta.FindStatusCondition(parentWl.Status.Conditions, kueue.WorkloadPodsScheduled)).
					To(gomega.HaveValue(gomega.BeComparableTo(observation, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("does not create a variant for a finished parent when a flavor is added", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-finished", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()
			behavioral.MustCreate(ctx, k8sClient, parentWl)

			ginkgo.By("Waiting for the parent to be admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Finishing the parent and waiting for both variants to finish")
			integration.FinishWorkloads(ctx, k8sClient, parentWl)
			gomega.Eventually(func(g gomega.Gomega) {
				list := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				for _, f := range []string{flavorReservation.Name, flavorSpot.Name} {
					v := getVariantByFlavor(list, parentWl.Name, f)
					g.Expect(v).NotTo(gomega.BeNil())
					g.Expect(apimeta.IsStatusConditionTrue(v.Status.Conditions, kueue.WorkloadFinished)).To(gomega.BeTrue())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating an unfinished parent and waiting for it to be admitted")
			unfinishedWl := utiltestingapi.MakeWorkload("parent-wl-unfinished", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()
			behavioral.MustCreate(ctx, k8sClient, unfinishedWl)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(unfinishedWl), unfinishedWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(unfinishedWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Adding a flavor to the ClusterQueue")
			additionalFlavor = utiltestingapi.MakeResourceFlavor("additional").Obj()
			behavioral.MustCreate(ctx, k8sClient, additionalFlavor)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
				cq.Spec.ResourceGroups[0].Flavors = append(cq.Spec.ResourceGroups[0].Flavors,
					*utiltestingapi.MakeFlavorQuotas(additionalFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj())
				g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// The ClusterQueue update reaches the parents a batch period later.
			ginkgo.By("Waiting for the unfinished parent to get a variant for the added flavor")
			gomega.Eventually(func(g gomega.Gomega) {
				list := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(getVariantByFlavor(list, unfinishedWl.Name, additionalFlavor.Name)).NotTo(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Checking that no variant is created for the finished parent")
			gomega.Consistently(func(g gomega.Gomega) {
				list := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(getVariantByFlavor(list, parentWl.Name, additionalFlavor.Name)).To(gomega.BeNil())
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("Should not count variant workloads in unadmitted workload metrics", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-metrics", ns.Name).
				Request(corev1.ResourceCPU, "100").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()

			ginkgo.By("Creating the parent workload requiring more quota than available", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying variants are created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())

					variantA := getVariantByFlavor(list, parentWl.Name, flavorReservation.Name)
					variantB := getVariantByFlavor(list, parentWl.Name, flavorSpot.Name)

					g.Expect(variantA).ToNot(gomega.BeNil(), "Variant for reservation not found")
					g.Expect(variantB).ToNot(gomega.BeNil(), "Variant for spot not found")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying unadmitted workload metrics only count the parent workload (count=1), ignoring the 2 variants", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					metric := kueuemetrics.UnadmittedWorkloads.WithLabelValues(
						cq.Name,
						kueue.WorkloadAdmittedReasonNoReservation,
						kueue.WorkloadQuotaReservedReasonPendingEvaluation,
						roletracker.RoleStandalone,
					)
					v, err := testutil.GetGaugeMetricValue(metric)
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(v).To(gomega.Equal(float64(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should count the parent workload once in LocalQueue pending counts", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-lq-pending", ns.Name).
				Request(corev1.ResourceCPU, "100").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()

			ginkgo.By("Creating the parent workload requiring more quota than available", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying variants are created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					g.Expect(getVariantByFlavor(list, parentWl.Name, flavorReservation.Name)).ToNot(gomega.BeNil(), "Variant for reservation not found")
					g.Expect(getVariantByFlavor(list, parentWl.Name, flavorSpot.Name)).ToNot(gomega.BeNil(), "Variant for spot not found")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying the LocalQueue status counts the parent once, ignoring the 2 variants", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					updatedLQ := &kueue.LocalQueue{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), updatedLQ)).To(gomega.Succeed())
					g.Expect(updatedLQ.Status.PendingWorkloads).To(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying the LocalQueue pending workloads metric counts the parent once", func() {
				behavioral.ExpectLQPendingWorkloadsMetric(lq, 0, 1)
			})
		})

		ginkgo.It("Should count the parent workload's requests once in the ClusterQueue pending resources", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-resource-pending", ns.Name).
				Request(corev1.ResourceCPU, "100").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()

			ginkgo.By("Creating the parent workload requiring more quota than available", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying both variants are queued and tried by the scheduler", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					for _, flavor := range []string{flavorReservation.Name, flavorSpot.Name} {
						variant := getVariantByFlavor(list, parentWl.Name, flavor)
						g.Expect(variant).ToNot(gomega.BeNil(), "Variant for %s not found", flavor)
						cond := apimeta.FindStatusCondition(variant.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(cond).ToNot(gomega.BeNil(), "Variant for %s has no QuotaReserved condition", flavor)
						g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(cond.Reason).NotTo(gomega.Equal(kueue.WorkloadQuotaReservedReasonPendingEvaluation),
							"Variant for %s is not tried by the scheduler yet", flavor)
					}
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying the pending CPU counts the parent's request once, ignoring the 2 variants", func() {
				behavioral.ExpectCQResourcePendingMetric(cq, string(corev1.ResourceCPU), gomega.Equal(100.0))
				gomega.Consistently(func(g gomega.Gomega) {
					v, err := testutil.GetGaugeMetricValue(kueuemetrics.ClusterQueueResourcePending.WithLabelValues(cq.Name, string(corev1.ResourceCPU), roletracker.RoleStandalone))
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(v).To(gomega.Equal(100.0))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("Should migrate to a target flavor if quota is released", func() {
		var cq *kueue.ClusterQueue
		var lq *kueue.LocalQueue
		var flavorReservation *kueue.ResourceFlavor
		var flavorSpot *kueue.ResourceFlavor

		ginkgo.BeforeEach(func() {
			flavorReservation = utiltestingapi.MakeResourceFlavor("reservation").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorReservation)

			flavorSpot = utiltestingapi.MakeResourceFlavor("spot").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorSpot)

			cq = utiltestingapi.MakeClusterQueue("cq-migrate").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorReservation.Name).Resource(corev1.ResourceCPU, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorSpot.Name).Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorSpot, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorReservation, true)
		})

		ginkgo.It("should migrate to the preferred flavor when it becomes available", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-migrate", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()

			ginkgo.By("Creating the parent workload", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying workload is admitted on spot", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
					g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorSpot.Name)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Releasing quota on reservation", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var updatedCq kueue.ClusterQueue
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: cq.Name}, &updatedCq)).To(gomega.Succeed())
					updatedCq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("5")
					g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Finishing eviction of parent workload", func() {
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying workload migrates to reservation", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
					g.Expect(parentWl.Status.Admission).ToNot(gomega.BeNil())
					g.Expect(parentWl.Status.Admission.PodSetAssignments).ToNot(gomega.BeEmpty())
					g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorReservation.Name)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying spot variant is deactivated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())

					variantSpot := getVariantByFlavor(list, parentWl.Name, flavorSpot.Name)
					g.Expect(variantSpot).ToNot(gomega.BeNil(), "Variant for spot not found")
					g.Expect(ptr.Deref(variantSpot.Spec.Active, true)).To(gomega.BeFalse(), "Variant for spot should be inactive")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should sync the parent's scheduling readiness to the destination variant after migration", func() {
			fwk.StopManager(ctx)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, true)
			fwk.StartManager(ctx, cfg, managerAndSchedulerSetup(&configapi.Configuration{
				WaitForPodsReady: &configapi.WaitForPodsReady{
					Timeout:            metav1.Duration{Duration: 5 * time.Minute},
					UnscheduledTimeout: &metav1.Duration{Duration: time.Minute},
				},
			}))

			parentWl := utiltestingapi.MakeWorkload("parent-wl-migrate-readiness", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()
			behavioral.MustCreate(ctx, k8sClient, parentWl)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
				g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorSpot.Name)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("recording the parent's scheduling wait and checking the source variant")
			podsReady := metav1.Condition{
				Type:               kueue.WorkloadPodsReady,
				Status:             metav1.ConditionFalse,
				Reason:             kueue.WorkloadWaitForScheduling,
				Message:            workload.PodsNotReadyMessage,
				ObservedGeneration: parentWl.Generation,
				LastTransitionTime: metav1.NewTime(time.Now().Truncate(time.Second)),
			}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&parentWl.Status.Conditions, podsReady)
				g.Expect(k8sClient.Status().Update(ctx, parentWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				wls := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, wls, client.InNamespace(ns.Name))).To(gomega.Succeed())
				variant := getVariantByFlavor(wls, parentWl.Name, flavorSpot.Name)
				g.Expect(variant).NotTo(gomega.BeNil())
				g.Expect(apimeta.FindStatusCondition(variant.Status.Conditions, kueue.WorkloadPodsReady)).To(gomega.HaveValue(gomega.BeComparableTo(podsReady)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("making the preferred flavor available and finishing the parent's eviction")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
				cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("5")
				g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, parentWl)

			ginkgo.By("checking that the destination variant mirrors the parent's scheduling wait")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
				g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorReservation.Name)))
				g.Expect(apimeta.FindStatusCondition(parentWl.Status.Conditions, kueue.WorkloadPodsReady)).To(gomega.HaveValue(gomega.BeComparableTo(podsReady)))
				wls := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, wls, client.InNamespace(ns.Name))).To(gomega.Succeed())
				variant := getVariantByFlavor(wls, parentWl.Name, flavorReservation.Name)
				g.Expect(variant).NotTo(gomega.BeNil())
				g.Expect(workload.IsAdmitted(variant)).To(gomega.BeTrue())
				g.Expect(apimeta.FindStatusCondition(variant.Status.Conditions, kueue.WorkloadPodsReady)).To(gomega.HaveValue(gomega.BeComparableTo(podsReady)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking that readiness changes continue to reach the destination variant")
			podsReady.Status = metav1.ConditionTrue
			podsReady.Reason = kueue.WorkloadStarted
			podsReady.Message = "All pods reached readiness and the workload is running"
			podsReady.LastTransitionTime = metav1.NewTime(time.Now().Truncate(time.Second))
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&parentWl.Status.Conditions, podsReady)
				g.Expect(k8sClient.Status().Update(ctx, parentWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				wls := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, wls, client.InNamespace(ns.Name))).To(gomega.Succeed())
				variant := getVariantByFlavor(wls, parentWl.Name, flavorReservation.Name)
				g.Expect(variant).NotTo(gomega.BeNil())
				g.Expect(apimeta.FindStatusCondition(variant.Status.Conditions, kueue.WorkloadPodsReady)).To(gomega.HaveValue(gomega.BeComparableTo(podsReady)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Should not migrate to a flavor below min target", func() {
		var cq *kueue.ClusterQueue
		var lq *kueue.LocalQueue
		var flavorReservation *kueue.ResourceFlavor
		var flavorOnDemand *kueue.ResourceFlavor
		var flavorSpot *kueue.ResourceFlavor

		ginkgo.BeforeEach(func() {
			flavorReservation = utiltestingapi.MakeResourceFlavor("reservation").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorReservation)

			flavorOnDemand = utiltestingapi.MakeResourceFlavor("on-demand").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorOnDemand)

			flavorSpot = utiltestingapi.MakeResourceFlavor("spot").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorSpot)

			cq = utiltestingapi.MakeClusterQueue("cq-no-migrate").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				LastAcceptableFlavorName(flavorReservation.Name).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorReservation.Name).Resource(corev1.ResourceCPU, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorOnDemand.Name).Resource(corev1.ResourceCPU, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorSpot.Name).Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)

			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorSpot, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorOnDemand, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorReservation, true)
		})

		ginkgo.It("should only migrate to flavors at or above the minimum preferred flavor", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-no-migrate", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()

			ginkgo.By("Creating the parent workload", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying workload is admitted on spot", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
					g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorSpot.Name)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying on-demand variant is deactivated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())

					variantOnDemand := getVariantByFlavor(list, parentWl.Name, flavorOnDemand.Name)
					g.Expect(variantOnDemand).ToNot(gomega.BeNil(), "Variant for on-demand not found")
					g.Expect(ptr.Deref(variantOnDemand.Spec.Active, true)).To(gomega.BeFalse(), "Variant for on-demand should be inactive")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Releasing quota on on-demand", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var updatedCq kueue.ClusterQueue
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: cq.Name}, &updatedCq)).To(gomega.Succeed())
					updatedCq.Spec.ResourceGroups[0].Flavors[1].Resources[0].NominalQuota = resource.MustParse("5")
					g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying workload does not migrate to on-demand", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorSpot.Name)))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("Releasing quota on reservation", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var updatedCq kueue.ClusterQueue
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: cq.Name}, &updatedCq)).To(gomega.Succeed())
					updatedCq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("5")
					g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Finishing eviction of parent workload", func() {
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying workload migrates to reservation", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
					g.Expect(parentWl.Status.Admission).ToNot(gomega.BeNil())
					g.Expect(parentWl.Status.Admission.PodSetAssignments).ToNot(gomega.BeEmpty())
					g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorReservation.Name)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("ClusterQueue uses RetainFirstAdmission mode", func() {
		var cq *kueue.ClusterQueue
		var lq *kueue.LocalQueue
		var flavorReservation *kueue.ResourceFlavor
		var flavorSpot *kueue.ResourceFlavor

		ginkgo.BeforeEach(func() {
			flavorReservation = utiltestingapi.MakeResourceFlavor("reservation").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorReservation)

			flavorSpot = utiltestingapi.MakeResourceFlavor("spot").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorSpot)

			cq = utiltestingapi.MakeClusterQueue("cq-hold").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionRetainFirstAdmission).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorReservation.Name).Resource(corev1.ResourceCPU, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorSpot.Name).Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorSpot, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorReservation, true)
		})

		ginkgo.It("should not migrate to a preferred flavor when it becomes available", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-hold", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()

			ginkgo.By("Creating the parent workload", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying workload is admitted on spot", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
					g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorSpot.Name)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying reservation variant is deactivated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())

					variantReservation := getVariantByFlavor(list, parentWl.Name, flavorReservation.Name)
					g.Expect(variantReservation).ToNot(gomega.BeNil(), "Variant for reservation not found")
					g.Expect(ptr.Deref(variantReservation.Spec.Active, true)).To(gomega.BeFalse(), "Variant for reservation should be inactive")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Releasing quota on reservation", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var updatedCq kueue.ClusterQueue
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: cq.Name}, &updatedCq)).To(gomega.Succeed())
					updatedCq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("5")
					g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying workload does not migrate and reservation variant stays deactivated", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorSpot.Name)))

					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					variantReservation := getVariantByFlavor(list, parentWl.Name, flavorReservation.Name)
					g.Expect(variantReservation).ToNot(gomega.BeNil(), "Variant for reservation not found")
					g.Expect(ptr.Deref(variantReservation.Spec.Active, true)).To(gomega.BeFalse(), "Variant for reservation should remain inactive")
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("ClusterQueue has admission checks", func() {
		var cq *kueue.ClusterQueue
		var lq *kueue.LocalQueue
		var ac *kueue.AdmissionCheck
		var flavorReservation *kueue.ResourceFlavor
		var flavorProvReq *kueue.ResourceFlavor

		ginkgo.BeforeEach(func() {
			ac = utiltestingapi.MakeAdmissionCheck("ac").ControllerName("ac-controller").Obj()
			behavioral.MustCreate(ctx, k8sClient, ac)
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, ac, metav1.ConditionTrue)

			flavorReservation = utiltestingapi.MakeResourceFlavor("reservation").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorReservation)

			flavorProvReq = utiltestingapi.MakeResourceFlavor("provreq-flavor").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorProvReq)

			cq = utiltestingapi.MakeClusterQueue("cq-ac").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorReservation.Name).Resource(corev1.ResourceCPU, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorProvReq.Name).Resource(corev1.ResourceCPU, "5").Obj(),
				).
				AdmissionCheckStrategy(
					*utiltestingapi.MakeAdmissionCheckStrategyRule(kueue.AdmissionCheckReference(ac.Name), kueue.ResourceFlavorReference(flavorProvReq.Name)).Obj(),
				).Obj()
		})

		ginkgo.JustBeforeEach(func() {
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorProvReq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorReservation, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
		})

		ginkgo.When("the provisioning Variant has a creation delay", func() {
			ginkgo.BeforeEach(func() {
				cq.Spec.ConcurrentAdmissionPolicy.ExplicitVariants = []kueue.ConcurrentAdmissionExplicitVariant{
					{Name: "reservation", AllowedResourceFlavors: []kueue.ResourceFlavorReference{"reservation"}},
					{Name: "fallback", AllowedResourceFlavors: []kueue.ResourceFlavorReference{"provreq-flavor"}, CreateDelaySeconds: new(int32(2))},
				}
			})

			ginkgo.It("starts the fallback admission check only after the creation deadline", func() {
				parent := utiltestingapi.MakeWorkload("waiting", ns.Name).ParentVariant().
					Queue(kueue.LocalQueueName(lq.Name)).Request(corev1.ResourceCPU, "1").Obj()
				behavioral.MustCreate(ctx, k8sClient, parent)
				deadline := parent.CreationTimestamp.Add(2 * time.Second)
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					fallback := getVariantByFlavor(list, parent.Name, flavorProvReq.Name)
					g.Expect(fallback).NotTo(gomega.BeNil())
					g.Expect(fallback.CreationTimestamp.Time).To(gomega.BeTemporally(">=", deadline))
					g.Expect(workload.HasQuotaReservation(fallback)).To(gomega.BeTrue())
					g.Expect(fallback.Status.AdmissionChecks).To(gomega.ContainElement(gomega.BeComparableTo(
						kueue.AdmissionCheckState{Name: kueue.AdmissionCheckReference(ac.Name), State: kueue.CheckStatePending},
						ignoreVolatileCheckFields)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("releases stale variant quota and only admits the updated parent with sufficient quota", func() {
			parent := utiltestingapi.MakeWorkload("parent-stale-reservation", ns.Name).
				PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "100m").Obj()).
				Queue(kueue.LocalQueueName(lq.Name)).ParentVariant().Obj()
			var variant *kueue.Workload

			ginkgo.By("setting 200m quota and creating a Parent requesting 100m", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
					behavioral.SetFlavorResourceNominalQuota(cq, flavorProvReq.Name, corev1.ResourceCPU, "200m")
					g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.MustCreate(ctx, k8sClient, parent)
			})

			ginkgo.By("waiting for the old Variant to reserve 100m while its check is Pending", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					variant = getVariantByFlavor(list, parent.Name, flavorProvReq.Name)
					g.Expect(variant).NotTo(gomega.BeNil())
					g.Expect(workload.HasQuotaReservation(variant)).To(gomega.BeTrue())
					g.Expect(workload.IsAdmitted(variant)).To(gomega.BeFalse())
					g.Expect(variant.Status.AdmissionChecks).To(gomega.ContainElement(gomega.HaveField("State", kueue.CheckStatePending)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
			oldUID := variant.UID

			ginkgo.By("increasing the Parent request to 300m", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), parent)).To(gomega.Succeed())
					g.Expect(workload.HasQuotaReservation(parent)).To(gomega.BeFalse())
					parent.Spec.PodSets[0].Count = 3
					g.Expect(k8sClient.Update(ctx, parent)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("waiting for a new Variant and release of the old reservation", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variant), variant)).To(gomega.Succeed())
					g.Expect(variant.UID).NotTo(gomega.Equal(oldUID))
					g.Expect(variant.Spec.PodSets[0].Count).To(gomega.Equal(int32(3)))
					g.Expect(workload.HasQuotaReservation(variant)).To(gomega.BeFalse())
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
					for _, flavor := range cq.Status.FlavorsReservation {
						for _, usage := range flavor.Resources {
							g.Expect(usage.Total.IsZero()).To(gomega.BeTrue())
						}
					}
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that 200m cannot admit the new 300m request", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), parent)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parent)).To(gomega.BeFalse())
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variant), variant)).To(gomega.Succeed())
					g.Expect(workload.HasQuotaReservation(variant)).To(gomega.BeFalse())
				}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("providing 300m and waiting for a fresh admission check", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
					behavioral.SetFlavorResourceNominalQuota(cq, flavorProvReq.Name, corev1.ResourceCPU, "300m")
					g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variant), variant)).To(gomega.Succeed())
					g.Expect(workload.HasQuotaReservation(variant)).To(gomega.BeTrue())
					g.Expect(workload.IsAdmitted(variant)).To(gomega.BeFalse())
					g.Expect(variant.Status.AdmissionChecks).To(gomega.ContainElement(gomega.HaveField("State", kueue.CheckStatePending)))
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), parent)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parent)).To(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variant), variant)).To(gomega.Succeed())
					workloadpatching.SetAdmissionCheckState(&variant.Status.AdmissionChecks, kueue.AdmissionCheckState{
						Name:               kueue.AdmissionCheckReference(ac.Name),
						State:              kueue.CheckStateReady,
						LastTransitionTime: metav1.Now(),
						Message:            "Fresh check succeeded",
					}, behavioral.RealClock)
					g.Expect(k8sClient.Status().Update(ctx, variant)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking admission and accounting for all three Pods", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), parent)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parent)).To(gomega.BeTrue())
					g.Expect(parent.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
					assignment := parent.Status.Admission.PodSetAssignments[0]
					g.Expect(assignment.Count).To(gomega.HaveValue(gomega.Equal(int32(3))))
					g.Expect(assignment.ResourceUsage.Cpu().MilliValue()).To(gomega.Equal(int64(300)))
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
					g.Expect(cq.Status.FlavorsUsage).To(gomega.ContainElement(gomega.And(
						gomega.HaveField("Name", kueue.ResourceFlavorReference(flavorProvReq.Name)),
						gomega.HaveField("Resources", gomega.ContainElement(gomega.And(
							gomega.HaveField("Name", corev1.ResourceCPU),
							gomega.HaveField("Total", gomega.BeComparableTo(resource.MustParse("300m"))),
						))),
					)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should wait for variant admission checks before admitting parent workload", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-ac", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()

			ginkgo.By("Creating the parent workload", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			var variantProvReq *kueue.Workload
			ginkgo.By("Verifying variant has quota reservation on provreq-flavor", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())

					variantProvReq = getVariantByFlavor(list, parentWl.Name, flavorProvReq.Name)
					g.Expect(variantProvReq).ToNot(gomega.BeNil(), "Variant for provreq-flavor not found")
					g.Expect(workload.HasQuotaReservation(variantProvReq)).To(gomega.BeTrue())
					g.Expect(workload.IsAdmitted(variantProvReq)).To(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying parent workload is not admitted", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeFalse())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("Simulating Admission Check success on variant", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variantProvReq), variantProvReq)).To(gomega.Succeed())
					workloadpatching.SetAdmissionCheckState(&variantProvReq.Status.AdmissionChecks, kueue.AdmissionCheckState{
						Name:               kueue.AdmissionCheckReference(ac.Name),
						State:              kueue.CheckStateReady,
						LastTransitionTime: metav1.Now(),
						Message:            "Admission check succeeded",
						PodSetUpdates:      []kueue.PodSetUpdate{podSetUpdate("first")},
					}, behavioral.RealClock)
					g.Expect(k8sClient.Status().Update(ctx, variantProvReq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying variant is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variantProvReq), variantProvReq)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(variantProvReq)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying parent workload is admitted with the variant's admission checks", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
					g.Expect(parentWl.Status.AdmissionChecks).To(gomega.BeComparableTo([]kueue.AdmissionCheckState{{
						Name:          kueue.AdmissionCheckReference(ac.Name),
						State:         kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{podSetUpdate("first")},
					}}, ignoreVolatileCheckFields))
					g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference("provreq-flavor")))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should replace the parent's admission checks when the variant is admitted again", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-ac-readmit", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()
			acRef := kueue.AdmissionCheckReference(ac.Name)

			ginkgo.By("Creating the parent workload", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			var variantProvReq *kueue.Workload
			ginkgo.By("Waiting for the variant to reserve quota on provreq-flavor", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					variantProvReq = getVariantByFlavor(list, parentWl.Name, flavorProvReq.Name)
					g.Expect(variantProvReq).ToNot(gomega.BeNil(), "Variant for provreq-flavor not found")
					g.Expect(workload.HasQuotaReservation(variantProvReq)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the variant's admission check Ready with the first pod set updates", func() {
				setVariantAdmissionCheck(variantProvReq, acRef, kueue.CheckStateReady, podSetUpdate("first"))
			})

			ginkgo.By("Verifying the parent is admitted with the first pod set updates", func() {
				expectParentAdmissionCheck(parentWl, acRef, podSetUpdate("first"))
			})

			ginkgo.By("Setting the variant's admission check to Retry to evict it", func() {
				setVariantAdmissionCheck(variantProvReq, acRef, kueue.CheckStateRetry)
			})

			ginkgo.By("Finishing eviction of the parent workload", func() {
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Waiting for the variant to reserve quota again with a Pending admission check", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variantProvReq), variantProvReq)).To(gomega.Succeed())
					g.Expect(workload.HasQuotaReservation(variantProvReq)).To(gomega.BeTrue())
					g.Expect(workload.IsEvicted(variantProvReq)).To(gomega.BeFalse())
					g.Expect(variantProvReq.Status.AdmissionChecks).To(gomega.BeComparableTo([]kueue.AdmissionCheckState{{
						Name:  acRef,
						State: kueue.CheckStatePending,
					}}, ignoreVolatileCheckFields))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Setting the variant's admission check Ready with the second pod set updates", func() {
				setVariantAdmissionCheck(variantProvReq, acRef, kueue.CheckStateReady, podSetUpdate("second"))
			})

			ginkgo.By("Verifying the parent is admitted again with only the second pod set updates", func() {
				expectParentAdmissionCheck(parentWl, acRef, podSetUpdate("second"))
			})
		})
	})

	ginkgo.When("Variants require preemption to be admitted", func() {
		const (
			lowPriority  int32 = 0
			highPriority int32 = 100
		)

		var cq *kueue.ClusterQueue
		var lq *kueue.LocalQueue
		var flavorReservation *kueue.ResourceFlavor
		var flavorSpot *kueue.ResourceFlavor

		ginkgo.BeforeEach(func() {
			flavorReservation = utiltestingapi.MakeResourceFlavor("reservation").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorReservation)

			flavorSpot = utiltestingapi.MakeResourceFlavor("spot").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorSpot)

			// reservation is the most-preferred flavor (index 0). Each flavor holds
			// exactly 1 CPU, so a single low-priority workload fully occupies it and
			// any higher-priority variant must preempt to be admitted.
			cq = utiltestingapi.MakeClusterQueue("cq-preemption-gate").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionRetainFirstAdmission).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorReservation.Name).Resource(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorSpot.Name).Resource(corev1.ResourceCPU, "1").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorSpot, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorReservation, true)
		})

		ginkgo.It("should open the preemption gate for only the most-preferred variant at a time", func() {
			ginkgo.By("Occupying both flavors with low-priority workloads", func() {
				for i := range 2 {
					lowWl := utiltestingapi.MakeWorkload(fmt.Sprintf("low-%d", i), ns.Name).
						Queue(kueue.LocalQueueName(lq.Name)).
						Priority(lowPriority).
						Request(corev1.ResourceCPU, "1").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, lowWl)
					behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, lowWl)
				}
			})

			parentWl := utiltestingapi.MakeWorkload("parent-wl-preemption-gate", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Priority(highPriority).
				Request(corev1.ResourceCPU, "1").
				ParentVariant().
				Obj()

			ginkgo.By("Creating the high-priority parent workload", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying the preemption gate is opened for the reservation variant", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())

					variantReservation := getVariantByFlavor(list, parentWl.Name, flavorReservation.Name)
					g.Expect(variantReservation).ToNot(gomega.BeNil(), "Variant for reservation not found")
					g.Expect(workload.HasOpenPreemptionGate(variantReservation, controllerconstants.ConcurrentAdmissionPreemptionGate)).
						To(gomega.BeTrue(), "reservation variant should have an open preemption gate")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying the spot variant gate stays closed while reservation holds the open gate", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())

					variantSpot := getVariantByFlavor(list, parentWl.Name, flavorSpot.Name)
					g.Expect(variantSpot).ToNot(gomega.BeNil(), "Variant for spot not found")
					g.Expect(workload.HasOpenPreemptionGate(variantSpot, controllerconstants.ConcurrentAdmissionPreemptionGate)).
						To(gomega.BeFalse(), "spot variant gate must stay closed until the reservation variant's preemption timeout elapses")
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("Should react to changes in the ClusterQueue's resource flavors", func() {
		var cq *kueue.ClusterQueue
		var lq *kueue.LocalQueue
		var flavorReservation *kueue.ResourceFlavor
		var flavorSpot *kueue.ResourceFlavor
		var flavorOnDemand *kueue.ResourceFlavor

		ginkgo.BeforeEach(func() {
			flavorReservation = utiltestingapi.MakeResourceFlavor("reservation").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorReservation)

			flavorSpot = utiltestingapi.MakeResourceFlavor("spot").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorSpot)

			flavorOnDemand = utiltestingapi.MakeResourceFlavor("on-demand").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorOnDemand)

			// Zero quota keeps the parent pending so its variants stay in a stable state,
			// isolating the variant-creation reaction to a flavor change from scheduling.
			cq = utiltestingapi.MakeClusterQueue("cq-resourceflavors").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorReservation.Name).Resource(corev1.ResourceCPU, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorSpot.Name).Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorOnDemand, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorSpot, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorReservation, true)
		})

		ginkgo.It("creates a variant for a flavor added to the ClusterQueue", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-add", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()

			ginkgo.By("Creating the parent workload", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying the initial variants exist", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					g.Expect(getVariantByFlavor(list, parentWl.Name, flavorReservation.Name)).ToNot(gomega.BeNil())
					g.Expect(getVariantByFlavor(list, parentWl.Name, flavorSpot.Name)).ToNot(gomega.BeNil())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Adding the on-demand flavor to the ClusterQueue", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var updatedCq kueue.ClusterQueue
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: cq.Name}, &updatedCq)).To(gomega.Succeed())
					updatedCq.Spec.ResourceGroups[0].Flavors = append(updatedCq.Spec.ResourceGroups[0].Flavors,
						*utiltestingapi.MakeFlavorQuotas(flavorOnDemand.Name).Resource(corev1.ResourceCPU, "0").Obj())
					g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying a variant is created for the added flavor", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					g.Expect(getVariantByFlavor(list, parentWl.Name, flavorOnDemand.Name)).ToNot(gomega.BeNil(), "Variant for on-demand not found")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("Should evict the parent when the admitted variant's flavor is removed", func() {
		var cq *kueue.ClusterQueue
		var lq *kueue.LocalQueue
		var flavorReservation *kueue.ResourceFlavor
		var flavorSpot *kueue.ResourceFlavor

		ginkgo.BeforeEach(func() {
			flavorReservation = utiltestingapi.MakeResourceFlavor("reservation").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorReservation)

			flavorSpot = utiltestingapi.MakeResourceFlavor("spot").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorSpot)

			// Only reservation has quota, so only its variant can admit.
			// Giving spot quota, or a cohort it can borrow spot quota from, makes the
			// spot variant schedulable again: either variant can then be the ClusterQueue
			// head first, since the tie on priority and creation timestamp is broken by
			// UID, and admitting on spot would need a flavor migration that this spec
			// never completes.
			//
			// The removal step later releases quota on spot, which the final re-admission
			// assertion needs.
			cq = utiltestingapi.MakeClusterQueue("cq-evict").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorReservation.Name).Resource(corev1.ResourceCPU, "5").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorSpot.Name).Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorSpot, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorReservation, true)
		})

		ginkgo.It("re-admits the parent on a remaining flavor", func() {
			parentWl := utiltestingapi.MakeWorkload("parent-wl-evict", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Obj()

			ginkgo.By("Creating the parent workload", func() {
				behavioral.MustCreate(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying the parent is admitted on the reservation flavor", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
					g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorReservation.Name)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Removing the admitted reservation flavor and releasing quota on spot", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var updatedCq kueue.ClusterQueue
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: cq.Name}, &updatedCq)).To(gomega.Succeed())
					updatedCq.Spec.ResourceGroups[0].Flavors = []kueue.FlavorQuotas{
						*utiltestingapi.MakeFlavorQuotas(flavorSpot.Name).Resource(corev1.ResourceCPU, "5").Obj(),
					}
					g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying the admitted reservation variant is deleted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					g.Expect(getVariantByFlavor(list, parentWl.Name, flavorReservation.Name)).To(gomega.BeNil(), "Variant for reservation should be deleted")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Finishing eviction of the parent workload", func() {
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, parentWl)
			})

			ginkgo.By("Verifying the parent re-admits on the surviving spot flavor", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
					g.Expect(parentWl.Status.Admission).ToNot(gomega.BeNil())
					g.Expect(parentWl.Status.Admission.PodSetAssignments).ToNot(gomega.BeEmpty())
					g.Expect(parentWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(flavorSpot.Name)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("A workload carries the parent label under a ClusterQueue without ConcurrentAdmissionPolicy", func() {
		var cq *kueue.ClusterQueue
		var lq *kueue.LocalQueue
		var flavor *kueue.ResourceFlavor
		ginkgo.BeforeEach(func() {
			flavor = utiltestingapi.MakeResourceFlavor("on-demand").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavor)

			// No ConcurrentAdmissionPolicy: this ClusterQueue never had the
			// feature enabled. ConcurrentAdmissionPolicy is immutable once set
			// (webhook-enforced, see clusterqueue_webhook.go), so this is the
			// reachable path for a parent-labeled Workload to exist under a
			// policy-less ClusterQueue -- not editing an existing ClusterQueue
			// to remove the policy, which the webhook rejects.
			cq = utiltestingapi.MakeClusterQueue("cq-no-policy").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		})
		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
		})
		ginkgo.It("evicts the parent, delete the variant, releases quota, and removes the parent label", func() {
			var parentWl *kueue.Workload
			var variantWl *kueue.Workload

			ginkgo.By("Creating and admitting a parent-labeled workload on the policy-less ClusterQueue", func() {
				parentWl = utiltestingapi.MakeWorkload("parent-wl", ns.Name).
					Request(corev1.ResourceCPU, "1").
					Queue(kueue.LocalQueueName(lq.Name)).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, parentWl)

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Creating a variant owned by the parent", func() {
				// Request more than the ClusterQueue's total capacity (5 CPU) so
				// the variant is genuinely inadmissible for lack of quota, not
				// merely gated -- PreemptionGates alone don't block admission
				// once ConcurrentAdmission's own flavor-competition machinery
				// isn't running (it never runs for a policy-less ClusterQueue).
				variantWl = utiltestingapi.MakeWorkload("wl-variant", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					AllowedFlavors(kueue.ResourceFlavorReference(flavor.Name)).
					Request(corev1.ResourceCPU, "10").
					PreemptionGates(kueue.PreemptionGate{Name: controllerconstants.ConcurrentAdmissionPreemptionGate}).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parentWl.Name, string(parentWl.UID)).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, variantWl)
			})

			ginkgo.By("Labeling the admitted workload as a ConcurrentAdmission parent", func() {
				// Create the variant before labeling the parent: labeling triggers
				// an immediate reconcile, and if the variant doesn't exist yet at
				// that point, the reconciler sees zero variants and evicts the
				// parent outright instead of ever getting a chance to promote the
				// variant once it's admitted.
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					if parentWl.Labels == nil {
						parentWl.Labels = map[string]string{}
					}
					parentWl.Labels[controllerconstants.ConcurrentAdmissionParentLabelKey] = "true"
					g.Expect(k8sClient.Update(ctx, parentWl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying the parent is evicted and the variant is deactivated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					cond := apimeta.FindStatusCondition(parentWl.Status.Conditions, kueue.WorkloadEvicted)
					g.Expect(cond).ToNot(gomega.BeNil())
					g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionTrue))
					g.Expect(cond.Reason).To(gomega.Equal("ConcurrentAdmissionDisabled"))

					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variantWl), variantWl)).To(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Finishing eviction of the parent workload and verifying it re-admits", func() {
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, parentWl)

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying the parent label is removed", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
					_, hasLabel := parentWl.Labels[controllerconstants.ConcurrentAdmissionParentLabelKey]
					g.Expect(hasLabel).To(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("A pending workload moves to a LocalQueue with ConcurrentAdmission", func() {
		var plainCQ, caCQ *kueue.ClusterQueue
		var plainLQ, caLQ *kueue.LocalQueue
		var flavor *kueue.ResourceFlavor
		ginkgo.BeforeEach(func() {
			flavor = utiltestingapi.MakeResourceFlavor("on-demand").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavor)

			plainCQ = utiltestingapi.MakeClusterQueue("cq-plain").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			caCQ = utiltestingapi.MakeClusterQueue("cq-ca").
				ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, plainCQ, caCQ)

			plainLQ = utiltestingapi.MakeLocalQueue("lq-plain", ns.Name).ClusterQueue(plainCQ.Name).Obj()
			caLQ = utiltestingapi.MakeLocalQueue("lq-ca", ns.Name).ClusterQueue(caCQ.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, plainLQ, caLQ)
		})
		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, plainLQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, caLQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, plainCQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, caCQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
		})
		ginkgo.It("leaves its old LocalQueue and ClusterQueue and is not admitted by the old ClusterQueue", func() {
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Request(corev1.ResourceCPU, "1").
				Queue(kueue.LocalQueueName(plainLQ.Name)).
				Obj()

			ginkgo.By("Creating the workload pending in the LocalQueue without ConcurrentAdmission", func() {
				behavioral.MustCreate(ctx, k8sClient, wl)
				gomega.Eventually(func(g gomega.Gomega) {
					updatedLQ := &kueue.LocalQueue{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(plainLQ), updatedLQ)).To(gomega.Succeed())
					g.Expect(updatedLQ.Status.PendingWorkloads).To(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Moving the workload to the LocalQueue with ConcurrentAdmission", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					wl.Spec.QueueName = kueue.LocalQueueName(caLQ.Name)
					g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Waiting for the workload to become a parent with a variant", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					g.Expect(wl.Labels).To(gomega.HaveKeyWithValue(controllerconstants.ConcurrentAdmissionParentLabelKey, "true"))
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					g.Expect(getVariantByFlavor(list, wl.Name, flavor.Name)).ToNot(gomega.BeNil(), "Variant not found")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Verifying the old LocalQueue and ClusterQueue no longer count the workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					updatedLQ := &kueue.LocalQueue{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(plainLQ), updatedLQ)).To(gomega.Succeed())
					g.Expect(updatedLQ.Status.PendingWorkloads).To(gomega.Equal(int32(0)))
					updatedCQ := &kueue.ClusterQueue{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(plainCQ), updatedCQ)).To(gomega.Succeed())
					g.Expect(updatedCQ.Status.PendingWorkloads).To(gomega.Equal(int32(0)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectPendingWorkloadsMetric(plainCQ, 0, 0)
			})

			ginkgo.By("Verifying only the variant is pending in the new LocalQueue and ClusterQueue", func() {
				// The pending counts count each parent once, so a parent queued
				// next to its variant would make them 2.
				gomega.Eventually(func(g gomega.Gomega) {
					updatedLQ := &kueue.LocalQueue{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(caLQ), updatedLQ)).To(gomega.Succeed())
					g.Expect(updatedLQ.Status.PendingWorkloads).To(gomega.Equal(int32(1)))
					updatedCQ := &kueue.ClusterQueue{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(caCQ), updatedCQ)).To(gomega.Succeed())
					g.Expect(updatedCQ.Status.PendingWorkloads).To(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Consistently(func(g gomega.Gomega) {
					updatedLQ := &kueue.LocalQueue{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(caLQ), updatedLQ)).To(gomega.Succeed())
					g.Expect(updatedLQ.Status.PendingWorkloads).To(gomega.Equal(int32(1)))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("Giving the old ClusterQueue quota and verifying it does not admit the workload", func() {
				behavioral.UpdateClusterQueueResourceNominalQuota(ctx, k8sClient, plainCQ, corev1.ResourceCPU, "5")
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					g.Expect(wl.Status.Admission).To(gomega.BeNil())
				}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("ClusterQueue has explicit Variants that share a CPU flavor", func() {
		const (
			gpu        corev1.ResourceName           = "example.com/gpu"
			cpuFlavor  kueue.ResourceFlavorReference = "cpu-flavor"
			gpuAFlavor kueue.ResourceFlavorReference = "gpu-a"
			gpuBFlavor kueue.ResourceFlavorReference = "gpu-b"
			// The values of the allowed flavors annotation of the Variants.
			variantAFlavors = "gpu-a,cpu-flavor"
			variantBFlavors = "gpu-b,cpu-flavor"
		)
		gpuTaint := corev1.Taint{Key: "gpu", Value: "true", Effect: corev1.TaintEffectNoSchedule}
		gpuToleration := corev1.Toleration{Key: "gpu", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule}
		var cq *kueue.ClusterQueue
		var lq *kueue.LocalQueue
		var flavorCPU, flavorGPUA, flavorGPUB *kueue.ResourceFlavor
		var parentWl *kueue.Workload

		ginkgo.BeforeEach(func() {
			// Only the workers tolerate the taint of the GPU flavors, so the head can use only cpu-flavor.
			flavorCPU = utiltestingapi.MakeResourceFlavor(string(cpuFlavor)).Obj()
			flavorGPUA = utiltestingapi.MakeResourceFlavor(string(gpuAFlavor)).Taint(gpuTaint).Obj()
			flavorGPUB = utiltestingapi.MakeResourceFlavor(string(gpuBFlavor)).Taint(gpuTaint).Obj()
			behavioral.MustCreate(ctx, k8sClient, flavorCPU)
			behavioral.MustCreate(ctx, k8sClient, flavorGPUA)
			behavioral.MustCreate(ctx, k8sClient, flavorGPUB)

			// The ResourceGroup lists gpu-a before gpu-b, but the explicit Variants
			// rank b before a. gpu-b has no GPU quota at the start.
			cq = utiltestingapi.MakeClusterQueue("cq-explicit-variants").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorCPU.Name).Resource(corev1.ResourceCPU, "10").Resource(gpu, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorGPUA.Name).Resource(corev1.ResourceCPU, "10").Resource(gpu, "4").Obj(),
					*utiltestingapi.MakeFlavorQuotas(flavorGPUB.Name).Resource(corev1.ResourceCPU, "10").Resource(gpu, "0").Obj(),
				).
				ExplicitVariant("b", gpuBFlavor, cpuFlavor).
				ExplicitVariant("a", gpuAFlavor, cpuFlavor).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			parentWl = utiltestingapi.MakeWorkload("parent-head-workers", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				PodSets(
					*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("workers", 2).Request(corev1.ResourceCPU, "1").Request(gpu, "1").Toleration(gpuToleration).Obj(),
				).
				Obj()
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorGPUB, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorGPUA, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavorCPU, true)
		})

		updateCQ := func(update func(*kueue.ClusterQueue)) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), &updatedCq)).To(gomega.Succeed())
				update(&updatedCq)
				g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}
		setQuota := func(flavor kueue.ResourceFlavorReference, resourceName corev1.ResourceName, value string) {
			ginkgo.GinkgoHelper()
			updateCQ(func(c *kueue.ClusterQueue) {
				behavioral.SetFlavorResourceNominalQuota(c, string(flavor), resourceName, value)
			})
		}

		getVariant := func(g gomega.Gomega, parentName, allowedFlavors string) *kueue.Workload {
			list := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
			variant := getVariantByFlavor(list, parentName, allowedFlavors)
			g.Expect(variant).NotTo(gomega.BeNil(), "Variant with flavors %s", allowedFlavors)
			return variant
		}

		expectParentAdmitted := func(workersFlavor kueue.ResourceFlavorReference) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentWl), parentWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(parentWl)).To(gomega.BeTrue())
				g.Expect(workload.IsEvicted(parentWl)).To(gomega.BeFalse())
				gotFlavors := make(map[kueue.PodSetReference]map[corev1.ResourceName]kueue.ResourceFlavorReference)
				for _, psa := range parentWl.Status.Admission.PodSetAssignments {
					gotFlavors[psa.Name] = psa.Flavors
				}
				g.Expect(gotFlavors).To(gomega.Equal(map[kueue.PodSetReference]map[corev1.ResourceName]kueue.ResourceFlavorReference{
					"head":    {corev1.ResourceCPU: cpuFlavor},
					"workers": {corev1.ResourceCPU: workersFlavor, gpu: workersFlavor},
				}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		// With 1 CPU on cpu-flavor, the head of Variant b needs the CPU that Variant a holds.
		// The migration frees it, so the scheduler evicts Variant a and does not preempt it.
		ginkgo.DescribeTable("admits the head on cpu-flavor and migrates the workers to the GPU flavor of a better Variant",
			func(cpuQuota string) {
				setQuota(cpuFlavor, corev1.ResourceCPU, cpuQuota)
				behavioral.MustCreate(ctx, k8sClient, parentWl)

				ginkgo.By("Verifying that Kueue creates only the two explicit Variants")
				gomega.Eventually(func(g gomega.Gomega) {
					list := &kueue.WorkloadList{}
					g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
					g.Expect(list.Items).To(gomega.HaveLen(3), "the parent and two Variants")
					getVariant(g, parentWl.Name, variantBFlavors)
					getVariant(g, parentWl.Name, variantAFlavors)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("Verifying that the parent is admitted with the workers on gpu-a")
				expectParentAdmitted(gpuAFlavor)

				ginkgo.By("Giving GPU quota to gpu-b and verifying that the scheduler evicts Variant a for the migration")
				setQuota(gpuBFlavor, gpu, "4")
				gomega.Eventually(func(g gomega.Gomega) {
					evicted := apimeta.FindStatusCondition(getVariant(g, parentWl.Name, variantAFlavors).Status.Conditions, kueue.WorkloadEvicted)
					g.Expect(evicted).NotTo(gomega.BeNil())
					g.Expect(evicted.Reason).To(gomega.Equal(kueue.WorkloadEvictedByFlavorMigration))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("Verifying that the parent migrates with the workers on gpu-b")
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, parentWl)
				expectParentAdmitted(gpuBFlavor)
			},
			ginkgo.Entry("cpu-flavor has quota for both heads", "10"),
			ginkgo.Entry("cpu-flavor has quota for only one head", "1"),
		)

		ginkgo.It("does not migrate a CPU-only workload to a Variant with the same flavors", func() {
			cpuOnlyWl := utiltestingapi.MakeWorkload("cpu-only", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Request(corev1.ResourceCPU, "1").
				Obj()

			ginkgo.By("Removing the CPU quota of cpu-flavor, so that the scheduler admits no Variant")
			setQuota(cpuFlavor, corev1.ResourceCPU, "0")

			var variantA *kueue.Workload
			ginkgo.By("Creating the CPU-only workload and waiting for its two Variants")
			behavioral.MustCreate(ctx, k8sClient, cpuOnlyWl)
			gomega.Eventually(func(g gomega.Gomega) {
				getVariant(g, cpuOnlyWl.Name, variantBFlavors)
				variantA = getVariant(g, cpuOnlyWl.Name, variantAFlavors)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// Both Variants put the workload on cpu-flavor. The test admits Variant a first,
			// because the order of a race between the Variants is not fixed.
			ginkgo.By("Reserving quota on cpu-flavor for Variant a")
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(variantA),
				utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, cpuFlavor, "1").Obj()).
					Obj())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cpuOnlyWl), cpuOnlyWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(cpuOnlyWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Giving cpu-flavor quota for one CPU and verifying that the scheduler keeps Variant b pending")
			setQuota(cpuFlavor, corev1.ResourceCPU, "1")
			gomega.Eventually(func(g gomega.Gomega) {
				quotaReserved := apimeta.FindStatusCondition(getVariant(g, cpuOnlyWl.Name, variantBFlavors).Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(quotaReserved).NotTo(gomega.BeNil())
				g.Expect(quotaReserved.Message).To(gomega.Equal("The admitted Variant already uses the same flavors"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying that the scheduler does not evict Variant a")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variantA), variantA)).To(gomega.Succeed())
				g.Expect(apimeta.FindStatusCondition(variantA.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeNil())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cpuOnlyWl), cpuOnlyWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(cpuOnlyWl)).To(gomega.BeTrue())
				g.Expect(workload.IsEvicted(cpuOnlyWl)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("migrates without preempting a lower priority workload that uses the rest of the shared flavor", func() {
			lowWl := utiltestingapi.MakeWorkload("low-cpu-only", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				ParentVariant().
				Priority(0).
				Request(corev1.ResourceCPU, "1").
				Obj()
			parentWl.Spec.Priority = new(int32(100))
			// Each Variant of the low priority workload puts it on cpu-flavor. Thus, it stays
			// on the Variant that the scheduler admits first.
			expectLowWlNotPreempted := func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowWl), lowWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(lowWl)).To(gomega.BeTrue())
				g.Expect(workload.IsEvicted(lowWl)).To(gomega.BeFalse())
				list := &kueue.WorkloadList{}
				g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				for i := range list.Items {
					if metav1.IsControlledBy(&list.Items[i], lowWl) {
						g.Expect(apimeta.FindStatusCondition(list.Items[i].Status.Conditions, kueue.WorkloadPreempted)).To(gomega.BeNil(), "Variant %s", list.Items[i].Name)
					}
				}
			}

			ginkgo.By("Limiting cpu-flavor to two CPUs and allowing preemption of lower priority workloads")
			updateCQ(func(c *kueue.ClusterQueue) {
				behavioral.SetFlavorResourceNominalQuota(c, string(cpuFlavor), corev1.ResourceCPU, "2")
				c.Spec.Preemption = &kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}
			})

			ginkgo.By("Creating the low priority workload and waiting for its admission on cpu-flavor")
			behavioral.MustCreate(ctx, k8sClient, lowWl)
			gomega.Eventually(expectLowWlNotPreempted, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating the parent workload and verifying that it uses the last CPU of cpu-flavor")
			behavioral.MustCreate(ctx, k8sClient, parentWl)
			expectParentAdmitted(gpuAFlavor)

			// The eviction of Variant a frees the CPU that the head of Variant b needs.
			ginkgo.By("Giving GPU quota to gpu-b and verifying that the low priority workload is not preempted")
			setQuota(gpuBFlavor, gpu, "4")
			gomega.Consistently(expectLowWlNotPreempted, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Verifying that the parent migrates with the workers on gpu-b and the low priority workload stays admitted")
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, parentWl)
			expectParentAdmitted(gpuBFlavor)
			expectLowWlNotPreempted(gomega.Default)
		})
	})
})

func getVariantByFlavor(list *kueue.WorkloadList, parentName string, flavor string) *kueue.Workload {
	for i := range list.Items {
		item := &list.Items[i]
		if item.Name == parentName {
			continue
		}
		for _, owner := range item.OwnerReferences {
			if owner.Name == parentName {
				ann := item.GetAnnotations()
				if ann != nil && ann[controllerconstants.WorkloadAllowedResourceFlavorAnnotation] == flavor {
					return item
				}
			}
		}
	}
	return nil
}

// ignoreVolatileCheckFields ignores the admission check fields which depend on timing and on
// how often the check was retried.
var ignoreVolatileCheckFields = cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime", "Message", "RetryCount")

// podSetUpdate returns a pod set update for the default pod set whose label,
// annotation and node selector carry the given value.
func podSetUpdate(value string) kueue.PodSetUpdate {
	return kueue.PodSetUpdate{
		Name:         kueue.DefaultPodSetName,
		Labels:       map[string]string{"update-label": value},
		Annotations:  map[string]string{"update-annotation": value},
		NodeSelector: map[string]string{"update-selector": value},
	}
}

func setVariantAdmissionCheck(variant *kueue.Workload, check kueue.AdmissionCheckReference, state kueue.CheckState, updates ...kueue.PodSetUpdate) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(variant), variant)).To(gomega.Succeed())
		workloadpatching.SetAdmissionCheckState(&variant.Status.AdmissionChecks, kueue.AdmissionCheckState{
			Name:          check,
			State:         state,
			Message:       fmt.Sprintf("Admission check is %s", state),
			PodSetUpdates: updates,
		}, behavioral.RealClock)
		g.Expect(k8sClient.Status().Update(ctx, variant)).To(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

func expectParentAdmissionCheck(parent *kueue.Workload, check kueue.AdmissionCheckReference, update kueue.PodSetUpdate) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), parent)).To(gomega.Succeed())
		g.Expect(workload.IsAdmitted(parent)).To(gomega.BeTrue())
		g.Expect(parent.Status.AdmissionChecks).To(gomega.BeComparableTo([]kueue.AdmissionCheckState{{
			Name:          check,
			State:         kueue.CheckStateReady,
			PodSetUpdates: []kueue.PodSetUpdate{update},
		}}, ignoreVolatileCheckFields))
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}
