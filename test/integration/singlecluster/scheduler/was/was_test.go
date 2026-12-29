//go:build !exclude_scheduler_library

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

package was

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("WAS Simulator", ginkgo.Label("feature:scheduler-library"), func() {
	var ns *corev1.Namespace

	ginkgo.BeforeEach(func() {
		ns = &corev1.Namespace{}
		ns.GenerateName = "was-"
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.When("DRA device feasibility filters nodes", func() {
		var (
			topology      *kueue.Topology
			tasFlavor     *kueue.ResourceFlavor
			clusterQueue  *kueue.ClusterQueue
			localQueue    *kueue.LocalQueue
			deviceClass   *resourceapi.DeviceClass
			extendedClass *resourceapi.DeviceClass
			claimTemplate *resourceapi.ResourceClaimTemplate
			tooBigClaim   *resourceapi.ResourceClaimTemplate
			tolerantClaim *resourceapi.ResourceClaimTemplate
			nodes         []corev1.Node
			gpuSlice      *resourceapi.ResourceSlice
		)

		ginkgo.BeforeEach(func() {
			nodes = []corev1.Node{
				*testingnode.MakeNode("was-n1").
					Label("node-group", "was-dra").
					Label(utiltesting.DefaultBlockTopologyLevel, "b1").
					Label(utiltesting.DefaultRackTopologyLevel, "r1").
					Label(corev1.LabelHostname, "was-n1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("was-n2").
					Label("node-group", "was-dra").
					Label(utiltesting.DefaultBlockTopologyLevel, "b1").
					Label(utiltesting.DefaultRackTopologyLevel, "r2").
					Label(corev1.LabelHostname, "was-n2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			}
			integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

			deviceClass = testingdra.MakeDeviceClass("gpu.test.com").Obj()
			gomega.Expect(k8sClient.Create(ctx, deviceClass)).To(gomega.Succeed())

			// Declares an extended resource instead of being named by a claim. It
			// carries no selectors, so it draws on the same devices as the class above.
			extendedClass = testingdra.MakeDeviceClass("gpu-extended.test.com").
				ExtendedResourceName("test.com/gpu").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, extendedClass)).To(gomega.Succeed())

			// The GPUs sit on was-n2 on purpose. TAS breaks ties by level values,
			// so it picks was-n1 on its own; asserting was-n2 therefore fails
			// unless DRA feasibility actively steered the assignment.
			gpuSlice = testingdra.MakeResourceSlice("was-n2-gpus", "gpu.test.com").
				NodeName("was-n2").
				Pool("was-n2-gpu-pool", 1, 1).
				Device("gpu-0").
				Device("gpu-1").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, gpuSlice)).To(gomega.Succeed())

			topology = utiltestingapi.MakeDefaultThreeLevelTopology("was-dra-topology")
			gomega.Expect(k8sClient.Create(ctx, topology)).To(gomega.Succeed())

			tasFlavor = utiltestingapi.MakeResourceFlavor("was-dra-flavor").
				NodeLabel("node-group", "was-dra").
				TopologyName("was-dra-topology").Obj()
			gomega.Expect(k8sClient.Create(ctx, tasFlavor)).To(gomega.Succeed())

			clusterQueue = utiltestingapi.MakeClusterQueue("was-dra-cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
					Resource(corev1.ResourceCPU, "10").
					Resource("test-gpus", "4").
					Resource("test.com/gpu", "4").
					Obj()).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

			claimTemplate = utiltesting.MakeResourceClaimTemplate("gpu-claim", ns.Name).
				DeviceRequest("gpu", "gpu.test.com", 1).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, claimTemplate)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				var rct resourceapi.ResourceClaimTemplate
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claimTemplate), &rct)).To(gomega.Succeed())
			}).Should(gomega.Succeed())

			// Three devices: within the ClusterQueue's quota of four, but more
			// than any single node publishes, so only feasibility can reject it.
			tooBigClaim = utiltesting.MakeResourceClaimTemplate("gpu-claim-too-big", ns.Name).
				DeviceRequest("gpu", "gpu.test.com", 3).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, tooBigClaim)).To(gomega.Succeed())

			// Tolerates the taint the DeviceTaintRule cases below apply.
			tolerantClaim = utiltesting.MakeResourceClaimTemplate("gpu-claim-tolerant", ns.Name).
				DeviceRequest("gpu", "gpu.test.com", 1).
				WithToleration("test.com/maintenance", resourceapi.DeviceTaintEffectNoSchedule).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, tolerantClaim)

			localQueue = utiltestingapi.MakeLocalQueue("was-dra-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, claimTemplate)).Should(gomega.Succeed())
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, tooBigClaim)).Should(gomega.Succeed())
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, tolerantClaim)).Should(gomega.Succeed())
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, gpuSlice, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, extendedClass, true)
			for _, node := range nodes {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
			}
		})

		// was-n2 has GPUs (ResourceSlice published), was-n1 does not.
		// DRA feasibility filters was-n1 because it has no matching devices.
		// Without KueueDRADeviceFeasibility, both nodes pass feasibility and
		// TAS falls back to was-n1.
		ginkgo.It("should assign DRA workload only to the node with matching devices", func() {
			wl := utiltestingapi.MakeWorkload("wl-dra", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					ResourceClaimTemplate("gpu", "gpu-claim").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			ta := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
			gomega.Expect(ta.Domains).To(gomega.HaveLen(1))
			gomega.Expect(ta.Domains[0].Values).To(gomega.ContainElement("was-n2"))
		})

		// The Pod names no claim: kube-scheduler would create one for the extended
		// resource only after admission. Feasibility has to derive it, or was-n1 wins
		// the tie and the Pods never run.
		ginkgo.It("should assign an extended resource workload only to the node with matching devices", func() {
			wl := utiltestingapi.MakeWorkload("wl-dra-extended", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Request("test.com/gpu", "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			ta := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
			gomega.Expect(ta.Domains).To(gomega.HaveLen(1))
			gomega.Expect(ta.Domains[0].Values).To(gomega.ContainElement("was-n2"))
		})

		// The first Workload's domain usage is rebuilt from its PodSet template once it
		// is admitted. Counting its extended resource there would leave the domain
		// short of a resource the Node never advertised, stranding the second.
		ginkgo.It("should admit a second extended resource workload to the same node", func() {
			var wls []*kueue.Workload
			for _, name := range []string{"wl-dra-ext-1", "wl-dra-ext-2"} {
				wl := utiltestingapi.MakeWorkload(name, ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Request("test.com/gpu", "1").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
				wls = append(wls, wl)
			}
			for _, wl := range wls {
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				ta := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
				gomega.Expect(ta.Domains[0].Values).To(gomega.ContainElement("was-n2"))
			}
		})

		// was-n3 and was-n4 each publish one test.com/gpu through a device plugin, so TAS
		// counts the device from the Node instead of leaving it to the device check. The
		// PodSets select only these two, so neither can fall back on was-n2's DRA devices
		// while a node is still missing from the cache.
		ginkgo.It("should not place two PodSets on the only device a device plugin publishes", func() {
			pluginNodes := []corev1.Node{
				*testingnode.MakeNode("was-n3").
					Label("node-group", "was-dra").
					Label("gpu-source", "device-plugin").
					Label(utiltesting.DefaultBlockTopologyLevel, "b1").
					Label(utiltesting.DefaultRackTopologyLevel, "r3").
					Label(corev1.LabelHostname, "was-n3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
						"test.com/gpu":        resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("was-n4").
					Label("node-group", "was-dra").
					Label("gpu-source", "device-plugin").
					Label(utiltesting.DefaultBlockTopologyLevel, "b1").
					Label(utiltesting.DefaultRackTopologyLevel, "r4").
					Label(corev1.LabelHostname, "was-n4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
						"test.com/gpu":        resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			}
			integration.CreateNodesWithStatus(ctx, k8sClient, pluginNodes)
			ginkgo.DeferCleanup(func() {
				for _, node := range pluginNodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
				}
			})

			wl := utiltestingapi.MakeWorkload("wl-dra-ext-podsets", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("first", 1).
						Request(corev1.ResourceCPU, "1").
						Request("test.com/gpu", "1").
						NodeSelector(map[string]string{"gpu-source": "device-plugin"}).
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj(),
					*utiltestingapi.MakePodSet("second", 1).
						Request(corev1.ResourceCPU, "1").
						Request("test.com/gpu", "1").
						NodeSelector(map[string]string{"gpu-source": "device-plugin"}).
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			// TAS breaks the tie on was-n3, so the second PodSet has to go to was-n4.
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			first := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
			gomega.Expect(first.Domains).To(gomega.HaveLen(1))
			gomega.Expect(first.Domains[0].Values).To(gomega.ContainElement("was-n3"))
			second := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment)
			gomega.Expect(second.Domains).To(gomega.HaveLen(1))
			gomega.Expect(second.Domains[0].Values).To(gomega.ContainElement("was-n4"))
		})

		// was-n5 publishes two test.com/gpu through a device plugin and is the only node the
		// PodSets select, so it takes one Pod of each. Its replacements publish one each, so
		// the second PodSet gets its own node only if the device the first took is counted.
		ginkgo.It("should not place two replaced PodSets on the only device a device plugin publishes", func() {
			// The first attempt may run before the replacement nodes exist and must not evict.
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFailedNodeReplacementFailFast, false)
			failedNode := testingnode.MakeNode("was-n5").
				Label("node-group", "was-dra").
				Label("gpu-source", "device-plugin").
				Label(utiltesting.DefaultBlockTopologyLevel, "b1").
				Label(utiltesting.DefaultRackTopologyLevel, "r5").
				Label(corev1.LabelHostname, "was-n5").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
					"test.com/gpu":        resource.MustParse("2"),
				}).
				Ready().
				Obj()
			integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*failedNode})
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, failedNode, true)
			})

			wl := utiltestingapi.MakeWorkload("wl-dra-ext-replaced", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("first", 1).
						Request(corev1.ResourceCPU, "1").
						Request("test.com/gpu", "1").
						NodeSelector(map[string]string{"gpu-source": "device-plugin"}).
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj(),
					*utiltestingapi.MakePodSet("second", 1).
						Request(corev1.ResourceCPU, "1").
						Request("test.com/gpu", "1").
						NodeSelector(map[string]string{"gpu-source": "device-plugin"}).
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			for _, psa := range wl.Status.Admission.PodSetAssignments {
				gomega.Expect(utiltas.InternalFrom(psa.TopologyAssignment).Domains).To(gomega.ConsistOf(
					utiltas.TopologyDomainAssignment{Count: 1, Values: []string{"was-n5"}},
				))
			}

			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, failedNode, true)
			behavioral.ExpectAdmittedWorkloadWithUnhealthyNodes(ctx, k8sClient, wl, "was-n5")

			replacementNodes := []corev1.Node{
				*testingnode.MakeNode("was-n3").
					Label("node-group", "was-dra").
					Label("gpu-source", "device-plugin").
					Label(utiltesting.DefaultBlockTopologyLevel, "b1").
					Label(utiltesting.DefaultRackTopologyLevel, "r3").
					Label(corev1.LabelHostname, "was-n3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
						"test.com/gpu":        resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("was-n4").
					Label("node-group", "was-dra").
					Label("gpu-source", "device-plugin").
					Label(utiltesting.DefaultBlockTopologyLevel, "b1").
					Label(utiltesting.DefaultRackTopologyLevel, "r4").
					Label(corev1.LabelHostname, "was-n4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
						"test.com/gpu":        resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			}
			integration.CreateNodesWithStatus(ctx, k8sClient, replacementNodes)
			ginkgo.DeferCleanup(func() {
				for _, node := range replacementNodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
				}
			})

			// TAS breaks the tie on was-n3, so the second PodSet has to go to was-n4.
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				g.Expect(wl.Status.UnhealthyNodes).To(gomega.BeEmpty())
				first := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
				g.Expect(first.Domains).To(gomega.HaveLen(1))
				g.Expect(first.Domains[0].Values).To(gomega.ContainElement("was-n3"))
				second := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment)
				g.Expect(second.Domains).To(gomega.HaveLen(1))
				g.Expect(second.Domains[0].Values).To(gomega.ContainElement("was-n4"))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeNil())
		})

		// was-n3 publishes one test.com/gpu through a device plugin, and was-n4 joins only once
		// the slice holds was-n3, which also wins the tie for the added Pod. While the slice
		// grows, its cached usage is set aside and the Pod it keeps is counted again, so the
		// added Pod goes to was-n4 only if that recount includes the device.
		ginkgo.It("should not scale a slice up onto the device its retained Pod holds", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
			retainedNode := testingnode.MakeNode("was-n3").
				Label("node-group", "was-dra").
				Label("gpu-source", "device-plugin").
				Label(utiltesting.DefaultBlockTopologyLevel, "b1").
				Label(utiltesting.DefaultRackTopologyLevel, "r3").
				Label(corev1.LabelHostname, "was-n3").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
					"test.com/gpu":        resource.MustParse("1"),
				}).
				Ready().
				Obj()
			integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*retainedNode})
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, retainedNode, true)
			})

			old := utiltestingapi.MakeWorkload("wl-dra-ext-slice", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Request("test.com/gpu", "1").
					NodeSelector(map[string]string{"gpu-source": "device-plugin"}).
					UnconstrainedTopologyRequest().
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, old)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, old)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), old)).To(gomega.Succeed())
			gomega.Expect(utiltas.InternalFrom(old.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.ConsistOf(
				utiltas.TopologyDomainAssignment{Count: 1, Values: []string{"was-n3"}},
			))

			spareNode := testingnode.MakeNode("was-n4").
				Label("node-group", "was-dra").
				Label("gpu-source", "device-plugin").
				Label(utiltesting.DefaultBlockTopologyLevel, "b1").
				Label(utiltesting.DefaultRackTopologyLevel, "r4").
				Label(corev1.LabelHostname, "was-n4").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
					"test.com/gpu":        resource.MustParse("1"),
				}).
				Ready().
				Obj()
			integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*spareNode})
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spareNode, true)
			})

			grown := utiltestingapi.MakeWorkload("wl-dra-ext-slice-grown", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(old))).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					Request(corev1.ResourceCPU, "1").
					Request("test.com/gpu", "1").
					NodeSelector(map[string]string{"gpu-source": "device-plugin"}).
					UnconstrainedTopologyRequest().
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, grown)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, grown)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(grown), grown)).To(gomega.Succeed())
			gomega.Expect(utiltas.InternalFrom(grown.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.ConsistOf(
				utiltas.TopologyDomainAssignment{Count: 1, Values: []string{"was-n3"}},
				utiltas.TopologyDomainAssignment{Count: 1, Values: []string{"was-n4"}},
			))
		})

		ginkgo.It("should not admit a DRA workload when no node has enough devices", func() {
			wl := utiltestingapi.MakeWorkload("wl-dra-too-big", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					ResourceClaimTemplate("gpu", "gpu-claim-too-big").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)

			ginkgo.By("reporting the devices as the reason, not a generic no-fit", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					read := kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &read)).To(gomega.Succeed())
					cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
					g.Expect(cond).NotTo(gomega.BeNil())
					g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
					g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed))
					g.Expect(cond.Message).To(gomega.ContainSubstring("draNoFit"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		// was-n2 can serve one Pod, so a check of one Pod keeps it, but its two
		// devices cannot serve three.
		ginkgo.It("should not admit more Pods on a node than its devices can take", func() {
			wl := utiltestingapi.MakeWorkload("wl-dra-count", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Request(corev1.ResourceCPU, "1").
					ResourceClaimTemplate("gpu", "gpu-claim").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
			gomega.Eventually(func(g gomega.Gomega) {
				read := kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &read)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
				// Both nodes are seen, and was-n2 passes the check of one Pod.
				g.Expect(cond.Message).To(gomega.ContainSubstring("Total nodes: 2; excluded: draNoFit: 1"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// No kube-scheduler runs here, so the first Workload's claims are never
		// allocated. Its devices are taken only because Kueue promised them.
		ginkgo.It("should not admit a Workload onto devices promised to an admitted one", func() {
			first := utiltestingapi.MakeWorkload("wl-dra-promised", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					Request(corev1.ResourceCPU, "1").
					ResourceClaimTemplate("gpu", "gpu-claim").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, first)).To(gomega.Succeed())
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, first)

			second := utiltestingapi.MakeWorkload("wl-dra-second", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					ResourceClaimTemplate("gpu", "gpu-claim").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, second)).To(gomega.Succeed())
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, second)
			gomega.Eventually(func(g gomega.Gomega) {
				read := kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(second), &read)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed))
				g.Expect(cond.Message).To(gomega.ContainSubstring("draNoFit: 2"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// Later scheduling cycles must not admit it onto the promised devices either.
			gomega.Consistently(func(g gomega.Gomega) {
				read := kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(second), &read)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(read.Status.Conditions, kueue.WorkloadQuotaReserved)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		// The quota covers both Workloads, so only the devices make the second
		// one preempt, and it fits only if the preemption gives them back.
		ginkgo.When("a ClusterQueue preempts lower-priority Workloads", func() {
			var (
				preemptingCQ *kueue.ClusterQueue
				preemptingLQ *kueue.LocalQueue
			)

			ginkgo.BeforeEach(func() {
				preemptingCQ = utiltestingapi.MakeClusterQueue("was-dra-preempting-cq").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
						Resource(corev1.ResourceCPU, "10").
						Resource("test-gpus", "4").
						Resource("test.com/gpu", "4").
						Obj()).
					Obj()
				behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, preemptingCQ)
				preemptingLQ = utiltestingapi.MakeLocalQueue("was-dra-preempting-lq", ns.Name).
					ClusterQueue(preemptingCQ.Name).Obj()
				behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, preemptingLQ)
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, preemptingLQ)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, preemptingCQ, true)
			})

			ginkgo.It("should preempt the Workload holding the devices and admit on them", func() {
				low := utiltestingapi.MakeWorkload("wl-dra-low", ns.Name).
					Queue(kueue.LocalQueueName(preemptingLQ.Name)).
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
						Request(corev1.ResourceCPU, "1").
						ResourceClaimTemplate("gpu", "gpu-claim").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				gomega.Expect(k8sClient.Create(ctx, low)).To(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, low)

				high := utiltestingapi.MakeWorkload("wl-dra-high", ns.Name).
					Queue(kueue.LocalQueueName(preemptingLQ.Name)).
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						ResourceClaimTemplate("gpu", "gpu-claim").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				gomega.Expect(k8sClient.Create(ctx, high)).To(gomega.Succeed())

				behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, low)
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, low)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, high)

				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(high), high)).To(gomega.Succeed())
				ta := utiltas.InternalFrom(high.Status.Admission.PodSetAssignments[0].TopologyAssignment)
				gomega.Expect(ta.Domains[0].Values).To(gomega.ContainElement("was-n2"))
			})
		})

		// The taint is on the devices, not the node, so only the DRA check can see it.
		ginkgo.When("a DeviceTaintRule taints the only node with devices", func() {
			var taintRule *resourceapi.DeviceTaintRule

			ginkgo.BeforeEach(func() {
				taintRule = utiltesting.MakeDeviceTaintRule("was-dra-maintenance", "test.com/maintenance").
					Driver("gpu.test.com").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, taintRule)
				// The rule's name repeats across specs, so wait for this rule, not a previous one.
				gomega.Eventually(func(g gomega.Gomega) {
					var cached resourceapi.DeviceTaintRule
					g.Expect(managerClient.Get(ctx, client.ObjectKeyFromObject(taintRule), &cached)).To(gomega.Succeed())
					g.Expect(cached.UID).To(gomega.Equal(taintRule.UID))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.AfterEach(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, taintRule, true)
			})

			ginkgo.It("should not admit a DRA workload that does not tolerate the taint", func() {
				wl := utiltestingapi.MakeWorkload("wl-dra-tainted", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						ResourceClaimTemplate("gpu", "gpu-claim").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)

				ginkgo.By("reporting the devices as the reason, not a generic no-fit", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						read := kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &read)).To(gomega.Succeed())
						cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(cond).NotTo(gomega.BeNil())
						g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(cond.Message).To(gomega.ContainSubstring("draNoFit"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("should admit a DRA workload whose claim tolerates the taint", func() {
				wl := utiltestingapi.MakeWorkload("wl-dra-tolerant", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						ResourceClaimTemplate("gpu", "gpu-claim-tolerant").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				ta := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
				gomega.Expect(ta.Domains).To(gomega.HaveLen(1))
				gomega.Expect(ta.Domains[0].Values).To(gomega.ContainElement("was-n2"))
			})

			ginkgo.It("should admit a pending DRA workload once the rule is deleted", func() {
				wl := utiltestingapi.MakeWorkload("wl-dra-untainted", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						ResourceClaimTemplate("gpu", "gpu-claim").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				ginkgo.By("waiting for the devices to reject it", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						read := kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &read)).To(gomega.Succeed())
						cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(cond).NotTo(gomega.BeNil())
						g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(cond.Message).To(gomega.ContainSubstring("draNoFit"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, taintRule, true)

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			})
		})

		// Nothing else changes after the rejection, so only the DRA event can requeue the Workload.
		ginkgo.When("the devices a pending DRA workload needs become available", func() {
			var (
				extraSlice *resourceapi.ResourceSlice
				heldClaim  *resourceapi.ResourceClaim
			)

			ginkgo.BeforeEach(func() {
				extraSlice, heldClaim = nil, nil
			})

			ginkgo.AfterEach(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, heldClaim, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, extraSlice, true)
			})

			ginkgo.It("should admit it once a ResourceSlice publishes more devices", func() {
				wl := utiltestingapi.MakeWorkload("wl-dra-more-devices", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						ResourceClaimTemplate("gpu", "gpu-claim-too-big").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				ginkgo.By("waiting for the devices to reject it", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						read := kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &read)).To(gomega.Succeed())
						cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(cond).NotTo(gomega.BeNil())
						g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(cond.Message).To(gomega.ContainSubstring("draNoFit"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				extraSlice = testingdra.MakeResourceSlice("was-n2-more-gpus", "gpu.test.com").
					NodeName("was-n2").
					Pool("was-n2-more-gpu-pool", 1, 1).
					Device("gpu-2").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, extraSlice)

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			})

			ginkgo.It("should admit it once a ResourceSlice update adds devices", func() {
				wl := utiltestingapi.MakeWorkload("wl-dra-updated-slice", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						ResourceClaimTemplate("gpu", "gpu-claim-too-big").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				ginkgo.By("waiting for the devices to reject it", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						read := kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &read)).To(gomega.Succeed())
						cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(cond).NotTo(gomega.BeNil())
						g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(cond.Message).To(gomega.ContainSubstring("draNoFit"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gpuSlice), gpuSlice)).To(gomega.Succeed())
					gpuSlice.Spec.Devices = testingdra.MakeResourceSlice(gpuSlice.Name, "gpu.test.com").
						Device("gpu-0").
						Device("gpu-1").
						Device("gpu-2").
						Obj().Spec.Devices
					g.Expect(k8sClient.Update(ctx, gpuSlice)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			})

			ginkgo.It("should admit it once a ResourceClaim releases its devices", func() {
				heldClaim = utiltesting.MakeResourceClaim("was-held", ns.Name).DeviceRequest("gpu", "gpu.test.com", 2).Obj()
				behavioral.MustCreate(ctx, k8sClient, heldClaim)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(heldClaim), heldClaim)).To(gomega.Succeed())
					heldClaim.Status = utiltesting.MakeResourceClaim("was-held", ns.Name).
						Allocated("gpu", "gpu.test.com", "was-n2-gpu-pool", "gpu-0", "gpu-1").
						Obj().Status
					g.Expect(k8sClient.Status().Update(ctx, heldClaim)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					var cached resourceapi.ResourceClaim
					g.Expect(managerClient.Get(ctx, client.ObjectKeyFromObject(heldClaim), &cached)).To(gomega.Succeed())
					g.Expect(cached.Status.Allocation).NotTo(gomega.BeNil())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				wl := utiltestingapi.MakeWorkload("wl-dra-released", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						ResourceClaimTemplate("gpu", "gpu-claim").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				ginkgo.By("waiting for the devices to reject it", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						read := kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &read)).To(gomega.Succeed())
						cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(cond).NotTo(gomega.BeNil())
						g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(cond.Message).To(gomega.ContainSubstring("draNoFit"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(heldClaim), heldClaim)).To(gomega.Succeed())
					heldClaim.Status.Allocation = nil
					g.Expect(k8sClient.Status().Update(ctx, heldClaim)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			})

			ginkgo.It("should admit it once the DeviceClass selects the devices", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deviceClass), deviceClass)).To(gomega.Succeed())
					deviceClass.Spec.Selectors = testingdra.MakeDeviceClass(deviceClass.Name).CELSelector(`device.driver == "other.test.com"`).Obj().Spec.Selectors
					g.Expect(k8sClient.Update(ctx, deviceClass)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					var cached resourceapi.DeviceClass
					g.Expect(managerClient.Get(ctx, client.ObjectKeyFromObject(deviceClass), &cached)).To(gomega.Succeed())
					g.Expect(cached.Spec.Selectors).To(gomega.HaveLen(1))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				wl := utiltestingapi.MakeWorkload("wl-dra-reselected", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						ResourceClaimTemplate("gpu", "gpu-claim").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				ginkgo.By("waiting for the devices to reject it", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						read := kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &read)).To(gomega.Succeed())
						cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(cond).NotTo(gomega.BeNil())
						g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(cond.Message).To(gomega.ContainSubstring("draNoFit"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deviceClass), deviceClass)).To(gomega.Succeed())
					deviceClass.Spec.Selectors = nil
					g.Expect(k8sClient.Update(ctx, deviceClass)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			})

			// Of two DeviceClasses for one extended resource the newer resolves, so deleting it
			// switches the Workload to the other one.
			ginkgo.It("should admit it once the DeviceClass it resolved to is deleted", func() {
				brokenClass := testingdra.MakeDeviceClass("gpu-extended-broken.test.com").
					ExtendedResourceName("test.com/gpu").
					CELSelector(`device.driver == "other.test.com"`).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, brokenClass)
				gomega.Eventually(func(g gomega.Gomega) {
					var cached resourceapi.DeviceClass
					g.Expect(managerClient.Get(ctx, client.ObjectKeyFromObject(brokenClass), &cached)).To(gomega.Succeed())
					g.Expect(cached.UID).To(gomega.Equal(brokenClass.UID))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				wl := utiltestingapi.MakeWorkload("wl-dra-ext-reresolved", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Request("test.com/gpu", "1").
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
				ginkgo.By("waiting for the devices to reject it", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						read := kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &read)).To(gomega.Succeed())
						cond := apimeta.FindStatusCondition(read.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(cond).NotTo(gomega.BeNil())
						g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(cond.Message).To(gomega.ContainSubstring("draNoFit"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				// Creating the class requeues too, a batch period later, so hold on until that
				// retry has run with the class still there.
				gomega.Consistently(func(g gomega.Gomega) {
					read := kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &read)).To(gomega.Succeed())
					g.Expect(apimeta.IsStatusConditionTrue(read.Status.Conditions, kueue.WorkloadQuotaReserved)).To(gomega.BeFalse())
				}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, brokenClass, true)

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			})
		})

		ginkgo.It("should admit non-DRA workloads to any node", func() {
			wl := utiltestingapi.MakeWorkload("wl-no-dra", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		})
	})

	ginkgo.When("host ports filter nodes", func() {
		var (
			topology     *kueue.Topology
			tasFlavor    *kueue.ResourceFlavor
			clusterQueue *kueue.ClusterQueue
			localQueue   *kueue.LocalQueue
			nodes        []corev1.Node
		)

		ginkgo.BeforeEach(func() {
			nodes = []corev1.Node{
				*testingnode.MakeNode("was-n1").
					Label("node-group", "was-ports").
					Label(utiltesting.DefaultBlockTopologyLevel, "b1").
					Label(utiltesting.DefaultRackTopologyLevel, "r1").
					Label(corev1.LabelHostname, "was-n1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("was-n2").
					Label("node-group", "was-ports").
					Label(utiltesting.DefaultBlockTopologyLevel, "b1").
					Label(utiltesting.DefaultRackTopologyLevel, "r2").
					Label(corev1.LabelHostname, "was-n2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			}
			integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

			// A Pod outside Kueue holds hostPort 8080 on was-n1, the node TAS
			// picks on its own. It is created before the queues so that its
			// tracking by the simulator doesn't race the Workload's admission.
			holder := testingpod.MakePod("port-holder", ns.Name).
				NodeName("was-n1").
				Port(8080, 8080, corev1.ProtocolTCP).
				TerminationGracePeriod(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, holder)
			gomega.Eventually(func(g gomega.Gomega) {
				var cached corev1.Pod
				g.Expect(managerClient.Get(ctx, client.ObjectKeyFromObject(holder), &cached)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			topology = utiltestingapi.MakeDefaultThreeLevelTopology("was-ports-topology")
			gomega.Expect(k8sClient.Create(ctx, topology)).To(gomega.Succeed())

			tasFlavor = utiltestingapi.MakeResourceFlavor("was-ports-flavor").
				NodeLabel("node-group", "was-ports").
				TopologyName("was-ports-topology").Obj()
			gomega.Expect(k8sClient.Create(ctx, tasFlavor)).To(gomega.Succeed())

			clusterQueue = utiltestingapi.MakeClusterQueue("was-ports-cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
					Resource(corev1.ResourceCPU, "10").
					Obj()).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("was-ports-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
			for _, node := range nodes {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
			}
		})

		ginkgo.It("should assign the workload to another node when its hostPort is taken", func() {
			wl := utiltestingapi.MakeWorkload("wl-port-taken", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Containers(*utiltesting.MakeContainer().
						Name("c").
						WithResourceReq(corev1.ResourceCPU, "1").
						Port(8080, 8080, corev1.ProtocolTCP).
						Obj()).
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			ta := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
			gomega.Expect(ta.Domains[0].Values).To(gomega.ContainElement("was-n2"))
		})

		ginkgo.It("should assign the workload to was-n1 when its hostPort is free", func() {
			wl := utiltestingapi.MakeWorkload("wl-port-free", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Containers(*utiltesting.MakeContainer().
						Name("c").
						WithResourceReq(corev1.ResourceCPU, "1").
						Port(9090, 9090, corev1.ProtocolTCP).
						Obj()).
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			ta := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
			gomega.Expect(ta.Domains[0].Values).To(gomega.ContainElement("was-n1"))
		})
	})
})
