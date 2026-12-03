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

package baseline

import (
	"fmt"
	"slices"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	statefulsetcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/statefulset"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

var _ = ginkgo.Describe("TopologyAwareScheduling for StatefulSet", ginkgo.Label(e2e.Shard1, "area:tas", "feature:statefulset"), func() {
	var (
		ns           *corev1.Namespace
		topology     *kueue.Topology
		tasFlavor    *kueue.ResourceFlavor
		localQueue   *kueue.LocalQueue
		clusterQueue *kueue.ClusterQueue
	)

	ginkgo.BeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "e2e-tas-sts-")

		topology = utiltestingapi.MakeDefaultThreeLevelTopology("datacenter")
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel(tasNodeGroupLabel, instanceType).
			TopologyName(topology.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(extraResource, "8").Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("test-queue", ns.Name).ClusterQueue("cluster-queue").Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		behavioral.ExpectAllPodsInNamespaceDeleted(ctx, k8sClient, ns)
	})

	ginkgo.When("Creating a StatefulSet", func() {
		ginkgo.It("Should place pods based on the ranks-ordering", func() {
			ginkgo.By("Creating a StatefulSet")

			const replicas = 3
			sts := statefulset.MakeStatefulSet("sts", ns.Name).
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				RequestAndLimit(extraResource, "1").
				Replicas(replicas).
				Queue(localQueue.Name).
				PodTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
				TerminationGracePeriod(1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, sts)

			ginkgo.By("Waiting for replicas to be ready", func() {
				createdStatefulSet := &appsv1.StatefulSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdStatefulSet)).To(gomega.Succeed())
					g.Expect(createdStatefulSet.Status.ReadyReplicas).To(gomega.Equal(int32(replicas)))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			pods := &corev1.PodList{}
			ginkgo.By("ensure all pods are scheduled", func() {
				listOpts := &client.ListOptions{
					FieldSelector: fields.OneTermNotEqualSelector("spec.nodeName", ""),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), listOpts)).To(gomega.Succeed())
					g.Expect(pods.Items).Should(gomega.HaveLen(replicas))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the assignment of pods are as expected with rank-based ordering", func() {
				gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				gotAssignment := make(map[string]string, replicas)
				for _, pod := range pods.Items {
					index := pod.Labels[appsv1.PodIndexLabel]
					gotAssignment[index] = pod.Spec.NodeName
				}
				wantAssignment := map[string]string{
					"0": "kind-worker",
					"1": "kind-worker2",
					"2": "kind-worker3",
				}
				gomega.Expect(wantAssignment).Should(gomega.BeComparableTo(gotAssignment))
			})

			ginkgo.By("verify each pod carries WorkloadAnnotation, used by the WAS Simulator to map pods to their owning Workload", func() {
				workloadName := statefulsetcontroller.GetWorkloadName(sts.UID, sts.Name)
				gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				for _, pod := range pods.Items {
					gomega.Expect(pod.Annotations).Should(gomega.HaveKeyWithValue(kueue.WorkloadAnnotation, workloadName))
				}
			})
		})
	})

	ginkgo.When("A StatefulSet waits for the Pods of a deactivated StatefulSet to leave", func() {
		var occupant *appsv1.StatefulSet

		// releaseOccupant force-deletes the occupant's Pods, which then leave at once.
		releaseOccupant := func() {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				pods := &corev1.PodList{}
				g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), client.MatchingLabels(occupant.Spec.Selector.MatchLabels))).To(gomega.Succeed())
				for i := range pods.Items {
					g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &pods.Items[i], client.GracePeriodSeconds(0)))).To(gomega.Succeed())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		// This runs before the namespace is deleted, also when the spec fails midway.
		ginkgo.AfterEach(func() {
			if occupant != nil {
				releaseOccupant()
				occupant = nil
			}
		})

		ginkgo.It("Should admit a StatefulSet that fits elsewhere in the meantime", func() {
			// The occupant's Pods keep initializing, and ignore SIGTERM for longer than
			// the spec waits for anything, so they leave only when the spec deletes them.
			const shutdownDelay = 5 * time.Minute
			makeStatefulSet := func(name string, replicas int32, topologyAnnotation, value string) *appsv1.StatefulSet {
				sts := statefulset.MakeStatefulSet(name, ns.Name).
					Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
					RequestAndLimit(extraResource, "1").
					Replicas(replicas).
					Queue(localQueue.Name).
					PodTemplateSpecAnnotation(topologyAnnotation, value).
					TerminationGracePeriod(1).
					Obj()
				// The occupant's Pods never become ready, so create them all at once.
				sts.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
				return sts
			}
			workloadKey := func(sts *appsv1.StatefulSet) client.ObjectKey {
				return client.ObjectKey{Namespace: sts.Namespace, Name: statefulsetcontroller.GetWorkloadName(sts.UID, sts.Name)}
			}
			listPods := func(g gomega.Gomega, sts *appsv1.StatefulSet) []corev1.Pod {
				pods := &corev1.PodList{}
				g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), client.MatchingLabels(sts.Spec.Selector.MatchLabels))).To(gomega.Succeed())
				return pods.Items
			}
			expectReadyReplicas := func(sts *appsv1.StatefulSet, replicas int32, timeout time.Duration) {
				ginkgo.GinkgoHelper()
				gomega.Eventually(func(g gomega.Gomega) {
					created := &appsv1.StatefulSet{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), created)).To(gomega.Succeed())
					g.Expect(created.Status.ReadyReplicas).To(gomega.Equal(replicas))
				}, timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			ginkgo.By("creating an occupant that holds a rack while its Pods initialize")
			occupant = makeStatefulSet("occupant", 2, kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultRackTopologyLevel)
			occupant.Spec.Template.Spec.InitContainers = []corev1.Container{{
				Name:  "init",
				Image: e2e.GetAgnHostImage(),
				Args:  append(slices.Clone(e2e.BehaviorWaitForDeletion), fmt.Sprintf("--delay-shutdown=%d", int(shutdownDelay.Seconds()))),
			}}
			occupant.Spec.Template.Spec.TerminationGracePeriodSeconds = new(int64((2 * shutdownDelay).Seconds()))
			behavioral.MustCreate(ctx, k8sClient, occupant)
			gomega.Eventually(func(g gomega.Gomega) {
				pods := listPods(g, occupant)
				g.Expect(pods).To(gomega.HaveLen(2))
				for _, pod := range pods {
					g.Expect(pod.Status.InitContainerStatuses).NotTo(gomega.BeEmpty())
					g.Expect(pod.Status.InitContainerStatuses[0].State.Running).NotTo(gomega.BeNil())
				}
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("filling all nodes of the other racks but one")
			filler := makeStatefulSet("filler", 5, kueue.PodSetUnconstrainedTopologyAnnotation, "true")
			behavioral.MustCreate(ctx, k8sClient, filler)
			expectReadyReplicas(filler, 5, behavioral.LongTimeout)

			ginkgo.By("creating a StatefulSet that needs a whole rack")
			waiting := makeStatefulSet("waiting", 2, kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultRackTopologyLevel)
			behavioral.MustCreate(ctx, k8sClient, waiting)

			ginkgo.By("deactivating the occupant, whose Pods then keep terminating")
			behavioral.DeactivateWorkload(ctx, k8sClient, workloadKey(occupant))
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, workloadKey(waiting), wl)).To(gomega.Succeed())
				condition := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(condition).NotTo(gomega.BeNil())
				g.Expect(condition.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("admitting a StatefulSet that fits on the free node while the occupant's Pods are terminating")
			bystander := makeStatefulSet("bystander", 1, kueue.PodSetUnconstrainedTopologyAnnotation, "true")
			behavioral.MustCreate(ctx, k8sClient, bystander)
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, workloadKey(bystander), wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			occupantPods := listPods(gomega.Default, occupant)
			gomega.Expect(occupantPods).To(gomega.HaveLen(2))
			gomega.Expect(occupantPods).To(gomega.HaveEach(gomega.HaveField("DeletionTimestamp", gomega.Not(gomega.BeNil()))))

			ginkgo.By("admitting the waiting StatefulSet once the occupant's Pods leave")
			releaseOccupant()
			expectReadyReplicas(waiting, 2, behavioral.LongTimeout)
			expectReadyReplicas(bystander, 1, behavioral.Timeout)
		})
	})
})
