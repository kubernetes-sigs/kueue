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

package jobs

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/raycluster"
	workloadrayjob "sigs.k8s.io/kueue/pkg/controller/jobs/rayjob"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingraycluster "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	testingrayjob "sigs.k8s.io/kueue/pkg/util/testingjobs/rayjob"
	"sigs.k8s.io/kueue/pkg/webhooks"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("RayCluster Webhook", func() {
	var ns *corev1.Namespace

	ginkgo.When("With manageJobsWithoutQueueName disabled", func() {
		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(raycluster.SetupRayClusterWebhook))
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "raycluster-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})

		ginkgo.It("the creation doesn't succeed if the queue name is invalid", func() {
			job := testingraycluster.MakeCluster("raycluster", ns.Name).Queue("indexed_job").Obj()
			err := k8sClient.Create(ctx, job)
			gomega.Expect(err).Should(gomega.HaveOccurred())
			gomega.Expect(err).Should(utiltesting.BeForbiddenError())
		})

		ginkgo.It("should reject removing the queue name from an unsuspended RayCluster", func() {
			cluster := testingraycluster.MakeCluster("raycluster", ns.Name).Queue("queue-name").Obj()
			behavioral.MustCreate(ctx, k8sClient, cluster)

			lookupKey := types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}
			createdCluster := &rayv1.RayCluster{}
			gomega.Expect(k8sClient.Get(ctx, lookupKey, createdCluster)).Should(gomega.Succeed())

			// Simulate an unsuspended cluster updating other fields while retaining the queue name.
			createdCluster.Spec.Suspend = new(false)
			gomega.Expect(k8sClient.Update(ctx, createdCluster)).Should(gomega.Succeed())

			// Simulate an unsuspended cluster dropping its queue name to become unmanaged.
			gomega.Expect(k8sClient.Get(ctx, lookupKey, createdCluster)).Should(gomega.Succeed())
			delete(createdCluster.Labels, controllerconstants.QueueLabel)
			err := k8sClient.Update(ctx, createdCluster)
			gomega.Expect(err).Should(gomega.HaveOccurred())
			gomega.Expect(err).Should(utiltesting.BeForbiddenError())
		})

		ginkgo.When("ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp is enabled", func() {
			ginkgo.BeforeEach(func() {
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, true)
			})

			ginkgo.It("should reject a negative partial scale-up min start count on a worker group on create", func() {
				cluster := testingraycluster.MakeCluster("raycluster", ns.Name).
					Queue("queue-name").
					NodeAnnotation(rayv1.WorkerNode, constants.PodSetPartialScaleUpMinStartCountAnnotation, "-1").
					Obj()
				gomega.Expect(k8sClient.Create(ctx, cluster)).Should(integration.BeForbiddenErrorWithMessage(
					"spec.workerGroupSpecs[0].template.metadata.annotations[" + constants.PodSetPartialScaleUpMinStartCountAnnotation + `]: Invalid value: "-1": must be a non-negative integer`))
			})

			ginkgo.It("should reject a negative partial scale-up min start count set on a worker group on update", func() {
				cluster := testingraycluster.MakeCluster("raycluster", ns.Name).
					Queue("queue-name").
					NodeAnnotation(rayv1.WorkerNode, constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cluster)

				createdCluster := &rayv1.RayCluster{}
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), createdCluster)).Should(gomega.Succeed())
				createdCluster.Spec.WorkerGroupSpecs[0].Template.Annotations[constants.PodSetPartialScaleUpMinStartCountAnnotation] = "-1"
				gomega.Expect(k8sClient.Update(ctx, createdCluster)).Should(integration.BeForbiddenErrorWithMessage(
					"spec.workerGroupSpecs[0].template.metadata.annotations[" + constants.PodSetPartialScaleUpMinStartCountAnnotation + `]: Invalid value: "-1": must be a non-negative integer`))
			})

			ginkgo.It("should allow changing the partial scale-up min start count of a worker group", func() {
				cluster := testingraycluster.MakeCluster("raycluster", ns.Name).
					Queue("queue-name").
					NodeAnnotation(rayv1.WorkerNode, constants.PodSetPartialScaleUpMinStartCountAnnotation, "1").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, cluster)

				createdCluster := &rayv1.RayCluster{}
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), createdCluster)).Should(gomega.Succeed())
				createdCluster.Spec.WorkerGroupSpecs[0].Template.Annotations[constants.PodSetPartialScaleUpMinStartCountAnnotation] = "2"
				gomega.Expect(k8sClient.Update(ctx, createdCluster)).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("With manageJobsWithoutQueueName enabled", func() {
		ginkgo.BeforeEach(func() {
			fwk.StartManagerForSpec(ctx, cfg, managerSetup(func(mgr ctrl.Manager, opts ...jobframework.Option) error {
				integrationManager := jobframework.ProcessOptions(opts...).IntegrationManager
				reconciler, err := raycluster.NewReconciler(
					ctx,
					mgr.GetClient(),
					mgr.GetFieldIndexer(),
					mgr.GetEventRecorder(constants.JobControllerName),
					opts...)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = raycluster.SetupIndexes(ctx, mgr.GetFieldIndexer())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = reconciler.SetupWithManager(mgr)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = raycluster.SetupRayClusterWebhook(mgr, opts...)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				reconciler, err = workloadrayjob.NewReconciler(
					ctx,
					mgr.GetClient(),
					mgr.GetFieldIndexer(),
					mgr.GetEventRecorder(constants.JobControllerName),
					opts...)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = workloadrayjob.SetupIndexes(ctx, mgr.GetFieldIndexer())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = reconciler.SetupWithManager(mgr)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = workloadrayjob.SetupRayJobWebhook(mgr, opts...)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				integrationManager.EnableIntegration(workloadrayjob.FrameworkName)

				failedWebhook, err := webhooks.Setup(mgr, nil)
				gomega.Expect(err).ToNot(gomega.HaveOccurred(), "webhook", failedWebhook)

				return nil
			}, jobframework.WithManageJobsWithoutQueueName(true), jobframework.WithManagedJobsNamespaceSelector(behavioral.NewNamespaceSelectorExcluding("unmanaged-ns"))))
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "raycluster-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})

		ginkgo.It("Should not suspend a cluster if the parent's workload exist and is admitted", framework.SlowSpec, func() {
			ginkgo.By("Creating the parent job which has a queue name")
			parentJob := testingrayjob.MakeJob("parent-job", ns.Name).
				Queue("test").
				Suspend(false).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, parentJob)

			lookupKey := types.NamespacedName{Name: parentJob.Name, Namespace: ns.Name}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, lookupKey, parentJob)).To(gomega.Succeed())
				parentJob.Status.JobDeploymentStatus = rayv1.JobDeploymentStatusSuspended
				g.Expect(k8sClient.Status().Update(ctx, parentJob)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Fetching the workload created for the job")
			createdWorkload := &kueue.Workload{}
			wlLookupKey := types.NamespacedName{Name: workloadrayjob.GetWorkloadNameForRayJob(parentJob.Name, parentJob.UID), Namespace: ns.Name}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Admitting the workload created for the job")
			admission := utiltestingapi.MakeAdmission("foo").PodSets(
				kueue.PodSetAssignment{
					Name: createdWorkload.Spec.PodSets[0].Name,
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
				}, kueue.PodSetAssignment{
					Name: createdWorkload.Spec.PodSets[1].Name,
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
				},
				kueue.PodSetAssignment{
					Name: createdWorkload.Spec.PodSets[2].Name,
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU: "default",
					},
				},
			).Obj()
			integration.SetQuotaReservation(ctx, k8sClient, wlLookupKey, admission)
			integration.SyncAdmittedConditionForWorkloads(ctx, k8sClient, createdWorkload)
			gomega.Expect(k8sClient.Get(ctx, wlLookupKey, createdWorkload)).To(gomega.Succeed())

			ginkgo.By("Creating the child cluster")
			childCluster := testingraycluster.MakeCluster("raycluster", ns.Name).
				Suspend(false).
				Obj()
			gomega.Expect(ctrl.SetControllerReference(parentJob, childCluster, k8sClient.Scheme())).To(gomega.Succeed())
			behavioral.MustCreate(ctx, k8sClient, childCluster)

			ginkgo.By("Checking that the child cluster is not suspended")
			childClusterKey := client.ObjectKeyFromObject(childCluster)
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, childClusterKey, childCluster)).To(gomega.Succeed())
				g.Expect(childCluster.Spec.Suspend).To(gomega.Equal(new(false)))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
