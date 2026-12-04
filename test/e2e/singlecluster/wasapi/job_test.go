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

package wasapi

import (
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/e2e"
)

// These tests verify integration between Kueue's Workload and a Job admitted
// with the WorkloadWithJob feature gate enabled (KEP-5547: Integrate Workload
// with Job), which builds on the GenericWorkload prerequisite gate.
//
// The tests require:
//   - A kind cluster running Kubernetes 1.37 or newer, either a release
//     (make test-e2e-was) or k/k main (make test-e2e-k8s-main-was)
//   - The GenericWorkload and WorkloadWithJob feature gates enabled
//   - The scheduling.k8s.io/v1beta1 API enabled via runtime-config
//
// See patch_kind_config_for_was in hack/testing/e2e-common.sh.
var _ = ginkgo.Describe("WorkloadAwareScheduling Job", ginkgo.Label("area:was", "feature:was", "feature:was-job"), func() {
	var ns *corev1.Namespace

	ginkgo.BeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "e2e-was-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectAllPodsInNamespaceDeleted(ctx, k8sClient, ns)
	})
	ginkgo.When("A Job is admitted by Kueue with the GenericWorkload feature gate enabled", func() {
		var (
			onDemandRF       *kueue.ResourceFlavor
			localQueue       *kueue.LocalQueue
			clusterQueue     *kueue.ClusterQueue
			flavorOnDemand   string
			clusterQueueName string
		)
		ginkgo.BeforeEach(func() {
			flavorOnDemand = "on-demand-was-" + ns.Name
			clusterQueueName = "cluster-queue-was-" + ns.Name
			onDemandRF = utiltestingapi.MakeResourceFlavor(flavorOnDemand).
				NodeLabel("instance-type", "on-demand").Obj()
			behavioral.MustCreate(ctx, k8sClient, onDemandRF)
			clusterQueue = utiltestingapi.MakeClusterQueue(clusterQueueName).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorOnDemand).
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "4Gi").
						Obj(),
				).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)
			localQueue = utiltestingapi.MakeLocalQueue("main", ns.Name).ClusterQueue(clusterQueueName).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
		})
		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			gomega.Expect(behavioral.DeleteAllPodsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, onDemandRF, true)
			behavioral.ExpectAllPodsInNamespaceDeleted(ctx, k8sClient, ns)
		})

		ginkgo.It("Should create a Workload with PodSet count matching Job parallelism", func() {
			const parallelism int32 = 3

			job := testingjob.MakeJob("was-test-job", ns.Name).
				Queue("main").
				Parallelism(parallelism).
				Completions(parallelism).
				Indexed(true).
				Scheduling(&batchv1.JobSchedulingConfiguration{
					SchedulingPolicy: &schedulingv1alpha3.WorkloadPodGroupSchedulingPolicy{
						Gang: &schedulingv1alpha3.WorkloadPodGroupGangSchedulingPolicy{},
					},
				}).
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				RequestAndLimit(corev1.ResourceMemory, "20Mi").
				TerminationGracePeriod(1).
				Obj()
			jobKey := client.ObjectKeyFromObject(job)
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("verifying that the Kueue Workload is created with matching pod count", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdWorkload := workloadForJob(g, jobKey)
					g.Expect(createdWorkload.Spec.PodSets).Should(gomega.HaveLen(1))
					g.Expect(createdWorkload.Spec.PodSets[0].Count).Should(gomega.Equal(parallelism))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verifying the workload is admitted and the job is unsuspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdWorkload := workloadForJob(g, jobKey)
					g.Expect(workload.HasQuotaReservation(createdWorkload)).Should(gomega.BeTrue())
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

				createdJob := &batchv1.Job{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, jobKey, createdJob)).Should(gomega.Succeed())
					g.Expect(*createdJob.Spec.Suspend).Should(gomega.BeFalse())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verifying the upstream PodGroup gang minCount matches the Kueue Workload pod count", func() {
				// The Job requests gang scheduling via spec.scheduling.schedulingPolicy.gang
				// without a minCount, so the upstream Job controller creates a PodGroup
				// owned by the Job with minCount defaulted to the Job's parallelism.
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(podGroupForJob(g, ns.Name, job.Name).Spec.SchedulingPolicy).Should(gomega.BeComparableTo(
						schedulingv1beta1.PodGroupSchedulingPolicy{
							Gang: &schedulingv1beta1.GangSchedulingPolicy{MinCount: parallelism},
						},
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should run a gang Job whose WorkloadPriorityClass value differs from its Pod priority", func() {
			podPriorityClass := utiltesting.MakePriorityClass("was-pod-priority-" + ns.Name).PriorityValue(100).Obj()
			behavioral.MustCreate(ctx, k8sClient, podPriorityClass)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, podPriorityClass, true)
			})
			workloadPriorityClass := utiltestingapi.MakeWorkloadPriorityClass("was-workload-priority-" + ns.Name).PriorityValue(9000).Obj()
			behavioral.MustCreate(ctx, k8sClient, workloadPriorityClass)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, workloadPriorityClass, true)
			})

			job := testingjob.MakeJob("was-priority-job", ns.Name).
				Queue("main").
				WorkloadPriorityClass(workloadPriorityClass.Name).
				PriorityClass(podPriorityClass.Name).
				Parallelism(2).
				Completions(2).
				Indexed(true).
				Scheduling(&batchv1.JobSchedulingConfiguration{
					SchedulingPolicy: &schedulingv1alpha3.WorkloadPodGroupSchedulingPolicy{
						Gang: &schedulingv1alpha3.WorkloadPodGroupGangSchedulingPolicy{},
					},
				}).
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				RequestAndLimit(corev1.ResourceMemory, "20Mi").
				TerminationGracePeriod(1).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("verifying that the Kueue Workload takes its priority from the WorkloadPriorityClass", func() {
				wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
				behavioral.ExpectWorkloadsWithWorkloadPriority(ctx, k8sClient, workloadPriorityClass.Name, workloadPriorityClass.Value, wlKey)
			})

			// kube-scheduler schedules a gang only when its Pods have the priority
			// of their PodGroup, so check that the gang runs too.
			ginkgo.By("verifying that the gang PodGroup and its Pods keep the PriorityClass priority and run", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					podGroups := &schedulingv1beta1.PodGroupList{}
					g.Expect(k8sClient.List(ctx, podGroups, client.InNamespace(ns.Name))).Should(gomega.Succeed())
					g.Expect(podGroups.Items).Should(gomega.HaveExactElements(gomega.SatisfyAll(
						gomega.HaveField("Spec.SchedulingPolicy.Gang", gomega.Not(gomega.BeNil())),
						gomega.HaveField("Spec.Priority", gomega.Equal(new(podPriorityClass.Value))),
					)))

					pods := &corev1.PodList{}
					g.Expect(k8sClient.List(ctx, pods, client.InNamespace(ns.Name), client.MatchingLabels{batchv1.JobNameLabel: job.Name})).Should(gomega.Succeed())
					g.Expect(pods.Items).Should(gomega.HaveLen(2))
					g.Expect(pods.Items).Should(gomega.HaveEach(gomega.SatisfyAll(
						gomega.HaveField("Spec.Priority", gomega.Equal(new(podPriorityClass.Value))),
						gomega.HaveField("Status.Phase", corev1.PodRunning),
					)))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should run a gang Job again after its Workload is deactivated and reactivated", func() {
			job := testingjob.MakeJob("was-reactivated-job", ns.Name).
				Queue("main").
				Parallelism(3).
				Completions(3).
				Indexed(true).
				Scheduling(&batchv1.JobSchedulingConfiguration{
					SchedulingPolicy: &schedulingv1alpha3.WorkloadPodGroupSchedulingPolicy{
						Gang: &schedulingv1alpha3.WorkloadPodGroupGangSchedulingPolicy{},
					},
				}).
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				RequestAndLimit(corev1.ResourceCPU, "200m").
				RequestAndLimit(corev1.ResourceMemory, "20Mi").
				TerminationGracePeriod(1).
				Obj()
			jobKey := client.ObjectKeyFromObject(job)
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("verifying that all Pods of the gang run with a gang PodGroup", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(podGroupForJob(g, ns.Name, job.Name).Spec.SchedulingPolicy).Should(gomega.BeComparableTo(
						schedulingv1beta1.PodGroupSchedulingPolicy{
							Gang: &schedulingv1beta1.GangSchedulingPolicy{MinCount: 3},
						},
					))
					g.Expect(podPhasesByCompletionIndex(g, ns.Name, job.Name)).Should(gomega.BeComparableTo(map[string]corev1.PodPhase{
						"0": corev1.PodRunning,
						"1": corev1.PodRunning,
						"2": corev1.PodRunning,
					}))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("deactivating the Kueue Workload", func() {
				wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
				behavioral.DeactivateWorkload(ctx, k8sClient, wlKey)
			})

			ginkgo.By("verifying that the Workload is evicted and the Job is suspended with no active Pods", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdWorkload := workloadForJob(g, jobKey)
					g.Expect(createdWorkload.Status.Conditions).Should(
						utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadEvicted, kueue.WorkloadDeactivated))
					g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusFalse(kueue.WorkloadAdmitted))
					g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusFalse(kueue.WorkloadQuotaReserved))

					createdJob := &batchv1.Job{}
					g.Expect(k8sClient.Get(ctx, jobKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(true)))

					g.Expect(podPhasesByCompletionIndex(g, ns.Name, job.Name)).Should(gomega.BeEmpty())
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("reactivating the Kueue Workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdWorkload := workloadForJob(g, jobKey)
					createdWorkload.Spec.Active = new(true)
					g.Expect(k8sClient.Update(ctx, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			// Only the scheduling policy is checked: the Job controller may keep the
			// PodGroup or replace it while the Job is suspended.
			ginkgo.By("verifying that the Workload is admitted again and all Pods of the gang run with a gang PodGroup", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdWorkload := workloadForJob(g, jobKey)
					g.Expect(createdWorkload.Status.Conditions).Should(
						utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadAdmitted, kueue.WorkloadAdmitted))
					g.Expect(podGroupForJob(g, ns.Name, job.Name).Spec.SchedulingPolicy).Should(gomega.BeComparableTo(
						schedulingv1beta1.PodGroupSchedulingPolicy{
							Gang: &schedulingv1beta1.GangSchedulingPolicy{MinCount: 3},
						},
					))
					g.Expect(podPhasesByCompletionIndex(g, ns.Name, job.Name)).Should(gomega.BeComparableTo(map[string]corev1.PodPhase{
						"0": corev1.PodRunning,
						"1": corev1.PodRunning,
						"2": corev1.PodRunning,
					}))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("A Job is partially admitted by Kueue", func() {
		var (
			onDemandRF       *kueue.ResourceFlavor
			localQueue       *kueue.LocalQueue
			clusterQueue     *kueue.ClusterQueue
			flavorOnDemand   string
			clusterQueueName string
		)
		ginkgo.BeforeEach(func() {
			flavorOnDemand = "on-demand-was-partial-" + ns.Name
			clusterQueueName = "cluster-queue-was-partial-" + ns.Name
			onDemandRF = utiltestingapi.MakeResourceFlavor(flavorOnDemand).
				NodeLabel("instance-type", "on-demand").Obj()
			behavioral.MustCreate(ctx, k8sClient, onDemandRF)
			// The quota fits 2 of the 3 Pods requested by each Job below.
			clusterQueue = utiltestingapi.MakeClusterQueue(clusterQueueName).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(flavorOnDemand).
						Resource(corev1.ResourceCPU, "1").
						Resource(corev1.ResourceMemory, "4Gi").
						Obj(),
				).
				Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, clusterQueue)
			localQueue = utiltestingapi.MakeLocalQueue("main", ns.Name).ClusterQueue(clusterQueueName).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, localQueue)
		})
		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteAllJobsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			gomega.Expect(behavioral.DeleteAllPodsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, onDemandRF, true)
			behavioral.ExpectAllPodsInNamespaceDeleted(ctx, k8sClient, ns)
		})

		// This test covers the initial scheduling of a partially admitted gang Job,
		// not its completion. The documentation advises against this combination
		// (site/content/en/docs/concepts/workload_aware_scheduling.md); revisit
		// this test if validation starts rejecting it.
		ginkgo.It("Should align the implicit gang minCount with the partially admitted parallelism", func() {
			job := testingjob.MakeJob("was-partial-gang-job", ns.Name).
				Queue("main").
				Parallelism(3).
				Completions(3).
				Indexed(true).
				SetAnnotation(workloadjob.JobMinParallelismAnnotation, "2").
				Scheduling(&batchv1.JobSchedulingConfiguration{
					SchedulingPolicy: &schedulingv1alpha3.WorkloadPodGroupSchedulingPolicy{
						Gang: &schedulingv1alpha3.WorkloadPodGroupGangSchedulingPolicy{},
					},
				}).
				Image(e2e.GetAgnHostImage(), e2e.BehaviorWaitForDeletion).
				RequestAndLimit(corev1.ResourceCPU, "500m").
				RequestAndLimit(corev1.ResourceMemory, "20Mi").
				TerminationGracePeriod(1).
				Obj()
			jobKey := client.ObjectKeyFromObject(job)
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("verifying that the Kueue Workload is admitted for 2 Pods", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdWorkload := workloadForJob(g, jobKey)
					g.Expect(createdWorkload.Status.Admission).ShouldNot(gomega.BeNil())
					g.Expect(createdWorkload.Status.Admission.PodSetAssignments).Should(gomega.BeComparableTo(
						[]kueue.PodSetAssignment{{
							Name: kueue.DefaultPodSetName,
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU:    kueue.ResourceFlavorReference(flavorOnDemand),
								corev1.ResourceMemory: kueue.ResourceFlavorReference(flavorOnDemand),
							},
							Count: new(int32(2)),
						}},
						cmpopts.IgnoreFields(kueue.PodSetAssignment{}, "ResourceUsage"),
					))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verifying that the Job runs with the admitted parallelism", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdJob := &batchv1.Job{}
					g.Expect(k8sClient.Get(ctx, jobKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.Suspend).Should(gomega.Equal(new(false)))
					g.Expect(createdJob.Spec.Parallelism).Should(gomega.Equal(new(int32(2))))
					g.Expect(createdJob.Spec.Completions).Should(gomega.Equal(new(int32(3))))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			// Without an explicit minCount, the gang minCount follows the Job's
			// parallelism, so it must drop from 3 to the admitted count.
			ginkgo.By("verifying that the PodGroup gang minCount matches the admitted count", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(podGroupForJob(g, ns.Name, job.Name).Spec.SchedulingPolicy).Should(gomega.BeComparableTo(
						schedulingv1beta1.PodGroupSchedulingPolicy{
							Gang: &schedulingv1beta1.GangSchedulingPolicy{MinCount: 2},
						},
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verifying that the admitted Pods run", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(podPhasesByCompletionIndex(g, ns.Name, job.Name)).Should(gomega.BeComparableTo(map[string]corev1.PodPhase{
						"0": corev1.PodRunning,
						"1": corev1.PodRunning,
					}))
				}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should finish a partially admitted Job that gets a Basic PodGroup", func() {
			job := testingjob.MakeJob("was-partial-basic-job", ns.Name).
				Queue("main").
				Parallelism(3).
				Completions(3).
				Indexed(true).
				SetAnnotation(workloadjob.JobMinParallelismAnnotation, "2").
				Image(e2e.GetAgnHostImage(), e2e.BehaviorExitFast).
				RequestAndLimit(corev1.ResourceCPU, "500m").
				RequestAndLimit(corev1.ResourceMemory, "20Mi").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)

			ginkgo.By("verifying that the Job controller creates a Basic PodGroup for the Job", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(podGroupForJob(g, ns.Name, job.Name).Spec.SchedulingPolicy).Should(gomega.BeComparableTo(
						schedulingv1beta1.PodGroupSchedulingPolicy{
							Basic: &schedulingv1beta1.BasicSchedulingPolicy{},
						},
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verifying that the Kueue Workload finishes successfully", func() {
				wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
				gomega.Eventually(func(g gomega.Gomega) {
					createdWorkload := &kueue.Workload{}
					g.Expect(k8sClient.Get(ctx, wlKey, createdWorkload)).Should(gomega.Succeed())
					g.Expect(createdWorkload.Status.Conditions).Should(
						utiltesting.HaveConditionStatusTrueAndReason(kueue.WorkloadFinished, kueue.WorkloadFinishedReasonSucceeded))
				}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
			})

			// A finished Workload keeps its admission, so the count can be checked
			// after the fast-exiting Pods are gone.
			ginkgo.By("verifying that the Kueue Workload was admitted for 2 Pods", func() {
				wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: ns.Name}
				createdWorkload := &kueue.Workload{}
				gomega.Expect(k8sClient.Get(ctx, wlKey, createdWorkload)).Should(gomega.Succeed())
				gomega.Expect(createdWorkload.Status.Admission).ShouldNot(gomega.BeNil())
				gomega.Expect(createdWorkload.Status.Admission.PodSetAssignments).Should(gomega.BeComparableTo(
					[]kueue.PodSetAssignment{{
						Name: kueue.DefaultPodSetName,
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU:    kueue.ResourceFlavorReference(flavorOnDemand),
							corev1.ResourceMemory: kueue.ResourceFlavorReference(flavorOnDemand),
						},
						Count: new(int32(2)),
					}},
					cmpopts.IgnoreFields(kueue.PodSetAssignment{}, "ResourceUsage"),
				))
			})
		})
	})
})

