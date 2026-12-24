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

package scheduler

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("Scheduler", func() {
	const (
		instanceKey = "cloud.provider.com/instance"
	)

	var (
		ns                  *corev1.Namespace
		onDemandFlavor      *kueue.ResourceFlavor
		spotTaintedFlavor   *kueue.ResourceFlavor
		spotUntaintedFlavor *kueue.ResourceFlavor
		spotToleration      corev1.Toleration
		cqs                 []*kueue.ClusterQueue
	)

	var createQueue = func(cq *kueue.ClusterQueue) *kueue.ClusterQueue {
		behavioral.MustCreate(ctx, k8sClient, cq)
		cqs = append(cqs, cq)

		lq := utiltestingapi.MakeLocalQueue(cq.Name, ns.Name).ClusterQueue(cq.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, lq)
		return cq
	}

	var createWorkloadWithPriority = func(queue kueue.LocalQueueName, cpuRequests string, priority int32) *kueue.Workload {
		wl := utiltestingapi.MakeWorkloadWithGeneratedName("workload-", ns.Name).
			Priority(priority).
			Queue(queue).
			Request(corev1.ResourceCPU, cpuRequests).Obj()
		behavioral.MustCreate(ctx, k8sClient, wl)
		return wl
	}

	ginkgo.BeforeEach(func() {
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		onDemandFlavor = utiltestingapi.MakeResourceFlavor("on-demand").NodeLabel(instanceKey, "on-demand").Obj()
		behavioral.MustCreate(ctx, k8sClient, onDemandFlavor)

		spotTaintedFlavor = utiltestingapi.MakeResourceFlavor("spot-tainted").
			NodeLabel(instanceKey, "spot-tainted").
			Taint(corev1.Taint{
				Key:    instanceKey,
				Value:  "spot-tainted",
				Effect: corev1.TaintEffectNoSchedule,
			}).Obj()

		spotToleration = corev1.Toleration{
			Key:      instanceKey,
			Operator: corev1.TolerationOpEqual,
			Value:    spotTaintedFlavor.Name,
			Effect:   corev1.TaintEffectNoSchedule,
		}

		spotUntaintedFlavor = utiltestingapi.MakeResourceFlavor("spot-untainted").NodeLabel(instanceKey, "spot-untainted").Obj()
	})
	ginkgo.JustAfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})
	ginkgo.AfterEach(func() {
		for _, cq := range cqs {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		}
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, onDemandFlavor, true)
	})

	ginkgo.When("Scheduling workloads on clusterQueues", func() {
		var (
			admissionCheck1        *kueue.AdmissionCheck
			admissionCheck2        *kueue.AdmissionCheck
			prodClusterQ           *kueue.ClusterQueue
			devClusterQ            *kueue.ClusterQueue
			podsCountClusterQ      *kueue.ClusterQueue
			podsCountOnlyClusterQ  *kueue.ClusterQueue
			preemptionClusterQ     *kueue.ClusterQueue
			admissionCheckClusterQ *kueue.ClusterQueue
			prodQueue              *kueue.LocalQueue
			devQueue               *kueue.LocalQueue
			podsCountQueue         *kueue.LocalQueue
			podsCountOnlyQueue     *kueue.LocalQueue
			preemptionQueue        *kueue.LocalQueue
			admissionCheckQueue    *kueue.LocalQueue
			cqsStopPolicy          *kueue.StopPolicy
			lqsStopPolicy          *kueue.StopPolicy
		)

		ginkgo.JustBeforeEach(func() {
			behavioral.MustCreate(ctx, k8sClient, spotTaintedFlavor)
			behavioral.MustCreate(ctx, k8sClient, spotUntaintedFlavor)
			cqsStopPolicy := ptr.Deref(cqsStopPolicy, kueue.None)
			lqsStopPolicy := ptr.Deref(lqsStopPolicy, kueue.None)

			admissionCheck1 = utiltestingapi.MakeAdmissionCheck("check1").ControllerName("ctrl").Obj()
			behavioral.MustCreate(ctx, k8sClient, admissionCheck1)
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, admissionCheck1, metav1.ConditionTrue)

			admissionCheck2 = utiltestingapi.MakeAdmissionCheck("check2").ControllerName("ctrl").Obj()
			behavioral.MustCreate(ctx, k8sClient, admissionCheck2)
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, admissionCheck2, metav1.ConditionTrue)

			prodClusterQ = utiltestingapi.MakeClusterQueue("prod-cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("spot-tainted").Resource(corev1.ResourceCPU, "5", "5").Obj(),
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).
				Cohort("prod-cohort").
				StopPolicy(cqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, prodClusterQ)

			devClusterQ = utiltestingapi.MakeClusterQueue("dev-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("spot-untainted").Resource(corev1.ResourceCPU, "5").Obj(),
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).
				StopPolicy(cqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, devClusterQ)

			podsCountClusterQ = utiltestingapi.MakeClusterQueue("pods-count-cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").
						Resource(corev1.ResourceCPU, "100").
						Resource(corev1.ResourcePods, "5").
						Obj(),
				).
				StopPolicy(cqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, podsCountClusterQ)

			podsCountOnlyClusterQ = utiltestingapi.MakeClusterQueue("pods-count-only-cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").
						Resource(corev1.ResourcePods, "5").
						Obj(),
				).
				StopPolicy(cqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, podsCountOnlyClusterQ)

			preemptionClusterQ = utiltestingapi.MakeClusterQueue("preemption-cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "3").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				StopPolicy(cqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, preemptionClusterQ)

			admissionCheckClusterQ = utiltestingapi.MakeClusterQueue("admission-check-cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).
				AdmissionChecks("check1", "check2").
				StopPolicy(cqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, admissionCheckClusterQ)

			prodQueue = utiltestingapi.MakeLocalQueue("prod-queue", ns.Name).
				StopPolicy(lqsStopPolicy).
				ClusterQueue(prodClusterQ.Name).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, prodQueue)

			devQueue = utiltestingapi.MakeLocalQueue("dev-queue", ns.Name).
				ClusterQueue(devClusterQ.Name).
				StopPolicy(lqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, devQueue)

			podsCountQueue = utiltestingapi.MakeLocalQueue("pods-count-queue", ns.Name).
				ClusterQueue(podsCountClusterQ.Name).
				StopPolicy(lqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, podsCountQueue)

			podsCountOnlyQueue = utiltestingapi.MakeLocalQueue("pods-count-only-queue", ns.Name).
				ClusterQueue(podsCountOnlyClusterQ.Name).
				StopPolicy(lqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, podsCountOnlyQueue)

			preemptionQueue = utiltestingapi.MakeLocalQueue("preemption-queue", ns.Name).
				ClusterQueue(preemptionClusterQ.Name).
				StopPolicy(lqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, preemptionQueue)

			admissionCheckQueue = utiltestingapi.MakeLocalQueue("admission-check-queue", ns.Name).
				ClusterQueue(admissionCheckClusterQ.Name).
				StopPolicy(lqsStopPolicy).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, admissionCheckQueue)
		})

		ginkgo.JustAfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prodClusterQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, devClusterQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, podsCountClusterQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, podsCountOnlyClusterQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, preemptionClusterQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, admissionCheckClusterQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, admissionCheck2, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, admissionCheck1, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotTaintedFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotUntaintedFlavor, true)
		})

		ginkgo.It("Should admit workloads as they fit in their ClusterQueue", framework.SlowSpec, func() {
			ginkgo.By("checking the first prod workload gets admitted")
			prodWl1 := utiltestingapi.MakeWorkload("prod-wl1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, prodWl1)
			prodWl1Admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(prodClusterQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "2").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, prodWl1, prodWl1Admission)
			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodClusterQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 1)

			ginkgo.By("checking a second no-fit workload does not get admitted")
			prodWl2 := utiltestingapi.MakeWorkload("prod-wl2", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "5").Obj()
			behavioral.MustCreate(ctx, k8sClient, prodWl2)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, prodWl2)
			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 1)
			behavioral.ExpectCQResourcePendingMetric(prodClusterQ, string(corev1.ResourceCPU), gomega.Equal(5.0))

			ginkgo.By("checking a workload with replica count 0 gets admitted")
			emptyWl := utiltestingapi.MakeWorkload("empty-wl", ns.Name).
				Queue(kueue.LocalQueueName(prodQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 0).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, emptyWl)

			ginkgo.By("checking jobSet with no replica do nopt modify metrics", func() {
				emptyWlAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(prodClusterQ.Name)).PodSets(
					kueue.PodSetAssignment{
						Name: kueue.DefaultPodSetName,
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU: "on-demand",
						},
						ResourceUsage: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("0"),
						},
						Count: new(int32(0)),
					}).Obj()

				behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, emptyWl, emptyWlAdmission)
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodClusterQ.Name, emptyWl)
				behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 1)
				behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 2)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodClusterQ, "", 2)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 2)
			})

			ginkgo.By("finishing the empty workload", func() {
				integration.FinishWorkloads(ctx, k8sClient, emptyWl)
			})

			ginkgo.By("checking a dev workload gets admitted")
			devWl := utiltestingapi.MakeWorkload("dev-wl", ns.Name).Queue(kueue.LocalQueueName(devQueue.Name)).Request(corev1.ResourceCPU, "5").Obj()
			behavioral.MustCreate(ctx, k8sClient, devWl)
			spotUntaintedFlavorAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(devClusterQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "spot-untainted", "5").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, devWl, spotUntaintedFlavorAdmission)
			behavioral.ExpectPendingWorkloadsMetric(devClusterQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(devClusterQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(devClusterQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(devClusterQ, "", 1)

			ginkgo.By("checking the second workload gets admitted when the first workload finishes")
			integration.FinishWorkloads(ctx, k8sClient, prodWl1)
			prodWl2Admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(prodClusterQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "5").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, prodWl2, prodWl2Admission)
			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 0)
			behavioral.ExpectCQResourcePendingMetric(prodClusterQ, string(corev1.ResourceCPU), gomega.Equal(0.0))
			behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodClusterQ, "", 3)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 3)
		})

		ginkgo.It("Should admit workloads as number of pods allows it", func() {
			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Queue(kueue.LocalQueueName(podsCountQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				Obj()

			ginkgo.By("checking the first workload gets created and admitted", func() {
				behavioral.MustCreate(ctx, k8sClient, wl1)
				wl1Admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(podsCountClusterQ.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "6").
						Assignment(corev1.ResourcePods, "on-demand", "3").
						Count(3).
						Obj()).
					Obj()
				behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl1, wl1Admission)
				behavioral.ExpectPendingWorkloadsMetric(podsCountClusterQ, 0, 0)
				behavioral.ExpectReservingActiveWorkloadsMetric(podsCountClusterQ, 1)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(podsCountClusterQ, "", 1)
				behavioral.ExpectLQQuotaReservedWorkloadsTotalMetric(podsCountQueue, "", 1)
				behavioral.ExpectLocalQueueReservedWaitTimeMetric(podsCountQueue, "", 1)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(podsCountClusterQ, "", 1)
			})

			wl2 := utiltestingapi.MakeWorkload("wl2", ns.Name).
				Queue(kueue.LocalQueueName(podsCountQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				Obj()

			wl3 := utiltestingapi.MakeWorkload("wl3", ns.Name).
				Queue(kueue.LocalQueueName(podsCountQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				Obj()

			ginkgo.By("creating the next two workloads", func() {
				behavioral.MustCreate(ctx, k8sClient, wl2)
				behavioral.MustCreate(ctx, k8sClient, wl3)
			})

			ginkgo.By("checking the second workload is pending and the third admitted", func() {
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, podsCountClusterQ.Name, wl1, wl3)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
				behavioral.ExpectPendingWorkloadsMetric(podsCountClusterQ, 0, 1)
				behavioral.ExpectReservingActiveWorkloadsMetric(podsCountClusterQ, 2)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(podsCountClusterQ, "", 2)
				behavioral.ExpectLQQuotaReservedWorkloadsTotalMetric(podsCountQueue, "", 2)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(podsCountClusterQ, "", 2)
			})

			ginkgo.By("finishing the first workload", func() {
				integration.FinishWorkloads(ctx, k8sClient, wl1)
			})

			ginkgo.By("checking the second workload is also admitted", func() {
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, podsCountClusterQ.Name, wl2, wl3)
				behavioral.ExpectPendingWorkloadsMetric(podsCountClusterQ, 0, 0)
				behavioral.ExpectReservingActiveWorkloadsMetric(podsCountClusterQ, 2)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(podsCountClusterQ, "", 3)
				behavioral.ExpectLQQuotaReservedWorkloadsTotalMetric(podsCountQueue, "", 3)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(podsCountClusterQ, "", 3)
			})
		})

		ginkgo.It("Should admit workloads as the number of pods (only) allows it", func() {
			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Queue(kueue.LocalQueueName(podsCountOnlyQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Obj()).
				Obj()

			ginkgo.By("checking the first workload gets created and admitted", func() {
				behavioral.MustCreate(ctx, k8sClient, wl1)
				wl1Admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(podsCountOnlyClusterQ.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourcePods, "on-demand", "3").
						Count(3).
						Obj()).
					Obj()
				behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl1, wl1Admission)
				behavioral.ExpectPendingWorkloadsMetric(podsCountOnlyClusterQ, 0, 0)
				behavioral.ExpectReservingActiveWorkloadsMetric(podsCountOnlyClusterQ, 1)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(podsCountOnlyClusterQ, "", 1)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(podsCountOnlyClusterQ, "", 1)
			})

			wl2 := utiltestingapi.MakeWorkload("wl2", ns.Name).
				Queue(kueue.LocalQueueName(podsCountOnlyQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Obj()).
				Obj()

			wl3 := utiltestingapi.MakeWorkload("wl3", ns.Name).
				Queue(kueue.LocalQueueName(podsCountOnlyQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					Obj()).
				Obj()

			ginkgo.By("creating the next two workloads", func() {
				behavioral.MustCreate(ctx, k8sClient, wl2)
				behavioral.MustCreate(ctx, k8sClient, wl3)
			})

			ginkgo.By("checking the second workload is pending and the third admitted", func() {
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, podsCountOnlyClusterQ.Name, wl1, wl3)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
				behavioral.ExpectPendingWorkloadsMetric(podsCountOnlyClusterQ, 0, 1)
				behavioral.ExpectReservingActiveWorkloadsMetric(podsCountOnlyClusterQ, 2)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(podsCountOnlyClusterQ, "", 2)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(podsCountOnlyClusterQ, "", 2)
			})

			ginkgo.By("finishing the first workload", func() {
				integration.FinishWorkloads(ctx, k8sClient, wl1)
			})

			ginkgo.By("checking the second workload is also admitted", func() {
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, podsCountOnlyClusterQ.Name, wl2, wl3)
				behavioral.ExpectPendingWorkloadsMetric(podsCountOnlyClusterQ, 0, 0)
				behavioral.ExpectReservingActiveWorkloadsMetric(podsCountOnlyClusterQ, 2)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(podsCountOnlyClusterQ, "", 3)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(podsCountOnlyClusterQ, "", 3)
			})
		})

		ginkgo.It("Should admit workloads when resources are dynamically reclaimed", func() {
			firstWl := utiltestingapi.MakeWorkload("first-wl", ns.Name).Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("first", 1).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("second", 1).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("third", 1).Request(corev1.ResourceCPU, "1").Obj(),
				).
				Obj()
			ginkgo.By("Creating first workload", func() {
				behavioral.MustCreate(ctx, k8sClient, firstWl)

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, firstWl)
				behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 0)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(preemptionClusterQ, "", 1)
			})

			ginkgo.By("Reclaim one pod from the first workload", func() {
				integration.UpdateReclaimablePods(ctx, k8sClient, firstWl, []kueue.ReclaimablePod{{Name: "third", Count: 1}})
				behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 0)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(preemptionClusterQ, "", 1)
			})

			secondWl := utiltestingapi.MakeWorkload("second-wl", ns.Name).Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("first", 1).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("second", 1).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("third", 1).Request(corev1.ResourceCPU, "1").Obj(),
				).
				Priority(100).
				Obj()
			ginkgo.By("Creating the second workload", func() {
				behavioral.MustCreate(ctx, k8sClient, secondWl)

				behavioral.FinishEvictionForWorkloads(ctx, k8sClient, firstWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, secondWl)
				behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 1)
				behavioral.ExpectReservingActiveWorkloadsMetric(preemptionClusterQ, 1)
			})

			ginkgo.By("Reclaim two pods from the second workload so that the first workload is resumed", func() {
				reclaimablePods := []kueue.ReclaimablePod{{Name: "first", Count: 1}, {Name: "second", Count: 1}}
				integration.UpdateReclaimablePods(ctx, k8sClient, secondWl, reclaimablePods)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, firstWl, secondWl)
				behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 0)
				behavioral.ExpectReservingActiveWorkloadsMetric(preemptionClusterQ, 2)
			})
		})

		ginkgo.It("Should admit workloads when resources are gradually released", func() {
			firstWl := utiltestingapi.MakeWorkload("first-wl", ns.Name).Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("first", 1).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("second", 1).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("third", 1).Request(corev1.ResourceCPU, "1").Obj(),
				).
				Obj()
			ginkgo.By("Creating first workload and admitting it", func() {
				behavioral.MustCreate(ctx, k8sClient, firstWl)

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, firstWl)
				behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 0)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(preemptionClusterQ, "", 1)
			})

			secondWl := utiltestingapi.MakeWorkload("second-wl", ns.Name).Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("first", 1).Request(corev1.ResourceCPU, "1").Obj(),
				).
				Obj()
			ginkgo.By("Creating the second workload which is pending", func() {
				behavioral.MustCreate(ctx, k8sClient, secondWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, firstWl)
				behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 1)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(preemptionClusterQ, "", 1)
			})

			ginkgo.By("Reclaim one pod from the first workload and admitting the second one", func() {
				integration.UpdateReclaimablePods(ctx, k8sClient, firstWl, []kueue.ReclaimablePod{{Name: "third", Count: 1}})
				behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 0)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(preemptionClusterQ, "", 2)
			})
		})

		ginkgo.It("Should not admit workloads when resources are dynamically reclaimed and the reclaimablePods feature gate is off", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ReclaimablePods, false)

			firstWl := utiltestingapi.MakeWorkload("first-wl", ns.Name).Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("first", 1).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("second", 1).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("third", 1).Request(corev1.ResourceCPU, "1").Obj(),
				).
				Obj()
			ginkgo.By("Creating first workload and admitting it", func() {
				behavioral.MustCreate(ctx, k8sClient, firstWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, firstWl)
				behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 0)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(preemptionClusterQ, "", 1)
			})

			ginkgo.By("Creating the second workload which is pending", func() {
				secondWl := utiltestingapi.MakeWorkload("second-wl", ns.Name).Queue(kueue.LocalQueueName(preemptionQueue.Name)).
					PodSets(
						*utiltestingapi.MakePodSet("first", 1).Request(corev1.ResourceCPU, "1").Obj(),
					).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, secondWl)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, firstWl)
				behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 1)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(preemptionClusterQ, "", 1)
			})

			ginkgo.By("Reclaim one pod from the first workload and admitting the second one", func() {
				integration.UpdateReclaimablePods(ctx, k8sClient, firstWl, []kueue.ReclaimablePod{{Name: "third", Count: 1}})
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, firstWl)
				behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 1)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(preemptionClusterQ, "", 1)
			})
		})

		ginkgo.It("Should admit workloads with admission checks", func() {
			wl1 := utiltestingapi.MakeWorkload("admission-check-wl1", ns.Name).
				Queue(kueue.LocalQueueName(admissionCheckQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				Obj()

			ginkgo.By("checking the first workload gets created and gets quota reserved", func() {
				behavioral.MustCreate(ctx, k8sClient, wl1)
				wl1Admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(admissionCheckClusterQ.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(onDemandFlavor.Name), "2").
						Obj()).
					Obj()
				behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl1, wl1Admission)
				behavioral.ExpectPendingWorkloadsMetric(admissionCheckClusterQ, 0, 0)
				behavioral.ExpectReservingActiveWorkloadsMetric(admissionCheckClusterQ, 1)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(admissionCheckClusterQ, "", 1)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(admissionCheckClusterQ, "", 0)
			})
		})

		ginkgo.When("Hold ClusterQueue at startup", func() {
			ginkgo.BeforeEach(func() {
				cqsStopPolicy = new(kueue.Hold)
			})
			ginkgo.AfterEach(func() {
				cqsStopPolicy = nil
			})
			ginkgo.It("Should admit workloads according to their priorities", func() {
				const lowPrio, midPrio, highPrio = 0, 10, 100

				wlLow := utiltestingapi.MakeWorkload("wl-low-priority", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(lowPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, wlLow)
				wlMid1 := utiltestingapi.MakeWorkload("wl-mid-priority-1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(midPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, wlMid1)
				wlMid2 := utiltestingapi.MakeWorkload("wl-mid-priority-2", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(midPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, wlMid2)
				wlHigh1 := utiltestingapi.MakeWorkload("wl-high-priority-1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(highPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, wlHigh1)
				wlHigh2 := utiltestingapi.MakeWorkload("wl-high-priority-2", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(highPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, wlHigh2)

				behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 5)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 0)

				behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, prodClusterQ, kueue.None)

				ginkgo.By("checking the workloads with high priority get admitted")
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodClusterQ.Name, wlHigh1, wlHigh2)

				ginkgo.By("checking the lower-priority workloads are not admitted")
				behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 3)
				behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 2)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodClusterQ, "", 2)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 2)

				ginkgo.By("after the high priority workloads finish, only the mid priority workloads should be admitted")
				integration.FinishWorkloads(ctx, k8sClient, wlHigh1, wlHigh2)

				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodClusterQ.Name, wlMid1, wlMid2)
				behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 1)
				behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 2)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodClusterQ, "", 4)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 4)
			})
		})

		ginkgo.It("when PriorityBoost is enabled, boosting a low-priority pending workload preempts the running workload", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PriorityBoost, true)
			const lowPrio, midPrio = 0, 10
			// preemptionClusterQ has 3 CPU and allows within-cluster preemption by effective priority
			wlMid1 := utiltestingapi.MakeWorkload("wl-mid-1", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				Priority(midPrio).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlMid1)
			ginkgo.By("first mid priority workload gets admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlMid1)

			wlMid2 := utiltestingapi.MakeWorkload("wl-mid-2", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				Priority(midPrio).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlMid2)
			ginkgo.By("second mid priority workload is pending")
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlMid2)

			wlLow := utiltestingapi.MakeWorkload("wl-low", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				Priority(lowPrio).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlLow)
			ginkgo.By("low priority workload is pending (two pending workloads)")
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlMid2, wlLow)

			ginkgo.By("boost the low priority workload to be high")
			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlLow), &wl)).To(gomega.Succeed())
				wl.Spec.PriorityBoost = new(int32(100))
				g.Expect(k8sClient.Update(ctx, &wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("boosted workload preempts the running workload")
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlMid1)
			ginkgo.By("finish eviction so the slot is freed and boosted workload can be admitted")
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlMid1)
			ginkgo.By("boosted workload is admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlLow)
			ginkgo.By("verify the second mid priority workload is still pending")
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlMid2)
		})

		ginkgo.It("when PriorityBoost is enabled, boosting an admitted Workload without a WorkloadPriorityClass, re-evaluates pending Workloads", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PriorityBoost, true)

			wlAdmitted := utiltestingapi.MakeWorkload("wl-admitted-no-class", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlAdmitted)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlAdmitted)

			wlPending := utiltestingapi.MakeWorkload("wl-pending-no-class", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlPending)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlPending)

			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlAdmitted), &wl)).To(gomega.Succeed())
				wl.Spec.PriorityBoost = new(int32(-100))
				g.Expect(k8sClient.Update(ctx, &wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlAdmitted)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlAdmitted)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlPending)
		})

		ginkgo.It("when a Workload preempted after its interval returns to the queue with a yield time and the YieldTime gate is enabled, "+
			"it waits behind the Workloads that were already pending and ahead of the Workloads created after its yield time", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PriorityBoost, true)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.YieldTime, true)

			// preemptionClusterQ has 3 CPU, so it runs one of these Workloads at a time.
			// The requests differ so that Kueue does not treat the Workloads as equivalent.
			wlYielded := utiltestingapi.MakeWorkload("wl-yielded", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlYielded)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlYielded)

			behavioral.WaitForNextSecondAfterCreation(wlYielded)

			wlA := utiltestingapi.MakeWorkload("wl-a", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "1800m").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlA)

			behavioral.WaitForNextSecondAfterCreation(wlA)

			wlB := utiltestingapi.MakeWorkload("wl-b", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "1900m").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlB)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlA, wlB)

			ginkgo.By("setting a negative boost on wl-yielded, as the booster does after the interval")
			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlYielded), &wl)).To(gomega.Succeed())
				wl.Spec.PriorityBoost = new(int32(-100))
				g.Expect(k8sClient.Update(ctx, &wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlYielded)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlYielded)

			ginkgo.By("checking that wl-a, the oldest pending Workload, is admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlA)

			ginkgo.By("removing the negative boost from wl-yielded and writing a yield time one second after wl-b was created, as the booster does with RoundRobin")
			yieldTime := metav1.NewTime(wlB.CreationTimestamp.Add(time.Second))
			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlYielded), &wl)).To(gomega.Succeed())
				wl.Spec.PriorityBoost = nil
				wl.Spec.YieldTime = &yieldTime
				g.Expect(k8sClient.Update(ctx, &wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlYielded, wlB)

			// The yield time can be later than the time it was written, so wait from the yield time.
			ginkgo.By("waiting until the second after the yield time, so that wl-c is created after the yield time")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(time.Now()).To(gomega.BeTemporally(">", yieldTime.Add(time.Second)))
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

			wlC := utiltestingapi.MakeWorkload("wl-c", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "1700m").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlC)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlYielded, wlB, wlC)

			ginkgo.By("finishing wl-a")
			integration.FinishWorkloads(ctx, k8sClient, wlA)

			ginkgo.By("checking that wl-b, which was pending before the yield time, is admitted before wl-yielded")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlB)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlYielded, wlC)

			ginkgo.By("finishing wl-b")
			integration.FinishWorkloads(ctx, k8sClient, wlB)

			ginkgo.By("checking that wl-yielded is admitted before wl-c, which was created after the yield time")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlYielded)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlC)
		})

		ginkgo.It("when a Workload preempted after its interval returns to the queue with a yield time and the YieldTime gate is disabled, Kueue ignores the yield time", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PriorityBoost, true)
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.YieldTime, false)

			// preemptionClusterQ has 3 CPU, so it runs one of these Workloads at a time.
			// The requests differ so that Kueue does not treat the Workloads as equivalent.
			wlYielded := utiltestingapi.MakeWorkload("wl-yielded", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlYielded)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlYielded)

			behavioral.WaitForNextSecondAfterCreation(wlYielded)

			wlA := utiltestingapi.MakeWorkload("wl-a", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "1800m").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlA)

			behavioral.WaitForNextSecondAfterCreation(wlA)

			wlB := utiltestingapi.MakeWorkload("wl-b", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "1900m").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlB)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlA, wlB)

			ginkgo.By("setting a negative boost on wl-yielded, as the booster does after the interval")
			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlYielded), &wl)).To(gomega.Succeed())
				wl.Spec.PriorityBoost = new(int32(-100))
				g.Expect(k8sClient.Update(ctx, &wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlYielded)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlYielded)

			ginkgo.By("checking that wl-a, the oldest pending Workload, is admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlA)

			ginkgo.By("removing the negative boost from wl-yielded and writing a yield time one second after wl-b was created, as the booster does with RoundRobin")
			yieldTime := metav1.NewTime(wlB.CreationTimestamp.Add(time.Second))
			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlYielded), &wl)).To(gomega.Succeed())
				wl.Spec.PriorityBoost = nil
				wl.Spec.YieldTime = &yieldTime
				g.Expect(k8sClient.Update(ctx, &wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking that the API server stores the yield time")
			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlYielded), &wl)).To(gomega.Succeed())
				g.Expect(wl.Spec.YieldTime).NotTo(gomega.BeNil())
				g.Expect(wl.Spec.YieldTime.Time).To(gomega.BeTemporally("==", yieldTime.Time))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlYielded, wlB)

			ginkgo.By("finishing wl-a")
			integration.FinishWorkloads(ctx, k8sClient, wlA)

			ginkgo.By("checking that wl-yielded, which was created first, is admitted before wl-b")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlYielded)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlB)
		})

		ginkgo.It("when a Workload with a yield time is preempted by a higher-priority Workload, it keeps the yield time and returns to its place in the queue", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.YieldTime, true)

			// preemptionClusterQ has 3 CPU, so it runs one of these Workloads at a time.
			// The requests differ so that Kueue does not treat the Workloads as equivalent.
			preempted := utiltestingapi.MakeWorkload("wl-preempted", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, preempted)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, preempted)

			behavioral.WaitForNextSecondAfterCreation(preempted)

			queuedBefore := utiltestingapi.MakeWorkload("wl-queued-before-yield", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "1800m").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, queuedBefore)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, queuedBefore)

			// Without the yield time, the admitted Workload would return ahead of queuedBefore, because it was created first.
			ginkgo.By("writing on the admitted Workload a yield time one second after the pending Workload was created")
			yieldTime := metav1.NewTime(queuedBefore.CreationTimestamp.Add(time.Second))
			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(preempted), &wl)).To(gomega.Succeed())
				wl.Spec.YieldTime = &yieldTime
				g.Expect(k8sClient.Update(ctx, &wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// The yield time can be later than the time it was written, so wait from the yield time.
			ginkgo.By("waiting until the second after the yield time, so that the next Workload is created after the yield time")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(time.Now()).To(gomega.BeTemporally(">", yieldTime.Add(time.Second)))
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

			queuedAfter := utiltestingapi.MakeWorkload("wl-queued-after-yield", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "1900m").
				Priority(0).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, queuedAfter)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, queuedBefore, queuedAfter)

			ginkgo.By("creating a higher-priority Workload that preempts the admitted Workload during its interval")
			high := utiltestingapi.MakeWorkload("wl-high", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "3").
				Priority(100).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, high)
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, preempted)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, preempted)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, high)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, preempted, queuedBefore, queuedAfter)

			ginkgo.By("finishing the higher-priority Workload")
			integration.FinishWorkloads(ctx, k8sClient, high)

			ginkgo.By("the Workload that was pending before the yield time is admitted before the preempted Workload")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, queuedBefore)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, preempted, queuedAfter)

			ginkgo.By("the preempted Workload is admitted before the Workload created after the yield time")
			integration.FinishWorkloads(ctx, k8sClient, queuedBefore)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, preempted)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, queuedAfter)
		})

		ginkgo.DescribeTable("when PriorityBoost is enabled, changing an admitted Workload's boost with a Pod PriorityClass re-evaluates pending Workloads", func(newBoost *int32) {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PriorityBoost, true)

			wlAdmitted := utiltestingapi.MakeWorkload("wl-admitted", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				PodPriorityClassRef("pod-priority").
				Priority(0).
				PriorityBoost(100).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlAdmitted)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlAdmitted)

			wlPending := utiltestingapi.MakeWorkload("wl-pending", ns.Name).
				Queue(kueue.LocalQueueName(preemptionQueue.Name)).
				Request(corev1.ResourceCPU, "2").
				PodPriorityClassRef("pod-priority").
				Priority(0).
				PriorityBoost(50).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlPending)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlPending)
			behavioral.ExpectPendingWorkloadsMetric(preemptionClusterQ, 0, 1)

			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlAdmitted), &wl)).To(gomega.Succeed())
				wl.Spec.PriorityBoost = newBoost
				g.Expect(k8sClient.Update(ctx, &wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wlAdmitted)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wlAdmitted)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, preemptionClusterQ.Name, wlPending)
		},
			ginkgo.Entry("with a decreased boost", new(int32(-100))),
			ginkgo.Entry("with a removed boost", (*int32)(nil)),
		)

		ginkgo.When("Hold LocalQueue at startup", func() {
			ginkgo.BeforeEach(func() {
				lqsStopPolicy = new(kueue.Hold)
			})
			ginkgo.AfterEach(func() {
				lqsStopPolicy = nil
			})
			ginkgo.It("Should admit workloads according to their priorities", func() {
				const lowPrio, midPrio, highPrio = 0, 10, 100

				wlLow := utiltestingapi.MakeWorkload("wl-low-priority", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(lowPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, wlLow)
				wlMid1 := utiltestingapi.MakeWorkload("wl-mid-priority-1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(midPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, wlMid1)
				wlMid2 := utiltestingapi.MakeWorkload("wl-mid-priority-2", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(midPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, wlMid2)
				wlHigh1 := utiltestingapi.MakeWorkload("wl-high-priority-1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(highPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, wlHigh1)
				wlHigh2 := utiltestingapi.MakeWorkload("wl-high-priority-2", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(highPrio).Obj()
				behavioral.MustCreate(ctx, k8sClient, wlHigh2)

				behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 0)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 0)

				behavioral.SetLocalQueueStopPolicy(ctx, k8sClient, prodQueue, kueue.None)

				ginkgo.By("checking the workloads with high priority get admitted")
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodClusterQ.Name, wlHigh1, wlHigh2)

				ginkgo.By("checking the lower-priority workloads are not admitted")
				behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 3)
				behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 2)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodClusterQ, "", 2)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 2)

				ginkgo.By("after the high priority workloads finish, only the mid priority workloads should be admitted")
				integration.FinishWorkloads(ctx, k8sClient, wlHigh1, wlHigh2)

				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodClusterQ.Name, wlMid1, wlMid2)
				behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 1)
				behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 2)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodClusterQ, "", 4)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 4)
			})
		})

		ginkgo.It("Should admit two small workloads after a big one finishes", func() {
			bigWl := utiltestingapi.MakeWorkload("big-wl", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "5").Obj()
			ginkgo.By("Creating big workload")
			behavioral.MustCreate(ctx, k8sClient, bigWl)

			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodClusterQ.Name, bigWl)
			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodClusterQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 1)

			smallWl1 := utiltestingapi.MakeWorkload("small-wl-1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2.5").Obj()
			smallWl2 := utiltestingapi.MakeWorkload("small-wl-2", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2.5").Obj()
			ginkgo.By("Creating two small workloads")
			behavioral.MustCreate(ctx, k8sClient, smallWl1)
			behavioral.MustCreate(ctx, k8sClient, smallWl2)

			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 2)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 1)

			ginkgo.By("Marking the big workload as finished")
			integration.FinishWorkloads(ctx, k8sClient, bigWl)

			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodClusterQ.Name, smallWl1, smallWl2)
			behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodClusterQ, 2)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodClusterQ, "", 3)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 3)
		})

		ginkgo.It("Reclaimed resources are not accounted during admission", func() {
			wl := utiltestingapi.MakeWorkload("first-wl", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "3").Obj()).
				Obj()
			ginkgo.By("Creating the workload", func() {
				behavioral.MustCreate(ctx, k8sClient, wl)

				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
				behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 1)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 0)
			})
			ginkgo.By("Mark one pod as reclaimable", func() {
				integration.UpdateReclaimablePods(ctx, k8sClient, wl, []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}})
				behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodClusterQ.Name, wl)
				behavioral.ExpectPendingWorkloadsMetric(prodClusterQ, 0, 0)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(prodClusterQ, "", 1)

				createWl := &kueue.Workload{}
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), createWl)).To(gomega.Succeed())
				gomega.Expect(*createWl.Status.Admission.PodSetAssignments[0].Count).To(gomega.Equal(int32(1)))
			})
		})

		ginkgo.It("Should admit workload with zero quantity request for resource not in ClusterQueue", func() {
			wl := utiltestingapi.MakeWorkload("zero-resource-wl", ns.Name).
				Queue(kueue.LocalQueueName(devQueue.Name)).
				Request(corev1.ResourceCPU, "1").
				Request("example.com/gpu", "0").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, devClusterQ.Name, wl)

			ginkgo.By("Verifying admission only contains resources with assigned flavors")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				g.Expect(wl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(wl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
				psa := wl.Status.Admission.PodSetAssignments[0]
				g.Expect(psa.Flavors).To(gomega.HaveKey(corev1.ResourceCPU))
				g.Expect(psa.Flavors).NotTo(gomega.HaveKey(corev1.ResourceName("example.com/gpu")))
				g.Expect(psa.ResourceUsage).To(gomega.HaveKey(corev1.ResourceCPU))
				g.Expect(psa.ResourceUsage).NotTo(gomega.HaveKey(corev1.ResourceName("example.com/gpu")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("Scheduler patch request fails", func() {
		var (
			numCalls atomic.Int32
			cq       *kueue.ClusterQueue
			queue    *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)

			setFakeSubResourcePatchSpec(func(obj client.Object) (fakeClientUsage, error) {
				wl, ok := obj.(*kueue.Workload)
				if !ok {
					return fallThrough, nil
				}
				if apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadQuotaReserved) {
					numCalls.Add(1)
					return emitResponse, errors.New("simulated admission patch failure")
				}
				return fallThrough, nil
			})
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			setFakeSubResourcePatchSpec(nil)
		})

		ginkgo.It("Should not reserve quota", func() {
			wl := utiltestingapi.MakeWorkload("wl-to-fail", ns.Name).
				Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "1").
				Obj()
			ginkgo.By("Creating the workload", func() {
				behavioral.MustCreate(ctx, k8sClient, wl)
			})

			ginkgo.By("Verify that the metrics are not reserved assuming the scheduler tried to admit the workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					// it means the scheduler tried to admit the workload at least once
					g.Expect(numCalls.Load()).Should(gomega.BeNumerically(">", 0))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0)
				behavioral.ExpectReservingActiveWorkloadsMetric(cq, 0)
				behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 0)
				behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 0)
			})
		})
	})

	ginkgo.When("Handling workloads events", func() {
		var (
			cq    *kueue.ClusterQueue
			queue *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			behavioral.MustCreate(ctx, k8sClient, spotTaintedFlavor)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				Cohort("prod").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("spot-tainted").Resource(corev1.ResourceCPU, "5", "5").Obj(),
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotTaintedFlavor, true)
		})

		ginkgo.It("Should re-enqueue by the delete event of workload belonging to the same ClusterQueue", func() {
			ginkgo.By("First big workload starts")
			wl1 := utiltestingapi.MakeWorkload("on-demand-wl1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Request(corev1.ResourceCPU, "4").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			expectWl1Admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "4").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl1, expectWl1Admission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)

			ginkgo.By("Second big workload is pending")
			wl2 := utiltestingapi.MakeWorkload("on-demand-wl2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Request(corev1.ResourceCPU, "4").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)

			ginkgo.By("Third small workload starts")
			wl3 := utiltestingapi.MakeWorkload("on-demand-wl3", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)
			expectWl3Admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "1").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl3, expectWl3Admission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 2)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 2)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 2)

			ginkgo.By("Second big workload starts after the first one is deleted")
			gomega.Expect(k8sClient.Delete(ctx, wl1, client.PropagationPolicy(metav1.DeletePropagationBackground))).Should(gomega.Succeed())
			expectWl2Admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "4").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl2, expectWl2Admission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 2)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 3)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 3)
		})

		ginkgo.It("Should re-enqueue by the delete event of workload belonging to the same Cohort", func() {
			fooCQ := utiltestingapi.MakeClusterQueue("foo-clusterqueue").
				Cohort(cq.Spec.CohortName).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, fooCQ)
			defer func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, fooCQ)).Should(gomega.Succeed())
			}()

			fooQ := utiltestingapi.MakeLocalQueue("foo-queue", ns.Name).ClusterQueue(fooCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, fooQ)

			ginkgo.By("First big workload starts")
			wl1 := utiltestingapi.MakeWorkload("on-demand-wl1", ns.Name).Queue(kueue.LocalQueueName(fooQ.Name)).Request(corev1.ResourceCPU, "8").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			expectAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(fooCQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "8").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl1, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(fooCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(fooCQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(fooCQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(fooCQ, "", 1)

			ginkgo.By("Second big workload is pending")
			wl2 := utiltestingapi.MakeWorkload("on-demand-wl2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Request(corev1.ResourceCPU, "8").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 0)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 0)

			ginkgo.By("Third small workload starts")
			wl3 := utiltestingapi.MakeWorkload("on-demand-wl3", ns.Name).Queue(kueue.LocalQueueName(fooQ.Name)).Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)
			expectAdmission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(fooCQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "2").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl3, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(fooCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(fooCQ, 2)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(fooCQ, "", 2)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(fooCQ, "", 2)

			ginkgo.By("Second big workload starts after the first one is deleted")
			gomega.Expect(k8sClient.Delete(ctx, wl1, client.PropagationPolicy(metav1.DeletePropagationBackground))).Should(gomega.Succeed())
			expectAdmission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "8").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl2, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
		})
	})

	ginkgo.When("Handling clusterQueue events", func() {
		var (
			cq    *kueue.ClusterQueue
			queue *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})
		ginkgo.It("Should re-enqueue by the update event of ClusterQueue", func() {
			metrics.AdmissionAttemptsTotal.Reset()
			wl := utiltestingapi.MakeWorkload("on-demand-wl", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Request(corev1.ResourceCPU, "6").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 0)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 0)

			// we send a requeue request upon CQ creation,
			// so we may end up processing workload twice (or more in slower environments)
			// before it settles in inadmissible.
			behavioral.ExpectPendingAdmissionAttempts(1, ">=")
			behavioral.ExpectPendingAdmissionAttempts(3, "<=")
			behavioral.ExpectSuccessfulAdmissionAttempts(0, "==")

			ginkgo.By("updating ClusterQueue")
			updatedCq := &kueue.ClusterQueue{}

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), updatedCq)).Should(gomega.Succeed())
				updatedCq.Spec.CohortName = "cohort"
				updatedCq.Spec.ResourceGroups[0].Flavors[0].Resources[0] = kueue.ResourceQuota{
					Name:           corev1.ResourceCPU,
					NominalQuota:   resource.MustParse("6"),
					BorrowingLimit: new(resource.MustParse("0")),
				}
				g.Expect(k8sClient.Update(ctx, updatedCq)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			expectAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "6").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectPendingAdmissionAttempts(3, "<=")
			behavioral.ExpectSuccessfulAdmissionAttempts(1, "==")
		})
	})

	ginkgo.When("Using clusterQueue NamespaceSelector", func() {
		var (
			cq       *kueue.ClusterQueue
			queue    *kueue.LocalQueue
			nsFoo    *corev1.Namespace
			queueFoo *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("cluster-queue-with-selector").
				NamespaceSelector(&metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{
						{
							Key:      "dep",
							Operator: metav1.LabelSelectorOpIn,
							Values:   []string{"eng"},
						},
					},
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)

			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)

			nsFoo = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "foo-")
			queueFoo = utiltestingapi.MakeLocalQueue("foo", nsFoo.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queueFoo)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})

		ginkgo.It("Should admit workloads from the selected namespaces", func() {
			ginkgo.By("checking the workloads don't get admitted at first")
			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			wl2 := utiltestingapi.MakeWorkload("wl2", nsFoo.Name).Queue(kueue.LocalQueueName(queueFoo.Name)).Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.ExpectWorkloadsToBeInadmissible(ctx, k8sClient, wl1, wl2)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 2)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 0)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 0)

			ginkgo.By("checking the first workload gets admitted after updating the namespace labels to match CQ selector")
			ns.Labels = map[string]string{"dep": "eng"}
			gomega.Expect(k8sClient.Update(ctx, ns)).Should(gomega.Succeed())
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
		})
	})

	ginkgo.When("Referencing resourceFlavors in clusterQueue", func() {
		var (
			fooCQ *kueue.ClusterQueue
			fooQ  *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			fooCQ = utiltestingapi.MakeClusterQueue("foo-cq").
				QueueingStrategy(kueue.BestEffortFIFO).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("foo-flavor").Resource(corev1.ResourceCPU, "15").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, fooCQ)
			fooQ = utiltestingapi.MakeLocalQueue("foo-queue", ns.Name).ClusterQueue(fooCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, fooQ)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, fooCQ, true)
		})

		ginkgo.It("Should be inactive until the flavor is created", func() {
			ginkgo.By("Creating one workload")
			behavioral.ExpectClusterQueueStatusMetric(fooCQ, metrics.CQStatusPending)
			wl := utiltestingapi.MakeWorkload("workload", ns.Name).Queue(kueue.LocalQueueName(fooQ.Name)).Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBeFrozen(ctx, k8sClient, fooCQ.Name, wl)
			behavioral.ExpectPendingWorkloadsMetric(fooCQ, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(fooCQ, 0)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(fooCQ, "", 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(fooCQ, "", 0)

			ginkgo.By("Creating foo flavor")
			fooFlavor := utiltestingapi.MakeResourceFlavor("foo-flavor").Obj()
			behavioral.MustCreate(ctx, k8sClient, fooFlavor)
			defer func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, fooFlavor)).To(gomega.Succeed())
			}()
			behavioral.ExpectClusterQueueStatusMetric(fooCQ, metrics.CQStatusActive)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, fooCQ.Name, wl)
			behavioral.ExpectPendingWorkloadsMetric(fooCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(fooCQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(fooCQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(fooCQ, "", 1)
		})
	})

	ginkgo.When("Using taints in resourceFlavors", func() {
		var (
			cq    *kueue.ClusterQueue
			queue *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			behavioral.MustCreate(ctx, k8sClient, spotTaintedFlavor)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				QueueingStrategy(kueue.BestEffortFIFO).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("spot-tainted").Resource(corev1.ResourceCPU, "5", "5").Obj(),
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).
				Cohort("cohort").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)

			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotTaintedFlavor, true)
		})

		ginkgo.It("Should schedule workloads on tolerated flavors", func() {
			ginkgo.By("checking a workload without toleration starts on the non-tainted flavor")
			wl1 := utiltestingapi.MakeWorkload("on-demand-wl1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Request(corev1.ResourceCPU, "5").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			expectAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "5").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl1, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)

			ginkgo.By("checking a second workload without toleration doesn't start")
			wl2 := utiltestingapi.MakeWorkload("on-demand-wl2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Request(corev1.ResourceCPU, "5").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)

			ginkgo.By("checking a third workload with toleration starts")
			wl3 := utiltestingapi.MakeWorkload("on-demand-wl3", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Toleration(spotToleration).Request(corev1.ResourceCPU, "5").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)

			expectAdmission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "spot-tainted", "5").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl3, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 2)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 2)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 2)
		})
	})

	ginkgo.When("Using affinity in resourceFlavors", func() {
		var (
			cq    *kueue.ClusterQueue
			queue *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			behavioral.MustCreate(ctx, k8sClient, spotUntaintedFlavor)

			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("spot-untainted").Resource(corev1.ResourceCPU, "5").Obj(),
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)

			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotUntaintedFlavor, true)
		})

		ginkgo.It("Should admit workloads with affinity to specific flavor", func() {
			ginkgo.By("checking a workload without affinity gets admitted on the first flavor")
			wl1 := utiltestingapi.MakeWorkload("no-affinity-workload", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			expectAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "spot-untainted", "1").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl1, expectAdmission)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)

			ginkgo.By("checking a second workload with affinity to on-demand gets admitted")
			wl2 := utiltestingapi.MakeWorkload("affinity-wl", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				NodeSelector(map[string]string{instanceKey: onDemandFlavor.Name, "foo": "bar"}).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			gomega.Expect(wl2.Spec.PodSets[0].Template.Spec.NodeSelector).Should(gomega.HaveLen(2))
			expectAdmission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "1").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl2, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 2)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(cq, "", 2)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 2)
		})
	})

	ginkgo.When("Creating objects out-of-order", func() {
		var (
			cq *kueue.ClusterQueue
			q  *kueue.LocalQueue
			w  *kueue.Workload
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj()).
				Obj()
			q = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			w = utiltestingapi.MakeWorkload("workload", ns.Name).Queue(kueue.LocalQueueName(q.Name)).Request(corev1.ResourceCPU, "2").Obj()
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})

		ginkgo.It("Should admit workload when creating ResourceFlavor->LocalQueue->Workload->ClusterQueue", func() {
			behavioral.MustCreate(ctx, k8sClient, q)
			behavioral.MustCreate(ctx, k8sClient, w)
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, w)
		})

		ginkgo.It("Should admit workload when creating Workload->ResourceFlavor->LocalQueue->ClusterQueue", func() {
			behavioral.MustCreate(ctx, k8sClient, w)
			behavioral.MustCreate(ctx, k8sClient, q)
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, w)
		})

		ginkgo.It("Should admit workload when creating Workload->ResourceFlavor->ClusterQueue->LocalQueue", func() {
			behavioral.MustCreate(ctx, k8sClient, w)
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.MustCreate(ctx, k8sClient, q)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, w)
		})

		ginkgo.It("Should admit workload when creating Workload->ClusterQueue->LocalQueue->ResourceFlavor", func() {
			behavioral.MustCreate(ctx, k8sClient, w)
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.MustCreate(ctx, k8sClient, q)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, w)
		})
	})

	ginkgo.When("Using cohorts for sharing unused resources", func() {
		var (
			prodCQ *kueue.ClusterQueue
			devCQ  *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			behavioral.MustCreate(ctx, k8sClient, spotTaintedFlavor)
			behavioral.MustCreate(ctx, k8sClient, spotUntaintedFlavor)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prodCQ, true)
			if devCQ != nil {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, devCQ, true)
			}
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotTaintedFlavor, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotUntaintedFlavor, true)
		})

		ginkgo.It("Should admit workloads using borrowed ClusterQueue", func() {
			prodCQ = utiltestingapi.MakeClusterQueue("prod-cq").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("spot-tainted").Resource(corev1.ResourceCPU, "5", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, prodCQ)

			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(prodCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)

			ginkgo.By("checking a no-fit workload does not get admitted")
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "10").Toleration(spotToleration).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
			behavioral.ExpectPendingWorkloadsMetric(prodCQ, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodCQ, 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodCQ, "", 0)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodCQ, "", 0)

			ginkgo.By("checking the workload gets admitted when a fallback ClusterQueue gets added")
			fallbackClusterQueue := utiltestingapi.MakeClusterQueue("fallback-cq").
				Cohort(prodCQ.Spec.CohortName).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("spot-tainted").Resource(corev1.ResourceCPU, "5").Obj(), // prod-cq can't borrow this due to its borrowingLimit
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, fallbackClusterQueue)
			defer func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, fallbackClusterQueue)).ToNot(gomega.HaveOccurred())
			}()

			expectAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(prodCQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "10").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(prodCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodCQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodCQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodCQ, "", 1)
		})

		ginkgo.It("Should schedule workloads borrowing quota from ClusterQueues in the same Cohort", func() {
			prodCQ = utiltestingapi.MakeClusterQueue("prod-cq").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5", "10").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, prodCQ)

			devCQ = utiltestingapi.MakeClusterQueue("dev-cq").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5", "10").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, devCQ)

			prodQueue := utiltestingapi.MakeLocalQueue("prod-queue", ns.Name).ClusterQueue(prodCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, prodQueue)

			devQueue := utiltestingapi.MakeLocalQueue("dev-queue", ns.Name).ClusterQueue(devCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, devQueue)
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "11").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(devQueue.Name)).Request(corev1.ResourceCPU, "11").Obj()

			ginkgo.By("Creating two workloads")
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl1, wl2)
			behavioral.ExpectPendingWorkloadsMetric(prodCQ, 0, 1)
			behavioral.ExpectPendingWorkloadsMetric(devCQ, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodCQ, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(devCQ, 0)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodCQ, "", 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodCQ, "", 0)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(devCQ, "", 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(devCQ, "", 0)

			// Delay cluster queue creation to make sure workloads are in the same
			// scheduling cycle.
			testCQ := utiltestingapi.MakeClusterQueue("test-cq").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "15", "0").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, testCQ)
			defer func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, testCQ)).Should(gomega.Succeed())
			}()

			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodCQ.Name, wl1)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, devCQ.Name, wl2)
			behavioral.ExpectPendingWorkloadsMetric(prodCQ, 0, 0)
			behavioral.ExpectPendingWorkloadsMetric(devCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodCQ, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(devCQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodCQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodCQ, "", 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(devCQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(devCQ, "", 1)
		})

		ginkgo.It("Should start workloads that are under min quota before borrowing", func() {
			prodCQ = utiltestingapi.MakeClusterQueue("prod-cq").
				Cohort("all").
				QueueingStrategy(kueue.StrictFIFO).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "2").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, prodCQ)

			devCQ = utiltestingapi.MakeClusterQueue("dev-cq").
				Cohort("all").
				QueueingStrategy(kueue.StrictFIFO).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, devCQ)

			prodQueue := utiltestingapi.MakeLocalQueue("prod-queue", ns.Name).ClusterQueue(prodCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, prodQueue)

			devQueue := utiltestingapi.MakeLocalQueue("dev-queue", ns.Name).ClusterQueue(devCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, devQueue)

			ginkgo.By("Creating the first workload for the prod ClusterQueue")
			pWl1 := utiltestingapi.MakeWorkload("p-wl-1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, pWl1)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodCQ.Name, pWl1)

			ginkgo.By("Creating a workload for each ClusterQueue")
			dWl1 := utiltestingapi.MakeWorkload("d-wl-1", ns.Name).Queue(kueue.LocalQueueName(devQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
			pWl2 := utiltestingapi.MakeWorkload("p-wl-2", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, dWl1)
			behavioral.WaitForNextSecondAfterCreation(dWl1)
			behavioral.MustCreate(ctx, k8sClient, pWl2)
			behavioral.WaitForNextSecondAfterCreation(pWl2)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, dWl1, pWl2)

			ginkgo.By("Finishing the first workload for the prod ClusterQueue")
			integration.FinishWorkloads(ctx, k8sClient, pWl1)

			// The pWl2 workload gets accepted, even though it was created after dWl1.
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodCQ.Name, pWl2)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, dWl1)

			ginkgo.By("Finishing second workload for prod ClusterQueue")
			integration.FinishWorkloads(ctx, k8sClient, pWl2)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, devCQ.Name, dWl1)
		})

		ginkgo.It("Should try next flavor if can't preempt on first", func() {
			prodCQ = utiltestingapi.MakeClusterQueue("prod-cq").
				QueueingStrategy(kueue.StrictFIFO).
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "2").Obj(),
					*utiltestingapi.MakeFlavorQuotas("spot-untainted").Resource(corev1.ResourceCPU, "2").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanPreempt: kueue.MayStopSearch,
				}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, prodCQ)

			prodQueue := utiltestingapi.MakeLocalQueue("prod-queue", ns.Name).ClusterQueue(prodCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, prodQueue)

			ginkgo.By("Creating 2 workloads and ensuring they are admitted")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.ExpectWorkloadToBeAdmittedAs(
				ctx,
				k8sClient,
				wl1,
				utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(prodCQ.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "1").Obj()).
					Obj(),
			)
			behavioral.ExpectWorkloadToBeAdmittedAs(
				ctx,
				k8sClient,
				wl2,
				utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(prodCQ.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "1").Obj()).
					Obj(),
			)

			ginkgo.By("Creating an additional workload that can't fit in the first flavor")
			wl3 := utiltestingapi.MakeWorkload("wl-3", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)
			behavioral.ExpectWorkloadToBeAdmittedAs(
				ctx,
				k8sClient,
				wl3,
				utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(prodCQ.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "spot-untainted", "1").Obj()).
					Obj(),
			)
			behavioral.ExpectPendingWorkloadsMetric(prodCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodCQ, 3)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodCQ, "", 3)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodCQ, "", 3)
		})

		ginkgo.It("Should try next flavor instead of borrowing", func() {
			prodCQ = utiltestingapi.MakeClusterQueue("prod-cq").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "10", "10").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, prodCQ)

			devCQ = utiltestingapi.MakeClusterQueue("dev-cq").
				Cohort("all").
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.TryNextFlavor}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "10", "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("spot-tainted").Resource(corev1.ResourceCPU, "11").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, devCQ)

			prodQueue := utiltestingapi.MakeLocalQueue("prod-queue", ns.Name).ClusterQueue(prodCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, prodQueue)

			devQueue := utiltestingapi.MakeLocalQueue("dev-queue", ns.Name).ClusterQueue(devCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, devQueue)

			ginkgo.By("Creating one workload")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "9").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			prodWl1Admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(prodCQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "9").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl1, prodWl1Admission)
			behavioral.ExpectPendingWorkloadsMetric(prodCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodCQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodCQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodCQ, "", 1)

			ginkgo.By("Creating another workload")
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(devQueue.Name)).Request(corev1.ResourceCPU, "11").Toleration(spotToleration).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			prodWl2Admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(devCQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "spot-tainted", "11").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl2, prodWl2Admission)
			behavioral.ExpectPendingWorkloadsMetric(devCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(devCQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(devCQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(devCQ, "", 1)
		})

		ginkgo.It("Should preempt before try next flavor", func() {
			prodCQ = utiltestingapi.MakeClusterQueue("prod-cq").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "10", "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("spot-untainted").Resource(corev1.ResourceCPU, "11").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.MayStopSearch}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, prodCQ)

			devCQ = utiltestingapi.MakeClusterQueue("dev-cq").
				Cohort("all").
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.TryNextFlavor}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "10", "10").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, devCQ)

			prodQueue := utiltestingapi.MakeLocalQueue("prod-queue", ns.Name).ClusterQueue(prodCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, prodQueue)

			devQueue := utiltestingapi.MakeLocalQueue("dev-queue", ns.Name).ClusterQueue(devCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, devQueue)

			ginkgo.By("Creating two workloads")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Priority(0).Queue(kueue.LocalQueueName(devQueue.Name)).Request(corev1.ResourceCPU, "9").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Priority(1).Queue(kueue.LocalQueueName(devQueue.Name)).Request(corev1.ResourceCPU, "9").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)

			ginkgo.By("Creating another workload")
			wl3 := utiltestingapi.MakeWorkload("wl-3", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "5").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wl1)

			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)

			behavioral.ExpectWorkloadToBeAdmittedAs(
				ctx,
				k8sClient,
				wl3,
				utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(prodCQ.Name)).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "5").Obj()).
					Obj(),
			)
		})
	})

	ginkgo.When("Cohort provides resources directly", func() {
		var (
			cq     *kueue.ClusterQueue
			cohort *kueue.Cohort
			wl     *kueue.Workload
		)

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
		})

		ginkgo.It("Should admit workload using resources borrowed from cohort", func() {
			cq = utiltestingapi.MakeClusterQueue("clusterqueue").
				Cohort("cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.MustCreate(ctx, k8sClient, queue)

			ginkgo.By("workload not admitted when Cohort doesn't provide any resources")
			wl = utiltestingapi.MakeWorkload("wl", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "10").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 0)

			ginkgo.By("workload not admitted when Cohort provides too few resources")
			cohort = utiltestingapi.MakeCohort("cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cohort)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 0)

			ginkgo.By("workload admitted when Cohort updated to provide sufficient resources")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohort), cohort)).Should(gomega.Succeed())
				cohort.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("10")
				g.Expect(k8sClient.Update(ctx, cohort)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			expectAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "10").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
		})

		ginkgo.It("Should admit workload borrowing from cohort when requesting zero of a resource not in ClusterQueue", func() {
			cq = utiltestingapi.MakeClusterQueue("clusterqueue").
				Cohort("cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.MustCreate(ctx, k8sClient, queue)

			cohort = utiltestingapi.MakeCohort("cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cohort)

			wl = utiltestingapi.MakeWorkload("wl", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "5").
				Request("example.com/gpu", "0").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)

			ginkgo.By("Verifying admission only contains resources with assigned flavors")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).To(gomega.Succeed())
				g.Expect(wl.Status.Admission).NotTo(gomega.BeNil())
				g.Expect(wl.Status.Admission.PodSetAssignments).To(gomega.HaveLen(1))
				psa := wl.Status.Admission.PodSetAssignments[0]
				g.Expect(psa.Flavors).To(gomega.HaveKey(corev1.ResourceCPU))
				g.Expect(psa.Flavors).NotTo(gomega.HaveKey(corev1.ResourceName("example.com/gpu")))
				g.Expect(psa.ResourceUsage).To(gomega.HaveKey(corev1.ResourceCPU))
				g.Expect(psa.ResourceUsage).NotTo(gomega.HaveKey(corev1.ResourceName("example.com/gpu")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should admit workload when cq switches into cohort with capacity", func() {
			cq = utiltestingapi.MakeClusterQueue("clusterqueue").
				Cohort("impecunious-cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.MustCreate(ctx, k8sClient, queue)

			ginkgo.By("workload not admitted")
			wl = utiltestingapi.MakeWorkload("wl", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "10").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 0)

			ginkgo.By("cohort created")
			cohort = utiltestingapi.MakeCohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "10").Obj()).Obj()
			behavioral.MustCreate(ctx, k8sClient, cohort)

			ginkgo.By("cq switches and workload admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), cq)).Should(gomega.Succeed())
				cq.Spec.CohortName = "cohort"
				g.Expect(k8sClient.Update(ctx, cq)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			expectAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "10").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
		})
		ginkgo.It("Long distance resource allows workload to be scheduled", func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				Cohort("left").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.MustCreate(ctx, k8sClient, queue)

			ginkgo.By("cohorts created")
			cohortLeft := utiltestingapi.MakeCohort("left").Parent("root").Obj()
			cohortRight := utiltestingapi.MakeCohort("right").Parent("root").Obj()
			behavioral.MustCreate(ctx, k8sClient, cohortLeft)
			behavioral.MustCreate(ctx, k8sClient, cohortRight)

			//         root
			//        /    \
			//      left    right
			//     /
			//    cq
			ginkgo.By("workload not admitted")
			wl = utiltestingapi.MakeWorkload("wl", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "10").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 0)

			//         root
			//        /    \
			//      left    right
			//     /           \
			//    cq            bank
			ginkgo.By("cohort with resources created and workload admitted")
			cohortBank := utiltestingapi.MakeCohort("bank").Parent("right").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cohortBank)
			expectAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "10").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
		})

		ginkgo.It("Should not evict admitted workloads after reparenting child cohort to a smaller root", func() {
			//    root-a (2 CPU)     root-b (1 CPU)
			//        |
			//      child (no quota)
			//        |
			//       cq (0 CPU)
			rootA := utiltestingapi.MakeCohort("root-a").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "2").Obj(),
				).Obj()
			rootB := utiltestingapi.MakeCohort("root-b").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "1").Obj(),
				).Obj()
			childCohort := utiltestingapi.MakeCohort("child").Parent("root-a").Obj()
			behavioral.MustCreate(ctx, k8sClient, rootA)
			behavioral.MustCreate(ctx, k8sClient, rootB)
			behavioral.MustCreate(ctx, k8sClient, childCohort)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootA, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootB, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, childCohort, true)
			})

			cq = utiltestingapi.MakeClusterQueue("cq").
				Cohort("child").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.MustCreate(ctx, k8sClient, queue)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

			ginkgo.By("submitting three workloads that fit under root-a's 2 CPU capacity")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl3 := utiltestingapi.MakeWorkload("wl-3", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.MustCreate(ctx, k8sClient, wl3)

			ginkgo.By("verifying all three workloads are admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl1, wl2, wl3)

			ginkgo.By("reparenting child cohort from root-a to root-b")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(childCohort), childCohort)).Should(gomega.Succeed())
				childCohort.Spec.ParentName = "root-b"
				g.Expect(k8sClient.Update(ctx, childCohort)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying admitted workloads are NOT evicted after capacity shrink")
			gomega.Consistently(func(g gomega.Gomega) {
				for _, wl := range []*kueue.Workload{wl1, wl2, wl3} {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
					g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
					g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
				}
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("verifying new workload stays pending under reduced root-b capacity")
			wlNew := utiltestingapi.MakeWorkload("wl-new", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlNew)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlNew)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
		})

		ginkgo.It("Should admit overflow workload after reparenting child cohort to a larger root", func() {
			//    root-a (1 CPU)     root-b (2 CPU)
			//        |
			//      child (no quota)
			//        |
			//       cq (0 CPU)
			rootA := utiltestingapi.MakeCohort("root-a").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "1").Obj(),
				).Obj()
			rootB := utiltestingapi.MakeCohort("root-b").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "2").Obj(),
				).Obj()
			childCohort := utiltestingapi.MakeCohort("child").Parent("root-a").Obj()
			behavioral.MustCreate(ctx, k8sClient, rootA)
			behavioral.MustCreate(ctx, k8sClient, rootB)
			behavioral.MustCreate(ctx, k8sClient, childCohort)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootA, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootB, true)
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, childCohort, true)
			})

			cq = utiltestingapi.MakeClusterQueue("cq").
				Cohort("child").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.MustCreate(ctx, k8sClient, queue)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

			ginkgo.By("submitting workloads that fill root-a's capacity")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)

			ginkgo.By("verifying both workloads are admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl1, wl2)

			ginkgo.By("submitting an overflow workload that exceeds root-a's capacity")
			wl = utiltestingapi.MakeWorkload("wl-overflow", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("verifying the overflow workload stays pending")
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)

			ginkgo.By("reparenting child cohort from root-a to root-b")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(childCohort), childCohort)).Should(gomega.Succeed())
				childCohort.Spec.ParentName = "root-b"
				g.Expect(k8sClient.Update(ctx, childCohort)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying the overflow workload is admitted under root-b")
			expectAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "500m").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl, expectAdmission)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl1, wl2)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 3)
		})

		ginkgo.It("Should not evict admitted workloads after reducing ancestor cohort quota below usage", func() {
			//    root (2 CPU → 1 CPU)
			//         |
			//       child (no quota)
			//         |
			//        cq (0 CPU nominal)
			//
			// 3 × 500m workloads admitted (1.5 CPU borrowed from root).
			// Reducing root to 1 CPU places quota below usage.
			// Admitted workloads must not be evicted; new workload stays pending.
			root := utiltestingapi.MakeCohort("").GeneratedName("root-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "2").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, root)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root, true)
			})

			childCohort := utiltestingapi.MakeCohort("").GeneratedName("child-").
				Parent(kueue.CohortReference(root.GetName())).Obj()
			behavioral.MustCreate(ctx, k8sClient, childCohort)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, childCohort, true)
			})

			cq = utiltestingapi.MakeClusterQueue("cq").
				Cohort(kueue.CohortReference(childCohort.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			behavioral.MustCreate(ctx, k8sClient, queue)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)

			ginkgo.By("submitting three workloads that fit under root's 2 CPU capacity")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl3 := utiltestingapi.MakeWorkload("wl-3", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.MustCreate(ctx, k8sClient, wl3)

			ginkgo.By("verifying all three workloads are admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl1, wl2, wl3)

			ginkgo.By("reducing root cohort nominal quota to 1 CPU (below 1.5 CPU in use)")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(root), root)).Should(gomega.Succeed())
				root.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("1")
				g.Expect(k8sClient.Update(ctx, root)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying admitted workloads are NOT evicted after quota reduction")
			gomega.Consistently(func(g gomega.Gomega) {
				for _, wl := range []*kueue.Workload{wl1, wl2, wl3} {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
					g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
					g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
				}
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("verifying new workload stays pending under reduced root capacity")
			wlNew := utiltestingapi.MakeWorkload("wl-new", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlNew)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlNew)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
		})
	})

	ginkgo.When("Using cohorts for sharing with LendingLimit", func() {
		var (
			prodCQ *kueue.ClusterQueue
			devCQ  *kueue.ClusterQueue
		)

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, prodCQ, true)
			if devCQ != nil {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, devCQ, true)
			}
		})

		ginkgo.It("Should admit workloads using borrowed ClusterQueue", func() {
			prodCQ = utiltestingapi.MakeClusterQueue("prod-cq").
				Cohort("all").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5", "", "1").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, prodCQ)

			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(prodCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)

			ginkgo.By("checking a no-fit workload does not get admitted")
			wl := utiltestingapi.MakeWorkload("wl", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "9").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl)
			behavioral.ExpectPendingWorkloadsMetric(prodCQ, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodCQ, 0)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodCQ, "", 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodCQ, "", 0)

			ginkgo.By("checking the workload gets admitted when another ClusterQueue gets added")
			devCQ := utiltestingapi.MakeClusterQueue("dev-cq").
				Cohort(prodCQ.Spec.CohortName).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5", "", "4").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, devCQ)
			defer func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, devCQ)).ToNot(gomega.HaveOccurred())
			}()

			expectAdmission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(prodCQ.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "on-demand", "9").Obj()).
				Obj()
			behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, wl, expectAdmission)
			behavioral.ExpectPendingWorkloadsMetric(prodCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodCQ, 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodCQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodCQ, "", 1)
		})

		ginkgo.It("Should admit workloads after updating lending limit", func() {
			prodCQ = utiltestingapi.MakeClusterQueue("prod-cq").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5", "", "0").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, prodCQ)

			devCQ = utiltestingapi.MakeClusterQueue("dev-cq").
				Cohort("all").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5", "", "0").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, devCQ)

			prodQueue := utiltestingapi.MakeLocalQueue("prod-queue", ns.Name).ClusterQueue(prodCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, prodQueue)

			devQueue := utiltestingapi.MakeLocalQueue("dev-queue", ns.Name).ClusterQueue(devCQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, devQueue)

			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "5").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(prodQueue.Name)).Request(corev1.ResourceCPU, "5").Obj()

			ginkgo.By("Creating the first workload and waiting for its quota reservation")
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodCQ.Name, wl1)

			ginkgo.By("Creating the second workload, which stays pending")
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
			behavioral.ExpectPendingWorkloadsMetric(prodCQ, 0, 1)
			behavioral.ExpectPendingWorkloadsMetric(devCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodCQ, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(devCQ, 0)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodCQ, "", 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodCQ, "", 1)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(devCQ, "", 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(devCQ, "", 0)

			// Update lending limit of cluster queue
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(devCQ), devCQ)).Should(gomega.Succeed())
				devCQ.Spec.ResourceGroups[0].Flavors[0].Resources[0] = kueue.ResourceQuota{
					Name:         corev1.ResourceCPU,
					NominalQuota: resource.MustParse("5"),
					LendingLimit: new(resource.MustParse("5")),
				}
				g.Expect(k8sClient.Update(ctx, devCQ)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, prodCQ.Name, wl2)
			behavioral.ExpectPendingWorkloadsMetric(prodCQ, 0, 0)
			behavioral.ExpectPendingWorkloadsMetric(devCQ, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(prodCQ, 2)
			behavioral.ExpectReservingActiveWorkloadsMetric(devCQ, 0)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(prodCQ, "", 2)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(prodCQ, "", 2)
			behavioral.ExpectQuotaReservedWorkloadsTotalMetric(devCQ, "", 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(devCQ, "", 0)
		})
	})

	ginkgo.When("Admitted workloads are not evicted when effective cohort capacity shrinks", func() {
		var (
			borrowerCq *kueue.ClusterQueue
			lenderCq   *kueue.ClusterQueue
		)

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, borrowerCq, true)
			if lenderCq != nil {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lenderCq, true)
			}
		})

		ginkgo.It("Should not evict borrowed workloads when lender cohort tightens lendingLimit", func() {
			//    root (0 CPU)
			//    ├── lender (2 CPU, lendingLimit=2)
			//    └── borrower (0 CPU)
			//           └── borrower-cq (0 CPU nominal)
			//
			// 3 × 500m workloads admitted by borrowing from lender.
			// Tightening lender's lendingLimit from 2 CPU → 0 must not evict
			// already-admitted workloads; new workload stays pending.
			root := utiltestingapi.MakeCohort("").GeneratedName("root-").Obj()
			behavioral.MustCreate(ctx, k8sClient, root)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root, true)
			})

			lender := utiltestingapi.MakeCohort("").GeneratedName("lender-").
				Parent(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "2", "", "2").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, lender)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lender, true)
			})

			borrowerCohort := utiltestingapi.MakeCohort("").GeneratedName("borrower-").
				Parent(kueue.CohortReference(root.GetName())).Obj()
			behavioral.MustCreate(ctx, k8sClient, borrowerCohort)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, borrowerCohort, true)
			})

			borrowerCq = utiltestingapi.MakeClusterQueue("borrower-cq").
				Cohort(kueue.CohortReference(borrowerCohort.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, borrowerCq)

			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(borrowerCq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, borrowerCq)

			ginkgo.By("submitting three workloads that borrow from lender cohort")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl3 := utiltestingapi.MakeWorkload("wl-3", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.MustCreate(ctx, k8sClient, wl3)

			ginkgo.By("verifying all three workloads are admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, borrowerCq.Name, wl1, wl2, wl3)

			ginkgo.By("tightening lender cohort's lendingLimit from 2 CPU to 0")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lender), lender)).Should(gomega.Succeed())
				lender.Spec.ResourceGroups[0].Flavors[0].Resources[0].LendingLimit = new(resource.MustParse("0"))
				g.Expect(k8sClient.Update(ctx, lender)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying admitted workloads are NOT evicted after lendingLimit tighten")
			gomega.Consistently(func(g gomega.Gomega) {
				for _, wl := range []*kueue.Workload{wl1, wl2, wl3} {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
					g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
					g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
				}
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("verifying new workload stays pending after lendingLimit tighten")
			wlNew := utiltestingapi.MakeWorkload("wl-new", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlNew)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlNew)
			behavioral.ExpectPendingWorkloadsMetric(borrowerCq, 0, 1)
		})

		ginkgo.It("Should not evict borrowed workloads when borrower CQ sets borrowingLimit to zero", func() {
			//    root (2 CPU)
			//        |
			//    borrower-cq (0 CPU nominal, no borrowingLimit → borrows freely)
			//
			// 3 × 500m workloads admitted via borrowing from root.
			// Setting borrowingLimit=0 on borrower-cq must not evict already-admitted
			// workloads; new workload stays pending.
			root := utiltestingapi.MakeCohort("").GeneratedName("root-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "2").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, root)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root, true)
			})

			borrowerCq = utiltestingapi.MakeClusterQueue("borrower-cq").
				Cohort(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, borrowerCq)

			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(borrowerCq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, borrowerCq)

			ginkgo.By("submitting three workloads that borrow from root cohort")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl3 := utiltestingapi.MakeWorkload("wl-3", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.MustCreate(ctx, k8sClient, wl3)

			ginkgo.By("verifying all three workloads are admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, borrowerCq.Name, wl1, wl2, wl3)

			ginkgo.By("setting borrowingLimit to zero on borrower CQ")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(borrowerCq), borrowerCq)).Should(gomega.Succeed())
				borrowerCq.Spec.ResourceGroups[0].Flavors[0].Resources[0].BorrowingLimit = new(resource.MustParse("0"))
				g.Expect(k8sClient.Update(ctx, borrowerCq)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying admitted workloads are NOT evicted after borrowingLimit set to zero")
			gomega.Consistently(func(g gomega.Gomega) {
				for _, wl := range []*kueue.Workload{wl1, wl2, wl3} {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
					g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
					g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
				}
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("verifying new workload stays pending after borrowingLimit set to zero")
			wlNew := utiltestingapi.MakeWorkload("wl-new", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlNew)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlNew)
			behavioral.ExpectPendingWorkloadsMetric(borrowerCq, 0, 1)
		})

		ginkgo.It("Should not evict borrowed workloads when lender subtree is reparented away", func() {
			// Before:
			//     root1 (0 CPU)
			//     ├── lender (2 CPU, lendingLimit=2)
			//     └── borrower (0 CPU)
			//         └── borrower-cq (0 CPU nominal)
			//             └── 3 × 500m workloads (borrowing from lender)
			//
			// After reparenting lender to root2:
			//     root1 (0 CPU)              root2 (2 CPU)
			//     └── borrower (0 CPU)       └── lender (2 CPU, lendingLimit=2)
			//         └── borrower-cq (0 CPU)
			//             ├── 3 × 500m (still admitted, NOT evicted)
			//             └── wl-new (PENDING - no capacity source)
			root1 := utiltestingapi.MakeCohort("").GeneratedName("root1-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, root1)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root1, true)
			})

			lender := utiltestingapi.MakeCohort("").GeneratedName("lender-").
				Parent(kueue.CohortReference(root1.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "2", "", "2").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, lender)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lender, true)
			})

			borrowerCohort := utiltestingapi.MakeCohort("").GeneratedName("borrower-").
				Parent(kueue.CohortReference(root1.GetName())).Obj()
			behavioral.MustCreate(ctx, k8sClient, borrowerCohort)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, borrowerCohort, true)
			})

			borrowerCq = utiltestingapi.MakeClusterQueue("borrower-cq").
				Cohort(kueue.CohortReference(borrowerCohort.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, borrowerCq)

			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(borrowerCq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, borrowerCq)

			ginkgo.By("submitting three workloads that borrow from lender cohort")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl3 := utiltestingapi.MakeWorkload("wl-3", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.MustCreate(ctx, k8sClient, wl3)

			ginkgo.By("verifying all three workloads are admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, borrowerCq.Name, wl1, wl2, wl3)

			// Create a separate root for lender before reparenting
			root2 := utiltestingapi.MakeCohort("").GeneratedName("root2-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "2").Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, root2)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root2, true)
			})

			ginkgo.By("reparenting lender cohort from root1 to root2 (isolating lender subtree)")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lender), lender)).Should(gomega.Succeed())
				lender.Spec.ParentName = kueue.CohortReference(root2.GetName())
				g.Expect(k8sClient.Update(ctx, lender)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectCohortSubtreeQuotaGaugeMetric(root2.Name, "on-demand", corev1.ResourceCPU.String(), 4)

			ginkgo.By("verifying admitted workloads are NOT evicted after lender reparenting")
			gomega.Consistently(func(g gomega.Gomega) {
				for _, wl := range []*kueue.Workload{wl1, wl2, wl3} {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
					g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
					g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
				}
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("verifying new workload stays pending after lender reparenting")
			wlNew := utiltestingapi.MakeWorkload("wl-new", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlNew)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlNew)
			behavioral.ExpectPendingWorkloadsMetric(borrowerCq, 0, 1)
		})

		ginkgo.It("Should reclaim quota only through preemption after nominal quota is reduced below usage", func() {
			//     root (0 CPU)
			//     ├── lender-cq (1 CPU nominal, reclaimWithinCohort=Any)
			//     └── cq (4 CPU nominal, 1 CPU spare)
			//         └── 3 × 1 CPU workloads (3 CPU total usage, wl-2 has priority 1)
			//
			//     root (0 CPU)
			//     ├── lender-cq ← wl-reclaim (1 CPU) preempts wl-1 and wl-3
			//     └── cq (1 CPU nominal ← reduced)
			//         └── wl-2 (NOT evicted, protected by priority 1)
			root := utiltestingapi.MakeCohort("").GeneratedName("root-").Obj()
			behavioral.MustCreate(ctx, k8sClient, root)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root, true)
			})

			lenderCq = utiltestingapi.MakeClusterQueue("lender-cq").
				Cohort(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "1").Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lenderCq)

			lenderQueue := utiltestingapi.MakeLocalQueue("lender-queue", ns.Name).ClusterQueue(lenderCq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lenderQueue)

			borrowerCq = utiltestingapi.MakeClusterQueue("shrink-cq").
				Cohort(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "4").Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, borrowerCq)

			queue := utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(borrowerCq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, borrowerCq, lenderCq)

			ginkgo.By("submitting three workloads (leaving 1 CPU spare capacity)")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Priority(1).
				Request(corev1.ResourceCPU, "1").Obj()
			wl3 := utiltestingapi.MakeWorkload("wl-3", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.MustCreate(ctx, k8sClient, wl3)

			ginkgo.By("verifying all three workloads are admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, borrowerCq.Name, wl1, wl2, wl3)

			ginkgo.By("reducing cluster queue nominal quota from 4 CPU to 1 CPU (below current usage)")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(borrowerCq), borrowerCq)).Should(gomega.Succeed())
				borrowerCq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("1")
				g.Expect(k8sClient.Update(ctx, borrowerCq)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectCohortSubtreeQuotaGaugeMetric(root.Name, "on-demand", corev1.ResourceCPU.String(), 2)

			ginkgo.By("verifying admitted workloads are NOT evicted after severe quota shrink")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(behavioral.FilterEvictedWorkloads(ctx, k8sClient, wl1, wl2, wl3)).To(gomega.BeEmpty())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("reclaiming lender-cq quota only through preemption on a subsequent admission attempt")
			wlReclaim := utiltestingapi.MakeWorkload("wl-reclaim", ns.Name).Queue(kueue.LocalQueueName(lenderQueue.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlReclaim)
			behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, wl1, wl3)
			ginkgo.By("finish eviction so quota is freed and wlReclaim can be admitted")
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1, wl3)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, lenderCq.Name, wlReclaim)
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).Should(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(wl2.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})
	ginkgo.When("Queueing with StrictFIFO", func() {
		var (
			strictFIFOClusterQ *kueue.ClusterQueue
			matchingNS         *corev1.Namespace
			chName             kueue.CohortReference
		)

		ginkgo.BeforeEach(func() {
			chName = "cohort"
			strictFIFOClusterQ = utiltestingapi.MakeClusterQueue("strict-fifo-cq").
				QueueingStrategy(kueue.StrictFIFO).
				NamespaceSelector(&metav1.LabelSelector{
					MatchExpressions: []metav1.LabelSelectorRequirement{
						{
							Key:      "dep",
							Operator: metav1.LabelSelectorOpIn,
							Values:   []string{"eng"},
						},
					},
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5", "0").Obj()).
				Cohort(chName).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, strictFIFOClusterQ)
			matchingNS = behavioral.CreateNamespaceFromObjectWithLog(ctx, k8sClient, utiltesting.MakeNamespaceWrapper("").GenerateName("foo-").Label("dep", "eng").Obj())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, matchingNS)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, strictFIFOClusterQ, true)
		})

		ginkgo.It("Should schedule workloads by their priority strictly", func() {
			strictFIFOQueue := utiltestingapi.MakeLocalQueue("strict-fifo-q", matchingNS.Name).ClusterQueue(strictFIFOClusterQ.Name).Obj()

			ginkgo.By("Creating workloads")
			wl1 := utiltestingapi.MakeWorkload("wl1", matchingNS.Name).
				Queue(kueue.LocalQueueName(strictFIFOQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(100).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			wl2 := utiltestingapi.MakeWorkload("wl2", matchingNS.Name).
				Queue(kueue.LocalQueueName(strictFIFOQueue.Name)).Request(corev1.ResourceCPU, "5").Priority(10).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			// wl3 can't be scheduled before wl2 even though there is enough quota.
			wl3 := utiltestingapi.MakeWorkload("wl3", matchingNS.Name).
				Queue(kueue.LocalQueueName(strictFIFOQueue.Name)).Request(corev1.ResourceCPU, "1").Priority(1).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)

			behavioral.MustCreate(ctx, k8sClient, strictFIFOQueue)

			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, strictFIFOClusterQ.Name, wl1)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
			// wl3 doesn't even get a scheduling attempt, so can't check for conditions.
			lookupKey := types.NamespacedName{Name: wl3.Name, Namespace: wl3.Namespace}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey, wl3)).Should(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(wl3)).Should(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			behavioral.ExpectPendingWorkloadsMetric(strictFIFOClusterQ, 2, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(strictFIFOClusterQ, 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(strictFIFOClusterQ, "", 1)
		})

		ginkgo.It("Workloads not matching namespaceSelector should not block others", func() {
			notMatchingQueue := utiltestingapi.MakeLocalQueue("not-matching-queue", ns.Name).ClusterQueue(strictFIFOClusterQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, notMatchingQueue)

			matchingQueue := utiltestingapi.MakeLocalQueue("matching-queue", matchingNS.Name).ClusterQueue(strictFIFOClusterQ.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, matchingQueue)

			ginkgo.By("Creating workloads")
			wl1 := utiltestingapi.MakeWorkload("wl1", matchingNS.Name).
				Queue(kueue.LocalQueueName(matchingQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(100).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			wl2 := utiltestingapi.MakeWorkload("wl2", ns.Name).
				Queue(kueue.LocalQueueName(notMatchingQueue.Name)).Request(corev1.ResourceCPU, "5").Priority(10).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			// wl2 can't block wl3 from getting scheduled.
			wl3 := utiltestingapi.MakeWorkload("wl3", matchingNS.Name).
				Queue(kueue.LocalQueueName(matchingQueue.Name)).Request(corev1.ResourceCPU, "1").Priority(1).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)

			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, strictFIFOClusterQ.Name, wl1, wl3)
			behavioral.ExpectWorkloadsToBeInadmissible(ctx, k8sClient, wl2)
			behavioral.ExpectPendingWorkloadsMetric(strictFIFOClusterQ, 0, 1)
		})

		ginkgo.It("Pending workload with StrictFIFO doesn't block other CQ from borrowing from a third CQ", func() {
			ginkgo.By("Creating ClusterQueues and LocalQueues")
			cqTeamA := utiltestingapi.MakeClusterQueue("team-a").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
				Cohort(chName).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cqTeamA)
			defer func() {
				gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, matchingNS)).To(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqTeamA, true)
			}()

			strictFIFOLocalQueue := utiltestingapi.MakeLocalQueue("strict-fifo-q", matchingNS.Name).ClusterQueue(strictFIFOClusterQ.Name).Obj()
			lqTeamA := utiltestingapi.MakeLocalQueue("team-a-lq", matchingNS.Name).ClusterQueue(cqTeamA.Name).Obj()

			behavioral.MustCreate(ctx, k8sClient, strictFIFOLocalQueue)
			behavioral.MustCreate(ctx, k8sClient, lqTeamA)

			cqSharedResources := utiltestingapi.MakeClusterQueue("shared-resources").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
				Cohort(chName).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cqSharedResources)
			defer func() {
				gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, matchingNS)).To(gomega.Succeed())
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqSharedResources, true)
			}()

			ginkgo.By("Creating workloads")
			admittedWl1 := utiltestingapi.MakeWorkload("wl", matchingNS.Name).
				Queue(kueue.LocalQueueName(strictFIFOLocalQueue.Name)).Request(corev1.ResourceCPU, "3").Priority(10).Obj()
			behavioral.MustCreate(ctx, k8sClient, admittedWl1)

			admittedWl2 := utiltestingapi.MakeWorkload("player1-a", matchingNS.Name).
				Queue(kueue.LocalQueueName(lqTeamA.Name)).Request(corev1.ResourceCPU, "5").Priority(1).Obj()
			behavioral.MustCreate(ctx, k8sClient, admittedWl2)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, admittedWl1, admittedWl2)
			behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cqTeamA, kueue.Hold)

			// pendingWl exceed nominal+borrowing quota and cannot preempt as priority based
			// premption within CQ is disabled.
			pendingWl := utiltestingapi.MakeWorkload("pending-wl", matchingNS.Name).
				Queue(kueue.LocalQueueName(strictFIFOLocalQueue.Name)).Request(corev1.ResourceCPU, "3").Priority(99).Obj()
			behavioral.MustCreate(ctx, k8sClient, pendingWl)

			// borrowingWL can borrow shared resources, so it should be scheduled even if workloads
			// in other cluster queues are waiting to reclaim nominal resources.
			borrowingWl := utiltestingapi.MakeWorkload("player2-a", matchingNS.Name).
				Queue(kueue.LocalQueueName(lqTeamA.Name)).Request(corev1.ResourceCPU, "5").Priority(11).Obj()
			behavioral.MustCreate(ctx, k8sClient, borrowingWl)

			// blockedWL wants to borrow resources from strictFIFO CQ, but should be blocked
			// from borrowing because there is a pending workload in strictFIFO CQ.
			blockedWl := utiltestingapi.MakeWorkload("player3-a", matchingNS.Name).
				Queue(kueue.LocalQueueName(lqTeamA.Name)).Request(corev1.ResourceCPU, "1").Priority(10).Obj()
			behavioral.MustCreate(ctx, k8sClient, blockedWl)

			behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cqTeamA, kueue.None)

			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, pendingWl, blockedWl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, borrowingWl)
		})
	})

	ginkgo.It("preserves assumed quota across a pending informer update", func() {
		cq := createQueue(utiltestingapi.MakeClusterQueue("assumed-quota").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).Resource(corev1.ResourceCPU, "2").Obj()).Obj())
		assumed := make(chan struct{})
		release := make(chan struct{})
		namespace := ns.Name
		var signaled atomic.Bool
		released := false
		defer func() {
			if !released {
				close(release)
			}
			setFakeSubResourcePatchSpec(nil)
		}()
		setFakeSubResourcePatchSpec(func(obj client.Object) (fakeClientUsage, error) {
			wl, ok := obj.(*kueue.Workload)
			if ok && wl.Namespace == namespace && wl.Name == "assumed" && wl.Status.Admission != nil {
				if signaled.CompareAndSwap(false, true) {
					close(assumed)
				}
				<-release
			}
			return fallThrough, nil
		})
		first := utiltestingapi.MakeWorkload("assumed", ns.Name).Queue(kueue.LocalQueueName(cq.Name)).Request(corev1.ResourceCPU, "2").Obj()
		behavioral.MustCreate(ctx, k8sClient, first)
		gomega.Eventually(assumed, behavioral.Timeout, behavioral.Interval).Should(gomega.BeClosed())

		ginkgo.By("Updating the informer object while its admission write is blocked")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(first), first)).To(gomega.Succeed())
			g.Expect(workload.HasQuotaReservation(first)).To(gomega.BeFalse())
			first.Annotations = map[string]string{"test.kueue.x-k8s.io/pending-update": "observed"}
			g.Expect(k8sClient.Update(ctx, first)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		second := utiltestingapi.MakeWorkload("competitor", ns.Name).Queue(kueue.LocalQueueName(cq.Name)).Request(corev1.ResourceCPU, "1").Obj()
		behavioral.MustCreate(ctx, k8sClient, second)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, second)
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(second), second)).To(gomega.Succeed())
			g.Expect(workload.HasQuotaReservation(second)).To(gomega.BeFalse())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		close(release)
		released = true
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, first)
		behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, second)
	})

	ginkgo.When("Deleting clusterQueues", func() {
		var (
			cq    *kueue.ClusterQueue
			queue *kueue.LocalQueue
		)

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, false)
		})

		ginkgo.It("Should not admit new created workloads", func() {
			ginkgo.By("Create clusterQueue")
			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj()).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)

			ginkgo.By("New created workloads should be admitted")
			wl1 := utiltestingapi.MakeWorkload("workload1", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			defer func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, wl1)).To(gomega.Succeed())
			}()
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)

			ginkgo.By("Delete clusterQueue")
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, cq)).To(gomega.Succeed())
			createdCQ := &kueue.ClusterQueue{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), createdCQ)).To(gomega.Succeed())
				g.Expect(createdCQ.GetFinalizers()).Should(gomega.Equal([]string{kueue.ResourceInUseFinalizerName}))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("New created workloads should be frozen")
			wl2 := utiltestingapi.MakeWorkload("workload2", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			defer func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, wl2)).To(gomega.Succeed())
			}()
			behavioral.ExpectWorkloadsToBeFrozen(ctx, k8sClient, cq.Name, wl2)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
		})
	})

	ginkgo.When("The workload's podSet resource requests are not valid", func() {
		var (
			cq    *kueue.ClusterQueue
			queue *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})

		type testParams struct {
			reqCPU           string
			limitCPU         string
			minCPU           string
			maxCPU           string
			maxRatioCPU      string
			limitType        corev1.LimitType
			wantedStatus     string
			shouldBeAdmitted bool
		}

		ginkgo.DescribeTable(
			"",
			func(tp testParams) {
				lrBuilder := utiltesting.MakeLimitRange("limit", ns.Name)
				if tp.limitType != "" {
					lrBuilder.WithType(tp.limitType)
				}
				if tp.maxCPU != "" {
					lrBuilder.WithValue("Max", corev1.ResourceCPU, tp.maxCPU)
				}
				if tp.minCPU != "" {
					lrBuilder.WithValue("Min", corev1.ResourceCPU, tp.minCPU)
				}
				if tp.maxRatioCPU != "" {
					lrBuilder.WithValue("MaxLimitRequestRatio", corev1.ResourceCPU, tp.maxRatioCPU)
				}
				lr := lrBuilder.Obj()
				behavioral.MustCreate(ctx, k8sClient, lr)

				wlBuilder := utiltestingapi.MakeWorkload("workload", ns.Name).Queue(kueue.LocalQueueName(queue.Name))

				if tp.reqCPU != "" {
					wlBuilder.Request(corev1.ResourceCPU, tp.reqCPU)
				}
				if tp.limitCPU != "" {
					wlBuilder.Limit(corev1.ResourceCPU, tp.limitCPU)
				}

				wl := wlBuilder.Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)

				if tp.shouldBeAdmitted {
					behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)
				} else {
					gomega.Eventually(func(g gomega.Gomega) {
						rwl := kueue.Workload{}
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &rwl)).Should(gomega.Succeed())
						cond := apimeta.FindStatusCondition(rwl.Status.Conditions, kueue.WorkloadQuotaReserved)
						g.Expect(cond).ShouldNot(gomega.BeNil())
						g.Expect(cond.Message).Should(gomega.ContainSubstring(tp.wantedStatus))
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				}
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, wl)).To(gomega.Succeed())
				gomega.Expect(k8sClient.Delete(ctx, lr)).To(gomega.Succeed())
			},
			ginkgo.Entry("request more that limits", testParams{reqCPU: "3", limitCPU: "2", wantedStatus: "resources validation failed:"}),
			ginkgo.Entry("request over container limits", testParams{reqCPU: "2", limitCPU: "3", maxCPU: "1", wantedStatus: "resources didn't satisfy LimitRange constraints:"}),
			ginkgo.Entry("request under container limits", testParams{reqCPU: "2", limitCPU: "3", minCPU: "3", wantedStatus: "resources didn't satisfy LimitRange constraints:"}),
			ginkgo.Entry(
				"request over pod limits",
				testParams{reqCPU: "2", limitCPU: "3", maxCPU: "1", limitType: corev1.LimitTypePod, wantedStatus: "resources didn't satisfy LimitRange constraints:"},
			),
			ginkgo.Entry(
				"limits over pod limits",
				testParams{reqCPU: "1", limitCPU: "3", maxCPU: "2", limitType: corev1.LimitTypePod, wantedStatus: "resources didn't satisfy LimitRange constraints:"},
			),
			ginkgo.Entry(
				"request under pod limits",
				testParams{reqCPU: "2", limitCPU: "3", minCPU: "3", limitType: corev1.LimitTypePod, wantedStatus: "resources didn't satisfy LimitRange constraints:"},
			),
			ginkgo.Entry(
				"limit to request ratio over container max ratio",
				testParams{reqCPU: "1", limitCPU: "3", maxRatioCPU: "2", wantedStatus: "resources didn't satisfy LimitRange constraints:"},
			),
			ginkgo.Entry(
				"limit to request ratio over pod max ratio",
				testParams{reqCPU: "1", limitCPU: "3", maxRatioCPU: "2", limitType: corev1.LimitTypePod, wantedStatus: "resources didn't satisfy LimitRange constraints:"},
			),
			ginkgo.Entry("valid", testParams{reqCPU: "2", limitCPU: "3", minCPU: "1", maxCPU: "4", maxRatioCPU: "2", shouldBeAdmitted: true}),
		)
	})

	ginkgo.When("The workload's podSet pod-level resource requests are not valid", func() {
		var (
			cq    *kueue.ClusterQueue
			queue *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})

		expectQuotaReservedConditionMessage := func(wl *kueue.Workload, wantedStatus string) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				rwl := kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &rwl)).Should(gomega.Succeed())
				cond := apimeta.FindStatusCondition(rwl.Status.Conditions, kueue.WorkloadQuotaReserved)
				g.Expect(cond).ShouldNot(gomega.BeNil())
				g.Expect(cond.Message).Should(gomega.ContainSubstring(wantedStatus))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.It("blocks workloads when pod-level requests exceed pod-level limits", func() {
			wl := utiltestingapi.MakeWorkload("pod-request-over-limit", ns.Name).
				Queue(kueue.LocalQueueName(queue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "1").
						Limit(corev1.ResourceCPU, "2").
						PodLevelRequest(corev1.ResourceCPU, "3").
						PodLevelLimit(corev1.ResourceCPU, "2").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			expectQuotaReservedConditionMessage(wl, "resources validation failed:")
		})

		ginkgo.It("blocks workloads when pod-level requests exceed the pod LimitRange max", func() {
			lr := utiltesting.MakeLimitRange("pod-max-limit", ns.Name).
				WithType(corev1.LimitTypePod).
				WithValue("Max", corev1.ResourceCPU, "1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lr)

			wl := utiltestingapi.MakeWorkload("pod-request-over-max", ns.Name).
				Queue(kueue.LocalQueueName(queue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "500m").
						Limit(corev1.ResourceCPU, "500m").
						PodLevelRequest(corev1.ResourceCPU, "2").
						PodLevelLimit(corev1.ResourceCPU, "3").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			expectQuotaReservedConditionMessage(wl, "resources didn't satisfy LimitRange constraints:")
		})

		ginkgo.It("blocks workloads when pod-level requests are below the pod LimitRange min", func() {
			lr := utiltesting.MakeLimitRange("pod-min-limit", ns.Name).
				WithType(corev1.LimitTypePod).
				WithValue("Min", corev1.ResourceCPU, "3").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lr)

			wl := utiltestingapi.MakeWorkload("pod-request-under-min", ns.Name).
				Queue(kueue.LocalQueueName(queue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "500m").
						Limit(corev1.ResourceCPU, "500m").
						PodLevelRequest(corev1.ResourceCPU, "2").
						PodLevelLimit(corev1.ResourceCPU, "3").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			expectQuotaReservedConditionMessage(wl, "resources didn't satisfy LimitRange constraints:")
		})

		ginkgo.It("admits workloads when pod-level resources satisfy the pod LimitRange", func() {
			lr := utiltesting.MakeLimitRange("pod-resource-range", ns.Name).
				WithType(corev1.LimitTypePod).
				WithValue("Min", corev1.ResourceCPU, "1").
				WithValue("Max", corev1.ResourceCPU, "4").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lr)
			wl := utiltestingapi.MakeWorkload("valid-pod-resources", ns.Name).
				Queue(kueue.LocalQueueName(queue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "500m").
						Limit(corev1.ResourceCPU, "500m").
						PodLevelRequest(corev1.ResourceCPU, "2").
						PodLevelLimit(corev1.ResourceCPU, "3").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)
		})
	})

	ginkgo.When("Pod-level resources are counted against ClusterQueue quota", func() {
		var (
			cq    *kueue.ClusterQueue
			queue *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "3").Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).Should(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})
		// Each workload has container-level req=500m (both would fit in 3 CPU if the
		// scheduler used container values) and pod-level req=2 CPU (only one fits in 3
		// CPU). The test verifies the scheduler accounts for the pod-level value.
		ginkgo.It("Should block a second workload when pod-level requests exhaust quota", func() {
			ginkgo.By("creating the first workload with pod-level CPU request of 2")
			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Queue(kueue.LocalQueueName(queue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "500m").
						Limit(corev1.ResourceCPU, "500m").
						PodLevelRequest(corev1.ResourceCPU, "2").
						PodLevelLimit(corev1.ResourceCPU, "2").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			ginkgo.By("verifying the first workload is admitted")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl1)

			ginkgo.By("creating the second workload with the same pod-level CPU request")
			wl2 := utiltestingapi.MakeWorkload("wl2", ns.Name).
				Queue(kueue.LocalQueueName(queue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						Request(corev1.ResourceCPU, "500m").
						Limit(corev1.ResourceCPU, "500m").
						PodLevelRequest(corev1.ResourceCPU, "2").
						PodLevelLimit(corev1.ResourceCPU, "2").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)

			ginkgo.By("verifying the second workload is pending due to insufficient quota")
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)
		})
	})

	ginkgo.When("Using clusterQueue stop policy", func() {
		var (
			cq    *kueue.ClusterQueue
			queue *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").
						Resource(corev1.ResourceCPU, "5", "5").Obj(),
				).
				Cohort("cohort").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)
			queue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, queue)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})

		ginkgo.It("Should evict workloads when stop policy is drain", func() {
			ginkgo.By("Creating first workload")
			wl1 := utiltestingapi.MakeWorkload("one", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)

			ginkgo.By("Stopping the ClusterQueue")
			behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq, kueue.HoldAndDrain)

			behavioral.ExpectClusterQueueStatusMetric(cq, metrics.CQStatusPending)
			behavioral.ExpectLQByStatusMetric(queue, metav1.ConditionFalse)
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByClusterQueueStopped, "", "", 1)
			behavioral.ExpectEvictedWorkloadsOnceTotalMetric(cq.Name, kueue.WorkloadEvictedByClusterQueueStopped, "", "", 1)

			ginkgo.By("Checking the condition of workload is evicted", func() {
				createdWl := kueue.Workload{}
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &createdWl)).To(gomega.Succeed())
					g.Expect(apimeta.FindStatusCondition(createdWl.Status.Conditions, kueue.WorkloadEvicted)).Should(
						gomega.BeComparableTo(&metav1.Condition{
							Type:    kueue.WorkloadEvicted,
							Status:  metav1.ConditionTrue,
							Reason:  kueue.WorkloadEvictedByClusterQueueStopped,
							Message: "The ClusterQueue is stopped",
						}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)

			ginkgo.By("Creating another workload")
			wl2 := utiltestingapi.MakeWorkload("two", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)

			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 2)

			ginkgo.By("Restart the ClusterQueue by removing its stopPolicy")
			behavioral.UnsetClusterQueueStopPolicy(ctx, k8sClient, cq)

			behavioral.ExpectClusterQueueStatusMetric(cq, metrics.CQStatusActive)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 2)
			integration.FinishWorkloads(ctx, k8sClient, wl1, wl2)
		})

		drainClusterQueue := func() {
			ginkgo.By("Stopping the ClusterQueue")
			behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq, kueue.HoldAndDrain)
		}

		expectEvictedByClusterQueueStopped := func(wl *kueue.Workload) {
			ginkgo.By("Checking the condition of workload is evicted")
			createdWl := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), createdWl)).To(gomega.Succeed())
				g.Expect(apimeta.FindStatusCondition(createdWl.Status.Conditions, kueue.WorkloadEvicted)).Should(
					gomega.BeComparableTo(&metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByClusterQueueStopped,
						Message: "The ClusterQueue is stopped",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByClusterQueueStopped, "", "", 1)
		}

		ginkgo.It("Should evict workloads when stop policy is drain and the LocalQueue is held", func() {
			ginkgo.By("Creating a workload")
			wl := utiltestingapi.MakeWorkload("one", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			ginkgo.By("Holding the LocalQueue")
			behavioral.SetLocalQueueStopPolicy(ctx, k8sClient, queue, kueue.Hold)
			behavioral.ExpectLQByStatusMetric(queue, metav1.ConditionFalse)

			drainClusterQueue()
			expectEvictedByClusterQueueStopped(wl)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl)
		})

		ginkgo.It("Should evict workloads when stop policy is drain and the LocalQueue is deleted", func() {
			ginkgo.By("Creating a workload")
			wl := utiltestingapi.MakeWorkload("one", ns.Name).Queue(kueue.LocalQueueName(queue.Name)).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			ginkgo.By("Deleting the LocalQueue")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, queue, true)

			drainClusterQueue()
			expectEvictedByClusterQueueStopped(wl)
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl)
		})
	})

	ginkgo.When("Using localQueue stop policy", func() {
		var (
			cq *kueue.ClusterQueue
			lq *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq = utiltestingapi.MakeClusterQueue("cluster-queue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("on-demand").
						Resource(corev1.ResourceCPU, "5", "5").Obj(),
				).
				Cohort("cohort").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(cq.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		})

		ginkgo.It("Should evict workloads when stop policy is drain", func() {
			ginkgo.By("Creating first workload")
			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1)

			createdLq := &kueue.LocalQueue{}

			ginkgo.By("Checking the condition of LocalQueue is active")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), createdLq)).To(gomega.Succeed())
				g.Expect(createdLq.Status.PendingWorkloads).Should(gomega.Equal(int32(0)))
				g.Expect(createdLq.Status.ReservingWorkloads).Should(gomega.Equal(int32(1)))
				g.Expect(createdLq.Status.AdmittedWorkloads).Should(gomega.Equal(int32(1)))
				g.Expect(createdLq.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.LocalQueueActive,
						Status:  metav1.ConditionTrue,
						Reason:  "Ready",
						Message: "Can submit new workloads to localQueue",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Stopping the LocalQueue")
			behavioral.SetLocalQueueStopPolicy(ctx, k8sClient, lq, kueue.HoldAndDrain)

			behavioral.ExpectEvictedWorkloadsTotalMetric(cq.Name, kueue.WorkloadEvictedByLocalQueueStopped, "", "", 1)
			behavioral.ExpectEvictedWorkloadsOnceTotalMetric(cq.Name, kueue.WorkloadEvictedByLocalQueueStopped, "", "", 1)

			createdWl := kueue.Workload{}
			ginkgo.By("Checking the condition of workload is evicted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &createdWl)).To(gomega.Succeed())
				g.Expect(apimeta.FindStatusCondition(createdWl.Status.Conditions, kueue.WorkloadEvicted)).Should(gomega.BeComparableTo(
					&metav1.Condition{
						Type:    kueue.WorkloadEvicted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadEvictedByLocalQueueStopped,
						Message: "The LocalQueue is stopped",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Checking the condition of LocalQueue is inactive")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), createdLq)).To(gomega.Succeed())
				g.Expect(createdLq.Status.PendingWorkloads).Should(gomega.Equal(int32(0)))
				g.Expect(createdLq.Status.ReservingWorkloads).Should(gomega.Equal(int32(1)))
				g.Expect(createdLq.Status.AdmittedWorkloads).Should(gomega.Equal(int32(1)))
				g.Expect(createdLq.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.LocalQueueActive,
						Status:  metav1.ConditionFalse,
						Reason:  core.StoppedReason,
						Message: "LocalQueue is stopped",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1)

			ginkgo.By("Creating second workload")
			wl2 := utiltestingapi.MakeWorkload("wl2", ns.Name).Queue(kueue.LocalQueueName(lq.Name)).Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)

			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)

			ginkgo.By("Restart the LocalQueue by removing its stopPolicy")
			behavioral.UnsetLocalQueueStopPolicy(ctx, k8sClient, lq)

			ginkgo.By("Checking the condition of LocalQueue is active")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), createdLq)).To(gomega.Succeed())
				g.Expect(createdLq.Status.PendingWorkloads).Should(gomega.Equal(int32(0)))
				g.Expect(createdLq.Status.ReservingWorkloads).Should(gomega.Equal(int32(2)))
				g.Expect(createdLq.Status.AdmittedWorkloads).Should(gomega.Equal(int32(2)))
				g.Expect(createdLq.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.LocalQueueActive,
						Status:  metav1.ConditionTrue,
						Reason:  "Ready",
						Message: "Can submit new workloads to localQueue",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq, 2)
			integration.FinishWorkloads(ctx, k8sClient, wl1, wl2)
		})
	})

	ginkgo.When("Queueing with StrictFIFO", func() {
		var (
			clusterQueue *kueue.ClusterQueue
			localQueue   *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			clusterQueue = utiltestingapi.MakeClusterQueue("cq").
				QueueingStrategy(kueue.StrictFIFO).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, localQueue)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		})

		ginkgo.It("Should report pending workloads properly when blocked", framework.SlowSpec, func() {
			var wl1, wl2, wl3 *kueue.Workload
			ginkgo.By("Create two workloads", func() {
				wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(100).Obj()
				behavioral.MustCreate(ctx, k8sClient, wl1)
				wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "5").Priority(10).Obj()
				behavioral.MustCreate(ctx, k8sClient, wl2)

				behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
				behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 1, 0)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.PendingWorkloads).Should(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Create wl3 which is now also pending", func() {
				wl3 = utiltestingapi.MakeWorkload("wl3", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Priority(1).Obj()
				behavioral.MustCreate(ctx, k8sClient, wl3)

				behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
				behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 2, 0)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.PendingWorkloads).Should(gomega.Equal(int32(2)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Mark wl1 as finished which allows wl2 to be admitted", func() {
				integration.FinishWorkloads(ctx, k8sClient, wl1)

				behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
				behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 1, 0)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.PendingWorkloads).Should(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Mark remaining workloads as finished", func() {
				integration.FinishWorkloads(ctx, k8sClient, wl2, wl3)

				behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 0)
				behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.PendingWorkloads).Should(gomega.Equal(int32(0)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should allow mutating the requeueingStrategy", framework.SlowSpec, func() {
			var wl1, wl2, wl3 *kueue.Workload
			ginkgo.By("Create initial set of workloads, verify counters", func() {
				wl1 = utiltestingapi.MakeWorkload("wl1", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "2").Priority(100).Obj()
				behavioral.MustCreate(ctx, k8sClient, wl1)
				wl2 = utiltestingapi.MakeWorkload("wl2", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "5").Priority(10).Obj()
				behavioral.MustCreate(ctx, k8sClient, wl2)
				wl3 = utiltestingapi.MakeWorkload("wl3", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Priority(1).Obj()
				behavioral.MustCreate(ctx, k8sClient, wl3)

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.PendingWorkloads).Should(gomega.Equal(int32(2)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 2, 0)
				behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 1)
			})

			ginkgo.By("Update the ClusterQueue to use the BestEffortFIFO strategy, verify the pending workload is counted as inadmissible", func() {
				updatedCq := &kueue.ClusterQueue{}

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterQueue.Name}, updatedCq)).Should(gomega.Succeed())
					updatedCq.Spec.QueueingStrategy = kueue.BestEffortFIFO
					g.Expect(k8sClient.Update(ctx, updatedCq)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl3)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.PendingWorkloads).Should(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 1)
				behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 2)
			})

			ginkgo.By("Update the ClusterQueue to use the StrictFIFO strategy again, verify the pending workload is counted as active", func() {
				updatedCq := &kueue.ClusterQueue{}

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterQueue.Name}, updatedCq)).Should(gomega.Succeed())
					updatedCq.Spec.QueueingStrategy = kueue.StrictFIFO
					g.Expect(k8sClient.Update(ctx, updatedCq)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl3)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.PendingWorkloads).Should(gomega.Equal(int32(1)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 1, 0)
				behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 2)
			})

			var wl4 *kueue.Workload
			ginkgo.By("Creating workload wl4, verify the counter of pending workloads is incremented", func() {
				wl4 = utiltestingapi.MakeWorkload("wl4", ns.Name).
					Queue(kueue.LocalQueueName(localQueue.Name)).Request(corev1.ResourceCPU, "1").Priority(1).Obj()
				behavioral.MustCreate(ctx, k8sClient, wl4)

				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl3)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).To(gomega.Succeed())
					g.Expect(clusterQueue.Status.PendingWorkloads).Should(gomega.Equal(int32(2)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 2, 0)
				behavioral.ExpectReservingActiveWorkloadsMetric(clusterQueue, 2)
			})

			ginkgo.By("Mark all workloads as finished", func() {
				integration.FinishWorkloads(ctx, k8sClient, wl1, wl2, wl3, wl4)
			})
		})
	})

	ginkgo.When("Deleting resources from borrowing clusterQueue", func() {
		var (
			cq1 *kueue.ClusterQueue
			cq2 *kueue.ClusterQueue
			lq1 *kueue.LocalQueue
			lq2 *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			cq1 = utiltestingapi.MakeClusterQueue("cq1").
				Cohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
					Resource(corev1.ResourceCPU, "1").
					Resource(corev1.ResourceMemory, "1Gi").
					Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq1)

			cq2 = utiltestingapi.MakeClusterQueue("cq2").
				Cohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
					Resource(corev1.ResourceCPU, "2").
					Resource(corev1.ResourceMemory, "1Gi").
					Obj(),
				).Obj()
			behavioral.MustCreate(ctx, k8sClient, cq2)

			lq1 = utiltestingapi.MakeLocalQueue("lq1", ns.Name).ClusterQueue(cq1.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq1)

			lq2 = utiltestingapi.MakeLocalQueue("lq2", ns.Name).ClusterQueue(cq2.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lq2)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq1, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq2, true)
		})

		ginkgo.It("shouldn't admit second workload on over admission", func() {
			ginkgo.By("creating first workload")
			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Queue(kueue.LocalQueueName(lq1.Name)).
				Request(corev1.ResourceCPU, "2").
				Request(corev1.ResourceMemory, "2Gi").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			ginkgo.By("creating second workload")
			wl2 := utiltestingapi.MakeWorkload("wl2", ns.Name).
				Queue(kueue.LocalQueueName(lq2.Name)).
				Request(corev1.ResourceCPU, "1").
				Request(corev1.ResourceMemory, "1Gi").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)

			ginkgo.By("checking the first workload is admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).Should(gomega.Succeed())
				g.Expect(wl1.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadQuotaReserved,
						Message: fmt.Sprintf("Quota reserved in ClusterQueue %s", cq1.Name),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadAdmitted,
						Message: "The workload is admitted",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))

				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).Should(gomega.Succeed())
				g.Expect(wl2.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message: "couldn't assign flavors to pod set main: insufficient unused quota for memory in flavor on-demand, 1Gi more needed",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("removing memory resources from first cluster queue")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq1), cq1)).Should(gomega.Succeed())
				cq1.Spec.ResourceGroups = nil
				cq1Wrapper := &utiltestingapi.ClusterQueueWrapper{ClusterQueue: *cq1}
				cq1Wrapper.ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
					Resource(corev1.ResourceCPU, "1").
					Obj(),
				)
				cq1 = cq1Wrapper.Obj()
				g.Expect(k8sClient.Update(ctx, cq1)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("checking the second workload is not admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1)).Should(gomega.Succeed())
				g.Expect(wl1.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadQuotaReserved,
						Message: fmt.Sprintf("Quota reserved in ClusterQueue %s", cq1.Name),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadAdmitted,
						Status:  metav1.ConditionTrue,
						Reason:  kueue.WorkloadAdmitted,
						Message: "The workload is admitted",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))

				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).Should(gomega.Succeed())
				g.Expect(wl2.Status.Conditions).To(gomega.ContainElements(
					gomega.BeComparableTo(metav1.Condition{
						Type:    kueue.WorkloadQuotaReserved,
						Status:  metav1.ConditionFalse,
						Reason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message: "couldn't assign flavors to pod set main: insufficient unused quota for memory in flavor on-demand, 1Gi more needed",
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
	ginkgo.When("Reserving Resources in Cohort", func() {
		ginkgo.It("foundation-queue allows best-effort queue to use capacity until it is ready to admit next workload", func() {
			cq1 := createQueue(utiltestingapi.MakeClusterQueue("foundation-queue").
				Cohort("cohort").
				QueueingStrategy(kueue.StrictFIFO).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
					Resource(corev1.ResourceCPU, "2").
					Obj(),
				).Obj())

			cq2 := createQueue(utiltestingapi.MakeClusterQueue("best-effort-queue").
				Cohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
					Resource(corev1.ResourceCPU, "0").
					Obj(),
				).Obj())

			ginkgo.By("creating first foundation workload which admits immediately")
			createWorkloadWithPriority("foundation-queue", "1", 1000)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 1)
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 0)

			ginkgo.By("creating second foundation workload which cannot admit")
			createWorkloadWithPriority("foundation-queue", "2", 1000)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 1)
			behavioral.ExpectPendingWorkloadsMetric(cq1, 1, 0)

			ginkgo.By("creating best-effort workloads - 1 can admit; 1 is pending")
			createWorkloadWithPriority("best-effort-queue", "1", 0)
			createWorkloadWithPriority("best-effort-queue", "1", 0)

			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq2, "", 1)
			behavioral.ExpectPendingWorkloadsMetric(cq2, 0, 1)

			ginkgo.By("finish first foundation workload")
			integration.FinishRunningWorkloadsInCQ(ctx, k8sClient, cq1, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 0)
			behavioral.ExpectPendingWorkloadsMetric(cq1, 1, 0)

			ginkgo.By("no new best-effort workloads admitted as foundation workload is trying to schedule")
			behavioral.ExpectReservingActiveWorkloadsMetric(cq2, 1)
			behavioral.ExpectPendingWorkloadsMetric(cq2, 1, 0)

			ginkgo.By("second foundation workload reclaims capacity from a best-effort workload")
			integration.FinishEvictionOfWorkloadsInCQ(ctx, k8sClient, cq2, 1)

			ginkgo.By("second foundation workload admitted")
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 1)
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 0)

			ginkgo.By("preempted best-effort workload back to pending")
			behavioral.ExpectReservingActiveWorkloadsMetric(cq2, 0)
			behavioral.ExpectPendingWorkloadsMetric(cq2, 0, 2)
		})

		ginkgo.It("foundation-queue blocks capacity when it is not sure that it can reclaim", func() {
			cq1 := createQueue(utiltestingapi.MakeClusterQueue("foundation-queue").
				Cohort("cohort").
				QueueingStrategy(kueue.StrictFIFO).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
					Resource(corev1.ResourceCPU, "2").
					Obj(),
				).Obj())

			cq2 := createQueue(utiltestingapi.MakeClusterQueue("best-effort-queue").
				Cohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
					Resource(corev1.ResourceCPU, "0").
					Obj(),
				).Obj())

			ginkgo.By("creating first foundation workload which admits immediately")
			createWorkloadWithPriority("foundation-queue", "1", 1000)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq1, "", 1)
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 0)

			ginkgo.By("creating second foundation workload which cannot admit")
			createWorkloadWithPriority("foundation-queue", "2", 1000)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 1)
			behavioral.ExpectPendingWorkloadsMetric(cq1, 1, 0)

			ginkgo.By("creating best-effort workloads - neither can admit")
			createWorkloadWithPriority("best-effort-queue", "1", 0)
			createWorkloadWithPriority("best-effort-queue", "1", 0)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq2, 0)
			behavioral.ExpectPendingWorkloadsMetric(cq2, 2, 0)

			ginkgo.By("finish first foundation workload")
			integration.FinishRunningWorkloadsInCQ(ctx, k8sClient, cq1, 1)

			ginkgo.By("best-effort workloads not admitted as foundation workload has priority")
			behavioral.ExpectReservingActiveWorkloadsMetric(cq2, 0)
			behavioral.ExpectPendingWorkloadsMetric(cq2, 0, 2)

			ginkgo.By("second foundation workload admitted")
			behavioral.ExpectReservingActiveWorkloadsMetric(cq1, 1)
			behavioral.ExpectPendingWorkloadsMetric(cq1, 0, 0)
		})
	})
	ginkgo.When("Using multiple flavours", func() {
		var (
			f1  *kueue.ResourceFlavor
			f2  *kueue.ResourceFlavor
			cq1 *kueue.ClusterQueue
			cq2 *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			f1 = utiltestingapi.MakeResourceFlavor("f1").Obj()
			behavioral.MustCreate(ctx, k8sClient, f1)
			f2 = utiltestingapi.MakeResourceFlavor("f2").Obj()
			behavioral.MustCreate(ctx, k8sClient, f2)
		})

		ginkgo.AfterEach(func() {
			if cq1 != nil {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq1, true)
			}
			if cq2 != nil {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq2, true)
			}
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, f1, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, f2, true)
		})

		ginkgo.When("Multiple flavors can be considered for preemption", func() {
			ginkgo.It("finds correct flavor by discarding the first one in which preemption is not possible", func() {
				fungibility := kueue.FlavorFungibility{WhenCanBorrow: kueue.TryNextFlavor, WhenCanPreempt: kueue.TryNextFlavor}
				preemption := kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					BorrowWithinCohort:  &kueue.BorrowWithinCohort{Policy: kueue.BorrowWithinCohortPolicyLowerPriority},
				}

				cq1 = createQueue(utiltestingapi.MakeClusterQueue("cq1").
					FlavorFungibility(fungibility).Cohort("cohort").
					Preemption(preemption).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "0").Obj(),
						*utiltestingapi.MakeFlavorQuotas("f2").Resource(corev1.ResourceCPU, "1").Obj(),
					).Obj())

				cq2 = createQueue(utiltestingapi.MakeClusterQueue("cq2").Cohort("cohort").
					FlavorFungibility(fungibility).
					Preemption(preemption).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakeFlavorQuotas("f2").Resource(corev1.ResourceCPU, "0").Obj(),
					).Obj())

				cq1LowPriority := createWorkloadWithPriority("cq1", "1", 0)
				{
					admission := utiltestingapi.MakeAdmission("cq1").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "f2", "1").Obj()).Obj()
					behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, cq1LowPriority, admission)
				}

				cq1HighPriority := createWorkloadWithPriority("cq1", "1", 9999)
				{
					admission := utiltestingapi.MakeAdmission("cq1").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "f1", "1").Obj()).Obj()
					behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, cq1HighPriority, admission)
				}

				cq2MiddlePriority := createWorkloadWithPriority("cq2", "1", 105)
				{
					behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, cq1HighPriority)
					behavioral.FinishEvictionForWorkloads(ctx, k8sClient, cq1HighPriority)

					admission := utiltestingapi.MakeAdmission("cq2").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "f1", "1").Obj()).Obj()
					behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, cq2MiddlePriority, admission)
				}

				{
					behavioral.ExpectWorkloadsToBePreempted(ctx, k8sClient, cq1LowPriority)
					behavioral.FinishEvictionForWorkloads(ctx, k8sClient, cq1LowPriority)

					admission := utiltestingapi.MakeAdmission("cq1").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "f2", "1").Obj()).Obj()
					behavioral.ExpectWorkloadToBeAdmittedAs(ctx, k8sClient, cq1HighPriority, admission)
				}
			})
		})
	})
	ginkgo.When("Deleting ClusterQueue should update cohort borrowable resources", func() {
		ginkgo.It("Should prevent incorrect admission through borrowing after ClusterQueue deletion", func() {
			ginkgo.By("Creating two ClusterQueues in the same cohort")
			// ClusterQueue with 8 CPU nominal quota - this will be the lender
			cq1 := createQueue(utiltestingapi.MakeClusterQueue("queue-1").
				Cohort("bug-test").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "8").Obj()).
				Obj())

			// ClusterQueue with 0 CPU nominal quota - this will need to borrow
			cq2 := createQueue(utiltestingapi.MakeClusterQueue("queue-2").
				Cohort("bug-test").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Obj()).
				Obj())

			ginkgo.By("Deleting cluster-queue-1 which has 8 CPU nominal quota")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq1, true)

			ginkgo.By("Creating a workload that requests 8 CPU - should not be admitted due to no borrowable resources")
			createWorkloadWithPriority("queue-2", "8", 1000)

			ginkgo.By("Verifying metrics reflect the correct state")
			behavioral.ExpectPendingWorkloadsMetric(cq2, 0, 1)
			behavioral.ExpectReservingActiveWorkloadsMetric(cq2, 0)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq2, "", 0)
		})
	})
	ginkgo.When("A borrowing ClusterQueue moves to another cohort", func() {
		ginkgo.It("Should admit a pending workload in the cohort it left", func() {
			ginkgo.By("Creating two ClusterQueues in the same cohort")
			cq1 := createQueue(utiltestingapi.MakeClusterQueue("move-cq-1").
				Cohort("move-old").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj()).
				Obj())
			cq2 := createQueue(utiltestingapi.MakeClusterQueue("move-cq-2").
				Cohort("move-old").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj()).
				Obj())

			ginkgo.By("Admitting a workload in cq2 that borrows from cq1")
			wl2 := createWorkloadWithPriority(kueue.LocalQueueName(cq2.Name), "8", 0)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)

			ginkgo.By("Creating a workload in cq1 that doesn't fit while cq2 borrows")
			wl1 := createWorkloadWithPriority(kueue.LocalQueueName(cq1.Name), "5", 0)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl1)

			ginkgo.By("Moving cq2 to another cohort")
			gomega.Eventually(func(g gomega.Gomega) {
				updatedCq := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq2), updatedCq)).Should(gomega.Succeed())
				updatedCq.Spec.CohortName = "move-new"
				g.Expect(k8sClient.Update(ctx, updatedCq)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Checking that the workload in cq1 is admitted with the freed quota")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1)
		})
	})
	ginkgo.When("Deleting child Cohort should update borrowable resources for parent Cohort", func() {
		var (
			root    *kueue.Cohort
			chLeft  *kueue.Cohort
			chRight *kueue.Cohort
		)

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, chLeft, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, chRight, true)
		})

		ginkgo.It("Should not admit from stale subtree quota after deleting sibling cohort", func() {
			// 		    Root Cohort (quota 0)
			//             SubtreeQuota = 22
			//             /               \
			//    Left Cohort (quota 0)   Right Cohort (quota 5)
			//    Subtree = 10             Subtree = 12
			//      |                      |
			//     cq-a                   cq-b
			//     nominal 10             nominal 7
			ginkgo.By("Creating the Cohorts")
			root = utiltestingapi.MakeCohort("").GeneratedName("root-").Obj()
			behavioral.MustCreate(ctx, k8sClient, root)

			chLeft = utiltestingapi.MakeCohort("").
				GeneratedName("left-").
				Parent(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "0").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, chLeft)

			chRight = utiltestingapi.MakeCohort("").
				GeneratedName("right-").
				Parent(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, chRight)

			ginkgo.By("creating ClusterQueues")
			cqA := createQueue(utiltestingapi.MakeClusterQueue("cq-a").
				Cohort(kueue.CohortReference(chLeft.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).
				Obj())

			createQueue(utiltestingapi.MakeClusterQueue("cq-b").
				Cohort(kueue.CohortReference(chRight.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "7").
						Obj(),
				).
				Obj())

			ginkgo.By("admitting baseline workload on cq-a")
			wlBase := utiltestingapi.MakeWorkload("wl-base", ns.Name).
				Queue(kueue.LocalQueueName(cqA.Name)).
				Request(corev1.ResourceCPU, "10").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlBase)
			behavioral.ExpectWorkloadToBeAdmittedAs(
				ctx,
				k8sClient,
				wlBase,
				utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cqA.Name)).
					PodSets(
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(onDemandFlavor.GetName()), "10").
							Obj(),
					).
					Obj(),
			)

			ginkgo.By("deleting explicit cohort right while cq-b still references it")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, chRight, true)

			ginkgo.By("waiting for the cache to process the cohort deletion", func() {
				behavioral.ExpectCohortSubtreeQuotaGaugeMetricCleaned(chRight.Name, onDemandFlavor.Name, corev1.ResourceCPU.String())
			})

			ginkgo.By("trying to admit extra workload on cq-a after deletion of cohort right")
			// root cohort subtree quota should be properly recomputed after deletion of right cohort
			// and should reflect the fact that cq-b is no longer borrowable
			// admitting of the workload "wl-after-delete" should fail be pending
			wlAfterDelete := utiltestingapi.MakeWorkload("wl-after-delete", ns.Name).
				Queue(kueue.LocalQueueName(cqA.Name)).
				Request(corev1.ResourceCPU, "8").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlAfterDelete)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlAfterDelete)
		})

		ginkgo.It("Should not allow borrowing through deleted mid-tree cohort", func() {
			//    root (2 CPU)
			//        |
			//      mid (2 CPU)
			//        |
			//       cq (1 CPU, nominal)
			//
			// Before: root subtree = 5 CPU; cq can borrow 4 CPU through mid
			// After mid deletion: implicit mid loses parent; cq subtree = 1 CPU only
			ginkgo.By("Creating the Cohorts")
			root = utiltestingapi.MakeCohort("").GeneratedName("root-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "2").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, root)

			mid := utiltestingapi.MakeCohort("").
				GeneratedName("mid-").
				Parent(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "2").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, mid)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, mid, true)
			})

			ginkgo.By("creating ClusterQueue in mid cohort")
			cqMid := createQueue(utiltestingapi.MakeClusterQueue("cq-mid").
				Cohort(kueue.CohortReference(mid.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj())
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cqMid)

			ginkgo.By("admitting baseline workload within CQ's own quota")
			wlBase := utiltestingapi.MakeWorkload("wl-base", ns.Name).
				Queue(kueue.LocalQueueName(cqMid.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlBase)
			behavioral.ExpectWorkloadToBeAdmittedAs(
				ctx, k8sClient, wlBase,
				utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cqMid.Name)).
					PodSets(
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(onDemandFlavor.GetName()), "1").
							Obj(),
					).
					Obj(),
			)

			ginkgo.By("deleting mid cohort while baseline workload is admitted")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, mid, true)

			ginkgo.By("waiting for the cache to process the cohort deletion", func() {
				behavioral.ExpectCohortSubtreeQuotaGaugeMetricCleaned(mid.Name, onDemandFlavor.Name, corev1.ResourceCPU.String())
			})

			ginkgo.By("verifying baseline workload within CQ's own quota is NOT evicted")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wlBase), wlBase)).Should(gomega.Succeed())
				g.Expect(wlBase.Status.Admission).ShouldNot(gomega.BeNil())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("trying to admit a workload that would require borrowing through mid")
			wlAfterDelete := utiltestingapi.MakeWorkload("wl-after-delete", ns.Name).
				Queue(kueue.LocalQueueName(cqMid.Name)).
				Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlAfterDelete)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wlAfterDelete)
		})
	})
	ginkgo.It("Should retry pending workloads after deleting a borrowing child Cohort", func() {
		ginkgo.By("Creating a root Cohort and a child Cohort")
		root := utiltestingapi.MakeCohort("").GeneratedName("root-").Obj()
		behavioral.MustCreate(ctx, k8sClient, root)
		ginkgo.DeferCleanup(behavioral.ExpectObjectToBeDeleted[*kueue.Cohort], ctx, k8sClient, root, true)
		child := utiltestingapi.MakeCohort("").GeneratedName("child-").
			Parent(kueue.CohortReference(root.Name)).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, child)
		ginkgo.DeferCleanup(behavioral.ExpectObjectToBeDeleted[*kueue.Cohort], ctx, k8sClient, child, true)

		ginkgo.By("Creating a ClusterQueue with 5 CPU in each Cohort")
		rootCQ := createQueue(utiltestingapi.MakeClusterQueue("root-cq").
			Cohort(kueue.CohortReference(root.Name)).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj())
		childCQ := createQueue(utiltestingapi.MakeClusterQueue("child-cq").
			Cohort(kueue.CohortReference(child.Name)).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj())

		ginkgo.By("Admitting a child workload that borrows 3 CPU from the root tree")
		borrowingWorkload := createWorkloadWithPriority(kueue.LocalQueueName(childCQ.Name), "8", 0)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, borrowingWorkload)

		ginkgo.By("Waiting until a 5 CPU workload in the root tree is inadmissible")
		pendingWorkload := createWorkloadWithPriority(kueue.LocalQueueName(rootCQ.Name), "5", 0)
		behavioral.ExpectPendingWorkloadsMetric(rootCQ, 0, 1)

		ginkgo.By("Deleting the borrowing child Cohort")
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, child, true)

		ginkgo.By("Checking that the freed quota is used and the borrowing workload stays admitted")
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, pendingWorkload, borrowingWorkload)
	})
	ginkgo.When("Cohort lendingLimit caps sibling borrowing in hierarchy", func() {
		var (
			root     *kueue.Cohort
			lender   *kueue.Cohort
			borrower *kueue.Cohort
		)

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lender, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, borrower, true)
		})

		ginkgo.It("Should admit only up to the lendingLimit of sibling cohort", func() {
			//       root (0 CPU)
			//       /          \
			//   lender          borrower (0 CPU)
			//   (1 CPU,            |
			//   lendingLimit    borrower-cq (0 CPU)
			//   = 500m)
			//     |
			//   lender-cq (1 CPU)
			ginkgo.By("Creating the Cohorts")
			root = utiltestingapi.MakeCohort("").GeneratedName("root-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "0").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, root)

			lender = utiltestingapi.MakeCohort("").
				GeneratedName("lender-").
				Parent(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "1", "", "500m").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lender)

			borrower = utiltestingapi.MakeCohort("").
				GeneratedName("borrower-").
				Parent(kueue.CohortReference(root.GetName())).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, borrower)

			ginkgo.By("creating ClusterQueues")
			lenderCq := createQueue(utiltestingapi.MakeClusterQueue("lender-cq").
				Cohort(kueue.CohortReference(lender.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj())

			borrowerCq := createQueue(utiltestingapi.MakeClusterQueue("borrower-cq").
				Cohort(kueue.CohortReference(borrower.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "0").
						Obj(),
				).
				Obj())

			ginkgo.By("waiting for ClusterQueues to become active")
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, lenderCq, borrowerCq)

			ginkgo.By("submitting workloads to the borrower queue")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).
				Queue(kueue.LocalQueueName(borrowerCq.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).
				Queue(kueue.LocalQueueName(borrowerCq.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)

			ginkgo.By("verifying only one workload is admitted up to the lendingLimit")
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, borrowerCq.Name, wl1)
			behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, wl2)

			behavioral.ExpectReservingActiveWorkloadsMetric(borrowerCq, 1)
			behavioral.ExpectPendingWorkloadsMetric(borrowerCq, 0, 1)
		})
	})
	ginkgo.When("Cohort borrowingLimit blocks sibling borrowing in hierarchy", func() {
		var (
			root       *kueue.Cohort
			research   *kueue.Cohort
			production *kueue.Cohort
		)

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, root, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, research, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, production, true)
		})

		ginkgo.It("should allow production to borrow but block research from borrowing", func() {
			//         root (0 CPU)
			//        /            \
			//   research           production (0 CPU)
			//   (0 CPU,               |
			//   borrowingLimit=0)   production-cq (1 CPU)
			//      |
			//   research-cq (1 CPU)
			ginkgo.By("Creating the Cohorts")
			root = utiltestingapi.MakeCohort("").GeneratedName("root-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "0").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, root)

			research = utiltestingapi.MakeCohort("").
				GeneratedName("research-").
				Parent(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "0", "0", "").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, research)

			production = utiltestingapi.MakeCohort("").
				GeneratedName("production-").
				Parent(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "0").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, production)

			ginkgo.By("creating ClusterQueues")
			researchCq := createQueue(utiltestingapi.MakeClusterQueue("research-cq").
				Cohort(kueue.CohortReference(research.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj())

			productionCq := createQueue(utiltestingapi.MakeClusterQueue("production-cq").
				Cohort(kueue.CohortReference(production.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj())

			ginkgo.By("waiting for ClusterQueues to become active")
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, researchCq, productionCq)

			ginkgo.By("submitting production workloads that borrow from idle research capacity")
			prodWls := make([]*kueue.Workload, 3)
			for i := range 3 {
				prodWls[i] = utiltestingapi.MakeWorkload(fmt.Sprintf("prod-%d", i+1), ns.Name).
					Queue(kueue.LocalQueueName(productionCq.Name)).
					Request(corev1.ResourceCPU, "500m").Obj()
				behavioral.MustCreate(ctx, k8sClient, prodWls[i])
			}

			ginkgo.By("verifying production admits all 3 workloads with borrowing")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(productionCq), productionCq)).Should(gomega.Succeed())
				g.Expect(productionCq.Status.AdmittedWorkloads).Should(gomega.Equal(int32(3)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("finishing production workloads to free tree capacity")
			integration.FinishWorkloads(ctx, k8sClient, prodWls...)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(productionCq), productionCq)).Should(gomega.Succeed())
				g.Expect(productionCq.Status.AdmittedWorkloads).Should(gomega.Equal(int32(0)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("submitting research workloads that cannot borrow due to borrowingLimit=0")
			for i := range 3 {
				wl := utiltestingapi.MakeWorkload(fmt.Sprintf("research-%d", i+1), ns.Name).
					Queue(kueue.LocalQueueName(researchCq.Name)).
					Request(corev1.ResourceCPU, "500m").Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
			}

			ginkgo.By("verifying research admits only 2 workloads and cannot borrow")
			behavioral.ExpectReservingActiveWorkloadsMetric(researchCq, 2)
			behavioral.ExpectPendingWorkloadsMetric(researchCq, 0, 1)
		})

		ginkgo.It("should allow burst queue to borrow idle capacity while orgs stay isolated", func() {
			//nolint:dupword // symmetric org-a/org-b topology
			//              root (0 CPU)
			//          /       |        \
			//   org-a         org-b      burst-cq (0 CPU)
			//   (0 CPU,       (0 CPU,
			//   borrow=0)     borrow=0)
			//     |             |
			//   org-a-cq      org-b-cq
			//   (1 CPU)       (1 CPU)
			ginkgo.By("Creating the Cohorts")
			root = utiltestingapi.MakeCohort("").GeneratedName("root-").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "0").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, root)

			orgA := utiltestingapi.MakeCohort("").
				GeneratedName("org-a-").
				Parent(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "0", "0", "").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, orgA)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, orgA, true) })

			orgB := utiltestingapi.MakeCohort("").
				GeneratedName("org-b-").
				Parent(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "0", "0", "").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, orgB)
			ginkgo.DeferCleanup(func() { behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, orgB, true) })

			ginkgo.By("creating ClusterQueues")
			orgACq := createQueue(utiltestingapi.MakeClusterQueue("org-a-cq").
				Cohort(kueue.CohortReference(orgA.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj())

			orgBCq := createQueue(utiltestingapi.MakeClusterQueue("org-b-cq").
				Cohort(kueue.CohortReference(orgB.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj())

			burstCq := createQueue(utiltestingapi.MakeClusterQueue("burst-cq").
				Cohort(kueue.CohortReference(root.GetName())).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "0").
						Obj(),
				).
				Obj())

			ginkgo.By("waiting for ClusterQueues to become active")
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, orgACq, orgBCq, burstCq)

			ginkgo.By("filling org-a and submitting an overflow workload")
			for i := range 2 {
				wl := utiltestingapi.MakeWorkload(fmt.Sprintf("org-a-%d", i+1), ns.Name).
					Queue(kueue.LocalQueueName(orgACq.Name)).
					Request(corev1.ResourceCPU, "500m").Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
			}
			overflowWl := utiltestingapi.MakeWorkload("org-a-overflow", ns.Name).
				Queue(kueue.LocalQueueName(orgACq.Name)).
				Request(corev1.ResourceCPU, "500m").Obj()
			behavioral.MustCreate(ctx, k8sClient, overflowWl)

			ginkgo.By("verifying org-a is full and overflow is pending")
			behavioral.ExpectReservingActiveWorkloadsMetric(orgACq, 2)
			behavioral.ExpectPendingWorkloadsMetric(orgACq, 0, 1)

			ginkgo.By("submitting burst workloads that borrow idle capacity from org-b")
			for i := range 2 {
				wl := utiltestingapi.MakeWorkload(fmt.Sprintf("burst-%d", i+1), ns.Name).
					Queue(kueue.LocalQueueName(burstCq.Name)).
					Request(corev1.ResourceCPU, "500m").Obj()
				behavioral.MustCreate(ctx, k8sClient, wl)
			}

			ginkgo.By("verifying burst queue borrows while org-a overflow stays pending")
			behavioral.ExpectReservingActiveWorkloadsMetric(burstCq, 2)
			behavioral.ExpectReservingActiveWorkloadsMetric(orgACq, 2)
			behavioral.ExpectPendingWorkloadsMetric(orgACq, 0, 1)
		})
	})
	ginkgo.When("Cohort cycle detection halts admissions gracefully", func() {
		ginkgo.It("Should mark ClusterQueue inactive when cycle is detected and restore after cycle is removed", func() {
			// Cohort hierarchy before cycle:
			//   cohort-a (2 CPU)
			//      |
			//   cohort-b (2 CPU)
			//
			// After creating cycle (cohort-a.parent = cohort-b):
			//   cohort-a ←→ cohort-b  (cycle detected)
			//
			// ClusterQueue cycle-cq belongs to cohort-b.
			// It should be marked inactive with CohortCycleDetected reason
			// while the cycle exists, then return to Ready when cycle is removed.

			ginkgo.By("Creating the two cohorts without a cycle")
			cohortA := utiltestingapi.MakeCohort("").GeneratedName("cohort-a-").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).Resource(corev1.ResourceCPU, "2").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cohortA)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohortA, true)
			})

			cohortB := utiltestingapi.MakeCohort("").GeneratedName("cohort-b-").
				Parent(kueue.CohortReference(cohortA.Name)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).Resource(corev1.ResourceCPU, "2").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cohortB)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohortB, true)
			})

			ginkgo.By("Creating a ClusterQueue in cohort-b")
			cycleCq := createQueue(utiltestingapi.MakeClusterQueue("cycle-cq").
				Cohort(kueue.CohortReference(cohortB.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Obj())

			ginkgo.By("Verifying the ClusterQueue is initially active")
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cycleCq)

			ginkgo.By("Submitting a workload before the cycle exists")
			admittedWl := utiltestingapi.MakeWorkload("admitted-wl", ns.Name).
				Queue(kueue.LocalQueueName(cycleCq.Name)).
				Request(corev1.ResourceCPU, "500m").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, admittedWl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, admittedWl)

			ginkgo.By("Creating a cycle by setting cohort-a parent to cohort-b")
			gomega.Eventually(func(g gomega.Gomega) {
				updatedCohortA := &kueue.Cohort{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohortA), updatedCohortA)).To(gomega.Succeed())
				updatedCohortA.Spec.ParentName = kueue.CohortReference(cohortB.Name)
				g.Expect(k8sClient.Update(ctx, updatedCohortA)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the ClusterQueue is marked inactive with CohortCycleDetected")
			gomega.Eventually(func(g gomega.Gomega) {
				readCq := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cycleCq), readCq)).To(gomega.Succeed())
				cond := apimeta.FindStatusCondition(readCq.Status.Conditions, kueue.ClusterQueueActive)
				g.Expect(cond).NotTo(gomega.BeNil())
				g.Expect(cond.Status).To(gomega.Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(gomega.Equal(kueue.ClusterQueueActiveReasonCohortCycleDetected))
				g.Expect(cond.Message).To(gomega.ContainSubstring("cohort"), "message should mention cohort")
				g.Expect(cond.Message).To(gomega.ContainSubstring("cycle"), "message should mention cycle")
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Submitting workloads while the cycle exists")
			wl1 := utiltestingapi.MakeWorkload("wl-1", ns.Name).
				Queue(kueue.LocalQueueName(cycleCq.Name)).
				Request(corev1.ResourceCPU, "500m").
				Obj()
			wl2 := utiltestingapi.MakeWorkload("wl-2", ns.Name).
				Queue(kueue.LocalQueueName(cycleCq.Name)).
				Request(corev1.ResourceCPU, "500m").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)

			ginkgo.By("Verifying the admitted workload keeps running and new workloads are not admitted while the cycle exists")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(admittedWl), admittedWl)).Should(gomega.Succeed())
				g.Expect(workload.IsAdmitted(admittedWl)).To(gomega.BeTrue(), "admitted workload should not be interrupted by the cycle")
				g.Expect(apimeta.IsStatusConditionTrue(admittedWl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse(), "admitted workload should keep running during the cycle")
				for _, wl := range []*kueue.Workload{wl1, wl2} {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), wl)).Should(gomega.Succeed())
					g.Expect(workload.IsAdmitted(wl)).To(gomega.BeFalse(), "workload should not be admitted while CQ is inactive due to cycle")
					g.Expect(apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse(), "workload should not be evicted, just unadmitted")
				}
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Deleting a pending workload while the cycle exists")
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, wl1)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl1, true)

			ginkgo.By("Verifying the remaining workload stays pending while the cycle exists")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2)).Should(gomega.Succeed())
				g.Expect(workload.IsAdmitted(wl2)).To(gomega.BeFalse(), "workload should not be admitted while CQ is inactive due to cycle")
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("Removing the cycle by clearing cohort-a parent")
			gomega.Eventually(func(g gomega.Gomega) {
				updatedCohortA := &kueue.Cohort{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohortA), updatedCohortA)).To(gomega.Succeed())
				updatedCohortA.Spec.ParentName = ""
				g.Expect(k8sClient.Update(ctx, updatedCohortA)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the ClusterQueue returns to Ready")
			gomega.Eventually(func(g gomega.Gomega) {
				readCq := &kueue.ClusterQueue{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cycleCq), readCq)).To(gomega.Succeed())
				g.Expect(readCq.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(kueue.ClusterQueueActive, kueue.ClusterQueueActiveReasonReady))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verifying the admitted workload continues running and the remaining workload is admitted after recovery")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, admittedWl)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cycleCq.Name, wl2)

			ginkgo.By("Verifying a new workload can be admitted after cycle is resolved")
			wlNew := utiltestingapi.MakeWorkload("wl-new", ns.Name).
				Queue(kueue.LocalQueueName(cycleCq.Name)).
				Request(corev1.ResourceCPU, "500m").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlNew)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cycleCq.Name, wlNew)
		})
		ginkgo.It("Should requeue inadmissible workloads across the whole tree after swapping cohort parents through a cycle", func() {
			// cohort-a starts as the root with cohort-b under it. Setting cohort-a's parent
			// to cohort-b creates a cycle, and clearing cohort-b's parent resolves it with
			// cohort-a under cohort-b. swap-cq-a has no quota and must borrow from swap-cq-b.
			ginkgo.By("Creating cohort-a as root and cohort-b under it")
			cohortA := utiltestingapi.MakeCohort("").GeneratedName("swap-cohort-a-").Obj()
			behavioral.MustCreate(ctx, k8sClient, cohortA)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohortA, true)
			})
			cohortB := utiltestingapi.MakeCohort("").GeneratedName("swap-cohort-b-").
				Parent(kueue.CohortReference(cohortA.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cohortB)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohortB, true)
			})

			cqA := createQueue(utiltestingapi.MakeClusterQueue("swap-cq-a").
				Cohort(kueue.CohortReference(cohortA.Name)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).Resource(corev1.ResourceCPU, "0").Obj()).
				Obj())
			cqB := createQueue(utiltestingapi.MakeClusterQueue("swap-cq-b").
				Cohort(kueue.CohortReference(cohortB.Name)).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(onDemandFlavor.Name).Resource(corev1.ResourceCPU, "2").Obj()).
				Obj())
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cqA, cqB)

			ginkgo.By("Using all of swap-cq-b's quota")
			wlB := utiltestingapi.MakeWorkload("swap-wl-b", ns.Name).
				Queue(kueue.LocalQueueName(cqB.Name)).
				Request(corev1.ResourceCPU, "2").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlB)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cqB.Name, wlB)

			ginkgo.By("Setting cohort-a parent to cohort-b, which creates a cycle")
			gomega.Eventually(func(g gomega.Gomega) {
				updated := &kueue.Cohort{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohortA), updated)).To(gomega.Succeed())
				updated.Spec.ParentName = kueue.CohortReference(cohortB.Name)
				g.Expect(k8sClient.Update(ctx, updated)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				for _, cq := range []*kueue.ClusterQueue{cqA, cqB} {
					readCq := &kueue.ClusterQueue{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), readCq)).To(gomega.Succeed())
					g.Expect(readCq.Status.Conditions).To(utiltesting.HaveConditionStatusFalseAndReason(kueue.ClusterQueueActive, kueue.ClusterQueueActiveReasonCohortCycleDetected))
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Clearing cohort-b parent, which resolves the cycle with cohort-a under cohort-b")
			gomega.Eventually(func(g gomega.Gomega) {
				updated := &kueue.Cohort{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohortB), updated)).To(gomega.Succeed())
				updated.Spec.ParentName = ""
				g.Expect(k8sClient.Update(ctx, updated)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cqA, cqB)

			ginkgo.By("Submitting a workload to swap-cq-a that cannot borrow yet")
			wlA := utiltestingapi.MakeWorkload("swap-wl-a", ns.Name).
				Queue(kueue.LocalQueueName(cqA.Name)).
				Request(corev1.ResourceCPU, "1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlA)
			behavioral.ExpectPendingWorkloadsMetric(cqA, 0, 1)

			ginkgo.By("Finishing the workload in swap-cq-b frees quota that swap-cq-a can borrow")
			integration.FinishWorkloads(ctx, k8sClient, wlB)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cqA.Name, wlA)
		})
	})
	ginkgo.When("Workload slicing with multiple podSets", func() {
		var (
			resourceFlavor *kueue.ResourceFlavor
			clusterQueue   *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			resourceFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

			clusterQueue = utiltestingapi.MakeClusterQueue("default").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
					Resource(corev1.ResourceCPU, "10").
					Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, clusterQueue)

			localQueue = utiltestingapi.MakeLocalQueue("default", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, localQueue)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, localQueue, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
		})

		ginkgo.It("should handle scale-up and in-place scale-down with workload slicing", func() {
			ginkgo.By("Creating a workload with multiple podSets (worker: 2x1 CPU, coordinator: 1x2 CPU = 4 CPU total)")
			wl := utiltestingapi.MakeWorkload("multi-podset-wl", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("worker", 2).
						Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("coordinator", 1).
						Request(corev1.ResourceCPU, "2").Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verify workload is admitted with correct initial quota consumption (4 CPU)")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectClusterQueueResourceUsageWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourceCPU, 4, behavioral.Timeout)

			ginkgo.By("Trigger workload slicing by creating a replacement workload (scaling coordinator from 1 to 3)")
			wlSlice := utiltestingapi.MakeWorkload("multi-podset-wl-slice", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(wl))).
				PodSets(*utiltestingapi.MakePodSet("worker", 2).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("coordinator", 3).Request(corev1.ResourceCPU, "2").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlSlice)

			ginkgo.By("Wait for new workload slice to be created")
			newSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, wl)
			gomega.Expect(newSlice).NotTo(gomega.BeNil())

			ginkgo.By("Verify the new slice is admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				updatedSlice := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(newSlice), updatedSlice)).Should(gomega.Succeed())
				g.Expect(workload.IsAdmitted(updatedSlice)).Should(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verify quota after scale-up (should be 8 CPU)")
			behavioral.ExpectClusterQueueResourceUsageWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourceCPU, 8, behavioral.Timeout)

			ginkgo.By("Test in-place scale-down: update workload slice to reduce coordinator from 3 to 2 (8 -> 6 CPU)")
			gomega.Eventually(func(g gomega.Gomega) {
				updatedSlice := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(newSlice), updatedSlice)).Should(gomega.Succeed())
				updatedSlice.Spec.PodSets[1].Count = 2 // Reduce coordinator from 3 to 2
				g.Expect(k8sClient.Update(ctx, updatedSlice)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verify quota after in-place scale-down (should be 6 CPU: 2 workers @ 1 + 2 coordinators @ 2)")
			behavioral.ExpectClusterQueueResourceUsageWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourceCPU, 6, behavioral.Timeout)
		})

		ginkgo.It("should not double-count quota for unchanged podSets during workload slicing", func() {
			ginkgo.By("Creating a workload with multiple podSets (worker: 2x1 CPU, coordinator: 1x2 CPU = 4 CPU total)")
			wl := utiltestingapi.MakeWorkload("multi-podset-wl", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(
					*utiltestingapi.MakePodSet("worker", 2).
						Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("coordinator", 1).
						Request(corev1.ResourceCPU, "2").Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("Verify workload is admitted with correct initial quota consumption (4 CPU)")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectClusterQueueResourceUsageWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourceCPU, 4, behavioral.Timeout)

			ginkgo.By("Trigger workload slicing by creating a replacement workload (scaling coordinator from 1 to 3)")
			wlSlice := utiltestingapi.MakeWorkload("multi-podset-wl-slice", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(wl))).
				PodSets(*utiltestingapi.MakePodSet("worker", 2).Request(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakePodSet("coordinator", 3).Request(corev1.ResourceCPU, "2").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wlSlice)

			ginkgo.By("Wait for new workload slice to be created")
			newSlice := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, wl)
			gomega.Expect(newSlice).NotTo(gomega.BeNil())

			ginkgo.By("Verify the new slice is admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				updatedSlice := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(newSlice), updatedSlice)).Should(gomega.Succeed())
				g.Expect(workload.IsAdmitted(updatedSlice)).Should(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Verify quota is NOT double-counted (should be 8 CPU, not 12)")
			behavioral.ExpectClusterQueueResourceUsageWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourceCPU, 8, behavioral.Timeout)

			ginkgo.By("Create additional workloads to verify quota enforcement prevents over-admission")
			wl2 := utiltestingapi.MakeWorkload("multi-podset-wl-slice-2", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").Obj()).
				Obj()
			wl3 := utiltestingapi.MakeWorkload("multi-podset-wl-slice-3-pending", ns.Name).
				Queue(kueue.LocalQueueName(localQueue.Name)).
				PodSets(*utiltestingapi.MakePodSet("main", 2).Request(corev1.ResourceCPU, "1").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.MustCreate(ctx, k8sClient, wl3)

			ginkgo.By("Verify first workload is admitted (8+2=10, at quota limit)")
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl2)
			behavioral.ExpectClusterQueueResourceUsageWithTimeout(ctx, k8sClient, client.ObjectKeyFromObject(clusterQueue), corev1.ResourceCPU, 10, behavioral.Timeout)

			ginkgo.By("Verify second workload remains pending (10+2=12 exceeds quota limit of 10)")
			createdWl := &kueue.Workload{}
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl3), createdWl)).Should(gomega.Succeed())
				g.Expect(workload.IsAdmitted(createdWl)).Should(gomega.BeFalse())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("A workload slice replacement competes for cohort quota", func() {
		var (
			resourceFlavor *kueue.ResourceFlavor
			cqA, cqB       *kueue.ClusterQueue
			lqA, lqB       *kueue.LocalQueue
		)

		ginkgo.BeforeEach(func() {
			resourceFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, resourceFlavor)

			// cq-b only borrows, so in a shared cycle cq-a's entries go first.
			cqA = utiltestingapi.MakeClusterQueue("slice-a").
				Cohort("slice").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
					Resource(corev1.ResourceCPU, "10").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cqA)
			cqB = utiltestingapi.MakeClusterQueue("slice-b").
				Cohort("slice").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(resourceFlavor.Name).
					Resource(corev1.ResourceCPU, "0", "10").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cqB)
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cqA, cqB)

			lqA = utiltestingapi.MakeLocalQueue("slice-a", ns.Name).ClusterQueue(cqA.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lqA)
			lqB = utiltestingapi.MakeLocalQueue("slice-b", ns.Name).ClusterQueue(cqB.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, lqB)
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lqA, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lqB, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqA, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cqB, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, resourceFlavor, true)
		})

		ginkgo.It("should not let a workload in the same cycle reuse the replaced slice's quota", func() {
			// The replacement and the other workload must be considered in one
			// cycle, so both wait behind a full cohort and are released together.
			var old, blocker *kueue.Workload
			ginkgo.By("filling the cohort with the slice to replace and a borrowing workload", func() {
				old = utiltestingapi.MakeWorkload("old", ns.Name).
					Queue(kueue.LocalQueueName(lqA.Name)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).
						Request(corev1.ResourceCPU, "1").Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, old)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, old)

				blocker = utiltestingapi.MakeWorkload("blocker", ns.Name).
					Queue(kueue.LocalQueueName(lqB.Name)).
					Request(corev1.ResourceCPU, "4").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, blocker)
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, blocker)
			})

			var grow, other *kueue.Workload
			ginkgo.By("queueing a replacement that grows the slice from 6 to 8 and a workload asking for 4", func() {
				grow = utiltestingapi.MakeWorkload("grow", ns.Name).
					Queue(kueue.LocalQueueName(lqA.Name)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(old))).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 8).
						Request(corev1.ResourceCPU, "1").Obj()).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, grow)
				other = utiltestingapi.MakeWorkload("other", ns.Name).
					Queue(kueue.LocalQueueName(lqB.Name)).
					Request(corev1.ResourceCPU, "4").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, other)
				behavioral.ExpectWorkloadsToBePending(ctx, k8sClient, grow, other)
				behavioral.ExpectPendingWorkloadsMetric(cqA, 0, 1)
				behavioral.ExpectPendingWorkloadsMetric(cqB, 0, 1)
			})

			ginkgo.By("freeing 4 CPU in a single step", func() {
				integration.FinishWorkloads(ctx, k8sClient, blocker)
			})

			ginkgo.By("admitting the replacement, which takes 2 of the 4 CPU", func() {
				behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, grow)
				behavioral.ExpectWorkloadToFinish(ctx, k8sClient, client.ObjectKeyFromObject(old))
			})

			ginkgo.By("keeping the other workload pending, as only 2 CPU are left", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					var wl kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), &wl)).To(gomega.Succeed())
					g.Expect(wl.Status.Admission).To(gomega.BeNil())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("The admission goroutine races with preemptions in the next scheduling cycle", func() {
		// This deterministically reproduces a race condition in the scheduler, where the asynchronous
		// admission goroutine does not finish before the next scheduling cycle starts.
		// See: https://github.com/kubernetes-sigs/kueue/issues/11480
		//
		// The exact order of events that this is testing is as follows:
		// 1. wl1 is created.
		// 2. schedulingCycle 1 begins.
		// 3. wl1 is admitted in the scheduling cycle and assumed in the cache.
		// 4. admissionRoutine for wl1 starts, signals `admissionPatchStarted` and waits for `allowAdmissionPatch`.
		// 5. wl2 is created after `admissionPatchStarted`.
		// 6. schedulingCycle 2 begins.
		// 7. wl2 evicts wl1 - issues a patch to the API server to set the `Evicted` condition and sets `preemptionExpectations`.
		// 8. schedulingCycle 2 hangs on `continueSchedulingAfterAdmissionPatch`.
		// 9. wl1 now has the `Evicted` condition which unblocks `allowAdmissionPatch`.
		// 10. admissionRoutine for wl1 issues a patch to the API server to set `Admitted` condition.
		// 11. wl1 now does not have the `Evicted` condition (overwritten by patch in step 9).
		// 12. admissionRoutine signals `continueSchedulingAfterAdmissionPatch`, allowing schedulingCycle 2 to continue.
		// 13. schedulingCycle 2 finishes.
		// 14. schedulingCycle 3 begins.
		// 15. wl2 does nothing to wl1, as it's waiting on the unsatisfied `preemptionExpectations`.
		// 16. schedulingCycle 4 begins.
		// 17. wl2 does nothing to wl1, as it's waiting on the unsatisfied `preemptionExpectations`.
		// 18. ...forever
		//
		// https://github.com/kubernetes-sigs/kueue/pull/11502 fixes this by adding step 10.2:
		// 10.2. admissionRoutine for wl1 satisfies the `preemptionExpectations` after the patch,
		// which allows wl2 to issue the eviction again in step 15.
		//
		// In natural language, this test forces an order of events, where the next scheduling cycle after
		// wl2 evicts wl1 sees a state where the admissionRoutine has overwritten the eviction, i.e. we are still expecting
		// an eviction to happen (`preemptionExpectations`), but we lost the `Evicted` condition.
		// The fix in #11502 allows the scheduler to re-trigger eviction by clearing the `preemptionExpectation`.
		var (
			cq      *kueue.ClusterQueue
			q       *kueue.LocalQueue
			lowWPC  *kueue.WorkloadPriorityClass
			highWPC *kueue.WorkloadPriorityClass
		)

		ginkgo.BeforeEach(func() {
			lowWPC = utiltestingapi.MakeWorkloadPriorityClass("low-wpc").PriorityValue(-10).Obj()
			gomega.Expect(k8sClient.Create(ctx, lowWPC)).To(gomega.Succeed())

			highWPC = utiltestingapi.MakeWorkloadPriorityClass("high-wpc").PriorityValue(10).Obj()
			gomega.Expect(k8sClient.Create(ctx, highWPC)).To(gomega.Succeed())

			cq = utiltestingapi.MakeClusterQueue("cq-race").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "1").Obj()).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, cq)).To(gomega.Succeed())

			q = utiltestingapi.MakeLocalQueue("q-race", ns.Name).ClusterQueue(cq.Name).Obj()
			gomega.Expect(k8sClient.Create(ctx, q)).To(gomega.Succeed())

			ginkgo.By("Waiting for cluster queue to become active")
			behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, cq)
		})

		ginkgo.AfterEach(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lowWPC, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, highWPC, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, q, true)
		})

		ginkgo.It("Should not deadlock the preempting workloads", func() {
			admissionPatchStarted := make(chan struct{}, 1)
			allowAdmissionPatch := make(chan struct{})
			admissionPatchReleased := false
			continueSchedulingAfterAdmissionPatch := make(chan struct{})
			schedulingReleased := false

			var admissionPatchCount atomic.Int32

			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Queue(kueue.LocalQueueName(q.Name)).
				WorkloadPriorityClassRef(lowWPC.Name).
				Priority(-10).
				Request(corev1.ResourceCPU, "1").
				Obj()
			wl2 := utiltestingapi.MakeWorkload("wl2", ns.Name).
				Queue(kueue.LocalQueueName(q.Name)).
				WorkloadPriorityClassRef(highWPC.Name).
				Priority(10).
				Request(corev1.ResourceCPU, "1").
				Obj()

			// Snapshot the name: reading wl1 from the callbacks would race with
			// Create() decoding the API response into it.
			wl1Name := wl1.Name

			setFakeSubResourcePatchSpec(func(obj client.Object) (fakeClientUsage, error) {
				wl, ok := obj.(*kueue.Workload)
				if !ok {
					return fallThrough, nil
				}

				// Intercept wl1 admission patch
				if wl.Name == wl1Name && apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadQuotaReserved) &&
					!apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted) {
					if admissionPatchCount.Add(1) == 1 {
						admissionPatchStarted <- struct{}{}
					}
					<-allowAdmissionPatch
					return fallThrough, nil
				}

				return fallThrough, nil
			})

			setFakeSubResourcePatchResponseHookSpec(func(obj client.Object, err error) (fakeClientUsage, error) {
				wl, ok := obj.(*kueue.Workload)
				if !ok {
					return fallThrough, nil
				}
				if wl.Name == wl1Name && apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadQuotaReserved) &&
					apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted) {
					// The first request evicting wl1 will set both the quota reservation and eviction, as this status is assumed in the cache.
					// We wait here until the admission patch overwrites the eviction and only then continue with the next scheduling cycle.
					<-continueSchedulingAfterAdmissionPatch
					return fallThrough, nil
				}
				return fallThrough, nil
			})

			defer func() {
				if !admissionPatchReleased {
					close(allowAdmissionPatch)
				}
				if !schedulingReleased {
					close(continueSchedulingAfterAdmissionPatch)
				}
			}()

			ginkgo.By("Creating a low priority workload wl1")
			gomega.Expect(k8sClient.Create(ctx, wl1)).To(gomega.Succeed())

			ginkgo.By("Waiting for the async admission patch to start and get paused")
			gomega.Eventually(admissionPatchStarted, behavioral.Timeout, behavioral.Interval).Should(gomega.Receive())

			ginkgo.By("Creating a high priority workload wl2")
			gomega.Expect(k8sClient.Create(ctx, wl2)).To(gomega.Succeed())

			wl1Created := &kueue.Workload{}
			ginkgo.By("Waiting for wl1 to be evicted")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1Created)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(wl1Created.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Unblocking wl1 admission patch to overwrite the simulated eviction")
			admissionPatchReleased = true
			close(allowAdmissionPatch)

			ginkgo.By("Waiting for wl1 eviction to be overwritten")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), wl1Created)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(wl1Created.Status.Conditions, kueue.WorkloadEvicted)).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Unblocking the next scheduling cycle for wl2")
			schedulingReleased = true
			close(continueSchedulingAfterAdmissionPatch)

			// When the race condition occurs, the test would most likely fail here.
			// This is because the `Evicted` condition is overwritten by the previous patch
			// and is never re-added because of the unsatisfied `preemptionExpectations` entry.
			ginkgo.By("Simulating the job controller unsetting wl1's QuotaReserved after eviction")
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl1Created)

			ginkgo.By("Verifying wl2 eventually gets admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				wl2Created := &kueue.Workload{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), wl2Created)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(wl2Created)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Scheduler with AdmissionGatedBy", ginkgo.Label("admissiongatedby"), func() {
	var (
		ns           *corev1.Namespace
		flavor       *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		ns = &corev1.Namespace{
			GenerateName: "core-",
		}
		gomega.Expect(k8sClient.Create(ctx, ns)).To(gomega.Succeed())

		flavor = utiltestingapi.MakeResourceFlavor("default").Obj()
		gomega.Expect(k8sClient.Create(ctx, flavor)).To(gomega.Succeed())

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		gomega.Expect(k8sClient.Create(ctx, clusterQueue)).To(gomega.Succeed())

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		gomega.Expect(k8sClient.Create(ctx, localQueue)).To(gomega.Succeed())
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, flavor, true)
	})

	ginkgo.It("Should gate workload admission with AdmissionGatedBy annotation and admit when removed", func() {
		gateValue := "example.com/controller1"

		ginkgo.By("Creating a workload with admission gate annotation")
		wl := utiltestingapi.MakeWorkload("gated-wl", ns.Name).
			Queue(kueue.LocalQueueName(localQueue.Name)).
			Annotation(constants.AdmissionGatedByAnnotation, gateValue).
			PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "100m").Obj()).
			Obj()
		gomega.Expect(k8sClient.Create(ctx, wl)).To(gomega.Succeed())

		createdWorkload := &kueue.Workload{}

		ginkgo.By("Verifying the workload is initially gated and not admitted")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), createdWorkload)).Should(gomega.Succeed())
			g.Expect(workload.IsAdmitted(createdWorkload)).Should(gomega.BeFalse())
			g.Expect(createdWorkload.Status.Admission).Should(gomega.BeNil())
			g.Expect(createdWorkload.Annotations).Should(gomega.HaveKeyWithValue(
				constants.AdmissionGatedByAnnotation, gateValue))
			// It should not reserve quota due to the admission gate
			g.Expect(createdWorkload.Status.Conditions).To(gomega.ContainElement(
				gomega.BeComparableTo(metav1.Condition{
					Type:    kueue.WorkloadQuotaReserved,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadAdmissionGated,
					Message: fmt.Sprintf("Admission is gated by: %s", gateValue),
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Removing the AdmissionGatedBy annotation from the workload")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), createdWorkload)).Should(gomega.Succeed())
			delete(createdWorkload.Annotations, constants.AdmissionGatedByAnnotation)
			g.Expect(k8sClient.Update(ctx, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Verifying the workload is admitted after ungating")
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
	})
})
