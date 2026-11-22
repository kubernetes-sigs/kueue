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
	"fmt"
	"sync/atomic"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

// A second-pass admission write fails with Conflict if the workload changed after the pass read it.
var _ = ginkgo.Describe("TopologyAwareScheduling: stale second-pass admission write", func() {
	var (
		ns           *corev1.Namespace
		topology     *kueue.Topology
		tasFlavor    *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
		nodeX1       *corev1.Node
		nodeX2       *corev1.Node
		// The spec sets the target before creating it; the wrapper does nothing while it is nil.
		wlKey atomic.Pointer[types.NamespacedName]
		fired atomic.Bool
	)

	newNode := func(name string) *corev1.Node {
		return testingnode.MakeNode(name).
			Label("tas-node", "true").
			Label(corev1.LabelHostname, name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj()
	}

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetupWithClientTransform(&config.Configuration{}, func(c client.Client) client.Client {
			return &admissionWriteClient{Client: c, beforeWrite: func(ctx context.Context, key types.NamespacedName) error {
				return bumpSecondPassOnce(ctx, k8sClient, &wlKey, &fired, key)
			}}
		}))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-fence-")
		topology = utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel("tas-node", "true").
			TopologyName(topology.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
				Resource(corev1.ResourceCPU, "1").
				Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).
			ClusterQueue(clusterQueue.Name).
			Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)

		nodeX1 = newNode("x1")
		nodeX2 = newNode("x2")
		integration.CreateNodesWithStatus(ctx, k8sClient, []corev1.Node{*nodeX1, *nodeX2})
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeX1, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, nodeX2, true)
		gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	runStaleWriteScenario := func(useMergePatch bool) {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadRequestUseMergePatch, useMergePatch)
		fired.Store(false)
		wlKey.Store(&types.NamespacedName{Namespace: ns.Name, Name: "wl"})

		newWorkload := func(name string) *kueue.Workload {
			return utiltestingapi.MakeWorkload(name, ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				Obj()
		}

		var wl *kueue.Workload
		ginkgo.By("admitting a workload onto x1", func() {
			wl = newWorkload("wl")
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		})

		ginkgo.By("dropping x1 so a second pass is queued", func() {
			behavioral.SetNodeCondition(ctx, k8sClient, nodeX1, &corev1.NodeCondition{
				Type:               corev1.NodeReady,
				Status:             corev1.ConditionFalse,
				LastTransitionTime: metav1.Now(),
			})
		})

		ginkgo.By("the stale write is rejected and reported with an OutdatedScheduleCycle event", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var evs corev1.EventList
				g.Expect(k8sClient.List(ctx, &evs, client.InNamespace(ns.Name))).To(gomega.Succeed())
				g.Expect(evs.Items).To(gomega.ContainElement(gomega.HaveField("Reason", "OutdatedScheduleCycle")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Expect(fired.Load()).To(gomega.BeTrue(), "the extra write must have landed before the second-pass write")
		})

		// The ClusterQueue has 1 CPU, so wl2 can only be admitted if wl's reservation is lost.
		// Creating wl2 right after the conflict puts it in front of the scheduler before the second pass retries.
		var wl2 *kueue.Workload
		ginkgo.By("creating a competing workload that stays pending behind wl's reservation", func() {
			wl2 = newWorkload("wl2")
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
		})

		ginkgo.By("the competing workload does not get wl's quota after the conflict", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(wl2)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})

		x2Assignment := utiltas.V1Beta2From(&utiltas.TopologyAssignment{
			Levels: []string{corev1.LabelHostname},
			Domains: []utiltas.TopologyDomainAssignment{
				{Count: 1, Values: []string{"x2"}},
			},
		})

		ginkgo.By("the retried second pass moves wl to x2 and clears the unhealthy node", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				g.Expect(wl.Status.Admission).ToNot(gomega.BeNil())
				g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(x2Assignment))
				g.Expect(wl.Status.UnhealthyNodes).To(gomega.BeEmpty())
				g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadQuotaReserved)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("the competing workload is still pending", func() {
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
		})
	}

	ginkgo.It("rejects a stale second-pass admission write and keeps the workload's reservation with server-side apply", func() {
		runStaleWriteScenario(false)
	})

	ginkgo.It("rejects a stale second-pass admission write and keeps the workload's reservation with merge patch", func() {
		runStaleWriteScenario(true)
	})
})

