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

package pod

import (
	"context"
	"maps"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	ctrlconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobcontrollers "sigs.k8s.io/kueue/pkg/controller/jobs"
	"sigs.k8s.io/kueue/pkg/controller/jobs/deployment"
	podcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdeployment "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/webhooks"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

func deploymentParentSuspensionManagerSetup(opts ...jobframework.Option) framework.ManagerSetup {
	return func(ctx context.Context, mgr manager.Manager) {
		// The drift reconciler registers its watch only while the gate is
		// enabled at manager setup; the specs below toggle it per-case.
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DeploymentParentSuspension, true)

		integrationManager := jobcontrollers.NewIntegrationManager()
		integrationManager.EnableIntegration(deployment.FrameworkName)
		opts = append(opts, jobframework.WithIntegrationManager(integrationManager))

		gomega.Expect(indexer.Setup(ctx, mgr.GetFieldIndexer())).To(gomega.Succeed())
		gomega.Expect(podcontroller.SetupIndexes(ctx, mgr.GetFieldIndexer())).To(gomega.Succeed())

		preemptionExpectations := preemptexpectations.New()
		customLabels := metrics.NewCustomLabels(nil)
		cCache := schdcache.New(mgr.GetClient(), schdcache.WithCustomLabels(customLabels))
		queues := integration.NewManager(ctx, mgr.GetClient(), cCache,
			qcache.WithPreemptionExpectations(preemptionExpectations),
			qcache.WithCustomLabels(customLabels),
		)
		opts = append(opts,
			jobframework.WithCache(cCache),
			jobframework.WithQueues(queues),
			jobframework.WithCustomLabels(customLabels),
		)

		podReconciler, err := podcontroller.NewReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetFieldIndexer(),
			mgr.GetEventRecorder(constants.JobControllerName),
			opts...)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(podReconciler.SetupWithManager(mgr)).To(gomega.Succeed())

		configuration := &config.Configuration{}
		mgr.GetScheme().Default(configuration)
		failedCtrl, err := core.SetupControllers(mgr, queues, cCache, configuration,
			core.SetupControllersOpts{PreemptionExpectations: preemptionExpectations, CustomLabels: customLabels})
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)

		deployReconciler, err := deployment.NewReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetFieldIndexer(),
			mgr.GetEventRecorder(constants.JobControllerName),
			opts...)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(deployReconciler.SetupWithManager(mgr)).To(gomega.Succeed())

		gomega.Expect(podcontroller.SetupWebhook(mgr, opts...)).To(gomega.Succeed())
		gomega.Expect(deployment.SetupWebhook(mgr, opts...)).To(gomega.Succeed())
		failedWebhook, err := webhooks.Setup(mgr, nil)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "webhook", failedWebhook)
	}
}

