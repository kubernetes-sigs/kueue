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

package jobs

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/kubeversion"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Job Webhook With manageJobsWithoutQueueName enabled", func() {
	var (
		ns          *corev1.Namespace
		unmanagedNs *corev1.Namespace
	)
	ginkgo.BeforeEach(func() {
		discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		serverVersionFetcher = kubeversion.NewServerVersionFetcher(discoveryClient)
		err = serverVersionFetcher.FetchServerVersion()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		unmanagedNsName := "unmanaged-ns-" + rand.String(8)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			job.SetupWebhook,
			jobframework.WithManageJobsWithoutQueueName(true),
			jobframework.WithManagedJobsNamespaceSelector(behavioral.NewNamespaceSelectorExcluding(unmanagedNsName)),
			jobframework.WithKubeServerVersion(serverVersionFetcher),
		))
		unmanagedNs = utiltesting.MakeNamespace(unmanagedNsName)
		behavioral.MustCreate(ctx, k8sClient, unmanagedNs)
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "job-")
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, unmanagedNs)).To(gomega.Succeed())
	})

	ginkgo.It("checking the workload is not created when JobMinParallelismAnnotation is invalid", func() {
		job := testingjob.MakeJob("job-with-queue-name", ns.Name).Queue("foo").SetAnnotation(job.JobMinParallelismAnnotation, "a").Obj()
		err := k8sClient.Create(ctx, job)
		gomega.Expect(err).Should(gomega.HaveOccurred())
		gomega.Expect(err).Should(utiltesting.BeForbiddenError())
	})

	ginkgo.It("Should suspend a Job even no queue name specified", func() {
		job := testingjob.MakeJob("job-without-queue-name", ns.Name).Suspend(false).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should not suspend a Job with no queue name specified in an unmanaged namespace", func() {
		job := testingjob.MakeJob("job-without-queue-name-unmanaged", unmanagedNs.Name).Suspend(false).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	// Kueue doesn't reconcile Jobs in an unmanaged namespace, queue name or not,
	// so nothing would ever unsuspend such a Job.
	ginkgo.It("Should not suspend a Job with a queue name in an unmanaged namespace", func() {
		job := testingjob.MakeJob("job-with-queue-name-unmanaged", unmanagedNs.Name).Queue("queue").Suspend(false).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should not inject default queue label for a Job in an unmanaged namespace", func() {
		defaultLq := utiltestingapi.MakeLocalQueue("default", unmanagedNs.Name).ClusterQueue("cluster-queue").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultLq)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultLq, true)
		})

		j := testingjob.MakeJob("job-default-lq-unmanaged", unmanagedNs.Name).Suspend(false).Obj()
		behavioral.MustCreate(ctx, k8sClient, j)

		lookupKey := types.NamespacedName{Name: j.Name, Namespace: j.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
			g.Expect(createdJob.Labels).ShouldNot(gomega.HaveKey(constants.QueueLabel))
		}, behavioral.ShortTimeout, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should not set the default WorkloadPriorityClass label for a Job in an unmanaged namespace", func() {
		defaultWPC := utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultWPC)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultWPC, true)
		})

		j := testingjob.MakeJob("job-wpc-unmanaged", unmanagedNs.Name).Suspend(false).Obj()
		behavioral.MustCreate(ctx, k8sClient, j)

		lookupKey := types.NamespacedName{Name: j.Name, Namespace: j.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Labels).ShouldNot(gomega.HaveKey(constants.WorkloadPriorityClassLabel))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should not update unsuspend Job successfully when adding queue name", func() {
		job := testingjob.MakeJob("job-without-queue-name", ns.Name).Suspend(false).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		createdJob.Labels = map[string]string{constants.QueueLabel: "queue"}
		createdJob.Spec.Suspend = new(false)
		gomega.Expect(k8sClient.Update(ctx, createdJob)).ShouldNot(gomega.Succeed())
	})
})

