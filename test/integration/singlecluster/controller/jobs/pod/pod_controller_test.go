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
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	podcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

const (
	podName     = "test-pod"
	instanceKey = "cloud.provider.com/instance"
)

var (
	wlConditionCmpOpts = cmp.Options{
		cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime", "Reason", "Message", "ObservedGeneration"),
	}
)

func gpuFlavorForPodSet(wl *kueue.Workload, podSet kueue.PodSet) kueue.ResourceFlavorReference {
	for _, assignment := range wl.Status.Admission.PodSetAssignments {
		if assignment.Name == podSet.Name {
			return assignment.Flavors[corev1.ResourceName("nvidia.com/gpu")]
		}
	}
	return ""
}

var _ = ginkgo.Describe("Pod controller", ginkgo.Label("job:pod", "area:jobs"), func() {
	ginkgo.When("manageJobsWithoutQueueName is disabled", func() {
		nsSelector := &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      corev1.LabelMetadataName,
					Operator: metav1.LabelSelectorOpNotIn,
					Values:   []string{"kube-system", "kueue-system"},
				},
			},
		}
		mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		var (
			ns            *corev1.Namespace
			fl            *kueue.ResourceFlavor
			cq            *kueue.ClusterQueue
			lq            *kueue.LocalQueue
			defaultFlavor *kueue.ResourceFlavor
			clusterQueue  *kueue.ClusterQueue
			lookupKey     types.NamespacedName
		)

		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(
				false,
				false,
				nil,
				jobframework.WithManageJobsWithoutQueueName(false),
				jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
				jobframework.WithKubeServerVersion(serverVersionFetcher),
				jobframework.WithLabelKeysToCopy(sets.New("toCopyKey")),
				jobframework.WithEnabledFrameworks([]string{"pod"}),
			))
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").NodeLabel(corev1.LabelArchStable, "arm64").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "1").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, clusterQueue)

			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "pod-")

			fl = utiltestingapi.MakeResourceFlavor("fl").Obj()
			behavioral.MustCreate(ctx, k8sClient, fl)

			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(fl.Name).
					Resource(corev1.ResourceCPU, "9").
					Resource(corev1.ResourceMemory, "36").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)

			lookupKey = types.NamespacedName{Name: podName, Namespace: ns.Name}
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, fl, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.When("Using single pod", func() {
			ginkgo.It("Should reconcile the single pod with the queue name", framework.SlowSpec, func() {
				const cqName = "cluster-queue"

				pod := testingpod.MakePod(podName, ns.Name).
					Queue("test-queue").
					Annotation("provreq.kueue.x-k8s.io/ValidUntilSeconds", "0").
					Annotation("invalid-provreq-prefix/Foo", "Bar").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, pod)

				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdPod.Spec.SchedulingGates).To(
					gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
					"Pod should have scheduling gate",
				)

				gomega.Expect(createdPod.Labels).To(
					gomega.HaveKeyWithValue(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue),
					"Pod should have the label",
				)

				gomega.Expect(createdPod.Finalizers).To(gomega.ContainElement(constants.ManagedByKueueLabelKey),
					"Pod should have finalizer")

				ginkgo.By("checking that workload is created for pod with the queue name")
				createdWorkload := &kueue.Workload{}
				wlLookupKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: ns.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				behavioral.ExpectPodSchedulingGateRemovalSecondsMetricLessOrEqual(podconstants.SchedulingGateName, cqName, false, 0)

				gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(1))

				gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("test-queue")),
					"The Workload should have .spec.queueName set")

				ginkgo.By("checking that workload has ProvisioningRequest annotations")
				gomega.Expect(createdWorkload.Annotations).Should(gomega.Equal(map[string]string{"provreq.kueue.x-k8s.io/ValidUntilSeconds": "0"}))

				ginkgo.By("checking the pod is unsuspended when workload is assigned")

				clusterQueue := utiltestingapi.MakeClusterQueue(cqName).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj(),
					).Obj()
				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(createdWorkload.Spec.PodSets[0].Count).
						Obj()).
					Obj()
				integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

				gomega.Eventually(func(g gomega.Gomega) {
					ok, err := utiltesting.CheckEventRecordedFor(ctx, k8sClient, "Started", corev1.EventTypeNormal, fmt.Sprintf("Admitted by clusterQueue %v", clusterQueue.Name), lookupKey)
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(ok).Should(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, lookupKey, map[string]string{corev1.LabelArchStable: "arm64"})

				gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				gomega.Expect(createdWorkload.Status.Conditions).To(gomega.BeComparableTo(
					[]metav1.Condition{
						{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue},
						{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue},
					},
					wlConditionCmpOpts...,
				))

				behavioral.ExpectPodSchedulingGateRemovalSecondsMetricLessOrEqual(podconstants.SchedulingGateName, cqName, false, 1)

				ginkgo.By("checking the workload is finished and the pod finalizer is removed when pod is succeeded")
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					g.Expect(createdWorkload.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				behavioral.ExpectPodsJustFinalized(ctx, k8sClient, lookupKey)
			})

			ginkgo.It("Should remove finalizers from Pods that are actively deleted after being admitted", func() {
				pod := testingpod.MakePod(podName, ns.Name).Queue("test-queue").Obj()
				behavioral.MustCreate(ctx, k8sClient, pod)

				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdPod.Finalizers).To(gomega.ContainElement(constants.ManagedByKueueLabelKey),
					"Pod should have finalizer")

				ginkgo.By("checking that workload is created for pod with the queue name")
				createdWorkload := &kueue.Workload{}
				wlLookupKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: ns.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("checking the pod is unsuspended when workload is assigned")
				clusterQueue := utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj(),
					).Obj()
				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(createdWorkload.Spec.PodSets[0].Count).
						Obj()).
					Obj()
				integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
					g.Expect(createdPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("checking that the finalizer is removed when the Pod is deleted early")
				gomega.Expect(k8sClient.Delete(ctx, createdPod)).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.It("Should preserve custom finalizers when workload terminates", func() {
				pod := testingpod.MakePod(podName, ns.Name).Queue("test-queue").Obj()
				gomega.Expect(k8sClient.Create(ctx, pod)).Should(gomega.Succeed())

				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdPod.Finalizers).
					To(gomega.ContainElement(constants.ManagedByKueueLabelKey), "Pod should have finalizer")

				ginkgo.By("checking that workload is created for pod with the queue name")
				createdWorkload := &kueue.Workload{}
				wlLookupKey := types.NamespacedName{
					Name:      podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID),
					Namespace: ns.Name,
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("checking the pod is unsuspended when workload is assigned")
				clusterQueue := utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj(),
					).Obj()
				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(createdWorkload.Spec.PodSets[0].Count).
						Obj(),
					).Obj()
				integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
					g.Expect(createdPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("adding custom finalizer to the pod and setting the pod as succeeded")
				customFinalizer := "my.custom/finalizer"

				gomega.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
				updatedPod := createdPod.DeepCopy()

				updatedPod.Finalizers = append(updatedPod.Finalizers, customFinalizer)

				integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, updatedPod)
				gomega.Expect(k8sClient.Patch(ctx, updatedPod, client.MergeFrom(createdPod))).Should(gomega.Succeed())

				ginkgo.By("waiting for the workload to finish")
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("checking that the custom finalizer is preserved")
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
					g.Expect(createdPod.Finalizers).NotTo(gomega.ContainElement(constants.ManagedByKueueLabelKey))
					g.Expect(createdPod.Finalizers).To(gomega.ContainElement(customFinalizer))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.When("A workload is evicted", func() {
				const finalizerName = "kueue.x-k8s.io/integration-test"
				var pod *corev1.Pod

				ginkgo.BeforeEach(func() {
					// A pod must have a dedicated finalizer since we need to verify the pod status
					// after a workload is evicted.
					pod = testingpod.MakePod(podName, ns.Name).Queue("test-queue").Finalizer(finalizerName).Obj()
					ginkgo.By("Creating a pod with queue name")
					behavioral.MustCreate(ctx, k8sClient, pod)
				})
				ginkgo.AfterEach(func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, lookupKey, pod)).Should(gomega.Succeed())
						controllerutil.RemoveFinalizer(pod, finalizerName)
						g.Expect(k8sClient.Update(ctx, pod)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, lookupKey, &corev1.Pod{})).Should(utiltesting.BeNotFoundError())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				// admitWorkloadForPod waits for the pod's Workload and admits it.
				admitWorkloadForPod := func() *kueue.Workload {
					ginkgo.GinkgoHelper()
					localQueue := utiltestingapi.MakeLocalQueue("test-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)

					createdWorkload := &kueue.Workload{}
					wlLookupKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: ns.Name}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					admission := utiltestingapi.MakeAdmission("cluster-queue").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "1").
							Count(createdWorkload.Spec.PodSets[0].Count).
							Obj()).
						Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
					return createdWorkload
				}

				ginkgo.It("Should stop the single pod with the queue name", func() {
					createdPod := &corev1.Pod{}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("checking that workload is created for pod with the queue name")
					createdWorkload := &kueue.Workload{}
					wlLookupKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: ns.Name}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(1))

					gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("test-queue")), "The Workload should have .spec.queueName set")

					ginkgo.By("checking that pod is unsuspended when workload is admitted")
					clusterQueue := utiltestingapi.MakeClusterQueue("cluster-queue").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj(),
						).Obj()
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "1").
							Count(createdWorkload.Spec.PodSets[0].Count).
							Obj()).
						Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, lookupKey, map[string]string{corev1.LabelArchStable: "arm64"})

					gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					gomega.Expect(createdWorkload.Status.Conditions).Should(gomega.BeComparableTo(
						[]metav1.Condition{
							{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue},
							{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue},
						},
						wlConditionCmpOpts...,
					))

					ginkgo.By("checking that pod is stopped when workload is evicted")

					gomega.Expect(
						workload.SetConditionAndUpdate(ctx, k8sClient, createdWorkload, kueue.WorkloadEvicted, metav1.ConditionTrue,
							kueue.WorkloadEvictedByPreemption, "By test", "evict", behavioral.RealClock),
					).Should(gomega.Succeed())
					behavioral.FinishEvictionForWorkloads(ctx, k8sClient, createdWorkload)

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).To(gomega.Succeed())
						g.Expect(createdPod.DeletionTimestamp).ShouldNot(gomega.BeZero())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					gomega.Expect(createdPod.Status.Conditions).Should(gomega.ContainElement(
						gomega.BeComparableTo(
							corev1.PodCondition{
								Type:    "TerminationTarget",
								Status:  "True",
								Reason:  "WorkloadEvictedDueToPreempted",
								Message: "By test",
							},
							cmpopts.IgnoreFields(corev1.PodCondition{}, "LastTransitionTime"),
						),
					))
				})

				ginkgo.It("Should not requeue the pod-owned workload evicted by preemption when SkipReassignmentForPodOwnedWorkloads is enabled", func() {
					createdWorkload := admitWorkloadForPod()

					ginkgo.By("evicting the workload by preemption")
					wlLookupKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: ns.Name}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(
							workload.SetConditionAndUpdate(ctx, k8sClient, createdWorkload, kueue.WorkloadEvicted, metav1.ConditionTrue,
								kueue.WorkloadEvictedByPreemption, "By test", "evict", behavioral.RealClock),
						).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("checking the workload is parked with Requeued=False")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).Should(gomega.ContainElement(gomega.BeComparableTo(
							metav1.Condition{
								Type:    kueue.WorkloadRequeued,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadEvictedByPreemption,
								Message: "By test",
							},
							behavioral.IgnoreConditionTimestampsAndObservedGeneration,
						)))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).Should(gomega.ContainElement(gomega.BeComparableTo(
							metav1.Condition{
								Type:    kueue.WorkloadRequeued,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadEvictedByPreemption,
								Message: "By test",
							},
							behavioral.IgnoreConditionTimestampsAndObservedGeneration,
						)))
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.It("Should not requeue the pod-owned workload evicted due to node failures when SkipReassignmentForPodOwnedWorkloads is enabled", func() {
					createdWorkload := admitWorkloadForPod()

					ginkgo.By("evicting the workload due to node failures")
					wlLookupKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: ns.Name}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(
							workload.SetConditionAndUpdate(ctx, k8sClient, createdWorkload, kueue.WorkloadEvicted, metav1.ConditionTrue,
								kueue.WorkloadEvictedDueToNodeFailures, "By test", "evict", behavioral.RealClock),
						).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("checking the workload is parked with Requeued=False")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).Should(gomega.ContainElement(gomega.BeComparableTo(
							metav1.Condition{
								Type:    kueue.WorkloadRequeued,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadEvictedDueToNodeFailures,
								Message: "By test",
							},
							behavioral.IgnoreConditionTimestampsAndObservedGeneration,
						)))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.It("Should requeue the pod-owned workload evicted by preemption when SkipReassignmentForPodOwnedWorkloads is disabled", func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SkipReassignmentForPodOwnedWorkloads, false)

					createdWorkload := admitWorkloadForPod()

					ginkgo.By("evicting the workload by preemption")
					wlLookupKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: ns.Name}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(
							workload.SetConditionAndUpdate(ctx, k8sClient, createdWorkload, kueue.WorkloadEvicted, metav1.ConditionTrue,
								kueue.WorkloadEvictedByPreemption, "By test", "evict", behavioral.RealClock),
						).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("checking the workload is requeued with Requeued=True")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).Should(gomega.ContainElement(gomega.BeComparableTo(
							metav1.Condition{
								Type:    kueue.WorkloadRequeued,
								Status:  metav1.ConditionTrue,
								Reason:  kueue.WorkloadEvictedByPreemption,
								Message: "By test",
							},
							behavioral.IgnoreConditionTimestampsAndObservedGeneration,
						)))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.When("Pod owner is managed by Kueue", func() {
				ginkgo.It("Should skip the pod when owner is managed by Kueue", func() {
					job := testingjob.MakeJob("parent-job", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Obj()
					behavioral.MustCreate(ctx, k8sClient, job)

					pod := testingpod.MakePod(podName, ns.Name).Queue(lq.Name).Obj()
					gomega.Expect(controllerutil.SetControllerReference(job, pod, k8sClient.Scheme())).To(gomega.Succeed())
					behavioral.MustCreate(ctx, k8sClient, pod)

					createdPod := &corev1.Pod{}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					gomega.Expect(createdPod.Spec.SchedulingGates).NotTo(
						gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
						"Pod shouldn't have scheduling gate",
					)

					gomega.Expect(createdPod.Labels).NotTo(
						gomega.HaveKeyWithValue(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue),
						"Pod shouldn't have the label",
					)

					gomega.Expect(createdPod.Finalizers).NotTo(gomega.ContainElement(constants.ManagedByKueueLabelKey),
						"Pod shouldn't have finalizer")

					wlLookupKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(createdPod.Name, createdPod.UID), Namespace: ns.Name}
					ginkgo.By(fmt.Sprintf("checking that workload '%s' is not created", wlLookupKey))
					createdWorkload := &kueue.Workload{}

					gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(utiltesting.BeNotFoundError())
				})
			})

			ginkgo.When("the queue has admission checks", func() {
				var (
					ns             *corev1.Namespace
					clusterQueueAc *kueue.ClusterQueue
					localQueue     *kueue.LocalQueue
					testFlavor     *kueue.ResourceFlavor
					podLookupKey   *types.NamespacedName
					admissionCheck *kueue.AdmissionCheck
				)

				ginkgo.BeforeEach(func() {
					ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "pod-ac-namespace-")
					admissionCheck = utiltestingapi.MakeAdmissionCheck("check").ControllerName("ac-controller").Obj()
					behavioral.MustCreate(ctx, k8sClient, admissionCheck)
					behavioral.SetAdmissionCheckActive(ctx, k8sClient, admissionCheck, metav1.ConditionTrue)
					clusterQueueAc = utiltestingapi.MakeClusterQueue("prod-cq-with-checks").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas("test-flavor").Resource(corev1.ResourceCPU, "5").Obj(),
						).AdmissionChecks("check").Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueueAc)
					localQueue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(clusterQueueAc.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)
					testFlavor = utiltestingapi.MakeResourceFlavor("test-flavor").NodeLabel(instanceKey, "test-flavor").Obj()
					behavioral.MustCreate(ctx, k8sClient, testFlavor)

					podLookupKey = &types.NamespacedName{Name: podName, Namespace: ns.Name}
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueueAc, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, testFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, admissionCheck, true)
				})

				ginkgo.It("labels and annotations should be propagated from admission check to job", func() {
					createdPod := &corev1.Pod{}
					createdWorkload := &kueue.Workload{}
					pod := testingpod.MakePod(podName, ns.Name).
						Queue(localQueue.Name).
						Request(corev1.ResourceCPU, "5").
						Annotation("old-ann-key", "old-ann-value").
						Label("old-label-key", "old-label-value").
						Obj()

					ginkgo.By("creating the job with pod labels & annotations", func() {
						behavioral.MustCreate(ctx, k8sClient, pod)
					})

					ginkgo.By("fetch the job and verify it is suspended as the checks are not ready", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, *podLookupKey, createdPod)).To(gomega.Succeed())
							g.Expect(createdPod.Spec.SchedulingGates).Should(
								gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
							)
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					wlLookupKey := &types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: ns.Name}
					ginkgo.By("fetch the created workload", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, *wlLookupKey, createdWorkload)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("add labels & annotations to the admission check", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							var newWL kueue.Workload
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdWorkload), &newWL)).To(gomega.Succeed())
							workloadpatching.SetAdmissionCheckState(&newWL.Status.AdmissionChecks, kueue.AdmissionCheckState{
								Name:  "check",
								State: kueue.CheckStateReady,
								PodSetUpdates: []kueue.PodSetUpdate{
									{
										Name: kueue.DefaultPodSetName,
										Labels: map[string]string{
											"label1": "label-value1",
										},
										Annotations: map[string]string{
											"ann1": "ann-value1",
										},
										NodeSelector: map[string]string{
											"selector1": "selector-value1",
										},
									},
								},
							}, behavioral.RealClock)
							g.Expect(k8sClient.Status().Update(ctx, &newWL)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("admit the workload", func() {
						admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueueAc.Name)).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "test-flavor", "1").
								Count(createdWorkload.Spec.PodSets[0].Count).
								Obj()).
							Obj()
						integration.SetQuotaReservation(ctx, k8sClient, *wlLookupKey, admission)
						integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
					})

					ginkgo.By("await for the job to be admitted", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, *podLookupKey, createdPod)).To(gomega.Succeed())
							g.Expect(createdPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the PodSetUpdates are propagated to the running job", func() {
						gomega.Expect(createdPod.Annotations).Should(gomega.HaveKeyWithValue("ann1", "ann-value1"))
						gomega.Expect(createdPod.Annotations).Should(gomega.HaveKeyWithValue("old-ann-key", "old-ann-value"))
						gomega.Expect(createdPod.Labels).Should(gomega.HaveKeyWithValue("label1", "label-value1"))
						gomega.Expect(createdPod.Labels).Should(gomega.HaveKeyWithValue("old-label-key", "old-label-value"))
						gomega.Expect(createdPod.Spec.NodeSelector).Should(gomega.HaveKeyWithValue(instanceKey, "test-flavor"))
						gomega.Expect(createdPod.Spec.NodeSelector).Should(gomega.HaveKeyWithValue("selector1", "selector-value1"))
					})
				})

				ginkgo.It("Should requeue the pod-owned workload evicted by preemption while its pod is still gated when SkipReassignmentForPodOwnedWorkloads is enabled", func() {
					createdPod := &corev1.Pod{}
					createdWorkload := &kueue.Workload{}
					pod := testingpod.MakePod(podName, ns.Name).
						Queue(localQueue.Name).
						Request(corev1.ResourceCPU, "1").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, pod)

					wlLookupKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: ns.Name}
					ginkgo.By("waiting for the pending admission check to be added to the workload", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
							g.Expect(createdWorkload.Status.AdmissionChecks).Should(gomega.ContainElement(
								gomega.HaveField("Name", kueue.AdmissionCheckReference(admissionCheck.Name)),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("reserving quota while the admission check is still pending", func() {
						admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueueAc.Name)).
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "test-flavor", "1").
								Count(createdWorkload.Spec.PodSets[0].Count).
								Obj()).
							Obj()
						integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
						integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
					})

					ginkgo.By("checking the workload is not admitted and the pod is still gated", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
							g.Expect(createdWorkload.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))
							g.Expect(createdWorkload.Status.Conditions).ToNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
							g.Expect(k8sClient.Get(ctx, *podLookupKey, createdPod)).To(gomega.Succeed())
							g.Expect(createdPod.Spec.SchedulingGates).Should(
								gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
							)
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("evicting the workload by preemption", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
							g.Expect(
								workload.SetConditionAndUpdate(ctx, k8sClient, createdWorkload, kueue.WorkloadEvicted, metav1.ConditionTrue,
									kueue.WorkloadEvictedByPreemption, "By test", "evict", behavioral.RealClock),
							).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("checking the workload is requeued with Requeued=True", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
							g.Expect(createdWorkload.Status.Conditions).Should(gomega.ContainElement(gomega.BeComparableTo(
								metav1.Condition{
									Type:    kueue.WorkloadRequeued,
									Status:  metav1.ConditionTrue,
									Reason:  kueue.WorkloadEvictedByPreemption,
									Message: "By test",
								},
								behavioral.IgnoreConditionTimestampsAndObservedGeneration,
							)))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("Should requeue a pod-owned workload that an earlier version parked while its pod was still gated", func() {
					createdPod := &corev1.Pod{}
					createdWorkload := &kueue.Workload{}
					pod := testingpod.MakePod(podName, ns.Name).
						Queue(localQueue.Name).
						Request(corev1.ResourceCPU, "1").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, pod)

					wlLookupKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: ns.Name}
					ginkgo.By("waiting for the workload of the gated pod", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
							g.Expect(k8sClient.Get(ctx, *podLookupKey, createdPod)).To(gomega.Succeed())
							g.Expect(createdPod.Spec.SchedulingGates).Should(
								gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
							)
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("reproducing the status an earlier version left behind: evicted, quota released, parked", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
							apimeta.SetStatusCondition(&createdWorkload.Status.Conditions, metav1.Condition{
								Type:    kueue.WorkloadEvicted,
								Status:  metav1.ConditionTrue,
								Reason:  kueue.WorkloadEvictedByPreemption,
								Message: "By test",
							})
							apimeta.SetStatusCondition(&createdWorkload.Status.Conditions, metav1.Condition{
								Type:    kueue.WorkloadRequeued,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadEvictedByPreemption,
								Message: "By test",
							})
							g.Expect(k8sClient.Status().Update(ctx, createdWorkload)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("checking the workload is requeued while its gated pod is left in place", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
							g.Expect(createdWorkload.Status.Conditions).Should(gomega.ContainElement(gomega.BeComparableTo(
								metav1.Condition{
									Type:    kueue.WorkloadRequeued,
									Status:  metav1.ConditionTrue,
									Reason:  kueue.WorkloadEvictedByPreemption,
									Message: "By test",
								},
								behavioral.IgnoreConditionTimestampsAndObservedGeneration,
							)))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
						gomega.Expect(k8sClient.Get(ctx, *podLookupKey, createdPod)).To(gomega.Succeed())
						gomega.Expect(createdPod.DeletionTimestamp).To(gomega.BeNil())
						gomega.Expect(createdPod.Spec.SchedulingGates).Should(
							gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
						)
					})
				})
			})

			ginkgo.It("Should ungate pod with prebuilt workload", framework.SlowSpec, func() {
				const (
					workloadName = "test-workload"
				)

				pod := testingpod.MakePod(podName, ns.Name).
					Request(corev1.ResourceCPU, "1").
					Queue(lq.Name).
					PrebuiltWorkloadLabel(workloadName).
					Obj()

				ginkgo.By("Creating pod with queue-name", func() {
					behavioral.MustCreate(ctx, k8sClient, pod)
				})

				wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).PodSpec(pod.Spec).Obj()).
					Obj()
				wlLookupKey := types.NamespacedName{Name: workloadName, Namespace: ns.Name}

				ginkgo.By("Creating prebuilt workload with queue-name", func() {
					behavioral.MustCreate(ctx, k8sClient, wl)
				})

				ginkgo.By("Admit workload", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "1").
							Count(wl.Spec.PodSets[0].Count).
							Obj()).
						Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("Workload should not be finished", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))
						g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
						g.Expect(wl.Status.Conditions).ToNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking the pod is unsuspended", func() {
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, lookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
				})

				ginkgo.By("Finish the pod", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod)
				})

				ginkgo.By("Checking the workload is finished ", func() {
					createdWorkload := &kueue.Workload{}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking the poda and wl finalizers are removed when pod is succeeded", func() {
					behavioral.ExpectPodsFinalizedOrGone(ctx, k8sClient, lookupKey)
					behavioral.ExpectWorkloadsFinalizedOrGone(ctx, k8sClient, wlLookupKey)
				})
			})
		})

		ginkgo.When("Using pod group", func() {
			ginkgo.It("Should create the Workload once the class is created, after the retries back off", framework.SlowSpec, ginkgo.Label("feature:jobswatchworkloadpriorityclasses"), func() {
				pod1 := testingpod.MakePod("test-pod1", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue("test-queue").
					WorkloadPriorityClass("missing-wpc").
					Obj()
				pod2 := testingpod.MakePod("test-pod2", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue("test-queue").
					WorkloadPriorityClass("missing-wpc").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				ginkgo.By("waiting until the next retry is further away than the timeout", func() {
					behavioral.ExpectNextRetryAfterTimeout(fwk.ObservedLogs, "group/"+ns.Name, "test-group", "missing-wpc")
				})

				ginkgo.By("checking the workload of the group appears once the class is created", func() {
					wpc := utiltestingapi.MakeWorkloadPriorityClass("missing-wpc").PriorityValue(1000).Obj()
					behavioral.MustCreate(ctx, k8sClient, wpc)
					ginkgo.DeferCleanup(func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wpc, true)
					})
					wlLookupKey := types.NamespacedName{Namespace: ns.Name, Name: "test-group"}
					behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, wpc.Name, wpc.Value, wlLookupKey)
				})
			})

			ginkgo.It("Should ungate pods when admitted and finalize Pods when succeeded", func() {
				ginkgo.By("Creating pods with queue name")
				pod1 := testingpod.MakePod("test-pod1", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue("test-queue").
					Label("dontCopyKey", "dontCopyValue").
					Obj()
				pod2 := testingpod.MakePod("test-pod2", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "1").
					Queue("test-queue").
					Label("toCopyKey", "toCopyValue").
					Label("dontCopyKey", "dontCopyAnotherValue").
					Obj()
				pod1LookupKey := client.ObjectKeyFromObject(pod1)
				pod2LookupKey := client.ObjectKeyFromObject(pod2)

				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				ginkgo.By("checking that workload is created for the pod group with the queue name")
				wlLookupKey := types.NamespacedName{
					Namespace: pod1.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(2))
				gomega.Expect(createdWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(1)))
				gomega.Expect(createdWorkload.Spec.PodSets[1].Count).To(gomega.Equal(int32(1)))

				gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("test-queue")), "The Workload should have .spec.queueName set")

				ginkgo.By("checking that all pods in group are unsuspended when workload is admitted", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name: "4b0469f7",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(int32(1)),
						},
						kueue.PodSetAssignment{
							Name: "bf90803c",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(int32(1)),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod1LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod2LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})

					gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					gomega.Expect(createdWorkload.Status.Conditions).Should(gomega.BeComparableTo(
						[]metav1.Condition{
							{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue},
							{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue},
						},
						wlConditionCmpOpts...,
					))
					ginkgo.By("Checking the workload gets assigned the correct labels.")
					gomega.Expect(createdWorkload.Labels["toCopyKey"]).Should(gomega.Equal("toCopyValue"))
					gomega.Expect(createdWorkload.Labels).ShouldNot(gomega.HaveKey("doNotCopyValue"))
				})

				ginkgo.By("checking that pod group is finalized when all pods in the group succeed", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod1, pod2)

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					behavioral.ExpectPodsJustFinalized(ctx, k8sClient, pod1LookupKey, pod2LookupKey)
				})
			})

			ginkgo.It("Should ungate pods when admitted with fast admission", func() {
				ginkgo.By("Creating pod1 and delaying creation of pod2")
				pod1 := testingpod.MakePod("test-pod1", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Queue("test-queue").
					Obj()
				pod1LookupKey := client.ObjectKeyFromObject(pod1)
				behavioral.MustCreate(ctx, k8sClient, pod1)

				ginkgo.By("checking that workload is created for the pod group with the queue name")
				wlLookupKey := types.NamespacedName{
					Namespace: pod1.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(1))
				gomega.Expect(createdWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))

				gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("test-queue")), "The Workload should have .spec.queueName set")

				ginkgo.By("checking that all pods in group are unsuspended when workload is admitted", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name: "bf90803c",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(int32(2)),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, createdWorkload)

					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod1LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
				})

				pod2 := testingpod.MakePod("test-pod2", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
					Queue("test-queue").
					Obj()
				pod2LookupKey := client.ObjectKeyFromObject(pod2)

				ginkgo.By("Creating pod2 and checking that it is unsuspended", func() {
					behavioral.MustCreate(ctx, k8sClient, pod2)
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod2LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
				})

				ginkgo.By("checking that pod group is finalized when all pods in the group succeed", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod1)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod2)

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					behavioral.ExpectPodsJustFinalized(ctx, k8sClient, pod1LookupKey, pod2LookupKey)
				})
			})

			ginkgo.It("Should release an evicted PodGroup after the Pod deletion deadline", framework.SlowSpec, func() {
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.FastQuotaReleaseInPodIntegration, false)
				const holdFinalizer = "test.example.com/hold"
				pod := testingpod.MakePod("test-pod", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Queue("test-queue").
					Finalizer(holdFinalizer).
					TerminationGracePeriod(15).
					Obj()
				podKey := client.ObjectKeyFromObject(pod)
				behavioral.MustCreate(ctx, k8sClient, pod)
				defer func() {
					gomega.Eventually(func(g gomega.Gomega) {
						createdPod := &corev1.Pod{}
						err := k8sClient.Get(ctx, podKey, createdPod)
						if apierrors.IsNotFound(err) {
							return
						}
						g.Expect(err).NotTo(gomega.HaveOccurred())
						if controllerutil.RemoveFinalizer(createdPod, holdFinalizer) {
							g.Expect(k8sClient.Update(ctx, createdPod)).To(gomega.Succeed())
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				}()

				wlKey := types.NamespacedName{Namespace: ns.Name, Name: "test-group"}
				wl := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(1))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(wl.Spec.PodSets[0].Name).
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(1).
						Obj()).
					Obj()
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, podKey, map[string]string{corev1.LabelArchStable: "arm64"})
				integration.BindPodWithNode(ctx, k8sClient, "node1", pod)
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)

				ginkgo.By("evicting the Workload while its Pod remains Running")
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					g.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, wl, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
						return workload.SetEvictedCondition(wl, behavioral.RealClock.Now(), "ByTest", "by test"), nil
					})).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, podKey, createdPod)).To(gomega.Succeed())
					g.Expect(createdPod.DeletionTimestamp).NotTo(gomega.BeNil())
					g.Expect(createdPod.DeletionGracePeriodSeconds).NotTo(gomega.BeNil())
					g.Expect(createdPod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					g.Expect(wl.Status.Admission).NotTo(gomega.BeNil())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				// Time passing alone does not enqueue the PodGroup; a Pod update triggers the check.
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(time.Now()).To(gomega.BeTemporally(">", createdPod.DeletionTimestamp.Time))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, podKey, createdPod)).To(gomega.Succeed())
					if createdPod.Annotations == nil {
						createdPod.Annotations = make(map[string]string)
					}
					createdPod.Annotations["test.example.com/recheck"] = "after-deadline"
					g.Expect(k8sClient.Update(ctx, createdPod)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					g.Expect(wl.Status.Admission).To(gomega.BeNil())
					g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusFalse(kueue.WorkloadQuotaReserved))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(k8sClient.Get(ctx, podKey, createdPod)).To(gomega.Succeed())
				gomega.Expect(createdPod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
				gomega.Expect(createdPod.DeletionTimestamp).NotTo(gomega.BeNil())
			})

			ginkgo.It("Should keep the running pod group with the queue name if workload is evicted", framework.SlowSpec, func() {
				ginkgo.By("Creating pods with queue name")
				pod1 := testingpod.MakePod("test-pod1", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue("test-queue").
					Obj()
				pod2 := testingpod.MakePod("test-pod2", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue("test-queue").
					Obj()
				pod1LookupKey := client.ObjectKeyFromObject(pod1)
				pod2LookupKey := client.ObjectKeyFromObject(pod2)

				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				ginkgo.By("checking that workload is created for the pod group with the queue name")
				wlLookupKey := types.NamespacedName{
					Namespace: pod1.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(1))
				gomega.Expect(createdWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
				gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("test-queue")), "The Workload should have .spec.queueName set")
				originalWorkloadUID := createdWorkload.UID

				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment("bf90803c").
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(createdWorkload.Spec.PodSets[0].Count).
						Obj()).
					Obj()
				ginkgo.By("checking that all pods in group are unsuspended when workload is admitted", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod1LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod2LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})

					gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					gomega.Expect(createdWorkload.Status.Conditions).Should(gomega.BeComparableTo(
						[]metav1.Condition{
							{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue},
							{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue},
						},
						wlConditionCmpOpts...,
					))
				})

				ginkgo.By("set the pods as running", func() {
					integration.BindPodWithNode(ctx, k8sClient, "node1", pod1, pod2)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod1, pod2)
				})

				createdPod := &corev1.Pod{}
				ginkgo.By("checking that the Pods get a deletion timestamp when the workload is evicted", func() {
					createdWorkload := &kueue.Workload{}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
						g.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, createdWorkload, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
							return workload.SetEvictedCondition(wl, behavioral.RealClock.Now(), "ByTest", "by test"), nil
						})).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, pod1LookupKey, createdPod)).To(gomega.Succeed())
						g.Expect(createdPod.DeletionTimestamp).ShouldNot(gomega.BeZero())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, pod2LookupKey, createdPod)).To(gomega.Succeed())
						g.Expect(createdPod.DeletionTimestamp).ShouldNot(gomega.BeZero())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("finish one pod and fail the other, the eviction should end", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod1)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, pod2)

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).To(gomega.ContainElements(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadWaitingForReplacementPods,
								Status:  metav1.ConditionTrue,
								Reason:  "ByTest",
								Message: "by test",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadAdmitted,
								Status:  metav1.ConditionFalse,
								Reason:  "NoReservation",
								Message: "The workload has no reservation",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
						))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				replacementPod := testingpod.MakePod("test-pod2-replace", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue("test-queue").
					Obj()
				replacementPodLookupKey := client.ObjectKeyFromObject(replacementPod)

				ginkgo.By("creating the replacement pod", func() {
					behavioral.MustCreate(ctx, k8sClient, replacementPod)
				})

				ginkgo.By("checking that pod2 fully removed", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						createdPod := &corev1.Pod{}
						g.Expect(client.IgnoreNotFound(k8sClient.Get(ctx, pod2LookupKey, createdPod))).Should(gomega.Succeed())
						g.Expect(createdPod.Finalizers).NotTo(gomega.ContainElement(constants.ManagedByKueueLabelKey))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("readmitting the workload", func() {
					gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					gomega.Expect(createdWorkload.UID).To(gomega.Equal(originalWorkloadUID))
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, replacementPodLookupKey, map[string]string{corev1.LabelArchStable: "arm64"})

					gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					gomega.Expect(createdWorkload.Status.Conditions).Should(gomega.ContainElement(
						gomega.BeComparableTo(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue}, wlConditionCmpOpts...),
					))
				})

				ginkgo.By("finishing the replacement pod the workload should be finished", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, replacementPod)

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).To(gomega.ContainElements(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadWaitingForReplacementPods,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadPodsReady,
								Message: "No pods need replacement",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadFinished,
								Status:  metav1.ConditionTrue,
								Reason:  "Succeeded",
								Message: "Pods succeeded: 2/2.",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
						))
						behavioral.MustHaveOwnerReference(g, createdWorkload.OwnerReferences, replacementPod, k8sClient.Scheme())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("Should keep the existing workload for pod replacement", framework.SlowSpec, func() {
				ginkgo.By("Creating a single pod with queue and group names")

				pod := testingpod.MakePod("test-pod", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Queue("test-queue").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, pod)

				ginkgo.By("checking that workload is created for the pod group with the queue name")
				wlLookupKey := types.NamespacedName{
					Namespace: pod.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(1))
				gomega.Expect(createdWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(1)))
				gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("test-queue")), "The Workload should have .spec.queueName set")

				ginkgo.By("checking that pod is unsuspended when workload is admitted")
				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment("bf90803c").
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(createdWorkload.Spec.PodSets[0].Count).
						Obj()).
					Obj()
				integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

				podLookupKey := types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}
				behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, podLookupKey, map[string]string{corev1.LabelArchStable: "arm64"})

				// cache the uid of the workload it should be the same until the execution ends otherwise the workload was recreated
				wlUID := createdWorkload.UID

				ginkgo.By("Failing the running pod")
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, pod)
				createdPod := &corev1.Pod{}
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, podLookupKey, createdPod)).To(gomega.Succeed())
					g.Expect(createdPod.Finalizers).Should(gomega.ContainElement(constants.ManagedByKueueLabelKey), "Pod should have finalizer")
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				gomega.Expect(createdPod.Status.Phase).To(gomega.Equal(corev1.PodFailed))

				ginkgo.By("Checking that WaitingForReplacementPods status is set to true", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).To(gomega.ContainElements(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadWaitingForReplacementPods,
								Status:  metav1.ConditionTrue,
								Reason:  podcontroller.WorkloadPodsFailed,
								Message: "Some Failed pods need replacement",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
						))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				gomega.Expect(createdWorkload.DeletionTimestamp.IsZero()).Should(gomega.BeTrue())

				ginkgo.By("Creating a replacement pod in the group")
				replacementPod := testingpod.MakePod("replacement-test-pod", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Queue("test-queue").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, replacementPod)
				replacementPodLookupKey := client.ObjectKeyFromObject(replacementPod)

				ginkgo.By("Checking that WaitingForReplacementPods status is set to false", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).To(gomega.ContainElements(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadWaitingForReplacementPods,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadPodsReady,
								Message: "No pods need replacement",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
						))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Failing the replacement", func() {
					behavioral.ExpectPodsJustFinalized(ctx, k8sClient, podLookupKey)
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, replacementPodLookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, replacementPod)
				})

				ginkgo.By("Checking that WaitingForReplacementPods status is set to true", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).To(gomega.ContainElements(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadWaitingForReplacementPods,
								Status:  metav1.ConditionTrue,
								Reason:  podcontroller.WorkloadPodsFailed,
								Message: "Some Failed pods need replacement",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
						))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Creating a second replacement pod in the group")
				replacementPod2 := testingpod.MakePod("replacement-test-pod2", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("1").
					Queue("test-queue").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, replacementPod2)
				replacementPod2LookupKey := client.ObjectKeyFromObject(replacementPod)

				ginkgo.By("Checking that WaitingForReplacementPods status is set to false", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).To(gomega.ContainElements(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadWaitingForReplacementPods,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadPodsReady,
								Message: "No pods need replacement",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
						))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, replacementPod2LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, replacementPod2)
				behavioral.ExpectPodsJustFinalized(ctx, k8sClient, replacementPodLookupKey, replacementPod2LookupKey)

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					g.Expect(createdWorkload.UID).To(gomega.Equal(wlUID))
					g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.When("replacing a failed pod of an admitted group", func() {
				const roleHash = "role-a"
				var (
					pod1LookupKey   types.NamespacedName
					wlLookupKey     types.NamespacedName
					createdWorkload *kueue.Workload
				)

				ginkgo.JustBeforeEach(func() {
					pod1 := testingpod.MakePod("test-pod1", ns.Name).
						GroupNameLabel("test-group").
						GroupTotalCount("2").
						RoleHash(roleHash).
						Request(corev1.ResourceCPU, "1").
						Queue(lq.Name).
						Obj()
					pod2 := testingpod.MakePod("test-pod2", ns.Name).
						GroupNameLabel("test-group").
						GroupTotalCount("2").
						RoleHash(roleHash).
						Request(corev1.ResourceCPU, "1").
						Queue(lq.Name).
						Obj()
					pod1LookupKey = client.ObjectKeyFromObject(pod1)
					pod2LookupKey := client.ObjectKeyFromObject(pod2)

					behavioral.MustCreate(ctx, k8sClient, pod1)
					behavioral.MustCreate(ctx, k8sClient, pod2)

					wlLookupKey = types.NamespacedName{Namespace: ns.Name, Name: "test-group"}
					createdWorkload = &kueue.Workload{}
					ginkgo.By("checking that the group workload is created")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
						g.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(1))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("admitting the group")
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.NewPodSetReference(roleHash)).
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1").
							Count(2).
							Obj()).
						Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod1LookupKey, nil)
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod2LookupKey, nil)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod1, pod2)
					gomega.Eventually(func(g gomega.Gomega) {
						createdCQ := &kueue.ClusterQueue{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), createdCQ)).To(gomega.Succeed())
						g.Expect(createdCQ.Status.ReservingWorkloads).To(gomega.Equal(int32(1)))
						g.Expect(createdCQ.Status.AdmittedWorkloads).To(gomega.Equal(int32(1)))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("failing one pod of the group")
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, pod2)
				})

				ginkgo.When("PodIntegrationVerifyRoleRequests is enabled", func() {
					ginkgo.It("Should keep an oversized replacement pod gated without disrupting the group", func() {
						ginkgo.By("creating an oversized replacement with the same role-hash")
						replacementPod := testingpod.MakePod("replacement-oversized", ns.Name).
							GroupNameLabel("test-group").
							GroupTotalCount("2").
							RoleHash(roleHash).
							Request(corev1.ResourceCPU, "2").
							Queue(lq.Name).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, replacementPod)
						replacementKey := client.ObjectKeyFromObject(replacementPod)

						ginkgo.By("checking that a Warning is emitted for the oversized replacement")
						gomega.Eventually(func(g gomega.Gomega) {
							ok, err := utiltesting.HasMatchingEventAppeared(ctx, k8sClient, func(e *eventsv1.Event) bool {
								return e.Reason == podcontroller.ReasonPodExceedsRoleRequests &&
									e.Type == corev1.EventTypeWarning &&
									e.Regarding.Name == replacementPod.Name &&
									strings.Contains(e.Note, "requests more cpu than podset")
							})
							g.Expect(err).NotTo(gomega.HaveOccurred())
							g.Expect(ok).To(gomega.BeTrue(), "expected a PodExceedsRoleRequests warning event")
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						ginkgo.By("checking that the replacement stays gated while the group keeps running within its quota")
						gomega.Consistently(func(g gomega.Gomega) {
							created := &corev1.Pod{}
							g.Expect(k8sClient.Get(ctx, replacementKey, created)).To(gomega.Succeed())
							g.Expect(created.Spec.SchedulingGates).To(gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}))

							g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
							g.Expect(createdWorkload.Status.Conditions).NotTo(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
							g.Expect(createdWorkload.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))

							createdPod1 := &corev1.Pod{}
							g.Expect(k8sClient.Get(ctx, pod1LookupKey, createdPod1)).To(gomega.Succeed())
							g.Expect(createdPod1.Status.Phase).To(gomega.Equal(corev1.PodRunning))
							g.Expect(createdPod1.DeletionTimestamp).To(gomega.BeNil())
							g.Expect(createdPod1.Finalizers).To(gomega.ContainElement(podconstants.PodFinalizer))

							createdCQ := &kueue.ClusterQueue{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), createdCQ)).To(gomega.Succeed())
							g.Expect(createdCQ.Status.ReservingWorkloads).To(gomega.Equal(int32(1)))
							g.Expect(createdCQ.Status.AdmittedWorkloads).To(gomega.Equal(int32(1)))
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

						ginkgo.By("replacing the oversized pod with an honest one")
						gomega.Expect(k8sClient.Delete(ctx, replacementPod)).To(gomega.Succeed())
						honestReplacement := testingpod.MakePod("replacement-honest", ns.Name).
							GroupNameLabel("test-group").
							GroupTotalCount("2").
							RoleHash(roleHash).
							Request(corev1.ResourceCPU, "1").
							Queue(lq.Name).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, honestReplacement)
						behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(honestReplacement), nil)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, replacementKey, &corev1.Pod{})).To(utiltesting.BeNotFoundError())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.It("Should ungate an honest replacement pod that fits its role reservation", func() {
						ginkgo.By("creating an honest replacement with the same role-hash")
						replacementPod := testingpod.MakePod("replacement-honest", ns.Name).
							GroupNameLabel("test-group").
							GroupTotalCount("2").
							RoleHash(roleHash).
							Request(corev1.ResourceCPU, "1").
							Queue(lq.Name).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, replacementPod)

						ginkgo.By("checking that the honest replacement is ungated")
						behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(replacementPod), nil)
					})
				})

				ginkgo.When("PodIntegrationVerifyRoleRequests is disabled", func() {
					ginkgo.BeforeEach(func() {
						features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PodIntegrationVerifyRoleRequests, false)
					})

					ginkgo.It("Should ungate an oversized replacement pod", func() {
						ginkgo.By("creating an oversized replacement with the same role-hash")
						replacementPod := testingpod.MakePod("replacement-oversized", ns.Name).
							GroupNameLabel("test-group").
							GroupTotalCount("2").
							RoleHash(roleHash).
							Request(corev1.ResourceCPU, "2").
							Queue(lq.Name).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, replacementPod)

						ginkgo.By("checking that the oversized replacement is ungated")
						behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(replacementPod), nil)
					})

					ginkgo.It("Should ungate an honest replacement pod", func() {
						ginkgo.By("creating an honest replacement with the same role-hash")
						replacementPod := testingpod.MakePod("replacement-honest", ns.Name).
							GroupNameLabel("test-group").
							GroupTotalCount("2").
							RoleHash(roleHash).
							Request(corev1.ResourceCPU, "1").
							Queue(lq.Name).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, replacementPod)

						ginkgo.By("checking that the honest replacement is ungated")
						behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(replacementPod), nil)
					})
				})
			})

			ginkgo.It("Should finish the group if one Pod has the `retriable-in-group: false` annotation", framework.SlowSpec, func() {
				ginkgo.By("Creating pods with queue name")
				pod1 := testingpod.MakePod("test-pod1", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue("test-queue").
					Obj()
				pod2 := testingpod.MakePod("test-pod2", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "1").
					Queue("test-queue").
					Obj()
				pod1LookupKey := client.ObjectKeyFromObject(pod1)
				pod2LookupKey := client.ObjectKeyFromObject(pod2)

				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				ginkgo.By("checking that workload is created for the pod group with the queue name")
				wlLookupKey := types.NamespacedName{
					Namespace: pod1.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(2))
				gomega.Expect(createdWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(1)))
				gomega.Expect(createdWorkload.Spec.PodSets[1].Count).To(gomega.Equal(int32(1)))
				gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("test-queue")), "The Workload should have .spec.queueName set")

				createdPod := &corev1.Pod{}
				ginkgo.By("checking that all pods in group are unsuspended when workload is admitted", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name: "4b0469f7",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(int32(1)),
						},
						kueue.PodSetAssignment{
							Name: "bf90803c",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(int32(1)),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod1LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod2LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})

					gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					gomega.Expect(createdWorkload.Status.Conditions).Should(gomega.BeComparableTo(
						[]metav1.Condition{
							{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue},
							{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue},
						},
						wlConditionCmpOpts...,
					))
				})

				ginkgo.By("checking that the pod group is not finalized if the group has failed", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, pod1, pod2)

					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, pod1LookupKey, createdPod)).To(gomega.Succeed())
						g.Expect(createdPod.Finalizers).Should(gomega.ContainElement(constants.ManagedByKueueLabelKey), "Pod should have finalizer")
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, pod2LookupKey, createdPod)).To(gomega.Succeed())
						g.Expect(createdPod.Finalizers).Should(gomega.ContainElement(constants.ManagedByKueueLabelKey), "Pod should have finalizer")
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				// Create replacement pod with 'retriable-in-group' = false annotation
				replacementPod2 := testingpod.MakePod("replacement-test-pod2", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Image("test-image", nil).
					Annotation(podconstants.RetriableInGroupAnnotationKey, podconstants.RetriableInGroupAnnotationValue).
					Queue("test-queue").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, replacementPod2)
				replacementPod2LookupKey := client.ObjectKeyFromObject(replacementPod2)

				ginkgo.By("checking that unretriable replacement pod is allowed to run", func() {
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, replacementPod2LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
				})

				ginkgo.By("checking that the replaced pod is finalized", func() {
					behavioral.ExpectPodsJustFinalized(ctx, k8sClient, pod1LookupKey)
				})

				ginkgo.By("checking that pod group is finalized when unretriable pod has failed", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, replacementPod2)

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadFinished, kueue.WorkloadFinishedReasonFailed))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					behavioral.ExpectPodsJustFinalized(ctx, k8sClient, pod2LookupKey, replacementPod2LookupKey)
				})
			})

			ginkgo.It("Should finalize and delete excess pods", framework.SlowSpec, func() {
				ginkgo.By("Creating pods with queue name")
				pod1 := testingpod.MakePod("test-pod1", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Queue("test-queue").
					Obj()
				pod2 := testingpod.MakePod("test-pod2", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "1").
					Queue("test-queue").
					Obj()
				excessBasePod := testingpod.MakePod("excess-pod", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "1").
					Queue("test-queue")

				pod1LookupKey := client.ObjectKeyFromObject(pod1)
				pod2LookupKey := client.ObjectKeyFromObject(pod2)

				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				ginkgo.By("checking that workload is created")
				wlLookupKey := types.NamespacedName{
					Namespace: pod1.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(2))
				gomega.Expect(createdWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(1)))
				gomega.Expect(createdWorkload.Spec.PodSets[1].Count).To(gomega.Equal(int32(1)))
				gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("test-queue")), "The Workload should have .spec.queueName set")

				ginkgo.By("checking that excess pod is deleted before admission", func() {
					excessPod := excessBasePod.DeepCopy()
					behavioral.WaitForNextSecondAfterCreation(pod2)
					behavioral.MustCreate(ctx, k8sClient, excessPod)

					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, excessPod, false)
				})

				ginkgo.By("checking that all pods in group are unsuspended when workload is admitted", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name: "4b0469f7",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(int32(1)),
						},
						kueue.PodSetAssignment{
							Name: "bf90803c",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(int32(1)),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod1LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod2LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})

					gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					gomega.Expect(createdWorkload.Status.Conditions).Should(gomega.BeComparableTo(
						[]metav1.Condition{
							{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue},
							{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue},
						},
						wlConditionCmpOpts...,
					))
				})

				ginkgo.By("checking that excess pod is deleted after admission", func() {
					excessPod := excessBasePod.DeepCopy()
					behavioral.MustCreate(ctx, k8sClient, excessPod)

					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, excessPod, false)
				})
			})

			ginkgo.It("Should finalize all Succeeded Pods when deleted", func() {
				ginkgo.By("Creating pods with queue name")
				// Use a number of Pods big enough to cause conflicts when removing finalizers >50% of the time.
				const podCount = 7
				pods := make([]*corev1.Pod, podCount)
				for i := range pods {
					pods[i] = testingpod.MakePod(fmt.Sprintf("test-pod-%d", i), ns.Name).
						GroupNameLabel("test-group").
						GroupTotalCount(strconv.Itoa(podCount)).
						Request(corev1.ResourceCPU, "1").
						Queue("test-queue").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, pods[i])
				}

				ginkgo.By("checking that workload is created for the pod group")
				wlLookupKey := types.NamespacedName{
					Namespace: pods[0].Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("Admitting workload", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name: "4b0469f7",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(int32(podCount)),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					for i := range pods {
						behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(pods[i]), map[string]string{corev1.LabelArchStable: "arm64"})
					}
				})

				ginkgo.By("Finishing and deleting Pods", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pods...)
					for i := range pods {
						gomega.Expect(k8sClient.Delete(ctx, pods[i])).To(gomega.Succeed())
					}

					gomega.Eventually(func(g gomega.Gomega) {
						for i := range pods {
							key := types.NamespacedName{Namespace: ns.Name, Name: fmt.Sprintf("test-pod-%d", i)}
							g.Expect(k8sClient.Get(ctx, key, &corev1.Pod{})).To(utiltesting.BeNotFoundError())
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("Should finalize workload if pods are absent", func() {
				ginkgo.By("Creating pods with queue name")
				pod1 := testingpod.MakePod("test-pod1", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "1").
					Queue("test-queue").
					Obj()
				pod2 := testingpod.MakePod("test-pod2", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "2").
					Queue("test-queue").
					Obj()

				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				ginkgo.By("checking that workload is created for the pod group with the queue name")
				wlLookupKey := types.NamespacedName{
					Namespace: pod1.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(2))
				gomega.Expect(createdWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(1)))
				gomega.Expect(createdWorkload.Spec.PodSets[1].Count).To(gomega.Equal(int32(1)))
				gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("test-queue")), "The Workload should have .spec.queueName set")
				gomega.Expect(createdWorkload.ObjectMeta.Finalizers).To(gomega.ContainElement("kueue.x-k8s.io/resource-in-use"),
					"The Workload should have the finalizer")

				ginkgo.By("checking that workload is finalized when all pods in the group are deleted", func() {
					createdPod := corev1.Pod{}
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod1), &createdPod)).To(gomega.Succeed())
					controllerutil.RemoveFinalizer(&createdPod, constants.ManagedByKueueLabelKey)
					gomega.Expect(k8sClient.Update(ctx, &createdPod)).To(gomega.Succeed())
					gomega.Expect(k8sClient.Delete(ctx, &createdPod)).To(gomega.Succeed())

					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod2), &createdPod)).To(gomega.Succeed())
					controllerutil.RemoveFinalizer(&createdPod, constants.ManagedByKueueLabelKey)
					gomega.Expect(k8sClient.Update(ctx, &createdPod)).To(gomega.Succeed())
					gomega.Expect(k8sClient.Delete(ctx, &createdPod)).To(gomega.Succeed())

					createdWorkload := &kueue.Workload{}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Finalizers).Should(gomega.BeEmpty(), "Expected workload to be finalized")
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("Should not recreate the workload while all pods of the group are terminating", func() {
				ginkgo.By("Creating a pod group whose pods linger Terminating via a holding finalizer")
				const holdFinalizer = "test.example.com/hold"
				makePod := func(name string) *corev1.Pod {
					return testingpod.MakePod(name, ns.Name).
						GroupNameLabel("test-group").
						GroupTotalCount("2").
						Request(corev1.ResourceCPU, "1").
						Queue("test-queue").
						Finalizer(holdFinalizer).
						Obj()
				}
				pod1 := makePod("test-pod1")
				pod2 := makePod("test-pod2")
				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				ginkgo.By("checking that workload is created for the pod group")
				wlLookupKey := types.NamespacedName{
					Namespace: pod1.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("admitting the workload and binding the pods to a node, as the scheduler would", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name:    createdWorkload.Spec.PodSets[0].Name,
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "default"},
							Count:   new(int32(2)),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					for _, p := range []*corev1.Pod{pod1, pod2} {
						behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(p), map[string]string{corev1.LabelArchStable: "arm64"})
					}
					integration.BindPodWithNode(ctx, k8sClient, "test-node", pod1, pod2)
					createdPod := &corev1.Pod{}
					gomega.Eventually(func(g gomega.Gomega) {
						for _, p := range []*corev1.Pod{pod1, pod2} {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), createdPod)).To(gomega.Succeed())
							g.Expect(createdPod.Spec.NodeName).To(gomega.Equal("test-node"))
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("deleting both pods; they linger Terminating because of the holding finalizer", func() {
					gomega.Expect(k8sClient.Delete(ctx, pod1)).To(gomega.Succeed())
					gomega.Expect(k8sClient.Delete(ctx, pod2)).To(gomega.Succeed())

					createdPod := &corev1.Pod{}
					gomega.Eventually(func(g gomega.Gomega) {
						for _, p := range []*corev1.Pod{pod1, pod2} {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), createdPod)).To(gomega.Succeed())
							g.Expect(createdPod.DeletionTimestamp.IsZero()).To(gomega.BeFalse())
							g.Expect(createdPod.Spec.NodeName).To(gomega.Equal("test-node"))
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("stripping Kueue's finalizers from the terminating pods, as the platform would when force-cleaning the cancelled task", func() {
					// Production forensics: on task cancellation the platform deletes the
					// Workload directly, and the pods end up Terminating with no Kueue
					// finalizer; terminating pods that were already scheduled keep it on the
					// ordinary stop path, so strip it explicitly here.
					createdPod := &corev1.Pod{}
					gomega.Eventually(func(g gomega.Gomega) {
						for _, p := range []*corev1.Pod{pod1, pod2} {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), createdPod)).To(gomega.Succeed())
							g.Expect(controllerutil.RemoveFinalizer(createdPod, podconstants.PodFinalizer)).To(gomega.BeTrue())
							g.Expect(k8sClient.Update(ctx, createdPod)).To(gomega.Succeed())
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("deleting the workload, as the platform would when cancelling the task", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						createdWorkload.Finalizers = nil
						g.Expect(k8sClient.Update(ctx, createdWorkload)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Expect(k8sClient.Delete(ctx, createdWorkload)).To(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(utiltesting.BeNotFoundError())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("checking that no workload is created for the all-terminating, finalized group", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
					}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("Should recreate the workload for the all-terminating group when FinalizeTerminatingPodGroups is disabled", func() {
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.FinalizeTerminatingPodGroups, false)
				ginkgo.By("Creating a pod group whose pods linger Terminating via a holding finalizer")
				const holdFinalizer = "test.example.com/hold"
				makePod := func(name string) *corev1.Pod {
					return testingpod.MakePod(name, ns.Name).
						GroupNameLabel("test-group").
						GroupTotalCount("2").
						Request(corev1.ResourceCPU, "1").
						Queue("test-queue").
						Finalizer(holdFinalizer).
						Obj()
				}
				pod1 := makePod("test-pod1")
				pod2 := makePod("test-pod2")
				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				ginkgo.By("checking that workload is created for the pod group")
				wlLookupKey := types.NamespacedName{
					Namespace: pod1.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				originalUID := createdWorkload.UID

				ginkgo.By("admitting the workload and binding the pods to a node, as the scheduler would", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name:    createdWorkload.Spec.PodSets[0].Name,
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "default"},
							Count:   new(int32(2)),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					for _, p := range []*corev1.Pod{pod1, pod2} {
						behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(p), map[string]string{corev1.LabelArchStable: "arm64"})
					}
					integration.BindPodWithNode(ctx, k8sClient, "test-node", pod1, pod2)
					createdPod := &corev1.Pod{}
					gomega.Eventually(func(g gomega.Gomega) {
						for _, p := range []*corev1.Pod{pod1, pod2} {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), createdPod)).To(gomega.Succeed())
							g.Expect(createdPod.Spec.NodeName).To(gomega.Equal("test-node"))
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("deleting both pods; they linger Terminating because of the holding finalizer", func() {
					gomega.Expect(k8sClient.Delete(ctx, pod1)).To(gomega.Succeed())
					gomega.Expect(k8sClient.Delete(ctx, pod2)).To(gomega.Succeed())

					createdPod := &corev1.Pod{}
					gomega.Eventually(func(g gomega.Gomega) {
						for _, p := range []*corev1.Pod{pod1, pod2} {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), createdPod)).To(gomega.Succeed())
							g.Expect(createdPod.DeletionTimestamp.IsZero()).To(gomega.BeFalse())
							g.Expect(createdPod.Spec.NodeName).To(gomega.Equal("test-node"))
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("deleting the workload, as the platform would when cancelling the task", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						createdWorkload.Finalizers = nil
						g.Expect(k8sClient.Update(ctx, createdWorkload)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Expect(k8sClient.Delete(ctx, createdWorkload)).To(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(utiltesting.BeNotFoundError())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("touching a terminating pod to requeue the group, as a controller restart would", func() {
					createdPod := &corev1.Pod{}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod1), createdPod)).To(gomega.Succeed())
						createdPod.Annotations["test.example.com/poke"] = "requeue"
						g.Expect(k8sClient.Update(ctx, createdPod)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("checking that the legacy path re-creates the workload from the admission-mutated pods", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, &kueue.Workload{})).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					recreated := &kueue.Workload{}
					gomega.Expect(k8sClient.Get(ctx, wlLookupKey, recreated)).To(gomega.Succeed())
					gomega.Expect(recreated.UID).ToNot(gomega.Equal(originalUID), "expected a recreated Workload, not the original one")
				})
			})

			ginkgo.It("Should keep the existing workload while all pods of the group linger Terminating", func() {
				ginkgo.By("Creating a pod group whose pods linger Terminating via a holding finalizer")
				const holdFinalizer = "test.example.com/hold"
				makePod := func(name string) *corev1.Pod {
					return testingpod.MakePod(name, ns.Name).
						GroupNameLabel("test-group").
						GroupTotalCount("2").
						Request(corev1.ResourceCPU, "1").
						Queue("test-queue").
						Finalizer(holdFinalizer).
						Obj()
				}
				pod1 := makePod("test-pod1")
				pod2 := makePod("test-pod2")
				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				ginkgo.By("checking that workload is created for the pod group")
				wlLookupKey := types.NamespacedName{
					Namespace: pod1.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					g.Expect(createdWorkload.ObjectMeta.Finalizers).To(gomega.ContainElement("kueue.x-k8s.io/resource-in-use"),
						"The Workload should have the finalizer")
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("deleting both pods; they linger Terminating because of the holding finalizer", func() {
					gomega.Expect(k8sClient.Delete(ctx, pod1)).To(gomega.Succeed())
					gomega.Expect(k8sClient.Delete(ctx, pod2)).To(gomega.Succeed())

					createdPod := &corev1.Pod{}
					gomega.Eventually(func(g gomega.Gomega) {
						for _, p := range []*corev1.Pod{pod1, pod2} {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), createdPod)).To(gomega.Succeed())
							g.Expect(createdPod.DeletionTimestamp.IsZero()).To(gomega.BeFalse())
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("checking that the terminating pods, not the Workload lifecycle, gate finalization: the Workload is untouched", func() {
					// Pins the finalizer-holding shape: pods lingering Terminating in the API
					// must not disturb an existing Workload - only Workload *creation* is
					// gated here (#15148). waitForPodsReady and pod-replacement flows are
					// exercised by their dedicated suites, not this spec.
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.Finalizers).Should(gomega.ContainElement("kueue.x-k8s.io/resource-in-use"))
						g.Expect(createdWorkload.Status.Conditions).Should(gomega.Not(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished)))
					}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("Should create the workload for replacement pods only from the live pods when FinalizeTerminatingPodGroups is enabled", func() {
				const holdFinalizer = "test.example.com/hold"
				makePod := func(name string) *corev1.Pod {
					return testingpod.MakePod(name, ns.Name).
						GroupNameLabel("test-group").
						GroupTotalCount("2").
						Request(corev1.ResourceCPU, "1").
						Queue("test-queue").
						Finalizer(holdFinalizer).
						Obj()
				}
				pod1 := makePod("test-pod1")
				pod2 := makePod("test-pod2")
				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				wlLookupKey := types.NamespacedName{Namespace: ns.Name, Name: "test-group"}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				originalUID := createdWorkload.UID

				ginkgo.By("admitting the workload and binding the pods to a node", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name:    createdWorkload.Spec.PodSets[0].Name,
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "default"},
							Count:   new(int32(2)),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
					for _, p := range []*corev1.Pod{pod1, pod2} {
						behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(p), map[string]string{corev1.LabelArchStable: "arm64"})
					}
					integration.BindPodWithNode(ctx, k8sClient, "test-node", pod1, pod2)
				})

				ginkgo.By("deleting the pods and the workload; the pods linger Terminating on the node", func() {
					gomega.Expect(k8sClient.Delete(ctx, pod1)).To(gomega.Succeed())
					gomega.Expect(k8sClient.Delete(ctx, pod2)).To(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						createdWorkload.Finalizers = nil
						g.Expect(k8sClient.Update(ctx, createdWorkload)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Expect(k8sClient.Delete(ctx, createdWorkload)).To(gomega.Succeed())

					createdPod := &corev1.Pod{}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
						for _, p := range []*corev1.Pod{pod1, pod2} {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), createdPod)).To(gomega.Succeed())
							g.Expect(createdPod.DeletionTimestamp.IsZero()).To(gomega.BeFalse())
							g.Expect(createdPod.Spec.NodeName).To(gomega.Equal("test-node"))
							g.Expect(createdPod.Finalizers).NotTo(gomega.ContainElement(podconstants.PodFinalizer))
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				pod3 := makePod("test-pod3")
				ginkgo.By("creating one replacement pod; the terminating pods do not fill the other slot", func() {
					behavioral.MustCreate(ctx, k8sClient, pod3)
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				pod4 := makePod("test-pod4")
				ginkgo.By("creating the second replacement pod; the workload is built from the replacement pods only", func() {
					behavioral.MustCreate(ctx, k8sClient, pod4)
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
						g.Expect(createdWorkload.UID).NotTo(gomega.Equal(originalUID))
						g.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(1))
						g.Expect(createdWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
						g.Expect(createdWorkload.Spec.PodSets[0].Template.Spec.NodeName).To(gomega.BeEmpty())
						g.Expect(createdWorkload.Spec.PodSets[0].Template.Spec.NodeSelector).To(gomega.BeEmpty())
						owners := make([]string, 0, len(createdWorkload.OwnerReferences))
						for _, ref := range createdWorkload.OwnerReferences {
							owners = append(owners, ref.Name)
						}
						g.Expect(owners).To(gomega.ConsistOf(pod3.Name, pod4.Name))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("admitting the new workload; the replacement pods are ungated while the old pods are still terminating", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name:    createdWorkload.Spec.PodSets[0].Name,
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "default"},
							Count:   new(int32(2)),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
					for _, p := range []*corev1.Pod{pod3, pod4} {
						behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, client.ObjectKeyFromObject(p), map[string]string{corev1.LabelArchStable: "arm64"})
					}
					for _, p := range []*corev1.Pod{pod1, pod2} {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &corev1.Pod{})).To(gomega.Succeed())
					}
				})
			})

			ginkgo.It("Should set WaitingForReplacementPod workload condition to false after replacement", func() {
				podGroupName := "pod-group"

				pod := testingpod.MakePod("pod", ns.Name).
					GroupNameLabel(podGroupName).
					GroupTotalCount("1").
					Queue(lq.Name).
					Request(corev1.ResourceCPU, "1").
					Obj()

				ginkgo.By("creating a pod", func() {
					behavioral.MustCreate(ctx, k8sClient, pod)
				})

				wlKey := types.NamespacedName{Namespace: ns.Name, Name: podGroupName}
				wl := &kueue.Workload{}

				ginkgo.By("checking that the workload is created", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(1))
						g.Expect(wl.Spec.PodSets[0].Count).To(gomega.Equal(int32(1)))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(wl.Spec.PodSets[0].Name).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1").
						Count(wl.Spec.PodSets[0].Count).
						Obj()).
					Obj()

				ginkgo.By("admitting the workload", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("setting evicted condition to true", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
						g.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, wl, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
							return workload.SetEvictedCondition(wl, behavioral.RealClock.Now(), kueue.WorkloadEvictedByPreemption, "By test"), nil
						})).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				podKey := client.ObjectKeyFromObject(pod)
				createdPod := &corev1.Pod{}

				ginkgo.By("checking that the Pod to have a deletionTimestamp", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, podKey, createdPod)).Should(gomega.Succeed())
						g.Expect(createdPod.DeletionTimestamp.IsZero()).To(gomega.BeFalse())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("re-admitting the workload", func() {
					integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("checking that the workload has the condition for WaitingForReplacementPod set to true with reason related to the eviction", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadQuotaReserved,
								Status:  metav1.ConditionTrue,
								Reason:  kueue.WorkloadQuotaReserved,
								Message: "Quota reserved in ClusterQueue cq",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadEvicted,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadQuotaReserved,
								Message: "Previously: By test",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadAdmitted,
								Status:  metav1.ConditionTrue,
								Reason:  kueue.WorkloadAdmitted,
								Message: "The workload is admitted",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadWaitingForReplacementPods,
								Status:  metav1.ConditionTrue,
								Reason:  kueue.WorkloadPreempted,
								Message: "By test",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
						))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				replacementPod := testingpod.MakePod("replacement-pod", ns.Name).
					GroupNameLabel(podGroupName).
					GroupTotalCount("1").
					Queue(lq.Name).
					Request(corev1.ResourceCPU, "1").
					Obj()

				ginkgo.By("creating a replacement pod in the group", func() {
					behavioral.MustCreate(ctx, k8sClient, replacementPod)
				})

				ginkgo.By("checking that the WaitingForReplacementPod condition transition back to false", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
							gomega.BeComparableTo(metav1.Condition{
								Type:    kueue.WorkloadWaitingForReplacementPods,
								Status:  metav1.ConditionFalse,
								Reason:  kueue.WorkloadPodsReady,
								Message: "No pods need replacement",
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
						))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("Should ungate pod after Succeeded phase when serving workload is enabled", framework.SlowSpec, func() {
				ginkgo.By("Creating pods with queue name")
				pod1 := testingpod.MakePod("test-pod1", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					PodGroupServingAnnotation().
					Request(corev1.ResourceCPU, "1").
					Queue("test-queue").
					Obj()
				pod2 := testingpod.MakePod("test-pod2", ns.Name).
					GroupNameLabel("test-group").
					GroupTotalCount("2").
					PodGroupServingAnnotation().
					Request(corev1.ResourceCPU, "1").
					Queue("test-queue").
					Obj()

				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				ginkgo.By("checking that workload is created for the pod group with the queue name")
				wlLookupKey := types.NamespacedName{
					Namespace: pod1.Namespace,
					Name:      "test-group",
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("checking that all pods in group are unsuspended when workload is admitted", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name: "4b0469f7",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(int32(2)),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

					gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					gomega.Expect(createdWorkload.Status.Conditions).Should(gomega.BeComparableTo(
						[]metav1.Condition{
							{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue},
							{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue},
						},
						wlConditionCmpOpts...,
					))
				})

				createdPod2 := &corev1.Pod{}
				ginkgo.By("successfully complete the Pod", func() {
					gomega.Expect(k8sClient.Delete(ctx, pod2)).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod2), createdPod2)).Should(gomega.Succeed())
						createdPod2.Status.Phase = corev1.PodSucceeded
						g.Expect(k8sClient.Status().Update(ctx, createdPod2)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("check the workload doesn't have ReclaimablePods", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
						g.Expect(createdWorkload.Status.ReclaimablePods).Should(gomega.BeEmpty())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.By("finalize pod2", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod2), createdPod2)).Should(gomega.Succeed())
						createdPod2.Finalizers = nil
						g.Expect(k8sClient.Update(ctx, createdPod2)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("await for pod2 to be deleted", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod2), createdPod2)).Should(utiltesting.BeNotFoundError())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("recreate pod2", func() {
					pod2 = testingpod.MakePod("test-pod2", ns.Name).
						GroupNameLabel("test-group").
						GroupTotalCount("2").
						Request(corev1.ResourceCPU, "1").
						Queue("test-queue").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, pod2)
				})

				ginkgo.By("check pod2 is ungated", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod2), createdPod2)).Should(gomega.Succeed())
						g.Expect(createdPod2.Spec.SchedulingGates).Should(gomega.BeEmpty())
					}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("Should ungate pods with prebuilt workload", framework.SlowSpec, func() {
				const (
					workloadName = "test-workload"
				)

				pod1 := testingpod.MakePod("test-pod-1", ns.Name).
					GroupNameLabel(workloadName).
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "1").
					Queue(lq.Name).
					PrebuiltWorkloadLabel(workloadName).
					RoleHash("leader").
					Obj()
				pod2 := testingpod.MakePod("test-pod-2", ns.Name).
					GroupNameLabel(workloadName).
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "2").
					Queue(lq.Name).
					PrebuiltWorkloadLabel(workloadName).
					RoleHash("worker").
					Obj()

				pod1LookupKey := client.ObjectKeyFromObject(pod1)
				pod2LookupKey := client.ObjectKeyFromObject(pod2)

				ginkgo.By("Creating first pod", func() {
					behavioral.MustCreate(ctx, k8sClient, pod1)
				})

				wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).PodSpec(pod1.Spec).Obj(),
						*utiltestingapi.MakePodSet("worker", 1).PodSpec(pod2.Spec).Obj(),
					).
					Obj()
				wlLookupKey := types.NamespacedName{Name: workloadName, Namespace: ns.Name}

				ginkgo.By("Creating prebuilt workload", func() {
					behavioral.MustCreate(ctx, k8sClient, wl)
				})

				ginkgo.By("Admit workload", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						kueue.PodSetAssignment{
							Name: "leader",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(wl.Spec.PodSets[0].Count),
						},
						kueue.PodSetAssignment{
							Name: "worker",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "default",
							},
							Count: new(wl.Spec.PodSets[0].Count),
						},
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("Workload should not be finished", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))
						g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
						g.Expect(wl.Status.Conditions).ToNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking the pod is unsuspended", func() {
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod1LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
				})

				ginkgo.By("Creating second pod", func() {
					behavioral.MustCreate(ctx, k8sClient, pod2)
				})

				ginkgo.By("Workload should be owned by all pods", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.OwnerReferences).Should(gomega.HaveLen(2))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking the second pod is unsuspended", func() {
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod2LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
				})

				ginkgo.By("Finish pods", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod1)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod2)
				})

				ginkgo.By("Checking the workload is finished", func() {
					createdWorkload := &kueue.Workload{}
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
						g.Expect(createdWorkload.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking the pod and wl finalizers are removed when pod is succeeded", func() {
					behavioral.ExpectPodsFinalizedOrGone(ctx, k8sClient, pod1LookupKey, pod2LookupKey)
					behavioral.ExpectWorkloadsFinalizedOrGone(ctx, k8sClient, wlLookupKey)
				})
			})

			ginkgo.It("Should finalize a finished prebuilt workload owned by the pod group", framework.SlowSpec, func() {
				const workloadName = "test-finished-workload"

				pod1 := testingpod.MakePod("test-pod-1", ns.Name).
					GroupNameLabel(workloadName).
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "1").
					Queue(lq.Name).
					PrebuiltWorkloadLabel(workloadName).
					RoleHash("leader").
					Obj()
				pod2 := testingpod.MakePod("test-pod-2", ns.Name).
					GroupNameLabel(workloadName).
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "2").
					Queue(lq.Name).
					PrebuiltWorkloadLabel(workloadName).
					RoleHash("worker").
					Obj()

				pod1LookupKey := client.ObjectKeyFromObject(pod1)
				pod2LookupKey := client.ObjectKeyFromObject(pod2)

				wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).PodSpec(pod1.Spec).Obj(),
						*utiltestingapi.MakePodSet("worker", 1).PodSpec(pod2.Spec).Obj(),
					).
					Finalizers(kueue.ResourceInUseFinalizerName).
					Obj()
				wlLookupKey := types.NamespacedName{Name: workloadName, Namespace: ns.Name}

				ginkgo.By("Creating the pods and the prebuilt workload", func() {
					behavioral.MustCreate(ctx, k8sClient, pod1)
					behavioral.MustCreate(ctx, k8sClient, pod2)
					behavioral.MustCreate(ctx, k8sClient, wl)
				})

				ginkgo.By("Checking the workload is owned by all pods", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.OwnerReferences).Should(gomega.HaveLen(2))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Marking the workload finished", func() {
					integration.FinishWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("Checking the pods and the workload are finalized", func() {
					behavioral.ExpectPodsFinalizedOrGone(ctx, k8sClient, pod1LookupKey, pod2LookupKey)
					behavioral.ExpectWorkloadsFinalizedOrGone(ctx, k8sClient, wlLookupKey)
				})
			})

			ginkgo.It("Should not adopt or delete a foreign non-pod-group Workload sharing the group name", func() {
				const groupName = "shared-wl-name"

				wl := utiltestingapi.MakeWorkload(groupName, ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					PodSets(
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj()
				wlLookupKey := types.NamespacedName{Name: groupName, Namespace: ns.Name}

				ginkgo.By("Creating a non-pod-group Workload with the group name", func() {
					behavioral.MustCreate(ctx, k8sClient, wl)
				})

				ginkgo.By("Admit the foreign Workload", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "1").
							Count(wl.Spec.PodSets[0].Count).
							Obj()).
						Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				pod := testingpod.MakePod("test-pod1", ns.Name).
					GroupNameLabel(groupName).
					GroupTotalCount("1").
					Request(corev1.ResourceCPU, "1").
					Queue(lq.Name).
					Obj()
				podLookupKey := client.ObjectKeyFromObject(pod)

				ginkgo.By("Creating a pod group Pod that collides on the Workload name", func() {
					behavioral.MustCreate(ctx, k8sClient, pod)
				})

				ginkgo.By("Checking the Pod stays scheduling-gated", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						createdPod := &corev1.Pod{}
						g.Expect(k8sClient.Get(ctx, podLookupKey, createdPod)).Should(gomega.Succeed())
						g.Expect(createdPod.Spec.SchedulingGates).To(
							gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
						)
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					gomega.Consistently(func(g gomega.Gomega) {
						createdPod := &corev1.Pod{}
						g.Expect(k8sClient.Get(ctx, podLookupKey, createdPod)).Should(gomega.Succeed())
						g.Expect(createdPod.Spec.SchedulingGates).To(
							gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
						)
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking the foreign Workload is not deleted or rewritten as a pod-group Workload", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						createdWorkload := &kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
						g.Expect(createdWorkload.Annotations).NotTo(gomega.HaveKey(podconstants.IsGroupWorkloadAnnotationKey))
						g.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(1))
						g.Expect(createdWorkload.Spec.PodSets[0].Name).To(gomega.Equal(kueue.DefaultPodSetName))
						g.Expect(createdWorkload.OwnerReferences).To(gomega.BeEmpty())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking a WorkloadNameConflict warning event is emitted", func() {
					behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
						Reason: podcontroller.ReasonWorkloadNameConflict,
						Type:   corev1.EventTypeWarning,
						Note:   fmt.Sprintf(`A Workload named %q already exists but is not a pod group workload; this pod group cannot be admitted`, groupName),
					})
				})
			})

			// A pod group whose pods have all disappeared is finalized before any of the
			// adoption checks run, so a Pod that merely borrows another job's Workload name
			// can drive the reconciler into finalizing that foreign Workload.
			ginkgo.It("Should not finalize a foreign Workload sharing the group name when the pod group has no pods", func() {
				victimJob := testingjob.MakeJob("victim-job", ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Request(corev1.ResourceCPU, "1").
					Obj()

				ginkgo.By("Creating the victim Job", func() {
					behavioral.MustCreate(ctx, k8sClient, victimJob)
				})

				createdVictimJob := &batchv1.Job{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(victimJob), createdVictimJob)).Should(gomega.Succeed())
					g.Expect(createdVictimJob.UID).NotTo(gomega.BeEmpty())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				victimWlKey := types.NamespacedName{
					Name:      workloadjob.GetWorkloadNameForJob(victimJob.Name, createdVictimJob.UID),
					Namespace: ns.Name,
				}
				victimWl := &kueue.Workload{}

				ginkgo.By("Admitting the victim Workload", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, victimWlKey, victimWl)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "fl", "1").
							Count(victimWl.Spec.PodSets[0].Count).
							Obj()).
						Obj()
					integration.SetQuotaReservation(ctx, k8sClient, victimWlKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, victimWl)

					gomega.Expect(k8sClient.Get(ctx, victimWlKey, victimWl)).To(gomega.Succeed())
					gomega.Expect(victimWl.Finalizers).To(gomega.ContainElement(kueue.ResourceInUseFinalizerName))
					gomega.Expect(metav1.GetControllerOfNoCopy(victimWl)).NotTo(gomega.BeNil())
				})

				// No Queue(), so the webhook leaves this Pod unmanaged: no scheduling gate and
				// no pod finalizer. It therefore vanishes immediately on delete, leaving the
				// group with zero pods, which is what drives the reconciler into finalization.
				attackerPod := testingpod.MakePod("attacker-pod", ns.Name).
					GroupNameLabel(victimWlKey.Name).
					GroupTotalCount("1").
					Obj()

				ginkgo.By("Creating and deleting an unmanaged Pod that claims the victim Workload's name as its group", func() {
					behavioral.MustCreate(ctx, k8sClient, attackerPod)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, attackerPod, true)
				})

				ginkgo.By("Checking the victim Workload keeps its finalizer, quota and admission", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, victimWlKey, victimWl)).Should(gomega.Succeed())
						g.Expect(victimWl.Finalizers).To(gomega.ContainElement(kueue.ResourceInUseFinalizerName))
						g.Expect(victimWl.Status.Admission).NotTo(gomega.BeNil())
						g.Expect(victimWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))
						g.Expect(victimWl.Status.Conditions).ToNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
						g.Expect(victimWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
						g.Expect(victimWl.Annotations).NotTo(gomega.HaveKey(podconstants.IsGroupWorkloadAnnotationKey))
						behavioral.MustHaveOwnerReference(g, victimWl.OwnerReferences, createdVictimJob, k8sClient.Scheme())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})
			})
		})

		ginkgo.When("WorkloadIdentifierAnnotations feature gate is enabled", func() {
			ginkgo.It("should create workload and ungate pod group using GroupNameAnnotation", framework.SlowSpec, func() {
				pod1 := testingpod.MakePod("test-pod-annotation-1", ns.Name).
					GroupNameAnnotation("test-group-annotation").
					GroupTotalCount("2").
					Queue(lq.Name).
					Obj()
				pod2 := testingpod.MakePod("test-pod-annotation-2", ns.Name).
					GroupNameAnnotation("test-group-annotation").
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "1").
					Queue(lq.Name).
					Obj()

				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				wlLookupKey := types.NamespacedName{Name: "test-group-annotation", Namespace: ns.Name}
				createdWorkload := &kueue.Workload{}

				ginkgo.By("checking workload is created for the pod group from annotation", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(2))
					gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName(lq.Name)))
				})

				ginkgo.By("admitting the workload", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						utiltestingapi.MakePodSetAssignment(createdWorkload.Spec.PodSets[0].Name).
							Flavor(corev1.ResourceCPU, kueue.ResourceFlavorReference(defaultFlavor.Name)).
							Count(createdWorkload.Spec.PodSets[0].Count).
							Obj(),
						utiltestingapi.MakePodSetAssignment(createdWorkload.Spec.PodSets[1].Name).
							Flavor(corev1.ResourceCPU, kueue.ResourceFlavorReference(defaultFlavor.Name)).
							Count(createdWorkload.Spec.PodSets[1].Count).
							Obj(),
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
				})

				ginkgo.By("checking pods are ungated after admission", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						createdPod1 := &corev1.Pod{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod1), createdPod1)).To(gomega.Succeed())
						g.Expect(createdPod1.Spec.SchedulingGates).Should(gomega.BeEmpty())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						createdPod2 := &corev1.Pod{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod2), createdPod2)).To(gomega.Succeed())
						g.Expect(createdPod2.Spec.SchedulingGates).Should(gomega.BeEmpty())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("should fall back to GroupNameLabel when GroupNameAnnotation is absent", framework.SlowSpec, func() {
				pod1 := testingpod.MakePod("test-pod-label-1", ns.Name).
					GroupNameLabel("test-group-label").
					GroupTotalCount("2").
					Queue(lq.Name).
					Obj()
				pod2 := testingpod.MakePod("test-pod-label-2", ns.Name).
					GroupNameLabel("test-group-label").
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "1").
					Queue(lq.Name).
					Obj()

				behavioral.MustCreate(ctx, k8sClient, pod1)
				behavioral.MustCreate(ctx, k8sClient, pod2)

				wlLookupKey := types.NamespacedName{Name: "test-group-label", Namespace: ns.Name}
				createdWorkload := &kueue.Workload{}

				ginkgo.By("checking workload is created from label fallback", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(2))
					gomega.Expect(createdWorkload.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName(lq.Name)))
				})

				ginkgo.By("admitting the workload", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						utiltestingapi.MakePodSetAssignment(createdWorkload.Spec.PodSets[0].Name).
							Flavor(corev1.ResourceCPU, kueue.ResourceFlavorReference(defaultFlavor.Name)).
							Count(createdWorkload.Spec.PodSets[0].Count).
							Obj(),
						utiltestingapi.MakePodSetAssignment(createdWorkload.Spec.PodSets[1].Name).
							Flavor(corev1.ResourceCPU, kueue.ResourceFlavorReference(defaultFlavor.Name)).
							Count(createdWorkload.Spec.PodSets[1].Count).
							Obj(),
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
				})

				ginkgo.By("checking pods are ungated after admission", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						createdPod1 := &corev1.Pod{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod1), createdPod1)).To(gomega.Succeed())
						g.Expect(createdPod1.Spec.SchedulingGates).Should(gomega.BeEmpty())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						createdPod2 := &corev1.Pod{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod2), createdPod2)).To(gomega.Succeed())
						g.Expect(createdPod2.Spec.SchedulingGates).Should(gomega.BeEmpty())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("should adopt prebuilt workload via PrebuiltWorkloadAnnotation", framework.SlowSpec, func() {
				const workloadName = "test-prebuilt-ann"

				pod1 := testingpod.MakePod("test-pod-pb-ann-1", ns.Name).
					GroupNameAnnotation(workloadName).
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "1").
					Queue(lq.Name).
					PrebuiltWorkloadAnnotation(workloadName).
					RoleHash("leader").
					Obj()
				pod2 := testingpod.MakePod("test-pod-pb-ann-2", ns.Name).
					GroupNameAnnotation(workloadName).
					GroupTotalCount("2").
					Request(corev1.ResourceCPU, "2").
					Queue(lq.Name).
					PrebuiltWorkloadAnnotation(workloadName).
					RoleHash("worker").
					Obj()

				pod1LookupKey := client.ObjectKeyFromObject(pod1)
				pod2LookupKey := client.ObjectKeyFromObject(pod2)

				wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					Annotation(podconstants.IsGroupWorkloadAnnotationKey, podconstants.IsGroupWorkloadAnnotationValue).
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).PodSpec(pod1.Spec).Obj(),
						*utiltestingapi.MakePodSet("worker", 1).PodSpec(pod2.Spec).Obj(),
					).
					Obj()
				wlLookupKey := types.NamespacedName{Name: workloadName, Namespace: ns.Name}

				ginkgo.By("creating prebuilt workload", func() {
					behavioral.MustCreate(ctx, k8sClient, wl)
				})

				ginkgo.By("creating first pod", func() {
					behavioral.MustCreate(ctx, k8sClient, pod1)
				})

				ginkgo.By("admitting the workload", func() {
					admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).PodSets(
						utiltestingapi.MakePodSetAssignment("leader").
							Flavor(corev1.ResourceCPU, kueue.ResourceFlavorReference(defaultFlavor.Name)).
							Count(wl.Spec.PodSets[0].Count).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Flavor(corev1.ResourceCPU, kueue.ResourceFlavorReference(defaultFlavor.Name)).
							Count(wl.Spec.PodSets[1].Count).
							Obj(),
					).Obj()
					integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
					integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
				})

				ginkgo.By("checking no second workload was created", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						wlList := &kueue.WorkloadList{}
						g.Expect(k8sClient.List(ctx, wlList, client.InNamespace(ns.Name))).To(gomega.Succeed())
						g.Expect(wlList.Items).To(gomega.HaveLen(1))
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.By("checking first pod is ungated", func() {
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod1LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
				})

				ginkgo.By("creating second pod", func() {
					behavioral.MustCreate(ctx, k8sClient, pod2)
				})

				ginkgo.By("checking workload is owned by both pods", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.OwnerReferences).Should(gomega.HaveLen(2))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("checking second pod is ungated", func() {
					behavioral.ExpectPodUnsuspendedWithNodeSelectors(ctx, k8sClient, pod2LookupKey, map[string]string{corev1.LabelArchStable: "arm64"})
				})

				ginkgo.By("finishing pods", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod1)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod2)
				})

				ginkgo.By("checking the workload is finished", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
						g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("checking pod and workload finalizers are removed", func() {
					behavioral.ExpectPodsFinalizedOrGone(ctx, k8sClient, pod1LookupKey, pod2LookupKey)
					behavioral.ExpectWorkloadsFinalizedOrGone(ctx, k8sClient, wlLookupKey)
				})
			})

			ginkgo.It("should reject pod with different GroupNameAnnotation and PrebuiltWorkloadAnnotation", func() {
				pod := testingpod.MakePod("test-pod-mismatch", ns.Name).
					GroupNameAnnotation("group-a").
					GroupTotalCount("1").
					Queue(lq.Name).
					PrebuiltWorkloadAnnotation("group-b").
					Obj()

				err := k8sClient.Create(ctx, pod)
				gomega.Expect(err).Should(gomega.And(
					utiltesting.BeForbiddenError(),
					gomega.MatchError(gomega.ContainSubstring("metadata.annotations")),
				))
			})

			ginkgo.It("should reject pod with GroupNameAnnotation but missing GroupTotalCountAnnotation", func() {
				pod := testingpod.MakePod("test-pod-no-gtc", ns.Name).
					GroupNameAnnotation("some-group").
					Queue(lq.Name).
					Obj()

				err := k8sClient.Create(ctx, pod)
				gomega.Expect(err).Should(gomega.And(
					utiltesting.BeForbiddenError(),
					gomega.MatchError(gomega.ContainSubstring(podconstants.GroupTotalCountAnnotation)),
					gomega.MatchError(gomega.ContainSubstring(podconstants.GroupNameAnnotation)),
				))
			})
		})
	})
})

