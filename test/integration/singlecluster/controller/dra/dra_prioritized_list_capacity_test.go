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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("DRA firstAvailable Capacity Integration", func() {
	const (
		driver        = "netint.com"
		pixelResource = "netint.com/pixel"
	)

	var (
		ns             *corev1.Namespace
		resourceFlavor *kueue.ResourceFlavor
		clusterQueue   *kueue.ClusterQueue
		localQueue     *kueue.LocalQueue
		deviceClasses  []*resourcev1.DeviceClass
		slices         []*resourcev1.ResourceSlice
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.KueueDRAIntegrationPrioritizedListCapacity, true)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(func(c *config.Configuration) {
			c.Resources.DeviceClassMappings = append(c.Resources.DeviceClassMappings,
				config.DeviceClassMapping{
					Name:             pixelResource,
					DeviceClassNames: []corev1.ResourceName{"quadra.netint.com", "logan.netint.com"},
					Sources: []config.DeviceClassSourceConfig{{Capacity: &config.DeviceClassCapacitySource{
						Name:   "pixel",
						Driver: driver,
						DeviceSelector: resourcev1.DeviceSelector{
							CEL: &resourcev1.CELDeviceSelector{Expression: "device.driver == 'netint.com'"},
						},
					}}},
				},
			)
		}))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "dra-pl-cc-")

		deviceClasses = []*resourcev1.DeviceClass{
			testingdra.MakeDeviceClass("quadra.netint.com").CELSelector(`device.attributes["netint.com"].type == "quadra"`).Obj(),
			testingdra.MakeDeviceClass("logan.netint.com").CELSelector(`device.attributes["netint.com"].type == "logan"`).Obj(),
		}
		for _, dc := range deviceClasses {
			behavioral.MustCreate(ctx, k8sClient, dc)
		}

		slices = []*resourcev1.ResourceSlice{
			testingdra.MakeResourceSlice("quadra-slice", driver).
				Pool("quadra-pool", 1, 1).
				Device("quadra-0").Attribute("type", "quadra").
				DeviceCapacity("pixel", "8294400", &resourcev1.CapacityRequestPolicy{
					Default:    new(resource.MustParse("230400")),
					ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("230400")), Step: new(resource.MustParse("230400"))},
				}).
				AllowMultipleAllocations(true).
				Obj(),
			testingdra.MakeResourceSlice("logan-slice", driver).
				Pool("logan-pool", 1, 1).
				Device("logan-0").Attribute("type", "logan").
				DeviceCapacity("pixel", "8294400", &resourcev1.CapacityRequestPolicy{
					Default:    new(resource.MustParse("307200")),
					ValidRange: &resourcev1.CapacityRequestPolicyRange{Min: new(resource.MustParse("307200")), Step: new(resource.MustParse("307200"))},
				}).
				AllowMultipleAllocations(true).
				Obj(),
		}
		for _, slice := range slices {
			behavioral.MustCreate(ctx, k8sClient, slice)
		}

		resourceFlavor = utiltestingapi.MakeResourceFlavor("").GeneratedName("rf-pl-cc-").Obj()
		behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("").GeneratedName("pl-cc-cq-").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
					Resource(pixelResource, "2764800").
					Obj(),
			).Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("pl-cc-lq", ns.Name).
			ClusterQueue(clusterQueue.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
		for _, slice := range slices {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, slice, true)
		}
		for _, dc := range deviceClasses {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, dc, true)
		}
	})

	ginkgo.It("Should charge the capacity the alternatives share once", func() {
		ginkgo.By("Creating a ResourceClaimTemplate asking for 921600 pixels on a Quadra or else on a Logan")
		rct := utiltesting.MakeResourceClaimTemplate("quadra-or-logan", ns.Name).
			DeviceRequests(testingdra.MakeFirstAvailableRequest("encoder",
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{"pixel": "921600"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{"pixel": "921600"}).Obj(),
			).Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, rct)

		ginkgo.By("Creating a workload referencing the template")
		wl := utiltestingapi.MakeWorkload("pl-cc-equal-wl", ns.Name).
			Queue("pl-cc-lq").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).ResourceClaimTemplate("encoder", "quadra-or-logan").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)

		ginkgo.By("Verifying the workload is admitted on the shared capacity, not the sum of the alternatives")
		gomega.Eventually(func(g gomega.Gomega) {
			var updatedWl kueue.Workload
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
			g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
			g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
			pixelUsage := updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage[pixelResource]
			g.Expect(pixelUsage.Cmp(resource.MustParse("921600"))).To(gomega.Equal(0))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should charge the alternative that devices serve when the other has none", func() {
		ginkgo.By("Creating a ResourceClaimTemplate whose first alternative selects no device")
		rct := utiltesting.MakeResourceClaimTemplate("missing-or-logan", ns.Name).
			DeviceRequests(testingdra.MakeFirstAvailableRequest("encoder",
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).
					CELSelector(`device.attributes["netint.com"].type == "none"`).
					CapacityRequests(map[string]string{"pixel": "600000"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{"pixel": "600000"}).Obj(),
			).Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, rct)

		ginkgo.By("Creating a workload referencing the template")
		wl := utiltestingapi.MakeWorkload("pl-cc-fallback-wl", ns.Name).
			Queue("pl-cc-lq").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).ResourceClaimTemplate("encoder", "missing-or-logan").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)

		ginkgo.By("Verifying the workload is admitted on the Logan charge rounded to its RequestPolicy")
		gomega.Eventually(func(g gomega.Gomega) {
			var updatedWl kueue.Workload
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
			g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
			g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
			pixelUsage := updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage[pixelResource]
			g.Expect(pixelUsage.Cmp(resource.MustParse("614400"))).To(gomega.Equal(0))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should reject alternatives rounded to different capacities", func() {
		ginkgo.By("Creating a ResourceClaimTemplate whose request rounds to 691200 pixels on a Quadra and 614400 on a Logan")
		rct := utiltesting.MakeResourceClaimTemplate("quadra-or-logan-unequal", ns.Name).
			DeviceRequests(testingdra.MakeFirstAvailableRequest("encoder",
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{"pixel": "600000"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{"pixel": "600000"}).Obj(),
			).Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, rct)

		ginkgo.By("Creating a workload referencing the template")
		wl := utiltestingapi.MakeWorkload("pl-cc-unequal-wl", ns.Name).
			Queue("pl-cc-lq").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).ResourceClaimTemplate("encoder", "quadra-or-logan-unequal").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)

		ginkgo.By("Verifying the workload is marked as inadmissible")
		gomega.Eventually(func(g gomega.Gomega) {
			var updatedWl kueue.Workload
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
			g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
			g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
				gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
				gomega.HaveField("Status", metav1.ConditionFalse),
				gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
				gomega.HaveField("Message", gomega.ContainSubstring("every alternative must be charged the same capacity as alternative 0")),
			)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should admit a rejected workload once a ResourceSlice change leaves one charge", func() {
		ginkgo.By("Creating a ResourceClaimTemplate whose request rounds to 691200 pixels on a Quadra and 614400 on a Logan")
		rct := utiltesting.MakeResourceClaimTemplate("quadra-or-logan-recharge", ns.Name).
			DeviceRequests(testingdra.MakeFirstAvailableRequest("encoder",
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{"pixel": "600000"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{"pixel": "600000"}).Obj(),
			).Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, rct)

		ginkgo.By("Creating a workload referencing the template")
		wl := utiltestingapi.MakeWorkload("pl-cc-recharge-wl", ns.Name).
			Queue("pl-cc-lq").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).ResourceClaimTemplate("encoder", "quadra-or-logan-recharge").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)

		ginkgo.By("Verifying the workload is rejected for the differing charges")
		gomega.Eventually(func(g gomega.Gomega) {
			var updatedWl kueue.Workload
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
			g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
				gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
				gomega.HaveField("Status", metav1.ConditionFalse),
				gomega.HaveField("Message", gomega.ContainSubstring("every alternative must be charged the same capacity as alternative 0")),
			)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Deleting the Quadra ResourceSlice")
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, slices[0], true)

		ginkgo.By("Verifying the workload is admitted on the Logan charge")
		gomega.Eventually(func(g gomega.Gomega) {
			var updatedWl kueue.Workload
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
			g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeTrue())
			g.Expect(updatedWl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
			pixelUsage := updatedWl.Status.Admission.PodSetAssignments[0].ResourceUsage[pixelResource]
			g.Expect(pixelUsage.Cmp(resource.MustParse("614400"))).To(gomega.Equal(0))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should reject capacity-backed alternatives when KueueDRAIntegrationPrioritizedListCapacity is disabled", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.KueueDRAIntegrationPrioritizedListCapacity, false)

		ginkgo.By("Creating a ResourceClaimTemplate asking for 921600 pixels on a Quadra or else on a Logan")
		rct := utiltesting.MakeResourceClaimTemplate("quadra-or-logan-gate-off", ns.Name).
			DeviceRequests(testingdra.MakeFirstAvailableRequest("encoder",
				testingdra.MakeDeviceSubRequest("quadra", "quadra.netint.com", 1).CapacityRequests(map[string]string{"pixel": "921600"}).Obj(),
				testingdra.MakeDeviceSubRequest("logan", "logan.netint.com", 1).CapacityRequests(map[string]string{"pixel": "921600"}).Obj(),
			).Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, rct)

		ginkgo.By("Creating a workload referencing the template")
		wl := utiltestingapi.MakeWorkload("pl-cc-gate-off-wl", ns.Name).
			Queue("pl-cc-lq").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).ResourceClaimTemplate("encoder", "quadra-or-logan-gate-off").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)

		ginkgo.By("Verifying the workload is marked as inadmissible")
		gomega.Eventually(func(g gomega.Gomega) {
			var updatedWl kueue.Workload
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
			g.Expect(workload.HasQuotaReservation(&updatedWl)).To(gomega.BeFalse())
			g.Expect(updatedWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
				gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
				gomega.HaveField("Status", metav1.ConditionFalse),
				gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
				gomega.HaveField("Message", gomega.ContainSubstring("a counter-backed or capacity-backed DeviceClass is not supported for firstAvailable")),
			)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})
