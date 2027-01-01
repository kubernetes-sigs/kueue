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

package extended

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdeploy "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	testingds "sigs.k8s.io/kueue/pkg/util/testingjobs/disaggregatedset"
	leaderworkersettesting "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	testingsts "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

// Kueue does not reconcile Pods in a namespace that managedJobsNamespaceSelector
// doesn't match. A pod-based integration that still marks its Pod template as
// suspended by the parent in such a namespace leaves its Pods gated forever,
// even though the parent has a queue name.
var _ = ginkgo.Describe("ManagedJobsNamespaceSelector with pod-based integrations", ginkgo.Label("feature:managejobswithoutqueuename"), ginkgo.Ordered, func() {
	var (
		ns           *corev1.Namespace
		rf           *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)

	ginkgo.BeforeAll(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "e2e-unmanaged-")
		e2e.UpdateKueueConfigurationAndRestart(ctx, k8sClient, defaultKueueCfg, kindClusterName, func(cfg *config.Configuration) {
			cfg.ManageJobsWithoutQueueName = false
			cfg.ManagedJobsNamespaceSelector = &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      corev1.LabelMetadataName,
					Operator: metav1.LabelSelectorOpNotIn,
					Values:   []string{ns.Name, e2e.GetKueueNamespace(), metav1.NamespaceSystem},
				}},
			}
		})

		rf = utiltestingapi.MakeResourceFlavor("rf-" + ns.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, rf)
		clusterQueue = utiltestingapi.MakeClusterQueue("cq-" + ns.Name).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf.Name).
				Resource(corev1.ResourceCPU, "2").
				Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)
		localQueue = utiltestingapi.MakeLocalQueue("main", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterAll(func() {
		gomega.Expect(behavioral.DeleteAllDisaggregatedSetsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteAllLeaderWorkerSetsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, k8sClient, clusterQueue, true, behavioral.MediumTimeout)
		behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, k8sClient, rf, true, behavioral.MediumTimeout)
		behavioral.ExpectAllPodsInNamespaceDeleted(ctx, k8sClient, ns)
	})

	// expectPodsRunningAndUnmanaged waits for the Pods that match podLabels to be
	// Running without the Kueue scheduling gate, and checks that Kueue created no
	// Workload in the namespace.
	expectPodsRunningAndUnmanaged := func(podLabels map[string]string, wantPods int) {
		ginkgo.GinkgoHelper()
		gomega.Eventually(func(g gomega.Gomega) {
			pods := &corev1.PodList{}
			g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), client.MatchingLabels(podLabels))).To(gomega.Succeed())
			g.Expect(pods.Items).To(gomega.HaveLen(wantPods))
			for _, pod := range pods.Items {
				g.Expect(pod.Spec.SchedulingGates).NotTo(gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
					"Pod %s is gated by Kueue", pod.Name)
				g.Expect(pod.Labels).NotTo(gomega.HaveKey(kueueconstants.ManagedByKueueLabelKey),
					"Pod %s is managed by Kueue", pod.Name)
				g.Expect(pod.Status.Phase).To(gomega.Equal(corev1.PodRunning), "Pod %s is not running", pod.Name)
			}
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Consistently(func(g gomega.Gomega) {
			workloads := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, workloads, client.InNamespace(ns.Name))).To(gomega.Succeed())
			g.Expect(workloads.Items).To(gomega.BeEmpty())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	}

	ginkgo.It("should not gate the Pods of a Deployment with a queue name", func() {
		deployment := testingdeploy.MakeDeployment("deployment", ns.Name).
			Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
			RequestAndLimit(corev1.ResourceCPU, "100m").
			TerminationGracePeriod(1).
			Replicas(2).
			Queue(localQueue.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, deployment)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deployment, true)
		})

		expectPodsRunningAndUnmanaged(deployment.Spec.Selector.MatchLabels, 2)
	})

	ginkgo.It("should not gate the Pods of a StatefulSet with a queue name", func() {
		sts := testingsts.MakeStatefulSet("sts", ns.Name).
			Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
			RequestAndLimit(corev1.ResourceCPU, "100m").
			TerminationGracePeriod(1).
			Replicas(2).
			Queue(localQueue.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, sts, true)
		})

		expectPodsRunningAndUnmanaged(sts.Spec.Selector.MatchLabels, 2)
	})

	ginkgo.It("should not gate the Pods of a LeaderWorkerSet with a queue name", func() {
		lws := leaderworkersettesting.MakeLeaderWorkerSet("lws", ns.Name).
			Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
			Size(2).
			Replicas(1).
			RequestAndLimit(corev1.ResourceCPU, "100m").
			TerminationGracePeriod(1).
			Queue(localQueue.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lws, true)
		})

		expectPodsRunningAndUnmanaged(map[string]string{leaderworkersetv1.SetNameLabelKey: lws.Name}, 2)
	})

	ginkgo.It("should not gate the Pods of a DisaggregatedSet with a queue name", func() {
		ds := testingds.MakeDisaggregatedSet("ds", ns.Name).
			Queue(localQueue.Name).
			Roles(testingds.MakeRole("prefill").
				Replicas(1).
				Image(e2e.GetAgnHostImage()).
				Args(e2e.BehaviorWaitForDeletion...).
				RequestAndLimit(corev1.ResourceCPU, "100m").
				TerminationGracePeriod(1)).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, ds)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ds, true)
		})

		expectPodsRunningAndUnmanaged(map[string]string{disaggregatedsetv1.SetNameLabelKey: ds.Name}, 1)
	})
})