var _ = ginkgo.Describe("Pod controller interacting with scheduler", ginkgo.Label("job:pod", "area:jobs"), func() {
	var (
		ns                  *corev1.Namespace
		spotUntaintedFlavor *kueue.ResourceFlavor
		clusterQueue        *kueue.ClusterQueue
		localQueue          *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		configuration := configapi.Configuration{Resources: &configapi.Resources{ExcludeResourcePrefixes: []string{"networking.example.com/"}}}
		nsSelector := &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      corev1.LabelMetadataName,
					Operator: metav1.LabelSelectorOpNotIn,
					Values:   []string{"kube-system", "kueue-system"},
				},
			},
		}
		mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			false,
			true,
			&configuration,
			jobframework.WithManageJobsWithoutQueueName(false),
			jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))
		spotUntaintedFlavor = utiltestingapi.MakeResourceFlavor("spot-untainted").NodeLabel(instanceKey, "spot-untainted").Obj()
		behavioral.MustCreate(ctx, k8sClient, spotUntaintedFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("dev-clusterqueue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("spot-untainted").Resource(corev1.ResourceCPU, "5").Obj(),
			).Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "pod-sched-namespace-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			var workloads kueue.WorkloadList
			g.Expect(k8sClient.List(ctx, &workloads, client.InNamespace(ns.Name))).To(gomega.Succeed())
			g.Expect(workloads.Items).Should(
				gomega.BeEmpty(),
				"All workloads have to be finalized and deleted before the next test starts",
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotUntaintedFlavor, true)
	})

	ginkgo.It("Should schedule pods as they fit in their ClusterQueue", func() {
		ginkgo.By("creating localQueue")
		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)

		ginkgo.By("checking if dev pod starts")
		pod := testingpod.MakePod("dev-pod", ns.Name).Queue(localQueue.Name).
			Request(corev1.ResourceCPU, "2").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)
		createdPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, createdPod)).
				To(gomega.Succeed())
			g.Expect(createdPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdPod.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(spotUntaintedFlavor.Name))
		behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
		behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
	})

	ginkgo.It("Should schedule pod groups as they fit in their ClusterQueue", func() {
		ginkgo.By("creating localQueue")
		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)

		basePod := testingpod.MakePod("pod", ns.Name).
			GroupNameLabel("dev-pods").
			GroupTotalCount("4").
			Queue(localQueue.Name).
			// requesting a resource that is not covered by cluster queue,
			// the pod group should be nevertheless scheduled because
			// the resource has a prefix that is configured to be ignored
			Request("networking.example.com/vpc1", "1").
			Limit("networking.example.com/vpc1", "1").
			Request(corev1.ResourceCPU, "1")

		role1Pod1 := basePod.
			Clone().
			Name("role1-pod1").
			Obj()
		role1Pod2 := basePod.
			Clone().
			Name("role1-pod2").
			Obj()
		role2Pod1 := basePod.
			Clone().
			Name("role2-pod1").
			Request(corev1.ResourceCPU, "1.5").
			Obj()
		role2Pod2 := basePod.
			Clone().
			Name("role2-pod2").
			Request(corev1.ResourceCPU, "1.5").
			Obj()

		ginkgo.By("creating the pods", func() {
			behavioral.MustCreate(ctx, k8sClient, role1Pod1)
			behavioral.MustCreate(ctx, k8sClient, role1Pod2)
			behavioral.MustCreate(ctx, k8sClient, role2Pod1)
			behavioral.MustCreate(ctx, k8sClient, role2Pod2)
		})

		// the composed workload is created
		wlKey := types.NamespacedName{
			Namespace: role1Pod1.Namespace,
			Name:      "dev-pods",
		}
		wl := &kueue.Workload{}

		ginkgo.By("checking the composed workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		createdPod := &corev1.Pod{}
		ginkgo.By("check the pods are unsuspended", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: role1Pod1.Name, Namespace: role1Pod1.Namespace}, createdPod)).
					To(gomega.Succeed())
				g.Expect(createdPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(createdPod.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(spotUntaintedFlavor.Name))
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: role1Pod2.Name, Namespace: role1Pod2.Namespace}, createdPod)).
					To(gomega.Succeed())
				g.Expect(createdPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(createdPod.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(spotUntaintedFlavor.Name))
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: role2Pod1.Name, Namespace: role2Pod1.Namespace}, createdPod)).
					To(gomega.Succeed())
				g.Expect(createdPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(createdPod.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(spotUntaintedFlavor.Name))
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: role2Pod2.Name, Namespace: role2Pod2.Namespace}, createdPod)).
					To(gomega.Succeed())
				g.Expect(createdPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(createdPod.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(spotUntaintedFlavor.Name))
		})
		behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
		behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)

		integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, role1Pod1, role1Pod2, role2Pod1, role2Pod2)

		ginkgo.By("checking pods are finalized", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				behavioral.ExpectPodsJustFinalized(ctx, k8sClient,
					client.ObjectKeyFromObject(role1Pod1),
					client.ObjectKeyFromObject(role1Pod2),
					client.ObjectKeyFromObject(role2Pod1),
					client.ObjectKeyFromObject(role2Pod2),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("The workload's admission is removed", func() {
		ginkgo.It("Should not restore the original node selectors", func() {
			localQueue := utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
			pod := testingpod.MakePod("dev-pod", ns.Name).Queue(localQueue.Name).
				Request(corev1.ResourceCPU, "2").
				Obj()
			lookupKey := types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}
			createdPod := &corev1.Pod{}

			ginkgo.By("creating a pod", func() {
				behavioral.MustCreate(ctx, k8sClient, pod)
			})

			ginkgo.By("checking if pod is suspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, createdPod)).
						To(gomega.Succeed())
					g.Expect(createdPod.Spec.SchedulingGates).Should(
						gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			// backup the node selector
			originalNodeSelector := createdPod.Spec.NodeSelector

			ginkgo.By("creating a localQueue", func() {
				behavioral.MustCreate(ctx, k8sClient, localQueue)
			})

			ginkgo.By("checking if pod is unsuspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
					g.Expect(createdPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking if the node selector is updated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(gomega.Succeed())
					g.Expect(createdPod.Spec.NodeSelector).ShouldNot(gomega.Equal(originalNodeSelector))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("deleting the localQueue to prevent readmission", func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
			})

			ginkgo.By("clearing the workload's admission to stop the job", func() {
				wlKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID), Namespace: pod.Namespace}
				wl := utiltestingapi.MakeWorkload(wlKey.Name, wlKey.Namespace).Obj()
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, nil)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
			})

			ginkgo.By("checking if pods are deleted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdPod)).Should(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})
})

var _ = ginkgo.Describe("Pod controller interacting with Workload controller when waitForPodsReady enabled", ginkgo.Label("job:pod", "area:jobs"), func() {
	var (
		ns *corev1.Namespace
		fl *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		waitForPodsReady := &configapi.WaitForPodsReady{
			Timeout: metav1.Duration{Duration: behavioral.TinyTimeout},
			RequeuingStrategy: &configapi.RequeuingStrategy{
				Timestamp:          new(configapi.EvictionTimestamp),
				BackoffLimitCount:  new(int32(1)),
				BackoffBaseSeconds: new(int32(1)),
			},
		}
		nsSelector := &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      corev1.LabelMetadataName,
					Operator: metav1.LabelSelectorOpNotIn,
					Values:   []string{"kube-system", "kueue-system"},
				},
			},
		}
		mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			false,
			false,
			&configapi.Configuration{WaitForPodsReady: waitForPodsReady},
			jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		fl = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(ctx, k8sClient, fl)

		cq = utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(fl.Name).
				Resource(corev1.ResourceCPU, "9").
				Resource(corev1.ResourceMemory, "36").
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

	ginkgo.When("pod group not ready", func() {
		ginkgo.It("should deactivate and evict workload due exceeding backoffLimitCount", framework.SlowSpec, func() {
			podGroupName := "pod-group"
			pod := testingpod.MakePod("pod", ns.Name).
				GroupNameLabel(podGroupName).
				GroupTotalCount("1").
				Queue(lq.Name).
				Request(corev1.ResourceCPU, "1").
				Obj()
			ginkgo.By("creating pod", func() {
				behavioral.MustCreate(ctx, k8sClient, pod)
			})

			wlKey := types.NamespacedName{Name: podGroupName, Namespace: pod.Namespace}
			wl := utiltestingapi.MakeWorkload(wlKey.Name, wlKey.Namespace).Obj()

			ginkgo.By("checking that workload was created")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadWaitForStart,
						Message: "Not all pods are ready or succeeded",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(wl.Spec.PodSets[0].Name).
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1").
					Count(wl.Spec.PodSets[0].Count).
					Obj()).
				Obj()

			ginkgo.By("admit the workload", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
			})

			ginkgo.By("checking the workload is evicted due to pods ready timeout")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(workload.IsActive(wl)).Should(gomega.BeTrue())
				g.Expect(wl.Status.RequeueState).ShouldNot(gomega.BeNil())
				g.Expect(wl.Status.RequeueState.Count).Should(gomega.Equal(new(int32(1))))
				g.Expect(wl.Status.RequeueState.RequeueAt).Should(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForStart,
					Message: "Not all pods are ready or succeeded",
				},
				metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				},
				metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  "PodsReadyTimeout",
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				},
				metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				},
				metav1.Condition{
					Type:    kueue.WorkloadRequeued,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadBackoffFinished,
					Message: "The workload backoff was finished",
				},
				metav1.Condition{
					Type:    kueue.WorkloadWaitingForReplacementPods,
					Status:  metav1.ConditionTrue,
					Reason:  "PodsReadyTimeout",
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				},
			)

			ginkgo.By("re-admit the workload to exceed the backoffLimitCount", func() {
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
			})

			ginkgo.By("checking the workload is deactivated and evicted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(workload.IsActive(wl)).Should(gomega.BeFalse())
				g.Expect(wl.Status.RequeueState).Should(gomega.BeNil())
				g.Expect(wl.Status.Conditions).ShouldNot(utiltesting.HaveCondition(kueue.WorkloadDeactivationTarget))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForStart,
					Message: "Not all pods are ready or succeeded",
				},
				metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadDeactivated,
					Message: "The workload is deactivated",
				},
				metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  "DeactivatedDueToRequeuingLimitExceeded",
					Message: "The workload is deactivated due to exceeding the maximum number of re-queuing retries",
				},
				metav1.Condition{
					Type:    kueue.WorkloadAdmitted,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmittedReasonNoReservation,
					Message: "The workload has no reservation",
				},
				metav1.Condition{
					Type:    kueue.WorkloadWaitingForReplacementPods,
					Status:  metav1.ConditionTrue,
					Reason:  "DeactivatedDueToRequeuingLimitExceeded",
					Message: "The workload is deactivated due to exceeding the maximum number of re-queuing retries",
				},
			)
		})
	})
})