// admissionWriteClient can write a concurrent change just before the scheduler writes status.
type admissionWriteClient struct {
	client.Client
	beforeWrite func(context.Context, types.NamespacedName) error
	// beforeClusterWrite, when set, fires just before a status write that
	// carries a cluster assignment without an admission, such as the
	// Misconfigured requeue write for an elastic replacement.
	beforeClusterWrite func(context.Context, types.NamespacedName) error
}

func (c *admissionWriteClient) Status() client.SubResourceWriter {
	return &admissionStatusWriter{SubResourceWriter: c.Client.Status(), beforeWrite: c.beforeWrite, beforeClusterWrite: c.beforeClusterWrite}
}

type admissionStatusWriter struct {
	client.SubResourceWriter
	beforeWrite        func(context.Context, types.NamespacedName) error
	beforeClusterWrite func(context.Context, types.NamespacedName) error
}

// Status writes go through SSA apply by default, so the extra write lands just before the apply.
func (w *admissionStatusWriter) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
	target, ok := obj.(interface {
		runtime.Unstructured
		GetName() string
		GetNamespace() string
	})
	if !ok {
		return w.SubResourceWriter.Apply(ctx, obj, opts...)
	}
	admission, _, _ := unstructured.NestedFieldNoCopy(target.UnstructuredContent(), "status", "admission")
	if admission != nil {
		if err := w.beforeWrite(ctx, types.NamespacedName{Namespace: target.GetNamespace(), Name: target.GetName()}); err != nil {
			return err
		}
	}
	if w.beforeClusterWrite != nil {
		cluster, _, _ := unstructured.NestedFieldNoCopy(target.UnstructuredContent(), "status", "clusterName")
		if cluster != nil && admission == nil {
			if err := w.beforeClusterWrite(ctx, types.NamespacedName{Namespace: target.GetNamespace(), Name: target.GetName()}); err != nil {
				return err
			}
		}
	}
	return w.SubResourceWriter.Apply(ctx, obj, opts...)
}

// With WorkloadRequestUseMergePatch, status writes go through a merge patch, so the extra write lands just before the patch.
func (w *admissionStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	wl, isWorkload := obj.(*kueue.Workload)
	if isWorkload && wl.Status.Admission != nil {
		if err := w.beforeWrite(ctx, client.ObjectKeyFromObject(obj)); err != nil {
			return err
		}
	}
	if w.beforeClusterWrite != nil && isWorkload && wl.Status.ClusterName != nil && wl.Status.Admission == nil {
		if err := w.beforeClusterWrite(ctx, client.ObjectKeyFromObject(obj)); err != nil {
			return err
		}
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

// bumpSecondPassOnce lands one extra write while the workload lists an unhealthy node.
func bumpSecondPassOnce(ctx context.Context, cl client.Client, target *atomic.Pointer[types.NamespacedName], fired *atomic.Bool, key types.NamespacedName) error {
	if wlKey := target.Load(); wlKey == nil || key != *wlKey || fired.Load() {
		return nil
	}
	var probe kueue.Workload
	if err := cl.Get(ctx, key, &probe); err != nil {
		return err
	}
	// In this spec only the second-pass write runs while wl lists an unhealthy node.
	if len(probe.Status.UnhealthyNodes) > 0 && fired.CompareAndSwap(false, true) {
		// A merge patch without an optimistic lock cannot conflict, so any Conflict comes from the scheduler's write.
		patch := client.MergeFrom(probe.DeepCopy())
		if probe.Annotations == nil {
			probe.Annotations = map[string]string{}
		}
		probe.Annotations["fence-test/bump"] = fmt.Sprintf("fired-%d", time.Now().UnixNano())
		return cl.Patch(ctx, &probe, patch)
	}
	return nil
}
