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

package leaderworkerset

import (
	"fmt"
	"maps"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/leaderworkerset"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testinglws "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	testingstatefulset "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

const replacementFinalizer = "example.com/hold-replacement"

var _ = ginkgo.Describe("LeaderWorkerSet reserved topology", ginkgo.Label("job:leaderworkerset", "area:jobs", "feature:tas"), func() {
	const block = utiltesting.DefaultBlockTopologyLevel
	var (
		ns    *corev1.Namespace
		check *kueue.AdmissionCheck
		cq    *kueue.ClusterQueue
		lq    *kueue.LocalQueue
		nodes []corev1.Node
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetupWithTAS(true,
			jobframework.WithKubeServerVersion(serverVersionFetcher),
			jobframework.WithEnabledFrameworks([]string{leaderworkerset.FrameworkName, "pod"}),
		))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "reserved-lws-")
		topology := utiltestingapi.MakeTopology("reserved-lws-topology").Levels(block, corev1.LabelHostname).Obj()
		flavor := utiltestingapi.MakeResourceFlavor("reserved-lws-flavor").
			NodeLabel("reserved-lws-tas", "true").TopologyName(topology.Name).Obj()
		check = utiltestingapi.MakeAdmissionCheck("reserved-lws-check").ControllerName("example.com/test-controller").Obj()
		cq = utiltestingapi.MakeClusterQueue("reserved-lws-cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "2").Obj()).
			AdmissionChecks(kueue.AdmissionCheckReference(check.Name)).Obj()
		lq = utiltestingapi.MakeLocalQueue("reserved-lws-lq", ns.Name).ClusterQueue(cq.Name).Obj()
		nodes = nil
		for _, name := range []string{"reserved-lws-a", "reserved-lws-b"} {
			nodes = append(nodes, *testingnode.MakeNode(name).
				Label("reserved-lws-tas", "true").Label(block, "b1").Label(corev1.LabelHostname, name).
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10"),
				}).Ready().Obj())
		}
		ginkgo.DeferCleanup(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, check, true)
			for i := range nodes {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
			}
		})
		behavioral.MustCreate(ctx, k8sClient, topology)
		behavioral.MustCreate(ctx, k8sClient, flavor)
		behavioral.MustCreate(ctx, k8sClient, check)
		behavioral.SetAdmissionCheckActive(ctx, k8sClient, check, metav1.ConditionTrue)
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
	})

	ginkgo.It("Should refresh spreading rules on the same unreserved LeaderWorkerSet Workload", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASTopologySpreading, true)
		const spreading = kueue.PodSetTopologySpreadingAnnotation
		oldRule := fmt.Sprintf(`{"rules":[{"topologyKey":%q,"maxShareAllowingPlacement":%q}]}`, block, "0.4")
		newRule := fmt.Sprintf(`{"rules":[{"topologyKey":%q,"maxShareAllowingPlacement":%q}]}`, block, "0.5")

		ginkgo.By("Creating an unreserved Workload in a queue that does not exist")
		lws := testinglws.MakeLeaderWorkerSet("spreading-lws", ns.Name).Queue("pending").
			Replicas(1).Size(2).Request(corev1.ResourceCPU, "1").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			WorkerTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, block).
			WorkerTemplateSpecAnnotation(spreading, oldRule).Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)
		wlKey := client.ObjectKey{Namespace: ns.Name, Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0")}
		var wl kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, &wl)).To(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].Template.Annotations).To(gomega.HaveKeyWithValue(spreading, oldRule))
			g.Expect(workload.HasQuotaReservation(&wl)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		originalUID := wl.UID

		ginkgo.By("Updating the spreading rule on the same Workload")
		lwsKey := client.ObjectKeyFromObject(lws)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lwsKey, lws)).To(gomega.Succeed())
			lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations[spreading] = newRule
			g.Expect(k8sClient.Update(ctx, lws)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, &wl)).To(gomega.Succeed())
			g.Expect(wl.UID).To(gomega.Equal(originalUID))
			g.Expect(wl.Spec.PodSets[0].Template.Annotations).To(gomega.HaveKeyWithValue(spreading, newRule))
			g.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.Equal(new(block)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Removing spreading and required topology together")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lwsKey, lws)).To(gomega.Succeed())
			annotations := lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations
			delete(annotations, spreading)
			delete(annotations, kueue.PodSetRequiredTopologyAnnotation)
			g.Expect(k8sClient.Update(ctx, lws)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, &wl)).To(gomega.Succeed())
			g.Expect(wl.UID).To(gomega.Equal(originalUID))
			g.Expect(wl.Spec.PodSets[0].Template.Annotations).NotTo(gomega.HaveKey(spreading))
			g.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should replace a LeaderWorkerSet Workload with a stale topology reservation while admission is pending, without any Pods", func() {
		ginkgo.By("Reserving quota across two hosts while admission is pending")
		lws := testinglws.MakeLeaderWorkerSet("reserved-lws", ns.Name).Queue(lq.Name).
			Replicas(1).Size(2).Request(corev1.ResourceCPU, "1").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			WorkerTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, block).Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)
		wlKey := client.ObjectKey{Namespace: ns.Name, Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0")}
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)
		behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, check.Name, kueue.CheckStatePending)
		wl := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		gomega.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
		gomega.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.Equal(new(block)))
		gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).NotTo(gomega.BeNil())
		originalUID := wl.UID

		ginkgo.By("Changing the worker template to require all Pods on a single host")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
			lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations[kueue.PodSetRequiredTopologyAnnotation] = corev1.LabelHostname
			g.Expect(k8sClient.Update(ctx, lws)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Waiting for a replacement that cannot fit on a single host")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.Equal(new(corev1.LabelHostname)))
			g.Expect(wl.UID).NotTo(gomega.Equal(originalUID))
			g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusAndReason(
				kueue.WorkloadQuotaReserved, metav1.ConditionFalse, kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed))
			g.Expect(wl.Status.Admission).To(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		replacementUID := wl.UID

		ginkgo.By("Checking that the replacement stays unreserved")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.UID).To(gomega.Equal(replacementUID))
			g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeFalse())
			g.Expect(wl.Status.Admission).To(gomega.BeNil())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("Increasing capacity on a single host")
		node := &nodes[0]
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(gomega.Succeed())
			node.Status.Allocatable[corev1.ResourceCPU] = resource.MustParse("2")
			g.Expect(k8sClient.Status().Update(ctx, node)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admitting the replacement and verifying its topology assignment")
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)
		behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, check.Name, kueue.CheckStatePending)
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		gomega.Expect(wl.UID).To(gomega.Equal(replacementUID))
		gomega.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.Equal(new(corev1.LabelHostname)))
		behavioral.SetWorkloadsAdmissionCheck(ctx, k8sClient, wl, kueue.AdmissionCheckReference(check.Name), kueue.CheckStateReady, false)
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		gomega.Expect(wl.UID).To(gomega.Equal(replacementUID))
		gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).
			To(gomega.HaveField("Slices", gomega.ConsistOf(gomega.HaveField("DomainCount", int32(1)))))
	})

	ginkgo.It("Should replace a LeaderWorkerSet Workload with a stale topology reservation while admission is pending, with a gated Pod", func() {
		ginkgo.By("Reserving quota across two hosts while admission is pending")
		lws := testinglws.MakeLeaderWorkerSet("reserved-lws", ns.Name).Queue(lq.Name).
			Replicas(1).Size(2).Request(corev1.ResourceCPU, "1").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			WorkerTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, block).Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)
		wlKey := client.ObjectKey{Namespace: ns.Name, Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0")}
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)
		behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, check.Name, kueue.CheckStatePending)
		wl := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		gomega.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
		gomega.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.Equal(new(block)))
		gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).NotTo(gomega.BeNil())
		originalUID := wl.UID

		ginkgo.By("Creating a gated member of the old Workload")
		sts := testingstatefulset.MakeStatefulSet(lws.Name, ns.Name).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).Obj()
		sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(lws, leaderworkersetv1.SchemeGroupVersion.WithKind("LeaderWorkerSet"))}
		createRevision(lws, "old")
		setAppliedTemplate(sts, lws, "old")
		sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
			Type:          appsv1.RollingUpdateStatefulSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: new(int32(1))},
		}
		behavioral.MustCreate(ctx, k8sClient, sts)
		pod := testingpod.MakePod(sts.Name+"-0", ns.Name).
			OwnerReferenceWithUID(sts.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(sts.UID)).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Label(leaderworkersetv1.GroupIndexLabelKey, "0").
			Label(leaderworkersetv1.WorkerIndexLabelKey, "0").
			Gate(podconstants.SchedulingGateName).KueueFinalizer().Request(corev1.ResourceCPU, "1").Obj()
		pod.Annotations = maps.Clone(lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations)
		behavioral.MustCreate(ctx, k8sClient, pod)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
			g.Expect(utilpod.HasGate(pod, podconstants.SchedulingGateName)).To(gomega.BeTrue())
			g.Expect(utilpod.GetPodGroupName(pod)).To(gomega.Equal(wlKey.Name))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Changing the worker template to require all Pods on a single host")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
			lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations[kueue.PodSetRequiredTopologyAnnotation] = corev1.LabelHostname
			g.Expect(k8sClient.Update(ctx, lws)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		ginkgo.By("Simulating the LWS controller observing the updated template")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
			lws.Status.ObservedGeneration = lws.Generation
			g.Expect(k8sClient.Status().Update(ctx, lws)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		createRevision(lws, "new")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
			setAppliedTemplate(sts, lws, "new")
			g.Expect(k8sClient.Update(ctx, sts)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		ginkgo.By("Keeping the old reservation until its group can roll out")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.UID).To(gomega.Equal(originalUID))
			g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeTrue())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = new(int32(0))
			g.Expect(k8sClient.Update(ctx, sts)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Waiting for a replacement that cannot fit on a single host")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.Equal(new(corev1.LabelHostname)))
			g.Expect(wl.UID).NotTo(gomega.Equal(originalUID))
			g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusAndReason(
				kueue.WorkloadQuotaReserved, metav1.ConditionFalse, kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed))
			g.Expect(wl.Status.Admission).To(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		replacementUID := wl.UID
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, false)

		ginkgo.By("Checking that the replacement stays unreserved")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.UID).To(gomega.Equal(replacementUID))
			g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeFalse())
			g.Expect(wl.Status.Admission).To(gomega.BeNil())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("Increasing capacity on a single host")
		node := &nodes[0]
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(gomega.Succeed())
			node.Status.Allocatable[corev1.ResourceCPU] = resource.MustParse("2")
			g.Expect(k8sClient.Status().Update(ctx, node)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admitting the replacement and verifying its topology assignment")
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)
		behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, check.Name, kueue.CheckStatePending)
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		gomega.Expect(wl.UID).To(gomega.Equal(replacementUID))
		gomega.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.Equal(new(corev1.LabelHostname)))
		behavioral.SetWorkloadsAdmissionCheck(ctx, k8sClient, wl, kueue.AdmissionCheckReference(check.Name), kueue.CheckStateReady, false)
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		gomega.Expect(wl.UID).To(gomega.Equal(replacementUID))
		gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).
			To(gomega.HaveField("Slices", gomega.ConsistOf(gomega.HaveField("DomainCount", int32(1)))))
	})

	ginkgo.It("Should replace a LeaderWorkerSet Workload with a stale topology reservation while admission is pending, when the template returns to block-level topology", func() {
		ginkgo.By("Reserving quota across two hosts while admission is pending")
		lws := testinglws.MakeLeaderWorkerSet("reserved-lws", ns.Name).Queue(lq.Name).
			Replicas(1).Size(2).Request(corev1.ResourceCPU, "1").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			WorkerTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, block).Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)
		wlKey := client.ObjectKey{Namespace: ns.Name, Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0")}
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)
		behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, check.Name, kueue.CheckStatePending)
		wl := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		gomega.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
		gomega.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.Equal(new(block)))
		gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).NotTo(gomega.BeNil())
		originalUID := wl.UID

		ginkgo.By("Changing the worker template to require all Pods on a single host")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
			lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations[kueue.PodSetRequiredTopologyAnnotation] = corev1.LabelHostname
			g.Expect(k8sClient.Update(ctx, lws)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Waiting for a replacement that cannot fit on a single host")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.Equal(new(corev1.LabelHostname)))
			g.Expect(wl.UID).NotTo(gomega.Equal(originalUID))
			g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusAndReason(
				kueue.WorkloadQuotaReserved, metav1.ConditionFalse, kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed))
			g.Expect(wl.Status.Admission).To(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		replacementUID := wl.UID

		ginkgo.By("Checking that the replacement stays unreserved")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.UID).To(gomega.Equal(replacementUID))
			g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeFalse())
			g.Expect(wl.Status.Admission).To(gomega.BeNil())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("Relaxing the template back to block-level topology without adding capacity")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
			lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations[kueue.PodSetRequiredTopologyAnnotation] = block
			g.Expect(k8sClient.Update(ctx, lws)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admitting the replacement and verifying its topology assignment")
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)
		behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, check.Name, kueue.CheckStatePending)
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		gomega.Expect(wl.UID).To(gomega.Equal(replacementUID))
		gomega.Expect(wl.Spec.PodSets[0].TopologyRequest.Required).To(gomega.Equal(new(block)))
		behavioral.SetWorkloadsAdmissionCheck(ctx, k8sClient, wl, kueue.AdmissionCheckReference(check.Name), kueue.CheckStateReady, false)
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		gomega.Expect(wl.UID).To(gomega.Equal(replacementUID))
		gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).
			To(gomega.HaveField("Slices", gomega.ConsistOf(gomega.HaveField("DomainCount", int32(2)))))
	})

	ginkgo.It("Should recreate the Workload for the leader revision when the rollout partition increases during deletion, using the recorded revision of the leader Pod", func() {
		ginkgo.By("Reserving quota for a worker group with block-level topology")
		lws := testinglws.MakeLeaderWorkerSet("reserved-lws", ns.Name).Queue(lq.Name).
			Size(2).Request(corev1.ResourceCPU, "1").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			WorkerTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, block).Obj()
		lws.Spec.LeaderWorkerTemplate.LeaderTemplate = lws.Spec.LeaderWorkerTemplate.WorkerTemplate.DeepCopy()
		lws.Spec.Scheduling = &leaderworkersetv1.LeaderWorkerSetScheduling{}
		behavioral.MustCreate(ctx, k8sClient, lws)

		wlKey := client.ObjectKey{Namespace: ns.Name, Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0")}
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)
		behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, check.Name, kueue.CheckStatePending)
		wl := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())

		ginkgo.By("Recording the old revision in the leader StatefulSet with partition zero")
		createRevision(lws, "old")
		sts := testingstatefulset.MakeStatefulSet(lws.Name, ns.Name).
			OwnerReferenceWithUID(lws.Name, leaderworkersetv1.SchemeGroupVersion.WithKind("LeaderWorkerSet"), string(lws.UID)).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).Obj()
		sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
			Type:          appsv1.RollingUpdateStatefulSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: new(int32(0))},
		}
		setAppliedTemplate(sts, lws, "old")
		behavioral.MustCreate(ctx, k8sClient, sts)

		ginkgo.By("Holding the original Workload in deletion with a finalizer")
		originalUID := wl.UID
		oldLeaderTemplate := lws.Spec.LeaderWorkerTemplate.LeaderTemplate.DeepCopy()
		ginkgo.DeferCleanup(removeReplacementFinalizer, wlKey, originalUID)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			controllerutil.AddFinalizer(wl, replacementFinalizer)
			g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Starting replacement for a new worker topology at partition zero")
		lwsKey := client.ObjectKeyFromObject(lws)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lwsKey, lws)).To(gomega.Succeed())
			lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations[kueue.PodSetRequiredTopologyAnnotation] = corev1.LabelHostname
			g.Expect(k8sClient.Update(ctx, lws)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		createRevision(lws, "new")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lwsKey, lws)).To(gomega.Succeed())
			lws.Status.ObservedGeneration = lws.Generation
			lws.Status.Conditions = []metav1.Condition{{
				Type:               string(leaderworkersetv1.LeaderWorkerSetWorkloadSchedulingCreated),
				Status:             metav1.ConditionTrue,
				ObservedGeneration: lws.Generation,
				LastTransitionTime: metav1.Now(),
				Reason:             "SchedulingPrerequisitesCreated",
			}}
			g.Expect(k8sClient.Status().Update(ctx, lws)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		stsKey := client.ObjectKeyFromObject(sts)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, stsKey, sts)).To(gomega.Succeed())
			setAppliedTemplate(sts, lws, "new")
			g.Expect(k8sClient.Update(ctx, sts)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.UID).To(gomega.Equal(originalUID))
			g.Expect(wl.DeletionTimestamp.IsZero()).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Raising the effective partition while the old Workload is still being deleted")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, stsKey, sts)).To(gomega.Succeed())
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = new(int32(1))
			g.Expect(k8sClient.Update(ctx, sts)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		removeReplacementFinalizer(wlKey, originalUID)
		gomega.Eventually(func(g gomega.Gomega) {
			err := k8sClient.Get(ctx, wlKey, wl)
			if !apierrors.IsNotFound(err) {
				g.Expect(err).To(gomega.Succeed())
				g.Expect(wl.UID).NotTo(gomega.Equal(originalUID))
			}
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Waiting for an actual leader revision before recreating the Workload")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, wlKey, &kueue.Workload{}))).To(gomega.BeTrue())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("Creating the below-partition leader from the old revision")
		leaderPod := testingpod.MakePod(sts.Name+"-0", ns.Name).
			OwnerReferenceWithUID(sts.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(sts.UID)).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Label(leaderworkersetv1.GroupIndexLabelKey, "0").
			Label(leaderworkersetv1.WorkerIndexLabelKey, "0").
			Label(leaderworkersetv1.RevisionKey, "old").Obj()
		leaderPod.Spec = oldLeaderTemplate.Spec
		leaderPod.Annotations = oldLeaderTemplate.Annotations
		behavioral.MustCreate(ctx, k8sClient, leaderPod)

		ginkgo.By("Checking that the replacement reserves the old worker topology")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.UID).NotTo(gomega.Equal(originalUID))
			g.Expect(wl.Spec.PodSets).To(gomega.ContainElement(
				gomega.And(gomega.HaveField("Name", kueue.PodSetReference("worker")), gomega.HaveField("TopologyRequest.Required", new(block)))))
			g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeTrue())
			g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should keep a worker reservation until the leader StatefulSet applies the new LWS revision", func() {
		ginkgo.By("Reserving quota for a worker group with block-level topology")
		lws := testinglws.MakeLeaderWorkerSet("reserved-lws", ns.Name).Queue(lq.Name).
			Size(2).Request(corev1.ResourceCPU, "1").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			WorkerTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, block).Obj()
		lws.Spec.LeaderWorkerTemplate.LeaderTemplate = lws.Spec.LeaderWorkerTemplate.WorkerTemplate.DeepCopy()
		lws.Spec.Scheduling = &leaderworkersetv1.LeaderWorkerSetScheduling{}
		behavioral.MustCreate(ctx, k8sClient, lws)

		wlKey := client.ObjectKey{Namespace: ns.Name, Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0")}
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)
		behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, check.Name, kueue.CheckStatePending)
		wl := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())

		ginkgo.By("Recording the old revision in the leader StatefulSet with partition zero")
		createRevision(lws, "old")
		sts := testingstatefulset.MakeStatefulSet(lws.Name, ns.Name).
			OwnerReferenceWithUID(lws.Name, leaderworkersetv1.SchemeGroupVersion.WithKind("LeaderWorkerSet"), string(lws.UID)).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).Obj()
		sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
			Type:          appsv1.RollingUpdateStatefulSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: new(int32(0))},
		}
		setAppliedTemplate(sts, lws, "old")
		behavioral.MustCreate(ctx, k8sClient, sts)

		originalUID := wl.UID

		ginkgo.By("Updating only the worker topology while the leader StatefulSet still uses the old revision")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
			lws.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations[kueue.PodSetRequiredTopologyAnnotation] = corev1.LabelHostname
			g.Expect(k8sClient.Update(ctx, lws)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		createRevision(lws, "new")

		ginkgo.By("Keeping the old reservation until the leader adopts the new revision")
		for _, cond := range []metav1.Condition{
			{Status: metav1.ConditionFalse, Reason: "SchedulingPrerequisitesFailed"},
			{Status: metav1.ConditionTrue, Reason: "SchedulingPrerequisitesCreated"},
		} {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lws)).To(gomega.Succeed())
				lws.Status.ObservedGeneration = lws.Generation
				cond.Type = string(leaderworkersetv1.LeaderWorkerSetWorkloadSchedulingCreated)
				cond.ObservedGeneration = lws.Generation
				cond.LastTransitionTime = metav1.Now()
				lws.Status.Conditions = []metav1.Condition{cond}
				g.Expect(k8sClient.Status().Update(ctx, lws)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(wl.UID).To(gomega.Equal(originalUID))
				g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeTrue())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
				g.Expect(wl.Spec.PodSets).To(gomega.ContainElement(
					gomega.And(gomega.HaveField("Name", kueue.PodSetReference("worker")), gomega.HaveField("TopologyRequest.Required", new(block)))))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		}

		ginkgo.By("Applying the new revision to the leader StatefulSet without another LWS update")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
			setAppliedTemplate(sts, lws, "new")
			g.Expect(k8sClient.Update(ctx, sts)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.UID).NotTo(gomega.Equal(originalUID))
			g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeTrue())
			g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
			g.Expect(wl.Spec.PodSets).To(gomega.ConsistOf(
				gomega.And(gomega.HaveField("Name", kueue.PodSetReference("leader")), gomega.HaveField("TopologyRequest.Required", new(block))),
				gomega.And(gomega.HaveField("Name", kueue.PodSetReference("worker")), gomega.HaveField("TopologyRequest.Required", new(corev1.LabelHostname))),
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})