var _ = ginkgo.Describe("Pod group when waitForPodsReady enabled with recoveryTimeout", ginkgo.Label("job:pod", "area:jobs"), func() {
	var (
		ns *corev1.Namespace
		fl *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		waitForPodsReady := &configapi.WaitForPodsReady{
			Timeout:         metav1.Duration{Duration: time.Minute},
			RecoveryTimeout: &metav1.Duration{Duration: behavioral.TinyTimeout},
		}
		nsSelector := &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      corev1.LabelMetadataName,
					Operator: metav1.LabelSelectorOpNotIn,
					Values:   []string{"kube-system", "kueue-system"},
				},
			},
		}
		mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			false,
			false,
			&configapi.Configuration{WaitForPodsReady: waitForPodsReady},
			jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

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

	ginkgo.It("shouldn't evict the workload when a pod of the group has succeeded while the others keep running", func() {
		podGroupName := "pod-group"
		pods := make([]*corev1.Pod, 2)
		for i := range pods {
			pods[i] = testingpod.MakePod(fmt.Sprintf("pod-%d", i), ns.Name).
				GroupNameLabel(podGroupName).
				GroupTotalCount("2").
				Queue(lq.Name).
				Request(corev1.ResourceCPU, "1").
				Obj()
		}
		ginkgo.By("creating the pod group", func() {
			for _, pod := range pods {
				behavioral.MustCreate(ctx, k8sClient, pod)
			}
		})

		wlKey := types.NamespacedName{Name: podGroupName, Namespace: ns.Name}
		wl := utiltestingapi.MakeWorkload(wlKey.Name, wlKey.Namespace).Obj()

		ginkgo.By("admitting the workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(wl.Spec.PodSets[0].Name).
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1").
					Count(wl.Spec.PodSets[0].Count).
					Obj()).
				Obj()
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
		})

		ginkgo.By("running all the pods of the group", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pods...)
			for _, pod := range pods {
				updatedPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), updatedPod)).To(gomega.Succeed())
					updatedPod.Status.Conditions = []corev1.PodCondition{{
						Type:   corev1.PodReady,
						Status: corev1.ConditionTrue,
					}}
					g.Expect(k8sClient.Status().Update(ctx, updatedPod)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			})
		})

		ginkgo.By("completing one pod of the group", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pods[0])
			// The kubelet sets PodReady=False on a completed pod.
			updatedPod := &corev1.Pod{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pods[0]), updatedPod)).To(gomega.Succeed())
				updatedPod.Status.Conditions = []corev1.PodCondition{{
					Type:   corev1.PodReady,
					Status: corev1.ConditionFalse,
					Reason: "PodCompleted",
				}}
				g.Expect(k8sClient.Status().Update(ctx, updatedPod)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking the workload stays ready and admitted", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPodsReady))
				g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				g.Expect(wl.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	// Documents the legacy behavior kept when PodIntegrationCountSucceededPodsAsReady
	// is disabled: a completed pod is counted as not ready, so the group loses
	// PodsReady and is evicted once recoveryTimeout elapses.
	ginkgo.It("should evict the workload when a pod of the group has succeeded and the feature gate is disabled", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PodIntegrationCountSucceededPodsAsReady, false)
		podGroupName := "pod-group"
		pods := make([]*corev1.Pod, 2)
		for i := range pods {
			pods[i] = testingpod.MakePod(fmt.Sprintf("pod-%d", i), ns.Name).
				GroupNameLabel(podGroupName).
				GroupTotalCount("2").
				Queue(lq.Name).
				Request(corev1.ResourceCPU, "1").
				Obj()
		}
		ginkgo.By("creating the pod group", func() {
			for _, pod := range pods {
				behavioral.MustCreate(ctx, k8sClient, pod)
			}
		})

		wlKey := types.NamespacedName{Name: podGroupName, Namespace: ns.Name}
		wl := utiltestingapi.MakeWorkload(wlKey.Name, wlKey.Namespace).Obj()

		ginkgo.By("admitting the workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(wl.Spec.PodSets[0].Name).
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1").
					Count(wl.Spec.PodSets[0].Count).
					Obj()).
				Obj()
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
		})

		ginkgo.By("running all the pods of the group", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pods...)
			for _, pod := range pods {
				updatedPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), updatedPod)).To(gomega.Succeed())
					updatedPod.Status.Conditions = []corev1.PodCondition{{
						Type:   corev1.PodReady,
						Status: corev1.ConditionTrue,
					}}
					g.Expect(k8sClient.Status().Update(ctx, updatedPod)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			})
		})

		ginkgo.By("completing one pod of the group", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pods[0])
			// The kubelet sets PodReady=False on a completed pod.
			updatedPod := &corev1.Pod{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pods[0]), updatedPod)).To(gomega.Succeed())
				updatedPod.Status.Conditions = []corev1.PodCondition{{
					Type:   corev1.PodReady,
					Status: corev1.ConditionFalse,
					Reason: "PodCompleted",
				}}
				g.Expect(k8sClient.Status().Update(ctx, updatedPod)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking the workload loses PodsReady and is evicted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadPodsReady,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadWaitForStart,
						Message: "Not all pods are ready or succeeded",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
						Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should mark workload PodsReady when within max not-ready count and only evict on recoveryTimeout when not-ready pods exceed max count", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyMaxNotReady, true)
		podGroupName := "pod-group-max-not-ready"
		pods := make([]*corev1.Pod, 3)
		for i := range pods {
			pods[i] = testingpod.MakePod(fmt.Sprintf("pod-%d", i), ns.Name).
				GroupNameLabel(podGroupName).
				GroupTotalCount("3").
				GroupMaxNotReadyCount("1").
				Queue(lq.Name).
				Request(corev1.ResourceCPU, "1").
				Obj()
		}
		ginkgo.By("creating the pod group", func() {
			for _, pod := range pods {
				behavioral.MustCreate(ctx, k8sClient, pod)
			}
		})

		wlKey := types.NamespacedName{Name: podGroupName, Namespace: ns.Name}
		wl := utiltestingapi.MakeWorkload(wlKey.Name, wlKey.Namespace).Obj()

		ginkgo.By("admitting the workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(wl.Spec.PodSets[0].Name).
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "3").
					Count(wl.Spec.PodSets[0].Count).
					Obj()).
				Obj()
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
		})

		ginkgo.By("running only 1 pod (2 not-ready pods > max not-ready count of 1) and verifying workload is not PodsReady yet", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pods[0])
			setPodReady(ctx, k8sClient, pods[0], corev1.ConditionTrue)

			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			})
		})

		ginkgo.By("updating max not-ready count annotation to 2 and verifying workload becomes PodsReady with 1 ready pod", func() {
			setGroupMaxNotReadyCount(ctx, k8sClient, pods, "2")

			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			})
		})

		ginkgo.By("running the 2nd pod and updating max not-ready count annotation back to 1 while 3rd pod stays Pending", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pods[1])
			setPodReady(ctx, k8sClient, pods[1], corev1.ConditionTrue)
			setGroupMaxNotReadyCount(ctx, k8sClient, pods, "1")

			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPodsReady))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("running the 3rd pod and then making it unready (1 of 3 not ready <= max not-ready count of 1)", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pods[2])
			setPodReady(ctx, k8sClient, pods[2], corev1.ConditionTrue)
			setPodReady(ctx, k8sClient, pods[2], corev1.ConditionFalse)

			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPodsReady))
				g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
				g.Expect(wl.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("updating max not-ready count annotation to 0 (while 1 of 3 pods is not ready) and verifying workload becomes PodsReady=False and is evicted on recoveryTimeout", func() {
			setGroupMaxNotReadyCount(ctx, k8sClient, pods, "0")

			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForStart,
					Message: "Not all pods are ready or succeeded",
				},
				metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				},
			)
		})
	})

	ginkgo.It("should respect both pod-group-max-not-ready-count and per-workload wait-for-pods-ready annotation", ginkgo.Label("feature:workloadlevelwaitforpodsready"), func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyMaxNotReady, true)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadLevelWaitForPodsReady, true)
		podGroupName := "pod-group-max-not-ready-wfpr"
		pods := make([]*corev1.Pod, 3)
		for i := range pods {
			pods[i] = testingpod.MakePod(fmt.Sprintf("pod-%d", i), ns.Name).
				GroupNameLabel(podGroupName).
				GroupTotalCount("3").
				GroupMaxNotReadyCount("1").
				Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":60,"recoveryTimeoutSeconds":300}`).
				Queue(lq.Name).
				Request(corev1.ResourceCPU, "1").
				Obj()
		}
		ginkgo.By("creating the pod group", func() {
			for _, pod := range pods {
				behavioral.MustCreate(ctx, k8sClient, pod)
			}
		})

		wlKey := types.NamespacedName{Name: podGroupName, Namespace: ns.Name}
		wl := utiltestingapi.MakeWorkload(wlKey.Name, wlKey.Namespace).Obj()

		ginkgo.By("ensuring the wait-for-pods-ready annotation is propagated to the workload and admitting it", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.WaitForPodsReady.TimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(60))))
				g.Expect(wl.Spec.WaitForPodsReady.RecoveryTimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(300))))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(wl.Spec.PodSets[0].Name).
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "3").
					Count(wl.Spec.PodSets[0].Count).
					Obj()).
				Obj()
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
		})

		ginkgo.By("making 2 of 3 pods ready (1 not-ready pod <= max not-ready count of 1) and verifying workload becomes PodsReady", func() {
			for _, pod := range pods[:2] {
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)
				setPodReady(ctx, k8sClient, pod, corev1.ConditionTrue)
			}

			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			})
		})

		ginkgo.By("making 1 ready pod unready (2 of 3 not ready > max not-ready count of 1) and verifying per-workload recoveryTimeoutSeconds=300 prevents TinyTimeout eviction", func() {
			setPodReady(ctx, k8sClient, pods[1], corev1.ConditionFalse)

			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForRecovery,
				Message: "At least one pod has failed, waiting for recovery",
			})

			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("shortening per-workload recoveryTimeoutSeconds to 1 and verifying the workload is evicted", func() {
			for _, pod := range pods {
				updatedPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), updatedPod)).To(gomega.Succeed())
					updatedPod.Annotations[controllerconstants.WaitForPodsReadyAnnotation] = `{"timeoutSeconds":60,"recoveryTimeoutSeconds":1}`
					g.Expect(k8sClient.Update(ctx, updatedPod)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey,
				metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForStart,
					Message: "Not all pods are ready or succeeded",
				},
				metav1.Condition{
					Type:    kueue.WorkloadEvicted,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadEvictedByPodsReadyTimeout,
					Message: fmt.Sprintf("Exceeded the PodsReady timeout %s", wlKey.String()),
				},
			)
		})
	})
})

