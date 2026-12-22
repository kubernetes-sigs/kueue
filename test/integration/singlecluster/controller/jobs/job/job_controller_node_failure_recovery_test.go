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
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/localcapacity"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingalpha "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Non-TAS Job node failure recovery", func() {
	ginkgo.It("evicts and readmits the same Workload before the ordinary recovery timeout", func() {
		features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), map[featuregate.Feature]bool{
			features.DynamicQuotaOrchestration: true,
			features.DQOLocalCapacityProvider:  true,
			features.NonTASNodeFailureRecovery: true,
		})
		wait := &configapi.WaitForPodsReady{
			Timeout:                        metav1.Duration{Duration: time.Minute},
			RecoveryTimeout:                &metav1.Duration{Duration: 2 * time.Minute},
			NodeFailureRecoveryGracePeriod: &metav1.Duration{Duration: 2 * time.Second},
		}
		fwk.StartManagerForSpec(ctx, cfg, managerAndControllersSetup(false, true,
			&configapi.Configuration{WaitForPodsReady: wait}, jobframework.WithWaitForPodsReady(wait)))

		const gpu corev1.ResourceName = "nvidia.com/gpu"
		ginkgo.By("observing capacity from two healthy nodes in a standalone ClusterQueue")
		var nodes []corev1.Node
		for _, name := range []string{"recovery-a", "recovery-b"} {
			nodes = append(nodes, *testingnode.MakeNode(name).Label("pool", "recovery").
				StatusAllocatable(corev1.ResourceList{gpu: resource.MustParse("2")}).Ready().Obj())
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
		for i := range nodes {
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true) })
		}
		flavor := utiltestingapi.MakeResourceFlavor("recovery").NodeLabel("pool", "recovery").Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true) })
		cq := utiltestingapi.MakeClusterQueue("recovery").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(gpu, "1").Obj()).Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true) })
		provider := utiltestingalpha.MakeCapacityProvider("recovery").ControllerName(localcapacity.ControllerName).
			OrchestratedFlavors(flavor.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, provider)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, provider, true) })
		dqo := utiltestingalpha.MakeDynamicQuotaOrchestrator("recovery").DiscoveryProvider(provider.Name, nil).
			SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)
		ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, dqo, true) })
		flavorRef := kueue.ResourceFlavorReference(flavor.Name)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
			g.Expect(cq.Status.EffectiveQuotas).NotTo(gomega.BeNil())
			g.Expect(behavioral.EffectiveNominalQuotas(cq.Status.EffectiveQuotas, flavorRef)[gpu]).To(gomega.Equal("4"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "recovery-")
		ginkgo.DeferCleanup(func() {
			gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})
		lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
		ginkgo.By("admitting a Job and simulating its running Pod on the first node")
		job := testingjob.MakeJob("job", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).RequestAndLimit(gpu, "2").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		jobKey := client.ObjectKeyFromObject(job)
		wlKey := client.ObjectKey{Namespace: ns.Name, Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID)}
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)
		pod := testingpod.MakePod("worker", ns.Name).NodeName(nodes[0].Name).RequestAndLimit(gpu, "2").
			Label(batchv1.ControllerUidLabel, string(job.UID)).
			OwnerReferenceWithUID(job.Name, batchv1.SchemeGroupVersion.WithKind("Job"), string(job.UID)).Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))).To(gomega.Succeed())
		})
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
			job.Status.Active = 1
			job.Status.Ready = new(int32(1))
			g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectPodsReadyCondition(ctx, k8sClient, wlKey)
		wl := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
		uid := wl.UID

		ginkgo.By("losing readiness while the Pod is still bound to the unreachable node")
		earliestTimeout := time.Now().Add(wait.RecoveryTimeout.Duration)
		behavioral.SetNodeCondition(ctx, k8sClient, &nodes[0], &corev1.NodeCondition{
			Type: corev1.NodeReady, Status: corev1.ConditionUnknown, Reason: "NodeStatusUnknown",
		})
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
			job.Status.Ready = new(int32(0))
			g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// Keep the Job active until the eviction is observed so quota cannot be released yet.
		ginkgo.By("checking that the controller records the failure before the ordinary timeout")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, kueue.WorkloadEvictedDueToNodeFailures))
			g.Expect(wl.Status.NodeFailureRecovery).NotTo(gomega.BeNil())
			g.Expect(wl.Status.NodeFailureRecovery.NodeName).To(gomega.Equal(nodes[0].Name))
			g.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
			g.Expect(job.Spec.Suspend).To(gomega.HaveValue(gomega.BeTrue()))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		evicted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
		gomega.Expect(evicted.LastTransitionTime.Time).To(gomega.BeTemporally("<", earliestTimeout))
		gomega.Expect(evicted.LastTransitionTime.Time).To(gomega.BeTemporally("<", wl.Status.NodeFailureRecovery.RecoveryDeadline.Time))
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
		gomega.Expect(cq.Status.EffectiveQuotas).NotTo(gomega.BeNil())
		gomega.Expect(behavioral.EffectiveNominalQuotas(cq.Status.EffectiveQuotas, flavorRef)[gpu]).To(gomega.Equal("2"))

		ginkgo.By("simulating Pod termination and waiting for the scheduler to clear the recovery state")
		gomega.Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, jobKey, job)).To(gomega.Succeed())
			job.Status.Active = 0
			g.Expect(k8sClient.Status().Update(ctx, job)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, jobKey)
		gomega.Eventually(func(g gomega.Gomega) {
			var current kueue.Workload
			g.Expect(k8sClient.Get(ctx, wlKey, &current)).To(gomega.Succeed())
			g.Expect(current.UID).To(gomega.Equal(uid))
			g.Expect(workload.IsAdmitted(&current)).To(gomega.BeTrue())
			g.Expect(workload.IsEvicted(&current)).To(gomega.BeFalse())
			g.Expect(current.Status.NodeFailureRecovery).To(gomega.BeNil())
			admitted := apimeta.FindStatusCondition(current.Status.Conditions, kueue.WorkloadAdmitted)
			g.Expect(admitted.LastTransitionTime.Time).To(gomega.BeTemporally("<", wl.Status.NodeFailureRecovery.RecoveryDeadline.Time))
			g.Expect(admitted.LastTransitionTime.Time).To(gomega.BeTemporally("<", earliestTimeout))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})
