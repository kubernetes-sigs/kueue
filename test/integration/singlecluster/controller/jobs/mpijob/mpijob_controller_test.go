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

package mpijob

import (
	"fmt"
	"time"

	"github.com/google/go-cmp/cmp/cmpopts"
	kfmpi "github.com/kubeflow/mpi-operator/pkg/apis/kubeflow/v2beta1"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/component-base/featuregate"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	pkgconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	workloadmpijob "sigs.k8s.io/kueue/pkg/controller/jobs/mpijob"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingmpijob "sigs.k8s.io/kueue/pkg/util/testingjobs/mpijob"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

const (
	jobName           = "test-job"
	instanceKey       = "cloud.provider.com/instance"
	priorityClassName = "test-priority-class"
	priorityValue     = 10
)

var _ = ginkgo.Describe("Job controller", func() {
	var (
		ns              *corev1.Namespace
		unmanagedNsName string
	)

	ginkgo.BeforeEach(func() {
		unmanagedNsName = "unmanaged-ns-" + rand.String(8)
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(false, jobframework.WithManageJobsWithoutQueueName(true),
			jobframework.WithManagedJobsNamespaceSelector(behavioral.NewNamespaceSelectorExcluding(unmanagedNsName))))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("Should reconcile MPIJobs", func() {
		ginkgo.By("checking the job gets suspended when created unsuspended")
		priorityClass := utiltesting.MakePriorityClass(priorityClassName).
			PriorityValue(int32(priorityValue)).Obj()
		behavioral.MustCreate(ctx, k8sClient, priorityClass)

		job := testingmpijob.MakeMPIJob(jobName, ns.Name).
			GenericLauncherAndWorker().
			PriorityClass(priorityClassName).Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		createdJob := &kfmpi.MPIJob{}

		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: ns.Name}, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(true)))
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(true)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the workload is created without queue assigned")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdWorkload.Spec.QueueName).Should(gomega.Equal(kueue.LocalQueueName("")), "The Workload shouldn't have .spec.queueName set")
		gomega.Expect(metav1.IsControlledBy(createdWorkload, createdJob)).To(gomega.BeTrue(), "The Workload should be owned by the Job")

		ginkgo.By("checking the workload is created with workload priority class", func() {
			behavioral.ExpectWorkloadsWithPodPriority(ctx, k8sClient, priorityClassName, priorityValue, wlLookupKey)
		})

		ginkgo.By("checking the workload is updated with queue name when the job does")
		var jobQueueName kueue.LocalQueueName = "test-queue"
		createdJob.Labels = map[string]string{constants.QueueLabel: string(jobQueueName)}
		gomega.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Spec.QueueName).Should(gomega.Equal(jobQueueName))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking a second non-matching workload is deleted")
		secondWl := &kueue.Workload{
			Name:      workloadmpijob.GetWorkloadNameForMPIJob("second-workload", "test-uid"),
			Namespace: createdWorkload.Namespace,
			Spec:      *createdWorkload.Spec.DeepCopy(),
		}
		gomega.Expect(ctrl.SetControllerReference(createdJob, secondWl, k8sClient.Scheme())).Should(gomega.Succeed())
		secondWl.Spec.PodSets[0].Count++

		behavioral.MustCreate(ctx, k8sClient, secondWl)
		gomega.Eventually(func(g gomega.Gomega) {
			wl := &kueue.Workload{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secondWl), wl)).Should(utiltesting.BeNotFoundError())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		// check the original wl is still there
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the job is unsuspended when workload is assigned")
		onDemandFlavor := utiltestingapi.MakeResourceFlavor("on-demand").NodeLabel(instanceKey, "on-demand").Obj()
		behavioral.MustCreate(ctx, k8sClient, onDemandFlavor)
		ginkgo.DeferCleanup(func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, onDemandFlavor, true)
		})
		spotFlavor := utiltestingapi.MakeResourceFlavor("spot").NodeLabel(instanceKey, "spot").Obj()
		behavioral.MustCreate(ctx, k8sClient, spotFlavor)
		clusterQueue := utiltestingapi.MakeClusterQueue("cluster-queue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
				*utiltestingapi.MakeFlavorQuotas("spot").Resource(corev1.ResourceCPU, "5").Obj(),
			).Obj()
		admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
			PodSets(
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("launcher"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "on-demand",
					},
					Count: new(createdWorkload.Spec.PodSets[0].Count),
				},
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("worker"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "spot",
					},
					Count: new(createdWorkload.Spec.PodSets[1].Count),
				},
			).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		lookupKey := types.NamespacedName{Name: jobName, Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			ok, _ := utiltesting.CheckEventRecordedFor(ctx, k8sClient, "Started", corev1.EventTypeNormal, fmt.Sprintf("Admitted by clusterQueue %v", clusterQueue.Name), lookupKey)
			g.Expect(ok).Should(gomega.BeTrue())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeLauncher].Template.Spec.NodeSelector).Should(gomega.HaveLen(1))
		gomega.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeLauncher].Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(onDemandFlavor.Name))
		gomega.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Template.Spec.NodeSelector).Should(gomega.HaveLen(1))
		gomega.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(spotFlavor.Name))
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Status.Conditions).Should(gomega.HaveLen(2))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the job gets suspended when parallelism changes and the added node selectors are removed")
		parallelism := ptr.Deref(job.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Replicas, 1)
		newParallelism := parallelism + 1
		createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Replicas = &newParallelism
		gomega.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(true)))
			g.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Template.Spec.NodeSelector).Should(gomega.BeEmpty())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			ok, _ := utiltesting.CheckEventRecordedFor(ctx, k8sClient, "DeletedWorkload", corev1.EventTypeNormal, fmt.Sprintf("Deleted not matching Workload: %v", wlLookupKey.String()), lookupKey)
			g.Expect(ok).Should(gomega.BeTrue())
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the workload is updated with new count")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Spec.PodSets[1].Count).Should(gomega.Equal(newParallelism))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdWorkload.Status.Admission).Should(gomega.BeNil())

		ginkgo.By("checking the job is unsuspended and selectors added when workload is assigned again")
		admission = utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
			PodSets(
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("launcher"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "on-demand",
					},
					Count: new(createdWorkload.Spec.PodSets[0].Count),
				},
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("worker"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "spot",
					},
					Count: new(createdWorkload.Spec.PodSets[1].Count),
				},
			).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeLauncher].Template.Spec.NodeSelector).Should(gomega.HaveLen(1))
		gomega.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeLauncher].Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(onDemandFlavor.Name))
		gomega.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Template.Spec.NodeSelector).Should(gomega.HaveLen(1))
		gomega.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(spotFlavor.Name))
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Status.Conditions).Should(gomega.HaveLen(2))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the workload is finished when job is completed")
		createdJob.Status.Conditions = append(createdJob.Status.Conditions,
			kfmpi.JobCondition{
				Type:               kfmpi.JobSucceeded,
				Status:             corev1.ConditionTrue,
				LastTransitionTime: metav1.Now(),
			})
		gomega.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(createdWorkload.Status.Conditions).ShouldNot(gomega.HaveLen(2))
			g.Expect(createdWorkload.Status.Conditions).Should(utiltesting.HaveConditionStatusTrue(kueue.WorkloadFinished))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should not manage a job without a queue-name submitted to an unmanaged namespace", func() {
		unmanagedNs := utiltesting.MakeNamespace(unmanagedNsName)
		behavioral.MustCreate(ctx, k8sClient, unmanagedNs)
		ginkgo.DeferCleanup(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, unmanagedNs)).To(gomega.Succeed())
		})

		ginkgo.By("Creating an unsuspended job without a queue-name in an unmanaged namespace")
		job := testingmpijob.MakeMPIJob(jobName, unmanagedNsName).
			Suspend(false).
			GenericLauncherAndWorker().Obj()
		behavioral.MustCreate(ctx, k8sClient, job)

		ginkgo.By("The job is not suspended and a workload is not created")
		lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
		childWorkload := &kueue.Workload{}
		childWlLookupKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: job.Namespace}
		gomega.Consistently(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, job)).Should(gomega.Succeed())
			g.Expect(job.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
			g.Expect(k8sClient.Get(ctx, childWlLookupKey, childWorkload)).Should(utiltesting.BeNotFoundError())
		}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
	})

	ginkgo.When("the queue has admission checks", func() {
		var (
			clusterQueueAc *kueue.ClusterQueue
			localQueue     *kueue.LocalQueue
			testFlavor     *kueue.ResourceFlavor
			jobLookupKey   *types.NamespacedName
			admissionCheck *kueue.AdmissionCheck
		)

		ginkgo.BeforeEach(func() {
			admissionCheck = utiltestingapi.MakeAdmissionCheck("check").ControllerName("ac-controller").Obj()
			behavioral.MustCreate(ctx, k8sClient, admissionCheck)
			behavioral.SetAdmissionCheckActive(ctx, k8sClient, admissionCheck, metav1.ConditionTrue)
			clusterQueueAc = utiltestingapi.MakeClusterQueue("prod-cq-with-checks").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("test-flavor").Resource(corev1.ResourceCPU, "5").Obj(),
				).AdmissionChecks("check").Obj()
			behavioral.MustCreate(ctx, k8sClient, clusterQueueAc)
			localQueue = utiltestingapi.MakeLocalQueue("queue", ns.Name).ClusterQueue(clusterQueueAc.Name).Obj()
			behavioral.MustCreate(ctx, k8sClient, localQueue)
			testFlavor = utiltestingapi.MakeResourceFlavor("test-flavor").NodeLabel(instanceKey, "test-flavor").Obj()
			behavioral.MustCreate(ctx, k8sClient, testFlavor)

			jobLookupKey = &types.NamespacedName{Name: jobName, Namespace: ns.Name}
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, clusterQueueAc, true)
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, admissionCheck)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, testFlavor, true)
		})

		ginkgo.It("labels and annotations should be propagated from admission check to job", func() {
			job := testingmpijob.MakeMPIJob(jobName, ns.Name).
				GenericLauncherAndWorker().
				Queue(localQueue.Name).
				PodAnnotation(kfmpi.MPIReplicaTypeWorker, "old-ann-key", "old-ann-value").
				PodLabel(kfmpi.MPIReplicaTypeWorker, "old-label-key", "old-label-value").
				Obj()
			createdJob := &kfmpi.MPIJob{}
			createdWorkload := &kueue.Workload{}

			ginkgo.By("creating the job with pod labels & annotations", func() {
				behavioral.MustCreate(ctx, k8sClient, job)
			})

			ginkgo.By("fetch the job and verify it is suspended as the checks are not ready", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			wlLookupKey := &types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: ns.Name}
			ginkgo.By("fetch the created workload", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *wlLookupKey, createdWorkload)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("add labels & annotations for the workers to the admission check", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					var newWL kueue.Workload
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdWorkload), &newWL)).To(gomega.Succeed())
					workloadpatching.SetAdmissionCheckState(&newWL.Status.AdmissionChecks, kueue.AdmissionCheckState{
						Name:  "check",
						State: kueue.CheckStateReady,
						PodSetUpdates: []kueue.PodSetUpdate{
							{
								Name: "worker",
								Annotations: map[string]string{
									"ann1": "ann-value1",
								},
								Labels: map[string]string{
									"label1": "label-value1",
								},
								NodeSelector: map[string]string{
									"selector1": "selector-value1",
								},
								Tolerations: []corev1.Toleration{
									{
										Key:      "selector1",
										Value:    "selector-value1",
										Operator: corev1.TolerationOpEqual,
										Effect:   corev1.TaintEffectNoSchedule,
									},
								},
							},
						},
					}, behavioral.RealClock)
					g.Expect(k8sClient.Status().Update(ctx, &newWL)).Should(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("admit the workload", func() {
				admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueueAc.Name)).
					PodSets(
						kueue.PodSetAssignment{
							Name: kueue.NewPodSetReference("launcher"),
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "test-flavor",
							},
							Count: new(createdWorkload.Spec.PodSets[0].Count),
						},
						kueue.PodSetAssignment{
							Name: kueue.NewPodSetReference("worker"),
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "test-flavor",
							},
							Count: new(createdWorkload.Spec.PodSets[1].Count),
						},
					).
					Obj()
				integration.SetQuotaReservation(ctx, k8sClient, *wlLookupKey, admission)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
			})

			ginkgo.By("await for the job to start", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the PodSetUpdates are propagated to the running job, for worker", func() {
				worker := createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Template
				gomega.Expect(worker.Annotations).Should(gomega.HaveKeyWithValue("ann1", "ann-value1"))
				gomega.Expect(worker.Annotations).Should(gomega.HaveKeyWithValue("old-ann-key", "old-ann-value"))
				gomega.Expect(worker.Labels).Should(gomega.HaveKeyWithValue("label1", "label-value1"))
				gomega.Expect(worker.Labels).Should(gomega.HaveKeyWithValue("old-label-key", "old-label-value"))
				gomega.Expect(worker.Spec.NodeSelector).Should(gomega.HaveKeyWithValue(instanceKey, "test-flavor"))
				gomega.Expect(worker.Spec.NodeSelector).Should(gomega.HaveKeyWithValue("selector1", "selector-value1"))
				gomega.Expect(worker.Spec.Tolerations).Should(gomega.BeComparableTo(
					[]corev1.Toleration{
						{
							Key:      "selector1",
							Value:    "selector-value1",
							Operator: corev1.TolerationOpEqual,
							Effect:   corev1.TaintEffectNoSchedule,
						},
					},
				))
			})

			ginkgo.By("verify the node selectors are propagated to the running job, for launcher", func() {
				launcher := createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeLauncher].Template
				gomega.Expect(launcher.Spec.NodeSelector).Should(gomega.HaveKeyWithValue(instanceKey, "test-flavor"))
			})

			ginkgo.By("delete the localQueue to prevent readmission", func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
			})

			ginkgo.By("clear the workload's admission to stop the job", func() {
				integration.SetQuotaReservation(ctx, k8sClient, *wlLookupKey, nil)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
			})

			ginkgo.By("await for the job to be suspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, *jobLookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("verify the PodSetUpdates are restored for worker", func() {
				worker := createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Template
				gomega.Expect(worker.Annotations).ShouldNot(gomega.HaveKey("ann1"))
				gomega.Expect(worker.Annotations).Should(gomega.HaveKeyWithValue("old-ann-key", "old-ann-value"))
				gomega.Expect(worker.Labels).ShouldNot(gomega.HaveKey("label1"))
				gomega.Expect(worker.Labels).Should(gomega.HaveKeyWithValue("old-label-key", "old-label-value"))
				gomega.Expect(worker.Spec.NodeSelector).ShouldNot(gomega.HaveKey(instanceKey))
				gomega.Expect(worker.Spec.NodeSelector).ShouldNot(gomega.HaveKey("selector1"))
			})

			ginkgo.By("verify the PodSetUpdates are restored for launcher", func() {
				launcher := createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeLauncher].Template
				gomega.Expect(launcher.Annotations).ShouldNot(gomega.HaveKey("ann1"))
				gomega.Expect(launcher.Labels).ShouldNot(gomega.HaveKey("label1"))
				gomega.Expect(launcher.Spec.NodeSelector).ShouldNot(gomega.HaveKey(instanceKey))
				gomega.Expect(launcher.Spec.NodeSelector).ShouldNot(gomega.HaveKey("selector1"))
			})
		})
	})
})