var _ = ginkgo.Describe("Pod controller when waitForPodsReady enabled with scheduling observations", ginkgo.Label("job:pod", "area:jobs"), func() {
	ginkgo.DescribeTable("propagates the scheduling observation",
		func(gateEnabled, podGroup bool, wantReason string) {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, gateEnabled)
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(false, false,
				&configapi.Configuration{WaitForPodsReady: &configapi.WaitForPodsReady{
					Timeout:            metav1.Duration{Duration: 5 * time.Minute},
					UnscheduledTimeout: &metav1.Duration{Duration: time.Minute},
				}},
				jobframework.WithEnabledFrameworks([]string{"pod"}),
			))
			ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "podsready-")
			ginkgo.DeferCleanup(func() { gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed()) })
			flavor := utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, flavor)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true) })

			pod := testingpod.MakePod("pod", ns.Name).
				Queue("test-queue").
				Request(corev1.ResourceCPU, "1")
			if podGroup {
				pod.GroupNameLabel("pod-group").
					GroupTotalCount("1")
			}
			behavioral.MustCreate(ctx, k8sClient, pod.Obj())
			wlKey := types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(pod.Obj().Name, pod.Obj().UID), Namespace: ns.Name}
			if podGroup {
				wlKey.Name = "pod-group"
			}
			wl := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			admission := utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(wl.Spec.PodSets[0].Name).
					Assignment(corev1.ResourceCPU, "default", "1").
					Count(1).
					Obj()).
				Obj()
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
			integration.SetPodsScheduledCondition(ctx, k8sClient, wlKey, metav1.Condition{
				Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadWaitForScheduling,
			})
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  wantReason,
				Message: workload.PodsNotReadyMessage,
			})
		},
		ginkgo.Entry("Unscheduled Pods", true, false, kueue.WorkloadWaitForScheduling),
		ginkgo.Entry("Unscheduled Pods in a group", true, true, kueue.WorkloadWaitForScheduling),
		ginkgo.Entry("Scheduling observation ignored with feature disabled", false, false, kueue.WorkloadWaitForStart),
		ginkgo.Entry("Scheduling observation for a group ignored with feature disabled", false, true, kueue.WorkloadWaitForStart),
	)
})

