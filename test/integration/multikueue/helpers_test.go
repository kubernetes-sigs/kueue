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
	"fmt"
	"sync"
	"time"

	kftraining "github.com/kubeflow/training-operator/pkg/apis/kubeflow.org/v1"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	gomegatypes "github.com/onsi/gomega/types"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var defaultEnabledIntegrations = sets.New(
	"batch/job", "kubeflow.org/mpijob", "ray.io/rayjob", "ray.io/raycluster", "ray.io/rayservice",
	"jobset.x-k8s.io/jobset", "kubeflow.org/paddlejob",
	"kubeflow.org/pytorchjob", "kubeflow.org/tfjob", "kubeflow.org/xgboostjob", "kubeflow.org/jaxjob",
	"pod", "workload.codeflare.dev/appwrapper", "trainer.kubeflow.org/trainjob",
	"sparkoperator.k8s.io/sparkapplication")

func waitForRemoteWorkloadToBeDeleted(workerCtx context.Context, workerClient client.Client, wlLookupKey types.NamespacedName, workerName string, timeout time.Duration) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		createdWorkload := &kueue.Workload{}
		g.Expect(workerClient.Get(workerCtx, wlLookupKey, createdWorkload)).To(utiltesting.BeNotFoundError(),
			"%s workload still exists: uid=%s finalizers=%v deletionTimestamp=%v",
			workerName, createdWorkload.UID, createdWorkload.Finalizers, createdWorkload.DeletionTimestamp)
	}, timeout, behavioral.Interval).Should(gomega.Succeed())
}

func admitWorkloadAndCheckWorkerCopies(acName string, wlLookupKey types.NamespacedName, admission *utiltestingapi.AdmissionWrapper) {
	ginkgo.GinkgoHelper()
	ginkgo.By("setting workload reservation in the management cluster", func() {
		integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, wlLookupKey, admission.Obj())
	})

	ginkgo.By("checking the workload creation in the worker clusters", func() {
		managerWl := &kueue.Workload{}
		createdWorkload := &kueue.Workload{}
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			behavioral.ExpectRemoteWorkloadSpec(g, createdWorkload, managerWl)
			g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			behavioral.ExpectRemoteWorkloadSpec(g, createdWorkload, managerWl)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.By("setting workload reservation in worker2, the workload is admitted in manager and worker1 wl is removed", func() {
		integration.SetQuotaReservation(worker2TestCluster.ctx, worker2TestCluster.client, wlLookupKey, admission.Obj())

		createdWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadAdmitted)).To(gomega.BeComparableTo(&metav1.Condition{
				Type:    kueue.WorkloadAdmitted,
				Status:  metav1.ConditionTrue,
				Reason:  "Admitted",
				Message: "The workload is admitted",
			}, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectAdmissionCheckStateWithMessage(
			managerTestCluster.ctx, managerTestCluster.client, wlLookupKey,
			acName,
			kueue.CheckStateReady,
			`The workload was admitted on "worker2"`,
		)
		behavioral.ExpectEventAppeared(managerTestCluster.ctx, managerTestCluster.client, eventsv1.Event{
			Reason: "MultiKueue",
			Type:   corev1.EventTypeNormal,
			Note:   `The workload was admitted on "worker2"`,
		})

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlLookupKey, createdWorkload)).To(utiltesting.BeNotFoundError())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
}

func admitJobsAndAgeAdmissionCheck(managerNsName, lqName, cqName, acName string, count int) []types.NamespacedName {
	ginkgo.GinkgoHelper()
	keys := make([]types.NamespacedName, 0, count)
	for i := range count {
		job := testingjob.MakeJob(fmt.Sprintf("job-%d", i), managerNsName).
			Queue(kueue.LocalQueueName(lqName)).
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, job)
		key := types.NamespacedName{Name: workloadjob.GetWorkloadNameForJob(job.Name, job.UID), Namespace: managerNsName}
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cqName)).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj())
		admitWorkloadAndCheckWorkerCopies(acName, key, admission)
		keys = append(keys, key)
	}

	ginkgo.By("waiting until each admission check's transition time is older than the worker-lost timeout", func() {
		gomega.Eventually(func(g gomega.Gomega) {
			for _, key := range keys {
				wl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, key, wl)).To(gomega.Succeed())
				acs := admissioncheck.FindAdmissionCheck(wl.Status.AdmissionChecks, kueue.AdmissionCheckReference(acName))
				g.Expect(acs).NotTo(gomega.BeNil())
				g.Expect(acs.State).To(gomega.Equal(kueue.CheckStateReady))
				g.Expect(time.Since(acs.LastTransitionTime.Time)).To(gomega.BeNumerically(">", testingWorkerLostTimeout))
			}
		}, testingWorkerLostTimeout*3, behavioral.Interval).Should(gomega.Succeed())
	})
	return keys
}

