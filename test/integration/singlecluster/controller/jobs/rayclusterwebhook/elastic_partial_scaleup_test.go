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

package rayclusterwebhook

import (
	"slices"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	corev1 "k8s.io/api/core/v1"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/podset"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingraycluster "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

// Regression coverage for KEP-12100 partial replica scale-up with production wiring: the
// RayCluster reconciler, the Workload webhooks, the scheduler and the API server all run together
// in the same process (exactly how a deployed kueue-manager is wired, modulo container packaging).
// This is the scenario a production user hits when they enable the feature for an elastic
// RayCluster. See https://github.com/kubernetes-sigs/kueue/issues/15249.

// expectWorkloadAdmitted waits until the given Workload holds a quota reservation and is admitted.
func expectWorkloadAdmitted(obj client.Object) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		var wl kueue.Workload
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), &wl)).Should(gomega.Succeed())
		g.Expect(workload.IsAdmitted(&wl)).Should(gomega.BeTrue())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

var _ = ginkgo.Describe("KEP-12100 partial scale-up RayCluster end to end (PartialAdmission on)", func() {
	var (
		ns             *corev1.Namespace
		resourceFlavor *kueue.ResourceFlavor
		clusterQueue   *kueue.ClusterQueue
		localQueue     *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		gomega.Expect(utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
			string(features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp): true,
			string(features.PartialAdmission):                                      true,
		})).Should(gomega.Succeed())
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup())

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		resourceFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("default").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).Resource(corev1.ResourceCPU, "6").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("default", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
	})

	ginkgo.It("creates a Workload for the elastic partial scale-up RayCluster without a minCount", func() {
		testRayCluster := testingraycluster.MakeCluster("partial-scale-up", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			Queue(localQueue.Name).
			Request(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RequestWorkerGroup(corev1.ResourceCPU, "1").
			Obj()

		ginkgo.By("creating the elastic RayCluster with the partial scale-up strategy")
		behavioral.MustCreate(ctx, k8sClient, testRayCluster)

		ginkgo.By("a Workload is created for the RayCluster")
		var wl kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			wl = workloads.Items[0]
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the Workload is elastic, has the partial strategy, and the worker podSet has no minCount")
		gomega.Expect(wl.Annotations[workloadslicing.EnabledAnnotationKey]).Should(gomega.Equal(workloadslicing.EnabledAnnotationValue))
		gomega.Expect(wl.Annotations[constants.ElasticJobScaleUpStrategyAnnotationKey]).Should(gomega.Equal(constants.ElasticJobScaleUpStrategyPartial))
		workerPS := podset.FindPodSetByName(wl.Spec.PodSets, kueue.NewPodSetReference("workers-group-0"))
		gomega.Expect(workerPS).ShouldNot(gomega.BeNil())
		gomega.Expect(workerPS.MinCount).Should(gomega.BeNil())
		ginkgo.By("the Workload is admitted by the scheduler")
		expectWorkloadAdmitted(&wl)
	})

	ginkgo.It("scales an admitted elastic RayCluster up through a partial scale-up probe slice", func() {
		testRayCluster := testingraycluster.MakeCluster("partial-scale-up-probe", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			Queue(localQueue.Name).
			Request(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RequestWorkerGroup(corev1.ResourceCPU, "1").
			ScaleFirstWorkerGroup(1).
			Obj()

		ginkgo.By("creating the elastic RayCluster with one worker replica")
		behavioral.MustCreate(ctx, k8sClient, testRayCluster)

		ginkgo.By("the initial Workload slice is admitted")
		var firstWl kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			firstWl = workloads.Items[0]
			g.Expect(workload.IsAdmitted(&firstWl)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("scaling the worker replicas from 1 to 4")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testRayCluster), testRayCluster)).Should(gomega.Succeed())
			testRayCluster.Spec.WorkerGroupSpecs[0].Replicas = new(int32(4))
			g.Expect(k8sClient.Update(ctx, testRayCluster)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the probe slice replaces the initial slice and is admitted")
		var newWl kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			var workloads kueue.WorkloadList
			g.Expect(k8sClient.List(ctx, &workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(2))
			for i := range workloads.Items {
				if workloads.Items[i].Name == firstWl.Name {
					continue
				}
				g.Expect(workload.IsAdmitted(&workloads.Items[i])).Should(gomega.BeTrue())
				newWl = workloads.Items[i]
			}
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the initial slice is marked finished")
		gomega.Eventually(func(g gomega.Gomega) {
			var oldWl kueue.Workload
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&firstWl), &oldWl)).Should(gomega.Succeed())
			g.Expect(workload.IsFinished(&oldWl)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the probe slice is linked to the initial slice and has no minCount")
		gomega.Expect(newWl.Annotations[workloadslicing.WorkloadSliceReplacementFor]).Should(gomega.Equal(string(workload.Key(&firstWl))))
		gomega.Expect(newWl.Annotations[kueue.WorkloadSliceNameAnnotation]).ShouldNot(gomega.BeEmpty())
		workerPS := podset.FindPodSetByName(newWl.Spec.PodSets, kueue.NewPodSetReference("workers-group-0"))
		gomega.Expect(workerPS).ShouldNot(gomega.BeNil())
		gomega.Expect(workerPS.Count).Should(gomega.Equal(int32(4)))
		gomega.Expect(workerPS.MinCount).Should(gomega.BeNil())
	})

	ginkgo.It("control: a plain elastic RayCluster (no partial strategy) still gets its Workload created", func() {
		testRayCluster := testingraycluster.MakeCluster("plain-elastic", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(localQueue.Name).
			Request(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RequestWorkerGroup(corev1.ResourceCPU, "1").
			Obj()

		ginkgo.By("creating the elastic RayCluster without the partial scale-up strategy")
		behavioral.MustCreate(ctx, k8sClient, testRayCluster)

		ginkgo.By("the Workload is created and carries no minCount")
		var wl kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.HaveLen(1))
			wl = workloads.Items[0]
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(wl.Annotations[workloadslicing.EnabledAnnotationKey]).Should(gomega.Equal(workloadslicing.EnabledAnnotationValue))
		for i := range wl.Spec.PodSets {
			gomega.Expect(wl.Spec.PodSets[i].MinCount).Should(gomega.BeNil())
		}
		ginkgo.By("the Workload is admitted by the scheduler")
		expectWorkloadAdmitted(&wl)
	})
})

// With PartialAdmission off, elastic partial scale-up must still partially admit without minCount.
var _ = ginkgo.Describe("KEP-12100 partial scale-up RayCluster end to end (PartialAdmission off)", func() {
	var (
		ns             *corev1.Namespace
		resourceFlavor *kueue.ResourceFlavor
		clusterQueue   *kueue.ClusterQueue
		localQueue     *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		gomega.Expect(utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
			string(features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp): true,
			string(features.PartialAdmission):                                      false,
		})).Should(gomega.Succeed())
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup())

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		resourceFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("default").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).Resource(corev1.ResourceCPU, "6").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("default", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
	})

	ginkgo.It("partially admits the Workload with the partial strategy and no minCount", func() {
		testRayCluster := testingraycluster.MakeCluster("partial-scale-up", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			NodeAnnotation(rayv1.WorkerNode, constants.PodSetPartialScaleUpMinStartCountAnnotation, "2").
			Queue(localQueue.Name).
			Request(rayv1.HeadNode, corev1.ResourceCPU, "1").
			RequestWorkerGroup(corev1.ResourceCPU, "1").
			ScaleFirstWorkerGroup(8).
			Obj()

		ginkgo.By("creating the elastic RayCluster requesting 1 head and 8 workers under a 6-CPU quota")
		behavioral.MustCreate(ctx, k8sClient, testRayCluster)

		ginkgo.By("the initial Workload has the partial strategy and the worker podSet has no minCount")
		var wl kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			idx := slices.IndexFunc(workloads.Items, func(w kueue.Workload) bool {
				_, found := w.Annotations[workloadslicing.WorkloadSliceReplacementFor]
				return !found
			})
			g.Expect(idx).ShouldNot(gomega.Equal(-1))
			wl = workloads.Items[idx]
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(wl.Annotations[constants.ElasticJobScaleUpStrategyAnnotationKey]).Should(gomega.Equal(constants.ElasticJobScaleUpStrategyPartial))
		workerPS := podset.FindPodSetByName(wl.Spec.PodSets, kueue.NewPodSetReference("workers-group-0"))
		gomega.Expect(workerPS).ShouldNot(gomega.BeNil())
		gomega.Expect(workerPS.MinCount).Should(gomega.BeNil())

		ginkgo.By("the Workload is partially admitted with the 5 workers that fit")
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, &wl, kueue.NewPodSetReference("workers-group-0"), 5)
	})
})