var _ = ginkgo.Describe("Pod controller interacting with scheduler", ginkgo.Label("job:pod", "area:jobs"), func() {
	var (
		ns *corev1.Namespace
		fl *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		nsSelector := &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      corev1.LabelMetadataName,
					Operator: metav1.LabelSelectorOpNotIn,
					Values:   []string{"kube-system", "kueue-system"},
				},
			},
		}
		mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			false,
			true,
			&configapi.Configuration{},
			jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		fl = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(ctx, k8sClient, fl)

		cq = utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(fl.Name).
				Resource(corev1.ResourceCPU, "9").
				Resource(corev1.ResourceMemory, "36").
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

	ginkgo.When("pod group waiting for replacement pods", func() {
		ginkgo.It("shouldn't re-admit workload with WaitingForReplacementPods=True", func() {
			podGroupName := "pod-group"
			pod := testingpod.MakePod("pod", ns.Name).
				GroupNameLabel(podGroupName).
				GroupTotalCount("1").
				Queue(lq.Name).
				Request(corev1.ResourceCPU, "1").
				Obj()
			ginkgo.By("Creating pod", func() {
				behavioral.MustCreate(ctx, k8sClient, pod)
			})

			wlKey := types.NamespacedName{Name: podGroupName, Namespace: pod.Namespace}

			ginkgo.By("Waiting for the pod to be ungated", func() {
				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).Should(gomega.Succeed())
					g.Expect(createdPod.Spec.SchedulingGates).ShouldNot(gomega.ContainElement(
						corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName},
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Draining the ClusterQueue to evict the workload", func() {
				behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq, kueue.HoldAndDrain)
			})

			ginkgo.By("Checking that workload was evicted by the stopped ClusterQueue", func() {
				wl := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, kueue.WorkloadEvictedByClusterQueueStopped))
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadWaitingForReplacementPods))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the workload isn't admitted while waiting for pod replacements", func() {
				wl := &kueue.Workload{}
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
					g.Expect(workload.IsActive(wl)).Should(gomega.BeTrue())
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusFalse(kueue.WorkloadQuotaReserved))
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusFalse(kueue.WorkloadAdmitted))
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadWaitingForReplacementPods))
				}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			replacementPod := testingpod.MakePod("replacement-pod", ns.Name).
				GroupNameLabel(podGroupName).
				GroupTotalCount("1").
				Queue(lq.Name).
				Request(corev1.ResourceCPU, "1").
				Obj()
			ginkgo.By("Creating replacement pod", func() {
				behavioral.MustCreate(ctx, k8sClient, replacementPod)
			})

			ginkgo.By("Resuming the ClusterQueue", func() {
				behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq, kueue.None)
			})

			ginkgo.By("Waiting for the workload to be requeued after ClusterQueue restart", func() {
				wl := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadRequeued, kueue.WorkloadClusterQueueRestarted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that workload was admitted", func() {
				behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
			})
		})

		ginkgo.It("shouldn't re-admit workload with WaitingForReplacementPods=True and fast admission", func() {
			podGroupName := "pod-group"
			pod := testingpod.MakePod("pod", ns.Name).
				Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
				GroupNameLabel(podGroupName).
				GroupTotalCount("2").
				Queue(lq.Name).
				Request(corev1.ResourceCPU, "1").
				Obj()
			ginkgo.By("Creating pod", func() {
				behavioral.MustCreate(ctx, k8sClient, pod)
			})

			wlKey := types.NamespacedName{Name: podGroupName, Namespace: pod.Namespace}

			ginkgo.By("Waiting for the pod to be ungated", func() {
				createdPod := &corev1.Pod{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), createdPod)).Should(gomega.Succeed())
					g.Expect(createdPod.Spec.SchedulingGates).ShouldNot(gomega.ContainElement(
						corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName},
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Draining the ClusterQueue to evict the workload", func() {
				behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq, kueue.HoldAndDrain)
			})

			ginkgo.By("Checking that workload was evicted by the stopped ClusterQueue", func() {
				wl := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, kueue.WorkloadEvictedByClusterQueueStopped))
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadWaitingForReplacementPods))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the workload isn't admitted while waiting for pod replacements", func() {
				wl := &kueue.Workload{}
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
					g.Expect(workload.IsActive(wl)).Should(gomega.BeTrue())
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusFalse(kueue.WorkloadQuotaReserved))
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusFalse(kueue.WorkloadAdmitted))
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadEvicted))
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadWaitingForReplacementPods))
				}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			replacementPod := testingpod.MakePod("replacement-pod", ns.Name).
				Annotation(podconstants.GroupFastAdmissionAnnotationKey, podconstants.GroupFastAdmissionAnnotationValue).
				GroupNameLabel(podGroupName).
				GroupTotalCount("2").
				Queue(lq.Name).
				Request(corev1.ResourceCPU, "1").
				Obj()
			ginkgo.By("Creating replacement pod", func() {
				behavioral.MustCreate(ctx, k8sClient, replacementPod)
			})

			ginkgo.By("Resuming the ClusterQueue", func() {
				behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq, kueue.None)
			})

			ginkgo.By("Waiting for the workload to be requeued after ClusterQueue restart", func() {
				wl := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
					g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadRequeued, kueue.WorkloadClusterQueueRestarted))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that workload was admitted", func() {
				behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
			})
		})
	})

	ginkgo.When("a pod-owned workload is preempted while its pod is still gated", func() {
		var (
			admissionCheck *kueue.AdmissionCheck
			borrowerCQ     *kueue.ClusterQueue
			ownerCQ        *kueue.ClusterQueue
			borrowerLQ     *kueue.LocalQueue
			ownerLQ        *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			admissionCheck = utiltestingapi.MakeAdmissionCheck("check").ControllerName("ac-controller").Obj()
			behavioral.MustCreate(ctx, k8sClient, admissionCheck)
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, admissionCheck, metav1.ConditionTrue)

			// The borrower only has what it can borrow from the owner, and its
			// admission check keeps its pods gated after quota is reserved.
			borrowerCQ = utiltestingapi.MakeClusterQueue("cq-borrower").
				Cohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(fl.Name).Resource(corev1.ResourceCPU, "0").Obj()).
				AdmissionChecks(kueue.AdmissionCheckReference(admissionCheck.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, borrowerCQ)
			ownerCQ = utiltestingapi.MakeClusterQueue("cq-owner").
				Cohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(fl.Name).Resource(corev1.ResourceCPU, "1").Obj()).
				Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, ownerCQ)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, borrowerCQ, ownerCQ)

			borrowerLQ = utiltestingapi.MakeLocalQueue("borrower-lq", ns.Name).ClusterQueue(borrowerCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, borrowerLQ)
			ownerLQ = utiltestingapi.MakeLocalQueue("owner-lq", ns.Name).ClusterQueue(ownerCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, ownerLQ)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, borrowerCQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ownerCQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, admissionCheck, true)
		})

		ginkgo.It("should requeue the workload and admit it again once the preemptor finishes when SkipReassignmentForPodOwnedWorkloads is enabled", func() {
			borrowerPod := testingpod.MakePod("borrower-pod", ns.Name).Queue(borrowerLQ.Name).Request(corev1.ResourceCPU, "1").Obj()
			borrowerPodKey := client.ObjectKeyFromObject(borrowerPod)
			var borrowerWlKey types.NamespacedName
			borrowerWl := &kueue.Workload{}
			ginkgo.By("creating the borrower pod, which reserves quota by borrowing and stays gated on its pending admission check", func() {
				behavioral.MustCreate(ctx, k8sClient, borrowerPod)
				borrowerWlKey = types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(borrowerPod.Name, borrowerPod.UID), Namespace: ns.Name}
				behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, borrowerCQ.Name, borrowerWlKey)
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, borrowerWlKey, borrowerWl)).To(gomega.Succeed())
					g.Expect(borrowerWl.Status.Conditions).ToNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
					createdPod := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, borrowerPodKey, createdPod)).To(gomega.Succeed())
					g.Expect(createdPod.Spec.SchedulingGates).To(gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ownerPod := testingpod.MakePod("owner-pod", ns.Name).Queue(ownerLQ.Name).Request(corev1.ResourceCPU, "1").Obj()
			var ownerWlKey types.NamespacedName
			ginkgo.By("creating the owner pod, which reclaims its quota by preempting the borrower", func() {
				behavioral.MustCreate(ctx, k8sClient, ownerPod)
				ownerWlKey = types.NamespacedName{Name: podcontroller.GetWorkloadNameForPod(ownerPod.Name, ownerPod.UID), Namespace: ns.Name}
				behavioral.ExpectWorkloadsToBePreemptedByKeys(ctx, k8sClient, borrowerWlKey)
			})

			ginkgo.By("checking the borrower workload is requeued while its gated pod is left in place", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, borrowerWlKey, borrowerWl)).To(gomega.Succeed())
					g.Expect(borrowerWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadRequeued, kueue.WorkloadEvictedByPreemption))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				createdPod := &corev1.Pod{}
				gomega.Expect(k8sClient.Get(ctx, borrowerPodKey, createdPod)).To(gomega.Succeed())
				gomega.Expect(createdPod.DeletionTimestamp).To(gomega.BeNil())
				gomega.Expect(createdPod.Spec.SchedulingGates).To(gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}))
			})

			ginkgo.By("finishing the owner pod to release the quota", func() {
				behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, ownerWlKey)
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, ownerPod)
				behavioral.ExpectWorkloadToFinish(ctx, k8sClient, ownerWlKey)
			})

			ginkgo.By("checking the borrower workload reserves quota again and is admitted once its check passes", func() {
				behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, borrowerCQ.Name, borrowerWlKey)
				gomega.Expect(k8sClient.Get(ctx, borrowerWlKey, borrowerWl)).To(gomega.Succeed())
				behavioral.SetWorkloadsAdmissionCheck(ctx, k8sClient, borrowerWl, kueue.AdmissionCheckReference(admissionCheck.Name), kueue.CheckStateReady, true)
				behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, borrowerWlKey)
				gomega.Eventually(func(g gomega.Gomega) {
					createdPod := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, borrowerPodKey, createdPod)).To(gomega.Succeed())
					g.Expect(createdPod.Spec.SchedulingGates).To(gomega.BeEmpty())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})
})