var _ = ginkgo.Describe("Deployment parent suspension", ginkgo.Label("job:pod", "area:jobs"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	ginkgo.BeforeAll(func() {
		fwk.StartManager(ctx, cfg, deploymentParentSuspensionManagerSetup(
			jobframework.WithManageJobsWithoutQueueName(false),
			jobframework.WithKubeServerVersion(serverVersionFetcher),
		))
	})

	ginkgo.AfterAll(func() {
		fwk.StopManager(ctx)
	})

	var (
		ns *corev1.Namespace
		fl *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "pod-deploy-pause-")

		fl = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(ctx, k8sClient, fl)

		cq = utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(fl.Name).
				Resource(corev1.ResourceCPU, "9").
				Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, fl, true)
	})

	// envtest runs no controller-manager, so the ownership chain a Deployment
	// would normally produce is created here. The pod also carries the
	// Deployment template labels: the parent-pause logic lists pods by the
	// Deployment selector, and a real ReplicaSet controller stamps these labels
	// onto the pods it creates.
	makeOwnedPod := func(podName string, rs *appsv1.ReplicaSet) *corev1.Pod {
		ginkgo.GinkgoHelper()
		pod := testingpod.MakePod(podName, ns.Name).
			Queue("lq").
			ManagedByKueueLabel().
			SuspendedByParent(deployment.FrameworkName).
			Image("pause", nil).
			Obj()
		pod.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: appsv1.SchemeGroupVersion.String(),
			Kind:       "ReplicaSet",
			Name:       rs.Name,
			UID:        rs.UID,
			Controller: new(true),
		}}
		maps.Copy(pod.Labels, rs.Spec.Template.Labels)
		return pod
	}

	createOwnedPod := func(podName string) (*appsv1.Deployment, *appsv1.ReplicaSet, *corev1.Pod) {
		ginkgo.GinkgoHelper()
		dep := testingdeployment.MakeDeployment("dep", ns.Name).Queue("lq").Obj()
		behavioral.MustCreate(ctx, k8sClient, dep)

		rs := &appsv1.ReplicaSet{
			Name:      "dep-abc123",
			Namespace: ns.Name,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: appsv1.SchemeGroupVersion.String(),
				Kind:       "Deployment",
				Name:       dep.Name,
				UID:        dep.UID,
				Controller: new(true),
			}},
			Spec: appsv1.ReplicaSetSpec{
				Selector: dep.Spec.Selector,
				Template: dep.Spec.Template,
			},
		}
		behavioral.MustCreate(ctx, k8sClient, rs)

		pod := makeOwnedPod(podName, rs)
		behavioral.MustCreate(ctx, k8sClient, pod)
		return dep, rs, pod
	}

	ginkgo.It("should pause the parent Deployment while the pod is scheduling-gated", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DeploymentParentSuspension, true)

		dep, _, pod := createOwnedPod("dep-pod")

		ginkgo.By("waiting for the pod to be scheduling-gated")
		gomega.Eventually(func(g gomega.Gomega) {
			createdPod := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).To(gomega.Succeed())
			g.Expect(createdPod.Spec.SchedulingGates).To(
				gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("waiting for the workload to be created")
		wlLookupKey := types.NamespacedName{
			Name:      podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID),
			Namespace: ns.Name,
		}
		createdWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the parent Deployment is paused")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeTrue(), "Deployment should be paused")
			g.Expect(updatedDep.Annotations).To(gomega.HaveKeyWithValue(
				ctrlconstants.PausedByKueueAnnotation, "true",
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should unpause the parent Deployment after the workload is admitted", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DeploymentParentSuspension, true)

		dep, _, pod := createOwnedPod("dep-pod")

		ginkgo.By("waiting for the workload to be created")
		wlLookupKey := types.NamespacedName{
			Name:      podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID),
			Namespace: ns.Name,
		}
		createdWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("waiting for the Deployment to be paused")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("admitting the workload")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1").
				Count(createdWorkload.Spec.PodSets[0].Count).
				Obj()).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

		ginkgo.By("checking the scheduling gate is removed")
		gomega.Eventually(func(g gomega.Gomega) {
			createdPod := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).To(gomega.Succeed())
			g.Expect(createdPod.Spec.SchedulingGates).NotTo(
				gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the parent Deployment is unpaused")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeFalse(), "Deployment should be unpaused")
			g.Expect(updatedDep.Annotations).NotTo(gomega.HaveKey(ctrlconstants.PausedByKueueAnnotation))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should unpause the parent Deployment when its template changes while Kueue-paused", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DeploymentParentSuspension, true)

		dep, _, _ := createOwnedPod("dep-pod")

		ginkgo.By("waiting for the Deployment to be paused by Kueue")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeTrue())
			g.Expect(updatedDep.Annotations).To(gomega.HaveKeyWithValue(
				ctrlconstants.PausedByKueueAnnotation, "true",
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("changing the Deployment template")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			updatedDep.Spec.Template.Spec.Containers[0].Image = "nginx:latest"
			g.Expect(k8sClient.Update(ctx, updatedDep)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the Deployment is unpaused due to template drift")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeFalse(), "Deployment should be unpaused after template drift")
			g.Expect(updatedDep.Annotations).NotTo(gomega.HaveKey(ctrlconstants.PausedByKueueAnnotation))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should unpause the parent Deployment when the gated pod is deleted", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DeploymentParentSuspension, true)

		dep, rs, pod := createOwnedPod("dep-pod")

		ginkgo.By("waiting for the Deployment to be paused by Kueue")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("deleting the gated pod")
		gomega.Expect(k8sClient.Delete(ctx, pod)).To(gomega.Succeed())

		ginkgo.By("checking the Deployment is unpaused after pod deletion")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeFalse(), "Deployment should be unpaused after pod deletion")
			g.Expect(updatedDep.Annotations).NotTo(gomega.HaveKey(ctrlconstants.PausedByKueueAnnotation))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("creating a replacement gated pod")
		// envtest runs no Deployment controller, so the replacement the
		// ReplicaSet would create is added by hand.
		replacementPod := makeOwnedPod("dep-pod-replacement", rs)
		behavioral.MustCreate(ctx, k8sClient, replacementPod)

		ginkgo.By("checking the Deployment re-pauses while the replacement waits for quota")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeTrue(), "a replacement gated pod should re-pause the Deployment")
			g.Expect(updatedDep.Annotations).To(gomega.HaveKeyWithValue(
				ctrlconstants.PausedByKueueAnnotation, "true",
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should not pause the parent Deployment when the feature gate is disabled", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DeploymentParentSuspension, false)

		dep, _, pod := createOwnedPod("dep-pod")

		ginkgo.By("waiting for the workload to be created")
		wlLookupKey := types.NamespacedName{
			Name:      podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID),
			Namespace: ns.Name,
		}
		createdWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the Deployment is NOT paused")
		gomega.Consistently(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeFalse(), "Deployment should not be paused when gate is off")
		}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should unpause when an admitted Pod fails while sibling Pods remain gated, and re-pause after recovery", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DeploymentParentSuspension, true)

		dep, rs, gatedPod := createOwnedPod("dep-pod-gated")
		admittedPod := makeOwnedPod("dep-pod-admitted", rs)
		behavioral.MustCreate(ctx, k8sClient, admittedPod)

		gatedWlKey := types.NamespacedName{
			Name:      podcontroller.GetWorkloadNameForPod(gatedPod.Name, gatedPod.UID),
			Namespace: ns.Name,
		}
		admittedWlKey := types.NamespacedName{
			Name:      podcontroller.GetWorkloadNameForPod(admittedPod.Name, admittedPod.UID),
			Namespace: ns.Name,
		}
		createdWorkload := &kueue.Workload{}

		ginkgo.By("waiting for both workloads to be created")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, gatedWlKey, createdWorkload)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, admittedWlKey, createdWorkload)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("waiting for the Deployment to be paused by the gated pod")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeTrue())
			g.Expect(updatedDep.Annotations).To(gomega.HaveKeyWithValue(
				ctrlconstants.PausedByKueueAnnotation, "true",
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("admitting the second pod's workload")
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1").
				Count(createdWorkload.Spec.PodSets[0].Count).
				Obj()).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, admittedWlKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

		ginkgo.By("checking the admitted pod is ungated while the sibling remains gated")
		gomega.Eventually(func(g gomega.Gomega) {
			createdAdmitted := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(admittedPod), createdAdmitted)).To(gomega.Succeed())
			g.Expect(createdAdmitted.Spec.SchedulingGates).NotTo(
				gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the Deployment stays paused while the gated sibling waits for quota")
		gomega.Consistently(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeTrue(), "Deployment should stay paused while a healthy pod is gated")
			g.Expect(updatedDep.Annotations).To(gomega.HaveKeyWithValue(
				ctrlconstants.PausedByKueueAnnotation, "true",
			))
		}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())

		setAdmittedPodStatus := func(update func(status *corev1.PodStatus)) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				createdAdmitted := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(admittedPod), createdAdmitted)).To(gomega.Succeed())
				update(&createdAdmitted.Status)
				g.Expect(k8sClient.Status().Update(ctx, createdAdmitted)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.By("marking the admitted pod as crash-looping")
		setAdmittedPodStatus(func(status *corev1.PodStatus) {
			status.Phase = corev1.PodRunning
			status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:  "c",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			}}
		})

		ginkgo.By("checking the Deployment is unpaused while the sibling remains gated")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeFalse(), "Deployment should be unpaused so the failure surfaces")
			g.Expect(updatedDep.Annotations).NotTo(gomega.HaveKey(ctrlconstants.PausedByKueueAnnotation))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the Deployment stays unpaused while the failure persists")
		gomega.Consistently(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeFalse(), "a failing pod must not be masked by a re-pause")
			g.Expect(updatedDep.Annotations).NotTo(gomega.HaveKey(ctrlconstants.PausedByKueueAnnotation))
		}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the sibling pod is still gated")
		createdGated := &corev1.Pod{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gatedPod), createdGated)).To(gomega.Succeed())
		gomega.Expect(createdGated.Spec.SchedulingGates).To(
			gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
		)

		ginkgo.By("marking the admitted pod as running and Ready again")
		setAdmittedPodStatus(func(status *corev1.PodStatus) {
			status.Phase = corev1.PodRunning
			status.Conditions = []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}}
			status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:  "c",
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}
		})

		ginkgo.By("checking the Deployment re-pauses from the recovered pod's own reconcile")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeTrue(), "Deployment should re-pause once the pod recovered")
			g.Expect(updatedDep.Annotations).To(gomega.HaveKeyWithValue(
				ctrlconstants.PausedByKueueAnnotation, "true",
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should lift a leftover Kueue pause while the feature gate is disabled, even with a gated sibling", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DeploymentParentSuspension, false)

		dep, rs, gatedPod := createOwnedPod("dep-pod-gated")
		admittedPod := makeOwnedPod("dep-pod-admitted", rs)
		behavioral.MustCreate(ctx, k8sClient, admittedPod)

		admittedWlKey := types.NamespacedName{
			Name:      podcontroller.GetWorkloadNameForPod(admittedPod.Name, admittedPod.UID),
			Namespace: ns.Name,
		}
		createdWorkload := &kueue.Workload{}

		ginkgo.By("waiting for the admitted pod's workload to be created")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, admittedWlKey, createdWorkload)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("creating the paused-by-kueue state manually, as the gate is off")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			updatedDep.Spec.Paused = true
			if updatedDep.Annotations == nil {
				updatedDep.Annotations = make(map[string]string, 1)
			}
			updatedDep.Annotations[ctrlconstants.PausedByKueueAnnotation] = "true"
			g.Expect(k8sClient.Update(ctx, updatedDep)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("admitting the second pod's workload")
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1").
				Count(createdWorkload.Spec.PodSets[0].Count).
				Obj()).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, admittedWlKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

		ginkgo.By("checking the admitted pod is ungated while the sibling remains gated")
		gomega.Eventually(func(g gomega.Gomega) {
			createdAdmitted := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(admittedPod), createdAdmitted)).To(gomega.Succeed())
			g.Expect(createdAdmitted.Spec.SchedulingGates).NotTo(
				gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the leftover Kueue pause is lifted even though the sibling is gated")
		gomega.Eventually(func(g gomega.Gomega) {
			updatedDep := &appsv1.Deployment{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), updatedDep)).To(gomega.Succeed())
			g.Expect(updatedDep.Spec.Paused).To(gomega.BeFalse(), "a disabled feature must not keep owning the pause")
			g.Expect(updatedDep.Annotations).NotTo(gomega.HaveKey(ctrlconstants.PausedByKueueAnnotation))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the sibling pod is still gated")
		createdGated := &corev1.Pod{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(gatedPod), createdGated)).To(gomega.Succeed())
		gomega.Expect(createdGated.Spec.SchedulingGates).To(
			gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
		)
	})
})
