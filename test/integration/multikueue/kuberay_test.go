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
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/multikueue"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloadraycluster "sigs.k8s.io/kueue/pkg/controller/jobs/raycluster"
	workloadrayjob "sigs.k8s.io/kueue/pkg/controller/jobs/rayjob"
	workloadrayservice "sigs.k8s.io/kueue/pkg/controller/jobs/rayservice"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingraycluster "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	testingrayjob "sigs.k8s.io/kueue/pkg/util/testingjobs/rayjob"
	testingrayservice "sigs.k8s.io/kueue/pkg/util/testingjobs/rayservice"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("MultiKueue Kuberay", ginkgo.Label("area:multikueue", "feature:multikueue"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	var f *multiKueueFixture

	ginkgo.BeforeAll(func() {
		managerTestCluster.fwk.StartManagerForSpec(managerTestCluster.ctx, managerTestCluster.cfg, func(ctx context.Context, mgr manager.Manager) {
			managerAndMultiKueueSetup(ctx, mgr, 2*time.Second, defaultEnabledIntegrations, config.MultiKueueDispatcherModeAllAtOnce,
				multikueue.WithWorkerLostTimeout(time.Minute))
		})
	})

	ginkgo.BeforeEach(func() {
		f = setupMultiKueueFixture()
	})

	ginkgo.AfterEach(func() {
		f.teardown()
	})

	ginkgo.It("Should run a RayJob on worker if admitted", func() {
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
			utiltestingapi.MakePodSetAssignment("head").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
			utiltestingapi.MakePodSetAssignment("workers-group-0").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
		)
		rayjob := testingrayjob.MakeJob("rayjob1", f.managerNs.Name).
			WithSubmissionMode(rayv1.InteractiveMode).
			Queue(f.managerLq.Name).
			WithHistoryServerOptions(&rayv1.HistoryServerOptions{
				CollectorOptions: &rayv1.CollectorOptions{
					Image: new("quay.io/kuberay/collector:v1.7.0"),
				},
			}).
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, rayjob)
		wlLookupKey := types.NamespacedName{Name: workloadrayjob.GetWorkloadNameForRayJob(rayjob.Name, rayjob.UID), Namespace: f.managerNs.Name}
		integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, wlLookupKey, admission.Obj())

		admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, wlLookupKey, admission)

		ginkgo.By("propagating history server options to the worker RayJob", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdRayJob := rayv1.RayJob{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayjob), &createdRayJob)).To(gomega.Succeed())
				g.Expect(createdRayJob.Spec.RayClusterSpec.HistoryServerOptions).To(gomega.Equal(rayjob.Spec.RayClusterSpec.HistoryServerOptions))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("changing the status of the RayJob in the worker, updates the manager's RayJob status", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdRayJob := rayv1.RayJob{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayjob), &createdRayJob)).To(gomega.Succeed())
				createdRayJob.Status.JobDeploymentStatus = rayv1.JobDeploymentStatusRunning
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, &createdRayJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				createdRayJob := rayv1.RayJob{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(rayjob), &createdRayJob)).To(gomega.Succeed())
				g.Expect(createdRayJob.Status.JobDeploymentStatus).To(gomega.Equal(rayv1.JobDeploymentStatusRunning))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("finishing the worker RayJob, the manager's wl is marked as finished and the worker2 wl removed", func() {
			finishJobReason := ""
			gomega.Eventually(func(g gomega.Gomega) {
				createdRayJob := rayv1.RayJob{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayjob), &createdRayJob)).To(gomega.Succeed())
				createdRayJob.Status.JobStatus = rayv1.JobStatusSucceeded
				createdRayJob.Status.JobDeploymentStatus = rayv1.JobDeploymentStatusComplete
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, &createdRayJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			waitForWorkloadToFinishAndRemoteWorkloadToBeDeleted(wlLookupKey, finishJobReason)
		})
	})

	ginkgo.It("Should reverse sync an autoscaling RayJob when its child RayCluster changes", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.MultiKueueRayInTreeAutoscaling, true)

		admission := func(workerCount int32) *utiltestingapi.AdmissionWrapper {
			return utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
				utiltestingapi.MakePodSetAssignment("head").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
				utiltestingapi.MakePodSetAssignment("workers-group-0").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Count(workerCount).Obj(),
			)
		}
		getWorkload := func(g gomega.Gomega, clnt client.Client, key types.NamespacedName) *kueue.Workload {
			ginkgo.GinkgoHelper()
			wl := &kueue.Workload{}
			g.Expect(clnt.Get(managerTestCluster.ctx, key, wl)).To(gomega.Succeed())
			return wl
		}

		rayJob := testingrayjob.MakeJob("autoscaling-rayjob", f.managerNs.Name).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(f.managerLq.Name).
			WithSubmissionMode(rayv1.InteractiveMode).
			EnableInTreeAutoscaling().
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, rayJob)

		var originWorkload *kueue.Workload
		var originSliceKey types.NamespacedName
		ginkgo.By("admitting the initial RayJob slice on worker2", func() {
			originWorkload = &behavioral.ExpectWorkloadsInNamespace(managerTestCluster.ctx, managerTestCluster.client, rayJob.Namespace, 1)[0]
			originSliceKey = client.ObjectKeyFromObject(originWorkload)
			admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, originSliceKey, admission(1))
		})

		remoteRayJob := &rayv1.RayJob{}
		ginkgo.By("creating the child RayCluster as KubeRay would", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayJob), remoteRayJob)).To(gomega.Succeed())
				g.Expect(remoteRayJob.Spec.Suspend).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			child := &rayv1.RayCluster{
				Name:            "autoscaling-rayjob-child",
				Namespace:       remoteRayJob.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(remoteRayJob, rayv1.GroupVersion.WithKind("RayJob"))},
				Spec:            *remoteRayJob.Spec.RayClusterSpec.DeepCopy(),
			}
			child.Spec.Suspend = new(false)
			jobframework.SetMultiKueueMeta(child, originSliceKey.Name, remoteRayJob.Labels[kueue.MultiKueueOriginLabel])
			behavioral.MustCreate(worker2TestCluster.ctx, worker2TestCluster.client, child)

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayJob), remoteRayJob)).To(gomega.Succeed())
				remoteRayJob.Status.RayClusterName = child.Name
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, remoteRayJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				updatedRayJob := &rayv1.RayJob{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(rayJob), updatedRayJob)).To(gomega.Succeed())
				g.Expect(updatedRayJob.Annotations).To(gomega.HaveKeyWithValue(
					workloadraycluster.RayClusterPodsetReplicaSizesAnnotation,
					`[{"name":"workers-group-0","count":1}]`,
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("scaling the child RayCluster to create the first replacement slice", func() {
			child := &rayv1.RayCluster{}
			childKey := types.NamespacedName{Name: remoteRayJob.Status.RayClusterName, Namespace: remoteRayJob.Namespace}
			gomega.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, childKey, child)).To(gomega.Succeed())
			child.Spec.WorkerGroupSpecs[0].Replicas = new(int32(2))
			gomega.Expect(worker2TestCluster.client.Update(worker2TestCluster.ctx, child)).To(gomega.Succeed())
		})

		var activeSliceKey types.NamespacedName
		ginkgo.By("admitting the replacement created by the first child scale-up", func() {
			activeSliceKey = client.ObjectKeyFromObject(behavioral.ExpectNewWorkloadSlice(managerTestCluster.ctx, managerTestCluster.client, originWorkload))

			originSlice := getWorkload(gomega.Default, managerTestCluster.client, originSliceKey)
			gomega.Eventually(func(g gomega.Gomega) {
				activeSlice := getWorkload(g, managerTestCluster.client, activeSliceKey)
				activeSlice.Status.ClusterName = originSlice.Status.ClusterName
				g.Expect(managerTestCluster.client.Status().Update(managerTestCluster.ctx, activeSlice)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, activeSliceKey, admission(2).Obj())

			gomega.Eventually(func(g gomega.Gomega) {
				getWorkload(g, worker2TestCluster.client, activeSliceKey)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetQuotaReservation(worker2TestCluster.ctx, worker2TestCluster.client, activeSliceKey, admission(2).Obj())
			behavioral.ExpectAdmissionCheckStateWithMessage(managerTestCluster.ctx, managerTestCluster.client, activeSliceKey,
				f.multiKueueAC.Name, kueue.CheckStateReady, `The workload was admitted on "worker2"`)

			gomega.Eventually(func(g gomega.Gomega) {
				originSlice := getWorkload(g, managerTestCluster.client, originSliceKey)
				finished := apimeta.FindStatusCondition(originSlice.Status.Conditions, kueue.WorkloadFinished)
				g.Expect(finished).NotTo(gomega.BeNil())
				g.Expect(finished.Status).To(gomega.Equal(metav1.ConditionTrue))
				g.Expect(finished.Reason).To(gomega.Equal(kueue.WorkloadSliceReplaced))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayJob), remoteRayJob)).To(gomega.Succeed())
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteRayJob)).To(gomega.Equal(activeSliceKey.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("updating only the child RayCluster, which still references the finished origin slice", func() {
			child := &rayv1.RayCluster{}
			childKey := types.NamespacedName{Name: remoteRayJob.Status.RayClusterName, Namespace: remoteRayJob.Namespace}
			gomega.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, childKey, child)).To(gomega.Succeed())
			gomega.Expect(jobframework.PrebuiltWorkloadNameFor(child)).To(gomega.Equal(originSliceKey.Name))
			child.Spec.WorkerGroupSpecs[0].Replicas = new(int32(3))
			gomega.Expect(worker2TestCluster.client.Update(worker2TestCluster.ctx, child)).To(gomega.Succeed())
		})

		ginkgo.By("observing the child event reverse sync through the active slice", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				updatedRayJob := &rayv1.RayJob{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(rayJob), updatedRayJob)).To(gomega.Succeed())
				g.Expect(updatedRayJob.Annotations).To(gomega.HaveKeyWithValue(
					workloadraycluster.RayClusterPodsetReplicaSizesAnnotation,
					`[{"name":"workers-group-0","count":3}]`,
				))

				workloads := &kueue.WorkloadList{}
				g.Expect(managerTestCluster.client.List(managerTestCluster.ctx, workloads, client.InNamespace(rayJob.Namespace))).To(gomega.Succeed())
				g.Expect(workloads.Items).To(gomega.HaveLen(3))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should propagate terminal RayJob status from a replaced slice while worker quota is pending", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlices, true)
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.MultiKueueRayInTreeAutoscaling, true)

		admission := func(workerCount int32) *utiltestingapi.AdmissionWrapper {
			return utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
				utiltestingapi.MakePodSetAssignment("head").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
				utiltestingapi.MakePodSetAssignment("workers-group-0").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Count(workerCount).Obj(),
				utiltestingapi.MakePodSetAssignment("submitter").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
			)
		}
		rayJob := testingrayjob.MakeJob("autoscaling-rayjob-pending-replacement", f.managerNs.Name).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(f.managerLq.Name).
			WithSubmissionMode(rayv1.K8sJobMode).
			EnableInTreeAutoscaling().
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, rayJob)
		jobKey := client.ObjectKeyFromObject(rayJob)
		initial := &behavioral.ExpectWorkloadsInNamespace(managerTestCluster.ctx, managerTestCluster.client, rayJob.Namespace, 1)[0]
		initialKey := client.ObjectKeyFromObject(initial)
		admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, initialKey, admission(1))

		childKey := types.NamespacedName{Name: "autoscaling-rayjob-pending-replacement-child", Namespace: rayJob.Namespace}
		ginkgo.By("simulating a KubeRay child cluster and worker-side scale-up", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remote := &rayv1.RayJob{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, jobKey, remote)).To(gomega.Succeed())
				g.Expect(remote.Spec.Suspend).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			remote := &rayv1.RayJob{}
			gomega.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, jobKey, remote)).To(gomega.Succeed())
			child := &rayv1.RayCluster{
				Name:            childKey.Name,
				Namespace:       childKey.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(remote, rayv1.GroupVersion.WithKind("RayJob"))},
				Spec:            *remote.Spec.RayClusterSpec.DeepCopy(),
			}
			child.Spec.Suspend = new(false)
			jobframework.SetMultiKueueMeta(child, initialKey.Name, remote.Labels[kueue.MultiKueueOriginLabel])
			behavioral.MustCreate(worker2TestCluster.ctx, worker2TestCluster.client, child)
			gomega.Eventually(func(g gomega.Gomega) {
				remote := &rayv1.RayJob{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, jobKey, remote)).To(gomega.Succeed())
				remote.Status.RayClusterName = childKey.Name
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, remote)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				managerJob := &rayv1.RayJob{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, jobKey, managerJob)).To(gomega.Succeed())
				g.Expect(managerJob.Annotations).To(gomega.HaveKeyWithValue(
					workloadraycluster.RayClusterPodsetReplicaSizesAnnotation,
					`[{"name":"workers-group-0","count":1}]`))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				child := &rayv1.RayCluster{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, childKey, child)).To(gomega.Succeed())
				child.Spec.WorkerGroupSpecs[0].Replicas = new(int32(2))
				g.Expect(worker2TestCluster.client.Update(worker2TestCluster.ctx, child)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		replacementKey := client.ObjectKeyFromObject(behavioral.ExpectNewWorkloadSlice(
			managerTestCluster.ctx, managerTestCluster.client, initial))
		ginkgo.By("reserving replacement quota only on the manager", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				old := &kueue.Workload{}
				next := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, initialKey, old)).To(gomega.Succeed())
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, replacementKey, next)).To(gomega.Succeed())
				next.Status.ClusterName = old.Status.ClusterName
				g.Expect(managerTestCluster.client.Status().Update(managerTestCluster.ctx, next)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, replacementKey, admission(2).Obj())
			// Intentionally do not reserve worker quota for the replacement.
			gomega.Eventually(func(g gomega.Gomega) {
				old := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, initialKey, old)).To(gomega.Succeed())
				finished := apimeta.FindStatusCondition(old.Status.Conditions, kueue.WorkloadFinished)
				g.Expect(finished).NotTo(gomega.BeNil())
				g.Expect(finished.Status).To(gomega.Equal(metav1.ConditionTrue))
				g.Expect(finished.Reason).To(gomega.Equal(kueue.WorkloadSliceReplaced))

				workerNext := &kueue.Workload{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, replacementKey, workerNext)).To(gomega.Succeed())
				g.Expect(workerNext.Status.Admission).To(gomega.BeNil())
				remote := &rayv1.RayJob{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, jobKey, remote)).To(gomega.Succeed())
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remote)).To(gomega.Equal(initialKey.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("completing the worker RayJob without granting any replacement worker quota", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remote := &rayv1.RayJob{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, jobKey, remote)).To(gomega.Succeed())
				remote.Status.JobStatus = rayv1.JobStatusSucceeded
				remote.Status.JobDeploymentStatus = rayv1.JobDeploymentStatusComplete
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, remote)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				managerJob := &rayv1.RayJob{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, jobKey, managerJob)).To(gomega.Succeed())
				g.Expect(managerJob.Status.JobStatus).To(gomega.Equal(rayv1.JobStatusSucceeded))
				g.Expect(managerJob.Status.JobDeploymentStatus).To(gomega.Equal(rayv1.JobDeploymentStatusComplete))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
		ginkgo.By("finishing the replacement and cleaning up the worker RayJob without additional worker quota", func() {
			waitForWorkloadToFinishAndRemoteWorkloadToBeDeleted(replacementKey, "")
			behavioral.ExpectObjectToBeDeleted(worker2TestCluster.ctx, worker2TestCluster.client, rayJob, false)
		})
	})

	ginkgo.It("Should finish a replaced slice on the worker when the scheduler failed to", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.MultiKueueRayInTreeAutoscaling, true)

		admission := func(workerCount int32) *utiltestingapi.AdmissionWrapper {
			return utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
				utiltestingapi.MakePodSetAssignment("head").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
				utiltestingapi.MakePodSetAssignment("workers-group-0").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Count(workerCount).Obj(),
				utiltestingapi.MakePodSetAssignment("submitter").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
			)
		}

		rayJob := testingrayjob.MakeJob("autoscaling-rayjob-missed-finish", f.managerNs.Name).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(f.managerLq.Name).
			WithSubmissionMode(rayv1.K8sJobMode).
			EnableInTreeAutoscaling().
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, rayJob)

		var originWorkload *kueue.Workload
		var originSliceKey types.NamespacedName
		ginkgo.By("admitting the initial RayJob slice on worker2", func() {
			originWorkload = &behavioral.ExpectWorkloadsInNamespace(managerTestCluster.ctx, managerTestCluster.client, rayJob.Namespace, 1)[0]
			originSliceKey = client.ObjectKeyFromObject(originWorkload)
			admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, originSliceKey, admission(1))
		})

		remoteRayJob := &rayv1.RayJob{}
		childKey := types.NamespacedName{Name: "autoscaling-rayjob-missed-finish-child", Namespace: rayJob.Namespace}
		ginkgo.By("creating the child RayCluster on worker2 as KubeRay would", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayJob), remoteRayJob)).To(gomega.Succeed())
				g.Expect(remoteRayJob.Spec.Suspend).To(gomega.BeFalse())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			child := &rayv1.RayCluster{
				Name:            childKey.Name,
				Namespace:       childKey.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(remoteRayJob, rayv1.GroupVersion.WithKind("RayJob"))},
				Spec:            *remoteRayJob.Spec.RayClusterSpec.DeepCopy(),
			}
			child.Spec.Suspend = new(false)
			jobframework.SetMultiKueueMeta(child, originSliceKey.Name, remoteRayJob.Labels[kueue.MultiKueueOriginLabel])
			behavioral.MustCreate(worker2TestCluster.ctx, worker2TestCluster.client, child)

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayJob), remoteRayJob)).To(gomega.Succeed())
				remoteRayJob.Status.RayClusterName = child.Name
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, remoteRayJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("autoscaling the child RayCluster on worker2 to create a replacement slice", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				child := &rayv1.RayCluster{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, childKey, child)).To(gomega.Succeed())
				child.Spec.WorkerGroupSpecs[0].Replicas = new(int32(2))
				g.Expect(worker2TestCluster.client.Update(worker2TestCluster.ctx, child)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		var replacementSliceKey types.NamespacedName
		ginkgo.By("observing the replacement slice in the manager cluster", func() {
			replacementSliceKey = client.ObjectKeyFromObject(behavioral.ExpectNewWorkloadSlice(managerTestCluster.ctx, managerTestCluster.client, originWorkload))
		})

		reserveReplacement := func(ctx context.Context, c client.Client) {
			gomega.Eventually(func(g gomega.Gomega) {
				replacement := &kueue.Workload{}
				g.Expect(c.Get(ctx, replacementSliceKey, replacement)).To(gomega.Succeed())
				g.Expect(workloadpatching.PatchAdmissionStatus(ctx, c, replacement, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
					workload.SetQuotaReservation(wl, admission(2).Obj(), behavioral.RealClock)
					wl.Status.Replaces = &kueue.WorkloadReplacement{Name: originSliceKey.Name}
					return true, nil
				})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		// This suite does not run a scheduler, so emulate its atomic admission and
		// replacement commitment while deliberately leaving the predecessor unfinished.
		ginkgo.By("emulating the scheduler admitting the replacement slice on the manager cluster", func() {
			originSlice := &kueue.Workload{}
			gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, originSliceKey, originSlice)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				replacement := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, replacementSliceKey, replacement)).To(gomega.Succeed())
				replacement.Status.ClusterName = originSlice.Status.ClusterName
				g.Expect(managerTestCluster.client.Status().Update(managerTestCluster.ctx, replacement)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			reserveReplacement(managerTestCluster.ctx, managerTestCluster.client)
		})

		ginkgo.By("observing the replacement slice in the worker2 cluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, replacementSliceKey, &kueue.Workload{})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		// The scheduler admits the replacement, but its attempt to finish the origin slice fails,
		// so the origin slice is left unfinished on the worker.
		ginkgo.By("emulating the scheduler admitting the replacement slice on worker2 without finishing the origin slice", func() {
			reserveReplacement(worker2TestCluster.ctx, worker2TestCluster.client)
		})

		ginkgo.By("observing the job reconciler finish the origin slice on worker2", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				originSlice := &kueue.Workload{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, originSliceKey, originSlice)).To(gomega.Succeed())
				finished := apimeta.FindStatusCondition(originSlice.Status.Conditions, kueue.WorkloadFinished)
				g.Expect(finished).NotTo(gomega.BeNil())
				g.Expect(finished.Status).To(gomega.Equal(metav1.ConditionTrue))
				g.Expect(finished.Reason).To(gomega.Equal(kueue.WorkloadSliceReplaced))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("observing the replacement slice and the remote objects are kept on worker2", func() {
			gomega.Consistently(func(g gomega.Gomega) {
				replacement := &kueue.Workload{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, replacementSliceKey, replacement)).To(gomega.Succeed())
				g.Expect(apimeta.IsStatusConditionTrue(replacement.Status.Conditions, kueue.WorkloadFinished)).To(gomega.BeFalse())
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayJob), &rayv1.RayJob{})).To(gomega.Succeed())
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, childKey, &rayv1.RayCluster{})).To(gomega.Succeed())
			}, behavioral.ShortConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should not repoint a remote RayCluster back onto a replaced slice", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.MultiKueueRayInTreeAutoscaling, true)

		admission := func(workerCount int32) *utiltestingapi.AdmissionWrapper {
			return utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
				utiltestingapi.MakePodSetAssignment("head").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
				utiltestingapi.MakePodSetAssignment("workers-group-0").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Count(workerCount).Obj(),
			)
		}
		remotePointer := func(g gomega.Gomega, key types.NamespacedName) string {
			remote := &rayv1.RayCluster{}
			g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, key, remote)).To(gomega.Succeed())
			return jobframework.PrebuiltWorkloadNameFor(remote)
		}

		rayCluster := testingraycluster.MakeCluster("autoscaling-raycluster-backward", f.managerNs.Name).
			SetAnnotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			Queue(f.managerLq.Name).
			WithEnableAutoscaling(new(true)).
			FirstWorkerGroupReplicas(1, 1, 5).
			Obj()
		rayClusterKey := client.ObjectKeyFromObject(rayCluster)
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, rayCluster)

		var originWorkload *kueue.Workload
		var originSliceKey types.NamespacedName
		ginkgo.By("admitting the initial RayCluster slice on worker2", func() {
			originWorkload = &behavioral.ExpectWorkloadsInNamespace(managerTestCluster.ctx, managerTestCluster.client, rayCluster.Namespace, 1)[0]
			originSliceKey = client.ObjectKeyFromObject(originWorkload)
			admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, originSliceKey, admission(1))
		})

		// This suite does not run a scheduler. The scheduler finishes the origin slice in a
		// separate write after admitting its replacement; reject that write on the manager
		// cluster so the origin slice stays unfinished there, as when the write fails.
		var binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
		ginkgo.By("rejecting writes that finish the origin slice in the manager cluster", func() {
			policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
				Name: "reject-finishing-" + originSliceKey.Name,
				Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
					FailurePolicy: new(admissionregistrationv1.Fail),
					MatchConstraints: &admissionregistrationv1.MatchResources{
						ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
							Operations:  []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
							APIGroups:   []string{kueue.SchemeGroupVersion.Group},
							APIVersions: []string{"*"},
							Resources:   []string{"workloads/status"},
						}},
					},
					MatchConditions: []admissionregistrationv1.MatchCondition{{
						Name:       "origin-slice",
						Expression: "object.metadata.namespace == '" + originSliceKey.Namespace + "' && object.metadata.name == '" + originSliceKey.Name + "'",
					}},
					Validations: []admissionregistrationv1.Validation{{
						Expression: "!(has(object.status.conditions) && object.status.conditions.exists(c, c.type == 'Finished' && c.status == 'True'))",
						Message:    "finishing the origin slice is rejected by the test",
					}},
				},
			}
			binding = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
				Name: policy.Name,
				Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName:        policy.Name,
					ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
				},
			}
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, policy)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, policy, true)
			})
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, binding)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, binding, true)
			})

			gomega.Eventually(func(g gomega.Gomega) {
				originSlice := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, originSliceKey, originSlice)).To(gomega.Succeed())
				apimeta.SetStatusCondition(&originSlice.Status.Conditions, metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadSliceReplaced,
					Message: "dry run",
				})
				err := managerTestCluster.client.Status().Update(managerTestCluster.ctx, originSlice, client.DryRunAll)
				g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("finishing the origin slice is rejected by the test")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("autoscaling the RayCluster on worker2 to create a replacement slice", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				remote := &rayv1.RayCluster{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, rayClusterKey, remote)).To(gomega.Succeed())
				remote.Spec.WorkerGroupSpecs[0].Replicas = new(int32(2))
				g.Expect(worker2TestCluster.client.Update(worker2TestCluster.ctx, remote)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		var replacementSliceKey types.NamespacedName
		reserveReplacement := func(ctx context.Context, c client.Client) {
			gomega.Eventually(func(g gomega.Gomega) {
				replacement := &kueue.Workload{}
				g.Expect(c.Get(ctx, replacementSliceKey, replacement)).To(gomega.Succeed())
				g.Expect(workloadpatching.PatchAdmissionStatus(ctx, c, replacement, behavioral.RealClock, func(wl *kueue.Workload) (bool, error) {
					workload.SetQuotaReservation(wl, admission(2).Obj(), behavioral.RealClock)
					wl.Status.Replaces = &kueue.WorkloadReplacement{Name: originSliceKey.Name}
					return true, nil
				})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.By("emulating the scheduler admitting the replacement slice on the manager cluster", func() {
			replacementSliceKey = client.ObjectKeyFromObject(behavioral.ExpectNewWorkloadSlice(managerTestCluster.ctx, managerTestCluster.client, originWorkload))
			originSlice := &kueue.Workload{}
			gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, originSliceKey, originSlice)).To(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				replacement := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, replacementSliceKey, replacement)).To(gomega.Succeed())
				replacement.Status.ClusterName = originSlice.Status.ClusterName
				g.Expect(managerTestCluster.client.Status().Update(managerTestCluster.ctx, replacement)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			reserveReplacement(managerTestCluster.ctx, managerTestCluster.client)
		})

		ginkgo.By("emulating the scheduler admitting the replacement slice on worker2", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, replacementSliceKey, &kueue.Workload{})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			reserveReplacement(worker2TestCluster.ctx, worker2TestCluster.client)
			behavioral.ExpectAdmissionCheckStateWithMessage(managerTestCluster.ctx, managerTestCluster.client, replacementSliceKey,
				f.multiKueueAC.Name, kueue.CheckStateReady, `The workload was admitted on "worker2"`)
		})

		ginkgo.By("observing the origin slice finished on worker2 but not on the manager cluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				originSlice := &kueue.Workload{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, originSliceKey, originSlice)).To(gomega.Succeed())
				g.Expect(workloadslicing.IsReplaced(originSlice.Status)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			originSlice := &kueue.Workload{}
			gomega.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, originSliceKey, originSlice)).To(gomega.Succeed())
			gomega.Expect(apimeta.IsStatusConditionTrue(originSlice.Status.Conditions, kueue.WorkloadFinished)).To(gomega.BeFalse())
		})

		ginkgo.By("observing the remote RayCluster repointed onto the replacement slice and kept there", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(remotePointer(g, rayClusterKey)).To(gomega.Equal(replacementSliceKey.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(remotePointer(g, rayClusterKey)).To(gomega.Equal(replacementSliceKey.Name))
			}, behavioral.LongConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("allowing the origin slice to finish, the remote RayCluster stays on the replacement slice", func() {
			behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, binding, true)
			gomega.Eventually(func(g gomega.Gomega) {
				originSlice := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, originSliceKey, originSlice)).To(gomega.Succeed())
				g.Expect(workloadslicing.IsReplaced(originSlice.Status)).To(gomega.BeTrue())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(remotePointer(g, rayClusterKey)).To(gomega.Equal(replacementSliceKey.Name))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should run a RayCluster on worker if admitted", func() {
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
			utiltestingapi.MakePodSetAssignment("head").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
			utiltestingapi.MakePodSetAssignment("workers-group-0").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
		)
		raycluster := testingraycluster.MakeCluster("raycluster1", f.managerNs.Name).
			Queue(f.managerLq.Name).
			WithHistoryServerOptions(&rayv1.HistoryServerOptions{
				CollectorOptions: &rayv1.CollectorOptions{
					Image: new("quay.io/kuberay/collector:v1.7.0"),
				},
			}).
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, raycluster)
		wlLookupKey := types.NamespacedName{Name: workloadraycluster.GetWorkloadNameForRayCluster(raycluster.Name, raycluster.UID), Namespace: f.managerNs.Name}
		integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, wlLookupKey, admission.Obj())

		admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, wlLookupKey, admission)

		ginkgo.By("propagating history server options to the worker RayCluster", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdRayCluster := rayv1.RayCluster{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(raycluster), &createdRayCluster)).To(gomega.Succeed())
				g.Expect(createdRayCluster.Spec.HistoryServerOptions).To(gomega.Equal(raycluster.Spec.HistoryServerOptions))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("changing the status of the RayCluster in the worker, updates the manager's RayCluster status", func() {
			createdRayCluster := rayv1.RayCluster{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(raycluster), &createdRayCluster)).To(gomega.Succeed())
				createdRayCluster.Status.DesiredWorkerReplicas = 1
				createdRayCluster.Status.ReadyWorkerReplicas = 1
				createdRayCluster.Status.AvailableWorkerReplicas = 1
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, &createdRayCluster)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(raycluster), &createdRayCluster)).To(gomega.Succeed())
				g.Expect(createdRayCluster.Status.DesiredWorkerReplicas).To(gomega.Equal(int32(1)))
				g.Expect(createdRayCluster.Status.ReadyWorkerReplicas).To(gomega.Equal(int32(1)))
				g.Expect(createdRayCluster.Status.AvailableWorkerReplicas).To(gomega.Equal(int32(1)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should forward a serveConfigV2 update to the RayService on the worker if admitted", func() {
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
			utiltestingapi.MakePodSetAssignment("head").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
			utiltestingapi.MakePodSetAssignment("workers-group-0").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
		)
		rayService := testingrayservice.MakeService("rayservice1", f.managerNs.Name).
			Queue(f.managerLq.Name).
			UpgradeStrategy(rayv1.RayServiceUpgradeNone).
			WithServeConfigV2("serve-config-v1").
			WithHistoryServerOptions(&rayv1.HistoryServerOptions{
				CollectorOptions: &rayv1.CollectorOptions{
					Image: new("quay.io/kuberay/collector:v1.7.0"),
				},
			}).
			Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, rayService)
		wlLookupKey := types.NamespacedName{Name: workloadrayservice.GetWorkloadNameForRayService(rayService.Name, rayService.UID), Namespace: f.managerNs.Name}
		integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, wlLookupKey, admission.Obj())

		admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, wlLookupKey, admission)

		ginkgo.By("checking the remote RayService is created with the initial serveConfigV2", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdRayService := rayv1.RayService{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayService), &createdRayService)).To(gomega.Succeed())
				g.Expect(createdRayService.Spec.ServeConfigV2).To(gomega.Equal("serve-config-v1"))
				g.Expect(createdRayService.Spec.RayClusterSpec.HistoryServerOptions).To(gomega.Equal(rayService.Spec.RayClusterSpec.HistoryServerOptions))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("updating serveConfigV2 on the manager, the change is forwarded to the remote RayService", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdRayService := rayv1.RayService{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(rayService), &createdRayService)).To(gomega.Succeed())
				createdRayService.Spec.ServeConfigV2 = "serve-config-v2"
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, &createdRayService)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				createdRayService := rayv1.RayService{}
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(rayService), &createdRayService)).To(gomega.Succeed())
				g.Expect(createdRayService.Spec.ServeConfigV2).To(gomega.Equal("serve-config-v2"))
				g.Expect(createdRayService.Spec.RayClusterSpec.HistoryServerOptions).To(gomega.Equal(rayService.Spec.RayClusterSpec.HistoryServerOptions))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
	ginkgo.It("Should apply Serve updates in place and reflect subsequent RayService autoscaling", func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.MultiKueueRayInTreeAutoscaling, true)

		admission := func(workerCount int32) *utiltestingapi.AdmissionWrapper {
			return utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(f.managerCq.Name)).PodSets(
				utiltestingapi.MakePodSetAssignment("head").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj(),
				utiltestingapi.MakePodSetAssignment("workers-group-0").Flavor(corev1.ResourceCPU, multikueueTestFlavor).Count(workerCount).Obj(),
			)
		}
		rayService := testingrayservice.MakeService("autoscaling-rayservice", f.managerNs.Name).
			Queue(f.managerLq.Name).
			Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
			EnableInTreeAutoscaling().
			UpgradeStrategy(rayv1.RayServiceUpgradeNone).
			WithServeConfigV2("serve-config-v1").Obj()
		behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, rayService)
		initialSlice := &behavioral.ExpectWorkloadsInNamespace(managerTestCluster.ctx, managerTestCluster.client, rayService.Namespace, 1)[0]
		initialSliceKey := client.ObjectKeyFromObject(initialSlice)
		admitWorkloadAndCheckWorkerCopies(f.multiKueueAC.Name, initialSliceKey, admission(1))

		remoteService := &rayv1.RayService{}
		serviceKey := client.ObjectKeyFromObject(rayService)
		gomega.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, serviceKey, remoteService)).To(gomega.Succeed())
		remoteUID := remoteService.UID
		child := &rayv1.RayCluster{
			Name:            "active-rayservice-cluster",
			Namespace:       remoteService.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(remoteService, rayv1.GroupVersion.WithKind("RayService"))},
			Spec:            *remoteService.Spec.RayClusterSpec.DeepCopy(),
		}
		child.Spec.Suspend = new(false)
		ginkgo.By("creating the active RayCluster as KubeRay would", func() {
			behavioral.MustCreate(worker2TestCluster.ctx, worker2TestCluster.client, child)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, serviceKey, remoteService)).To(gomega.Succeed())
				remoteService.Status.ActiveServiceStatus.RayClusterName = child.Name
				g.Expect(worker2TestCluster.client.Status().Update(worker2TestCluster.ctx, remoteService)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, serviceKey, rayService)).To(gomega.Succeed())
				g.Expect(rayService.Annotations).To(gomega.HaveKeyWithValue(
					workloadraycluster.RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers-group-0","count":1}]`))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("forwarding a manager-only Serve update while the worker owns replicas", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, serviceKey, rayService)).To(gomega.Succeed())
				rayService.Spec.ServeConfigV2 = "serve-config-v2"
				g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, rayService)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, serviceKey, remoteService)).To(gomega.Succeed())
				g.Expect(remoteService.Spec.ServeConfigV2).To(gomega.Equal("serve-config-v2"))
				g.Expect(remoteService.UID).To(gomega.Equal(remoteUID))
				g.Expect(remoteService.Status.ActiveServiceStatus.RayClusterName).To(gomega.Equal(child.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		var replacement *kueue.Workload
		ginkgo.By("reflecting the resulting autoscaler resize into a replacement slice", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, client.ObjectKeyFromObject(child), child)).To(gomega.Succeed())
				child.Spec.WorkerGroupSpecs[0].Replicas = new(int32(2))
				g.Expect(worker2TestCluster.client.Update(worker2TestCluster.ctx, child)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, serviceKey, rayService)).To(gomega.Succeed())
				g.Expect(rayService.Annotations).To(gomega.HaveKeyWithValue(
					workloadraycluster.RayClusterPodsetReplicaSizesAnnotation, `[{"name":"workers-group-0","count":2}]`))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			replacement = behavioral.ExpectNewWorkloadSlice(managerTestCluster.ctx, managerTestCluster.client, initialSlice)
			behavioral.ExpectWorkloadPodSetCount(managerTestCluster.ctx, managerTestCluster.client,
				client.ObjectKeyFromObject(replacement), "workers-group-0", 2)
			gomega.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, serviceKey, remoteService)).To(gomega.Succeed())
			gomega.Expect(remoteService.UID).To(gomega.Equal(remoteUID))
			// The replacement slice is not admitted yet, so it does not exist on the
			// worker. The remote must keep pointing at the admitted initial slice;
			// repointing early would leave the worker without its prebuilt Workload.
			gomega.Expect(jobframework.PrebuiltWorkloadNameFor(remoteService)).To(gomega.Equal(initialSliceKey.Name))
		})

		ginkgo.By("admitting the replacement slice repoints the remote RayService onto it", func() {
			replacementKey := client.ObjectKeyFromObject(replacement)
			gomega.Eventually(func(g gomega.Gomega) {
				origin := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, initialSliceKey, origin)).To(gomega.Succeed())
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, replacementKey, replacement)).To(gomega.Succeed())
				replacement.Status.ClusterName = origin.Status.ClusterName
				g.Expect(managerTestCluster.client.Status().Update(managerTestCluster.ctx, replacement)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, replacementKey, admission(2).Obj())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, replacementKey, &kueue.Workload{})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			integration.SetQuotaReservation(worker2TestCluster.ctx, worker2TestCluster.client, replacementKey, admission(2).Obj())
			behavioral.ExpectAdmissionCheckStateWithMessage(managerTestCluster.ctx, managerTestCluster.client, replacementKey,
				f.multiKueueAC.Name, kueue.CheckStateReady, `The workload was admitted on "worker2"`)

			gomega.Eventually(func(g gomega.Gomega) {
				origin := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, initialSliceKey, origin)).To(gomega.Succeed())
				finished := apimeta.FindStatusCondition(origin.Status.Conditions, kueue.WorkloadFinished)
				g.Expect(finished).NotTo(gomega.BeNil())
				g.Expect(finished.Status).To(gomega.Equal(metav1.ConditionTrue))
				g.Expect(finished.Reason).To(gomega.Equal(kueue.WorkloadSliceReplaced))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, serviceKey, remoteService)).To(gomega.Succeed())
				g.Expect(remoteService.UID).To(gomega.Equal(remoteUID))
				g.Expect(remoteService.Spec.ServeConfigV2).To(gomega.Equal("serve-config-v2"))
				g.Expect(jobframework.PrebuiltWorkloadNameFor(remoteService)).To(gomega.Equal(replacementKey.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
