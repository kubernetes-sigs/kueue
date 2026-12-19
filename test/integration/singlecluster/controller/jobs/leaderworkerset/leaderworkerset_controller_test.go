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
	"context"
	"sync/atomic"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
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
})

var _ = ginkgo.Describe("LeaderWorkerSet controller with Workload creation errors", ginkgo.Label("job:leaderworkerset", "area:jobs"), func() {
	var (
		ns                   *corev1.Namespace
		fl                   *kueue.ResourceFlavor
		cq                   *kueue.ClusterQueue
		lq                   *kueue.LocalQueue
		controllerClient     client.Client
		workloadCreateFailed atomic.Bool
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, false)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadIdentifierAnnotations, true)

		workloadCreateFailed.Store(false)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "lws-workload-error-")

		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			jobframework.WithKubeServerVersion(serverVersionFetcher),
			jobframework.WithEnabledFrameworks([]string{
				leaderworkerset.FrameworkName,
				"pod",
			}),
		), framework.WithNewClient(func(config *rest.Config, options client.Options) (client.Client, error) {
			c, err := client.NewWithWatch(config, options)
			if err != nil {
				return nil, err
			}

			controllerClient = interceptor.NewClient(c, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					wl, isWorkload := obj.(*kueue.Workload)
					if isWorkload &&
						wl.Namespace == ns.Name &&
						wl.Annotations[controllerconstants.ComponentWorkloadIndexAnnotation] == "1" {
						workloadCreateFailed.Store(true)
						return apierrors.NewServiceUnavailable("injected failure creating group 1 Workload")
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			return controllerClient, nil
		}))

		fl = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(ctx, k8sClient, fl)

		cq = utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(fl.Name).
				Resource(corev1.ResourceCPU, "9").
				Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).
			ClusterQueue(cq.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
		behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, fl, true)
	})

	ginkgo.It("Should ungate admitted group Pods when another Workload cannot be created", func() {
		ginkgo.By("Creating and admitting the Workload of group 0")
		lws := testinglws.MakeLeaderWorkerSet("test-lws", ns.Name).
			Queue(lq.Name).
			Replicas(1).
			Size(1).
			Request(corev1.ResourceCPU, "100m").
			RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, lws)

		workload0Key := types.NamespacedName{
			Namespace: ns.Name,
			Name:      leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0"),
		}
		workload1Key := types.NamespacedName{
			Namespace: ns.Name,
			Name:      leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "1"),
		}
		workload0 := &kueue.Workload{}

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, workload0Key, workload0)).Should(gomega.Succeed())
			g.Expect(apimeta.IsStatusConditionTrue(
				workload0.Status.Conditions, kueue.WorkloadAdmitted,
			)).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Scaling to two groups and observing the Workload creation failure")
		gomega.Eventually(func(g gomega.Gomega) {
			current := &leaderworkersetv1.LeaderWorkerSet{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), current)).Should(gomega.Succeed())
			current.Spec.Replicas = new(int32(2))
			g.Expect(k8sClient.Update(ctx, current)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Eventually(workloadCreateFailed.Load, behavioral.Timeout, behavioral.Interval).
			Should(gomega.BeTrue())

		ginkgo.By("Creating the StatefulSet normally created by the LWS operator")
		// envtest does not run the LWS operator or StatefulSet controller.
		sts := testingstatefulset.MakeStatefulSet(lws.Name, ns.Name).
			OwnerReferenceWithUID(
				lws.Name,
				leaderworkersetv1.SchemeGroupVersion.WithKind("LeaderWorkerSet"),
				string(lws.UID),
			).
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Replicas(2).
			Template(*lws.Spec.LeaderWorkerTemplate.WorkerTemplate.DeepCopy()).
			PodTemplateSpecLabel("app", lws.Name+"-pod").
			PodTemplateSpecLabel(leaderworkersetv1.SetNameLabelKey, lws.Name).
			PodTemplateSpecLabel(leaderworkersetv1.WorkerIndexLabelKey, "0").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		ginkgo.By("Waiting until the controller cache contains the StatefulSet")
		gomega.Eventually(func(g gomega.Gomega) {
			cachedSTS := &appsv1.StatefulSet{}
			g.Expect(controllerClient.Get(ctx, client.ObjectKeyFromObject(sts), cachedSTS)).
				Should(gomega.Succeed())
			g.Expect(cachedSTS.UID).Should(gomega.Equal(sts.UID))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Creating gated Pods for both groups")
		pod0 := testingjobspod.MakePod(lws.Name+"-0", ns.Name).
			OwnerReferenceWithUID(
				sts.Name,
				appsv1.SchemeGroupVersion.WithKind("StatefulSet"),
				string(sts.UID),
			).
			Label("app", lws.Name+"-pod").
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Label(leaderworkersetv1.GroupIndexLabelKey, "0").
			Label(leaderworkersetv1.WorkerIndexLabelKey, "0").
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "100m").
			SuspendedByParent(leaderworkerset.FrameworkName).
			PodGroupServingAnnotation().
			KueueSchedulingGate().
			Obj()
		pod0.Spec.RestartPolicy = corev1.RestartPolicyAlways
		behavioral.MustCreate(ctx, k8sClient, pod0)

		pod1 := testingjobspod.MakePod(lws.Name+"-1", ns.Name).
			OwnerReferenceWithUID(
				sts.Name,
				appsv1.SchemeGroupVersion.WithKind("StatefulSet"),
				string(sts.UID),
			).
			Label("app", lws.Name+"-pod").
			Label(leaderworkersetv1.SetNameLabelKey, lws.Name).
			Label(leaderworkersetv1.GroupIndexLabelKey, "1").
			Label(leaderworkersetv1.WorkerIndexLabelKey, "0").
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "100m").
			SuspendedByParent(leaderworkerset.FrameworkName).
			PodGroupServingAnnotation().
			KueueSchedulingGate().
			Obj()
		pod1.Spec.RestartPolicy = corev1.RestartPolicyAlways
		behavioral.MustCreate(ctx, k8sClient, pod1)

		admissionGate := corev1.PodSchedulingGate{
			Name: constants.SchedulingGateName,
		}
		gomega.Expect(pod0.Spec.SchedulingGates).To(gomega.ContainElement(admissionGate))
		gomega.Expect(pod1.Spec.SchedulingGates).To(gomega.ContainElement(admissionGate))
		gomega.Expect(pod0.Labels).NotTo(gomega.HaveKey(kueueconstants.ManagedByKueueLabelKey))
		gomega.Expect(pod1.Labels).NotTo(gomega.HaveKey(kueueconstants.ManagedByKueueLabelKey))

		ginkgo.By("Ungating the same group 0 Pod despite the Workload creation error")
		gotPod0 := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod0), gotPod0)).
				Should(gomega.Succeed())
			g.Expect(gotPod0.Spec.SchedulingGates).
				ShouldNot(gomega.ContainElement(admissionGate))
			g.Expect(gotPod0.UID).Should(gomega.Equal(pod0.UID))
			g.Expect(gotPod0.Labels).Should(gomega.HaveKeyWithValue(
				kueueconstants.ManagedByKueueLabelKey,
				kueueconstants.ManagedByKueueLabelValue,
			))
			g.Expect(gotPod0.Annotations).Should(gomega.HaveKeyWithValue(
				constants.GroupNameAnnotation, workload0Key.Name,
			))
			g.Expect(gotPod0.Annotations).Should(gomega.HaveKeyWithValue(
				controllerconstants.PrebuiltWorkloadAnnotation, workload0Key.Name,
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Adding Kueue metadata to the group 1 Pod while keeping it gated")
		gotPod1 := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod1), gotPod1)).
				Should(gomega.Succeed())
			g.Expect(gotPod1.UID).Should(gomega.Equal(pod1.UID))
			g.Expect(gotPod1.Labels).Should(gomega.HaveKeyWithValue(
				kueueconstants.ManagedByKueueLabelKey,
				kueueconstants.ManagedByKueueLabelValue,
			))
			g.Expect(gotPod1.Annotations).Should(gomega.HaveKeyWithValue(
				constants.GroupNameAnnotation, workload1Key.Name,
			))
			g.Expect(gotPod1.Annotations).Should(gomega.HaveKeyWithValue(
				controllerconstants.PrebuiltWorkloadAnnotation, workload1Key.Name,
			))
			g.Expect(gotPod1.Spec.SchedulingGates).
				Should(gomega.ContainElement(admissionGate))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Keeping group 1 gated while group 0 remains admitted")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, workload1Key, &kueue.Workload{})).
				Should(utiltesting.BeNotFoundError())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod1), gotPod1)).
				Should(gomega.Succeed())
			g.Expect(gotPod1.Spec.SchedulingGates).
				Should(gomega.ContainElement(admissionGate))
			g.Expect(k8sClient.Get(ctx, workload0Key, workload0)).
				Should(gomega.Succeed())
			g.Expect(apimeta.IsStatusConditionTrue(
				workload0.Status.Conditions, kueue.WorkloadAdmitted,
			)).Should(gomega.BeTrue())
		}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
	})
})
