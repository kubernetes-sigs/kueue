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

package statefulset

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobs/statefulset"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjobspod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	testingstatefulset "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("StatefulSet controller", ginkgo.Label("job:statefulset", "area:jobs"), func() {
	var (
		ns                *corev1.Namespace
		fl                *kueue.ResourceFlavor
		cq                *kueue.ClusterQueue
		lq                *kueue.LocalQueue
		managementOptions []jobframework.Option
		namespace         *utiltesting.NamespaceWrapper
	)

	ginkgo.BeforeEach(func() {
		managementOptions = nil
		namespace = utiltesting.MakeNamespaceWrapper("").GenerateName("sts-")
	})

	ginkgo.JustBeforeEach(func() {
		ns = behavioral.CreateNamespaceFromObjectWithLog(ctx, k8sClient, namespace.Obj())
		opts := []jobframework.Option{
			jobframework.WithKubeServerVersion(serverVersionFetcher),
			jobframework.WithEnabledFrameworks([]string{"statefulset", "pod"}),
			jobframework.WithLabelKeysToCopy(sets.New("toCopyKey")),
			jobframework.WithAnnotationsToCopy(sets.New("toCopyAnnotation")),
		}
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(append(opts, managementOptions...)...))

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

	ginkgo.It("Should leave an unqueued StatefulSet and its Pods unmanaged when management without queue names is disabled", func() {
		sts := testingstatefulset.MakeStatefulSet("unqueued-sts", ns.Name).Replicas(1).Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		before := behavioral.SuccessfulReconciles("statefulset")
		pod := testingjobspod.MakePod("unqueued-sts-0", ns.Name).
			OwnerReferenceWithUID(sts.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(sts.UID)).Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		ginkgo.By("Waiting for the Pod watch to complete reconciliation despite the StatefulSet event filter")
		behavioral.ExpectSuccessfulReconcile("statefulset", before)

		gomega.Consistently(func(g gomega.Gomega) {
			var workloads kueue.WorkloadList
			g.Expect(k8sClient.List(ctx, &workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).Should(gomega.BeEmpty())
			var gotPod corev1.Pod
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Labels).ShouldNot(gomega.HaveKey(kueueconstants.ManagedByKueueLabelKey))
			g.Expect(gotPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
		}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should keep a ready StatefulSet without a queue-name updatable after the default LocalQueue is created", func() {
		sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		ginkgo.By("Marking the StatefulSet as ready")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
			sts.Status.Replicas = 1
			sts.Status.ReadyReplicas = 1
			g.Expect(k8sClient.Status().Update(ctx, sts)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Creating the default LocalQueue")
		behavioral.MustCreate(ctx, k8sClient, utiltestingapi.MakeLocalQueue("default", ns.Name).ClusterQueue(cq.Name).Obj())

		ginkgo.By("Waiting for the webhook to see the default LocalQueue")
		gomega.Eventually(func(g gomega.Gomega) {
			probe := testingstatefulset.MakeStatefulSet("sts-probe", ns.Name).Obj()
			g.Expect(k8sClient.Create(ctx, probe, client.DryRunAll)).To(gomega.Succeed())
			g.Expect(probe.Labels).To(gomega.HaveKeyWithValue(controllerconstants.QueueLabel, "default"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Updating the StatefulSet without the queue-name label")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
			metav1.SetMetaDataAnnotation(&sts.ObjectMeta, "example.com/touched", "true")
			g.Expect(k8sClient.Update(ctx, sts)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(sts.Labels).NotTo(gomega.HaveKey(controllerconstants.QueueLabel))
	})

	ginkgo.Context("When managing jobs without queue names in selected namespaces", func() {
		ginkgo.BeforeEach(func() {
			managementOptions = []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.SelectorFromSet(labels.Set{"managed": "true"})),
			}
		})

		ginkgo.It("Should leave unqueued StatefulSets and their Pods unmanaged outside selected namespaces", func() {
			sts := testingstatefulset.MakeStatefulSet("unqueued-sts", ns.Name).Replicas(1).Obj()
			behavioral.MustCreate(ctx, k8sClient, sts)

			before := behavioral.SuccessfulReconciles("statefulset")
			pod := testingjobspod.MakePod("unqueued-sts-0", ns.Name).
				OwnerReferenceWithUID(sts.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(sts.UID)).Obj()
			behavioral.MustCreate(ctx, k8sClient, pod)
			behavioral.ExpectSuccessfulReconcile("statefulset", before)

			gomega.Consistently(func(g gomega.Gomega) {
				var workloads kueue.WorkloadList
				g.Expect(k8sClient.List(ctx, &workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
				g.Expect(workloads.Items).Should(gomega.BeEmpty())
				var gotPod corev1.Pod
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &gotPod)).Should(gomega.Succeed())
				g.Expect(gotPod.Labels).ShouldNot(gomega.HaveKey(kueueconstants.ManagedByKueueLabelKey))
				g.Expect(gotPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.Context("In a selected namespace", func() {
			ginkgo.BeforeEach(func() {
				namespace.Label("managed", "true")
			})

			ginkgo.It("Should create a Workload for an unqueued StatefulSet", func() {
				sts := testingstatefulset.MakeStatefulSet("unqueued-sts", ns.Name).Replicas(1).Obj()
				behavioral.MustCreate(ctx, k8sClient, sts)

				gomega.Eventually(func(g gomega.Gomega) {
					var wl kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{
						Namespace: ns.Name, Name: statefulset.GetWorkloadName(sts.UID, sts.Name),
					}, &wl)).Should(gomega.Succeed())
					behavioral.MustHaveOwnerReference(g, wl.OwnerReferences, sts, k8sClient.Scheme())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.It("Should create a Workload for a queued StatefulSet", func() {
				sts := testingstatefulset.MakeStatefulSet("queued-sts", ns.Name).Queue(lq.Name).Replicas(1).Obj()
				behavioral.MustCreate(ctx, k8sClient, sts)

				gomega.Eventually(func(g gomega.Gomega) {
					var wl kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{
						Namespace: ns.Name, Name: statefulset.GetWorkloadName(sts.UID, sts.Name),
					}, &wl)).Should(gomega.Succeed())
					g.Expect(wl.Spec.QueueName).Should(gomega.Equal(kueue.LocalQueueName(lq.Name)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.It("Should keep the Workload and reject a resize of a queued StatefulSet after the namespace stops matching", func() {
				sts := testingstatefulset.MakeStatefulSet("queued-sts", ns.Name).Queue(lq.Name).Replicas(1).Obj()
				behavioral.MustCreate(ctx, k8sClient, sts)
				wlKey := client.ObjectKey{Namespace: ns.Name, Name: statefulset.GetWorkloadName(sts.UID, sts.Name)}

				ginkgo.By("Waiting for the Workload", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, &kueue.Workload{})).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Removing the label that the selector matches from the namespace", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ns), ns)).Should(gomega.Succeed())
						delete(ns.Labels, "managed")
						g.Expect(k8sClient.Update(ctx, ns)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Waiting for the webhook to see the namespace change", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						probe := testingstatefulset.MakeStatefulSet("sts-probe", ns.Name).Queue(lq.Name).Obj()
						g.Expect(k8sClient.Create(ctx, probe, client.DryRunAll)).Should(gomega.Succeed())
						g.Expect(probe.Spec.Template.Annotations).ShouldNot(gomega.HaveKey(constants.SuspendedByParentAnnotation))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Scaling the StatefulSet up is rejected", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).Should(gomega.Succeed())
						sts.Spec.Replicas = new(int32(2))
						g.Expect(k8sClient.Update(ctx, sts)).Should(integration.BeForbiddenErrorWithMessage("spec.replicas"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Checking that the Workload is kept", func() {
					gomega.Expect(k8sClient.Get(ctx, wlKey, &kueue.Workload{})).Should(gomega.Succeed())
				})
			})
		})

		ginkgo.It("Should leave queued StatefulSets and their Pods unmanaged outside selected namespaces", func() {
			sts := testingstatefulset.MakeStatefulSet("queued-sts", ns.Name).Queue(lq.Name).Replicas(1).Obj()
			behavioral.MustCreate(ctx, k8sClient, sts)
			gomega.Expect(sts.Spec.Template.Annotations).ShouldNot(gomega.HaveKey(constants.SuspendedByParentAnnotation))

			before := behavioral.SuccessfulReconciles("statefulset")
			pod := testingjobspod.MakePod("queued-sts-0", ns.Name).
				OwnerReferenceWithUID(sts.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(sts.UID)).Obj()
			behavioral.MustCreate(ctx, k8sClient, pod)
			behavioral.ExpectSuccessfulReconcile("statefulset", before)

			gomega.Consistently(func(g gomega.Gomega) {
				var workloads kueue.WorkloadList
				g.Expect(k8sClient.List(ctx, &workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
				g.Expect(workloads.Items).Should(gomega.BeEmpty())
				var gotPod corev1.Pod
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &gotPod)).Should(gomega.Succeed())
				g.Expect(gotPod.Labels).ShouldNot(gomega.HaveKey(kueueconstants.ManagedByKueueLabelKey))
				g.Expect(gotPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should create distinct workloads for StatefulSets with generateName", func() {
		ginkgo.By("Creating two StatefulSets with the same generateName prefix")
		sts1 := testingstatefulset.MakeStatefulSet("", ns.Name).
			GenerateName("test-sts-").
			Queue("lq").
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts1)

		sts2 := testingstatefulset.MakeStatefulSet("", ns.Name).
			GenerateName("test-sts-").
			Queue("lq").
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts2)

		ginkgo.By("Reading back both StatefulSets to get server-assigned names and UIDs")
		createdSTS1 := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts1), createdSTS1)).Should(gomega.Succeed())
			g.Expect(createdSTS1.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		createdSTS2 := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts2), createdSTS2)).Should(gomega.Succeed())
			g.Expect(createdSTS2.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying each StatefulSet gets its own workload with UID-based name")
		wlName1 := statefulset.GetWorkloadName(createdSTS1.UID, createdSTS1.Name)
		wlName2 := statefulset.GetWorkloadName(createdSTS2.UID, createdSTS2.Name)
		gomega.Expect(wlName1).NotTo(gomega.Equal(wlName2))

		wl1 := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wlName1, Namespace: ns.Name}, wl1)).Should(gomega.Succeed())
			behavioral.MustHaveOwnerReference(g, wl1.OwnerReferences, createdSTS1, k8sClient.Scheme())
			g.Expect(wl1.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("lq")))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		wl2 := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wlName2, Namespace: ns.Name}, wl2)).Should(gomega.Succeed())
			behavioral.MustHaveOwnerReference(g, wl2.OwnerReferences, createdSTS2, k8sClient.Scheme())
			g.Expect(wl2.Spec.QueueName).To(gomega.Equal(kueue.LocalQueueName("lq")))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should create the Workload once the class is created, after the retries back off", framework.SlowSpec, ginkgo.Label("feature:jobswatchworkloadpriorityclasses"), func() {
		sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).Queue(lq.Name).Replicas(1).WorkloadPriorityClass("missing-wpc").Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		ginkgo.By("waiting until the next retry is further away than the timeout", func() {
			behavioral.ExpectNextRetryAfterTimeout(fwk.ObservedLogs, ns.Name, sts.Name, "missing-wpc")
		})

		ginkgo.By("checking the workload appears once the class is created", func() {
			wpc := utiltestingapi.MakeWorkloadPriorityClass("missing-wpc").PriorityValue(1000).Obj()
			behavioral.MustCreate(ctx, k8sClient, wpc)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wpc, true)
			})
			behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, wpc.Name, wpc.Value, types.NamespacedName{Name: statefulset.GetWorkloadName(sts.UID, sts.Name), Namespace: ns.Name})
		})
	})

	// TODO(#17936): Remove this test when DisableStatefulSetWorkloadNameFallback is GAed and legacy fallback is removed.
	ginkgo.It("Should find and use a pre-existing legacy workload instead of creating a new one when fallback is enabled", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DisableStatefulSetWorkloadNameFallback, false)

		ginkgo.By("Pre-creating a workload with the legacy name (no UID in name)")
		legacyName := statefulset.GetWorkloadName("", "test-sts")
		legacyWl := utiltestingapi.MakeWorkload(legacyName, ns.Name).
			Queue("lq").
			Annotation(constants.IsGroupWorkloadAnnotationKey, constants.IsGroupWorkloadAnnotationValue).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, legacyWl)

		ginkgo.By("Creating the StatefulSet that should match the legacy workload")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying exactly one workload exists in the namespace: the legacy one, owned by the STS")
		gomega.Eventually(func(g gomega.Gomega) {
			var workloads kueue.WorkloadList
			g.Expect(k8sClient.List(ctx, &workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).To(gomega.HaveLen(1))
			g.Expect(workloads.Items[0].Name).To(gomega.Equal(legacyName))
			behavioral.MustHaveOwnerReference(g, workloads.Items[0].OwnerReferences, createdSTS, k8sClient.Scheme())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should create a new UID-named workload and ignore legacy workload when fallback is disabled (default)", func() {
		ginkgo.By("Pre-creating a workload with the legacy name (no UID in name)")
		legacyName := statefulset.GetWorkloadName("", "test-sts")
		legacyWl := utiltestingapi.MakeWorkload(legacyName, ns.Name).
			Queue("lq").
			Annotation(constants.IsGroupWorkloadAnnotationKey, constants.IsGroupWorkloadAnnotationValue).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, legacyWl)

		ginkgo.By("Creating the StatefulSet")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		expectedWlName := statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name)
		ginkgo.By("Verifying both workloads exist and only the UID-named one is owned by STS")
		gomega.Eventually(func(g gomega.Gomega) {
			var workloads kueue.WorkloadList
			g.Expect(k8sClient.List(ctx, &workloads, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(workloads.Items).To(gomega.HaveLen(2))
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: expectedWlName, Namespace: ns.Name}, wl)).Should(gomega.Succeed())
			behavioral.MustHaveOwnerReference(g, wl.OwnerReferences, createdSTS, k8sClient.Scheme())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should update the Workload priority when the StatefulSet priority class changes", func() {
		ginkgo.By("Creating a low priority WorkloadPriorityClass")
		lowPriority := utiltestingapi.MakeWorkloadPriorityClass("low-" + ns.Name).PriorityValue(10).Obj()
		behavioral.MustCreate(ctx, k8sClient, lowPriority)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lowPriority, true)
		})

		ginkgo.By("Creating a high priority WorkloadPriorityClass")
		highPriority := utiltestingapi.MakeWorkloadPriorityClass("high-" + ns.Name).PriorityValue(100).Obj()
		behavioral.MustCreate(ctx, k8sClient, highPriority)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, highPriority, true)
		})

		ginkgo.By("Creating a StatefulSet with the low priority class")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue(lq.Name).
			WorkloadPriorityClass(lowPriority.Name).
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)
		ginkgo.By("Checking that the Workload was created with the low priority class")
		wlKey := types.NamespacedName{
			Name:      statefulset.GetWorkloadName(sts.UID, sts.Name),
			Namespace: ns.Name,
		}
		wl := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Spec.PriorityClassRef).ShouldNot(gomega.BeNil())
			g.Expect(wl.Spec.PriorityClassRef.Name).To(gomega.Equal(lowPriority.Name))
			g.Expect(wl.Spec.Priority).To(gomega.Equal(new(int32(10))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Updating the StatefulSet WorkloadPriorityClass label to high priority")
		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Labels[controllerconstants.WorkloadPriorityClassLabel] = highPriority.Name
			g.Expect(k8sClient.Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the existing Workload uses the new priority")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Spec.PriorityClassRef).ShouldNot(gomega.BeNil())
			g.Expect(wl.Spec.PriorityClassRef.Name).To(gomega.Equal(highPriority.Name))
			g.Expect(wl.Spec.Priority).To(gomega.Equal(new(int32(100))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should set the workload OnHold when StatefulSet scales to zero and clear it on scale-up", func() {
		ginkgo.By("Creating a StatefulSet with replicas=1")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Replicas(1).
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		ginkgo.By("Waiting for the workload to be admitted")
		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		wlName := statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name)
		wl := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wlName, Namespace: ns.Name}, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Scaling the StatefulSet to zero")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Spec.Replicas = new(int32(0))
			g.Expect(k8sClient.Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the workload has QuotaReserved=False with reason OnHold")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wlName, Namespace: ns.Name}, wl)).Should(gomega.Succeed())
			cond := findWorkloadCondition(wl, kueue.WorkloadQuotaReserved)
			g.Expect(cond).ShouldNot(gomega.BeNil())
			g.Expect(cond.Status).Should(gomega.Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).Should(gomega.Equal(kueue.WorkloadOnHold))
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Restoring OnHold if another status writer temporarily clears its reason")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wlName, Namespace: ns.Name}, wl)).Should(gomega.Succeed())
			g.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, wl, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
				return workload.UnsetQuotaReservationWithCondition(
					wl, kueue.WorkloadQuotaReservedReasonPendingEvaluation,
					"Eviction cleanup completed before scale-to-zero hold", behavioral.RealClock.Now(),
				), nil
			})).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wlName, Namespace: ns.Name}, wl)).Should(gomega.Succeed())
			cond := findWorkloadCondition(wl, kueue.WorkloadQuotaReserved)
			g.Expect(cond).ShouldNot(gomega.BeNil())
			g.Expect(cond.Status).Should(gomega.Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).Should(gomega.Equal(kueue.WorkloadOnHold))
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the workload is not requeued for scheduling")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wlName, Namespace: ns.Name}, wl)).Should(gomega.Succeed())
			// The workload should remain on hold with QuotaReserved=False, reason=OnHold
			cond := findWorkloadCondition(wl, kueue.WorkloadQuotaReserved)
			g.Expect(cond).ShouldNot(gomega.BeNil())
			g.Expect(cond.Status).Should(gomega.Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).Should(gomega.Equal(kueue.WorkloadOnHold))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("Scaling the StatefulSet back up to 1")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Spec.Replicas = new(int32(1))
			g.Expect(k8sClient.Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the OnHold condition is cleared")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wlName, Namespace: ns.Name}, wl)).Should(gomega.Succeed())
			cond := findWorkloadCondition(wl, kueue.WorkloadQuotaReserved)
			// The workload should no longer have QuotaReserved=False with reason OnHold
			if cond != nil && cond.Status == metav1.ConditionFalse {
				g.Expect(cond.Reason).ShouldNot(gomega.Equal(kueue.WorkloadOnHold))
			}
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the workload is re-admitted")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: wlName, Namespace: ns.Name}, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
			behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, client.ObjectKeyFromObject(wl))
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should retain quota for an active Pod during scale-to-zero and release it after the Pod finishes", func() {
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").Replicas(1).Request(corev1.ResourceCPU, "100m").Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		wlKey := types.NamespacedName{
			Name: statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name), Namespace: ns.Name,
		}
		wl := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		pod := testingjobspod.MakePod("test-sts-0", ns.Name).
			OwnerReferenceWithUID(createdSTS.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(createdSTS.UID)).
			Queue("lq").
			PrebuiltWorkloadAnnotation(wlKey.Name).
			GroupNameLabel(wlKey.Name).GroupTotalCount("1").Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)
		gotPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Annotations).ShouldNot(gomega.HaveKey(constants.SuspendedByParentAnnotation))
			gotPod.Status.Phase = corev1.PodRunning
			g.Expect(k8sClient.Status().Update(ctx, gotPod)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Scaling to zero while the Pod remains Running")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Spec.Replicas = new(int32(0))
			g.Expect(k8sClient.Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("Finishing the Pod and checking that quota converges to OnHold")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Annotations).ShouldNot(gomega.HaveKey(constants.SuspendedByParentAnnotation))
			gotPod.Status.Phase = corev1.PodSucceeded
			g.Expect(k8sClient.Status().Update(ctx, gotPod)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).Should(gomega.BeNil())
			cond := findWorkloadCondition(wl, kueue.WorkloadQuotaReserved)
			g.Expect(cond).ShouldNot(gomega.BeNil())
			g.Expect(cond.Status).Should(gomega.Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).Should(gomega.Equal(kueue.WorkloadOnHold))
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should release quota after a deleting Pod's activity deadline without another Pod event", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.FastQuotaReleaseInPodIntegration, false)
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").Replicas(1).Request(corev1.ResourceCPU, "100m").Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		wlKey := types.NamespacedName{
			Name: statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name), Namespace: ns.Name,
		}
		wl := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		pod := testingjobspod.MakePod("test-sts-0", ns.Name).
			OwnerReferenceWithUID(createdSTS.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(createdSTS.UID)).
			NodeName("test-node").
			Queue("lq").
			PrebuiltWorkloadAnnotation(wlKey.Name).
			GroupNameLabel(wlKey.Name).GroupTotalCount("1").Obj()
		pod.Finalizers = []string{"test.kueue.io/hold-pod"}
		behavioral.MustCreate(ctx, k8sClient, pod)
		defer func() {
			gomega.Eventually(func(g gomega.Gomega) {
				gotPod := &corev1.Pod{}
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)
				if apierrors.IsNotFound(err) {
					return
				}
				g.Expect(err).Should(gomega.Succeed())
				gotPod.Finalizers = nil
				g.Expect(k8sClient.Update(ctx, gotPod)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}()
		gotPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			gotPod.Status.Phase = corev1.PodRunning
			g.Expect(k8sClient.Status().Update(ctx, gotPod)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
		gomega.Expect(gotPod.Status.Phase).Should(gomega.Equal(corev1.PodRunning))
		gomega.Expect(gotPod.DeletionTimestamp).Should(gomega.BeNil())

		gomega.Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(10))).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.DeletionTimestamp).ShouldNot(gomega.BeNil())
			g.Expect(gotPod.DeletionGracePeriodSeconds).ShouldNot(gomega.BeNil())
			g.Expect(*gotPod.DeletionGracePeriodSeconds).Should(gomega.Equal(int64(10)))
			g.Expect(gotPod.Status.Phase).Should(gomega.Equal(corev1.PodRunning))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Spec.Replicas = new(int32(0))
			g.Expect(k8sClient.Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).Should(gomega.BeNil())
			cond := findWorkloadCondition(wl, kueue.WorkloadQuotaReserved)
			g.Expect(cond).ShouldNot(gomega.BeNil())
			g.Expect(cond.Status).Should(gomega.Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).Should(gomega.Equal(kueue.WorkloadOnHold))
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
		gomega.Expect(gotPod.Status.Phase).Should(gomega.Equal(corev1.PodRunning))
	})

	ginkgo.It("Should keep Kueue scheduling gates on a pending Workload's Pods when a rollout starts", func() {
		ginkgo.By("Creating a StatefulSet that does not fit the ClusterQueue")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Replicas(1).
			Request(corev1.ResourceCPU, "10").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		workloadName := statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name)
		behavioral.ExpectWorkloadsToBePendingByKeys(ctx, k8sClient, types.NamespacedName{Name: workloadName, Namespace: ns.Name})

		ginkgo.By("Creating the Pod a real StatefulSet controller would create")
		pod := testingjobspod.MakePod("test-sts-0", ns.Name).
			OwnerReferenceWithUID(createdSTS.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(createdSTS.UID)).
			Annotation(constants.SuspendedByParentAnnotation, statefulset.FrameworkName).
			Label(appsv1.ControllerRevisionHashLabelKey, "revision-1").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		ginkgo.By("Waiting for the Pod to join the Workload's pod group")
		gotPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(utilpod.GetPodGroupName(gotPod)).Should(gomega.Equal(workloadName))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Starting a rollout that leaves the Pod at the current revision")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Status.CurrentRevision = "revision-1"
			createdSTS.Status.UpdateRevision = "revision-2"
			g.Expect(k8sClient.Status().Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the Pod retains both scheduling gates")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Spec.SchedulingGates).Should(gomega.ConsistOf(
				corev1.PodSchedulingGate{Name: constants.SchedulingGateName},
				corev1.PodSchedulingGate{Name: kueue.TopologySchedulingGate},
			))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should ungate a Pod created at the current revision during a rollout once the Workload is admitted", func() {
		ginkgo.By("Creating a StatefulSet that does not fit the ClusterQueue, with a rollout in progress")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Replicas(1).
			Request(corev1.ResourceCPU, "10").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Status.CurrentRevision = "revision-1"
			createdSTS.Status.UpdateRevision = "revision-2"
			g.Expect(k8sClient.Status().Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		workloadName := statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name)
		wlKey := types.NamespacedName{Name: workloadName, Namespace: ns.Name}
		behavioral.ExpectWorkloadsToBePendingByKeys(ctx, k8sClient, wlKey)

		ginkgo.By("Creating the current-revision Pod a real StatefulSet controller would create")
		pod := testingjobspod.MakePod("test-sts-0", ns.Name).
			OwnerReferenceWithUID(createdSTS.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(createdSTS.UID)).
			Annotation(constants.SuspendedByParentAnnotation, statefulset.FrameworkName).
			Label(appsv1.ControllerRevisionHashLabelKey, "revision-1").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		ginkgo.By("Waiting for the gated Pod to join the Workload's pod group")
		gotPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(utilpod.GetPodGroupName(gotPod)).Should(gomega.Equal(workloadName))
			g.Expect(gotPod.Spec.SchedulingGates).Should(gomega.ContainElement(
				corev1.PodSchedulingGate{Name: constants.SchedulingGateName},
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Raising the ClusterQueue quota so that the Workload fits")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).Should(gomega.Succeed())
			cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("20")
			g.Expect(k8sClient.Update(ctx, cq)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)

		ginkgo.By("Verifying the Pod is ungated by the Workload admission")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Spec.SchedulingGates).Should(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should keep Kueue scheduling gates on an update-revision Pod during a rollout", func() {
		ginkgo.By("Creating a StatefulSet with a rollout in progress")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Replicas(1).
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Status.CurrentRevision = "revision-1"
			createdSTS.Status.UpdateRevision = "revision-2"
			g.Expect(k8sClient.Status().Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		workloadName := statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name)
		pod := testingjobspod.MakePod("test-sts-0", ns.Name).
			Queue("lq").
			OwnerReferenceWithUID(createdSTS.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(createdSTS.UID)).
			Annotation(constants.SuspendedByParentAnnotation, statefulset.FrameworkName).
			GroupNameLabel(workloadName).
			GroupTotalCount("1").
			Label(appsv1.ControllerRevisionHashLabelKey, createdSTS.Status.UpdateRevision).
			Gate(constants.SchedulingGateName).
			Gate(kueue.TopologySchedulingGate).
			KueueFinalizer().
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		ginkgo.By("Verifying the update-revision Pod retains both scheduling gates")
		gotPod := &corev1.Pod{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Spec.SchedulingGates).Should(gomega.ConsistOf(
				corev1.PodSchedulingGate{Name: constants.SchedulingGateName},
				corev1.PodSchedulingGate{Name: kueue.TopologySchedulingGate},
			))
			g.Expect(gotPod.Finalizers).Should(gomega.ConsistOf(constants.PodFinalizer))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should sync the queue-name onto a current-revision Pod that stays gated during a rollout", func() {
		ginkgo.By("Creating a StatefulSet that does not fit the ClusterQueue, with a rollout in progress")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Replicas(1).
			Request(corev1.ResourceCPU, "10").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Status.CurrentRevision = "revision-1"
			createdSTS.Status.UpdateRevision = "revision-2"
			g.Expect(k8sClient.Status().Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		workloadName := statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name)
		pod := testingjobspod.MakePod("test-sts-0", ns.Name).
			Queue("old-lq").
			OwnerReferenceWithUID(createdSTS.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(createdSTS.UID)).
			Annotation(constants.SuspendedByParentAnnotation, statefulset.FrameworkName).
			GroupNameLabel(workloadName).
			GroupTotalCount("1").
			Label(appsv1.ControllerRevisionHashLabelKey, "revision-1").
			Gate(constants.SchedulingGateName).
			KueueFinalizer().
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		ginkgo.By("Verifying the Pod stays gated and takes the StatefulSet queue-name")
		gotPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Spec.SchedulingGates).Should(gomega.ContainElement(
				corev1.PodSchedulingGate{Name: constants.SchedulingGateName},
			))
			g.Expect(gotPod.Labels).Should(gomega.HaveKeyWithValue(controllerconstants.QueueLabel, "lq"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should resize the workload when the StatefulSet scales up from zero to a different size", func() {
		ginkgo.By("Creating a StatefulSet with replicas=3")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Replicas(3).
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Waiting for the workload to be admitted with 3 pods")
		wlName := statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name)
		wlKey := types.NamespacedName{Name: wlName, Namespace: ns.Name}
		wl := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.Equal(int32(3)))
			g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Scaling the StatefulSet to zero")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Spec.Replicas = new(int32(0))
			g.Expect(k8sClient.Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the workload is put on hold")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			cond := findWorkloadCondition(wl, kueue.WorkloadQuotaReserved)
			g.Expect(cond).ShouldNot(gomega.BeNil())
			g.Expect(cond.Reason).Should(gomega.Equal(kueue.WorkloadOnHold))
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Scaling the StatefulSet up to 5")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Spec.Replicas = new(int32(5))
			g.Expect(k8sClient.Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the workload is resized to 5 and re-admitted at that size")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.Equal(int32(5)))
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)

		ginkgo.By("Verifying the resized count is stable")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.Equal(int32(5)))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should refresh the topology request when a StatefulSet scales up from zero", ginkgo.Label("feature:tas"), func() {
		ginkgo.By("Creating a StatefulSet with the original topology request")
		sts := testingstatefulset.MakeStatefulSet("tas-sts", ns.Name).Queue(lq.Name).Replicas(2).
			Request(corev1.ResourceCPU, "1").PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)
		wl := &kueue.Workload{}
		wlKey := types.NamespacedName{Namespace: ns.Name, Name: statefulset.GetWorkloadName(sts.UID, sts.Name)}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(1))
			g.Expect(wl.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
			g.Expect(wl.Spec.PodSets[0].TopologyRequest).To(gomega.Equal(&kueue.PodSetTopologyRequest{
				Required: new(utiltesting.DefaultBlockTopologyLevel), PodIndexLabel: new(appsv1.PodIndexLabel),
			}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		originalUID := wl.UID

		ginkgo.By("Scaling to zero and waiting for OnHold")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
			sts.Spec.Replicas = new(int32(0))
			g.Expect(k8sClient.Update(ctx, sts)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(workload.IsOnHold(wl)).To(gomega.BeTrue())
			g.Expect(wl.Status.Admission).To(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Restoring two replicas while changing the required topology to hostname")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
			sts.Spec.Replicas = new(int32(2))
			sts.Spec.Template.Annotations[kueue.PodSetRequiredTopologyAnnotation] = corev1.LabelHostname
			g.Expect(k8sClient.Update(ctx, sts)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.UID).To(gomega.Equal(originalUID))
			g.Expect(wl.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
			g.Expect(wl.Spec.PodSets[0].TopologyRequest).To(gomega.Equal(&kueue.PodSetTopologyRequest{
				Required: new(corev1.LabelHostname), PodIndexLabel: new(appsv1.PodIndexLabel),
			}))
			g.Expect(workload.IsOnHold(wl)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should refresh the topology request of a pending StatefulSet Workload without scaling", ginkgo.Label("feature:tas"), func() {
		ginkgo.By("Creating a StatefulSet with the original topology request")
		sts := testingstatefulset.MakeStatefulSet("tas-pending-sts", ns.Name).Queue(lq.Name).Replicas(2).
			Request(corev1.ResourceCPU, "1").PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		wl := &kueue.Workload{}
		wlKey := types.NamespacedName{Namespace: ns.Name, Name: statefulset.GetWorkloadName(sts.UID, sts.Name)}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(1))
			g.Expect(wl.Spec.PodSets[0].TopologyRequest).To(gomega.Equal(&kueue.PodSetTopologyRequest{
				Required: new(utiltesting.DefaultBlockTopologyLevel), PodIndexLabel: new(appsv1.PodIndexLabel),
			}))
			g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		originalUID := wl.UID

		ginkgo.By("Changing the required topology to hostname without scaling")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
			sts.Spec.Template.Annotations[kueue.PodSetRequiredTopologyAnnotation] = corev1.LabelHostname
			g.Expect(k8sClient.Update(ctx, sts)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying that the same pending Workload has the new topology request")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
			g.Expect(wl.UID).To(gomega.Equal(originalUID))
			g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(1))
			g.Expect(wl.Spec.PodSets[0].Count).To(gomega.Equal(int32(2)))
			g.Expect(wl.Spec.PodSets[0].TopologyRequest).To(gomega.Equal(&kueue.PodSetTopologyRequest{
				Required: new(corev1.LabelHostname), PodIndexLabel: new(appsv1.PodIndexLabel),
			}))
			g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should set WorkloadAnnotation on the Pod when SchedulerLibraryIntegration is enabled", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, false)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SchedulerLibraryIntegration, true)

		ginkgo.By("Creating a StatefulSet with replicas=1")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Replicas(1).
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Manually creating the Pod a real StatefulSet controller would create, before Kueue processes it")
		workloadName := statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name)
		pod := testingjobspod.MakePod("test-sts-0", ns.Name).
			OwnerReferenceWithUID(createdSTS.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(createdSTS.UID)).
			Annotation(constants.SuspendedByParentAnnotation, statefulset.FrameworkName).
			Label(appsv1.ControllerRevisionHashLabelKey, "revision-1").
			KueueFinalizer().
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		ginkgo.By("Verifying the Pod carries WorkloadAnnotation matching its Workload")
		gotPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Annotations).Should(gomega.HaveKeyWithValue(kueue.WorkloadAnnotation, workloadName))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should set WorkloadAnnotation on the Pod when both TAS and SchedulerLibraryIntegration are disabled", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TopologyAwareScheduling, false)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SchedulerLibraryIntegration, false)

		ginkgo.By("Creating a StatefulSet with replicas=1")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Replicas(1).
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Manually creating the Pod a real StatefulSet controller would create, before Kueue processes it")
		pod := testingjobspod.MakePod("test-sts-0", ns.Name).
			OwnerReferenceWithUID(createdSTS.Name, appsv1.SchemeGroupVersion.WithKind("StatefulSet"), string(createdSTS.UID)).
			Annotation(constants.SuspendedByParentAnnotation, statefulset.FrameworkName).
			Label(appsv1.ControllerRevisionHashLabelKey, "revision-1").
			KueueFinalizer().
			Obj()
		behavioral.MustCreate(ctx, k8sClient, pod)

		ginkgo.By("Verifying the Pod does not carry WorkloadAnnotation")
		gotPod := &corev1.Pod{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Annotations[constants.RoleHashAnnotation]).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), gotPod)).Should(gomega.Succeed())
			g.Expect(gotPod.Annotations).Should(gomega.HaveKey(kueue.WorkloadAnnotation))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should complete eviction for an empty PodGroup with a live StatefulSet owner", func() {
		ginkgo.By("Creating a StatefulSet whose Workload has no member Pods")
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Replicas(1).
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		wlKey := types.NamespacedName{
			Name:      statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name),
			Namespace: ns.Name,
		}
		wl := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Evicting the Workload due to PodsReadyTimeout")
		var wantRequeueState *kueue.RequeueState
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, wl, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
				workload.UpdateRequeueState(wl, 60, 60, behavioral.RealClock)
				return workload.SetEvictedCondition(
					wl,
					behavioral.RealClock.Now(),
					kueue.WorkloadEvictedByPodsReadyTimeout,
					"Exceeded the PodsReady timeout",
				), nil
			})).Should(gomega.Succeed())
			wantRequeueState = wl.Status.RequeueState.DeepCopy()
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(wantRequeueState).ShouldNot(gomega.BeNil())

		ginkgo.By("Verifying eviction completion releases quota without orphan-finishing the Workload")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).Should(gomega.BeNil())
			g.Expect(apimeta.IsStatusConditionFalse(wl.Status.Conditions, kueue.WorkloadAdmitted)).Should(gomega.BeTrue())
			g.Expect(apimeta.IsStatusConditionFalse(wl.Status.Conditions, kueue.WorkloadRequeued)).Should(gomega.BeTrue())
			g.Expect(wl.Status.RequeueState).Should(gomega.Equal(wantRequeueState))
			g.Expect(wl.Finalizers).Should(gomega.ContainElement(kueue.ResourceInUseFinalizerName))
			g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadFinished)).Should(gomega.BeFalse())
			quotaReserved := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
			g.Expect(quotaReserved).ShouldNot(gomega.BeNil())
			g.Expect(quotaReserved.Status).Should(gomega.Equal(metav1.ConditionFalse))
			behavioral.MustHaveOwnerReference(g, wl.OwnerReferences, createdSTS, k8sClient.Scheme())
		}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should propagate the wait-for-pods-ready annotation from statefulset to workload on create and update", ginkgo.Label("feature:workloadlevelwaitforpodsready"), func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadLevelWaitForPodsReady, true)

		ginkgo.By("creating a statefulset carrying the wait-for-pods-ready annotation")
		sts := testingstatefulset.MakeStatefulSet("", ns.Name).
			GenerateName("test-sts-").
			Queue("lq").
			Request(corev1.ResourceCPU, "100m").
			Annotation(controllerconstants.WaitForPodsReadyAnnotation, `{"timeoutSeconds":100}`).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		ginkgo.By("checking the Workload is created with the annotation copied from the statefulset")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: statefulset.GetWorkloadName(sts.UID, sts.Name), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Spec.WaitForPodsReady.TimeoutSeconds).Should(gomega.HaveValue(gomega.Equal(int64(100))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		createdUID := createdWorkload.UID

		ginkgo.By("updating the annotation on the statefulset to a smaller timeout")
		createdSTS := &appsv1.StatefulSet{}
		stsLookupKey := types.NamespacedName{Name: sts.Name, Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, stsLookupKey, createdSTS)).Should(gomega.Succeed())
			createdSTS.Annotations[controllerconstants.WaitForPodsReadyAnnotation] = `{"timeoutSeconds":50}`
			g.Expect(k8sClient.Update(ctx, createdSTS)).Should(gomega.Succeed())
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

	ginkgo.It("Should copy the configured labels and annotations from the StatefulSet into its Workload", func() {
		wl := createStatefulSetWithMetadataToCopyAndGetWorkload(ns.Name)

		gomega.Expect(wl.Labels).Should(gomega.HaveKeyWithValue("toCopyKey", "toCopyValue"))
		gomega.Expect(wl.Labels).ShouldNot(gomega.HaveKey("doNotCopyKey"))
		gomega.Expect(wl.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("doNotCopyAnnotation"))
	})

	ginkgo.It("Should record the LocalQueue workload creation latency", func() {
		behavioral.ExpectLocalQueuesToBeActive(ctx, k8sClient, lq)
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue("lq").
			Request(corev1.ResourceCPU, "100m").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		behavioral.ExpectLQWorkloadCreationLatencyMetric(lq, "StatefulSet", 1)
	})
})

