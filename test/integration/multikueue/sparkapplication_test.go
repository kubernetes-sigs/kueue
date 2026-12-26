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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadsparkapplication "sigs.k8s.io/kueue/pkg/controller/jobs/sparkapplication"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingsparkapplication "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
	"sigs.k8s.io/kueue/test/util/behavioral"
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
})