var _ = ginkgo.Describe("Pod controller with TopologyAwareScheduling", ginkgo.Label("job:pod", "area:jobs", "feature:tas"), func() {
	const (
		nodeGroupLabel = "node-group"
		tasBlockLabel  = "cloud.com/topology-block"
	)

	var (
		ns           *corev1.Namespace
		nodes        []corev1.Node
		topology     *kueue.Topology
		tasFlavor    *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)
	nsSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      corev1.LabelMetadataName,
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"kube-system", "kueue-system"},
			},
		},
	}
	mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(true, true, nil,
			jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-pod-")

		nodes = []corev1.Node{
			*testingnode.MakeNode("b1").
				Label(nodeGroupLabel, "tas").
				Label(tasBlockLabel, "b1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		topology = utiltestingapi.MakeTopology("default").Levels(tasBlockLabel).Obj()
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel(nodeGroupLabel, "tas").
			TopologyName("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for _, node := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
		}
	})

	ginkgo.It("should admit workload which fits in a required topology domain (single pod)", framework.SlowSpec, func() {
		pod := testingpod.MakePod("pod", ns.Name).
			Queue(localQueue.Name).
			Annotation(kueue.PodSetRequiredTopologyAnnotation, tasBlockLabel).
			Request(corev1.ResourceCPU, "1").
			Obj()
		ginkgo.By("creating a pod which requires block", func() {
			behavioral.MustCreate(ctx, k8sClient, pod)
			gomega.Expect(pod.Spec.SchedulingGates).Should(gomega.ContainElements(
				corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName},
				corev1.PodSchedulingGate{Name: kueue.TopologySchedulingGate},
			))
		})

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{
			Name:      podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID),
			Namespace: pod.Namespace,
		}

		ginkgo.By("verify the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).Should(gomega.BeComparableTo([]kueue.PodSet{{
					Name:  kueue.DefaultPodSetName,
					Count: 1,
					TopologyRequest: &kueue.PodSetTopologyRequest{
						Required:      new(tasBlockLabel),
						PodIndexLabel: new(kueue.PodGroupPodIndexLabel),
					},
				}}, cmpopts.IgnoreFields(kueue.PodSet{}, "Template")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)

		ginkgo.By("verify admission for the workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
				g.Expect(wl.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
				g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
					tas.V1Beta2From(&tas.TopologyAssignment{
						Levels:  []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"b1"}}},
					}),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should admit workload which fits in a required topology domain (pod group)", func() {
		group := testingpod.MakePod("group", ns.Name).
			Queue(localQueue.Name).
			Annotation(kueue.PodSetRequiredTopologyAnnotation, tasBlockLabel).
			Request(corev1.ResourceCPU, "100m").
			MakeIndexedGroup(2)
		ginkgo.By("Creating the Pod group", func() {
			for _, p := range group {
				behavioral.MustCreate(ctx, k8sClient, p)
				gomega.Expect(p.Spec.SchedulingGates).To(gomega.ContainElements(
					corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName},
					corev1.PodSchedulingGate{Name: kueue.TopologySchedulingGate},
				))
			}
		})

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: "group", Namespace: ns.Name}

		ginkgo.By("verify the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).Should(gomega.BeComparableTo([]kueue.PodSet{{
					Name:  "5949e52e",
					Count: 2,
					TopologyRequest: &kueue.PodSetTopologyRequest{
						Required:      new(tasBlockLabel),
						PodIndexLabel: new(kueue.PodGroupPodIndexLabel),
					},
				}}, cmpopts.IgnoreFields(kueue.PodSet{}, "Template")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)

		ginkgo.By("verify admission for the workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
				g.Expect(wl.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
				g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
					tas.V1Beta2From(&tas.TopologyAssignment{
						Levels:  []string{tasBlockLabel},
						Domains: []tas.TopologyDomainAssignment{{Count: 2, Values: []string{"b1"}}},
					}),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should admit a pod group whose index-label annotation names a label the Pods lack", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASRejectInvalidPodIndexLabel, false)

		group := testingpod.MakePod("group-no-index", ns.Name).
			Queue(localQueue.Name).
			Annotation(kueue.PodSetRequiredTopologyAnnotation, tasBlockLabel).
			Annotation(kueue.PodGroupPodIndexLabelAnnotation, "example.com/absent-index").
			Request(corev1.ResourceCPU, "100m").
			MakeGroup(2)

		ginkgo.By("Creating the Pod group", func() {
			for _, p := range group {
				behavioral.MustCreate(ctx, k8sClient, p)
				gomega.Expect(p.Spec.SchedulingGates).To(gomega.ContainElements(
					corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName},
					corev1.PodSchedulingGate{Name: kueue.TopologySchedulingGate},
				))
				gomega.Expect(p.Labels).ShouldNot(gomega.HaveKey(kueue.PodGroupPodIndexLabel))
			}
		})

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: "group-no-index", Namespace: ns.Name}

		ginkgo.By("verify the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

		ginkgo.By("verify the pods are ungated without rank-based ordering", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				for _, p := range group {
					pod := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), pod)).Should(gomega.Succeed())
					g.Expect(pod.Spec.SchedulingGates).Should(gomega.BeEmpty())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should refuse a pod group whose index-label annotation names a label the Pods lack when TASRejectInvalidPodIndexLabel is enabled", func() {
		group := testingpod.MakePod("group-refused", ns.Name).
			Queue(localQueue.Name).
			Annotation(kueue.PodSetRequiredTopologyAnnotation, tasBlockLabel).
			Annotation(kueue.PodGroupPodIndexLabelAnnotation, "example.com/absent-index").
			Request(corev1.ResourceCPU, "100m").
			MakeGroup(2)

		ginkgo.By("Creating the first Pod of the group", func() {
			gomega.Expect(k8sClient.Create(ctx, group[0])).Should(gomega.SatisfyAll(
				utiltesting.BeForbiddenError(),
				gomega.MatchError(gomega.ContainSubstring(kueue.PodGroupPodIndexLabelAnnotation)),
			))
		})
	})
})

