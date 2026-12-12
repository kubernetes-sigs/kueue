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
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/component-base/metrics/testutil"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("Job controller reclaim with partial admission", ginkgo.Label("job:batch", "area:jobs"), func() {
	var (
		ns             *corev1.Namespace
		resourceFlavor *kueue.ResourceFlavor
		clusterQueue   *kueue.ClusterQueue
		localQueue     *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		configuration := &config.Configuration{}
		configuration.Metrics.EnableClusterQueueResources = true
		fwk.StartManagerForSpec(ctx, cfg, managerAndControllersSetup(false, true, configuration))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "partial-admission-reclaim-")
		resourceFlavor = utiltestingapi.MakeResourceFlavor("partial-admission-reclaim").Obj()
		behavioral.MustCreate(ctx, k8sClient, resourceFlavor)
		clusterQueue = utiltestingapi.MakeClusterQueue("partial-admission-reclaim").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
				Resource(corev1.ResourceCPU, "9").Obj()).Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)
		localQueue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
	})

	ginkgo.It("Should reclaim only quota no longer needed by a partially admitted Job", func() {
		// Regression for issue 3141: reclaimable Pods use the original PodSet
		// count, while partial admission limits how many Pods can run at once.
		ginkgo.By("admitting a small Job before partially admitting a larger Job")
		smallJob := testingjob.MakeJob("small", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Parallelism(3).Completions(3).
			Request(corev1.ResourceCPU, "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, smallJob)
		smallWorkloadKey := client.ObjectKey{
			Namespace: ns.Name,
			Name:      workloadjob.GetWorkloadNameForJob(smallJob.Name, smallJob.UID),
		}
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, smallWorkloadKey)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(smallJob))
		behavioral.ExpectCQResourceReservations(clusterQueue, resourceFlavor.Name, string(corev1.ResourceCPU), 3)
		behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)

		bigJob := testingjob.MakeJob("big", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Parallelism(9).Completions(9).
			CompletionMode(batchv1.NonIndexedCompletion).
			SetAnnotation(workloadjob.JobMinParallelismAnnotation, "3").
			Request(corev1.ResourceCPU, "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, bigJob)
		bigJobKey := client.ObjectKeyFromObject(bigJob)
		bigWorkloadKey := client.ObjectKey{
			Namespace: ns.Name,
			Name:      workloadjob.GetWorkloadNameForJob(bigJob.Name, bigJob.UID),
		}
		bigWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, bigJobKey, bigJob)).To(gomega.Succeed())
			g.Expect(bigJob.Spec.Suspend).To(gomega.Equal(new(false)))
			g.Expect(bigJob.Spec.Parallelism).To(gomega.Equal(new(int32(6))))
			g.Expect(k8sClient.Get(ctx, bigWorkloadKey, bigWorkload)).To(gomega.Succeed())
			g.Expect(bigWorkload.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
			g.Expect(bigWorkload.Spec.PodSets).To(gomega.HaveLen(1))
			g.Expect(bigWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(9)))
			g.Expect(bigWorkload.Spec.PodSets[0].MinCount).To(gomega.Equal(new(int32(3))))
			g.Expect(bigWorkload.Status.Admission).To(gomega.BeComparableTo(&kueue.Admission{
				ClusterQueue: kueue.ClusterQueueReference(clusterQueue.Name),
				PodSetAssignments: []kueue.PodSetAssignment{{
					Name:          kueue.DefaultPodSetName,
					Count:         new(int32(6)),
					Flavors:       map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: kueue.ResourceFlavorReference(resourceFlavor.Name)},
					ResourceUsage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("6")},
				}},
			}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		admission := bigWorkload.Status.Admission.DeepCopy()
		behavioral.ExpectCQResourceReservations(clusterQueue, resourceFlavor.Name, string(corev1.ResourceCPU), 9)
		behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)

		ginkgo.By("queueing a third Job while all nine CPUs are reserved")
		thirdJob := testingjob.MakeJob("third", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Parallelism(1).Completions(1).
			Request(corev1.ResourceCPU, "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, thirdJob)
		thirdJobKey := client.ObjectKeyFromObject(thirdJob)
		thirdWorkloadKey := client.ObjectKey{
			Namespace: ns.Name,
			Name:      workloadjob.GetWorkloadNameForJob(thirdJob.Name, thirdJob.UID),
		}
		thirdWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, thirdWorkloadKey, thirdWorkload)).To(gomega.Succeed())
			g.Expect(thirdWorkload.Status.Conditions).To(utiltesting.HaveConditionStatusFalseAndReason(kueue.WorkloadQuotaReserved, kueue.WorkloadQuotaReservedReasonWaitingForQuota))
			g.Expect(k8sClient.Get(ctx, thirdJobKey, thirdJob)).To(gomega.Succeed())
			g.Expect(thirdJob.Spec.Suspend).To(gomega.Equal(new(true)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)

		ginkgo.By("retaining all six CPUs for the big Job after only one completion")
		pendingAttempts := metrics.AdmissionAttemptsTotal.WithLabelValues(string(metrics.AdmissionResultInadmissible), roletracker.RoleStandalone)
		attemptsBeforeProgress, err := testutil.GetCounterMetricValue(pendingAttempts)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, bigJobKey, bigJob)).To(gomega.Succeed())
			bigJob.Status.Succeeded = 1
			g.Expect(k8sClient.Status().Update(ctx, bigJob)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, bigWorkloadKey, bigWorkload)).To(gomega.Succeed())
			g.Expect(bigWorkload.Status.ReclaimablePods).To(gomega.Equal([]kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		// The reclaimable update refreshes the scheduler cache and requeues the
		// waiting Workload. Observe another scheduling attempt before checking
		// that the third Job stays suspended despite that progress.
		gomega.Eventually(func(g gomega.Gomega) {
			attempts, err := testutil.GetCounterMetricValue(pendingAttempts)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(attempts).To(gomega.BeNumerically(">", attemptsBeforeProgress))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
		behavioral.ExpectCQResourceReservations(clusterQueue, resourceFlavor.Name, string(corev1.ResourceCPU), 9)
		// ClusterQueue status is batched independently of reservation metrics.
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
			g.Expect(clusterQueue.Status.FlavorsUsage).To(gomega.BeComparableTo([]kueue.FlavorUsage{{
				Name: kueue.ResourceFlavorReference(resourceFlavor.Name),
				Resources: []kueue.ResourceUsage{{
					Name: corev1.ResourceCPU, Total: resource.MustParse("9"), Borrowed: resource.MustParse("0"),
				}},
			}}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, thirdJobKey, thirdJob)).To(gomega.Succeed())
			g.Expect(thirdJob.Spec.Suspend).To(gomega.Equal(new(true)))
			g.Expect(k8sClient.Get(ctx, thirdWorkloadKey, thirdWorkload)).To(gomega.Succeed())
			g.Expect(thirdWorkload.Status.Admission).To(gomega.BeNil())
			g.Expect(k8sClient.Get(ctx, bigWorkloadKey, bigWorkload)).To(gomega.Succeed())
			g.Expect(bigWorkload.Status.ReclaimablePods).To(gomega.Equal([]kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}}))
			g.Expect(bigWorkload.Status.Admission).To(gomega.BeComparableTo(admission))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
			g.Expect(clusterQueue.Status.FlavorsUsage).To(gomega.BeComparableTo([]kueue.FlavorUsage{{
				Name: kueue.ResourceFlavorReference(resourceFlavor.Name),
				Resources: []kueue.ResourceUsage{{
					Name: corev1.ResourceCPU, Total: resource.MustParse("9"), Borrowed: resource.MustParse("0"),
				}},
			}}))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("admitting the third Job once the big Job has only five completions left")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, bigJobKey, bigJob)).To(gomega.Succeed())
			bigJob.Status.Succeeded = 4
			g.Expect(k8sClient.Status().Update(ctx, bigJob)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, bigWorkloadKey, bigWorkload)).To(gomega.Succeed())
			g.Expect(bigWorkload.Status.ReclaimablePods).To(gomega.Equal([]kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 4}}))
			g.Expect(bigWorkload.Status.Admission).To(gomega.BeComparableTo(admission))
			g.Expect(bigWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(9)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, thirdWorkloadKey)
		behavioral.ExpectJobUnsuspended(ctx, k8sClient, thirdJobKey)
		behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
		behavioral.ExpectCQResourceReservations(clusterQueue, resourceFlavor.Name, string(corev1.ResourceCPU), 9)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
			g.Expect(clusterQueue.Status.FlavorsUsage).To(gomega.BeComparableTo([]kueue.FlavorUsage{{
				Name: kueue.ResourceFlavorReference(resourceFlavor.Name),
				Resources: []kueue.ResourceUsage{{
					Name: corev1.ResourceCPU, Total: resource.MustParse("9"), Borrowed: resource.MustParse("0"),
				}},
			}}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("retaining just one CPU for the big Job without changing its admission")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, bigJobKey, bigJob)).To(gomega.Succeed())
			bigJob.Status.Succeeded = 8
			g.Expect(k8sClient.Status().Update(ctx, bigJob)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, bigWorkloadKey, bigWorkload)).To(gomega.Succeed())
			g.Expect(bigWorkload.Status.ReclaimablePods).To(gomega.Equal([]kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 8}}))
			g.Expect(bigWorkload.Status.Admission).To(gomega.BeComparableTo(admission))
			g.Expect(bigWorkload.Spec.PodSets[0].Count).To(gomega.Equal(int32(9)))
			g.Expect(k8sClient.Get(ctx, bigJobKey, bigJob)).To(gomega.Succeed())
			g.Expect(bigJob.Spec.Suspend).To(gomega.Equal(new(false)))
			g.Expect(bigJob.Spec.Parallelism).To(gomega.Equal(new(int32(6))))
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
			g.Expect(clusterQueue.Status.FlavorsUsage).To(gomega.BeComparableTo([]kueue.FlavorUsage{{
				Name: kueue.ResourceFlavorReference(resourceFlavor.Name),
				Resources: []kueue.ResourceUsage{{
					Name: corev1.ResourceCPU, Total: resource.MustParse("5"), Borrowed: resource.MustParse("0"),
				}},
			}}))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectCQResourceReservations(clusterQueue, resourceFlavor.Name, string(corev1.ResourceCPU), 5)
	})
})
