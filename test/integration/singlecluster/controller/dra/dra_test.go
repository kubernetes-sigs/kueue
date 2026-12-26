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

package dra

import (
	"context"
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("DRA Integration", func() {
	ginkgo.BeforeEach(func() {
		ctx = context.Background()
	})

	ginkgo.When("DRA is configured via ConfigMap", func() {
		var (
			ns                *corev1.Namespace
			resourceFlavor    *kueue.ResourceFlavor
			clusterQueue      *kueue.ClusterQueue
			localQueue        *kueue.LocalQueue
			deviceClass       *resourcev1.DeviceClass
			resourceSlices    []*resourcev1.ResourceSlice
			extraClusterQueue *kueue.ClusterQueue
			admissionCheck    *kueue.AdmissionCheck
		)
		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(nil))

			resourceSlices = nil
			extraClusterQueue = nil
			admissionCheck = nil
			ns = utiltesting.MakeNamespaceWithGenerateName("dra-")
			gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

			deviceClass = testingdra.MakeDeviceClass("foo.example.com").Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			resourceFlavor = utiltestingapi.MakeResourceFlavor("").GeneratedName("rf-").Obj()
			gomega.Expect(k8sClient.Create(ctx, resourceFlavor)).To(gomega.Succeed())

			clusterQueue = utiltestingapi.MakeClusterQueue("").GeneratedName("test-cq-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource("foo", "10").
						Obj(),
				).Obj()
			gomega.Expect(k8sClient.Create(ctx, clusterQueue)).To(gomega.Succeed())
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)
			localQueue = utiltestingapi.MakeLocalQueue("test-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			gomega.Expect(k8sClient.Create(ctx, localQueue)).To(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			for _, slice := range resourceSlices {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, slice, true)
			}
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, extraClusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, admissionCheck, true)
		})

		ginkgo.It("Should reject workload with DRA resource claims with inadmissible condition", framework.SlowSpec, func() {
			ginkgo.By("Creating a ResourceClaim")
			rc := utiltesting.MakeResourceClaim("test-rc", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rc)).To(gomega.Succeed())

			ginkgo.By("Creating a workload with DRA resource claim")
			wl := utiltestingapi.MakeWorkload("test-wl", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{Name: "device", ResourceClaimName: new("test-rc")},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is marked as inadmissible")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())

				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonMisconfigured),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should persist Requeued=True when previously inadmissible DRA workload resources are resolved", framework.SlowSpec, func() {
			ginkgo.By("Creating a workload referencing a non-existent ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-inadmissible-recovery", ns.Name).
				Queue("test-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "missing-template").
						Obj(),
				).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is marked as inadmissible with Requeued=False")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(managerClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadRequeued),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadDRAResourcesUnresolved),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating the missing ResourceClaimTemplate to resolve the inadmissible state")
			rct := utiltesting.MakeResourceClaimTemplate("missing-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Verifying workload transitions to Requeued=True with DRAResourcesResolved")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadRequeued),
					gomega.HaveField("Status", metav1.ConditionTrue),
					gomega.HaveField("Reason", kueue.WorkloadDRAResourcesResolved),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying workload is eventually admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl)
		})

		ginkgo.It("Should handle workload with insufficient DRA quota", func() {
			ginkgo.By("Creating a ResourceClaim that exceeds quota")
			rc := utiltesting.MakeResourceClaim("test-rc-large", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 15).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rc)).To(gomega.Succeed())

			ginkgo.By("Creating a workload with large DRA resource claim")
			wl := utiltestingapi.MakeWorkload("test-wl-large", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{Name: "device", ResourceClaimName: new("test-rc-large")},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload remains pending")
			updatedWl := &kueue.Workload{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(updatedWl)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("Should handle multiple workloads sharing DRA quota", func() {
			ginkgo.By("Creating ResourceClaimTemplates")
			rct1 := utiltesting.MakeResourceClaimTemplate("quota-template-1", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 4).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct1)).To(gomega.Succeed())

			rct2 := utiltesting.MakeResourceClaimTemplate("quota-template-2", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 4).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct2)).To(gomega.Succeed())

			ginkgo.By("Creating first workload")
			wl1 := utiltestingapi.MakeWorkload("test-wl-1", ns.Name).
				Queue("test-lq").
				Obj()
			wl1.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("quota-template-1"),
				},
			}
			wl1.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl1)).To(gomega.Succeed())

			ginkgo.By("Creating second workload")
			wl2 := utiltestingapi.MakeWorkload("test-wl-2", ns.Name).
				Queue("test-lq").
				Obj()
			wl2.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("quota-template-2"),
				},
			}
			wl2.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl2)).To(gomega.Succeed())

			ginkgo.By("Verifying both workloads are admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl1, updatedWl2 kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &updatedWl1)).To(gomega.Succeed())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl2)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl1)).To(gomega.BeTrue())
				g.Expect(workload.HasQuotaReservation(&updatedWl2)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying total DRA usage doesn't exceed quota")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl1, updatedWl2 kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &updatedWl1)).To(gomega.Succeed())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl2)).To(gomega.Succeed())

				totalUsage := int64(0)
				if updatedWl1.Status.Admission != nil && len(updatedWl1.Status.Admission.PodSetAssignments) > 0 {
					if usage, ok := updatedWl1.Status.Admission.PodSetAssignments[0].ResourceUsage["foo"]; ok {
						totalUsage += usage.Value()
					}
				}
				if updatedWl2.Status.Admission != nil && len(updatedWl2.Status.Admission.PodSetAssignments) > 0 {
					if usage, ok := updatedWl2.Status.Admission.PodSetAssignments[0].ResourceUsage["foo"]; ok {
						totalUsage += usage.Value()
					}
				}
				g.Expect(totalUsage).To(gomega.Equal(int64(8)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit workload with DRA resource claim templates", func() {
			ginkgo.By("Creating a ResourceClaimTemplate")
			rct := utiltesting.MakeResourceClaimTemplate("device-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload that references the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-template", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("device-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is admitted with ResourceClaimTemplate")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("foo")))
				g.Expect(assignment.ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("restores reserved devices from unchanged templates and skips replacements", func() {
			rct := utiltesting.MakeResourceClaimTemplate("restart-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(time.Now().Truncate(time.Second)).To(gomega.BeTemporally(">", rct.CreationTimestamp.Time))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			wl := utiltestingapi.MakeWorkload("restart-workload", ns.Name).Queue("test-lq").Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{Name: "device", ResourceClaimTemplateName: new("restart-template")},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{{Name: "device"}}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl)
			behavioral.ExpectCQDRADevicesReservedMetric(clusterQueue, "foo.example.com", resourceFlavor.Name, 2)
			var pods corev1.PodList
			gomega.Expect(k8sClient.List(ctx, &pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
			gomega.Expect(pods.Items).To(gomega.BeEmpty())

			fwk.StopManager(ctx)
			metrics.ClusterQueueDRADevicesReserved.Reset()
			fwk.StartManager(ctx, cfg, managerSetup(nil))
			behavioral.ExpectCQDRADevicesReservedMetric(clusterQueue, "foo.example.com", resourceFlavor.Name, 2)

			fwk.StopManager(ctx)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rct, true)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(time.Now().Truncate(time.Second)).To(gomega.BeTemporally(">", wl.CreationTimestamp.Time))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// The replacement fits the recorded reservation; only the template history makes it ineligible.
			replacement := utiltesting.MakeResourceClaimTemplate("restart-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 1).Obj()
			gomega.Expect(k8sClient.Create(ctx, replacement)).To(gomega.Succeed())
			gomega.Expect(replacement.UID).NotTo(gomega.Equal(rct.UID))
			gomega.Expect(replacement.CreationTimestamp.Time).To(gomega.BeTemporally(">", wl.CreationTimestamp.Time))
			metrics.ClusterQueueDRADevicesReserved.Reset()
			metrics.ReservingActiveWorkloads.Reset()
			fwk.StartManager(ctx, cfg, managerSetup(nil))
			behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueDRADevicesReserved, map[string]string{
					"cluster_queue": clusterQueue.Name, "device_class": "foo.example.com", "flavor": resourceFlavor.Name,
				})).To(gomega.BeEmpty())
			}, time.Second, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should report DRA device reserved and pending metrics for ClusterQueue", func() {
			ginkgo.By("Creating a ResourceClaimTemplate requesting 2 devices")
			rct := utiltesting.MakeResourceClaimTemplate("metrics-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload that references the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("metrics-wl-admitted", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("metrics-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is admitted and reserved metric is updated")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl)
			behavioral.ExpectCQDRADevicesReservedMetric(clusterQueue, "foo.example.com", resourceFlavor.Name, 2)
			behavioral.ExpectCQDRADevicesPendingMetric(clusterQueue, "foo.example.com", gomega.Equal(0.0))

			ginkgo.By("Creating a second workload requesting 10 devices (exceeds remaining quota of 8)")
			rctLarge := utiltesting.MakeResourceClaimTemplate("metrics-template-large", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 10).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rctLarge)).To(gomega.Succeed())

			wlPending := utiltestingapi.MakeWorkload("metrics-wl-pending", ns.Name).
				Queue("test-lq").
				Obj()
			wlPending.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template-large",
					ResourceClaimTemplateName: new("metrics-template-large"),
				},
			}
			wlPending.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template-large"},
			}
			gomega.Expect(k8sClient.Create(ctx, wlPending)).To(gomega.Succeed())

			ginkgo.By("Verifying second workload is pending and pending metric is updated")
			behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
			behavioral.ExpectCQDRADevicesPendingMetric(clusterQueue, "foo.example.com", gomega.Equal(10.0))
			behavioral.ExpectCQDRADevicesReservedMetric(clusterQueue, "foo.example.com", resourceFlavor.Name, 2)

			ginkgo.By("Finishing the first workload frees quota for the pending workload")
			integration.FinishWorkloads(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wlPending)
			behavioral.ExpectCQDRADevicesPendingMetric(clusterQueue, "foo.example.com", gomega.Equal(0.0))
			behavioral.ExpectCQDRADevicesReservedMetric(clusterQueue, "foo.example.com", resourceFlavor.Name, 10)

			ginkgo.By("Finishing the second workload clears the reserved count")
			integration.FinishWorkloads(ctx, k8sClient, wlPending)
			behavioral.ExpectCQDRADevicesReservedMetric(clusterQueue, "foo.example.com", resourceFlavor.Name, 0)

			ginkgo.By("Replacing the flavor without deleting the ClusterQueue")
			replacement := utiltestingapi.MakeResourceFlavor("metrics-replacement-flavor").Obj()
			gomega.Expect(k8sClient.Create(ctx, replacement)).To(gomega.Succeed())
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, replacement, true) })
			gomega.Eventually(func(g gomega.Gomega) {
				var latest kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), &latest)).To(gomega.Succeed())
				latest.Spec.ResourceGroups[0].Flavors[0].Name = kueue.ResourceFlavorReference(replacement.Name)
				g.Expect(k8sClient.Update(ctx, &latest)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectNoCQDRADevicesReservedMetric(clusterQueue, "foo.example.com", resourceFlavor.Name)
			behavioral.ExpectCQDRADevicesPendingMetric(clusterQueue, "foo.example.com", gomega.Equal(0.0))
		})

		ginkgo.It("Should re-admit ResourceClaimTemplate workload with DRA resources after PodsReady backoff", framework.SlowSpec, func() {
			ginkgo.By("Restarting the controller with WaitForPodsReady enabled")
			fwk.StopManager(ctx)
			fwk.StartManager(ctx, cfg, managerSetup(func(c *config.Configuration) {
				c.WaitForPodsReady = &config.WaitForPodsReady{
					BlockAdmission: new(true),
					Timeout:        metav1.Duration{Duration: behavioral.TinyTimeout},
					RequeuingStrategy: &config.RequeuingStrategy{
						Timestamp:          new(config.EvictionTimestamp),
						BackoffBaseSeconds: new(int32(1)),
						BackoffMaxSeconds:  new(int32(config.DefaultRequeuingBackoffMaxSeconds)),
					},
				}
			}))

			ginkgo.By("Creating a ResourceClaimTemplate")
			rct := utiltesting.MakeResourceClaimTemplate("backoff-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload that references the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-backoff", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("backoff-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is admitted with DRA resources")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl)
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("foo")))
				g.Expect(assignment.ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Waiting for PodsReady timeout eviction and finishing backoff")
			behavioral.AwaitWorkloadEvictionByPodsReadyTimeout(ctx, k8sClient, client.ObjectKeyFromObject(wl), behavioral.TinyTimeout)
			integration.SetRequeuedConditionWithPodsReadyTimeout(ctx, k8sClient, client.ObjectKeyFromObject(wl))
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload is re-admitted with DRA resources after backoff")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl)
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("foo")))
				g.Expect(assignment.ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should handle multiple workloads with ResourceClaimTemplates", func() {
			ginkgo.By("Creating ResourceClaimTemplates")
			rct1 := utiltesting.MakeResourceClaimTemplate("device-template-1", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 3).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct1)).To(gomega.Succeed())

			rct2 := utiltesting.MakeResourceClaimTemplate("device-template-2", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 3).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct2)).To(gomega.Succeed())

			ginkgo.By("Creating first workload with ResourceClaimTemplate")
			wl1 := utiltestingapi.MakeWorkload("test-wl-template-1", ns.Name).
				Queue("test-lq").
				Obj()
			wl1.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("device-template-1"),
				},
			}
			wl1.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl1)).To(gomega.Succeed())

			ginkgo.By("Creating second workload with ResourceClaimTemplate")
			wl2 := utiltestingapi.MakeWorkload("test-wl-template-2", ns.Name).
				Queue("test-lq").
				Obj()
			wl2.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("device-template-2"),
				},
			}
			wl2.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl2)).To(gomega.Succeed())

			ginkgo.By("Verifying both workloads are admitted with ResourceClaimTemplates")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl1, updatedWl2 kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &updatedWl1)).To(gomega.Succeed())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl2)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl1)).To(gomega.BeTrue())
				g.Expect(workload.HasQuotaReservation(&updatedWl2)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying total DRA usage from ResourceClaimTemplates")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl1, updatedWl2 kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &updatedWl1)).To(gomega.Succeed())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl2)).To(gomega.Succeed())

				totalUsage := int64(0)
				if updatedWl1.Status.Admission != nil && len(updatedWl1.Status.Admission.PodSetAssignments) > 0 {
					if usage, ok := updatedWl1.Status.Admission.PodSetAssignments[0].ResourceUsage["foo"]; ok {
						totalUsage += usage.Value()
					}
				}
				if updatedWl2.Status.Admission != nil && len(updatedWl2.Status.Admission.PodSetAssignments) > 0 {
					if usage, ok := updatedWl2.Status.Admission.PodSetAssignments[0].ResourceUsage["foo"]; ok {
						totalUsage += usage.Value()
					}
				}
				g.Expect(totalUsage).To(gomega.Equal(int64(6)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should handle ResourceClaimTemplate with insufficient quota", func() {
			ginkgo.By("Creating a ResourceClaimTemplate that exceeds quota")
			rct := utiltesting.MakeResourceClaimTemplate("device-template-large", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 12).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload that references the large ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-template-large", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("device-template-large"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload with ResourceClaimTemplate remains pending due to quota")
			updatedWl := &kueue.Workload{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(updatedWl)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit a pending workload once its ResourceClaimTemplate is recreated with a count that fits", func() {
			ginkgo.By("Creating a ResourceClaimTemplate that exceeds quota")
			rct := utiltesting.MakeResourceClaimTemplate("device-template-recreated", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 12).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload that references the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-template-recreated", ns.Name).
				Queue("test-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "device-template-recreated").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload is evaluated with 12 devices")
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, client.ObjectKeyFromObject(wl),
				metav1.Condition{
					Type:   kueue.WorkloadQuotaReserved,
					Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
					Message: fmt.Sprintf(
						"couldn't assign flavors to pod set main: insufficient quota for foo in flavor %s, previously considered podsets requests (0) + current podset request (12) > maximum capacity (10)",
						resourceFlavor.Name,
					),
				},
			)

			ginkgo.By("Recreating the ResourceClaimTemplate with a count that fits the quota")
			behavioral.ExpectObjectToBeDeleted(ctx, managerClient, rct, true)
			rct = utiltesting.MakeResourceClaimTemplate("device-template-recreated", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Verifying workload is admitted with the new count")
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl,
				utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("foo", kueue.ResourceFlavorReference(resourceFlavor.Name), "2").
						Obj()).
					Obj(),
			)
		})

		ginkgo.It("Should evaluate a pending workload with the new count once its ResourceClaimTemplate is recreated with a larger one", func() {
			ginkgo.By("Admitting a workload that leaves 1 device of quota free")
			blockerRCT := utiltesting.MakeResourceClaimTemplate("device-template-blocker", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 9).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, blockerRCT)
			blocker := utiltestingapi.MakeWorkload("test-wl-blocker", ns.Name).
				Queue("test-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "device-template-blocker").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, blocker)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, blocker)

			ginkgo.By("Creating a workload whose ResourceClaimTemplate asks for 2 devices")
			rct := utiltesting.MakeResourceClaimTemplate("device-template-grown", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)
			wl := utiltestingapi.MakeWorkload("test-wl-template-grown", ns.Name).
				Queue("test-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "device-template-grown").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload waits for 1 more device")
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, client.ObjectKeyFromObject(wl),
				metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
					Message: fmt.Sprintf("couldn't assign flavors to pod set main: insufficient unused quota for foo in flavor %s, 1 more needed", resourceFlavor.Name),
				},
			)

			ginkgo.By("Recreating the ResourceClaimTemplate with 12 devices")
			behavioral.ExpectObjectToBeDeleted(ctx, managerClient, rct, true)
			rct = utiltesting.MakeResourceClaimTemplate("device-template-grown", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 12).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Verifying workload is evaluated with 12 devices")
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, client.ObjectKeyFromObject(wl),
				metav1.Condition{
					Type:   kueue.WorkloadQuotaReserved,
					Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
					Message: fmt.Sprintf(
						"couldn't assign flavors to pod set main: insufficient quota for foo in flavor %s, previously considered podsets requests (0) + current podset request (12) > maximum capacity (10)",
						resourceFlavor.Name,
					),
				},
			)
		})

		ginkgo.It("Should handle unmapped device classes with proper error", framework.SlowSpec, func() {
			ginkgo.By("Creating the unmapped DeviceClass")
			unmappedDeviceClass := testingdra.MakeDeviceClass("unmapped.example.com").Obj()
			behavioral.MustCreate(ctx, k8sClient, unmappedDeviceClass)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, unmappedDeviceClass, true)
			})

			ginkgo.By("Creating a ResourceClaimTemplate with unmapped device class")
			rct := utiltesting.MakeResourceClaimTemplate("unmapped-template", ns.Name).
				DeviceRequest("device-request", "unmapped.example.com", 2).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload with unmapped device class")
			wl := utiltestingapi.MakeWorkload("test-wl-unmapped", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("unmapped-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is marked as inadmissible")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())

				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.And(
						gomega.ContainSubstring("DeviceClass"),
						gomega.ContainSubstring("is not mapped"),
					)),
				)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Restarting the controller with new config mapping the device class")
			fwk.StopManager(ctx)
			fwk.StartManager(ctx, cfg, managerSetup(func(c *config.Configuration) {
				for i, mapping := range c.Resources.DeviceClassMappings {
					if mapping.Name == "foo" {
						c.Resources.DeviceClassMappings[i].DeviceClassNames = append(mapping.DeviceClassNames, "unmapped.example.com")
						break
					}
				}
			}))

			ginkgo.By("Verifying workload is admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("foo")))
				g.Expect(assignment.ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit a workload once the DeviceClass it names is created", func() {
			ginkgo.By("Deleting the DeviceClass")
			behavioral.ExpectObjectToBeDeleted(ctx, managerClient, deviceClass, true)

			ginkgo.By("Creating a ResourceClaimTemplate that names the missing DeviceClass")
			rct := utiltesting.MakeResourceClaimTemplate("missing-class-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload that references the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-missing-class", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("missing-class-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload is not admitted while the DeviceClass is missing")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.ContainSubstring("DeviceClass does not exist")),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating the DeviceClass")
			deviceClass = testingdra.MakeDeviceClass("foo.example.com").Obj()
			behavioral.MustCreate(ctx, k8sClient, deviceClass)

			ginkgo.By("Verifying workload is admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should hold back a pending workload once the DeviceClass it names is deleted", func() {
			ginkgo.By("Creating a ResourceClaimTemplate that exceeds quota")
			rct := utiltesting.MakeResourceClaimTemplate("deleted-class-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 12).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload that references the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-deleted-class", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("deleted-class-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload waits for quota")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Message", gomega.ContainSubstring("couldn't assign flavors")),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Deleting the DeviceClass")
			behavioral.ExpectObjectToBeDeleted(ctx, managerClient, deviceClass, true)

			ginkgo.By("Verifying workload is held back because the DeviceClass is missing")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.ContainSubstring("DeviceClass does not exist")),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Making quota available")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), &updatedCq)).To(gomega.Succeed())
				updatedCq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("20")
				g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying workload stays unreserved")
			gomega.Consistently(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Re-creating the DeviceClass")
			deviceClass = testingdra.MakeDeviceClass("foo.example.com").Obj()
			behavioral.MustCreate(ctx, k8sClient, deviceClass)

			ginkgo.By("Verifying workload is admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("12")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should not admit a queued workload once its ResourceClaimTemplate is deleted", func() {
			ginkgo.By("Creating a ResourceClaimTemplate that exceeds quota")
			rct := utiltesting.MakeResourceClaimTemplate("deleted-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 12).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload that references the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-deleted-template", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("deleted-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload waits for quota")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Message", gomega.ContainSubstring("couldn't assign flavors")),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Deleting the ResourceClaimTemplate")
			behavioral.ExpectObjectToBeDeleted(ctx, managerClient, rct, true)

			ginkgo.By("Updating the workload so that it is reconciled")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				metav1.SetMetaDataLabel(&updatedWl.ObjectMeta, "example.com/touched", "true")
				g.Expect(k8sClient.Update(ctx, &updatedWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying workload is held back because the ResourceClaimTemplate is missing")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Message", gomega.ContainSubstring("failed to get claim spec")),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Making quota available")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), &updatedCq)).To(gomega.Succeed())
				updatedCq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("20")
				g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying workload stays unreserved")
			gomega.Consistently(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("Should handle multi-pod workloads with correct DRA resource calculation", func() {
			ginkgo.By("Creating a ResourceClaimTemplate")
			rct := utiltesting.MakeResourceClaimTemplate("multi-pod-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 1).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a multi-pod workload (parallelism: 3)")
			wl := utiltestingapi.MakeWorkload("test-wl-multi-pod", ns.Name).
				Queue("test-lq").
				Obj()

			wl.Spec.PodSets[0].Count = 3
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("multi-pod-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is admitted with correct total DRA resource usage")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]

				g.Expect(assignment.Count).To(gomega.Equal(new(int32(3))))

				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("foo")))
				g.Expect(assignment.ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("3")))

				resourceQuantity := assignment.ResourceUsage["foo"]
				resourceValue := resourceQuantity.Value()
				podCount := int64(*assignment.Count)
				g.Expect(resourceValue%podCount).To(gomega.Equal(int64(0)),
					"DRA resource usage should be a multiple of pod count for webhook validation")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should reject workload with AllocationMode 'All'", func() {
			ginkgo.By("Creating a ResourceClaimTemplate with AllocationMode All")
			rct := utiltesting.MakeResourceClaimTemplate("all-mode-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 0).
				AllocationModeAll().
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload with AllocationMode All")
			wl := utiltestingapi.MakeWorkload("test-wl-all-mode", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("all-mode-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is marked as inadmissible")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())

				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.ContainSubstring("AllocationMode 'All' is not supported")),
				)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit workload with CEL selectors", func() {
			ginkgo.By("Creating a ResourceSlice with devices matching the CEL selector")
			slice := testingdra.MakeResourceSlice("cel-test-slice", "test-driver").
				Pool("test-pool", 1, 1).
				Device("dev-0").
				Device("dev-1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, slice)
			resourceSlices = append(resourceSlices, slice)

			ginkgo.By("Creating a ResourceClaimTemplate with CEL selectors")
			rct := utiltesting.MakeResourceClaimTemplate("cel-selector-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				WithCELSelectors(`device.driver == "test-driver"`).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload with CEL selectors")
			wl := utiltestingapi.MakeWorkload("test-wl-cel-selector", ns.Name).
				Queue("test-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "cel-selector-template").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload is admitted with correct resource usage")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("foo")))
				g.Expect(assignment.ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit workload when an earlier CEL request can use another device", func() {
			ginkgo.By("Creating a ResourceSlice with two devices")
			slice := testingdra.MakeResourceSlice("cel-search-slice", "test-driver").
				Pool("test-pool", 1, 1).
				Device("dev-a").
				Attribute("test-driver/id", "a").
				Device("dev-b").
				Attribute("test-driver/id", "b").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, slice)
			resourceSlices = append(resourceSlices, slice)

			ginkgo.By("Creating a ResourceClaimTemplate whose first request matches dev-a before the second request")
			rct := utiltesting.MakeResourceClaimTemplate("cel-search-template", ns.Name).
				DeviceRequest("any", "foo.example.com", 1).
				WithCELSelectors(`true`).
				DeviceRequest("only-a", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload with the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-cel-search", ns.Name).
				Queue("test-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "cel-search-template").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload is admitted with both devices")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
				g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage).To(gomega.HaveKeyWithValue(corev1.ResourceName("foo"), resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should reject workload with unsatisfiable CEL selectors", func() {
			ginkgo.By("Creating a ResourceSlice with devices that won't match the CEL selector")
			slice := testingdra.MakeResourceSlice("cel-reject-slice", "real-driver").
				Pool("test-pool", 1, 1).
				Device("dev-0").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, slice)
			resourceSlices = append(resourceSlices, slice)

			ginkgo.By("Creating a ResourceClaimTemplate with CEL selector that matches no devices")
			rct := utiltesting.MakeResourceClaimTemplate("cel-reject-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				WithCELSelectors(`device.driver == "nonexistent-driver"`).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload with unsatisfiable CEL selectors")
			wl := utiltestingapi.MakeWorkload("test-wl-cel-reject", ns.Name).
				Queue("test-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "cel-reject-template").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload is marked as inadmissible due to unsatisfiable CEL selectors")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())

				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.ContainSubstring("insufficient matching devices for CEL selector")),
				)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit a workload once the ResourceSlice fixes the device that failed the CEL search", func() {
			ginkgo.By("Creating a ResourceSlice whose dev-c lacks an attribute that b-unless-c reads")
			slice := testingdra.MakeResourceSlice("cel-retry-slice", "test-driver").
				Pool("test-pool", 1, 1).
				Device("dev-a").
				Attribute("test-driver/id", "a").
				Device("dev-b").
				Attribute("test-driver/id", "b").
				Device("dev-c").
				Attribute("test-driver/id", "c").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, slice)
			resourceSlices = append(resourceSlices, slice)

			ginkgo.By("Creating a ResourceClaimTemplate that fits only when only-a gets dev-a back")
			rct := utiltesting.MakeResourceClaimTemplate("cel-retry-template", ns.Name).
				DeviceRequest("any", "foo.example.com", 1).
				WithCELSelectors(`true`).
				DeviceRequest("b-unless-c", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].id == "c" ? device.attributes["test-driver"].missing == "yes" : device.attributes["test-driver"].id == "b"`).
				DeviceRequest("only-a", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].id == "a"`).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload with the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-cel-retry", ns.Name).
				Queue("test-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "cel-retry-template").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying the workload is pending with the CEL error and the shortage")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.And(
						gomega.ContainSubstring("CEL evaluation failed"),
						gomega.ContainSubstring("insufficient matching devices for CEL selector"),
					)),
				)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Adding the missing attribute to dev-c")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedSlice resourcev1.ResourceSlice
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), &updatedSlice)).To(gomega.Succeed())
				updatedSlice.Spec.Devices[2].Attributes["test-driver/missing"] = resourcev1.DeviceAttribute{StringValue: new("yes")}
				g.Expect(k8sClient.Update(ctx, &updatedSlice)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the workload is admitted without being changed")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
				g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage).To(gomega.HaveKeyWithValue(corev1.ResourceName("foo"), resource.MustParse("3")))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit a workload once a DeviceClass selector change fixes the CEL device check", func() {
			ginkgo.By("Creating a ResourceSlice whose dev-a lacks the attribute that the request reads")
			slice := testingdra.MakeResourceSlice("class-update-slice", "test-driver").
				Pool("test-pool", 1, 1).
				Device("dev-a").
				Attribute("test-driver/id", "a").
				Device("dev-b").
				Attribute("test-driver/id", "b").
				Attribute("test-driver/ready", "yes").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, slice)
			resourceSlices = append(resourceSlices, slice)

			ginkgo.By("Creating a ResourceClaimTemplate whose CEL selector fails on dev-a")
			rct := utiltesting.MakeResourceClaimTemplate("class-update-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].ready == "yes"`).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload with the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-class-update", ns.Name).
				Queue("test-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "class-update-template").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying the workload is pending with the CEL error")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.ContainSubstring("CEL evaluation failed")),
				)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Adding a DeviceClass selector that keeps only dev-b")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedDC resourcev1.DeviceClass
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deviceClass), &updatedDC)).To(gomega.Succeed())
				updatedDC.Spec.Selectors = []resourcev1.DeviceSelector{{
					CEL: &resourcev1.CELDeviceSelector{Expression: `device.attributes["test-driver"].id == "b"`},
				}}
				g.Expect(k8sClient.Update(ctx, &updatedDC)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the workload is admitted without being changed")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
				g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage).To(gomega.HaveKeyWithValue(corev1.ResourceName("foo"), resource.MustParse("1")))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should reserve quota when the CEL device search runs out of steps", func() {
			ginkgo.By("Creating a ResourceSlice with nine eligible devices and one more")
			slice := testingdra.MakeResourceSlice("cel-limit-slice", "test-driver").
				Pool("test-pool", 1, 1).
				Devices("dev", 9, "test-driver/eligible", "yes").
				Device("dev-9").
				Attribute("test-driver/eligible", "no").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, slice)
			resourceSlices = append(resourceSlices, slice)

			ginkgo.By("Creating a ResourceClaimTemplate that fits only when r-0 takes dev-9")
			rct := utiltesting.MakeResourceClaimTemplate("cel-limit-template", ns.Name).
				DeviceRequest("r-0", "foo.example.com", 1).
				WithCELSelectors(`true`).
				DeviceRequest("r-1", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
				DeviceRequest("r-2", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
				DeviceRequest("r-3", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
				DeviceRequest("r-4", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
				DeviceRequest("r-5", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
				DeviceRequest("r-6", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
				DeviceRequest("r-7", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
				DeviceRequest("r-8", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
				DeviceRequest("r-9", "foo.example.com", 1).
				WithCELSelectors(`device.attributes["test-driver"].eligible == "yes"`).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload with the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("test-wl-cel-limit", ns.Name).
				Queue("test-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "cel-limit-template").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying the workload reserves quota for all ten devices")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				usage := updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage["foo"]
				g.Expect(usage.Value()).To(gomega.Equal(int64(10)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should reserve quota for workload with CEL selectors when ClusterQueue has a MultiKueue admission check and no matching ResourceSlices exist", func() {
			ginkgo.By("Creating an active MultiKueue AdmissionCheck")
			ac := utiltestingapi.MakeAdmissionCheck("ac-multikueue").
				ControllerName(kueue.MultiKueueControllerName).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, ac)
			admissionCheck = ac
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, ac, metav1.ConditionTrue)

			ginkgo.By("Creating a ClusterQueue with the MultiKueue AdmissionCheck")
			mkCq := utiltestingapi.MakeClusterQueue("").GeneratedName("mk-cq-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource("foo", "10").
						Obj(),
				).
				AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, mkCq)
			extraClusterQueue = mkCq
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, mkCq)

			mkLq := utiltestingapi.MakeLocalQueue("mk-lq", ns.Name).
				ClusterQueue(mkCq.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, mkLq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, mkLq)

			ginkgo.By("Creating a ResourceClaimTemplate with CEL selectors that match no devices on the manager")
			rct := utiltesting.MakeResourceClaimTemplate("mk-cel-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				WithCELSelectors(`device.driver == "worker-driver"`).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload targeting the MultiKueue ClusterQueue")
			wl := utiltestingapi.MakeWorkload("mk-cel-wl", ns.Name).
				Queue("mk-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "mk-cel-template").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload reserves quota despite having no matching ResourceSlices on the manager")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKeyWithValue(corev1.ResourceName("foo"), resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should reserve quota when MultiKueue admission check is added to ClusterQueue after workload is at DRAResourcesUnresolved", framework.SlowSpec, func() {
			ginkgo.By("Creating an active MultiKueue AdmissionCheck")
			ac := utiltestingapi.MakeAdmissionCheck("ac-multikueue-late").
				ControllerName(kueue.MultiKueueControllerName).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, ac)
			admissionCheck = ac
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, ac, metav1.ConditionTrue)

			ginkgo.By("Creating a ClusterQueue initially without the MultiKueue AdmissionCheck")
			lateCq := utiltestingapi.MakeClusterQueue("").GeneratedName("mk-late-cq-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource("foo", "10").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lateCq)
			extraClusterQueue = lateCq
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, lateCq)

			lateLq := utiltestingapi.MakeLocalQueue("mk-late-lq", ns.Name).
				ClusterQueue(lateCq.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lateLq)
			behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lateLq)

			ginkgo.By("Creating a ResourceClaimTemplate with CEL selectors that match no devices on the manager")
			rct := utiltesting.MakeResourceClaimTemplate("mk-late-cel-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				WithCELSelectors(`device.driver == "worker-driver"`).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload and verifying it is initially at DRAResourcesUnresolved")
			wl := utiltestingapi.MakeWorkload("mk-late-wl", ns.Name).
				Queue("mk-late-lq").
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						ResourceClaimTemplate("device-template", "mk-late-cel-template").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.ContainSubstring("insufficient matching devices for CEL selector")),
				)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Adding the MultiKueue AdmissionCheck to the ClusterQueue")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lateCq), &updatedCq)).To(gomega.Succeed())
				updatedCq.Spec.AdmissionChecksStrategy = &kueue.AdmissionChecksStrategy{
					AdmissionChecks: []kueue.AdmissionCheckStrategyRule{
						{Name: kueue.AdmissionCheckReference(ac.Name)},
					},
				}
				g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying workload reserves quota once the MultiKueue AdmissionCheck is on the ClusterQueue")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKeyWithValue(corev1.ResourceName("foo"), resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit workload with device constraints (matchAttribute)", func() {
			ginkgo.By("Creating a ResourceClaimTemplate with device constraints")
			rct := utiltesting.MakeResourceClaimTemplate("constraint-template", ns.Name).
				DeviceRequest("gpu-1", "foo.example.com", 1).
				DeviceRequest("gpu-2", "foo.example.com", 1).
				WithDeviceConstraints([]string{"gpu-1", "gpu-2"}, "example.com/numa_node").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload with device constraints")
			wl := utiltestingapi.MakeWorkload("test-wl-constraint", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("constraint-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is admitted with correct resource usage")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("foo")))
				g.Expect(assignment.ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit workload with AdminAccess and zero quota charge", func() {
			ginkgo.By("Adding admin-access label to namespace")
			var namespace corev1.Namespace
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: ns.Name}, &namespace)).To(gomega.Succeed())
			if namespace.Labels == nil {
				namespace.Labels = make(map[string]string)
			}
			namespace.Labels["resource.kubernetes.io/admin-access"] = "true"
			gomega.Expect(k8sClient.Update(ctx, &namespace)).To(gomega.Succeed())

			ginkgo.By("Creating a ResourceClaimTemplate with AdminAccess")
			rct := utiltesting.MakeResourceClaimTemplate("admin-access-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				WithAdminAccess(true).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload with AdminAccess")
			wl := utiltestingapi.MakeWorkload("test-wl-admin-access", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("admin-access-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is admitted with no DRA resource usage")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
				g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage).NotTo(gomega.HaveKey(corev1.ResourceName("foo")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit workload with device config", func() {
			ginkgo.By("Creating a ResourceClaimTemplate with device config")
			rct := utiltesting.MakeResourceClaimTemplate("device-config-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				WithDeviceConfig("device-request", "driver.example.com", []byte(`{"key":"value"}`)).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload with device config")
			wl := utiltestingapi.MakeWorkload("test-wl-device-config", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("device-config-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is admitted with correct resource usage")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("foo")))
				g.Expect(assignment.ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should reject workload with FirstAvailable when KueueDRAIntegrationPrioritizedList is disabled", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.KueueDRAIntegrationPrioritizedList, false)

			ginkgo.By("Creating a ResourceClaimTemplate with FirstAvailable")
			rct := utiltesting.MakeResourceClaimTemplate("first-available-template", ns.Name).
				FirstAvailableRequest("device-request", "foo.example.com").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload with FirstAvailable")
			wl := utiltestingapi.MakeWorkload("test-wl-first-available", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("first-available-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is marked as inadmissible")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())

				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.ContainSubstring("FirstAvailable device selection is not supported")),
				)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit workload with empty AllocationMode that defaults to ExactCount", func() {
			ginkgo.By("Creating a ResourceClaimTemplate with empty AllocationMode")
			rct := utiltesting.MakeResourceClaimTemplate("empty-mode-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 2).
				Obj()
			// Set AllocationMode to empty string explicitly
			rct.Spec.Spec.Devices.Requests[0].Exactly.AllocationMode = ""
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload that references the template with empty AllocationMode")
			wl := utiltestingapi.MakeWorkload("test-wl-empty-mode", ns.Name).
				Queue("test-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("empty-mode-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())
		})
	})

	ginkgo.When("Extended Resources backed by DRA", func() {
		var (
			ns             *corev1.Namespace
			resourceFlavor *kueue.ResourceFlavor
			clusterQueue   *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
			deviceClass    *resourcev1.DeviceClass
		)

		const extendedResourceName = "example.com/gpu"

		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(nil))

			ns = utiltesting.MakeNamespaceWithGenerateName("dra-ext-")
			gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

			deviceClass = testingdra.MakeDeviceClass("").GeneratedName("gpu-ext-").
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			resourceFlavor = utiltestingapi.MakeResourceFlavor("").GeneratedName("rf-ext-").Obj()
			gomega.Expect(k8sClient.Create(ctx, resourceFlavor)).To(gomega.Succeed())

			clusterQueue = utiltestingapi.MakeClusterQueue("").GeneratedName("ext-cq-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource(corev1.ResourceName(extendedResourceName), "4").
						Obj(),
				).Obj()
			gomega.Expect(k8sClient.Create(ctx, clusterQueue)).To(gomega.Succeed())
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("ext-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			gomega.Expect(k8sClient.Create(ctx, localQueue)).To(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)
		})

		ginkgo.It("Should admit workload with DRA-backed extended resource", func() {
			ginkgo.By("Creating a workload requesting DRA-backed extended resource")
			wl := utiltestingapi.MakeWorkload("ext-res-wl", ns.Name).
				Queue("ext-lq").
				Request(corev1.ResourceName(extendedResourceName), "2").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is admitted with extendedResourceName as quota key")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(extendedResourceName)))
				g.Expect(assignment.ResourceUsage[corev1.ResourceName(extendedResourceName)]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Extended Resources with unified quota via deviceClassMappings", func() {
		var (
			ns             *corev1.Namespace
			resourceFlavor *kueue.ResourceFlavor
			clusterQueue   *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
			deviceClass    *resourcev1.DeviceClass
		)

		const (
			extendedResourceName = "example.com/gpu"
			logicalName          = "gpu-claims"
		)

		ginkgo.BeforeEach(func() {
			deviceClass = testingdra.MakeDeviceClass("gpu.example.com").
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			fwk.StartManagerForSpec(ctx, cfg, managerSetup(func(c *config.Configuration) {
				c.Resources.DeviceClassMappings = append(c.Resources.DeviceClassMappings, config.DeviceClassMapping{
					Name:             logicalName,
					DeviceClassNames: []corev1.ResourceName{"gpu.example.com"},
				})
			}))

			ns = utiltesting.MakeNamespaceWithGenerateName("dra-unified-")
			gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

			resourceFlavor = utiltestingapi.MakeResourceFlavor("").GeneratedName("rf-unified-").Obj()
			gomega.Expect(k8sClient.Create(ctx, resourceFlavor)).To(gomega.Succeed())

			clusterQueue = utiltestingapi.MakeClusterQueue("").GeneratedName("unified-cq-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource(logicalName, "8").
						Obj(),
				).Obj()
			gomega.Expect(k8sClient.Create(ctx, clusterQueue)).To(gomega.Succeed())
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("unified-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			gomega.Expect(k8sClient.Create(ctx, localQueue)).To(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)
		})

		ginkgo.It("Should use deviceClassMappings logical name as quota key", func() {
			wl := utiltestingapi.MakeWorkload("unified-wl", ns.Name).
				Queue("unified-lq").
				Request(corev1.ResourceName(extendedResourceName), "1").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(logicalName)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should use deviceClassMappings logical name as quota key for the implicit DeviceClass name", func() {
			ginkgo.By("Creating a workload requesting the DeviceClass by its implicit extended resource name")
			wl := utiltestingapi.MakeWorkload("implicit-wl", ns.Name).
				Queue("unified-lq").
				Request(corev1.ResourceName(resourcev1.ResourceDeviceClassPrefix+deviceClass.Name), "1").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying the workload is admitted with the logical name as quota key")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(logicalName)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should leave pod overhead under the original extended resource name", func() {
			ginkgo.By("Creating a workload whose overhead names the DRA-backed resource")
			wl := utiltestingapi.MakeWorkload("overhead-wl", ns.Name).
				Queue("unified-lq").
				Request(corev1.ResourceName(extendedResourceName), "1").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.Overhead = corev1.ResourceList{
				corev1.ResourceName(extendedResourceName): resource.MustParse("1"),
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying the Pod overhead charge uses the original extended resource name")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(updatedWl.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonNoMatchingFlavor))
				g.Expect(cond.Message).To(gomega.ContainSubstring(extendedResourceName))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the Pod overhead charge under the original extended resource name continues to prevent quota reservation")
			gomega.Consistently(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
				g.Expect(updatedWl.Status.Admission).To(gomega.BeNil())
				g.Expect(apimeta.FindStatusCondition(updatedWl.Status.Conditions, kueue.WorkloadRequeued)).To(gomega.BeNil())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Extended Resources where the ClusterQueue covers both names", func() {
		var (
			ns             *corev1.Namespace
			resourceFlavor *kueue.ResourceFlavor
			clusterQueue   *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
			deviceClass    *resourcev1.DeviceClass
		)

		const (
			extendedResourceName = "example.com/gpu"
			logicalName          = "gpu-claims"
		)

		ginkgo.BeforeEach(func() {
			deviceClass = testingdra.MakeDeviceClass("gpu-both.example.com").
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			fwk.StartManagerForSpec(ctx, cfg, managerSetup(func(c *config.Configuration) {
				c.Resources.DeviceClassMappings = append(c.Resources.DeviceClassMappings, config.DeviceClassMapping{
					Name:             logicalName,
					DeviceClassNames: []corev1.ResourceName{"gpu-both.example.com"},
				})
			}))

			ns = utiltesting.MakeNamespaceWithGenerateName("dra-both-")
			gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

			resourceFlavor = utiltestingapi.MakeResourceFlavor("").GeneratedName("rf-both-").Obj()
			gomega.Expect(k8sClient.Create(ctx, resourceFlavor)).To(gomega.Succeed())

			clusterQueue = utiltestingapi.MakeClusterQueue("").GeneratedName("both-cq-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource(logicalName, "8").
						Resource(corev1.ResourceName(extendedResourceName), "8").
						Obj(),
				).Obj()
			gomega.Expect(k8sClient.Create(ctx, clusterQueue)).To(gomega.Succeed())
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("both-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			gomega.Expect(k8sClient.Create(ctx, localQueue)).To(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)
		})

		ginkgo.It("Should charge the containers to the logical name and the overhead to the original one", func() {
			ginkgo.By("Creating a workload whose overhead names the DRA-backed resource")
			wl := utiltestingapi.MakeWorkload("both-wl", ns.Name).
				Queue("both-lq").
				Request(corev1.ResourceName(extendedResourceName), "1").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.Overhead = corev1.ResourceList{
				corev1.ResourceName(extendedResourceName): resource.MustParse("1"),
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying the DRA charge uses the logical name and Pod overhead uses the original name")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				usage := updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage
				g.Expect(usage).To(gomega.HaveKeyWithValue(corev1.ResourceName(logicalName), resource.MustParse("1")))
				g.Expect(usage).To(gomega.HaveKeyWithValue(corev1.ResourceName(extendedResourceName), resource.MustParse("1")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("KueueDRAIntegrationExtendedResource feature gate disabled", func() {
		var (
			ns             *corev1.Namespace
			resourceFlavor *kueue.ResourceFlavor
			clusterQueue   *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
		)

		const extendedResourceName = "example.com/gpu"

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.KueueDRAIntegrationExtendedResource, false)
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(nil))

			ns = utiltesting.MakeNamespaceWithGenerateName("dra-gate-off-")
			gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

			resourceFlavor = utiltestingapi.MakeResourceFlavor("").GeneratedName("rf-gate-off-").Obj()
			gomega.Expect(k8sClient.Create(ctx, resourceFlavor)).To(gomega.Succeed())

			clusterQueue = utiltestingapi.MakeClusterQueue("").GeneratedName("gate-off-cq-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource(extendedResourceName, "4").
						Resource("foo", "2").
						Obj(),
				).Obj()
			gomega.Expect(k8sClient.Create(ctx, clusterQueue)).To(gomega.Succeed())
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("gate-off-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			gomega.Expect(k8sClient.Create(ctx, localQueue)).To(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
		})

		ginkgo.It("Should treat extended resources as normal resources when gate is off", func() {
			wl := utiltestingapi.MakeWorkload("gate-off-wl", ns.Name).
				Queue("gate-off-lq").
				Request(corev1.ResourceName(extendedResourceName), "2").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(extendedResourceName)))
				g.Expect(assignment.ResourceUsage[corev1.ResourceName(extendedResourceName)]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit a ResourceClaimTemplate workload once the DeviceClass it names is created", func() {
			ginkgo.By("Creating a ResourceClaimTemplate that names a missing DeviceClass")
			rct := utiltesting.MakeResourceClaimTemplate("missing-class-template", ns.Name).
				DeviceRequest("device-request", "foo.example.com", 1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a workload that references the ResourceClaimTemplate")
			wl := utiltestingapi.MakeWorkload("gate-off-missing-class-wl", ns.Name).
				Queue("gate-off-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{
					Name:                      "device-template",
					ResourceClaimTemplateName: new("missing-class-template"),
				},
			}
			wl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
				{Name: "device-template"},
			}
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verifying workload is not admitted while the DeviceClass is missing")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.ContainSubstring("DeviceClass does not exist")),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating the DeviceClass")
			deviceClass := testingdra.MakeDeviceClass("foo.example.com").Obj()
			behavioral.MustCreate(ctx, k8sClient, deviceClass)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)
			})

			ginkgo.By("Verifying workload is admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage["foo"]).To(gomega.Equal(resource.MustParse("1")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("KueueDRAIntegration disabled with KueueDRARejectWorkloadsWhenDRADisabled enabled", func() {
		var (
			ns             *corev1.Namespace
			resourceFlavor *kueue.ResourceFlavor
			clusterQueue   *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.KueueDRAIntegration, false)
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(nil))

			ns = utiltesting.MakeNamespaceWithGenerateName("dra-reject-")
			gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

			resourceFlavor = utiltestingapi.MakeResourceFlavor("").GeneratedName("rf-reject-").Obj()
			gomega.Expect(k8sClient.Create(ctx, resourceFlavor)).To(gomega.Succeed())

			clusterQueue = utiltestingapi.MakeClusterQueue("").GeneratedName("reject-cq-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "4Gi").
						Obj(),
				).Obj()
			gomega.Expect(k8sClient.Create(ctx, clusterQueue)).To(gomega.Succeed())
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("reject-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			gomega.Expect(k8sClient.Create(ctx, localQueue)).To(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
		})

		ginkgo.It("Should reject workload with ResourceClaimTemplate when DRA is disabled", func() {
			wl := utiltestingapi.MakeWorkload("reject-rct-wl", ns.Name).
				Queue("reject-lq").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					ResourceClaimTemplate("gpu", "gpu-template").
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())

				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonMisconfigured),
					gomega.HaveField("Message", gomega.ContainSubstring("KueueDRAIntegration feature gate is not enabled")),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should reject workload with ResourceClaim when DRA is disabled", func() {
			wl := utiltestingapi.MakeWorkload("reject-rc-wl", ns.Name).
				Queue("reject-lq").
				Obj()
			wl.Spec.PodSets[0].Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
				{Name: "device", ResourceClaimName: new("test-rc")},
			}
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())

				g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonMisconfigured),
					gomega.HaveField("Message", gomega.ContainSubstring("KueueDRAIntegration feature gate is not enabled")),
				)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit workload without DRA resources when DRA is disabled", func() {
			wl := utiltestingapi.MakeWorkload("no-dra-wl", ns.Name).
				Queue("reject-lq").
				Request(corev1.ResourceCPU, "100m").
				Request(corev1.ResourceMemory, "100Mi").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Event-driven DeviceClass tracking for Extended Resources", func() {
		var (
			ns             *corev1.Namespace
			resourceFlavor *kueue.ResourceFlavor
			clusterQueue   *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
			deviceClass    *resourcev1.DeviceClass
		)

		const (
			extendedResourceName = "example.com/gpu"
			logicalName          = "gpu-claims"
			deviceClassName      = "gpu.example.com"
		)

		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(func(c *config.Configuration) {
				c.Resources.DeviceClassMappings = append(c.Resources.DeviceClassMappings, config.DeviceClassMapping{
					Name:             logicalName,
					DeviceClassNames: []corev1.ResourceName{deviceClassName},
				})
			}))

			deviceClass = nil
			ns = utiltesting.MakeNamespaceWithGenerateName("dra-dc-tracking-")
			gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

			resourceFlavor = utiltestingapi.MakeResourceFlavor("").GeneratedName("rf-dc-tracking-").Obj()
			gomega.Expect(k8sClient.Create(ctx, resourceFlavor)).To(gomega.Succeed())

			clusterQueue = utiltestingapi.MakeClusterQueue("").GeneratedName("dc-tracking-cq-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource(logicalName, "8").
						Obj(),
				).Obj()
			gomega.Expect(k8sClient.Create(ctx, clusterQueue)).To(gomega.Succeed())
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("dc-tracking-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			gomega.Expect(k8sClient.Create(ctx, localQueue)).To(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)
		})

		ginkgo.It("Should requeue inadmissible workload when DeviceClass is created", func() {
			ginkgo.By("Creating workload before DeviceClass exists")
			wl := utiltestingapi.MakeWorkload("dc-create-wl", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "2").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is pending (no DeviceClass, no translation)")
			behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)

			ginkgo.By("Creating DeviceClass with extendedResourceName")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is requeued and admitted with logical name as quota key")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKeyWithValue(corev1.ResourceName(logicalName), resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should requeue inadmissible workload with LimitRange defaults when DeviceClass is created", func() {
			implicitResource := corev1.ResourceName(resourcev1.ResourceDeviceClassPrefix + deviceClassName)
			ginkgo.By("Defaulting container device requests before the DeviceClass exists")
			limitRange := utiltesting.MakeLimitRange("device-defaults", ns.Name).
				WithValue("Default", implicitResource, "2").
				WithValue("DefaultRequest", implicitResource, "2").Obj()
			gomega.Expect(k8sClient.Create(ctx, limitRange)).To(gomega.Succeed())
			expectLimitRangesInManagerCache(limitRange)

			wl := utiltestingapi.MakeWorkload("dc-defaulted-wl", ns.Name).
				Queue("dc-tracking-lq").Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Waiting until the defaulted resource request is inadmissible")
			behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)

			ginkgo.By("Creating the DeviceClass to resolve the implicit resource")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Reserving logical quota for the defaulted request without changing the template")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKeyWithValue(corev1.ResourceName(logicalName), resource.MustParse("2")))
				g.Expect(assignment.ResourceUsage).NotTo(gomega.HaveKey(implicitResource))
				g.Expect(updatedWl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Requests).To(gomega.BeEmpty())
				g.Expect(updatedWl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Limits).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should requeue inadmissible limits-only workload when DeviceClass is created", func() {
			ginkgo.By("Creating limits-only workload before DeviceClass exists")
			wl := utiltestingapi.MakeWorkload("dc-create-wl", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "2").
				Obj()
			container := &wl.Spec.PodSets[0].Template.Spec.Containers[0]
			container.Resources.Limits = container.Resources.Requests
			container.Resources.Requests = nil
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is pending (no DeviceClass, no translation)")
			behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)

			ginkgo.By("Creating DeviceClass with extendedResourceName")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is requeued and admitted with logical name as quota key")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKeyWithValue(corev1.ResourceName(logicalName), resource.MustParse("2")))
				g.Expect(updatedWl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Requests).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should not admit new workload after DeviceClass is deleted", func() {
			ginkgo.By("Creating DeviceClass")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Creating first workload and verifying admission")
			wl1 := utiltestingapi.MakeWorkload("dc-delete-wl1", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "2").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl1)).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(logicalName)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Deleting DeviceClass")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)

			ginkgo.By("Creating second workload and verifying it is not admitted")
			wl2 := utiltestingapi.MakeWorkload("dc-delete-wl2", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "2").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl2)).To(gomega.Succeed())

			behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
		})

		verifyRequeueOnDeviceClassDelete := func(resourceName corev1.ResourceName, useDefaults bool) {
			ginkgo.GinkgoHelper()
			ginkgo.By("Creating DeviceClass")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Creating first workload to fill quota")
			wl1 := utiltestingapi.MakeWorkload("dc-delete-fill", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "8").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl1)).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating second workload that is pending due to quota")
			wl2Builder := utiltestingapi.MakeWorkload("dc-delete-pending", ns.Name).Queue("dc-tracking-lq")
			if useDefaults {
				limitRange := utiltesting.MakeLimitRange("device-defaults", ns.Name).
					WithValue("Default", resourceName, "2").
					WithValue("DefaultRequest", resourceName, "2").Obj()
				gomega.Expect(k8sClient.Create(ctx, limitRange)).To(gomega.Succeed())
				expectLimitRangesInManagerCache(limitRange)
			} else {
				wl2Builder.Request(resourceName, "2")
			}
			wl2 := wl2Builder.Obj()
			gomega.Expect(k8sClient.Create(ctx, wl2)).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(updatedWl.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
				g.Expect(cond.Message).To(gomega.ContainSubstring(logicalName))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Deleting DeviceClass")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)

			ginkgo.By("Verifying pending workload is re-evaluated without DRA translation")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
				cond := apimeta.FindStatusCondition(updatedWl.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonNoMatchingFlavor))
				g.Expect(cond.Message).To(gomega.ContainSubstring(string(resourceName)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.It("Should requeue inadmissible workload when DeviceClass is deleted", func() {
			verifyRequeueOnDeviceClassDelete(corev1.ResourceName(extendedResourceName), false)
		})

		ginkgo.It("Should requeue inadmissible workload with defaulted configured resource when DeviceClass is deleted", func() {
			verifyRequeueOnDeviceClassDelete(corev1.ResourceName(extendedResourceName), true)
		})

		ginkgo.It("Should requeue inadmissible workload with defaulted implicit resource when DeviceClass is deleted", func() {
			verifyRequeueOnDeviceClassDelete(corev1.ResourceName(resourcev1.ResourceDeviceClassPrefix+deviceClassName), true)
		})

		ginkgo.It("Should clear stale DRA TotalRequests when admitted workload is requeued after DeviceClass deletion", func() {
			ginkgo.By("Creating DeviceClass")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Creating workload and verifying it is admitted with DRA-translated quota key")
			wl := utiltestingapi.MakeWorkload("stale-dra-wl", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "2").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(logicalName)),
					"workload should be admitted with DRA-translated logical name %q", logicalName)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Deleting DeviceClass so workload is no longer DRA-backed")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)

			ginkgo.By("Evicting admitted workload to trigger requeue with stale TotalRequests")
			integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(wl), nil)

			ginkgo.By("Verifying requeued workload uses raw ER name, not stale DRA translation")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
				cond := apimeta.FindStatusCondition(updatedWl.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Message).To(gomega.ContainSubstring(string(extendedResourceName)),
					"requeued workload should reference raw ER %q, not stale DRA logical name", extendedResourceName)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit a requeued workload with the DRA-translated requests of its updated spec", func() {
			ginkgo.By("Creating DeviceClass")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Admitting a workload that takes most of the quota")
			wl1 := utiltestingapi.MakeWorkload("updated-dra-wl1", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "6").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl1)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating a second workload that does not fit, so the scheduler keeps requeuing it")
			wl2 := utiltestingapi.MakeWorkload("updated-dra-wl2", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "6").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl2)).To(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Shrinking its request so it fits, bumping the generation while it is being requeued")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl)).To(gomega.Succeed())
				updatedWl.Spec.PodSets[0].Template.Spec.Containers[0].Resources.Requests[corev1.ResourceName(extendedResourceName)] =
					resource.MustParse("2")
				g.Expect(k8sClient.Update(ctx, &updatedWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying it is admitted with the updated charge, not the one it was requeued with")
			// The workload only fits under the updated request, so pairing the new
			// generation with the charge preprocessed for the old one would leave it
			// pending forever. Whether the update lands while the scheduler holds the
			// workload inflight (handed back to the workload controller at requeue) or
			// while it is back in the queue, the admitted charge has to describe the
			// current spec.
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKeyWithValue(
					corev1.ResourceName(logicalName), resource.MustParse("2")),
					"admitted charge should match the updated spec under the DRA logical name %q", logicalName)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should keep DRA-translated requests when a workload is requeued after failing admission", func() {
			ginkgo.By("Creating DeviceClass")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Admitting a workload that takes most of the quota")
			wl1 := utiltestingapi.MakeWorkload("requeue-dra-wl1", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "6").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl1)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating a second workload that does not fit, so the scheduler requeues it")
			wl2 := utiltestingapi.MakeWorkload("requeue-dra-wl2", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "6").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl2)).To(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Freeing the quota")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl1, true)

			ginkgo.By("Verifying the requeued workload is admitted with its DRA-translated requests")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				// Requeue must not rebuild the requests from the spec: that would
				// charge the raw extended resource, which the ClusterQueue does not
				// even declare quota for.
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKeyWithValue(
					corev1.ResourceName(logicalName), resource.MustParse("6")),
					"requeued workload should still be charged under the DRA logical name %q", logicalName)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should requeue inadmissible workload when DeviceClass extendedResourceName is updated", func() {
			const newExtendedResourceName = "example.com/tpu"

			ginkgo.By("Creating DeviceClass with extendedResourceName for gpu")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Creating workload requesting tpu (no matching DeviceClass yet)")
			wl := utiltestingapi.MakeWorkload("dc-update-wl", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(newExtendedResourceName), "2").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is pending")
			behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)

			ginkgo.By("Updating DeviceClass extendedResourceName to tpu")
			gomega.Eventually(func(g gomega.Gomega) {
				var dc resourcev1.DeviceClass
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: deviceClassName}, &dc)).To(gomega.Succeed())
				dc.Spec.ExtendedResourceName = new(newExtendedResourceName)
				g.Expect(k8sClient.Update(ctx, &dc)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying workload is requeued and admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(logicalName)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should requeue workload requesting old extendedResourceName when DeviceClass is updated", func() {
			const newExtendedResourceName = "example.com/other-accelerator"

			ginkgo.By("Creating DeviceClass with extendedResourceName for gpu")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).
				ExtendedResourceName(extendedResourceName).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Creating workload to fill quota")
			wlFill := utiltestingapi.MakeWorkload("dc-update-old-fill", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "8").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wlFill)).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlFill), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating pending workload requesting gpu (quota full)")
			wlPending := utiltestingapi.MakeWorkload("dc-update-old-pending", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "2").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wlPending)).To(gomega.Succeed())

			behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)

			ginkgo.By("Updating DeviceClass extendedResourceName away from gpu")
			gomega.Eventually(func(g gomega.Gomega) {
				var dc resourcev1.DeviceClass
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: deviceClassName}, &dc)).To(gomega.Succeed())
				dc.Spec.ExtendedResourceName = new(newExtendedResourceName)
				g.Expect(k8sClient.Update(ctx, &dc)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying pending workload is re-evaluated without DRA translation")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlPending), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
				cond := apimeta.FindStatusCondition(updatedWl.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Message).To(gomega.ContainSubstring(string(extendedResourceName)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should requeue inadmissible workload when DeviceClass extendedResourceName is added", func() {
			ginkgo.By("Creating DeviceClass without extendedResourceName")
			deviceClass = testingdra.MakeDeviceClass(deviceClassName).Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			ginkgo.By("Creating workload requesting extended resource")
			wl := utiltestingapi.MakeWorkload("dc-add-ern-wl", ns.Name).
				Queue("dc-tracking-lq").
				Request(corev1.ResourceName(extendedResourceName), "2").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is pending")
			behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)

			ginkgo.By("Updating DeviceClass to add extendedResourceName")
			gomega.Eventually(func(g gomega.Gomega) {
				var dc resourcev1.DeviceClass
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: deviceClassName}, &dc)).To(gomega.Succeed())
				dc.Spec.ExtendedResourceName = new(extendedResourceName)
				g.Expect(k8sClient.Update(ctx, &dc)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying workload is requeued and admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
				g.Expect(updatedWl.Status.Admission).NotTo(gomega.BeNil())
				assignment := updatedWl.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(logicalName)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("DRA resources in a cohort", func() {
		var (
			ns             *corev1.Namespace
			resourceFlavor *kueue.ResourceFlavor
			prodCQ         *kueue.ClusterQueue
			devCQ          *kueue.ClusterQueue
			prodLQ         *kueue.LocalQueue
			devLQ          *kueue.LocalQueue
			deviceClass    *resourcev1.DeviceClass
		)

		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(nil))

			ns = utiltesting.MakeNamespaceWithGenerateName("dra-borrow-")
			gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

			deviceClass = testingdra.MakeDeviceClass("foo.example.com").Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			resourceFlavor = utiltestingapi.MakeResourceFlavor("").GeneratedName("rf-borrow-").Obj()
			gomega.Expect(k8sClient.Create(ctx, resourceFlavor)).To(gomega.Succeed())

			prodCQ = utiltestingapi.MakeClusterQueue("").GeneratedName("prod-cq-").
				Cohort("dra-cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource("foo", "5").
						Obj(),
				).Obj()
			gomega.Expect(k8sClient.Create(ctx, prodCQ)).To(gomega.Succeed())

			devCQ = utiltestingapi.MakeClusterQueue("").GeneratedName("dev-cq-").
				Cohort("dra-cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource("foo", "5").
						Obj(),
				).Obj()
			gomega.Expect(k8sClient.Create(ctx, devCQ)).To(gomega.Succeed())

			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, prodCQ, devCQ)

			prodLQ = utiltestingapi.MakeLocalQueue("prod-lq", ns.Name).
				ClusterQueue(prodCQ.Name).Obj()
			gomega.Expect(k8sClient.Create(ctx, prodLQ)).To(gomega.Succeed())

			devLQ = utiltestingapi.MakeLocalQueue("dev-lq", ns.Name).
				ClusterQueue(devCQ.Name).Obj()
			gomega.Expect(k8sClient.Create(ctx, devLQ)).To(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prodCQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, devCQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)
		})

		ginkgo.It("Should borrow DRA quota from another ClusterQueue in the cohort", func() {
			rct := utiltesting.MakeResourceClaimTemplate("borrow-template", ns.Name).
				DeviceRequest("gpu", "foo.example.com", 1).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Creating a workload that exceeds prod-cq nominal quota (needs borrowing)")
			wl := utiltestingapi.MakeWorkload("borrow-wl", ns.Name).
				Queue("prod-lq").
				PodSets(*utiltestingapi.MakePodSet("main", 7).
					ResourceClaimTemplate("gpu", "borrow-template").
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			ginkgo.By("Verifying workload is admitted and borrows from dev-cq")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodCQ.Name, wl)

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCQ kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(prodCQ), &updatedCQ)).To(gomega.Succeed())
				found := false
				for _, flavorUsage := range updatedCQ.Status.FlavorsUsage {
					for _, ru := range flavorUsage.Resources {
						if ru.Name == "foo" {
							found = true
							g.Expect(ru.Total.Value()).To(gomega.Equal(int64(7)))
							g.Expect(ru.Borrowed.Value()).To(gomega.Equal(int64(2)))
						}
					}
				}
				g.Expect(found).To(gomega.BeTrue(), "resource foo not found in FlavorsUsage")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should not admit DRA workload when cohort capacity is exhausted", func() {
			rct := utiltesting.MakeResourceClaimTemplate("exhaust-template", ns.Name).
				DeviceRequest("gpu", "foo.example.com", 1).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, rct)).To(gomega.Succeed())

			ginkgo.By("Filling prod-cq quota")
			prodWl := utiltestingapi.MakeWorkload("prod-full", ns.Name).
				Queue("prod-lq").
				PodSets(*utiltestingapi.MakePodSet("main", 5).
					ResourceClaimTemplate("gpu", "exhaust-template").
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, prodWl)).To(gomega.Succeed())

			ginkgo.By("Filling dev-cq quota")
			devWl := utiltestingapi.MakeWorkload("dev-full", ns.Name).
				Queue("dev-lq").
				PodSets(*utiltestingapi.MakePodSet("main", 5).
					ResourceClaimTemplate("gpu", "exhaust-template").
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, devWl)).To(gomega.Succeed())

			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodCQ.Name, prodWl)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, devCQ.Name, devWl)

			ginkgo.By("Creating a workload that exceeds total cohort capacity")
			overflowWl := utiltestingapi.MakeWorkload("overflow-wl", ns.Name).
				Queue("prod-lq").
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					ResourceClaimTemplate("gpu", "exhaust-template").
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, overflowWl)).To(gomega.Succeed())

			ginkgo.By("Verifying overflow workload stays pending")
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, overflowWl)
		})
	})
})
