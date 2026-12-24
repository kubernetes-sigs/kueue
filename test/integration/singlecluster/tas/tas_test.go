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

package tas

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	cbautoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1beta1"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/capacitybuffer"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/provisioning"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

func createPodsForWorkload(wl *kueue.Workload, nsName string, withTopologyRequestAnnotation bool, running bool) {
	ginkgo.GinkgoHelper()
	gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
	ginkgo.By(fmt.Sprintf("creating pods (running=%v)", running), func() {
		ta := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
		idx := 0
		for _, domain := range ta.Domains {
			for range domain.Count {
				podWrapper := testingpod.MakePod(fmt.Sprintf("%s-%d", wl.Name, idx), nsName).
					Annotation(kueue.WorkloadAnnotation, wl.Name).
					Annotation(kueue.WorkloadSliceNameAnnotation, wl.Name).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true")
				if withTopologyRequestAnnotation {
					if wl.Spec.PodSets[0].TopologyRequest != nil && ptr.Deref(wl.Spec.PodSets[0].TopologyRequest.Unconstrained, false) {
						podWrapper = podWrapper.Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true")
					} else {
						podWrapper = podWrapper.Annotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel)
					}
				}
				if running {
					podWrapper = podWrapper.NodeName(domain.Values[0])
				} else {
					// We use nodeSelector to "assign" the pod to the node by topology
					// but leave it unscheduled (pending).
					podWrapper = podWrapper.NodeSelector(corev1.LabelHostname, domain.Values[0])
				}
				pod := podWrapper.Obj()
				behavioral.MustCreate(ctx, k8sClient, pod)
				phase := corev1.PodPending
				if running {
					phase = corev1.PodRunning
				}
				integration.SetPodsPhase(ctx, k8sClient, phase, pod)
				idx++
			}
		}
	})
}

func forceDeleteNamespace(ctx context.Context, c client.Client, ns *corev1.Namespace) error {
	ginkgo.GinkgoHelper()
	if ns == nil {
		return nil
	}
	// Since the kubelet is not running in envtest, pods deleted with grace period > 0 will not be truly deleted.
	// This is necessary to run this suite multiple times with one envtest instance (with/without `scheduler-library`).
	_ = c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(ns.Name), client.GracePeriodSeconds(0))
	if err := behavioral.DeleteNamespace(ctx, c, ns); err != nil {
		return err
	}
	behavioral.ExpectAllPodsInNamespaceDeleted(ctx, c, ns)
	return nil
}

// assignedPodCount returns the number of pods covered by the TopologyAssignment,
// summed the same way the ungater builds rankToDomainID, so it measures exactly
// the slice length that pod ranks index into.
func assignedPodCount(ta *kueue.TopologyAssignment) int32 {
	var total int32
	for count := range utiltas.PodCounts(ta) {
		total += count
	}
	return total
}

// countUngatedPods returns how many of the given pods have no scheduling gates left.
func countUngatedPods(pods []corev1.Pod) int {
	ungated := 0
	for i := range pods {
		if len(pods[i].Spec.SchedulingGates) == 0 {
			ungated++
		}
	}
	return ungated
}

// expectUngatedExactlyAtIndexes expects the pods at the given completion indexes
// to be ungated and all the other pods to stay gated.
func expectUngatedExactlyAtIndexes(g gomega.Gomega, pods []corev1.Pod, indexes ...string) {
	for _, pod := range pods {
		ungated := len(pod.Spec.SchedulingGates) == 0
		index := pod.Labels[batchv1.JobCompletionIndexAnnotation]
		g.Expect(ungated).To(gomega.Equal(slices.Contains(indexes, index)),
			"pod %q at completion index %q, ungated=%v", pod.Name, index, ungated)
	}
}

// podSetAssignmentByName returns the admitted pod set assignment with the given
// name, or nil if the workload has no admission or no such assignment.
func podSetAssignmentByName(wl *kueue.Workload, name kueue.PodSetReference) *kueue.PodSetAssignment {
	if wl.Status.Admission == nil {
		return nil
	}
	for i := range wl.Status.Admission.PodSetAssignments {
		if wl.Status.Admission.PodSetAssignments[i].Name == name {
			return &wl.Status.Admission.PodSetAssignments[i]
		}
	}
	return nil
}

// topologyAssignmentByName returns the topology assignment of the named pod set
// in the internal representation, failing when the pod set has no assignment yet.
func topologyAssignmentByName(g gomega.Gomega, wl *kueue.Workload, name kueue.PodSetReference) *utiltas.TopologyAssignment {
	ginkgo.GinkgoHelper()
	psa := podSetAssignmentByName(wl, name)
	g.Expect(psa).ShouldNot(gomega.BeNil(), "no pod set assignment for pod set %q", name)
	g.Expect(psa.TopologyAssignment).ShouldNot(gomega.BeNil(), "no topology assignment for pod set %q", name)
	return utiltas.InternalFrom(psa.TopologyAssignment)
}

// domainPodCounts returns the number of pods assigned to each topology domain.
func domainPodCounts(assignment *utiltas.TopologyAssignment) map[utiltas.TopologyDomainID]int32 {
	counts := make(map[utiltas.TopologyDomainID]int32, len(assignment.Domains))
	for _, domain := range assignment.Domains {
		counts[utiltas.DomainID(domain.Values)] += domain.Count
	}
	return counts
}

// _ is an unused variable placeholder, commonly used to ignore returned values or satisfy unused variable constraints.
var _ = ginkgo.Describe("Topology Aware Scheduling", func() {
	var (
		ns *corev1.Namespace
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup())
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.Context("reports the reservation reason when a TAS Workload cannot fit", func() {
		var (
			quota, requestedCPU string
			preemption          kueue.PreemptionPolicy
			observability       bool
			holder, pending     *kueue.Workload
		)

		ginkgo.BeforeEach(func() {
			quota = "10"
			requestedCPU = "3"
			preemption = kueue.PreemptionPolicyNever
			observability = true
		})

		ginkgo.JustBeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.UnadmittedWorkloadsObservability, observability)

			ginkgo.By("reserving half the CPU on each of two nodes")
			topology := utiltestingapi.MakeDefaultOneLevelTopology("wait-reason")
			behavioral.MustCreate(ctx, k8sClient, topology)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true) })
			flavor := utiltestingapi.MakeResourceFlavor("wait-reason").
				NodeLabel("node-group", "wait-reason").TopologyName(topology.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, flavor)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true) })
			cqBuilder := utiltestingapi.MakeClusterQueue("wait-reason").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, quota).Obj())
			if preemption == kueue.PreemptionPolicyLowerPriority {
				cqBuilder.Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: preemption})
			}
			cq := cqBuilder.Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true) })
			lq := utiltestingapi.MakeLocalQueue("wait-reason", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			nodes := []corev1.Node{}
			for _, name := range []string{"node-a", "node-b"} {
				nodes = append(nodes, *testingnode.MakeNode(name).
					Label("node-group", "wait-reason").Label(corev1.LabelHostname, name).
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10"),
					}).Ready().Obj())
			}
			integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
			ginkgo.DeferCleanup(func() {
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
				for i := range nodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
				}
			})
			holder = utiltestingapi.MakeWorkload("holder", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Priority(1).PodSets(
				*utiltestingapi.MakePodSet("node-a", 1).RequiredTopologyRequest(corev1.LabelHostname).
					NodeSelector(map[string]string{corev1.LabelHostname: "node-a"}).
					Request(corev1.ResourceCPU, "2").Obj(),
				*utiltestingapi.MakePodSet("node-b", 1).RequiredTopologyRequest(corev1.LabelHostname).
					NodeSelector(map[string]string{corev1.LabelHostname: "node-b"}).
					Request(corev1.ResourceCPU, "2").Obj(),
			).Obj()
			behavioral.MustCreate(ctx, k8sClient, holder)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, holder)

			pending = utiltestingapi.MakeWorkload("pending", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Priority(2).
				PodSets(
					*utiltestingapi.MakePodSet("leader", 1).PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, requestedCPU).Obj(),
					*utiltestingapi.MakePodSet("worker", 1).PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, requestedCPU).Obj(),
				).Obj()
		})

		ginkgo.It("reports a placement failure when quota fits and preemption is disabled", func() {
			behavioral.MustCreate(ctx, k8sClient, pending)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pending), pending)).To(gomega.Succeed())
				condition := apimeta.FindStatusCondition(pending.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(condition).NotTo(gomega.BeNil())
				g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed))
				g.Expect(condition.Message).To(gomega.ContainSubstring("topology \"wait-reason\""))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("admitting the pending Workload after the occupied capacity is released")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, holder, true)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pending)
		})

		ginkgo.When("placement fits but quota is insufficient", func() {
			ginkgo.BeforeEach(func() {
				quota = "7"
				requestedCPU = "2"
			})

			ginkgo.It("reports that the workload is waiting for quota", func() {
				behavioral.MustCreate(ctx, k8sClient, pending)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pending), pending)).To(gomega.Succeed())
					condition := apimeta.FindStatusCondition(pending.Status.Conditions, kueue.WorkloadQuotaReserved)
					g.Expect(condition).NotTo(gomega.BeNil())
					g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
					g.Expect(condition.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonWaitingForQuota))
					g.Expect(condition.Message).To(gomega.ContainSubstring("insufficient unused quota"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.When("both quota and topology capacity are insufficient", func() {
			ginkgo.BeforeEach(func() {
				quota = "8"
			})

			ginkgo.It("reports that the workload is waiting for quota", func() {
				behavioral.MustCreate(ctx, k8sClient, pending)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pending), pending)).To(gomega.Succeed())
					condition := apimeta.FindStatusCondition(pending.Status.Conditions, kueue.WorkloadQuotaReserved)
					g.Expect(condition).NotTo(gomega.BeNil())
					g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
					g.Expect(condition.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonWaitingForQuota))
					g.Expect(condition.Message).To(gomega.ContainSubstring("insufficient unused quota"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.When("a lower-priority workload can be preempted", func() {
			ginkgo.BeforeEach(func() {
				preemption = kueue.PreemptionPolicyLowerPriority
			})

			ginkgo.It("reports that the workload is waiting for preemption", func() {
				behavioral.MustCreate(ctx, k8sClient, pending)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pending), pending)).To(gomega.Succeed())
					condition := apimeta.FindStatusCondition(pending.Status.Conditions, kueue.WorkloadQuotaReserved)
					g.Expect(condition).NotTo(gomega.BeNil())
					g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
					g.Expect(condition.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads))
					g.Expect(condition.Message).To(gomega.ContainSubstring("Pending the preemption"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, holder)
			})
		})

		ginkgo.When("unadmitted workload observability is disabled", func() {
			ginkgo.BeforeEach(func() {
				observability = false
			})

			ginkgo.It("uses the legacy pending reason", func() {
				behavioral.MustCreate(ctx, k8sClient, pending)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pending), pending)).To(gomega.Succeed())
					condition := apimeta.FindStatusCondition(pending.Status.Conditions, kueue.WorkloadQuotaReserved)
					g.Expect(condition).NotTo(gomega.BeNil())
					g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
					g.Expect(condition.Reason).To(gomega.Equal("Pending"))
					g.Expect(condition.Message).To(gomega.ContainSubstring("topology \"wait-reason\""))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.Context("Topology and flavor configuration", func() {
		ginkgo.When("Delete Topology", func() {
			var (
				tasFlavor    *kueue.ResourceFlavor
				topology     *kueue.Topology
				clusterQueue *kueue.ClusterQueue
			)

			ginkgo.AfterEach(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
			})

			ginkgo.When("ResourceFlavor does not exist", func() {
				ginkgo.BeforeEach(func() {
					topology = utiltestingapi.MakeDefaultOneLevelTopology("topology")
					behavioral.MustCreate(ctx, k8sClient, topology)
				})

				ginkgo.It("should allow to delete topology", func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				})
			})

			ginkgo.When("ResourceFlavor exists", func() {
				ginkgo.BeforeEach(func() {
					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("topology").Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					topology = utiltestingapi.MakeDefaultOneLevelTopology("topology")
					behavioral.MustCreate(ctx, k8sClient, topology)

					clusterQueue = utiltestingapi.MakeClusterQueue("cq").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
								Resource(corev1.ResourceCPU, "5").
								Obj(),
						).Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)
				})

				ginkgo.It("should not allow to delete topology", func() {
					// A ClusterQueue is considered active only if its ResourceFlavors are present in the cache.
					// We need to wait for the ClusterQueue to ensure the ResourceFlavors are cached.
					ginkgo.By("waiting for the ClusterQueue to become active", func() {
						behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)
					})

					createdTopology := &kueue.Topology{}

					ginkgo.By("check topology has finalizer", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), createdTopology)).Should(gomega.Succeed())
							g.Expect(createdTopology.Finalizers).Should(gomega.ContainElement(kueue.ResourceInUseFinalizerName))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("delete topology", func() {
						gomega.Expect(k8sClient.Delete(ctx, topology)).Should(gomega.Succeed())
					})

					ginkgo.By("check topology still present", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), createdTopology)).Should(gomega.Succeed())
							g.Expect(createdTopology.Finalizers).Should(gomega.ContainElement(kueue.ResourceInUseFinalizerName))
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})
				})
			})
		})

		ginkgo.When("Negative scenarios for ResourceFlavor configuration", func() {
			ginkgo.It("should not allow to create ResourceFlavor with invalid topology name", func() {
				tasFlavor := utiltestingapi.MakeResourceFlavor("tas-flavor").
					NodeLabel("node-group", "tas").
					TopologyName("invalid topology name").Obj()
				gomega.Expect(k8sClient.Create(ctx, tasFlavor)).Should(gomega.HaveOccurred())
			})

			ginkgo.It("should not allow to create ResourceFlavor without any node labels", func() {
				tasFlavor := utiltestingapi.MakeResourceFlavor("tas-flavor").TopologyName("default").Obj()
				gomega.Expect(k8sClient.Create(ctx, tasFlavor)).Should(gomega.HaveOccurred())
			})
		})

		ginkgo.When("Updating ResourceFlavorSpec that defines TopologyName", func() {
			var tasFlavor *kueue.ResourceFlavor

			ginkgo.BeforeEach(func() {
				tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
					TopologyName("default").
					NodeLabel("node-group", "tas").
					NodeLabel("foo", "bar").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavor)
			})

			ginkgo.AfterEach(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
			})

			ginkgo.It("should not allow to update topologyName", func() {
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), tasFlavor)).To(gomega.Succeed())
				tasFlavor.Spec.TopologyName = new(kueue.TopologyReference("invalid"))
				gomega.Expect(k8sClient.Update(ctx, tasFlavor)).Should(gomega.HaveOccurred())
			})

			ginkgo.It("should not allow to unset topologyName", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var updated kueue.ResourceFlavor
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), &updated)).To(gomega.Succeed())
					updated.Spec.TopologyName = nil
					g.Expect(k8sClient.Update(ctx, &updated)).To(integration.BeInvalidErrorWithMessage("topologyName is immutable when topologyName is set"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.It("should not allow to remove all nodeLabels", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var updated kueue.ResourceFlavor
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), &updated)).To(gomega.Succeed())
					updated.Spec.NodeLabels = nil
					g.Expect(k8sClient.Update(ctx, &updated)).To(integration.BeInvalidErrorWithMessage("at least one nodeLabel is required when topology is set"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.It("should allow to update nodeTaints", func() {
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), tasFlavor)).To(gomega.Succeed())
				tasFlavor.Spec.NodeTaints = []corev1.Taint{{
					Key:    "foo",
					Value:  "bar",
					Effect: corev1.TaintEffectNoSchedule,
				}}
				gomega.Expect(k8sClient.Update(ctx, tasFlavor)).Should(gomega.Succeed())
			})

			ginkgo.It("should allow to update tolerations", func() {
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), tasFlavor)).To(gomega.Succeed())
				tasFlavor.Spec.Tolerations = []corev1.Toleration{
					{Key: "key1", Value: "value", Effect: corev1.TaintEffectNoSchedule, Operator: corev1.TolerationOpEqual}}
				gomega.Expect(k8sClient.Update(ctx, tasFlavor)).Should(gomega.Succeed())
			})

			ginkgo.It("should allow to update nodeLabels", func() {
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), tasFlavor)).To(gomega.Succeed())
				tasFlavor.Spec.NodeLabels = map[string]string{
					"tas-node": "true",
				}
				gomega.Expect(k8sClient.Update(ctx, tasFlavor)).Should(gomega.Succeed())
			})

			ginkgo.It("should allow to remove one of the nodeLabels", func() {
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), tasFlavor)).To(gomega.Succeed())
				tasFlavor.Spec.NodeLabels = map[string]string{
					"foo": "bar",
				}
				gomega.Expect(k8sClient.Update(ctx, tasFlavor)).Should(gomega.Succeed())
			})
		})

		ginkgo.When("Updating TAS ResourceFlavor tolerations", func() {
			var (
				node         *corev1.Node
				topology     *kueue.Topology
				tasFlavor    *kueue.ResourceFlavor
				clusterQueue *kueue.ClusterQueue
				localQueue   *kueue.LocalQueue
			)

			taint := corev1.Taint{
				Key:    "example.com/dedicated",
				Value:  "tas",
				Effect: corev1.TaintEffectNoSchedule,
			}
			toleration := corev1.Toleration{
				Key:      taint.Key,
				Operator: corev1.TolerationOpEqual,
				Value:    taint.Value,
				Effect:   taint.Effect,
			}

			ginkgo.BeforeEach(func() {
				node = testingnode.MakeNode("x1").
					Label("node-group", "tas").
					Label(corev1.LabelHostname, "x1").
					Taints(taint).
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj()
				integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*node})

				topology = utiltestingapi.MakeDefaultOneLevelTopology("default")
				behavioral.MustCreate(ctx, k8sClient, topology)

				tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
					NodeLabel("node-group", "tas").
					TopologyName(topology.Name).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavor)

				clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
						Resource(corev1.ResourceCPU, "3").
						Obj()).
					Obj()
				behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

				localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).
					ClusterQueue(clusterQueue.Name).
					Obj()
				behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, node, true)
			})

			ginkgo.It("should apply updates, requeue pending workloads, and preserve admitted usage", func() {
				makeWorkload := func(name, cpu string, podTolerations ...corev1.Toleration) *kueue.Workload {
					podSet := utiltestingapi.MakePodSet("worker", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, cpu)
					for _, podToleration := range podTolerations {
						podSet.Toleration(podToleration)
					}
					return utiltestingapi.MakeWorkload(name, ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*podSet.Obj()).
						Obj()
				}
				updateTolerations := func(tolerations ...corev1.Toleration) {
					ginkgo.GinkgoHelper()
					gomega.Eventually(func(g gomega.Gomega) {
						var updatedFlavor kueue.ResourceFlavor
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), &updatedFlavor)).To(gomega.Succeed())
						updatedFlavor.Spec.Tolerations = tolerations
						g.Expect(k8sClient.Update(ctx, &updatedFlavor)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				}

				ginkgo.By("creating a workload that cannot tolerate the node taint", func() {
					wl1 := makeWorkload("wl1", "1")
					behavioral.MustCreate(ctx, k8sClient, wl1)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl1)

					ginkgo.By("adding the toleration and verifying the pending workload is retried")
					updateTolerations(toleration)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)

					ginkgo.By("creating a capacity probe with its own toleration")
					capacityProbe := makeWorkload("capacity-probe", "2", toleration)
					behavioral.MustCreate(ctx, k8sClient, capacityProbe)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, capacityProbe)

					ginkgo.By("removing the flavor toleration without losing admitted usage")
					metrics.AdmissionAttemptsTotal.Reset()
					updateTolerations()
					behavioral.ExpectPendingAdmissionAttempts(1, ">=")
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, capacityProbe)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, capacityProbe, true)

					ginkgo.By("verifying future workloads no longer tolerate the taint")
					wl2 := makeWorkload("wl2", "1")
					behavioral.MustCreate(ctx, k8sClient, wl2)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)

					ginkgo.By("restoring the toleration and verifying the workload is retried")
					updateTolerations(toleration)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)

					ginkgo.By("verifying both admitted workloads still account for the full node capacity")
					wl3 := makeWorkload("wl3", "1")
					behavioral.MustCreate(ctx, k8sClient, wl3)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl3)
				})
			})
		})

		ginkgo.When("Updating TAS ResourceFlavor nodeTaints", func() {
			var (
				node         *corev1.Node
				topology     *kueue.Topology
				tasFlavor    *kueue.ResourceFlavor
				clusterQueue *kueue.ClusterQueue
				localQueue   *kueue.LocalQueue
			)

			taint := corev1.Taint{
				Key:    "example.com/dedicated",
				Value:  "tas",
				Effect: corev1.TaintEffectNoSchedule,
			}

			ginkgo.BeforeEach(func() {
				node = testingnode.MakeNode("x1").
					Label("node-group", "tas").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj()
				integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*node})

				topology = utiltestingapi.MakeDefaultOneLevelTopology("default")
				behavioral.MustCreate(ctx, k8sClient, topology)

				tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
					NodeLabel("node-group", "tas").
					TopologyName(topology.Name).
					Taint(taint).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavor)

				clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
						Resource(corev1.ResourceCPU, "3").
						Obj()).
					Obj()
				behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

				localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).
					ClusterQueue(clusterQueue.Name).
					Obj()
				behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, node, true)
			})

			makeWorkload := func(name, cpu string) *kueue.Workload {
				return utiltestingapi.MakeWorkload(name, ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet("worker", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, cpu).
						Obj()).
					Obj()
			}
			removeNodeTaints := func() {
				ginkgo.GinkgoHelper()
				gomega.Eventually(func(g gomega.Gomega) {
					var updatedFlavor kueue.ResourceFlavor
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), &updatedFlavor)).To(gomega.Succeed())
					updatedFlavor.Spec.NodeTaints = nil
					g.Expect(k8sClient.Update(ctx, &updatedFlavor)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			ginkgo.It("should requeue pending workloads when nodeTaints are removed", func() {
				wl1 := makeWorkload("wl1", "1")
				ginkgo.By("creating a workload that cannot tolerate the flavor nodeTaints", func() {
					behavioral.MustCreate(ctx, k8sClient, wl1)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl1)
				})

				ginkgo.By("removing the flavor nodeTaints", removeNodeTaints)

				ginkgo.By("verifying a differently-shaped workload created after the update is admitted", func() {
					wl2 := makeWorkload("wl2", "500m")
					behavioral.MustCreate(ctx, k8sClient, wl2)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
				})

				ginkgo.By("verifying the pending workload is retried and admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
				})
			})

			ginkgo.It("should schedule workloads created after nodeTaints are removed", func() {
				wl1 := makeWorkload("wl1", "1")
				ginkgo.By("creating a workload that cannot tolerate the flavor nodeTaints", func() {
					behavioral.MustCreate(ctx, k8sClient, wl1)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl1)
				})

				ginkgo.By("removing the flavor nodeTaints", removeNodeTaints)

				ginkgo.By("verifying an identically-shaped workload created after the update is admitted", func() {
					wl2 := makeWorkload("wl2", "1")
					behavioral.MustCreate(ctx, k8sClient, wl2)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
				})

				ginkgo.By("verifying the pending workload is also retried and admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
				})
			})
		})

		ginkgo.When("Updating Topology levels", func() {
			var (
				nodes      []corev1.Node
				topology   *kueue.Topology
				tasFlavor  *kueue.ResourceFlavor
				cq         *kueue.ClusterQueue
				localQueue *kueue.LocalQueue
			)

			ginkgo.BeforeEach(func() {
				nodes = []corev1.Node{
					*testingnode.MakeNode("y1").
						Label("node-group", "tas").
						Label("cloud.provider.com/rack", "r1").
						Label("cloud.provider.com/block", "b1").
						Label("cloud.provider.com/zone", "z1").
						Label(corev1.LabelHostname, "y1").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:  resource.MustParse("2"),
							corev1.ResourcePods: resource.MustParse("10"),
						}).
						Ready().
						Obj(),
					*testingnode.MakeNode("y2").
						Label("node-group", "tas").
						Label("cloud.provider.com/rack", "r2").
						Label("cloud.provider.com/block", "b2").
						Label(corev1.LabelHostname, "y2").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:  resource.MustParse("2"),
							corev1.ResourcePods: resource.MustParse("10"),
						}).
						Ready().
						Obj(),
				}
				integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

				topology = utiltestingapi.MakeTopology("levels-topology").
					Levels("cloud.provider.com/rack", corev1.LabelHostname).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, topology)

				tasFlavor = utiltestingapi.MakeResourceFlavor("levels-tas-flavor").
					NodeLabel("node-group", "tas").
					TopologyName(topology.Name).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavor)

				cq = utiltestingapi.MakeClusterQueue("levels-cluster-queue").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
						Resource(corev1.ResourceCPU, "6").
						Obj()).
					Obj()
				behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

				localQueue = utiltestingapi.MakeLocalQueue("levels-local-queue", ns.Name).
					ClusterQueue(cq.Name).
					Obj()
				behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				for i := range nodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
				}
			})

			updateLevels := func(levels ...string) error {
				var updated kueue.Topology
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), &updated); err != nil {
					return err
				}
				updated.Spec.Levels = make([]kueue.TopologyLevel, len(levels))
				for i, level := range levels {
					updated.Spec.Levels[i] = kueue.TopologyLevel{NodeLabel: level}
				}
				return k8sClient.Update(ctx, &updated)
			}

			makeHostnameWorkload := func(name, cpu string) *kueue.Workload {
				podSet := utiltestingapi.MakePodSet("worker", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, cpu)
				return utiltestingapi.MakeWorkload(name, ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*podSet.Obj()).
					Obj()
			}

			ginkgo.It("should allow mutating levels only when hostname stays the lowest level", func() {
				ginkgo.By("renaming a middle level with hostname lowest before and after", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(updateLevels("cloud.provider.com/block", corev1.LabelHostname)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("rejecting an update that drops the hostname level", func() {
					// Eventually: a conflict with the reconciler adding the finalizer
					// must be retried until the CEL rejection itself is observed.
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(updateLevels("cloud.provider.com/block")).
							To(gomega.MatchError(gomega.ContainSubstring("levels are mutable only when")))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("rejecting any update of a topology whose lowest level is not hostname", func() {
					rackOnly := utiltestingapi.MakeTopology("rack-only").
						Levels("cloud.provider.com/rack").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, rackOnly)
					gomega.Eventually(func(g gomega.Gomega) {
						var updated kueue.Topology
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rackOnly), &updated)).To(gomega.Succeed())
						updated.Spec.Levels = []kueue.TopologyLevel{{NodeLabel: "cloud.provider.com/block"}}
						g.Expect(k8sClient.Update(ctx, &updated)).
							To(gomega.MatchError(gomega.ContainSubstring("levels are mutable only when")))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rackOnly, true)
				})
			})

			ginkgo.It("should requeue a workload pending on a missing level after the level is added", func() {
				podSet := utiltestingapi.MakePodSet("worker", 1).
					RequiredTopologyRequest("cloud.provider.com/block").
					Request(corev1.ResourceCPU, "1")
				wl := utiltestingapi.MakeWorkload("wl-block", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*podSet.Obj()).
					Obj()

				ginkgo.By("creating a workload requiring a level absent from the topology", func() {
					behavioral.MustCreate(ctx, k8sClient, wl)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
				})

				ginkgo.By("adding the missing level to the topology", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(updateLevels("cloud.provider.com/block", "cloud.provider.com/rack", corev1.LabelHostname)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("verifying the pending workload is retried and admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
				})
			})

			ginkgo.It("should preserve admitted usage when a middle level is renamed", func() {
				wl1 := makeHostnameWorkload("wl1", "1")
				ginkgo.By("admitting a workload under the original levels", func() {
					behavioral.MustCreate(ctx, k8sClient, wl1)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
				})

				ginkgo.By("renaming the middle level", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(updateLevels("cloud.provider.com/block", corev1.LabelHostname)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				wl2 := makeHostnameWorkload("wl2", "2")
				ginkgo.By("admitting a workload that only fits on the untouched node", func() {
					behavioral.MustCreate(ctx, k8sClient, wl2)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
				})

				wl3 := makeHostnameWorkload("wl3", "2")
				ginkgo.By("verifying capacity consumed before the rename is still accounted", func() {
					// One node has 1 CPU left (wl1) and the other is full (wl2): if
					// wl1's usage had been dropped on the rename, wl3 would fit.
					behavioral.MustCreate(ctx, k8sClient, wl3)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl3)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
				})
			})

			ginkgo.It("should maintain usage when a level above hostname is removed", func() {
				wlA := makeHostnameWorkload("wl-a", "2")
				wlB := makeHostnameWorkload("wl-b", "2")
				ginkgo.By("admitting workloads taking all node capacity under the original levels", func() {
					behavioral.MustCreate(ctx, k8sClient, wlA)
					behavioral.MustCreate(ctx, k8sClient, wlB)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA, wlB)
				})

				ginkgo.By("removing the rack level", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(updateLevels(corev1.LabelHostname)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				wlC := makeHostnameWorkload("wl-c", "1")
				ginkgo.By("verifying a new workload remains blocked by the carried-over usage", func() {
					behavioral.MustCreate(ctx, k8sClient, wlC)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlC)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA, wlB)
				})
			})

			ginkgo.It("should not evict an admitted workload that would violate a newly added level", func() {
				ginkgo.By("reducing the topology to hostname only", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(updateLevels(corev1.LabelHostname)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				extraNode := testingnode.MakeNode("y3").
					Label("node-group", "tas").
					Label("cloud.provider.com/rack", "r1").
					Label("cloud.provider.com/block", "b1").
					Label(corev1.LabelHostname, "y3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj()
				integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*extraNode})
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, extraNode, true)
				})

				spanPodSet := utiltestingapi.MakePodSet("worker", 2).
					PreferredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "2")
				wlSpan := utiltestingapi.MakeWorkload("wl-span", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*spanPodSet.Obj()).
					Obj()
				ginkgo.By("admitting a workload that spans both racks under hostname-only levels", func() {
					behavioral.MustCreate(ctx, k8sClient, wlSpan)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlSpan)
				})

				ginkgo.By("adding the rack level", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(updateLevels("cloud.provider.com/rack", corev1.LabelHostname)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("verifying the spanning workload is not evicted", func() {
					// Consistently: a final admitted check alone would also pass if the
					// workload was evicted and quickly re-admitted.
					gomega.Consistently(func(g gomega.Gomega) {
						var updated kueue.Workload
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlSpan), &updated)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(&updated)).To(gomega.BeTrue())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				rackPodSet := utiltestingapi.MakePodSet("worker", 1).
					RequiredTopologyRequest("cloud.provider.com/rack").
					Request(corev1.ResourceCPU, "1")
				wlSmall := utiltestingapi.MakeWorkload("wl-small", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*rackPodSet.Obj()).
					Obj()
				ginkgo.By("admitting a small workload next to it within one rack", func() {
					behavioral.MustCreate(ctx, k8sClient, wlSmall)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlSmall)
				})
			})

			ginkgo.It("should keep admitted workloads and block new nominations for a removed level", func() {
				makeRackWorkload := func(name string) *kueue.Workload {
					podSet := utiltestingapi.MakePodSet("worker", 1).
						RequiredTopologyRequest("cloud.provider.com/rack").
						Request(corev1.ResourceCPU, "1")
					return utiltestingapi.MakeWorkload(name, ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*podSet.Obj()).
						Obj()
				}

				wlRack := makeRackWorkload("wl-rack")
				ginkgo.By("admitting a workload requiring the rack level", func() {
					behavioral.MustCreate(ctx, k8sClient, wlRack)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlRack)
				})

				ginkgo.By("removing the rack level", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(updateLevels(corev1.LabelHostname)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("verifying the admitted workload is not disturbed", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						var updated kueue.Workload
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlRack), &updated)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(&updated)).To(gomega.BeTrue())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				wlRack2 := makeRackWorkload("wl-rack-2")
				ginkgo.By("verifying a new workload requiring the removed level cannot be nominated", func() {
					behavioral.MustCreate(ctx, k8sClient, wlRack2)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlRack2)
				})
			})

			ginkgo.It("should evict a workload whose required level was removed when its node fails", func() {
				podSet := utiltestingapi.MakePodSet("worker", 1).
					RequiredTopologyRequest("cloud.provider.com/rack").
					Request(corev1.ResourceCPU, "1")
				wl := utiltestingapi.MakeWorkload("wl-replace", ns.Name).
					OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "owner-job", "owner-job-uid").
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*podSet.Obj()).
					Obj()

				var admittedNode string
				ginkgo.By("admitting a workload requiring the rack level", func() {
					behavioral.MustCreate(ctx, k8sClient, wl)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					for req := range utiltas.InternalSeqFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment) {
						admittedNode = req.Values[len(req.Values)-1]
						break
					}
					gomega.Expect(admittedNode).NotTo(gomega.BeEmpty())
				})

				ginkgo.By("removing the rack level", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(updateLevels(corev1.LabelHostname)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("making the admitted node NotReady to trigger node replacement", func() {
					var nodeToUpdate corev1.Node
					gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: admittedNode}, &nodeToUpdate)).To(gomega.Succeed())
					behavioral.SetNodeCondition(ctx, k8sClient, &nodeToUpdate, &corev1.NodeCondition{
						Type:               corev1.NodeReady,
						Status:             corev1.ConditionFalse,
						LastTransitionTime: metav1.Now(),
					})
				})

				ginkgo.By("verifying the workload is evicted rather than silently kept on the failed node", func() {
					// The replacement cannot be computed: the flavor no longer has the
					// requested level, so the assigner rejects it before a replacement
					// domain is looked up. The workload is evicted for node failures
					// instead of staying pinned to the failed node.
					gomega.Eventually(func(g gomega.Gomega) {
						var updated kueue.Workload
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updated)).To(gomega.Succeed())
						cond := apimeta.FindStatusCondition(updated.Status.Conditions, kueue.WorkloadEvicted)
						g.Expect(cond).NotTo(gomega.BeNil())
						g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadEvictedDueToNodeFailures))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("should shrink capacity to labeled nodes when a partially labeled level is added", func() {
				ginkgo.By("adding a zone level that only one node carries", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(updateLevels("cloud.provider.com/zone", "cloud.provider.com/rack", corev1.LabelHostname)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				wlZoneA := makeHostnameWorkload("wl-zone-a", "2")
				ginkgo.By("admitting a workload that fits on the labeled node", func() {
					behavioral.MustCreate(ctx, k8sClient, wlZoneA)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlZoneA)
				})

				wlZoneB := makeHostnameWorkload("wl-zone-b", "1")
				ginkgo.By("verifying capacity of unlabeled nodes is not usable", func() {
					behavioral.MustCreate(ctx, k8sClient, wlZoneB)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlZoneB)
				})

				ginkgo.By("labeling the remaining node completes the migration", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						var node corev1.Node
						g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "y2"}, &node)).To(gomega.Succeed())
						node.Labels["cloud.provider.com/zone"] = "z2"
						g.Expect(k8sClient.Update(ctx, &node)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlZoneB)
				})
			})
		})

		ginkgo.When("Updating TAS ResourceFlavor nodeLabels", func() {
			var (
				nodes       []corev1.Node
				topology    *kueue.Topology
				tasFlavorA  *kueue.ResourceFlavor
				tasFlavorB  *kueue.ResourceFlavor
				cqA         *kueue.ClusterQueue
				cqB         *kueue.ClusterQueue
				localQueueA *kueue.LocalQueue
				localQueueB *kueue.LocalQueue
			)

			ginkgo.BeforeEach(func() {
				nodes = []corev1.Node{
					*testingnode.MakeNode("x1").
						Label("node-group", "tas-a").
						Label("region", "all").
						Label(corev1.LabelHostname, "x1").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:  resource.MustParse("2"),
							corev1.ResourcePods: resource.MustParse("10"),
						}).
						Ready().
						Obj(),
					*testingnode.MakeNode("x2").
						Label("node-group", "tas-b").
						Label("region", "all").
						Label(corev1.LabelHostname, "x2").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:  resource.MustParse("2"),
							corev1.ResourcePods: resource.MustParse("10"),
						}).
						Ready().
						Obj(),
				}
				integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

				topology = utiltestingapi.MakeDefaultOneLevelTopology("default")
				behavioral.MustCreate(ctx, k8sClient, topology)

				tasFlavorA = utiltestingapi.MakeResourceFlavor("tas-flavor-a").
					NodeLabel("node-group", "tas-a").
					TopologyName(topology.Name).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavorA)

				tasFlavorB = utiltestingapi.MakeResourceFlavor("tas-flavor-b").
					NodeLabel("node-group", "tas-b").
					TopologyName(topology.Name).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavorB)

				cqA = utiltestingapi.MakeClusterQueue("cluster-queue-a").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavorA.Name).
						Resource(corev1.ResourceCPU, "4").
						Obj()).
					Obj()
				behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cqA)

				cqB = utiltestingapi.MakeClusterQueue("cluster-queue-b").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavorB.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj()).
					Obj()
				behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cqB)

				localQueueA = utiltestingapi.MakeLocalQueue("local-queue-a", ns.Name).
					ClusterQueue(cqA.Name).
					Obj()
				localQueueB = utiltestingapi.MakeLocalQueue("local-queue-b", ns.Name).
					ClusterQueue(cqB.Name).
					Obj()
				behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueueA, localQueueB)
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueueA)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueueB)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqA, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqB, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavorA, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavorB, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				for i := range nodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
				}
			})

			makeWorkload := func(name string, lq *kueue.LocalQueue, cpu string) *kueue.Workload {
				podSet := utiltestingapi.MakePodSet("worker", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, cpu)
				return utiltestingapi.MakeWorkload(name, ns.Name).
					Queue(kueue.LocalQueueName(lq.Name)).
					PodSets(*podSet.Obj()).
					Obj()
			}

			updateNodeLabels := func(flavor *kueue.ResourceFlavor, nodeLabels map[string]string) {
				ginkgo.GinkgoHelper()
				gomega.Eventually(func(g gomega.Gomega) {
					var updatedFlavor kueue.ResourceFlavor
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(flavor), &updatedFlavor)).To(gomega.Succeed())
					updatedFlavor.Spec.NodeLabels = nodeLabels
					g.Expect(k8sClient.Update(ctx, &updatedFlavor)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			expectAdmittedOnNode := func(wl *kueue.Workload, hostname string) {
				ginkgo.GinkgoHelper()
				expected := utiltas.V1Beta2From(&utiltas.TopologyAssignment{
					Levels:  []string{corev1.LabelHostname},
					Domains: []utiltas.TopologyDomainAssignment{{Count: 1, Values: []string{hostname}}},
				})
				gomega.Eventually(func(g gomega.Gomega) {
					var updated kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updated)).To(gomega.Succeed())
					g.Expect(updated.Status.Admission).NotTo(gomega.BeNil())
					g.Expect(updated.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
					g.Expect(updated.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.BeComparableTo(expected))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			ginkgo.It("should requeue pending workloads and preserve admitted usage and assignments", func() {
				wl1 := makeWorkload("wl1", localQueueA, "1")
				ginkgo.By("admitting a workload on the original node set", func() {
					behavioral.MustCreate(ctx, k8sClient, wl1)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					expectAdmittedOnNode(wl1, "x1")
				})

				wl2 := makeWorkload("wl2", localQueueA, "2")
				ginkgo.By("creating a workload that does not fit on the original node set", func() {
					behavioral.MustCreate(ctx, k8sClient, wl2)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
				})

				ginkgo.By("pointing the flavor nodeLabels at the other node group", func() {
					updateNodeLabels(tasFlavorA, map[string]string{"node-group": "tas-b"})
				})

				ginkgo.By("verifying the pending workload is retried and admitted on the new node set", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
					expectAdmittedOnNode(wl2, "x2")
				})

				ginkgo.By("verifying the admitted workload keeps its assignment and reservation", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					expectAdmittedOnNode(wl1, "x1")
				})

				ginkgo.By("verifying capacity of out-of-scope nodes is no longer admissible", func() {
					// x2 is fully used by wl2 and x1 is out of the flavor's scope, so
					// its remaining physical capacity must not admit new workloads.
					wl3 := makeWorkload("wl3", localQueueA, "1")
					behavioral.MustCreate(ctx, k8sClient, wl3)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl3)
				})
			})

			ginkgo.It("should not double-count usage of a workload admitted on an overlapping flavor", func() {
				wlA := makeWorkload("wl-a", localQueueA, "1")
				ginkgo.By("admitting a workload via flavor A on its node", func() {
					behavioral.MustCreate(ctx, k8sClient, wlA)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA)
					expectAdmittedOnNode(wlA, "x1")
				})

				wlB1 := makeWorkload("wl-b1", localQueueB, "2")
				ginkgo.By("filling flavor B's original node", func() {
					behavioral.MustCreate(ctx, k8sClient, wlB1)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB1)
					expectAdmittedOnNode(wlB1, "x2")
				})

				ginkgo.By("extending flavor B to also cover flavor A's node", func() {
					updateNodeLabels(tasFlavorB, map[string]string{"region": "all"})
				})

				wlB2 := makeWorkload("wl-b2", localQueueB, "1")
				ginkgo.By("verifying the capacity left by flavor A's workload is admissible exactly once", func() {
					// x1 has 1 CPU free (2 minus wl-a's 1). If wl-a's usage were
					// double-counted after the extension, x1 would appear full and
					// wl-b2 would stay pending.
					behavioral.MustCreate(ctx, k8sClient, wlB2)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlB2)
					expectAdmittedOnNode(wlB2, "x1")
				})

				wlB3 := makeWorkload("wl-b3", localQueueB, "1")
				ginkgo.By("verifying flavor A's usage still counts against the shared node", func() {
					// Both nodes are now full (x1: wl-a + wl-b2, x2: wl-b1). If
					// wl-a's usage were invisible to flavor B, x1 would appear to
					// have capacity left and wl-b3 would be admitted.
					behavioral.MustCreate(ctx, k8sClient, wlB3)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlB3)
				})
			})
		})

		ginkgo.When("non-TAS pod exists", func() {
			var (
				nodes        []corev1.Node
				tasFlavor    *kueue.ResourceFlavor
				topology     *kueue.Topology
				localQueue   *kueue.LocalQueue
				clusterQueue *kueue.ClusterQueue
			)

			expectPhysicalNodeCapacity := func(cpu, pods string) {
				ginkgo.GinkgoHelper()
				// Pod creation does not wait for the PodUsage reconciler. Observe
				// its accounting before allowing a competing Workload to schedule.
				gomega.Eventually(func(g gomega.Gomega) {
					snapshot, err := schedulerCache.Snapshot(ctx)
					g.Expect(err).NotTo(gomega.HaveOccurred())
					cq := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))
					g.Expect(cq).NotTo(gomega.BeNil())
					flavor := cq.TASFlavors[kueue.ResourceFlavorReference(tasFlavor.Name)]
					g.Expect(flavor).NotTo(gomega.BeNil())
					capacity, err := flavor.SerializeFreeCapacityPerDomain()
					g.Expect(err).NotTo(gomega.HaveOccurred())
					var domains map[string]struct {
						FreeCapacity map[string]string `json:"freeCapacity"`
					}
					g.Expect(json.Unmarshal([]byte(capacity), &domains)).To(gomega.Succeed())
					// A rack-level reservation need not reduce the leaf's capacity;
					// the bound Pod's physical usage must be observed on the node.
					g.Expect(domains["node1"].FreeCapacity).To(gomega.Equal(map[string]string{"cpu": cpu, "pods": pods}))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			ginkgo.BeforeEach(func() {
				nodes = []corev1.Node{
					*testingnode.MakeNode("node1").
						Label("node-group", "tas").
						Label(utiltesting.DefaultBlockTopologyLevel, "b1").
						Label(utiltesting.DefaultRackTopologyLevel, "r1").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:  resource.MustParse("1"),
							corev1.ResourcePods: resource.MustParse("3"),
						}).
						Ready().
						Obj(),
				}
				integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

				topology = utiltestingapi.MakeDefaultTwoLevelTopology("default")
				behavioral.MustCreate(ctx, k8sClient, topology)

				tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
					NodeLabel("node-group", "tas").
					TopologyName("default").Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavor)

				clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "999").Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, clusterQueue)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

				localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, localQueue)
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				for _, node := range nodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
				}
			})

			ginkgo.It("non-TAS pod terminates, releasing capacity", func() {
				var wl *kueue.Workload
				var nonTasPod *corev1.Pod

				ginkgo.By("create a non-TAS pod which consumes the node's capacity", func() {
					nonTasPod = testingpod.MakePod("pod", ns.Name).
						Request(corev1.ResourceCPU, "1").
						NodeName("node1").
						TerminationGracePeriod(0).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, nonTasPod)
					expectPhysicalNodeCapacity("0", "2")
				})

				ginkgo.By("create a workload which requires the node's capacity", func() {
					wl = utiltestingapi.MakeWorkload("wl", ns.Name).
						Queue("local-queue").
						Request(corev1.ResourceCPU, "1").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)

					ginkgo.By("verify the workload is not admitted", func() {
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
						}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})
				})

				ginkgo.By("terminate the non-TAS pod", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nonTasPod), nonTasPod)).To(gomega.Succeed())
						integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, nonTasPod)
						g.Expect(k8sClient.Update(ctx, nonTasPod)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("expect TAS pod to admit", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
					behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
				})
			})

			ginkgo.It("non-TAS pod is deleted, releasing capacity", func() {
				var wl *kueue.Workload
				var nonTasPod *corev1.Pod

				ginkgo.By("creating a non-TAS pod which consumes the node's capacity", func() {
					nonTasPod = testingpod.MakePod("pod", ns.Name).
						Request(corev1.ResourceCPU, "1").
						NodeName("node1").
						TerminationGracePeriod(0).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, nonTasPod)
					expectPhysicalNodeCapacity("0", "2")
				})

				ginkgo.By("creating a workload which requires the node's capacity", func() {
					wl = utiltestingapi.MakeWorkload("wl", ns.Name).
						Queue("local-queue").
						Request(corev1.ResourceCPU, "1").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)
				})

				ginkgo.By("verify the workload is not admitted", func() {
					behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
					}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.By("delete the non-TAS pod", func() {
					behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, k8sClient, nonTasPod, true, 60*time.Second)
				})

				ginkgo.By("expect TAS pod to admit", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
					behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
				})
			})

			ginkgo.It("uses reservation-only accounting when residual Pod accounting is disabled", func() {
				oldWl := utiltestingapi.MakeWorkload("old-wl", ns.Name).
					Queue("local-queue").Request(corev1.ResourceCPU, "1").Obj()
				behavioral.MustCreate(ctx, k8sClient, oldWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, oldWl)
				oldPod := testingpod.MakePod("old-pod", ns.Name).NodeName("node1").
					TerminationGracePeriod(0).Request(corev1.ResourceCPU, "1").
					Annotation(kueue.WorkloadAnnotation, oldWl.Name).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").Obj()
				behavioral.MustCreate(ctx, k8sClient, oldPod)
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, oldPod)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(oldWl), oldWl)).To(gomega.Succeed())
					oldWl.Spec.Active = new(false)
					g.Expect(k8sClient.Update(ctx, oldWl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.ReservingWorkloads).To(gomega.BeZero())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				newWl := utiltestingapi.MakeWorkload("new-wl", ns.Name).
					Queue("local-queue").Request(corev1.ResourceCPU, "1").Obj()
				// Observe the real Pod event before disabling accounting. This
				// also proves that gate-off ignores already-populated cache data.
				expectPhysicalNodeCapacity("0", "2")
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASResidualPodAccounting, false)
				behavioral.MustCreate(ctx, k8sClient, newWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, newWl)
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(oldPod), oldPod)).To(gomega.Succeed())
				gomega.Expect(oldPod.Spec.NodeName).To(gomega.Equal("node1"))
				gomega.Expect(oldPod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
				// Restore accounting before deleting the seeded Pod so its event
				// clears the physical cache, rather than leaving data hidden by
				// the gate.
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASResidualPodAccounting, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, oldPod, true)
				expectPhysicalNodeCapacity("1", "3")
			})

			ginkgo.It("keeps capacity occupied by a bound TAS pod after its Workload is deactivated", func() {
				oldWl := utiltestingapi.MakeWorkload("old-wl", ns.Name).
					Queue("local-queue").
					Request(corev1.ResourceCPU, "1").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, oldWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, oldWl)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.ReservingWorkloads).To(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				oldPod := testingpod.MakePod("old-pod", ns.Name).
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					TerminationGracePeriod(0).
					Request(corev1.ResourceCPU, "1").
					Annotation(kueue.WorkloadAnnotation, oldWl.Name).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, oldPod)
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, oldPod)

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(oldWl), oldWl)).To(gomega.Succeed())
					oldWl.Spec.Active = new(false)
					g.Expect(k8sClient.Update(ctx, oldWl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.ReservingWorkloads).To(gomega.BeZero())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(oldPod), oldPod)).To(gomega.Succeed())
				gomega.Expect(oldPod.Spec.NodeName).To(gomega.Equal("node1"))
				gomega.Expect(oldPod.Status.Phase).To(gomega.Equal(corev1.PodRunning))

				expectPhysicalNodeCapacity("0", "2")
				newWl := utiltestingapi.MakeWorkload("new-wl", ns.Name).
					Queue("local-queue").
					Request(corev1.ResourceCPU, "1").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, newWl)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, newWl)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(newWl), newWl)).To(gomega.Succeed())
					cond := apimeta.FindStatusCondition(newWl.Status.Conditions, kueue.WorkloadQuotaReserved)
					g.Expect(cond).NotTo(gomega.BeNil())
					g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
					g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads))
					g.Expect(cond.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(newWl), newWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(newWl)).To(gomega.BeFalse())
				}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

				behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, k8sClient, oldPod, true, 60*time.Second)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, newWl)
			})

			ginkgo.It("keeps capacity occupied by a terminating TAS pod after its Workload finishes", func() {
				oldWl := utiltestingapi.MakeWorkload("finished-wl", ns.Name).
					Queue("local-queue").
					Request(corev1.ResourceCPU, "1").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, oldWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, oldWl)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.ReservingWorkloads).To(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				oldPod := testingpod.MakePod("terminating-tas-pod", ns.Name).
					NodeName("node1").
					Request(corev1.ResourceCPU, "1").
					TerminationGracePeriod(0).
					Annotation(kueue.WorkloadAnnotation, oldWl.Name).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Finalizer("kueue.sigs.k8s.io/test-finalizer").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, oldPod)
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, oldPod)
				integration.FinishWorkloads(ctx, k8sClient, oldWl)
				gomega.Expect(k8sClient.Delete(ctx, oldPod)).To(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(oldPod), oldPod)).To(gomega.Succeed())
					g.Expect(oldPod.DeletionTimestamp).NotTo(gomega.BeNil())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.ReservingWorkloads).To(gomega.BeZero())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(oldPod.Spec.NodeName).To(gomega.Equal("node1"))
				gomega.Expect(oldPod.Status.Phase).To(gomega.Equal(corev1.PodRunning))

				newWl := utiltestingapi.MakeWorkload("new-wl", ns.Name).
					Queue("local-queue").
					Request(corev1.ResourceCPU, "1").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, newWl)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, newWl)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(newWl), newWl)).To(gomega.Succeed())
					cond := apimeta.FindStatusCondition(newWl.Status.Conditions, kueue.WorkloadQuotaReserved)
					g.Expect(cond).NotTo(gomega.BeNil())
					g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
					g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads))
					g.Expect(cond.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(newWl), newWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(newWl)).To(gomega.BeFalse())
				}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(oldPod), oldPod)).To(gomega.Succeed())
					oldPod.Finalizers = nil
					g.Expect(k8sClient.Update(ctx, oldPod)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, newWl)
			})

			ginkgo.It("requeues a pending workload when a TAS pod becomes covered by a reservation", func() {
				reservedWl := utiltestingapi.MakeWorkload("reserved-wl", ns.Name).
					Queue("local-queue").
					Request(corev1.ResourceCPU, "400m").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, reservedWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, reservedWl)

				pod := testingpod.MakePod("tas-pod", ns.Name).
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "400m").
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, pod)

				pendingWl := utiltestingapi.MakeWorkload("pending-wl", ns.Name).
					Queue("local-queue").
					Request(corev1.ResourceCPU, "500m").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, pendingWl)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, pendingWl)
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pendingWl), pendingWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(pendingWl)).To(gomega.BeFalse())
				}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
					if pod.Annotations == nil {
						pod.Annotations = make(map[string]string)
					}
					pod.Annotations[kueue.WorkloadAnnotation] = reservedWl.Name
					g.Expect(k8sClient.Update(ctx, pod)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pendingWl)
			})

			ginkgo.It("Non-TAS pod has no node assignment", func() {
				var wl *kueue.Workload
				var nonTasPod *corev1.Pod
				ginkgo.By("creating a non-TAS pod without assignment", func() {
					nonTasPod = testingpod.MakePod("pod", ns.Name).
						Request(corev1.ResourceCPU, "1").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, nonTasPod)
				})

				ginkgo.By("creating a workload which requires the node's capacity", func() {
					wl = utiltestingapi.MakeWorkload("wl", ns.Name).
						Queue("local-queue").
						Request(corev1.ResourceCPU, "1").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)
				})

				ginkgo.By("expect TAS pod to admit", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
					behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
				})
			})

			ginkgo.It("workload gets scheduled as the usage of TAS pods and workloads is not double-counted", func() {
				var wl1, wl2 *kueue.Workload

				ginkgo.By("create a workload which requires the node's capacity", func() {
					wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
						Queue("local-queue").
						Request(corev1.ResourceCPU, "400m").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl1)
				})

				ginkgo.By("verify the first workload is admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
				})

				ginkgo.By("create a TAS pod belonging to the admitted workload", func() {
					// We manually create the pod because job controllers don't run in integration tests.
					// The pod must have a TAS annotation to be identified as such by the controller.
					tasPod := testingpod.MakePod("tas-pod", ns.Name).
						NodeName("node1").
						StatusPhase(corev1.PodRunning).
						Request(corev1.ResourceCPU, "400m").
						Annotation(kueue.WorkloadAnnotation, wl1.Name).
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, tasPod)
				})

				ginkgo.By("create another workload which requires the remaining node's capacity", func() {
					wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
						Queue("local-queue").
						Request(corev1.ResourceCPU, "500m").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl2)
				})

				ginkgo.By("expect second workload to admit", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)
					behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 2)
				})
			})

			ginkgo.It("non-TAS pod terminating; capacity not released", func() {
				var wl *kueue.Workload
				var nonTasPod *corev1.Pod

				ginkgo.By("create a non-TAS pod which consumes the node's capacity", func() {
					nonTasPod = testingpod.MakePod("pod", ns.Name).
						Request(corev1.ResourceCPU, "1").
						NodeName("node1").
						StatusPhase(corev1.PodRunning).
						Finalizer("kueue.sigs.k8s.io/test-finalizer").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, nonTasPod)
				})

				ginkgo.By("create a workload which requires the node's capacity", func() {
					wl = utiltestingapi.MakeWorkload("wl", ns.Name).
						Queue("local-queue").
						Request(corev1.ResourceCPU, "1").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)

					ginkgo.By("verify the workload is not admitted", func() {
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
						}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})
				})

				ginkgo.By("delete the non-TAS pod", func() {
					gomega.Expect(k8sClient.Delete(ctx, nonTasPod)).To(gomega.Succeed())
				})

				ginkgo.By("verify the non-TAS pod has deletionTimestamp", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nonTasPod), nonTasPod)).To(gomega.Succeed())
						g.Expect(nonTasPod.DeletionTimestamp).NotTo(gomega.BeNil())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("Verify that the TAS-workload doesn't admit", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
					}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.By("cleanup: remove finalizer to let the pod delete", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(client.IgnoreNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(nonTasPod), nonTasPod))).Should(gomega.Succeed())
						nonTasPod.Finalizers = nil
						g.Expect(client.IgnoreNotFound(k8sClient.Update(ctx, nonTasPod))).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})
		})

		ginkgo.When("Workload without admission has pods with node selector", func() {
			var (
				node *corev1.Node
				wl   *kueue.Workload
				pod  *corev1.Pod
			)

			ginkgo.BeforeEach(func() {
				node = testingnode.MakeNode("node-test").
					Ready().
					Obj()
				integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*node})

				wl = utiltestingapi.MakeWorkload("wl-pending", ns.Name).
					Request(corev1.ResourceCPU, "1").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)

				pod = testingpod.MakePod("pod-with-selector", ns.Name).
					Annotation(kueue.WorkloadAnnotation, wl.Name).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					NodeSelector(corev1.LabelHostname, "node-test").
					StatusPhase(corev1.PodPending).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, pod)
			})

			ginkgo.AfterEach(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, node, true)
			})

			ginkgo.It("should mark stray pods as failed during node reconciliation", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(gomega.Succeed())
					node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{
						Key:    "trigger-reconcile",
						Value:  "true",
						Effect: corev1.TaintEffectNoSchedule,
					})
					g.Expect(k8sClient.Update(ctx, node)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				gomega.Eventually(func(g gomega.Gomega) {
					var fetchedPod corev1.Pod
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &fetchedPod)).To(gomega.Succeed())
					g.Expect(fetchedPod.Status.Phase).To(gomega.Equal(corev1.PodFailed))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("Single TAS Resource Flavor", func() {
		var (
			tasFlavor    *kueue.ResourceFlavor
			topology     *kueue.Topology
			localQueue   *kueue.LocalQueue
			clusterQueue *kueue.ClusterQueue
		)

		ginkgo.Context("Rack and hostname placement", func() {
			ginkgo.When("Nodes are created before test with rack being the lowest level", func() {
				var (
					nodes []corev1.Node
				)

				ginkgo.BeforeEach(func() {
					nodes = []corev1.Node{
						*testingnode.MakeNode("b1-r1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("b1-r2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("b2-r1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b2").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("b2-r2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b2").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					topology = utiltestingapi.MakeDefaultTwoLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
						Obj()
					behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("Should admit a previously inadmissible limits-only workload after another workload finishes", func() {
					ginkgo.By("Creating a blocker workload and waiting until it reserves most of the available GPU quota")
					blocker := utiltestingapi.MakeWorkload("blocker", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*utiltestingapi.MakePodSet("worker", 4).
						PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
						Obj()).Request(corev1.ResourceCPU, "1").Obj()
					behavioral.MustCreate(ctx, k8sClient, blocker)

					behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, blocker)
					behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)

					ginkgo.By("Creating a second workload with only limits so it becomes inadmissible while the blocker holds quota")
					limitsOnly := utiltestingapi.MakeWorkload("limits-only", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*utiltestingapi.MakePodSet("worker", 4).
						PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
						Obj()).Limit(corev1.ResourceCPU, "1").Obj()
					behavioral.MustCreate(ctx, k8sClient, limitsOnly)

					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, limitsOnly)
					behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)

					ginkgo.By("Marking the blocker workload as finished")
					integration.FinishWorkloads(ctx, k8sClient, blocker)

					ginkgo.By("Verifying that once quota is released, the previously inadmissible limits-only workload now reserves quota")
					behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, limitsOnly)

					behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
					behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
				})

				ginkgo.It("should not admit workload which does not fit to the required topology domain", func() {
					ginkgo.By("creating a workload which requires rack, but does not fit in any", func() {
						wl1 := utiltestingapi.MakeWorkload("wl1-inadmissible", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "2").Obj()
						wl1.Spec.PodSets[0].TopologyRequest = &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultRackTopologyLevel),
						}
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is inadmissible", func() {
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})
				})

				ginkgo.It("should admit workload which fits in a required topology domain", func() {
					var wl1, wl2, wl3, wl4 *kueue.Workload
					ginkgo.By("creating a workload which requires block and can fit", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl1.Spec.PodSets[0].Count = 2
						wl1.Spec.PodSets[0].TopologyRequest = &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultBlockTopologyLevel),
						}
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("verify admission for the workload1", func() {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{
									utiltesting.DefaultBlockTopologyLevel,
									utiltesting.DefaultRackTopologyLevel,
								},
								Domains: []utiltas.TopologyDomainAssignment{
									{
										Count: 1,
										Values: []string{
											"b1",
											"r1",
										},
									},
									{
										Count: 1,
										Values: []string{
											"b1",
											"r2",
										},
									},
								},
							}),
						))
					})

					ginkgo.By("creating the second workload to see it lands on another rack", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl2.Spec.PodSets[0].TopologyRequest = &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultRackTopologyLevel),
						}
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 2)
					})

					ginkgo.By("verify admission for the workload2", func() {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
						gomega.Expect(wl2.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{
									utiltesting.DefaultBlockTopologyLevel,
									utiltesting.DefaultRackTopologyLevel,
								},
								Domains: []utiltas.TopologyDomainAssignment{
									{
										Count: 1,
										Values: []string{
											"b2",
											"r1",
										},
									},
								},
							}),
						))
					})

					ginkgo.By("creating the wl3", func() {
						wl3 = utiltestingapi.MakeWorkload("wl3", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl3.Spec.PodSets[0].TopologyRequest = &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultRackTopologyLevel),
						}
						behavioral.MustCreate(ctx, k8sClient, wl3)
					})

					ginkgo.By("verify the wl3 is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2, wl3)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 3)
					})

					ginkgo.By("verify admission for the wl3", func() {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl3), wl3)).To(gomega.Succeed())
						gomega.Expect(wl3.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{
									utiltesting.DefaultBlockTopologyLevel,
									utiltesting.DefaultRackTopologyLevel,
								},
								Domains: []utiltas.TopologyDomainAssignment{
									{
										Count: 1,
										Values: []string{
											"b2",
											"r2",
										},
									},
								},
							}),
						))
					})

					ginkgo.By("creating wl4", func() {
						wl4 = utiltestingapi.MakeWorkload("wl4", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl4.Spec.PodSets[0].TopologyRequest = &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultRackTopologyLevel),
						}
						behavioral.MustCreate(ctx, k8sClient, wl4)
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl4)
					})

					ginkgo.By("finish wl3", func() {
						integration.FinishWorkloads(ctx, k8sClient, wl3)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)
					})

					ginkgo.By("verify the wl4 is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2, wl4)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 4)
					})

					ginkgo.By("verify admission for the wl4", func() {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl4), wl4)).To(gomega.Succeed())
						gomega.Expect(wl4.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{
									utiltesting.DefaultBlockTopologyLevel,
									utiltesting.DefaultRackTopologyLevel,
								},
								Domains: []utiltas.TopologyDomainAssignment{
									{
										Count: 1,
										Values: []string{
											"b2",
											"r2",
										},
									},
								},
							}),
						))
					})
				})

				ginkgo.It("should respect TAS usage by admitted workloads after reboot; second workload created before reboot", framework.SlowSpec, func() {
					var wl1, wl2 *kueue.Workload
					ginkgo.By("creating wl1 which consumes the entire TAS capacity", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl1.Spec.PodSets[0].Count = 4
						wl1.Spec.PodSets[0].TopologyRequest = &kueue.PodSetTopologyRequest{
							Preferred: new(utiltesting.DefaultBlockTopologyLevel),
						}
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify wl1 is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("create wl2 which is blocked by wl1", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl2.Spec.PodSets[0].TopologyRequest = &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultRackTopologyLevel),
						}
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("very wl2 is not admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("restart controllers", func() {
						fwk.StopManager(ctx)
						fwk.StartManager(ctx, cfg, managerSetup())
					})

					ginkgo.By("verify wl2 is still not admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("finish wl1 to demonstrate there is enough space for wl2", func() {
						integration.FinishWorkloads(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify wl2 gets admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
					})
				})

				ginkgo.It("should not admit the workload after the topology is deleted but should admit it after the topology is created", framework.SlowSpec, func() {
					var updatedTopology kueue.Topology

					ginkgo.By("wait for the finalizer to be added to the topology", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), &updatedTopology)).To(gomega.Succeed())
							g.Expect(updatedTopology.Finalizers).Should(gomega.Equal([]string{kueue.ResourceInUseFinalizerName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("trigger topology deletion", func() {
						gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, topology)).To(gomega.Succeed())
					})

					ginkgo.By("remove topology finalizers to allow deletion", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), &updatedTopology)).To(gomega.Succeed())
							updatedTopology.Finalizers = nil
							g.Expect(k8sClient.Update(ctx, &updatedTopology)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("wait for the topology to be fully deleted", func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, false)
					})

					ginkgo.By("await for the CQ to become inactive", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							var updatedCq kueue.ClusterQueue
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), &updatedCq)).To(gomega.Succeed())
							g.Expect(updatedCq.Status.Conditions).Should(gomega.BeComparableTo([]metav1.Condition{
								{
									Type:    kueue.ClusterQueueActive,
									Status:  metav1.ConditionFalse,
									Reason:  "TopologyNotFound",
									Message: `Can't admit new workloads: there is no Topology "default" for TAS flavor "tas-flavor".`,
								},
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					var wl *kueue.Workload
					ginkgo.By("creating a workload which requires block and can fit", func() {
						wl = utiltestingapi.MakeWorkload("wl", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
							Obj()).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verify the workload is inadmissible", func() {
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("recreate the Topology and wait for the queue to become active", func() {
						topology = utiltestingapi.MakeDefaultTwoLevelTopology("default")
						behavioral.MustCreate(ctx, k8sClient, topology)
						behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("verify admission for the workload", func() {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultRackTopologyLevel},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"b1", "r1"}},
									{Count: 1, Values: []string{"b1", "r2"}},
								},
							}),
						))
					})
				})

				ginkgo.It("should not admit the workload after the TAS RF is deleted and admit it after the RF is re-created", framework.SlowSpec, func() {
					ginkgo.By("remove TAS RF finalizers to allow deletion", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							var updatedFlavor kueue.ResourceFlavor
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), &updatedFlavor)).To(gomega.Succeed())
							updatedFlavor.Finalizers = nil
							g.Expect(k8sClient.Update(ctx, &updatedFlavor)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("delete TAS RF", func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					})

					ginkgo.By("await for the CQ to become inactive", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							var updatedCq kueue.ClusterQueue
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), &updatedCq)).To(gomega.Succeed())
							g.Expect(updatedCq.Status.Conditions).Should(gomega.BeComparableTo([]metav1.Condition{
								{
									Type:    kueue.ClusterQueueActive,
									Status:  metav1.ConditionFalse,
									Reason:  "FlavorNotFound",
									Message: `Can't admit new workloads: references missing ResourceFlavor(s): tas-flavor.`,
								},
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					var wl *kueue.Workload
					ginkgo.By("creating a workload which requires block and can fit", func() {
						wl = utiltestingapi.MakeWorkload("wl", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
							Obj()).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verify the workload is inadmissible", func() {
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("recreate the ResourceFlavor and wait for the queue to become active", func() {
						tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
							NodeLabel("node-group", "tas").
							TopologyName("default").Obj()
						behavioral.MustCreate(ctx, k8sClient, tasFlavor)
						behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("verify admission for the workload", func() {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultRackTopologyLevel},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"b1", "r1"}},
									{Count: 1, Values: []string{"b1", "r2"}},
								},
							}),
						))
					})
				})

				ginkgo.It("should respect TAS usage of admitted workloads after the TAS RF is deleted and re-created", framework.SlowSpec, func() {
					var wl1, wl2 *kueue.Workload
					ginkgo.By("creating wl1 which consumes the entire TAS capacity", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*utiltestingapi.MakePodSet("worker", 4).
							PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
							Obj()).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify wl1 is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("remove TAS RF finalizers to allow deletion", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							var updatedFlavor kueue.ResourceFlavor
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasFlavor), &updatedFlavor)).To(gomega.Succeed())
							updatedFlavor.Finalizers = nil
							g.Expect(k8sClient.Update(ctx, &updatedFlavor)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("delete TAS RF", func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					})

					ginkgo.By("await for the CQ to become inactive", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							var updatedCq kueue.ClusterQueue
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), &updatedCq)).To(gomega.Succeed())
							g.Expect(updatedCq.Status.Conditions).Should(gomega.BeComparableTo([]metav1.Condition{
								{
									Type:    kueue.ClusterQueueActive,
									Status:  metav1.ConditionFalse,
									Reason:  "FlavorNotFound",
									Message: `Can't admit new workloads: references missing ResourceFlavor(s): tas-flavor.`,
								},
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("recreate the ResourceFlavor and wait for the queue to become active", func() {
						tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
							NodeLabel("node-group", "tas").
							TopologyName("default").Obj()
						behavioral.MustCreate(ctx, k8sClient, tasFlavor)
						behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)
					})

					ginkgo.By("create wl2 which requires capacity still used by wl1", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Obj()).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify wl2 is not admitted as wl1 still uses the entire TAS capacity", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("finish wl1 to release the TAS capacity", func() {
						integration.FinishWorkloads(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify wl2 gets admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
					})
				})

				ginkgo.It("should not leak TAS domains if a workload is deleted while the topology is uninitialized (#12545)", func() {
					var wl1, wl2 *kueue.Workload
					ginkgo.By("creating a workload which requires block and can fit", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
							Obj()).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("wait for the finalizer to be added to the topology", func() {
						var updatedTopology kueue.Topology
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), &updatedTopology)).To(gomega.Succeed())
							g.Expect(updatedTopology.Finalizers).Should(gomega.Equal([]string{kueue.ResourceInUseFinalizerName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("trigger topology deletion", func() {
						gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, topology)).To(gomega.Succeed())
					})

					ginkgo.By("remove topology finalizers to allow deletion", func() {
						var updatedTopology kueue.Topology
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), &updatedTopology)).To(gomega.Succeed())
							updatedTopology.Finalizers = nil
							g.Expect(k8sClient.Update(ctx, &updatedTopology)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("wait for the topology to be fully deleted", func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, false)
					})

					ginkgo.By("delete the workload while the topology is deleted", func() {
						gomega.Expect(k8sClient.Delete(ctx, wl1)).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl1, true)
					})

					ginkgo.By("re-create the topology so that the queue becomes active again", func() {
						topology = utiltestingapi.MakeDefaultTwoLevelTopology("default")
						behavioral.MustCreate(ctx, k8sClient, topology)
					})

					ginkgo.By("creating the second workload to verify the domain usage was not leaked", func() {
						// Wait for the ClusterQueue to become active again
						behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

						// Request the capacity that was freed by wl1.
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
							Obj()).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the second workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 2)
					})
				})
			})

			ginkgo.When("Non-hostname topology evaluates feasibility and capacity per node", func() {
				var nodes []corev1.Node

				ginkgo.BeforeEach(func() {
					// Rack r1 has a large tainted node and a small untainted one;
					// rack r2 has two small untainted nodes.
					nodes = []corev1.Node{
						*testingnode.MakeNode("vh-r1-n1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Taints(corev1.Taint{Key: "gpu", Value: "true", Effect: corev1.TaintEffectNoSchedule}).
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("4"),
								corev1.ResourceMemory: resource.MustParse("4Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("vh-r1-n2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("4Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("vh-r2-n1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("4Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("vh-r2-n2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("4Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					topology = utiltestingapi.MakeDefaultTwoLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "10").Obj()).
						Obj()
					behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should not admit a workload which fits a rack's aggregate but no feasible node", func() {
					// The only node with 2 CPU is tainted; every other node has 1 CPU.
					wl := utiltestingapi.MakeWorkload("wl-no-single-node", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("main", 1).
							RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Obj()).
						Request(corev1.ResourceCPU, "2").Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)

					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
					behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
					}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.It("should admit a workload on the feasible node of a partially tainted rack", func() {
					wl := utiltestingapi.MakeWorkload("wl-feasible-node", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("main", 1).
							RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Obj()).
						Request(corev1.ResourceCPU, "1").Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)

					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
					ginkgo.By("verifying the assignment stays at the topology's levels", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							var updated kueue.Workload
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updated)).To(gomega.Succeed())
							g.Expect(updated.Status.Admission).NotTo(gomega.BeNil())
							g.Expect(updated.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
							assignment := utiltas.InternalFrom(updated.Status.Admission.PodSetAssignments[0].TopologyAssignment)
							g.Expect(assignment.Levels).To(gomega.Equal([]string{utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultRackTopologyLevel}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should admit pods across a rack's nodes when no single node fits all of them", func() {
					// Two 1-CPU pods only fit together in rack r2, one per node.
					wl := utiltestingapi.MakeWorkload("wl-spread-in-rack", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("main", 2).
							RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Obj()).
						Request(corev1.ResourceCPU, "1").Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)

					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
					expected := utiltas.V1Beta2From(&utiltas.TopologyAssignment{
						Levels:  []string{utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultRackTopologyLevel},
						Domains: []utiltas.TopologyDomainAssignment{{Count: 2, Values: []string{"b1", "r2"}}},
					})
					gomega.Eventually(func(g gomega.Gomega) {
						var updated kueue.Workload
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updated)).To(gomega.Succeed())
						g.Expect(updated.Status.Admission).NotTo(gomega.BeNil())
						g.Expect(updated.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
						g.Expect(updated.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.BeComparableTo(expected))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.When("Nodes are created before test with the hostname being the lowest level", func() {
				var (
					nodes            []corev1.Node
					podWithFinalizer *corev1.Pod
				)

				ginkgo.AfterEach(func() {
					if podWithFinalizer == nil {
						return
					}
					gomega.Eventually(func(g gomega.Gomega) {
						p := &corev1.Pod{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(podWithFinalizer), p)).To(gomega.Succeed())
						if controllerutil.RemoveFinalizer(p, "kueue.x-k8s.io/integration-test") {
							g.Expect(k8sClient.Update(ctx, p)).To(gomega.Succeed())
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					podWithFinalizer = nil
				})
				ginkgo.BeforeEach(func() {
					//     b1          b2
					//   /    \      /    \
					//  r1    r2    r1    r2
					//  |      |    |      |
					//  x3    x1    x4    x2
					nodes = []corev1.Node{
						*testingnode.MakeNode("x3").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x3").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							Label(corev1.LabelHostname, "x1").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x4").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b2").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x4").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b2").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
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
						NodeLabel("node-group", "tas").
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
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}

					metrics.ClearClusterQueueMetrics(kueue.ClusterQueueReference(clusterQueue.Name))
				})

				ginkgo.It("should respect TAS usage from workload admitted before Topology re-creation", func() {
					var wl1, wl2 *kueue.Workload
					ginkgo.By("creating a workload which can fit", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								RequiredTopologyRequest(corev1.LabelHostname).
								NodeSelector(map[string]string{
									corev1.LabelHostname: "x1",
								}).Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("wait for the finalizer to be added to the topology", func() {
						var updatedTopology kueue.Topology
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), &updatedTopology)).To(gomega.Succeed())
							g.Expect(updatedTopology.Finalizers).Should(gomega.Equal([]string{kueue.ResourceInUseFinalizerName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("trigger topology deletion", func() {
						gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, topology)).To(gomega.Succeed())
					})

					ginkgo.By("remove topology finalizers to allow deletion", func() {
						var updatedTopology kueue.Topology
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), &updatedTopology)).To(gomega.Succeed())
							updatedTopology.Finalizers = nil
							g.Expect(k8sClient.Update(ctx, &updatedTopology)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("wait for the topology to be fully deleted", func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, false)
					})

					ginkgo.By("recreate the topology", func() {
						topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
						behavioral.MustCreate(ctx, k8sClient, topology)
					})

					ginkgo.By("creating second workload which is blocked by the previous would", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								RequiredTopologyRequest(corev1.LabelHostname).
								NodeSelector(map[string]string{
									corev1.LabelHostname: "x1",
								}).Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the wl2 has not been admitted", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
							g.Expect(workload.IsAdmitted(wl2)).To(gomega.BeFalse())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should correctly account for TAS usage when workloads admitted before Topology re-creation are deleted", func() {
					var wl1, wl2 *kueue.Workload
					ginkgo.By("creating a workload which can fit", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								RequiredTopologyRequest(corev1.LabelHostname).
								NodeSelector(map[string]string{
									corev1.LabelHostname: "x1",
								}).Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("wait for the finalizer to be added to the topology", func() {
						var updatedTopology kueue.Topology
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), &updatedTopology)).To(gomega.Succeed())
							g.Expect(updatedTopology.Finalizers).Should(gomega.Equal([]string{kueue.ResourceInUseFinalizerName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("trigger topology deletion", func() {
						gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, topology)).To(gomega.Succeed())
					})

					ginkgo.By("remove topology finalizers to allow deletion", func() {
						var updatedTopology kueue.Topology
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), &updatedTopology)).To(gomega.Succeed())
							updatedTopology.Finalizers = nil
							g.Expect(k8sClient.Update(ctx, &updatedTopology)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("wait for the topology to be fully deleted", func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, false)
					})

					ginkgo.By("recreate the topology", func() {
						topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
						behavioral.MustCreate(ctx, k8sClient, topology)
					})

					ginkgo.By("finish the first workload", func() {
						integration.FinishWorkloads(ctx, k8sClient, wl1)
					})

					ginkgo.By("creating second workload which cannot fit", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								RequiredTopologyRequest(corev1.LabelHostname).
								NodeSelector(map[string]string{
									corev1.LabelHostname: "x1",
								}).Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the wl2 has not been admitted", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 0)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
							g.Expect(workload.IsAdmitted(wl2)).To(gomega.BeFalse())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should not admit workload which does not fit to the required topology domain", func() {
					ginkgo.By("creating a workload which requires rack, but does not fit in any", func() {
						wl1 := utiltestingapi.MakeWorkload("wl1-inadmissible", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 4).
								PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "2").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is inadmissible", func() {
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})
				})

				ginkgo.It("should admit workload which fits", func() {
					var wl1, wl2 *kueue.Workload
					ginkgo.By("creating a workload which can fit", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("creating second a workload which cannot fit", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker-2", 4).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the wl2 has not been admitted", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
					})
				})

				ginkgo.It("should admit workload using TAS without explicit TAS annotation", func() {
					var wl1, wl2 *kueue.Workload
					ginkgo.By("creating a workload without explicit TAS annotation which can fit", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x3"}},
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
					})

					ginkgo.By("creating the second workload without explicit TAS annotation which cannot fit", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker-2", 3).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the wl2 has not been admitted", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
					})

					ginkgo.By("finish wl1 and verify wl2 can fit now", func() {
						integration.FinishWorkloads(ctx, k8sClient, wl1)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
					})
				})
				ginkgo.It("should update workload TopologyAssignment when node is removed", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x3"}},
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
					})

					ginkgo.By("deleting the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						gomega.Expect(k8sClient.Delete(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload has corrected TopologyAssignment and no UnhealthyNode", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{
										{Count: 1, Values: []string{"x1"}},
										{Count: 1, Values: []string{"x4"}},
									},
								}),
							))
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})
				ginkgo.It("should mark a NotReady node only when its running pod starts terminating", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					var pod *corev1.Pod
					nodeName := nodes[0].Name
					originalAssignment := utiltas.V1Beta2From(&utiltas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []utiltas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x3"}},
							{Count: 1, Values: []string{"x1"}},
						},
					})

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(originalAssignment))
					})

					ginkgo.By("creating a running pod of the workload on the node", func() {
						pod = testingpod.MakePod("wl1-pod", ns.Name).
							Annotation(kueue.WorkloadAnnotation, wl1.Name).
							Annotation(kueue.PodSetPreferredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
							Finalizer("kueue.x-k8s.io/integration-test").
							NodeName(nodeName).
							Request(corev1.ResourceCPU, "1").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod)
						podWithFinalizer = pod
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
							pod.Status.Phase = corev1.PodRunning
							g.Expect(k8sClient.Status().Update(ctx, pod)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("making the node NotReady 30s in the past", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the node is not marked while the pod is running", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.BeEmpty())
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(originalAssignment))
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("deleting the pod so it becomes terminating", func() {
						gomega.Expect(k8sClient.Delete(ctx, pod)).To(gomega.Succeed())
					})

					ginkgo.By("verify the workload has corrected TopologyAssignment", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{
										{Count: 1, Values: []string{"x1"}},
										{Count: 1, Values: []string{"x4"}},
									},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should update workload TopologyAssignment when node fails", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x3"}},
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
					})

					ginkgo.By("making the node NotReady 30s in the past", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the workload has corrected TopologyAssignment", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{
										{Count: 1, Values: []string{"x1"}},
										{Count: 1, Values: []string{"x4"}},
									},
								}),
							))
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should keep the TopologyAssignment of a single-Pod-owned workload when node fails and SkipReassignmentForPodOwnedWorkloads is enabled", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name
					originalAssignment := utiltas.V1Beta2From(&utiltas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []utiltas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x3"}},
							{Count: 1, Values: []string{"x1"}},
						},
					})

					ginkgo.By("creating a workload owned by a single Pod", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "owner-pod", "owner-pod-uid").
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(originalAssignment))
					})

					ginkgo.By("making the node NotReady 30s in the past", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the unhealthy node is cleared without changing the TopologyAssignment", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(originalAssignment))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the TopologyAssignment stays unchanged", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(originalAssignment))
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should keep the TopologyAssignment of a single-Pod-owned workload when the node is marked via TASReplaceNodeOnPodTermination", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name
					originalAssignment := utiltas.V1Beta2From(&utiltas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []utiltas.TopologyDomainAssignment{
							{Count: 1, Values: []string{"x3"}},
							{Count: 1, Values: []string{"x1"}},
						},
					})

					ginkgo.By("creating a workload owned by a single Pod", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							OwnerReference(corev1.SchemeGroupVersion.WithKind("Pod"), "owner-pod", "owner-pod-uid").
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(originalAssignment))
					})

					ginkgo.By("making the node NotReady", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.NewTime(time.Now()),
						})
					})

					ginkgo.By("verify the unhealthy node is cleared without changing the TopologyAssignment", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(originalAssignment))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the TopologyAssignment stays unchanged", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(originalAssignment))
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should update the TopologyAssignment of a Job-owned workload when node fails and SkipReassignmentForPodOwnedWorkloads is enabled", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload owned by a Job", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							OwnerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "owner-job", "owner-job-uid").
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})

					ginkgo.By("making the node NotReady 30s in the past", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the workload has corrected TopologyAssignment", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{
										{Count: 1, Values: []string{"x1"}},
										{Count: 1, Values: []string{"x4"}},
									},
								}),
							))
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})
				ginkgo.It("should not panic when unadmitted workload exists during node deletion", func() {
					var wl1, wl2 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload that gets admitted", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the first workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})

					ginkgo.By("creating a second workload that stays pending (not enough resources)", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 10).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the second workload is pending (unadmitted, nil Admission)", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
					})

					ginkgo.By("deleting the node to trigger node reconciliation", func() {
						nodeToDelete := &corev1.Node{Name: nodeName}
						gomega.Expect(k8sClient.Delete(ctx, nodeToDelete)).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeToDelete, false)
					})

					ginkgo.By("verify the admitted workload is updated without panic", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission).NotTo(gomega.BeNil())
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{
										{Count: 1, Values: []string{"x1"}},
										{Count: 1, Values: []string{"x4"}},
									},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the pending workload is still pending", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
					})
				})

				ginkgo.It("should not add unhealthy node when node is deleted but late pods exist", framework.SlowSpec, func() {
					var wl *kueue.Workload
					nodeName := nodes[0].Name
					var terminatingPodName string

					ginkgo.By("creating a workload that gets admitted", func() {
						wl = utiltestingapi.MakeWorkload("wl", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verify the workload is admitted to x3 and x1", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x3"}},
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
					})

					createPodsForWorkload(wl, ns.Name, true, false)

					ginkgo.By("make one pod terminating on x3", func() {
						pod0 := &corev1.Pod{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: fmt.Sprintf("%s-0", wl.Name), Namespace: ns.Name}, pod0)).Should(gomega.Succeed())
						pod1 := &corev1.Pod{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: fmt.Sprintf("%s-1", wl.Name), Namespace: ns.Name}, pod1)).Should(gomega.Succeed())

						for _, podCopy := range []*corev1.Pod{pod0, pod1} {
							if podCopy.Spec.NodeSelector[corev1.LabelHostname] == nodeName {
								terminatingPodName = podCopy.Name
								podCopy.Finalizers = append(podCopy.Finalizers, "kueue.x-k8s.io/dummy-finalizer")
								gomega.Expect(k8sClient.Update(ctx, podCopy)).Should(gomega.Succeed())
								gomega.Expect(k8sClient.Delete(ctx, podCopy)).Should(gomega.Succeed())
							} else {
								gomega.Expect(k8sClient.Delete(ctx, podCopy)).Should(gomega.Succeed())
							}
						}
					})

					ginkgo.By("make node x3 NotReady to trigger node replacement", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify Hot Swap completes", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{
										{Count: 1, Values: []string{"x1"}},
										{Count: 1, Values: []string{"x4"}},
									},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify UnhealthyNodes becomes empty after Hot Swap", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							g.Expect(wl.Status.UnhealthyNodes).Should(gomega.BeEmpty())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the replacement metric is recorded", func() {
						behavioral.ExpectTASNodeReplacementsTotalMetric(clusterQueue.Name, metrics.TASNodeReplacementResultReplaced, 1)
					})

					ginkgo.By("delete node object entirely", func() {
						nodeToDelete := &corev1.Node{Name: nodeName}
						gomega.Expect(k8sClient.Delete(ctx, nodeToDelete)).Should(gomega.Succeed())
					})

					ginkgo.By("verify unhealthy nodes is not polluted", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							g.Expect(wl.Status.UnhealthyNodes).Should(gomega.BeEmpty())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("cleanup pod finalizer", func() {
						podToCleanup := &corev1.Pod{}
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: terminatingPodName, Namespace: ns.Name}, podToCleanup)).To(gomega.Succeed())
							podToCleanup.Finalizers = nil
							g.Expect(k8sClient.Update(ctx, podToCleanup)).Should(gomega.Succeed())
							g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, podToCleanup))).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should not add unhealthy node when Ready condition is missing but late pods exist", framework.SlowSpec, func() {
					var wl *kueue.Workload
					nodeName := nodes[0].Name
					var terminatingPodName string

					ginkgo.By("creating a workload that gets admitted", func() {
						wl = utiltestingapi.MakeWorkload("wl", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verify the workload is admitted to x3 and x1", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x3"}},
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
					})

					createPodsForWorkload(wl, ns.Name, true, false)

					ginkgo.By("make one pod terminating on x3", func() {
						pod0 := &corev1.Pod{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: fmt.Sprintf("%s-0", wl.Name), Namespace: ns.Name}, pod0)).Should(gomega.Succeed())
						pod1 := &corev1.Pod{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: fmt.Sprintf("%s-1", wl.Name), Namespace: ns.Name}, pod1)).Should(gomega.Succeed())

						for _, podCopy := range []*corev1.Pod{pod0, pod1} {
							if podCopy.Spec.NodeSelector[corev1.LabelHostname] == nodeName {
								terminatingPodName = podCopy.Name
								podCopy.Finalizers = append(podCopy.Finalizers, "kueue.x-k8s.io/dummy-finalizer")
								gomega.Expect(k8sClient.Update(ctx, podCopy)).Should(gomega.Succeed())
								gomega.Expect(k8sClient.Delete(ctx, podCopy)).Should(gomega.Succeed())
							} else {
								gomega.Expect(k8sClient.Delete(ctx, podCopy)).Should(gomega.Succeed())
							}
						}
					})

					ginkgo.By("make node NotReady to trigger node replacement", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify Hot Swap completes", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{
										{Count: 1, Values: []string{"x1"}},
										{Count: 1, Values: []string{"x4"}},
									},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("make node x3 Ready first to trigger reconcile on subsequent update", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
						})
					})

					ginkgo.By("remove NodeReady condition completely", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Status.Conditions = nil
						gomega.Expect(k8sClient.Status().Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify unhealthy nodes is not polluted", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							g.Expect(wl.Status.UnhealthyNodes).Should(gomega.BeEmpty())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("cleanup pod finalizer", func() {
						podToCleanup := &corev1.Pod{}
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: terminatingPodName, Namespace: ns.Name}, podToCleanup)).To(gomega.Succeed())
							podToCleanup.Finalizers = nil
							g.Expect(k8sClient.Update(ctx, podToCleanup)).Should(gomega.Succeed())
							g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, podToCleanup))).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should remove node from unhealthyNodes when the node recovers", func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								// requiring the same block makes sure that no replacement is possible
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x3"}},
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
					})

					ginkgo.By("making the node NotReady 30s in the past", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the workload eventually gets an entry in unhealthyNodes list", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("node recovers", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
						})
					})

					ginkgo.By("verify the node is removed from unhealthyNodes", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).ToNot(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should defer elastic shrink until an unhealthy node recovers", func() {
					// Trimming a failed node's domain before recovery strands its
					// unhealthyNodes entry and can turn a later failure into an eviction.
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFailedNodeReplacementFailFast, false)
					failedNode := &nodes[0]
					survivorNode := "x1"

					ginkgo.By("admitting an elastic workload that fills one block")
					wl := utiltestingapi.MakeWorkload("shrinking", ns.Name).
						Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
						PodSets(*utiltestingapi.MakePodSet("worker", 2).
							UnconstrainedTopologyRequest().
							NodeSelector(map[string]string{utiltesting.DefaultBlockTopologyLevel: "b1"}).Obj()).
						Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
					originalAssignment := wl.Status.Admission.PodSetAssignments[0].TopologyAssignment.DeepCopy()
					gomega.Expect(utiltas.InternalFrom(originalAssignment).Domains).To(gomega.ConsistOf(
						utiltas.TopologyDomainAssignment{Values: []string{failedNode.Name}, Count: 1},
						utiltas.TopologyDomainAssignment{Values: []string{survivorNode}, Count: 1},
					))

					ginkgo.By("running the surviving Pod on the other node")
					survivor := testingpod.MakePod("survivor", ns.Name).
						Annotation(kueue.WorkloadAnnotation, wl.Name).
						Annotation(kueue.WorkloadSliceNameAnnotation, wl.Name).
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
						Label(constants.PodSetLabel, "worker").
						NodeName(survivorNode).NodeSelector(corev1.LabelHostname, survivorNode).
						Request(corev1.ResourceCPU, "1").TerminationGracePeriod(0).Obj()
					behavioral.MustCreate(ctx, k8sClient, survivor)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, survivor)

					ginkgo.By("detecting a node failure with no replacement capacity in the block")
					behavioral.SetNodeCondition(ctx, k8sClient, failedNode, &corev1.NodeCondition{
						Type:               corev1.NodeReady,
						Status:             corev1.ConditionFalse,
						LastTransitionTime: metav1.Now(),
					})
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						g.Expect(wl.Status.UnhealthyNodes).To(gomega.Equal([]kueue.UnhealthyNode{{Name: failedNode.Name}}))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("shrinking to the survivor while preserving the failed node's assignment")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						wl.Spec.PodSets[0].Count = 1
						g.Expect(k8sClient.Update(ctx, wl)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						g.Expect(wl.Status.Admission).NotTo(gomega.BeNil())
						g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.Equal(originalAssignment))
						g.Expect(wl.Status.UnhealthyNodes).To(gomega.Equal([]kueue.UnhealthyNode{{Name: failedNode.Name}}))
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

					ginkgo.By("recovering the node and letting controller events finish the shrink")
					behavioral.SetNodeCondition(ctx, k8sClient, failedNode, &corev1.NodeCondition{
						Type:               corev1.NodeReady,
						Status:             corev1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(time.Now()),
					})
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						g.Expect(wl.Status.UnhealthyNodes).To(gomega.BeEmpty())
						g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
						g.Expect(wl.Status.Admission).NotTo(gomega.BeNil())
						g.Expect(utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains).To(gomega.Equal(
							[]utiltas.TopologyDomainAssignment{{Values: []string{survivorNode}, Count: 1}},
						))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.It("should remove the node from unhealthyNodes when node reappears", func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x3"}},
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
					})

					nodeToDelete := &corev1.Node{}
					ginkgo.By("deleting the node", func() {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodeName}, nodeToDelete)).Should(gomega.Succeed())
						gomega.Expect(k8sClient.Delete(ctx, nodeToDelete)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload eventually gets the UnhealthyNodes", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("node reappears", func() {
						nodeToDelete.ResourceVersion = ""
						gomega.Expect(k8sClient.Create(ctx, nodeToDelete)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the UnhealthyNodes is cleared", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).ToNot(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should mark the node by its hostname label when the label differs from the Node name", func() {
					var wl1 *kueue.Workload
					const hostname = "x1"
					var renamedNode *corev1.Node

					ginkgo.By("replacing node x1 with a Node whose name differs from its hostname label", func() {
						nodeToReplace := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: hostname}, nodeToReplace)).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeToReplace, true)
						renamedNode = testingnode.MakeNode("node-"+hostname).
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							Label(corev1.LabelHostname, hostname).
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj()
						integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*renamedNode})
						ginkgo.DeferCleanup(func() {
							behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, renamedNode, true)
						})
					})

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								// requiring the same block makes sure that no replacement is possible
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted with the hostname label in its TopologyAssignment", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x3"}},
									{Count: 1, Values: []string{hostname}},
								},
							}),
						))
					})

					ginkgo.By("making the Node NotReady 30s in the past", func() {
						behavioral.SetNodeCondition(ctx, k8sClient, renamedNode, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the workload records the hostname label in unhealthyNodes", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: hostname}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("node recovers", func() {
						behavioral.SetNodeCondition(ctx, k8sClient, renamedNode, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
						})
					})

					ginkgo.By("verify the node is removed from unhealthyNodes", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).ToNot(gomega.ContainElement(kueue.UnhealthyNode{Name: hostname}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should update workload TopologyAssignment after a node becomes available", framework.SlowSpec, func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFailedNodeReplacementFailFast, false)
					var wl1, wl2 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x3"}},
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
					})

					ginkgo.By("creating a second workload", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
						gomega.Expect(wl2.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x4"}},
									{Count: 1, Values: []string{"x2"}},
								},
							}),
						))
					})

					ginkgo.By("making the node NotReady 30s in the past", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the workload has the same TopologyAssignment as there is no free capacity for replacement", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{
										{Count: 1, Values: []string{"x3"}},
										{Count: 1, Values: []string{"x1"}},
									},
								}),
							))
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("Finishing second workload")
					integration.FinishWorkloads(ctx, k8sClient, wl2)

					ginkgo.By("verify the workload has corrected TopologyAssignment and no node in UnhealthyNodes", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{
										{Count: 1, Values: []string{"x1"}},
										{Count: 1, Values: []string{"x4"}},
									},
								}),
							))
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should evict workload when multiple assigned nodes are deleted", func() {
					var wl1 *kueue.Workload
					node1Name := "x3"
					node2Name := "x1"

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								NodeSelector(map[string]string{utiltesting.DefaultBlockTopologyLevel: "b1"}).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{node1Name}},
									{Count: 1, Values: []string{node2Name}},
								},
							}),
						))
					})

					ginkgo.By("deleting the first assigned node: "+node1Name, func() {
						nodeToDelete := &corev1.Node{Name: node1Name}
						gomega.Expect(k8sClient.Delete(ctx, nodeToDelete)).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeToDelete, false)
					})

					ginkgo.By("deleting the second assigned node: "+node2Name, func() {
						nodeToDelete := &corev1.Node{Name: node2Name}
						gomega.Expect(k8sClient.Delete(ctx, nodeToDelete)).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeToDelete, false)
					})

					ginkgo.By("verify the workload is evicted due to multiple node failures", func() {
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							updatedWl := &kueue.Workload{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), updatedWl)).To(gomega.Succeed())
							g.Expect(updatedWl.Status.UnhealthyNodes).To(gomega.BeEmpty(), "UnhealthyNodes should be cleared after eviction due to multiple node failures")
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should evict workload when multiple assigned nodes fail", func() {
					var wl1 *kueue.Workload
					node1Name := "x3"
					node2Name := "x1"

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{node1Name}},
									{Count: 1, Values: []string{node2Name}},
								},
							}),
						))
					})

					ginkgo.By("updating nodeReady condition of the first node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: node1Name}, nodeToUpdate)).Should(gomega.Succeed())
						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})
					ginkgo.By("updating nodeReady condition of the second node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: node2Name}, nodeToUpdate)).Should(gomega.Succeed())
						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the workload is evicted due to multiple node failures", func() {
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							updatedWl := &kueue.Workload{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), updatedWl)).To(gomega.Succeed())
							g.Expect(updatedWl.Status.UnhealthyNodes).To(gomega.BeEmpty(), "UnhealthyNodes should be cleared after eviction due to multiple node failures")
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should tolerate eight unhealthy nodes and evict on the ninth failure", framework.SlowSpec, func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceMultipleFailedNodes, true)
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFailedNodeReplacementFailFast, false)

					ginkgo.By("providing nine nodes and enough quota for all of them", func() {
						var additionalNodes []corev1.Node
						for _, name := range []string{"x5", "x6", "x7", "x8", "x9"} {
							additionalNodes = append(additionalNodes, *testingnode.MakeNode(name).
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, name).
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								Ready().Obj())
						}
						nodes = append(nodes, additionalNodes...)
						integration.CreateNodesWithStatus(ctx, k8sClient, additionalNodes)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
							clusterQueue.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("9")
							g.Expect(k8sClient.Update(ctx, clusterQueue)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					var wl *kueue.Workload
					ginkgo.By("creating a workload that occupies all nine nodes", func() {
						wl = utiltestingapi.MakeWorkload("wl-exceed", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 9).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verifying admission across all nine nodes", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							ta := wl.Status.Admission.PodSetAssignments[0].TopologyAssignment
							g.Expect(ta).NotTo(gomega.BeNil())
							g.Expect(slices.Collect(utiltas.LowestLevelValues(ta))).To(gomega.ConsistOf("x1", "x2", "x3", "x4", "x5", "x6", "x7", "x8", "x9"))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("queuing eight failed nodes without eviction", func() {
						var failedNodes []string
						for _, name := range []string{"x1", "x2", "x3", "x4", "x5", "x6", "x7", "x8"} {
							behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &corev1.Node{Name: name}, true)
							failedNodes = append(failedNodes, name)
							behavioral.ExpectAdmittedWorkloadWithUnhealthyNodes(ctx, k8sClient, wl, failedNodes...)
						}
					})

					ginkgo.By("evicting on the ninth failure", func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &corev1.Node{Name: "x9"}, true)
						behavioral.ExpectWorkloadsToBeEvictedByKeys(ctx, k8sClient, client.ObjectKeyFromObject(wl))
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl)
						gomega.Eventually(func(g gomega.Gomega) {
							updatedWl := &kueue.Workload{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), updatedWl)).To(gomega.Succeed())
							g.Expect(updatedWl.Status.UnhealthyNodes).To(gomega.BeEmpty(),
								"UnhealthyNodes should be cleared after eviction")
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should evict on a second node failure when multiple-node replacement is disabled", framework.SlowSpec, func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceMultipleFailedNodes, false)
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFailedNodeReplacementFailFast, false)

					var wl1 *kueue.Workload
					node1Name := "x3" // b1/r1
					node2Name := "x1" // b1/r2

					ginkgo.By("making replacement nodes unavailable", func() {
						for _, name := range []string{"x4", "x2"} {
							nodeToDelete := &corev1.Node{Name: name}
							behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeToDelete, true)
						}
					})

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl-evict", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted to block b1", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{node1Name}},
									{Count: 1, Values: []string{node2Name}},
								},
							}),
						))
					})

					ginkgo.By("failing the first assigned node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: node1Name}, nodeToUpdate)).Should(gomega.Succeed())
						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})
					ginkgo.By("verify one failed node remains tolerated", func() {
						behavioral.ExpectAdmittedWorkloadWithUnhealthyNodes(ctx, k8sClient, wl1, node1Name)
					})

					ginkgo.By("failing the second assigned node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: node2Name}, nodeToUpdate)).Should(gomega.Succeed())
						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the workload is evicted due to multiple node failures", func() {
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							updatedWl := &kueue.Workload{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), updatedWl)).To(gomega.Succeed())
							g.Expect(updatedWl.Status.UnhealthyNodes).To(gomega.BeEmpty(),
								"UnhealthyNodes should be cleared after eviction due to multiple node failures")
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should replace a failed node while another assigned node is cordoned with its pod running", framework.SlowSpec, func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceMultipleFailedNodes, false)

					var wl1 *kueue.Workload
					failedNodeName := "x3"   // b1/r1
					cordonedNodeName := "x1" // b1/r2

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted to block b1", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{failedNodeName}},
									{Count: 1, Values: []string{cordonedNodeName}},
								},
							}),
						))
					})

					ginkgo.By("creating a running pod for the workload on the node to cordon", func() {
						pod := testingpod.MakePod("pod1", ns.Name).
							Annotation(kueue.WorkloadAnnotation, wl1.Name).
							Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
							NodeName(cordonedNodeName).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod)

						pod.Status.Phase = corev1.PodRunning
						gomega.Expect(k8sClient.Status().Update(ctx, pod)).Should(gomega.Succeed())
					})

					ginkgo.By("cordoning the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: cordonedNodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Unschedulable = true
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, corev1.Taint{
							Key:    corev1.TaintNodeUnschedulable,
							Effect: corev1.TaintEffectNoSchedule,
						})
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("making the other node NotReady 30s in the past", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: failedNodeName}, nodeToUpdate)).Should(gomega.Succeed())
						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the failed node is replaced and the cordoned node is kept", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							// The merge orders the cordoned node by hostname alone, so compare regardless of order.
							ta := wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment
							g.Expect(slices.Collect(utiltas.LowestLevelValues(ta))).To(gomega.ConsistOf(cordonedNodeName, "x4"))
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.BeEmpty())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is not evicted and pod1 keeps running", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(apimeta.IsStatusConditionTrue(wl1.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
							g.Expect(workload.IsAdmitted(wl1)).To(gomega.BeTrue())
							pod := &corev1.Pod{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "pod1"}, pod)).To(gomega.Succeed())
							g.Expect(pod.Status.Phase).To(gomega.Equal(corev1.PodRunning))
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("counts a terminating Pod on a recovered node after its reservation moves", framework.SlowSpec, func() {
					original := utiltestingapi.MakeWorkload("original", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, original)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, original)
					originalKey := client.ObjectKeyFromObject(original)
					gomega.Expect(k8sClient.Get(ctx, originalKey, original)).To(gomega.Succeed())
					hosts := slices.Collect(utiltas.LowestLevelValues(original.Status.Admission.PodSetAssignments[0].TopologyAssignment))
					gomega.Expect(hosts).To(gomega.HaveLen(1))
					oldHost := hosts[0]
					node := &corev1.Node{}
					nodeKey := client.ObjectKey{Name: oldHost}
					gomega.Expect(k8sClient.Get(ctx, nodeKey, node)).To(gomega.Succeed())

					ginkgo.By("holding the original Pod on its bound node")
					const finalizer = "kueue.x-k8s.io/integration-test"
					podWithFinalizer = testingpod.MakePod("original", ns.Name).
						NodeName(oldHost).NodeSelector(corev1.LabelHostname, oldHost).
						Request(corev1.ResourceCPU, "1").
						Annotation(kueue.WorkloadAnnotation, original.Name).
						Annotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
						Label(constants.PodSetLabel, "worker").Obj()
					podWithFinalizer.Finalizers = []string{finalizer}
					behavioral.MustCreate(ctx, k8sClient, podWithFinalizer)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, podWithFinalizer)

					ginkgo.By("moving the reservation when the original node fails")
					behavioral.SetNodeCondition(ctx, k8sClient, node, &corev1.NodeCondition{
						Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.Now(),
					})
					gomega.Expect(k8sClient.Delete(ctx, podWithFinalizer, client.GracePeriodSeconds(0))).To(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, originalKey, original)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(original)).To(gomega.BeTrue())
						g.Expect(original.Status.UnhealthyNodes).To(gomega.BeEmpty())
						g.Expect(utiltas.HasTASAssignmentOnNode(original.Status.Admission, oldHost)).To(gomega.BeFalse())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("recovering the original node while its old Pod is terminating")
					gomega.Expect(k8sClient.Get(ctx, nodeKey, node)).To(gomega.Succeed())
					behavioral.SetNodeCondition(ctx, k8sClient, node, &corev1.NodeCondition{
						Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now(),
					})
					incoming := utiltestingapi.MakeWorkload("incoming", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							NodeSelector(map[string]string{corev1.LabelHostname: oldHost}).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "1").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, incoming)
					incomingKey := client.ObjectKeyFromObject(incoming)
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, incomingKey, incoming)).To(gomega.Succeed())
						g.Expect(workload.HasQuotaReservation(incoming)).To(gomega.BeFalse())
						condition := apimeta.FindStatusCondition(incoming.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(condition).NotTo(gomega.BeNil())
						g.Expect(condition.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, incomingKey, incoming)).To(gomega.Succeed())
						g.Expect(workload.HasQuotaReservation(incoming)).To(gomega.BeFalse())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

					ginkgo.By("admitting the new Workload after the old Pod physically leaves")
					podKey := client.ObjectKeyFromObject(podWithFinalizer)
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, podKey, podWithFinalizer)).To(gomega.Succeed())
						g.Expect(podWithFinalizer.DeletionTimestamp).NotTo(gomega.BeNil())
						controllerutil.RemoveFinalizer(podWithFinalizer, finalizer)
						g.Expect(client.IgnoreNotFound(k8sClient.Update(ctx, podWithFinalizer))).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, podWithFinalizer, false)
					podWithFinalizer = nil
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, incoming)
					gomega.Expect(k8sClient.Get(ctx, incomingKey, incoming)).To(gomega.Succeed())
					gomega.Expect(utiltas.HasTASAssignmentOnNode(incoming.Status.Admission, oldHost)).To(gomega.BeTrue())
				})

				ginkgo.When("replacing multiple failed nodes for a required topology", func() {
					ginkgo.It("should preserve the rack of a surviving node after two earlier nodes fail", framework.SlowSpec, func() {
						features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceMultipleFailedNodes, true)
						features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFailedNodeReplacementFailFast, false)
						var additionalNodes []corev1.Node
						for _, name := range []string{"x5", "x6", "x7", "x8"} {
							additionalNodes = append(additionalNodes, *testingnode.MakeNode(name).
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, name).
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								Ready().Obj())
						}

						ginkgo.By("providing exactly three nodes in rack b1/r1", func() {
							nodes = append(nodes, additionalNodes...)
							integration.CreateNodesWithStatus(ctx, k8sClient, additionalNodes[:2])
						})

						wl := utiltestingapi.MakeWorkload("wl-required-survivor", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 3).
								RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						originalAssignment := utiltas.V1Beta2From(&utiltas.TopologyAssignment{
							Levels: []string{corev1.LabelHostname},
							Domains: []utiltas.TopologyDomainAssignment{
								{Count: 1, Values: []string{"x3"}},
								{Count: 1, Values: []string{"x5"}},
								{Count: 1, Values: []string{"x6"}},
							},
						})
						ginkgo.By("admitting all three pods into that rack", func() {
							behavioral.MustCreate(ctx, k8sClient, wl)
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
							gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.BeComparableTo(originalAssignment))
						})

						ginkgo.By("deleting two assigned nodes while x6 survives", func() {
							behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &corev1.Node{Name: "x3"}, true)
							behavioral.ExpectAdmittedWorkloadWithUnhealthyNodes(ctx, k8sClient, wl, "x3")
							behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &corev1.Node{Name: "x5"}, true)
							behavioral.ExpectAdmittedWorkloadWithUnhealthyNodes(ctx, k8sClient, wl, "x3", "x5")
						})

						ginkgo.By("waiting rather than using the free nodes in other racks", func() {
							gomega.Consistently(func(g gomega.Gomega) {
								updatedWl := &kueue.Workload{}
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), updatedWl)).To(gomega.Succeed())
								g.Expect(workload.IsAdmitted(updatedWl)).To(gomega.BeTrue())
								g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.BeComparableTo(originalAssignment))
							}, 3*behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
						})

						ginkgo.By("adding replacement capacity in the surviving node's rack", func() {
							integration.CreateNodesWithStatus(ctx, k8sClient, additionalNodes[2:])
						})

						ginkgo.By("replacing both failures without moving the surviving pod", func() {
							gomega.Eventually(func(g gomega.Gomega) {
								updatedWl := &kueue.Workload{}
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), updatedWl)).To(gomega.Succeed())
								g.Expect(workload.IsAdmitted(updatedWl)).To(gomega.BeTrue())
								g.Expect(updatedWl.Status.UnhealthyNodes).To(gomega.BeEmpty())
								ta := updatedWl.Status.Admission.PodSetAssignments[0].TopologyAssignment
								g.Expect(slices.Collect(utiltas.LowestLevelValues(ta))).To(gomega.ConsistOf("x6", "x7", "x8"))
							}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
						})
					})

					ginkgo.It("should preserve the assignment when the required domain cannot be determined", framework.SlowSpec, func() {
						features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceMultipleFailedNodes, true)
						features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFailedNodeReplacementFailFast, false)

						var wl *kueue.Workload
						originalAssignment := utiltas.V1Beta2From(&utiltas.TopologyAssignment{
							Levels: []string{corev1.LabelHostname},
							Domains: []utiltas.TopologyDomainAssignment{
								{Count: 1, Values: []string{"x3"}},
								{Count: 1, Values: []string{"x1"}},
							},
						})

						ginkgo.By("creating a two-pod workload requiring one block", func() {
							wl = utiltestingapi.MakeWorkload("wl-required-unknown-domain", ns.Name).
								PodSets(*utiltestingapi.MakePodSet("worker", 2).
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									Obj()).
								Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
							behavioral.MustCreate(ctx, k8sClient, wl)
						})

						ginkgo.By("verifying the workload is admitted to block b1", func() {
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
							gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.BeComparableTo(originalAssignment))
						})

						ginkgo.By("removing all replacement capacity", func() {
							for _, name := range []string{"x4", "x2"} {
								nodeToDelete := &corev1.Node{Name: name}
								behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeToDelete, true)
							}
						})

						failNode := func(name string) {
							ginkgo.GinkgoHelper()
							nodeToUpdate := &corev1.Node{}
							gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: name}, nodeToUpdate)).To(gomega.Succeed())
							behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
								Type:               corev1.NodeReady,
								Status:             corev1.ConditionFalse,
								LastTransitionTime: metav1.Now(),
							})
						}

						ginkgo.By("queuing both failed nodes in order", func() {
							failNode("x3")
							behavioral.ExpectAdmittedWorkloadWithUnhealthyNodes(ctx, k8sClient, wl, "x3")
							failNode("x1")
							behavioral.ExpectAdmittedWorkloadWithUnhealthyNodes(ctx, k8sClient, wl, "x3", "x1")
						})

						ginkgo.By("providing replacement capacity outside the original block", func() {
							integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{nodes[2], nodes[3]})
						})

						ginkgo.By("observing a failed replacement because the required domain is unknown", func() {
							behavioral.ExpectEventAppeared(ctx, k8sClient, eventsv1.Event{
								Reason: "SecondPassFailed",
								Type:   corev1.EventTypeWarning,
								Note:   "couldn't assign flavors to pod set worker: cannot replace the node: required topology domain of the remaining assignment cannot be determined",
							})
						})

						ginkgo.By("keeping the original assignment instead of replacing nodes across blocks", func() {
							gomega.Consistently(func(g gomega.Gomega) {
								updatedWl := &kueue.Workload{}
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), updatedWl)).To(gomega.Succeed())
								g.Expect(workload.IsAdmitted(updatedWl)).To(gomega.BeTrue())
								g.Expect(updatedWl.Status.UnhealthyNodes).To(gomega.Equal([]kueue.UnhealthyNode{{Name: "x3"}, {Name: "x1"}}))
								g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.BeComparableTo(originalAssignment))
							}, 3*behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
						})
					})

					ginkgo.It("should expose the greedy limitation", framework.SlowSpec, func() {
						features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceMultipleFailedNodes, true)
						features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFailedNodeReplacementFailFast, false)

						var wl, proofWl *kueue.Workload
						originalAssignment := utiltas.V1Beta2From(&utiltas.TopologyAssignment{
							Levels: []string{corev1.LabelHostname},
							Domains: []utiltas.TopologyDomainAssignment{
								{Count: 1, Values: []string{"x3"}},
								{Count: 1, Values: []string{"x1"}},
							},
						})

						ginkgo.By("creating a two-pod workload requiring one block", func() {
							wl = utiltestingapi.MakeWorkload("wl-required-limitation", ns.Name).
								PodSets(*utiltestingapi.MakePodSet("worker", 2).
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									Obj()).
								Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
							behavioral.MustCreate(ctx, k8sClient, wl)
						})

						ginkgo.By("verifying the workload is admitted to block b1", func() {
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
							gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.BeComparableTo(originalAssignment))
						})

						ginkgo.By("failing one node while block b2 remains free", func() {
							nodeToUpdate := &corev1.Node{}
							gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: "x3"}, nodeToUpdate)).To(gomega.Succeed())
							behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
								Type:               corev1.NodeReady,
								Status:             corev1.ConditionFalse,
								LastTransitionTime: metav1.Now(),
							})
							behavioral.ExpectAdmittedWorkloadWithUnhealthyNodes(ctx, k8sClient, wl, "x3")
						})

						ginkgo.By("verifying greedy replacement remains pinned to block b1", func() {
							gomega.Consistently(func(g gomega.Gomega) {
								updatedWl := &kueue.Workload{}
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), updatedWl)).To(gomega.Succeed())
								g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.BeComparableTo(originalAssignment))
								g.Expect(updatedWl.Status.UnhealthyNodes).To(gomega.Equal([]kueue.UnhealthyNode{{Name: "x3"}}))
							}, 3*behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
						})

						ginkgo.By("proving the entire PodSet fits atomically in block b2", func() {
							proofWl = utiltestingapi.MakeWorkload("wl-required-proof", ns.Name).
								PodSets(*utiltestingapi.MakePodSet("worker", 2).
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									Obj()).
								Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
							behavioral.MustCreate(ctx, k8sClient, proofWl)
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, proofWl)
							gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proofWl), proofWl)).To(gomega.Succeed())
							ta := proofWl.Status.Admission.PodSetAssignments[0].TopologyAssignment
							gomega.Expect(slices.Collect(utiltas.LowestLevelValues(ta))).To(gomega.ConsistOf("x4", "x2"))
						})

						ginkgo.By("freeing block b2 and verifying greedy replacement still does not move the healthy member", func() {
							integration.FinishWorkloads(ctx, k8sClient, proofWl)
							gomega.Consistently(func(g gomega.Gomega) {
								updatedWl := &kueue.Workload{}
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), updatedWl)).To(gomega.Succeed())
								g.Expect(updatedWl.Status.Admission.PodSetAssignments[0].TopologyAssignment).To(gomega.BeComparableTo(originalAssignment))
								g.Expect(updatedWl.Status.UnhealthyNodes).To(gomega.Equal([]kueue.UnhealthyNode{{Name: "x3"}}))
							}, 3*behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
						})
					})
				})

				ginkgo.It("should keep the TopologyAssignment pod count consistent with the PodSet count across multiple node replacements", framework.SlowSpec, func() {
					// Invariant check for multi-node replacement: after several
					// failed nodes are replaced incrementally, the workload must
					// still describe exactly PodSet.Count pods, one per node, with no
					// node double-booked and no inflated total domain count.
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceMultipleFailedNodes, true)
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASFailedNodeReplacementFailFast, false)

					var wl1 *kueue.Workload
					const podCount = 2
					node1Name := "x3" // b1/r1
					node2Name := "x1" // b1/r2

					ginkgo.By("making replacement nodes unavailable", func() {
						for _, name := range []string{"x4", "x2"} {
							nodeToDelete := &corev1.Node{Name: name}
							behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeToDelete, true)
						}
					})

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl-count", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", podCount).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted to block b1", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{node1Name}},
									{Count: 1, Values: []string{node2Name}},
								},
							}),
						))
					})

					ginkgo.By("deleting the first assigned node", func() {
						nodeToDelete := &corev1.Node{Name: node1Name}
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeToDelete, true)
					})
					ginkgo.By("verify the first failed node is queued", func() {
						behavioral.ExpectAdmittedWorkloadWithUnhealthyNodes(ctx, k8sClient, wl1, node1Name)
					})

					ginkgo.By("deleting the second assigned node", func() {
						nodeToDelete := &corev1.Node{Name: node2Name}
						gomega.Expect(k8sClient.Delete(ctx, nodeToDelete)).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeToDelete, false)
					})
					ginkgo.By("verify both failed nodes are queued in failure order", func() {
						behavioral.ExpectAdmittedWorkloadWithUnhealthyNodes(ctx, k8sClient, wl1, node1Name, node2Name)
					})

					ginkgo.By("making replacement nodes available", func() {
						integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{nodes[2], nodes[3]})
					})

					ginkgo.By("verify the TopologyAssignment pod count stays equal to the PodSet count, one pod per node", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							updatedWl := &kueue.Workload{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), updatedWl)).To(gomega.Succeed())
							g.Expect(workload.IsAdmitted(updatedWl)).To(gomega.BeTrue())
							g.Expect(updatedWl.Status.UnhealthyNodes).Should(gomega.BeEmpty(),
								"replacement must finish before checking the count invariant")

							psa := updatedWl.Status.Admission.PodSetAssignments[0]
							ta := psa.TopologyAssignment
							g.Expect(ta).NotTo(gomega.BeNil())

							// Invariant: sum of per-domain pod counts == PodSet count.
							totalPods := 0
							nodes := sets.New[string]()
							for d := range utiltas.InternalSeqFrom(ta) {
								totalPods += int(d.Count)
								g.Expect(d.Count).To(gomega.Equal(int32(1)),
									"no node may host more than one pod for this workload")
								nodes.Insert(d.Values[len(d.Values)-1])
							}
							g.Expect(totalPods).To(gomega.Equal(int(ptr.Deref(psa.Count, 0))),
								"TopologyAssignment pod count must equal the PodSet count")
							g.Expect(totalPods).To(gomega.Equal(podCount))
							g.Expect(nodes.Len()).To(gomega.Equal(podCount),
								"each pod must be on a distinct node (no double-booking)")
						}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})
				// Fixes https://github.com/kubernetes-sigs/kueue/issues/9210
				ginkgo.It("should fallback to greedy assignment when replacement pod conflicts with already running pod", framework.SlowSpec, func() {
					// Scenario: This test simulates an edge case during node replacement where a running pod (p1, rank 1)
					// is occupying a node (x3) that is assigned to a different rank (rank 0) in the TopologyAssignment.
					// This can happen in practice if a terminating pod is deleted very quickly during a node hotswap,
					// causing the replacement pod to receive NodeSelectors for the occupied node based on its job labels.
					// To prevent assigning multiple pods to the same node, the ungater detects this rank mismatch
					// between the running pod and the topology assignment, and falls back to greedy assignment.
					// This ensures the new pod (p0) is safely placed on the remaining available node (x1).
					var wl1 *kueue.Workload

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl-greedy", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x3"}},
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
					})

					var p1 *corev1.Pod
					ginkgo.By("creating p1 manually assigned to x3 (assigned to rank 0) but given rank 1 to simulate mismatch", func() {
						p1 = testingpod.MakePod("p1-running", ns.Name).
							Annotation(kueue.WorkloadAnnotation, wl1.Name).
							Annotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
							Label(batchv1.JobCompletionIndexAnnotation, "1"). // rank 1
							Label(constants.PodSetLabel, "worker").
							NodeSelector(corev1.LabelHostname, "x3"). // assigned to rank 0, but this is rank 1
							Obj()
						behavioral.MustCreate(ctx, k8sClient, p1)
					})

					var p0 *corev1.Pod
					ginkgo.By("creating replacement p0", func() {
						p0 = testingpod.MakePod("p0-replacement", ns.Name).
							Annotation(kueue.WorkloadAnnotation, wl1.Name).
							Annotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
							Label(batchv1.JobCompletionIndexAnnotation, "0"). // rank 0
							Label(constants.PodSetLabel, "worker").
							TopologySchedulingGate().
							Obj()
						behavioral.MustCreate(ctx, k8sClient, p0)
					})

					ginkgo.By("verify p0 is ungated and assigned to a node other than x3 since x3 is occupied", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							pod := &corev1.Pod{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "p0-replacement"}, pod)).To(gomega.Succeed())
							g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
							g.Expect(pod.Spec.NodeSelector).Should(gomega.HaveKey(corev1.LabelHostname))
							g.Expect(pod.Spec.NodeSelector[corev1.LabelHostname]).To(gomega.Equal("x1"))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						behavioral.ExpectPodSchedulingGateRemovalSecondsMetricLessOrEqual(kueue.TopologySchedulingGate, kueue.ClusterQueueReference(clusterQueue.Name), false, 1)
					})
				})

				ginkgo.It("should ungate the pod at completion index 2 into the domain freed by the succeeded pod at index 0", func() {
					// An Indexed Job with completions above parallelism creates the pod at
					// completion index 2 once the pod at index 0 succeeds.
					var wl *kueue.Workload
					expectUngated := func(pod *corev1.Pod) {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
							g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
							g.Expect(pod.Spec.NodeSelector).Should(gomega.HaveKey(corev1.LabelHostname))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					}

					ginkgo.By("creating and admitting a workload ranked by the completion index", func() {
						wl = utiltestingapi.MakeWorkload("wl-rotation", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
					})

					gatedPod := testingpod.MakePod("", ns.Name).
						Annotation(kueue.WorkloadAnnotation, wl.Name).
						Annotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
						Label(constants.PodSetLabel, "worker").
						TopologySchedulingGate()
					var pod0 *corev1.Pod
					ginkgo.By("ungating the pods at completion index 0 and 1", func() {
						pod0 = gatedPod.Clone().Name("worker-0").Label(batchv1.JobCompletionIndexAnnotation, "0").Obj()
						behavioral.MustCreate(ctx, k8sClient, pod0)
						pod1 := gatedPod.Clone().Name("worker-1").Label(batchv1.JobCompletionIndexAnnotation, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, pod1)
						expectUngated(pod0)
						expectUngated(pod1)
						gomega.Expect(pod1.Spec.NodeSelector).NotTo(gomega.Equal(pod0.Spec.NodeSelector))
					})

					ginkgo.By("marking the pod at completion index 0 as succeeded", func() {
						integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod0)
					})

					ginkgo.By("verifying the pod at completion index 2 is ungated into the freed domain", func() {
						pod2 := gatedPod.Clone().Name("worker-2").Label(batchv1.JobCompletionIndexAnnotation, "2").Obj()
						behavioral.MustCreate(ctx, k8sClient, pod2)
						expectUngated(pod2)
						gomega.Expect(pod2.Spec.NodeSelector).To(gomega.Equal(pod0.Spec.NodeSelector))
					})
				})
			})
		})

		ginkgo.Context("TAS features, preemption and provisioning", func() {
			ginkgo.When("TASNodeFailedReplacementFailFast is enabled", func() {
				var (
					nodes []corev1.Node
				)
				ginkgo.BeforeEach(func() {
					//        b1
					//     /      \
					//    r1       r2
					//   /  \     /  \
					//  x3  x1   x4  x2
					nodes = []corev1.Node{
						*testingnode.MakeNode("x3").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x3").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x1").
							Label("node-group", "tas").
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
						*testingnode.MakeNode("x4").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							Label(corev1.LabelHostname, "x4").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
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
						NodeLabel("node-group", "tas").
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
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should evict the Workload if no replacement is possible and place it on another rack", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x1"}},
									{Count: 1, Values: []string{"x3"}},
								},
							}),
						))
					})

					ginkgo.By("making the node NotReady 30s in the past", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verify the workload is evicted due to no replacement possible", func() {
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)
						behavioral.ExpectEvictedWorkloadsTotalMetric(clusterQueue.Name, kueue.WorkloadEvictedDueToNodeFailures, "", "", 1)
						behavioral.ExpectTASNodeReplacementsTotalMetric(clusterQueue.Name, metrics.TASNodeReplacementResultNoReplacement, 1)
						gomega.Eventually(func(g gomega.Gomega) {
							updatedWl := &kueue.Workload{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), updatedWl)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.BeEmpty())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is placed on another rack", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x2"}},
									{Count: 1, Values: []string{"x4"}},
								},
							}),
						))
					})
				})
				ginkgo.It("should defer the fail-fast eviction of a Workload while an in-flight eviction can free a replacement node", framework.SlowSpec, func() {
					makeRackWorkload := func(name string, count int) *kueue.Workload {
						return utiltestingapi.MakeWorkload(name, ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("worker", count).
								RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
								Request(corev1.ResourceCPU, "1").
								Obj()).
							Obj()
					}
					admittedNode := func(g gomega.Gomega, wl *kueue.Workload) string {
						ginkgo.GinkgoHelper()
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						g.Expect(wl.Status.Admission).NotTo(gomega.BeNil())
						g.Expect(wl.Status.Admission.PodSetAssignments).NotTo(gomega.BeEmpty())
						for domain := range utiltas.InternalSeqFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment) {
							return domain.Values[len(domain.Values)-1]
						}
						return ""
					}

					var foo, victim *kueue.Workload
					ginkgo.By("admitting a workload on a node of the first rack", func() {
						foo = makeRackWorkload("foo", 1)
						behavioral.MustCreate(ctx, k8sClient, foo)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, foo)
					})

					ginkgo.By("admitting a workload that will be evicted on the remaining node of the same rack", func() {
						victim = makeRackWorkload("victim", 1)
						behavioral.MustCreate(ctx, k8sClient, victim)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, victim)
					})

					ginkgo.By("occupying the second rack so the only replacement capacity is the victim node", func() {
						guard := makeRackWorkload("guard", 2)
						behavioral.MustCreate(ctx, k8sClient, guard)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, guard)
					})

					fooNode := admittedNode(gomega.Default, foo)
					victimNode := admittedNode(gomega.Default, victim)
					gomega.Expect(fooNode).NotTo(gomega.Equal(victimNode))

					ginkgo.By("marking the victim as evicted by preemption while it keeps its reservation, as when a preemption is in flight", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(victim), victim)).To(gomega.Succeed())
							g.Expect(workloadpatching.PatchAdmissionStatus(ctx, k8sClient, victim, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
								return workload.SetEvictedCondition(wl, behavioral.RealClock.Now(), kueue.WorkloadEvictedByPreemption, "Preempted to accommodate a workload"), nil
							})).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("making the node running foo NotReady to trigger a failed replacement", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: fooNode}, nodeToUpdate)).Should(gomega.Succeed())
						behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
						})
					})

					ginkgo.By("verifying foo keeps its reservation and is not evicted while the eviction is in flight", func() {
						// Wait until foo has been re-processed: it records the unhealthy
						// node, keeps its quota reservation and is not marked evicted.
						gomega.Eventually(func(g gomega.Gomega) {
							var updated kueue.Workload
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foo), &updated)).To(gomega.Succeed())
							g.Expect(updated.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: fooNode}))
							g.Expect(workload.HasQuotaReservation(&updated)).To(gomega.BeTrue())
							g.Expect(apimeta.FindStatusCondition(updated.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeNil())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						// The deferral must be stable: the workload is re-evaluated each
						// scheduling cycle until the evicted workload is removed, and no
						// cycle may fail-fast evict it in the meantime. The evicted
						// workload must keep holding its reservation (and therefore its
						// usage) for the whole window, which is what keeps the replacement
						// from fitting yet.
						gomega.Consistently(func(g gomega.Gomega) {
							var updatedFoo, updatedVictim kueue.Workload
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foo), &updatedFoo)).To(gomega.Succeed())
							g.Expect(workload.HasQuotaReservation(&updatedFoo)).To(gomega.BeTrue())
							g.Expect(apimeta.FindStatusCondition(updatedFoo.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeNil())
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(victim), &updatedVictim)).To(gomega.Succeed())
							g.Expect(workload.HasQuotaReservation(&updatedVictim)).To(gomega.BeTrue())
						}, 3*time.Second, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("removing the evicted workload so it frees the node foo needs", func() {
						// An evicted workload keeps its usage until it is removed from the
						// cache. Finishing the eviction would requeue the victim, and with
						// no higher-priority workload waiting it would simply be re-admitted
						// onto the same node. Deleting the victim is what frees the capacity
						// without re-queueing it.
						gomega.Expect(k8sClient.Delete(ctx, victim)).To(gomega.Succeed())
					})

					ginkgo.By("verifying foo completes the replacement on the freed node", func() {
						// foo keeps its quota reservation (and therefore its old admission)
						// while deferred, so wait for the admission to move to the node
						// freed by the victim.
						// Second-pass requeues use exponential backoff (capped at 30s), so
						// allow enough time for the next retry after the removal.
						gomega.Eventually(func(g gomega.Gomega) {
							var updated kueue.Workload
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foo), &updated)).To(gomega.Succeed())
							g.Expect(updated.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: fooNode}))
							g.Expect(admittedNode(g, foo)).To(gomega.Equal(victimNode))
						}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should update workload UnhealthyNodes immediately when node has NoExecute taint and TASReplaceNodeOnPodTermination is disabled", framework.SlowSpec, func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceNodeOnPodTermination, false)

					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})

					ginkgo.By("applying NoExecute taint to the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, corev1.Taint{
							Key:    "example.com/failure",
							Value:  "true",
							Effect: corev1.TaintEffectNoExecute,
						})
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload eventually gets an entry in unhealthyNodes list", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should not evict workload when node has NoSchedule taint, one pod is Running and another is Terminated", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})

					var pod1, pod2 *corev1.Pod
					ginkgo.By("creating two pods for the workload assigned to nodeName", func() {
						pod1 = testingpod.MakePod("pod1", ns.Name).
							Annotation(kueue.WorkloadAnnotation, "wl1").
							NodeSelector("kubernetes.io/hostname", nodeName).
							NodeName(nodeName).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod1)

						pod2 = testingpod.MakePod("pod2", ns.Name).
							Annotation(kueue.WorkloadAnnotation, "wl1").
							NodeSelector("kubernetes.io/hostname", nodeName).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod2)
					})

					ginkgo.By("setting pod1 to Running and pod2 to Failed", func() {
						pod1.Status.Phase = corev1.PodRunning
						gomega.Expect(k8sClient.Status().Update(ctx, pod1)).Should(gomega.Succeed())

						pod2.Status.Phase = corev1.PodFailed
						gomega.Expect(k8sClient.Status().Update(ctx, pod2)).Should(gomega.Succeed())
					})

					ginkgo.By("applying NoSchedule taint to the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, corev1.Taint{
							Key:    "example.com/unschedulable",
							Value:  "true",
							Effect: corev1.TaintEffectNoSchedule,
						})
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify workload stays healthy and UnhealthyNodes remains empty", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.BeEmpty())
						}, 2*time.Second, behavioral.ShortInterval).Should(gomega.Succeed())
					})
				})
				ginkgo.It("should NOT update workload UnhealthyNodes immediately when node has NoExecute taint and TASReplaceNodeOnPodTermination is enabled", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})

					var pod *corev1.Pod
					ginkgo.By("creating a pod for the workload assigned to nodeName", func() {
						pod = testingpod.MakePod("pod1", ns.Name).
							Annotation(kueue.WorkloadAnnotation, "wl1").
							Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
							NodeName(nodeName).
							// envtest doesn't set deletion timestamp when there is no finalizer and we need it for node controller to be triggered
							KueueFinalizer().
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod)
					})

					ginkgo.By("applying NoExecute taint to the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, corev1.Taint{
							Key:    "example.com/proactive",
							Value:  "true",
							Effect: corev1.TaintEffectNoExecute,
						})
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify UnhealthyNodes is NOT updated while pod is running", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("deleting the pod", func() {
						gomega.Expect(k8sClient.Delete(ctx, pod)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload eventually gets an entry in unhealthyNodes list", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("remove pod finalizer to allow cleanup", func() {
						gomega.Expect(client.IgnoreNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod))).Should(gomega.Succeed())
						pod.Finalizers = nil
						gomega.Expect(client.IgnoreNotFound(k8sClient.Update(ctx, pod))).Should(gomega.Succeed())
					})
				})
				ginkgo.It("should selectively recover workload health based on tolerations of remaining taints", framework.SlowSpec, func() {
					var wl1, wl2 *kueue.Workload
					nodeName := nodes[0].Name // x3
					taintA := corev1.Taint{Key: "example.com/taint-a", Value: "true", Effect: corev1.TaintEffectNoExecute}
					taintB := corev1.Taint{Key: "example.com/taint-b", Value: "true", Effect: corev1.TaintEffectNoExecute}

					ginkgo.By("creating workloads", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								NodeSelector(map[string]string{corev1.LabelHostname: nodeName}).
								Toleration(corev1.Toleration{
									Key:      taintA.Key,
									Operator: corev1.TolerationOpEqual,
									Value:    taintA.Value,
									Effect:   taintA.Effect,
								}).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "100m").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)

						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								NodeSelector(map[string]string{corev1.LabelHostname: nodeName}).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "100m").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the workloads are admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)
					})

					ginkgo.By("applying both taints to the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, taintA, taintB)
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify both workloads eventually get an entry in unhealthyNodes list", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))

							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
							g.Expect(wl2.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("removing Taint B from the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = []corev1.Taint{taintA}
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify WL1 becomes healthy while WL2 stays unhealthy", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))

							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
							g.Expect(wl2.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})
				ginkgo.It("should evict workload when multiple assigned nodes get NoExecute taints", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					node1Name := "x3"
					node2Name := "x1"
					taint := corev1.Taint{Key: "example.com/failure", Value: "true", Effect: corev1.TaintEffectNoExecute}

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						ta := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						gomega.Expect(ta.Domains).To(gomega.HaveLen(2))
						node1Name = ta.Domains[0].Values[0]
						node2Name = ta.Domains[1].Values[0]
					})

					ginkgo.By("applying NoExecute taint to the first node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: node1Name}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, taint)
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("applying NoExecute taint to the second node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: node2Name}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, taint)
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is evicted due to multiple node failures", func() {
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							updatedWl := &kueue.Workload{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), updatedWl)).To(gomega.Succeed())
							g.Expect(updatedWl.Status.UnhealthyNodes).To(gomega.BeEmpty(), "UnhealthyNodes should be cleared after eviction due to multiple node failures")
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})
				ginkgo.It("should replace a tainted node with a new one within the same block", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := "x3"
					taint := corev1.Taint{Key: "example.com/failure", Value: "true", Effect: corev1.TaintEffectNoExecute}

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						ta := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						gomega.Expect(ta.Domains).To(gomega.HaveLen(2))
						nodeName = ta.Domains[0].Values[0]
					})

					ginkgo.By("applying NoExecute taint to the first node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, taint)
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify that workload is rescheduled using a free node in the same block", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							ta := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)
							g.Expect(ta.Domains).To(gomega.HaveLen(2))
							assignedNode1 := ta.Domains[0].Values[0]
							assignedNode2 := ta.Domains[1].Values[0]
							g.Expect([]string{assignedNode1, assignedNode2}).NotTo(gomega.ContainElement(nodeName))
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should catch and terminate a late pod assigned to a replaced node", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := "x3"
					taint := corev1.Taint{Key: "example.com/failure", Value: "true", Effect: corev1.TaintEffectNoExecute}

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						ta := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						gomega.Expect(ta.Domains).To(gomega.HaveLen(2))
						nodeName = ta.Domains[0].Values[0]
					})

					// We must clear the NodeName to ensure the pods are treated as truly Pending (unscheduled)
					// rather than running/scheduled pods in Pending phase.
					createPodsForWorkload(wl1, ns.Name, false, false)

					ginkgo.By("applying NoExecute taint to the first node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, taint)
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify that originally scheduled pods are automatically marked as Failed by Kueue", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							var pods corev1.PodList
							g.Expect(k8sClient.List(ctx, &pods, client.InNamespace(ns.Name), client.MatchingLabels{kueue.WorkloadAnnotation: wl1.Name})).Should(gomega.Succeed())
							for _, pod := range pods.Items {
								g.Expect(pod.Status.Phase).To(gomega.Equal(corev1.PodFailed))
								g.Expect(pod.Status.Conditions).To(gomega.ContainElement(gomega.BeComparableTo(corev1.PodCondition{
									Type:   "TerminatedByKueue",
									Status: corev1.ConditionTrue,
								}, cmpopts.IgnoreFields(corev1.PodCondition{}, "LastTransitionTime", "Message", "LastProbeTime", "Reason"))))
							}
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify that workload is rescheduled using a free node in the same block", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							ta := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)
							g.Expect(ta.Domains).To(gomega.HaveLen(2))
							assignedNode1 := ta.Domains[0].Values[0]
							assignedNode2 := ta.Domains[1].Values[0]
							g.Expect([]string{assignedNode1, assignedNode2}).NotTo(gomega.ContainElement(nodeName))
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					var latePod *corev1.Pod
					ginkgo.By("simulating a late pod mapped to the old failed node by its nodeSelector", func() {
						latePod = testingpod.MakePod(fmt.Sprintf("%s-late-arriving", wl1.Name), ns.Name).
							Annotation(kueue.WorkloadAnnotation, wl1.Name).
							Annotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
							Annotation(kueue.WorkloadSliceNameAnnotation, wl1.Name).
							NodeSelector(corev1.LabelHostname, nodeName).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, latePod)

						// The controller only listens to Pending pods
						latePod.Status.Phase = corev1.PodPending
						gomega.Expect(k8sClient.Status().Update(ctx, latePod)).Should(gomega.Succeed())
					})

					ginkgo.By("verify that the controller catches and fails the late pod", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							updatedPod := &corev1.Pod{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(latePod), updatedPod)).To(gomega.Succeed())
							g.Expect(updatedPod.Status.Phase).To(gomega.Equal(corev1.PodFailed))
							g.Expect(updatedPod.Status.Conditions).To(gomega.ContainElement(gomega.BeComparableTo(corev1.PodCondition{
								Type:   "TerminatedByKueue",
								Status: corev1.ConditionTrue,
							}, cmpopts.IgnoreFields(corev1.PodCondition{}, "LastTransitionTime", "Message", "LastProbeTime", "Reason"))))
						}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should evict the Workload if no replacement is possible after NoExecute taint", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name // x3
					taint := corev1.Taint{Key: "example.com/failure", Value: "true", Effect: corev1.TaintEffectNoExecute}

					ginkgo.By("creating a workload requiring a full rack", func() {
						// Rack r2 has exactly 2 nodes: x4 and x2. If one fails, it cannot be replaced within the same rack.
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted on a rack", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						ta := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						gomega.Expect(ta.Domains).To(gomega.HaveLen(2))
						nodeName = ta.Domains[0].Values[0]
					})

					ginkgo.By("applying NoExecute taint to one of the assigned nodes", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, taint)
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is evicted due to no replacement possible", func() {
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							updatedWl := &kueue.Workload{}
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), updatedWl)).To(gomega.Succeed())
							g.Expect(updatedWl.Status.UnhealthyNodes).To(gomega.BeEmpty())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is eventually placed on another rack", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						ta := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						gomega.Expect(ta.Domains).To(gomega.HaveLen(2))
						assignedNode1 := ta.Domains[0].Values[0]
						assignedNode2 := ta.Domains[1].Values[0]
						gomega.Expect([]string{assignedNode1, assignedNode2}).NotTo(gomega.ContainElement(nodeName))
					})
				})
				ginkgo.It("should not evict workload when nodes get NoExecute taints that are tolerated", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					node1Name := "x3"
					node2Name := "x1"
					taint := corev1.Taint{Key: "example.com/tolerable", Value: "true", Effect: corev1.TaintEffectNoExecute}

					ginkgo.By("creating a workload with a toleration for the taint", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Toleration(corev1.Toleration{
									Key:      taint.Key,
									Operator: corev1.TolerationOpEqual,
									Value:    taint.Value,
									Effect:   taint.Effect,
								}).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						ta := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						gomega.Expect(ta.Domains).To(gomega.HaveLen(2))
						node1Name = ta.Domains[0].Values[0]
						node2Name = ta.Domains[1].Values[0]
					})

					ginkgo.By("applying the tolerated NoExecute taint to the first node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: node1Name}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, taint)
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("applying the tolerated NoExecute taint to the second node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: node2Name}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, taint)
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify workload stays healthy and UnhealthyNodes remains empty", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.BeEmpty())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should evict workload when node has NoSchedule taint and no pods are present", framework.SlowSpec, func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceNodeOnPodTermination, false)

					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})

					ginkgo.By("applying NoSchedule taint to the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, corev1.Taint{
							Key:    "example.com/unschedulable",
							Value:  "true",
							Effect: corev1.TaintEffectNoSchedule,
						})
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload eventually gets an entry in unhealthyNodes list", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should NOT update UnhealthyNodes immediately when node has NoSchedule taint and a pod is running", framework.SlowSpec, func() {
					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})

					var pod *corev1.Pod
					ginkgo.By("creating a running pod for the workload assigned to nodeName", func() {
						pod = testingpod.MakePod("pod1", ns.Name).
							Annotation(kueue.WorkloadAnnotation, "wl1").
							Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
							NodeName(nodeName).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod)

						pod.Status.Phase = corev1.PodRunning
						gomega.Expect(k8sClient.Status().Update(ctx, pod)).Should(gomega.Succeed())
					})

					ginkgo.By("applying NoSchedule taint to the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, corev1.Taint{
							Key:    "example.com/unschedulable",
							Value:  "true",
							Effect: corev1.TaintEffectNoSchedule,
						})
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify UnhealthyNodes is NOT updated while pod is running", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("deleting the pod", func() {
						gomega.Expect(k8sClient.Delete(ctx, pod)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload eventually gets an entry in unhealthyNodes list", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should NOT update UnhealthyNodes when node has NoSchedule taint and the running pod then succeeds", framework.SlowSpec, func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceNodeOnNodeTaints, true)
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASReplaceNodeOnPodTermination, true)
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASKeepNodeWithSucceededPods, true)

					var wl1 *kueue.Workload
					nodeName := nodes[0].Name

					ginkgo.By("creating a workload with a single pod assigned to nodeName", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								NodeSelector(map[string]string{corev1.LabelHostname: nodeName}).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})

					var pod *corev1.Pod
					ginkgo.By("creating a running pod for the workload on nodeName, annotated to keep the node", func() {
						pod = testingpod.MakePod("pod1", ns.Name).
							Annotation(kueue.WorkloadAnnotation, wl1.Name).
							Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
							Annotation(kueue.PodSetFailedNodeWithSucceededPodsAnnotation, kueue.PodSetFailedNodeWithSucceededPodsKeep).
							Label(constants.PodSetLabel, "worker").
							NodeSelector(corev1.LabelHostname, nodeName).
							NodeName(nodeName).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod)

						pod.Status.Phase = corev1.PodRunning
						pod.Status.Conditions = []corev1.PodCondition{{
							Type:               corev1.PodScheduled,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.Now(),
						}}
						gomega.Expect(k8sClient.Status().Update(ctx, pod)).Should(gomega.Succeed())
					})

					ginkgo.By("applying NoSchedule taint to the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Spec.Taints = append(nodeToUpdate.Spec.Taints, corev1.Taint{
							Key:    "example.com/unschedulable",
							Value:  "true",
							Effect: corev1.TaintEffectNoSchedule,
						})
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify UnhealthyNodes stays empty while the pod is running", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).Should(gomega.BeEmpty())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("marking the pod as succeeded", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
							pod.Status.Phase = corev1.PodSucceeded
							g.Expect(k8sClient.Status().Update(ctx, pod)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify UnhealthyNodes stays empty and the workload stays admitted", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.UnhealthyNodes).Should(gomega.BeEmpty())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})
				})
			})
			ginkgo.When("TASBalancePlacement is enabled", func() {
				var (
					nodes []corev1.Node
				)
				ginkgo.BeforeEach(func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASBalancedPlacement, true)
					nodes = []corev1.Node{
						*testingnode.MakeNode("x1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x1").
							StatusAllocatable(corev1.ResourceList{
								"nvidia.com/gpu":      resource.MustParse("12"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x2").
							StatusAllocatable(corev1.ResourceList{
								"nvidia.com/gpu":      resource.MustParse("12"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x3").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							Label(corev1.LabelHostname, "x3").
							StatusAllocatable(corev1.ResourceList{
								"nvidia.com/gpu":      resource.MustParse("14"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x4").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							Label(corev1.LabelHostname, "x4").
							StatusAllocatable(corev1.ResourceList{
								"nvidia.com/gpu":      resource.MustParse("6"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource("nvidia.com/gpu", "40").Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("place the workers evenly on selected nodes", func() {
					var wl1 *kueue.Workload

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 16).
								PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
								SliceRequiredTopologyRequest(corev1.LabelHostname).
								SliceSizeTopologyRequest(4).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request("nvidia.com/gpu", "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 8, Values: []string{"x1"}},
									{Count: 8, Values: []string{"x2"}},
								},
							}),
						))
					})
				})
				ginkgo.It("place the leader and workers evenly on selected nodes", func() {
					var wl1 *kueue.Workload

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(
								*utiltestingapi.MakePodSet("leader", 1).
									PodSetGroup("group").
									PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
									// Leader slice settings are not required for grouped leader-worker placement.
									// Workers drive slice topology, while leader is handled as a reserved slot.
									Request("nvidia.com/gpu", "1").
									Obj(),
								*utiltestingapi.MakePodSet("worker", 30).
									PodSetGroup("group").
									PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(5).
									Request("nvidia.com/gpu", "1").
									Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[1].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 10, Values: []string{"x1"}},
									{Count: 10, Values: []string{"x2"}},
									{Count: 10, Values: []string{"x3"}},
								},
							}),
						))
					})
				})
			})
			ginkgo.When("2-level TAS with PodSet grouping", func() {
				const (
					resourceGPU = "example.com/gpu"
				)
				var (
					nodes []corev1.Node
				)
				ginkgo.BeforeEach(func() {
					// Block b1 has 24 GPUs (x1: 12, x2: 12), sufficient for leader (1) + workers (20).
					// Block b2 has 20 GPUs (x3: 10, x4: 10), sufficient for workers (20) alone, but not leader (1) + workers (20).
					nodes = []corev1.Node{
						*testingnode.MakeNode("x1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x1").
							StatusAllocatable(corev1.ResourceList{
								resourceGPU:           resource.MustParse("12"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x2").
							StatusAllocatable(corev1.ResourceList{
								resourceGPU:           resource.MustParse("12"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x3").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b2").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							Label(corev1.LabelHostname, "x3").
							StatusAllocatable(corev1.ResourceList{
								resourceGPU:           resource.MustParse("10"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x4").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b2").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							Label(corev1.LabelHostname, "x4").
							StatusAllocatable(corev1.ResourceList{
								resourceGPU:           resource.MustParse("10"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
							Resource(resourceGPU, "44").
							Resource(corev1.ResourceCPU, "10").
							Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("place the leader and workers with required block level and sliced hostname level in block b1 when total GPUs exceed b2 capacity", func() {
					var wl1 *kueue.Workload

					ginkgo.By("creating a workload with grouping and 2-level slicing requiring 21 GPUs", func() {
						wl1 = utiltestingapi.MakeWorkload("wl-grouped-sliced-b1", ns.Name).
							PodSets(
								*utiltestingapi.MakePodSet("leader", 1).
									PodSetGroup("group-2level").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									Request(resourceGPU, "1").
									Obj(),
								*utiltestingapi.MakePodSet("worker", 20).
									PodSetGroup("group-2level").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(5).
									Request(resourceGPU, "1").
									Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted in block b1", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).ShouldNot(gomega.BeNil())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[1].TopologyAssignment).ShouldNot(gomega.BeNil())

						leaderTA := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						workerTA := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[1].TopologyAssignment)

						gomega.Expect(leaderTA.Levels).To(gomega.Equal([]string{corev1.LabelHostname}))
						gomega.Expect(workerTA.Levels).To(gomega.Equal([]string{corev1.LabelHostname}))

						// Total pods assigned match requests
						gomega.Expect(assignedPodCount(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)).To(gomega.Equal(int32(1)))
						gomega.Expect(assignedPodCount(wl1.Status.Admission.PodSetAssignments[1].TopologyAssignment)).To(gomega.Equal(int32(20)))

						// Verify leader and workers are placed together in block b1 (the only block with capacity >= 21 GPUs).
						// Workers are sliced at hostname level with slice size 5, so on nodes x1 (12 GPUs) and x2 (12 GPUs)
						// they are placed 10 + 10.
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"x1"}},
								},
							}),
						))
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[1].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 10, Values: []string{"x1"}},
									{Count: 10, Values: []string{"x2"}},
								},
							}),
						))
					})
				})

				ginkgo.It("place the leader and workers in block b2 when 19 workers with slice size 5 and 1 leader fit best in b2", func() {
					var wl *kueue.Workload

					ginkgo.By("creating a workload with 1 leader and 19 workers with slice size 5", func() {
						wl = utiltestingapi.MakeWorkload("wl-grouped-sliced-19-workers", ns.Name).
							PodSets(
								*utiltestingapi.MakePodSet("leader", 1).
									PodSetGroup("group-2level").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									Request(resourceGPU, "1").
									Obj(),
								*utiltestingapi.MakePodSet("worker", 19).
									PodSetGroup("group-2level").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(5).
									Request(resourceGPU, "1").
									Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verifying the workload is admitted in block b2 with all 19 worker pods assigned", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).ShouldNot(gomega.BeNil())
						gomega.Expect(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment).ShouldNot(gomega.BeNil())

						leaderTA := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						workerTA := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment)

						gomega.Expect(leaderTA.Levels).To(gomega.Equal([]string{corev1.LabelHostname}))
						gomega.Expect(workerTA.Levels).To(gomega.Equal([]string{corev1.LabelHostname}))

						// Leader pod assigned matches request
						gomega.Expect(assignedPodCount(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)).To(gomega.Equal(int32(1)))
						// 19 workers with slice size 5 yields 3 full slices (15 pods) + 1 partial slice (4 pods) = 19 pods assigned
						gomega.Expect(assignedPodCount(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment)).To(gomega.Equal(int32(19)))

						for i, domain := range workerTA.Domains {
							if i < len(workerTA.Domains)-1 {
								gomega.Expect(domain.Count % 5).To(gomega.Equal(int32(0)))
							} else {
								gomega.Expect(domain.Count % 5).To(gomega.Equal(int32(4)))
							}
						}

						// Verify best-fit places leader and workers in block b2 (closer fit: 3 slices in b2 vs 4 in b1)
						nodeMap := make(map[string]*corev1.Node, len(nodes))
						for i := range nodes {
							nodeMap[nodes[i].Name] = &nodes[i]
						}
						leaderBlock := nodeMap[leaderTA.Domains[0].Values[0]].Labels[utiltesting.DefaultBlockTopologyLevel]
						gomega.Expect(leaderBlock).To(gomega.Equal("b2"))
						for _, domain := range workerTA.Domains {
							workerBlock := nodeMap[domain.Values[0]].Labels[utiltesting.DefaultBlockTopologyLevel]
							gomega.Expect(workerBlock).To(gomega.Equal("b2"))
						}
					})
				})

				ginkgo.It("place the leader and workers in block b2 when the leader requires no GPUs and 20 workers fit exactly in b2", func() {
					var wl *kueue.Workload

					ginkgo.By("creating a workload with 1 leader (0 GPUs) and 20 workers (1 GPU each, slice size 5)", func() {
						wl = utiltestingapi.MakeWorkload("wl-grouped-sliced-no-gpu-leader", ns.Name).
							PodSets(
								*utiltestingapi.MakePodSet("leader", 1).
									PodSetGroup("group-2level").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									Request(corev1.ResourceCPU, "100m").
									Obj(),
								*utiltestingapi.MakePodSet("worker", 20).
									PodSetGroup("group-2level").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(5).
									Request(resourceGPU, "1").
									Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verifying the workload is admitted in block b2 with all 20 worker pods assigned", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).ShouldNot(gomega.BeNil())
						gomega.Expect(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment).ShouldNot(gomega.BeNil())

						leaderTA := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						workerTA := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment)

						gomega.Expect(leaderTA.Levels).To(gomega.Equal([]string{corev1.LabelHostname}))
						gomega.Expect(workerTA.Levels).To(gomega.Equal([]string{corev1.LabelHostname}))

						// Total pods assigned match requests
						gomega.Expect(assignedPodCount(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)).To(gomega.Equal(int32(1)))
						gomega.Expect(assignedPodCount(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment)).To(gomega.Equal(int32(20)))

						// All worker domain counts are multiples of slice size (5)
						for _, domain := range workerTA.Domains {
							gomega.Expect(domain.Count % 5).To(gomega.Equal(int32(0)))
						}

						// Verify best-fit places leader and workers in block b2 (exact 20 GPUs fit vs 24 GPUs in b1)
						nodeMap := make(map[string]*corev1.Node, len(nodes))
						for i := range nodes {
							nodeMap[nodes[i].Name] = &nodes[i]
						}
						leaderBlock := nodeMap[leaderTA.Domains[0].Values[0]].Labels[utiltesting.DefaultBlockTopologyLevel]
						gomega.Expect(leaderBlock).To(gomega.Equal("b2"))
						for _, domain := range workerTA.Domains {
							workerBlock := nodeMap[domain.Values[0]].Labels[utiltesting.DefaultBlockTopologyLevel]
							gomega.Expect(workerBlock).To(gomega.Equal("b2"))
						}
					})
				})

				ginkgo.It("should not admit workload when leader and sliced workers cannot fit together in any single required block domain", func() {
					var wl *kueue.Workload

					ginkgo.By("creating a workload requiring 26 GPUs in the same group where max block capacity is 24", func() {
						// Block b1 has 24 GPUs, Block b2 has 20 GPUs. Total quota is 44 GPUs.
						// Workload requires 1 leader (1 GPU) + 25 workers (1 GPU each, slice size 5) = 26 GPUs.
						// Since neither block can fit 26 GPUs, the workload cannot be admitted even though
						// cluster quota is sufficient.
						wl = utiltestingapi.MakeWorkload("wl-grouped-sliced-overflow", ns.Name).
							PodSets(
								*utiltestingapi.MakePodSet("leader", 1).
									PodSetGroup("group-2level").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									Request(resourceGPU, "1").
									Obj(),
								*utiltestingapi.MakePodSet("worker", 25).
									PodSetGroup("group-2level").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(5).
									Request(resourceGPU, "1").
									Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verifying the workload is not admitted", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
					})
				})

				ginkgo.It("place multiple grouped and sliced workloads on separate blocks when each block fits only one workload", func() {
					var wl1, wl2 *kueue.Workload

					ginkgo.By("creating two workloads each requiring 16 GPUs (1 leader + 15 workers with slice size 5)", func() {
						// Block b1 has 24 GPUs, Block b2 has 20 GPUs.
						// Each workload requires 16 GPUs.
						// Neither block can fit both (32 > 24 and 32 > 20).
						// The two workloads must be admitted onto different blocks.
						wl1 = utiltestingapi.MakeWorkload("wl-grouped-sliced-1", ns.Name).
							PodSets(
								*utiltestingapi.MakePodSet("leader", 1).
									PodSetGroup("group-2level-1").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									Request(resourceGPU, "1").
									Obj(),
								*utiltestingapi.MakePodSet("worker", 15).
									PodSetGroup("group-2level-1").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(5).
									Request(resourceGPU, "1").
									Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)

						wl2 = utiltestingapi.MakeWorkload("wl-grouped-sliced-2", ns.Name).
							PodSets(
								*utiltestingapi.MakePodSet("leader", 1).
									PodSetGroup("group-2level-2").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									Request(resourceGPU, "1").
									Obj(),
								*utiltestingapi.MakePodSet("worker", 15).
									PodSetGroup("group-2level-2").
									RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(5).
									Request(resourceGPU, "1").
									Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					var nodeMap map[string]*corev1.Node
					ginkgo.By("verifying both workloads are admitted onto different blocks", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())

						nodeMap = make(map[string]*corev1.Node, len(nodes))
						for i := range nodes {
							nodeMap[nodes[i].Name] = &nodes[i]
						}

						wl1LeaderTA := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						wl2LeaderTA := utiltas.InternalFrom(wl2.Status.Admission.PodSetAssignments[0].TopologyAssignment)
						wl1WorkerTA := utiltas.InternalFrom(wl1.Status.Admission.PodSetAssignments[1].TopologyAssignment)
						wl2WorkerTA := utiltas.InternalFrom(wl2.Status.Admission.PodSetAssignments[1].TopologyAssignment)

						wl1LeaderBlock := nodeMap[wl1LeaderTA.Domains[0].Values[0]].Labels[utiltesting.DefaultBlockTopologyLevel]
						wl2LeaderBlock := nodeMap[wl2LeaderTA.Domains[0].Values[0]].Labels[utiltesting.DefaultBlockTopologyLevel]

						// One in b1, one in b2
						gomega.Expect(wl1LeaderBlock).NotTo(gomega.Equal(wl2LeaderBlock))

						// Verify worker domains for wl1 are all in wl1LeaderBlock, and for wl2 all in wl2LeaderBlock
						for _, domain := range wl1WorkerTA.Domains {
							gomega.Expect(nodeMap[domain.Values[0]].Labels[utiltesting.DefaultBlockTopologyLevel]).To(gomega.Equal(wl1LeaderBlock))
							gomega.Expect(domain.Count % 5).To(gomega.Equal(int32(0)))
						}
						for _, domain := range wl2WorkerTA.Domains {
							gomega.Expect(nodeMap[domain.Values[0]].Labels[utiltesting.DefaultBlockTopologyLevel]).To(gomega.Equal(wl2LeaderBlock))
							gomega.Expect(domain.Count % 5).To(gomega.Equal(int32(0)))
						}
					})
				})

				ginkgo.It("fall back across blocks when preferred block topology cannot fit all slices, while respecting required hostname slice topology", func() {
					var wl *kueue.Workload

					ginkgo.By("creating a workload requiring 36 GPUs with preferred block and slice size 5 requiring hostname", func() {
						// b1 has 24 GPUs, b2 has 20 GPUs. Total cluster capacity is 44 GPUs.
						// 36 GPUs (1 leader + 35 workers) cannot fit in b1 or b2 alone.
						// Because block is preferred, the scheduler falls back to the parent level,
						// placing slices across both blocks while still packing workers in multiples of 5 on hostnames.
						wl = utiltestingapi.MakeWorkload("wl-preferred-grouped-sliced-fallback", ns.Name).
							PodSets(
								*utiltestingapi.MakePodSet("leader", 1).
									PodSetGroup("group-pref").
									PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									Request(resourceGPU, "1").
									Obj(),
								*utiltestingapi.MakePodSet("worker", 35).
									PodSetGroup("group-pref").
									PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(5).
									Request(resourceGPU, "1").
									Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verifying the workload is admitted spanning across blocks with slice size preserved", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())

						workerTA := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment)
						gomega.Expect(assignedPodCount(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment)).To(gomega.Equal(int32(35)))

						nodeMap := make(map[string]*corev1.Node, len(nodes))
						for i := range nodes {
							nodeMap[nodes[i].Name] = &nodes[i]
						}

						blocksUsed := make(map[string]bool)
						for _, domain := range workerTA.Domains {
							gomega.Expect(domain.Count % 5).To(gomega.Equal(int32(0)))
							block := nodeMap[domain.Values[0]].Labels[utiltesting.DefaultBlockTopologyLevel]
							blocksUsed[block] = true
						}
						// Workload spans both blocks
						gomega.Expect(blocksUsed).To(gomega.HaveKey("b1"))
						gomega.Expect(blocksUsed).To(gomega.HaveKey("b2"))
					})
				})
			})
			ginkgo.When("PodSet slice size does not divide the PodSet count", func() {
				// When a slice-topology PodSet's slice size does not evenly divide its
				// count, the scheduler places floor(count/sliceSize)*sliceSize pods but
				// keeps the full Count, so the TopologyAssignment covers fewer pods than
				// Count. The first spec asserts the scheduler produces that state; the
				// second checks the ungater handles it with greedy assignment.
				var (
					nodes []corev1.Node
				)
				ginkgo.BeforeEach(func() {
					nodes = []corev1.Node{
						*testingnode.MakeNode("x1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x1").
							StatusAllocatable(corev1.ResourceList{
								"nvidia.com/gpu":      resource.MustParse("12"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x2").
							StatusAllocatable(corev1.ResourceList{
								"nvidia.com/gpu":      resource.MustParse("12"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource("nvidia.com/gpu", "40").Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.When("TASPartialSlices feature gate is disabled", func() {
					ginkgo.BeforeEach(func() {
						features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASPartialSlices, false)
					})

					ginkgo.It("scheduler persists Count greater than the sum of TopologyAssignment domains", func() {
						var wl *kueue.Workload

						ginkgo.By("creating a slice-topology workload whose count (3) is not divisible by the slice size (2)", func() {
							wl = utiltestingapi.MakeWorkload("wl-short-assignment", ns.Name).
								PodSets(*utiltestingapi.MakePodSet("worker", 3).
									PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(2).
									Obj()).
								Queue(kueue.LocalQueueName(localQueue.Name)).
								Request("nvidia.com/gpu", "1").
								Obj()
							behavioral.MustCreate(ctx, k8sClient, wl)
						})

						ginkgo.By("verifying it is admitted but the assignment covers only floor(3/2)*2=2 pods while Count stays 3", func() {
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
							gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())

							psa := wl.Status.Admission.PodSetAssignments[0]
							gomega.Expect(psa.Count).ShouldNot(gomega.BeNil())
							gomega.Expect(psa.TopologyAssignment).ShouldNot(gomega.BeNil())

							domainSum := assignedPodCount(psa.TopologyAssignment)

							gomega.Expect(*psa.Count).To(gomega.Equal(int32(3)))
							gomega.Expect(domainSum).To(gomega.Equal(int32(2)),
								"scheduler floors slice placement to floor(3/2)*2=2 pods")
							gomega.Expect(domainSum).To(gomega.BeNumerically("<", *psa.Count),
								"TopologyAssignment covers fewer pods than the PodSet count")
						})
					})

					ginkgo.It("ungater falls back to greedy assignment when a rank is out of range", func() {
						// The scheduler admits count 3 with an assignment covering only 2 pods
						// (see the sibling spec), so the gated Pod at completion index 2 has a
						// rank beyond rankToDomainID. The ungater falls back to greedy assignment
						// and ungates the two Pods that fit onto the domain, leaving the extra
						// Pod gated.
						var wl *kueue.Workload

						ginkgo.By("creating and admitting a rank-ordered slice-topology workload (count 3, slice size 2)", func() {
							wl = utiltestingapi.MakeWorkload("wl-ungater-oob", ns.Name).
								PodSets(*utiltestingapi.MakePodSet("worker", 3).
									PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
									PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(2).
									Obj()).
								Queue(kueue.LocalQueueName(localQueue.Name)).
								Request("nvidia.com/gpu", "1").
								Obj()
							behavioral.MustCreate(ctx, k8sClient, wl)
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						})

						ginkgo.By("creating 3 gated pods, including the out-of-range completion index 2", func() {
							for i := range 3 {
								pod := testingpod.MakePod(fmt.Sprintf("worker-%d", i), ns.Name).
									Annotation(kueue.WorkloadAnnotation, wl.Name).
									Annotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
									Label(batchv1.JobCompletionIndexAnnotation, strconv.Itoa(i)).
									Label(constants.PodSetLabel, "worker").
									TopologySchedulingGate().
									Obj()
								behavioral.MustCreate(ctx, k8sClient, pod)
							}
						})

						ginkgo.By("verifying the ungater ungates the 2 pods that fit", func() {
							gomega.Eventually(func(g gomega.Gomega) {
								var pods corev1.PodList
								g.Expect(k8sClient.List(ctx, &pods, client.InNamespace(ns.Name),
									client.MatchingLabels{constants.PodSetLabel: "worker"})).To(gomega.Succeed())
								g.Expect(countUngatedPods(pods.Items)).To(gomega.Equal(2),
									"the assignment spans 2 ranks, so greedy assignment ungates exactly 2 of the 3 pods")
							}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
						})
					})
				})

				ginkgo.When("TASPartialSlices feature gate is enabled", func() {
					ginkgo.It("scheduler covers all pods including the partial slice", func() {
						var wl *kueue.Workload

						ginkgo.By("creating a slice-topology workload whose count (3) is not divisible by the slice size (2)", func() {
							wl = utiltestingapi.MakeWorkload("wl-partial-assignment", ns.Name).
								PodSets(*utiltestingapi.MakePodSet("worker", 3).
									PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(2).
									Obj()).
								Queue(kueue.LocalQueueName(localQueue.Name)).
								Request("nvidia.com/gpu", "1").
								Obj()
							behavioral.MustCreate(ctx, k8sClient, wl)
						})

						ginkgo.By("verifying it is admitted and the assignment covers all 3 pods", func() {
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
							gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())

							psa := wl.Status.Admission.PodSetAssignments[0]
							gomega.Expect(psa.Count).ShouldNot(gomega.BeNil())
							gomega.Expect(psa.TopologyAssignment).ShouldNot(gomega.BeNil())

							domainSum := assignedPodCount(psa.TopologyAssignment)

							gomega.Expect(*psa.Count).To(gomega.Equal(int32(3)))
							gomega.Expect(domainSum).To(gomega.Equal(int32(3)),
								"scheduler admits all pods including the trailing partial slice")
						})
					})

					ginkgo.It("ungater ungates all pods without leaving trailing pods gated", func() {
						var wl *kueue.Workload

						ginkgo.By("creating and admitting a rank-ordered slice-topology workload (count 3, slice size 2)", func() {
							wl = utiltestingapi.MakeWorkload("wl-ungater-partial", ns.Name).
								PodSets(*utiltestingapi.MakePodSet("worker", 3).
									PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
									PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(2).
									Obj()).
								Queue(kueue.LocalQueueName(localQueue.Name)).
								Request("nvidia.com/gpu", "1").
								Obj()
							behavioral.MustCreate(ctx, k8sClient, wl)
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						})

						ginkgo.By("creating 3 gated pods", func() {
							for i := range 3 {
								pod := testingpod.MakePod(fmt.Sprintf("worker-partial-%d", i), ns.Name).
									Annotation(kueue.WorkloadAnnotation, wl.Name).
									Annotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
									Label(batchv1.JobCompletionIndexAnnotation, strconv.Itoa(i)).
									Label(constants.PodSetLabel, "worker").
									TopologySchedulingGate().
									Obj()
								behavioral.MustCreate(ctx, k8sClient, pod)
							}
						})

						ginkgo.By("verifying the ungater ungates all 3 pods", func() {
							gomega.Eventually(func(g gomega.Gomega) {
								var pods corev1.PodList
								g.Expect(k8sClient.List(ctx, &pods, client.InNamespace(ns.Name),
									client.MatchingLabels{constants.PodSetLabel: "worker"})).To(gomega.Succeed())
								g.Expect(countUngatedPods(pods.Items)).To(gomega.Equal(3),
									"the assignment covers all 3 ranks, so all 3 pods are ungated")
							}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
						})
					})

					ginkgo.It("replaces failed node for workload with a partial slice", func() {
						node3 := testingnode.MakeNode("x3").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x3").
							StatusAllocatable(corev1.ResourceList{
								"nvidia.com/gpu":      resource.MustParse("12"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("20"),
							}).
							Ready().
							Obj()
						integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*node3})
						ginkgo.DeferCleanup(func() {
							behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, node3, true)
						})

						var wl *kueue.Workload
						ginkgo.By("creating and admitting a slice-topology workload with partial slice", func() {
							wl = utiltestingapi.MakeWorkload("wl-replace-partial", ns.Name).
								PodSets(*utiltestingapi.MakePodSet("worker", 3).
									PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
									SliceRequiredTopologyRequest(corev1.LabelHostname).
									SliceSizeTopologyRequest(2).
									Obj()).
								Queue(kueue.LocalQueueName(localQueue.Name)).
								Request("nvidia.com/gpu", "1").
								Obj()
							behavioral.MustCreate(ctx, k8sClient, wl)
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						})

						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						psa := wl.Status.Admission.PodSetAssignments[0]
						gomega.Expect(psa.TopologyAssignment).NotTo(gomega.BeNil())
						gomega.Expect(assignedPodCount(psa.TopologyAssignment)).To(gomega.Equal(int32(3)))

						assigned := utiltas.InternalFrom(psa.TopologyAssignment)
						var failedNodeName string
						for _, d := range assigned.Domains {
							if d.Count == 1 {
								failedNodeName = d.Values[0]
								break
							}
						}
						if failedNodeName == "" {
							failedNodeName = assigned.Domains[0].Values[0]
						}

						ginkgo.By("marking node "+failedNodeName+" NotReady", func() {
							nodeToUpdate := &corev1.Node{}
							gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: failedNodeName}, nodeToUpdate)).Should(gomega.Succeed())
							behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
								Type:               corev1.NodeReady,
								Status:             corev1.ConditionFalse,
								LastTransitionTime: metav1.Now(),
							})
						})

						ginkgo.By("verifying the failed node is replaced and UnhealthyNodes is cleared", func() {
							gomega.Eventually(func(g gomega.Gomega) {
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
								g.Expect(wl.Status.UnhealthyNodes).NotTo(gomega.ContainElement(kueue.UnhealthyNode{Name: failedNodeName}))
								newSum := assignedPodCount(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
								g.Expect(newSum).To(gomega.Equal(int32(3)))
								newAssigned := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
								for _, d := range newAssigned.Domains {
									g.Expect(d.Values[0]).NotTo(gomega.Equal(failedNodeName))
								}
							}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
						})
					})
				})
			})
			ginkgo.When("Preemption is enabled within ClusterQueue", func() {
				var (
					nodes           []corev1.Node
					alternateFlavor *kueue.ResourceFlavor
				)
				ginkgo.BeforeEach(func() {
					alternateFlavor = nil
					//      b1
					//   /      \
					//  r1       r2
					//  |         |
					//  x2       x1
					nodes = []corev1.Node{
						*testingnode.MakeNode("x2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x2").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("5"),
								corev1.ResourceMemory: resource.MustParse("5Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							Label(corev1.LabelHostname, "x1").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("5"),
								corev1.ResourceMemory: resource.MustParse("5Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
						}).
						// We set the quota above what is physically available to meet
						// the topology requirements rather than the quota.
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
							Resource(corev1.ResourceCPU, "20").
							Resource(corev1.ResourceMemory, "20Gi").Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, alternateFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should preempt the low and mid priority workloads to fit the high-priority workload", func() {
					var wl1, wl2, wl3 *kueue.Workload
					ginkgo.By("creating a low priority workload which can fit", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Priority(1).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "5").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("creating a mid priority workload which can fit", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							Priority(2).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "5").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the wl2 gets admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 2)
					})

					ginkgo.By("creating a high priority workload which requires preemption", func() {
						wl3 = utiltestingapi.MakeWorkload("wl3", ns.Name).
							Priority(3).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "5").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl3)
					})

					ginkgo.By("verify the wl3 gets admitted while wl1 is preempted", func() {
						behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wl1, wl2)
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1, wl2)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl3)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
					})
				})

				ginkgo.It("explores an alternate flavor while residual Pods occupy the preferred flavor", func() {
					alternateNode := testingnode.MakeNode("alternate").Label("node-group", "alternate").
						Label(utiltesting.DefaultBlockTopologyLevel, "b2").Label(utiltesting.DefaultRackTopologyLevel, "r1").
						Label(corev1.LabelHostname, "alternate").StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("10"), corev1.ResourcePods: resource.MustParse("10"),
					}).Ready().Obj()
					nodes = append(nodes, *alternateNode)
					integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*alternateNode})
					alternateFlavor = utiltestingapi.MakeResourceFlavor("alternate").
						NodeLabel("node-group", "alternate").TopologyName(topology.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, alternateFlavor)

					residual := testingpod.MakePod("released-bound-pod", ns.Name).NodeName("x1").
						TerminationGracePeriod(600).Request(corev1.ResourceCPU, "5").
						Annotation(kueue.WorkloadAnnotation, "released").
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").Obj()
					behavioral.MustCreate(ctx, k8sClient, residual)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, residual)
					gomega.Expect(k8sClient.Delete(ctx, residual)).To(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						snapshot, err := schedulerCache.Snapshot(ctx)
						g.Expect(err).NotTo(gomega.HaveOccurred())
						cq := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))
						g.Expect(cq).NotTo(gomega.BeNil())
						flavor := cq.TASFlavors[kueue.ResourceFlavorReference(tasFlavor.Name)]
						g.Expect(flavor).NotTo(gomega.BeNil())
						capacity, err := flavor.SerializeFreeCapacityPerDomain()
						g.Expect(err).NotTo(gomega.HaveOccurred())
						g.Expect(capacity).To(gomega.MatchJSON(`{
							"x1": {"freeCapacity": {"cpu": "0", "memory": "5Gi", "pods": "9"}, "tasUsage": {}},
							"x2": {"freeCapacity": {"cpu": "5", "memory": "5Gi", "pods": "10"}, "tasUsage": {}}
						}`))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					incoming := utiltestingapi.MakeWorkload("incoming", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 2).UnconstrainedTopologyRequest().
							Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, incoming)
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(incoming), incoming)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(incoming)).To(gomega.BeFalse())
						condition := apimeta.FindStatusCondition(incoming.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(condition).NotTo(gomega.BeNil())
						g.Expect(condition.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("making an alternate flavor available while the preferred flavor stays occupied")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
						clusterQueue.Spec.ResourceGroups[0].Flavors = append(clusterQueue.Spec.ResourceGroups[0].Flavors,
							*utiltestingapi.MakeFlavorQuotas(alternateFlavor.Name).
								Resource(corev1.ResourceCPU, "20").Resource(corev1.ResourceMemory, "20Gi").Obj())
						g.Expect(k8sClient.Update(ctx, clusterQueue)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, incoming)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(incoming), incoming)).To(gomega.Succeed())
					gomega.Expect(incoming.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(gomega.Equal(kueue.ResourceFlavorReference(alternateFlavor.Name)))
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(residual), residual)).To(gomega.Succeed())
					gomega.Expect(residual.DeletionTimestamp).NotTo(gomega.BeNil())
				})

				ginkgo.It("waits for a terminating preemption victim without preempting another Workload", func() {
					makeWorkload := func(name string, priority int32) *kueue.Workload {
						return utiltestingapi.MakeWorkload(name, ns.Name).
							Priority(priority).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
					}
					low := makeWorkload("low", 1)
					mid := makeWorkload("mid", 2)
					behavioral.MustCreate(ctx, k8sClient, low)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, low)
					behavioral.MustCreate(ctx, k8sClient, mid)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, low, mid)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(low), low)).To(gomega.Succeed())
					lowNode := utiltas.InternalFrom(low.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains[0].Values[0]

					const holdFinalizer = "kueue.x-k8s.io/residual-preemption-test"
					lowPod := testingpod.MakePod("low-bound-pod", ns.Name).
						NodeName(lowNode).StatusPhase(corev1.PodRunning).
						TerminationGracePeriod(0).
						Request(corev1.ResourceCPU, "5").
						Annotation(kueue.WorkloadAnnotation, low.Name).
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
						Finalizer(holdFinalizer).Obj()
					behavioral.MustCreate(ctx, k8sClient, lowPod)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, lowPod)
					ginkgo.DeferCleanup(func() {
						pod := &corev1.Pod{}
						if k8sClient.Get(ctx, client.ObjectKeyFromObject(lowPod), pod) == nil && len(pod.Finalizers) != 0 {
							pod.Finalizers = nil
							_ = k8sClient.Update(ctx, pod)
						}
					})

					high := makeWorkload("high", 3)
					behavioral.MustCreate(ctx, k8sClient, high)
					behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, low)
					// Quota release can precede the Pod's deletion event. The cached
					// eviction intent must already prevent choosing another victim.
					behavioral.FinishEvictionForWorkloads(ctx, k8sClient, low)
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mid), mid)).To(gomega.Succeed())
						g.Expect(apimeta.IsStatusConditionTrue(mid.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(high), high)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(high)).To(gomega.BeFalse())
					}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					gomega.Expect(k8sClient.Delete(ctx, lowPod)).To(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowPod), lowPod)).To(gomega.Succeed())
						g.Expect(lowPod.DeletionTimestamp).NotTo(gomega.BeNil())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mid), mid)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(mid)).To(gomega.BeTrue())
						g.Expect(apimeta.IsStatusConditionTrue(mid.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(high), high)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(high)).To(gomega.BeFalse())
					}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowPod), lowPod)).To(gomega.Succeed())
						lowPod.Finalizers = nil
						g.Expect(k8sClient.Update(ctx, lowPod)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lowPod, true)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, mid, high)
				})

				ginkgo.It("waits for a deactivated bound Pod without preempting a healthy Workload", func() {
					old := utiltestingapi.MakeWorkload("deactivated", ns.Name).Priority(1).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					healthy := utiltestingapi.MakeWorkload("healthy", ns.Name).Priority(2).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					for _, wl := range []*kueue.Workload{old, healthy} {
						behavioral.MustCreate(ctx, k8sClient, wl)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
					}
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), old)).To(gomega.Succeed())
					node := utiltas.InternalFrom(old.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains[0].Values[0]
					pod := testingpod.MakePod("deactivated-bound-pod", ns.Name).NodeName(node).
						TerminationGracePeriod(0).Request(corev1.ResourceCPU, "5").
						Annotation(kueue.WorkloadAnnotation, old.Name).
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").Obj()
					behavioral.MustCreate(ctx, k8sClient, pod)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)
					ginkgo.DeferCleanup(func() {
						_ = client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))
					})

					ginkgo.By("deactivating the Workload while its Pod is still running and not deleting")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), old)).To(gomega.Succeed())
						old.Spec.Active = new(false)
						g.Expect(k8sClient.Update(ctx, old)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						snapshot, err := schedulerCache.Snapshot(ctx)
						g.Expect(err).NotTo(gomega.HaveOccurred())
						cq := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))
						g.Expect(cq).NotTo(gomega.BeNil())
						g.Expect(cq.Workloads).NotTo(gomega.HaveKey(workload.Key(old)))
						flavor := cq.TASFlavors[kueue.ResourceFlavorReference(tasFlavor.Name)]
						g.Expect(flavor).NotTo(gomega.BeNil())
						capacity, err := flavor.SerializeFreeCapacityPerDomain()
						g.Expect(err).NotTo(gomega.HaveOccurred())
						g.Expect(capacity).To(gomega.MatchJSON(fmt.Sprintf(`{
							%q: {"freeCapacity": {"cpu": "0", "memory": "5Gi", "pods": "9"}, "tasUsage": {"cpu": "0", "pods": "0"}},
							%q: {"freeCapacity": {"cpu": "5", "memory": "5Gi", "pods": "10"}, "tasUsage": {"cpu": "5", "pods": "1"}}
						}`, node, map[string]string{"x1": "x2", "x2": "x1"}[node])))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					incoming := utiltestingapi.MakeWorkload("incoming", ns.Name).Priority(3).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, incoming)
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(incoming), incoming)).To(gomega.Succeed())
						condition := apimeta.FindStatusCondition(incoming.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(condition).NotTo(gomega.BeNil())
						g.Expect(condition.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(healthy), healthy)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(healthy)).To(gomega.BeTrue())
						g.Expect(apimeta.IsStatusConditionTrue(healthy.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(incoming), incoming)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(incoming)).To(gomega.BeFalse())
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
						g.Expect(pod.DeletionTimestamp).To(gomega.BeNil())
					}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

					ginkgo.By("waking scheduling only after the old Pod physically leaves")
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, incoming, healthy)
				})

				ginkgo.It("does not block a Workload that fits elsewhere while waiting for a deactivated bound Pod", func() {
					old := utiltestingapi.MakeWorkload("deactivated", ns.Name).Priority(1).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, old)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, old)
					// healthy leaves 1 CPU free on the other node.
					healthy := utiltestingapi.MakeWorkload("healthy", ns.Name).Priority(2).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "4").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, healthy)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, healthy)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), old)).To(gomega.Succeed())
					node := utiltas.InternalFrom(old.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains[0].Values[0]
					pod := testingpod.MakePod("deactivated-bound-pod", ns.Name).NodeName(node).
						TerminationGracePeriod(0).Request(corev1.ResourceCPU, "5").
						Annotation(kueue.WorkloadAnnotation, old.Name).
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").Obj()
					behavioral.MustCreate(ctx, k8sClient, pod)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)
					ginkgo.DeferCleanup(func() {
						_ = client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))
					})
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), old)).To(gomega.Succeed())
						old.Spec.Active = new(false)
						g.Expect(k8sClient.Update(ctx, old)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						snapshot, err := schedulerCache.Snapshot(ctx)
						g.Expect(err).NotTo(gomega.HaveOccurred())
						cq := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))
						g.Expect(cq).NotTo(gomega.BeNil())
						g.Expect(cq.Workloads).NotTo(gomega.HaveKey(workload.Key(old)))
						flavor := cq.TASFlavors[kueue.ResourceFlavorReference(tasFlavor.Name)]
						g.Expect(flavor).NotTo(gomega.BeNil())
						capacity, err := flavor.SerializeFreeCapacityPerDomain()
						g.Expect(err).NotTo(gomega.HaveOccurred())
						g.Expect(capacity).To(gomega.MatchJSON(fmt.Sprintf(`{
							%q: {"freeCapacity": {"cpu": "0", "memory": "5Gi", "pods": "9"}, "tasUsage": {"cpu": "0", "pods": "0"}},
							%q: {"freeCapacity": {"cpu": "5", "memory": "5Gi", "pods": "10"}, "tasUsage": {"cpu": "4", "pods": "1"}}
						}`, node, map[string]string{"x1": "x2", "x2": "x1"}[node])))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					incoming := utiltestingapi.MakeWorkload("incoming", ns.Name).Priority(3).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, incoming)
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(incoming), incoming)).To(gomega.Succeed())
						condition := apimeta.FindStatusCondition(incoming.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(condition).NotTo(gomega.BeNil())
						g.Expect(condition.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("admitting a Workload that fits on the other node while the old Pod is still bound")
					bystander := utiltestingapi.MakeWorkload("bystander", ns.Name).Priority(1).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "1").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, bystander)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, bystander)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(incoming), incoming)).To(gomega.Succeed())
					gomega.Expect(workload.HasQuotaReservation(incoming)).To(gomega.BeFalse())

					ginkgo.By("admitting the waiting Workload once the old Pod leaves")
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, incoming, healthy, bystander)
				})

				// heldPods are the Pods that the specs below keep bound with a finalizer.
				var heldPods []*corev1.Pod
				// This runs before the namespace is deleted, also when the spec fails midway.
				ginkgo.AfterEach(func() {
					for _, pod := range heldPods {
						gomega.Eventually(func(g gomega.Gomega) {
							fresh := &corev1.Pod{}
							if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), fresh); err != nil {
								g.Expect(client.IgnoreNotFound(err)).To(gomega.Succeed())
								return
							}
							if len(fresh.Finalizers) != 0 {
								fresh.Finalizers = nil
								g.Expect(client.IgnoreNotFound(k8sClient.Update(ctx, fresh))).To(gomega.Succeed())
							}
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					}
					heldPods = nil
				})

				ginkgo.It("keeps a preemptor waiting for the bound Pod of its victim at the head of the ClusterQueue", func() {
					ginkgo.By("admitting low, and mid, which leaves 1 CPU free on the other node")
					low := utiltestingapi.MakeWorkload("low", ns.Name).Priority(1).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, low)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, low)
					// high cannot preempt mid.
					mid := utiltestingapi.MakeWorkload("mid", ns.Name).Priority(5).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "4").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, mid)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, mid)

					ginkgo.By("creating a running Pod of low that a finalizer keeps bound after its deletion, as a Pod whose process does not exit would be")
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(low), low)).To(gomega.Succeed())
					lowNode := utiltas.InternalFrom(low.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains[0].Values[0]
					lowPod := testingpod.MakePod("low-bound-pod", ns.Name).
						NodeName(lowNode).StatusPhase(corev1.PodRunning).
						TerminationGracePeriod(0).
						Request(corev1.ResourceCPU, "5").
						Annotation(kueue.WorkloadAnnotation, low.Name).
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
						Finalizer("kueue.x-k8s.io/residual-wait-test").Obj()
					behavioral.MustCreate(ctx, k8sClient, lowPod)
					heldPods = append(heldPods, lowPod)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, lowPod)

					ginkgo.By("making high preempt low and wait, as the preemptor of the ClusterQueue, for low's Pod")
					high := utiltestingapi.MakeWorkload("high", ns.Name).Priority(3).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, high)
					behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, low)
					behavioral.FinishEvictionForWorkloads(ctx, k8sClient, low)
					// Until now low's reservation covered the Pod, so the snapshot could not
					// show the Pod's usage; high waiting for the Pod shows it.
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(high), high)).To(gomega.Succeed())
						condition := apimeta.FindStatusCondition(high.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(condition).NotTo(gomega.BeNil())
						g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(condition.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("deleting low's Pod, which stays bound")
					gomega.Expect(k8sClient.Delete(ctx, lowPod)).To(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowPod), lowPod)).To(gomega.Succeed())
						g.Expect(lowPod.DeletionTimestamp).NotTo(gomega.BeNil())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("keeping a Workload that fits on the other node behind the preemptor")
					bystander := utiltestingapi.MakeWorkload("bystander", ns.Name).Priority(0).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "1").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, bystander)
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(bystander), bystander)).To(gomega.Succeed())
						g.Expect(workload.HasQuotaReservation(bystander)).To(gomega.BeFalse())
					}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(high), high)).To(gomega.Succeed())
					gomega.Expect(workload.HasQuotaReservation(high)).To(gomega.BeFalse())
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mid), mid)).To(gomega.Succeed())
					gomega.Expect(apimeta.IsStatusConditionTrue(mid.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())

					ginkgo.By("admitting the preemptor once the Pod leaves")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowPod), lowPod)).To(gomega.Succeed())
						lowPod.Finalizers = nil
						g.Expect(k8sClient.Update(ctx, lowPod)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lowPod, true)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, mid, high, bystander)
				})

				ginkgo.It("stops a preemptor waiting for the bound Pod of its victim once the Pod is stuck past its deletion deadline", func() {
					residualTASPodDeletionTolerance = time.Second
					ginkgo.DeferCleanup(func() { residualTASPodDeletionTolerance = 0 })
					fwk.StopManager(ctx)
					fwk.StartManager(ctx, cfg, managerSetup())

					ginkgo.By("admitting low, and mid, which leaves 1 CPU free on the other node")
					low := utiltestingapi.MakeWorkload("low", ns.Name).Priority(1).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, low)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, low)
					// high cannot preempt mid.
					mid := utiltestingapi.MakeWorkload("mid", ns.Name).Priority(5).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "4").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, mid)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, mid)

					ginkgo.By("creating a running Pod of low that a finalizer keeps bound after its deletion, as a Pod whose process does not exit would be")
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(low), low)).To(gomega.Succeed())
					lowNode := utiltas.InternalFrom(low.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains[0].Values[0]
					lowPod := testingpod.MakePod("low-bound-pod", ns.Name).
						NodeName(lowNode).StatusPhase(corev1.PodRunning).
						TerminationGracePeriod(0).
						Request(corev1.ResourceCPU, "5").
						Annotation(kueue.WorkloadAnnotation, low.Name).
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
						Finalizer("kueue.x-k8s.io/residual-wait-test").Obj()
					behavioral.MustCreate(ctx, k8sClient, lowPod)
					heldPods = append(heldPods, lowPod)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, lowPod)

					ginkgo.By("making high preempt low and wait, as the preemptor of the ClusterQueue, for low's Pod")
					high := utiltestingapi.MakeWorkload("high", ns.Name).Priority(3).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, high)
					behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, low)
					behavioral.FinishEvictionForWorkloads(ctx, k8sClient, low)
					// Until now low's reservation covered the Pod, so the snapshot could not
					// show the Pod's usage; high waiting for the Pod shows it.
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(high), high)).To(gomega.Succeed())
						condition := apimeta.FindStatusCondition(high.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(condition).NotTo(gomega.BeNil())
						g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(condition.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("deleting low's Pod, which stays bound")
					gomega.Expect(k8sClient.Delete(ctx, lowPod)).To(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowPod), lowPod)).To(gomega.Succeed())
						g.Expect(lowPod.DeletionTimestamp).NotTo(gomega.BeNil())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("admitting a Workload that fits on the other node once the Pod is stuck")
					bystander := utiltestingapi.MakeWorkload("bystander", ns.Name).Priority(0).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "1").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, bystander)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, bystander)
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(high), high)).To(gomega.Succeed())
						condition := apimeta.FindStatusCondition(high.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(condition).NotTo(gomega.BeNil())
						g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(condition.Message).NotTo(gomega.ContainSubstring("bound Pods from released TAS reservations"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mid), mid)).To(gomega.Succeed())
					gomega.Expect(apimeta.IsStatusConditionTrue(mid.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())

					ginkgo.By("admitting the preemptor once the Pod leaves")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowPod), lowPod)).To(gomega.Succeed())
						lowPod.Finalizers = nil
						g.Expect(k8sClient.Update(ctx, lowPod)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lowPod, true)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, mid, high, bystander)
				})

				ginkgo.It("retries a Workload waiting for a deactivated bound Pod once the Pod is stuck past its deletion deadline", func() {
					// Longer than the requeue batch interval, so that once the Pod counts as
					// stuck, only the retry at that time requeues the waiting Workload.
					residualTASPodDeletionTolerance = 3 * time.Second
					ginkgo.DeferCleanup(func() { residualTASPodDeletionTolerance = 0 })
					fwk.StopManager(ctx)
					fwk.StartManager(ctx, cfg, managerSetup())

					ginkgo.By("admitting the Workload to deactivate, and healthy, which takes the other node")
					old := utiltestingapi.MakeWorkload("deactivated", ns.Name).Priority(1).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, old)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, old)
					// incoming cannot preempt healthy.
					healthy := utiltestingapi.MakeWorkload("healthy", ns.Name).Priority(5).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, healthy)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, healthy)

					ginkgo.By("creating a running Pod of the Workload that a finalizer keeps bound after its deletion, as a Pod whose process does not exit would be")
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), old)).To(gomega.Succeed())
					node := utiltas.InternalFrom(old.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains[0].Values[0]
					pod := testingpod.MakePod("deactivated-bound-pod", ns.Name).
						NodeName(node).StatusPhase(corev1.PodRunning).
						TerminationGracePeriod(0).
						Request(corev1.ResourceCPU, "5").
						Annotation(kueue.WorkloadAnnotation, old.Name).
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
						Finalizer("kueue.x-k8s.io/residual-wait-test").Obj()
					behavioral.MustCreate(ctx, k8sClient, pod)
					heldPods = append(heldPods, pod)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)

					ginkgo.By("deactivating the Workload while its Pod is still running")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(old), old)).To(gomega.Succeed())
						old.Spec.Active = new(false)
						g.Expect(k8sClient.Update(ctx, old)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						snapshot, err := schedulerCache.Snapshot(ctx)
						g.Expect(err).NotTo(gomega.HaveOccurred())
						cq := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))
						g.Expect(cq).NotTo(gomega.BeNil())
						g.Expect(cq.Workloads).NotTo(gomega.HaveKey(workload.Key(old)))
						flavor := cq.TASFlavors[kueue.ResourceFlavorReference(tasFlavor.Name)]
						g.Expect(flavor).NotTo(gomega.BeNil())
						capacity, err := flavor.SerializeFreeCapacityPerDomain()
						g.Expect(err).NotTo(gomega.HaveOccurred())
						g.Expect(capacity).To(gomega.MatchJSON(fmt.Sprintf(`{
							%q: {"freeCapacity": {"cpu": "0", "memory": "5Gi", "pods": "9"}, "tasUsage": {"cpu": "0", "pods": "0"}},
							%q: {"freeCapacity": {"cpu": "5", "memory": "5Gi", "pods": "10"}, "tasUsage": {"cpu": "5", "pods": "1"}}
						}`, node, map[string]string{"x1": "x2", "x2": "x1"}[node])))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("making incoming wait for the Pod")
					incoming := utiltestingapi.MakeWorkload("incoming", ns.Name).Priority(3).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).Obj()
					behavioral.MustCreate(ctx, k8sClient, incoming)
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(incoming), incoming)).To(gomega.Succeed())
						condition := apimeta.FindStatusCondition(incoming.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(condition).NotTo(gomega.BeNil())
						g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(condition.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("deleting the Pod, which stays bound, and retrying incoming once the Pod is stuck")
					gomega.Expect(k8sClient.Delete(ctx, pod)).To(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
						g.Expect(pod.DeletionTimestamp).NotTo(gomega.BeNil())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(incoming), incoming)).To(gomega.Succeed())
						condition := apimeta.FindStatusCondition(incoming.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(condition).NotTo(gomega.BeNil())
						g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionFalse))
						g.Expect(condition.Message).NotTo(gomega.ContainSubstring("bound Pods from released TAS reservations"))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					ginkgo.By("admitting the waiting Workload once the Pod leaves")
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
						pod.Finalizers = nil
						g.Expect(k8sClient.Update(ctx, pod)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, incoming, healthy)
				})

				for name, tc := range map[string]struct {
					releaseOrder []string
					staged       bool
				}{
					"low releases quota before mid":       {releaseOrder: []string{"low", "mid"}, staged: true},
					"mid releases quota before low":       {releaseOrder: []string{"mid", "low"}, staged: true},
					"victims release quota consecutively": {releaseOrder: []string{"low", "mid"}},
				} {
					ginkgo.It("waits for multiple preemption victims without evicting another Workload when "+name, func() {
						thirdNode := testingnode.MakeNode("x3").Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").Label(utiltesting.DefaultRackTopologyLevel, "r3").
							Label(corev1.LabelHostname, "x3").StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("10"),
						}).Ready().Obj()
						nodes = append(nodes, *thirdNode)
						integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*thirdNode})
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
							for i := range clusterQueue.Spec.ResourceGroups[0].Flavors[0].Resources {
								quota := &clusterQueue.Spec.ResourceGroups[0].Flavors[0].Resources[i]
								if quota.Name == corev1.ResourceCPU {
									quota.NominalQuota = resource.MustParse("15")
								}
							}
							g.Expect(k8sClient.Update(ctx, clusterQueue)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
						makeWorkload := func(name string, priority int32, count int) *kueue.Workload {
							return utiltestingapi.MakeWorkload(name, ns.Name).Priority(priority).
								PodSets(*utiltestingapi.MakePodSet("worker", count).
									UnconstrainedTopologyRequest().Request(corev1.ResourceCPU, "5").Obj()).
								Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						}
						low, mid, other := makeWorkload("low", 1, 1), makeWorkload("mid", 2, 1), makeWorkload("other", 3, 1)
						victims := map[string]*kueue.Workload{"low": low, "mid": mid}
						for _, wl := range []*kueue.Workload{low, mid, other} {
							behavioral.MustCreate(ctx, k8sClient, wl)
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						}
						var victimPods []*corev1.Pod
						for _, wl := range []*kueue.Workload{low, mid} {
							gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							node := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains[0].Values[0]
							pod := testingpod.MakePod(wl.Name+"-bound-pod", ns.Name).NodeName(node).
								TerminationGracePeriod(0).Request(corev1.ResourceCPU, "5").
								Annotation(kueue.WorkloadAnnotation, wl.Name).
								Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").Obj()
							behavioral.MustCreate(ctx, k8sClient, pod)
							integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)
							victimPods = append(victimPods, pod)
							ginkgo.DeferCleanup(func() {
								_ = client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))
							})
						}
						high := makeWorkload("high", 4, 2)
						behavioral.MustCreate(ctx, k8sClient, high)
						behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, low, mid)
						assertWaiting := func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(gomega.Succeed())
							g.Expect(workload.IsAdmitted(other)).To(gomega.BeTrue())
							g.Expect(apimeta.IsStatusConditionTrue(other.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(high), high)).To(gomega.Succeed())
							g.Expect(workload.IsAdmitted(high)).To(gomega.BeFalse())
						}
						for _, name := range tc.releaseOrder {
							wl := victims[name]
							behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl)
							gomega.Eventually(func(g gomega.Gomega) {
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
								g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeFalse())
							}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
							if tc.staged {
								gomega.Consistently(assertWaiting, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
							}
						}
						gomega.Consistently(assertWaiting, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, victimPods[0], true)
						gomega.Consistently(assertWaiting, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, victimPods[1], true)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, other, high)
					})
				}

				ginkgo.It("retains slice-only eviction intent after the victim Workload is deleted", func() {
					ownerRef := metav1.OwnerReference{
						APIVersion: batchv1.SchemeGroupVersion.String(), Kind: "Job",
						Name: "owner", UID: "owner-uid", Controller: new(true),
					}
					makeWorkload := func(name string, priority int32) *kueue.Workload {
						return utiltestingapi.MakeWorkload(name, ns.Name).Priority(priority).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
					}
					victim, other := makeWorkload("victim", 1), makeWorkload("other", 2)
					victim.OwnerReferences = []metav1.OwnerReference{ownerRef}
					victim.Annotations = map[string]string{kueue.WorkloadSliceNameAnnotation: "origin"}
					behavioral.MustCreate(ctx, k8sClient, victim)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, victim)
					behavioral.MustCreate(ctx, k8sClient, other)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, other)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(victim), victim)).To(gomega.Succeed())
					node := utiltas.InternalFrom(victim.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains[0].Values[0]
					pod := testingpod.MakePod("predecessor-bound-pod", ns.Name).NodeName(node).
						TerminationGracePeriod(0).Request(corev1.ResourceCPU, "5").
						Annotation(kueue.WorkloadAnnotation, "earlier-slice").
						Annotation(kueue.WorkloadSliceNameAnnotation, "origin").
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").Obj()
					pod.OwnerReferences = []metav1.OwnerReference{ownerRef}
					behavioral.MustCreate(ctx, k8sClient, pod)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, pod)
					ginkgo.DeferCleanup(func() {
						_ = client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))
					})
					high := makeWorkload("high", 3)
					behavioral.MustCreate(ctx, k8sClient, high)
					behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, victim)
					behavioral.FinishEvictionForWorkloads(ctx, k8sClient, victim)
					assertWaiting := func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), other)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(other)).To(gomega.BeTrue())
						g.Expect(apimeta.IsStatusConditionTrue(other.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(high), high)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(high)).To(gomega.BeFalse())
						condition := apimeta.FindStatusCondition(high.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(condition).NotTo(gomega.BeNil())
						g.Expect(condition.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
					}
					gomega.Eventually(assertWaiting, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					ginkgo.By("freezing the exact predecessor Pod identity when the released slice disappears")
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, victim, true)
					gomega.Consistently(assertWaiting, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, pod, true)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, other, high)
				})

				ginkgo.It("waits for its own old bound Pod on requeue without preempting another Workload", func() {
					// This suite runs the scheduler and core/TAS controllers, not
					// the Job integration. Use the same synthetic Job identity for
					// the Workload and its old Pod, as other ownership tests do.
					ownerRef := metav1.OwnerReference{
						APIVersion: batchv1.SchemeGroupVersion.String(), Kind: "Job",
						Name: "owner", UID: "owner-uid", Controller: new(true),
					}
					makeWorkload := func(name string, priority int32) *kueue.Workload {
						return utiltestingapi.MakeWorkload(name, ns.Name).Priority(priority).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "5").Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
					}
					requeued := makeWorkload("requeued", 3)
					requeued.OwnerReferences = []metav1.OwnerReference{ownerRef}
					mid := makeWorkload("mid", 2)
					behavioral.MustCreate(ctx, k8sClient, requeued)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, requeued)
					behavioral.MustCreate(ctx, k8sClient, mid)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, mid)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(requeued), requeued)).To(gomega.Succeed())
					node := utiltas.InternalFrom(requeued.Status.Admission.PodSetAssignments[0].TopologyAssignment).Domains[0].Values[0]
					oldPod := testingpod.MakePod("old-bound-pod", ns.Name).
						NodeName(node).TerminationGracePeriod(0).Request(corev1.ResourceCPU, "5").
						Annotation(kueue.WorkloadAnnotation, requeued.Name).
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").Obj()
					oldPod.OwnerReferences = []metav1.OwnerReference{ownerRef}
					behavioral.MustCreate(ctx, k8sClient, oldPod)
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, oldPod)
					ginkgo.DeferCleanup(func() {
						_ = client.IgnoreNotFound(k8sClient.Delete(ctx, oldPod, client.GracePeriodSeconds(0)))
					})

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(requeued), requeued)).To(gomega.Succeed())
						requeued.Spec.Active = new(false)
						g.Expect(k8sClient.Update(ctx, requeued)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					behavioral.FinishEvictionForWorkloads(ctx, k8sClient, requeued)
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(requeued), requeued)).To(gomega.Succeed())
						g.Expect(workload.HasQuotaReservation(requeued)).To(gomega.BeFalse())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(requeued), requeued)).To(gomega.Succeed())
						requeued.Spec.Active = new(true)
						g.Expect(k8sClient.Update(ctx, requeued)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mid), mid)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(mid)).To(gomega.BeTrue())
						g.Expect(apimeta.IsStatusConditionTrue(mid.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(requeued), requeued)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(requeued)).To(gomega.BeFalse())
					}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, oldPod, true)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, mid, requeued)
				})
			})

			ginkgo.When("Preemption is enabled within Cohort", func() {
				var (
					nodes         []corev1.Node
					localQueueB   *kueue.LocalQueue
					clusterQueueB *kueue.ClusterQueue
				)
				ginkgo.BeforeEach(func() {
					//      b1
					//   /      \
					//  r1       r2
					//  |         |
					//  x2       x1
					nodes = []corev1.Node{
						*testingnode.MakeNode("x2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x2").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("5"),
								corev1.ResourceMemory: resource.MustParse("5Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							Label(corev1.LabelHostname, "x1").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("5"),
								corev1.ResourceMemory: resource.MustParse("5Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						Cohort("cohort").
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
							ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						}).
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
							Resource(corev1.ResourceCPU, "5").
							Resource(corev1.ResourceMemory, "5Gi").Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)

					clusterQueueB = utiltestingapi.MakeClusterQueue("cluster-queue-b").
						Cohort("cohort").
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
							ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						}).
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
							Resource(corev1.ResourceCPU, "5").
							Resource(corev1.ResourceMemory, "5Gi").Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueueB)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueueB)

					localQueueB = utiltestingapi.MakeLocalQueue("local-queue-b", ns.Name).ClusterQueue(clusterQueueB.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueueB)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueueB)).Should(gomega.Succeed())

					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueueB, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should allow to borrow within cohort and reclaim the capacity", func() {
					var wl1, wl2 *kueue.Workload
					ginkgo.By("creating a workload which can fit only when borrowing quota", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "4").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("creating a workload in CQB which reclaims its quota", func() {
						// Note that workload wl2 would still fit within the regular quota
						// without preempting wl1. However, there is only 1 CPU left
						// on both nodes, so wl1 needs to be preempted to allow
						// scheduling of wl2.
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							Priority(2).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueueB.Name)).Request(corev1.ResourceCPU, "2").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify the wl1 gets preempted and wl2 gets admitted", func() {
						behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wl1)
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueueB, 1)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 0)
					})
				})
			})

			ginkgo.When("PrioritizePreemptorWorkloads is enabled with multiple evictions within Cohort", func() {
				var (
					nodes         []corev1.Node
					localQueueB   *kueue.LocalQueue
					clusterQueueB *kueue.ClusterQueue
					localQueueC   *kueue.LocalQueue
					clusterQueueC *kueue.ClusterQueue
				)

				ginkgo.BeforeEach(func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PrioritizePreemptorWorkloads, true)

					//          b1
					//     /    |    \
					//    r1    r2    r3
					//    |     |     |
					//    x2    x1    x3
					//   (5)   (5)   (2)
					nodes = []corev1.Node{
						*testingnode.MakeNode("x2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x2").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("5"),
								corev1.ResourceMemory: resource.MustParse("5Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r2").
							Label(corev1.LabelHostname, "x1").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("5"),
								corev1.ResourceMemory: resource.MustParse("5Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x3").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r3").
							Label(corev1.LabelHostname, "x3").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("2"),
								corev1.ResourceMemory: resource.MustParse("5Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						Cohort("cohort").
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
							ReclaimWithinCohort: kueue.PreemptionPolicyAny,
							BorrowWithinCohort: &kueue.BorrowWithinCohort{
								Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
							},
						}).
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
							Resource(corev1.ResourceCPU, "4").
							Resource(corev1.ResourceMemory, "5Gi").Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)

					clusterQueueB = utiltestingapi.MakeClusterQueue("cluster-queue-b").
						Cohort("cohort").
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
							ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
							BorrowWithinCohort: &kueue.BorrowWithinCohort{
								Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
							},
						}).
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
							Resource(corev1.ResourceCPU, "3").
							Resource(corev1.ResourceMemory, "5Gi").Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueueB)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueueB)

					localQueueB = utiltestingapi.MakeLocalQueue("local-queue-b", ns.Name).ClusterQueue(clusterQueueB.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueueB)

					clusterQueueC = utiltestingapi.MakeClusterQueue("cluster-queue-c").
						Cohort("cohort").
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
							ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
							BorrowWithinCohort: &kueue.BorrowWithinCohort{
								Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
							},
						}).
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
							Resource(corev1.ResourceCPU, "5").
							Resource(corev1.ResourceMemory, "5Gi").Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueueC)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueueC)

					localQueueC = utiltestingapi.MakeLocalQueue("local-queue-c", ns.Name).ClusterQueue(clusterQueueC.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueueC)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueueB)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueueC)).Should(gomega.Succeed())

					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueueB, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueueC, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should prevent other workloads from stealing topology when a preemptor is waiting for multiple evictions", func() {
					var wlA, wlB, wlPending, preemptor *kueue.Workload
					ginkgo.By("creating initial workload in clusterQueue consuming 4 CPU on first node", func() {
						wlA = utiltestingapi.MakeWorkload("wl-a", ns.Name).
							Priority(1).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "4").Obj()
						behavioral.MustCreate(ctx, k8sClient, wlA)
					})

					ginkgo.By("creating initial workload in clusterQueueB consuming 5 CPU on second node (borrowing 2 CPU)", func() {
						wlB = utiltestingapi.MakeWorkload("wl-b", ns.Name).
							Priority(2).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueueB.Name)).Request(corev1.ResourceCPU, "5").Obj()
						behavioral.MustCreate(ctx, k8sClient, wlB)
					})

					ginkgo.By("verify both workloads are admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlA, wlB)
					})

					ginkgo.By("creating a pending workload in clusterQueueC within its nominal quota (3 CPU) that cannot fit due to fragmented node capacity", func() {
						wlPending = utiltestingapi.MakeWorkload("wl-pending", ns.Name).
							Priority(1).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueueC.Name)).Request(corev1.ResourceCPU, "3").Obj()
						behavioral.MustCreate(ctx, k8sClient, wlPending)
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlPending)
					})

					ginkgo.By("creating a high priority preemptor in clusterQueue requesting 2 pods of 4 CPU (borrowing from cohort)", func() {
						preemptor = utiltestingapi.MakeWorkload("preemptor", ns.Name).
							Priority(3).
							PodSets(*utiltestingapi.MakePodSet("worker", 2).
								PreferredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "4").Obj()
						behavioral.MustCreate(ctx, k8sClient, preemptor)
					})

					ginkgo.By("verifying both wl-a and wl-b are marked for preemption", func() {
						behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlA, wlB)
					})

					ginkgo.By("finishing eviction for wl-a only", func() {
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlA)
					})

					ginkgo.By("ensuring the pending workload wl-pending in clusterQueueC is not admitted in the interim across scheduling cycles", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlPending), wlPending)).To(gomega.Succeed())
							g.Expect(workload.HasQuotaReservation(wlPending)).To(gomega.BeFalse())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("finishing eviction for wl-b", func() {
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlB)
					})

					ginkgo.By("verifying preemptor is admitted and wl-pending remains pending with available quota but fragmented topology", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, preemptor)
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlPending)

						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlPending), wlPending)).To(gomega.Succeed())
							cond := apimeta.FindStatusCondition(wlPending.Status.Conditions, kueue.WorkloadQuotaReserved)
							g.Expect(cond).ToNot(gomega.BeNil())
							g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
							g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed))
							g.Expect(cond.Message).To(gomega.ContainSubstring(`topology "default" doesn't allow to fit any of 1 pod(s)`))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})
			})

			ginkgo.When("Node structure is mutated during test cases", func() {
				var (
					nodes []corev1.Node
				)

				ginkgo.BeforeEach(func() {
					topology = utiltestingapi.MakeDefaultTwoLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should admit workload when nodes become available", func() {
					var (
						wl1 *kueue.Workload
					)

					ginkgo.By("creating a workload which requires rack, but does not fit in any", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl1.Spec.PodSets[0].TopologyRequest = &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultRackTopologyLevel),
						}
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is inadmissible", func() {
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("Create nodes to allow scheduling", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("b1-r1").
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								Ready().
								Obj(),
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
					})
				})
			})

			ginkgo.When("Workloads use preferred node affinity and TASRespectNodeAffinityPreferred is enabled", func() {
				var (
					nodes []corev1.Node
				)

				ginkgo.BeforeEach(func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASRespectNodeAffinityPreferred, true)
					gomega.Expect(k8sClient.DeleteAllOf(ctx, &corev1.Node{}, client.MatchingLabels{"node-group": "tas"})).Should(gomega.Succeed())
					nodes = []corev1.Node{
						*testingnode.MakeNode("node-best").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "node-best").
							Label("region", "us-west").
							Label("zone", "us").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("node-good").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "node-good").
							Label("region", "us-east").
							Label("zone", "us").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("node-bad").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "node-bad").
							Label("region", "us-east").
							Label("zone", "eu").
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
						NodeLabel("node-group", "tas").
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
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should admit workload to the node matching preferred affinity", func() {
					var (
						wl *kueue.Workload
					)
					ginkgo.By("creating a workload with preferred affinity", func() {
						wl = utiltestingapi.MakeWorkload("wl-preferred", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("main", 1).
								PreferredNodeSelectorRequirement(10, "region", corev1.NodeSelectorOpIn, "us-west").
								Request(corev1.ResourceCPU, "1").
								Obj()).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verify the workload is admitted to the preferred node", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"node-best"}},
								},
							}),
						))
					})
				})

				ginkgo.It("should admit workload to the node matching both required and preferred affinity", func() {
					var (
						wl *kueue.Workload
					)
					ginkgo.By("creating a workload with required and preferred affinity", func() {
						wl = utiltestingapi.MakeWorkload("wl-combined", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("main", 1).
								RequiredNodeSelectorRequirement("zone", corev1.NodeSelectorOpIn, "us").
								PreferredNodeSelectorRequirement(10, "region", corev1.NodeSelectorOpIn, "us-west").
								Request(corev1.ResourceCPU, "1").
								Obj()).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verify the workload is admitted to the best node", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 1, Values: []string{"node-best"}},
								},
							}),
						))
					})
				})
			})

			ginkgo.When("Node is mutated during test cases", func() {
				var (
					nodes []corev1.Node
				)

				ginkgo.BeforeEach(func() {
					topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").
						Obj()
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
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should admit workload when node gets untainted", func() {
					var (
						wl1 *kueue.Workload
					)

					ginkgo.By("creating a tainted node which will prevent admitting the workload", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("b1-r1-x1").
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, "b1-r1-x1").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								Taints(corev1.Taint{
									Key:    "maintenance",
									Value:  "true",
									Effect: corev1.TaintEffectNoSchedule,
								}).
								Ready().
								Obj(),
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("creating a workload which does not tolerate the taint", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl1.Spec.PodSets[0].TopologyRequest = &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultRackTopologyLevel),
						}
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is inadmissible", func() {
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("Remove the node taint to allow scheduling", func() {
						nodes[0].Spec.Taints = nil
						for _, node := range nodes {
							gomega.Expect(k8sClient.Update(ctx, &node)).Should(gomega.Succeed())
						}
					})

					ginkgo.By("verify the workload gets admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
					})
				})

				ginkgo.It("should admit workload when node is edited to match the required affinity node selector terms", func() {
					var (
						wl1 *kueue.Workload
					)
					customLabelKey := "custom-label-key-1"
					customLabelCorrectValue := "value-1"
					customLabelWrongValue := "value-2"

					ginkgo.By("creating a node missing the required label", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("node-missing-label").
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, "node-missing-label").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								Ready().
								Obj(),
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("creating a workload requiring the missing label via Affinity", func() {
						wl1 = utiltestingapi.MakeWorkload("wl-needs-label", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("main", 1).
								RequiredDuringSchedulingIgnoredDuringExecution([]corev1.NodeSelectorTerm{
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{
												Key:      customLabelKey,
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{customLabelCorrectValue},
											},
										},
									},
								}).
								Request(corev1.ResourceCPU, "1").
								Obj()).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload with missing label is inadmissible", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("add a label to the node with correct key but wrong value", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodes[0].Name}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Labels[customLabelKey] = customLabelWrongValue
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload with the correct label key but wrong value is inadmissible", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("add the correct label to the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodes[0].Name}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Labels[customLabelKey] = customLabelCorrectValue
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload gets admitted after label with correct key and value is added", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
					})
				})

				ginkgo.It("should admit workload when node gets required label added", func() {
					var (
						wl1 *kueue.Workload
					)
					customLabelKey := "custom-label-key-1"
					customLabelCorrectValue := "value-1"
					customLabelWrongValue := "value-2"

					ginkgo.By("creating a node missing the required label", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("node-missing-label").
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, "node-missing-label").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								Ready().
								Obj(),
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("creating a workload requiring the missing label via NodeSelector", func() {
						wl1 = utiltestingapi.MakeWorkload("wl-needs-label", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("main", 1).
								NodeSelector(map[string]string{customLabelKey: customLabelCorrectValue}).
								Request(corev1.ResourceCPU, "1").
								Obj()).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is inadmissible due to missing label", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("Add a label to the node with correct key but wrong value", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodes[0].Name}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Labels[customLabelKey] = customLabelWrongValue
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is inadmissible due to wrong value in the label", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("Add the correct label to the node", func() {
						nodeToUpdate := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodes[0].Name}, nodeToUpdate)).Should(gomega.Succeed())
						nodeToUpdate.Labels[customLabelKey] = customLabelCorrectValue
						gomega.Expect(k8sClient.Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload gets admitted after label is added", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
					})
				})
			})

			// https://github.com/kubernetes-sigs/kueue/pull/10949
			ginkgo.When("Node allocatable for an extended resource drops below current usage", func() {
				var (
					nodes []corev1.Node
				)

				ginkgo.BeforeEach(func() {
					topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
							Resource("nvidia.com/gpu", "12").Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)

					nodes = []corev1.Node{
						*testingnode.MakeNode("x1").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x1").
							StatusAllocatable(corev1.ResourceList{
								"nvidia.com/gpu":      resource.MustParse("4"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						// Sibling node in the SAME rack so the rack-level
						// capacity sum mixes a healthy leaf with the
						// over-subscribed leaf. Without the negative-count
						// clamp, x1's state goes to -4 and cancels x2's +4 at
						// the rack/block level, making a rack-required workload
						// look unschedulable even though x2 has free capacity.
						*testingnode.MakeNode("x2").
							Label("node-group", "tas").
							Label(utiltesting.DefaultBlockTopologyLevel, "b1").
							Label(utiltesting.DefaultRackTopologyLevel, "r1").
							Label(corev1.LabelHostname, "x2").
							StatusAllocatable(corev1.ResourceList{
								"nvidia.com/gpu":      resource.MustParse("8"),
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteAllPodsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should not produce negative TopologyDomain.Count when allocatable drops to 0 mid-workload", func() {
					var (
						wl1 *kueue.Workload
						wl2 *kueue.Workload
					)

					ginkgo.By("admitting wl1 that consumes all GPUs on x1", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 4).
								RequiredTopologyRequest(corev1.LabelHostname).
								Request("nvidia.com/gpu", "1").
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 4, Values: []string{"x1"}},
								},
							}),
						))
					})

					ginkgo.By("creating running pods so cache observes the GPU usage on x1", func() {
						createPodsForWorkload(wl1, ns.Name, false, true)
					})

					ginkgo.By("simulating a device-plugin failure: drop x1 nvidia.com/gpu allocatable to 0", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							nodeToUpdate := &corev1.Node{}
							g.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: "x1"}, nodeToUpdate)).Should(gomega.Succeed())
							nodeToUpdate.Status.Allocatable["nvidia.com/gpu"] = resource.MustParse("0")
							g.Expect(k8sClient.Status().Update(ctx, nodeToUpdate)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					// Submit wl2 with rack-required topology so the placement
					// algorithm must sum child leaf states at the rack level.
					// Without the clamp, x1 contributes -4 and cancels out
					// x2's +4 — making the rack appear unschedulable even
					// though x2 has 4 free GPUs. With the clamp, rack capacity
					// is 0+4=4 and wl2 lands on x2.
					ginkgo.By("submitting wl2 (4 pods, slice-required topology), exposing the negative-leaf walk-down escape", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							PodSets(*utiltestingapi.MakePodSet("worker", 4).
								SliceRequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
								SliceSizeTopologyRequest(1).
								Request("nvidia.com/gpu", "1").
								Obj()).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verifying wl2 lands on the healthy node x2 (rack capacity must not be hidden by negative leaf state)", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
						gomega.Expect(wl2.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{Count: 4, Values: []string{"x2"}},
								},
							}),
						))
					})
				})
			})

			ginkgo.When("ProvisioningRequest is used", func() {
				var (
					nodes             []corev1.Node
					ac                *kueue.AdmissionCheck
					prc               *kueue.ProvisioningRequestConfig
					createdRequest    autoscaling.ProvisioningRequest
					ignoreCqCondition = cmpopts.IgnoreFields(kueue.ClusterQueueStatus{}, "Conditions")
				)

				ginkgo.BeforeEach(func() {
					topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					prc = utiltestingapi.MakeProvisioningRequestConfig("prov-config").
						ProvisioningClass("provisioning-class").
						RetryLimit(1).
						BaseBackoff(1).
						PodSetUpdate(kueue.ProvisioningRequestPodSetUpdates{
							NodeSelector: []kueue.ProvisioningRequestPodSetUpdatesNodeSelector{{
								Key:                              "dedicated-selector-key",
								ValueFromProvisioningClassDetail: "dedicated-selector-detail",
							}},
						}).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, prc)

					ac = utiltestingapi.MakeAdmissionCheck("provisioning").
						ControllerName(kueue.ProvisioningRequestControllerName).
						Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", prc.Name).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, ac)
					behavioral.SetAdmissionCheckActive(ctx, k8sClient, ac, metav1.ConditionTrue)

					clusterQueue = utiltestingapi.MakeClusterQueue("cq").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj(),
						).AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prc, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &createdRequest, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should admit workload when nodes are provisioned; Nodes ready after small delay", framework.SlowSpec, func() {
					var (
						wl1 *kueue.Workload
					)

					ginkgo.By("create workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl1.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Image("image").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					wlKey := client.ObjectKeyFromObject(wl1)

					ginkgo.By("verify the workload reserves the quota", func() {
						behavioral.ExpectQuotaReservedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
						behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(workload.HasTopologyAssignmentsPending(wl1)).Should(gomega.BeTrue())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					provReqKey := apitypes.NamespacedName{
						Namespace: wlKey.Namespace,
						Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
					}

					ginkgo.By("await for the ProvisioningRequest to be created", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("provision the node which is not ready yet", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("x1").
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, "x1").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								NotReady().
								Obj(),
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("set the ProvisioningRequest as Provisioned", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
							apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
								Type:   autoscaling.Provisioned,
								Status: metav1.ConditionTrue,
								Reason: autoscaling.Provisioned,
							})
							g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify there is no TAS assignment for the workload yet", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
							g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeNil())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("make the node Ready", func() {
						createdNode := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodes[0].Name}, createdNode)).Should(gomega.Succeed())

						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdNode), createdNode)).Should(gomega.Succeed())
							createdNode.Status.Conditions = []corev1.NodeCondition{{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionTrue,
							}}
							g.Expect(k8sClient.Status().Update(ctx, createdNode)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdNode), createdNode)).Should(gomega.Succeed())
							createdNode.Spec.Taints = slices.DeleteFunc(createdNode.Spec.Taints, func(taint corev1.Taint) bool {
								return taint.Key == corev1.TaintNodeNotReady
							})
							g.Expect(k8sClient.Update(ctx, createdNode)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify TAS admission for the workload", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
							g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeEquivalentTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{
										corev1.LabelHostname,
									},
									Domains: []utiltas.TopologyDomainAssignment{
										{
											Count: 1,
											Values: []string{
												"x1",
											},
										},
									},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
					})
				})

				ginkgo.It("should admit workload when nodes are provisioned; limits-only requested by Workload; with restart", framework.SlowSpec, func() {
					var (
						wl1 *kueue.Workload
					)

					ginkgo.By("create workload with limits-only", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
								Limit(corev1.ResourceCPU, "1").
								PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
								Image("image").
								Obj(),
							).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					wlKey := client.ObjectKeyFromObject(wl1)

					ginkgo.By("verify the workload reserves the quota", func() {
						behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl1)
					})

					provReqKey := apitypes.NamespacedName{
						Namespace: wlKey.Namespace,
						Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
					}

					ginkgo.By("await for the ProvisioningRequest to be created", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("provision the nodes but NotReady to keep the workload inadmissible by TAS", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("x1").
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, "x1").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								NotReady().
								Obj(),
							*testingnode.MakeNode("x2").
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, "x2").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								NotReady().
								Obj(),
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("set the ProvisioningRequest as Provisioned", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
							apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
								Type:   autoscaling.Provisioned,
								Status: metav1.ConditionTrue,
								Reason: autoscaling.Provisioned,
							})
							g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("await for the admission check to be ready", func() {
						behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)
					})

					ginkgo.By("restart Kueue manager", func() {
						fwk.StopManager(ctx)
						fwk.StartManager(ctx, cfg, managerSetup())
					})

					for _, node := range nodes {
						ginkgo.By(fmt.Sprintf("make the node %s Ready to make the workload admissible", node.Name), func() {
							createdNode := &corev1.Node{}
							gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: node.Name}, createdNode)).Should(gomega.Succeed())

							gomega.Eventually(func(g gomega.Gomega) {
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdNode), createdNode)).Should(gomega.Succeed())
								createdNode.Status.Conditions = []corev1.NodeCondition{{
									Type:   corev1.NodeReady,
									Status: corev1.ConditionTrue,
								}}
								g.Expect(k8sClient.Status().Update(ctx, createdNode)).Should(gomega.Succeed())
							}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

							gomega.Eventually(func(g gomega.Gomega) {
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdNode), createdNode)).Should(gomega.Succeed())
								createdNode.Spec.Taints = slices.DeleteFunc(createdNode.Spec.Taints, func(taint corev1.Taint) bool {
									return taint.Key == corev1.TaintNodeNotReady
								})
								g.Expect(k8sClient.Update(ctx, createdNode)).Should(gomega.Succeed())
							}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
						})
					}

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})
				})

				ginkgo.It("should admit workload when nodes are provisioned; only-limits requested by Workload", framework.SlowSpec, func() {
					var (
						wl1 *kueue.Workload
					)

					ginkgo.By("create workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
								Limit(corev1.ResourceCPU, "1").
								PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
								Image("image").
								Obj(),
							).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					wlKey := client.ObjectKeyFromObject(wl1)

					ginkgo.By("verify the workload reserves the quota", func() {
						behavioral.ExpectQuotaReservedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
						behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(workload.HasTopologyAssignmentsPending(wl1)).Should(gomega.BeTrue())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					provReqKey := apitypes.NamespacedName{
						Namespace: wlKey.Namespace,
						Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
					}

					ginkgo.By("await for the ProvisioningRequest to be created", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("provision the nodes", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("x1").
								Label("node-group", "tas").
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
								Label("node-group", "tas").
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
					})

					ginkgo.By("set the ProvisioningRequest as Provisioned", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
							apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
								Type:   autoscaling.Provisioned,
								Status: metav1.ConditionTrue,
								Reason: autoscaling.Provisioned,
							})
							g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})
				})

				ginkgo.It("should admit workload targeting the dedicated newly provisioned nodes", framework.SlowSpec, func() {
					var (
						wl1 *kueue.Workload
					)

					ginkgo.By("create workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl1.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Image("image").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					wlKey := client.ObjectKeyFromObject(wl1)

					ginkgo.By("verify the workload reserves the quota", func() {
						behavioral.ExpectQuotaReservedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
						behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(workload.HasTopologyAssignmentsPending(wl1)).Should(gomega.BeTrue())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					provReqKey := apitypes.NamespacedName{
						Namespace: wlKey.Namespace,
						Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
					}

					ginkgo.By("await for the ProvisioningRequest to be created", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("provision the nodes, only one of them matches the ProvisiningRequest", func() {
						//      b1
						//   /      \
						//  r1       r2
						//  |         |
						//  x2       x1
						nodes = []corev1.Node{
							*testingnode.MakeNode("x2").
								Label("node-group", "tas").
								Label("dedicated-selector-key", "dedicated-selector-value-abc").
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
							*testingnode.MakeNode("x1").
								Label("node-group", "tas").
								Label("dedicated-selector-key", "dedicated-selector-value-xyz").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r2").
								Label(corev1.LabelHostname, "x1").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("2Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								Ready().
								Obj(),
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("set the ProvisioningRequest as Provisioned", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
							apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
								Type:   autoscaling.Provisioned,
								Status: metav1.ConditionTrue,
								Reason: autoscaling.Provisioned,
							})
							createdRequest.Status.ProvisioningClassDetails = make(map[string]autoscaling.Detail)
							createdRequest.Status.ProvisioningClassDetails["dedicated-selector-detail"] = "dedicated-selector-value-xyz"
							g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify admission for the workload", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
							g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeEquivalentTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{
										corev1.LabelHostname,
									},
									Domains: []utiltas.TopologyDomainAssignment{
										{
											Count: 1,
											Values: []string{
												"x1",
											},
										},
									},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
					})
				})

				ginkgo.It("should admit workload when nodes are provisioned and account for quota usage correctly", framework.SlowSpec, func() {
					var (
						wl1 *kueue.Workload
					)

					ginkgo.By("creating a workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl1.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Image("image").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					wlKey := client.ObjectKeyFromObject(wl1)

					ginkgo.By("verify the workload reserves the quota", func() {
						behavioral.ExpectQuotaReservedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
						behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(workload.HasTopologyAssignmentsPending(wl1)).Should(gomega.BeTrue())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("check queue resource consumption before full admission", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
							g.Expect(clusterQueue.Status).Should(gomega.BeComparableTo(kueue.ClusterQueueStatus{
								PendingWorkloads:   0,
								ReservingWorkloads: 1,
								AdmittedWorkloads:  0,
								FlavorsReservation: []kueue.FlavorUsage{{
									Name: kueue.ResourceFlavorReference(tasFlavor.Name),
									Resources: []kueue.ResourceUsage{{
										Name:  corev1.ResourceCPU,
										Total: resource.MustParse("1"),
									}},
								}},
								FlavorsUsage: []kueue.FlavorUsage{{
									Name: kueue.ResourceFlavorReference(tasFlavor.Name),
									Resources: []kueue.ResourceUsage{{
										Name: corev1.ResourceCPU,
									}},
								}},
							}, ignoreCqCondition))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					provReqKey := apitypes.NamespacedName{
						Namespace: wlKey.Namespace,
						Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
					}

					ginkgo.By("await for the ProvisioningRequest to be created", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("provision the nodes which are ready", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("x1").
								Label("node-group", "tas").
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
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("set the ProvisioningRequest as Provisioned", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
							apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
								Type:   autoscaling.Provisioned,
								Status: metav1.ConditionTrue,
								Reason: autoscaling.Provisioned,
							})
							g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify admission for the workload contains the TopologyAssignment", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
							g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeEquivalentTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{
										corev1.LabelHostname,
									},
									Domains: []utiltas.TopologyDomainAssignment{
										{
											Count: 1,
											Values: []string{
												"x1",
											},
										},
									},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("Verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
					})

					ginkgo.By("Check queue resource consumption after full admission", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
							g.Expect(clusterQueue.Status).Should(gomega.BeComparableTo(kueue.ClusterQueueStatus{
								PendingWorkloads:   0,
								ReservingWorkloads: 1,
								AdmittedWorkloads:  1,
								FlavorsReservation: []kueue.FlavorUsage{{
									Name: kueue.ResourceFlavorReference(tasFlavor.Name),
									Resources: []kueue.ResourceUsage{{
										Name:  corev1.ResourceCPU,
										Total: resource.MustParse("1"),
									}},
								}},
								FlavorsUsage: []kueue.FlavorUsage{{
									Name: kueue.ResourceFlavorReference(tasFlavor.Name),
									Resources: []kueue.ResourceUsage{{
										Name:  corev1.ResourceCPU,
										Total: resource.MustParse("1"),
									}},
								}},
							}, ignoreCqCondition))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should admit workload when nodes are provisioned; manager restart", framework.SlowSpec, func() {
					var (
						wl1 *kueue.Workload
					)

					ginkgo.By("create workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl1.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Image("image").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					wlKey := client.ObjectKeyFromObject(wl1)

					ginkgo.By("verify the workload reserves the quota", func() {
						behavioral.ExpectQuotaReservedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
					})

					provReqKey := apitypes.NamespacedName{
						Namespace: wlKey.Namespace,
						Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
					}

					ginkgo.By("await for the ProvisioningRequest to be created", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("provision the nodes", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("x1").
								Label("node-group", "tas").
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
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("set the ProvisioningRequest as Provisioned", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
							apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
								Type:   autoscaling.Provisioned,
								Status: metav1.ConditionTrue,
								Reason: autoscaling.Provisioned,
							})
							g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("await for the check to be ready", func() {
						behavioral.ExpectAdmissionCheckState(ctx, k8sClient, wlKey, ac.Name, kueue.CheckStateReady)
					})

					ginkgo.By("restart Kueue manager", func() {
						fwk.StopManager(ctx)
						fwk.StartManager(ctx, cfg, managerSetup())
					})

					ginkgo.By("verify admission for the workload", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
							g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeEquivalentTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{
										corev1.LabelHostname,
									},
									Domains: []utiltas.TopologyDomainAssignment{
										{
											Count: 1,
											Values: []string{
												"x1",
											},
										},
									},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})
				})

				ginkgo.It("uses exponential second-pass backoff for the workload admission", framework.SlowSpec, func() {
					var (
						wl1 *kueue.Workload
					)

					ginkgo.By("create workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").
							PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
								Request(corev1.ResourceCPU, "1").
								PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
								Image("image").
								Obj(),
							).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					wlKey := client.ObjectKeyFromObject(wl1)

					ginkgo.By("verify the workload reserves the quota and requires TAS assignment (second pass)", func() {
						behavioral.ExpectQuotaReservedWorkloadsTotalMetric(clusterQueue, "", 1)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
						behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
							g.Expect(workload.HasTopologyAssignmentsPending(wl1)).Should(gomega.BeTrue())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					provReqKey := apitypes.NamespacedName{
						Namespace: wlKey.Namespace,
						Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
					}

					ginkgo.By("await ProvisioningRequest creation", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("provision a node that is NOT Ready", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("x1").
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, "x1").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								NotReady().
								Obj(),
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("mark ProvisioningRequest as Provisioned (start of the backoff window)", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, provReqKey, &createdRequest)).Should(gomega.Succeed())
							apimeta.SetStatusCondition(&createdRequest.Status.Conditions, metav1.Condition{
								Type:   autoscaling.Provisioned,
								Status: metav1.ConditionTrue,
								Reason: autoscaling.Provisioned,
							})
							g.Expect(k8sClient.Status().Update(ctx, &createdRequest)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("ensure no assignment during three backoff intervals (≈1s, 2s, 4s - total 7s)", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
							g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeNil())
						}, 7*time.Second, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("observe at least three SecondPassFailed events while the node is NotReady (≈1s, 2s, 4s backoffs)", func() {
						var evList eventsv1.EventList
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.List(ctx, &evList, &client.ListOptions{Namespace: ns.Name})).To(gomega.Succeed())
							var count int32
							for i := range evList.Items {
								ev := evList.Items[i]
								if ev.Reason == "SecondPassFailed" && ev.Regarding.Name == wl1.Name {
									if ev.Series != nil {
										count += ev.Series.Count + 1
									} else {
										count++
									}
								}
							}
							// During second-pass scheduling, each status update (such as QuotaReserved=False)
							// triggers WorkloadReconciler.Update, which calls QueueSecondPassIfNeeded with
							// iteration=0. This registers an additional backoff timer while the workload is
							// already waiting in secondPassQueue, causing more than one wakeup and SecondPassFailed
							// event per backoff interval. We verify that at least three attempts occurred.
							g.Expect(count).Should(gomega.BeNumerically(">=", int32(3)))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("make the node Ready", func() {
						createdNode := &corev1.Node{}
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodes[0].Name}, createdNode)).Should(gomega.Succeed())

						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdNode), createdNode)).Should(gomega.Succeed())
							createdNode.Status.Conditions = []corev1.NodeCondition{{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionTrue,
							}}
							g.Expect(k8sClient.Status().Update(ctx, createdNode)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdNode), createdNode)).Should(gomega.Succeed())
							createdNode.Spec.Taints = slices.DeleteFunc(createdNode.Spec.Taints, func(taint corev1.Taint) bool {
								return taint.Key == corev1.TaintNodeNotReady
							})
							g.Expect(k8sClient.Update(ctx, createdNode)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("admit after nodes become Ready (after 8s backoff finishes)", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
							g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeEquivalentTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{{
										Count:  1,
										Values: []string{"x1"},
									}},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
					})
				})
			})

			ginkgo.When("CapacityBuffer is used", func() {
				var (
					nodes []corev1.Node
					ac    *kueue.AdmissionCheck
					cbc   *kueuealpha.CapacityBufferConfig
				)

				ginkgo.BeforeEach(func() {
					features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.CapacityBufferACC, true)

					topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
						NodeLabel("node-group", "tas").
						TopologyName("default").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavor)

					cbc = &kueuealpha.CapacityBufferConfig{Name: "capacity-buffer-config"}
					behavioral.MustCreate(ctx, k8sClient, cbc)

					ac = utiltestingapi.MakeAdmissionCheck("capacity-buffer").
						ControllerName(kueuealpha.CapacityBufferControllerName).
						Parameters(kueuealpha.SchemeGroupVersion.Group, "CapacityBufferConfig", cbc.Name).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, ac)
					behavioral.SetAdmissionCheckActive(ctx, k8sClient, ac, metav1.ConditionTrue)

					clusterQueue = utiltestingapi.MakeClusterQueue("cq").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj(),
						).AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cbc, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
					nodes = nil
				})

				bufferKeyFor := func(wlKey client.ObjectKey) apitypes.NamespacedName {
					return apitypes.NamespacedName{
						Namespace: wlKey.Namespace,
						Name:      capacitybuffer.CapacityBufferName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), kueue.DefaultPodSetName),
					}
				}

				setBufferFits := func(bufferKey apitypes.NamespacedName) {
					gomega.Eventually(func(g gomega.Gomega) {
						cb := &cbautoscaling.CapacityBuffer{}
						g.Expect(k8sClient.Get(ctx, bufferKey, cb)).Should(gomega.Succeed())
						apimeta.SetStatusCondition(&cb.Status.Conditions, metav1.Condition{
							Type:    capacitybuffer.ProvisioningCondition,
							Status:  metav1.ConditionTrue,
							Reason:  capacitybuffer.ReasonFitsExistingCapacity,
							Message: "All buffer pods fit existing capacity",
						})
						g.Expect(k8sClient.Status().Update(ctx, cb)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				}

				expectCheckReady := func(wlKey client.ObjectKey, message string) {
					gomega.Eventually(func(g gomega.Gomega) {
						wl := &kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
						state := admissioncheck.FindAdmissionCheck(wl.Status.AdmissionChecks, kueue.AdmissionCheckReference(ac.Name))
						g.Expect(state).NotTo(gomega.BeNil())
						g.Expect(state.State).To(gomega.Equal(kueue.CheckStateReady))
						g.Expect(state.Message).To(gomega.Equal(message))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				}

				ginkgo.It("should delay the topology assignment until the CapacityBuffer fits and the nodes are Ready", framework.SlowSpec, func() {
					var wl1 *kueue.Workload

					ginkgo.By("create workload", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
						wl1.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							PreferredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Image("image").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					wlKey := client.ObjectKeyFromObject(wl1)

					ginkgo.By("verify the workload reserves the quota with a delayed topology assignment", func() {
						behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl1)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl1)).To(gomega.Succeed())
							g.Expect(workload.HasTopologyAssignmentsPending(wl1)).Should(gomega.BeTrue())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					bufferKey := apitypes.NamespacedName{
						Namespace: wlKey.Namespace,
						Name:      capacitybuffer.CapacityBufferName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), kueue.DefaultPodSetName),
					}

					ginkgo.By("await for the CapacityBuffer to be created", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, bufferKey, &cbautoscaling.CapacityBuffer{})).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("provision the node which is not ready yet", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("x1").
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, "x1").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("1"),
									corev1.ResourceMemory: resource.MustParse("1Gi"),
									corev1.ResourcePods:   resource.MustParse("10"),
								}).
								NotReady().
								Obj(),
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					ginkgo.By("set the CapacityBuffer as fitting existing capacity", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							cb := &cbautoscaling.CapacityBuffer{}
							g.Expect(k8sClient.Get(ctx, bufferKey, cb)).Should(gomega.Succeed())
							apimeta.SetStatusCondition(&cb.Status.Conditions, metav1.Condition{
								Type:    capacitybuffer.ProvisioningCondition,
								Status:  metav1.ConditionTrue,
								Reason:  capacitybuffer.ReasonFitsExistingCapacity,
								Message: "All buffer pods fit existing capacity",
							})
							g.Expect(k8sClient.Status().Update(ctx, cb)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the check is Ready", func() {
						expectCheckReady(wlKey, "CapacityBuffers fit existing capacity")
					})

					ginkgo.By("verify there is no TAS assignment for the workload while the node is not Ready", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
							g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeNil())
						}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("make the node Ready", func() {
						createdNode := &corev1.Node{}
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodes[0].Name}, createdNode)).Should(gomega.Succeed())
							createdNode.Status.Conditions = []corev1.NodeCondition{{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionTrue,
							}}
							g.Expect(k8sClient.Status().Update(ctx, createdNode)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdNode), createdNode)).Should(gomega.Succeed())
							createdNode.Spec.Taints = slices.DeleteFunc(createdNode.Spec.Taints, func(taint corev1.Taint) bool {
								return taint.Key == corev1.TaintNodeNotReady
							})
							g.Expect(k8sClient.Update(ctx, createdNode)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify TAS admission for the workload", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl1)).To(gomega.Succeed())
							g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
							g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
							g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeEquivalentTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels: []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{{
										Count:  1,
										Values: []string{"x1"},
									}},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					})
				})

				ginkgo.It("should evict the workload when the topology is not assigned within the timeout", framework.SlowSpec, func() {
					ginkgo.By("create two Ready nodes in different racks", func() {
						for _, n := range []struct{ name, rack string }{{"x1", "r1"}, {"x2", "r2"}} {
							nodes = append(nodes, *testingnode.MakeNode(n.name).
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, n.rack).
								Label(corev1.LabelHostname, n.name).
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:  resource.MustParse("1"),
									corev1.ResourcePods: resource.MustParse("10"),
								}).
								Ready().
								Obj())
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					// Two Pods with one CPU each do not fit in one rack, so the second
					// pass cannot assign the required topology.
					wl := utiltestingapi.MakeWorkload("wl", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
					wl.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
						Request(corev1.ResourceCPU, "1").
						RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
						Image("image").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)
					wlKey := client.ObjectKeyFromObject(wl)

					ginkgo.By("verify the workload reserves the quota with a delayed topology assignment", func() {
						behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, clusterQueue.Name, wl)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
							g.Expect(workload.HasTopologyAssignmentsPending(wl)).Should(gomega.BeTrue())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("set the CapacityBuffer as fitting existing capacity", func() {
						setBufferFits(bufferKeyFor(wlKey))
						expectCheckReady(wlKey, "CapacityBuffers fit existing capacity")
					})

					ginkgo.By("verify the topology stays pending and the quota stays reserved", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
							g.Expect(workload.HasQuotaReservation(wl)).Should(gomega.BeTrue())
							g.Expect(workload.HasTopologyAssignmentsPending(wl)).Should(gomega.BeTrue())
						}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
					})

					// The timeout is set only now, so that it cannot pass before the
					// buffer fits. The topology wait is measured from the Ready
					// transition, which was more than one second ago.
					ginkgo.By("set a timeout on the CapacityBufferConfig", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cbc), cbc)).Should(gomega.Succeed())
							cbc.Spec.TimeoutSeconds = new(int32(1))
							g.Expect(k8sClient.Update(ctx, cbc)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the workload is evicted because the topology was not assigned", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
							cond, evicted := workload.IsEvictedByAdmissionCheck(wl)
							g.Expect(evicted).To(gomega.BeTrue())
							g.Expect(cond.Message).To(gomega.ContainSubstring("the topology was not assigned within 1s"))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("verify the CapacityBuffer is deleted", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, bufferKeyFor(wlKey), &cbautoscaling.CapacityBuffer{})).Should(utiltesting.BeNotFoundError())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should assign the topology at once when no PodSet needs a CapacityBuffer", func() {
					ginkgo.By("limit the config to a resource the workload does not request", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cbc), cbc)).Should(gomega.Succeed())
							cbc.Spec.ManagedResources = []corev1.ResourceName{"example.com/gpu"}
							g.Expect(k8sClient.Update(ctx, cbc)).Should(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("create a Ready node", func() {
						nodes = []corev1.Node{
							*testingnode.MakeNode("x1").
								Label("node-group", "tas").
								Label(utiltesting.DefaultBlockTopologyLevel, "b1").
								Label(utiltesting.DefaultRackTopologyLevel, "r1").
								Label(corev1.LabelHostname, "x1").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:  resource.MustParse("1"),
									corev1.ResourcePods: resource.MustParse("10"),
								}).
								Ready().
								Obj(),
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
					})

					wl := utiltestingapi.MakeWorkload("wl", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
					wl.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						RequiredTopologyRequest(corev1.LabelHostname).
						Image("image").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)
					wlKey := client.ObjectKeyFromObject(wl)

					ginkgo.By("verify the check is Ready without a CapacityBuffer", func() {
						expectCheckReady(wlKey, capacitybuffer.NoBufferNeededMessage)
						g := gomega.NewWithT(ginkgo.GinkgoT())
						g.Expect(k8sClient.Get(ctx, bufferKeyFor(wlKey), &cbautoscaling.CapacityBuffer{})).Should(utiltesting.BeNotFoundError())
					})

					ginkgo.By("verify the workload is admitted with a topology assignment", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
							g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeEquivalentTo(
								utiltas.V1Beta2From(&utiltas.TopologyAssignment{
									Levels:  []string{corev1.LabelHostname},
									Domains: []utiltas.TopologyDomainAssignment{{Count: 1, Values: []string{"x1"}}},
								}),
							))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})
			})
		})
	})

	ginkgo.Context("Multiple flavors and workload lifecycle", func() {
		ginkgo.When("Admitted workload with UnhealthyNodes is evicted", func() {
			var (
				nodes        []corev1.Node
				ac           *kueue.AdmissionCheck
				topology     *kueue.Topology
				tasFlavor    *kueue.ResourceFlavor
				clusterQueue *kueue.ClusterQueue
				localQueue   *kueue.LocalQueue
			)

			ginkgo.BeforeEach(func() {
				topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
				behavioral.MustCreate(ctx, k8sClient, topology)

				tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
					NodeLabel("node-group", "tas").
					TopologyName(topology.Name).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavor)

				ac = utiltestingapi.MakeAdmissionCheck("test-ac").
					ControllerName("test-ac-controller").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, ac)
				behavioral.SetAdmissionCheckActive(ctx, k8sClient, ac, metav1.ConditionTrue)

				clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
					AdmissionChecks(kueue.AdmissionCheckReference(ac.Name)).
					Obj()
				behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

				localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
				behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)

				nodes = []corev1.Node{
					*testingnode.MakeNode("x1").
						Label("node-group", "tas").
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
						Label("node-group", "tas").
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
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ac, true)
				for _, node := range nodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
				}
			})

			ginkgo.It("should evict workload when AdmissionCheck is in Retry state", func() {
				var wl *kueue.Workload

				ginkgo.By("creating a workload", func() {
					wl = utiltestingapi.MakeWorkload("wl1", ns.Name).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Obj()).
						Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)
				})

				wlKey := client.ObjectKeyFromObject(wl)

				ginkgo.By("setting the admission check to Ready so the workload gets admitted", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
						workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, kueue.AdmissionCheckState{
							Name:  kueue.AdmissionCheckReference(ac.Name),
							State: kueue.CheckStateReady,
						}, behavioral.RealClock)
						g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("verify the workload is admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
				})

				nodeName := nodes[0].Name
				ginkgo.By("making the node NotReady to trigger UnhealthyNodes", func() {
					nodeToUpdate := &corev1.Node{}
					gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

					behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
						Type:               corev1.NodeReady,
						Status:             corev1.ConditionFalse,
						LastTransitionTime: metav1.Now(),
					})
				})

				ginkgo.By("verify the workload gets UnhealthyNodes", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
						g.Expect(wl.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("setting the admission check to Retry", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
						workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, kueue.AdmissionCheckState{
							Name:    kueue.AdmissionCheckReference(ac.Name),
							State:   kueue.CheckStateRetry,
							Message: "check needs retry",
						}, behavioral.RealClock)
						g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("verify the workload is evicted", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
						g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, kueue.WorkloadEvictedByAdmissionCheck))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})
		})

		ginkgo.When("Multiple TAS Resource Flavors in queue", func() {
			var (
				tasGPUFlavor *kueue.ResourceFlavor
				tasCPUFlavor *kueue.ResourceFlavor
				topology     *kueue.Topology
				localQueue   *kueue.LocalQueue
				clusterQueue *kueue.ClusterQueue
			)

			ginkgo.When("Nodes are created before test", func() {
				const (
					gpuResName = "example.com/gpu"
				)
				var (
					nodes []corev1.Node
				)

				ginkgo.BeforeEach(func() {
					nodes = []corev1.Node{
						*testingnode.MakeNode("cpu-node").
							Label(corev1.LabelInstanceTypeStable, "cpu-node").
							Label(utiltesting.DefaultRackTopologyLevel, "cpu-rack").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:  resource.MustParse("5"),
								corev1.ResourcePods: resource.MustParse("10"),
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("gpu-node").
							Label(corev1.LabelInstanceTypeStable, "gpu-node").
							Label(utiltesting.DefaultRackTopologyLevel, "gpu-rack").
							StatusAllocatable(corev1.ResourceList{
								gpuResName:          resource.MustParse("4"),
								corev1.ResourcePods: resource.MustParse("10"),
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					topology = utiltestingapi.MakeTopology("default").Levels(
						utiltesting.DefaultRackTopologyLevel,
					).Obj()
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasGPUFlavor = utiltestingapi.MakeResourceFlavor("tas-gpu-flavor").
						NodeLabel(corev1.LabelInstanceTypeStable, "gpu-node").
						TopologyName("default").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, tasGPUFlavor)

					tasCPUFlavor = utiltestingapi.MakeResourceFlavor("tas-cpu-flavor").
						NodeLabel(corev1.LabelInstanceTypeStable, "cpu-node").
						TopologyName("default").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, tasCPUFlavor)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas(tasGPUFlavor.Name).Resource(corev1.ResourceCPU, "1").Resource(gpuResName, "5").Obj(),
							*utiltestingapi.MakeFlavorQuotas(tasCPUFlavor.Name).Resource(corev1.ResourceCPU, "5").Resource(gpuResName, "0").Obj(),
						).Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasCPUFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasGPUFlavor, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should admit workload which fits in a required topology domain", func() {
					var wl1 *kueue.Workload
					ginkgo.By("creating a workload which requires block and can fit", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).Obj()
						ps1 := *utiltestingapi.MakePodSet("manager", 1).NodeSelector(
							map[string]string{corev1.LabelInstanceTypeStable: "cpu-node"},
						).Request(corev1.ResourceCPU, "5").Obj()
						ps1.TopologyRequest = &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultRackTopologyLevel),
						}
						ps2 := *utiltestingapi.MakePodSet("worker", 2).NodeSelector(
							map[string]string{corev1.LabelInstanceTypeStable: "gpu-node"},
						).Request(gpuResName, "2").Obj()
						ps2.TopologyRequest = &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultRackTopologyLevel),
						}
						wl1.Spec.PodSets = []kueue.PodSet{ps1, ps2}
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify the workload is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("verify admission for the workload1", func() {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{
									utiltesting.DefaultRackTopologyLevel,
								},
								Domains: []utiltas.TopologyDomainAssignment{
									{
										Count: 1,
										Values: []string{
											"cpu-rack",
										},
									},
								},
							}),
						))
						gomega.Expect(wl1.Status.Admission.PodSetAssignments[1].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{
									utiltesting.DefaultRackTopologyLevel,
								},
								Domains: []utiltas.TopologyDomainAssignment{
									{
										Count: 2,
										Values: []string{
											"gpu-rack",
										},
									},
								},
							}),
						))
					})
				})

				ginkgo.It("should not admit workload when PodSet gets more than one TAS flavor (TAS request build fails)", func() {
					// A single PodSet requests both CPU and GPU with TAS. In this CQ no single flavor
					// has both (tas-cpu has CPU only, tas-gpu has GPU only), so the flavor assigner
					// fails with "insufficient quota". If the assigner ever assigned different flavors
					// per resource, TAS would fail with "more than one flavor assigned" (onlyTASFlavor).
					// Either way, the workload must not be admitted so it never gets TopologyAssignment.
					var wl *kueue.Workload
					ginkgo.By("creating a workload with one PodSet requesting both CPU and GPU and TAS", func() {
						wl = utiltestingapi.MakeWorkload("tas-multi-flavor-pending", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("main", 1).
								Request(corev1.ResourceCPU, "2").
								Request(gpuResName, "2").
								RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
								Obj(),
							).Obj()
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("verify the workload remains pending and is not admitted", func() {
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						gomega.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse())
					})

					ginkgo.By("verify QuotaReserved condition reports flavor/TAS-related failure", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
							g.Expect(cond).ToNot(gomega.BeNil())
							g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
							g.Expect(cond.Reason).To(gomega.Equal(kueue.WorkloadQuotaReservedReasonExceedsMaxQuota))
							// With this CQ, no single flavor fits both CPU and GPU, so flavor assigner fails with "couldn't assign flavors".
							g.Expect(cond.Message).To(gomega.ContainSubstring("couldn't assign flavors"))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})
				})

				ginkgo.It("should respect TAS usage of admitted workloads after one of multiple TAS RFs is deleted and re-created", framework.SlowSpec, func() {
					var wl1, wl2 *kueue.Workload
					ginkgo.By("creating wl1 which consumes the entire GPU TAS capacity", func() {
						wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Obj()).Request(gpuResName, "2").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify wl1 is admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
					})

					ginkgo.By("remove GPU TAS RF finalizers to allow deletion", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							var updatedFlavor kueue.ResourceFlavor
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(tasGPUFlavor), &updatedFlavor)).To(gomega.Succeed())
							updatedFlavor.Finalizers = nil
							g.Expect(k8sClient.Update(ctx, &updatedFlavor)).To(gomega.Succeed())
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("delete GPU TAS RF", func() {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasGPUFlavor, true)
					})

					ginkgo.By("await for the CQ to become inactive", func() {
						gomega.Eventually(func(g gomega.Gomega) {
							var updatedCq kueue.ClusterQueue
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), &updatedCq)).To(gomega.Succeed())
							g.Expect(updatedCq.Status.Conditions).Should(gomega.BeComparableTo([]metav1.Condition{
								{
									Type:    kueue.ClusterQueueActive,
									Status:  metav1.ConditionFalse,
									Reason:  "FlavorNotFound",
									Message: `Can't admit new workloads: references missing ResourceFlavor(s): tas-gpu-flavor.`,
								},
							}, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					})

					ginkgo.By("recreate the GPU TAS RF and wait for the queue to become active", func() {
						tasGPUFlavor = utiltestingapi.MakeResourceFlavor("tas-gpu-flavor").
							NodeLabel(corev1.LabelInstanceTypeStable, "gpu-node").
							TopologyName("default").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, tasGPUFlavor)
						behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)
					})

					ginkgo.By("create wl2 which requires GPU capacity still used by wl1", func() {
						wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
							Obj()).Request(gpuResName, "1").Obj()
						behavioral.MustCreate(ctx, k8sClient, wl2)
					})

					ginkgo.By("verify wl2 is not admitted as wl1 still uses the entire GPU TAS capacity", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
					})

					ginkgo.By("finish wl1 to release the GPU TAS capacity", func() {
						integration.FinishWorkloads(ctx, k8sClient, wl1)
					})

					ginkgo.By("verify wl2 gets admitted", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
					})
				})
			})

			// Two TAS ResourceFlavors share the same physical nodes (same NodeLabel)
			// but are made mutually exclusive via flavor-only NodeTaints
			// (tas-class=a on flavor-a, tas-class=b on flavor-b) so each workload
			// targets exactly one flavor. It also blocks exercise the
			// cross-flavor TAS usage aggregation on shared nodes in the following:
			//   1. It verifies the add side (sibling-flavor placement skips a node already
			//   occupied by the primary flavor)
			//   2. the second It verifies the subtract side (the freed node becomes reusable
			//   by the sibling flavor once the primary workload finishes).
			ginkgo.When("Two TAS ResourceFlavors share nodes", func() {
				var (
					tasFlavorA   *kueue.ResourceFlavor
					tasFlavorB   *kueue.ResourceFlavor
					topology     *kueue.Topology
					localQueue   *kueue.LocalQueue
					clusterQueue *kueue.ClusterQueue
					nodes        []corev1.Node
				)

				ginkgo.BeforeEach(func() {
					nodes = []corev1.Node{
						*testingnode.MakeNode("x1").
							Label("node-group", "tas").
							Label(corev1.LabelHostname, "x1").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("400m"),
								corev1.ResourceMemory: resource.MustParse("400Mi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Taints(corev1.Taint{
								Key:    "node-group",
								Value:  "tas",
								Effect: corev1.TaintEffectNoSchedule,
							}).
							Ready().
							Obj(),
						*testingnode.MakeNode("x2").
							Label("node-group", "tas").
							Label(corev1.LabelHostname, "x2").
							StatusAllocatable(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("400m"),
								corev1.ResourceMemory: resource.MustParse("400Mi"),
								corev1.ResourcePods:   resource.MustParse("10"),
							}).
							Taints(corev1.Taint{
								Key:    "node-group",
								Value:  "tas",
								Effect: corev1.TaintEffectNoSchedule,
							}).
							Ready().
							Obj(),
					}
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					topology = utiltestingapi.MakeDefaultOneLevelTopology("default")
					behavioral.MustCreate(ctx, k8sClient, topology)

					tasFlavorA = utiltestingapi.MakeResourceFlavor("tas-flavor-a").
						NodeLabel("node-group", "tas").
						Taint(corev1.Taint{
							Key:    "node-group",
							Value:  "tas",
							Effect: corev1.TaintEffectNoSchedule,
						}).
						Taint(corev1.Taint{
							Key:    "tas-class",
							Value:  "a",
							Effect: corev1.TaintEffectNoSchedule,
						}).
						TopologyName("default").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavorA)

					tasFlavorB = utiltestingapi.MakeResourceFlavor("tas-flavor-b").
						NodeLabel("node-group", "tas").
						Taint(corev1.Taint{
							Key:    "node-group",
							Value:  "tas",
							Effect: corev1.TaintEffectNoSchedule,
						}).
						Taint(corev1.Taint{
							Key:    "tas-class",
							Value:  "b",
							Effect: corev1.TaintEffectNoSchedule,
						}).
						TopologyName("default").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, tasFlavorB)

					clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas(tasFlavorA.Name).
								Resource(corev1.ResourceCPU, "400m").
								Resource(corev1.ResourceMemory, "400Mi").Obj(),
							*utiltestingapi.MakeFlavorQuotas(tasFlavorB.Name).
								Resource(corev1.ResourceCPU, "100m").
								Resource(corev1.ResourceMemory, "100Mi").Obj(),
						).
						Preemption(kueue.ClusterQueuePreemption{
							ReclaimWithinCohort: kueue.PreemptionPolicyNever,
						}).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, clusterQueue)

					localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
					behavioral.MustCreate(ctx, k8sClient, localQueue)
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteAllPodsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavorA, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavorB, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					for _, node := range nodes {
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
					}
				})

				ginkgo.It("should admit the pending workload to tas-flavor-b on the free node when tas-flavor-a is full", func() {
					var (
						primaryWl1 *kueue.Workload
						primaryWl2 *kueue.Workload
						pendingWl  *kueue.Workload
					)

					ginkgo.By("creating the first tas-flavor-a workload pinned to x1", func() {
						primaryWl1 = utiltestingapi.MakeWorkload("primary-wl1", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("one", 1).
								NodeSelector(map[string]string{corev1.LabelHostname: "x1"}).
								PreferredTopologyRequest(corev1.LabelHostname).
								Request(corev1.ResourceCPU, "200m").
								Request(corev1.ResourceMemory, "200Mi").
								Toleration(corev1.Toleration{
									Key:      "node-group",
									Operator: corev1.TolerationOpEqual,
									Value:    "tas",
									Effect:   corev1.TaintEffectNoSchedule,
								}).
								Toleration(corev1.Toleration{
									Key:      "tas-class",
									Operator: corev1.TolerationOpEqual,
									Value:    "a",
									Effect:   corev1.TaintEffectNoSchedule,
								}).
								Obj()).Obj()
						behavioral.MustCreate(ctx, k8sClient, primaryWl1)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, primaryWl1)
						createPodsForWorkload(primaryWl1, ns.Name, false, true)
					})

					ginkgo.By("creating the second tas-flavor-a workload pinned to x1", func() {
						primaryWl2 = utiltestingapi.MakeWorkload("primary-wl2", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("one", 1).
								NodeSelector(map[string]string{corev1.LabelHostname: "x1"}).
								PreferredTopologyRequest(corev1.LabelHostname).
								Request(corev1.ResourceCPU, "200m").
								Request(corev1.ResourceMemory, "200Mi").
								Toleration(corev1.Toleration{
									Key:      "node-group",
									Operator: corev1.TolerationOpEqual,
									Value:    "tas",
									Effect:   corev1.TaintEffectNoSchedule,
								}).
								Toleration(corev1.Toleration{
									Key:      "tas-class",
									Operator: corev1.TolerationOpEqual,
									Value:    "a",
									Effect:   corev1.TaintEffectNoSchedule,
								}).
								Obj()).Obj()
						behavioral.MustCreate(ctx, k8sClient, primaryWl2)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, primaryWl2)
						createPodsForWorkload(primaryWl2, ns.Name, false, true)
					})

					ginkgo.By("verifying both primary workloads consumed tas-flavor-a and share node x1", func() {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(primaryWl1), primaryWl1)).To(gomega.Succeed())
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(primaryWl2), primaryWl2)).To(gomega.Succeed())
						for _, wl := range []*kueue.Workload{primaryWl1, primaryWl2} {
							gomega.Expect(wl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(
								gomega.Equal(kueue.ResourceFlavorReference(tasFlavorA.Name)))
							gomega.Expect(wl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceMemory]).To(
								gomega.Equal(kueue.ResourceFlavorReference(tasFlavorA.Name)))
							ta := utiltas.InternalFrom(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment)
							gomega.Expect(ta.Domains).To(gomega.HaveLen(1))
							gomega.Expect(ta.Domains[0].Values).To(gomega.Equal([]string{"x1"}))
						}
					})

					ginkgo.By("creating the pending workload that tolerates both taints", func() {
						pendingWl = utiltestingapi.MakeWorkload("pending-wl", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("one", 1).
								PreferredTopologyRequest(corev1.LabelHostname).
								Request(corev1.ResourceCPU, "100m").
								Request(corev1.ResourceMemory, "100Mi").
								Toleration(corev1.Toleration{
									Key:      "node-group",
									Operator: corev1.TolerationOpEqual,
									Value:    "tas",
									Effect:   corev1.TaintEffectNoSchedule,
								}).
								Toleration(corev1.Toleration{
									Key:      "tas-class",
									Operator: corev1.TolerationOpEqual,
									Value:    "b",
									Effect:   corev1.TaintEffectNoSchedule,
								}).
								Obj()).Obj()
						behavioral.MustCreate(ctx, k8sClient, pendingWl)
					})

					ginkgo.By("verifying the pending workload is admitted to tas-flavor-b on the free node x2", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pendingWl)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pendingWl), pendingWl)).To(gomega.Succeed())
						gomega.Expect(pendingWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(
							gomega.Equal(kueue.ResourceFlavorReference(tasFlavorB.Name)))
						gomega.Expect(pendingWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceMemory]).To(
							gomega.Equal(kueue.ResourceFlavorReference(tasFlavorB.Name)))
						gomega.Expect(pendingWl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{
										Count:  1,
										Values: []string{"x2"},
									},
								},
							}),
						))
					})
				})

				ginkgo.It("should admit a sibling-flavor workload on the freed node once the primary workload finishes", func() {
					var (
						primaryWl *kueue.Workload
						siblingWl *kueue.Workload
					)

					ginkgo.By("admitting a tas-flavor-a workload that fully consumes x1", func() {
						primaryWl = utiltestingapi.MakeWorkload("primary-wl", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("one", 1).
								NodeSelector(map[string]string{corev1.LabelHostname: "x1"}).
								RequiredTopologyRequest(corev1.LabelHostname).
								Request(corev1.ResourceCPU, "400m").
								Request(corev1.ResourceMemory, "400Mi").
								Toleration(corev1.Toleration{
									Key:      "node-group",
									Operator: corev1.TolerationOpEqual,
									Value:    "tas",
									Effect:   corev1.TaintEffectNoSchedule,
								}).
								Toleration(corev1.Toleration{
									Key:      "tas-class",
									Operator: corev1.TolerationOpEqual,
									Value:    "a",
									Effect:   corev1.TaintEffectNoSchedule,
								}).
								Obj()).Obj()
						behavioral.MustCreate(ctx, k8sClient, primaryWl)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, primaryWl)
						createPodsForWorkload(primaryWl, ns.Name, false, true)
					})

					ginkgo.By("creating a tas-flavor-b workload pinned to x1 that must stay pending while the sibling flavor occupies the node", func() {
						siblingWl = utiltestingapi.MakeWorkload("sibling-wl", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("one", 1).
								NodeSelector(map[string]string{corev1.LabelHostname: "x1"}).
								RequiredTopologyRequest(corev1.LabelHostname).
								Request(corev1.ResourceCPU, "100m").
								Request(corev1.ResourceMemory, "100Mi").
								Toleration(corev1.Toleration{
									Key:      "node-group",
									Operator: corev1.TolerationOpEqual,
									Value:    "tas",
									Effect:   corev1.TaintEffectNoSchedule,
								}).
								Toleration(corev1.Toleration{
									Key:      "tas-class",
									Operator: corev1.TolerationOpEqual,
									Value:    "b",
									Effect:   corev1.TaintEffectNoSchedule,
								}).
								Obj()).Obj()
						behavioral.MustCreate(ctx, k8sClient, siblingWl)
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, siblingWl)
					})

					ginkgo.By("verifying the sibling workload stays pending while the primary workload still holds x1", func() {
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(siblingWl), siblingWl)).To(gomega.Succeed())
							g.Expect(workload.IsAdmitted(siblingWl)).To(gomega.BeFalse())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.By("finishing the tas-flavor-a workload to release x1 in the shared TAS usage", func() {
						integration.FinishWorkloads(ctx, k8sClient, primaryWl)
					})

					ginkgo.By("verifying the sibling tas-flavor-b workload is admitted on the freed node x1", func() {
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, siblingWl)
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(siblingWl), siblingWl)).To(gomega.Succeed())
						gomega.Expect(siblingWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU]).To(
							gomega.Equal(kueue.ResourceFlavorReference(tasFlavorB.Name)))
						gomega.Expect(siblingWl.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceMemory]).To(
							gomega.Equal(kueue.ResourceFlavorReference(tasFlavorB.Name)))
						gomega.Expect(siblingWl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
							utiltas.V1Beta2From(&utiltas.TopologyAssignment{
								Levels: []string{corev1.LabelHostname},
								Domains: []utiltas.TopologyDomainAssignment{
									{
										Count:  1,
										Values: []string{"x1"},
									},
								},
							}),
						))
					})
				})
			})
		})

		ginkgo.When("Multi-podset workload releases topology when one podset finishes", func() {
			var (
				tasFlavor    *kueue.ResourceFlavor
				topology     *kueue.Topology
				localQueue   *kueue.LocalQueue
				clusterQueue *kueue.ClusterQueue
				nodes        []corev1.Node
			)

			ginkgo.BeforeEach(func() {
				nodes = []corev1.Node{
					*testingnode.MakeNode("node-a").
						Label("node-group", "tas").
						Label(corev1.LabelHostname, "node-a").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
							corev1.ResourcePods:   resource.MustParse("10"),
						}).
						Ready().
						Obj(),
					*testingnode.MakeNode("node-b").
						Label("node-group", "tas").
						Label(corev1.LabelHostname, "node-b").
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
					NodeLabel("node-group", "tas").
					TopologyName("default").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavor)

				clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
							Resource(corev1.ResourceCPU, "3").
							Resource(corev1.ResourceMemory, "3Gi").
							Obj(),
					).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, clusterQueue)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

				localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, localQueue)
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				for _, node := range nodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
				}
			})

			ginkgo.It("should admit the pending workload after one podset of the admitted workload finishes and releases its topology domain", func() {
				var (
					admittedWl *kueue.Workload
					pendingWl  *kueue.Workload
					freedNode  string
				)

				ginkgo.By("creating and admitting a workload with two podsets occupying all topology domains", func() {
					admittedWl = utiltestingapi.MakeWorkload("admitted-wl", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(
							*utiltestingapi.MakePodSet("driver", 1).
								RequiredTopologyRequest(corev1.LabelHostname).
								Request(corev1.ResourceCPU, "1").
								Request(corev1.ResourceMemory, "1Gi").
								Obj(),
							*utiltestingapi.MakePodSet("workers", 1).
								RequiredTopologyRequest(corev1.LabelHostname).
								Request(corev1.ResourceCPU, "1").
								Request(corev1.ResourceMemory, "1Gi").
								Obj(),
						).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, admittedWl)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, admittedWl)
				})

				ginkgo.By("determining which topology domain was assigned to the workers podset", func() {
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(admittedWl), admittedWl)).To(gomega.Succeed())
					workersTA := topologyAssignmentByName(gomega.Default, admittedWl, "workers")
					gomega.Expect(workersTA.Domains).To(gomega.HaveLen(1))
					freedNode = workersTA.Domains[0].Values[0]
				})

				ginkgo.By("creating a second workload that has available quota but cannot fit in topology", func() {
					pendingWl = utiltestingapi.MakeWorkload("pending-wl", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(
							*utiltestingapi.MakePodSet("main", 1).
								RequiredTopologyRequest(corev1.LabelHostname).
								Request(corev1.ResourceCPU, "1").
								Request(corev1.ResourceMemory, "1Gi").
								Obj(),
						).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, pendingWl)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, pendingWl)
				})

				ginkgo.By("verifying the second workload stays pending while the first workload holds all topology domains", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pendingWl), pendingWl)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(pendingWl)).To(gomega.BeFalse())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.By("reclaiming the workers podset of the admitted workload to release its topology domain", func() {
					integration.UpdateReclaimablePods(ctx, k8sClient, admittedWl, []kueue.ReclaimablePod{{Name: "workers", Count: 1}})
				})

				ginkgo.By("the admitted workload continues to be admitted", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(admittedWl), admittedWl)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(admittedWl)).To(gomega.BeTrue())
					}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})

				ginkgo.By("verifying the pending workload is now admitted on the released topology domain", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pendingWl)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pendingWl), pendingWl)).To(gomega.Succeed())
					pendingTA := topologyAssignmentByName(gomega.Default, pendingWl, "main")
					gomega.Expect(pendingTA.Domains).To(gomega.HaveLen(1))
					gomega.Expect(pendingTA.Domains[0].Values[0]).To(gomega.Equal(freedNode))
				})
			})
		})

		// The purpose of this test is to demonstrate a TAS use case
		// for just the host scope of fragmentation
		ginkgo.When("Testing node resource fragmentation", func() {
			var (
				nodes []corev1.Node
			)

			ginkgo.BeforeEach(func() {
				// 1. Create 8 fake nodes with 8 GPUs each. (8 nodes * 8 GPU = 64 GPUs)
				// 2. Per node, schedule a workload that uses 7 of the 8 GPUs. (7 x 8 = 56 GPU allocated)
				// This means:
				// There are 8 total GPUs unallocated, however each GPU is on a different node.
				nodes = make([]corev1.Node, 8)
				for i := range 8 {
					nodes[i] = *testingnode.MakeNode(fmt.Sprintf("fake-gpu-node-%d", i+1)).
						Label("nodepool", "gpu-nodes").
						Label(corev1.LabelHostname, fmt.Sprintf("fake-gpu-node-%d", i+1)).
						StatusAllocatable(corev1.ResourceList{
							"nvidia.com/gpu":    resource.MustParse("8"), // 8 GPUs per node
							corev1.ResourcePods: resource.MustParse("10"),
						}).
						StatusConditions(corev1.NodeCondition{
							Type:               corev1.NodeReady,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
							Reason:             "KubeletReady",
							Message:            "kubelet is posting ready status",
						}).
						Obj()
				}

				ginkgo.By("Creating nodes first", func() {
					integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

					// Verify all nodes are properly recognized by TAS system
					gomega.Eventually(func(g gomega.Gomega) {
						var nodeList corev1.NodeList
						g.Expect(k8sClient.List(ctx, &nodeList)).To(gomega.Succeed())
						g.Expect(nodeList.Items).To(gomega.HaveLen(8))
						for _, node := range nodeList.Items {
							g.Expect(utiltas.IsNodeStatusConditionTrue(node.Status.Conditions, corev1.NodeReady)).To(gomega.BeTrue())
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.AfterEach(func() {
				for i := range nodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
				}
			})

			ginkgo.Context("Without Topology Aware Scheduling", func() {
				var (
					nonTasFlavor       *kueue.ResourceFlavor
					nonTasClusterQueue *kueue.ClusterQueue
					nonTasLocalQueue   *kueue.LocalQueue
				)

				ginkgo.BeforeEach(func() {
					// Create a ResourceFlavor without topology
					nonTasFlavor = utiltestingapi.MakeResourceFlavor("non-tas-gpu-flavor").
						NodeLabel("nodepool", "gpu-nodes").
						// No TopologyName - this simulates non-TAS behavior
						Obj()
					behavioral.MustCreate(ctx, k8sClient, nonTasFlavor)

					nonTasClusterQueue = utiltestingapi.MakeClusterQueue("non-tas-gpu-cluster-queue").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas("non-tas-gpu-flavor").
								Resource("nvidia.com/gpu", "64"). // Total 64 GPUs available (8 nodes × 8 GPUs)
								Obj(),
						).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, nonTasClusterQueue)
					behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, nonTasClusterQueue)

					nonTasLocalQueue = utiltestingapi.MakeLocalQueue("non-tas-gpu-queue", ns.Name).
						ClusterQueue("non-tas-gpu-cluster-queue").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, nonTasLocalQueue)

					// Create existing workloads that consume 7 GPUs on each node
					// This simulates the scenario where only 1 GPU is available per node
					for i := range 8 {
						existingWl := utiltestingapi.MakeWorkload(fmt.Sprintf("existing-workload-%d", i+1), ns.Name).
							Queue(kueue.LocalQueueName(nonTasLocalQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								Request("nvidia.com/gpu", "7"). // Single pod needs 7 GPUs
								NodeSelector(map[string]string{
									"nodepool":           "gpu-nodes",
									corev1.LabelHostname: fmt.Sprintf("fake-gpu-node-%d", i+1),
								}).
								Obj()).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, existingWl)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, existingWl)
					}
				})

				ginkgo.AfterEach(func() {
					gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nonTasClusterQueue, true)
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nonTasFlavor, true)
				})

				ginkgo.It("Should demonstrate fragmentation issue", framework.SlowSpec, func() {
					// Create a 1 pod workload that needs 8 GPUs on a single node
					// This should cause fragmentation because:
					// - Kueue sees 8 GPUs available total (1 GPU per node across 8 nodes)
					// - But a single pod requiring 8 GPUs cannot fit on any single node
					wl := utiltestingapi.MakeWorkload("fragmented-workload", ns.Name).
						Queue(kueue.LocalQueueName(nonTasLocalQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 1).
							Request("nvidia.com/gpu", "8"). // Single pod needs 8 GPUs
							NodeSelector(map[string]string{"nodepool": "gpu-nodes"}).
							Obj()).
						Obj()

					ginkgo.By("Creating the workload that requires all 8 GPUs", func() {
						behavioral.MustCreate(ctx, k8sClient, wl)
					})

					ginkgo.By("Verifying the workload gets admitted (Kueue thinks it can schedule)", func() {
						// Without TAS, Kueue should admit this because it sees 8 GPUs are available
						// irrespective of quota topology
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						// We expect 9 total workloads: 8 existing (7 GPUs each) + 1 new (8 GPUs)
						// Total: 8×7 + 1×8 = 64 GPUs, which fits in the 64 GPU quota
						behavioral.ExpectReservingActiveWorkloadsMetric(nonTasClusterQueue, 9)
					})

					ginkgo.By("Verifying admission shows resource assignment", func() {
						gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						gomega.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
						gomega.Expect(wl.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
						gomega.Expect(wl.Status.Admission.PodSetAssignments[0].Flavors).Should(gomega.Equal(
							map[corev1.ResourceName]kueue.ResourceFlavorReference{
								"nvidia.com/gpu": "non-tas-gpu-flavor",
							},
						))
						// Without TAS, there should be no TopologyAssignment
						gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeNil())
					})

					ginkgo.By("Demonstrating the problem: workload is admitted but cannot actually be scheduled", func() {
						// This test demonstrates the core issue:
						// 1. Kueue sees 8 GPUs available total (1 per node across 8 nodes) and admits the 1 pod workload
						// 2. But the single pod needs 8 GPUs in 1 node, and no single node has 8 available GPUs
						// 3. Each node only has 1 GPU available (the other 7 are busy with existing workloads)
						// 4. This leads to the pod being unschedulable, and will eventually reach scheduling timeout in
						//    a real world scenario

						// The workload is admitted, showing Kueue thinks it can be scheduled
						gomega.Expect(workload.HasQuotaReservation(wl)).Should(gomega.BeTrue())
					})
				})
			})

			ginkgo.Context("With Topology-Aware Scheduling", func() {
				var (
					tasFlavor    *kueue.ResourceFlavor
					topology     *kueue.Topology
					localQueue   *kueue.LocalQueue
					clusterQueue *kueue.ClusterQueue
				)
				ginkgo.Context("Single pod fitting into single node scenario", func() {
					ginkgo.BeforeEach(func() {
						ginkgo.By("Creating TAS topology", func() {
							topology = utiltestingapi.MakeDefaultOneLevelTopology("node")
							behavioral.MustCreate(ctx, k8sClient, topology)
						})

						ginkgo.By("Creating TAS ResourceFlavor", func() {
							tasFlavor = utiltestingapi.MakeResourceFlavor("gpu-flavor").
								NodeLabel("nodepool", "gpu-nodes").
								TopologyName("node").
								Obj()
							behavioral.MustCreate(ctx, k8sClient, tasFlavor)
						})

						ginkgo.By("Creating ClusterQueue and LocalQueue", func() {
							clusterQueue = utiltestingapi.MakeClusterQueue("gpu-cluster-queue").
								ResourceGroup(
									*utiltestingapi.MakeFlavorQuotas("gpu-flavor").
										Resource("nvidia.com/gpu", "64"). // Total 64 GPUs available (8 nodes × 8 GPUs)
										Obj(),
								).
								Obj()
							behavioral.MustCreate(ctx, k8sClient, clusterQueue)
							behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

							localQueue = utiltestingapi.MakeLocalQueue("gpu-queue", ns.Name).
								ClusterQueue("gpu-cluster-queue").
								Obj()
							behavioral.MustCreate(ctx, k8sClient, localQueue)
						})

						// Verify all nodes are properly recognized by TAS system
						gomega.Eventually(func(g gomega.Gomega) {
							var nodeList corev1.NodeList
							g.Expect(k8sClient.List(ctx, &nodeList)).To(gomega.Succeed())
							g.Expect(nodeList.Items).To(gomega.HaveLen(8))
							for _, node := range nodeList.Items {
								g.Expect(utiltas.IsNodeStatusConditionTrue(node.Status.Conditions, corev1.NodeReady)).To(gomega.BeTrue())
							}
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						// Create existing workloads that consume 7 GPUs on each node
						// This simulates the scenario where only 1 GPU is available per node
						for i := range 8 {
							existingWl := utiltestingapi.MakeWorkload(fmt.Sprintf("existing-tas-workload-%d", i+1), ns.Name).
								Queue(kueue.LocalQueueName(localQueue.Name)).
								PodSets(*utiltestingapi.MakePodSet("worker", 1).
									Request("nvidia.com/gpu", "7").                // Single pod needs 7 GPUs
									RequiredTopologyRequest(corev1.LabelHostname). // Require hostname topology
									Obj()).
								Obj()
							behavioral.MustCreate(ctx, k8sClient, existingWl)
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, existingWl)
						}
					})

					ginkgo.AfterEach(func() {
						gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					})

					ginkgo.It("Should prevent unschedulable admission by rejecting 8-GPU workload that requires 8-GPUs on single node", framework.SlowSpec, func() {
						// Create a workload that needs 8 GPUs on a single pod
						// With TAS, this should be rejected because no single node has 8 available GPUs
						wl := utiltestingapi.MakeWorkload("tas-workload", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								Request("nvidia.com/gpu", "8"). // Single pod needs 8 GPUs
								NodeSelector(map[string]string{"nodepool": "gpu-nodes"}).
								RequiredTopologyRequest(corev1.LabelHostname). // Require pod on single hostname
								Obj()).
							Obj()

						ginkgo.By("Creating the workload with TAS hostname requirement", func() {
							behavioral.MustCreate(ctx, k8sClient, wl)
						})

						ginkgo.By("Verifying the workload is not admitted due to topology constraints", func() {
							// With TAS, Kueue should not admit this because no single node has 8 GPUs
							behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
							behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
						})

						ginkgo.By("Verifying workload remains pending (preventing unscheduable admission thus preventing resource waste)", func() {
							// The workload should remain pending
							gomega.Consistently(func(g gomega.Gomega) {
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
								g.Expect(workload.HasQuotaReservation(wl)).Should(gomega.BeFalse())
							}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
						})
					})

					ginkgo.It("Should allow workload that fits within topology constraints", framework.SlowSpec, func() {
						// Create a workload that needs only 1 GPU (fits on any single node)
						wl := utiltestingapi.MakeWorkload("tas-fitting-workload", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							PodSets(*utiltestingapi.MakePodSet("worker", 1).
								Request("nvidia.com/gpu", "1").
								NodeSelector(map[string]string{"nodepool": "gpu-nodes"}).
								RequiredTopologyRequest(corev1.LabelHostname). // Require pod on single hostname
								Obj()).
							Obj()

						ginkgo.By("Creating the workload with TAS hostname requirement that fits", func() {
							behavioral.MustCreate(ctx, k8sClient, wl)
						})

						ginkgo.By("Verifying the workload IS admitted and runs successfully", func() {
							// This should work because 1 GPU fits on any single node
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
							behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 9) // 8 original workloads, 9th 1 GPU workload here
						})

						ginkgo.By("Verifying admission contains topology assignment", func() {
							gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							gomega.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
							gomega.Expect(wl.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
							gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).ShouldNot(gomega.BeNil())
							gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment.Levels).Should(gomega.Equal([]string{corev1.LabelHostname}))
							gomega.Expect(slices.Collect(utiltas.PodCounts(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment))).To(gomega.Equal([]int32{1}))
						})
					})
				})

				ginkgo.Context("Preemption with fragmentation scenario", func() {
					var (
						nodes             []corev1.Node
						topology          *kueue.Topology
						tasFlavor         *kueue.ResourceFlavor
						localQueue        *kueue.LocalQueue
						clusterQueue      *kueue.ClusterQueue
						highPriorityClass *kueue.WorkloadPriorityClass
						lowPriorityClass  *kueue.WorkloadPriorityClass
						allWorkloads      []*kueue.Workload
					)

					ginkgo.BeforeEach(func() {
						ginkgo.By("Creating 4 GPU nodes with 8 GPUs each")
						nodes = make([]corev1.Node, 4)
						for i := range 4 {
							nodes[i] = *testingnode.MakeNode(fmt.Sprintf("preempt-gpu-node-%d", i+1)).
								Label("nodepool", "preemption-gpu-nodes").
								Label(corev1.LabelHostname, fmt.Sprintf("preempt-gpu-node-%d", i+1)).
								StatusAllocatable(corev1.ResourceList{
									"nvidia.com/gpu":    resource.MustParse("8"),
									corev1.ResourcePods: resource.MustParse("20"),
								}).
								StatusConditions(corev1.NodeCondition{
									Type:               corev1.NodeReady,
									Status:             corev1.ConditionTrue,
									LastTransitionTime: metav1.NewTime(time.Now()),
									Reason:             "KubeletReady",
									Message:            "kubelet is posting ready status",
								}).
								Obj()
						}
						integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

						gomega.Eventually(func(g gomega.Gomega) {
							var nodeList corev1.NodeList
							g.Expect(k8sClient.List(ctx, &nodeList, client.MatchingLabels{
								"nodepool": "preemption-gpu-nodes",
							})).To(gomega.Succeed())
							g.Expect(nodeList.Items).To(gomega.HaveLen(4))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						ginkgo.By("Creating TAS topology")
						topology = utiltestingapi.MakeDefaultOneLevelTopology("preemption-topology")
						behavioral.MustCreate(ctx, k8sClient, topology)

						ginkgo.By("Creating TAS ResourceFlavor")
						tasFlavor = utiltestingapi.MakeResourceFlavor("preemption-gpu-flavor").
							NodeLabel("nodepool", "preemption-gpu-nodes").
							TopologyName("preemption-topology").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, tasFlavor)

						ginkgo.By("Creating WorkloadPriorityClasses")
						highPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("high-priority").
							PriorityValue(100).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, highPriorityClass)

						lowPriorityClass = utiltestingapi.MakeWorkloadPriorityClass("low-priority").
							PriorityValue(10).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, lowPriorityClass)

						ginkgo.By("Creating ClusterQueue with preemption enabled")
						clusterQueue = utiltestingapi.MakeClusterQueue("preemption-gpu-cq").
							ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("preemption-gpu-flavor").
									Resource("nvidia.com/gpu", "32").
									Obj(),
							).
							Preemption(kueue.ClusterQueuePreemption{
								WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
							}).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, clusterQueue)
						behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

						ginkgo.By("Creating LocalQueue")
						localQueue = utiltestingapi.MakeLocalQueue("preemption-gpu-queue", ns.Name).
							ClusterQueue("preemption-gpu-cq").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, localQueue)

						ginkgo.By("Creating 24 high-priority workloads (6 per node)")
						highPriorityWorkloads := make([]*kueue.Workload, 24)
						for i := range 24 {
							nodeIndex := i / 6 // Distribute: 6 workloads per node
							nodeName := fmt.Sprintf("preempt-gpu-node-%d", nodeIndex+1)
							wl := utiltestingapi.MakeWorkload(fmt.Sprintf("high-priority-wl-%d", i+1), ns.Name).
								Queue(kueue.LocalQueueName(localQueue.Name)).
								WorkloadPriorityClassRef("high-priority").
								Priority(100).
								PodSets(*utiltestingapi.MakePodSet("worker", 1).
									Request("nvidia.com/gpu", "1").
									NodeSelector(map[string]string{
										"nodepool":           "preemption-gpu-nodes",
										corev1.LabelHostname: nodeName,
									}).
									RequiredTopologyRequest(corev1.LabelHostname).
									Obj()).
								Obj()
							behavioral.MustCreate(ctx, k8sClient, wl)
							highPriorityWorkloads[i] = wl
						}

						ginkgo.By("Creating 8 low-priority workloads (2 per node)")
						lowPriorityWorkloads := make([]*kueue.Workload, 8)
						for i := range 8 {
							nodeIndex := i / 2 // Distribute: 2 workloads per node
							nodeName := fmt.Sprintf("preempt-gpu-node-%d", nodeIndex+1)
							wl := utiltestingapi.MakeWorkload(fmt.Sprintf("low-priority-wl-%d", i+1), ns.Name).
								Queue(kueue.LocalQueueName(localQueue.Name)).
								WorkloadPriorityClassRef("low-priority").
								Priority(10).
								PodSets(*utiltestingapi.MakePodSet("worker", 1).
									Request("nvidia.com/gpu", "1").
									NodeSelector(map[string]string{
										"nodepool":           "preemption-gpu-nodes",
										corev1.LabelHostname: nodeName,
									}).
									RequiredTopologyRequest(corev1.LabelHostname).
									Obj()).
								Obj()
							behavioral.MustCreate(ctx, k8sClient, wl)
							lowPriorityWorkloads[i] = wl
						}

						ginkgo.By("Waiting for all workloads to be admitted")
						allWorkloads = make([]*kueue.Workload, 0, 32)
						allWorkloads = append(allWorkloads, highPriorityWorkloads...)
						allWorkloads = append(allWorkloads, lowPriorityWorkloads...)
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, allWorkloads...)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 32)
					})

					ginkgo.AfterEach(func() {
						gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, highPriorityClass, true)
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lowPriorityClass, true)
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
						for i := range nodes {
							behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
						}
					})

					ginkgo.It("Should reject workload with required topology after preemption causes fragmentation", framework.SlowSpec, func() {
						// Test scenario:
						// - 4 nodes with 8 GPUs each
						// - 24 high-priority 1-GPU workloads (6 per node)
						// - 8 low-priority 1-GPU workloads (2 per node)
						// - New high-priority workload with 8 pods × 1 GPU each (required topology)
						//
						// Expected behavior:
						// Even after preempting 8 low-priority workloads, the freed GPUs would be
						// fragmented (2 per node across 4 nodes). Since the workload requires all
						// 8 pods on a single node, and no single node can accommodate 8 pods,
						// TAS should reject it without preemption.

						wl := utiltestingapi.MakeWorkload("high-priority-required-wl", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							WorkloadPriorityClassRef("high-priority").
							Priority(100).
							PodSets(*utiltestingapi.MakePodSet("worker", 8).
								Request("nvidia.com/gpu", "1").
								NodeSelector(map[string]string{"nodepool": "preemption-gpu-nodes"}).
								RequiredTopologyRequest(corev1.LabelHostname).
								Obj()).
							Obj()

						ginkgo.By("Creating the high-priority workload with required topology")
						behavioral.MustCreate(ctx, k8sClient, wl)

						ginkgo.By("Verifying the workload is not admitted due to topology constraints")
						// The workload should remain pending because TAS recognizes that
						// even after preemption, resources would be fragmented
						behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
						behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)

						ginkgo.By("Verifying workload stays pending (no quota reservation)")
						updatedWl := &kueue.Workload{}
						gomega.Consistently(func(g gomega.Gomega) {
							g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), updatedWl)).To(gomega.Succeed())
							g.Expect(workload.HasQuotaReservation(updatedWl)).To(gomega.BeFalse())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

						ginkgo.By("Verifying no low-priority workloads were evicted")
						// Since the high-priority workload cannot be admitted even with preemption,
						// no workloads should be evicted
						gomega.Consistently(func(g gomega.Gomega) {
							evictedWorkloads := behavioral.FilterEvictedWorkloads(ctx, k8sClient, allWorkloads...)
							g.Expect(evictedWorkloads).To(gomega.BeEmpty())
						}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
					})

					ginkgo.It("Should admit workload with preferred topology after preemption", func() {
						// Test scenario:
						// - Same setup: 4 nodes with 8 GPUs each
						// - 24 high-priority 1-GPU workloads (6 per node)
						// - 8 low-priority 1-GPU workloads (2 per node)
						// - New high-priority workload with 8 pods × 1 GPU each (preferred topology)
						//
						// Expected behavior:
						// With preferred topology, TAS allows the 8 pods to be distributed across
						// multiple nodes. It should preempt the 8 low-priority workloads (2 per node)
						// and successfully admit the workload with 2 pods per node across 4 nodes.

						wl := utiltestingapi.MakeWorkload("high-priority-preferred-wl", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							WorkloadPriorityClassRef("high-priority").
							Priority(100).
							PodSets(*utiltestingapi.MakePodSet("worker", 8).
								Request("nvidia.com/gpu", "1").
								NodeSelector(map[string]string{"nodepool": "preemption-gpu-nodes"}).
								PreferredTopologyRequest(corev1.LabelHostname).
								Obj()).
							Obj()

						ginkgo.By("Creating the high-priority workload with preferred topology")
						behavioral.MustCreate(ctx, k8sClient, wl)

						ginkgo.By("Verifying low-priority workloads are evicted")
						// With preferred topology, TAS should preempt low-priority workloads
						// to distribute the 8 pods across nodes
						var evictedWorkloads []*kueue.Workload
						gomega.Eventually(func(g gomega.Gomega) {
							evictedWorkloads = behavioral.FilterEvictedWorkloads(ctx, k8sClient, allWorkloads...)
							g.Expect(evictedWorkloads).To(gomega.HaveLen(8))
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						ginkgo.By("Finishing eviction for preempted workloads")
						behavioral.FinishEvictionForWorkloads(ctx, k8sClient, evictedWorkloads...)

						ginkgo.By("Verifying the workload is admitted")
						// The workload should be admitted and distributed across multiple nodes
						behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
						behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 25) // 24 high-priority + 1 new workload
					})
				})

				ginkgo.Context("Multiple pods in 1 workload TAS scenario", func() {
					var (
						tasFlavor    *kueue.ResourceFlavor
						topology     *kueue.Topology
						localQueue   *kueue.LocalQueue
						clusterQueue *kueue.ClusterQueue
					)

					ginkgo.BeforeEach(func() {
						// Create TAS topology
						topology = utiltestingapi.MakeDefaultOneLevelTopology("gpu-topology")
						behavioral.MustCreate(ctx, k8sClient, topology)

						// Create TAS ResourceFlavor
						tasFlavor = utiltestingapi.MakeResourceFlavor("gpu-tas-flavor").
							NodeLabel("nodepool", "gpu-nodes").
							TopologyName("gpu-topology").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, tasFlavor)

						// Create ClusterQueue and LocalQueue
						clusterQueue = utiltestingapi.MakeClusterQueue("gpu-tas-cluster-queue").
							ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("gpu-tas-flavor").
									Resource("nvidia.com/gpu", "64"). // Total 64 GPUs available (8 nodes × 8 GPUs)
									Obj(),
							).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, clusterQueue)
						behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

						localQueue = utiltestingapi.MakeLocalQueue("gpu-tas-queue", ns.Name).
							ClusterQueue("gpu-tas-cluster-queue").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, localQueue)

						// Verify all nodes are properly recognized by TAS system
						gomega.Eventually(func(g gomega.Gomega) {
							var nodeList corev1.NodeList
							g.Expect(k8sClient.List(ctx, &nodeList)).To(gomega.Succeed())
							g.Expect(nodeList.Items).To(gomega.HaveLen(8))
							for _, node := range nodeList.Items {
								g.Expect(utiltas.IsNodeStatusConditionTrue(node.Status.Conditions, corev1.NodeReady)).To(gomega.BeTrue())
							}
						}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

						// Create 7 workloads that consume 7 GPUs each on different nodes
						// Here, 7 nodes have 1 GPU available each, and 1 node has 8 GPUs available
						for i := range 7 {
							existingWl := utiltestingapi.MakeWorkload(fmt.Sprintf("existing-7gpu-workload-%d", i+1), ns.Name).
								Queue(kueue.LocalQueueName(localQueue.Name)).
								PodSets(*utiltestingapi.MakePodSet("worker", 1).
									Request("nvidia.com/gpu", "7").                // Single pod needs 7 GPUs
									RequiredTopologyRequest(corev1.LabelHostname). // Require hostname topology
									Obj()).
								Obj()
							behavioral.MustCreate(ctx, k8sClient, existingWl)
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, existingWl)
						}
					})

					ginkgo.AfterEach(func() {
						gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
						behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
					})

					ginkgo.It("Should handle workload with 8-GPU pod and 7-GPU pod requirements", func() {
						// Create a workload with two pods: one needing 8 GPUs and another needing 7 GPUs
						// With TAS, this should be rejected because:
						// - The 8-GPU pod can fit on the one remaining node with 8 GPUs available
						// - But the 7-GPU pod cannot fit on any single node (7 nodes have only 1 GPU available each)
						wl := utiltestingapi.MakeWorkload("mixed-gpu-workload", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							Obj()

						// First pod set: 1 pod needing 8 GPUs
						ps1 := *utiltestingapi.MakePodSet("gpu8-worker", 1).
							Request("nvidia.com/gpu", "8"). // Single pod needs 8 GPUs
							NodeSelector(map[string]string{"nodepool": "gpu-nodes"}).
							RequiredTopologyRequest(corev1.LabelHostname). // Require pod on single hostname
							Obj()

						// Second pod set: 1 pod needing 7 GPUs
						ps2 := *utiltestingapi.MakePodSet("gpu7-worker", 1).
							Request("nvidia.com/gpu", "7"). // Single pod needs 7 GPUs
							NodeSelector(map[string]string{"nodepool": "gpu-nodes"}).
							RequiredTopologyRequest(corev1.LabelHostname). // Require pod on single hostname
							Obj()

						wl.Spec.PodSets = []kueue.PodSet{ps1, ps2}

						ginkgo.By("Creating the workload with mixed GPU requirements", func() {
							behavioral.MustCreate(ctx, k8sClient, wl)
						})

						ginkgo.By("Verifying the workload is not admitted due to topology constraints", func() {
							// With TAS, Kueue should not admit this because:
							// - The 8-GPU pod can fit on the one remaining node with 8 GPUs available
							// - But the 7-GPU pod cannot fit on any single node (7 nodes have only 1 GPU available each)
							// - TAS prevents admission when not all pods can be scheduled
							behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
							behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
						})

						ginkgo.By("Verifying workload remains pending (preventing unschedulable admission)", func() {
							// The workload should remain pending, demonstrating TAS prevents
							// admission of workloads that cannot actually be scheduled
							gomega.Eventually(func(g gomega.Gomega) {
								g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
								g.Expect(workload.HasQuotaReservation(wl)).Should(gomega.BeFalse())
							}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
						})
					})
					ginkgo.It("Should admit workload with 8-GPU pod and 1-GPU pod requirements", framework.SlowSpec, func() {
						// Create a workload with two pods: one needing 8 GPUs and another needing 1 GPU
						// With TAS, this should be admitted because:
						// - The 8-GPU pod can fit on the one remaining node with 8 GPUs available
						// - The 1-GPU pod can fit on any of the 7 nodes with 1 GPU available each
						// - TAS allows admission when all pods can be scheduled
						wl := utiltestingapi.MakeWorkload("admissible-mixed-gpu-workload", ns.Name).
							Queue(kueue.LocalQueueName(localQueue.Name)).
							Obj()

						// First pod set: 1 pod needing 8 GPUs
						ps1 := *utiltestingapi.MakePodSet("gpu8-worker", 1).
							Request("nvidia.com/gpu", "8"). // Single pod needs 8 GPUs
							NodeSelector(map[string]string{"nodepool": "gpu-nodes"}).
							RequiredTopologyRequest(corev1.LabelHostname). // Require pod on single hostname
							Obj()

						// Second pod set: 1 pod needing 1 GPU
						ps2 := *utiltestingapi.MakePodSet("gpu1-worker", 1).
							Request("nvidia.com/gpu", "1"). // Single pod needs 1 GPU
							NodeSelector(map[string]string{"nodepool": "gpu-nodes"}).
							RequiredTopologyRequest(corev1.LabelHostname). // Require pod on single hostname
							Obj()

						wl.Spec.PodSets = []kueue.PodSet{ps1, ps2}

						ginkgo.By("Creating the workload with 8+1 GPU requirements", func() {
							behavioral.MustCreate(ctx, k8sClient, wl)
						})

						ginkgo.By("Verifying the workload is admitted due to schedulable topology constraints", func() {
							// With TAS, Kueue should admit this because:
							// - The 8-GPU pod can fit on the one remaining node with 8 GPUs available
							// - The 1-GPU pod can fit on any of the 7 nodes with 1 GPU available each
							// - TAS allows admission when all pods can be scheduled
							behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
							behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 8) // 7 existing + 1 new workload
						})

						ginkgo.By("Verifying admission contains correct topology assignments", func() {
							gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
							gomega.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
							gomega.Expect(wl.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(2))

							// First pod set (8 GPUs) should be assigned to a single node
							gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).ShouldNot(gomega.BeNil())
							gomega.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment.Levels).Should(gomega.Equal([]string{corev1.LabelHostname}))
							gomega.Expect(slices.Collect(utiltas.PodCounts(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment))).To(gomega.Equal([]int32{1}))

							// Second pod set (1 GPU) should be assigned to a single node
							gomega.Expect(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment).ShouldNot(gomega.BeNil())
							gomega.Expect(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment.Levels).Should(gomega.Equal([]string{corev1.LabelHostname}))
							gomega.Expect(slices.Collect(utiltas.PodCounts(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment))).To(gomega.Equal([]int32{1}))
						})

						ginkgo.By("Demonstrating TAS prevents resource waste by allowing schedulable workloads", func() {
							// This test demonstrates the benefit of TAS:
							// 1. TAS correctly identifies that both pods can be scheduled
							// 2. The 8-GPU pod goes to the node with 8 available GPUs
							// 3. The 1-GPU pod goes to one of the nodes with 1 available GPU
							// 4. This prevents resource waste by admitting workloads that can actually be scheduled
							gomega.Expect(workload.HasQuotaReservation(wl)).Should(gomega.BeTrue())
						})
					})
				})
			})
		})

		ginkgo.When("TAS with ElasticJobsViaWorkloadSlices", func() {
			var (
				tasFlavor    *kueue.ResourceFlavor
				topology     *kueue.Topology
				localQueue   *kueue.LocalQueue
				clusterQueue *kueue.ClusterQueue
				nodes        []corev1.Node
			)

			ginkgo.BeforeEach(func() {
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)

				// Create two blocks with two racks each to test topology placement
				nodes = []corev1.Node{
					*testingnode.MakeNode("b1-r1").
						Label("node-group", "tas").
						Label(utiltesting.DefaultBlockTopologyLevel, "b1").
						Label(utiltesting.DefaultRackTopologyLevel, "r1").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("8"),
							corev1.ResourceMemory: resource.MustParse("8Gi"),
							corev1.ResourcePods:   resource.MustParse("20"),
						}).
						Ready().
						Obj(),
					*testingnode.MakeNode("b1-r2").
						Label("node-group", "tas").
						Label(utiltesting.DefaultBlockTopologyLevel, "b1").
						Label(utiltesting.DefaultRackTopologyLevel, "r2").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("8"),
							corev1.ResourceMemory: resource.MustParse("8Gi"),
							corev1.ResourcePods:   resource.MustParse("20"),
						}).
						Ready().
						Obj(),
					*testingnode.MakeNode("b2-r1").
						Label("node-group", "tas").
						Label(utiltesting.DefaultBlockTopologyLevel, "b2").
						Label(utiltesting.DefaultRackTopologyLevel, "r1").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("8"),
							corev1.ResourceMemory: resource.MustParse("8Gi"),
							corev1.ResourcePods:   resource.MustParse("20"),
						}).
						Ready().
						Obj(),
				}
				integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

				topology = utiltestingapi.MakeDefaultTwoLevelTopology("default")
				behavioral.MustCreate(ctx, k8sClient, topology)

				tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
					NodeLabel("node-group", "tas").
					TopologyName("default").Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavor)

				clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "24").Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, clusterQueue)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

				localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, localQueue)
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				for _, node := range nodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
				}
			})

			ginkgo.It("should ungate late and recreated pods referencing a replaced slice", func() {
				ginkgo.By("admitting the original slice")
				original := utiltestingapi.MakeWorkload("original", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Annotation(constants.ElasticJobAnnotation, "true").
					PodSets(*utiltestingapi.MakePodSet("workers", 1).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).Obj()
				behavioral.MustCreate(ctx, k8sClient, original)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, original)

				newPod := func(name string) *corev1.Pod {
					return testingpod.MakePod(name, ns.Name).
						Annotation(kueue.WorkloadAnnotation, original.Name).
						Annotation(kueue.WorkloadSliceNameAnnotation, original.Name).
						Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
						Label(constants.PodSetLabel, "workers").
						Request(corev1.ResourceCPU, "1").TopologySchedulingGate().Obj()
				}
				expectUngated := func(pod *corev1.Pod) {
					ginkgo.GinkgoHelper()
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
						g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
						g.Expect(pod.Spec.NodeSelector).NotTo(gomega.BeEmpty())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				}

				ginkgo.By("ungating the first worker using the original admission")
				first := newPod("first")
				behavioral.MustCreate(ctx, k8sClient, first)
				expectUngated(first)

				ginkgo.By("admitting the replacement slice and finishing the original")
				replacement := utiltestingapi.MakeWorkload("replacement", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Annotation(constants.ElasticJobAnnotation, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(original))).
					Annotation(kueue.WorkloadSliceNameAnnotation, original.Name).
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).Obj()
				behavioral.MustCreate(ctx, k8sClient, replacement)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, replacement)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(original), original)).To(gomega.Succeed())
					g.Expect(apimeta.IsStatusConditionTrue(original.Status.Conditions, kueue.WorkloadFinished)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				ginkgo.By("creating a worker after the replacement has been admitted")
				second := newPod("second")
				behavioral.MustCreate(ctx, k8sClient, second)
				expectUngated(second)

				ginkgo.By("recreating the worker without another Workload admission event")
				gomega.Expect(k8sClient.Delete(ctx, second, client.GracePeriodSeconds(0))).To(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, second, false)
				recreated := newPod("recreated")
				behavioral.MustCreate(ctx, k8sClient, recreated)
				expectUngated(recreated)
			})

			ginkgo.It("does not double-count a bound Pod covered by a replacement slice", func() {
				selector := map[string]string{
					utiltesting.DefaultBlockTopologyLevel: "b1",
					utiltesting.DefaultRackTopologyLevel:  "r1",
				}
				makePodSet := func(count int) kueue.PodSet {
					return *utiltestingapi.MakePodSet("workers", count).
						Request(corev1.ResourceCPU, "1").NodeSelector(selector).UnconstrainedTopologyRequest().Obj()
				}
				original := utiltestingapi.MakeWorkload("original", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Annotation(constants.ElasticJobAnnotation, "true").
					PodSets(makePodSet(1)).Obj()
				behavioral.MustCreate(ctx, k8sClient, original)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, original)
				boundPod := testingpod.MakePod("old-bound-worker", ns.Name).
					NodeName("b1-r1").StatusPhase(corev1.PodRunning).
					TerminationGracePeriod(0).
					Annotation(kueue.WorkloadAnnotation, original.Name).
					Annotation(kueue.WorkloadSliceNameAnnotation, original.Name).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Request(corev1.ResourceCPU, "1").Obj()
				behavioral.MustCreate(ctx, k8sClient, boundPod)
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, boundPod)
				ginkgo.DeferCleanup(func() {
					_ = client.IgnoreNotFound(k8sClient.Delete(ctx, boundPod, client.GracePeriodSeconds(0)))
				})

				replacement := utiltestingapi.MakeWorkload("replacement", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					Annotation(constants.ElasticJobAnnotation, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(original))).
					Annotation(kueue.WorkloadSliceNameAnnotation, original.Name).
					PodSets(makePodSet(2)).Obj()
				behavioral.MustCreate(ctx, k8sClient, replacement)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, replacement)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(original), original)).To(gomega.Succeed())
					g.Expect(apimeta.IsStatusConditionTrue(original.Status.Conditions, kueue.WorkloadFinished)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(boundPod), boundPod)).To(gomega.Succeed())
				gomega.Expect(boundPod.Spec.NodeName).To(gomega.Equal("b1-r1"))

				other := utiltestingapi.MakeWorkload("other", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).
					PodSets(*utiltestingapi.MakePodSet("workers", 1).
						Request(corev1.ResourceCPU, "6").NodeSelector(selector).UnconstrainedTopologyRequest().Obj()).Obj()
				behavioral.MustCreate(ctx, k8sClient, other)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, other)
			})

			ginkgo.It("defers elastic growth until residual Pods release capacity without double-counting the predecessor", func() {
				selector := map[string]string{
					utiltesting.DefaultBlockTopologyLevel: "b1",
					utiltesting.DefaultRackTopologyLevel:  "r1",
				}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					clusterQueue.Spec.Preemption = &kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}
					g.Expect(k8sClient.Update(ctx, clusterQueue)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				residual := testingpod.MakePod("released-bound-pod", ns.Name).NodeName("b1-r1").
					TerminationGracePeriod(0).Request(corev1.ResourceCPU, "2").
					Annotation(kueue.WorkloadAnnotation, "released").
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").Obj()
				residual.Finalizers = []string{"test.kueue.x-k8s.io/hold"}
				behavioral.MustCreate(ctx, k8sClient, residual)
				integration.SetPodsPhase(ctx, k8sClient, corev1.PodRunning, residual)
				ginkgo.DeferCleanup(func() {
					if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(residual), residual); err == nil {
						residual.Finalizers = nil
						gomega.Expect(k8sClient.Update(ctx, residual)).To(gomega.Succeed())
						_ = client.IgnoreNotFound(k8sClient.Delete(ctx, residual, client.GracePeriodSeconds(0)))
					}
				})
				makePodSet := func(count int) kueue.PodSet {
					return *utiltestingapi.MakePodSet("workers", count).
						Request(corev1.ResourceCPU, "2").NodeSelector(selector).UnconstrainedTopologyRequest().Obj()
				}
				original := utiltestingapi.MakeWorkload("original", ns.Name).Priority(2).
					Queue(kueue.LocalQueueName(localQueue.Name)).Annotation(constants.ElasticJobAnnotation, "true").
					PodSets(makePodSet(2)).Obj()
				other := utiltestingapi.MakeWorkload("other", ns.Name).Priority(1).
					Queue(kueue.LocalQueueName(localQueue.Name)).PodSets(makePodSet(1)).Obj()
				behavioral.MustCreate(ctx, k8sClient, original)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, original)
				behavioral.MustCreate(ctx, k8sClient, other)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, other)
				gomega.Expect(k8sClient.Delete(ctx, residual, client.GracePeriodSeconds(0))).To(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(residual), residual)).To(gomega.Succeed())
					g.Expect(residual.DeletionTimestamp).NotTo(gomega.BeNil())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				replacement := utiltestingapi.MakeWorkload("replacement", ns.Name).Priority(3).
					Queue(kueue.LocalQueueName(localQueue.Name)).Annotation(constants.ElasticJobAnnotation, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(original))).
					Annotation(kueue.WorkloadSliceNameAnnotation, original.Name).PodSets(makePodSet(3)).Obj()
				behavioral.MustCreate(ctx, k8sClient, replacement)
				assertWaiting := func(g gomega.Gomega) {
					for _, wl := range []*kueue.Workload{original, other} {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
						g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue())
						g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
					}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), replacement)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(replacement)).To(gomega.BeFalse())
					condition := apimeta.FindStatusCondition(replacement.Status.Conditions, kueue.WorkloadQuotaReserved)
					g.Expect(condition).NotTo(gomega.BeNil())
					g.Expect(condition.Message).To(gomega.ContainSubstring("bound Pods from released TAS reservations"))
				}
				gomega.Eventually(assertWaiting, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				gomega.Consistently(assertWaiting, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(residual), residual)).To(gomega.Succeed())
					residual.Finalizers = nil
					g.Expect(k8sClient.Update(ctx, residual)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, residual, false)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, other, replacement)
			})

			ginkgo.It("should grow an elastic workload to exactly fill topology capacity", func() {
				var wl1 *kueue.Workload

				ginkgo.By("create initial workload with 2 pods using unconstrained topology", func() {
					wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Annotation(constants.ElasticJobAnnotation, "true").
						Obj()
					wl1.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
						Request(corev1.ResourceCPU, "1").
						UnconstrainedTopologyRequest().
						Image("image").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl1)
				})

				ginkgo.By("verify the workload is admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
				})

				var originalAssignment *kueue.TopologyAssignment
				ginkgo.By("verify admission for the workload1 and record the assignment", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
						g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
						g.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).ShouldNot(gomega.BeNil())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
					originalAssignment = wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment
				})

				ginkgo.By("verify the original assignment is in block b1 or b2", func() {
					// Extract the block from the original assignment
					gomega.Expect(originalAssignment).ShouldNot(gomega.BeNil())
					gomega.Expect(originalAssignment.Slices).ShouldNot(gomega.BeEmpty())
				})

				ginkgo.By("create pods simulating running pods", func() {
					// Create pods with the workload slice name annotation - this is set by the reconciler
					for i := range 2 {
						pod := testingpod.MakePod(fmt.Sprintf("pod-%d", i), ns.Name).
							Annotation(kueue.WorkloadAnnotation, wl1.Name).
							Annotation(kueue.WorkloadSliceNameAnnotation, wl1.Name).
							Request(corev1.ResourceCPU, "1").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod)
					}
				})

				var wl2 *kueue.Workload
				// The three nodes have 24 CPUs total. Counting the old two-Pod slice
				// twice would incorrectly reject a replacement that exactly fits.
				ginkgo.By("create a replacement workload slice requesting all 24 CPUs", func() {
					wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Annotation(constants.ElasticJobAnnotation, "true").
						Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(wl1))).
						Annotation(kueue.WorkloadSliceNameAnnotation, wl1.Name).
						Obj()
					wl2.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 24).
						Request(corev1.ResourceCPU, "1").
						UnconstrainedTopologyRequest().
						Image("image").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl2)
				})

				ginkgo.By("verify the replacement workload is admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
				})

				ginkgo.By("verify the replacement workload has topology assignment", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
						g.Expect(wl2.Status.Admission).ShouldNot(gomega.BeNil())
						g.Expect(wl2.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
						g.Expect(wl2.Status.Admission.PodSetAssignments[0].TopologyAssignment).ShouldNot(gomega.BeNil())

						newAssignment := wl2.Status.Admission.PodSetAssignments[0].TopologyAssignment
						g.Expect(newAssignment.Slices).ShouldNot(gomega.BeEmpty())
						g.Expect(originalAssignment.Slices).ShouldNot(gomega.BeEmpty())
						g.Expect(assignedPodCount(newAssignment)).To(gomega.Equal(int32(24)))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("should preserve the leader assignment when scaling up workers in a pod set group", func() {
				var wl1 *kueue.Workload

				// The group requests exactly one node's capacity (2 + 2*3 = 8 CPU), so the
				// initial placement packs everything onto a single, fully used node. During
				// scale-up the delta workers cannot fit there, so a (buggy) recomputation of
				// the leader placement would necessarily move the leader to a different node.
				ginkgo.By("create initial elastic workload with a leader and 2 workers", func() {
					wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Annotation(constants.ElasticJobAnnotation, "true").
						Obj()
					wl1.Spec.PodSets = []kueue.PodSet{
						*utiltestingapi.MakePodSet("leader", 1).
							Request(corev1.ResourceCPU, "2").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Image("image").
							Obj(),
						*utiltestingapi.MakePodSet("workers", 2).
							Request(corev1.ResourceCPU, "3").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Image("image").
							Obj(),
					}
					behavioral.MustCreate(ctx, k8sClient, wl1)
				})

				ginkgo.By("verify the workload is admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
				})

				var originalLeaderAssignment, originalWorkersAssignment *utiltas.TopologyAssignment
				ginkgo.By("record the leader and workers assignments", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
						g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(2))
						originalLeaderAssignment = topologyAssignmentByName(g, wl1, "leader")
						originalWorkersAssignment = topologyAssignmentByName(g, wl1, "workers")
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("verify the group is packed onto a single node", func() {
					// Precondition for the scenario: the leader's node is fully used, so a
					// recomputed leader placement could never land on it again.
					gomega.Expect(originalLeaderAssignment.Domains).Should(gomega.HaveLen(1))
					gomega.Expect(originalWorkersAssignment.Domains).Should(gomega.HaveLen(1))
					gomega.Expect(originalLeaderAssignment.Domains[0].Values).Should(gomega.Equal(originalWorkersAssignment.Domains[0].Values))
				})

				ginkgo.By("create pods simulating running pods", func() {
					requests := []string{"2", "3", "3"}
					for i := range 3 {
						pod := testingpod.MakePod(fmt.Sprintf("pod-%d", i), ns.Name).
							Annotation(kueue.WorkloadAnnotation, wl1.Name).
							Annotation(kueue.WorkloadSliceNameAnnotation, wl1.Name).
							Request(corev1.ResourceCPU, requests[i]).
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod)
					}
				})

				var wl2 *kueue.Workload
				ginkgo.By("create a replacement workload slice with more workers", func() {
					wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Annotation(constants.ElasticJobAnnotation, "true").
						Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(wl1))).
						Annotation(kueue.WorkloadSliceNameAnnotation, wl1.Name).
						Obj()
					wl2.Spec.PodSets = []kueue.PodSet{
						*utiltestingapi.MakePodSet("leader", 1).
							Request(corev1.ResourceCPU, "2").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Image("image").
							Obj(),
						*utiltestingapi.MakePodSet("workers", 4).
							Request(corev1.ResourceCPU, "3").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Image("image").
							Obj(),
					}
					behavioral.MustCreate(ctx, k8sClient, wl2)
				})

				ginkgo.By("verify the replacement workload is admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
				})

				ginkgo.By("verify the leader keeps its assignment and workers keep their previous placement", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
						g.Expect(wl2.Status.Admission).ShouldNot(gomega.BeNil())
						g.Expect(wl2.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(2))
						g.Expect(topologyAssignmentByName(g, wl2, "leader")).Should(gomega.BeComparableTo(originalLeaderAssignment))
						newWorkersAssignment := topologyAssignmentByName(g, wl2, "workers")
						g.Expect(utiltas.CountPodsInAssignment(newWorkersAssignment)).Should(gomega.Equal(int32(4)))
						newCounts := domainPodCounts(newWorkersAssignment)
						for _, domain := range originalWorkersAssignment.Domains {
							g.Expect(newCounts[utiltas.DomainID(domain.Values)]).Should(
								gomega.BeNumerically(">=", domain.Count),
								"previous workers domain %v must be preserved", domain.Values)
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("should keep the pods left after a scale-down gated while the pods at the lowest ranks hold the domains", func() {
				// A replacement slice admitted with a count below the previous
				// assignment's size truncates that assignment to the lowest ranks, while
				// the Pods above the new count still exist until the Job controller
				// deletes them.
				var wl1, wl2 *kueue.Workload
				listPods := func(g gomega.Gomega) []corev1.Pod {
					var pods corev1.PodList
					g.Expect(k8sClient.List(ctx, &pods, client.InNamespace(ns.Name),
						client.MatchingLabels{constants.PodSetLabel: string(kueue.DefaultPodSetName)})).To(gomega.Succeed())
					return pods.Items
				}

				ginkgo.By("creating a workload with 4 pods using unconstrained topology", func() {
					wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Annotation(constants.ElasticJobAnnotation, "true").
						Obj()
					wl1.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).
						Request(corev1.ResourceCPU, "1").
						UnconstrainedTopologyRequest().
						PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
						Image("image").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl1)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
				})

				ginkgo.By("creating a replacement slice larger than the available capacity", func() {
					wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Annotation(constants.ElasticJobAnnotation, "true").
						Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(wl1))).
						Annotation(kueue.WorkloadSliceNameAnnotation, wl1.Name).
						Obj()
					wl2.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 25).
						Request(corev1.ResourceCPU, "1").
						UnconstrainedTopologyRequest().
						PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
						Image("image").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl2)
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
				})

				ginkgo.By("scaling the pending replacement slice down to 2 pods", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
						wl2.Spec.PodSets[0].Count = 2
						g.Expect(k8sClient.Update(ctx, wl2)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("verifying the replacement slice is admitted with an assignment truncated to 2 pods", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
						g.Expect(utiltas.CountPodsInAssignment(topologyAssignmentByName(g, wl2, kueue.DefaultPodSetName))).To(gomega.Equal(int32(2)))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				gatedPod := testingpod.MakePod("", ns.Name).
					Annotation(kueue.WorkloadAnnotation, wl2.Name).
					Annotation(kueue.WorkloadSliceNameAnnotation, wl1.Name).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Request(corev1.ResourceCPU, "1").
					TopologySchedulingGate()
				ginkgo.By("creating the 2 gated pods at completion index 0 and 1", func() {
					behavioral.MustCreate(ctx, k8sClient, gatedPod.Clone().Name("pod-c").Label(batchv1.JobCompletionIndexAnnotation, "0").Obj())
					behavioral.MustCreate(ctx, k8sClient, gatedPod.Clone().Name("pod-d").Label(batchv1.JobCompletionIndexAnnotation, "1").Obj())
				})

				nodeSelectors := make(map[string]map[string]string)
				ginkgo.By("verifying the pods at completion index 0 and 1 are ungated", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						pods := listPods(g)
						g.Expect(pods).Should(gomega.HaveLen(2))
						expectUngatedExactlyAtIndexes(g, pods, "0", "1")
						for _, pod := range pods {
							nodeSelectors[pod.Name] = pod.Spec.NodeSelector
						}
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("creating the 2 gated pods awaiting deletion", func() {
					behavioral.MustCreate(ctx, k8sClient, gatedPod.Clone().Name("pod-a").Label(batchv1.JobCompletionIndexAnnotation, "2").Obj())
					behavioral.MustCreate(ctx, k8sClient, gatedPod.Clone().Name("pod-b").Label(batchv1.JobCompletionIndexAnnotation, "3").Obj())
				})

				ginkgo.By("verifying the pods awaiting deletion stay gated and the pods at completion index 0 and 1 keep their domains", func() {
					gomega.Consistently(func(g gomega.Gomega) {
						pods := listPods(g)
						g.Expect(pods).Should(gomega.HaveLen(4))
						expectUngatedExactlyAtIndexes(g, pods, "0", "1")
						for _, pod := range pods {
							if selector, found := nodeSelectors[pod.Name]; found {
								g.Expect(pod.Spec.NodeSelector).To(gomega.Equal(selector))
							}
						}
					}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
				})
			})

			ginkgo.It("should ungate the pod at completion index 2 into the domain freed by the succeeded pod at index 0", func() {
				// An Indexed Job with completions above parallelism creates the pod at
				// completion index 2 once the pod at index 0 succeeds.
				// Each pod fills a node, so the two pods are placed in different domains.
				var wl *kueue.Workload
				expectUngated := func(pod *corev1.Pod) {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(gomega.Succeed())
						g.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty())
						g.Expect(pod.Spec.NodeSelector).NotTo(gomega.BeEmpty())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				}

				ginkgo.By("creating and admitting an elastic workload ranked by the completion index", func() {
					wl = utiltestingapi.MakeWorkload("wl-rotation", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Annotation(constants.ElasticJobAnnotation, "true").
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							Request(corev1.ResourceCPU, "5").
							UnconstrainedTopologyRequest().
							PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).
							Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
				})

				gatedPod := testingpod.MakePod("", ns.Name).
					Annotation(kueue.WorkloadAnnotation, wl.Name).
					Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
					Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
					Request(corev1.ResourceCPU, "5").
					TopologySchedulingGate()
				var pod0 *corev1.Pod
				ginkgo.By("ungating the pods at completion index 0 and 1", func() {
					pod0 = gatedPod.Clone().Name("worker-0").Label(batchv1.JobCompletionIndexAnnotation, "0").Obj()
					behavioral.MustCreate(ctx, k8sClient, pod0)
					pod1 := gatedPod.Clone().Name("worker-1").Label(batchv1.JobCompletionIndexAnnotation, "1").Obj()
					behavioral.MustCreate(ctx, k8sClient, pod1)
					expectUngated(pod0)
					expectUngated(pod1)
					gomega.Expect(pod1.Spec.NodeSelector).NotTo(gomega.Equal(pod0.Spec.NodeSelector))
				})

				ginkgo.By("marking the pod at completion index 0 as succeeded", func() {
					integration.SetPodsPhase(ctx, k8sClient, corev1.PodSucceeded, pod0)
				})

				ginkgo.By("verifying the pod at completion index 2 is ungated into the freed domain", func() {
					pod2 := gatedPod.Clone().Name("worker-2").Label(batchv1.JobCompletionIndexAnnotation, "2").Obj()
					behavioral.MustCreate(ctx, k8sClient, pod2)
					expectUngated(pod2)
					gomega.Expect(pod2.Spec.NodeSelector).To(gomega.Equal(pod0.Spec.NodeSelector))
				})
			})

			ginkgo.It("should isolate workloads with same name in different namespaces", func() {
				ns2 := &corev1.Namespace{GenerateName: "tas-elastic-ns2-"}
				gomega.Expect(k8sClient.Create(ctx, ns2)).To(gomega.Succeed())
				defer func() {
					gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns2)).To(gomega.Succeed())
				}()

				localQueue2 := utiltestingapi.MakeLocalQueue("local-queue", ns2.Name).ClusterQueue(clusterQueue.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, localQueue2)

				var wl1, wl2 *kueue.Workload
				ginkgo.By("create workloads in both namespaces with same name", func() {
					wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Obj()
					wl1.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
						Request(corev1.ResourceCPU, "1").
						UnconstrainedTopologyRequest().
						Image("image").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl1)

					wl2 = utiltestingapi.MakeWorkload("wl1", ns2.Name).
						Queue(kueue.LocalQueueName(localQueue2.Name)).
						Obj()
					wl2.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
						Request(corev1.ResourceCPU, "1").
						UnconstrainedTopologyRequest().
						Image("image").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl2)
				})

				ginkgo.By("verify both workloads are admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
				})

				var originalAssignment1, originalAssignment2 *kueue.TopologyAssignment
				ginkgo.By("record the topology assignments", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
						g.Expect(wl1.Status.Admission).ShouldNot(gomega.BeNil())
						g.Expect(wl1.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
						originalAssignment1 = wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment
						g.Expect(originalAssignment1).ShouldNot(gomega.BeNil())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
						g.Expect(wl2.Status.Admission).ShouldNot(gomega.BeNil())
						g.Expect(wl2.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(1))
						originalAssignment2 = wl2.Status.Admission.PodSetAssignments[0].TopologyAssignment
						g.Expect(originalAssignment2).ShouldNot(gomega.BeNil())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})

				ginkgo.By("create pods for both workloads", func() {
					// Pods for workload in namespace 1
					for i := range 2 {
						pod := testingpod.MakePod(fmt.Sprintf("pod-ns1-%d", i), ns.Name).
							Annotation(kueue.WorkloadAnnotation, wl1.Name).
							Annotation(kueue.WorkloadSliceNameAnnotation, wl1.Name).
							Request(corev1.ResourceCPU, "1").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod)
					}
					// Pods for workload in namespace 2
					for i := range 2 {
						pod := testingpod.MakePod(fmt.Sprintf("pod-ns2-%d", i), ns2.Name).
							Annotation(kueue.WorkloadAnnotation, wl2.Name).
							Annotation(kueue.WorkloadSliceNameAnnotation, wl2.Name).
							Request(corev1.ResourceCPU, "1").
							Obj()
						behavioral.MustCreate(ctx, k8sClient, pod)
					}
				})

				var wl1Replacement, wl2Replacement *kueue.Workload
				ginkgo.By("create replacement workloads", func() {
					wl1Replacement = utiltestingapi.MakeWorkload("wl1-replacement", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(wl1))).
						Obj()
					wl1Replacement.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
						Request(corev1.ResourceCPU, "1").
						UnconstrainedTopologyRequest().
						Image("image").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl1Replacement)

					wl2Replacement = utiltestingapi.MakeWorkload("wl1-replacement", ns2.Name).
						Queue(kueue.LocalQueueName(localQueue2.Name)).
						Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(wl2))).
						Obj()
					wl2Replacement.Spec.PodSets[0] = *utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
						Request(corev1.ResourceCPU, "1").
						UnconstrainedTopologyRequest().
						Image("image").
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl2Replacement)
				})

				ginkgo.By("verify both replacement workloads are admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1Replacement)
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2Replacement)
				})

				ginkgo.By("verify each replacement workload has topology assignment", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1Replacement), wl1Replacement)).To(gomega.Succeed())
						g.Expect(wl1Replacement.Status.Admission).ShouldNot(gomega.BeNil())
						newAssignment1 := wl1Replacement.Status.Admission.PodSetAssignments[0].TopologyAssignment
						g.Expect(newAssignment1).ShouldNot(gomega.BeNil())
						g.Expect(newAssignment1.Slices).ShouldNot(gomega.BeEmpty())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2Replacement), wl2Replacement)).To(gomega.Succeed())
						g.Expect(wl2Replacement.Status.Admission).ShouldNot(gomega.BeNil())
						newAssignment2 := wl2Replacement.Status.Admission.PodSetAssignments[0].TopologyAssignment
						g.Expect(newAssignment2).ShouldNot(gomega.BeNil())
						g.Expect(newAssignment2.Slices).ShouldNot(gomega.BeEmpty())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})
		})

		ginkgo.When("Multi-layer topology constraints", func() {
			var (
				nodes        []corev1.Node
				topology     *kueue.Topology
				tasFlavor    *kueue.ResourceFlavor
				clusterQueue *kueue.ClusterQueue
				localQueue   *kueue.LocalQueue
			)

			ginkgo.BeforeEach(func() {
				// Topology:
				//             b1
				//         /         \
				//       r1           r2
				//    /     \       /    \
				//  x1(6)  x2(8)  x3(2)  x4(8)
				//
				// Node allocatable:
				// x1: 6 GPUs, x2: 8 GPUs, x3: 2 GPUs, x4: 8 GPUs
				nodes = []corev1.Node{
					*testingnode.MakeNode("x1").
						Label("node-group", "tas").
						Label(utiltesting.DefaultBlockTopologyLevel, "b1").
						Label(utiltesting.DefaultRackTopologyLevel, "r1").
						Label(corev1.LabelHostname, "x1").
						StatusAllocatable(corev1.ResourceList{
							"nvidia.com/gpu":    resource.MustParse("6"),
							corev1.ResourceCPU:  resource.MustParse("1"),
							corev1.ResourcePods: resource.MustParse("10"),
						}).
						Ready().
						Obj(),
					*testingnode.MakeNode("x2").
						Label("node-group", "tas").
						Label(utiltesting.DefaultBlockTopologyLevel, "b1").
						Label(utiltesting.DefaultRackTopologyLevel, "r1").
						Label(corev1.LabelHostname, "x2").
						StatusAllocatable(corev1.ResourceList{
							"nvidia.com/gpu":    resource.MustParse("8"),
							corev1.ResourceCPU:  resource.MustParse("1"),
							corev1.ResourcePods: resource.MustParse("10"),
						}).
						Ready().
						Obj(),
					*testingnode.MakeNode("x3").
						Label("node-group", "tas").
						Label(utiltesting.DefaultBlockTopologyLevel, "b1").
						Label(utiltesting.DefaultRackTopologyLevel, "r2").
						Label(corev1.LabelHostname, "x3").
						StatusAllocatable(corev1.ResourceList{
							"nvidia.com/gpu":    resource.MustParse("2"),
							corev1.ResourceCPU:  resource.MustParse("1"),
							corev1.ResourcePods: resource.MustParse("10"),
						}).
						Ready().
						Obj(),
					*testingnode.MakeNode("x4").
						Label("node-group", "tas").
						Label(utiltesting.DefaultBlockTopologyLevel, "b1").
						Label(utiltesting.DefaultRackTopologyLevel, "r2").
						Label(corev1.LabelHostname, "x4").
						StatusAllocatable(corev1.ResourceList{
							"nvidia.com/gpu":    resource.MustParse("8"),
							corev1.ResourceCPU:  resource.MustParse("1"),
							corev1.ResourcePods: resource.MustParse("10"),
						}).
						Ready().
						Obj(),
				}
				integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

				topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
				behavioral.MustCreate(ctx, k8sClient, topology)

				tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
					NodeLabel("node-group", "tas").
					TopologyName("default").Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavor)

				clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
						Resource("nvidia.com/gpu", "40").Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, clusterQueue)
				behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

				localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, localQueue)
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				for _, node := range nodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
				}
			})

			ginkgo.It("should admit workload with single constraint layer", func() {
				// Constraints: [{rack, 8}] with required=block.
				var wl1 *kueue.Workload

				ginkgo.By("creating a workload with one constraint layer", func() {
					wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
						PodSets(*utiltestingapi.MakePodSet("worker", 16).
							RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
							SliceRequiredTopologyConstraints(
								kueue.PodsetSliceRequiredTopologyConstraint{
									Topology: utiltesting.DefaultRackTopologyLevel,
									Size:     8,
								},
							).
							Obj()).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Request("nvidia.com/gpu", "1").Obj()
					behavioral.MustCreate(ctx, k8sClient, wl1)
				})

				ginkgo.By("verify the workload is admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
					gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
						utiltas.V1Beta2From(&utiltas.TopologyAssignment{
							Levels: []string{corev1.LabelHostname},
							Domains: []utiltas.TopologyDomainAssignment{
								{Count: 6, Values: []string{"x1"}},
								{Count: 2, Values: []string{"x2"}},
								{Count: 2, Values: []string{"x3"}},
								{Count: 6, Values: []string{"x4"}},
							},
						}),
					))
				})
			})

			ginkgo.It("should admit workload with two constraint layers", func() {
				// Constraints: [{rack, 8}, {hostname, 4}] with required=block.
				var wl1 *kueue.Workload

				ginkgo.By("creating a workload with two constraint layers", func() {
					wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
						PodSets(*utiltestingapi.MakePodSet("worker", 16).
							RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
							SliceRequiredTopologyConstraints(
								kueue.PodsetSliceRequiredTopologyConstraint{
									Topology: utiltesting.DefaultRackTopologyLevel,
									Size:     8,
								},
								kueue.PodsetSliceRequiredTopologyConstraint{
									Topology: corev1.LabelHostname,
									Size:     4,
								},
							).
							Obj()).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Request("nvidia.com/gpu", "1").Obj()
					behavioral.MustCreate(ctx, k8sClient, wl1)
				})

				ginkgo.By("verify the workload is admitted", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
					gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).To(gomega.Succeed())
					gomega.Expect(wl1.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
						utiltas.V1Beta2From(&utiltas.TopologyAssignment{
							Levels: []string{corev1.LabelHostname},
							Domains: []utiltas.TopologyDomainAssignment{
								{Count: 4, Values: []string{"x1"}},
								{Count: 4, Values: []string{"x2"}},
								{Count: 8, Values: []string{"x4"}},
							},
						}),
					))
				})
			})

			ginkgo.It("should not admit workload when resources are insufficient for constraints", func() {
				// Constraints: [{rack, 10}, {hostname, 5}] with required=block.
				// It cannot fit on rack2.
				var wl1 *kueue.Workload

				ginkgo.By("creating a workload that cannot fit", func() {
					wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
						PodSets(*utiltestingapi.MakePodSet("worker", 20).
							RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
							SliceRequiredTopologyConstraints(
								kueue.PodsetSliceRequiredTopologyConstraint{
									Topology: utiltesting.DefaultRackTopologyLevel,
									Size:     10,
								},
								kueue.PodsetSliceRequiredTopologyConstraint{
									Topology: corev1.LabelHostname,
									Size:     5,
								},
							).
							Obj()).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						Request("nvidia.com/gpu", "1").Obj()
					behavioral.MustCreate(ctx, k8sClient, wl1)
				})

				ginkgo.By("verify the workload is not admitted", func() {
					behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl1)
				})
			})
		})

		ginkgo.When("Workload has positive-count PodSet with zero-valued resource requests", func() {
			var (
				topology     *kueue.Topology
				tasFlavor    *kueue.ResourceFlavor
				clusterQueue *kueue.ClusterQueue
				localQueue   *kueue.LocalQueue
				nodes        []corev1.Node
			)

			ginkgo.BeforeEach(func() {
				topology = utiltestingapi.MakeDefaultThreeLevelTopology("zero-req-topology")
				behavioral.MustCreate(ctx, k8sClient, topology)

				tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor-zero").
					NodeLabel("node-group", "tas-zero").
					TopologyName(topology.Name).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, tasFlavor)

				clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue-zero").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Resource(corev1.ResourceMemory, "5Gi").
						Obj()).
					Obj()
				behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

				localQueue = utiltestingapi.MakeLocalQueue("local-queue-zero", ns.Name).
					ClusterQueue(clusterQueue.Name).
					Obj()
				behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)

				nodes = []corev1.Node{
					*testingnode.MakeNode("z1").
						Label("node-group", "tas-zero").
						Label(utiltesting.DefaultBlockTopologyLevel, "b1").
						Label(utiltesting.DefaultRackTopologyLevel, "r1").
						Label(corev1.LabelHostname, "z1").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
							corev1.ResourcePods:   resource.MustParse("10"),
						}).
						Ready().
						Obj(),
					*testingnode.MakeNode("z2").
						Label("node-group", "tas-zero").
						Label(utiltesting.DefaultBlockTopologyLevel, "b1").
						Label(utiltesting.DefaultRackTopologyLevel, "r1").
						Label(corev1.LabelHostname, "z2").
						StatusAllocatable(corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
							corev1.ResourcePods:   resource.MustParse("10"),
						}).
						Ready().
						Obj(),
				}
				integration.CreateNodesWithStatus(ctx, k8sClient, nodes)
			})

			ginkgo.AfterEach(func() {
				gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				for i := range nodes {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
				}
			})

			ginkgo.It("should admit workload and assign topology assignment", func() {
				var wl *kueue.Workload

				ginkgo.By("creating a workload with zero-valued resource requests", func() {
					wl = utiltestingapi.MakeWorkload("wl-zero-requests", ns.Name).
						Queue(kueue.LocalQueueName(localQueue.Name)).
						PodSets(*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "0").
							Request(corev1.ResourceMemory, "0").
							Obj()).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)
				})

				ginkgo.By("verifying workload admission and topology assignment", func() {
					behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

					gomega.Eventually(func(g gomega.Gomega) {
						var updated kueue.Workload
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updated)).To(gomega.Succeed())
						g.Expect(updated.Status.Admission).NotTo(gomega.BeNil())
						g.Expect(updated.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
						g.Expect(assignedPodCount(updated.Status.Admission.PodSetAssignments[0].TopologyAssignment)).To(gomega.Equal(int32(2)))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})
		})
	})
})

// Tests the "Retain" resource transformation strategy: regular CPU requests are
// transformed into cpu_credits (1:1 mapping) while preserving the original CPU
// request for scheduling against on-demand/spot flavors.
//
// Goal: verify that transformed capacity (cpu_credits quota) correctly gates
// admission, while original CPU still participates in flavor selection / fitting.
//
// See: https://kueue.sigs.k8s.io/docs/tasks/manage/share_quotas_across_flavors/
var _ = ginkgo.Describe("Topology Aware Scheduling – Resource Transformation: Retain CPU → cpu_credits (Share Quotas Across Flavors)", func() {
	const cpuCredits = "cpu_credits"

	var (
		nodes    []corev1.Node
		ns       *corev1.Namespace
		topology *kueue.Topology
		onDemand *kueue.ResourceFlavor
		spot     *kueue.ResourceFlavor
		credits  *kueue.ResourceFlavor
		cq       *kueue.ClusterQueue
		lq       *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		// Starts the manager with a single retain transformation: 1 CPU → 1 cpu_credits
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(config.ResourceTransformation{
			Input:    corev1.ResourceCPU,
			Strategy: new(config.Retain),
			Outputs:  corev1.ResourceList{cpuCredits: resource.MustParse("1")},
		}))

		nodes = []corev1.Node{
			*testingnode.MakeNode("on-demand").
				Label("node-type", "on-demand").
				Label(corev1.LabelHostname, "on-demand").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("9"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj(),
			*testingnode.MakeNode("spot").
				Label("node-type", "spot").
				Label(corev1.LabelHostname, "spot").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("9"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).
				Ready().
				Obj(),
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-")

		topology = utiltestingapi.MakeDefaultOneLevelTopology("topology")
		behavioral.MustCreate(ctx, k8sClient, topology)

		onDemand = utiltestingapi.MakeResourceFlavor("on-demand").
			NodeLabel("node-type", "on-demand").
			TopologyName(topology.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, onDemand)

		spot = utiltestingapi.MakeResourceFlavor("spot").
			NodeLabel("node-type", "spot").
			TopologyName(topology.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, spot)

		credits = utiltestingapi.MakeResourceFlavor("credits").Obj()
		behavioral.MustCreate(ctx, k8sClient, credits)

		// ClusterQueue setup:
		//   - 9 CPU on on-demand + 9 CPU on spot → total 18 "original" CPU capacity
		//   - 8 cpu_credits on credits flavor → transformed capacity is the real limit
		cq = utiltestingapi.MakeClusterQueue("team-cluster-queue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(onDemand.Name).Resource(corev1.ResourceCPU, "9").Obj(),
				*utiltestingapi.MakeFlavorQuotas(spot.Name).Resource(corev1.ResourceCPU, "9").Obj(),
			).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(credits.Name).Resource(cpuCredits, "8").Obj()).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

		lq = utiltestingapi.MakeLocalQueue("team-queue", ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, onDemand, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spot, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, credits, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for i := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
		}
	})

	ginkgo.When("workloads request regular CPU but are transformed to cpu_credits", func() {
		const (
			highPriorityClassName = "high"
			highPriority          = 1000
			lowPriorityClassName  = "low"
			lowPriority           = 100

			podsPerWorkload = 1
			// each workload requests 3 CPU → 3 cpu_credits after transformation
			cpuRequestPerPod = "3"
			// 8 credits available → floor(8/3) = 2 workloads fit initially
			initialFitCount = 2
		)

		var (
			workloadWrapper *utiltestingapi.WorkloadWrapper
			admitted        []*kueue.Workload
			pendingWl       *kueue.Workload
		)

		ginkgo.BeforeEach(func() {
			workloadWrapper = utiltestingapi.MakeWorkload("tmpl", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				WorkloadPriorityClassRef(highPriorityClassName).
				Priority(highPriority).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, podsPerWorkload).
					Request(corev1.ResourceCPU, cpuRequestPerPod).
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj())

			admitted = make([]*kueue.Workload, 0, initialFitCount)

			ginkgo.By(fmt.Sprintf("Creating %d high-priority workloads (should fit within 8 credits)", initialFitCount), func() {
				for i := range initialFitCount {
					wl := workloadWrapper.Clone().Name(fmt.Sprintf("wl-%d", i+1)).Obj()
					behavioral.MustCreate(ctx, k8sClient, wl)
					admitted = append(admitted, wl)
				}
			})

			ginkgo.By("Verifying initial workloads are admitted", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, admitted...)
			})

			ginkgo.By("Creating a 3rd workload that should stay pending (not enough credits)", func() {
				pendingWl = workloadWrapper.Clone().Name("wl").Obj()
				behavioral.MustCreate(ctx, k8sClient, pendingWl)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, pendingWl)
			})
		})

		ginkgo.It("should admit the pending workload after one running workload finishes", func() {
			ginkgo.By("Marking one admitted workload as finished (frees 3 credits)", func() {
				integration.FinishWorkloads(ctx, k8sClient, admitted[0])
			})

			ginkgo.By("Waiting for the pending workload to be admitted (credits available again)", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pendingWl)
			})
		})

		ginkgo.It("should admit the pending workload after preempting a lower-priority workload", func() {
			ginkgo.By("Setting low priority of one admitted workload → making it preemptable", func() {
				createdWl := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(admitted[0]), createdWl)).To(gomega.Succeed())
					createdWl.Spec.PriorityClassRef.Name = lowPriorityClassName
					createdWl.Spec.Priority = new(int32(lowPriority))
					g.Expect(k8sClient.Update(ctx, createdWl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, admitted[0])
			})

			ginkgo.By("Waiting for the pending workload to be admitted", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pendingWl)
			})
		})
	})
})

var _ = ginkgo.Describe("Topology validations", func() {
	ginkgo.When("Creating a Topology", func() {
		ginkgo.DescribeTable("Validate Topology on creation", func(topology *kueue.Topology, matcher types.GomegaMatcher) {
			err := k8sClient.Create(ctx, topology)
			if err == nil {
				defer func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
				}()
			}
			gomega.Expect(err).Should(matcher)
		},
			ginkgo.Entry("valid Topology",
				utiltestingapi.MakeDefaultOneLevelTopology("valid"),
				gomega.Succeed()),
			ginkgo.Entry("no levels",
				utiltestingapi.MakeTopology("no-levels").Obj(),
				utiltesting.BeInvalidError()),
			ginkgo.Entry("invalid levels",
				utiltestingapi.MakeTopology("invalid-level").Levels("@invalid").Obj(),
				utiltesting.BeInvalidError()),
			ginkgo.Entry("non-unique levels",
				utiltestingapi.MakeTopology("default").Levels(utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultBlockTopologyLevel).Obj(),
				utiltesting.BeInvalidError()),
			ginkgo.Entry("kubernetes.io/hostname first",
				utiltestingapi.MakeTopology("default").Levels(corev1.LabelHostname, utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultRackTopologyLevel).Obj(),
				utiltesting.BeInvalidError()),
			ginkgo.Entry("kubernetes.io/hostname middle",
				utiltestingapi.MakeTopology("default").Levels(utiltesting.DefaultBlockTopologyLevel, corev1.LabelHostname, utiltesting.DefaultRackTopologyLevel).Obj(),
				utiltesting.BeInvalidError()),
			ginkgo.Entry("kubernetes.io/hostname last",
				utiltestingapi.MakeTopology("default").Levels(utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultRackTopologyLevel, corev1.LabelHostname).Obj(),
				gomega.Succeed()),
		)
	})

	ginkgo.When("Updating a Topology", func() {
		ginkgo.DescribeTable("Validate Topology on update", func(topology *kueue.Topology, updateTopology func(topology *kueue.Topology), matcher types.GomegaMatcher) {
			behavioral.MustCreate(ctx, k8sClient, topology)
			defer func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
			}()
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(topology), topology)).Should(gomega.Succeed())
			updateTopology(topology)
			gomega.Expect(k8sClient.Update(ctx, topology)).Should(matcher)
		},
			ginkgo.Entry("succeed to update topology",
				utiltestingapi.MakeDefaultOneLevelTopology("valid"),
				func(topology *kueue.Topology) {
					topology.Labels = map[string]string{
						"alpha": "beta",
					}
				},
				gomega.Succeed()),
			ginkgo.Entry("appending a level below hostname is prohibited",
				utiltestingapi.MakeDefaultOneLevelTopology("valid"),
				func(topology *kueue.Topology) {
					topology.Spec.Levels = append(topology.Spec.Levels, kueue.TopologyLevel{
						NodeLabel: "added",
					})
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("reordering levels above hostname is allowed",
				utiltestingapi.MakeDefaultThreeLevelTopology("default"),
				func(topology *kueue.Topology) {
					topology.Spec.Levels[0], topology.Spec.Levels[1] = topology.Spec.Levels[1], topology.Spec.Levels[0]
				},
				gomega.Succeed()),
			ginkgo.Entry("moving hostname away from the lowest level is prohibited",
				utiltestingapi.MakeDefaultThreeLevelTopology("default"),
				func(topology *kueue.Topology) {
					topology.Spec.Levels[1], topology.Spec.Levels[2] = topology.Spec.Levels[2], topology.Spec.Levels[1]
				},
				utiltesting.BeInvalidError()),
			ginkgo.Entry("updating levels of a topology without hostname is prohibited",
				utiltestingapi.MakeDefaultTwoLevelTopology("valid"),
				func(topology *kueue.Topology) {
					topology.Spec.Levels[0].NodeLabel = "changed"
				},
				utiltesting.BeInvalidError()),
		)
	})
})

var _ = ginkgo.Describe("Topology Aware Scheduling – WaitForPodsReady with UnhealthyNodes", func() {
	var (
		ns           *corev1.Namespace
		topology     *kueue.Topology
		tasFlavor    *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
		nodes        []corev1.Node
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetupWithConfig(&config.Configuration{
			WaitForPodsReady: &config.WaitForPodsReady{
				Timeout:         metav1.Duration{Duration: 5 * time.Minute},
				RecoveryTimeout: &metav1.Duration{Duration: 1 * time.Second},
				RequeuingStrategy: &config.RequeuingStrategy{
					BackoffLimitCount:  new(int32(100)),
					BackoffBaseSeconds: new(int32(1)),
				},
			},
		}))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-podsready-")

		topology = utiltestingapi.MakeDefaultThreeLevelTopology("default")
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel("node-group", "tas").
			TopologyName(topology.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)

		nodes = []corev1.Node{
			*testingnode.MakeNode("x1").
				Label("node-group", "tas").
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
				Label("node-group", "tas").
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
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for _, node := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
		}
	})

	ginkgo.It("should evict admitted workload with UnhealthyNodes when PodsReady recovery timeout is exceeded", func() {
		var (
			wl *kueue.Workload
		)

		ginkgo.By("creating a workload", func() {
			wl = utiltestingapi.MakeWorkload("wl1", ns.Name).
				PodSets(*utiltestingapi.MakePodSet("worker", 1).
					PreferredTopologyRequest(corev1.LabelHostname).
					Obj()).
				Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
		})

		ginkgo.By("verify the workload is admitted", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		})

		wlKey := client.ObjectKeyFromObject(wl)
		nodeName := nodes[0].Name

		ginkgo.By("making the node NotReady to trigger UnhealthyNodes", func() {
			nodeToUpdate := &corev1.Node{}
			gomega.Expect(k8sClient.Get(ctx, apitypes.NamespacedName{Name: nodeName}, nodeToUpdate)).Should(gomega.Succeed())

			behavioral.SetNodeCondition(ctx, k8sClient, nodeToUpdate, &corev1.NodeCondition{
				Type:               corev1.NodeReady,
				Status:             corev1.ConditionFalse,
				LastTransitionTime: metav1.Now(),
			})
		})

		ginkgo.By("verify the workload gets UnhealthyNodes", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(wl.Status.UnhealthyNodes).To(gomega.ContainElement(kueue.UnhealthyNode{Name: nodeName}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("setting PodsReady to False with WaitForRecovery reason in the past", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{
					Type:               kueue.WorkloadPodsReady,
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-5 * time.Second)),
					Reason:             kueue.WorkloadWaitForRecovery,
					Message:            "At least one pod has failed, waiting for recovery",
				})
				g.Expect(k8sClient.Status().Update(ctx, wl)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the workload is evicted due to PodsReady timeout", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, kueue.WorkloadEvictedByPodsReadyTimeout))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