var _ = ginkgo.Describe("StatefulSet controller with annotationKeysToCopy", ginkgo.Label("job:statefulset", "area:jobs"), func() {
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
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "sts-annotations-")
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			jobframework.WithKubeServerVersion(serverVersionFetcher),
			jobframework.WithEnabledFrameworks([]string{"statefulset", "pod"}),
			jobframework.WithLabelKeysToCopy(labelKeysToCopy),
			jobframework.WithAnnotationsToCopy(annotationsToCopy),
		))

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
		sts := testingstatefulset.MakeStatefulSet("test-sts", ns.Name).
			Queue(lq.Name).
			Request(corev1.ResourceCPU, "100m").
			Annotation("toCopyAnnotation", "toCopyValue").
			Annotation("doNotCopyAnnotation", "doNotCopyValue").
			Annotation("metricOnlyAnnotation", "metricOnlyValue").
			Annotation("kueue.x-k8s.io/reserved-annotation", "reservedValue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sts)

		createdSTS := &appsv1.StatefulSet{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		wl := &kueue.Workload{}
		wlKey := types.NamespacedName{Name: statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Expect(wl.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("doNotCopyAnnotation"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("metricOnlyAnnotation"))
		gomega.Expect(wl.Annotations).ShouldNot(gomega.HaveKey("kueue.x-k8s.io/reserved-annotation"))

		ginkgo.By("Changing the annotation on the StatefulSet")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
			createdSTS.Annotations["toCopyAnnotation"] = "changedValue"
			g.Expect(k8sClient.Update(ctx, createdSTS)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the Workload keeps the value copied at creation")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Annotations).Should(gomega.HaveKeyWithValue("toCopyAnnotation", "toCopyValue"))
		}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
	})
})

