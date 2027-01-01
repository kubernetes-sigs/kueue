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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/disaggregatedset"
	"sigs.k8s.io/kueue/pkg/controller/jobs/leaderworkerset"
	"sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testinglws "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	testingjobspod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	testingstatefulset "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("LeaderWorkerSet controller with annotationKeysToCopy", ginkgo.Label("job:leaderworkerset", "area:jobs"), func() {
	var (
		ns *corev1.Namespace
		fl *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.CustomMetricLabels, false)
		// The reserved key and the metric source must not reach the set.
		configuration := &configapi.Configuration{
			Integrations: &configapi.Integrations{
				AnnotationKeysToCopy: []string{"toCopyAnnotation", "kueue.x-k8s.io/reserved-annotation"},
			},
			Metrics: configapi.ControllerMetrics{
				CustomLabels: []configapi.ControllerMetricsCustomLabel{
					{
						Name:                "metric_only",
						SourceAnnotationKey: "metricOnlyAnnotation",
						SourceKind:          new(configapi.SourceKindWorkload),
						TrackedValues:       []string{"metricOnlyValue"},
					},
				},
			},
		}
		labelKeysToCopy, annotationsToCopy := jobframework.KeysToCopy(ginkgo.GinkgoLogr, configuration)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			jobframework.WithKubeServerVersion(serverVersionFetcher),
			jobframework.WithEnabledFrameworks([]string{"leaderworkerset.x-k8s.io/leaderworkerset", "pod"}),
			jobframework.WithLabelKeysToCopy(labelKeysToCopy),
			jobframework.WithAnnotationsToCopy(annotationsToCopy),
		))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "lws-annotations-")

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

	ginkgo.It("Should copy the listed annotations only when the Workload is created", func() {
		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "100m").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			Annotation("toCopyAnnotation", "toCopyValue").
			Annotation("doNotCopyAnnotation", "doNotCopyValue").
			Annotation("metricOnlyAnnotation", "metricOnlyValue").
			Annotation("kueue.x-k8s.io/reserved-annotation", "reservedValue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)

		wl := &kueue.Workload{}
		wlKey := types.NamespacedName{Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Expect(wl.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("doNotCopyAnnotation"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("metricOnlyAnnotation"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("kueue.x-k8s.io/reserved-annotation"))

		ginkgo.By("Changing the annotation on the LeaderWorkerSet")
		createdLWS := &leaderworkersetv1.LeaderWorkerSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLWS)).Should(gomega.Succeed())
			createdLWS.Annotations["toCopyAnnotation"] = "changedValue"
			g.Expect(k8sClient.Update(ctx, createdLWS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the Workload keeps the value copied at creation")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
	})
})

var _ = ginkgo.Describe("LeaderWorkerSet controller", ginkgo.Label("job:leaderworkerset", "area:jobs"), func() {
	var (
		ns *corev1.Namespace
		fl *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			jobframework.WithKubeServerVersion(serverVersionFetcher),
			jobframework.WithEnabledFrameworks([]string{"leaderworkerset.x-k8s.io/leaderworkerset", "pod"}),
		))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "lws-")

		fl = utiltestingapi.MakeResourceFlavor("fl").Obj()
	})

	ginkgo.JustBeforeEach(func() {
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

	ginkgo.It("Should complete eviction for an empty PodGroup with a live LeaderWorkerSet owner", func() {
		ginkgo.By("Creating a LeaderWorkerSet whose Workload has no member Pods")
		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue("lq").
			Request(corev1.ResourceCPU, "100m").
			Obj()
		lws.Spec.RolloutStrategy.Type = leaderworkersetv1.RollingUpdateStrategyType
		behavioral.MustCreate(ctx, k8sClient, lws)

		createdLWS := &leaderworkersetv1.LeaderWorkerSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLWS)).Should(gomega.Succeed())
			g.Expect(createdLWS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		wlKey := types.NamespacedName{
			Name:      leaderworkerset.GetWorkloadName(createdLWS.UID, createdLWS.Name, "0"),
			Namespace: ns.Name,
		}
		wl := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Evicting the Workload due to PodsReadyTimeout")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, wl, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
				workload.UpdateRequeueState(wl, 300, 300, behavioral.RealClock)
				return workload.SetEvictedCondition(
					wl,
					behavioral.RealClock.Now(),
					kueue.WorkloadEvictedByPodsReadyTimeout,
					"Exceeded the PodsReady timeout",
				), nil
			})).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying eviction completion releases quota without orphan-finishing the Workload")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).Should(gomega.BeNil())
			g.Expect(apimeta.IsStatusConditionFalse(wl.Status.Conditions, kueue.WorkloadAdmitted)).Should(gomega.BeTrue())
			g.Expect(wl.Finalizers).Should(gomega.ContainElement(kueue.ResourceInUseFinalizerName))
			g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadFinished)).Should(gomega.BeFalse())
			quotaReserved := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
			g.Expect(quotaReserved).ShouldNot(gomega.BeNil())
			g.Expect(quotaReserved.Status).Should(gomega.Equal(metav1.ConditionFalse))
			behavioral.MustHaveOwnerReference(g, wl.OwnerReferences, createdLWS, k8sClient.Scheme())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should set WorkloadAnnotation on the Pod when SchedulerLibraryIntegration is enabled", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, false)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SchedulerLibraryIntegration, true)

		ginkgo.By("Creating a LeaderWorkerSet with a queue")
		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue("lq").
			Obj()
		lws.Spec.RolloutStrategy.Type = leaderworkersetv1.RollingUpdateStrategyType
		behavioral.MustCreate(ctx, k8sClient, lws)

		createdLWS := &leaderworkersetv1.LeaderWorkerSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLWS)).Should(gomega.Succeed())
			g.Expect(createdLWS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Manually creating the underlying StatefulSet a real LeaderWorkerSet controller would create")
		sts := testingstatefulset.MakeStatefulSet(createdLWS.Name, ns.Name).
			Label(leaderworkersetv1.SetNameLabelKey, createdLWS.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Manually creating the Pod a real StatefulSet controller would create")
		workloadName := leaderworkerset.GetWorkloadName(createdLWS.UID, createdLWS.Name, "0")
		pod := testingjobspod.MakePod(createdLWS.Name+"-0", ns.Name).
			OwnerReference(createdSTS.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet")).
			Label(leaderworkersetv1.SetNameLabelKey, createdLWS.Name).
			Label(leaderworkersetv1.GroupIndexLabelKey, "0").
			Annotation(constants.SuspendedByParentAnnotation, leaderworkerset.FrameworkName).
			Gate(constants.SchedulingGateName).
			KueueFinalizer().
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		ginkgo.By("Verifying the Pod carries WorkloadAnnotation")
		gotPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Annotations[constants.RoleHashAnnotation]).ShouldNot(gomega.BeEmpty())
			g.Expect(gotPod.Annotations).Should(
				gomega.HaveKeyWithValue(kueue.WorkloadAnnotation, workloadName),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should set WorkloadAnnotation on the Pod when both TAS and SchedulerLibraryIntegration are disabled", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, false)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SchedulerLibraryIntegration, false)

		ginkgo.By("Creating a LeaderWorkerSet with a queue")
		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue("lq").
			Obj()
		lws.Spec.RolloutStrategy.Type = leaderworkersetv1.RollingUpdateStrategyType
		behavioral.MustCreate(ctx, k8sClient, lws)

		createdLWS := &leaderworkersetv1.LeaderWorkerSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLWS)).Should(gomega.Succeed())
			g.Expect(createdLWS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Manually creating the underlying StatefulSet a real LeaderWorkerSet controller would create")
		sts := testingstatefulset.MakeStatefulSet(createdLWS.Name, ns.Name).
			Label(leaderworkersetv1.SetNameLabelKey, createdLWS.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Manually creating the Pod a real StatefulSet controller would create")
		workloadName := leaderworkerset.GetWorkloadName(createdLWS.UID, createdLWS.Name, "0")
		pod := testingjobspod.MakePod(createdLWS.Name+"-0", ns.Name).
			OwnerReference(createdSTS.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet")).
			Label(leaderworkersetv1.SetNameLabelKey, createdLWS.Name).
			Label(leaderworkersetv1.GroupIndexLabelKey, "0").
			Annotation(constants.SuspendedByParentAnnotation, leaderworkerset.FrameworkName).
			Gate(constants.SchedulingGateName).
			KueueFinalizer().
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		ginkgo.By("Verifying the Pod carries WorkloadAnnotation")
		gotPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Annotations[constants.RoleHashAnnotation]).ShouldNot(gomega.BeEmpty())
			g.Expect(gotPod.Annotations).Should(
				gomega.HaveKeyWithValue(kueue.WorkloadAnnotation, workloadName),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
	ginkgo.It("Should propagate the wait-for-pods-ready annotation from leaderworkerset to workload on create and update", ginkgo.Label("feature:workloadlevelwaitforpodsready"), func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadLevelWaitForPodsReady, true)

		ginkgo.By("creating a leaderworkerset carrying the wait-for-pods-ready annotation")
		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue("lq").
			Request(corev1.ResourceCPU, "100m").
			Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
			Obj()
		lws.Spec.RolloutStrategy.Type = leaderworkersetv1.RollingUpdateStrategyType
		behavioral.MustCreate(ctx, k8sClient, lws)

		ginkgo.By("checking the Workload is created with the annotation copied from the leaderworkerset")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Spec.WaitForPodsReady.TimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(100))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		createdUID := createdWorkload.UID

		ginkgo.By("updating the annotation on the leaderworkerset to a smaller timeout")
		createdLWS := &leaderworkersetv1.LeaderWorkerSet{}
		lwsLookupKey := types.NamespacedName{Name: lws.Name, Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lwsLookupKey, createdLWS)).Should(gomega.Succeed())
			createdLWS.Annotations[controllerconstants.WaitForPodsReadyAnnotation] = `{"timeoutSeconds":50}`
			g.Expect(k8sClient.Update(ctx, createdLWS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the existing Workload's spec is updated in place")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Spec.WaitForPodsReady.TimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(50))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("verifying the Workload was updated in place, not recreated", func() {
			gomega.Expect(createdWorkload.UID).Should(gomega.Equal(createdUID))
		})

		behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
			Reason: jobframework.ReasonUpdatedWorkload,
			Type:   corev1.EventTypeNormal,
			Note:   "Updated workload spec WaitForPodsReady to timeoutSeconds=50",
		})
	})

	ginkgo.It("Should record the LocalQueue workload creation latency", func() {
		behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue("lq").
			Request(corev1.ResourceCPU, "100m").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)

		behavioral.ExpectLQWorkloadCreationLatencyMetric(lq, "LeaderWorkerSet", 1)
	})

	ginkgo.It("Should create the Workload once the class is created, after the retries back off", framework.SlowSpec, ginkgo.Label("feature:jobswatchworkloadpriorityclasses"), func() {
		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "100m").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			WorkloadPriorityClass("missing-wpc").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)

		ginkgo.By("waiting until the next retry is further away than the timeout", func() {
			behavioral.ExpectNextRetryAfterTimeout(fwk.ObservedLogs, ns.Name, lws.Name, "missing-wpc")
		})

		ginkgo.By("checking the workload appears once the class is created", func() {
			wpc := utiltestingapi.MakeWorkloadPriorityClass("missing-wpc").PriorityValue(1000).Obj()
			behavioral.MustCreate(ctx, k8sClient, wpc)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wpc, true)
			})
			behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, wpc.Name, wpc.Value, types.NamespacedName{Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"), Namespace: ns.Name})
		})
	})

	ginkgo.It("Should not create a Workload for an unmanaged LeaderWorkerSet when the class is created", ginkgo.Label("feature:jobswatchworkloadpriorityclasses"), func() {
		lws := testinglws.MakeLeaderWorkerSet("unmanaged-lws", ns.Name).
			Request(corev1.ResourceCPU, "100m").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			WorkloadPriorityClass("unmanaged-wpc").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)

		// The cache gets LeaderWorkerSets in creation order: once the managed one below
		// has a Workload, the class handler can list this one too.
		managedLWS := testinglws.MakeLeaderWorkerSet("managed-lws", ns.Name).
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "100m").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, managedLWS)
		managedWlKey := types.NamespacedName{Name: leaderworkerset.GetWorkloadName(managedLWS.UID, managedLWS.Name, "0"), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, managedWlKey, &kueue.Workload{})).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		wpc := utiltestingapi.MakeWorkloadPriorityClass("unmanaged-wpc").PriorityValue(1000).Obj()
		behavioral.MustCreate(ctx, k8sClient, wpc)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wpc, true)
		})
		wlKey := types.NamespacedName{Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"), Namespace: ns.Name}
		// Long enough for the class event to reach the controller and a reconcile to run.
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
		}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.When("the ResourceFlavor has a taint", func() {
		ginkgo.BeforeEach(func() {
			fl.Spec.NodeTaints = []corev1.Taint{{Key: "example.com/new", Effect: corev1.TaintEffectNoSchedule}}
		})

		ginkgo.It("Should admit the Workload after a toleration for the flavor taint is added", func() {
			lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
				Queue(lq.Name).
				Request(corev1.ResourceCPU, "100m").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			wlKey := types.NamespacedName{Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"), Namespace: ns.Name}
			ginkgo.By("checking the Workload is pending because of the flavor taint", func() {
				wl := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadQuotaReservedReasonNoMatchingFlavor))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			toleration := corev1.Toleration{Key: "example.com/new", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}

			ginkgo.By("adding the toleration to the LeaderWorkerSet", func() {
				createdLWS := &leaderworkersetv1.LeaderWorkerSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLWS)).To(gomega.Succeed())
					createdLWS.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Tolerations = []corev1.Toleration{toleration}
					g.Expect(k8sClient.Update(ctx, createdLWS)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the Workload gets the toleration and a quota reservation", func() {
				behavioral.ExpectWorkloadPodSetTolerations(ctx, k8sClient, wlKey, kueue.DefaultPodSetName, toleration)
				behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)
			})
		})
	})

	ginkgo.It("Should add a toleration to the Workload that holds a quota reservation", func() {
		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "100m").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)

		wlKey := types.NamespacedName{Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"), Namespace: ns.Name}
		ginkgo.By("checking the Workload gets a quota reservation", func() {
			behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)
		})

		var quotaReserved metav1.Condition
		ginkgo.By("saving the QuotaReserved condition of the Workload", func() {
			wl := &kueue.Workload{}
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			quotaReserved = *apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
		})

		toleration := corev1.Toleration{Key: "example.com/new", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}

		ginkgo.By("adding the toleration to the LeaderWorkerSet", func() {
			createdLWS := &leaderworkersetv1.LeaderWorkerSet{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLWS)).To(gomega.Succeed())
				createdLWS.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Tolerations = []corev1.Toleration{toleration}
				g.Expect(k8sClient.Update(ctx, createdLWS)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking the Workload gets the toleration", func() {
			behavioral.ExpectWorkloadPodSetTolerations(ctx, k8sClient, wlKey, kueue.DefaultPodSetName, toleration)
		})

		ginkgo.By("checking the Workload keeps the same quota reservation and is not evicted", func() {
			wl := &kueue.Workload{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionTrue))
				g.Expect(cond.LastTransitionTime).To(gomega.Equal(quotaReserved.LastTransitionTime))
				g.Expect(apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeNil())
			}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should reject changing the queue-name while the Workload holds a quota reservation", func() {
		lq2 := utiltestingapi.MakeLocalQueue("lq2", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq2)

		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "100m").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)

		wlKey := types.NamespacedName{Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"), Namespace: ns.Name}
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)

		ginkgo.By("changing the queue-name label while no replica is Ready", func() {
			createdLWS := &leaderworkersetv1.LeaderWorkerSet{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLWS)).To(gomega.Succeed())
				g.Expect(createdLWS.Status.ReadyReplicas).To(gomega.BeZero())
				createdLWS.Labels[controllerconstants.QueueLabel] = lq2.Name
				g.Expect(k8sClient.Update(ctx, createdLWS, client.DryRunAll)).To(integration.BeForbiddenErrorWithMessage("field is immutable"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should not set the default LocalQueue when updating an unmanaged LeaderWorkerSet with groupIdentity Hash", func() {
		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			GroupIdentity(leaderworkersetv1.GroupIdentityHash).
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)

		ginkgo.By("Creating the default LocalQueue")
		behavioral.MustCreate(ctx, k8sClient, utiltestingapi.MakeLocalQueue("default", ns.Name).ClusterQueue(cq.Name).Obj())

		ginkgo.By("Creating a LeaderWorkerSet with groupIdentity Hash and no queue-name is rejected once the webhook sees the default LocalQueue", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				newLWS := testinglws.MakeLeaderWorkerSet("new-lws", ns.Name).
					GroupIdentity(leaderworkersetv1.GroupIdentityHash).
					RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
					Obj()
				g.Expect(k8sClient.Create(ctx, newLWS, client.DryRunAll)).To(integration.BeForbiddenErrorWithMessage("spec.groupIdentity"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Updating the existing LeaderWorkerSet while no replica is Ready", func() {
			createdLWS := &leaderworkersetv1.LeaderWorkerSet{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLWS)).To(gomega.Succeed())
				createdLWS.Spec.Replicas = new(int32(2))
				g.Expect(k8sClient.Update(ctx, createdLWS)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(createdLWS.Labels).NotTo(gomega.HaveKey(controllerconstants.QueueLabel))
		})
	})

	ginkgo.When("adopted Pods belong to a pending Workload", func() {
		var (
			lws       *leaderworkersetv1.LeaderWorkerSet
			wlKey     types.NamespacedName
			leaderSTS *appsv1.StatefulSet
			workerSTS *appsv1.StatefulSet
			leaderPod *corev1.Pod
			workerPod *corev1.Pod
		)

		expectedGates := []corev1.PodSchedulingGate{
			{Name: constants.SchedulingGateName},
			{Name: kueue.TopologySchedulingGate},
		}

		ginkgo.JustBeforeEach(func() {
			lws = testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
				Queue(lq.Name).
				Size(2).
				Request(corev1.ResourceCPU, "5").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			lws.Spec.LeaderWorkerTemplate.LeaderTemplate = lws.Spec.LeaderWorkerTemplate.WorkerTemplate.DeepCopy()
			behavioral.MustCreate(ctx, k8sClient, lws)

			wlKey = types.NamespacedName{
				Name:      leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"),
				Namespace: ns.Name,
			}
			behavioral.ExpectWorkloadsToBePendingByKeys(ctx, k8sClient, wlKey)

			leaderSTS = testingstatefulset.MakeStatefulSet(lws.Name, ns.Name).
				Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, leaderSTS)

			workerSTS = testingstatefulset.MakeStatefulSet(lws.Name+"-0", ns.Name).
				Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, workerSTS)

			stsGVK := appsv1.SchemeGroupVersion.WithKind("StatefulSet")
			leaderPod = testingjobspod.MakePod(lws.Name+"-0", ns.Name).
				OwnerReferenceWithUID(leaderSTS.Name, stsGVK, string(leaderSTS.UID)).
				Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
				Label(leaderworkersetv1.GroupIndexLabelKey, "0").
				Annotation(constants.SuspendedByParentAnnotation, leaderworkerset.FrameworkName).
				Request(corev1.ResourceCPU, "5").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, leaderPod)

			workerPod = testingjobspod.MakePod(lws.Name+"-0-1", ns.Name).
				OwnerReferenceWithUID(workerSTS.Name, stsGVK, string(workerSTS.UID)).
				Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
				Label(leaderworkersetv1.GroupIndexLabelKey, "0").
				Annotation(leaderworkersetv1.LeaderPodNameAnnotationKey, leaderPod.Name).
				Annotation(constants.SuspendedByParentAnnotation, leaderworkerset.FrameworkName).
				Request(corev1.ResourceCPU, "5").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, workerPod)

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaderPod), leaderPod)).To(gomega.Succeed())
				g.Expect(leaderPod.Labels).To(gomega.HaveKeyWithValue(kueueconstants.ManagedByKueueLabelKey, kueueconstants.ManagedByKueueLabelValue))
				g.Expect(leaderPod.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))

				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workerPod), workerPod)).To(gomega.Succeed())
				g.Expect(workerPod.Labels).To(gomega.HaveKeyWithValue(kueueconstants.ManagedByKueueLabelKey, kueueconstants.ManagedByKueueLabelValue))
				g.Expect(workerPod.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))

				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				behavioral.MustHaveOwnerReference(g, wl.OwnerReferences, leaderPod, k8sClient.Scheme())
				behavioral.MustHaveOwnerReference(g, wl.OwnerReferences, workerPod, k8sClient.Scheme())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// Wait longer than UpdatesBatchPeriod so batched Pod adoption settles
			// before each spec deletes the LeaderWorkerSet or child StatefulSet.
			gomega.Consistently(func(g gomega.Gomega) {
				gotLeader := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaderPod), gotLeader)).To(gomega.Succeed())
				g.Expect(gotLeader.DeletionTimestamp).To(gomega.BeNil())
				g.Expect(gotLeader.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))

				gotWorker := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workerPod), gotWorker)).To(gomega.Succeed())
				g.Expect(gotWorker.DeletionTimestamp).To(gomega.BeNil())
				g.Expect(gotWorker.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))
			}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should keep adopted Pods queued and not delete them when their LeaderWorkerSet is deleted while the Workload is pending", func() {
			leaderPodUID := leaderPod.UID
			workerPodUID := workerPod.UID

			ginkgo.By("Deleting the LeaderWorkerSet while the Workload is still pending", func() {
				gomega.Expect(k8sClient.Delete(ctx, lws)).To(gomega.Succeed())
			})

			ginkgo.By("Verifying adopted Pods are not deleted and remain gated", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					gotLeader := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaderPod), gotLeader)).To(gomega.Succeed())
					g.Expect(gotLeader.UID).To(gomega.Equal(leaderPodUID))
					g.Expect(gotLeader.DeletionTimestamp).To(gomega.BeNil())
					g.Expect(gotLeader.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))

					gotWorker := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workerPod), gotWorker)).To(gomega.Succeed())
					g.Expect(gotWorker.UID).To(gomega.Equal(workerPodUID))
					g.Expect(gotWorker.DeletionTimestamp).To(gomega.BeNil())
					g.Expect(gotWorker.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))
				}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("Raising the ClusterQueue quota so the pending Workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
					cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("20")
					g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
			})

			ginkgo.By("Verifying the original adopted Pods are ungated by the pod controller once admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					gotLeader := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaderPod), gotLeader)).To(gomega.Succeed())
					g.Expect(gotLeader.UID).To(gomega.Equal(leaderPodUID))
					g.Expect(gotLeader.Spec.SchedulingGates).To(gomega.BeEmpty())

					gotWorker := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workerPod), gotWorker)).To(gomega.Succeed())
					g.Expect(gotWorker.UID).To(gomega.Equal(workerPodUID))
					g.Expect(gotWorker.Spec.SchedulingGates).To(gomega.BeEmpty())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should keep adopted Pods queued and not delete them when a child StatefulSet is orphan-deleted while the Workload is pending", func() {
			leaderPodUID := leaderPod.UID
			workerPodUID := workerPod.UID

			ginkgo.By("Clearing the worker Pod OwnerReferences and deleting the worker StatefulSet to simulate GC orphan deletion", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					gotWorker := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workerPod), gotWorker)).To(gomega.Succeed())
					gotWorker.OwnerReferences = nil
					g.Expect(k8sClient.Update(ctx, gotWorker)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(k8sClient.Delete(ctx, workerSTS)).To(gomega.Succeed())
			})

			ginkgo.By("Verifying adopted Pods are not deleted and remain gated", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					gotLeader := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaderPod), gotLeader)).To(gomega.Succeed())
					g.Expect(gotLeader.UID).To(gomega.Equal(leaderPodUID))
					g.Expect(gotLeader.DeletionTimestamp).To(gomega.BeNil())
					g.Expect(gotLeader.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))

					gotWorker := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workerPod), gotWorker)).To(gomega.Succeed())
					g.Expect(gotWorker.UID).To(gomega.Equal(workerPodUID))
					g.Expect(gotWorker.DeletionTimestamp).To(gomega.BeNil())
					g.Expect(gotWorker.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))
				}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("Raising the ClusterQueue quota so the pending Workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).To(gomega.Succeed())
					cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("20")
					g.Expect(k8sClient.Update(ctx, cq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
			})

			ginkgo.By("Verifying the original adopted Pods are ungated by the pod controller once admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					gotLeader := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaderPod), gotLeader)).To(gomega.Succeed())
					g.Expect(gotLeader.UID).To(gomega.Equal(leaderPodUID))
					g.Expect(gotLeader.Spec.SchedulingGates).To(gomega.BeEmpty())

					gotWorker := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workerPod), gotWorker)).To(gomega.Succeed())
					g.Expect(gotWorker.UID).To(gomega.Equal(workerPodUID))
					g.Expect(gotWorker.Spec.SchedulingGates).To(gomega.BeEmpty())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.It("Should ungate unadopted leader and worker Pods including TAS gate when their LeaderWorkerSet is deleted", func() {
		expectedGates := []corev1.PodSchedulingGate{
			{Name: constants.SchedulingGateName},
			{Name: kueue.TopologySchedulingGate},
		}

		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue(lq.Name).
			Size(2).
			Request(corev1.ResourceCPU, "100m").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			Obj()
		lws.Spec.LeaderWorkerTemplate.LeaderTemplate = lws.Spec.LeaderWorkerTemplate.WorkerTemplate.DeepCopy()
		behavioral.MustCreate(ctx, k8sClient, lws)

		wlKey := types.NamespacedName{
			Name:      leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"),
			Namespace: ns.Name,
		}
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)

		leaderSTS := testingstatefulset.MakeStatefulSet(lws.Name, ns.Name).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, leaderSTS)

		workerSTS := testingstatefulset.MakeStatefulSet(lws.Name+"-0", ns.Name).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, workerSTS)

		// Omit GroupIndexLabelKey so the reconciler leaves these Pods unadopted
		// (without kueue.x-k8s.io/managed) while the LeaderWorkerSet exists.
		stsGVK := appsv1.SchemeGroupVersion.WithKind("StatefulSet")
		leaderPod := testingjobspod.MakePod(lws.Name+"-0", ns.Name).
			OwnerReferenceWithUID(leaderSTS.Name, stsGVK, string(leaderSTS.UID)).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Annotation(constants.SuspendedByParentAnnotation, leaderworkerset.FrameworkName).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, leaderPod)

		workerPod := testingjobspod.MakePod(lws.Name+"-0-1", ns.Name).
			OwnerReferenceWithUID(workerSTS.Name, stsGVK, string(workerSTS.UID)).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Annotation(leaderworkersetv1.LeaderPodNameAnnotationKey, leaderPod.Name).
			Annotation(constants.SuspendedByParentAnnotation, leaderworkerset.FrameworkName).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, workerPod)

		// Wait longer than UpdatesBatchPeriod so Pod creation events settle
		// before deleting the LeaderWorkerSet without modifying any Pod.
		ginkgo.By("Verifying unadopted Pods remain gated while the LeaderWorkerSet exists", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				gotLeader := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaderPod), gotLeader)).To(gomega.Succeed())
				g.Expect(gotLeader.Labels).NotTo(gomega.HaveKey(kueueconstants.ManagedByKueueLabelKey))
				g.Expect(gotLeader.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))

				gotWorker := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workerPod), gotWorker)).To(gomega.Succeed())
				g.Expect(gotWorker.Labels).NotTo(gomega.HaveKey(kueueconstants.ManagedByKueueLabelKey))
				g.Expect(gotWorker.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))
			}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Deleting the LeaderWorkerSet without modifying Pods or Workloads", func() {
			gomega.Expect(k8sClient.Delete(ctx, lws)).To(gomega.Succeed())
		})

		ginkgo.By("Verifying both unadopted leader and worker Pods have all Kueue scheduling gates removed", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				gotLeader := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leaderPod), gotLeader)).To(gomega.Succeed())
				g.Expect(gotLeader.Spec.SchedulingGates).To(gomega.BeEmpty())

				gotWorker := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(workerPod), gotWorker)).To(gomega.Succeed())
				g.Expect(gotWorker.Spec.SchedulingGates).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should not ungate a Pod suspended by DisaggregatedSet when a LeaderWorkerSet is deleted", func() {
		expectedGates := []corev1.PodSchedulingGate{
			{Name: constants.SchedulingGateName},
			{Name: kueue.TopologySchedulingGate},
		}

		lws := testinglws.MakeLeaderWorkerSet("ds-child-lws", ns.Name).
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "100m").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)

		wlKey := types.NamespacedName{
			Name:      leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"),
			Namespace: ns.Name,
		}
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, wlKey)

		childSTS := testingstatefulset.MakeStatefulSet(lws.Name, ns.Name).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, childSTS)

		stsGVK := appsv1.SchemeGroupVersion.WithKind("StatefulSet")
		dsPod := testingjobspod.MakePod(lws.Name+"-ds-0", ns.Name).
			OwnerReferenceWithUID(childSTS.Name, stsGVK, string(childSTS.UID)).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Annotation(constants.SuspendedByParentAnnotation, disaggregatedset.FrameworkName).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dsPod)

		// Create an unadopted LeaderWorkerSet-suspended Pod afterwards on the same Pod watch stream
		// so its ungating proves the delete reconcile observed both Pods in the cache.
		lwsPod := testingjobspod.MakePod(lws.Name+"-0", ns.Name).
			OwnerReferenceWithUID(childSTS.Name, stsGVK, string(childSTS.UID)).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Annotation(constants.SuspendedByParentAnnotation, leaderworkerset.FrameworkName).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lwsPod)

		ginkgo.By("Deleting the LeaderWorkerSet and waiting for the unadopted LeaderWorkerSet Pod to be ungated", func() {
			gomega.Expect(k8sClient.Delete(ctx, lws)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				got := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lwsPod), got)).To(gomega.Succeed())
				g.Expect(got.Spec.SchedulingGates).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Verifying the DisaggregatedSet-suspended Pod remains gated", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				got := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dsPod), got)).To(gomega.Succeed())
				g.Expect(got.Spec.SchedulingGates).To(gomega.ConsistOf(expectedGates))
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})
})
