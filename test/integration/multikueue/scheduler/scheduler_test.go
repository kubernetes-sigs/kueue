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
	"context"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	apiconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var defaultEnabledIntegrations = sets.New(
	"batch/job", "kubeflow.org/mpijob", "ray.io/rayjob", "ray.io/raycluster",
	"jobset.x-k8s.io/jobset", "kubeflow.org/paddlejob",
	"kubeflow.org/pytorchjob", "kubeflow.org/tfjob", "kubeflow.org/xgboostjob", "kubeflow.org/jaxjob",
	"pod", "workload.codeflare.dev/appwrapper", "trainer.kubeflow.org/trainjob",
)

var _ = ginkgo.Describe("MultiKueue with scheduler", ginkgo.Label("area:multikueue", "feature:multikueue"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	var (
		managerNs *corev1.Namespace
		worker1Ns *corev1.Namespace
		worker2Ns *corev1.Namespace

		managerMultiKueueSecret1 *corev1.Secret
		managerMultiKueueSecret2 *corev1.Secret
		workerCluster1           *kueue.MultiKueueCluster
		workerCluster2           *kueue.MultiKueueCluster
		managerMultiKueueConfig  *kueue.MultiKueueConfig
		multiKueueAC             *kueue.AdmissionCheck

		managerHighWPC *kueue.WorkloadPriorityClass
		managerLowWPC  *kueue.WorkloadPriorityClass
		managerFlavor  *kueue.ResourceFlavor
		managerCq      *kueue.ClusterQueue
		managerLq      *kueue.LocalQueue

		worker1Flavor *kueue.ResourceFlavor
		worker1Cq     *kueue.ClusterQueue
		worker1Lq     *kueue.LocalQueue

		worker2Flavor *kueue.ResourceFlavor
		worker2Cq     *kueue.ClusterQueue
		worker2Lq     *kueue.LocalQueue
	)

	ginkgo.BeforeAll(func() {
		setupClusters()
		managerTestCluster.fwk.StartManagerForSpec(managerTestCluster.ctx, managerTestCluster.cfg, func(ctx context.Context, mgr manager.Manager) {
			managerAndMultiKueueSetup(ctx, mgr, 2*time.Second, defaultEnabledIntegrations, config.MultiKueueDispatcherModeAllAtOnce)
		})
	})

	ginkgo.BeforeEach(func() {
		managerNs = behavioral.CreateNamespaceFromPrefixWithLog(managerTestCluster.ctx, managerTestCluster.client, "multikueue-")
		worker1Ns = behavioral.CreateNamespaceWithLog(worker1TestCluster.ctx, worker1TestCluster.client, managerNs.Name)
		worker2Ns = behavioral.CreateNamespaceWithLog(worker2TestCluster.ctx, worker2TestCluster.client, managerNs.Name)

		w1Kubeconfig, err := worker1TestCluster.kubeConfigBytes()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		w2Kubeconfig, err := worker2TestCluster.kubeConfigBytes()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		managerMultiKueueSecret1 = &corev1.Secret{
			Name:      "multikueue1",
			Namespace: managersConfigNamespace.Name,
			Data: map[string][]byte{
				kueue.MultiKueueConfigSecretKey: w1Kubeconfig,
			},
		}
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, managerMultiKueueSecret1)

		managerMultiKueueSecret2 = &corev1.Secret{
			Name:      "multikueue2",
			Namespace: managersConfigNamespace.Name,
			Data: map[string][]byte{
				kueue.MultiKueueConfigSecretKey: w2Kubeconfig,
			},
		}
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, managerMultiKueueSecret2)

		workerCluster1 = utiltestingapi.MakeMultiKueueCluster("worker1").KubeConfig(kueue.SecretLocationType, managerMultiKueueSecret1.Name).Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, workerCluster1)

		workerCluster2 = utiltestingapi.MakeMultiKueueCluster("worker2").KubeConfig(kueue.SecretLocationType, managerMultiKueueSecret2.Name).Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, workerCluster2)

		managerMultiKueueConfig = utiltestingapi.MakeMultiKueueConfig("multikueueconfig").Clusters(workerCluster1.Name, workerCluster2.Name).Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, managerMultiKueueConfig)

		multiKueueAC = utiltestingapi.MakeAdmissionCheck("ac1").
			ControllerName(kueue.MultiKueueControllerName).
			Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", managerMultiKueueConfig.Name).
			Obj()
		behavioral.CreateAdmissionChecksAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, multiKueueAC)

		managerHighWPC = utiltestingapi.MakeWorkloadPriorityClass("high-workload").PriorityValue(300).Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, managerHighWPC)

		managerLowWPC = utiltestingapi.MakeWorkloadPriorityClass("low-workload").PriorityValue(100).Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, managerLowWPC)

		managerFlavor = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, managerFlavor)

		managerCq = utiltestingapi.MakeClusterQueue("q1").
			AdmissionChecks(kueue.AdmissionCheckReference(multiKueueAC.Name)).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(managerFlavor.Name).
					Resource(corev1.ResourceCPU, "2").
					Resource(corev1.ResourceMemory, "2G").
					Resource(corev1.ResourceEphemeralStorage, "100G").
					Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, managerCq)

		managerLq = utiltestingapi.MakeLocalQueue("lq", managerNs.Name).ClusterQueue(managerCq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, managerLq)

		worker1Flavor = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(worker1TestCluster.ctx, worker1TestCluster.client, worker1Flavor)

		worker1Cq = utiltestingapi.MakeClusterQueue("cq1").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(worker1Flavor.Name).
					Resource(corev1.ResourceCPU, "2").
					Resource(corev1.ResourceMemory, "1G").
					Resource(corev1.ResourceEphemeralStorage, "15G").
					Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(worker1TestCluster.ctx, worker1TestCluster.client, worker1Cq)

		worker1Lq = utiltestingapi.MakeLocalQueue("lq", worker1Ns.Name).ClusterQueue(worker1Cq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(worker1TestCluster.ctx, worker1TestCluster.client, worker1Lq)

		worker2Flavor = utiltestingapi.MakeResourceFlavor("fl").Obj()
		behavioral.MustCreate(worker2TestCluster.ctx, worker2TestCluster.client, worker2Flavor)

		worker2Cq = utiltestingapi.MakeClusterQueue("cq").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas(worker2Flavor.Name).
					Resource(corev1.ResourceCPU, "1").
					Resource(corev1.ResourceMemory, "2G").
					Resource(corev1.ResourceEphemeralStorage, "5G").
					Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(worker2TestCluster.ctx, worker2TestCluster.client, worker2Cq)

		worker2Lq = utiltestingapi.MakeLocalQueue("lq", worker2Ns.Name).ClusterQueue(worker2Cq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(worker2TestCluster.ctx, worker2TestCluster.client, worker2Lq)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(managerTestCluster.ctx, managerTestCluster.client, managerNs)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(worker1TestCluster.ctx, worker1TestCluster.client, worker1Ns)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(worker2TestCluster.ctx, worker2TestCluster.client, worker2Ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerCq, true)
		behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, worker1Cq, true)
		behavioral.ExpectObjectToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, worker2Cq, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerFlavor, true)
		behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, worker1Flavor, true)
		behavioral.ExpectObjectToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, worker2Flavor, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerLowWPC, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerHighWPC, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, multiKueueAC, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerMultiKueueConfig, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, workerCluster1, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, workerCluster2, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerMultiKueueSecret1, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerMultiKueueSecret2, true)
	})

	ginkgo.It("should preempt a running low-priority workload when a high-priority workload is admitted (same worker)", func() {
		lowJob := testingjob.MakeJob("low-job", managerNs.Name).
			WorkloadPriorityClass(managerLowWPC.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			RequestAndLimit(corev1.ResourceCPU, "2").
			RequestAndLimit(corev1.ResourceMemory, "1G").
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, lowJob)

		lowWlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(lowJob.Name, lowJob.UID), Namespace: managerNs.Name}

		managerLowWl := &kueue.Workload{}
		workerLowWorkload := &kueue.Workload{}

		ginkgo.By("Checking that the low-priority workload is created and admitted in the manager cluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, lowWlKey, managerLowWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(managerLowWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the low-priority workload is created in worker1 and not in worker2, and that its spec matches the manager workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, lowWlKey, workerLowWorkload)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(workerLowWorkload)).To(gomega.BeTrue())
				behavioral.ExpectRemoteWorkloadSpec(g, workerLowWorkload, managerLowWl)
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, lowWlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Updating the worker job status to active=1", func() {
			createdJob := batchv1.Job{}
			startTime := metav1.NewTime(time.Now().Truncate(time.Second))
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				createdJob.Status.StartTime = &startTime
				createdJob.Status.Active = 1
				createdJob.Status.Ready = new(int32(1))
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, &createdJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Status.StartTime).To(gomega.Equal(&startTime))
				g.Expect(createdJob.Status.Active).To(gomega.Equal(int32(1)))
				g.Expect(ptr.Deref(createdJob.Status.Ready, 0)).To(gomega.Equal(int32(1)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		highJob := testingjob.MakeJob("high-job", managerNs.Name).
			WorkloadPriorityClass(managerHighWPC.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			RequestAndLimit(corev1.ResourceCPU, "2").
			RequestAndLimit(corev1.ResourceMemory, "1G").
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, highJob)

		ginkgo.By("Checking that the manager job is suspended", func() {
			createdJob := batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).To(gomega.Equal(new(true)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the worker job is suspended", func() {
			createdJob := batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).To(gomega.Equal(new(true)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Updating the worker job status to active=0", func() {
			createdJob := batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				createdJob.Status.Active = 0
				createdJob.Status.Ready = new(int32(0))
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, &createdJob)).To(gomega.Succeed())
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Status.Active).To(gomega.Equal(int32(0)))
				g.Expect(ptr.Deref(createdJob.Status.Ready, 0)).To(gomega.Equal(int32(0)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the low-priority workload has condition QuotaReserved=false in the manager clusters", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, lowWlKey, managerLowWl)).To(gomega.Succeed())
				g.Expect(managerLowWl.Status.Conditions).To(utiltesting.HaveConditionStatusFalse(kueue.WorkloadQuotaReserved))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		highWlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(highJob.Name, highJob.UID), Namespace: managerNs.Name}

		managerHighWl := &kueue.Workload{}
		workerHighWorkload := &kueue.Workload{}

		ginkgo.By("Checking that the high-priority workload is created and admitted in the manager clusters", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, highWlKey, managerHighWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(managerHighWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the high-priority workload is created in worker1 and not in worker2, and that its spec matches the manager workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, highWlKey, workerHighWorkload)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(workerHighWorkload)).To(gomega.BeTrue())
				behavioral.ExpectRemoteWorkloadSpec(g, workerHighWorkload, managerHighWl)
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, highWlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the low-priority workload is preempted in the manager cluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, lowWlKey, managerLowWl)).To(gomega.Succeed())
				g.Expect(workload.IsEvicted(managerLowWl)).To(gomega.BeTrue())
				g.Expect(managerLowWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPreempted))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the low-priority workload is deleted from the worker clusters", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, lowWlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, lowWlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should evict whole a partially preemptable Job while its ClusterQueue waits for a worker", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PartialPreemption, true)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlices, true)

		// The victim fits the manager ClusterQueue but no worker ClusterQueue: 2 Pods at 20G ephemeral
		// storage each is 40G, against 15G on worker1 and 5G on worker2. MultiKueue therefore never
		// reserves quota on a worker, which holds the manager in exactly the state the guard protects:
		// quota reserved here, AdmissionCheck still Pending, no status.clusterName, and no origin label.
		victimJob := testingjob.MakeJob("victim-job", managerNs.Name).
			WorkloadPriorityClass(managerLowWPC.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			Parallelism(2).
			Completions(2).
			Indexed(true).
			RequestAndLimit(corev1.ResourceCPU, "1").
			RequestAndLimit(corev1.ResourceMemory, "100M").
			RequestAndLimit(corev1.ResourceEphemeralStorage, "20G").
			SetAnnotation(apiconstants.ElasticJobAnnotation, "true").
			SetAnnotation(apiconstants.PartialPreemptionAnnotation, "true").
			PodAnnotation(apiconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "1").
			Obj()
		victimJob.Spec.PodFailurePolicy = &batchv1.PodFailurePolicy{
			Rules: []batchv1.PodFailurePolicyRule{{
				Action: batchv1.PodFailurePolicyActionIgnore,
				OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{{
					Type:   corev1.DisruptionTarget,
					Status: corev1.ConditionTrue,
				}},
			}},
		}
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, victimJob)

		createdVictim := &batchv1.Job{}
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(victimJob), createdVictim)).To(gomega.Succeed())
		// The victim is an elastic Job, so its Workload name carries the Job's generation rather than
		// the plain Job name. Take the key from the Workload's own owner reference once, then every
		// step below reads that same Workload inline.
		victimWlKey := types.NamespacedName{Namespace: managerNs.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			wls := &kueue.WorkloadList{}
			g.Expect(managerTestCluster.client.List(managerTestCluster.ctx, wls, client.InNamespace(managerNs.Name))).To(gomega.Succeed())
			for index := range wls.Items {
				for _, owner := range wls.Items[index].OwnerReferences {
					if owner.UID == createdVictim.UID {
						victimWlKey.Name = wls.Items[index].Name
						return
					}
				}
			}
			g.Expect(victimWlKey.Name).NotTo(gomega.BeEmpty(), "no Workload owned by the victim Job yet")
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Reserving manager quota while the MultiKueue check is still Pending and no worker is chosen", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, victimWlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(wl)).To(gomega.BeTrue(), "the manager did not reserve quota: %v", wl.Status.Conditions)
				g.Expect(wl.Status.AdmissionChecks).To(gomega.HaveLen(1))
				g.Expect(wl.Status.AdmissionChecks[0].State).To(gomega.Equal(kueue.CheckStatePending), "the manager already moved past the window: %v", wl.Status.AdmissionChecks)
				g.Expect(ptr.Deref(wl.Status.ClusterName, "")).To(gomega.BeEmpty(), "a worker reserved quota, so the window is gone")
				g.Expect(wl.Labels).NotTo(gomega.HaveKey(kueue.MultiKueueOriginLabel))
				g.Expect(wl.Spec.PodSets[0].PartialPreemption).To(gomega.Not(gomega.BeNil()), "the victim is not shrinkable, so this spec would prove nothing")
				g.Expect(ptr.Deref(wl.Spec.PodSets[0].PartialPreemption.MinRetainedCount, -1)).To(gomega.Equal(int32(1)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Holding that state through the preemption decision", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, victimWlKey, wl)).To(gomega.Succeed())
				g.Expect(ptr.Deref(wl.Status.ClusterName, "")).To(gomega.BeEmpty())
				g.Expect(wl.Status.AdmissionChecks[0].State).To(gomega.Equal(kueue.CheckStatePending))
			}, behavioral.ConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Creating a higher-priority Job that needs one CPU of the victim's quota", func() {
			preemptorJob := testingjob.MakeJob("preemptor-job", managerNs.Name).
				WorkloadPriorityClass(managerHighWPC.Name).
				Queue(kueue.LocalQueueName(managerLq.Name)).
				Parallelism(1).
				Completions(1).
				RequestAndLimit(corev1.ResourceCPU, "1").
				RequestAndLimit(corev1.ResourceMemory, "100M").
				RequestAndLimit(corev1.ResourceEphemeralStorage, "1G").
				Obj()
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, preemptorJob)
		})

		ginkgo.By("Evicting the victim whole, by preemption", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, victimWlKey, wl)).To(gomega.Succeed())
				if !workload.IsEvicted(wl) {
					retained := int32(-1)
					if wl.Status.Admission != nil && len(wl.Status.Admission.PodSetAssignments) > 0 && wl.Status.Admission.PodSetAssignments[0].PartialPreemption != nil {
						retained = ptr.Deref(wl.Status.Admission.PodSetAssignments[0].PartialPreemption.RetainedCount, -1)
					}
					g.Expect(false).To(gomega.BeTrue(), "victim not evicted, retained count %d, conditions %v", retained, wl.Status.Conditions)
					return
				}
				evicted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(evicted).To(gomega.Not(gomega.BeNil()))
				g.Expect(evicted.Reason).To(gomega.Equal(kueue.WorkloadEvictedByPreemption), "evicted for another reason: %v", evicted)
				g.Expect(wl.Status.Conditions).NotTo(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPartiallyPreempted))
				if wl.Status.Admission != nil {
					for _, assignment := range wl.Status.Admission.PodSetAssignments {
						g.Expect(assignment.PartialPreemption).To(gomega.BeNil(), "a retained count was asked for pod set %s", assignment.Name)
					}
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should evict whole a partially preemptable Job that already runs on a worker", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PartialPreemption, true)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlices, true)

		// The victim fits worker1 and not worker2: 2 Pods at 5G ephemeral storage each is 10G, against
		// 15G on worker1 and 5G on worker2, and 2 CPUs against worker1's 2 and worker2's 1. MultiKueue
		// therefore admits it on worker1 and its Pods run there, so the manager's copy carries
		// status.clusterName. A partial release on the worker cannot be observed from the manager, so
		// the whole victim has to go even though it is shrinkable on paper.
		victimJob := testingjob.MakeJob("victim-job", managerNs.Name).
			WorkloadPriorityClass(managerLowWPC.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			Parallelism(2).
			Completions(2).
			Indexed(true).
			RequestAndLimit(corev1.ResourceCPU, "1").
			RequestAndLimit(corev1.ResourceMemory, "100M").
			RequestAndLimit(corev1.ResourceEphemeralStorage, "5G").
			SetAnnotation(apiconstants.ElasticJobAnnotation, "true").
			SetAnnotation(apiconstants.PartialPreemptionAnnotation, "true").
			PodAnnotation(apiconstants.PodSetPartialPreemptionMinRetainedCountAnnotation, "1").
			Obj()
		victimJob.Spec.PodFailurePolicy = &batchv1.PodFailurePolicy{
			Rules: []batchv1.PodFailurePolicyRule{{
				Action: batchv1.PodFailurePolicyActionIgnore,
				OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{{
					Type:   corev1.DisruptionTarget,
					Status: corev1.ConditionTrue,
				}},
			}},
		}
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, victimJob)

		createdVictim := &batchv1.Job{}
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(victimJob), createdVictim)).To(gomega.Succeed())
		// The victim is an elastic Job, so its Workload name carries the Job's generation. Take the key
		// from the Workload's own owner reference once, then every step below reads that same Workload.
		victimWlKey := types.NamespacedName{Namespace: managerNs.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			wls := &kueue.WorkloadList{}
			g.Expect(managerTestCluster.client.List(managerTestCluster.ctx, wls, client.InNamespace(managerNs.Name))).To(gomega.Succeed())
			for index := range wls.Items {
				for _, owner := range wls.Items[index].OwnerReferences {
					if owner.UID == createdVictim.UID {
						victimWlKey.Name = wls.Items[index].Name
						return
					}
				}
			}
			g.Expect(victimWlKey.Name).NotTo(gomega.BeEmpty(), "no Workload owned by the victim Job yet")
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admitting the victim on worker1", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, victimWlKey, wl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(wl)).To(gomega.BeTrue(), "the victim is not admitted: %v", wl.Status.Conditions)
				g.Expect(ptr.Deref(wl.Status.ClusterName, "")).To(gomega.Equal(workerCluster1.Name), "the victim is not dispatched: %v", wl.Status.AdmissionChecks)
				g.Expect(wl.Spec.PodSets[0].PartialPreemption).To(gomega.Not(gomega.BeNil()), "the victim is not shrinkable, so this spec would prove nothing")
				g.Expect(ptr.Deref(wl.Spec.PodSets[0].PartialPreemption.MinRetainedCount, -1)).To(gomega.Equal(int32(1)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Running the victim's Pods on worker1", func() {
			workerVictim := &batchv1.Job{}
			startTime := metav1.NewTime(time.Now().Truncate(time.Second))
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(victimJob), workerVictim)).To(gomega.Succeed())
				workerVictim.Status.StartTime = &startTime
				workerVictim.Status.Active = 2
				workerVictim.Status.Ready = new(int32(2))
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, workerVictim)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(victimJob), createdVictim)).To(gomega.Succeed())
				g.Expect(createdVictim.Status.Active).To(gomega.Equal(int32(2)))
				g.Expect(ptr.Deref(createdVictim.Status.Ready, 0)).To(gomega.Equal(int32(2)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Creating a higher-priority Job that needs one CPU of the victim's quota", func() {
			preemptorJob := testingjob.MakeJob("preemptor-job", managerNs.Name).
				WorkloadPriorityClass(managerHighWPC.Name).
				Queue(kueue.LocalQueueName(managerLq.Name)).
				Parallelism(1).
				Completions(1).
				RequestAndLimit(corev1.ResourceCPU, "1").
				RequestAndLimit(corev1.ResourceMemory, "100M").
				RequestAndLimit(corev1.ResourceEphemeralStorage, "1G").
				Obj()
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, preemptorJob)
		})

		ginkgo.By("Evicting the victim whole, by preemption", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				wl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, victimWlKey, wl)).To(gomega.Succeed())
				if !workload.IsEvicted(wl) {
					retained := int32(-1)
					if wl.Status.Admission != nil && len(wl.Status.Admission.PodSetAssignments) > 0 && wl.Status.Admission.PodSetAssignments[0].PartialPreemption != nil {
						retained = ptr.Deref(wl.Status.Admission.PodSetAssignments[0].PartialPreemption.RetainedCount, -1)
					}
					g.Expect(false).To(gomega.BeTrue(), "victim not evicted, retained count %d, conditions %v", retained, wl.Status.Conditions)
					return
				}
				evicted := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
				g.Expect(evicted).To(gomega.Not(gomega.BeNil()))
				g.Expect(evicted.Reason).To(gomega.Equal(kueue.WorkloadEvictedByPreemption), "evicted for another reason: %v", evicted)
				g.Expect(wl.Status.Conditions).NotTo(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPartiallyPreempted))
				if wl.Status.Admission != nil {
					for _, assignment := range wl.Status.Admission.PodSetAssignments {
						g.Expect(assignment.PartialPreemption).To(gomega.BeNil(), "a retained count was asked for pod set %s", assignment.Name)
					}
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should preempt a running low-priority workload when a high-priority workload is admitted (other workers)", func() {
		lowJob := testingjob.MakeJob("low-job", managerNs.Name).
			WorkloadPriorityClass(managerLowWPC.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			RequestAndLimit(corev1.ResourceCPU, "2").
			RequestAndLimit(corev1.ResourceMemory, "1G").
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, lowJob)

		lowWlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(lowJob.Name, lowJob.UID), Namespace: managerNs.Name}

		managerLowWl := &kueue.Workload{}
		workerLowWorkload := &kueue.Workload{}

		ginkgo.By("Checking that the low-priority workload is created and admitted in the manager cluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, lowWlKey, managerLowWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(managerLowWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the low-priority workload is created in worker1 and not in worker2, and that its spec matches the manager workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, lowWlKey, workerLowWorkload)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(workerLowWorkload)).To(gomega.BeTrue())
				behavioral.ExpectRemoteWorkloadSpec(g, workerLowWorkload, managerLowWl)
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, lowWlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Updating the worker job status to active=1", func() {
			createdJob := batchv1.Job{}
			startTime := metav1.NewTime(time.Now().Truncate(time.Second))
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				createdJob.Status.StartTime = &startTime
				createdJob.Status.Active = 1
				createdJob.Status.Ready = new(int32(1))
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, &createdJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Status.StartTime).To(gomega.Equal(&startTime))
				g.Expect(createdJob.Status.Active).To(gomega.Equal(int32(1)))
				g.Expect(ptr.Deref(createdJob.Status.Ready, 0)).To(gomega.Equal(int32(1)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		highJob := testingjob.MakeJob("high-job", managerNs.Name).
			WorkloadPriorityClass(managerHighWPC.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			RequestAndLimit(corev1.ResourceCPU, "1").
			RequestAndLimit(corev1.ResourceMemory, "2G").
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, highJob)

		ginkgo.By("Checking that the manager job is suspended", func() {
			createdJob := batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).To(gomega.Equal(new(true)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the worker job is suspended", func() {
			createdJob := batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Spec.Suspend).To(gomega.Equal(new(true)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Updating the worker job status to active=0", func() {
			createdJob := batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				createdJob.Status.Active = 0
				createdJob.Status.Ready = new(int32(0))
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, &createdJob)).To(gomega.Succeed())
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(lowJob), &createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Status.Active).To(gomega.Equal(int32(0)))
				g.Expect(ptr.Deref(createdJob.Status.Ready, 0)).To(gomega.Equal(int32(0)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the low-priority workload has condition QuotaReserved=false in the manager clusters", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, lowWlKey, managerLowWl)).To(gomega.Succeed())
				g.Expect(managerLowWl.Status.Conditions).To(utiltesting.HaveConditionStatusFalse(kueue.WorkloadQuotaReserved))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		highWlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(highJob.Name, highJob.UID), Namespace: managerNs.Name}

		managerHighWl := &kueue.Workload{}
		workerHighWorkload := &kueue.Workload{}

		ginkgo.By("Checking that the high-priority workload is created and admitted in the manager clusters", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, highWlKey, managerHighWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(managerHighWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the high-priority workload is created in worker2 and not in worker1, and that its spec matches the manager workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, highWlKey, workerHighWorkload)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(workerHighWorkload)).To(gomega.BeTrue())
				behavioral.ExpectRemoteWorkloadSpec(g, workerHighWorkload, managerHighWl)
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, highWlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the low-priority workload is preempted in the manager cluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, lowWlKey, managerLowWl)).To(gomega.Succeed())
				g.Expect(workload.IsEvicted(managerLowWl)).To(gomega.BeTrue())
				g.Expect(managerLowWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadPreempted))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the low-priority workload is deleted from the worker clusters", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, lowWlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, lowWlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("should update the workload’s priority class on the worker if it changes on the manager", func() {
		job := testingjob.MakeJob("job", managerNs.Name).
			WorkloadPriorityClass(managerHighWPC.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			RequestAndLimit(corev1.ResourceCPU, "2").
			RequestAndLimit(corev1.ResourceMemory, "1G").
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, job)

		wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: managerNs.Name}

		managerWl := &kueue.Workload{}
		workerWl := &kueue.Workload{}

		ginkgo.By("Checking that the workload is created and admitted in the manager cluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlKey, managerWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(managerWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the workload is created in worker1 and not in worker2, and that its spec matches the manager workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlKey, workerWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(workerWl)).To(gomega.BeTrue())
				behavioral.ExpectRemoteWorkloadSpec(g, workerWl, managerWl)
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, wlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Setting a low priority class on the job", func() {
			createdJob := &batchv1.Job{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(job), createdJob)).To(gomega.Succeed())
				createdJob.Labels[constants.WorkloadPriorityClassLabel] = managerLowWPC.Name
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, createdJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the workload priority class updated in the worker", func() {
			behavioral.ExpectWorkloadsWithWorkloadPriority(worker1TestCluster.ctx, worker1TestCluster.client, managerLowWPC.Name, managerLowWPC.Value, wlKey)
		})
	})

	ginkgo.It("should update the workload’s priority boost on the worker in place if it changes on the manager", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.PriorityBoost, true)

		job := testingjob.MakeJob("job", managerNs.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			RequestAndLimit(corev1.ResourceCPU, "2").
			RequestAndLimit(corev1.ResourceMemory, "1G").
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, job)

		wlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: managerNs.Name}

		managerWl := &kueue.Workload{}
		workerWl := &kueue.Workload{}

		ginkgo.By("Checking that the workload is created and admitted in the manager cluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlKey, managerWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(managerWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the workload is created and admitted in worker1", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlKey, workerWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(workerWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
		workerWlUID := workerWl.UID

		ginkgo.By("Setting a priority boost on the manager workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlKey, managerWl)).To(gomega.Succeed())
				managerWl.Spec.PriorityBoost = new(int32(-100))
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, managerWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the priority boost is updated on the same worker workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlKey, workerWl)).To(gomega.Succeed())
				g.Expect(workerWl.Spec.PriorityBoost).To(gomega.HaveValue(gomega.Equal(int32(-100))))
				g.Expect(workerWl.UID).To(gomega.Equal(workerWlUID))
				g.Expect(workload.IsAdmitted(workerWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlKey, workerWl)).To(gomega.Succeed())
				g.Expect(workerWl.Spec.PriorityBoost).To(gomega.HaveValue(gomega.Equal(int32(-100))))
				g.Expect(workerWl.UID).To(gomega.Equal(workerWlUID))
				g.Expect(workload.IsAdmitted(workerWl)).To(gomega.BeTrue())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("Setting a different priority boost on the worker workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlKey, workerWl)).To(gomega.Succeed())
				workerWl.Spec.PriorityBoost = new(int32(50))
				g.Expect(worker1TestCluster.client.Update(worker1TestCluster.ctx, workerWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Checking that the priority boost of the manager workload is restored on the same worker workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlKey, workerWl)).To(gomega.Succeed())
				g.Expect(workerWl.Spec.PriorityBoost).To(gomega.HaveValue(gomega.Equal(int32(-100))))
				g.Expect(workerWl.UID).To(gomega.Equal(workerWlUID))
				g.Expect(workload.IsAdmitted(workerWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlKey, workerWl)).To(gomega.Succeed())
				g.Expect(workerWl.Spec.PriorityBoost).To(gomega.HaveValue(gomega.Equal(int32(-100))))
				g.Expect(workerWl.UID).To(gomega.Equal(workerWlUID))
				g.Expect(workload.IsAdmitted(workerWl)).To(gomega.BeTrue())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("MultiKueueOrchestratedPreemption is enabled", func() {
		ginkgo.It("Should treat manager-level and worker-level preemption gates independently", func() {
			job := testingjob.MakeJob("job-with-gates", managerNs.Name).
				Queue(kueue.LocalQueueName(managerLq.Name)).
				RequestAndLimit(corev1.ResourceCPU, "0.1").
				RequestAndLimit(corev1.ResourceMemory, "0.1G").
				TerminationGracePeriod(1).
				Obj()

			ginkgo.By("Creating the job", func() {
				behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, job)
			})

			wlLookupKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: managerNs.Name}

			managerWl := &kueue.Workload{}
			ginkgo.By("Waiting for the workload to be created", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			dummyGateName := "dummy-gate"
			ginkgo.By("Adding a dummy preemption gate to the workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
					managerWl.Spec.PreemptionGates = []kueue.PreemptionGate{{Name: dummyGateName}}
					g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, managerWl)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			workerWl := &kueue.Workload{}
			ginkgo.By("Checking that the workload gets admitted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
					selectedWorker := behavioral.GetClientForSelectedWorkerCluster(
						g,
						managerWl,
						behavioral.DefaultClusterInfosForTests(
							worker1TestCluster.ctx,
							worker1TestCluster.client,
							worker2TestCluster.ctx,
							worker2TestCluster.client,
						)...,
					)

					// When the gates are not treated independently, a mismatch between the gates will cause
					// the workload to never get admitted and be continuously recreated.
					// See: https://github.com/kubernetes-sigs/kueue/issues/12543
					g.Expect(selectedWorker.Client.Get(selectedWorker.Ctx, wlLookupKey, workerWl)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(workerWl)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the remote workload does not contain the manager workload's dummy gate", func() {
				gomega.Expect(workerWl.Spec.PreemptionGates).To(gomega.Not(gomega.ContainElement(kueue.PreemptionGate{Name: dummyGateName})))
			})
		})

		ginkgo.It("should not trigger concurrent preemptions", func() {
			// Fits only in worker1
			lowJob1 := testingjob.MakeJob("low-job1", managerNs.Name).
				WorkloadPriorityClass(managerLowWPC.Name).
				Queue(kueue.LocalQueueName(managerLq.Name)).
				RequestAndLimit(corev1.ResourceCPU, "0.1").
				RequestAndLimit(corev1.ResourceMemory, "0.1G").
				RequestAndLimit(corev1.ResourceEphemeralStorage, "15G").
				Obj()
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, lowJob1)

			lowWlKey1 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(lowJob1.Name, lowJob1.UID), Namespace: managerNs.Name}
			managerLowWl1 := &kueue.Workload{}
			workerLowWl1 := &kueue.Workload{}

			ginkgo.By("Checking that the first low-priority workload is created and admitted in the manager cluster", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, lowWlKey1, managerLowWl1)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(managerLowWl1)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the first low-priority workload is created in worker1 and not in worker2", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, lowWlKey1, workerLowWl1)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(workerLowWl1)).To(gomega.BeTrue())

					g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, lowWlKey1, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			// Fits only in worker2
			lowJob2 := testingjob.MakeJob("low-job2", managerNs.Name).
				WorkloadPriorityClass(managerLowWPC.Name).
				Queue(kueue.LocalQueueName(managerLq.Name)).
				RequestAndLimit(corev1.ResourceCPU, "0.1").
				RequestAndLimit(corev1.ResourceMemory, "1.5G").
				RequestAndLimit(corev1.ResourceEphemeralStorage, "5G").
				Obj()
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, lowJob2)

			lowWlKey2 := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(lowJob2.Name, lowJob2.UID), Namespace: managerNs.Name}
			managerLowWl2 := &kueue.Workload{}
			workerLowWl2 := &kueue.Workload{}

			ginkgo.By("Checking that the second low-priority workload is created and admitted in the manager cluster", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, lowWlKey2, managerLowWl2)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(managerLowWl2)).To(gomega.BeTrue())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the second low-priority workload is created in worker2 and not in worker1", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, lowWlKey2, workerLowWl2)).To(gomega.Succeed())
					g.Expect(workload.IsAdmitted(workerLowWl1)).To(gomega.BeTrue())

					g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, lowWlKey2, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
			// Can fit in both workers after preemptions
			highJob := testingjob.MakeJob("high-job", managerNs.Name).
				WorkloadPriorityClass(managerHighWPC.Name).
				Queue(kueue.LocalQueueName(managerLq.Name)).
				RequestAndLimit(corev1.ResourceCPU, "0.1").
				RequestAndLimit(corev1.ResourceMemory, "0.1G").
				RequestAndLimit(corev1.ResourceEphemeralStorage, "5G").
				Obj()
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, highJob)

			highWlKey := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(highJob.Name, highJob.UID), Namespace: managerNs.Name}

			managerHighWl := &kueue.Workload{}

			ginkgo.By("Checking that the high-priority workload is created in the manager cluster", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, highWlKey, managerHighWl)).To(gomega.Succeed())
					g.Expect(managerHighWl.Spec.QueueName).To(gomega.BeEquivalentTo(managerLq.Name))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			var evictedWlKey types.NamespacedName
			var unaffectedWlKey types.NamespacedName
			var unaffectedWorkerCluster cluster

			ginkgo.By("Checking that the high-priority workload is admitted in one of the workers", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					worker1HighWorkload := &kueue.Workload{}
					worker2HighWorkload := &kueue.Workload{}

					worker1Error := worker1TestCluster.client.Get(worker1TestCluster.ctx, highWlKey, worker1HighWorkload)
					worker2Error := worker2TestCluster.client.Get(worker2TestCluster.ctx, highWlKey, worker2HighWorkload)

					g.Expect(worker1Error == nil).NotTo(gomega.Equal(worker2Error == nil))

					if worker1Error == nil {
						g.Expect(worker1HighWorkload.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
						evictedWlKey = lowWlKey1
						unaffectedWlKey = lowWlKey2
						unaffectedWorkerCluster = worker2TestCluster
					} else {
						g.Expect(worker2HighWorkload.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
						evictedWlKey = lowWlKey2
						unaffectedWlKey = lowWlKey1
						unaffectedWorkerCluster = worker1TestCluster
					}
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking that the non-evicted workload remains Admitted", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					unaffectedWl := &kueue.Workload{}

					g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, unaffectedWlKey, unaffectedWl)).To(gomega.Succeed())
					g.Expect(unaffectedWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
					g.Expect(workload.IsEvicted(unaffectedWl)).To(gomega.BeFalse())

					g.Expect(unaffectedWorkerCluster.client.Get(unaffectedWorkerCluster.ctx, unaffectedWlKey, unaffectedWl)).To(gomega.Succeed())
					g.Expect(unaffectedWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
					g.Expect(workload.IsEvicted(unaffectedWl)).To(gomega.BeFalse())
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})

			ginkgo.By("Checking the evicted workload was requeued successfully", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					evictedWl := &kueue.Workload{}

					// Evicted workload was requeued on the manager
					g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, evictedWlKey, evictedWl)).To(gomega.Succeed())
					g.Expect(evictedWl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))
					g.Expect(evictedWl.Status.Conditions).To(utiltesting.HaveConditionStatusFalse(kueue.WorkloadAdmitted))

					// Evicted workload is requeued and pending on worker 1
					g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, evictedWlKey, evictedWl)).To(gomega.Succeed())
					g.Expect(evictedWl.Status.Conditions).To(utiltesting.HaveConditionStatusFalse(kueue.WorkloadQuotaReserved))

					// Evicted workload is requeued and pending on worker 2
					g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, evictedWlKey, evictedWl)).To(gomega.Succeed())
					g.Expect(evictedWl.Status.Conditions).To(utiltesting.HaveConditionStatusFalse(kueue.WorkloadQuotaReserved))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})
})
