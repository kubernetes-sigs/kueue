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

	"github.com/google/go-cmp/cmp/cmpopts"
	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	sparkcommon "github.com/kubeflow/spark-operator/v2/pkg/common"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/component-base/featuregate"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloadsparkapplication "sigs.k8s.io/kueue/pkg/controller/jobs/sparkapplication"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingsparkapplication "sigs.k8s.io/kueue/pkg/util/testingjobs/sparkapplication"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

const (
	jobName = "test-job"
)

var _ = ginkgo.Describe("SparkApplication controller", ginkgo.Label("job:sparkapplication", "area:jobs"), func() {
	var (
		ns              *corev1.Namespace
		unmanagedNsName string
	)
	ginkgo.BeforeEach(func() {
		unmanagedNsName = "unmanaged-ns-" + rand.String(8)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(jobframework.WithManageJobsWithoutQueueName(true),
			jobframework.WithManagedJobsNamespaceSelector(behavioral.NewNamespaceSelectorExcluding(unmanagedNsName))))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("Should reconcile SparkApplications", func() {
		sparkApplication := testingsparkapplication.MakeSparkApplication(jobName, ns.Name).
			Suspend(false).
			Obj()
		shouldReconcileSparkApplication(ctx, k8sClient, sparkApplication)
	})

	ginkgo.It("Should not manage a job without a queue-name submitted to an unmanaged namespace", func() {
		unmanagedNs := utiltesting.MakeNamespace(unmanagedNsName)
		behavioral.MustCreate(ctx, k8sClient, unmanagedNs)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, unmanagedNs)).To(gomega.Succeed())
		})

		ginkgo.By("Creating an unsuspended job without a queue-name in an unmanaged namespace")
		sparkApplication := testingsparkapplication.MakeSparkApplication(jobName, unmanagedNsName).
			Suspend(false).
			Obj()
		shouldNotReconcileUnmanagedSparkApplication(ctx, k8sClient, sparkApplication)
	})
})

var _ = ginkgo.Describe("SparkApplication controller when waitForPodsReady enabled", ginkgo.Label("job:sparkapplication", "area:jobs"), func() {
	var (
		ns            *corev1.Namespace
		defaultFlavor *kueue.ResourceFlavor
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(
			ctx,
			cfg,
			managerSetup(
				jobframework.WithWaitForPodsReady(&configapi.WaitForPodsReady{UnscheduledTimeout: &metav1.Duration{Duration: time.Minute}}),
				jobframework.WithCache(schdcache.New(k8sClient)),
			),
		)

		ginkgo.By("Create a resource flavor")
		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").NodeLabel(instanceKey, "default").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
	})

	ginkgo.DescribeTable("Single SparkApplication at different stages of progress towards completion",
		func(podsReadyTestSpec PodsReadyTestSpec) {
			sparkApplication := testingsparkapplication.MakeSparkApplication(jobName, ns.Name).Obj()
			createdSparkApplication := &sparkv1beta2.SparkApplication{}

			waitForPodsReadyEnabledForSparkApplication(ctx, k8sClient, sparkApplication, createdSparkApplication, podsReadyTestSpec)
		},
		ginkgo.Entry("Unscheduled Pods", PodsReadyTestSpec{
			FeatureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			PodsScheduled: &metav1.Condition{
				Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadWaitForScheduling,
			},
			AppState: sparkv1beta2.ApplicationStateSubmitted,
			WantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForScheduling,
				Message: "Not all pods are ready or succeeded",
			},
		}),
		ginkgo.Entry("Scheduling observation ignored with feature disabled", PodsReadyTestSpec{
			FeatureGates: map[featuregate.Feature]bool{
				features.WaitForPodsReadyUnscheduledTimeout: false,
			},
			PodsScheduled: &metav1.Condition{
				Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadWaitForScheduling,
			},
			AppState: sparkv1beta2.ApplicationStateSubmitted,
			WantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
		}),
		ginkgo.Entry("No progress", PodsReadyTestSpec{
			AppState: sparkv1beta2.ApplicationStateSubmitted,
			WantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
		}),
		ginkgo.Entry("Running SparkApplication", PodsReadyTestSpec{
			AppState: sparkv1beta2.ApplicationStateRunning,
			WantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
		}),
		ginkgo.Entry("Running SparkApplication; PodsReady=False before", PodsReadyTestSpec{
			BeforeCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
			AppState: sparkv1beta2.ApplicationStateRunning,
			WantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
		}),
		ginkgo.Entry("SparkApplication suspended; PodsReady=True before", PodsReadyTestSpec{
			BeforeAppState: new(sparkv1beta2.ApplicationStateRunning),
			BeforeCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadStarted,
				Message: "All pods reached readiness and the workload is running",
			},
			AppState:  sparkv1beta2.ApplicationStateSubmitted,
			Suspended: true,
			WantCondition: &metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			},
		}),
	)
})

