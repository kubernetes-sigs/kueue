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

	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadsparkapplication "sigs.k8s.io/kueue/pkg/controller/jobs/sparkapplication"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingsparkapplication "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("MultiKueue SparkApplication", ginkgo.Label("area:multikueue", "feature:multikueue"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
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

	ginkgo.It("Should run a SparkApplication on worker if admitted", func() {
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
			utiltestingapi.MakePodSetAssignment("driver").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
			utiltestingapi.MakePodSetAssignment("executor").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
		)
		sparkApp := testingsparkapplication.MakeSparkApplication("sparkapp1", f.managerNs.Name).
			Queue(f.managerLq.Name).
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, sparkApp)

		ginkgo.By("checking the manager's SparkApplication is managed by MultiKueue", func() {
			createdSparkApp := sparkv1beta2.SparkApplication{}
			gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(sparkApp), &createdSparkApp)).To(gomega.Succeed())
			gomega.Expect(createdSparkApp.Spec.ManagedBy).To(gomega.HaveValue(gomega.Equal(kueue.MultiKueueControllerName)))
		})

		wlLookupKey := types.NamespacedName{Name: workloadsparkapplication.GetWorkloadNameForSparkApplication(sparkApp.Name, sparkApp.UID), Namespace: f.managerNs.Name}
		admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, wlLookupKey, admission)

		ginkgo.By("checking the worker's SparkApplication is managed by the Spark Operator", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdSparkApp := sparkv1beta2.SparkApplication{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(sparkApp), &createdSparkApp)).To(gomega.Succeed())
				g.Expect(createdSparkApp.Spec.ManagedBy).To(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("changing the status of the SparkApplication in the worker, updates the manager's SparkApplication status", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdSparkApp := sparkv1beta2.SparkApplication{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(sparkApp), &createdSparkApp)).To(gomega.Succeed())
				createdSparkApp.Status.AppState.State = sparkv1beta2.ApplicationStateRunning
				createdSparkApp.Status.SubmissionID = "submission1"
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, &createdSparkApp)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				createdSparkApp := sparkv1beta2.SparkApplication{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(sparkApp), &createdSparkApp)).To(gomega.Succeed())
				g.Expect(createdSparkApp.Status.AppState.State).To(gomega.Equal(sparkv1beta2.ApplicationStateRunning))
				g.Expect(createdSparkApp.Status.SubmissionID).To(gomega.Equal("submission1"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("finishing the worker SparkApplication, the manager's wl is marked as finished and the worker2 wl removed", func() {
			finishJobReason := ""
			gomega.Eventually(func(g gomega.Gomega) {
				createdSparkApp := sparkv1beta2.SparkApplication{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(sparkApp), &createdSparkApp)).To(gomega.Succeed())
				createdSparkApp.Status.AppState.State = sparkv1beta2.ApplicationStateCompleted
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, &createdSparkApp)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			waitForWorkloadToFinishAndRemoteWorkloadToBeDeleted(wlLookupKey, finishJobReason)
		})

		ginkgo.By("checking the worker's SparkApplication is removed", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdSparkApp := sparkv1beta2.SparkApplication{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(sparkApp), &createdSparkApp)).To(utiltesting.BeNotFoundError())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should finish evicting a SparkApplication whose remote objects are removed before the worker reports it inactive", func() {
		sparkApp := testingsparkapplication.MakeSparkApplication("sparkapp-evict", f.managerNs.Name).
			ManagedBy(kueue.MultiKueueControllerName).
			Queue(f.managerLq.Name).
			Suspend(true).
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, sparkApp)
		sparkAppKey := client.ObjectKeyFromObject(sparkApp)
		wlLookupKey := types.NamespacedName{Name: workloadsparkapplication.GetWorkloadNameForSparkApplication(sparkApp.Name, sparkApp.UID), Namespace: f.managerNs.Name}
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
			utiltestingapi.MakePodSetAssignment("driver").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
			utiltestingapi.MakePodSetAssignment("executor").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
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
				createdSparkApp := &sparkv1beta2.SparkApplication{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, sparkAppKey, createdSparkApp)).To(gomega.Succeed())
				g.Expect(createdSparkApp.Spec.Suspend).To(gomega.Equal(new(false)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("syncing an active state from the worker1 SparkApplication to the manager SparkApplication", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remoteSparkApp := &sparkv1beta2.SparkApplication{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, sparkAppKey, remoteSparkApp)).To(gomega.Succeed())
				remoteSparkApp.Status.AppState.State = sparkv1beta2.ApplicationStateRunning
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, remoteSparkApp)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				createdSparkApp := &sparkv1beta2.SparkApplication{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, sparkAppKey, createdSparkApp)).To(gomega.Succeed())
				g.Expect(createdSparkApp.Status.AppState.State).To(gomega.Equal(sparkv1beta2.ApplicationStateRunning))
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

		ginkgo.By("removing the worker1 objects before the worker1 SparkApplication reports it inactive", func() {
			remoteSparkApp := &sparkv1beta2.SparkApplication{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, sparkAppKey, remoteSparkApp)).To(gomega.Succeed())
				g.Expect(remoteSparkApp.Spec.Suspend).To(gomega.Equal(new(true)))
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			remoteWl := &kueue.Workload{}
			gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlLookupKey, remoteWl)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, remoteWl, true)
			gomega.Expect(client.IgnoreNotFound(
				worker1TestCluster.client.Delete(worker1TestCluster.ctx, remoteSparkApp, client.PropagationPolicy(metav1.DeletePropagationBackground)),
			)).To(gomega.Succeed())
		})

		ginkgo.By("checking that the manager SparkApplication status is reset and the workload releases its quota", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdSparkApp := &sparkv1beta2.SparkApplication{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, sparkAppKey, createdSparkApp)).To(gomega.Succeed())
				g.Expect(createdSparkApp.Status.AppState.State).To(gomega.Equal(sparkv1beta2.ApplicationStateNew))
				managerWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(managerWl)).To(gomega.BeFalse())
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
