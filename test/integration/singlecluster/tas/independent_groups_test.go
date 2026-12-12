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

package tas

import (
	"fmt"
	"strconv"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Independent PodSet topology groups", func() {
	const zone, rack = "example.org/zone", "example.org/rack"
	var (
		ns       *corev1.Namespace
		nodes    []corev1.Node
		topology *kueue.Topology
		flavor   *kueue.ResourceFlavor
		cq       *kueue.ClusterQueue
		lq       *kueue.LocalQueue
		wl       *kueue.Workload
	)
	ginkgo.BeforeEach(func() {
		ns = nil
		if features.Enabled(features.SchedulerLibraryIntegration) {
			ginkgo.Skip("independent groups currently support the native TAS fitter only")
		}
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASIndependentPodSetGroups, true)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASNodeFeasibilityForAllLevels, true)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup())
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "independent-tas-")
		nodes = []corev1.Node{
			*testingnode.MakeNode("independent-n1").Label("example.org/pool", "independent").Label(zone, "z1").Label(rack, "r1").
				StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourcePods: resource.MustParse("30")}).Ready().Obj(),
			*testingnode.MakeNode("independent-n2").Label("example.org/pool", "independent").Label(zone, "z1").Label(rack, "r2").
				StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("30")}).Ready().Obj(),
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
		topology = utiltestingapi.MakeTopology("independent-topology").Levels(zone, rack).Obj()
		behavioral.MustCreate(ctx, k8sClient, topology)
		flavor = utiltestingapi.MakeResourceFlavor("independent-flavor").NodeLabel("example.org/pool", "independent").TopologyName(topology.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)
		cq = utiltestingapi.MakeClusterQueue("independent-cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "40").Obj()).Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)
		lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
		wl = utiltestingapi.MakeWorkload("pair", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).PodSets(
			*utiltestingapi.MakePodSet("first", 16).Request(corev1.ResourceCPU, "1").PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
				RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone).Obj(),
			*utiltestingapi.MakePodSet("second", 4).Request(corev1.ResourceCPU, "1").PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
				RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone).Obj(),
		).Obj()
	})
	ginkgo.AfterEach(func() {
		if ns == nil {
			return
		}
		gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for i := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
		}
	})

	ginkgo.It("should place sixteen and four Pods in separate racks in one zone and preserve member-local replacement indices", func() {
		behavioral.MustCreate(ctx, k8sClient, wl)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
		gomega.Expect(podSetAssignmentByName(wl, "first").TopologyAssignment).To(gomega.BeComparableTo(
			utiltestingapi.MakeTopologyAssignment([]string{zone, rack}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"z1", "r1"}, 16).Obj()).Obj()))
		gomega.Expect(podSetAssignmentByName(wl, "second").TopologyAssignment).To(gomega.BeComparableTo(
			utiltestingapi.MakeTopologyAssignment([]string{zone, rack}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"z1", "r2"}, 4).Obj()).Obj()))

		for _, member := range []struct {
			name, rack string
			last       int
		}{{"first", "r1", 15}, {"second", "r2", 3}} {
			for _, index := range []int{0, member.last} {
				pod := testingpod.MakePod(fmt.Sprintf("%s-%d", member.name, index), ns.Name).
					Annotation(kueue.WorkloadAnnotation, wl.Name).
					Annotation(kueue.PodSetRequiredTopologyAnnotation, rack).
					Label(constants.PodSetLabel, member.name).
					Label(batchv1.JobCompletionIndexAnnotation, strconv.Itoa(index)).
					TopologySchedulingGate().Obj()
				behavioral.MustCreate(ctx, k8sClient, pod)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
					g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
					g.Expect(pod.Spec.NodeSelector).To(gomega.HaveKeyWithValue(zone, "z1"))
					g.Expect(pod.Spec.NodeSelector).To(gomega.HaveKeyWithValue(rack, member.rack))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}
		}
		original := testingpod.MakePod("first-15", ns.Name).Obj()
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, original, true)
		replacement := testingpod.MakePod("first-15-replacement", ns.Name).
			Annotation(kueue.WorkloadAnnotation, wl.Name).Annotation(kueue.PodSetRequiredTopologyAnnotation, rack).
			Label(constants.PodSetLabel, "first").Label(batchv1.JobCompletionIndexAnnotation, "15").TopologySchedulingGate().Obj()
		behavioral.MustCreate(ctx, k8sClient, replacement)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), replacement)).To(gomega.Succeed())
			g.Expect(replacement.Spec.SchedulingGates).To(gomega.BeEmpty())
			g.Expect(replacement.Spec.NodeSelector).To(gomega.HaveKeyWithValue(rack, "r1"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should reject member changes before reservation and assignment changes after reservation", func() {
		wl.Spec.Active = new(false)
		behavioral.MustCreate(ctx, k8sClient, wl)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			changed := wl.DeepCopy()
			changed.Spec.PodSets[0].Count++
			g.Expect(k8sClient.Update(ctx, changed)).To(gomega.MatchError(gomega.ContainSubstring("field is immutable")))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			wl.Spec.Active = new(true)
			g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
			changed := wl.DeepCopy()
			podSetAssignmentByName(changed, "first").TopologyAssignment =
				utiltestingapi.MakeTopologyAssignment([]string{zone, rack}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"z1", "r2"}, 16).Obj()).Obj()
			g.Expect(k8sClient.Status().Update(ctx, changed)).To(gomega.MatchError(gomega.ContainSubstring("field is immutable")))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should admit a single-member group", func() {
		wl.Spec.PodSets = wl.Spec.PodSets[:1]
		behavioral.MustCreate(ctx, k8sClient, wl)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
		gomega.Expect(podSetAssignmentByName(wl, "first").TopologyAssignment).To(gomega.BeComparableTo(
			utiltestingapi.MakeTopologyAssignment([]string{zone, rack}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"z1", "r1"}, 16).Obj()).Obj()))
	})

	ginkgo.It("should use the tighter rack first when both members have the same demand", func() {
		wl.Spec.PodSets[0].Count = 4
		behavioral.MustCreate(ctx, k8sClient, wl)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
		gomega.Expect(podSetAssignmentByName(wl, "first").TopologyAssignment).To(gomega.BeComparableTo(
			utiltestingapi.MakeTopologyAssignment([]string{zone, rack}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"z1", "r2"}, 4).Obj()).Obj()))
		gomega.Expect(podSetAssignmentByName(wl, "second").TopologyAssignment).To(gomega.BeComparableTo(
			utiltestingapi.MakeTopologyAssignment([]string{zone, rack}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"z1", "r1"}, 4).Obj()).Obj()))
	})

	ginkgo.It("should admit five members and preserve each member's local indices", func() {
		members := []struct{ name, rack string }{
			{"one", "r1"}, {"two", "r1"}, {"three", "r1"}, {"four", "r1"}, {"five", "r2"},
		}
		wl.Spec.PodSets = nil
		for _, member := range members {
			wl.Spec.PodSets = append(wl.Spec.PodSets, *utiltestingapi.MakePodSet(kueue.PodSetReference(member.name), 4).
				Request(corev1.ResourceCPU, "1").PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
				RequiredTopologyRequest(rack).PodSetGroup("group").GroupRequiredTopologyRequest(zone).Obj())
		}
		behavioral.MustCreate(ctx, k8sClient, wl)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
		gomega.Expect(wl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(5))
		for _, member := range members {
			gomega.Expect(podSetAssignmentByName(wl, kueue.PodSetReference(member.name)).TopologyAssignment).To(gomega.BeComparableTo(
				utiltestingapi.MakeTopologyAssignment([]string{zone, rack}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"z1", member.rack}, 4).Obj()).Obj()))
			for _, index := range []int{0, 3} {
				pod := testingpod.MakePod(fmt.Sprintf("%s-%d", member.name, index), ns.Name).
					Annotation(kueue.WorkloadAnnotation, wl.Name).Annotation(kueue.PodSetRequiredTopologyAnnotation, rack).
					Label(constants.PodSetLabel, member.name).Label(batchv1.JobCompletionIndexAnnotation, strconv.Itoa(index)).
					TopologySchedulingGate().Obj()
				behavioral.MustCreate(ctx, k8sClient, pod)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
					g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
					g.Expect(pod.Spec.NodeSelector).To(gomega.HaveKeyWithValue(zone, "z1"))
					g.Expect(pod.Spec.NodeSelector).To(gomega.HaveKeyWithValue(rack, member.rack))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}
		}
	})

	ginkgo.DescribeTable("should enforce independent group dependencies in the CRD schema",
		func(request *kueue.PodSetTopologyRequest, message string) {
			wl.Spec.PodSets[0].TopologyRequest = request
			gomega.Expect(k8sClient.Create(ctx, wl)).To(integration.BeInvalidErrorWithMessage(message))
		},
		ginkgo.Entry("missing required topology",
			&kueue.PodSetTopologyRequest{PodSetGroupName: new("pair"), PodSetGroupRequiredTopology: new(zone)},
			"independent PodSet groups require nonempty required topology"),
		ginkgo.Entry("empty required topology",
			&kueue.PodSetTopologyRequest{Required: new(""), PodSetGroupName: new("pair"), PodSetGroupRequiredTopology: new(zone)},
			"independent PodSet groups require nonempty required topology"),
		ginkgo.Entry("missing group name",
			&kueue.PodSetTopologyRequest{Required: new(rack), PodSetGroupRequiredTopology: new(zone)},
			"independent PodSet groups require a nonempty podSetGroupName"),
		ginkgo.Entry("empty group name",
			&kueue.PodSetTopologyRequest{Required: new(rack), PodSetGroupName: new(""), PodSetGroupRequiredTopology: new(zone)},
			"independent PodSet groups require a nonempty podSetGroupName"),
		ginkgo.Entry("preferred topology",
			&kueue.PodSetTopologyRequest{Required: new(rack), Preferred: new(rack), PodSetGroupName: new("pair"), PodSetGroupRequiredTopology: new(zone)},
			"independent PodSet groups forbid preferred and unconstrained topology"),
		ginkgo.Entry("unconstrained topology set to false",
			&kueue.PodSetTopologyRequest{Required: new(rack), Unconstrained: new(false), PodSetGroupName: new("pair"), PodSetGroupRequiredTopology: new(zone)},
			"independent PodSet groups forbid preferred and unconstrained topology"),
	)

	ginkgo.It("should preserve ordinary topology requests with the independent-group gate disabled", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASIndependentPodSetGroups, false)
		wl.Spec.PodSets = wl.Spec.PodSets[:1]
		wl.Spec.PodSets[0].TopologyRequest.PodSetGroupRequiredTopology = nil
		wl.Spec.PodSets[0].TopologyRequest.PodSetGroupName = nil
		behavioral.MustCreate(ctx, k8sClient, wl)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
	})
})
