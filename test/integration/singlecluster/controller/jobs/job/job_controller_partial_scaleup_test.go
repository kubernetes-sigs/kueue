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
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workload"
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
		// initial workload is admitted in full - initial creation is never partially admitted
		// (Non-Goal).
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
		// MinCount is copied forward from the previous slice's MinCount, which for the initial
		// slice is the Job's initial parallelism.
		gomega.Expect(partialSlice.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(5))))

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
		gomega.Expect(probe.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(5))))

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

	ginkgo.It("Should follow a scale-down below minCount while a scale-up probe is pending", func() {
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
		gomega.Expect(probe.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(5))))
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, probe)

		ginkgo.By("scaling the job down to 2 replicas, below the probe's minCount of 5")
		scaleJob(testJob, 2)

		ginkgo.By("the probe follows the job down and replaces the partially-admitted slice")
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, probe, kueue.DefaultPodSetName, 2)
		gomega.Expect(probe.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(2))))
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(partialSlice))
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
		// MinCount is copied forward from the previous slice's MinCount, which for the initial
		// slice is the Job's initial parallelism.
		gomega.Expect(partialSlice.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(5))))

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

	// scaleUpToPartialSlice creates a Job at 5 replicas and scales it to 10.
	// It returns the slice admitted with 7 of the 10 replicas and its pending scale-up probe.
	scaleUpToPartialSlice := func(name string) (*batchv1.Job, *kueue.Workload, *kueue.Workload) {
		testJob := testingjob.MakeJob(name, ns.Name).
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
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))

		scaleJob(testJob, 10)
		partialSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, initialSlice)
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, partialSlice, kueue.DefaultPodSetName, 7)
		probe := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, partialSlice)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, probe)
		return testJob, partialSlice, probe
	}

	// expectDeactivationCancelsProbe deactivates the admitted slice of testJob, whose scale-up probe is pending.
	// The probe is deleted and not created again, the job stops, and no workload of the job holds quota.
	// The slice is not finished, so it can be reactivated.
	expectDeactivationCancelsProbe := func(testJob *batchv1.Job, slice, probe *kueue.Workload) {
		ginkgo.GinkgoHelper()
		ginkgo.By("deactivating the admitted slice")
		behavioral.DeactivateWorkload(ctx, k8sClient, client.ObjectKeyFromObject(slice))
		gomega.Eventually(func(g gomega.Gomega) {
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), wl)).Should(gomega.Succeed())
			g.Expect(wl.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
				kueue.WorkloadEvicted, kueue.WorkloadDeactivated))
			g.Expect(wl.Status.Admission).Should(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, probe, false)

		ginkgo.By("the job stays suspended, no probe is created again, and no slice of the job holds quota")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			g.Expect(testJob.Spec.Suspend).Should(gomega.Equal(new(true)))
			wls := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, wls, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			nonFinished := behavioral.FindNonFinishedWorkloads(wls.Items)
			g.Expect(nonFinished).Should(gomega.HaveLen(1))
			g.Expect(nonFinished[0].Name).Should(gomega.Equal(slice.Name))
			g.Expect(nonFinished[0].Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))
		}, 5*behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("the deactivated slice is not finished, so it can be reactivated")
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), slice)).Should(gomega.Succeed())
		gomega.Expect(slice.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
	}

	reactivate := func(slice *kueue.Workload) {
		ginkgo.GinkgoHelper()
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), slice)).Should(gomega.Succeed())
			slice.Spec.Active = new(true)
			g.Expect(k8sClient.Update(ctx, slice)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}

	ginkgo.It("Should not admit the pending scale-up probe of a deactivated slice", func() {
		testJob, partialSlice, probe := scaleUpToPartialSlice("deactivated")
		expectDeactivationCancelsProbe(testJob, partialSlice, probe)

		ginkgo.By("reactivating the slice starts the job again")
		reactivate(partialSlice)
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, partialSlice, kueue.DefaultPodSetName, 7)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))
	})

	ginkgo.It("Should not admit the pending atomic scale-up probe of a deactivated slice", func() {
		testJob := testingjob.MakeJob("deactivated-atomic", ns.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			SetAnnotation(constants.ElasticJobScaleUpStrategyAnnotationKey, constants.ElasticJobScaleUpStrategyAtomic).
			Indexed(true).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Request(corev1.ResourceCPU, "1").
			Parallelism(5).
			Completions(5).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, testJob)
		slice := &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]
		behavioral.ExpectPodSetAdmittedCount(ctx, k8sClient, slice, kueue.DefaultPodSetName, 5)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(testJob))

		ginkgo.By("scaling the job to 10 replicas, which do not fit in the 7 CPUs and are not admitted partially")
		scaleJob(testJob, 10)
		probe := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, slice)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, probe)

		expectDeactivationCancelsProbe(testJob, slice, probe)

		// The evicted slice holds no quota, so the job reconciler resizes it in place, as it does for any pending elastic job.
		// No new slice is created for this resize.
		ginkgo.By("the deactivated slice is resized in place to the job's 10 replicas")
		gomega.Eventually(func(g gomega.Gomega) {
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(slice), wl)).Should(gomega.Succeed())
			g.Expect(workload.IsActive(wl)).Should(gomega.BeFalse())
			g.Expect(wl.Status.Admission).Should(gomega.BeNil())
			i := slices.IndexFunc(wl.Spec.PodSets, func(ps kueue.PodSet) bool { return ps.Name == kueue.DefaultPodSetName })
			g.Expect(i).ShouldNot(gomega.Equal(-1))
			g.Expect(wl.Spec.PodSets[i].Count).Should(gomega.Equal(int32(10)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("raising the quota to 10 CPUs and reactivating the slice starts the job again with 10 replicas")
		behavioral.UpdateClusterQueueResourceNominalQuota(ctx, k8sClient, clusterQueue, corev1.ResourceCPU, "10")
		reactivate(slice)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			g.Expect(testJob.Spec.Suspend).Should(gomega.Equal(new(false)))
			wls := &kueue.WorkloadList{}
			g.Expect(k8sClient.List(ctx, wls, client.InNamespace(ns.Name))).Should(gomega.Succeed())
			nonFinished := behavioral.FindNonFinishedWorkloads(wls.Items)
			g.Expect(nonFinished).Should(gomega.HaveLen(1))
			wl := &nonFinished[0]
			g.Expect(workload.IsActive(wl)).Should(gomega.BeTrue())
			i := slices.IndexFunc(wl.Spec.PodSets, func(ps kueue.PodSet) bool { return ps.Name == kueue.DefaultPodSetName })
			g.Expect(i).ShouldNot(gomega.Equal(-1))
			g.Expect(wl.Spec.PodSets[i].Count).Should(gomega.Equal(int32(10)))
			g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
			assignments := wl.Status.Admission.PodSetAssignments
			j := slices.IndexFunc(assignments, func(psa kueue.PodSetAssignment) bool { return psa.Name == kueue.DefaultPodSetName })
			g.Expect(j).ShouldNot(gomega.Equal(-1))
			g.Expect(assignments[j].Count).Should(gomega.Equal(new(int32(10))))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should start the job on the scale-up probe readmitted after its slice was preempted", func() {
		testJob, partialSlice, probe := scaleUpToPartialSlice("preempted")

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

		ginkgo.By("the probe stays pending while only 4 CPUs are free, below its minCount of 5")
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

	ginkgo.It("Should keep the lowered minimum in the new workload slice when a partial Job scales up after scaling below its minimum", func() {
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
		gomega.Expect(wl.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(4))))

		ginkgo.By("scaling the admitted Job from four pods to one")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testJob), testJob)).Should(gomega.Succeed())
			testJob.Spec.Parallelism = new(int32(1))
			g.Expect(k8sClient.Update(ctx, testJob)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		// The scale-up copies the minimum from the slice in the manager's cache. Wait there, or
		// a stale cached slice makes the new slice inherit the old minimum of four.
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(managerClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
			g.Expect(wl.Spec.PodSets[0].Count).Should(gomega.Equal(int32(1)))
			g.Expect(wl.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(1))))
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
		gomega.Expect(newSlice.Spec.PodSets[0].MinCount).Should(gomega.Equal(new(int32(1))))
	})
})