// createStatefulSetWithMetadataToCopyAndGetWorkload creates a StatefulSet carrying
// both configured and unconfigured label and annotation keys, then returns the
// Workload the StatefulSet reconciler creates for it.
func createStatefulSetWithMetadataToCopyAndGetWorkload(ns string) *kueue.Workload {
	ginkgo.GinkgoHelper()

	sts := testingstatefulset.MakeStatefulSet("test-sts", ns).
		Queue("lq").
		Request(corev1.ResourceCPU, "100m").
		Label("toCopyKey", "toCopyValue").
		Label("doNotCopyKey", "doNotCopyValue").
		Annotation("toCopyAnnotation", "toCopyValue").
		Annotation("doNotCopyAnnotation", "doNotCopyValue").
		Obj()
	behavioral.MustCreate(ctx, k8sClient, sts)

	createdSTS := &appsv1.StatefulSet{}
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdSTS)).Should(gomega.Succeed())
		g.Expect(createdSTS.UID).ShouldNot(gomega.BeEmpty())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

	wl := &kueue.Workload{}
	wlKey := types.NamespacedName{Name: statefulset.GetWorkloadName(createdSTS.UID, createdSTS.Name), Namespace: ns}
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	return wl
}

func findWorkloadCondition(wl *kueue.Workload, condType string) *metav1.Condition {
	for i := range wl.Status.Conditions {
		if wl.Status.Conditions[i].Type == condType {
			return &wl.Status.Conditions[i]
		}
	}
	return nil
}