// expectNoEviction asserts that, for the given duration, none of the workloads lose their quota
// reservation or have their MultiKueue admission check moved off Ready.
func expectNoEviction(keys []types.NamespacedName, acName string, within time.Duration) {
	ginkgo.GinkgoHelper()
	gomega.Consistently(func(g gomega.Gomega) {
		for _, key := range keys {
			wl := &kueue.Workload{}
			g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, key, wl)).To(gomega.Succeed())
			g.Expect(wl.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadQuotaReserved))
			acs := admissioncheck.FindAdmissionCheck(wl.Status.AdmissionChecks, kueue.AdmissionCheckReference(acName))
			g.Expect(acs).NotTo(gomega.BeNil())
			g.Expect(acs.State).To(gomega.Equal(kueue.CheckStateReady))
			g.Expect(ptr.Deref(acs.RetryCount, 0)).To(gomega.BeZero())
		}
	}, within, behavioral.Interval).Should(gomega.Succeed())
}

func expectEventuallyRetried(keys []types.NamespacedName, acName string, within time.Duration) {
	ginkgo.GinkgoHelper()
	expectEventuallyRetriedSince(admissionCheckRetryCounts(keys, acName), acName, within)
}

// admissionCheckRetryCounts returns the current retry count of each workload's admission check.
func admissionCheckRetryCounts(keys []types.NamespacedName, acName string) map[types.NamespacedName]int32 {
	ginkgo.GinkgoHelper()

	baseRetryCount := make(map[types.NamespacedName]int32, len(keys))
	for _, key := range keys {
		wl := &kueue.Workload{}
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, key, wl)).To(gomega.Succeed())
		acs := admissioncheck.FindAdmissionCheck(wl.Status.AdmissionChecks, kueue.AdmissionCheckReference(acName))
		gomega.Expect(acs).NotTo(gomega.BeNil())
		baseRetryCount[key] = ptr.Deref(acs.RetryCount, 0)
	}
	return baseRetryCount
}

// expectEventuallyRetriedSince waits until each workload is retried past baseRetryCount. Use it when
// the retry can happen before the caller gets to the assertion.
func expectEventuallyRetriedSince(baseRetryCount map[types.NamespacedName]int32, acName string, within time.Duration) {
	ginkgo.GinkgoHelper()

	gomega.Eventually(func(g gomega.Gomega) {
		for key, base := range baseRetryCount {
			wl := &kueue.Workload{}
			g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, key, wl)).To(gomega.Succeed())
			acs := admissioncheck.FindAdmissionCheck(wl.Status.AdmissionChecks, kueue.AdmissionCheckReference(acName))
			g.Expect(acs).NotTo(gomega.BeNil())
			g.Expect(ptr.Deref(acs.RetryCount, 0)).To(gomega.BeNumerically(">=", base+1))
		}
	}, within, behavioral.Interval).Should(gomega.Succeed())
}

func waitForWorkloadToFinishAndRemoteWorkloadToBeDeleted(wlLookupKey types.NamespacedName, finishJobReason string) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		createdWorkload := &kueue.Workload{}
		g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
		g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadFinished)).To(gomega.BeComparableTo(&metav1.Condition{
			Type:    kueue.WorkloadFinished,
			Status:  metav1.ConditionTrue,
			Reason:  string(kftraining.JobSucceeded),
			Message: finishJobReason,
		}, behavioral.IgnoreConditionTimestampsAndObservedGeneration))
	}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

	gomega.Eventually(func(g gomega.Gomega) {
		createdWorkload := &kueue.Workload{}
		g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlLookupKey, createdWorkload)).To(utiltesting.BeNotFoundError())
	}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

	gomega.Eventually(func(g gomega.Gomega) {
		createdWorkload := &kueue.Workload{}
		g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, wlLookupKey, createdWorkload)).To(utiltesting.BeNotFoundError())
	}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
}

func setQuotaReservationInCluster(wlLookupKey types.NamespacedName, admission *utiltestingapi.AdmissionWrapper) {
	ginkgo.GinkgoHelper()
	ginkgo.By("setting workload reservation in the management cluster", func() {
		integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, wlLookupKey, admission.Obj())
	})
}

