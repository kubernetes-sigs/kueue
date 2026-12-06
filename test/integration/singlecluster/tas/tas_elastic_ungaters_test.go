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
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/elasticjobs"
	"sigs.k8s.io/kueue/pkg/features"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Elastic and topology ungater coordination", func() {
	const elasticAndTopologyGates = kueue.ElasticJobSchedulingGate + "," + kueue.TopologySchedulingGate

	var (
		ns           *corev1.Namespace
		mgrClient    client.Client
		nodes        []corev1.Node
		topology     *kueue.Topology
		flavor       *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithTAS, true)
		fwk.StartManagerForSpec(ctx, cfg, func(ctx context.Context, mgr manager.Manager) {
			managerSetup()(ctx, mgr)
			controllersCfg := &config.Configuration{}
			mgr.GetScheme().Default(controllersCfg)
			name, err := elasticjobs.SetupWithManager(mgr, controllersCfg, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "controller", name)
			mgrClient = mgr.GetClient()
		})

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "elastic-ungaters-")

		nodes = make([]corev1.Node, 0, 2)
		for _, rack := range []string{"r1", "r2"} {
			nodes = append(nodes, *testingnode.MakeNode("ungaters-"+rack).
				Label("node-group", "ungaters").Label(utiltesting.DefaultRackTopologyLevel, rack).
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10"),
				}).Ready().Obj())
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		topology = utiltestingapi.MakeTopology("ungaters").Levels(utiltesting.DefaultRackTopologyLevel).Obj()
		behavioral.MustCreate(ctx, k8sClient, topology)

		flavor = utiltestingapi.MakeResourceFlavor("ungaters").
			NodeLabel("node-group", "ungaters").TopologyName(topology.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, flavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("ungaters").ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "2").Obj()).Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for i := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &nodes[i], true)
		}
		gomega.Expect(forceDeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("should release both gates on eligible replacements through Pod events in rank order", func() {
		wl := utiltestingapi.MakeWorkload("workers", ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			PodSets(*utiltestingapi.MakePodSet("workers", 2).Request(corev1.ResourceCPU, "1").
				UnconstrainedTopologyRequest().
				PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).Obj()).Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
		assignment := wl.Status.Admission.PodSetAssignments[0]
		gomega.Expect(assignment.Count).To(gomega.HaveValue(gomega.Equal(int32(2))))
		domains := utiltas.InternalFrom(assignment.TopologyAssignment).Domains
		gomega.Expect(domains).To(gomega.HaveLen(2))
		rankZeroDomain := domains[0].Values[0]
		rankOneDomain := domains[1].Values[0]

		basePod := testingpod.MakePod("", ns.Name).
			Annotation(kueue.WorkloadAnnotation, wl.Name).
			Annotation(kueue.WorkloadSliceNameAnnotation, wl.Name).
			Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Label(constants.PodSetLabel, "workers").Request(corev1.ResourceCPU, "1").
			Gate(kueue.ElasticJobSchedulingGate, kueue.TopologySchedulingGate)
		rankZero := basePod.Clone().Name("rank-0").Label(batchv1.JobCompletionIndexAnnotation, "0").Obj()
		rankOne := basePod.Clone().Name("rank-1").Label(batchv1.JobCompletionIndexAnnotation, "1").Obj()
		rankTwo := basePod.Clone().Name("rank-2").Label(batchv1.JobCompletionIndexAnnotation, "2").Obj()
		// Name rank-0's replacement after rank-1's so rank order and name order diverge.
		replacementRankZero := basePod.Clone().Name("replacement-b").Label(batchv1.JobCompletionIndexAnnotation, "0").Obj()
		replacementRankOne := basePod.Clone().Name("replacement-a").Label(batchv1.JobCompletionIndexAnnotation, "1").Obj()

		ginkgo.By("admitting two workers", func() {
			behavioral.MustCreate(ctx, k8sClient, rankZero)
			behavioral.MustCreate(ctx, k8sClient, rankOne)
			gomega.Eventually(func(g gomega.Gomega) {
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"rank-0": "/" + rankZeroDomain,
					"rank-1": "/" + rankOneDomain,
				}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		var pendingSlice *kueue.Workload
		ginkgo.By("scaling to three while admission stays at two", func() {
			// Scale-up creates a pending slice; the admitted slice is immutable.
			pendingSlice = utiltestingapi.MakeWorkload("workers-scaled", ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(wl))).
				Annotation(kueue.WorkloadSliceNameAnnotation, wl.Name).
				PodSets(*utiltestingapi.MakePodSet("workers", 3).Request(corev1.ResourceCPU, "1").
					UnconstrainedTopologyRequest().
					PodIndexLabel(new(batchv1.JobCompletionIndexAnnotation)).Obj()).Obj()
			behavioral.MustCreate(ctx, k8sClient, pendingSlice)
			behavioral.MustCreate(ctx, k8sClient, rankTwo)
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pendingSlice), pendingSlice)).To(gomega.Succeed())
				g.Expect(pendingSlice.Status.Admission).To(gomega.BeNil())
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"rank-0": "/" + rankZeroDomain,
					"rank-1": "/" + rankOneDomain,
					"rank-2": elasticAndTopologyGates + "/",
				}))
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("lending rank zero's domain to rank two", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, rankZero)
			gomega.Eventually(func(g gomega.Gomega) {
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"rank-2": "/" + rankZeroDomain,
					"rank-1": "/" + rankOneDomain,
				}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("leaving both replacements gated while admission is full", func() {
			// Create both replacement candidates and wait until the manager cache observes them
			// before freeing admission so candidate selection sees both deterministically.
			behavioral.MustCreate(ctx, k8sClient, replacementRankZero)
			behavioral.MustCreate(ctx, k8sClient, replacementRankOne)
			gomega.Eventually(func(g gomega.Gomega) {
				for _, pod := range []*corev1.Pod{replacementRankZero, replacementRankOne} {
					var cached corev1.Pod
					g.Expect(mgrClient.Get(ctx, client.ObjectKeyFromObject(pod), &cached)).To(gomega.Succeed())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"rank-2":        "/" + rankZeroDomain,
					"rank-1":        "/" + rankOneDomain,
					"replacement-b": elasticAndTopologyGates + "/",
					"replacement-a": elasticAndTopologyGates + "/",
				}))
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("releasing both gates on the selected replacement", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, rankOne)
			gomega.Eventually(func(g gomega.Gomega) {
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"rank-2":        "/" + rankZeroDomain,
					"replacement-b": "/" + rankOneDomain,
					"replacement-a": elasticAndTopologyGates + "/",
				}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("releasing the remaining replacement when capacity returns", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, rankTwo)
			gomega.Eventually(func(g gomega.Gomega) {
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"replacement-a": "/" + rankZeroDomain,
					"replacement-b": "/" + rankOneDomain,
				}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should release both gates on eligible replacements through Pod events in name order", func() {
		wl := utiltestingapi.MakeWorkload("workers", ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			PodSets(*utiltestingapi.MakePodSet("workers", 2).Request(corev1.ResourceCPU, "1").
				UnconstrainedTopologyRequest().Obj()).Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
		assignment := wl.Status.Admission.PodSetAssignments[0]
		gomega.Expect(assignment.Count).To(gomega.HaveValue(gomega.Equal(int32(2))))
		domains := utiltas.InternalFrom(assignment.TopologyAssignment).Domains
		gomega.Expect(domains).To(gomega.HaveLen(2))
		worker0Domain := domains[0].Values[0]
		worker1Domain := domains[1].Values[0]

		basePod := testingpod.MakePod("", ns.Name).
			Annotation(kueue.WorkloadAnnotation, wl.Name).
			Annotation(kueue.WorkloadSliceNameAnnotation, wl.Name).
			Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
			Label(constants.PodSetLabel, "workers").Request(corev1.ResourceCPU, "1").
			Gate(kueue.ElasticJobSchedulingGate, kueue.TopologySchedulingGate)
		worker0 := basePod.Clone().Name("worker-0").Obj()
		worker1 := basePod.Clone().Name("worker-1").Obj()
		worker2 := basePod.Clone().Name("worker-2").Obj()
		replacementB := basePod.Clone().Name("replacement-b").Obj()
		replacementA := basePod.Clone().Name("replacement-a").Obj()

		ginkgo.By("admitting two workers", func() {
			behavioral.MustCreate(ctx, k8sClient, worker0)
			behavioral.MustCreate(ctx, k8sClient, worker1)
			// Greedy topology placement can assign the initial pods to either domain depending on event order.
			assignedDomains := []string{worker0Domain, worker1Domain}
			gomega.Eventually(func(g gomega.Gomega) {
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.HaveLen(2))
				g.Expect([]string{got["worker-0"], got["worker-1"]}).To(gomega.ConsistOf("/"+assignedDomains[0], "/"+assignedDomains[1]))
				worker0Domain = strings.TrimPrefix(got["worker-0"], "/")
				worker1Domain = strings.TrimPrefix(got["worker-1"], "/")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		var pendingSlice *kueue.Workload
		ginkgo.By("scaling to three while admission stays at two", func() {
			// Scale-up creates a pending slice; the admitted slice is immutable.
			pendingSlice = utiltestingapi.MakeWorkload("workers-scaled", ns.Name).Queue(kueue.LocalQueueName(localQueue.Name)).
				Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
				Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(wl))).
				Annotation(kueue.WorkloadSliceNameAnnotation, wl.Name).
				PodSets(*utiltestingapi.MakePodSet("workers", 3).Request(corev1.ResourceCPU, "1").
					UnconstrainedTopologyRequest().Obj()).Obj()
			behavioral.MustCreate(ctx, k8sClient, pendingSlice)
			behavioral.MustCreate(ctx, k8sClient, worker2)
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pendingSlice), pendingSlice)).To(gomega.Succeed())
				g.Expect(pendingSlice.Status.Admission).To(gomega.BeNil())
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"worker-0": "/" + worker0Domain,
					"worker-1": "/" + worker1Domain,
					"worker-2": elasticAndTopologyGates + "/",
				}))
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("lending worker-0's domain to worker-2", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, worker0)
			gomega.Eventually(func(g gomega.Gomega) {
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"worker-2": "/" + worker0Domain,
					"worker-1": "/" + worker1Domain,
				}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("leaving both replacements gated while admission is full", func() {
			// Create both replacement candidates and wait until the manager cache observes them
			// before freeing admission so candidate selection sees both deterministically.
			behavioral.MustCreate(ctx, k8sClient, replacementB)
			behavioral.MustCreate(ctx, k8sClient, replacementA)
			gomega.Eventually(func(g gomega.Gomega) {
				for _, pod := range []*corev1.Pod{replacementB, replacementA} {
					var cached corev1.Pod
					g.Expect(mgrClient.Get(ctx, client.ObjectKeyFromObject(pod), &cached)).To(gomega.Succeed())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"worker-2":      "/" + worker0Domain,
					"worker-1":      "/" + worker1Domain,
					"replacement-b": elasticAndTopologyGates + "/",
					"replacement-a": elasticAndTopologyGates + "/",
				}))
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("releasing both gates on the selected replacement", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, worker1)
			gomega.Eventually(func(g gomega.Gomega) {
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"worker-2":      "/" + worker0Domain,
					"replacement-a": "/" + worker1Domain,
					"replacement-b": elasticAndTopologyGates + "/",
				}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("releasing the remaining replacement when capacity returns", func() {
			integration.SetPodsPhase(ctx, k8sClient, corev1.PodFailed, worker2)
			gomega.Eventually(func(g gomega.Gomega) {
				var list corev1.PodList
				g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
				got := make(map[string]string, len(list.Items))
				for _, pod := range list.Items {
					if utilpod.IsTerminated(&pod) {
						continue
					}
					gates := make([]string, 0, len(pod.Spec.SchedulingGates))
					for _, gate := range pod.Spec.SchedulingGates {
						gates = append(gates, gate.Name)
					}
					got[pod.Name] = strings.Join(gates, ",") + "/" + pod.Spec.NodeSelector[utiltesting.DefaultRackTopologyLevel]
				}
				g.Expect(got).To(gomega.Equal(map[string]string{
					"replacement-b": "/" + worker0Domain,
					"replacement-a": "/" + worker1Domain,
				}))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