var _ = ginkgo.Describe("Pod controller with TopologyAwareScheduling enabled after the Pod is created", ginkgo.Label("job:pod", "area:jobs", "feature:tas"), func() {
	const (
		nodeGroupLabel = "node-group"
	)

	var (
		ns           *corev1.Namespace
		nodes        []corev1.Node
		topology     *kueue.Topology
		tasFlavor    *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)
	nsSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      corev1.LabelMetadataName,
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"kube-system", "kueue-system"},
			},
		},
	}
	mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, false)
		// No scheduler, so the Workload stays pending until TAS is enabled.
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(false, false, nil,
			jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-pod-late-")

		nodes = []corev1.Node{
			*testingnode.MakeNode("x1").
				Label(nodeGroupLabel, "tas").
				Label(corev1.LabelHostname, "x1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		topology = utiltestingapi.MakeDefaultOneLevelTopology("default")
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel(nodeGroupLabel, "tas").
			TopologyName(topology.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for _, node := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
		}
	})

	ginkgo.It("should ungate a single pod without the topology gate onto its assigned domain", func() {
		pod := testingpod.MakePod("pod", ns.Name).
			Queue(localQueue.Name).
			Request(corev1.ResourceCPU, "1").
			Obj()
		ginkgo.By("creating a pod while TopologyAwareScheduling is disabled", func() {
			behavioral.MustCreate(ctx, k8sClient, pod)
			gomega.Expect(pod.Spec.SchedulingGates).Should(gomega.Equal([]corev1.PodSchedulingGate{
				{Name: podconstants.SchedulingGateName},
			}))
		})

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{
			Name:      podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID),
			Namespace: pod.Namespace,
		}
		ginkgo.By("verify the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("restarting the manager with TopologyAwareScheduling enabled", func() {
			fwk.StopManager(ctx)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, true)
			fwk.StartManager(ctx, cfg, managerSetup(true, true, nil,
				jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
				jobframework.WithEnabledFrameworks([]string{"pod"}),
			))
		})

		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

		ginkgo.By("verify the workload is admitted with a topology assignment", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
				g.Expect(wl.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
				g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
					tas.V1Beta2From(&tas.TopologyAssignment{
						Levels:  []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"x1"}}},
					}),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the pod is ungated onto the assigned node", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).Should(gomega.Succeed())
				g.Expect(pod.Spec.SchedulingGates).Should(gomega.BeEmpty())
				g.Expect(pod.Spec.NodeSelector).Should(gomega.HaveKeyWithValue(corev1.LabelHostname, "x1"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the workload stays admitted", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(workload.IsAdmitted(wl)).Should(gomega.BeTrue())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Pod controller with TASReplaceNodeOnPodTermination", ginkgo.Label("job:pod", "area:jobs", "feature:tas"), func() {
	const (
		nodeGroupLabel = "node-group"
	)

	var (
		ns           *corev1.Namespace
		nodes        []corev1.Node
		topology     *kueue.Topology
		tasFlavor    *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)
	nsSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      corev1.LabelMetadataName,
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"kube-system", "kueue-system"},
			},
		},
	}
	mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(true, true, nil,
			jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-pod-")

		nodes = []corev1.Node{
			*testingnode.MakeNode("x1").
				Label(nodeGroupLabel, "tas").
				Label(utiltesting.DefaultBlockTopologyLevel, "b1").
				Label(utiltesting.DefaultRackTopologyLevel, "r1").
				Label(corev1.LabelHostname, "x1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
			*testingnode.MakeNode("x2").
				Label(nodeGroupLabel, "tas").
				Label(utiltesting.DefaultBlockTopologyLevel, "b1").
				Label(utiltesting.DefaultRackTopologyLevel, "r1").
				Label(corev1.LabelHostname, "x2").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
			*testingnode.MakeNode("x3").
				Label("node-group", "tas").
				Label(utiltesting.DefaultBlockTopologyLevel, "b1").
				Label(utiltesting.DefaultRackTopologyLevel, "r1").
				Label(corev1.LabelHostname, "x3").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel(nodeGroupLabel, "tas").
			TopologyName(topology.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for _, node := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
		}
	})
	ginkgo.It("should immediately replace a failed node when pods are terminating after node failure", framework.SlowSpec, func() {
		podGroupName := "pod-group"
		var nodeName string
		podgroup := testingpod.MakePod(podGroupName, ns.Name).
			Queue(localQueue.Name).
			Annotation(kueue.PodSetPreferredTopologyAnnotation, utiltesting.DefaultRackTopologyLevel).
			Request(corev1.ResourceCPU, "100m").
			MakeIndexedGroup(2)
		ginkgo.By("Creating the Pod group", func() {
			for _, p := range podgroup {
				behavioral.MustCreate(ctx, k8sClient, p)
				gomega.Expect(p.Spec.SchedulingGates).To(gomega.ContainElements(
					corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName},
					corev1.PodSchedulingGate{Name: kueue.TopologySchedulingGate},
				))
			}
		})

		wlKey := types.NamespacedName{Namespace: ns.Name, Name: podGroupName}
		wl := &kueue.Workload{}

		ginkgo.By("checking that the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(1))
				g.Expect(wl.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the workload is admitted", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			nodeNames := slices.Collect(tas.LowestLevelValues(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment))
			gomega.Expect(nodeNames).To(gomega.HaveLen(1))
			nodeName = nodeNames[0]
			gomega.Expect(nodeName).To(gomega.Or(gomega.Equal("x1"), gomega.Equal("x3")))
		})

		ginkgo.By("wait for pods to be ungated and manually bind them with the node", func() {
			pod := &corev1.Pod{}
			gomega.Eventually(func(g gomega.Gomega) {
				for _, p := range podgroup {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), pod)).To(gomega.Succeed())
					g.Expect(pod.Spec.SchedulingGates).Should(gomega.BeEmpty())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.BindPodWithNode(ctx, k8sClient, nodeName, podgroup...)
			gomega.Eventually(func(g gomega.Gomega) {
				for _, p := range podgroup {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), pod)).To(gomega.Succeed())
					g.Expect(pod.Spec.NodeName).Should(gomega.Equal(nodeName))
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, podgroup...)
		})

		ginkgo.By("making the node NotReady", func() {
			nodeKey := types.NamespacedName{Name: nodeName}
			nodeToUpdate := &corev1.Node{}
			gomega.Expect(k8sClient.Get(ctx, nodeKey, nodeToUpdate)).Should(gomega.Succeed())
			behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
				Type:   corev1.NodeReady,
				Status: corev1.ConditionFalse,
			})
		})

		ginkgo.By("terminating a pod", func() {
			for _, p := range podgroup {
				podKey := client.ObjectKeyFromObject(p)
				gomega.Eventually(func(g gomega.Gomega) {
					pod := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, podKey, pod)).To(gomega.Succeed())
					pod.Status.Phase = corev1.PodFailed
					g.Expect(k8sClient.Status().Update(ctx, pod)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}
		})

		ginkgo.By("verify the workload is assigned a new node", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				nodeNames := slices.Collect(tas.LowestLevelValues(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment))
				g.Expect(nodeNames).To(gomega.HaveLen(1))
				g.Expect(nodeNames[0]).ToNot(gomega.Equal(nodeName))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
	ginkgo.It("should immediately replace a failed node when pods are terminating before node failure", framework.SlowSpec, func() {
		podGroupName := "pod-group"
		var nodeName string
		podgroup := testingpod.MakePod(podGroupName, ns.Name).
			Queue(localQueue.Name).
			Annotation(kueue.PodSetPreferredTopologyAnnotation, utiltesting.DefaultRackTopologyLevel).
			Request(corev1.ResourceCPU, "100m").
			MakeIndexedGroup(2)
		ginkgo.By("Creating the Pod group", func() {
			for _, p := range podgroup {
				behavioral.MustCreate(ctx, k8sClient, p)
				gomega.Expect(p.Spec.SchedulingGates).To(gomega.ContainElements(
					corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName},
					corev1.PodSchedulingGate{Name: kueue.TopologySchedulingGate},
				))
			}
		})

		wlKey := types.NamespacedName{Namespace: ns.Name, Name: podGroupName}
		wl := &kueue.Workload{}

		ginkgo.By("checking that the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(1))
				g.Expect(wl.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the workload is admitted", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			nodeNames := slices.Collect(tas.LowestLevelValues(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment))
			gomega.Expect(nodeNames).To(gomega.HaveLen(1))
			nodeName = nodeNames[0]
			gomega.Expect(nodeName).To(gomega.Or(gomega.Equal("x1"), gomega.Equal("x3")))
		})

		ginkgo.By("wait for pods to be ungated and manually bind them with the node", func() {
			pod := &corev1.Pod{}
			gomega.Eventually(func(g gomega.Gomega) {
				for _, p := range podgroup {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), pod)).To(gomega.Succeed())
					g.Expect(pod.Spec.SchedulingGates).Should(gomega.BeEmpty())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.BindPodWithNode(ctx, k8sClient, nodeName, podgroup...)
			gomega.Eventually(func(g gomega.Gomega) {
				for _, p := range podgroup {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), pod)).To(gomega.Succeed())
					g.Expect(pod.Spec.NodeName).Should(gomega.Equal(nodeName))
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("terminating pods", func() {
			for _, p := range podgroup {
				podKey := client.ObjectKeyFromObject(p)
				podToTerminate := &corev1.Pod{}
				gomega.Expect(k8sClient.Get(ctx, podKey, podToTerminate)).To(gomega.Succeed())
				podToTerminate.Status.Phase = corev1.PodFailed
				gomega.Expect(k8sClient.Status().Update(ctx, podToTerminate)).Should(gomega.Succeed())
			}
		})

		ginkgo.By("making the node NotReady", func() {
			nodeKey := types.NamespacedName{Name: nodeName}
			nodeToUpdate := &corev1.Node{}
			gomega.Expect(k8sClient.Get(ctx, nodeKey, nodeToUpdate)).Should(gomega.Succeed())
			behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
				Type:   corev1.NodeReady,
				Status: corev1.ConditionFalse,
			})
		})

		ginkgo.By("verify the workload is assigned a new node", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				nodeNames := slices.Collect(tas.LowestLevelValues(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment))
				g.Expect(nodeNames).To(gomega.HaveLen(1))
				g.Expect(nodeNames[0]).ShouldNot(gomega.Equal(nodeName))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Pod controller with TASFailedNodeReplacementFailFast disabled", ginkgo.Label("job:pod", "area:jobs", "feature:tas"), func() {
	const (
		nodeGroupLabel = "node-group"
	)

	var (
		ns           *corev1.Namespace
		nodes        []corev1.Node
		topology     *kueue.Topology
		tasFlavor    *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)
	nsSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      corev1.LabelMetadataName,
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"kube-system", "kueue-system"},
			},
		},
	}
	mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(true, true, nil,
			jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-pod-")

		// Two nodes with room for exactly one 1-CPU pod each, so a two-pod
		// group fills both and no domain has a spare slot for a replacement.
		nodes = []corev1.Node{
			*testingnode.MakeNode("x1").
				Label(nodeGroupLabel, "tas").
				Label(utiltesting.DefaultBlockTopologyLevel, "b1").
				Label(utiltesting.DefaultRackTopologyLevel, "r1").
				Label(corev1.LabelHostname, "x1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
			*testingnode.MakeNode("x2").
				Label(nodeGroupLabel, "tas").
				Label(utiltesting.DefaultBlockTopologyLevel, "b1").
				Label(utiltesting.DefaultRackTopologyLevel, "r1").
				Label(corev1.LabelHostname, "x2").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel(nodeGroupLabel, "tas").
			TopologyName(topology.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "2").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for _, node := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
		}
	})

	ginkgo.It("should not ungate a replacement pod onto the failed node while no replacement domain is available", framework.SlowSpec, func() {
		// The ungater skips the failed node regardless of the fail-fast gate;
		// the gate is disabled here only to keep the window open long enough to
		// observe it. With fail-fast enabled and no replacement domain the
		// workload is evicted right away, whereas with it disabled the workload
		// keeps its admission and its TopologyAssignment while the second pass
		// looks for a replacement domain, so the assignment still names the
		// failed node. A replacement pod created in that window must stay gated
		// rather than be ungated onto that node: it could never schedule there,
		// and the node controller would terminate it again immediately.
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFailedNodeReplacementFailFast, false)

		podGroupName := "pod-group"
		var failedNode string
		podToNode := make(map[string]string, 2)
		podgroup := testingpod.MakePod(podGroupName, ns.Name).
			Queue(localQueue.Name).
			Annotation(kueue.PodSetPreferredTopologyAnnotation, utiltesting.DefaultRackTopologyLevel).
			Request(corev1.ResourceCPU, "1").
			MakeIndexedGroup(2)

		ginkgo.By("Creating the Pod group", func() {
			for _, p := range podgroup {
				behavioral.MustCreate(ctx, k8sClient, p)
				gomega.Expect(p.Spec.SchedulingGates).To(gomega.ContainElements(
					corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName},
					corev1.PodSchedulingGate{Name: kueue.TopologySchedulingGate},
				))
			}
		})

		wlKey := types.NamespacedName{Namespace: ns.Name, Name: podGroupName}
		wl := &kueue.Workload{}

		ginkgo.By("checking that the workload is created", func() {
			// Also populates wl, whose name/namespace ExpectWorkloadsToBeAdmitted
			// below uses as the lookup key.
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(1))
				g.Expect(wl.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the workload is admitted onto both nodes", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			nodeNames := slices.Collect(tas.LowestLevelValues(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment))
			gomega.Expect(nodeNames).To(gomega.ConsistOf("x1", "x2"))
		})

		ginkgo.By("wait for pods to be ungated and bind each to its assigned node", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				for _, p := range podgroup {
					pod := &corev1.Pod{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), pod)).To(gomega.Succeed())
					g.Expect(pod.Spec.SchedulingGates).Should(gomega.BeEmpty())
					g.Expect(pod.Spec.NodeSelector).Should(gomega.HaveKey(corev1.LabelHostname))
					podToNode[pod.Name] = pod.Spec.NodeSelector[corev1.LabelHostname]
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(slices.Sorted(maps.Values(podToNode))).To(gomega.Equal([]string{"x1", "x2"}))
			for _, p := range podgroup {
				integration.BindPodWithNode(ctx, k8sClient, podToNode[p.Name], p)
			}
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, podgroup...)
		})

		failedNode = podToNode[podgroup[0].Name]

		ginkgo.By("making the node of the first pod NotReady", func() {
			nodeToUpdate := &corev1.Node{}
			gomega.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: failedNode}, nodeToUpdate)).Should(gomega.Succeed())
			behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
				Type:   corev1.NodeReady,
				Status: corev1.ConditionFalse,
			})
		})

		ginkgo.By("terminating the pod on the failed node", func() {
			podKey := client.ObjectKeyFromObject(podgroup[0])
			gomega.Eventually(func(g gomega.Gomega) {
				pod := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, podKey, pod)).To(gomega.Succeed())
				pod.Status.Phase = corev1.PodFailed
				g.Expect(k8sClient.Status().Update(ctx, pod)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the node is marked unhealthy and the assignment still names it", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.UnhealthyNodeNames(wl)).To(gomega.ConsistOf(failedNode))
				// Retained on purpose while a replacement is sought; see the
				// "should update workload TopologyAssignment after a node
				// becomes available" TAS integration test.
				nodeNames := slices.Collect(tas.LowestLevelValues(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment))
				g.Expect(nodeNames).To(gomega.ContainElement(failedNode))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// Carries the same group index as the pod it replaces. The PodSet has a
		// PodIndexLabel, so the ungater takes the rank-based path
		// (readRanksIfAvailable): rank 0 maps to the assignment's first domain,
		// which is the node podgroup[0] was ungated onto and therefore the node
		// this test fails. Without an index the ungater falls back to greedy
		// assignment, and whether it lands on the failed domain depends on
		// ordering rather than on the behaviour under test.
		replacementPod := testingpod.MakePod("replacement-pod", ns.Name).
			GroupNameLabel(podGroupName).
			GroupTotalCount("2").
			GroupIndex("0").
			Queue(localQueue.Name).
			Annotation(kueue.PodSetPreferredTopologyAnnotation, utiltesting.DefaultRackTopologyLevel).
			Request(corev1.ResourceCPU, "1").
			Obj()
		replacementKey := client.ObjectKeyFromObject(replacementPod)

		ginkgo.By("creating a replacement pod in the group", func() {
			behavioral.MustCreate(ctx, k8sClient, replacementPod)
		})

		ginkgo.By("verify Kueue observes the replacement pod", func() {
			// Guards the assertion below against passing vacuously: the group
			// is whole again, so the replacement is genuinely being tracked
			// and is a candidate for ungating.
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusFalse(kueue.WorkloadWaitingForReplacementPods))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the replacement pod is enrolled in the podset the ungater reads", func() {
			// Without this the test can pass for the wrong reason: the ungater
			// only considers pods carrying constants.PodSetLabel, so a
			// replacement missing it would stay gated no matter what the
			// ungater does, and the assertion below would be vacuous.
			originalPod := &corev1.Pod{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(podgroup[1]), originalPod)).To(gomega.Succeed())
			wantPodSet := originalPod.Labels[constants.PodSetLabel]
			gomega.Expect(wantPodSet).ToNot(gomega.BeEmpty())
			gomega.Eventually(func(g gomega.Gomega) {
				pod := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, replacementKey, pod)).To(gomega.Succeed())
				g.Expect(pod.Labels).To(gomega.HaveKeyWithValue(constants.PodSetLabel, wantPodSet))
				g.Expect(pod.Spec.SchedulingGates).ToNot(gomega.ContainElement(
					corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}),
					"the replacement must be past the managed-by gate to be an ungate candidate")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the unhealthy domain still has a free slot for the replacement", func() {
			// The ungater only ungates into a domain with remaining capacity. If
			// the failed pod still occupied the domain, the replacement would
			// stay gated regardless of the fix.
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			ungatedOnFailedNode := 0
			pods := &corev1.PodList{}
			gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
			for _, p := range pods.Items {
				if utilpod.IsTerminated(&p) || utilpod.HasGate(&p, kueue.TopologySchedulingGate) {
					continue
				}
				if p.Spec.NodeSelector[corev1.LabelHostname] == failedNode {
					ungatedOnFailedNode++
				}
			}
			gomega.Expect(ungatedOnFailedNode).To(gomega.Equal(0),
				"the failed node's slot must be free, otherwise the ungater has nowhere to place the replacement and the assertion below is vacuous")
		})

		ginkgo.By("verify the replacement pod stays gated and is never pinned to the failed node", func() {
			// LongConsistentDuration, not ConsistentDuration: the ungater reacts
			// to pod and workload events within a few hundred milliseconds of the
			// replacement becoming visible, so a 300ms window can close before it
			// has acted and pass whatever the ungater decides.
			gomega.Consistently(func(g gomega.Gomega) {
				pod := &corev1.Pod{}
				g.Expect(k8sClient.Get(ctx, replacementKey, pod)).To(gomega.Succeed())
				g.Expect(pod.Spec.SchedulingGates).To(gomega.ContainElement(
					corev1.PodSchedulingGate{Name: kueue.TopologySchedulingGate}))
				g.Expect(pod.Spec.NodeSelector).ShouldNot(gomega.HaveKeyWithValue(corev1.LabelHostname, failedNode))
			}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the workload kept its admission rather than being evicted", func() {
			gomega.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			gomega.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
		})
	})
})

var _ = ginkgo.Describe("Pod controller with deployment-owned pods and waitForPodsReady", ginkgo.Label("job:pod", "area:jobs"), func() {
	var (
		ns *corev1.Namespace
		fl *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		waitForPodsReady := &configapi.WaitForPodsReady{
			Timeout:        metav1.Duration{Duration: 3 * time.Second},
			BlockAdmission: new(false),
			RequeuingStrategy: &configapi.RequeuingStrategy{
				Timestamp:          new(configapi.EvictionTimestamp),
				BackoffBaseSeconds: new(int32(1)),
				BackoffMaxSeconds:  new(int32(5)),
			},
		}
		nsSelector := &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      corev1.LabelMetadataName,
					Operator: metav1.LabelSelectorOpNotIn,
					Values:   []string{"kube-system", "kueue-system"},
				},
			},
		}
		mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			false,
			true, // enable scheduler so pods get auto-admitted
			&configapi.Configuration{WaitForPodsReady: waitForPodsReady},
			jobframework.WithManageJobsWithoutQueueName(false),
			jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
			jobframework.WithKubeServerVersion(serverVersionFetcher),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "deploy-pod-")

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

		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, fl, true)
	})

	ginkgo.It("should not requeue stale workloads after pod is deleted and replaced with FinishOrphanedWorkloads feature enabled", framework.SlowSpec, func() {
		ginkgo.By("creating pod-1")
		pod1 := testingpod.MakePod("pod-1", ns.Name).
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "1").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod1)

		ginkgo.By("waiting for pod-1 to be created and getting its UID")
		createdPod1 := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod1), createdPod1)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		wl1Key := types.NamespacedName{
			Name:      podcontroller.GetWorkloadNameForPod(pod1.Name, createdPod1.UID),
			Namespace: ns.Name,
		}

		ginkgo.By("waiting for workload-1 to be admitted")
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wl1Key)
		wl1 := &kueue.Workload{}
		gomega.Expect(k8sClient.Get(ctx, wl1Key, wl1)).To(gomega.Succeed())

		ginkgo.By("waiting for PodsReady timeout to trigger eviction of workload-1")
		behavioral.AwaitWorkloadEvictionByPodsReadyTimeout(ctx, k8sClient, wl1Key, 3*time.Second)
		behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)

		ginkgo.By("waiting for pod-1 to be finalized or gone")
		behavioral.ExpectPodsFinalizedOrGone(ctx, k8sClient, client.ObjectKeyFromObject(pod1))

		ginkgo.By("creating pod-2 as a replacement (simulating Deployment creating a new pod)")
		pod2 := testingpod.MakePod("pod-2", ns.Name).
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "1").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod2)

		ginkgo.By("waiting for pod-2 to be created and getting its UID")
		createdPod2 := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod2), createdPod2)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		wl2Key := types.NamespacedName{
			Name:      podcontroller.GetWorkloadNameForPod(pod2.Name, createdPod2.UID),
			Namespace: ns.Name,
		}

		ginkgo.By("waiting for workload-2 to be admitted")
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wl2Key)

		ginkgo.By("asserting workload-1 is finished as stale (owner pod-1 was deleted)")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wl1Key, wl1)).To(gomega.Succeed())
			g.Expect(wl1.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadFinished, kueue.WorkloadFinishedReasonOwnerNotFound))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})

// Regression tests for https://github.com/kubernetes-sigs/kueue/issues/13830: the
// kueue.x-k8s.io/managed finalizer wasn't reliably removed on a non-deletion eviction of a
// serving pod group, which let a stuck pod get misclassified as active (Deployment thrash) or
// permanently block a same-name replacement (StatefulSet deadlock). See shouldFinalizeNow and
// isPodRunnableOrSucceeded in pod_controller.go for the fix.
var _ = ginkgo.Describe("Pod controller finalizer consistency on eviction", ginkgo.Label("job:pod", "area:jobs"), func() {
	var (
		ns *corev1.Namespace
		fl *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			false,
			false,
			nil,
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "finrepro-")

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

	admitGroup := func(wlKey types.NamespacedName) *kueue.Workload {
		ginkgo.GinkgoHelper()
		createdWorkload := &kueue.Workload{}
		ginkgo.By("waiting for the group workload to be created")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(1))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("admitting the workload")
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
			PodSets(utiltestingapi.MakePodSetAssignment(createdWorkload.Spec.PodSets[0].Name).
				Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(fl.Name), "1").
				Count(createdWorkload.Spec.PodSets[0].Count).
				Obj()).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		return createdWorkload
	}

	evictGroup := func(wlKey types.NamespacedName) {
		ginkgo.GinkgoHelper()
		ginkgo.By("forcing eviction of the workload (simulating a recoveryTimeout eviction, not a deletion)")
		gomega.Eventually(func(g gomega.Gomega) {
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(
				workload.SetConditionAndUpdate(ctx, k8sClient, wl, kueue.WorkloadEvicted, metav1.ConditionTrue,
					kueue.WorkloadEvictedByPodsReadyTimeout, "By test", "evict", behavioral.RealClock),
			).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}

	ginkgo.It("removes the finalizer immediately on eviction, even for a pod that already ran and kept its NodeName [ISSUE-13830]", func() {
		groupName := "repro-group-deploy"

		ginkgo.By("creating the group's pod")
		oldPod := testingpod.MakePod("old-pod", ns.Name).
			GroupNameLabel(groupName).
			GroupTotalCount("1").
			PodGroupServingAnnotation().
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "1").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, oldPod)
		oldPodKey := client.ObjectKeyFromObject(oldPod)

		wlKey := types.NamespacedName{Name: groupName, Namespace: ns.Name}
		admitGroup(wlKey)

		ginkgo.By("waiting for old-pod to be unsuspended (ungated), then simulating the scheduler binding it to a node")
		gomega.Eventually(func(g gomega.Gomega) {
			p := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, oldPodKey, p)).To(gomega.Succeed())
			g.Expect(p.Spec.SchedulingGates).NotTo(gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		integration.BindPodWithNode(ctx, k8sClient, "stub-node-1", oldPod)

		gomega.Eventually(func(g gomega.Gomega) {
			p := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, oldPodKey, p)).To(gomega.Succeed())
			g.Expect(p.Spec.NodeName).To(gomega.Equal("stub-node-1"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		evictGroup(wlKey)

		ginkgo.By("waiting for old-pod to be marked for deletion (still running, not finalized yet)")
		gomega.Eventually(func(g gomega.Gomega) {
			p := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, oldPodKey, p)).To(gomega.Succeed())
			g.Expect(p.DeletionTimestamp.IsZero()).To(gomega.BeFalse())
			g.Expect(p.Finalizers).To(gomega.ContainElement(constants.ManagedByKueueLabelKey))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("simulating the container terminating cleanly while the pod stays stuck deleting (deletionTimestamp + NodeName retained)")
		integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, oldPod)

		ginkgo.By("confirming old-pod is fully finalized and removed, not left stuck deleting")
		behavioral.ExpectPodsFinalizedOrGone(ctx, k8sClient, oldPodKey)

		ginkgo.By("creating the legitimate replacement pod for the same role (simulating the Deployment controller)")
		newPod := testingpod.MakePod("new-pod", ns.Name).
			GroupNameLabel(groupName).
			GroupTotalCount("1").
			PodGroupServingAnnotation().
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "1").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, newPod)
		newPodKey := client.ObjectKeyFromObject(newPod)

		ginkgo.By("confirming the replacement is left alone (kept), not deleted as excess")
		gomega.Consistently(func(g gomega.Gomega) {
			p := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, newPodKey, p)).To(gomega.Succeed())
			g.Expect(p.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
			g.Expect(p.Finalizers).To(gomega.ContainElement(constants.ManagedByKueueLabelKey))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("frees the pod's name immediately on eviction, so a same-named (StatefulSet-style) replacement can be created [ISSUE-13830]", func() {
		groupName := "repro-group-sts"
		podName := "sts-like-0"

		ginkgo.By("creating the group's pod")
		pod := testingpod.MakePod(podName, ns.Name).
			GroupNameLabel(groupName).
			GroupTotalCount("1").
			PodGroupServingAnnotation().
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "1").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)
		podKey := client.ObjectKeyFromObject(pod)

		wlKey := types.NamespacedName{Name: groupName, Namespace: ns.Name}
		admitGroup(wlKey)

		ginkgo.By("waiting for the pod to be unsuspended (ungated)")
		gomega.Eventually(func(g gomega.Gomega) {
			p := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, podKey, p)).To(gomega.Succeed())
			g.Expect(p.Spec.SchedulingGates).NotTo(gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		evictGroup(wlKey)

		ginkgo.By("waiting for the pod to be marked for deletion (still running, not finalized yet)")
		gomega.Eventually(func(g gomega.Gomega) {
			p := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, podKey, p)).To(gomega.Succeed())
			g.Expect(p.DeletionTimestamp.IsZero()).To(gomega.BeFalse())
			g.Expect(p.Finalizers).To(gomega.ContainElement(constants.ManagedByKueueLabelKey))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("simulating the container terminating cleanly while the pod stays stuck deleting")
		integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod)

		ginkgo.By("confirming the pod is fully finalized and removed, freeing its name")
		behavioral.ExpectPodsFinalizedOrGone(ctx, k8sClient, podKey)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, podKey, &corev1.Pod{})).To(utiltesting.BeNotFoundError())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("creating the same-named replacement (simulating the StatefulSet controller) and expecting it to succeed")
		replacement := testingpod.MakePod(podName, ns.Name).
			GroupNameLabel(groupName).
			GroupTotalCount("1").
			PodGroupServingAnnotation().
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "1").
			Obj()
		gomega.Expect(k8sClient.Create(ctx, replacement)).To(gomega.Succeed())
	})
})

