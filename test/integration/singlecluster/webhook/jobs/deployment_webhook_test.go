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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueueconstants "sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	deploymentcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/deployment"
	podcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/util/kubeversion"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdeployment "sigs.k8s.io/kueue/pkg/util/testingjobs/deployment"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("Deployment Webhook", func() {
	var (
		ns         *corev1.Namespace
		deployment *appsv1.Deployment
	)

	ginkgo.BeforeEach(func() {
		discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		serverVersionFetcher = kubeversion.NewServerVersionFetcher(discoveryClient)
		err = serverVersionFetcher.FetchServerVersion()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			func(mgr ctrl.Manager, opts ...jobframework.Option) error {
				options := jobframework.ProcessOptions(opts...)
				configuration := &configapi.Configuration{}
				mgr.GetScheme().Default(configuration)
				failedCtrl, err := core.SetupControllers(mgr, options.Queues, options.Cache, configuration,
					core.SetupControllersOpts{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)
				return deploymentcontroller.SetupWebhook(mgr, opts...)
			},
			jobframework.WithKubeServerVersion(serverVersionFetcher),
		))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "deployment-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.When("the queue-name label is set", func() {
		ginkgo.BeforeEach(func() {
			ginkgo.By("Create deployment", func() {
				deployment = testingdeployment.MakeDeployment("deployment", ns.Name).
					Queue("user-queue").
					Obj()
				behavioral.MustCreate(ctx, k8sClient, deployment)
			})
		})

		ginkgo.It("should inject queue name to pod template labels", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				createdDeployment := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
				g.Expect(createdDeployment.Spec.Template.Labels[constants.QueueLabel]).
					To(
						gomega.Equal("user-queue"),
						"Queue name should be injected to pod template labels",
					)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should allow to change the queue name (ReadyReplicas = 0)", func() {
			createdDeployment := &appsv1.Deployment{}

			ginkgo.By("Change queue name", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					deploymentWrapper := &testingdeployment.DeploymentWrapper{Deployment: *createdDeployment}
					updatedDeployment := deploymentWrapper.Queue("another-queue").Obj()
					g.Expect(k8sClient.Update(ctx, updatedDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Check queue name is injected to pod template label", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					g.Expect(createdDeployment.Spec.Template.Labels[constants.QueueLabel]).
						To(
							gomega.Equal("another-queue"),
							"Queue name should be injected to pod template labels",
						)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("shouldn't allow to remove the queue label", func() {
			createdDeployment := &appsv1.Deployment{}

			ginkgo.By("Try to remove queue label", func() {
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
				delete(createdDeployment.Labels, constants.QueueLabel)
				gomega.Expect(k8sClient.Update(ctx, createdDeployment)).To(utiltesting.BeForbiddenError())
			})

			ginkgo.By("Check that queue label not deleted from pod template spec", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					g.Expect(createdDeployment.Spec.Template.Labels).Should(gomega.HaveKey(constants.QueueLabel))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should allow to add the priority class (ReadyReplicas > 0)", func() {
			createdDeployment := &appsv1.Deployment{}

			ginkgo.By("Update deployment status", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					createdDeployment.Status.Replicas = 1
					createdDeployment.Status.ReadyReplicas = 1
					g.Expect(k8sClient.Status().Update(ctx, createdDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Add the priority class", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					deploymentWrapper := &testingdeployment.DeploymentWrapper{Deployment: *createdDeployment}
					updatedDeployment := deploymentWrapper.Label(constants.WorkloadPriorityClassLabel, "high").Obj()
					g.Expect(k8sClient.Update(ctx, updatedDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Check the priority class is injected to pod template labels", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					g.Expect(createdDeployment.Spec.Template.Labels).
						To(gomega.HaveKeyWithValue(constants.WorkloadPriorityClassLabel, "high"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("shouldn't allow to remove the priority class (ReadyReplicas > 0)", func() {
			createdDeployment := &appsv1.Deployment{}

			ginkgo.By("Add the priority class", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					deploymentWrapper := &testingdeployment.DeploymentWrapper{Deployment: *createdDeployment}
					g.Expect(k8sClient.Update(ctx, deploymentWrapper.Label(constants.WorkloadPriorityClassLabel, "high").Obj())).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Update deployment status", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					createdDeployment.Status.Replicas = 1
					createdDeployment.Status.ReadyReplicas = 1
					g.Expect(k8sClient.Status().Update(ctx, createdDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Try to remove the priority class", func() {
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
				delete(createdDeployment.Labels, constants.WorkloadPriorityClassLabel)
				gomega.Expect(k8sClient.Update(ctx, createdDeployment)).To(utiltesting.BeForbiddenError())
			})
		})

		ginkgo.It("should allow to change the queue name (ReadyReplicas > 0)", func() {
			createdDeployment := &appsv1.Deployment{}

			ginkgo.By("Update deployment status", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					createdDeployment.Status.Replicas = 1
					createdDeployment.Status.ReadyReplicas = 1
					g.Expect(k8sClient.Status().Update(ctx, createdDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Change queue name", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					deploymentWrapper := &testingdeployment.DeploymentWrapper{Deployment: *createdDeployment}
					updatedDeployment := deploymentWrapper.Queue("another-queue").Obj()
					g.Expect(k8sClient.Update(ctx, updatedDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Check queue name is injected to pod template label", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					g.Expect(createdDeployment.Spec.Template.Labels[constants.QueueLabel]).
						To(
							gomega.Equal("another-queue"),
							"Queue name should be injected to pod template labels",
						)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("shouldn't allow to remove the queue label (ReadyReplicas > 0)", func() {
			createdDeployment := &appsv1.Deployment{}

			ginkgo.By("Update deployment status", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					createdDeployment.Status.Replicas = 1
					createdDeployment.Status.ReadyReplicas = 1
					g.Expect(k8sClient.Status().Update(ctx, createdDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Try to remove queue label", func() {
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
				delete(createdDeployment.Labels, constants.QueueLabel)
				gomega.Expect(k8sClient.Update(ctx, createdDeployment)).To(utiltesting.BeForbiddenError())
			})

			ginkgo.By("Check that queue label not deleted from pod template spec", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					g.Expect(createdDeployment.Spec.Template.Labels).Should(gomega.HaveKey(constants.QueueLabel))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("the queue-name label is not set", func() {
		ginkgo.BeforeEach(func() {
			ginkgo.By("Create deployment", func() {
				deployment = testingdeployment.MakeDeployment("deployment", ns.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, deployment)
			})
		})

		ginkgo.It("should not inject queue name to pod template labels", func() {
			createdDeployment := &appsv1.Deployment{}

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
				g.Expect(createdDeployment.Spec.Template.Labels[constants.QueueLabel]).
					To(
						gomega.BeEmpty(),
						"Queue name should not be injected to pod template labels",
					)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should allow to change the queue name", func() {
			createdDeployment := &appsv1.Deployment{}

			ginkgo.By("Change queue name", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					deploymentWrapper := &testingdeployment.DeploymentWrapper{Deployment: *createdDeployment}
					updatedDeployment := deploymentWrapper.Queue("user-queue").Obj()
					g.Expect(k8sClient.Update(ctx, updatedDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Check queue name is injected to pod template label", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					g.Expect(createdDeployment.Spec.Template.Labels[constants.QueueLabel]).
						To(
							gomega.Equal("user-queue"),
							"Queue name should be injected to pod template labels",
						)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should allow to set the queue name (ReadyReplicas > 0)", func() {
			createdDeployment := &appsv1.Deployment{}

			ginkgo.By("Update deployment status", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					createdDeployment.Status.Replicas = 1
					createdDeployment.Status.ReadyReplicas = 1
					g.Expect(k8sClient.Status().Update(ctx, createdDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Set queue name", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					deploymentWrapper := &testingdeployment.DeploymentWrapper{Deployment: *createdDeployment}
					updatedDeployment := deploymentWrapper.Queue("user-queue").Obj()
					g.Expect(k8sClient.Update(ctx, updatedDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Check queue name is injected to pod template label", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					g.Expect(createdDeployment.Spec.Template.Labels[constants.QueueLabel]).
						To(
							gomega.Equal("user-queue"),
							"Queue name should be injected to pod template labels",
						)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should allow to set the queue name and the priority class in one update (ReadyReplicas > 0)", func() {
			createdDeployment := &appsv1.Deployment{}

			ginkgo.By("Update deployment status", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					createdDeployment.Status.Replicas = 1
					createdDeployment.Status.ReadyReplicas = 1
					g.Expect(k8sClient.Status().Update(ctx, createdDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Set the queue name and the priority class", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					deploymentWrapper := &testingdeployment.DeploymentWrapper{Deployment: *createdDeployment}
					updatedDeployment := deploymentWrapper.Queue("user-queue").Label(constants.WorkloadPriorityClassLabel, "high").Obj()
					g.Expect(k8sClient.Update(ctx, updatedDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Check both labels are injected to pod template labels", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					g.Expect(createdDeployment.Spec.Template.Labels).To(gomega.HaveKeyWithValue(constants.QueueLabel, "user-queue"))
					g.Expect(createdDeployment.Spec.Template.Labels).To(gomega.HaveKeyWithValue(constants.WorkloadPriorityClassLabel, "high"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should keep a ready Deployment without a queue-name updatable after the default LocalQueue is created", func() {
			ginkgo.By("Marking the Deployment as ready", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					createdDeployment := &appsv1.Deployment{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
					createdDeployment.Status.Replicas = 1
					createdDeployment.Status.ReadyReplicas = 1
					g.Expect(k8sClient.Status().Update(ctx, createdDeployment)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})

			ginkgo.By("Creating the default LocalQueue")
			defaultLq := utiltestingapi.MakeLocalQueue("default", ns.Name).ClusterQueue("cq").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultLq)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultLq, true)
			})

			ginkgo.By("Waiting for the webhook to see the default LocalQueue")
			gomega.Eventually(func(g gomega.Gomega) {
				probe := testingdeployment.MakeDeployment("dep-probe", ns.Name).Obj()
				g.Expect(k8sClient.Create(ctx, probe, client.DryRunAll)).To(gomega.Succeed())
				g.Expect(probe.Labels).To(gomega.HaveKeyWithValue(constants.QueueLabel, "default"))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Updating the Deployment without the queue-name label")
			gomega.Eventually(func(g gomega.Gomega) {
				createdDeployment := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
				metav1.SetMetaDataAnnotation(&createdDeployment.ObjectMeta, "example.com/touched", "true")
				g.Expect(k8sClient.Update(ctx, createdDeployment)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			createdDeployment := &appsv1.Deployment{}
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(deployment), createdDeployment)).Should(gomega.Succeed())
			gomega.Expect(createdDeployment.Labels).NotTo(gomega.HaveKey(constants.QueueLabel))
			gomega.Expect(createdDeployment.Spec.Template.Labels).NotTo(gomega.HaveKey(constants.QueueLabel))
		})
	})

	// Regression test for GC teardown deadlock (mirrors the StatefulSet and
	// LeaderWorkerSet specs): when foreground and background deletion are mixed
	// in the same ownership chain, a child Deployment can get stuck in
	// Terminating because the webhook denied the GC's PATCH to remove the
	// foregroundDeletion finalizer (parent was already gone).
	ginkgo.When("a child Deployment is terminating with its parent already deleted", func() {
		ginkgo.It("Should allow removing foregroundDeletion finalizer", func() {
			deployGVK := appsv1.SchemeGroupVersion.WithKind("Deployment")

			// Create the parent Deployment (no finalizers, so it is deleted immediately).
			parentDeployment := testingdeployment.MakeDeployment("parent-deployment", ns.Name).Queue("user-queue").Obj()
			behavioral.MustCreate(ctx, k8sClient, parentDeployment)

			// Re-read to get the real UID assigned by the API server.
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentDeployment), parentDeployment)).To(gomega.Succeed())

			// Create the child Deployment with an ownerReference to the parent and
			// the foregroundDeletion finalizer (as the GC would add during teardown).
			childDeployment := testingdeployment.MakeDeployment("child-deployment", ns.Name).Obj()
			childDeployment.Finalizers = []string{metav1.FinalizerDeleteDependents}
			childDeployment.OwnerReferences = []metav1.OwnerReference{
				{
					APIVersion: deployGVK.GroupVersion().String(),
					Kind:       deployGVK.Kind,
					Name:       parentDeployment.Name,
					UID:        parentDeployment.UID,
					Controller: new(true),
				},
			}
			behavioral.MustCreate(ctx, k8sClient, childDeployment)

			// Delete the parent Deployment with background propagation: it has no
			// finalizers so it disappears from the API server immediately,
			// simulating the "background delete while foreground chain is active"
			// scenario described in the bug report.
			gomega.Expect(k8sClient.Delete(ctx, parentDeployment, &client.DeleteOptions{
				PropagationPolicy: new(metav1.DeletePropagationBackground),
			})).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentDeployment), &appsv1.Deployment{})).
					Should(gomega.MatchError(gomega.ContainSubstring("not found")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// Delete the child Deployment so it enters Terminating state.
			// The foregroundDeletion finalizer prevents it from being fully removed.
			gomega.Expect(k8sClient.Delete(ctx, childDeployment)).To(gomega.Succeed())

			var terminatingChild appsv1.Deployment
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(childDeployment), &terminatingChild)).To(gomega.Succeed())
				g.Expect(terminatingChild.DeletionTimestamp).NotTo(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// Simulate what the GC does: PATCH the child Deployment to remove the
			// foregroundDeletion finalizer.  Without the tolerance for deleting
			// objects this PATCH is denied by the mutating webhook with
			// "workload owner not found".
			patch := client.MergeFrom(terminatingChild.DeepCopy())
			terminatingChild.Finalizers = nil
			gomega.Expect(k8sClient.Patch(ctx, &terminatingChild, patch)).To(gomega.Succeed())
		})
	})
})

var _ = ginkgo.Describe("Deployment Webhook with managedJobsNamespaceSelector", func() {
	var (
		managedNs   *corev1.Namespace
		unmanagedNs *corev1.Namespace
	)

	ginkgo.BeforeEach(func() {
		discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		serverVersionFetcher = kubeversion.NewServerVersionFetcher(discoveryClient)
		gomega.Expect(serverVersionFetcher.FetchServerVersion()).To(gomega.Succeed())

		managedNs = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "deployment-managed-")
		unmanagedNs = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "deployment-unmanaged-")

		fwk.StartManagerForSpec(ctx, cfg, managerSetup(
			func(mgr ctrl.Manager, opts ...jobframework.Option) error {
				options := jobframework.ProcessOptions(opts...)
				configuration := &configapi.Configuration{}
				mgr.GetScheme().Default(configuration)
				failedCtrl, err := core.SetupControllers(mgr, options.Queues, options.Cache, configuration,
					core.SetupControllersOpts{})
				gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)
				if err := podcontroller.SetupWebhook(mgr, opts...); err != nil {
					return err
				}
				return deploymentcontroller.SetupWebhook(mgr, opts...)
			},
			jobframework.WithKubeServerVersion(serverVersionFetcher),
			jobframework.WithManagedJobsNamespaceSelector(behavioral.NewNamespaceSelectorExcluding(unmanagedNs.Name)),
		))
	})

	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, managedNs)).To(gomega.Succeed())
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, unmanagedNs)).To(gomega.Succeed())
	})

	// createPodFromTemplate mimics the ReplicaSet controller creating a Pod
	// from the Deployment's Pod template, so that the Pod webhook sees the
	// labels and annotations the Deployment webhook stamped on the template.
	createPodFromTemplate := func(deployment *appsv1.Deployment) *corev1.Pod {
		ginkgo.GinkgoHelper()
		pod := testingpod.MakePod(deployment.Name+"-pod", deployment.Namespace).Obj()
		pod.Labels = deployment.Spec.Template.Labels
		pod.Annotations = deployment.Spec.Template.Annotations
		behavioral.MustCreate(ctx, k8sClient, pod)
		return pod
	}

	ginkgo.It("should manage the Pods of a Deployment with a queue name in a managed namespace", func() {
		deployment := testingdeployment.MakeDeployment("deployment", managedNs.Name).Queue("user-queue").Obj()
		behavioral.MustCreate(ctx, k8sClient, deployment)

		gomega.Expect(deployment.Spec.Template.Annotations).
			To(gomega.HaveKeyWithValue(podconstants.SuspendedByParentAnnotation, deploymentcontroller.FrameworkName))
		gomega.Expect(deployment.Spec.Template.Labels).
			To(gomega.HaveKeyWithValue(kueueconstants.ManagedByKueueLabelKey, kueueconstants.ManagedByKueueLabelValue))

		pod := createPodFromTemplate(deployment)
		gomega.Expect(pod.Spec.SchedulingGates).
			To(gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}))
	})

	// Kueue does not reconcile Pods in a namespace that managedJobsNamespaceSelector
	// doesn't match, so a Pod gated there is never ungated.
	ginkgo.It("should not manage the Pods of a Deployment with a queue name in an unmanaged namespace", func() {
		deployment := testingdeployment.MakeDeployment("deployment", unmanagedNs.Name).Queue("user-queue").Obj()
		behavioral.MustCreate(ctx, k8sClient, deployment)

		gomega.Expect(deployment.Spec.Template.Annotations).
			NotTo(gomega.HaveKey(podconstants.SuspendedByParentAnnotation))
		gomega.Expect(deployment.Spec.Template.Labels).
			NotTo(gomega.HaveKey(kueueconstants.ManagedByKueueLabelKey))

		pod := createPodFromTemplate(deployment)
		gomega.Expect(pod.Spec.SchedulingGates).
			NotTo(gomega.ContainElement(corev1.PodSchedulingGate{Name: podconstants.SchedulingGateName}))
	})
})
