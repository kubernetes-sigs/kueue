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

package multikueue

import (
	"context"
	"time"

	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/provisioning"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("MultiKueue with ProvisioningRequest", ginkgo.Label("area:multikueue", "feature:multikueue"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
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

		managerRf *kueue.ResourceFlavor
		managerCq *kueue.ClusterQueue
		managerLq *kueue.LocalQueue

		worker1ProvReqConfig *kueue.ProvisioningRequestConfig
		worker1ProvReqAC     *kueue.AdmissionCheck
		worker1Rf            *kueue.ResourceFlavor
		worker1Cq            *kueue.ClusterQueue
		worker1Lq            *kueue.LocalQueue

		worker2ProvReqConfig *kueue.ProvisioningRequestConfig
		worker2ProvReqAC     *kueue.AdmissionCheck
		worker2Rf            *kueue.ResourceFlavor
		worker2Cq            *kueue.ClusterQueue
		worker2Lq            *kueue.LocalQueue

		workerRetryLimit *int32
	)

	ginkgo.BeforeAll(func() {
		managerTestCluster.fwk.StartManagerForSpec(managerTestCluster.ctx, managerTestCluster.cfg, func(ctx context.Context, mgr manager.Manager) {
			managerAndMultiKueueSetup(ctx, mgr, 2*time.Second, sets.New("batch/job"), config.MultiKueueDispatcherModeAllAtOnce)
		})
	})

	ginkgo.JustBeforeEach(func() {
		managerNs = behavioral.CreateNamespaceFromPrefixWithLog(managerTestCluster.ctx, managerTestCluster.client, "mk-prov-")
		worker1Ns = behavioral.CreateNamespaceWithLog(worker1TestCluster.ctx, worker1TestCluster.client, managerNs.Name)
		worker2Ns = behavioral.CreateNamespaceWithLog(worker2TestCluster.ctx, worker2TestCluster.client, managerNs.Name)

		w1Kubeconfig, err := worker1TestCluster.kubeConfigBytes()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		w2Kubeconfig, err := worker2TestCluster.kubeConfigBytes()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		// Setup MultiKueue resources
		managerMultiKueueSecret1 = utiltesting.MakeSecret("multikueue-prov-secret1", managersConfigNamespace.Name).Data(kueue.MultiKueueConfigSecretKey, w1Kubeconfig).Obj()
		gomega.Expect(managerTestCluster.client.Create(managerTestCluster.ctx, managerMultiKueueSecret1)).To(gomega.Succeed())
		managerMultiKueueSecret2 = utiltesting.MakeSecret("multikueue-prov-secret2", managersConfigNamespace.Name).Data(kueue.MultiKueueConfigSecretKey, w2Kubeconfig).Obj()
		gomega.Expect(managerTestCluster.client.Create(managerTestCluster.ctx, managerMultiKueueSecret2)).To(gomega.Succeed())

		workerCluster1 = utiltestingapi.MakeMultiKueueCluster("worker1-prov").KubeConfig(kueue.SecretLocationType, managerMultiKueueSecret1.Name).Obj()
		gomega.Expect(managerTestCluster.client.Create(managerTestCluster.ctx, workerCluster1)).To(gomega.Succeed())
		workerCluster2 = utiltestingapi.MakeMultiKueueCluster("worker2-prov").KubeConfig(kueue.SecretLocationType, managerMultiKueueSecret2.Name).Obj()
		gomega.Expect(managerTestCluster.client.Create(managerTestCluster.ctx, workerCluster2)).To(gomega.Succeed())

		managerMultiKueueConfig = utiltestingapi.MakeMultiKueueConfig("mk-prov-config").Clusters(workerCluster1.Name, workerCluster2.Name).Obj()
		gomega.Expect(managerTestCluster.client.Create(managerTestCluster.ctx, managerMultiKueueConfig)).Should(gomega.Succeed())

		multiKueueAC = utiltestingapi.MakeAdmissionCheck("mk-ac").
			ControllerName(kueue.MultiKueueControllerName).
			Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", managerMultiKueueConfig.Name).
			Obj()
		behavioral.CreateAdmissionChecksAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, multiKueueAC)

		managerRf = utiltestingapi.MakeResourceFlavor("manager-rf").NodeLabel("instance-type", "manager-node").Obj()
		gomega.Expect(managerTestCluster.client.Create(managerTestCluster.ctx, managerRf)).To(gomega.Succeed())

		managerCq = utiltestingapi.MakeClusterQueue("cq-mk-prov").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(managerRf.Name).
				Resource(corev1.ResourceCPU, "5").
				Obj()).
			AdmissionChecks(kueue.AdmissionCheckReference(multiKueueAC.Name)).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, managerCq)

		managerLq = utiltestingapi.MakeLocalQueue(managerCq.Name, managerNs.Name).ClusterQueue(managerCq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, managerLq)

		// Worker 1 setup
		worker1ProvReqConfigBuilder := utiltestingapi.MakeProvisioningRequestConfig("prov-config").
			ProvisioningClass("test-provisioning-class").
			BaseBackoff(1)
		if workerRetryLimit != nil {
			worker1ProvReqConfigBuilder.RetryLimit(*workerRetryLimit)
		}
		worker1ProvReqConfig = worker1ProvReqConfigBuilder.Obj()
		gomega.Expect(worker1TestCluster.client.Create(worker1TestCluster.ctx, worker1ProvReqConfig)).Should(gomega.Succeed())

		worker1ProvReqAC = utiltestingapi.MakeAdmissionCheck("prov-ac").
			ControllerName(kueue.ProvisioningRequestControllerName).
			Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", worker1ProvReqConfig.Name).
			Obj()
		behavioral.CreateAdmissionChecksAndWaitForActive(worker1TestCluster.ctx, worker1TestCluster.client, worker1ProvReqAC)

		worker1Rf = utiltestingapi.MakeResourceFlavor("worker1-rf").NodeLabel("instance-type", "worker-node").Obj()
		gomega.Expect(worker1TestCluster.client.Create(worker1TestCluster.ctx, worker1Rf)).To(gomega.Succeed())

		worker1Cq = utiltestingapi.MakeClusterQueue("cq-mk-prov").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(worker1Rf.Name).
				Resource(corev1.ResourceCPU, "5").
				Obj()).
			AdmissionChecks(kueue.AdmissionCheckReference(worker1ProvReqAC.Name)).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(worker1TestCluster.ctx, worker1TestCluster.client, worker1Cq)

		worker1Lq = utiltestingapi.MakeLocalQueue(worker1Cq.Name, worker1Ns.Name).ClusterQueue(worker1Cq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(worker1TestCluster.ctx, worker1TestCluster.client, worker1Lq)

		// Worker 2 setup
		worker2ProvReqConfigBuilder := utiltestingapi.MakeProvisioningRequestConfig("prov-config").
			ProvisioningClass("test-provisioning-class")
		if workerRetryLimit != nil {
			worker2ProvReqConfigBuilder.RetryLimit(*workerRetryLimit)
		}
		worker2ProvReqConfig = worker2ProvReqConfigBuilder.Obj()
		gomega.Expect(worker2TestCluster.client.Create(worker2TestCluster.ctx, worker2ProvReqConfig)).Should(gomega.Succeed())

		worker2ProvReqAC = utiltestingapi.MakeAdmissionCheck("prov-ac").
			ControllerName(kueue.ProvisioningRequestControllerName).
			Parameters(kueue.SchemeGroupVersion.Group, "ProvisioningRequestConfig", worker2ProvReqConfig.Name).
			Obj()
		behavioral.CreateAdmissionChecksAndWaitForActive(worker2TestCluster.ctx, worker2TestCluster.client, worker2ProvReqAC)

		worker2Rf = utiltestingapi.MakeResourceFlavor("worker2-rf").NodeLabel("instance-type", "worker-node").Obj()
		gomega.Expect(worker2TestCluster.client.Create(worker2TestCluster.ctx, worker2Rf)).To(gomega.Succeed())

		worker2Cq = utiltestingapi.MakeClusterQueue("cq-mk-prov").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(worker2Rf.Name).
				Resource(corev1.ResourceCPU, "5").
				Obj()).
			AdmissionChecks(kueue.AdmissionCheckReference(worker2ProvReqAC.Name)).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(worker2TestCluster.ctx, worker2TestCluster.client, worker2Cq)

		worker2Lq = utiltestingapi.MakeLocalQueue(worker2Cq.Name, worker2Ns.Name).ClusterQueue(worker2Cq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(worker2TestCluster.ctx, worker2TestCluster.client, worker2Lq)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(managerTestCluster.ctx, managerTestCluster.client, managerNs)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(worker1TestCluster.ctx, worker1TestCluster.client, worker1Ns)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(worker2TestCluster.ctx, worker2TestCluster.client, worker2Ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerCq, true)
		behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, worker1Cq, true)
		behavioral.ExpectObjectToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, worker2Cq, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerRf, true)
		behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, worker1Rf, true)
		behavioral.ExpectObjectToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, worker2Rf, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, multiKueueAC, true)
		behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, worker1ProvReqAC, true)
		behavioral.ExpectObjectToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, worker2ProvReqAC, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerMultiKueueConfig, true)
		behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, worker1ProvReqConfig, true)
		behavioral.ExpectObjectToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, worker2ProvReqConfig, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, workerCluster1, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, workerCluster2, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerMultiKueueSecret1, true)
		behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, managerMultiKueueSecret2, true)
	})

	ginkgo.It("Should create workload on worker and provision resources", func() {
		job := testingjob.MakeJob("test-job", managerNs.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			Request(corev1.ResourceCPU, "2").
			Obj()
		gomega.Expect(managerTestCluster.client.Create(managerTestCluster.ctx, job)).Should(gomega.Succeed())

		managerWlKey := types.NamespacedName{
			Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
			Namespace: managerNs.Name,
		}
		worker1WlKey := types.NamespacedName{
			Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
			Namespace: worker1Ns.Name,
		}

		ginkgo.By("setting quota reservation on manager cluster", func() {
			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(managerCq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(managerRf.Name), "2").
						Obj(),
				).
				Obj()
			integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, managerWlKey, admission)
		})

		ginkgo.By("verifying workload is created on worker cluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workerWl := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1WlKey, workerWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("setting quota reservation on worker cluster", func() {
			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(worker1Cq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(worker1Rf.Name), "2").
						Obj(),
				).
				Obj()
			integration.SetQuotaReservation(worker1TestCluster.ctx, worker1TestCluster.client, worker1WlKey, admission)
		})

		provReqKey := types.NamespacedName{
			Namespace: worker1Ns.Name,
			Name:      provisioning.ProvisioningRequestName(worker1WlKey.Name, kueue.AdmissionCheckReference(worker1ProvReqAC.Name), 1),
		}

		ginkgo.By("waiting for provisioning request and marking it provisioned", func() {
			createdProvReq := &autoscaling.ProvisioningRequest{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, provReqKey, createdProvReq)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&createdProvReq.Status.Conditions, metav1.Condition{
					Type:   autoscaling.Provisioned,
					Status: metav1.ConditionTrue,
					Reason: autoscaling.Provisioned,
				})
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, createdProvReq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("checking the provisioning admission check is ready on worker", func() {
			behavioral.ExpectAdmissionCheckState(worker1TestCluster.ctx, worker1TestCluster.client, worker1WlKey, worker1ProvReqAC.Name, kueue.CheckStateReady)
		})

		ginkgo.By("checking the multikueue admission check is ready on manager", func() {
			behavioral.ExpectAdmissionCheckState(managerTestCluster.ctx, managerTestCluster.client, managerWlKey, multiKueueAC.Name, kueue.CheckStateReady)
		})

		ginkgo.By("verifying the workload is admitted on worker", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workerWl := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1WlKey, workerWl)).To(gomega.Succeed())
				g.Expect(workerWl.Status.Admission).NotTo(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying the workload is admitted on manager", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				managerWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, managerWlKey, managerWl)).To(gomega.Succeed())
				g.Expect(managerWl.Status.Admission).NotTo(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should wait for admission before deleting non-selected worker workloads", func() {
		job := testingjob.MakeJob("test-job2", managerNs.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			Request(corev1.ResourceCPU, "2").
			Obj()
		gomega.Expect(managerTestCluster.client.Create(managerTestCluster.ctx, job)).Should(gomega.Succeed())

		managerWlKey := types.NamespacedName{
			Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
			Namespace: managerNs.Name,
		}
		worker1WlKey := types.NamespacedName{
			Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
			Namespace: worker1Ns.Name,
		}
		worker2WlKey := types.NamespacedName{
			Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
			Namespace: worker2Ns.Name,
		}

		worker1Wl := &kueue.Workload{}
		worker2Wl := &kueue.Workload{}

		ginkgo.By("setting quota reservation on manager cluster", func() {
			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(managerCq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(managerRf.Name), "2").
						Obj(),
				).
				Obj()
			integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, managerWlKey, admission)
		})

		ginkgo.By("verifying workloads are created on both worker clusters", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1WlKey, worker1Wl)).To(gomega.Succeed())
				worker2Wl := &kueue.Workload{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, worker2WlKey, worker2Wl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("setting quota reservation on worker1 (creates ProvisioningRequest)", func() {
			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(worker1Cq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(worker1Rf.Name), "2").
						Obj(),
				).
				Obj()
			integration.SetQuotaReservation(worker1TestCluster.ctx, worker1TestCluster.client, worker1WlKey, admission)
		})

		ginkgo.By("verifying worker2 workload still exists while worker1 is not admitted", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, worker2WlKey, worker2Wl)).To(gomega.Succeed())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		worker1ProvReqKey := types.NamespacedName{
			Namespace: worker1Ns.Name,
			Name:      provisioning.ProvisioningRequestName(worker1WlKey.Name, kueue.AdmissionCheckReference(worker1ProvReqAC.Name), 1),
		}

		ginkgo.By("marking worker1's ProvisioningRequest as provisioned", func() {
			createdProvReq := &autoscaling.ProvisioningRequest{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1ProvReqKey, createdProvReq)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&createdProvReq.Status.Conditions, metav1.Condition{
					Type:   autoscaling.Provisioned,
					Status: metav1.ConditionTrue,
					Reason: autoscaling.Provisioned,
				})
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, createdProvReq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying worker1 workload is admitted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1WlKey, worker1Wl)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(worker1Wl.Status.Conditions, kueue.WorkloadAdmitted)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying worker2 workload is deleted after worker1 is admitted", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, worker2WlKey, worker2Wl)).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying the multikueue admission check is ready on manager", func() {
			behavioral.ExpectAdmissionCheckState(managerTestCluster.ctx, managerTestCluster.client, managerWlKey, multiKueueAC.Name, kueue.CheckStateReady)
		})
	})

	ginkgo.It("Should release worker quota and retry when worker ProvisioningRequest fails before admission", func() {
		job := testingjob.MakeJob("test-job-retry", managerNs.Name).
			Queue(kueue.LocalQueueName(managerLq.Name)).
			Request(corev1.ResourceCPU, "2").
			Obj()
		gomega.Expect(managerTestCluster.client.Create(managerTestCluster.ctx, job)).Should(gomega.Succeed())

		managerWlKey := types.NamespacedName{
			Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
			Namespace: managerNs.Name,
		}
		worker1WlKey := types.NamespacedName{
			Name:      workloadjob.GetWorkloadNameForJob(job.Name, job.UID),
			Namespace: worker1Ns.Name,
		}

		ginkgo.By("setting quota reservation on manager cluster", func() {
			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(managerCq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(managerRf.Name), "2").
						Obj(),
				).
				Obj()
			integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, managerWlKey, admission)
		})

		ginkgo.By("waiting for workload to be created on worker1 and reserving quota on worker1", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workerWl := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1WlKey, workerWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(worker1Cq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(worker1Rf.Name), "2").
						Obj(),
				).
				Obj()
			integration.SetQuotaReservation(worker1TestCluster.ctx, worker1TestCluster.client, worker1WlKey, admission)
		})

		provReq1Key := types.NamespacedName{
			Namespace: worker1Ns.Name,
			Name:      provisioning.ProvisioningRequestName(worker1WlKey.Name, kueue.AdmissionCheckReference(worker1ProvReqAC.Name), 1),
		}

		ginkgo.By("marking the first ProvisioningRequest as Failed", func() {
			createdProvReq := &autoscaling.ProvisioningRequest{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, provReq1Key, createdProvReq)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&createdProvReq.Status.Conditions, metav1.Condition{
					Type:    autoscaling.Failed,
					Status:  metav1.ConditionTrue,
					Reason:  autoscaling.Failed,
					Message: "insufficient capacity",
				})
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, createdProvReq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying worker1 releases quota reservation and requeues after backoff", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				workerWl := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1WlKey, workerWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(workerWl)).To(gomega.BeFalse())
				g.Expect(apimeta.IsStatusConditionTrue(workerWl.Status.Conditions, kueue.WorkloadRequeued)).To(gomega.BeTrue())
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("reserving quota on worker1 again for retry attempt 2", func() {
			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(worker1Cq.Name)).
				PodSets(
					utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(worker1Rf.Name), "2").
						Obj(),
				).
				Obj()
			integration.SetQuotaReservation(worker1TestCluster.ctx, worker1TestCluster.client, worker1WlKey, admission)
		})

		provReq2Key := types.NamespacedName{
			Namespace: worker1Ns.Name,
			Name:      provisioning.ProvisioningRequestName(worker1WlKey.Name, kueue.AdmissionCheckReference(worker1ProvReqAC.Name), 2),
		}

		ginkgo.By("marking the second ProvisioningRequest as Provisioned", func() {
			createdProvReq := &autoscaling.ProvisioningRequest{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, provReq2Key, createdProvReq)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&createdProvReq.Status.Conditions, metav1.Condition{
					Type:   autoscaling.Provisioned,
					Status: metav1.ConditionTrue,
					Reason: autoscaling.Provisioned,
				})
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, createdProvReq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verifying worker1 and manager workloads are admitted", func() {
			behavioral.ExpectAdmissionCheckState(worker1TestCluster.ctx, worker1TestCluster.client, worker1WlKey, worker1ProvReqAC.Name, kueue.CheckStateReady)
			behavioral.ExpectAdmissionCheckState(managerTestCluster.ctx, managerTestCluster.client, managerWlKey, multiKueueAC.Name, kueue.CheckStateReady)
			gomega.Eventually(func(g gomega.Gomega) {
				workerWl := &kueue.Workload{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1WlKey, workerWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(workerWl)).To(gomega.BeTrue())
				managerWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, managerWlKey, managerWl)).To(gomega.Succeed())
				g.Expect(workload.IsAdmitted(managerWl)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("ProvisioningRequest retries are disabled", func() {
		ginkgo.BeforeEach(func() {
			workerRetryLimit = new(int32(0))
		})

		ginkgo.AfterEach(func() {
			workerRetryLimit = nil
		})

		ginkgo.It("Should keep the worker workloads deactivated by a rejected ProvisioningRequest and reject the manager workload", func() {
			job := testingjob.MakeJob("test-job-rejected", managerNs.Name).
				Queue(kueue.LocalQueueName(managerLq.Name)).
				Request(corev1.ResourceCPU, "2").
				Obj()
			gomega.Expect(managerTestCluster.client.Create(managerTestCluster.ctx, job)).Should(gomega.Succeed())

			wlName := workloadjob.GetWorkloadNameForJob(job.Name, job.UID)
			managerWlKey := types.NamespacedName{Name: wlName, Namespace: managerNs.Name}
			worker1WlKey := types.NamespacedName{Name: wlName, Namespace: worker1Ns.Name}
			worker2WlKey := types.NamespacedName{Name: wlName, Namespace: worker2Ns.Name}

			ginkgo.By("setting quota reservation on manager cluster", func() {
				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(managerCq.Name)).
					PodSets(
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(managerRf.Name), "2").
							Obj(),
					).
					Obj()
				integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, managerWlKey, admission)
			})

			// rejectOnWorker fails the ProvisioningRequest of the worker workload. It does not
			// wait for the worker to deactivate the workload: once the last worker does, the
			// manager can delete the worker workloads before a poll observes them.
			rejectOnWorker := func(testCluster cluster, wlKey types.NamespacedName, cq *kueue.ClusterQueue, rf *kueue.ResourceFlavor, ac *kueue.AdmissionCheck) {
				ginkgo.GinkgoHelper()
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(testCluster.client.Get(testCluster.ctx, wlKey, &kueue.Workload{})).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
					PodSets(
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "2").
							Obj(),
					).
					Obj()
				integration.SetQuotaReservation(testCluster.ctx, testCluster.client, wlKey, admission)

				provReqKey := types.NamespacedName{
					Namespace: wlKey.Namespace,
					Name:      provisioning.ProvisioningRequestName(wlKey.Name, kueue.AdmissionCheckReference(ac.Name), 1),
				}
				gomega.Eventually(func(g gomega.Gomega) {
					provReq := &autoscaling.ProvisioningRequest{}
					g.Expect(testCluster.client.Get(testCluster.ctx, provReqKey, provReq)).To(gomega.Succeed())
					apimeta.SetStatusCondition(&provReq.Status.Conditions, metav1.Condition{
						Type:    autoscaling.Failed,
						Status:  metav1.ConditionTrue,
						Reason:  autoscaling.Failed,
						Message: "insufficient capacity",
					})
					g.Expect(testCluster.client.Status().Update(testCluster.ctx, provReq)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			var worker1WlUID types.UID
			ginkgo.By("rejecting the ProvisioningRequest on worker1", func() {
				rejectOnWorker(worker1TestCluster, worker1WlKey, worker1Cq, worker1Rf, worker1ProvReqAC)
				gomega.Eventually(func(g gomega.Gomega) {
					workerWl := &kueue.Workload{}
					g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1WlKey, workerWl)).To(gomega.Succeed())
					g.Expect(workload.IsActive(workerWl)).To(gomega.BeFalse())
					g.Expect(workload.HasQuotaReservation(workerWl)).To(gomega.BeFalse())
					worker1WlUID = workerWl.UID
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the manager keeps the deactivated workload on worker1 and waits for worker2", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					workerWl := &kueue.Workload{}
					g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1WlKey, workerWl)).To(gomega.Succeed())
					g.Expect(workerWl.UID).To(gomega.Equal(worker1WlUID))
					g.Expect(workload.IsActive(workerWl)).To(gomega.BeFalse())
				}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
				behavioral.ExpectAdmissionCheckState(managerTestCluster.ctx, managerTestCluster.client, managerWlKey, multiKueueAC.Name, kueue.CheckStatePending)
			})

			ginkgo.By("rejecting the ProvisioningRequest on worker2", func() {
				rejectOnWorker(worker2TestCluster, worker2WlKey, worker2Cq, worker2Rf, worker2ProvReqAC)
			})

			ginkgo.By("checking that the manager workload is rejected and deactivated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					managerWl := &kueue.Workload{}
					g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, managerWlKey, managerWl)).To(gomega.Succeed())
					g.Expect(workload.IsActive(managerWl)).To(gomega.BeFalse())
					g.Expect(workload.HasQuotaReservation(managerWl)).To(gomega.BeFalse())
					g.Expect(managerWl.Status.Conditions).To(gomega.ContainElement(gomega.BeComparableTo(metav1.Condition{
						Type:   kueue.WorkloadEvicted,
						Status: metav1.ConditionTrue,
						Reason: workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadEvictedByAdmissionCheck),
					}, behavioral.IgnoreConditionTimestampsAndObservedGeneration, cmpopts.IgnoreFields(metav1.Condition{}, "Message"))))
					g.Expect(managerWl.Status.SchedulingStats).NotTo(gomega.BeNil())
					g.Expect(managerWl.Status.SchedulingStats.QuotaReleaseCount).To(gomega.HaveValue(gomega.Equal(int64(1))))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("checking that the workloads on the workers are deleted and not recreated", func() {
				for _, worker := range []struct {
					testCluster cluster
					wlKey       types.NamespacedName
				}{
					{testCluster: worker1TestCluster, wlKey: worker1WlKey},
					{testCluster: worker2TestCluster, wlKey: worker2WlKey},
				} {
					workerWl := utiltestingapi.MakeWorkload(worker.wlKey.Name, worker.wlKey.Namespace).Obj()
					behavioral.ExpectObjectToBeDeleted(worker.testCluster.ctx, worker.testCluster.client, workerWl, false)
				}
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, worker1WlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
					g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, worker2WlKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
				}, behavioral.LongConsistentDuration, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})
})
