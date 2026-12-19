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

package sparkapplication

import (
	"slices"

	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadsparkapplication "sigs.k8s.io/kueue/pkg/controller/jobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingsparkapplication "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

const executorPodSetName = "executor"

// activeWorkloadWithExecutorCPU returns the first unfinished workload whose
// executor container requests cpu. Finished slices keep the previous template.
func activeWorkloadWithExecutorCPU(workloads []kueue.Workload, cpu resource.Quantity) *kueue.Workload {
	active := behavioral.FindNonFinishedWorkloads(workloads)
	idx := slices.IndexFunc(active, func(wl kueue.Workload) bool {
		return slices.ContainsFunc(wl.Spec.PodSets, func(ps kueue.PodSet) bool {
			if ps.Name != executorPodSetName {
				return false
			}
			return slices.ContainsFunc(ps.Template.Spec.Containers, func(container corev1.Container) bool {
				got, ok := container.Resources.Requests[corev1.ResourceCPU]
				return ok && got.Equal(cpu)
			})
		})
	})
	if idx < 0 {
		return nil
	}
	return active[idx].DeepCopy()
}

var _ = ginkgo.Describe("SparkApplication with elastic jobs via workload-slices support", ginkgo.Label("job:sparkapplication", "area:jobs"), func() {
	var (
		ns             *corev1.Namespace
		resourceFlavor *kueue.ResourceFlavor
		clusterQueue   *kueue.ClusterQueue
		localQueue     *kueue.LocalQueue
	)

	// expectExecutorCount asserts the executor PodSet count requested by the Workload.
	expectExecutorCount := func(wl *kueue.Workload, count int32) {
		ginkgo.GinkgoHelper()
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
			idx := slices.IndexFunc(wl.Spec.PodSets, func(ps kueue.PodSet) bool {
				return ps.Name == executorPodSetName
			})
			g.Expect(idx).ShouldNot(gomega.Equal(-1))
			g.Expect(wl.Spec.PodSets[idx].Count).Should(gomega.Equal(count))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}
	// expectAdmittedSlice waits until an active workload slice admits the given number of
	// executors and returns it. The driver creates executor pods one by one, so a scale-up by
	// more than one executor can go through intermediate slices.
	expectAdmittedSlice := func(executors int32) *kueue.Workload {
		ginkgo.GinkgoHelper()
		var admitted *kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			list := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			idx := slices.IndexFunc(list.Items, func(wl kueue.Workload) bool {
				if !workload.IsAdmitted(&wl) || workload.IsFinished(&wl) {
					return false
				}
				return slices.ContainsFunc(wl.Status.Admission.PodSetAssignments, func(psa kueue.PodSetAssignment) bool {
					return psa.Name == executorPodSetName && ptr.Deref(psa.Count, 0) == executors
				})
			})
			g.Expect(idx).ShouldNot(gomega.Equal(-1))
			admitted = &list.Items[idx]
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		return admitted
	}
	expectSuspended := func(sparkApp *sparkv1beta2.SparkApplication, suspended bool) {
		ginkgo.GinkgoHelper()
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sparkApp), sparkApp)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(sparkApp.Spec.Suspend, false)).Should(gomega.Equal(suspended))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}
	countGatedExecutors := func(g gomega.Gomega, executors []*corev1.Pod) int {
		gated := 0
		for _, executor := range executors {
			got := &corev1.Pod{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(executor), got)).Should(gomega.Succeed())
			if slices.Contains(got.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}) {
				gated++
			}
		}
		return gated
	}
	// createElasticSparkApp creates an elastic SparkApplication with 1 initial executor and
	// returns its first workload slice once it is admitted. The suite installs no webhook
	// configurations, so the app is suspended and its executor template gated here, as the
	// SparkApplication webhook does in production.
	createElasticSparkApp := func(maxExecutors int32) (*sparkv1beta2.SparkApplication, *kueue.Workload) {
		ginkgo.GinkgoHelper()
		sparkApp := testingsparkapplication.MakeSparkApplication("elastic", ns.Name).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Suspend(true).
			ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
			Queue(localQueue.Name).
			ExecutorInstances(1).
			DynamicAllocation(&sparkv1beta2.DynamicAllocation{Enabled: true, MaxExecutors: new(maxExecutors)}).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sparkApp)
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, executorPodSetName, 1)
		expectSuspended(sparkApp, false)
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 2)
		return sparkApp, initialSlice
	}

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesForSparkApplication, true)
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(false))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "elastic-")

		resourceFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

		// "pods" is the constrained resource, so every assertion is a plain pod count. cpu and
		// memory are declared because Kueue only admits a Workload whose every requested resource
		// is covered, and they are generous so that "pods" stays the binding constraint.
		clusterQueue = utiltestingapi.MakeClusterQueue("default").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
				Resource(corev1.ResourcePods, "4").
				Resource(corev1.ResourceCPU, "100").
				Resource(corev1.ResourceMemory, "100Gi").
				Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("default", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
	})

	ginkgo.It("Should support executor scale-up and scale-down", func() {
		sparkApp, initialSlice := createElasticSparkApp(3)

		ginkgo.By("the driver starts with the initial executor, which keeps the admitted slice")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning, sparkv1beta2.ExecutorStateRunning)
		gomega.Consistently(func(g gomega.Gomega) {
			list := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			g.Expect(list.Items).Should(gomega.HaveLen(1))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("the driver adds 2 executors, and a new slice for 3 executors replaces the admitted one")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning,
			sparkv1beta2.ExecutorStateRunning, sparkv1beta2.ExecutorStatePending, sparkv1beta2.ExecutorStatePending)
		scaleUpSlice := expectAdmittedSlice(3)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(initialSlice), initialSlice)).Should(gomega.Succeed())
			g.Expect(initialSlice.Status.Conditions).Should(
				utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadFinished, kueue.WorkloadSliceReplaced))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 4)
		expectSuspended(sparkApp, false)

		ginkgo.By("the driver removes an idle executor, and the admitted slice shrinks in place")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning,
			sparkv1beta2.ExecutorStateRunning, sparkv1beta2.ExecutorStateCompleted, sparkv1beta2.ExecutorStateRunning)
		expectExecutorCount(scaleUpSlice, 2)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, scaleUpSlice)
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 3)

		ginkgo.By("the driver removes every executor")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning,
			sparkv1beta2.ExecutorStateCompleted, sparkv1beta2.ExecutorStateCompleted, sparkv1beta2.ExecutorStateCompleted)
		expectExecutorCount(scaleUpSlice, 0)
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 1)

		// Falling back to the initial executors on completion would look like a scale-up,
		// so the active slice would never be finished and the driver's quota would leak.
		ginkgo.By("the SparkApplication completes, and all quota is released")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateCompleted,
			sparkv1beta2.ExecutorStateCompleted, sparkv1beta2.ExecutorStateCompleted, sparkv1beta2.ExecutorStateCompleted)
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(scaleUpSlice))
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 0)
	})

	ginkgo.It("Should keep the initial executors while the driver creates them", func() {
		sparkApp := testingsparkapplication.MakeSparkApplication("elastic", ns.Name).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Suspend(true).
			ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
			Queue(localQueue.Name).
			ExecutorInstances(3).
			DynamicAllocation(&sparkv1beta2.DynamicAllocation{Enabled: true, MaxExecutors: new(int32(3))}).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sparkApp)
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, executorPodSetName, 3)

		ginkgo.By("the driver has created only the first executor, and the admitted slice keeps 3")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning, sparkv1beta2.ExecutorStateRunning)
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(initialSlice), initialSlice)).Should(gomega.Succeed())
			g.Expect(initialSlice.Spec.PodSets[1].Count).Should(gomega.Equal(int32(3)))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 4)

		ginkgo.By("the driver has created all executors, and the admitted slice still keeps 3")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning,
			sparkv1beta2.ExecutorStateRunning, sparkv1beta2.ExecutorStateRunning, sparkv1beta2.ExecutorStateRunning)
		expectExecutorCount(initialSlice, 3)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, initialSlice)
	})

	ginkgo.It("Should follow executor pods that the Spark Operator does not report", func() {
		sparkApp, _ := createElasticSparkApp(3)
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning, sparkv1beta2.ExecutorStateRunning)

		ginkgo.By("the driver adds 2 executors beyond the operator's tracking limit")
		setExecutorPodPhase(ctx, k8sClient, sparkApp, "elastic-exec-1001", corev1.PodPending)
		setExecutorPodPhase(ctx, k8sClient, sparkApp, "elastic-exec-1002", corev1.PodPending)
		scaleUpSlice := expectAdmittedSlice(3)
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 4)

		ginkgo.By("the untracked executors complete, and the admitted slice shrinks in place")
		setExecutorPodPhase(ctx, k8sClient, sparkApp, "elastic-exec-1001", corev1.PodSucceeded)
		setExecutorPodPhase(ctx, k8sClient, sparkApp, "elastic-exec-1002", corev1.PodSucceeded)
		expectExecutorCount(scaleUpSlice, 1)
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 2)
	})

	ginkgo.It("Should keep a scale-up pending until there is quota for it", func() {
		sparkApp, _ := createElasticSparkApp(4)

		ginkgo.By("the driver adds 2 executors, and the elastic SparkApplication takes the whole quota")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning,
			sparkv1beta2.ExecutorStateRunning, sparkv1beta2.ExecutorStatePending, sparkv1beta2.ExecutorStatePending)
		admittedSlice := expectAdmittedSlice(3)
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 4)

		ginkgo.By("the driver adds 1 more executor, and its slice stays pending while the admitted slice keeps its quota")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning,
			sparkv1beta2.ExecutorStateRunning, sparkv1beta2.ExecutorStatePending, sparkv1beta2.ExecutorStatePending,
			sparkv1beta2.ExecutorStatePending)
		scaleUpSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, admittedSlice)
		expectExecutorCount(scaleUpSlice, 4)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, scaleUpSlice)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, admittedSlice)
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 4)

		ginkgo.By("raising the pods quota, the new slice is admitted and replaces the old one")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).Should(gomega.Succeed())
			behavioral.SetResourceNominalQuota(clusterQueue, corev1.ResourcePods, "5")
			g.Expect(k8sClient.Update(ctx, clusterQueue)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, scaleUpSlice, executorPodSetName, 4)
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(admittedSlice))
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 5)

		ginkgo.By("deactivating the workload suspends the SparkApplication and keeps its executor instances and gate")
		behavioral.DeactivateWorkload(ctx, k8sClient, client.ObjectKeyFromObject(scaleUpSlice))
		expectSuspended(sparkApp, true)
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sparkApp), sparkApp)).Should(gomega.Succeed())
			g.Expect(sparkApp.Spec.Executor.Instances).Should(gomega.Equal(new(int32(1))))
			g.Expect(sparkApp.Spec.Executor.Template.Spec.SchedulingGates).Should(
				gomega.ContainElement(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should ungate only the executors that the admitted slice accounts for", func() {
		sparkApp, initialSlice := createElasticSparkApp(3)

		ginkgo.By("the driver creates 2 executors while the admitted slice accounts for 1")
		executors := []*corev1.Pod{
			createExecutorPod(ctx, k8sClient, sparkApp, "elastic-exec-1"),
			createExecutorPod(ctx, k8sClient, sparkApp, "elastic-exec-2"),
		}

		ginkgo.By("one executor is ungated and the other stays gated")
		gomega.Eventually(countGatedExecutors, behavioral.Timeout, behavioral.Interval).WithArguments(executors).Should(gomega.Equal(1))
		gomega.Consistently(countGatedExecutors, behavioral.ConsistentDuration, behavioral.ShortInterval).WithArguments(executors).Should(gomega.Equal(1))

		ginkgo.By("the Spark Operator reports both executors, and a new slice for 2 executors is admitted")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning,
			sparkv1beta2.ExecutorStateRunning, sparkv1beta2.ExecutorStatePending)
		scaleUpSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, initialSlice)
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, scaleUpSlice, executorPodSetName, 2)

		ginkgo.By("both executors are ungated")
		gomega.Eventually(countGatedExecutors, behavioral.Timeout, behavioral.Interval).WithArguments(executors).Should(gomega.Equal(0))
	})

	ginkgo.It("Should admit a pending workload once a scale-down frees quota", func() {
		sparkApp, _ := createElasticSparkApp(3)

		ginkgo.By("the driver adds 2 executors, and the elastic SparkApplication takes the whole quota")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning,
			sparkv1beta2.ExecutorStateRunning, sparkv1beta2.ExecutorStatePending, sparkv1beta2.ExecutorStatePending)
		scaleUpSlice := expectAdmittedSlice(3)
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 4)

		ginkgo.By("another SparkApplication stays pending")
		otherApp := testingsparkapplication.MakeSparkApplication("other", ns.Name).
			Queue(localQueue.Name).
			ExecutorInstances(1).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, otherApp)
		otherWlKey := client.ObjectKey{
			Namespace: ns.Name,
			Name:      workloadsparkapplication.GetWorkloadNameForSparkApplication(otherApp.Name, otherApp.UID),
		}
		behavioral.ExpectWorkloadsToBePendingByKeys(ctx, k8sClient, otherWlKey)
		expectSuspended(otherApp, true)

		ginkgo.By("the driver removes 2 executors, and the freed quota admits the other SparkApplication")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning,
			sparkv1beta2.ExecutorStateRunning, sparkv1beta2.ExecutorStateCompleted, sparkv1beta2.ExecutorStateCompleted)
		expectExecutorCount(scaleUpSlice, 1)
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, otherWlKey)
		expectSuspended(otherApp, false)
		behavioral.ExpectClusterQueueResourceUsage(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourcePods, 4)
	})

	ginkgo.It("Should suspend a running elastic SparkApplication when the executor template no longer fits", func() {
		ginkgo.By("shrinking the CPU quota so a larger executor request cannot be admitted")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).Should(gomega.Succeed())
			behavioral.SetResourceNominalQuota(clusterQueue, corev1.ResourceCPU, "2")
			g.Expect(k8sClient.Update(ctx, clusterQueue)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		sparkApp := testingsparkapplication.MakeSparkApplication("elastic", ns.Name).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Suspend(true).
			ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
			Queue(localQueue.Name).
			ExecutorInstances(1).
			ExecutorCoreRequest("500m").
			DynamicAllocation(&sparkv1beta2.DynamicAllocation{Enabled: true, MaxExecutors: new(int32(1))}).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sparkApp)
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, executorPodSetName, 1)
		expectSuspended(sparkApp, false)

		ginkgo.By("the driver is running under the admitted slice")
		setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning, sparkv1beta2.ExecutorStateRunning)

		ginkgo.By("the executor core request grows past the quota")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sparkApp), sparkApp)).Should(gomega.Succeed())
			sparkApp.Spec.Executor.CoreRequest = new("2")
			g.Expect(k8sClient.Update(ctx, sparkApp)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the SparkApplication is suspended and a workload for the new request stays pending")
		wantCPU := resource.MustParse("2")
		var replacement *kueue.Workload
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sparkApp), sparkApp)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(sparkApp.Spec.Suspend, false)).Should(gomega.BeTrue())

			list := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, list, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			found := activeWorkloadWithExecutorCPU(list.Items, wantCPU)
			g.Expect(found).ShouldNot(gomega.BeNil())
			g.Expect(workload.IsAdmitted(found)).Should(gomega.BeFalse())
			replacement = found
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sparkApp), sparkApp)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(sparkApp.Spec.Suspend, false)).Should(gomega.BeTrue())
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(replacement), replacement)).Should(gomega.Succeed())
			g.Expect(workload.IsAdmitted(replacement)).Should(gomega.BeFalse())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.When("ElasticJobsViaWorkloadSlicesForSparkApplication is disabled", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesForSparkApplication, false)
			fwk.StopManager(ctx)
			fwk.StartManager(ctx, cfg, managerAndSchedulerSetup(false))
		})

		ginkgo.It("Should follow executor pods that the Spark Operator does not report", func() {
			sparkApp, _ := createElasticSparkApp(3)

			ginkgo.By("the Spark Operator reports 2 executors and the controller reconciles them")
			setAppStatus(ctx, k8sClient, sparkApp, sparkv1beta2.ApplicationStateRunning,
				sparkv1beta2.ExecutorStateRunning, sparkv1beta2.ExecutorStateRunning)
			expectAdmittedSlice(2)
			executors := []*corev1.Pod{
				{Namespace: ns.Name, Name: sparkApp.Name + "-exec-1"},
				{Namespace: ns.Name, Name: sparkApp.Name + "-exec-2"},
			}
			// Both executors are ungated only once the controller has processed the status, so
			// no reconcile is pending when the untracked executor appears below.
			gomega.Eventually(countGatedExecutors, behavioral.Timeout, behavioral.Interval).WithArguments(executors).Should(gomega.Equal(0))

			ginkgo.By("the driver adds an executor beyond the operator's tracking limit")
			setExecutorPodPhase(ctx, k8sClient, sparkApp, "elastic-exec-1001", corev1.PodPending)

			ginkgo.By("only the executor Pod watch can make the controller account for it")
			expectAdmittedSlice(3)
		})
	})
})
