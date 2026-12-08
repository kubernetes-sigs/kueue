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

package job

import (
	"slices"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Job with partial replica scale-up for elastic jobs", ginkgo.Label("job:batch", "area:jobs"), func() {
	var (
		ns             *corev1.Namespace
		resourceFlavor *kueue.ResourceFlavor
		clusterQueue   *kueue.ClusterQueue
		localQueue     *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, true)
		fwk.StartManagerForSpec(ctx, cfg, managerAndControllersSetup(false, true, nil,
			jobframework.WithWaitForPodsReady(&configapi.WaitForPodsReady{}),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "partial-scaleup-")

		resourceFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("default").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).Resource(corev1.ResourceCPU, "7").Obj()).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
			}).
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

	// scaleJob emulates an external actor scaling an Elastic Indexed Job, where both fields must
	// stay equal to grow past .spec.completions; Kueue itself never touches them.
	scaleJob := func(job *batchv1.Job, replicas int32) {
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), job)).Should(gomega.Succeed())
			job.Spec.Parallelism = new(replicas)
			job.Spec.Completions = new(replicas)
			g.Expect(k8sClient.Update(ctx, job)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}

	ginkgo.It("Should partially admit a batch Job scale-up when quota is insufficient", func() {
		testJob := testingjob.MakeJob("foo", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			Indexed(true).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(5).
			Completions(5).
			Obj()

		// -------------------------------------------------------------------------------------
		// KEP Step 0: job creation at 5 replicas, which fits under the 7-pod quota, so the
		// initial workload is admitted in full.
		// -------------------------------------------------------------------------------------
		ginkgo.By("creating the job with 5 replicas")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		ginkgo.By("admitting the job's workload fully")
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		gomega.Expect(initialSlice.Spec.PodSets).Should(gomega.HaveLen(1))
		gomega.Expect(initialSlice.Spec.PodSets[0].Count).Should(gomega.Equal(int32(5)))
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, kueue.DefaultPodSetName, 5)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))

		// -------------------------------------------------------------------------------------
		// KEP Step 1: scale up from 5 to 10. The full request (10 pods) exceeds the 7-pod
		// quota, so instead of being rejected outright the scale-up is admitted partially, up
		// to the available quota.
		// -------------------------------------------------------------------------------------
		ginkgo.By("scaling the job to 10 replicas")
		scaleJob(testJob, 10)

		ginkgo.By("a new workload slice replaces the admitted one, requesting the full 10 replicas")
		partialSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, initialSlice)
		gomega.Expect(partialSlice.Spec.PodSets[0].Count).Should(gomega.Equal(int32(10)))
		gomega.Expect(partialSlice.Spec.PodSets[0].MinCount).Should(gomega.BeNil())

		ginkgo.By("only 7 of the 10 requested replicas fit the quota")
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, partialSlice, kueue.DefaultPodSetName, 7)

		ginkgo.By("the old (pre-scale-up) slice is finished")
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(initialSlice))

		// Alongside the partially-admitted slice, a probe workload is created for the full
		// request. It is what lets the remaining replicas be admitted later, with no further
		// scale event.
		ginkgo.By("a scale-up probe workload is created for the full 10 replicas")
		probe := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, partialSlice)
		gomega.Expect(probe.Spec.PodSets[0].Count).Should(gomega.Equal(int32(10)))
		gomega.Expect(probe.Spec.PodSets[0].MinCount).Should(gomega.BeNil())

		ginkgo.By("the probe workload stays pending while the quota is exhausted")
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, probe)

		// -------------------------------------------------------------------------------------
		// KEP Step 2: capacity appears and the probe is admitted opportunistically, replacing
		// the partially-admitted slice.
		// -------------------------------------------------------------------------------------
		ginkgo.By("raising the ClusterQueue's CPU quota from 7 to 10")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).Should(gomega.Succeed())
			behavioral.SetResourceNominalQuota(clusterQueue, corev1.ResourceCPU, "10")
			g.Expect(k8sClient.Update(ctx, clusterQueue)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the probe workload is admitted with the full 10 replicas")
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, probe, kueue.DefaultPodSetName, 10)

		ginkgo.By("the partially-admitted slice is finished, having been replaced by the probe")
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(partialSlice))
	})

	ginkgo.It("Should follow a scale-down below the admitted count while a scale-up probe is pending", func() {
		testJob := testingjob.MakeJob("foo", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			Indexed(true).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(5).
			Completions(5).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, testJob)
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, kueue.DefaultPodSetName, 5)

		ginkgo.By("scaling the job to 10 replicas, of which 7 fit the quota")
		scaleJob(testJob, 10)
		partialSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, initialSlice)
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, partialSlice, kueue.DefaultPodSetName, 7)
		probe := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, partialSlice)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, probe)

		ginkgo.By("scaling the job down to 2 replicas, below the 7 admitted ones")
		scaleJob(testJob, 2)

		ginkgo.By("the probe follows the job down and replaces the partially-admitted slice")
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, probe, kueue.DefaultPodSetName, 2)
		gomega.Expect(probe.Spec.PodSets[0].MinCount).Should(gomega.BeNil())
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(partialSlice))
	})

	ginkgo.It("Should partially admit the initial workload down to the minimum start count", func() {
		testJob := testingjob.MakeJob("foo", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			PodAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "3").
			Indexed(true).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(10).
			Completions(10).
			Obj()

		ginkgo.By("creating the job with 10 replicas, more than the 7-pod quota")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		ginkgo.By("the initial workload is admitted with the 7 replicas that fit")
		// The scale-up probe for the full request can appear right after the admission, so the
		// initial workload is the one that replaces no other slice.
		wl := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			wls := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, wls, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			idx := slices.IndexFunc(wls.Items, func(w kueue.Workload) bool {
				_, found := w.Annotations[workloadslicing.WorkloadSliceReplacementFor]
				return !found
			})
			g.Expect(idx).ShouldNot(gomega.Equal(-1))
			wl = &wls.Items[idx]
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(wl.Annotations).Should(gomega.HaveKeyWithValue(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial))
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, wl, kueue.DefaultPodSetName, 7)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))
	})

	ginkgo.It("Should keep the initial workload all-or-nothing without a minimum start count", func() {
		testJob := testingjob.MakeJob("foo", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			Indexed(true).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(10).
			Completions(10).
			Obj()

		ginkgo.By("creating the job with 10 replicas, more than the 7-pod quota")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		ginkgo.By("the initial workload is not admitted")
		wl := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, client.ObjectKeyFromObject(wl), metav1.Condition{
			Type:   kueue.WorkloadQuotaReserved,
			Status: metav1.ConditionFalse,
			Reason: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
		})
	})

	ginkgo.It("Should keep a scale-up all-or-nothing after the Job switches from the partial to the atomic strategy", func() {
		testJob := testingjob.MakeJob("foo", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			PodAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "3").
			Indexed(true).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(5).
			Completions(5).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, testJob)
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, kueue.DefaultPodSetName, 5)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))

		ginkgo.By("switching the job to the atomic strategy and scaling it to 10 replicas")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Annotations[constants.ElasticJobScaleUpStrategyAnnotationKey] = constants.ElasticJobScaleUpStrategyAtomic
			testJob.Spec.Parallelism = new(int32(10))
			testJob.Spec.Completions = new(int32(10))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the new workload slice has no partial strategy and is not admitted with the 7 replicas that fit")
		newSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, initialSlice)
		gomega.Expect(newSlice.Annotations).ShouldNot(gomega.HaveKey(constants.ElasticJobScaleUpStrategyAnnotationKey))
		behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, client.ObjectKeyFromObject(newSlice), metav1.Condition{
			Type:   kueue.WorkloadQuotaReserved,
			Status: metav1.ConditionFalse,
			Reason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		})
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, initialSlice)
	})

	ginkgo.It("Should keep the first admission all-or-nothing when a pending Job scales up", func() {
		// The ClusterQueue starts with a 7-pod quota and is only raised below, so a
		// quota update Kueue has not observed yet can only delay the admission.
		testJob := testingjob.MakeJob("foo", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			Indexed(true).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(8).
			Completions(8).
			Obj()

		ginkgo.By("creating the job with 8 replicas, more than the 7-pod quota")
		behavioral.MustCreate(ctx, k8sClient, testJob)
		wl := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)

		ginkgo.By("scaling the pending job up to 10 replicas")
		scaleJob(testJob, 10)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.Equal(int32(10)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("raising the ClusterQueue's CPU quota to 9, which fits the old target but not the new one")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).Should(gomega.Succeed())
			behavioral.SetResourceNominalQuota(clusterQueue, corev1.ResourceCPU, "9")
			g.Expect(k8sClient.Update(ctx, clusterQueue)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("waiting for the scheduler to evaluate the workload against the 9-pod quota")
		// The ClusterQueue update requeues the pending workload, and the scheduler
		// reports the capacity it used in the QuotaReserved condition.
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
			cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
			g.Expect(cond).NotTo(gomega.BeNil())
			g.Expect(cond.Message).Should(gomega.ContainSubstring("> maximum capacity (9)"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the initial workload is not admitted partially")
		// The scheduler now uses the 9-pod quota, so a partial admission against
		// it would show up here.
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Admission).Should(gomega.BeNil())
		}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("raising the ClusterQueue's CPU quota to 10")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).Should(gomega.Succeed())
			behavioral.SetResourceNominalQuota(clusterQueue, corev1.ResourceCPU, "10")
			g.Expect(k8sClient.Update(ctx, clusterQueue)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the initial workload is admitted with all 10 replicas")
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, wl, kueue.DefaultPodSetName, 10)
	})

	ginkgo.DescribeTable("Should partially admit a scale-up of parallelism alone, below completions, when quota is insufficient", func(indexed bool) {
		testJob := testingjob.MakeJob("baz", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			Indexed(indexed).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(5).
			Completions(50).
			Obj()

		ginkgo.By("creating the job with 5 replicas")
		behavioral.MustCreate(ctx, k8sClient, testJob)

		ginkgo.By("admitting the job's workload fully")
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		gomega.Expect(initialSlice.Spec.PodSets[0].Count).Should(gomega.Equal(int32(5)))
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, kueue.DefaultPodSetName, 5)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))

		ginkgo.By("scaling parallelism alone to 10, leaving completions at 50 untouched")

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(10))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("a new workload slice replaces the admitted one, requesting the full 10 replicas")
		partialSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, initialSlice)
		gomega.Expect(partialSlice.Spec.PodSets[0].Count).Should(gomega.Equal(int32(10)))
		gomega.Expect(partialSlice.Spec.PodSets[0].MinCount).Should(gomega.BeNil())

		ginkgo.By("only 7 of the 10 requested replicas fit the quota")
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, partialSlice, kueue.DefaultPodSetName, 7)

		ginkgo.By("the old (pre-scale-up) slice is finished")
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(initialSlice))
	},
		ginkgo.Entry("NonIndexed", false),
		ginkgo.Entry("Indexed", true),
	)

	ginkgo.It("Should report PodsReady once the granted pod count is reached, not the full scale-up target", func() {
		testJob := testingjob.MakeJob("bar", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			Indexed(true).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(3).
			Completions(3).
			Obj()

		ginkgo.By("creating and fully admitting the job at 3 replicas")
		behavioral.MustCreate(ctx, k8sClient, testJob)
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, kueue.DefaultPodSetName, 3)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))

		ginkgo.By("scaling the job to 10 replicas, which only partially fits the 7-pod quota")
		scaleJob(testJob, 10)
		partialSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, initialSlice)
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, partialSlice, kueue.DefaultPodSetName, 7)

		ginkgo.By("the old (pre-scale-up) slice is finished")
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(initialSlice))

		jobKey := client.ObjectKeyFromObject(testJob)
		wlKey := client.ObjectKeyFromObject(partialSlice)

		ginkgo.By("reporting fewer ready pods than the granted count keeps PodsReady false")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, jobKey, testJob)).Should(gomega.Succeed())
			// Active must be >= Ready: the apiserver rejects a Job status update otherwise.
			testJob.Status.Active = 10
			testJob.Status.Ready = new(int32(6))
			g.Expect(k8sClient.Status().Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		notReady := func(g gomega.Gomega) {
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, wlKey, wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusFalse(kueue.WorkloadPodsReady))
		}
		gomega.Eventually(notReady, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Consistently(notReady, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("reaching the granted count (7), not the full scale-up target (10), reports PodsReady")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, jobKey, testJob)).Should(gomega.Succeed())
			testJob.Status.Active = 10
			testJob.Status.Ready = new(int32(7))
			g.Expect(k8sClient.Status().Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectPodsReadyCondition(ctx, k8sClient, wlKey)
	})

	ginkgo.It("Should start the job on the scale-up probe readmitted after its slice was preempted", func() {
		ginkgo.By("creating a Job at 5 replicas with a minimum start count of 5 and scaling it to 10, of which 7 are admitted")
		testJob := testingjob.MakeJob("preempted", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			PodAnnotation(constants.PodSetPartialScaleUpMinStartCountAnnotation, "5").
			Indexed(true).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(5).
			Completions(5).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, testJob)
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, initialSlice, kueue.DefaultPodSetName, 5)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))

		scaleJob(testJob, 10)
		partialSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, initialSlice)
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, partialSlice, kueue.DefaultPodSetName, 7)
		probe := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, partialSlice)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, probe)

		ginkgo.By("a higher-priority workload preempts the partially admitted slice")
		preemptor := utiltestingapi.MakeWorkload("preemptor", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Priority(1).
			Request(corev1.ResourceCPU, "3").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, preemptor)
		behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, partialSlice)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, preemptor)

		ginkgo.By("the job is suspended on the eviction of its slice")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			g.Expect(testJob.Spec.Suspend).Should(gomega.Equal(new(true)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the probe stays pending while only 4 CPUs are free, below its minimum start count of 5")
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, probe)

		ginkgo.By("the preempted slice is finished while the preemptor still holds quota")
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(partialSlice))

		ginkgo.By("the preemptor finishes, and the probe is admitted with 7 replicas")
		integration.FinishWorkloads(ctx, k8sClient, preemptor)
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, probe, kueue.DefaultPodSetName, 7)

		ginkgo.By("the readmitted slice gets its own pending scale-up probe")
		nextProbe := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, probe)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, nextProbe)

		ginkgo.By("the job starts on the readmitted slice")
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))
	})

	ginkgo.It("Should admit the new workload slice in full when a partial Job scales up after scaling down", func() {
		testJob := testingjob.MakeJob("foo", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(4).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, testJob)
		wl := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, wl, kueue.DefaultPodSetName, 4)
		gomega.Expect(wl.Spec.PodSets[0].MinCount).Should(gomega.BeNil())

		ginkgo.By("scaling the admitted Job from four pods to one")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(1))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		// The scale-up starts from the slice in the manager's cache, so wait there.
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(managerClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.Equal(int32(1)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("scaling the Job from one pod to five")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(5))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		newSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, wl)
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, newSlice, kueue.DefaultPodSetName, 5)
		gomega.Expect(newSlice.Spec.PodSets[0].Count).Should(gomega.Equal(int32(5)))
		gomega.Expect(newSlice.Spec.PodSets[0].MinCount).Should(gomega.BeNil())
	})

	// TODO(#20996): remove in v0.24 alongside the pre-upgrade minCount compatibility shims.
	ginkgo.It("Should scale down an admitted elastic Workload that still carries a pre-upgrade minCount", func() {
		testJob := testingjob.MakeJob("foo", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyPartial).
			Indexed(true).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(10).
			Completions(10).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, testJob)

		wl := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
		wlUID := wl.UID

		ginkgo.By("seeding a pre-upgrade minCount on the pending Workload")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
			wl.Spec.PodSets[0].MinCount = new(int32(5))
			g.Expect(k8sClient.Update(ctx, wl)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(managerClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(5))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("scaling the pending Job to 6 replicas so the Workload fits and gets admitted")
		scaleJob(testJob, 6)
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, wl, kueue.DefaultPodSetName, 6)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))
		gomega.Expect(wl.UID).Should(gomega.Equal(wlUID))
		gomega.Expect(wl.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(5))))

		ginkgo.By("scaling the admitted Job down to 2 replicas, below the stored minCount of 5")
		scaleJob(testJob, 2)

		ginkgo.By("the existing Workload is updated in place with count and minCount lowered to 2")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
			g.Expect(wl.UID).Should(gomega.Equal(wlUID))
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.Equal(int32(2)))
			g.Expect(wl.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(2))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})