var _ = ginkgo.Describe("Pod controller with CustomMetricLabels", func() {
	var (
		ns            *corev1.Namespace
		fl            *kueue.ResourceFlavor
		cq            *kueue.ClusterQueue
		lq            *kueue.LocalQueue
		defaultFlavor *kueue.ResourceFlavor
		clusterQueue  *kueue.ClusterQueue
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			false,
			false,
			nil,
			jobframework.WithManageJobsWithoutQueueName(false),
			jobframework.WithLabelKeysToCopy(sets.New("toCopyKey")),
			jobframework.WithAnnotationsToCopy(sets.New("toCopyAnnotation")),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))
		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").NodeLabel(corev1.LabelArchStable, "arm64").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "1").Obj(),
			).Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "pod-custom-")

		fl = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(ctx, k8sClient, fl)

		cq = utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(fl.Name).
				Resource(corev1.ResourceCPU, "9").
				Resource(corev1.ResourceMemory, "36").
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
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
	})

	ginkgo.It("Should copy labels and annotations for a single pod", func() {
		pod := testingpod.MakePod("test-pod", ns.Name).
			Queue(lq.Name).
			Label("toCopyKey", "toCopyValue").
			Label("dontCopyKey", "ignored").
			Annotation("toCopyAnnotation", "toCopyValue").
			Annotation("dontCopyAnnotation", "ignored").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		wlLookupKey := types.NamespacedName{
			Namespace: ns.Name,
			Name:      podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID),
		}
		createdWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Expect(createdWorkload.Labels["toCopyKey"]).Should(gomega.Equal("toCopyValue"))
		gomega.Expect(createdWorkload.Labels).ShouldNot(gomega.HaveKey("dontCopyKey"))
		gomega.Expect(createdWorkload.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		gomega.Expect(createdWorkload.Annotations).ShouldNot(gomega.HaveKey("dontCopyAnnotation"))
	})

	ginkgo.It("Should copy labels and annotations for a pod group", func() {
		pod1 := testingpod.MakePod("test-pod1", ns.Name).
			GroupNameLabel("test-group").
			GroupTotalCount("2").
			Queue(lq.Name).
			Label("dontCopyKey", "dontCopyValue").
			Annotation("toCopyAnnotation", "toCopyValue").
			Annotation("dontCopyAnnotation", "ignored1").
			Obj()
		pod2 := testingpod.MakePod("test-pod2", ns.Name).
			GroupNameLabel("test-group").
			GroupTotalCount("2").
			Queue(lq.Name).
			Label("toCopyKey", "toCopyValue").
			Label("dontCopyKey", "dontCopyAnotherValue").
			Annotation("toCopyAnnotation", "toCopyValue").
			Annotation("dontCopyAnnotation", "ignored2").
			Obj()

		behavioral.MustCreate(ctx, k8sClient, pod1)
		behavioral.MustCreate(ctx, k8sClient, pod2)

		wlLookupKey := types.NamespacedName{
			Namespace: ns.Name,
			Name:      "test-group",
		}
		createdWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Expect(createdWorkload.Labels["toCopyKey"]).Should(gomega.Equal("toCopyValue"))
		gomega.Expect(createdWorkload.Labels).ShouldNot(gomega.HaveKey("doNotCopyValue"))
		gomega.Expect(createdWorkload.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		gomega.Expect(createdWorkload.Annotations).ShouldNot(gomega.HaveKey("dontCopyAnnotation"))
	})

	ginkgo.It("Should not create workload for a pod group if there is an annotation mismatch", func() {
		pod1 := testingpod.MakePod("test-pod1", ns.Name).
			GroupNameLabel("test-group").
			GroupTotalCount("2").
			Queue(lq.Name).
			Annotation("toCopyAnnotation", "value1").
			Obj()
		pod2 := testingpod.MakePod("test-pod2", ns.Name).
			GroupNameLabel("test-group").
			GroupTotalCount("2").
			Queue(lq.Name).
			Annotation("toCopyAnnotation", "value2").
			Obj()

		behavioral.MustCreate(ctx, k8sClient, pod1)
		behavioral.MustCreate(ctx, k8sClient, pod2)

		wlLookupKey := types.NamespacedName{
			Namespace: ns.Name,
			Name:      "test-group",
		}
		createdWorkload := &kueue.Workload{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Satisfy(apierrors.IsNotFound))
		}, 3*time.Second, behavioral.Interval).Should(gomega.Succeed())
	})
})

var _ = ginkgo.Describe("Pod controller with CustomMetricLabels disabled", func() {
	var (
		ns            *corev1.Namespace
		defaultFlavor *kueue.ResourceFlavor
		clusterQueue  *kueue.ClusterQueue
		lq            *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.CustomMetricLabels, false)
		// The reserved key and the metric source must not reach the set.
		configuration := &configapi.Configuration{
			Integrations: &configapi.Integrations{
				LabelKeysToCopy:      []string{"toCopyKey"},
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
			false,
			false,
			nil,
			jobframework.WithManageJobsWithoutQueueName(false),
			jobframework.WithLabelKeysToCopy(labelKeysToCopy),
			jobframework.WithAnnotationsToCopy(annotationsToCopy),
			jobframework.WithEnabledFrameworks([]string{"pod"}),
		))
		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").NodeLabel(corev1.LabelArchStable, "arm64").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).Resource(corev1.ResourceCPU, "1").Obj(),
			).Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "pod-custom-disabled-")
		lq = utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
	})

	ginkgo.It("Should copy annotations when the feature gate is disabled", func() {
		pod := testingpod.MakePod("test-pod", ns.Name).
			Queue(lq.Name).
			Label("toCopyKey", "toCopyValue").
			Annotation("toCopyAnnotation", "toCopyValue").
			Annotation("dontCopyAnnotation", "ignored").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		wlLookupKey := types.NamespacedName{
			Namespace: ns.Name,
			Name:      podcontroller.GetWorkloadNameForPod(pod.Name, pod.UID),
		}
		createdWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Expect(createdWorkload.Labels["toCopyKey"]).Should(gomega.Equal("toCopyValue"))
		gomega.Expect(createdWorkload.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		gomega.Expect(createdWorkload.Annotations).ShouldNot(gomega.HaveKey("dontCopyAnnotation"))
	})

	ginkgo.It("Should copy the listed annotations for a pod group only when the workload is created", func() {
		pod1 := testingpod.MakePod("test-pod1", ns.Name).
			GroupNameLabel("test-group").
			GroupTotalCount("2").
			Queue(lq.Name).
			Annotation("toCopyAnnotation", "toCopyValue").
			Annotation("dontCopyAnnotation", "ignored1").
			Annotation("metricOnlyAnnotation", "metricOnlyValue").
			Annotation("kueue.x-k8s.io/reserved-annotation", "reservedValue").
			Obj()
		pod2 := testingpod.MakePod("test-pod2", ns.Name).
			GroupNameLabel("test-group").
			GroupTotalCount("2").
			Queue(lq.Name).
			Annotation("toCopyAnnotation", "toCopyValue").
			Annotation("dontCopyAnnotation", "ignored2").
			Obj()

		behavioral.MustCreate(ctx, k8sClient, pod1)
		behavioral.MustCreate(ctx, k8sClient, pod2)

		wlLookupKey := types.NamespacedName{
			Namespace: ns.Name,
			Name:      "test-group",
		}
		createdWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Expect(createdWorkload.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		gomega.Expect(createdWorkload.Annotations).ShouldNot(gomega.HaveKey("dontCopyAnnotation"))
		gomega.Expect(createdWorkload.Annotations).ShouldNot(gomega.HaveKey("metricOnlyAnnotation"))
		gomega.Expect(createdWorkload.Annotations).ShouldNot(gomega.HaveKey("kueue.x-k8s.io/reserved-annotation"))

		ginkgo.By("changing the annotation on the pods")
		for _, pod := range []*corev1.Pod{pod1, pod2} {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).Should(gomega.Succeed())
				pod.Annotations["toCopyAnnotation"] = "changedValue"
				g.Expect(k8sClient.Update(ctx, pod)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.By("verifying the workload keeps the value copied at creation")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should not create workload for a pod group if there is an annotation mismatch", func() {
		pod1 := testingpod.MakePod("test-pod1", ns.Name).
			GroupNameLabel("test-group").
			GroupTotalCount("2").
			Queue(lq.Name).
			Annotation("toCopyAnnotation", "value1").
			Obj()
		pod2 := testingpod.MakePod("test-pod2", ns.Name).
			GroupNameLabel("test-group").
			GroupTotalCount("2").
			Queue(lq.Name).
			Annotation("toCopyAnnotation", "value2").
			Obj()

		behavioral.MustCreate(ctx, k8sClient, pod1)
		behavioral.MustCreate(ctx, k8sClient, pod2)

		wlLookupKey := types.NamespacedName{
			Namespace: ns.Name,
			Name:      "test-group",
		}
		createdWorkload := &kueue.Workload{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Satisfy(apierrors.IsNotFound))
		}, 3*time.Second, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("making the annotation values match")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod2), pod2)).Should(gomega.Succeed())
			pod2.Annotations["toCopyAnnotation"] = "value1"
			g.Expect(k8sClient.Update(ctx, pod2)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("verifying the workload is created with the annotation")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "value1"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})

var _ = ginkgo.Describe("Pod controller scheduling shape ordering",
	ginkgo.Label("job:pod", "area:jobs"),
	func() {
		var (
			ns             *corev1.Namespace
			onDemandFlavor *kueue.ResourceFlavor
			spotFlavor     *kueue.ResourceFlavor
			clusterQueue   *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
		)

		nsSelector := &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{
				{
					Key:      corev1.LabelMetadataName,
					Operator: metav1.LabelSelectorOpNotIn,
					Values:   []string{"kube-system", "kueue-system"},
				},
			},
		}
		mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(
				ctx,
				cfg,
				managerSetup(
					false,
					true, // enable scheduler so pods get automatically admitted
					nil,
					jobframework.WithManagedJobsNamespaceSelector(mjnsSelector),
					jobframework.WithEnabledFrameworks([]string{"pod"}),
				),
			)

			ns = behavioral.CreateNamespaceFromPrefixWithLog(
				ctx, k8sClient, "pod-shape-ordering-",
			)

			onDemandFlavor = utiltestingapi.MakeResourceFlavor("on-demand").
				NodeLabel(instanceKey, "on-demand").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, onDemandFlavor)

			spotFlavor = utiltestingapi.MakeResourceFlavor("spot").
				NodeLabel(instanceKey, "spot").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, spotFlavor)

			clusterQueue = utiltestingapi.MakeClusterQueue("test-cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").
						Resource(corev1.ResourceName("nvidia.com/gpu"), "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("spot").
						Resource(corev1.ResourceName("nvidia.com/gpu"), "2").
						Obj(),
				).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.TryNextFlavor,
					WhenCanPreempt: kueue.TryNextFlavor,
				}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, clusterQueue)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue(
				"local-queue", ns.Name,
			).ClusterQueue(clusterQueue.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, localQueue)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).
				To(gomega.Succeed())

			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, onDemandFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotFlavor, true)
		})

		ginkgo.It("Should assign flavors according to pod scheduling shape ordering", func() {
			leader := testingpod.MakePod("prebuilt-leader", ns.Name).
				GroupNameLabel("gpu-group").
				GroupTotalCount("2").
				Annotation(podconstants.RoleHashAnnotation, "leader").
				Queue(localQueue.Name).
				Request(corev1.ResourceName("nvidia.com/gpu"), "1").
				Limit(corev1.ResourceName("nvidia.com/gpu"), "1").
				Obj()

			worker := testingpod.MakePod("prebuilt-worker", ns.Name).
				GroupNameLabel("gpu-group").
				GroupTotalCount("2").
				Annotation(podconstants.RoleHashAnnotation, "worker").
				Queue(localQueue.Name).
				Request(corev1.ResourceName("nvidia.com/gpu"), "4").
				Limit(corev1.ResourceName("nvidia.com/gpu"), "4").
				Obj()

			behavioral.MustCreate(ctx, k8sClient, leader)
			behavioral.MustCreate(ctx, k8sClient, worker)

			wlKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      "gpu-group",
			}
			wl := &kueue.Workload{}

			ginkgo.By("checking the workload has two pod sets", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).
						To(gomega.Succeed())
					g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(2))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).
						To(gomega.Succeed())
					g.Expect(wl.Status.Conditions).To(
						utiltesting.HaveConditionStatusTrue(
							kueue.WorkloadAdmitted,
						),
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking the 4-GPU pod gets on-demand and the 1-GPU pod gets spot", func() {
				gomega.Expect(wl.Status.Admission.PodSetAssignments).
					To(gomega.HaveLen(2))

				for _, podSet := range wl.Spec.PodSets {
					flavor := gpuFlavorForPodSet(wl, podSet)
					gomega.Expect(flavor).NotTo(gomega.BeEmpty())

					gpuRequest := podSet.Template.Spec.Containers[0].
						Resources.Requests[corev1.ResourceName("nvidia.com/gpu")]

					switch gpuRequest.String() {
					case "4":
						gomega.Expect(flavor).
							To(gomega.Equal(
								kueue.ResourceFlavorReference(onDemandFlavor.Name),
							))
					case "1":
						gomega.Expect(flavor).
							To(gomega.Equal(
								kueue.ResourceFlavorReference(spotFlavor.Name),
							))
					default:
						gomega.Expect(false).To(
							gomega.BeTrue(),
							"unexpected GPU request %q",
							gpuRequest.String(),
						)
					}
				}
			})

			ginkgo.By("checking the flavor assignments are reflected in the pods", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdLeader := &corev1.Pod{}
					g.Expect(k8sClient.Get(
						ctx,
						client.ObjectKeyFromObject(leader),
						createdLeader,
					)).To(gomega.Succeed())

					createdWorker := &corev1.Pod{}
					g.Expect(k8sClient.Get(
						ctx,
						client.ObjectKeyFromObject(worker),
						createdWorker,
					)).To(gomega.Succeed())

					g.Expect(
						createdLeader.Spec.NodeSelector[instanceKey],
					).To(gomega.Equal(spotFlavor.Name))

					g.Expect(
						createdWorker.Spec.NodeSelector[instanceKey],
					).To(gomega.Equal(onDemandFlavor.Name))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			integration.SetPodsPhase(
				ctx,
				k8sClient,
				corev1.PodSucceeded,
				leader,
				worker,
			)
		})

		ginkgo.It("Should preserve prebuilt workload podset ordering", func() {
			const workloadName = "prebuilt-gpu-group"

			leader := testingpod.MakePod("leader", ns.Name).
				GroupNameLabel(workloadName).
				GroupTotalCount("2").
				Annotation(podconstants.RoleHashAnnotation, "leader").
				Queue(localQueue.Name).
				PrebuiltWorkloadLabel(workloadName).
				Request(corev1.ResourceName("nvidia.com/gpu"), "1").
				Limit(corev1.ResourceName("nvidia.com/gpu"), "1").
				Obj()

			worker := testingpod.MakePod("worker", ns.Name).
				GroupNameLabel(workloadName).
				GroupTotalCount("2").
				Annotation(podconstants.RoleHashAnnotation, "worker").
				Queue(localQueue.Name).
				PrebuiltWorkloadLabel(workloadName).
				Request(corev1.ResourceName("nvidia.com/gpu"), "4").
				Limit(corev1.ResourceName("nvidia.com/gpu"), "4").
				Obj()

			wl := utiltestingapi.MakeWorkload(workloadName, ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Annotation(
					podconstants.IsGroupWorkloadAnnotationKey,
					podconstants.IsGroupWorkloadAnnotationValue,
				).
				PodSets(
					*utiltestingapi.MakePodSet("leader", 1).
						PodSpec(leader.Spec).
						Obj(),
					*utiltestingapi.MakePodSet("worker", 1).
						PodSpec(worker.Spec).
						Obj(),
				).
				Obj()

			wlKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      workloadName,
			}

			ginkgo.By("creating the prebuilt workload", func() {
				behavioral.MustCreate(ctx, k8sClient, wl)
			})

			ginkgo.By("creating the pods", func() {
				behavioral.MustCreate(ctx, k8sClient, leader)
				behavioral.MustCreate(ctx, k8sClient, worker)
			})

			ginkgo.By("checking workload podset order and admission", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdWorkload := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, wlKey, createdWorkload)).To(gomega.Succeed())

					g.Expect(createdWorkload.Spec.PodSets).To(gomega.HaveLen(2))
					g.Expect(createdWorkload.Spec.PodSets[0].Name).
						To(gomega.Equal(kueue.PodSetReference("leader")))
					g.Expect(createdWorkload.Spec.PodSets[1].Name).
						To(gomega.Equal(kueue.PodSetReference("worker")))

					g.Expect(createdWorkload.Status.Conditions).To(
						utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))

					g.Expect(createdWorkload.Status.Admission.PodSetAssignments).To(
						gomega.HaveLen(2))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking both pods are unsuspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					for _, pod := range []*corev1.Pod{leader, worker} {
						currentPod := &corev1.Pod{}
						g.Expect(k8sClient.Get(
							ctx,
							client.ObjectKeyFromObject(pod),
							currentPod,
						)).To(gomega.Succeed())

						g.Expect(currentPod.Spec.SchedulingGates).To(gomega.BeEmpty())
					}
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			integration.SetPodsPhase(
				ctx,
				k8sClient,
				corev1.PodSucceeded,
				leader,
				worker,
			)
		})
		ginkgo.It("Should preserve existing workload podset ordering during feature gate rollout", func() {
			const workloadName = "rollout-gpu-group"

			features.SetFeatureGateDuringTest(
				ginkgo.GinkgoTB(),
				features.PodGroupSchedulingShapeOrdering,
				false,
			)

			leader := testingpod.MakePod("rollout-leader", ns.Name).
				GroupNameLabel(workloadName).
				GroupTotalCount("2").
				Annotation(podconstants.RoleHashAnnotation, "leader").
				Queue(localQueue.Name).
				Request(corev1.ResourceName("nvidia.com/gpu"), "2").
				Limit(corev1.ResourceName("nvidia.com/gpu"), "2").
				Obj()

			worker := testingpod.MakePod("rollout-worker", ns.Name).
				GroupNameLabel(workloadName).
				GroupTotalCount("2").
				Annotation(podconstants.RoleHashAnnotation, "worker").
				Queue(localQueue.Name).
				Request(corev1.ResourceName("nvidia.com/gpu"), "1").
				Limit(corev1.ResourceName("nvidia.com/gpu"), "1").
				Obj()

			behavioral.MustCreate(ctx, k8sClient, leader)
			behavioral.MustCreate(ctx, k8sClient, worker)

			wlKey := types.NamespacedName{
				Namespace: ns.Name,
				Name:      workloadName,
			}

			wl := &kueue.Workload{}

			ginkgo.By("checking the workload is created with the legacy podset order", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).
						To(gomega.Succeed())

					g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(2))
					g.Expect(wl.Spec.PodSets[0].Name).
						To(gomega.Equal(kueue.PodSetReference("leader")))
					g.Expect(wl.Spec.PodSets[1].Name).
						To(gomega.Equal(kueue.PodSetReference("worker")))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			originalUID := wl.UID
			originalPodSets := slices.Clone(wl.Spec.PodSets)

			ginkgo.By("checking the workload is admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).
						To(gomega.Succeed())

					g.Expect(wl.Status.Conditions).To(
						utiltesting.HaveConditionStatusTrue(
							kueue.WorkloadAdmitted,
						),
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking both pods are unsuspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					for _, pod := range []*corev1.Pod{leader, worker} {
						currentPod := &corev1.Pod{}
						g.Expect(k8sClient.Get(
							ctx,
							client.ObjectKeyFromObject(pod),
							currentPod,
						)).To(gomega.Succeed())

						g.Expect(currentPod.Spec.SchedulingGates).
							To(gomega.BeEmpty())
					}
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("enabling scheduling shape ordering", func() {
				features.SetFeatureGateDuringTest(
					ginkgo.GinkgoTB(),
					features.PodGroupSchedulingShapeOrdering,
					true,
				)
			})

			ginkgo.By("updating a pod label", func() {
				currentPod := &corev1.Pod{}
				gomega.Expect(k8sClient.Get(
					ctx,
					client.ObjectKeyFromObject(leader),
					currentPod,
				)).To(gomega.Succeed())

				if currentPod.Labels == nil {
					currentPod.Labels = make(map[string]string)
				}
				currentPod.Labels["reconcile-test"] = "true"

				gomega.Expect(k8sClient.Update(ctx, currentPod)).
					To(gomega.Succeed())
			})

			ginkgo.By("checking the existing workload is preserved", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					createdWorkload := &kueue.Workload{}
					g.Expect(k8sClient.Get(
						ctx,
						wlKey,
						createdWorkload,
					)).To(gomega.Succeed())

					g.Expect(createdWorkload.UID).To(gomega.Equal(originalUID))
					g.Expect(createdWorkload.Spec.PodSets).
						To(gomega.Equal(originalPodSets))

					g.Expect(createdWorkload.Status.Conditions).To(
						utiltesting.HaveConditionStatusTrue(
							kueue.WorkloadAdmitted,
						),
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking both pods remain unsuspended", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					for _, pod := range []*corev1.Pod{leader, worker} {
						currentPod := &corev1.Pod{}
						g.Expect(k8sClient.Get(
							ctx,
							client.ObjectKeyFromObject(pod),
							currentPod,
						)).To(gomega.Succeed())

						g.Expect(currentPod.Spec.SchedulingGates).
							To(gomega.BeEmpty())
					}
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			integration.SetPodsPhase(
				ctx,
				k8sClient,
				corev1.PodSucceeded,
				leader,
				worker,
			)
		})
	},
)

func setPodReady(ctx context.Context, k8sClient client.Client, pod *corev1.Pod, status corev1.ConditionStatus) {
	ginkgo.GinkgoHelper()
	updatedPod := &corev1.Pod{}
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), updatedPod)).To(gomega.Succeed())
		updatedPod.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodReady,
			Status: status,
		}}
		g.Expect(k8sClient.Status().Update(ctx, updatedPod)).To(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

func setGroupMaxNotReadyCount(ctx context.Context, k8sClient client.Client, pods []*corev1.Pod, maxNotReady string) {
	ginkgo.GinkgoHelper()
	for _, pod := range pods {
		updatedPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), updatedPod)).To(gomega.Succeed())
			updatedPod.Annotations[podconstants.GroupMaxNotReadyCountAnnotation] = maxNotReady
			g.Expect(k8sClient.Update(ctx, updatedPod)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}
}