var _ = ginkgo.Describe("SparkApplication controller interacting with scheduler", ginkgo.Label("job:sparkapplication", "area:jobs"), func() {
	var (
		ns                  *corev1.Namespace
		onDemandFlavor      *kueue.ResourceFlavor
		spotUntaintedFlavor *kueue.ResourceFlavor
		clusterQueue        *kueue.ClusterQueue
		localQueue          *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(false))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		onDemandFlavor = utiltestingapi.MakeResourceFlavor("on-demand").NodeLabel(instanceKey, "on-demand").Obj()
		behavioral.MustCreate(ctx, k8sClient, onDemandFlavor)

		spotUntaintedFlavor = utiltestingapi.MakeResourceFlavor("spot-untainted").NodeLabel(instanceKey, "spot-untainted").Obj()
		behavioral.MustCreate(ctx, k8sClient, spotUntaintedFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("clusterqueue-scheduler").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("spot-untainted").
					Resource(corev1.ResourceCPU, "5").
					Resource(corev1.ResourceMemory, "5Gi").
					Obj(),
				*utiltestingapi.MakeFlavorQuotas("on-demand").
					Resource(corev1.ResourceCPU, "5").
					Resource(corev1.ResourceMemory, "5Gi").
					Obj(),
			).Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, onDemandFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, spotUntaintedFlavor, true)
		metrics.ClearClusterQueueMetrics(kueue.ClusterQueueReference(clusterQueue.Name))
	})

	ginkgo.It("Should schedule jobs as they fit in their ClusterQueue", func() {
		ginkgo.By("creating localQueue")
		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)

		ginkgo.By("checking a SparkApplication is admitted and unsuspended")
		sparkApplication := testingsparkapplication.MakeSparkApplication(jobName, ns.Name).
			Queue(localQueue.Name).
			DriverCoreRequest("3").
			ExecutorCoreRequest("4").
			ExecutorInstances(1).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sparkApplication)

		createdSparkApplication := &sparkv1beta2.SparkApplication{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sparkApplication.Name, Namespace: sparkApplication.Namespace}, createdSparkApplication)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(createdSparkApplication.Spec.Suspend, true)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		gomega.Expect(createdSparkApplication.Spec.Driver.NodeSelector[instanceKey]).Should(gomega.Equal(spotUntaintedFlavor.Name))
		gomega.Expect(createdSparkApplication.Spec.Executor.NodeSelector[instanceKey]).Should(gomega.Equal(onDemandFlavor.Name))
		behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
		behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
	})

	ginkgo.It("Should reserve CPU for inline driver and executor init containers", func() {
		ginkgo.By("creating a LocalQueue for the application")
		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)

		ginkgo.By("creating a driver and two executors with inline init containers")
		driverInit := utiltesting.MakeContainer().Name("prepare").Image("init").WithResourceReq(corev1.ResourceCPU, "3").Obj()
		executorInit := utiltesting.MakeContainer().Name("prepare").Image("init").WithResourceReq(corev1.ResourceCPU, "2").Obj()
		driverTemplate := utiltestingapi.MakePodSet("driver", 1).
			Containers(*utiltesting.MakeContainer().Name(sparkcommon.SparkDriverContainerName).Image("spark").Obj()).
			InitContainers(*driverInit).Obj().Template
		executorTemplate := utiltestingapi.MakePodSet("executor", 2).
			Containers(*utiltesting.MakeContainer().Name(sparkcommon.Spark3DefaultExecutorContainerName).Image("spark").Obj()).
			InitContainers(*executorInit).Obj().Template
		app := testingsparkapplication.MakeSparkApplication(jobName, ns.Name).
			Queue(localQueue.Name).SparkVersion("3.5.0").
			DriverTemplate(&driverTemplate).ExecutorTemplate(&executorTemplate).
			ExecutorInstances(2).Obj()
		app.Spec.Driver.InitContainers = []corev1.Container{*utiltesting.MakeContainer().Name("prepare").Image("init").Obj()}
		app.Spec.Executor.InitContainers = []corev1.Container{*utiltesting.MakeContainer().Name("configure").Image("init").Obj()}
		behavioral.MustCreate(ctx, k8sClient, app)

		ginkgo.By("checking the admitted Workload reserves CPU for each role and retains the template init containers")
		key := types.NamespacedName{Namespace: ns.Name, Name: workloadsparkapplication.GetWorkloadNameForSparkApplication(app.Name, app.UID)}
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, key)

		var wl kueue.Workload
		gomega.Expect(k8sClient.Get(ctx, key, &wl)).To(gomega.Succeed())
		reservedCPU := make(map[kueue.PodSetReference]int64)
		for _, assignment := range wl.Status.Admission.PodSetAssignments {
			reservedCPU[assignment.Name] = assignment.ResourceUsage.Cpu().MilliValue()
		}
		gomega.Expect(reservedCPU).To(gomega.Equal(map[kueue.PodSetReference]int64{"driver": 3000, "executor": 4000}))
		gomega.Expect(wl.Spec.PodSets[0].Template.Spec.InitContainers).To(gomega.HaveExactElements(gomega.BeComparableTo(*driverInit)))
		gomega.Expect(wl.Spec.PodSets[1].Template.Spec.InitContainers).To(gomega.HaveExactElements(
			gomega.HaveField("Name", "prepare"), gomega.HaveField("Name", "configure"),
		))
	})

	ginkgo.It("Should retain a running reservation and use the updated template request for a fresh application", func() {
		ginkgo.By("creating a LocalQueue and an application with identical template and role init containers")
		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
		init3 := utiltesting.MakeContainer().Name("prepare").Image("init").WithResourceReq(corev1.ResourceCPU, "3").Obj()
		template := utiltestingapi.MakePodSet("driver", 1).
			Containers(*utiltesting.MakeContainer().Name(sparkcommon.SparkDriverContainerName).Image("spark").Obj()).
			InitContainers(*init3).Obj().Template
		newApp := func(name string, driverTemplate *corev1.PodTemplateSpec) *sparkv1beta2.SparkApplication {
			return testingsparkapplication.MakeSparkApplication(name, ns.Name).
				Queue(localQueue.Name).SparkVersion("3.5.0").DriverTemplate(driverTemplate).
				DriverInitContainers(*init3).Obj()
		}
		app := newApp(jobName, template.DeepCopy())
		behavioral.MustCreate(ctx, k8sClient, app)
		appKey := client.ObjectKeyFromObject(app)
		wlKey := types.NamespacedName{Namespace: ns.Name, Name: workloadsparkapplication.GetWorkloadNameForSparkApplication(app.Name, app.UID)}
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
		var wl kueue.Workload
		gomega.Expect(k8sClient.Get(ctx, wlKey, &wl)).To(gomega.Succeed())
		gomega.Expect(wl.Spec.PodSets[0].Template.Spec.InitContainers).To(gomega.HaveExactElements(gomega.BeComparableTo(*init3)))

		ginkgo.By("reporting the application running and changing only its template CPU request")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, appKey, app)).To(gomega.Succeed())
			g.Expect(ptr.Deref(app.Spec.Suspend, true)).To(gomega.BeFalse())
			app.Status.AppState.State = sparkv1beta2.ApplicationStateRunning
			g.Expect(k8sClient.Status().Update(ctx, app)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, appKey, app)).To(gomega.Succeed())
			app.Spec.Driver.Template.Spec.InitContainers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("4")
			g.Expect(k8sClient.Update(ctx, app)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		expectDriverReservation := func(g gomega.Gomega, key client.ObjectKey, milliCPU int64) {
			ginkgo.GinkgoHelper()
			var current kueue.Workload
			g.Expect(k8sClient.Get(ctx, key, &current)).To(gomega.Succeed())
			g.Expect(current.Status.Conditions).To(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
			g.Expect(current.Status.Admission).NotTo(gomega.BeNil())
			reservedCPU := make(map[kueue.PodSetReference]int64)
			for _, assignment := range current.Status.Admission.PodSetAssignments {
				reservedCPU[assignment.Name] = assignment.ResourceUsage.Cpu().MilliValue()
			}
			g.Expect(reservedCPU).To(gomega.HaveKeyWithValue(kueue.PodSetReference("driver"), milliCPU))
		}

		ginkgo.By("checking the running application keeps its reservation")
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, appKey, app)).To(gomega.Succeed())
			g.Expect(ptr.Deref(app.Spec.Suspend, true)).To(gomega.BeFalse())
			expectDriverReservation(g, wlKey, 3000)
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("admitting a fresh application with the updated template")
		fresh := newApp("fresh-sparkapp", app.Spec.Driver.Template.DeepCopy())
		behavioral.MustCreate(ctx, k8sClient, fresh)
		freshKey := client.ObjectKey{Namespace: ns.Name, Name: workloadsparkapplication.GetWorkloadNameForSparkApplication(fresh.Name, fresh.UID)}
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, freshKey)
		expectDriverReservation(gomega.Default, freshKey, 4000)
	})

	ginkgo.It("Should keep the Workload admitted while the SparkApplication is in SUBMISSION_FAILED", func() {
		ginkgo.By("creating localQueue")
		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)

		ginkgo.By("creating a SparkApplication and waiting for its Workload to be admitted")
		sparkApplication := testingsparkapplication.MakeSparkApplication(jobName, ns.Name).
			Queue(localQueue.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, sparkApplication)
		sparkAppKey := types.NamespacedName{Name: sparkApplication.Name, Namespace: ns.Name}
		wlKey := types.NamespacedName{
			Name:      workloadsparkapplication.GetWorkloadNameForSparkApplication(sparkApplication.Name, sparkApplication.UID),
			Namespace: ns.Name,
		}
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)

		ginkgo.By("setting the SparkApplication state to SUBMISSION_FAILED")
		createdSparkApplication := &sparkv1beta2.SparkApplication{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, sparkAppKey, createdSparkApplication)).Should(gomega.Succeed())
			createdSparkApplication.Status.AppState.State = sparkv1beta2.ApplicationStateFailedSubmission
			g.Expect(k8sClient.Status().Update(ctx, createdSparkApplication)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the Workload stays admitted and is not finished")
		createdWorkload := &kueue.Workload{}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadAdmitted))
			g.Expect(createdWorkload.Status.Conditions).ShouldNot(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())

		ginkgo.By("setting the SparkApplication state to FAILED")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, sparkAppKey, createdSparkApplication)).Should(gomega.Succeed())
			createdSparkApplication.Status.AppState.State = sparkv1beta2.ApplicationStateFailed
			g.Expect(k8sClient.Status().Update(ctx, createdSparkApplication)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the Workload is finished")
		behavioral.ExpectWorkloadToFinish(ctx, k8sClient, wlKey)
	})

	ginkgo.It("Should suspend a SparkApplication without executor instances when its Workload is deactivated", func() {
		ginkgo.By("creating localQueue")
		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)

		ginkgo.By("creating a SparkApplication without executor instances")
		sparkApplication := testingsparkapplication.MakeSparkApplication(jobName, ns.Name).
			Queue(localQueue.Name).
			Obj()
		sparkApplication.Spec.Executor.Instances = nil
		behavioral.MustCreate(ctx, k8sClient, sparkApplication)

		ginkgo.By("checking the SparkApplication is unsuspended")
		sparkAppKey := client.ObjectKeyFromObject(sparkApplication)
		createdSparkApplication := &sparkv1beta2.SparkApplication{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, sparkAppKey, createdSparkApplication)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(createdSparkApplication.Spec.Suspend, true)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("deactivating the Workload")
		wlKey := types.NamespacedName{
			Name:      workloadsparkapplication.GetWorkloadNameForSparkApplication(sparkApplication.Name, sparkApplication.UID),
			Namespace: ns.Name,
		}
		behavioral.DeactivateWorkload(ctx, k8sClient, wlKey)

		ginkgo.By("checking the SparkApplication is suspended and executor instances stay unset")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, sparkAppKey, createdSparkApplication)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(createdSparkApplication.Spec.Suspend, false)).Should(gomega.BeTrue())
			g.Expect(createdSparkApplication.Spec.Executor.Instances).Should(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should keep an executor count edited in sparkConf when it readmits the SparkApplication", func() {
		executorCount := func(wl *kueue.Workload) int32 {
			for _, ps := range wl.Spec.PodSets {
				if ps.Name == "executor" {
					return ps.Count
				}
			}
			return -1
		}

		ginkgo.By("creating localQueue")
		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)

		ginkgo.By("creating a SparkApplication with spark.executor.instances=3 in sparkConf")
		sparkApplication := testingsparkapplication.MakeSparkApplication(jobName, ns.Name).
			Queue(localQueue.Name).
			ExecutorCoreRequest("1500m").
			SparkConf("spark.executor.instances", "3").
			Obj()
		sparkApplication.Spec.Executor.Instances = nil
		behavioral.MustCreate(ctx, k8sClient, sparkApplication)
		sparkAppKey := client.ObjectKeyFromObject(sparkApplication)
		wlKey := types.NamespacedName{
			Name:      workloadsparkapplication.GetWorkloadNameForSparkApplication(sparkApplication.Name, sparkApplication.UID),
			Namespace: ns.Name,
		}

		ginkgo.By("checking the Workload requests 3 executors and is admitted")
		createdWorkload := &kueue.Workload{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(executorCount(createdWorkload)).Should(gomega.Equal(int32(3)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
		admittedUID := createdWorkload.UID

		createdSparkApplication := &sparkv1beta2.SparkApplication{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, sparkAppKey, createdSparkApplication)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(createdSparkApplication.Spec.Suspend, true)).Should(gomega.BeFalse())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("editing spark.executor.instances to 5, more than the ClusterQueue fits")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, sparkAppKey, createdSparkApplication)).Should(gomega.Succeed())
			createdSparkApplication.Spec.SparkConf["spark.executor.instances"] = "5"
			g.Expect(k8sClient.Update(ctx, createdSparkApplication)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the SparkApplication is suspended with the edit kept, and a new Workload requests 5 executors")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, sparkAppKey, createdSparkApplication)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(createdSparkApplication.Spec.Suspend, false)).Should(gomega.BeTrue())
			g.Expect(createdSparkApplication.Spec.Executor.Instances).Should(gomega.BeNil())
			g.Expect(createdSparkApplication.Spec.SparkConf).Should(gomega.HaveKeyWithValue("spark.executor.instances", "5"))
			g.Expect(k8sClient.Get(ctx, wlKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.UID).ShouldNot(gomega.Equal(admittedUID))
			g.Expect(executorCount(createdWorkload)).Should(gomega.Equal(int32(5)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		behavioral.ExpectWorkloadsToBePendingByKeys(ctx, k8sClient, wlKey)

		ginkgo.By("raising the on-demand CPU quota so that the 5 executors fit")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(clusterQueue), clusterQueue)).Should(gomega.Succeed())
			clusterQueue.Spec.ResourceGroups[0].Flavors[1].Resources[0].NominalQuota = resource.MustParse("10")
			g.Expect(k8sClient.Update(ctx, clusterQueue)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the SparkApplication is readmitted with the edited count, and executor instances stay unset")
		behavioral.ExpectWorkloadsToBeAdmittedByKeys(ctx, k8sClient, wlKey)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, sparkAppKey, createdSparkApplication)).Should(gomega.Succeed())
			g.Expect(ptr.Deref(createdSparkApplication.Spec.Suspend, true)).Should(gomega.BeFalse())
			g.Expect(createdSparkApplication.Spec.Executor.Instances).Should(gomega.BeNil())
			g.Expect(k8sClient.Get(ctx, wlKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(executorCount(createdWorkload)).Should(gomega.Equal(int32(5)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})

var _ = ginkgo.Describe("SparkApplication controller with TopologyAwareScheduling", ginkgo.Label("job:sparkapplication", "area:jobs", "feature:tas"), func() {
	const (
		nodeGroupLabel = "node-group"
	)

	var (
		ns           *corev1.Namespace
		nodes        []corev1.Node
		topology     *kueue.Topology
		tasFlavor    *kueue.ResourceFlavor
		clusterQueue *kueue.ClusterQueue
		localQueue   *kueue.LocalQueue
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerAndSchedulerSetup(true))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-sparkapplication-")

		nodes = []corev1.Node{
			*testingnode.MakeNode("b1r1").
				Label(nodeGroupLabel, "tas").
				Label(utiltesting.DefaultBlockTopologyLevel, "b1").
				Label(utiltesting.DefaultRackTopologyLevel, "r1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
					corev1.ResourcePods:   resource.MustParse("10"),
				}).
				Ready().
				Obj(),
		}
		integration.CreateNodesWithStatus(ctx, k8sClient, nodes)

		topology = utiltestingapi.MakeDefaultTwoLevelTopology("default")
		behavioral.MustCreate(ctx, k8sClient, topology)

		tasFlavor = utiltestingapi.MakeResourceFlavor("tas-flavor").
			NodeLabel(nodeGroupLabel, "tas").
			TopologyName("default").Obj()
		behavioral.MustCreate(ctx, k8sClient, tasFlavor)

		clusterQueue = utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).
				Resource(corev1.ResourceCPU, "5").
				Resource(corev1.ResourceMemory, "5Gi").
				Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, clusterQueue)
		behavioral.ExpectClusterQueuesToBeActive(ctx, k8sClient, clusterQueue)

		localQueue = utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
		behavioral.MustCreate(ctx, k8sClient, localQueue)
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueue, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, tasFlavor, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, topology, true)
		for _, node := range nodes {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, &node, true)
		}
	})

	ginkgo.It("should admit workload which fits in a required topology domain", func() {
		sparkApplication := testingsparkapplication.MakeSparkApplication("sparkapplication", ns.Name).
			DriverAnnotation(kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultRackTopologyLevel).
			ExecutorAnnotation(kueue.PodSetPreferredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
			DriverCoreRequest("100m").
			ExecutorCoreRequest("100m").
			ExecutorInstances(1).
			Queue(localQueue.Name).
			Obj()

		ginkgo.By("creating a SparkApplication", func() {
			behavioral.MustCreate(ctx, k8sClient, sparkApplication)
		})

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadsparkapplication.GetWorkloadNameForSparkApplication(sparkApplication.Name, sparkApplication.UID), Namespace: ns.Name}

		ginkgo.By("verify the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).Should(gomega.BeComparableTo([]kueue.PodSet{
					{
						Name:  kueue.NewPodSetReference("driver"),
						Count: 1,
						TopologyRequest: &kueue.PodSetTopologyRequest{
							Required: new(utiltesting.DefaultRackTopologyLevel),
						},
					},
					{
						Name:  kueue.NewPodSetReference("executor"),
						Count: 1,
						TopologyRequest: &kueue.PodSetTopologyRequest{
							Preferred: new(utiltesting.DefaultBlockTopologyLevel),
						},
					},
				}, cmpopts.IgnoreFields(kueue.PodSet{}, "Template")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("verify the workload is admitted", func() {
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
		})

		ginkgo.By("verify admission for the workload", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Status.Admission).ShouldNot(gomega.BeNil())
				g.Expect(wl.Status.Admission.PodSetAssignments).Should(gomega.HaveLen(2))
				g.Expect(wl.Status.Admission.PodSetAssignments[0].TopologyAssignment).Should(gomega.BeComparableTo(
					tas.V1Beta2From(&tas.TopologyAssignment{
						Levels:  []string{utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultRackTopologyLevel},
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"b1", "r1"}}},
					}),
				))
				g.Expect(wl.Status.Admission.PodSetAssignments[1].TopologyAssignment).Should(gomega.BeComparableTo(
					tas.V1Beta2From(&tas.TopologyAssignment{
						Levels:  []string{utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultRackTopologyLevel},
						Domains: []tas.TopologyDomainAssignment{{Count: 1, Values: []string{"b1", "r1"}}},
					}),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
