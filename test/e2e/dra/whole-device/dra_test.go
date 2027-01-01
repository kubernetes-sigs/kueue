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

package wholedevice

import (
	"fmt"
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingjobspod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

const (
	serviceAccountName           = "default"
	metricsReaderClusterRoleName = "kueue-metrics-reader"
)

var _ = ginkgo.Describe("DRA", func() {
	var ns *corev1.Namespace

	ginkgo.BeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "e2e-dra-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectAllPodsInNamespaceDeleted(ctx, k8sClient, ns)
	})

	ginkgo.When("Creating Jobs with DRA resources", func() {
		var (
			resourceFlavor *kueue.ResourceFlavor
			clusterQueue   *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
		)
		ginkgo.BeforeEach(func() {
			resourceFlavor = utiltestingapi.MakeResourceFlavor("dra-flavor-" + ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

			// ClusterQueue with DRA gpu resource quota (mapped from gpu.example.com DeviceClass)
			clusterQueue = utiltestingapi.MakeClusterQueue("dra-cq-" + ns.Name).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource(corev1.ResourceCPU, "4").
						Resource("gpu", "4").
						Obj()).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("dra-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
		})
		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
		})

		ginkgo.It("Should admit and run a job with DRA resource claim template", func() {
			ginkgo.By("Creating ResourceClaimTemplate referencing gpu.example.com DeviceClass")
			rct := utiltesting.MakeResourceClaimTemplate("gpu-template", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating Job with ResourceClaimTemplate reference")
			job := testingjob.MakeJob("dra-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "gpu-template").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying workload is created and has quota reservation with correct DRA resource usage")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeTrue())
				g.Expect(createdWorkload.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(createdWorkload.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				// Verify DRA resource usage is correctly recorded
				assignment := createdWorkload.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("gpu")))
				g.Expect(assignment.ResourceUsage["gpu"]).To(gomega.Equal(resource.MustParse("1")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying job is unsuspended")
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))

			ginkgo.By("Verifying job completes successfully")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job)

			ginkgo.By("Verifying workload finished successfully")
			behavioral.ExpectWorkloadToFinishWithTimeout(ctx, k8sClient, wlLookupKey, behavioral.LongTimeout)
		})

		ginkgo.It("Should report DRA reserved and pending device metrics", func() {
			metricsReaderClusterRoleBinding := &rbacv1.ClusterRoleBinding{
				Name: "metrics-reader-rolebinding-" + ns.Name,
				Subjects: []rbacv1.Subject{
					{
						Kind:      "ServiceAccount",
						Name:      serviceAccountName,
						Namespace: kueueNS,
					},
				},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     metricsReaderClusterRoleName,
				},
			}
			behavioral.MustCreate(ctx, k8sClient, metricsReaderClusterRoleBinding)
			defer func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, metricsReaderClusterRoleBinding, true)
			}()

			curlPod := testingjobspod.MakePod("curl-metrics-"+ns.Name, kueueNS).
				ServiceAccountName(serviceAccountName).
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				TerminationGracePeriod(1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, curlPod)
			defer func() {
				behavioral.ExpectObjectToBeDeletedWithTimeout(ctx, k8sClient, curlPod, true, behavioral.LongTimeout)
			}()

			ginkgo.By("Waiting for the curl-metrics pod to run.", func() {
				e2e.WaitForPodRunning(ctx, k8sClient, curlPod)
			})
			curlContainerName := curlPod.Spec.Containers[0].Name

			ginkgo.By("Creating ResourceClaimTemplate referencing gpu DeviceClass")
			rct := utiltesting.MakeResourceClaimTemplate("gpu-metrics-template", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating Job with ResourceClaimTemplate reference")
			job := testingjob.MakeJob("dra-job-metrics", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "gpu-metrics-template").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying workload has quota reservation")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Checking that DRA reserved device metric is exposed")
			e2e.ExpectMetricsToBeAvailable(ctx, cfg, restClient, curlPod.Name, curlContainerName, [][]string{
				{"kueue_cluster_queue_dra_devices_reserved", clusterQueue.Name, e2e.DRAExampleDriverName},
			})

			ginkgo.By("Creating a second Job with large DRA request exceeding available quota")
			rctLarge := utiltesting.MakeResourceClaimTemplate("large-gpu-metrics-template", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 10).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rctLarge)

			largeJob := testingjob.MakeJob("large-dra-job-metrics", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				ResourceClaimTemplate("gpu", "large-gpu-metrics-template").
				TerminationGracePeriod(1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, largeJob)

			ginkgo.By("Checking that the pending device metric reports the second Job's request")
			gomega.Eventually(func(g gomega.Gomega) {
				output, stderr, err := e2e.GetKueueMetrics(ctx, cfg, restClient, curlPod.Name, curlContainerName)
				g.Expect(err).NotTo(gomega.HaveOccurred(), "stderr: %s", stderr)
				g.Expect(strings.Split(output, "\n")).To(gomega.ContainElement(gomega.And(
					gomega.HavePrefix("kueue_cluster_queue_dra_devices_pending{"),
					gomega.ContainSubstring(fmt.Sprintf("cluster_queue=%q", clusterQueue.Name)),
					gomega.ContainSubstring(fmt.Sprintf("device_class=%q", e2e.DRAExampleDriverName)),
					gomega.HaveSuffix("} 10"),
				)))
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Cleaning up jobs")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, largeJob, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, job, true)
		})

		ginkgo.It("Should keep job suspended when DRA quota is exceeded", func() {
			ginkgo.By("Creating ResourceClaimTemplate requesting more than available quota")
			rct := utiltesting.MakeResourceClaimTemplate("large-gpu-template", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 10). // Exceeds quota of 4
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating Job with large DRA request")
			job := testingjob.MakeJob("large-dra-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				ResourceClaimTemplate("gpu", "large-gpu-template").
				TerminationGracePeriod(1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Waiting for workload to be created")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying job remains suspended")
			createdJob := &batchv1.Job{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).To(gomega.Equal(new(true)))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Verifying workload does not get admitted")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(createdWorkload)).To(gomega.BeFalse())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit multiple jobs that together fit within DRA quota", func() {
			ginkgo.By("Creating ResourceClaimTemplates for two jobs (2 GPUs each, total 4 = quota)")
			rct1 := utiltesting.MakeResourceClaimTemplate("gpu-template-1", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct1)

			rct2 := utiltesting.MakeResourceClaimTemplate("gpu-template-2", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct2)

			ginkgo.By("Creating first job requesting 2 GPUs")
			job1 := testingjob.MakeJob("dra-job-1", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "gpu-template-1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job1)

			ginkgo.By("Creating second job requesting 2 GPUs")
			job2 := testingjob.MakeJob("dra-job-2", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "gpu-template-2").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job2)

			ginkgo.By("Verifying both workloads are admitted with correct DRA resource usage")
			for _, job := range []*batchv1.Job{job1, job2} {
				wlLookupKey := types.NamespacedName{
					Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
					Namespace: ns.Name,
				}
				createdWorkload := &kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
					g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeTrue())
					g.Expect(createdWorkload.Status.Admission).NotTo(gomega.BeNil())

					// Verify each workload has 2 GPUs reserved
					assignment := createdWorkload.Status.Admission.PodSetAssignments[0]
					g.Expect(assignment.ResourceUsage["gpu"]).To(gomega.Equal(resource.MustParse("2")))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			ginkgo.By("Verifying both jobs complete successfully")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job1)
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job2)

			ginkgo.By("Verifying both workloads finished successfully")
			for _, job := range []*batchv1.Job{job1, job2} {
				wlLookupKey := types.NamespacedName{
					Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
					Namespace: ns.Name,
				}
				behavioral.ExpectWorkloadToFinishWithTimeout(ctx, k8sClient, wlLookupKey, behavioral.LongTimeout)
			}
		})

		ginkgo.It("Should queue third job when DRA quota is full and admit it after quota is freed", func() {
			ginkgo.By("Creating ResourceClaimTemplates for three jobs")
			rct1 := utiltesting.MakeResourceClaimTemplate("gpu-template-a", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct1)

			rct2 := utiltesting.MakeResourceClaimTemplate("gpu-template-b", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct2)

			rct3 := utiltesting.MakeResourceClaimTemplate("gpu-template-c", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct3)

			ginkgo.By("Creating first job that uses 2 GPUs and completes quickly")
			job1 := testingjob.MakeJob("dra-job-a", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "gpu-template-a").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job1)

			ginkgo.By("Creating second job that uses 2 GPUs and completes quickly")
			job2 := testingjob.MakeJob("dra-job-b", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "gpu-template-b").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job2)

			ginkgo.By("Creating third job that needs 2 GPUs (quota now full with 4)")
			job3 := testingjob.MakeJob("dra-job-c", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "gpu-template-c").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job3)

			ginkgo.By("Verifying first two jobs complete and third job eventually runs")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job3)

			ginkgo.By("Verifying third workload finished successfully")
			wlLookupKey3 := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job3.Name, job3.UID),
				Namespace: ns.Name,
			}
			behavioral.ExpectWorkloadToFinishWithTimeout(ctx, k8sClient, wlLookupKey3, behavioral.LongTimeout)
		})

		ginkgo.It("Should admit and run a job with CEL selectors in resource claim template", func() {
			ginkgo.By("Creating ResourceClaimTemplate with CEL selector filtering by driver name")
			rct := utiltesting.MakeResourceClaimTemplate("cel-gpu-template", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 1).
				WithCELSelectors(`device.driver == "gpu.example.com"`).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating Job with CEL-filtered ResourceClaimTemplate reference")
			job := testingjob.MakeJob("cel-dra-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "cel-gpu-template").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying workload is created and has quota reservation with correct DRA resource usage")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeTrue())
				g.Expect(createdWorkload.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(createdWorkload.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := createdWorkload.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("gpu")))
				g.Expect(assignment.ResourceUsage["gpu"]).To(gomega.Equal(resource.MustParse("1")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying job is unsuspended")
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))

			ginkgo.By("Verifying job completes successfully")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job)

			ginkgo.By("Verifying workload finished successfully")
			behavioral.ExpectWorkloadToFinish(ctx, k8sClient, wlLookupKey)
		})

		ginkgo.It("Should not admit a job with unsatisfiable CEL selectors to prevent quota leak", func() {
			ginkgo.By("Creating ResourceClaimTemplate with CEL selector that matches no devices")
			rctUnmatchable := utiltesting.MakeResourceClaimTemplate("unmatchable-cel-template", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 2).
				WithCELSelectors(`device.driver == "nonexistent-driver.example.com"`).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rctUnmatchable)

			ginkgo.By("Creating job with unmatchable CEL selector")
			unmatchableJob := testingjob.MakeJob("unmatchable-cel-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				ResourceClaimTemplate("gpu", "unmatchable-cel-template").
				TerminationGracePeriod(1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, unmatchableJob)

			unmatchableWlKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(unmatchableJob.Name, unmatchableJob.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying unmatchable workload is marked as inadmissible and does not consume quota")
			unmatchableWl := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, unmatchableWlKey, unmatchableWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(unmatchableWl)).To(gomega.BeFalse())
				g.Expect(unmatchableWl.Status.Conditions).To(gomega.ContainElement(gomega.And(
					gomega.HaveField("Type", kueue.WorkloadQuotaReserved),
					gomega.HaveField("Status", metav1.ConditionFalse),
					gomega.HaveField("Reason", kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved),
					gomega.HaveField("Message", gomega.ContainSubstring("insufficient matching devices for CEL selector")),
				)))
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating a legitimate job that should still be admittable")
			rctLegitimate := utiltesting.MakeResourceClaimTemplate("legitimate-gpu-template", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rctLegitimate)

			legitimateJob := testingjob.MakeJob("legitimate-dra-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "legitimate-gpu-template").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, legitimateJob)

			legitimateWlKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(legitimateJob.Name, legitimateJob.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying legitimate workload is admitted - quota was not leaked by unmatchable job")
			behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, legitimateWlKey)

			ginkgo.By("Verifying legitimate job completes successfully")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, legitimateJob)
			behavioral.ExpectWorkloadToFinish(ctx, k8sClient, legitimateWlKey)
		})

		ginkgo.It("Should correctly calculate DRA resources for multi-pod jobs", func() {
			ginkgo.By("Creating ResourceClaimTemplate requesting 1 GPU per pod")
			rct := utiltesting.MakeResourceClaimTemplate("multi-pod-gpu-template", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating Job with parallelism=2")
			job := testingjob.MakeJob("multi-pod-dra-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Parallelism(2).
				Completions(2).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "multi-pod-gpu-template").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying workload is admitted with correct total DRA resource usage")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeTrue())
				g.Expect(createdWorkload.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(createdWorkload.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := createdWorkload.Status.Admission.PodSetAssignments[0]
				// Verify pod count is 2
				g.Expect(assignment.Count).To(gomega.Equal(new(int32(2))))
				// Verify total GPU usage is 2 (1 GPU per pod * 2 pods)
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("gpu")))
				g.Expect(assignment.ResourceUsage["gpu"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying job completes successfully")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job)
		})
	})

	ginkgo.When("Creating Jobs with Extended Resources backed by DRA", func() {
		var (
			resourceFlavor      *kueue.ResourceFlavor
			clusterQueue        *kueue.ClusterQueue
			localQueue          *kueue.LocalQueue
			extendedResDevClass *resourceapi.DeviceClass
		)

		const (
			// Extended resource name that maps to DRA DeviceClass
			extendedResourceName = "example.com/gpu"
			// DeviceClass name with extendedResourceName set
			extendedResDevClassName = "gpu-extended.example.com"
		)

		ginkgo.BeforeEach(func() {
			// Create a DeviceClass with extendedResourceName that uses the same driver
			// as dra-example-driver but exposes GPUs as extended resources
			extendedResDevClass = testingdra.MakeDeviceClass(extendedResDevClassName).
				CELSelector("device.driver == '" + e2e.DRAExampleDriverName + "'").
				ExtendedResourceName(extendedResourceName).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, extendedResDevClass)

			resourceFlavor = utiltestingapi.MakeResourceFlavor("ext-res-dra-flavor-" + ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

			// ClusterQueue with quota for both paths:
			// - "example.com/gpu" for extended resources (auto-discovered, no deviceClassMappings)
			// - "gpu" for ResourceClaimTemplates (via deviceClassMappings)
			clusterQueue = utiltestingapi.MakeClusterQueue("ext-res-dra-cq-" + ns.Name).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceName(extendedResourceName), "4").
						Resource("gpu", "4").
						Obj()).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("ext-res-dra-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, extendedResDevClass, true)
		})

		ginkgo.It("Should admit and run a job using extended resource backed by DRA", func() {
			ginkgo.By("Creating Job with extended resource request (no ResourceClaimTemplate)")
			job := testingjob.MakeJob("ext-res-dra-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "100m").
				// Extended resources require both requests AND limits
				RequestAndLimit(corev1.ResourceName(extendedResourceName), "1").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying workload is created and has quota reservation with correct DRA resource usage")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeTrue())
				g.Expect(createdWorkload.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(createdWorkload.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				// Verify DRA resource usage uses extendedResourceName directly as quota key
				assignment := createdWorkload.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(extendedResourceName)))
				g.Expect(assignment.ResourceUsage[corev1.ResourceName(extendedResourceName)]).To(gomega.Equal(resource.MustParse("1")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying job is unsuspended")
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))

			ginkgo.By("Verifying job completes successfully")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job)

			ginkgo.By("Verifying workload finished successfully")
			behavioral.ExpectWorkloadToFinishWithTimeout(ctx, k8sClient, wlLookupKey, behavioral.LongTimeout)
		})

		ginkgo.It("Should keep job suspended when extended resource DRA quota is exceeded", func() {
			ginkgo.By("Creating Job with extended resource request exceeding quota")
			job := testingjob.MakeJob("large-ext-res-dra-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "100m").
				// Extended resources require both requests AND limits
				RequestAndLimit(corev1.ResourceName(extendedResourceName), "10"). // Exceeds quota of 4
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				TerminationGracePeriod(1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Waiting for workload to be created")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying job remains suspended")
			createdJob := &batchv1.Job{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).To(gomega.Equal(new(true)))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Verifying workload does not get admitted")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(createdWorkload)).To(gomega.BeFalse())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("Should correctly mix ResourceClaimTemplate and Extended Resource jobs", func() {
			ginkgo.By("Creating ResourceClaimTemplate for first job")
			rct := utiltesting.MakeResourceClaimTemplate("mixed-gpu-template", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating first job using ResourceClaimTemplate (2 GPUs)")
			job1 := testingjob.MakeJob("mixed-rct-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "100m").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				ResourceClaimTemplate("gpu", "mixed-gpu-template").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job1)

			ginkgo.By("Creating second job using extended resource (2 GPUs)")
			job2 := testingjob.MakeJob("mixed-ext-res-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "100m").
				RequestAndLimit(corev1.ResourceName(extendedResourceName), "2").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job2)

			ginkgo.By("Verifying RCT job is admitted with gpu resource usage")
			wlLookupKey1 := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job1.Name, job1.UID),
				Namespace: ns.Name,
			}
			createdWorkload1 := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey1, createdWorkload1)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload1)).To(gomega.BeTrue())
				g.Expect(createdWorkload1.Status.Admission).NotTo(gomega.BeNil())
				assignment := createdWorkload1.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage["gpu"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying extended resource job is admitted with extendedResourceName usage")
			wlLookupKey2 := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job2.Name, job2.UID),
				Namespace: ns.Name,
			}
			createdWorkload2 := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey2, createdWorkload2)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload2)).To(gomega.BeTrue())
				g.Expect(createdWorkload2.Status.Admission).NotTo(gomega.BeNil())
				assignment := createdWorkload2.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage[corev1.ResourceName(extendedResourceName)]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying both jobs complete successfully")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job1)
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job2)
		})

		ginkgo.It("Should track ResourceClaimTemplate and Extended Resource requests separately", func() {
			ginkgo.By("Creating ResourceClaimTemplate requesting 2 GPUs")
			rct := utiltesting.MakeResourceClaimTemplate("both-gpu-template", ns.Name).
				DeviceRequest("gpu-request", e2e.DRAExampleDriverName, 2).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating job with ResourceClaimTemplate (2 GPUs) and extended resource (1 GPU)")
			job := testingjob.MakeJob("both-dra-methods-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "100m").
				RequestAndLimit(corev1.ResourceName(extendedResourceName), "1").
				ResourceClaimTemplate("gpu-claim", "both-gpu-template").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying workload is admitted with separate quota for each path")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeTrue())
				g.Expect(createdWorkload.Status.Admission).NotTo(gomega.BeNil())

				assignment := createdWorkload.Status.Admission.PodSetAssignments[0]
				// RCT path uses "gpu" (from deviceClassMappings)
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("gpu")))
				g.Expect(assignment.ResourceUsage["gpu"]).To(gomega.Equal(resource.MustParse("2")))
				// Extended resources path uses extendedResourceName directly
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(extendedResourceName)))
				g.Expect(assignment.ResourceUsage[corev1.ResourceName(extendedResourceName)]).To(gomega.Equal(resource.MustParse("1")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying job completes successfully")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job)
		})

		ginkgo.It("Should not double-count extended resource when translated to DRA logical resource", func() {
			ginkgo.By("Creating Job with extended resource only (no ResourceClaimTemplate)")
			job := testingjob.MakeJob("no-double-count-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "100m").
				RequestAndLimit(corev1.ResourceName(extendedResourceName), "1").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying workload is admitted with exactly 1 GPU (not double-counted)")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeTrue())
				g.Expect(createdWorkload.Status.Admission).NotTo(gomega.BeNil())

				assignment := createdWorkload.Status.Admission.PodSetAssignments[0]
				// Should have the extendedResourceName as quota key, counted exactly once
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(extendedResourceName)))
				g.Expect(assignment.ResourceUsage[corev1.ResourceName(extendedResourceName)]).To(gomega.Equal(resource.MustParse("1")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying job completes successfully")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job)
		})
	})

	ginkgo.When("Creating Jobs with firstAvailable ResourceClaimTemplates", func() {
		var (
			resourceFlavor      *kueue.ResourceFlavor
			clusterQueue        *kueue.ClusterQueue
			localQueue          *kueue.LocalQueue
			fallbackDeviceClass *resourceapi.DeviceClass
		)

		const (
			// fallbackDeviceClassName is mapped to the gpu logical resource next to
			// gpu.example.com in the suite's deviceClassMappings.
			fallbackDeviceClassName = "gpu-fallback.example.com"
		)

		ginkgo.BeforeEach(func() {
			// The preferred alternative selects gpu-7 and the fallback DeviceClass selects
			// gpu-6, so a node has one device of each. The allocator takes free devices in
			// index order, so the highest indexes are the least likely to be in use.
			// Exclude partitions, which inherit the index of their parent GPU.
			fallbackDeviceClass = testingdra.MakeDeviceClass(fallbackDeviceClassName).
				CELSelector("device.driver == '" + e2e.DRAExampleDriverName + "' && " +
					"device.attributes['" + e2e.DRAExampleDriverName + "'].index == 6 && " +
					"!('partition' in device.attributes['" + e2e.DRAExampleDriverName + "'])").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, fallbackDeviceClass)

			resourceFlavor = utiltestingapi.MakeResourceFlavor("fa-dra-flavor-" + ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

			clusterQueue = utiltestingapi.MakeClusterQueue("fa-dra-cq-" + ns.Name).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource(corev1.ResourceCPU, "4").
						Resource("gpu", "4").
						Obj()).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("fa-dra-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			// Force remove workloads to be sure that cluster queue can be removed.
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, fallbackDeviceClass, true)
		})

		ginkgo.It("Should fall back to the next alternative and charge the shared count", func() {
			ginkgo.By("Picking a node that publishes the driver's devices")
			var nodeName string
			gomega.Eventually(func(g gomega.Gomega) {
				slices := &resourceapi.ResourceSliceList{}
				g.Expect(k8sClient.List(ctx, slices)).To(gomega.Succeed())
				for _, slice := range slices.Items {
					if slice.Spec.Driver == e2e.DRAExampleDriverName && slice.Spec.NodeName != nil {
						nodeName = *slice.Spec.NodeName
						break
					}
				}
				g.Expect(nodeName).NotTo(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Creating a ResourceClaimTemplate asking for gpu-7, else a device of the fallback DeviceClass")
			rct := utiltesting.MakeResourceClaimTemplate("preferred-or-fallback", ns.Name).
				DeviceRequests(testingdra.MakeFirstAvailableRequest("gpu",
					testingdra.MakeDeviceSubRequest("preferred", e2e.DRAExampleDriverName, 1).
						CELSelector("device.attributes['"+e2e.DRAExampleDriverName+"'].index == 7 && "+
							"!('partition' in device.attributes['"+e2e.DRAExampleDriverName+"'])").
						Obj(),
					testingdra.MakeDeviceSubRequest("fallback", fallbackDeviceClassName, 1).Obj(),
				).Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, rct)

			ginkgo.By("Creating a Job with two Pods on that node")
			job := testingjob.MakeJob("fa-dra-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Parallelism(2).
				Completions(2).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				NodeSelector(corev1.LabelHostname, nodeName).
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				ResourceClaimTemplate("gpu", "preferred-or-fallback").
				TerminationGracePeriod(1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying the workload is charged the shared count once per Pod")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeTrue())
				g.Expect(createdWorkload.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(createdWorkload.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))

				assignment := createdWorkload.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName("gpu")))
				g.Expect(assignment.ResourceUsage["gpu"]).To(gomega.Equal(resource.MustParse("2")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying kube-scheduler allocated each alternative once")
			gomega.Eventually(func(g gomega.Gomega) {
				claims := &resourceapi.ResourceClaimList{}
				g.Expect(k8sClient.List(ctx, claims, client.InNamespace(ns.Name))).To(gomega.Succeed())
				var allocated []string
				for _, claim := range claims.Items {
					if claim.Status.Allocation == nil {
						continue
					}
					for _, result := range claim.Status.Allocation.Devices.Results {
						allocated = append(allocated, result.Request)
					}
				}
				g.Expect(allocated).To(gomega.ConsistOf("gpu/preferred", "gpu/fallback"))
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Late DeviceClass creation with Extended Resources", func() {
		var (
			resourceFlavor *kueue.ResourceFlavor
			clusterQueue   *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
		)

		const (
			extendedResourceName       = "example.com/gpu"
			lateDeviceClassName        = "gpu-late-dc.example.com"
			lateDeviceClassLogicalName = "gpu-late-dc"
		)

		ginkgo.BeforeEach(func() {
			resourceFlavor = utiltestingapi.MakeResourceFlavor("late-dc-flavor-" + ns.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

			clusterQueue = utiltestingapi.MakeClusterQueue("late-dc-cq-" + ns.Name).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceName(lateDeviceClassLogicalName), "4").
						Obj()).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("late-dc-lq", ns.Name).
				ClusterQueue(clusterQueue.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
		})

		ginkgo.It("Should admit job after DeviceClass is created", func() {
			ginkgo.By("Creating Job with extended resource request before DeviceClass exists")
			job := testingjob.MakeJob("late-dc-job", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Request(corev1.ResourceCPU, "100m").
				RequestAndLimit(corev1.ResourceName(extendedResourceName), "1").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			wlLookupKey := types.NamespacedName{
				Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
				Namespace: ns.Name,
			}

			ginkgo.By("Verifying job remains suspended (no DeviceClass, no translation)")
			createdJob := &batchv1.Job{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).To(gomega.Equal(new(true)))
			}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Creating DeviceClass with extendedResourceName")
			deviceClass := testingdra.MakeDeviceClass(lateDeviceClassName).
				CELSelector("device.driver == '" + e2e.DRAExampleDriverName + "'").
				ExtendedResourceName(extendedResourceName).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, deviceClass)
			defer func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, deviceClass, true)
			}()

			ginkgo.By("Verifying workload is admitted with logical name as quota key")
			createdWorkload := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(createdWorkload)).To(gomega.BeTrue())
				g.Expect(createdWorkload.Status.Admission).NotTo(gomega.BeNil())

				assignment := createdWorkload.Status.Admission.PodSetAssignments[0]
				g.Expect(assignment.ResourceUsage).To(gomega.HaveKey(corev1.ResourceName(lateDeviceClassLogicalName)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying job is unsuspended")
			behavioral.ExpectJobUnsuspended(ctx, k8sClient, client.ObjectKeyFromObject(job))

			ginkgo.By("Verifying job completes successfully")
			e2e.ExpectJobToBeCompleted(ctx, k8sClient, job)
		})
	})
})
