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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/leaderworkerset"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingleaderworkerset "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

const effectiveRequestsChangedErr = "spec.leaderWorkerTemplate.workerTemplate.spec: Forbidden: " + jobframework.EffectiveRequestsChangedErrMessage

var _ = ginkgo.Describe("LeaderWorkerSet Webhook", func() {
	var ns *corev1.Namespace

	ginkgo.BeforeEach(func() {
		fwk.StartManagerForSpec(ctx, cfg, managerSetup(func(mgr ctrl.Manager, opts ...jobframework.Option) error {
			// The webhook reads the LimitRanges through the index of the manager cache.
			if err := indexer.Setup(ctx, mgr.GetFieldIndexer()); err != nil {
				return err
			}
			return leaderworkerset.SetupWebhook(mgr, opts...)
		}, jobframework.WithManageJobsWithoutQueueName(false)))
		ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "lws-webhook-")
	})
	ginkgo.AfterEach(func() {
		gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
	})

	ginkgo.When("the LeaderWorkerSet is managed by Kueue", func() {
		ginkgo.It("should reject increasing the leaderWorkerTemplate size", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Size(2).
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Increasing the size is rejected by the webhook", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					createdLws.Spec.LeaderWorkerTemplate.Size = new(int32(10))
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.SatisfyAll(
						utiltesting.BeForbiddenError(),
						gomega.MatchError(gomega.ContainSubstring("spec.leaderWorkerTemplate.size")),
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should reject decreasing the leaderWorkerTemplate size", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Size(2).
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Decreasing the size is rejected by the webhook", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					createdLws.Spec.LeaderWorkerTemplate.Size = new(int32(1))
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.SatisfyAll(
						utiltesting.BeForbiddenError(),
						gomega.MatchError(gomega.ContainSubstring("spec.leaderWorkerTemplate.size")),
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should allow changing replicas", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Replicas(1).
				Size(2).
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Increasing replicas is accepted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					createdLws.Spec.Replicas = new(int32(3))
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should allow changing container fields that are not part of the pod shape", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				LeaderTemplate(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: "pause",
							},
						},
					},
				}).
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			updateContainers := func(mutate func(*corev1.Container)) {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					mutate(&createdLws.Spec.LeaderWorkerTemplate.LeaderTemplate.Spec.Containers[0])
					mutate(&createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0])
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			}

			ginkgo.By("Changing the command is accepted", func() {
				updateContainers(func(c *corev1.Container) {
					c.Command = []string{"/bin/sh", "-c"}
				})
			})

			ginkgo.By("Changing the args is accepted", func() {
				updateContainers(func(c *corev1.Container) {
					c.Args = []string{"sleep", "3600"}
				})
			})

			ginkgo.By("Changing the env is accepted", func() {
				updateContainers(func(c *corev1.Container) {
					c.Env = []corev1.EnvVar{{Name: "FOO", Value: "bar"}}
				})
			})

			ginkgo.By("Changing the image is accepted", func() {
				updateContainers(func(c *corev1.Container) {
					c.Image = "pause:new"
				})
			})
		})

		ginkgo.It("should reject changing container requests", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Changing the worker container requests is rejected by the webhook", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					}
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.SatisfyAll(
						utiltesting.BeForbiddenError(),
						gomega.MatchError(gomega.ContainSubstring(effectiveRequestsChangedErr)),
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should reject groupIdentity Hash", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				GroupIdentity(leaderworkersetv1.GroupIdentityHash).
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			gomega.Expect(k8sClient.Create(ctx, lws)).To(gomega.SatisfyAll(
				utiltesting.BeForbiddenError(),
				gomega.MatchError(gomega.ContainSubstring("spec.groupIdentity")),
			))
		})

		ginkgo.It("should allow adding an init container that keeps the effective requests", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Adding an init container within the effective requests is accepted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.InitContainers = []corev1.Container{
						*utiltesting.MakeContainer().Name("init").Image(createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image).WithResourceReq(corev1.ResourceCPU, "500m").Obj(),
					}
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should reject adding an init container that increases the effective requests", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Adding an init container above the effective requests is rejected by the webhook", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.InitContainers = []corev1.Container{
						*utiltesting.MakeContainer().Name("init").Image(createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image).WithResourceReq(corev1.ResourceCPU, "2").Obj(),
					}
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.SatisfyAll(
						utiltesting.BeForbiddenError(),
						gomega.MatchError(gomega.ContainSubstring(effectiveRequestsChangedErr)),
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should allow adding a container without requests", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Adding a container without requests is accepted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					podSpec := &createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec
					podSpec.Containers = append(podSpec.Containers, *utiltesting.MakeContainer().Name("sidecar").Image(podSpec.Containers[0].Image).Obj())
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should reject adding a container that increases the effective requests", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Adding a container with requests is rejected by the webhook", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					podSpec := &createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec
					podSpec.Containers = append(podSpec.Containers, *utiltesting.MakeContainer().Name("sidecar").Image(podSpec.Containers[0].Image).WithResourceReq(corev1.ResourceCPU, "100m").Obj())
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.SatisfyAll(
						utiltesting.BeForbiddenError(),
						gomega.MatchError(gomega.ContainSubstring(effectiveRequestsChangedErr)),
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should reject adding a host port", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Adding a container with a host port is rejected by the webhook", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					podSpec := &createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec
					podSpec.Containers = append(podSpec.Containers, *utiltesting.MakeContainer().Name("proxy").Image(podSpec.Containers[0].Image).Port(8080, 8080, corev1.ProtocolTCP).Obj())
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.SatisfyAll(
						utiltesting.BeForbiddenError(),
						gomega.MatchError(gomega.ContainSubstring("spec.leaderWorkerTemplate.workerTemplate.spec.containers[1].ports[0].hostPort: Forbidden: host ports cannot be added")),
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should reject adding a limit of a resource that the container does not request", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ValidateEffectiveRequestsOnPodTemplateUpdate, true)
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Adding a memory limit without a memory request is rejected by the webhook", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					}
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.SatisfyAll(
						utiltesting.BeForbiddenError(),
						gomega.MatchError(gomega.ContainSubstring(effectiveRequestsChangedErr)),
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should allow changing the limit of a resource that the container requests", func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.ValidateEffectiveRequestsOnPodTemplateUpdate, true)
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				Limit(corev1.ResourceCPU, "2").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Raising the CPU limit of a container that requests CPU is accepted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("3")
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should reject adding an init container whose LimitRange default increases the effective requests", func() {
			limitRange := utiltesting.MakeLimitRange("limits", ns.Name).
				WithValue("DefaultRequest", corev1.ResourceCPU, "2").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, limitRange)

			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Request(corev1.ResourceCPU, "1").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Adding an init container without requests is rejected by the webhook", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.InitContainers = []corev1.Container{
						*utiltesting.MakeContainer().Name("init").Image(createdLws.Spec.LeaderWorkerTemplate.WorkerTemplate.Spec.Containers[0].Image).Obj(),
					}
					// A dry run keeps the LeaderWorkerSet unchanged when the webhook does
					// not see the LimitRange yet, so that the next attempt still adds the
					// init container.
					g.Expect(k8sClient.Update(ctx, createdLws, client.DryRunAll)).To(gomega.SatisfyAll(
						utiltesting.BeForbiddenError(),
						gomega.MatchError(gomega.ContainSubstring(effectiveRequestsChangedErr)),
					))
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.It("should allow LeaderWorkerSet with grouping and slicing", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Queue("user-queue").
				Size(5).
				LeaderTemplate(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: "pause",
							},
						},
					},
				}).
				LeaderTemplateSpecAnnotation(kueue.PodSetGroupName, "test-group").
				LeaderTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				WorkerTemplateSpecAnnotation(kueue.PodSetGroupName, "test-group").
				WorkerTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				WorkerTemplateSpecAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/rack").
				WorkerTemplateSpecAnnotation(kueue.PodSetSliceSizeAnnotation, "2").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)
		})

		ginkgo.It("should allow LeaderWorkerSet with grouping and multi-layer slicing constraints", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws-multi-layer", ns.Name).
				Queue("user-queue").
				Size(5).
				LeaderTemplate(corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "c",
								Image: "pause",
							},
						},
					},
				}).
				LeaderTemplateSpecAnnotation(kueue.PodSetGroupName, "test-group").
				LeaderTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				WorkerTemplateSpecAnnotation(kueue.PodSetGroupName, "test-group").
				WorkerTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
				WorkerTemplateSpecAnnotation(kueue.PodSetSliceRequiredTopologyConstraintsAnnotation, `[{"topology":"cloud.com/rack","size":2}]`).
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)
		})

		ginkgo.When("the TASGroupedPodSetSlicing feature gate is disabled", func() {
			ginkgo.BeforeEach(func() {
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.TASGroupedPodSetSlicing, false)
			})

			ginkgo.It("should reject LeaderWorkerSet with grouping and slicing", func() {
				lws := testingleaderworkerset.MakeLeaderWorkerSet("lws-disabled", ns.Name).
					Queue("user-queue").
					Size(5).
					LeaderTemplate(corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:  "c",
									Image: "pause",
								},
							},
						},
					}).
					LeaderTemplateSpecAnnotation(kueue.PodSetGroupName, "test-group").
					LeaderTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
					WorkerTemplateSpecAnnotation(kueue.PodSetGroupName, "test-group").
					WorkerTemplateSpecAnnotation(kueue.PodSetRequiredTopologyAnnotation, "cloud.com/block").
					WorkerTemplateSpecAnnotation(kueue.PodSetSliceRequiredTopologyAnnotation, "cloud.com/rack").
					WorkerTemplateSpecAnnotation(kueue.PodSetSliceSizeAnnotation, "2").
					RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
					Obj()
				gomega.Expect(k8sClient.Create(ctx, lws)).Should(gomega.SatisfyAll(
					utiltesting.BeForbiddenError(),
					gomega.MatchError(gomega.ContainSubstring(kueue.PodSetGroupName)),
				))
			})
		})

		ginkgo.When("the LWSImmutableGroupSize feature gate is disabled", func() {
			ginkgo.BeforeEach(func() {
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.LWSImmutableGroupSize, false)
			})

			ginkgo.It("should allow increasing the leaderWorkerTemplate size", func() {
				lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
					Queue("user-queue").
					Size(2).
					RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, lws)

				createdLws := &leaderworkersetv1.LeaderWorkerSet{}
				ginkgo.By("Increasing the size is accepted", func() {
					gomega.Eventually(func(g gomega.Gomega) {
						g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
						createdLws.Spec.LeaderWorkerTemplate.Size = new(int32(10))
						g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.Succeed())
					}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
				})
			})
		})

		ginkgo.When("the LeaderWorkerSetRejectGroupIdentityHash feature gate is disabled", func() {
			ginkgo.BeforeEach(func() {
				features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.LeaderWorkerSetRejectGroupIdentityHash, false)
			})

			ginkgo.It("should allow groupIdentity Hash", func() {
				lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
					Queue("user-queue").
					GroupIdentity(leaderworkersetv1.GroupIdentityHash).
					RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
					Obj()
				behavioral.MustCreate(ctx, k8sClient, lws)
			})
		})
	})

	ginkgo.When("the LeaderWorkerSet is not managed by Kueue", func() {
		ginkgo.It("should allow groupIdentity Hash", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				GroupIdentity(leaderworkersetv1.GroupIdentityHash).
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)
		})

		ginkgo.It("should allow increasing the leaderWorkerTemplate size", func() {
			lws := testingleaderworkerset.MakeLeaderWorkerSet("lws", ns.Name).
				Size(2).
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, lws)

			createdLws := &leaderworkersetv1.LeaderWorkerSet{}
			ginkgo.By("Increasing the size is accepted", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lws), createdLws)).To(gomega.Succeed())
					createdLws.Spec.LeaderWorkerTemplate.Size = new(int32(10))
					g.Expect(k8sClient.Update(ctx, createdLws)).To(gomega.Succeed())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	// Regression test for GC teardown deadlock:
	// When foreground and background deletion are mixed in the same ownership chain,
	// a child LeaderWorkerSet can get stuck in Terminating because the webhook denied
	// the GC's PATCH to remove the foregroundDeletion finalizer (parent was already gone).
	ginkgo.When("a child LeaderWorkerSet is terminating with its parent already deleted", func() {
		ginkgo.It("Should allow removing foregroundDeletion finalizer", func() {
			lwsGVK := leaderworkersetv1.SchemeGroupVersion.WithKind("LeaderWorkerSet")

			// Create the parent LWS (no finalizers, so it is deleted immediately).
			parentLWS := testingleaderworkerset.MakeLeaderWorkerSet("parent-lws", ns.Name).
				Queue("user-queue").
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, parentLWS)

			// Re-read to get the real UID assigned by the API server.
			gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentLWS), parentLWS)).To(gomega.Succeed())

			// Create the child LWS with an ownerReference to the parent and the
			// foregroundDeletion finalizer (as the GC would add during teardown).
			childLWS := testingleaderworkerset.MakeLeaderWorkerSet("child-lws", ns.Name).
				RolloutStrategy(leaderworkersetv1.RollingUpdateStrategyType).
				Obj()
			childLWS.Finalizers = []string{metav1.FinalizerDeleteDependents}
			childLWS.OwnerReferences = []metav1.OwnerReference{
				{
					APIVersion: lwsGVK.GroupVersion().String(),
					Kind:       lwsGVK.Kind,
					Name:       parentLWS.Name,
					UID:        parentLWS.UID,
					Controller: new(true),
				},
			}
			behavioral.MustCreate(ctx, k8sClient, childLWS)

			// Delete the parent LWS with background propagation: it has no
			// finalizers so it disappears from the API server immediately,
			// simulating the "background delete while foreground chain is active"
			// scenario described in the bug report.
			gomega.Expect(k8sClient.Delete(ctx, parentLWS, &client.DeleteOptions{
				PropagationPolicy: new(metav1.DeletePropagationBackground),
			})).To(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parentLWS), &leaderworkersetv1.LeaderWorkerSet{})).
					Should(gomega.MatchError(gomega.ContainSubstring("not found")))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// Delete the child LWS so it enters Terminating state.
			// The foregroundDeletion finalizer prevents it from being fully removed.
			gomega.Expect(k8sClient.Delete(ctx, childLWS)).To(gomega.Succeed())

			var terminatingChild leaderworkersetv1.LeaderWorkerSet
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(childLWS), &terminatingChild)).To(gomega.Succeed())
				g.Expect(terminatingChild.DeletionTimestamp).NotTo(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			// Simulate what the GC does: PATCH the child LWS to remove the
			// foregroundDeletion finalizer.  Without the fix this PATCH is denied
			// by the mutating webhook with "workload owner not found".
			patch := client.MergeFrom(terminatingChild.DeepCopy())
			terminatingChild.Finalizers = nil
			gomega.Expect(k8sClient.Patch(ctx, &terminatingChild, patch)).To(gomega.Succeed())
		})
	})
})
