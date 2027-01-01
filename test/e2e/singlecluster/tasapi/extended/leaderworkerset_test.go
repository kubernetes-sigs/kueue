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
	"fmt"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobs/leaderworkerset"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	leaderworkersettesting "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

var _ = ginkgo.Describe("TopologyAwareScheduling for LeaderWorkerSet", ginkgo.Label("area:tas", "feature:leaderworkerset"), func() {
	var (
		ns           *corev1.Namespace
		topology     *kueue.Topology
		tasFlavor    *kueue.ResourceFlavor
		localQueue   *kueue.LocalQueue
		clusterQueue *kueue.ClusterQueue
	)

	ginkgo.BeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "e2e-tas-lws-")

		topology = utiltestingapi.MakeDefaultThreeLevelTopology("datacenter")
		behavioral.MustCreate(ctx, k8sClient, topology)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		})

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel(tasNodeGroupLabel, instanceType).
			TopologyName(topology.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		})

		cqBuilder := utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(extraResource, "8").Resource(corev1.ResourceCPU, "2").Obj())
		if e2e.IsDeepIntegrationEnabled() {
			cqBuilder.Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration))
		}
		clusterQueue = cqBuilder.Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("test-queue", ns.Name).ClusterQueue("cluster-queue").Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteAllLeaderWorkerSetsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectAllPodsInNamespaceDeleted(ctx, k8sClient, ns)
	})

	ginkgo.When("creating a LeaderWorkerSet", func() {
		ginkgo.It("should place pods based on the ranks-ordering", func() {
			const (
				replicas = int32(2)
				size     = int32(3)
			)

			podsTotalCount := replicas * size

			lws := leaderworkersettesting.MakeLeaderWorkerSet("lws", ns.Name).
				Replicas(replicas).
				Size(size).
				Queue(localQueue.Name).
				WorkerTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: utiltesting.DefaultBlockTopologyLevel,
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: e2e.GetAgnHostImage(),
								Args:  e2e.BehaviorWaitForDeletion,
								Resources: corev1.ResourceRequirements{
									Limits: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
									Requests: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
								},
							},
						},
					},
				}).
				TerminationGracePeriod(1).
				Obj()
			ginkgo.By("Creating a LeaderWorkerSet", func() {
				behavioral.MustCreate(ctx, k8sClient, lws)
			})

			ginkgo.By("Waiting for replicas to be ready", func() {
				createdLeaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLeaderWorkerSet)).To(gomega.Succeed())
					g.Expect(createdLeaderWorkerSet.Status.ReadyReplicas).To(gomega.Equal(replicas))
					g.Expect(createdLeaderWorkerSet.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason("Available", "AllGroupsReady"))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			pods := &corev1.PodList{}
			ginkgo.By("ensure all pods are scheduled", func() {
				listOpts := &client.ListOptions{
					FieldSelector: fields.OneTermNotEqualSelector("spec.nodeName", ""),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), listOpts)).To(gomega.Succeed())
					g.Expect(pods.Items).Should(gomega.HaveLen(int(podsTotalCount)))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the assignment of pods are as expected with rank-based ordering", func() {
				gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				gotAssignment := make(map[string]string, podsTotalCount)
				for _, pod := range pods.Items {
					index := fmt.Sprintf("%s/%s", pod.Labels[leaderworkersetv1.GroupIndexLabelKey], pod.Labels[leaderworkersetv1.WorkerIndexLabelKey])
					gotAssignment[index] = pod.Spec.NodeName
				}
				gomega.Expect(gotAssignment).Should(gomega.Or(
					gomega.BeComparableTo(map[string]string{
						"0/0": "kind-worker",
						"0/1": "kind-worker2",
						"0/2": "kind-worker3",
						"1/0": "kind-worker5",
						"1/1": "kind-worker6",
						"1/2": "kind-worker7",
					}),
					gomega.BeComparableTo(map[string]string{
						"1/0": "kind-worker",
						"1/1": "kind-worker2",
						"1/2": "kind-worker3",
						"0/0": "kind-worker5",
						"0/1": "kind-worker6",
						"0/2": "kind-worker7",
					}),
				))
			})

			ginkgo.By("verify each pod carries WorkloadAnnotation, used by the WAS Simulator to map pods to their owning Workload", func() {
				gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				for _, pod := range pods.Items {
					groupIndex := pod.Labels[leaderworkersetv1.GroupIndexLabelKey]
					workloadName := leaderworkerset.GetWorkloadName(lws.UID, lws.Name, groupIndex)
					gomega.Expect(pod.Annotations).Should(gomega.HaveKeyWithValue(kueue.WorkloadAnnotation, workloadName))
				}
			})
		})
	})

	ginkgo.When("creating a LeaderWorkerSet with Leader and Workers which doesn't have grouping annotation", func() {
		ginkgo.It("should place worker pods based on the ranks-ordering", func() {
			const (
				replicas = int32(1)
				size     = int32(5)
			)

			podsTotalCount := replicas * size

			lws := leaderworkersettesting.MakeLeaderWorkerSet("lws", ns.Name).
				Replicas(replicas).
				Size(size).
				Queue(localQueue.Name).
				WorkerTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: utiltesting.DefaultBlockTopologyLevel,
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: e2e.GetAgnHostImage(),
								Args:  e2e.BehaviorWaitForDeletion,
								Resources: corev1.ResourceRequirements{
									Limits: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
									Requests: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
								},
							},
						},
					},
				}).
				LeaderTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: utiltesting.DefaultBlockTopologyLevel,
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: e2e.GetAgnHostImage(),
								Args:  e2e.BehaviorWaitForDeletion,
								Resources: corev1.ResourceRequirements{
									Limits: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
									Requests: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
								},
							},
						},
					},
				}).
				TerminationGracePeriod(1).
				Obj()
			ginkgo.By("Creating a LeaderWorkerSet", func() {
				behavioral.MustCreate(ctx, k8sClient, lws)
			})

			ginkgo.By("verify the webhook adds pod-index-offset annotation only to Worker Pods", func() {
				createdLeaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLeaderWorkerSet)).To(gomega.Succeed())
					g.Expect(createdLeaderWorkerSet.Spec.LeaderWorkerTemplate.LeaderTemplate.ObjectMeta.Annotations).NotTo(
						gomega.HaveKey(kueue.PodIndexOffsetAnnotation),
					)
					g.Expect(createdLeaderWorkerSet.Spec.LeaderWorkerTemplate.WorkerTemplate.ObjectMeta.Annotations).To(
						gomega.HaveKeyWithValue(kueue.PodIndexOffsetAnnotation, "1"),
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Waiting for replicas to be ready", func() {
				createdLeaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLeaderWorkerSet)).To(gomega.Succeed())
					g.Expect(createdLeaderWorkerSet.Status.ReadyReplicas).To(gomega.Equal(replicas))
					g.Expect(createdLeaderWorkerSet.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason("Available", "AllGroupsReady"))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			pods := &corev1.PodList{}
			ginkgo.By("ensure all pods are scheduled", func() {
				listOpts := &client.ListOptions{
					FieldSelector: fields.OneTermNotEqualSelector("spec.nodeName", ""),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), listOpts)).To(gomega.Succeed())
					g.Expect(pods.Items).Should(gomega.HaveLen(int(podsTotalCount)))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the assignment of pods are as expected with rank-based ordering", func() {
				gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), client.MatchingLabelsSelector{
					// The rank-orders aren't guaranteed across Leader and Workers
					// since this LWS doesn't have PodSet Group annotation.
					Selector: labels.SelectorFromSet(map[string]string{
						constants.PodSetLabel: "worker",
					}),
				})).To(gomega.Succeed())
				gotAssignment := make(map[string]string, podsTotalCount)
				for _, pod := range pods.Items {
					index := fmt.Sprintf("%s/%s", pod.Labels[leaderworkersetv1.GroupIndexLabelKey], pod.Labels[leaderworkersetv1.WorkerIndexLabelKey])
					gotAssignment[index] = pod.Spec.NodeName
				}
				gomega.Expect(gotAssignment).Should(gomega.Or(
					gomega.BeComparableTo(map[string]string{
						"0/1": "kind-worker",
						"0/2": "kind-worker2",
						"0/3": "kind-worker3",
						"0/4": "kind-worker4",
					}),
					gomega.BeComparableTo(map[string]string{
						"0/1": "kind-worker5",
						"0/2": "kind-worker6",
						"0/3": "kind-worker7",
						"0/4": "kind-worker8",
					}),
				))
			})
		})
	})

	ginkgo.When("creating a LeaderWorkerSet with leader grouped with workers with the same resource requests", func() {
		ginkgo.It("should place pods based on the ranks-ordering", ginkgo.Label("feature:was-deepintegration"), func() {
			const (
				replicas = int32(1)
				size     = int32(4)
			)

			podsTotalCount := replicas * size

			lws := leaderworkersettesting.MakeLeaderWorkerSet("lws", ns.Name).
				Replicas(replicas).
				Size(size).
				Queue(localQueue.Name).
				WorkerTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: utiltesting.DefaultBlockTopologyLevel,
						kueue.PodSetGroupName:                  "same-group",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: e2e.GetAgnHostImage(),
								Args:  e2e.BehaviorWaitForDeletion,
								Resources: corev1.ResourceRequirements{
									Limits: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
									Requests: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
								},
							},
						},
					},
				}).
				LeaderTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: utiltesting.DefaultBlockTopologyLevel,
						kueue.PodSetGroupName:                  "same-group",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: e2e.GetAgnHostImage(),
								Args:  e2e.BehaviorWaitForDeletion,
								Resources: corev1.ResourceRequirements{
									Limits: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
									Requests: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
								},
							},
						},
					},
				}).
				TerminationGracePeriod(1).
				Obj()
			ginkgo.By("Creating a LeaderWorkerSet", func() {
				behavioral.MustCreate(ctx, k8sClient, lws)
			})

			ginkgo.By("verify that both leaders and workers do not have pod-index-offset annotation", func() {
				createdLeaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLeaderWorkerSet)).To(gomega.Succeed())
					g.Expect(createdLeaderWorkerSet.Spec.LeaderWorkerTemplate.LeaderTemplate.ObjectMeta.Annotations).NotTo(
						gomega.HaveKey(kueue.PodIndexOffsetAnnotation),
					)
					g.Expect(createdLeaderWorkerSet.Spec.LeaderWorkerTemplate.WorkerTemplate.ObjectMeta.Annotations).NotTo(
						gomega.HaveKey(kueue.PodIndexOffsetAnnotation),
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Waiting for replicas to be ready", func() {
				createdLeaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLeaderWorkerSet)).To(gomega.Succeed())
					g.Expect(createdLeaderWorkerSet.Status.ReadyReplicas).To(gomega.Equal(replicas))
					g.Expect(createdLeaderWorkerSet.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason("Available", "AllGroupsReady"))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			pods := &corev1.PodList{}
			ginkgo.By("ensure all pods are scheduled", func() {
				listOpts := &client.ListOptions{
					FieldSelector: fields.OneTermNotEqualSelector("spec.nodeName", ""),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), listOpts)).To(gomega.Succeed())
					g.Expect(pods.Items).Should(gomega.HaveLen(int(podsTotalCount)))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the assignment of pods are as expected with rank-based ordering", func() {
				gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				gotAssignment := make(map[string]string, podsTotalCount)
				for _, pod := range pods.Items {
					index := fmt.Sprintf("%s/%s", pod.Labels[leaderworkersetv1.GroupIndexLabelKey], pod.Labels[leaderworkersetv1.WorkerIndexLabelKey])
					gotAssignment[index] = pod.Spec.NodeName
				}
				gomega.Expect(gotAssignment).Should(gomega.HaveLen(int(podsTotalCount)))
				e2e.ExpectRanksOnIncreasingNodes(gotAssignment, []string{"0/1", "0/2", "0/3"})
				e2e.ExpectSameTopologyDomain(ctx, k8sClient, utiltesting.DefaultBlockTopologyLevel,
					gotAssignment["0/0"], gotAssignment["0/1"], gotAssignment["0/2"], gotAssignment["0/3"],
				)
			})
		},
		)
	})

	ginkgo.When("creating a LeaderWorkerSet with leader grouped with workers with the different resource requests", func() {
		ginkgo.It("should place pods based on the ranks-ordering", ginkgo.Label("feature:was-deepintegration"), func() {
			const (
				replicas = int32(2)
				size     = int32(4)
			)

			podsTotalCount := replicas * size

			lws := leaderworkersettesting.MakeLeaderWorkerSet("lws", ns.Name).
				Replicas(replicas).
				Size(size).
				Queue(localQueue.Name).
				WorkerTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: utiltesting.DefaultBlockTopologyLevel,
						kueue.PodSetGroupName:                  "same-group",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: e2e.GetAgnHostImage(),
								Args:  e2e.BehaviorWaitForDeletion,
								Resources: corev1.ResourceRequirements{
									Limits: map[corev1.ResourceName]resource.Quantity{
										corev1.ResourceCPU: resource.MustParse("200m"),
										extraResource:      resource.MustParse("1"),
									},
									Requests: map[corev1.ResourceName]resource.Quantity{
										corev1.ResourceCPU: resource.MustParse("200m"),
										extraResource:      resource.MustParse("1"),
									},
								},
							},
						},
					},
				}).
				LeaderTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: utiltesting.DefaultBlockTopologyLevel,
						kueue.PodSetGroupName:                  "same-group",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: e2e.GetAgnHostImage(),
								Args:  e2e.BehaviorWaitForDeletion,
								Resources: corev1.ResourceRequirements{
									Limits: map[corev1.ResourceName]resource.Quantity{
										corev1.ResourceCPU: resource.MustParse("200m"),
									},
									Requests: map[corev1.ResourceName]resource.Quantity{
										corev1.ResourceCPU: resource.MustParse("200m"),
									},
								},
							},
						},
					},
				}).
				TerminationGracePeriod(1).
				Obj()
			ginkgo.By("Creating a LeaderWorkerSet", func() {
				behavioral.MustCreate(ctx, k8sClient, lws)
			})

			ginkgo.By("Waiting for replicas to be ready", func() {
				createdLeaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLeaderWorkerSet)).To(gomega.Succeed())
					g.Expect(createdLeaderWorkerSet.Status.ReadyReplicas).To(gomega.Equal(replicas))
					g.Expect(createdLeaderWorkerSet.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason("Available", "AllGroupsReady"))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			pods := &corev1.PodList{}
			ginkgo.By("ensure all pods are scheduled", func() {
				listOpts := &client.ListOptions{
					FieldSelector: fields.OneTermNotEqualSelector("spec.nodeName", ""),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), listOpts)).To(gomega.Succeed())
					g.Expect(pods.Items).Should(gomega.HaveLen(int(podsTotalCount)))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the assignment of pods are as expected with rank-based ordering", func() {
				gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				gotAssignment := make(map[string]string, podsTotalCount)
				for _, pod := range pods.Items {
					index := fmt.Sprintf("%s/%s", pod.Labels[leaderworkersetv1.GroupIndexLabelKey], pod.Labels[leaderworkersetv1.WorkerIndexLabelKey])
					gotAssignment[index] = pod.Spec.NodeName
				}
				gomega.Expect(gotAssignment).Should(gomega.HaveLen(int(podsTotalCount)))
				e2e.ExpectRanksOnIncreasingNodes(gotAssignment, []string{"0/1", "0/2", "0/3"})
				e2e.ExpectRanksOnIncreasingNodes(gotAssignment, []string{"1/1", "1/2", "1/3"})
				e2e.ExpectDistinctTopologyDomains(ctx, k8sClient, utiltesting.DefaultBlockTopologyLevel,
					[]string{gotAssignment["0/0"], gotAssignment["0/1"], gotAssignment["0/2"], gotAssignment["0/3"]},
					[]string{gotAssignment["1/0"], gotAssignment["1/1"], gotAssignment["1/2"], gotAssignment["1/3"]},
				)
			})
		},
		)
	})

	ginkgo.When("creating a LeaderWorkerSet with leader grouped with sliced workers", func() {
		ginkgo.It("should place sliced worker pods and leader based on topology constraints", ginkgo.Label("feature:was-deepintegration"), func() {
			const (
				replicas = int32(1)
				size     = int32(5)
			)

			podsTotalCount := replicas * size

			lws := leaderworkersettesting.MakeLeaderWorkerSet("lws", ns.Name).
				Replicas(replicas).
				Size(size).
				Queue(localQueue.Name).
				WorkerTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation:      utiltesting.DefaultBlockTopologyLevel,
						kueue.PodSetSliceRequiredTopologyAnnotation: utiltesting.DefaultRackTopologyLevel,
						kueue.PodSetSliceSizeAnnotation:             "2",
						kueue.PodSetGroupName:                       "same-group",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: e2e.GetAgnHostImage(),
								Args:  e2e.BehaviorWaitForDeletion,
								Resources: corev1.ResourceRequirements{
									Limits: map[corev1.ResourceName]resource.Quantity{
										corev1.ResourceCPU: resource.MustParse("200m"),
										extraResource:      resource.MustParse("1"),
									},
									Requests: map[corev1.ResourceName]resource.Quantity{
										corev1.ResourceCPU: resource.MustParse("200m"),
										extraResource:      resource.MustParse("1"),
									},
								},
							},
						},
					},
				}).
				LeaderTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: utiltesting.DefaultBlockTopologyLevel,
						kueue.PodSetGroupName:                  "same-group",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: e2e.GetAgnHostImage(),
								Args:  e2e.BehaviorWaitForDeletion,
								Resources: corev1.ResourceRequirements{
									Limits: map[corev1.ResourceName]resource.Quantity{
										corev1.ResourceCPU: resource.MustParse("200m"),
									},
									Requests: map[corev1.ResourceName]resource.Quantity{
										corev1.ResourceCPU: resource.MustParse("200m"),
									},
								},
							},
						},
					},
				}).
				TerminationGracePeriod(1).
				Obj()
			ginkgo.By("Creating a LeaderWorkerSet", func() {
				behavioral.MustCreate(ctx, k8sClient, lws)
			})

			ginkgo.By("Waiting for replicas to be ready", func() {
				createdLeaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLeaderWorkerSet)).To(gomega.Succeed())
					g.Expect(createdLeaderWorkerSet.Status.ReadyReplicas).To(gomega.Equal(replicas))
					g.Expect(createdLeaderWorkerSet.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason("Available", "AllGroupsReady"))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			pods := &corev1.PodList{}
			ginkgo.By("ensure all pods are scheduled", func() {
				listOpts := &client.ListOptions{
					FieldSelector: fields.OneTermNotEqualSelector("spec.nodeName", ""),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), listOpts)).To(gomega.Succeed())
					g.Expect(pods.Items).Should(gomega.HaveLen(int(podsTotalCount)))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the assignment of pods are as expected with rank-based ordering", func() {
				gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				gotAssignment := make(map[string]string, podsTotalCount)
				for _, pod := range pods.Items {
					index := fmt.Sprintf("%s/%s", pod.Labels[leaderworkersetv1.GroupIndexLabelKey], pod.Labels[leaderworkersetv1.WorkerIndexLabelKey])
					gotAssignment[index] = pod.Spec.NodeName
				}
				gomega.Expect(gotAssignment).Should(gomega.HaveLen(int(podsTotalCount)))
				e2e.ExpectRanksOnIncreasingNodes(gotAssignment, []string{"0/1", "0/2", "0/3", "0/4"})
				e2e.ExpectSameTopologyDomain(ctx, k8sClient, utiltesting.DefaultBlockTopologyLevel,
					gotAssignment["0/0"], gotAssignment["0/1"], gotAssignment["0/2"], gotAssignment["0/3"], gotAssignment["0/4"],
				)
				e2e.ExpectDistinctTopologyDomains(ctx, k8sClient, utiltesting.DefaultRackTopologyLevel,
					[]string{gotAssignment["0/1"], gotAssignment["0/2"]},
					[]string{gotAssignment["0/3"], gotAssignment["0/4"]},
				)
			})
		})
	})

	ginkgo.When("creating a LeaderWorkerSet with leader+worker grouped and topology spreading across replicas", func() {
		ginkgo.It("should not let a single block absorb every replica's group", func() {
			const (
				replicas = int32(3)
				size     = int32(2)
			)

			podsTotalCount := replicas * size

			// Every replica's leader+worker group is spread against every
			// other replica's group of the same LeaderWorkerSet: the
			// spread-group label below is set on the LeaderWorkerSet and
			// copied onto each of its Workloads via the suite's
			// integrations.labelKeysToCopy, so workloadLabelSelectors matches
			// exactly those Workloads and the namespace is otherwise empty.
			// With 3 replicas and a 0.5 per-block allowance, a block can end
			// up holding at most 2 of them - the pods are small enough (10m
			// CPU) that all 3 groups would otherwise physically fit on a
			// single node, so this is a property only the spreading rule can
			// be responsible for.
			const (
				spreadGroupLabel = "spread-group"
				spreadGroupValue = "lws-topology-spreading"
			)
			spreadingAnnotation := fmt.Sprintf(
				`{"workloadLabelSelectors":[{"key":%q,"operator":"In","values":[%q]}],`+
					`"rules":[{"topologyKey":%q,"maxShareAllowingPlacement":"0.5","enforcementMode":"Required"}]}`,
				spreadGroupLabel, spreadGroupValue, utiltesting.DefaultBlockTopologyLevel,
			)

			podResources := corev1.ResourceRequirements{
				Limits: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
				Requests: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("10m"),
				},
			}

			lws := leaderworkersettesting.MakeLeaderWorkerSet("lws", ns.Name).
				Replicas(replicas).
				Size(size).
				Queue(localQueue.Name).
				Label(spreadGroupLabel, spreadGroupValue).
				WorkerTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation:  utiltesting.DefaultBlockTopologyLevel,
						kueue.PodSetGroupName:                   "replica-group",
						kueue.PodSetTopologySpreadingAnnotation: spreadingAnnotation,
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:      "c",
								Image:     e2e.GetAgnHostImage(),
								Args:      e2e.BehaviorWaitForDeletion,
								Resources: podResources,
							},
						},
					},
				}).
				LeaderTemplate(corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation:  utiltesting.DefaultBlockTopologyLevel,
						kueue.PodSetGroupName:                   "replica-group",
						kueue.PodSetTopologySpreadingAnnotation: spreadingAnnotation,
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:      "c",
								Image:     e2e.GetAgnHostImage(),
								Args:      e2e.BehaviorWaitForDeletion,
								Resources: podResources,
							},
						},
					},
				}).
				TerminationGracePeriod(1).
				Obj()
			ginkgo.By("Creating a LeaderWorkerSet", func() {
				behavioral.MustCreate(ctx, k8sClient, lws)
			})

			ginkgo.By("Waiting for replicas to be ready", func() {
				createdLeaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLeaderWorkerSet)).To(gomega.Succeed())
					g.Expect(createdLeaderWorkerSet.Status.ReadyReplicas).To(gomega.Equal(replicas))
					g.Expect(createdLeaderWorkerSet.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason("Available", "AllGroupsReady"))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			pods := &corev1.PodList{}
			ginkgo.By("ensure all pods are scheduled", func() {
				listOpts := &client.ListOptions{
					FieldSelector: fields.OneTermNotEqualSelector("spec.nodeName", ""),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), listOpts)).To(gomega.Succeed())
					g.Expect(pods.Items).Should(gomega.HaveLen(int(podsTotalCount)))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verifying each replica's leader+worker land in the same block, and no block holds more than 2 of the 3 replicas", func() {
				gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				blockOfNode := e2e.GetTopologyDomainByNode(ctx, k8sClient, utiltesting.DefaultBlockTopologyLevel)

				blockByReplicaIndex := make(map[string]string, replicas)
				for _, pod := range pods.Items {
					index := pod.Labels[leaderworkersetv1.GroupIndexLabelKey]
					block, found := blockOfNode[pod.Spec.NodeName]
					gomega.Expect(found).To(gomega.BeTrue(), "pod %s landed on unexpected node %s", pod.Name, pod.Spec.NodeName)
					if existing, ok := blockByReplicaIndex[index]; ok {
						gomega.Expect(block).To(gomega.Equal(existing),
							"replica %s has pods split across blocks %s and %s", index, existing, block)
					} else {
						blockByReplicaIndex[index] = block
					}
				}
				gomega.Expect(blockByReplicaIndex).To(gomega.HaveLen(int(replicas)))

				groupsPerBlock := make(map[string]int, 2)
				for _, block := range blockByReplicaIndex {
					groupsPerBlock[block]++
				}
				for block, count := range groupsPerBlock {
					gomega.Expect(count).To(gomega.BeNumerically("<=", 2),
						"block %s holds %d of the %d replica groups, exceeding the 50%% spreading allowance", block, count, replicas)
				}
			})
		})
	})

	ginkgo.When("replacing a stale reservation while an admission check is pending", func() {
		ginkgo.It("should refresh the reservation to the new required topology and admit only the replacement", func() {
			const (
				replicas = int32(1)
				size     = int32(2)
				block    = utiltesting.DefaultBlockTopologyLevel
				rack     = utiltesting.DefaultRackTopologyLevel
			)
			podsTotalCount := replicas * size

			ginkgo.By("Creating an admission check that stays Pending until approved by the test")
			check := utiltestingapi.MakeAdmissionCheck("check-lws").ControllerName("example.com/test-controller").Obj()
			behavioral.MustCreate(ctx, k8sClient, check)
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, check, metav1.ConditionTrue)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, check, true)
			})

			cq := utiltestingapi.MakeClusterQueue("cluster-queue-check").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(extraResource, "8").Obj()).
				AdmissionChecks(kueue.AdmissionCheckReference(check.Name)).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			})

			lq := utiltestingapi.MakeLocalQueue("test-queue-check", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			podTemplate := func() corev1.PodTemplateSpec {
				return corev1.PodTemplateSpec{
					Annotations: map[string]string{
						kueue.PodSetRequiredTopologyAnnotation: block,
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: e2e.GetAgnHostImage(),
								Args:  e2e.BehaviorWaitForDeletion,
								Resources: corev1.ResourceRequirements{
									Limits: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
									Requests: map[corev1.ResourceName]resource.Quantity{
										extraResource: resource.MustParse("1"),
									},
								},
							},
						},
					},
				}
			}
			lws := leaderworkersettesting.MakeLeaderWorkerSet("lws", ns.Name).
				Replicas(replicas).
				Size(size).
				Queue(lq.Name).
				StartupPolicy(leaderworkersetv1.LeaderCreatedStartupPolicy).
				WorkerTemplate(podTemplate()).
				LeaderTemplate(podTemplate()).
				TerminationGracePeriod(1).
				Obj()
			ginkgo.By("Creating a LeaderWorkerSet with block-level required topology", func() {
				behavioral.MustCreate(ctx, k8sClient, lws)
			})

			wlKey := client.ObjectKey{Namespace: ns.Name, Name: leaderworkerset.GetWorkloadName(lws.UID, lws.Name, "0")}

			var originalUID types.UID
			ginkgo.By("Waiting for the first Workload to reserve quota at block level while the admission check stays Pending", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					wl := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeTrue())
					g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
					g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(2))
					for i := range wl.Spec.PodSets {
						g.Expect(wl.Spec.PodSets[i].TopologyRequest).NotTo(gomega.BeNil())
						g.Expect(wl.Spec.PodSets[i].TopologyRequest.Required).To(gomega.Equal(new(block)))
					}
					originalUID = wl.UID
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, check.Name, kueue.CheckStatePending)
			})

			ginkgo.By("Changing the required topology from block to rack", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					lwsToUpdate := &leaderworkersetv1.LeaderWorkerSet{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), lwsToUpdate)).To(gomega.Succeed())
					lwsToUpdate.Spec.LeaderWorkerTemplate.LeaderTemplate.Annotations[kueue.PodSetRequiredTopologyAnnotation] = rack
					lwsToUpdate.Spec.LeaderWorkerTemplate.WorkerTemplate.Annotations[kueue.PodSetRequiredTopologyAnnotation] = rack
					g.Expect(k8sClient.Update(ctx, lwsToUpdate)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Waiting for the replacement Workload to reserve quota at rack level", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					wl := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
					g.Expect(wl.UID).NotTo(gomega.Equal(originalUID))
					g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeTrue())
					g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
					g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(2))
					for i := range wl.Spec.PodSets {
						g.Expect(wl.Spec.PodSets[i].TopologyRequest).NotTo(gomega.BeNil())
						g.Expect(wl.Spec.PodSets[i].TopologyRequest.Required).To(gomega.Equal(new(rack)))
					}
				}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, check.Name, kueue.CheckStatePending)
			})

			ginkgo.By("Approving the admission check only on the replacement Workload", func() {
				updatedWl := &kueue.Workload{}
				gomega.Expect(k8sClient.Get(ctx, wlKey, updatedWl)).To(gomega.Succeed())
				gomega.Expect(updatedWl.UID).NotTo(gomega.Equal(originalUID))
				behavioral.SetWorkloadsAdmissionCheck(ctx, k8sClient, updatedWl, kueue.AdmissionCheckReference(check.Name), kueue.CheckStateReady, false)
			})

			ginkgo.By("Waiting for the group to become ready", func() {
				createdLeaderWorkerSet := &leaderworkersetv1.LeaderWorkerSet{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLeaderWorkerSet)).To(gomega.Succeed())
					g.Expect(createdLeaderWorkerSet.Status.ReadyReplicas).To(gomega.Equal(replicas))
					g.Expect(createdLeaderWorkerSet.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason("Available", "AllGroupsReady"))
				}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			pods := &corev1.PodList{}
			ginkgo.By("ensure all pods are scheduled", func() {
				listOpts := &client.ListOptions{
					FieldSelector: fields.OneTermNotEqualSelector("spec.nodeName", ""),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), listOpts)).To(gomega.Succeed())
					g.Expect(pods.Items).Should(gomega.HaveLen(int(podsTotalCount)))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verifying the leader and the worker share a rack but run on different nodes", func() {
				gomega.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name))).To(gomega.Succeed())
				gomega.Expect(pods.Items).Should(gomega.HaveLen(int(podsTotalCount)))
				nodeNames := make([]string, 0, len(pods.Items))
				for _, pod := range pods.Items {
					gomega.Expect(pod.Spec.NodeName).NotTo(gomega.BeEmpty())
					nodeNames = append(nodeNames, pod.Spec.NodeName)
				}
				e2e.ExpectSameTopologyDomain(ctx, k8sClient, rack, nodeNames...)
				gomega.Expect(nodeNames[0]).NotTo(gomega.Equal(nodeNames[1]))
			})
		})
	})
})
