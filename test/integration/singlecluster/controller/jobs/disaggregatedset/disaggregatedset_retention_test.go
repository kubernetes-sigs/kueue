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

package disaggregatedset

import (
	"fmt"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/disaggregatedset"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingds "sigs.k8s.io/kueue/pkg/util/testingjobs/disaggregatedset"
	testinglws "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	testingsts "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	behavioralintegration "sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("DisaggregatedSet controller with ObjectRetentionPolicies", ginkgo.Label("job:disaggregatedset", "area:jobs"), func() {
	const (
		role = "prefill"
		// holdFinalizer keeps a deleted Pod in the API, as a Pod that is still
		// terminating on its node.
		holdFinalizer = "example.com/hold"
	)

	var (
		ns *corev1.Namespace
		fl *kueue.ResourceFlavor
		cq *kueue.ClusterQueue
		lq *kueue.LocalQueue
		ds *disaggregatedsetv1.DisaggregatedSet
		// slicePods holds the Pod of each slice as its StatefulSet controller
		// creates it. The specs create them.
		slicePods  []*testingpod.PodWrapper
		sliceKeys  []types.NamespacedName
		createdDS  *disaggregatedsetv1.DisaggregatedSet
		createdPod *corev1.Pod
		createdWl  *kueue.Workload
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DisaggregatedSetIntegration, true)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(nil,
			jobframework.WithKubeServerVersion(serverVersionFetcher),
			jobframework.WithEnabledFrameworks([]string{disaggregatedset.FrameworkName, "pod"}),
			jobframework.WithObjectRetentionPolicies(&config.ObjectRetentionPolicies{
				Workloads: &config.WorkloadRetentionPolicy{
					AfterDeactivatedByKueue: &metav1.Duration{},
				},
			}),
		))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "ds-retention-")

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

		ds = testingds.MakeDisaggregatedSet("ds", ns.Name).
			Queue(lq.Name).
			Slices(2).
			Roles(testingds.MakeRole(role).Replicas(1).Request(corev1.ResourceCPU, "100m")).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, ds)

		slicePods = nil
		sliceKeys = nil
		for slice := range int32(2) {
			lwsName := fmt.Sprintf("ds-%d-rev-%s", slice, role)
			lws := testinglws.MakeLeaderWorkerSet(lwsName, ns.Name).
				OwnerReferenceWithUID(ds.Name, dsGVK, string(ds.UID)).
				Label(disaggregatedsetv1.SetNameLabelKey, ds.Name).
				Label(disaggregatedsetv1.SliceLabelKey, fmt.Sprint(slice)).
				Label(disaggregatedsetv1.RoleLabelKey, role).
				Label(disaggregatedsetv1.RevisionLabelKey, "rev").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreateWithRetry(ctx, k8sClient, lws)

			sts := testingsts.MakeStatefulSet(lwsName, ns.Name).
				OwnerReferenceWithUID(lws.Name, lwsGVK, string(lws.UID)).
				Label(disaggregatedsetv1.SetNameLabelKey, ds.Name).
				Replicas(1).
				Obj()
			behavioral.MustCreateWithRetry(ctx, k8sClient, sts)

			slicePods = append(slicePods, testingpod.MakePod(lwsName+"-0", ns.Name).
				OwnerReferenceWithUID(sts.Name, stsGVK, string(sts.UID)).
				Label(disaggregatedsetv1.SetNameLabelKey, ds.Name).
				Label(disaggregatedsetv1.SliceLabelKey, fmt.Sprint(slice)).
				Label(disaggregatedsetv1.RoleLabelKey, role).
				Label(disaggregatedsetv1.RevisionLabelKey, "rev").
				SuspendedByParent(disaggregatedset.FrameworkName).
				PodGroupServingAnnotation().
				KueueSchedulingGate().
				KueueFinalizer())
			sliceKeys = append(sliceKeys, types.NamespacedName{
				Name:      disaggregatedset.GetWorkloadName(ds.UID, ds.Name, slice),
				Namespace: ns.Name,
			})
		}
		behavioral.ExpectWorkloadsToHaveQuotaReservationByKey(ctx, k8sClient, cq.Name, sliceKeys...)

		createdDS = &disaggregatedsetv1.DisaggregatedSet{}
		createdPod = &corev1.Pod{}
		createdWl = &kueue.Workload{}
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, fl, true)
	})

	ginkgo.It("should delete the DisaggregatedSet only after the Workloads of all slices are deactivated by Kueue", func() {
		pods := []*corev1.Pod{slicePods[0].Clone().Obj(), slicePods[1].Clone().Obj()}

		ginkgo.By("deactivating the Workload of the first slice, as Kueue does when the requeuing limit is exceeded", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKeys[0], createdWl)).To(gomega.Succeed())
				workload.SetDeactivationTarget(createdWl, kueue.WorkloadRequeuingLimitExceeded, "exceeding the maximum number of re-queuing retries")
				g.Expect(k8sClient.Status().Update(ctx, createdWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKeys[0], createdWl)).To(gomega.Succeed())
				g.Expect(workload.IsEvictedDueToDeactivationByKueue(createdWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("creating the Pod of the first slice, as the StatefulSet controller does", func() {
			behavioral.MustCreate(ctx, k8sClient, pods[0])
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pods[0]), createdPod)).To(gomega.Succeed())
				g.Expect(utilpod.GetPodGroupName(createdPod)).To(gomega.Equal(sliceKeys[0].Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking that the Pod and the DisaggregatedSet are kept while the second slice is admitted", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pods[0]), createdPod)).To(gomega.Succeed())
				g.Expect(createdPod.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ds), createdDS)).To(gomega.Succeed())
				g.Expect(createdDS.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("deactivating the Workload of the second slice", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKeys[1], createdWl)).To(gomega.Succeed())
				workload.SetDeactivationTarget(createdWl, kueue.WorkloadRequeuingLimitExceeded, "exceeding the maximum number of re-queuing retries")
				g.Expect(k8sClient.Status().Update(ctx, createdWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKeys[1], createdWl)).To(gomega.Succeed())
				g.Expect(workload.IsEvictedDueToDeactivationByKueue(createdWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("creating the Pod of the second slice, as the StatefulSet controller does", func() {
			behavioral.MustCreate(ctx, k8sClient, pods[1])
		})

		ginkgo.By("checking that the DisaggregatedSet is deleted", func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ds, false)
		})
	})

	ginkgo.It("should keep the DisaggregatedSet while the Workload of a slice is finished out of sync", func() {
		pods := []*corev1.Pod{slicePods[0].Clone().Obj(), slicePods[1].Clone().Finalizer(holdFinalizer).Obj()}

		ginkgo.By("running the Pod of the second slice on a node", func() {
			behavioral.MustCreate(ctx, k8sClient, pods[1])
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pods[1]), createdPod)).To(gomega.Succeed())
				g.Expect(utilpod.HasGate(createdPod, podconstants.SchedulingGateName)).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioralintegration.BindPodWithNode(ctx, k8sClient, "node", pods[1])
		})

		ginkgo.By("finishing the Workload of the second slice as out of sync, as the pod-group reconciler does", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKeys[1], createdWl)).To(gomega.Succeed())
				g.Expect(workload.Finish(ctx, k8sClient, createdWl, kueue.WorkloadFinishedReasonOutOfSync,
					"The prebuilt workload is out of sync with its user job", behavioral.RealClock)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking that the Workload stays finished while its Pod terminates", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pods[1]), createdPod)).To(gomega.Succeed())
				g.Expect(createdPod.DeletionTimestamp.IsZero()).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("deactivating the Workload of the first slice, as Kueue does when the requeuing limit is exceeded", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKeys[0], createdWl)).To(gomega.Succeed())
				workload.SetDeactivationTarget(createdWl, kueue.WorkloadRequeuingLimitExceeded, "exceeding the maximum number of re-queuing retries")
				g.Expect(k8sClient.Status().Update(ctx, createdWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKeys[0], createdWl)).To(gomega.Succeed())
				g.Expect(workload.IsEvictedDueToDeactivationByKueue(createdWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("creating the Pod of the first slice, as the StatefulSet controller does", func() {
			behavioral.MustCreate(ctx, k8sClient, pods[0])
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pods[0]), createdPod)).To(gomega.Succeed())
				g.Expect(utilpod.GetPodGroupName(createdPod)).To(gomega.Equal(sliceKeys[0].Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking that the DisaggregatedSet is kept while the Workload of the second slice is finished", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, sliceKeys[1], createdWl)).To(gomega.Succeed())
				g.Expect(workload.IsFinished(createdWl)).To(gomega.BeTrue())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ds), createdDS)).To(gomega.Succeed())
				g.Expect(createdDS.DeletionTimestamp.IsZero()).To(gomega.BeTrue())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("letting the Pod of the second slice terminate", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pods[1]), createdPod)).To(gomega.Succeed())
				createdPod.Finalizers = nil
				g.Expect(k8sClient.Update(ctx, createdPod)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
