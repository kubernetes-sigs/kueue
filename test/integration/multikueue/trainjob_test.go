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

	kftrainer "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadtrainjob "sigs.k8s.io/kueue/pkg/controller/jobs/trainjob"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjobset "sigs.k8s.io/kueue/pkg/util/testingjobs/jobset"
	testingtrainjob "sigs.k8s.io/kueue/pkg/util/testingjobs/trainjob"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("MultiKueue TrainJob", ginkgo.Label("area:multikueue", "feature:multikueue"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	var f *multiKueueFixture

	ginkgo.BeforeAll(func() {
		managerTestCluster.fwk.StartManagerForSpec(managerTestCluster.ctx, managerTestCluster.cfg, func(ctx context.Context, mgr manager.Manager) {
			managerAndMultiKueueSetup(ctx, mgr, 2*time.Second, defaultEnabledIntegrations, config.MultiKueueDispatcherModeAllAtOnce)
		})
	})

	ginkgo.BeforeEach(func() {
		f = setupMultiKueueFixture()
	})

	ginkgo.AfterEach(func() {
		f.teardown()
	})

	ginkgo.It("Should run a TrainJob on worker if admitted", func() {
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
			utiltestingapi.MakePodSetAssignment("node").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
		)
		testJobSet := testingjobset.MakeJobSet("", "").ReplicatedJobs(
			testingjobset.ReplicatedJobRequirements{
				Name:     "node",
				Replicas: 1,
			}).
			Obj()
		testCtr := testingtrainjob.MakeClusterTrainingRuntime("test", testJobSet.Spec)
		trainJob := testingtrainjob.MakeTrainJob("trainjob1", f.managerNs.Name).RuntimeRef(kftrainer.RuntimeRef{
			APIGroup: new("trainer.kubeflow.org"),
			Name:     "test",
			Kind:     new("ClusterTrainingRuntime"),
		}).
			Queue(f.managerLq.Name).
			Obj()

		behavioral.MustCreate(worker2TestCluster.ctx, worker2TestCluster.client, testCtr.DeepCopy())
		behavioral.MustCreate(worker1TestCluster.ctx, worker1TestCluster.client, testCtr.DeepCopy())
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, testCtr)
		behavioral.MustCreateWithRetry(managerTestCluster.ctx, managerTestCluster.client, trainJob)
		trainJobKey := client.ObjectKeyFromObject(trainJob)
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, trainJobKey, trainJob)).To(gomega.Succeed())
		wlLookupKey := types.NamespacedName{Name: workloadtrainjob.GetWorkloadNameForTrainJob(trainJob.Name, trainJob.UID), Namespace: f.managerNs.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			createdWorkload := &kueue.Workload{}
			g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())
		}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())

		integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, wlLookupKey, admission.Obj())
		admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, wlLookupKey, admission)

		ginkgo.By("changing the status of the TrainJob in the worker, updates the manager's TrainJob status", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdTrainJob := kftrainer.TrainJob{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(trainJob), &createdTrainJob)).To(gomega.Succeed())
				createdTrainJob.Status.JobsStatus = []kftrainer.JobStatus{
					testingtrainjob.MakeJobStatus("foo").Obj(),
				}
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, &createdTrainJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				createdTrainJob := kftrainer.TrainJob{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(trainJob), &createdTrainJob)).To(gomega.Succeed())
				g.Expect(createdTrainJob.Status.JobsStatus).To(gomega.HaveLen(1))
				g.Expect(createdTrainJob.Status.JobsStatus[0].Name).To(gomega.Equal("foo"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("finishing the worker TrainJob, the manager's wl is marked as finished and the worker2 wl removed", func() {
			finishJobReason := ""
			gomega.Eventually(func(g gomega.Gomega) {
				createdTrainJob := kftrainer.TrainJob{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(trainJob), &createdTrainJob)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&createdTrainJob.Status.Conditions, metav1.Condition{
					Type:   kftrainer.TrainJobComplete,
					Status: metav1.ConditionTrue,
					Reason: "ByTest",
				})
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, &createdTrainJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			waitForWorkloadToFinishAndRemoteWorkloadToBeDeleted(wlLookupKey, finishJobReason)
		})
	})

	ginkgo.It("Should finish evicting a TrainJob whose remote objects are removed before the worker reports its Pods terminated", func() {
		testJobSet := testingjobset.MakeJobSet("", "").ReplicatedJobs(
			testingjobset.ReplicatedJobRequirements{
				Name:     "node",
				Replicas: 1,
			}).
			Obj()
		testCtr := testingtrainjob.MakeClusterTrainingRuntime("test-evict", testJobSet.Spec)
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, testCtr.DeepCopy())
		behavioral.MustCreate(worker1TestCluster.ctx, worker1TestCluster.client, testCtr.DeepCopy())
		behavioral.MustCreate(worker2TestCluster.ctx, worker2TestCluster.client, testCtr.DeepCopy())
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, testCtr.DeepCopy(), true)
			behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, testCtr.DeepCopy(), true)
			behavioral.ExpectObjectToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, testCtr.DeepCopy(), true)
		})

		trainJob := testingtrainjob.MakeTrainJob("trainjob-evict", f.managerNs.Name).
			RuntimeRef(kftrainer.RuntimeRef{
				APIGroup: new("trainer.kubeflow.org"),
				Name:     "test-evict",
				Kind:     new("ClusterTrainingRuntime"),
			}).
			ManagedBy(kueue.MultiKueueControllerName).
			Queue(f.managerLq.Name).
			Obj()
		behavioral.MustCreateWithRetry(managerTestCluster.ctx, managerTestCluster.client, trainJob)
		trainJobKey := client.ObjectKeyFromObject(trainJob)
		gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, trainJobKey, trainJob)).To(gomega.Succeed())
		wlLookupKey := types.NamespacedName{Name: workloadtrainjob.GetWorkloadNameForTrainJob(trainJob.Name, trainJob.UID), Namespace: f.managerNs.Name}
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
			utiltestingapi.MakePodSetAssignment("node").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
		).Obj()

		ginkgo.By("admitting the workload in the manager and in worker1", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, &kueue.Workload{})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, wlLookupKey, admission)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlLookupKey, &kueue.Workload{})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetQuotaReservation(worker1TestCluster.ctx, worker1TestCluster.client, wlLookupKey, admission)
			gomega.Eventually(func(g gomega.Gomega) {
				createdTrainJob := &kftrainer.TrainJob{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, trainJobKey, createdTrainJob)).To(gomega.Succeed())
				g.Expect(createdTrainJob.Spec.Suspend).To(gomega.Equal(new(false)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("syncing an active Pod from the worker1 TrainJob to the manager TrainJob", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remoteTrainJob := &kftrainer.TrainJob{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, trainJobKey, remoteTrainJob)).To(gomega.Succeed())
				remoteTrainJob.Status.JobsStatus = []kftrainer.JobStatus{
					{
						Name:      "node",
						Active:    new(int32(1)),
						Ready:     new(int32(1)),
						Succeeded: new(int32(0)),
						Failed:    new(int32(0)),
						Suspended: new(int32(0)),
					},
				}
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, remoteTrainJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				createdTrainJob := &kftrainer.TrainJob{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, trainJobKey, createdTrainJob)).To(gomega.Succeed())
				g.Expect(createdTrainJob.Status.JobsStatus).To(gomega.ContainElement(gomega.HaveField("Active", gomega.HaveValue(gomega.Equal(int32(1))))))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("evicting the workload in the manager", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				managerWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
				g.Expect(workload.SetConditionAndUpdate(managerTestCluster.ctx, managerTestCluster.client, managerWl, kueue.WorkloadEvicted, metav1.ConditionTrue,
					kueue.WorkloadEvictedByPreemption, "By test", "evict", behavioral.RealClock)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("removing the worker1 objects before the worker1 TrainJob reports its Pods terminated", func() {
			remoteTrainJob := &kftrainer.TrainJob{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, trainJobKey, remoteTrainJob)).To(gomega.Succeed())
				g.Expect(remoteTrainJob.Spec.Suspend).To(gomega.Equal(new(true)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			remoteWl := &kueue.Workload{}
			gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlLookupKey, remoteWl)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, remoteWl, true)
			gomega.Expect(client.IgnoreNotFound(
				worker1TestCluster.client.Delete(worker1TestCluster.ctx, remoteTrainJob, client.PropagationPolicy(metav1.DeletePropagationBackground)),
			)).To(gomega.Succeed())
		})

		ginkgo.By("checking that the manager TrainJob status is reset and the workload releases its quota", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdTrainJob := &kftrainer.TrainJob{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, trainJobKey, createdTrainJob)).To(gomega.Succeed())
				g.Expect(createdTrainJob.Status.JobsStatus).To(gomega.HaveEach(gomega.HaveField("Active", gomega.HaveValue(gomega.BeZero()))))
				managerWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(managerWl)).To(gomega.BeFalse())
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
