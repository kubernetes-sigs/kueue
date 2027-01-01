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

package core

import (
	"slices"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/metrics/testutil"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("CustomMetricLabels", ginkgo.Label("controller:clusterqueue", "area:core"), func() {
	var (
		defaultFlavor *kueue.ResourceFlavor
		ns            *corev1.Namespace
	)

	startManager := func(controllersCfg *config.Configuration, opts ...managerSetupOption) {
		ginkgo.GinkgoHelper()
		ginkgo.DeferCleanup(func() { metrics.InitMetricVectors(nil) })
		fwk.StartManagerForSpec(ctx, cfg, managerAndControllerSetup(controllersCfg, opts...))
	}

	ginkgo.When("CustomMetricLabels and LocalQueueMetrics are enabled", func() {
		var (
			cq *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
				utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).Obj(),
			}
			startManager(controllersCfg)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should include custom label values from CQ and LQ labels in metrics", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-team").
				Label("team", "platform").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-team", ns.Name).
				Label("team", "platform").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("verifying CQ PendingWorkloads metric has custom_team=platform")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "platform")

			ginkgo.By("verifying LQ PendingWorkloads metric has custom_team=platform")
			behavioral.ExpectLQPendingWorkloadsMetric(lq, 1, 0, "platform")
		})

		ginkgo.It("should use empty string for missing labels", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-nolabel").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-nolabel", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-nolabel", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "")
		})

		ginkgo.It("should clean up stale series on label value change", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-change").
				Label("team", "alpha").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-change", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-change", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("verifying metric with custom_team=alpha")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "alpha")
			behavioral.ExpectClusterQueueStatusMetric(cq, metrics.CQStatusActive, "alpha")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueResourceNominalQuota, map[string]string{
					"cluster_queue":  cq.Name,
					"custom_team_cq": "alpha",
				})).To(gomega.HaveLen(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("updating CQ label to team=beta")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCQ kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), &updatedCQ)).To(gomega.Succeed())
				updatedCQ.Labels["team"] = "beta"
				g.Expect(k8sClient.Update(ctx, &updatedCQ)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("verifying metric with custom_team=beta appears")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{
					"cluster_queue":  cq.Name,
					"custom_team_cq": "beta",
				})).To(gomega.HaveLen(2))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueResourceNominalQuota, map[string]string{
					"cluster_queue":  cq.Name,
					"custom_team_cq": "beta",
				})).To(gomega.HaveLen(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectClusterQueueStatusMetric(cq, metrics.CQStatusActive, "beta")

			ginkgo.By("verifying old alpha series is cleaned")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{
					"cluster_queue":  cq.Name,
					"custom_team_cq": "alpha",
				})).To(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueResourceNominalQuota, map[string]string{
					"cluster_queue":  cq.Name,
					"custom_team_cq": "alpha",
				})).To(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueByStatus, map[string]string{
					"cluster_queue":  cq.Name,
					"custom_team_cq": "alpha",
				})).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("CustomMetricLabels with sourceLabelKey", func() {
		var (
			cq *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("cost_center").SourceLabelKey("billing/cost-center").SourceKind(config.SourceKindClusterQueue).Obj(),
			}
			startManager(controllersCfg)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-srclabel-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should read from sourceLabelKey", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-billing").
				Label("billing/cost-center", "cc-123").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-billing", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-billing", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "cc-123")
		})
	})

	ginkgo.When("CustomMetricLabels with sourceAnnotationKey", func() {
		var (
			cq *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("budget").SourceAnnotationKey("billing.co/budget").SourceKind(config.SourceKindClusterQueue).Obj(),
			}
			startManager(controllersCfg)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-srcannot-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should read from sourceAnnotationKey", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-annot").
				Annotation("billing.co/budget", "ABC").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-annot", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-annot", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ABC")
		})
	})

	ginkgo.When("CustomMetricLabels enabled but LocalQueueMetrics disabled", func() {
		var (
			cq *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.LocalQueueMetrics, false)
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
				utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).Obj(),
			}
			startManager(controllersCfg)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-nolq-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should not add custom labels to LQ metrics when LocalQueueMetrics is disabled", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-nolq").
				Label("team", "platform").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-nolq", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-nolq", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("verifying CQ metrics still have custom labels")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "platform")

			ginkgo.By("verifying LQ pending workloads metric is not collected")
			gomega.Consistently(func(g gomega.Gomega) {
				metric := metrics.LocalQueuePendingWorkloads.WithLabelValues(lq.Name, ns.Name, metrics.PendingStatusActive, roletracker.RoleStandalone, "platform")
				v, err := testutil.GetGaugeMetricValue(metric)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				g.Expect(v).To(gomega.Equal(float64(0)))
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.It("should report CQ PodsReadyActiveWorkloads with custom labels without emitting LQ series when LocalQueueMetrics is disabled", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-nolq-pods-ready").
				Label("team", "platform").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-nolq-pods-ready", ns.Name).
				Label("team", "lq-team").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-nolq-pods-ready", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			cqRef := kueue.ClusterQueueReference(cq.Name)
			admission := utiltestingapi.MakeAdmission(cqRef).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(defaultFlavor.Name), "1").
					Obj()).
				Obj()
			wlKey := client.ObjectKeyFromObject(wl)
			integration.SetQuotaReservation(ctx, k8sClient, wlKey, admission)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			integration.SetPodsReadyCondition(ctx, k8sClient, wlKey, metav1.ConditionTrue)

			ginkgo.By("verifying CQ PodsReadyActiveWorkloads metric has custom labels")
			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(cqRef, 1, "platform")

			ginkgo.By("verifying LQ PodsReadyActiveWorkloads metric is not emitted")
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePodsReadyActiveWorkloads, map[string]string{
					"name":      lq.Name,
					"namespace": ns.Name,
				})).To(gomega.BeEmpty())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("CustomMetricLabels disabled", func() {
		var (
			cq *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.CustomMetricLabels, false)
			fwk.StartManagerForSpec(ctx, cfg, managerAndControllerSetup(nil))
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-disabled-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should not include custom label dimensions in CQ metrics", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-disabled").
				Label("team", "platform").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-disabled", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-disabled", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("verifying CQ metrics work with standard labels (no custom dimensions)")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0)

			ginkgo.By("verifying no custom label names are configured")
			gomega.Expect((*metrics.CustomLabels)(nil).LabelNames(config.SourceKindClusterQueue)).To(gomega.BeEmpty())
		})
	})

	ginkgo.When("CustomMetricLabels enabled via Configuration", func() {
		var (
			cq *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
				utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).Obj(),
			}
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-config-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should include custom labels end-to-end from Configuration", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-config").
				Label("team", "infra").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-config", ns.Name).
				Label("team", "infra").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-config", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("verifying workload gets admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Admission).ToNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying CQ admitted metric includes custom_team=infra")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1, "infra")

			ginkgo.By("verifying LQ admitted metric includes custom_team=infra")
			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, "", 1, "infra")
		})
	})

	ginkgo.When("a queue custom label value changes with the scheduler running", ginkgo.Label("controller:localqueue"), func() {
		var (
			customLabels []config.ControllerMetricsCustomLabel
			cq           *kueue.ClusterQueue
			cqAlpha      map[string]string
			lqAlpha      map[string]string
		)

		// Runs after the BeforeEach of each case below, which sets customLabels.
		ginkgo.JustBeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = customLabels
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-retention-")

			cq = utiltestingapi.MakeClusterQueue("cq-retention").
				Label("team", "alpha").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-retention", ns.Name).
				Label("team", "alpha").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-retention", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			cqAlpha = map[string]string{"cluster_queue": cq.Name, "custom_team_cq": "alpha"}
			lqAlpha = map[string]string{"name": lq.Name, "namespace": lq.Namespace, "custom_team_lq": "alpha"}
			// The admission records each counter right before its wait time
			// histogram, so wait for both before changing the labels.
			ginkgo.By("verifying the CQ and LQ admission metrics and status gauges under custom_team=alpha")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.AdmittedWorkloadsTotal, cqAlpha)).To(gomega.HaveLen(1))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueAdmittedWorkloadsTotal, lqAlpha)).To(gomega.HaveLen(1))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.AdmissionWaitTime, cqAlpha)).To(gomega.HaveLen(1))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueAdmissionWaitTime, lqAlpha)).To(gomega.HaveLen(1))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueByStatus, cqAlpha)).NotTo(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueByStatus, lqAlpha)).NotTo(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("updating the CQ and LQ labels to team=beta")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCQ kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), &updatedCQ)).To(gomega.Succeed())
				updatedCQ.Labels["team"] = "beta"
				g.Expect(k8sClient.Update(ctx, &updatedCQ)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedLQ kueue.LocalQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), &updatedLQ)).To(gomega.Succeed())
				updatedLQ.Labels["team"] = "beta"
				g.Expect(k8sClient.Update(ctx, &updatedLQ)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

			// The status gauges under alpha are cleared in the same Update call,
			// after the counters are kept or removed, so once they are gone the
			// outcome is final.
			ginkgo.By("waiting for the CQ and LQ status gauges under custom_team=alpha to be cleared")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueByStatus, cqAlpha)).To(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueByStatus, lqAlpha)).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.When("every ClusterQueue label has trackedValues and a LocalQueue label does not", func() {
			ginkgo.BeforeEach(func() {
				customLabels = []config.ControllerMetricsCustomLabel{
					utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).TrackedValues("alpha", "beta").Obj(),
					utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).TrackedValues("alpha", "beta").Obj(),
					utiltestingapi.MakeCustomLabel("cost_lq").SourceLabelKey("cost").SourceKind(config.SourceKindLocalQueue).Obj(),
				}
			})

			ginkgo.It("should keep the ClusterQueue counters and remove the LocalQueue counters under the old label value", func() {
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.AdmittedWorkloadsTotal, cqAlpha)).To(gomega.HaveLen(1))
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.AdmissionWaitTime, cqAlpha)).To(gomega.HaveLen(1))
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueAdmittedWorkloadsTotal, lqAlpha)).To(gomega.BeEmpty())
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueAdmissionWaitTime, lqAlpha)).To(gomega.BeEmpty())
			})
		})

		ginkgo.When("every LocalQueue label has trackedValues and a ClusterQueue label does not", func() {
			ginkgo.BeforeEach(func() {
				customLabels = []config.ControllerMetricsCustomLabel{
					utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).TrackedValues("alpha", "beta").Obj(),
					utiltestingapi.MakeCustomLabel("cost_cq").SourceLabelKey("cost").SourceKind(config.SourceKindClusterQueue).Obj(),
					utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).TrackedValues("alpha", "beta").Obj(),
				}
			})

			ginkgo.It("should remove the ClusterQueue counters and keep the LocalQueue counters under the old label value", func() {
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.AdmittedWorkloadsTotal, cqAlpha)).To(gomega.BeEmpty())
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.AdmissionWaitTime, cqAlpha)).To(gomega.BeEmpty())
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueAdmittedWorkloadsTotal, lqAlpha)).To(gomega.HaveLen(1))
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueAdmissionWaitTime, lqAlpha)).To(gomega.HaveLen(1))
			})
		})

		ginkgo.When("no queue label has trackedValues", func() {
			ginkgo.BeforeEach(func() {
				customLabels = []config.ControllerMetricsCustomLabel{
					utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
					utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).Obj(),
				}
			})

			ginkgo.It("should remove the ClusterQueue and LocalQueue counters under the old label value", func() {
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.AdmittedWorkloadsTotal, cqAlpha)).To(gomega.BeEmpty())
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.AdmissionWaitTime, cqAlpha)).To(gomega.BeEmpty())
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueAdmittedWorkloadsTotal, lqAlpha)).To(gomega.BeEmpty())
				gomega.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueAdmissionWaitTime, lqAlpha)).To(gomega.BeEmpty())
			})
		})
	})

	ginkgo.When("a Cohort custom label value changes with the scheduler running", func() {
		var (
			customLabels []config.ControllerMetricsCustomLabel
			cq           *kueue.ClusterQueue
			cohort       *kueue.Cohort
			cohortOld    map[string]string
		)

		ginkgo.BeforeEach(func() {
		})

		// Runs after the BeforeEach of each case below, which sets customLabels.
		ginkgo.JustBeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = customLabels
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-cohort-retention-")

			cohort = utiltestingapi.MakeCohort("cohort-retention").
				Label("team", "data-eng").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cohort)

			cq = utiltestingapi.MakeClusterQueue("cq-cohort-retention").
				Cohort(kueue.CohortReference(cohort.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-cohort-retention", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-cohort-retention", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			cohortOld = map[string]string{"cohort": cohort.Name, "custom_team_cohort": "data-eng"}
			ginkgo.By("verifying the Cohort admitted counter under custom_team_cohort=data-eng")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedWorkloadsTotal, cohortOld)).To(gomega.HaveLen(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("updating the Cohort label to team=data-test")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCohort kueue.Cohort
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohort), &updatedCohort)).To(gomega.Succeed())
				updatedCohort.Labels["team"] = "data-test"
				g.Expect(k8sClient.Update(ctx, &updatedCohort)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("waiting for CohortInfo to move to custom_team_cohort=data-test")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortInfo, cohortOld)).To(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortInfo, map[string]string{
					"cohort":             cohort.Name,
					"custom_team_cohort": "data-test",
				})).NotTo(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.When("every Cohort label has trackedValues", func() {
			ginkgo.BeforeEach(func() {
				customLabels = []config.ControllerMetricsCustomLabel{
					utiltestingapi.MakeCustomLabel("team_cohort").SourceLabelKey("team").SourceKind(config.SourceKindCohort).TrackedValues("data-eng", "data-test").Obj(),
				}
			})

			ginkgo.It("should keep the Cohort counter under the old label value", func() {
				gomega.Consistently(func(g gomega.Gomega) {
					g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedWorkloadsTotal, cohortOld)).To(gomega.HaveLen(1))
				}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
			})
		})

		ginkgo.When("a Cohort label has no trackedValues", func() {
			ginkgo.BeforeEach(func() {
				customLabels = []config.ControllerMetricsCustomLabel{
					utiltestingapi.MakeCustomLabel("team_cohort").SourceLabelKey("team").SourceKind(config.SourceKindCohort).TrackedValues("data-eng", "data-test").Obj(),
					utiltestingapi.MakeCustomLabel("cost_cohort").SourceLabelKey("cost").SourceKind(config.SourceKindCohort).Obj(),
				}
			})

			ginkgo.It("should remove the Cohort counter under the old label value", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedWorkloadsTotal, cohortOld)).To(gomega.BeEmpty())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})

		ginkgo.When("no Cohort label has trackedValues", func() {
			ginkgo.BeforeEach(func() {
				customLabels = []config.ControllerMetricsCustomLabel{
					utiltestingapi.MakeCustomLabel("team_cohort").SourceLabelKey("team").SourceKind(config.SourceKindCohort).Obj(),
				}
			})

			ginkgo.It("should remove the Cohort counter under the old label value", func() {
				gomega.Eventually(func(g gomega.Gomega) {
					g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedWorkloadsTotal, cohortOld)).To(gomega.BeEmpty())
				}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			})
		})
	})

	ginkgo.When("CustomMetricLabels and LocalQueueMetrics enabled with scheduler for LQ metrics", func() {
		var (
			cq *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
				utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).Obj(),
			}
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-lq-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should include custom labels in LQ admitted and evicted metrics", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-lq-metrics").
				Label("team", "platform").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-lq-metrics", ns.Name).
				Label("team", "platform").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			ginkgo.By("creating a workload that gets admitted")
			wl := utiltestingapi.MakeWorkload("wl-lq-admitted", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Priority(0).
				Request(corev1.ResourceCPU, "2").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)

			ginkgo.By("verifying LQ AdmittedWorkloadsTotal includes custom labels")
			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, "", 1, "platform")

			ginkgo.By("verifying LQ PendingWorkloads includes custom labels")
			behavioral.ExpectLQPendingWorkloadsMetric(lq, 0, 0, "platform")

			ginkgo.By("creating a high-priority workload to preempt the first one")
			highWl := utiltestingapi.MakeWorkload("wl-lq-high", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Priority(100).
				Request(corev1.ResourceCPU, "5").Obj()
			behavioral.MustCreate(ctx, k8sClient, highWl)

			ginkgo.By("finishing eviction for the low-priority workload")
			behavioral.FinishEvictionForWorkloads(ctx, k8sClient, wl)

			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, highWl)

			ginkgo.By("verifying LQ EvictedWorkloadsTotal includes custom labels")
			behavioral.ExpectLQEvictedWorkloadsTotalMetric(lq, "Preempted", "", "", 1, "platform")
		})

		ginkgo.It("should resync LQ gauge metrics on label value change", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-lq-change").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-change", ns.Name).
				Label("team", "alpha").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-lq-change", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "alpha")

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "alpha",
				})).To(gomega.HaveLen(2))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueByStatus, map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "alpha",
				})).To(gomega.HaveLen(len(metrics.ConditionStatusValues)))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueResourceReservations, map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "alpha",
				})).To(gomega.HaveLen(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedLq kueue.LocalQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), &updatedLq)).To(gomega.Succeed())
				updatedLq.Labels["team"] = "beta"
				g.Expect(k8sClient.Update(ctx, &updatedLq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "beta")

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "beta",
				})).To(gomega.HaveLen(2))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueByStatus, map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "beta",
				})).To(gomega.HaveLen(len(metrics.ConditionStatusValues)))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueResourceReservations, map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "beta",
				})).To(gomega.HaveLen(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "alpha",
				})).To(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueByStatus, map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "alpha",
				})).To(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueResourceReservations, map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "alpha",
				})).To(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueAdmittedActiveWorkloads, map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "alpha",
				})).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should resync LQ active workloads metrics when label changes and queue is stopped in the same update", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-lq-stop").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-stop", ns.Name).
				Label("team", "alpha").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-lq-stop", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToHaveQuotaReservation(ctx, k8sClient, cq.Name, wl)
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "alpha")
			behavioral.ExpectLQReservingActiveWorkloadsMetric(lq, 1, "alpha")

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedLq kueue.LocalQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), &updatedLq)).To(gomega.Succeed())
				updatedLq.Labels["team"] = "beta"
				updatedLq.Spec.StopPolicy = new(kueue.Hold)
				g.Expect(k8sClient.Update(ctx, &updatedLq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "beta")
			behavioral.ExpectLQReservingActiveWorkloadsMetric(lq, 1, "beta")

			gomega.Eventually(func(g gomega.Gomega) {
				alphaLabels := map[string]string{
					"name":           lq.Name,
					"namespace":      lq.Namespace,
					"custom_team_lq": "alpha",
				}
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueAdmittedActiveWorkloads, alphaLabels)).To(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueReservingActiveWorkloads, alphaLabels)).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			integration.FinishWorkloads(ctx, k8sClient, wl)
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 0, "beta")
			behavioral.ExpectLQReservingActiveWorkloadsMetric(lq, 0, "beta")
		})
	})

	ginkgo.When("CustomMetricLabels enabled with scheduler for preemption", func() {
		var (
			victimCQ    *kueue.ClusterQueue
			preemptorCQ *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceKind(config.SourceKindClusterQueue).Obj(),
			}
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-preempt-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, preemptorCQ, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, victimCQ, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should include custom labels in PreemptedWorkloadsTotal", func() {
			victimCQ = utiltestingapi.MakeClusterQueue("cq-victim").
				Label("team", "victim-team").
				Cohort("preempt-cohort").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, victimCQ)

			preemptorCQ = utiltestingapi.MakeClusterQueue("cq-preemptor").
				Label("team", "preemptor-team").
				Cohort("preempt-cohort").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, preemptorCQ)

			victimLQ := utiltestingapi.MakeLocalQueue("lq-victim", ns.Name).
				ClusterQueue(victimCQ.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, victimLQ)

			preemptorLQ := utiltestingapi.MakeLocalQueue("lq-preemptor", ns.Name).
				ClusterQueue(preemptorCQ.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, preemptorLQ)

			ginkgo.By("creating a low-priority workload that fills the victim CQ and borrows")
			lowWl := utiltestingapi.MakeWorkload("low-wl", ns.Name).
				Queue(kueue.LocalQueueName(victimLQ.Name)).
				Priority(0).
				Request(corev1.ResourceCPU, "10").Obj()
			behavioral.MustCreate(ctx, k8sClient, lowWl)

			gomega.Eventually(func(g gomega.Gomega) {
				var wl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lowWl), &wl)).To(gomega.Succeed())
				g.Expect(wl.Status.Admission).ToNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("creating a high-priority workload in the preemptor CQ to trigger preemption")
			highWl := utiltestingapi.MakeWorkload("high-wl", ns.Name).
				Queue(kueue.LocalQueueName(preemptorLQ.Name)).
				Priority(100).
				Request(corev1.ResourceCPU, "5").Obj()
			behavioral.MustCreate(ctx, k8sClient, highWl)

			ginkgo.By("verifying PreemptedWorkloadsTotal includes custom label for the preempting CQ")
			gomega.Eventually(func(g gomega.Gomega) {
				lvs := []string{"cq-preemptor", kueue.InCohortReclamationReason, roletracker.RoleStandalone, "preemptor-team"}
				metric := metrics.PreemptedWorkloadsTotal.WithLabelValues(lvs...)
				v, err := testutil.GetCounterMetricValue(metric)
				g.Expect(err).ToNot(gomega.HaveOccurred())
				g.Expect(int(v)).To(gomega.Equal(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("CustomMetricLabels enabled with fair sharing for Cohort metrics", func() {
		var (
			cq     *kueue.ClusterQueue
			cohort *kueue.Cohort
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.FairSharing = &config.FairSharing{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
				utiltestingapi.MakeCustomLabel("team_cohort").SourceLabelKey("team").SourceKind(config.SourceKindCohort).Obj(),
			}
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-cohort-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should include custom labels in CohortWeightedShare", func() {
			cohort = utiltestingapi.MakeCohort("cohort-labeled").
				Label("team", "data-eng").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cohort)

			cq = utiltestingapi.MakeClusterQueue("cq-cohort").
				Label("team", "data-eng").
				Cohort("cohort-labeled").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-cohort", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-cohort", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Admission).ToNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying CohortInfo includes custom_team=data-eng")
			behavioral.ExpectCohortInfoMetric(cohort.Name, "", cohort.Name, 1, "data-eng")

			ginkgo.By("verifying CohortSubtreeQuota includes custom_team=data-eng")
			behavioral.ExpectCohortSubtreeQuotaGaugeMetric(cohort.Name, defaultFlavor.Name, corev1.ResourceCPU.String(), 5, "data-eng")

			ginkgo.By("verifying CohortSubtreeResourceReservations includes custom_team=data-eng")
			behavioral.ExpectCohortSubtreeResourceReservationsGaugeMetric(cohort.Name, defaultFlavor.Name, corev1.ResourceCPU.String(), 1, "data-eng")

			ginkgo.By("verifying CohortWeightedShare includes custom_team=data-eng")
			gomega.Eventually(func(g gomega.Gomega) {
				lvs := []string{"cohort-labeled", roletracker.RoleStandalone, "data-eng"}
				metric := metrics.CohortWeightedShare.WithLabelValues(lvs...)
				_, err := testutil.GetGaugeMetricValue(metric)
				g.Expect(err).ToNot(gomega.HaveOccurred())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should resync cohort gauge metrics on label value change", func() {
			cohort = utiltestingapi.MakeCohort("cohort-labeled").
				Label("team", "data-eng").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cohort)

			cq = utiltestingapi.MakeClusterQueue("cq-cohort-change").
				Cohort("cohort-labeled").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-cohort-change", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-cohort-change", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Admission).ToNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeQuota, map[string]string{
					"cohort":             cohort.Name,
					"custom_team_cohort": "data-eng",
				})).To(gomega.HaveLen(1))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeResourceReservations, map[string]string{
					"cohort":             cohort.Name,
					"custom_team_cohort": "data-eng",
				})).To(gomega.HaveLen(1))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{
					"cohort":             cohort.Name,
					"custom_team_cohort": "data-eng",
				})).To(gomega.HaveLen(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCohort kueue.Cohort
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cohort), &updatedCohort)).To(gomega.Succeed())
				updatedCohort.Labels["team"] = "data-test"
				g.Expect(k8sClient.Update(ctx, &updatedCohort)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeQuota, map[string]string{
					"cohort":             cohort.Name,
					"custom_team_cohort": "data-test",
				})).To(gomega.HaveLen(1))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeResourceReservations, map[string]string{
					"cohort":             cohort.Name,
					"custom_team_cohort": "data-test",
				})).To(gomega.HaveLen(1))
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{
					"cohort":             cohort.Name,
					"custom_team_cohort": "data-test",
				})).To(gomega.HaveLen(1))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeQuota, map[string]string{
					"cohort":             cohort.Name,
					"custom_team_cohort": "data-eng",
				})).To(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeResourceReservations, map[string]string{
					"cohort":             cohort.Name,
					"custom_team_cohort": "data-eng",
				})).To(gomega.BeEmpty())
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{
					"cohort":             cohort.Name,
					"custom_team_cohort": "data-eng",
				})).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("CustomMetricLabels enabled for the cohort admitted-active gauge", func() {
		var (
			cqs    []*kueue.ClusterQueue
			cohort *kueue.Cohort
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
			}
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-cohort-admitted-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			for _, cq := range cqs {
				behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			}
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should count only matching ClusterQueues on each custom-label series", func() {
			cohort = utiltestingapi.MakeCohort("cohort-admitted").Obj()
			behavioral.MustCreate(ctx, k8sClient, cohort)

			cqAlpha := utiltestingapi.MakeClusterQueue("cq-admitted-alpha").
				Label("team", "alpha").
				Cohort("cohort-admitted").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			cqBeta := utiltestingapi.MakeClusterQueue("cq-admitted-beta").
				Label("team", "beta").
				Cohort("cohort-admitted").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			cqs = []*kueue.ClusterQueue{cqAlpha, cqBeta}
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cqAlpha, cqBeta)

			lqAlpha := utiltestingapi.MakeLocalQueue("lq-admitted-alpha", ns.Name).
				ClusterQueue(cqAlpha.Name).Obj()
			lqBeta := utiltestingapi.MakeLocalQueue("lq-admitted-beta", ns.Name).
				ClusterQueue(cqBeta.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lqAlpha, lqBeta)

			wlAlpha := utiltestingapi.MakeWorkload("wl-admitted-alpha", ns.Name).
				Queue(kueue.LocalQueueName(lqAlpha.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			wlBeta := utiltestingapi.MakeWorkload("wl-admitted-beta", ns.Name).
				Queue(kueue.LocalQueueName(lqBeta.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlAlpha)
			behavioral.MustCreate(ctx, k8sClient, wlBeta)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wlAlpha, wlBeta)

			ginkgo.By("verifying the cohort gauge carries custom labels and counts only matching ClusterQueues")
			gomega.Eventually(func(g gomega.Gomega) {
				alpha := testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedActiveWorkloads, map[string]string{
					"cohort":      cohort.Name,
					"custom_team": "alpha",
				})
				g.Expect(alpha).To(gomega.HaveLen(1))
				g.Expect(alpha[0].Value).To(gomega.Equal(1.0))
				beta := testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedActiveWorkloads, map[string]string{
					"cohort":      cohort.Name,
					"custom_team": "beta",
				})
				g.Expect(beta).To(gomega.HaveLen(1))
				g.Expect(beta[0].Value).To(gomega.Equal(1.0))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should move the cohort admitted-active series when a ClusterQueue is relabeled", func() {
			cohort = utiltestingapi.MakeCohort("cohort-admitted-relabel").Obj()
			behavioral.MustCreate(ctx, k8sClient, cohort)

			cq := utiltestingapi.MakeClusterQueue("cq-admitted-relabel").
				Label("team", "alpha").
				Cohort("cohort-admitted-relabel").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			cqs = []*kueue.ClusterQueue{cq}
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-admitted-relabel", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-admitted-relabel", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			ginkgo.By("verifying the cohort gauge is on the original ClusterQueue label")
			gomega.Eventually(func(g gomega.Gomega) {
				alpha := testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedActiveWorkloads, map[string]string{
					"cohort":      cohort.Name,
					"custom_team": "alpha",
				})
				g.Expect(alpha).To(gomega.HaveLen(1))
				g.Expect(alpha[0].Value).To(gomega.Equal(1.0))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("relabeling the ClusterQueue without changing its Cohort")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCQ kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), &updatedCQ)).To(gomega.Succeed())
				updatedCQ.Labels["team"] = "beta"
				g.Expect(k8sClient.Update(ctx, &updatedCQ)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.ShortInterval).Should(gomega.Succeed())

			ginkgo.By("verifying the old series is gone and the new series carries the admitted count")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedActiveWorkloads, map[string]string{
					"cohort":      cohort.Name,
					"custom_team": "alpha",
				})).To(gomega.BeEmpty())
				beta := testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedActiveWorkloads, map[string]string{
					"cohort":      cohort.Name,
					"custom_team": "beta",
				})
				g.Expect(beta).To(gomega.HaveLen(1))
				g.Expect(beta[0].Value).To(gomega.Equal(1.0))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("CustomMetricLabels enabled with ClusterQueue and Workload labels for the cohort admitted-active gauge", func() {
		var (
			cq           *kueue.ClusterQueue
			lq           *kueue.LocalQueue
			parentCohort *kueue.Cohort
			childCohort  *kueue.Cohort
			baseWl       *utiltestingapi.WorkloadWrapper
		)

		// expectSeries checks the series exists, so a zero value is not mistaken for a missing series.
		expectSeries := func(cohort *kueue.Cohort, kind, anno string, value float64) {
			ginkgo.GinkgoHelper()
			gomega.Eventually(func(g gomega.Gomega) {
				series := testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedActiveWorkloads, map[string]string{
					"cohort":         cohort.Name,
					"custom_team":    "alpha",
					"custom_wl_kind": kind,
					"custom_wl_anno": anno,
				})
				g.Expect(series).To(gomega.HaveLen(1))
				g.Expect(series[0].Value).To(gomega.Equal(value))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		}

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
				utiltestingapi.MakeCustomLabel("wl_kind").SourceLabelKey("workload-kind").SourceKind(config.SourceKindWorkload).TrackedValues("kind1", "kind2").Obj(),
				utiltestingapi.MakeCustomLabel("wl_anno").SourceAnnotationKey("workload-anno").SourceKind(config.SourceKindWorkload).TrackedValues("anno1", "anno2").Obj(),
			}
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-cohort-admitted-wl-")

			parentCohort = utiltestingapi.MakeCohort("cohort-admitted-wl-parent").Obj()
			behavioral.MustCreate(ctx, k8sClient, parentCohort)
			childCohort = utiltestingapi.MakeCohort("cohort-admitted-wl-child").
				Parent(kueue.CohortReference(parentCohort.Name)).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, childCohort)

			cq = utiltestingapi.MakeClusterQueue("cq-admitted-wl").
				Label("team", "alpha").
				Cohort(kueue.CohortReference(childCohort.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq = utiltestingapi.MakeLocalQueue("lq-admitted-wl", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			baseWl = utiltestingapi.MakeWorkload("", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, childCohort, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, parentCohort, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should count admitted workloads by ClusterQueue and Workload labels on both Cohorts", func() {
			wl1 := baseWl.Clone().Name("wl1").Label("workload-kind", "kind1").Annotation("workload-anno", "anno1").Obj()
			wl2 := baseWl.Clone().Name("wl2").Label("workload-kind", "kind1").Annotation("workload-anno", "anno1").Obj()
			wl3 := baseWl.Clone().Name("wl3").Label("workload-kind", "kind3").Annotation("workload-anno", "anno2").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.MustCreate(ctx, k8sClient, wl3)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2, wl3)

			ginkgo.By("verifying the child and parent Cohorts break the count down by Workload labels")
			for _, cohort := range []*kueue.Cohort{childCohort, parentCohort} {
				behavioral.ExpectCohortSubtreeAdmittedActiveWorkloadsGaugeMetric(kueue.CohortReference(cohort.Name), 2, "alpha", "kind1", "anno1")
				behavioral.ExpectCohortSubtreeAdmittedActiveWorkloadsGaugeMetric(kueue.CohortReference(cohort.Name), 1, "alpha", config.UntrackedCustomLabelValue, "anno2")
			}
		})

		ginkgo.It("should move a workload to its new series when its labels change", func() {
			wl := baseWl.Clone().Name("wl").Label("workload-kind", "kind1").Annotation("workload-anno", "anno1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			for _, cohort := range []*kueue.Cohort{childCohort, parentCohort} {
				expectSeries(cohort, "kind1", "anno1", 1)
			}

			ginkgo.By("changing the workload custom label value")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				updatedWl.Labels["workload-kind"] = "kind2"
				g.Expect(k8sClient.Update(ctx, &updatedWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying the count moves to the new series and the old series stays at 0")
			for _, cohort := range []*kueue.Cohort{childCohort, parentCohort} {
				expectSeries(cohort, "kind2", "anno1", 1)
				expectSeries(cohort, "kind1", "anno1", 0)
			}
		})

		ginkgo.It("should decrement the series when a workload finishes or is deleted", func() {
			wl1 := baseWl.Clone().Name("wl1").Label("workload-kind", "kind1").Annotation("workload-anno", "anno1").Obj()
			wl2 := baseWl.Clone().Name("wl2").Label("workload-kind", "kind1").Annotation("workload-anno", "anno1").Obj()
			wl3 := baseWl.Clone().Name("wl3").Label("workload-kind", "kind2").Annotation("workload-anno", "anno2").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.MustCreate(ctx, k8sClient, wl3)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2, wl3)
			for _, cohort := range []*kueue.Cohort{childCohort, parentCohort} {
				expectSeries(cohort, "kind1", "anno1", 2)
				expectSeries(cohort, "kind2", "anno2", 1)
			}

			ginkgo.By("finishing a workload")
			integration.FinishWorkloads(ctx, k8sClient, wl1)
			for _, cohort := range []*kueue.Cohort{childCohort, parentCohort} {
				expectSeries(cohort, "kind1", "anno1", 1)
			}

			ginkgo.By("deleting a workload")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl3, true)
			for _, cohort := range []*kueue.Cohort{childCohort, parentCohort} {
				expectSeries(cohort, "kind2", "anno2", 0)
				expectSeries(cohort, "kind1", "anno1", 1)
			}
		})

		ginkgo.It("should leave no series for the Cohorts once everything is deleted", func() {
			wl := baseWl.Clone().Name("wl").Label("workload-kind", "kind1").Annotation("workload-anno", "anno1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)
			for _, cohort := range []*kueue.Cohort{childCohort, parentCohort} {
				expectSeries(cohort, "kind1", "anno1", 1)
			}

			ginkgo.By("deleting the workload, the LocalQueue, the ClusterQueue and the Cohorts")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, childCohort, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, parentCohort, true)

			ginkgo.By("verifying no series is left for either Cohort")
			gomega.Eventually(func(g gomega.Gomega) {
				for _, cohort := range []*kueue.Cohort{childCohort, parentCohort} {
					g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedActiveWorkloads, map[string]string{
						"cohort": cohort.Name,
					})).To(gomega.BeEmpty())
				}
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("CustomMetricLabels is enabled with cohort and workload custom labels", func() {
		var (
			cq           *kueue.ClusterQueue
			parentCohort *kueue.Cohort
			childCohort  *kueue.Cohort
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team_cohort").SourceLabelKey("team").SourceKind(config.SourceKindCohort).Obj(),
				utiltestingapi.MakeCustomLabel("wl_kind").SourceLabelKey("workload-kind").SourceKind(config.SourceKindWorkload).TrackedValues("kind1", "kind2").Obj(),
				utiltestingapi.MakeCustomLabel("wl_anno").SourceAnnotationKey("workload-anno").SourceKind(config.SourceKindWorkload).TrackedValues("anno1", "anno2").Obj(),
			}
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-cohort-wl-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, childCohort, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, parentCohort, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("CohortSubtreeAdmittedWorkloadsTotal should track workloads by custom Cohort and WL labels in every ancestor", func() {
			parentCohort = utiltestingapi.MakeCohort("parent-cohort").
				Label("team", "org").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, parentCohort)

			childCohort = utiltestingapi.MakeCohort("child-cohort").
				Parent(kueue.CohortReference(parentCohort.Name)).
				Label("team", "ml-team").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, childCohort)

			cq = utiltestingapi.MakeClusterQueue("cq-cohort-wl").
				Cohort(kueue.CohortReference(childCohort.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-cohort-wl", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			wl2 := utiltestingapi.MakeWorkload("wl2", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			wl3 := utiltestingapi.MakeWorkload("wl3", ns.Name).
				Label("workload-kind", "kind3").
				Annotation("workload-anno", "anno2").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.MustCreate(ctx, k8sClient, wl3)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2, wl3)

			ginkgo.By("verifying the child Cohort counter is broken down by workload custom labels")
			behavioral.ExpectCohortSubtreeAdmittedWorkloadsTotalMetric(kueue.CohortReference(childCohort.Name), "", 2, "ml-team", "kind1", "anno1")
			behavioral.ExpectCohortSubtreeAdmittedWorkloadsTotalMetric(kueue.CohortReference(childCohort.Name), "", 1, "ml-team", config.UntrackedCustomLabelValue, "anno2")

			ginkgo.By("verifying the parent Cohort counter is broken down by workload custom labels")
			behavioral.ExpectCohortSubtreeAdmittedWorkloadsTotalMetric(kueue.CohortReference(parentCohort.Name), "", 2, "org", "kind1", "anno1")
			behavioral.ExpectCohortSubtreeAdmittedWorkloadsTotalMetric(kueue.CohortReference(parentCohort.Name), "", 1, "org", config.UntrackedCustomLabelValue, "anno2")

			ginkgo.By("finishing the workloads")
			integration.FinishWorkloads(ctx, k8sClient, wl1, wl3)

			ginkgo.By("verifying the counters are not decremented")
			behavioral.ExpectCohortSubtreeAdmittedWorkloadsTotalMetric(kueue.CohortReference(childCohort.Name), "", 2, "ml-team", "kind1", "anno1")
			behavioral.ExpectCohortSubtreeAdmittedWorkloadsTotalMetric(kueue.CohortReference(childCohort.Name), "", 1, "ml-team", config.UntrackedCustomLabelValue, "anno2")
			behavioral.ExpectCohortSubtreeAdmittedWorkloadsTotalMetric(kueue.CohortReference(parentCohort.Name), "", 2, "org", "kind1", "anno1")
			behavioral.ExpectCohortSubtreeAdmittedWorkloadsTotalMetric(kueue.CohortReference(parentCohort.Name), "", 1, "org", config.UntrackedCustomLabelValue, "anno2")
		})
	})

	ginkgo.When("Empty customLabels (backward compatibility)", func() {
		var (
			cq *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			// No custom labels configured — metrics should work as before
			fwk.StartManagerForSpec(ctx, cfg, managerAndControllerSetup(nil))
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-empty-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should produce metrics without extra label dimensions", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-compat").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-compat", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-compat", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("verifying metrics work with standard label set (no custom dimensions)")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0)
		})
	})

	ginkgo.When("CustomMetricLabels is enabled with workload custom labels", func() {
		var (
			cq *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
				utiltestingapi.MakeCustomLabel("wl_kind").SourceLabelKey("workload-kind").SourceKind(config.SourceKindWorkload).TrackedValues("kind1", "kind2").Obj(),
				utiltestingapi.MakeCustomLabel("wl_anno").SourceAnnotationKey("workload-anno").SourceKind(config.SourceKindWorkload).TrackedValues("anno1", "anno2").Obj(),
				utiltestingapi.MakeCustomLabel("lq_label").SourceLabelKey("lq-label").SourceKind(config.SourceKindLocalQueue).Obj(),
			}
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-wl-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("AdmittedActiveWorkloads metrics should track workloads by custom CQ and WL labels", func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).
				ClusterQueue(cq.Name).Obj()
			lq.Labels = map[string]string{"lq-label": "lq-val"}
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			wl2 := utiltestingapi.MakeWorkload("wl2", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)

			wl3 := utiltestingapi.MakeWorkload("wl3", ns.Name).
				Label("workload-kind", "kind2").
				Annotation("workload-anno", "anno2").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)

			ginkgo.By("verifying all workloads get admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl1 kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &updatedWl1)).To(gomega.Succeed())
				g.Expect(updatedWl1.Status.Admission).ToNot(gomega.BeNil())

				var updatedWl2 kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &updatedWl2)).To(gomega.Succeed())
				g.Expect(updatedWl2.Status.Admission).ToNot(gomega.BeNil())

				var updatedWl3 kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl3), &updatedWl3)).To(gomega.Succeed())
				g.Expect(updatedWl3.Status.Admission).ToNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying CQ admitted active workloads metric includes custom_team_cq=ml-team and custom_wl_kind values")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 2, "ml-team", "kind1", "anno1")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 1, "ml-team", "kind2", "anno2")

			ginkgo.By("verifying LQ admitted workloads metrics includes custom_wl_kind, custom_wl_anno, and lq_label values")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 2, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "lq-val", "kind2", "anno2")
			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, "", 2, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, "", 1, "lq-val", "kind2", "anno2")
			behavioral.ExpectLQAdmissionWaitTimeMetric(lq, "", 2, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQAdmissionWaitTimeMetric(lq, "", 1, "lq-val", "kind2", "anno2")

			ginkgo.By("marking two workloads as finished")
			integration.FinishWorkloads(ctx, k8sClient, wl1, wl3)

			ginkgo.By("verifying CQ admitted active workloads metric is updated")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 1, "ml-team", "kind1", "anno1")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 0, "ml-team", "kind2", "anno2")

			ginkgo.By("verifying LQ admitted workloads metrics are updated")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 0, "lq-val", "kind2", "anno2")
			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, "", 2, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, "", 1, "lq-val", "kind2", "anno2")
		})

		ginkgo.It("admitted_workloads_total counter should carry CQ and Workload custom label dimensions", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-counter").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-counter", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl1 := utiltestingapi.MakeWorkload("wl-counter-1", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			wl2 := utiltestingapi.MakeWorkload("wl-counter-2", ns.Name).
				Label("workload-kind", "kind2").
				Annotation("workload-anno", "anno2").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)

			wl3 := utiltestingapi.MakeWorkload("wl-counter-3", ns.Name).
				Label("workload-kind", "unrecognised").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)

			ginkgo.By("verifying all workloads get admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var w kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &w)).To(gomega.Succeed())
				g.Expect(w.Status.Admission).ToNot(gomega.BeNil())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl2), &w)).To(gomega.Succeed())
				g.Expect(w.Status.Admission).ToNot(gomega.BeNil())
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl3), &w)).To(gomega.Succeed())
				g.Expect(w.Status.Admission).ToNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying admitted_workloads_total counter has CQ+WL label breakdown")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1, "ml-team", "kind1", "anno1")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1, "ml-team", "kind2", "anno2")
			behavioral.ExpectAdmittedWorkloadsTotalMetric(cq, "", 1, "ml-team",
				config.UntrackedCustomLabelValue, "anno1")
		})

		ginkgo.It("should update AdmittedActiveWorkloads metric when workload labels match and we change CQ labels", func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).
				ClusterQueue(cq.Name).Obj()
			lq.Labels = map[string]string{"lq-label": "lq-val"}
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("verifying workload gets admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Admission).ToNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying CQ admitted active workloads metric includes custom_team_cq=ml-team and custom_wl_kind=kind1")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 1, "ml-team", "kind1", "anno1")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "lq-val", "kind1", "anno1")

			ginkgo.By("updating CQ team label")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), &updatedCq)).To(gomega.Succeed())
				updatedCq.Labels["team"] = "data-team"
				g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying CQ admitted active workloads metric updates to data-team")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 1, "data-team", "kind1", "anno1")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 0, "ml-team", "kind1", "anno1")

			// Finish the workload only after the resync, so a resync that
			// counted it twice for the LQ shows up as a gauge stuck at 1.
			ginkgo.By("marking the workload as finished")
			integration.FinishWorkloads(ctx, k8sClient, wl)

			ginkgo.By("verifying admitted active workloads metrics drop to zero")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 0, "data-team", "kind1", "anno1")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 0, "lq-val", "kind1", "anno1")
		})

		ginkgo.It("should update AdmittedActiveWorkloads metric when we update the labels on the workload", func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).
				ClusterQueue(cq.Name).Obj()
			lq.Labels = map[string]string{"lq-label": "lq-val"}
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("verifying workload gets admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Admission).ToNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying CQ admitted active workloads metric includes custom_team_cq=ml-team and custom_wl_kind=kind1")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 1, "ml-team", "kind1", "anno1")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 0, "ml-team", "kind2", "anno1")

			ginkgo.By("verifying LQ admitted workloads metrics includes custom_wl_kind=kind1")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 0, "lq-val", "kind2", "anno1")
			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, "", 1, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQAdmissionWaitTimeMetric(lq, "", 1, "lq-val", "kind1", "anno1")

			ginkgo.By("updating workload custom label value")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				updatedWl.Labels["workload-kind"] = "kind2"
				g.Expect(k8sClient.Update(ctx, &updatedWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying CQ admitted active workloads metric updates to kind2")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 1, "ml-team", "kind2", "anno1")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 0, "ml-team", "kind1", "anno1")

			ginkgo.By("verifying LQ admitted workloads metrics updates to kind2")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "lq-val", "kind2", "anno1")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 0, "lq-val", "kind1", "anno1")
		})

		ginkgo.It("should update/decrement AdmittedActiveWorkloads metric when workload is deleted", func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).
				ClusterQueue(cq.Name).Obj()
			lq.Labels = map[string]string{"lq-label": "lq-val"}
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)

			ginkgo.By("verifying workload gets admitted")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl), &updatedWl)).To(gomega.Succeed())
				g.Expect(updatedWl.Status.Admission).ToNot(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying CQ admitted active workloads metric includes custom_team_cq=ml-team and custom_wl_kind=kind1")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 1, "ml-team", "kind1", "anno1")

			ginkgo.By("verifying LQ admitted workloads metrics includes custom_wl_kind=kind1")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, "", 1, "lq-val", "kind1", "anno1")

			ginkgo.By("deleting workload")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)

			ginkgo.By("verifying CQ admitted active workloads metric is updated/decremented")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 0, "ml-team", "kind1", "anno1")

			ginkgo.By("verifying LQ admitted workloads metrics are updated/decremented")
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 0, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQAdmittedWorkloadsTotalMetric(lq, "", 1, "lq-val", "kind1", "anno1")
		})

		ginkgo.It("PodsReadyActiveWorkloads metrics should track workloads by custom CQ, LQ, and WL labels across PodsReady transitions, relabels, and finish", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-pods-ready").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-pods-ready", ns.Name).
				Label("lq-label", "lq-val").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl1 := utiltestingapi.MakeWorkload("wl1-pr", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			wl2 := utiltestingapi.MakeWorkload("wl2-pr", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)

			wl3 := utiltestingapi.MakeWorkload("wl3-pr", ns.Name).
				Label("workload-kind", "kind2").
				Annotation("workload-anno", "anno2").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)

			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2, wl3)

			ginkgo.By("marking all three admitted workloads as PodsReady=True")
			integration.SetPodsReadyCondition(ctx, k8sClient, client.ObjectKeyFromObject(wl1), metav1.ConditionTrue)
			integration.SetPodsReadyCondition(ctx, k8sClient, client.ObjectKeyFromObject(wl2), metav1.ConditionTrue)
			integration.SetPodsReadyCondition(ctx, k8sClient, client.ObjectKeyFromObject(wl3), metav1.ConditionTrue)

			cqRef := kueue.ClusterQueueReference(cq.Name)
			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(cqRef, 2, "ml-team", "kind1", "anno1")
			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(cqRef, 1, "ml-team", "kind2", "anno2")
			behavioral.ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq, 2, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq, 1, "lq-val", "kind2", "anno2")

			ginkgo.By("relabeling wl3 to an untracked workload-kind while PodsReady=True")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl3 kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl3), &updatedWl3)).To(gomega.Succeed())
				updatedWl3.Labels["workload-kind"] = "untracked-kind"
				g.Expect(k8sClient.Update(ctx, &updatedWl3)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(cqRef, 0, "ml-team", "kind2", "anno2")
			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(cqRef, 1, "ml-team", config.UntrackedCustomLabelValue, "anno2")
			behavioral.ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq, 0, "lq-val", "kind2", "anno2")
			behavioral.ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq, 1, "lq-val", config.UntrackedCustomLabelValue, "anno2")

			ginkgo.By("relabeling both ClusterQueue and LocalQueue and verifying resync cleans old series")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), &updatedCq)).To(gomega.Succeed())
				updatedCq.Labels["team"] = "data-team"
				g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				var updatedLq kueue.LocalQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lq), &updatedLq)).To(gomega.Succeed())
				updatedLq.Labels["lq-label"] = "lq-val-2"
				g.Expect(k8sClient.Update(ctx, &updatedLq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(cqRef, 2, "data-team", "kind1", "anno1")
			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(cqRef, 1, "data-team", config.UntrackedCustomLabelValue, "anno2")
			expectNoRemainingSeries(map[string]prometheus.Collector{
				"kueue_pods_ready_active_workloads": metrics.PodsReadyActiveWorkloads,
			}, map[string]string{
				"cluster_queue":  cq.Name,
				"custom_team_cq": "ml-team",
			})

			behavioral.ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq, 2, "lq-val-2", "kind1", "anno1")
			behavioral.ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq, 1, "lq-val-2", config.UntrackedCustomLabelValue, "anno2")
			expectNoRemainingSeries(map[string]prometheus.Collector{
				"kueue_local_queue_pods_ready_active_workloads": metrics.LocalQueuePodsReadyActiveWorkloads,
			}, map[string]string{
				"name":            lq.Name,
				"namespace":       lq.Namespace,
				"custom_lq_label": "lq-val",
			})

			ginkgo.By("transitioning wl1 to PodsReady=False, finishing wl2, and deleting wl3")
			integration.SetPodsReadyCondition(ctx, k8sClient, client.ObjectKeyFromObject(wl1), metav1.ConditionFalse)
			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(cqRef, 1, "data-team", "kind1", "anno1")
			behavioral.ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq, 1, "lq-val-2", "kind1", "anno1")

			integration.FinishWorkloads(ctx, k8sClient, wl2)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl3, true)

			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(cqRef, 0, "data-team", "kind1", "anno1")
			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(cqRef, 0, "data-team", config.UntrackedCustomLabelValue, "anno2")
			behavioral.ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq, 0, "lq-val-2", "kind1", "anno1")
			behavioral.ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq, 0, "lq-val-2", config.UntrackedCustomLabelValue, "anno2")
		})

		// Custom label order for LQ pending metrics: lq_label, wl_kind, wl_anno
		// (SourceKind strings sorted alphabetically: LocalQueue < Workload).
		ginkgo.It("LQ pending workloads metric should track workloads by custom WL and LQ labels", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-lq-pending").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "0").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-pending", ns.Name).
				Label("lq-label", "lq-val").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			// wl1: kind1 with tracked annotation — exercises the positive annotation path.
			wl1 := utiltestingapi.MakeWorkload("wl1-pending", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			// wl2: kind2 with no annotation — exercises the untracked annotation path.
			wl2 := utiltestingapi.MakeWorkload("wl2-pending", ns.Name).
				Label("workload-kind", "kind2").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)

			ginkgo.By("verifying LQ pending workloads metric includes custom WL and LQ label values")
			behavioral.ExpectLQPendingWorkloadsMetric(lq, 0, 1, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQPendingWorkloadsMetric(lq, 0, 1, "lq-val", "kind2", config.UntrackedCustomLabelValue)
		})

		ginkgo.It("LQ pending workloads metric should update when workload label changes", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-lq-pending-update").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "0").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-pending-update", ns.Name).
				Label("lq-label", "lq-val").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			// wl1: kind1 with tracked annotation anno1.
			wl1 := utiltestingapi.MakeWorkload("wl1-pending-update", ns.Name).
				Label("workload-kind", "kind1").
				Annotation("workload-anno", "anno1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			ginkgo.By("verifying initial LQ pending metric for kind1/anno1")
			behavioral.ExpectLQPendingWorkloadsMetric(lq, 0, 1, "lq-val", "kind1", "anno1")

			ginkgo.By("updating workload label from kind1 to kind2")
			gomega.Eventually(func(g gomega.Gomega) {
				var fetchedWl kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &fetchedWl)).To(gomega.Succeed())
				fetchedWl.Labels["workload-kind"] = "kind2"
				g.Expect(k8sClient.Update(ctx, &fetchedWl)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying LQ pending metric moves from kind1/anno1 to kind2/anno1")
			behavioral.ExpectLQPendingWorkloadsMetric(lq, 0, 0, "lq-val", "kind1", "anno1")
			behavioral.ExpectLQPendingWorkloadsMetric(lq, 0, 1, "lq-val", "kind2", "anno1")
		})
	})

	ginkgo.When("PendingWorkloads metric when CustomMetricLabels is enabled with workload custom labels", func() {
		var (
			cq *kueue.ClusterQueue
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
				utiltestingapi.MakeCustomLabel("wl_kind").SourceLabelKey("workload-kind").SourceKind(config.SourceKindWorkload).TrackedValues("kind1", "kind2").Obj(),
			}
			startManager(controllersCfg)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-wl-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should track active pending workloads with custom labels", func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Label("workload-kind", "kind1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			wl2 := utiltestingapi.MakeWorkload("wl2", ns.Name).
				Label("workload-kind", "kind1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)

			wl3 := utiltestingapi.MakeWorkload("wl3", ns.Name).
				Label("workload-kind", "kind2").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)

			wlUntracked := utiltestingapi.MakeWorkload("wl-untracked", ns.Name).
				Label("workload-kind", "kind3").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wlUntracked)

			ginkgo.By("verifying active pending workloads metric counts match the custom labels")
			behavioral.ExpectPendingWorkloadsMetric(cq, 2, 0, "ml-team", "kind1")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ml-team", "kind2")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ml-team", "kueue.x-k8s.io/_UNTRACKED_VALUE_")
		})

		ginkgo.It("should count workloads correctly on CQ stop/resume", func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl3 := utiltestingapi.MakeWorkload("wl3", ns.Name).
				Label("workload-kind", "kind2").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl3)

			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Label("workload-kind", "kind1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			ginkgo.By("verifying initial active counts")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ml-team", "kind1")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ml-team", "kind2")

			ginkgo.By("stopping the ClusterQueue to make it inactive")
			behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq, kueue.Hold)

			ginkgo.By("verifying pending workloads are reported as inadmissible")
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1, "ml-team", "kind1")
			behavioral.ExpectPendingWorkloadsMetric(cq, 0, 1, "ml-team", "kind2")

			ginkgo.By("resuming the ClusterQueue to make it active")
			behavioral.SetClusterQueueStopPolicy(ctx, k8sClient, cq, kueue.None)

			ginkgo.By("verifying they restore to active statuses")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ml-team", "kind1")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ml-team", "kind2")
		})

		ginkgo.It("should update metrics when labels on a pending workload change", func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Label("workload-kind", "kind1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			ginkgo.By("verifying initial active count")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ml-team", "kind1")

			ginkgo.By("changing label on the workload from kind1 to kind2")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedWl1 kueue.Workload
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wl1), &updatedWl1)).To(gomega.Succeed())
				updatedWl1.Labels["workload-kind"] = "kind2"
				g.Expect(k8sClient.Update(ctx, &updatedWl1)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying that the metric counts are updated according to the new workload label")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{
					"cluster_queue":  cq.Name,
					"custom_team_cq": "ml-team",
					"custom_wl_kind": "kind1",
				})).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ml-team", "kind2")
		})

		ginkgo.It("should update metrics when labels on a ClusterQueue change", func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Label("workload-kind", "kind1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			ginkgo.By("verifying initial active count under old CQ label")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ml-team", "kind1")

			ginkgo.By("changing label on the ClusterQueue from ml-team to data-team")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCq kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), &updatedCq)).To(gomega.Succeed())
				updatedCq.Labels["team"] = "data-team"
				g.Expect(k8sClient.Update(ctx, &updatedCq)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("verifying that the metric counts are updated under the new ClusterQueue label")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "data-team", "kind1")

			ginkgo.By("verifying that the old ClusterQueue label series are cleaned up")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{
					"cluster_queue":  cq.Name,
					"custom_team_cq": "ml-team",
					"custom_wl_kind": "kind1",
				})).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should clean up entry when all contributing workloads are gone", func() {
			cq = utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Label("team", "ml-team").Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl1 := utiltestingapi.MakeWorkload("wl1", ns.Name).
				Label("workload-kind", "kind1").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)

			ginkgo.By("verifying initial metric series is present")
			behavioral.ExpectPendingWorkloadsMetric(cq, 1, 0, "ml-team", "kind1")

			ginkgo.By("deleting the workload")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl1, true)

			ginkgo.By("verifying metric series for kind1 is deleted (not holding 0)")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{
					"cluster_queue":  cq.Name,
					"custom_team_cq": "ml-team",
					"custom_wl_kind": "kind1",
				})).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.When("CustomMetricLabels sources are deleted", func() {
		var (
			cq     *kueue.ClusterQueue
			cohort *kueue.Cohort
		)

		ginkgo.BeforeEach(func() {
			controllersCfg := &config.Configuration{}
			controllersCfg.Metrics.CustomLabels = []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
				utiltestingapi.MakeCustomLabel("team_lq").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).Obj(),
				utiltestingapi.MakeCustomLabel("team_cohort").SourceLabelKey("team").SourceKind(config.SourceKindCohort).Obj(),
				utiltestingapi.MakeCustomLabel("wl_kind").SourceLabelKey("workload-kind").SourceKind(config.SourceKindWorkload).TrackedValues("training").Obj(),
			}
			startManager(controllersCfg, runScheduler)
			defaultFlavor = utiltestingapi.MakeResourceFlavor("default").Obj()
			behavioral.MustCreate(ctx, k8sClient, defaultFlavor)
			ns = behavioral.CreateNamespaceFromPrefixWithLog(ctx, k8sClient, "custom-labels-deleted-")
		})

		ginkgo.AfterEach(func() {
			gomega.Expect(behavioral.DeleteWorkloadsInNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)
			gomega.Expect(behavioral.DeleteNamespace(ctx, k8sClient, ns)).To(gomega.Succeed())
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, defaultFlavor, true)
		})

		ginkgo.It("should clear ClusterQueue series and stored label values when the ClusterQueue is deleted", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-deleted").
				Label("team", "platform").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-deleted", ns.Name).
				Label("team", "platform").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			admitted := utiltestingapi.MakeWorkload("wl-admitted", ns.Name).
				Label("workload-kind", "training").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, admitted)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, admitted)
			integration.SetPodsReadyCondition(ctx, k8sClient, client.ObjectKeyFromObject(admitted), metav1.ConditionTrue)

			// Requests more than the nominal quota, so it stays pending and keeps
			// the pending-workload series alive until the ClusterQueue is gone.
			pending := utiltestingapi.MakeWorkload("wl-pending", ns.Name).
				Label("workload-kind", "training").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "10").Obj()
			behavioral.MustCreate(ctx, k8sClient, pending)

			ginkgo.By("verifying the ClusterQueue series and stored label values are present")
			expectSeriesPresent(clusterQueueScopedMetrics(), map[string]string{"cluster_queue": cq.Name})
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 1, "platform", "training")
			behavioral.ExpectPodsReadyActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 1, "platform", "training")
			gomega.Expect(customMetricLabels.CQGet(kueue.ClusterQueueReference(cq.Name))).To(gomega.Equal([]string{"platform"}))

			ginkgo.By("deleting the admitted workload and the ClusterQueue")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, admitted, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)

			ginkgo.By("verifying no series is left for the deleted ClusterQueue")
			expectNoRemainingSeries(clusterQueueScopedMetrics(), map[string]string{"cluster_queue": cq.Name})

			ginkgo.By("verifying the stored ClusterQueue label values are dropped")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(customMetricLabels.StoredRefsForTest(config.SourceKindClusterQueue)).NotTo(gomega.ContainElement(cq.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should move ClusterQueue series to the new label value when a terminating ClusterQueue is relabeled", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-terminating").
				Label("team", "platform").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-terminating", ns.Name).
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl1 := utiltestingapi.MakeWorkload("wl-terminating-1", ns.Name).
				Label("workload-kind", "training").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl1)
			wl2 := utiltestingapi.MakeWorkload("wl-terminating-2", ns.Name).
				Label("workload-kind", "training").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl2)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl1, wl2)
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 2, "platform", "training")

			ginkgo.By("deleting the ClusterQueue while its workloads are admitted")
			gomega.Expect(behavioral.DeleteObject(ctx, k8sClient, cq)).To(gomega.Succeed())
			behavioral.ExpectClusterQueueStatusMetric(cq, metrics.CQStatusTerminating, "platform")

			ginkgo.By("updating the terminating ClusterQueue label to team=infra")
			gomega.Eventually(func(g gomega.Gomega) {
				var updatedCQ kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cq), &updatedCQ)).To(gomega.Succeed())
				updatedCQ.Labels["team"] = "infra"
				g.Expect(k8sClient.Update(ctx, &updatedCQ)).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 2, "infra", "training")

			ginkgo.By("deleting one of the admitted workloads")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl1, true)

			ginkgo.By("verifying the series carry only the new label value")
			behavioral.ExpectAdmittedActiveWorkloadsGaugeMetric(kueue.ClusterQueueReference(cq.Name), 1, "infra", "training")
			behavioral.ExpectClusterQueueStatusMetric(cq, metrics.CQStatusTerminating, "infra")
			expectNoRemainingSeries(clusterQueueScopedMetrics(), map[string]string{"cluster_queue": cq.Name, "custom_team_cq": "platform"})
		})

		ginkgo.It("should clear LocalQueue series and stored label values when the LocalQueue is deleted", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-lq-deleted").
				Label("team", "platform").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-deleted", ns.Name).
				Label("team", "platform").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			admitted := utiltestingapi.MakeWorkload("wl-admitted", ns.Name).
				Label("workload-kind", "training").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, admitted)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, admitted)
			integration.SetPodsReadyCondition(ctx, k8sClient, client.ObjectKeyFromObject(admitted), metav1.ConditionTrue)

			// Requests more than the nominal quota, so it stays pending and keeps
			// the pending-workload series alive until the LocalQueue is gone.
			pending := utiltestingapi.MakeWorkload("wl-pending", ns.Name).
				Label("workload-kind", "training").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "10").Obj()
			behavioral.MustCreate(ctx, k8sClient, pending)

			ginkgo.By("verifying the LocalQueue series and stored label values are present")
			expectSeriesPresent(localQueueScopedMetrics(), map[string]string{"name": lq.Name, "namespace": lq.Namespace})
			behavioral.ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq, 1, "platform", "training")
			behavioral.ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq, 1, "platform", "training")
			gomega.Expect(customMetricLabels.LQGet(utilqueue.Key(lq))).To(gomega.Equal([]string{"platform"}))

			ginkgo.By("deleting the admitted workload and the LocalQueue")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, admitted, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)

			ginkgo.By("verifying no series is left for the deleted LocalQueue")
			expectNoRemainingSeries(localQueueScopedMetrics(), map[string]string{"name": lq.Name, "namespace": lq.Namespace})

			ginkgo.By("verifying the stored LocalQueue label values are dropped")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(customMetricLabels.StoredRefsForTest(config.SourceKindLocalQueue)).NotTo(gomega.ContainElement(string(utilqueue.Key(lq))))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should clear Cohort series and stored label values when the Cohort is deleted", func() {
			cohort = utiltestingapi.MakeCohort("cohort-deleted").
				Label("team", "data-eng").
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cohort)

			cq = utiltestingapi.MakeClusterQueue("cq-cohort-deleted").
				Label("team", "data-eng").
				Cohort(kueue.CohortReference(cohort.Name)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-cohort-deleted", ns.Name).
				Label("team", "data-eng").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			wl := utiltestingapi.MakeWorkload("wl-cohort-deleted", ns.Name).
				Label("workload-kind", "training").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, wl)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, wl)

			ginkgo.By("verifying the Cohort series and stored label values are present")
			expectSeriesPresent(cohortScopedMetrics(), map[string]string{"cohort": cohort.Name})
			behavioral.ExpectCohortSubtreeQuotaGaugeMetric(cohort.Name, defaultFlavor.Name, corev1.ResourceCPU.String(), 5, "data-eng")
			gomega.Expect(customMetricLabels.CohortGet(kueue.CohortReference(cohort.Name))).To(gomega.Equal([]string{"data-eng"}))

			ginkgo.By("deleting the workload, the LocalQueue, the ClusterQueue and the Cohort")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, wl, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, lq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cohort, true)

			ginkgo.By("verifying no series is left for the deleted Cohort")
			expectNoRemainingSeries(cohortScopedMetrics(), map[string]string{"cohort": cohort.Name})

			ginkgo.By("verifying the stored Cohort label values are dropped")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(customMetricLabels.StoredRefsForTest(config.SourceKindCohort)).NotTo(gomega.ContainElement(cohort.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.It("should drop the stored Workload label values when admitted workloads are deleted", func() {
			cq = utiltestingapi.MakeClusterQueue("cq-wl-deleted").
				Label("team", "platform").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(defaultFlavor.Name).
						Resource(corev1.ResourceCPU, "5").
						Obj(),
				).Obj()
			behavioral.CreateClusterQueuesAndWaitForActive(ctx, k8sClient, cq)

			lq := utiltestingapi.MakeLocalQueue("lq-wl-deleted", ns.Name).
				Label("team", "platform").
				ClusterQueue(cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(ctx, k8sClient, lq)

			kept := utiltestingapi.MakeWorkload("wl-kept", ns.Name).
				Label("workload-kind", "training").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, kept)
			// An untracked value is folded into UntrackedCustomLabelValue in the
			// metric series, but is still stored per workload.
			removed := utiltestingapi.MakeWorkload("wl-removed", ns.Name).
				Label("workload-kind", "adhoc").
				Queue(kueue.LocalQueueName(lq.Name)).
				Request(corev1.ResourceCPU, "1").Obj()
			behavioral.MustCreate(ctx, k8sClient, removed)
			behavioral.ExpectWorkloadsToBeAdmitted(ctx, k8sClient, kept, removed)

			ginkgo.By("verifying both workloads are recorded in the custom label store")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(customMetricLabels.StoredRefsForTest(config.SourceKindWorkload)).To(gomega.ConsistOf(
					string(workload.Key(kept)), string(workload.Key(removed)),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("deleting one of the workloads")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, removed, true)

			ginkgo.By("verifying only the deleted workload is dropped from the custom label store")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(customMetricLabels.StoredRefsForTest(config.SourceKindWorkload)).To(gomega.ConsistOf(string(workload.Key(kept))))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			ginkgo.By("deleting the remaining workload")
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, kept, true)

			ginkgo.By("verifying no workload label values are left in the custom label store")
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(customMetricLabels.StoredRefsForTest(config.SourceKindWorkload)).To(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

// The metric vectors below are keyed by an object kind that carries custom
// labels: none of them may hold a series once the object it is keyed by is
// deleted, whatever custom label values that series carries. They are resolved
// through functions because InitMetricVectors replaces the vectors whenever the
// custom label configuration changes.
func clusterQueueScopedMetrics() map[string]prometheus.Collector {
	return map[string]prometheus.Collector{
		"kueue_pending_workloads":                  metrics.PendingWorkloads,
		"kueue_cluster_queue_status":               metrics.ClusterQueueByStatus,
		"kueue_cluster_queue_info":                 metrics.ClusterQueueInfo,
		"kueue_admitted_active_workloads":          metrics.AdmittedActiveWorkloads,
		"kueue_pods_ready_active_workloads":        metrics.PodsReadyActiveWorkloads,
		"kueue_reserving_active_workloads":         metrics.ReservingActiveWorkloads,
		"kueue_admitted_workloads_total":           metrics.AdmittedWorkloadsTotal,
		"kueue_quota_reserved_workloads_total":     metrics.QuotaReservedWorkloadsTotal,
		"kueue_cluster_queue_nominal_quota":        metrics.ClusterQueueResourceNominalQuota,
		"kueue_cluster_queue_resource_usage":       metrics.ClusterQueueResourceUsage,
		"kueue_cluster_queue_resource_reservation": metrics.ClusterQueueResourceReservations,
	}
}

func localQueueScopedMetrics() map[string]prometheus.Collector {
	return map[string]prometheus.Collector{
		"kueue_local_queue_pending_workloads":           metrics.LocalQueuePendingWorkloads,
		"kueue_local_queue_status":                      metrics.LocalQueueByStatus,
		"kueue_local_queue_admitted_active_workloads":   metrics.LocalQueueAdmittedActiveWorkloads,
		"kueue_local_queue_pods_ready_active_workloads": metrics.LocalQueuePodsReadyActiveWorkloads,
		"kueue_local_queue_reserving_active_workloads":  metrics.LocalQueueReservingActiveWorkloads,
		"kueue_local_queue_admitted_workloads_total":    metrics.LocalQueueAdmittedWorkloadsTotal,
		"kueue_local_queue_resource_usage":              metrics.LocalQueueResourceUsage,
		"kueue_local_queue_resource_reservation":        metrics.LocalQueueResourceReservations,
	}
}

func cohortScopedMetrics() map[string]prometheus.Collector {
	return map[string]prometheus.Collector{
		"kueue_cohort_info":                              metrics.CohortInfo,
		"kueue_cohort_subtree_quota":                     metrics.CohortSubtreeQuota,
		"kueue_cohort_subtree_resource_reservations":     metrics.CohortSubtreeResourceReservations,
		"kueue_cohort_subtree_admitted_active_workloads": metrics.CohortSubtreeAdmittedActiveWorkloads,
	}
}

// expectSeriesPresent guards the cleanup assertions from becoming vacuous: it
// pins down that every listed vector really does hold a series for the object
// before that object is deleted.
func expectSeriesPresent(collectors map[string]prometheus.Collector, lbls map[string]string) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		_, missing := partitionBySeries(collectors, lbls)
		g.Expect(missing).To(gomega.BeEmpty(), "metrics holding no series matching %v", lbls)
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

func expectNoRemainingSeries(collectors map[string]prometheus.Collector, lbls map[string]string) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		holding, _ := partitionBySeries(collectors, lbls)
		g.Expect(holding).To(gomega.BeEmpty(), "metrics still holding series matching %v", lbls)
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
}

// partitionBySeries splits the collectors by whether they currently hold at
// least one series matching lbls. Both sides are returned so that a failure
// names every offending metric at once instead of only the first.
func partitionBySeries(collectors map[string]prometheus.Collector, lbls map[string]string) (holding, missing []string) {
	for name, collector := range collectors {
		if len(testingmetrics.CollectFilteredGaugeVec(collector, lbls)) > 0 {
			holding = append(holding, name)
		} else {
			missing = append(missing, name)
		}
	}
	slices.Sort(holding)
	slices.Sort(missing)
	return holding, missing
}