func checkingTheWorkloadCreation(wlLookupKey types.NamespacedName, matcher gomegatypes.GomegaMatcher) {
	ginkgo.GinkgoHelper()
	ginkgo.By("checking the workload creation in the worker clusters", func() {
		managerWl := &kueue.Workload{}
		createdWorkload := &kueue.Workload{}
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			behavioral.ExpectRemoteWorkloadSpec(g, createdWorkload, managerWl)
			g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
			behavioral.ExpectRemoteWorkloadSpec(g, createdWorkload, managerWl)
		}, behavioral.Timeout, behavioral.Interval).Should(matcher)
	})
}

// multiKueueFixture holds the manager/worker resources that every MultiKueue
// integration spec needs: namespaces, kubeconfig secrets, MultiKueueClusters,
// the MultiKueueConfig, the MultiKueue AdmissionCheck, and the ClusterQueue,
// LocalQueue and ResourceFlavor on the manager and both workers.
//
// Per-framework test files create it in BeforeEach via setupMultiKueueFixture
// and release it in AfterEach via teardown, so the common setup lives in one
// place instead of being duplicated in every file.
type multiKueueFixture struct {
	managerNs *corev1.Namespace
	worker1Ns *corev1.Namespace
	worker2Ns *corev1.Namespace

	managerMultiKueueSecret1 *corev1.Secret
	managerMultiKueueSecret2 *corev1.Secret
	workerCluster1           *kueue.MultiKueueCluster
	workerCluster2           *kueue.MultiKueueCluster
	managerMultiKueueConfig  *kueue.MultiKueueConfig
	multiKueueAC             *kueue.AdmissionCheck
	managerCq                *kueue.ClusterQueue
	managerLq                *kueue.LocalQueue
	managerFlavor            *kueue.ResourceFlavor

	worker1Cq     *kueue.ClusterQueue
	worker1Lq     *kueue.LocalQueue
	worker1Flavor *kueue.ResourceFlavor

	worker2Cq     *kueue.ClusterQueue
	worker2Lq     *kueue.LocalQueue
	worker2Flavor *kueue.ResourceFlavor
}

