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
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobs/statefulset"
	"sigs.k8s.io/kueue/pkg/util/kubeversion"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingstatefulset "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("StatefulSet Webhook", func() {
	var ns *corev1.Namespace

	ginkgo.When("with pod integration enabled", func() {
		ginkgo.BeforeEach(func() {
			discoveryClient, err := discovery.NewDiscoveryClientForConfig(cfg)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			serverVersionFetcher = kubeversion.NewServerVersionFetcher(discoveryClient)
			err = serverVersionFetcher.FetchServerVersion()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			fwk.StartManagerForSpec(ctx, cfg, managerSetup(
				statefulset.SetupWebhook,
				jobframework.WithManageJobsWithoutQueueName(false),
				jobframework.WithKubeServerVersion(serverVersionFetcher),
			))
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "statefulset-")
		})
		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
		})

		ginkgo.When("The queue-name label is set", func() {
			ginkgo.It("Should inject SuspendedByParentAnnotation to pod template annotations", func() {
				sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).Queue("user-queue").Obj()
				behavioral.MustCreate(ctx, k8sClient, sts)

				gomega.Eventually(func(g gomega.Gomega) {
					createdStatefulSet := &appsv1.StatefulSet{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdStatefulSet)).Should(gomega.Succeed())
					g.Expect(createdStatefulSet.Spec.Template.Annotations[podconstants.SuspendedByParentAnnotation]).
						To(
							gomega.Equal("statefulset"),
							"SuspendedByParentAnnotation should be injected to pod template annotations",
						)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.When("The queue-name label is not set", func() {
			ginkgo.It("Should not inject queue name to pod template labels", func() {
				sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, sts)

				gomega.Eventually(func(g gomega.Gomega) {
					createdStatefulSet := &appsv1.StatefulSet{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), createdStatefulSet)).Should(gomega.Succeed())
					g.Expect(createdStatefulSet.Spec.Template.Labels[constants.QueueLabel]).
						To(
							gomega.BeEmpty(),
							"Queue name should not be injected to pod template labels",
						)
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should reject updates with conflicting TAS annotations", func() {
			sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).
				Queue("user-queue").
				PodTemplateAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, sts)

			created := &appsv1.StatefulSet{}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), created)).To(gomega.Succeed())
				created.Spec.Template.Annotations[kueue.PodSetUnconstrainedTopologyAnnotation] = "true"
				g.Expect(k8sClient.Update(ctx, created)).To(gomega.SatisfyAll(
					integration.BeForbiddenErrorWithMessage("spec.template.metadata.annotations"),
					gomega.MatchError(gomega.ContainSubstring("must not contain more than one topology annotation")),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should reject adding a limit of a resource that the container does not request", func() {
			sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, sts)

			created := &appsv1.StatefulSet{}
			ginkgo.By("Adding a memory limit without a memory request is rejected by the webhook", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), created)).To(gomega.Succeed())
					created.Spec.Template.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					}
					g.Expect(k8sClient.Update(ctx, created)).To(integration.BeForbiddenErrorWithMessage(
						"spec.template.spec: Forbidden: " + jobframework.EffectiveRequestsChangedErrMessage,
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should allow changing the limit of a resource that the container requests", func() {
			sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceCPU, "2").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, sts)

			created := &appsv1.StatefulSet{}
			ginkgo.By("Raising the CPU limit of a container that requests CPU is accepted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), created)).To(gomega.Succeed())
					created.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("3")
					g.Expect(k8sClient.Update(ctx, created)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("Should reject turning an init container into a sidecar when its LimitRange default increases the effective requests", func() {
			limitRange := utiltesting.MakeLimitRange("limits", ns.Name).
				WithValue("DefaultRequest", corev1.ResourceCPU, "2").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, limitRange)

			sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				InitContainer(*utiltesting.MakeContainer().Name("init").Image("pause").Obj()).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, sts)

			created := &appsv1.StatefulSet{}
			ginkgo.By("Turning the init container without requests into a sidecar is rejected by the webhook", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), created)).To(gomega.Succeed())
					created.Spec.Template.Spec.InitContainers[0].RestartPolicy = new(corev1.ContainerRestartPolicyAlways)
					// A dry run keeps the StatefulSet unchanged when the webhook does not
					// see the LimitRange yet, so that the next attempt still turns the init
					// container into a sidecar.
					g.Expect(k8sClient.Update(ctx, created, client.DryRunAll)).
						To(integration.BeForbiddenErrorWithMessage("spec.template.spec: Forbidden: " + jobframework.EffectiveRequestsChangedErrMessage + " (per pod: cpu: 2 -> 3)"))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.When("The default WorkloadPriorityClass is created after the StatefulSet", func() {
			markReady := func(sts *appsv1.StatefulSet) {
				ginkgo.By("Marking the StatefulSet as ready")
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
					sts.Status.Replicas = 1
					sts.Status.ReadyReplicas = 1
					g.Expect(k8sClient.Status().Update(ctx, sts)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			createDefaultWPC := func() {
				ginkgo.By("Creating the default WorkloadPriorityClass")
				defaultWPC := utiltestingapi.MakeWorkloadPriorityClass(constants.DefaultWorkloadPriorityClassName).PriorityValue(100).Obj()
				behavioral.MustCreate(ctx, k8sClient, defaultWPC)
				ginkgo.DeferCleanup(func() {
					behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultWPC, true)
				})

				ginkgo.By("Waiting for the webhook to see the default WorkloadPriorityClass")
				gomega.Eventually(func(g gomega.Gomega) {
					probe := testingstatefulset.MakeStatefulSet("sts-probe", ns.Name).Obj()
					g.Expect(k8sClient.Create(ctx, probe, client.DryRunAll)).To(gomega.Succeed())
					g.Expect(probe.Labels).To(gomega.HaveKeyWithValue(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			updateWithoutPriorityClassLabel := func(sts *appsv1.StatefulSet) {
				ginkgo.By("Updating the StatefulSet without the priority class label")
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
					delete(sts.Labels, constants.WorkloadPriorityClassLabel)
					metav1.SetMetaDataAnnotation(&sts.ObjectMeta, "example.com/touched", "true")
					g.Expect(k8sClient.Update(ctx, sts)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			ginkgo.It("Should not add the label to a ready StatefulSet that does not have it", func() {
				sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, sts)
				markReady(sts)
				createDefaultWPC()

				updateWithoutPriorityClassLabel(sts)
				gomega.Expect(sts.Labels).NotTo(gomega.HaveKey(constants.WorkloadPriorityClassLabel))
			})

			ginkgo.It("Should add the label to a not ready StatefulSet that does not have it", func() {
				sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).Obj()
				behavioral.MustCreate(ctx, k8sClient, sts)
				createDefaultWPC()

				updateWithoutPriorityClassLabel(sts)
				gomega.Expect(sts.Labels).To(gomega.HaveKeyWithValue(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName))
			})

			ginkgo.It("Should add the label back to a ready StatefulSet whose update drops it", func() {
				sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).
					Label(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, sts)
				markReady(sts)
				createDefaultWPC()

				updateWithoutPriorityClassLabel(sts)
				gomega.Expect(sts.Labels).To(gomega.HaveKeyWithValue(constants.WorkloadPriorityClassLabel, constants.DefaultWorkloadPriorityClassName))
			})
		})

		// Regression test for GC teardown deadlock:
		// When foreground and background deletion are mixed in the same ownership chain,
		// a child STS can get stuck in Terminating because the webhook denied the GC's
		// PATCH to remove the foregroundDeletion finalizer (parent was already gone).
		ginkgo.When("a child StatefulSet is terminating with its parent already deleted", func() {
			ginkgo.It("Should allow removing foregroundDeletion finalizer", func() {
				stsGVK := appsv1.SchemeGroupVersion.WithKind("StatefulSet")

				// Create the parent STS (no finalizers, so it is deleted immediately).
				parentSTS := testingstatefulset.MakeStatefulSet("parent-sts", ns.Name).Queue("user-queue").Obj()
				behavioral.MustCreate(ctx, k8sClient, parentSTS)

				// Re-read to get the real UID assigned by the API server.
				gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentSTS), parentSTS)).To(gomega.Succeed())

				// Create the child STS with an ownerReference to the parent and the
				// foregroundDeletion finalizer (as the GC would add during teardown).
				childSTS := testingstatefulset.MakeStatefulSet("child-sts", ns.Name).Obj()
				childSTS.Finalizers = []string{metav1.FinalizerDeleteDependents}
				childSTS.OwnerReferences = []metav1.OwnerReference{
					{
						APIVersion: stsGVK.GroupVersion().String(),
						Kind:       stsGVK.Kind,
						Name:       parentSTS.Name,
						UID:        parentSTS.UID,
						Controller: new(true),
					},
				}
				behavioral.MustCreate(ctx, k8sClient, childSTS)

				// Delete the parent STS with background propagation: it has no
				// finalizers so it disappears from the API server immediately,
				// simulating the "background delete while foreground chain is active"
				// scenario described in the bug report.
				gomega.Expect(k8sClient.Delete(ctx, parentSTS, &client.DeleteOptions{
					PropagationPolicy: new(metav1.DeletePropagationBackground),
				})).To(gomega.Succeed())

				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentSTS), &appsv1.StatefulSet{})).
						Should(gomega.MatchError(gomega.ContainSubstring("not found")))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				// Delete the child STS so it enters Terminating state.
				// The foregroundDeletion finalizer prevents it from being fully removed.
				gomega.Expect(k8sClient.Delete(ctx, childSTS)).To(gomega.Succeed())

				var terminatingChild appsv1.StatefulSet
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(childSTS), &terminatingChild)).To(gomega.Succeed())
					g.Expect(terminatingChild.DeletionTimestamp).NotTo(gomega.BeNil())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

				// Simulate what the GC does: PATCH the child STS to remove the
				// foregroundDeletion finalizer.  Without the fix this PATCH is denied
				// by the mutating webhook with "workload owner not found".
				patch := client.MergeFrom(terminatingChild.DeepCopy())
				terminatingChild.Finalizers = nil
				gomega.Expect(k8sClient.Patch(ctx, &terminatingChild, patch)).To(gomega.Succeed())
			})
		})

		ginkgo.It("Should reject resizing through the scale subresource", func() {
			sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).Queue("user-queue").Replicas(3).Obj()
			behavioral.MustCreate(ctx, k8sClient, sts)

			scale := &autoscalingv1.Scale{Spec: autoscalingv1.ScaleSpec{Replicas: 5}}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
				err := k8sClient.SubResource("scale").Update(ctx, sts, client.WithSubResourceBody(scale))
				g.Expect(err).To(gomega.SatisfyAll(
					utiltesting.BeForbiddenError(),
					gomega.MatchError(gomega.ContainSubstring("spec.replicas: Invalid value")),
					gomega.MatchError(gomega.ContainSubstring("field is immutable")),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should allow scaling to zero through the scale subresource", func() {
			sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).Queue("user-queue").Replicas(3).Obj()
			behavioral.MustCreate(ctx, k8sClient, sts)

			scale := &autoscalingv1.Scale{Spec: autoscalingv1.ScaleSpec{Replicas: 0}}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
				g.Expect(k8sClient.SubResource("scale").Update(ctx, sts, client.WithSubResourceBody(scale))).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("Should reject scaling up while scale-down is still in progress", func() {
			sts := testingstatefulset.MakeStatefulSet("sts", ns.Name).Queue("user-queue").Replicas(0).Obj()
			behavioral.MustCreate(ctx, k8sClient, sts)

			ginkgo.By("Setting status.replicas=1 through the status subresource")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
				sts.Status.Replicas = 1
				g.Expect(k8sClient.Status().Update(ctx, sts)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("Rejecting scale-up through the scale subresource while pods are terminating")
			scale := &autoscalingv1.Scale{Spec: autoscalingv1.ScaleSpec{Replicas: 3}}
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(gomega.Succeed())
				err := k8sClient.SubResource("scale").Update(ctx, sts, client.WithSubResourceBody(scale))
				g.Expect(err).To(gomega.SatisfyAll(
					utiltesting.BeForbiddenError(),
					gomega.MatchError(gomega.ContainSubstring("spec.replicas: Forbidden")),
					gomega.MatchError(gomega.ContainSubstring("scaling down is still in progress")),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})
