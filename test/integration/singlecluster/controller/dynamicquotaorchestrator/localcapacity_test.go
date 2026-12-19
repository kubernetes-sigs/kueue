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

package dynamicquotaorchestrator

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/localcapacity"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingalpha "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Local-capacity CapacityProvider controller", ginkgo.Label("controller:localcapacity", "area:dynamicquotaorchestration"), func() {
	const gpu corev1.ResourceName = "nvidia.com/gpu"

	var (
		flavor   *kueue.ResourceFlavor
		cohort   *kueue.Cohort
		teamCQ   *kueue.ClusterQueue
		provider *kueuealpha.CapacityProvider
		dqo      *kueuealpha.DynamicQuotaOrchestrator
		nodes    []*corev1.Node
		topology *kueue.Topology
	)

	makeNode := func(name string) *corev1.Node {
		return testingnode.MakeNode(name).
			Label("example.com/gpu-type", "h100").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("120"),
				gpu:                resource.MustParse("8"),
			}).
			Ready().
			Obj()
	}

	createNodes := func(names ...string) {
		for _, name := range names {
			n := makeNode(name)
			integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*n})
			nodes = append(nodes, n)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, n, true)
			})
		}
	}

	deleteNodes := func() {
		ginkgo.GinkgoHelper()
		for _, n := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, n, true)
		}
		nodes = nil
	}

	// effectiveGPUQuota returns the GPU nominal quota the scheduler uses for the object.
	effectiveGPUQuota := func(g gomega.Gomega, obj client.Object) string {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(gomega.Succeed())
		var eq *kueue.EffectiveQuotaStatus
		switch o := obj.(type) {
		case *kueue.Cohort:
			eq = o.Status.EffectiveQuotas
		case *kueue.ClusterQueue:
			eq = o.Status.EffectiveQuotas
		}
		g.Expect(eq).NotTo(gomega.BeNil())
		flavorRef := kueue.ResourceFlavorReference(flavor.Name)
		g.Expect(behavioral.EffectiveQuotaResources(eq, flavorRef)).To(gomega.HaveKey(gpu))
		return behavioral.EffectiveNominalQuotas(eq, flavorRef)[gpu]
	}

	// Cleanups registered with DeferCleanup run after AfterEach and in reverse order of
	// registration, so each object is registered right after its creation and is deleted
	// before the objects it depends on.
	ginkgo.BeforeEach(func() {
		nodes = nil
		topology = nil
		// Registered first so that it runs last: the Topology cannot be deleted while
		// the flavor that references it exists.
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		})

		flavor = utiltestingapi.MakeResourceFlavor("h100").NodeLabel("example.com/gpu-type", "h100").Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
		})

		// The shared Cohort is the only participant with a positive weight, so it receives all capacity.
		cohort = utiltestingapi.MakeCohort("shared-pool").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("h100").Resource(gpu, "1").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cohort)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
		})

		teamCQ = utiltestingapi.MakeClusterQueue("team-a").
			Cohort("shared-pool").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("h100").Resource(gpu, "0").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, teamCQ)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, teamCQ, true)
		})

		provider = utiltestingalpha.MakeCapacityProvider("nodes").
			ControllerName(localcapacity.ControllerName).
			OrchestratedFlavors("h100").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, provider)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, provider, true)
		})

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("nodes").
			DiscoveryProvider(provider.Name, nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "shared-pool").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, dqo, true)
		})
	})

	ginkgo.It("Should make quota follow the eligible nodes", func() {
		ginkgo.By("Publishing the capacity of two ready nodes", func() {
			createNodes("h100-1", "h100-2")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("16"))
				g.Expect(effectiveGPUQuota(g, teamCQ)).To(gomega.Equal("0"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			latest := &kueuealpha.CapacityProvider{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(provider), latest)).To(gomega.Succeed())
			gomega.Expect(latest.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(
				kueuealpha.CapacityProviderCapacitySynchronized, kueuealpha.CapacityProviderReasonSynchronized))
		})

		ginkgo.By("Adding a node increases quota", func() {
			createNodes("h100-3")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("24"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Cordoning a node decreases quota", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				n := &corev1.Node{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "h100-3"}, n)).To(gomega.Succeed())
				n.Spec.Unschedulable = true
				g.Expect(k8sClient.Update(ctx, n)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("16"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Removing all nodes drops quota to zero instead of falling back to spec", func() {
			deleteNodes()
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("0"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should keep the last good quota when the provider becomes Misconfigured", func() {
		ginkgo.By("Publishing the capacity of two ready nodes", func() {
			createNodes("h100-1", "h100-2")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("16"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// A label-less flavor matches every node, so orchestrating it overlaps with h100.
		defaultFlavor := utiltestingapi.MakeResourceFlavor("default").Obj()
		ginkgo.By("Orchestrating an overlapping flavor", func() {
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
			})
			gomega.Eventually(func(g gomega.Gomega) {
				latest := &kueuealpha.CapacityProvider{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(provider), latest)).To(gomega.Succeed())
				latest.Spec.OrchestratedFlavors = append(latest.Spec.OrchestratedFlavors, kueuealpha.CapacityProviderOrchestratedFlavor{Name: "default"})
				g.Expect(k8sClient.Update(ctx, latest)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				latest := &kueuealpha.CapacityProvider{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(provider), latest)).To(gomega.Succeed())
				g.Expect(latest.Status.Conditions).To(utiltesting.HaveConditionStatusFalseAndReason(
					kueuealpha.CapacityProviderCapacitySynchronized, kueuealpha.CapacityProviderReasonMisconfigured))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Adding a node does not change the quota while the provider is Misconfigured", func() {
			createNodes("h100-3")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("16"))
			}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should recover when an overlapping provider is deleted", func() {
		createNodes("h100-1", "h100-2")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("16"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		duplicate := utiltestingalpha.MakeCapacityProvider("nodes-duplicate").
			ControllerName(localcapacity.ControllerName).
			OrchestratedFlavors("h100").
			Obj()
		expectProviderReason := func(reason string) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				latest := &kueuealpha.CapacityProvider{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(provider), latest)).To(gomega.Succeed())
				g.Expect(apimeta.FindStatusCondition(latest.Status.Conditions, kueuealpha.CapacityProviderCapacitySynchronized)).
					To(gomega.HaveField("Reason", reason))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.By("Creating a second provider for the same flavor", func() {
			behavioral.MustCreate(ctx, k8sClient, duplicate)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, duplicate, true)
			})
			expectProviderReason(kueuealpha.CapacityProviderReasonMisconfigured)
		})

		ginkgo.By("Deleting the second provider resolves the overlap", func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, duplicate, true)
			expectProviderReason(kueuealpha.CapacityProviderReasonSynchronized)
		})
	})

	ginkgo.It("Should count only nodes with every level of the flavor's Topology", func() {
		createNodes("h100-1", "h100-2")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("16"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		expectProviderReason := func(reason string) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				latest := &kueuealpha.CapacityProvider{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(provider), latest)).To(gomega.Succeed())
				g.Expect(apimeta.FindStatusCondition(latest.Status.Conditions, kueuealpha.CapacityProviderCapacitySynchronized)).
					To(gomega.HaveField("Reason", reason))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.By("Referencing a missing Topology makes the provider Misconfigured", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				latest := &kueue.ResourceFlavor{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(flavor), latest)).To(gomega.Succeed())
				latest.Spec.TopologyName = new(kueue.TopologyReference("default"))
				g.Expect(k8sClient.Update(ctx, latest)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			expectProviderReason(kueuealpha.CapacityProviderReasonMisconfigured)
			gomega.Expect(effectiveGPUQuota(gomega.Default, cohort)).To(gomega.Equal("16"))
		})

		ginkgo.By("Creating the Topology excludes nodes without its level labels", func() {
			topology = utiltestingapi.MakeTopology("default").Levels("example.com/block").Obj()
			behavioral.MustCreate(ctx, k8sClient, topology)
			expectProviderReason(kueuealpha.CapacityProviderReasonSynchronized)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("0"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Labeling a node with the level counts it", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				n := &corev1.Node{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "h100-1"}, n)).To(gomega.Succeed())
				n.Labels["example.com/block"] = "b1"
				g.Expect(k8sClient.Update(ctx, n)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("8"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should apply effectiveCapacityMultiplier to the distributed quota", func() {
		createNodes("h100-1", "h100-2", "h100-3", "h100-4", "h100-5", "h100-6", "h100-7", "h100-8", "h100-9", "h100-10")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("80"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Keeping 5% of the capacity as headroom", func() {
			multiplier := resource.MustParse("0.95")
			gomega.Eventually(func(g gomega.Gomega) {
				latest := &kueuealpha.DynamicQuotaOrchestrator{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dqo), latest)).To(gomega.Succeed())
				latest.Spec.CapacityDiscovery.Providers[0].EffectiveCapacityMultiplier = &multiplier
				g.Expect(k8sClient.Update(ctx, latest)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("76"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should admit workloads according to the node-derived quota", func() {
		ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "local-capacity-")
		ginkgo.DeferCleanup(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})
		lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(teamCQ.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
		})
		makeWorkload := func(name string) *kueue.Workload {
			wl := utiltestingapi.MakeWorkload(name, ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Request(gpu, "8").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			return wl
		}

		var wl1, wl2, wl3 *kueue.Workload
		ginkgo.By("Keeping a workload pending while there are no nodes", func() {
			wl := makeWorkload("wl-no-nodes")
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		})

		ginkgo.By("Admitting as many workloads as the nodes can hold", func() {
			createNodes("h100-1", "h100-2")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("16"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			wl1 = makeWorkload("wl-1")
			wl2 = makeWorkload("wl-2")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)

			wl3 = makeWorkload("wl-3")
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl3)
		})

		ginkgo.By("Admitting the pending workload when a node is added", func() {
			createNodes("h100-3")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl3)
		})

		ginkgo.By("Keeping a new workload pending once the nodes are removed", func() {
			// Release the quota, so that only the node-derived quota keeps the next workload pending.
			for _, wl := range []*kueue.Workload{wl1, wl2, wl3} {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
			}
			deleteNodes()
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("0"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			// The Cohort status can be ahead of the scheduler cache. Wait for the cache to
			// apply the zero quota before checking that the scheduler honors it.
			behavioral.ExpectCohortSubtreeQuotaGaugeMetricCleaned(cohort.Name, flavor.Name, gpu.String())
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, makeWorkload("wl-nodes-left"))
		})
	})

	ginkgo.It("Should publish the Node snapshot used by a standalone ClusterQueue's effective quota", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.NonTASNodeFailureRecovery, true)
		cq := utiltestingapi.MakeClusterQueue("standalone").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("h100").Resource(gpu, "1").Obj()).Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})
		standaloneDQO := utiltestingalpha.MakeDynamicQuotaOrchestrator("standalone").
			DiscoveryProvider(provider.Name, nil).
			SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, standaloneDQO)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, standaloneDQO, true)
		})

		createNodes("h100-1", "h100-2")
		var beforeFailure string
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(effectiveGPUQuota(g, cq)).To(gomega.Equal("16"))
			observation := cq.Status.EffectiveQuotas.LocalCapacityObservation
			g.Expect(observation).NotTo(gomega.BeNil())
			g.Expect(observation.ProviderUID).To(gomega.Equal(string(provider.UID)))
			g.Expect(observation.NodeListResourceVersion).NotTo(gomega.BeEmpty())
			beforeFailure = observation.NodeListResourceVersion
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		behavioral.SetNodeCondition(ctx, k8sClient, nodes[1], &corev1.NodeCondition{
			Type:   corev1.NodeReady,
			Status: corev1.ConditionUnknown,
			Reason: "NodeStatusUnknown",
		})
		var unreachableObservation string
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(effectiveGPUQuota(g, cq)).To(gomega.Equal("8"))
			observation := cq.Status.EffectiveQuotas.LocalCapacityObservation
			g.Expect(observation).NotTo(gomega.BeNil())
			g.Expect(observation.NodeListResourceVersion).NotTo(gomega.Equal(beforeFailure))
			unreachableObservation = observation.NodeListResourceVersion
			var snapshot corev1.NodeList
			g.Expect(k8sClient.List(ctx, &snapshot, client.MatchingFields{"metadata.name": nodes[1].Name},
				&client.ListOptions{Raw: &metav1.ListOptions{
					ResourceVersion:      observation.NodeListResourceVersion,
					ResourceVersionMatch: metav1.ResourceVersionMatchExact,
				}},
			)).To(gomega.Succeed())
			g.Expect(snapshot.Items).To(gomega.HaveLen(1))
			g.Expect(snapshot.Items[0].Status.Conditions).To(gomega.ContainElement(
				gomega.And(
					gomega.HaveField("Type", corev1.NodeReady),
					gomega.HaveField("Status", corev1.ConditionUnknown),
				),
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// Capacity remains eight GPUs, but a second Ready transition needs a
		// fresh observation to confirm the failure observed by the controller.
		behavioral.SetNodeCondition(ctx, k8sClient, nodes[1], &corev1.NodeCondition{
			Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady",
		})
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(effectiveGPUQuota(g, cq)).To(gomega.Equal("8"))
			observation := cq.Status.EffectiveQuotas.LocalCapacityObservation
			g.Expect(observation).NotTo(gomega.BeNil())
			g.Expect(observation.NodeListResourceVersion).NotTo(gomega.Equal(unreachableObservation))
			var snapshot corev1.NodeList
			g.Expect(k8sClient.List(ctx, &snapshot, client.MatchingFields{"metadata.name": nodes[1].Name},
				&client.ListOptions{Raw: &metav1.ListOptions{
					ResourceVersion: observation.NodeListResourceVersion, ResourceVersionMatch: metav1.ResourceVersionMatchExact,
				}},
			)).To(gomega.Succeed())
			g.Expect(snapshot.Items).To(gomega.HaveLen(1))
			g.Expect(snapshot.Items[0].Status.Conditions).To(gomega.ContainElement(gomega.And(
				gomega.HaveField("Type", corev1.NodeReady),
				gomega.HaveField("Status", corev1.ConditionFalse),
			)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should preempt a lower-priority workload when an unreachable node reduces GPU quota", func() {
		createNodes("h100-1", "h100-2")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(teamCQ), teamCQ)).To(gomega.Succeed())
			teamCQ.Spec.Preemption = &kueue.ClusterQueuePreemption{
				WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
			}
			g.Expect(k8sClient.Update(ctx, teamCQ)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ns := behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "local-capacity-")
		ginkgo.DeferCleanup(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})
		lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(teamCQ.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
		})

		low := utiltestingapi.MakeWorkload("low", ns.Name).
			Queue(kueue.LocalQueueName(lq.Name)).Priority(100).Request(gpu, "8").Obj()
		behavioral.MustCreate(ctx, k8sClient, low)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, low, true)
		})
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, low)

		behavioral.SetNodeCondition(ctx, k8sClient, nodes[1], &corev1.NodeCondition{
			Type:   corev1.NodeReady,
			Status: corev1.ConditionUnknown,
			Reason: "NodeStatusUnknown",
		})
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("8"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectCohortSubtreeQuotaGaugeMetric(cohort.Name, flavor.Name, gpu.String(), 8)

		high := utiltestingapi.MakeWorkload("high", ns.Name).
			Queue(kueue.LocalQueueName(lq.Name)).Priority(1000).Request(gpu, "8").Obj()
		behavioral.MustCreate(ctx, k8sClient, high)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, high, true)
		})

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(low), low)).To(gomega.Succeed())
			g.Expect(low.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(
				kueue.WorkloadEvicted, kueue.WorkloadEvictedByPreemption))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.FinishEvictionForWorkloads(ctx, k8sClient, low)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, high)
	})

	ginkgo.It("Should not treat an unorchestrated flavor with the same nodeLabels as an overlap", func() {
		createNodes("h100-1", "h100-2")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("16"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		sameLabels := utiltestingapi.MakeResourceFlavor("h100-spare").NodeLabel("example.com/gpu-type", "h100").Obj()
		behavioral.MustCreate(ctx, k8sClient, sameLabels)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, sameLabels, true)
		})

		createNodes("h100-3")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(effectiveGPUQuota(g, cohort)).To(gomega.Equal("24"))
			latest := &kueuealpha.CapacityProvider{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(provider), latest)).To(gomega.Succeed())
			g.Expect(latest.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(
				kueuealpha.CapacityProviderCapacitySynchronized, kueuealpha.CapacityProviderReasonSynchronized))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})
