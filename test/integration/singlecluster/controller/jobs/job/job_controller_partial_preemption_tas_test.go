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

package job

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	pkgconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Job partial preemption with TAS", func() {
	const (
		nodeGroupLabel = "node-group"
		tasRackLabel   = "cloud.com/topology-rack"
	)

	var (
		ns       *corev1.Namespace
		nodes    []corev1.Node
		topology *kueue.Topology
		flavor   *kueue.ResourceFlavor
		cq       *kueue.ClusterQueue
		lq       *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PartialPreemption, true)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
		fwk.StartManagerForSpec(ctx, cfg, managerAndControllersSetup(true, true, nil))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "job-partial-preemption-tas-")

		nodes = nil
		for name, rack := range map[string]string{"x1": "r1", "x2": "r2"} {
			nodes = append(nodes, *testingnode.MakeNode(name).
				Label(nodeGroupLabel, "tas").
				Label(tasRackLabel, rack).
				Label(corev1.LabelHostname, name).
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("2"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().Obj())
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
		topology = utiltestingapi.MakeTopology("partial-preemption").Levels(tasRackLabel, corev1.LabelHostname).Obj()
		behavioral.MustCreate(ctx, k8sClient, topology)
		flavor = utiltestingapi.MakeResourceFlavor("partial-preemption").
			NodeLabel(nodeGroupLabel, "tas").TopologyName(topology.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)
		cq = utiltestingapi.MakeClusterQueue("partial-preemption").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "4").Obj()).
			Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)
		lq = utiltestingapi.MakeLocalQueue("partial-preemption", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for i := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
		}
	})

	ginkgo.It("admits a preemptor that requires one rack on the rack that the shrunk victim frees", framework.SlowSpec, func() {
		const parallelism int32 = 4
		const target int32 = 2

		victim := testingjob.MakeJob("victim", ns.Name).
			Queue(kueue.LocalQueueName(lq.Name)).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(pkgconstants.PartialPreemptionAnnotation, "true").
			PodAnnotation(pkgconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, strconv.Itoa(int(target))).
			PodAnnotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Indexed(true).
			Request(corev1.ResourceCPU, "1").
			Parallelism(parallelism).
			Completions(parallelism).
			Obj()
		victim.Spec.PodFailurePolicy = &batchv1.PodFailurePolicy{
			Rules: []batchv1.PodFailurePolicyRule{{
				Action: batchv1.PodFailurePolicyActionIgnore,
				OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{{
					Type:   corev1.DisruptionTarget,
					Status: corev1.ConditionTrue,
				}},
			}},
		}

		var victimWl kueue.Workload
		ginkgo.By("admitting the victim on both racks", func() {
			behavioral.MustCreate(ctx, k8sClient, victim)
			victimWl = behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, &victimWl)
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(victim))
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(victim), victim)).To(gomega.Succeed())
		})

		// The node of each Pod, by completion index. envtest has no Job controller or kube-scheduler.
		podNodes := make([]string, parallelism)
		ginkgo.By("running the victim's Pods on the nodes that the topology ungater assigns", func() {
			for i := range parallelism {
				pod := &corev1.Pod{ObjectMeta: *victim.Spec.Template.ObjectMeta.DeepCopy(), Spec: *victim.Spec.Template.Spec.DeepCopy()}
				pod.Name, pod.Namespace = fmt.Sprintf("victim-%d", i), ns.Name
				metav1.SetMetaDataLabel(&pod.ObjectMeta, batchv1.JobCompletionIndexAnnotation, strconv.Itoa(int(i)))
				metav1.SetMetaDataAnnotation(&pod.ObjectMeta, batchv1.JobCompletionIndexAnnotation, strconv.Itoa(int(i)))
				pod.Spec.TerminationGracePeriodSeconds = new(int64(0))
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(victim, batchv1.SchemeGroupVersion.WithKind("Job"))}
				behavioral.MustCreate(ctx, k8sClient, pod)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
					g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
					g.Expect(pod.Spec.NodeSelector).To(gomega.HaveKey(corev1.LabelHostname))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				podNodes[i] = pod.Spec.NodeSelector[corev1.LabelHostname]
				integration.BindPodWithNode(ctx, k8sClient, podNodes[i], pod)
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)
			}
			// Each node holds 2 Pods, so the victim spans both racks.
			gomega.Expect(slices.Compact(slices.Sorted(slices.Values(podNodes)))).To(gomega.Equal([]string{"x1", "x2"}))
		})

		preemptor := utiltestingapi.MakeWorkload("preemptor", ns.Name).
			Priority(10).
			Queue(kueue.LocalQueueName(lq.Name)).
			PodSets(*utiltestingapi.MakePodSet("main", 2).
				RequiredTopologyRequest(tasRackLabel).
				Request(corev1.ResourceCPU, "1").Obj()).
			Obj()

		ginkgo.By("shrinking the victim instead of evicting it", func() {
			behavioral.MustCreate(ctx, k8sClient, preemptor)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&victimWl), &victimWl)).To(gomega.Succeed())
				got, ok := workload.PreemptionRetainedCount(&victimWl, victimWl.Spec.PodSets[0].Name)
				g.Expect(ok).To(gomega.BeTrue())
				g.Expect(got).To(gomega.Equal(target))
				g.Expect(apimeta.IsStatusConditionTrue(victimWl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		keptNode, freedNode := podNodes[0], podNodes[parallelism-1]
		ginkgo.By("evicting the Pods on the rack that the shrink frees", func() {
			gomega.Expect(keptNode).NotTo(gomega.Equal(freedNode))
			gomega.Eventually(func(g gomega.Gomega) {
				pods := &corev1.PodList{}
				g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(pods.Items).To(gomega.HaveLen(int(target)))
				for i := range pods.Items {
					g.Expect(pods.Items[i].Spec.NodeName).To(gomega.Equal(keptNode))
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("dropping the freed domain from the victim's topology assignment when its quota is released", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&victimWl), &victimWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(&victimWl)).To(gomega.BeTrue())
				psa := victimWl.Status.Admission.PodSetAssignments[0]
				g.Expect(psa.Count).To(gomega.HaveValue(gomega.Equal(target)))
				g.Expect(slices.Collect(tas.LowestLevelValues(psa.TopologyAssignment))).To(gomega.Equal([]string{keptNode}))
				cond := apimeta.FindStatusCondition(victimWl.Status.Conditions, kueue.WorkloadPartiallyPreempted)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadPartiallyPreemptedReasonQuotaReleased))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("admitting the preemptor on the freed rack", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, preemptor)
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(preemptor), preemptor)).To(gomega.Succeed())
			gomega.Expect(slices.Collect(tas.LowestLevelValues(preemptor.Status.Admission.PodSetAssignments[0].TopologyAssignment))).
				To(gomega.Equal([]string{freedNode}))
		})
	})
})