// workloadForJob fetches the Job identified by jobKey and returns the Kueue
// Workload owned by it, asserting both fetches succeed. It is intended for
// use inside a gomega.Eventually poll, since the Job's UID (needed to derive
// the Workload name) and the Workload itself may not be available yet.
func workloadForJob(g gomega.Gomega, jobKey types.NamespacedName) *kueue.Workload {
	ginkgo.GinkgoHelper()
	createdJob := &batchv1.Job{}
	g.Expect(k8sClient.Get(ctx, jobKey, createdJob)).Should(gomega.Succeed())

	wlLookupKey := types.NamespacedName{
		Name:      workloadjob.GetWorkloadNameForJob(jobKey.Name, createdJob.UID),
		Namespace: jobKey.Namespace,
	}
	createdWorkload := &kueue.Workload{}
	g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
	return createdWorkload
}

// podGroupForJob returns the upstream PodGroup owned by the given Job,
// asserting that exactly one exists. It is intended for use inside a
// gomega.Eventually poll.
func podGroupForJob(g gomega.Gomega, namespace, jobName string) *schedulingv1beta1.PodGroup {
	ginkgo.GinkgoHelper()
	podGroupList := &schedulingv1beta1.PodGroupList{}
	g.Expect(k8sClient.List(ctx, podGroupList, client.InNamespace(namespace))).Should(gomega.Succeed())

	var owned []*schedulingv1beta1.PodGroup
	for i := range podGroupList.Items {
		pg := &podGroupList.Items[i]
		for _, ownerRef := range pg.OwnerReferences {
			if ownerRef.Kind == "Job" && ownerRef.Name == jobName {
				owned = append(owned, pg)
			}
		}
	}
	g.Expect(owned).Should(gomega.HaveLen(1), "expected one PodGroup owned by the Job")
	return owned[0]
}

// podPhasesByCompletionIndex returns the phase of each Pod of the given
// Indexed Job, keyed by its completion index, asserting that each index has
// at most one Pod. Pods that are being deleted are skipped.
func podPhasesByCompletionIndex(g gomega.Gomega, namespace, jobName string) map[string]corev1.PodPhase {
	ginkgo.GinkgoHelper()
	pods := &corev1.PodList{}
	g.Expect(k8sClient.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels{batchv1.JobNameLabel: jobName})).Should(gomega.Succeed())

	phases := make(map[string]corev1.PodPhase, len(pods.Items))
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		index := pod.Annotations[batchv1.JobCompletionIndexAnnotation]
		g.Expect(phases).ShouldNot(gomega.HaveKey(index), "expected one active Pod per completion index")
		phases[index] = pod.Status.Phase
	}
	return phases
}