var _ = ginkgo.Describe("Job controller for workloads when only jobs with queue are managed", func() {
	var (
		ns             *corev1.Namespace
		childLookupKey types.NamespacedName
		parentJobName  = jobName + "-parent"
		childJobName   = jobName + "-child"
	)
	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(true))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
		childLookupKey = types.NamespacedName{Name: childJobName, Namespace: ns.Name}
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.It("Should reconcile jobs only when queue is set", func() {
		ginkgo.By("checking the workload is not created when queue name is not set")
		job := testingmpijob.MakeMPIJob(jobName, ns.Name).GenericLauncherAndWorker().Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		lookupKey := types.NamespacedName{Name: jobName, Namespace: ns.Name}
		createdJob := &kfmpi.MPIJob{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(utiltesting.BeNotFoundError())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("checking the workload is created when queue name is set")
		jobQueueName := "test-queue"
		createdJob.Labels = map[string]string{constants.QueueLabel: jobQueueName}
		gomega.Expect(k8sClient.Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.When("SkipChildJobSuspension feature gate is disabled", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SkipChildJobSuspension, false)
		})

		ginkgo.It("Should suspend a job if the parent's workload does not exist or is not admitted", func() {
			ginkgo.By("Creating the parent job which has a queue name")
			parentJob := testingmpijob.MakeMPIJob(parentJobName, ns.Name).
				Queue("test").
				Suspend(false).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, parentJob)

			ginkgo.By("Creating the child job")
			childJob := testingjob.MakeJob(childJobName, ns.Name).
				OwnerReference(parentJobName, kfmpi.SchemeGroupVersionKind).
				Suspend(false).
				Obj()
			gomega.Expect(ctrl.SetControllerReference(parentJob, childJob, k8sClient.Scheme())).To(gomega.Succeed())
			behavioral.MustCreateWithRetry(ctx, k8sClient, childJob)

			ginkgo.By("checking that the child job is suspended")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, childLookupKey, childJob)).Should(gomega.Succeed())
				g.Expect(childJob.Spec.Suspend).Should(gomega.Equal(new(true)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("SkipChildJobSuspension feature gate is enabled", func() {
		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SkipChildJobSuspension, true)
		})

		ginkgo.It("Should not suspend a job if the parent's workload does not exist or is not admitted", func() {
			ginkgo.By("Creating the parent job which has a queue name")
			parentJob := testingmpijob.MakeMPIJob(parentJobName, ns.Name).
				Queue("test").
				Suspend(false).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, parentJob)

			ginkgo.By("Creating the child job")
			childJob := testingjob.MakeJob(childJobName, ns.Name).
				OwnerReference(parentJobName, kfmpi.SchemeGroupVersionKind).
				Suspend(false).
				Obj()
			gomega.Expect(ctrl.SetControllerReference(parentJob, childJob, k8sClient.Scheme())).To(gomega.Succeed())
			behavioral.MustCreateWithRetry(ctx, k8sClient, childJob)

			ginkgo.By("checking that the child job is not suspended")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, childLookupKey, childJob)).Should(gomega.Succeed())
				g.Expect(childJob.Spec.Suspend).Should(gomega.Equal(new(false)))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should not suspend a child job if the parent job doesn't have a queue name", func() {
		ginkgo.By("Creating the parent job which doesn't have a queue name")
		parentJob := testingmpijob.MakeMPIJob(parentJobName, ns.Name).
			UID(parentJobName).
			Suspend(false).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, parentJob)

		ginkgo.By("Creating the child job which has ownerReference with known existing workload owner")
		childJob := testingjob.MakeJob(childJobName, ns.Name).
			OwnerReference(parentJobName, kfmpi.SchemeGroupVersionKind).
			Suspend(false).
			Obj()
		gomega.Expect(ctrl.SetControllerReference(parentJob, childJob, k8sClient.Scheme())).To(gomega.Succeed())
		behavioral.MustCreateWithRetry(ctx, k8sClient, childJob)

		ginkgo.By("Checking that the child job isn't suspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, childLookupKey, childJob)).Should(gomega.Succeed())
			g.Expect(childJob.Spec.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})

var _ = ginkgo.Describe("Job controller when waitForPodsReady enabled", func() {
	var (
		ns            *corev1.Namespace
		defaultFlavor *kueue.ResourceFlavor
	)

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(false, jobframework.WithWaitForPodsReady(&configapi.WaitForPodsReady{UnscheduledTimeout: &metav1.Duration{Duration: time.Minute}})))

		ginkgo.By("Create a resource flavor")
		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").NodeLabel(instanceKey, "default").Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
	})

	ginkgo.It("Should set PodsReady=False with WaitForScheduling for unscheduled pods", func() {
		features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), map[featuregate.Feature]bool{
			features.WaitForPodsReadyUnscheduledTimeout: true,
		})
		ginkgo.By("Create a job")
		job := testingmpijob.MakeMPIJob(jobName, ns.Name).
			GenericLauncherAndWorker().
			Parallelism(2).
			Queue("test-queue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		lookupKey := types.NamespacedName{Name: jobName, Namespace: ns.Name}
		createdJob := &kfmpi.MPIJob{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Fetch the workload created for the job")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admit the workload created for the job")
		admission := utiltestingapi.MakeAdmission("foo").
			PodSets(
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("launcher"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[0].Count),
				},
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("worker"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[1].Count),
				},
			).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())

		ginkgo.By("Await for the job to be unsuspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		integration.SetPodsScheduledCondition(ctx, k8sClient, wlLookupKey, metav1.Condition{
			Status: metav1.ConditionFalse,
			Reason: kueue.WorkloadWaitForScheduling,
		})

		ginkgo.By("Update the job status to simulate its progress towards completion")
		createdJob.Status = kfmpi.JobStatus{}
		gomega.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Verify the PodsReady condition is added")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(
				gomega.BeComparableTo(&metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForScheduling,
					Message: "Not all pods are ready or succeeded",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should ignore unscheduled pods when WaitForPodsReadyUnscheduledTimeout is disabled", func() {
		features.SetFeatureGatesDuringTest(ginkgo.GinkgoTB(), map[featuregate.Feature]bool{
			features.WaitForPodsReadyUnscheduledTimeout: false,
		})
		ginkgo.By("Create a job")
		job := testingmpijob.MakeMPIJob(jobName, ns.Name).
			GenericLauncherAndWorker().
			Parallelism(2).
			Queue("test-queue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		lookupKey := types.NamespacedName{Name: jobName, Namespace: ns.Name}
		createdJob := &kfmpi.MPIJob{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Fetch the workload created for the job")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admit the workload created for the job")
		admission := utiltestingapi.MakeAdmission("foo").
			PodSets(
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("launcher"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[0].Count),
				},
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("worker"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[1].Count),
				},
			).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())

		ginkgo.By("Await for the job to be unsuspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		integration.SetPodsScheduledCondition(ctx, k8sClient, wlLookupKey, metav1.Condition{
			Status: metav1.ConditionFalse,
			Reason: kueue.WorkloadWaitForScheduling,
		})

		ginkgo.By("Update the job status to simulate its progress towards completion")
		createdJob.Status = kfmpi.JobStatus{}
		gomega.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Verify the PodsReady condition is added")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(
				gomega.BeComparableTo(&metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForStart,
					Message: "Not all pods are ready or succeeded",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should set PodsReady=False when the job makes no progress", func() {
		ginkgo.By("Create a job")
		job := testingmpijob.MakeMPIJob(jobName, ns.Name).
			GenericLauncherAndWorker().
			Parallelism(2).
			Queue("test-queue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		lookupKey := types.NamespacedName{Name: jobName, Namespace: ns.Name}
		createdJob := &kfmpi.MPIJob{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Fetch the workload created for the job")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admit the workload created for the job")
		admission := utiltestingapi.MakeAdmission("foo").
			PodSets(
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("launcher"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[0].Count),
				},
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("worker"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[1].Count),
				},
			).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())

		ginkgo.By("Await for the job to be unsuspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Update the job status to simulate its progress towards completion")
		createdJob.Status = kfmpi.JobStatus{}
		gomega.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Verify the PodsReady condition is added")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(
				gomega.BeComparableTo(&metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForStart,
					Message: "Not all pods are ready or succeeded",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should set PodsReady=True when the job is running", func() {
		ginkgo.By("Create a job")
		job := testingmpijob.MakeMPIJob(jobName, ns.Name).
			GenericLauncherAndWorker().
			Parallelism(2).
			Queue("test-queue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		lookupKey := types.NamespacedName{Name: jobName, Namespace: ns.Name}
		createdJob := &kfmpi.MPIJob{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Fetch the workload created for the job")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admit the workload created for the job")
		admission := utiltestingapi.MakeAdmission("foo").
			PodSets(
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("launcher"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[0].Count),
				},
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("worker"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[1].Count),
				},
			).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())

		ginkgo.By("Await for the job to be unsuspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Update the job status to simulate its progress towards completion")
		createdJob.Status = kfmpi.JobStatus{
			Conditions: []kfmpi.JobCondition{
				{
					Type:   kfmpi.JobRunning,
					Status: corev1.ConditionTrue,
					Reason: "Running",
				},
			},
		}
		gomega.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Verify the PodsReady condition is added")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(
				gomega.BeComparableTo(&metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadStarted,
					Message: "All pods reached readiness and the workload is running",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should set PodsReady=True when the job starts running after PodsReady=False", func() {
		ginkgo.By("Create a job")
		job := testingmpijob.MakeMPIJob(jobName, ns.Name).
			GenericLauncherAndWorker().
			Parallelism(2).
			Queue("test-queue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		lookupKey := types.NamespacedName{Name: jobName, Namespace: ns.Name}
		createdJob := &kfmpi.MPIJob{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Fetch the workload created for the job")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admit the workload created for the job")
		admission := utiltestingapi.MakeAdmission("foo").
			PodSets(
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("launcher"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[0].Count),
				},
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("worker"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[1].Count),
				},
			).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())

		ginkgo.By("Await for the job to be unsuspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Update the workload status")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(
				gomega.BeComparableTo(&metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForStart,
					Message: "Not all pods are ready or succeeded",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Update the job status to simulate its progress towards completion")
		createdJob.Status = kfmpi.JobStatus{
			Conditions: []kfmpi.JobCondition{
				{
					Type:   kfmpi.JobRunning,
					Status: corev1.ConditionTrue,
					Reason: "Running",
				},
			},
		}
		gomega.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Verify the PodsReady condition is added")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(
				gomega.BeComparableTo(&metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadStarted,
					Message: "All pods reached readiness and the workload is running",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should set PodsReady=False when the job is suspended after PodsReady=True", func() {
		ginkgo.By("Create a job")
		job := testingmpijob.MakeMPIJob(jobName, ns.Name).
			GenericLauncherAndWorker().
			Parallelism(2).
			Queue("test-queue").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		lookupKey := types.NamespacedName{Name: jobName, Namespace: ns.Name}
		createdJob := &kfmpi.MPIJob{}
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Fetch the workload created for the job")
		createdWorkload := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: ns.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Admit the workload created for the job")
		admission := utiltestingapi.MakeAdmission("foo").
			PodSets(
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("launcher"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[0].Count),
				},
				kueue.PodSetAssignment{
					Name: kueue.NewPodSetReference("worker"),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
					Count: new(createdWorkload.Spec.PodSets[1].Count),
				},
			).
			Obj()
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
		gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())

		ginkgo.By("Await for the job to be unsuspended")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Update the job status to simulate its initial progress towards completion")
		createdJob.Status = kfmpi.JobStatus{
			Conditions: []kfmpi.JobCondition{
				{
					Type:   kfmpi.JobRunning,
					Status: corev1.ConditionTrue,
					Reason: "Running",
				},
			},
		}
		gomega.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Update the workload status")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(
				gomega.BeComparableTo(&metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionTrue,
					Reason:  kueue.WorkloadStarted,
					Message: "All pods reached readiness and the workload is running",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Update the job status to simulate its progress towards completion")
		createdJob.Status = kfmpi.JobStatus{
			Conditions: []kfmpi.JobCondition{
				{
					Type:   kfmpi.JobRunning,
					Status: corev1.ConditionFalse,
					Reason: "Suspended",
				},
			},
		}
		gomega.Expect(k8sClient.Status().Update(ctx, createdJob)).Should(gomega.Succeed())
		gomega.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())

		ginkgo.By("Unset admission of the workload to suspend the job")
		integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, nil)
		integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)

		ginkgo.By("Verify the PodsReady condition is added")
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			g.Expect(apimeta.FindStatusCondition(createdWorkload.Status.Conditions, kueue.WorkloadPodsReady)).Should(
				gomega.BeComparableTo(&metav1.Condition{
					Type:    kueue.WorkloadPodsReady,
					Status:  metav1.ConditionFalse,
					Reason:  kueue.WorkloadWaitForStart,
					Message: "Not all pods are ready or succeeded",
				}, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
			)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
})

