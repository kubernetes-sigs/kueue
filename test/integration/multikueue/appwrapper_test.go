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

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	awv1beta2 "github.com/project-codeflare/appwrapper/api/v1beta2"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadappwrapper "sigs.k8s.io/kueue/pkg/controller/jobs/appwrapper"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingaw "sigs.k8s.io/kueue/pkg/util/testingjobs/appwrapper"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("MultiKueue AppWrapper", ginkgo.Label("area:multikueue", "feature:multikueue"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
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

	ginkgo.It("Should run an appwrapper on worker if admitted", func() {
		aw := testingaw.MakeAppWrapper("aw", f.managerNs.Name).
			Component(testingaw.Component{
				Template: testingjob.MakeJob("job-1", f.managerNs.Name).SetTypeMeta().Parallelism(1).Obj(),
			}).
			Queue(f.managerLq.Name).
			ManagedBy(kueue.MultiKueueControllerName).
			Obj()

		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, aw)
		wlLookupKey := types.NamespacedName{Name: workloadappwrapper.GetWorkloadNameForAppWrapper(aw.Name, aw.UID), Namespace: f.managerNs.Name}

		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
			utiltestingapi.MakePodSetAssignment("aw-0").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
		)

		admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, wlLookupKey, admission)

		ginkgo.By("changing the status of the appwrapper in the worker, updates the manager's appwrappers status", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdAppWrapper := awv1beta2.AppWrapper{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(aw), &createdAppWrapper)).To(gomega.Succeed())
				createdAppWrapper.Status.Phase = awv1beta2.AppWrapperRunning
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, &createdAppWrapper)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				createdAppWrapper := awv1beta2.AppWrapper{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(aw), &createdAppWrapper)).To(gomega.Succeed())
				g.Expect(createdAppWrapper.Status.Phase).To(gomega.Equal(awv1beta2.AppWrapperRunning))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("finishing the worker appwrapper, the manager's wl is marked as finished and the worker2 wl removed", func() {
			finishJobReason := "AppWrapper finished successfully"
			gomega.Eventually(func(g gomega.Gomega) {
				createdAppWrapper := awv1beta2.AppWrapper{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(aw), &createdAppWrapper)).To(gomega.Succeed())
				createdAppWrapper.Status.Phase = awv1beta2.AppWrapperSucceeded
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, &createdAppWrapper)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			waitForWorkloadToFinishAndRemoteWorkloadToBeDeleted(wlLookupKey, finishJobReason)
		})
	})

	ginkgo.It("Should finish evicting an AppWrapper whose remote objects are removed before the worker reports it inactive", func() {
		aw := testingaw.MakeAppWrapper("aw-evict", f.managerNs.Name).
			ManagedBy(kueue.MultiKueueControllerName).
			Queue(f.managerLq.Name).
			Component(testingaw.Component{
				Template: testingjob.MakeJob("job-1", "").SetTypeMeta().Request(corev1.ResourceCPU, "1").Obj(),
			}).
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, aw)
		awKey := client.ObjectKeyFromObject(aw)
		wlLookupKey := types.NamespacedName{Name: workloadappwrapper.GetWorkloadNameForAppWrapper(aw.Name, aw.UID), Namespace: f.managerNs.Name}
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
			utiltestingapi.MakePodSetAssignment("aw-evict-0").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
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
				createdAW := &awv1beta2.AppWrapper{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, awKey, createdAW)).To(gomega.Succeed())
				g.Expect(createdAW.Spec.Suspend).To(gomega.BeFalse())
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("syncing QuotaReserved status from the worker1 AppWrapper to the manager AppWrapper", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remoteAW := &awv1beta2.AppWrapper{}
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, awKey, remoteAW)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&remoteAW.Status.Conditions, metav1.Condition{
					Type:    string(awv1beta2.QuotaReserved),
					Status:  metav1.ConditionTrue,
					Reason:  "QuotaReserved",
					Message: "QuotaReserved",
				})
				g.Expect(worker1TestCluster.client.Status().Update(worker1TestCluster.ctx, remoteAW)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				createdAW := &awv1beta2.AppWrapper{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, awKey, createdAW)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(createdAW.Status.Conditions, string(awv1beta2.QuotaReserved))).To(gomega.BeTrue())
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

		ginkgo.By("removing the worker1 objects before the worker1 AppWrapper reports it inactive", func() {
			remoteAW := &awv1beta2.AppWrapper{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, awKey, remoteAW)).To(gomega.Succeed())
				g.Expect(remoteAW.Spec.Suspend).To(gomega.BeTrue())
			}, behavioral.MediumTimeout, behavioral.Interval).Should(gomega.Succeed())
			remoteWl := &kueue.Workload{}
			gomega.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlLookupKey, remoteWl)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(worker1TestCluster.ctx, worker1TestCluster.client, remoteWl, true)
			gomega.Expect(client.IgnoreNotFound(worker1TestCluster.client.Delete(worker1TestCluster.ctx, remoteAW, client.PropagationPolicy(metav1.DeletePropagationBackground)))).To(gomega.Succeed())
		})

		ginkgo.By("checking that the manager AppWrapper status is reset and the workload releases its quota", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdAW := &awv1beta2.AppWrapper{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, awKey, createdAW)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(createdAW.Status.Conditions, string(awv1beta2.QuotaReserved))).To(gomega.BeFalse())
				managerWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
				g.Expect(workload.HasQuotaReservation(managerWl)).To(gomega.BeFalse())
			}, behavioral.LongTimeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