func createRevision(lws *leaderworkersetv1.LeaderWorkerSet, key string) {
	ginkgo.GinkgoHelper()
	revision, err := testinglws.MakeControllerRevision(ctx, k8sClient, lws, key)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	behavioral.MustCreate(ctx, k8sClient, revision)
	ginkgo.DeferCleanup(func() {
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, revision, true)
	})
}

func setAppliedTemplate(sts *appsv1.StatefulSet, lws *leaderworkersetv1.LeaderWorkerSet, key string) {
	leader := lws.Spec.LeaderWorkerTemplate.LeaderTemplate
	if leader == nil {
		leader = &lws.Spec.LeaderWorkerTemplate.WorkerTemplate
	}
	sts.Labels[leaderworkersetv1.RevisionKey] = key
	if sts.Spec.Template.Labels == nil {
		sts.Spec.Template.Labels = make(map[string]string)
	}
	sts.Spec.Template.Labels[leaderworkersetv1.RevisionKey] = key
	sts.Spec.Template.Annotations = maps.Clone(leader.Annotations)
}

func removeReplacementFinalizer(wlKey client.ObjectKey, originalUID types.UID) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		current := &kueue.Workload{}
		err := k8sClient.Get(ctx, wlKey, current)
		g.Expect(client.IgnoreNotFound(err)).To(gomega.Succeed())
		if err == nil && current.UID == originalUID && controllerutil.RemoveFinalizer(current, replacementFinalizer) {
			g.Expect(k8sClient.Update(ctx, current)).To(gomega.Succeed())
		}
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}