var _ = ginkgo.Describe("Job controller interacting with scheduler", func() {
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

		clusterQueue = utiltestingapi.MakeClusterQueue("dev-clusterqueue").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("spot-untainted").Resource(corev1.ResourceCPU, "5").Obj(),
				*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "5").Obj(),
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

		ginkgo.By("checking a dev job starts")
		job := testingmpijob.MakeMPIJob("dev-job", ns.Name).Queue(localQueue.Name).
			GenericLauncherAndWorker().
			Request(kfmpi.MPIReplicaTypeLauncher, corev1.ResourceCPU, "3").
			Request(kfmpi.MPIReplicaTypeWorker, corev1.ResourceCPU, "4").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, job)
		createdJob := &kfmpi.MPIJob{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(job), createdJob)).Should(gomega.Succeed())
			g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		gomega.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeLauncher].Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(spotUntaintedFlavor.Name))
		gomega.Expect(createdJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Template.Spec.NodeSelector[instanceKey]).Should(gomega.Equal(onDemandFlavor.Name))
		behavioral.ExpectPendingWorkloadsMetric(clusterQueue, 0, 0)
		behavioral.ExpectAdmittedWorkloadsTotalMetric(clusterQueue, "", 1)
	})

	ginkgo.When("The workload's admission is removed", func() {
		ginkgo.It("Should restore the original node selectors", func() {
			localQueue := utiltestingapi.MakeLocalQueue("local-queue", ns.Name).ClusterQueue(clusterQueue.Name).Obj()
			job := testingmpijob.MakeMPIJob(jobName, ns.Name).Queue(localQueue.Name).
				GenericLauncherAndWorker().
				Request(kfmpi.MPIReplicaTypeLauncher, corev1.ResourceCPU, "3").
				Request(kfmpi.MPIReplicaTypeWorker, corev1.ResourceCPU, "4").
				Obj()
			lookupKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
			createdJob := &kfmpi.MPIJob{}

			nodeSelectors := func(j *kfmpi.MPIJob) map[kfmpi.MPIReplicaType]map[string]string {
				ret := map[kfmpi.MPIReplicaType]map[string]string{}
				for k := range j.Spec.MPIReplicaSpecs {
					ret[k] = j.Spec.MPIReplicaSpecs[k].Template.Spec.NodeSelector
				}
				return ret
			}

			ginkgo.By("create a job", func() {
				behavioral.MustCreate(ctx, k8sClient, job)
			})

			ginkgo.By("job should be suspend", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(true)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			// backup the node selectors
			originalNodeSelectors := nodeSelectors(createdJob)

			ginkgo.By("create a localQueue", func() {
				behavioral.MustCreate(ctx, k8sClient, localQueue)
			})

			ginkgo.By("job should be unsuspended", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(createdJob.Spec.RunPolicy.Suspend).Should(gomega.Equal(new(false)))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("the node selectors should be updated", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(nodeSelectors(createdJob)).ShouldNot(gomega.Equal(originalNodeSelectors))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("delete the localQueue to prevent readmission", func() {
				gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, localQueue)).Should(gomega.Succeed())
			})

			ginkgo.By("clear the workload's admission to stop the job", func() {
				wlKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: job.Namespace}
				wl := utiltestingapi.MakeWorkload(wlKey.Name, wlKey.Namespace).Obj()
				integration.SetQuotaReservation(ctx, k8sClient, wlKey, nil)
				integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)
			})

			ginkgo.By("the node selectors should be restored", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, lookupKey, createdJob)).Should(gomega.Succeed())
					g.Expect(nodeSelectors(createdJob)).Should(gomega.Equal(originalNodeSelectors))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})
})