func setupMultiKueueFixture() *multiKueueFixture {
	ginkgo.GinkgoHelper()
	f := &multiKueueFixture{}

	f.managerNs = behavioral.CreateNamespaceFromPrefixWithLog(managerTestCluster.ctx, managerTestCluster.client, "multikueue-")
	f.worker1Ns = behavioral.CreateNamespaceWithLog(worker1TestCluster.ctx, worker1TestCluster.client, f.managerNs.Name)
	f.worker2Ns = behavioral.CreateNamespaceWithLog(worker2TestCluster.ctx, worker2TestCluster.client, f.managerNs.Name)

	// Prepare independent worker queues while the manager fixture is created.
	// Join on failure as well, so cleanup never races unfinished setup.
	var workers sync.WaitGroup
	defer workers.Wait()
	workers.Go(func() {
		defer ginkgo.GinkgoRecover()
		f.worker1Flavor = utiltestingapi.MakeResourceFlavor(string(multikueueTestFlavor)).Obj()
		behavioral.MustCreate(worker1TestCluster.ctx, worker1TestCluster.client, f.worker1Flavor)
		f.worker1Cq = utiltestingapi.MakeClusterQueue("q1").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(string(multikueueTestFlavor)).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(worker1TestCluster.ctx, worker1TestCluster.client, f.worker1Cq)
		f.worker1Lq = utiltestingapi.MakeLocalQueue(f.worker1Cq.Name, f.worker1Ns.Name).ClusterQueue(f.worker1Cq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(worker1TestCluster.ctx, worker1TestCluster.client, f.worker1Lq)
	})
	workers.Go(func() {
		defer ginkgo.GinkgoRecover()
		f.worker2Flavor = utiltestingapi.MakeResourceFlavor(string(multikueueTestFlavor)).Obj()
		behavioral.MustCreate(worker2TestCluster.ctx, worker2TestCluster.client, f.worker2Flavor)
		f.worker2Cq = utiltestingapi.MakeClusterQueue("q1").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(string(multikueueTestFlavor)).Resource(corev1.ResourceCPU, "5").Obj()).
			Obj()
		behavioral.CreateClusterQueuesAndWaitForActive(worker2TestCluster.ctx, worker2TestCluster.client, f.worker2Cq)
		f.worker2Lq = utiltestingapi.MakeLocalQueue(f.worker2Cq.Name, f.worker2Ns.Name).ClusterQueue(f.worker2Cq.Name).Obj()
		behavioral.CreateLocalQueuesAndWaitForActive(worker2TestCluster.ctx, worker2TestCluster.client, f.worker2Lq)
	})

	w1Kubeconfig, err := worker1TestCluster.kubeConfigBytes()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	w2Kubeconfig, err := worker2TestCluster.kubeConfigBytes()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	f.managerMultiKueueSecret1 = utiltesting.MakeSecret("multikueue1", managersConfigNamespace.Name).Data(kueue.MultiKueueConfigSecretKey, w1Kubeconfig).Obj()
	behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, f.managerMultiKueueSecret1)

	f.managerMultiKueueSecret2 = utiltesting.MakeSecret("multikueue2", managersConfigNamespace.Name).Data(kueue.MultiKueueConfigSecretKey, w2Kubeconfig).Obj()
	behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, f.managerMultiKueueSecret2)

	f.workerCluster1 = utiltestingapi.MakeMultiKueueCluster("worker1").KubeConfig(kueue.SecretLocationType, f.managerMultiKueueSecret1.Name).Obj()
	behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, f.workerCluster1)

	f.workerCluster2 = utiltestingapi.MakeMultiKueueCluster("worker2").KubeConfig(kueue.SecretLocationType, f.managerMultiKueueSecret2.Name).Obj()
	behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, f.workerCluster2)

	f.managerMultiKueueConfig = utiltestingapi.MakeMultiKueueConfig("multikueueconfig").Clusters(f.workerCluster1.Name, f.workerCluster2.Name).Obj()
	behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, f.managerMultiKueueConfig)

	f.multiKueueAC = utiltestingapi.MakeAdmissionCheck("ac1").
		ControllerName(kueue.MultiKueueControllerName).
		Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", f.managerMultiKueueConfig.Name).
		Obj()
	behavioral.CreateAdmissionChecksAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, f.multiKueueAC)

	f.managerFlavor = utiltestingapi.MakeResourceFlavor(string(multikueueTestFlavor)).Obj()
	behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, f.managerFlavor)

	f.managerCq = utiltestingapi.MakeClusterQueue("q1").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas(string(multikueueTestFlavor)).Resource(corev1.ResourceCPU, "5").Obj()).
		AdmissionChecks(kueue.AdmissionCheckReference(f.multiKueueAC.Name)).
		Obj()
	behavioral.CreateClusterQueuesAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, f.managerCq)

	f.managerLq = utiltestingapi.MakeLocalQueue(f.managerCq.Name, f.managerNs.Name).ClusterQueue(f.managerCq.Name).Obj()
	behavioral.CreateLocalQueuesAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, f.managerLq)

	// An active AdmissionCheck may have only one usable worker. These fixtures
	// require both remote clients to be ready before tests dispatch workloads.
	behavioral.ExpectClusterActive(managerTestCluster.ctx, managerTestCluster.client, client.ObjectKeyFromObject(f.workerCluster1), metav1.ConditionTrue, "Active")
	behavioral.ExpectClusterActive(managerTestCluster.ctx, managerTestCluster.client, client.ObjectKeyFromObject(f.workerCluster2), metav1.ConditionTrue, "Active")

	return f
}

// updateConfigClusters replaces the clusters of the fixture's MultiKueueConfig.
func (f *multiKueueFixture) updateConfigClusters(clusters ...string) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		mkConfig := &kueue.MultiKueueConfig{}
		g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(f.managerMultiKueueConfig), mkConfig)).To(gomega.Succeed())
		mkConfig.Spec.Clusters = clusters
		g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, mkConfig)).To(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

func (f *multiKueueFixture) teardown() {
	ginkgo.GinkgoHelper()
	gomega.Expect(behavioral.DeleteNamespace(managerTestCluster.ctx, managerTestCluster.client, f.managerNs)).To(gomega.Succeed())
	gomega.Expect(behavioral.DeleteNamespace(worker1TestCluster.ctx, worker1TestCluster.client, f.worker1Ns)).To(gomega.Succeed())
	gomega.Expect(behavioral.DeleteNamespace(worker2TestCluster.ctx, worker2TestCluster.client, f.worker2Ns)).To(gomega.Succeed())
	behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, f.managerCq, true)
	behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, f.worker1Cq, true)
	behavioral.ExpectObjectToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, f.worker2Cq, true)
	behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, f.managerFlavor, true)
	behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, f.worker1Flavor, true)
	behavioral.ExpectObjectToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, f.worker2Flavor, true)
	behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, f.multiKueueAC, true)
	behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, f.managerMultiKueueConfig, true)
	behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, f.workerCluster1, true)
	behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, f.workerCluster2, true)
	behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, f.managerMultiKueueSecret1, true)
	behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, f.managerMultiKueueSecret2, true)
}
