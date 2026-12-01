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

package sparkapplication

import (
	"time"

	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingsparkapplication "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("SparkApplication scale-up batching", ginkgo.Label("job:sparkapplication", "area:jobs"), func() {
	var (
		ns           *corev1.Namespace
		app          *sparkv1beta2.SparkApplication
		initialSlice *kueue.Workload
		fakeClock    *testingclock.FakeClock
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), map[featuregate.Feature]bool{
			features.ElasticJobsViaWorkloadSlicesForSparkApplication: true,
			features.ElasticJobsViaWorkloadSlicesWithScaleUpBatching: true,
		})
		fakeClock = testingclock.NewFakeClock(time.Now())
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(jobframework.WithClock(fakeClock)))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "spark-batching-")
		app = testingsparkapplication.MakeSparkApplication("batching", ns.Name).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Suspend(true).Queue("queue").
			ExecutorInstances(1).
			ExecutorSchedulingGates(corev1.PodSchedulingGate{Name: kueue.ElasticJobSchedulingGate}).
			DynamicAllocation(&sparkv1beta2.DynamicAllocation{Enabled: true, MaxExecutors: new(int32(5))}).
			SparkConf("spark.kubernetes.allocation.maxPendingPods", "5").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, app)
		initialSlice = &behavioral.ExpectWorkloadsInNamespace(ctx, k8sClient, ns.Name, 1)[0]

		// No scheduler is needed: reserve the initial driver and executor, then let
		// the real controller watches and delayed queue drive every scale-up.
		admission := utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment("driver").Count(1).Obj(),
			utiltestingapi.MakePodSetAssignment("executor").Count(1).Obj(),
		).Obj()
		integration.SetQuotaReservation(ctx, k8sClient, client.ObjectKeyFromObject(initialSlice), admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, initialSlice)
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, initialSlice)
		expectSparkAppSuspended(ctx, k8sClient, app, false)
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(initialSlice), initialSlice)).To(gomega.Succeed())
		reserved := apimeta.FindStatusCondition(initialSlice.Status.Conditions, kueue.WorkloadQuotaReserved)
		gomega.Expect(reserved).NotTo(gomega.BeNil())
		// Freeze the batching clock so slow API operations cannot expire the window.
		fakeClock.SetTime(reserved.LastTransitionTime.Time)
		setAppStatus(ctx, k8sClient, app, sparkv1beta2.ApplicationStateRunning, sparkv1beta2.ExecutorStateRunning)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(app), app)).To(gomega.Succeed())
			g.Expect(app.Annotations).To(gomega.HaveKeyWithValue("kueue.x-k8s.io/spark-max-executor-id", "1"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("Should batch executor Pod events until the increment reaches the threshold", func() {
		ginkgo.By("observing one new executor without changing SparkApplication status")
		createExecutorPod(ctx, k8sClient, app, "batching-exec-2")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(app), app)).To(gomega.Succeed())
			g.Expect(app.Annotations).To(gomega.HaveKeyWithValue("kueue.x-k8s.io/spark-max-executor-id", "2"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Consistently(func(g gomega.Gomega) {
			var list kueue.WorkloadList
			g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
			g.Expect(list.Items).To(gomega.HaveLen(1))
		}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("a second executor reaching floor(0.5 * 5) before the deadline")
		createExecutorPod(ctx, k8sClient, app, "batching-exec-3")
		replacement := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, initialSlice)
		gomega.Expect(replacement.Spec.PodSets[1].Count).To(gomega.Equal(int32(3)))
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, initialSlice)
	})

	ginkgo.It("Should retry a deferred scale-up at the quota reservation deadline without new events", func() {
		// The controller's clock controls the deadline; controller-runtime still
		// uses its real delayed queue. Leave one second rather than waiting a minute.
		fakeClock.Step(59 * time.Second)
		createExecutorPod(ctx, k8sClient, app, "batching-exec-2")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(app), app)).To(gomega.Succeed())
			g.Expect(app.Annotations).To(gomega.HaveKeyWithValue("kueue.x-k8s.io/spark-max-executor-id", "2"))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Consistently(func(g gomega.Gomega) {
			var list kueue.WorkloadList
			g.Expect(k8sClient.List(ctx, &list, client.InNamespace(ns.Name))).To(gomega.Succeed())
			g.Expect(list.Items).To(gomega.HaveLen(1))
		}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("reaching the deadline without updating any Kubernetes object")
		fakeClock.Step(time.Second)
		replacement := behavioral.ExpectNewWorkloadSlice(ctx, k8sClient, initialSlice)
		gomega.Expect(replacement.Spec.PodSets[1].Count).To(gomega.Equal(int32(2)))
		behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, initialSlice)
	})
})