var _ = ginkgo.Describe("MPIJob controller with TopologyAwareScheduling", func() {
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

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "tas-mpijob-")

		nodes = []corev1.Node{
			*testingnode.MakeNode("b1r1").
				Label(nodeGroupLabel, "tas").
				Label(utiltesting.DefaultBlockTopologyLevel, "b1").
				Label(utiltesting.DefaultRackTopologyLevel, "r1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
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
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasFlavor.Name).Resource(corev1.ResourceCPU, "5").Obj()).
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
		metrics.ClearClusterQueueMetrics(kueue.ClusterQueueReference(clusterQueue.Name))
	})

	ginkgo.It("should admit workload which fits in a required topology domain", framework.SlowSpec, func() {
		mpiJob := testingmpijob.MakeMPIJob(jobName, ns.Name).
			Queue(localQueue.Name).
			GenericLauncherAndWorker().
			PodAnnotation(kfmpi.MPIReplicaTypeLauncher, kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
			PodAnnotation(kfmpi.MPIReplicaTypeWorker, kueue.PodSetPreferredTopologyAnnotation, utiltesting.DefaultRackTopologyLevel).
			Request(kfmpi.MPIReplicaTypeLauncher, corev1.ResourceCPU, "100m").
			Request(kfmpi.MPIReplicaTypeWorker, corev1.ResourceCPU, "100m").
			Obj()
		ginkgo.By("creating a MPIJob", func() {
			behavioral.MustCreate(ctx, k8sClient, mpiJob)
		})

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{
			Name:      workloadmpijob.GetWorkloadNameForMPIJob(mpiJob.Name, mpiJob.UID),
			Namespace: ns.Name,
		}

		ginkgo.By("verify the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).Should(gomega.BeComparableTo([]kueue.PodSet{
					{
						Name:  kueue.NewPodSetReference(string(kfmpi.MPIReplicaTypeLauncher)),
						Count: 1,
						TopologyRequest: &kueue.PodSetTopologyRequest{
							Required:      new(utiltesting.DefaultBlockTopologyLevel),
							PodIndexLabel: new(kfmpi.ReplicaIndexLabel),
						},
					},
					{
						Name:  kueue.NewPodSetReference(string(kfmpi.MPIReplicaTypeWorker)),
						Count: 1,
						TopologyRequest: &kueue.PodSetTopologyRequest{
							Preferred:     new(utiltesting.DefaultRackTopologyLevel),
							PodIndexLabel: new(kfmpi.ReplicaIndexLabel),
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

	ginkgo.It("should admit MPIJob with runLauncherAsWorker workload which fits in a required topology domain", framework.SlowSpec, func() {
		mpiJob := testingmpijob.MakeMPIJob(jobName, ns.Name).
			Queue(localQueue.Name).
			GenericLauncherAndWorker().
			RunLauncherAsWorker(true).
			PodAnnotation(kfmpi.MPIReplicaTypeLauncher, kueue.PodSetRequiredTopologyAnnotation, utiltesting.DefaultBlockTopologyLevel).
			PodAnnotation(kfmpi.MPIReplicaTypeWorker, kueue.PodSetPreferredTopologyAnnotation, utiltesting.DefaultRackTopologyLevel).
			Request(kfmpi.MPIReplicaTypeLauncher, corev1.ResourceCPU, "100m").
			Request(kfmpi.MPIReplicaTypeWorker, corev1.ResourceCPU, "100m").
			Obj()

		ginkgo.By("creating a MPIJob", func() {
			behavioral.MustCreate(ctx, k8sClient, mpiJob)
		})

		ginkgo.By("verify the webhook adds pod-index-offset annotation to Worker", func() {
			createdMPIJob := &kfmpi.MPIJob{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: ns.Name}, createdMPIJob)).Should(gomega.Succeed())
				g.Expect(createdMPIJob.Spec.MPIReplicaSpecs[kfmpi.MPIReplicaTypeWorker].Template.Annotations).Should(
					gomega.HaveKeyWithValue(kueue.PodIndexOffsetAnnotation, "1"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		wl := &kueue.Workload{}
		wlLookupKey := types.NamespacedName{
			Name:      workloadmpijob.GetWorkloadNameForMPIJob(mpiJob.Name, mpiJob.UID),
			Namespace: ns.Name,
		}

		ginkgo.By("verify the workload is created", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, wl)).Should(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).Should(gomega.BeComparableTo([]kueue.PodSet{
					{
						Name:  kueue.NewPodSetReference(string(kfmpi.MPIReplicaTypeLauncher)),
						Count: 1,
						TopologyRequest: &kueue.PodSetTopologyRequest{
							Required:      new(utiltesting.DefaultBlockTopologyLevel),
							PodIndexLabel: new(kfmpi.ReplicaIndexLabel),
						},
					},
					{
						Name:  kueue.NewPodSetReference(string(kfmpi.MPIReplicaTypeWorker)),
						Count: 1,
						TopologyRequest: &kueue.PodSetTopologyRequest{
							Preferred:     new(utiltesting.DefaultRackTopologyLevel),
							PodIndexLabel: new(kfmpi.ReplicaIndexLabel),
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

var _ = ginkgo.Describe("MPIJob controller interacting with Workload controller when waitForPodsReady is enabled", func() {
	var (
		waitForPodsReady *configapi.WaitForPodsReady
		ns               *corev1.Namespace
		defaultFlavor    *kueue.ResourceFlavor
	)

	ginkgo.JustBeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetupWithConfiguration(
			&configapi.Configuration{WaitForPodsReady: waitForPodsReady},
			false,
			jobframework.WithWaitForPodsReady(waitForPodsReady),
		))

		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "core-")

		defaultFlavor = utiltestingapi.MakeResourceFlavor("default").
			NodeLabel(instanceKey, "default").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
	})

	ginkgo.JustAfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
	})

	ginkgo.When("unscheduledTimeout is configured", func() {
		const (
			unscheduledTimeout = 30 * time.Second
			workerReplicas     = 2
		)

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.WaitForPodsReadyUnscheduledTimeout, true)
			waitForPodsReady = &configapi.WaitForPodsReady{
				Timeout:            metav1.Duration{Duration: 5 * time.Minute},
				UnscheduledTimeout: &metav1.Duration{Duration: unscheduledTimeout},
				RecoveryTimeout:    &metav1.Duration{},
				RequeuingStrategy: &configapi.RequeuingStrategy{
					Timestamp:          new(configapi.EvictionTimestamp),
					BackoffBaseSeconds: new(int32(10)),
				},
			}
		})

		ginkgo.It("should report the PodsScheduled condition from the launcher and worker pods", func() {
			ginkgo.By("creating an MPIJob with a launcher and two workers")
			job := testingmpijob.MakeMPIJob(jobName, ns.Name).
				Queue("test-queue").
				GenericLauncherAndWorker().
				Parallelism(workerReplicas).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, job)
			jobKey := client.ObjectKeyFromObject(job)
			wlKey := types.NamespacedName{Name: workloadmpijob.GetWorkloadNameForMPIJob(job.Name, job.UID), Namespace: ns.Name}

			ginkgo.By("admitting the workload created for the MPIJob")
			wl := &kueue.Workload{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(wl.Spec.PodSets).To(gomega.HaveLen(2))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			podSetAssignments := make([]kueue.PodSetAssignment, 0, len(wl.Spec.PodSets))
			for _, podSet := range wl.Spec.PodSets {
				podSetAssignments = append(podSetAssignments, kueue.PodSetAssignment{
					Name: podSet.Name,
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: kueue.ResourceFlavorReference(defaultFlavor.Name),
					},
					Count: new(podSet.Count),
				})
			}
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, utiltestingapi.MakeAdmission("foo").
				PodSets(podSetAssignments...).
				Obj())
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, wl)

			ginkgo.By("checking the MPIJob is unsuspended with the workload annotations and the PodSet label on the launcher and worker pod templates")
			createdJob := &kfmpi.MPIJob{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, jobKey, createdJob)).To(gomega.Succeed())
				g.Expect(createdJob.Spec.RunPolicy.Suspend).To(gomega.Equal(new(false)))
				for replicaType, replicaSpec := range createdJob.Spec.MPIReplicaSpecs {
					g.Expect(replicaSpec.Template.Annotations).To(gomega.HaveKeyWithValue(kueue.WorkloadAnnotation, wlKey.Name), string(replicaType))
					g.Expect(replicaSpec.Template.Labels).To(gomega.HaveKeyWithValue(pkgconstants.PodSetLabel, string(kueue.NewPodSetReference(string(replicaType)))), string(replicaType))
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("creating unscheduled pods for the launcher and the workers from the pod templates")
			pods := make([]*corev1.Pod, 0, workerReplicas+1)
			for _, replicaSpec := range createdJob.Spec.MPIReplicaSpecs {
				template := replicaSpec.Template
				podSetName := template.Labels[pkgconstants.PodSetLabel]
				for i := range ptr.Deref(replicaSpec.Replicas, 1) {
					pod := testingpod.MakePod(fmt.Sprintf("%s-%d", podSetName, i), ns.Name).
						Annotation(kueue.WorkloadAnnotation, template.Annotations[kueue.WorkloadAnnotation]).
						Label(pkgconstants.PodSetLabel, podSetName).
						Obj()
					behavioral.MustCreate(ctx, k8sClient, pod)
					pods = append(pods, pod)
				}
			}
			gomega.Expect(pods).To(gomega.HaveLen(workerReplicas + 1))

			ginkgo.By("checking the PodsScheduled condition reports the unscheduled pods")
			unscheduled := metav1.Condition{
				Type:    kueue.WorkloadPodsScheduled,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForScheduling,
				Message: "At least one required pod is not scheduled",
			}
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, unscheduled)

			ginkgo.By("checking the PodsReady condition reports the unscheduled pods")
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForScheduling,
				Message: "Not all pods are ready or succeeded",
			})

			ginkgo.By("binding all the pods but one to a node")
			integration.BindPodWithNode(ctx, k8sClient, "node", pods[:len(pods)-1]...)

			ginkgo.By("checking the PodsScheduled condition keeps reporting the unscheduled pod")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlKey, wl)).To(gomega.Succeed())
				g.Expect(wl.Status.Conditions).To(gomega.ContainElement(
					gomega.BeComparableTo(unscheduled, behavioral.IgnoreConditionTimestampsAndObservedGeneration),
				))
			}, pkgconstants.UpdatesBatchPeriod+behavioral.ShortTimeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("binding the last pod to a node")
			integration.BindPodWithNode(ctx, k8sClient, "node", pods[len(pods)-1])

			ginkgo.By("checking the PodsScheduled condition reports all the pods scheduled")
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type:    kueue.WorkloadPodsScheduled,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadAllRequiredPodsScheduled,
				Message: "All required pods were scheduled or succeeded",
			})

			ginkgo.By("checking the PodsReady condition waits for the pods to start")
			behavioral.ExpectWorkloadToHaveConditions(ctx, k8sClient, wlKey, metav1.Condition{
				Type:    kueue.WorkloadPodsReady,
				Status:  metav1.ConditionFalse,
				Reason:  kueue.WorkloadWaitForStart,
				Message: "Not all pods are ready or succeeded",
			})
		})
	})
})