var _ = ginkgo.Describe("Job Webhook with manageJobsWithoutQueueName disabled", func() {
	var ns *corev1.Namespace
	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(job.SetupWebhook, jobframework.WithManageJobsWithoutQueueName(false)))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "job-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("should suspend a Job when created in unsuspend state", func() {
		job := testingjob.MakeJob("job-with-queue-name", ns.Name).Suspend(false).Queue("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should not suspend a Job when no queue name specified", func() {
		job := testingjob.MakeJob("job-without-queue-name", ns.Name).Suspend(false).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("should not update unsuspend Job successfully when changing queue name", func() {
		job := testingjob.MakeJob("job-with-queue-name", ns.Name).Queue("queue").Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		createdJob.Labels[constants.QueueLabel] = "queue2"
		createdJob.Spec.Suspend = new(false)
		gomega.Expect(k8sClient.Update(ctx, createdJob)).ShouldNot(gomega.Succeed())
	})

	ginkgo.It("should allow unsuspending a partially admissible job with its minimum parallelism", func() {
		job := testingjob.MakeJob("job-with-queue-name", ns.Name).Queue("queue").
			Parallelism(6).
			Completions(6).
			SetAnnotation(job.JobMinParallelismAnnotation, "4").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		createdJob.Spec.Parallelism = new(int32(4))
		createdJob.Spec.Suspend = new(false)
		gomega.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
	})

	ginkgo.It("should allow unsuspending a partially admissible job with a parallelism lower then minimum", func() {
		// This can happen if the job:
		// 1. Is admitted
		// 2. Makes progress and increments the reclaimable counts
		// 3. Is evicted
		// 4. Is re-admitted (the parallelism being less then min due to reclaim)
		job := testingjob.MakeJob("job-with-queue-name", ns.Name).Queue("queue").
			Parallelism(6).
			Completions(6).
			SetAnnotation(job.JobMinParallelismAnnotation, "4").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		createdJob.Spec.Parallelism = new(int32(3))
		createdJob.Spec.Suspend = new(false)
		gomega.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
	})

	ginkgo.It("should allow restoring parallelism", func() {
		originalJob := testingjob.MakeJob("job-with-queue-name", ns.Name).Queue("queue").
			Parallelism(3).
			Completions(6).
			SetAnnotation(job.StoppingAnnotation, "true").
			SetAnnotation(job.JobMinParallelismAnnotation, "2").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, originalJob)

		lookupKey := types.NamespacedName{Name: originalJob.Name, Namespace: originalJob.Namespace}
		updatedJob := &batchv1.Job{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, updatedJob)).Should(gomega.Succeed())

		updatedJob.Spec.Parallelism = new(int32(6))
		delete(updatedJob.Annotations, job.StoppingAnnotation)
		gomega.Expect(k8sClient.Update(ctx, updatedJob)).Should(gomega.Succeed())
	})

	ginkgo.It("should allow lowering the parallelism of a suspended partially admissible job above its minimum", func() {
		job := testingjob.MakeJob("job-with-queue-name", ns.Name).Queue("queue").
			Parallelism(5).
			Completions(6).
			SetAnnotation(job.JobMinParallelismAnnotation, "3").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		createdJob.Spec.Parallelism = new(int32(4))
		gomega.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
	})

	ginkgo.It("should reject lowering the parallelism of a suspended partially admissible job below its minimum", func() {
		job := testingjob.MakeJob("job-with-queue-name", ns.Name).Queue("queue").
			Parallelism(5).
			Completions(6).
			SetAnnotation(job.JobMinParallelismAnnotation, "3").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		createdJob.Spec.Parallelism = new(int32(2))
		gomega.Expect(k8sClient.Update(ctx, createdJob)).Should(utiltesting.BeForbiddenError())
	})

	ginkgo.It("Should not set the default WorkloadPriorityClass label when the feature gate is disabled", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WorkloadPriorityClassDefaulting, false)

		defaultWPC := utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultWPC)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, defaultWPC)).To(gomega.Succeed())
		})

		j := testingjob.MakeJob("job-without-wpc-gate-off", ns.Name).Queue("test-queue").Obj()
		behavioral.MustCreate(ctx, k8sClient, j)

		lookupKey := types.NamespacedName{Name: j.Name, Namespace: j.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Labels).ShouldNot(gomega.HaveKey(constants.WorkloadPriorityClassLabel))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.When("ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp is enabled", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, true)
		})

		ginkgo.It("should reject a negative partial scale-up min start count on create", func() {
			job := testingjob.MakeJob("job", ns.Name).
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").
				Obj()
			gomega.Expect(k8sClient.Create(ctx, job)).Should(integration.BeForbiddenErrorWithMessage(
				"spec.template.metadata.annotations[" + kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation + `]: Invalid value: "-1": must be a non-negative integer`))
		})

		ginkgo.It("should reject a negative partial scale-up min start count set on update", func() {
			job := testingjob.MakeJob("job", ns.Name).
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			createdJob := &batchv1.Job{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).Should(gomega.Succeed())
			createdJob.Spec.Template.Annotations[kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation] = "-1"
			gomega.Expect(k8sClient.Update(ctx, createdJob)).Should(integration.BeForbiddenErrorWithMessage(
				"spec.template.metadata.annotations[" + kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation + `]: Invalid value: "-1": must be a non-negative integer`))
		})

		ginkgo.It("should allow changing the partial scale-up min start count of a suspended Job", func() {
			job := testingjob.MakeJob("job", ns.Name).
				Queue("queue").
				PodAnnotation(kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			createdJob := &batchv1.Job{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).Should(gomega.Succeed())
			createdJob.Spec.Template.Annotations[kueueconstants.PodSetPartialScaleUpMinStartCountAnnotation] = "2"
			gomega.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Job Webhook with WorkloadPriorityClassDefaulting enabled", func() {
	var ns *corev1.Namespace
	var defaultWPC *kueue.WorkloadPriorityClass

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(job.SetupWebhook))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "wpc-defaulting-")
		defaultWPC = utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultWPC)
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(k8sClient.Delete(ctx, defaultWPC)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("Should set the default WorkloadPriorityClass label when the default WPC exists", func() {
		j := testingjob.MakeJob("job-without-wpc", ns.Name).Queue("test-queue").Obj()
		behavioral.MustCreate(ctx, k8sClient, j)

		lookupKey := types.NamespacedName{Name: j.Name, Namespace: j.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Labels).Should(gomega.HaveKeyWithValue(
				constants.WorkloadPriorityClassLabel,
				constants.DefaultWorkloadPriorityClassName,
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should not override an existing WorkloadPriorityClass label", func() {
		highWPC := utiltestingapi.MakeWorkloadPriorityClass("high").PriorityValue(1000).Obj()
		behavioral.MustCreate(ctx, k8sClient, highWPC)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(k8sClient.Delete(ctx, highWPC)).To(gomega.Succeed())
		})

		j := testingjob.MakeJob("job-with-wpc", ns.Name).Queue("test-queue").WorkloadPriorityClass("high").Obj()
		behavioral.MustCreate(ctx, k8sClient, j)

		lookupKey := types.NamespacedName{Name: j.Name, Namespace: j.Namespace}
		createdJob := &batchv1.Job{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Labels).Should(gomega.HaveKeyWithValue(
				constants.WorkloadPriorityClassLabel, "high",
			))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.It("Should not set the label when the default WPC does not exist", func() {
		gomega.Expect(k8sClient.Delete(ctx, defaultWPC)).To(gomega.Succeed())

		gomega.Eventually(func(g gomega.Gomega) {
			j := testingjob.MakeJob("job-no-default-wpc", ns.Name).Queue("test-queue").Obj()

			g.Expect(k8sClient.Create(ctx, j, client.DryRunAll)).Should(gomega.Succeed())
			g.Expect(j.Labels).ShouldNot(gomega.HaveKey(constants.WorkloadPriorityClassLabel))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		defaultWPC = utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultWPC)
	})
})
