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

package tas

import (
	"context"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/capacitybuffer"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/provisioning"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	"sigs.k8s.io/kueue/pkg/controller/tas"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/scheduler"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/fairsharing"
	"sigs.k8s.io/kueue/pkg/util/waitforpodsready"
	"sigs.k8s.io/kueue/pkg/util/webhook"
	"sigs.k8s.io/kueue/pkg/webhooks"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var (
	cfg            *rest.Config
	k8sClient      client.Client
	ctx            context.Context
	fwk            *framework.Framework
	schedulerCache *schdcache.Cache
)

func TestAPIs(t *testing.T) {
	behavioral.RunSuite(t, "TopologyAwareScheduling Suite")
}

var _ = ginkgo.BeforeSuite(func() {
	fwk = &framework.Framework{
		WebhookPath: behavioral.WebhookPath,
		DepCRDPaths: []string{
			behavioral.AutoscalerCrds,
		},
	}
	cfg = fwk.Init()
	ctx, k8sClient = fwk.SetupClient(cfg)
})

var _ = ginkgo.AfterSuite(func() {
	fwk.Teardown()
})

// clusterQueueWatchers are passed to the core controllers by the next
// manager setup. Tests that set it must reset it.
var clusterQueueWatchers []core.ClusterQueueUpdateWatcher

// residualTASPodDeletionTolerance, when positive, is passed to the scheduler
// by the next manager setup. Tests that set it must reset it.
var residualTASPodDeletionTolerance time.Duration

func managerSetupWithConfig(
	controllersCfg *config.Configuration,
	resourceTransformations ...config.ResourceTransformation,
) func(ctx context.Context, mgr manager.Manager) {
	ginkgo.GinkgoHelper()
	return managerSetupWithClientTransform(controllersCfg, nil, resourceTransformations...)
}

// managerSetupWithClientTransform is managerSetupWithConfig plus a hook to wrap the scheduler's client.
func managerSetupWithClientTransform(
	controllersCfg *config.Configuration,
	transform func(client.Client) client.Client,
	resourceTransformations ...config.ResourceTransformation,
) func(ctx context.Context, mgr manager.Manager) {
	ginkgo.GinkgoHelper()
	return func(ctx context.Context, mgr manager.Manager) {
		schedClient := mgr.GetClient()
		if transform != nil {
			schedClient = transform(schedClient)
		}
		err := indexer.Setup(ctx, mgr.GetFieldIndexer())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		failedWebhook, err := webhooks.Setup(mgr, nil)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "webhook", failedWebhook)

		err = webhook.SetupNoopWebhook(mgr, &corev1.Pod{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		mgr.GetScheme().Default(controllersCfg)

		lqMetrics, err := metrics.NewLocalQueueMetricsConfig(controllersCfg.Metrics.LocalQueueMetrics)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		var customLabels *metrics.CustomLabels
		if features.Enabled(features.CustomMetricLabels) && len(controllersCfg.Metrics.CustomLabels) > 0 {
			customLabels = metrics.NewCustomLabels(controllersCfg.Metrics.CustomLabels)
		}

		cacheOptions := []schdcache.Option{
			schdcache.WithResourceTransformations(resourceTransformations),
			// Nil unless the caller opts in, which keeps fair sharing off for the
			// suites that do not configure it.
			schdcache.WithFairSharing(fairsharing.Enabled(controllersCfg.FairSharing)),
			schdcache.WithLocalQueueMetrics(lqMetrics),
			schdcache.WithCustomLabels(customLabels),
		}
		cCache := schdcache.New(mgr.GetClient(), cacheOptions...)
		schedulerCache = cCache
		preemptionExpectations := preemptexpectations.New()
		queueOptions := []qcache.Option{
			qcache.WithResourceTransformations(resourceTransformations),
			qcache.WithPreemptionExpectations(preemptionExpectations),
			qcache.WithLocalQueueMetrics(lqMetrics),
			qcache.WithCustomLabels(customLabels),
		}
		queues := integration.NewManager(ctx, mgr.GetClient(), cCache, queueOptions...)

		failedCtrl, err := core.SetupControllers(
			mgr,
			queues,
			cCache,
			controllersCfg,
			core.SetupControllersOpts{
				PreemptionExpectations: preemptionExpectations,
				ClusterQueueWatchers:   clusterQueueWatchers,
				CustomLabels:           customLabels,
			},
		)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "Core controller", failedCtrl)

		failedCtrl, err = tas.SetupControllers(mgr, queues, cCache, controllersCfg, nil,
			tas.WithRequeueBatchInterval(time.Second),
			tas.WithCustomLabels(customLabels),
		)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "TAS controller", failedCtrl)

		err = pod.SetupWebhook(mgr, jobframework.WithQueues(queues))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		err = tasindexer.SetupIndexes(ctx, mgr.GetFieldIndexer())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		err = provisioning.SetupIndexer(ctx, mgr.GetFieldIndexer())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		reconciler, err := provisioning.NewController(
			mgr.GetClient(),
			mgr.GetEventRecorder("kueue-provisioning-request-controller"), nil)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		err = reconciler.SetupWithManager(mgr)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		err = capacitybuffer.SetupIndexer(ctx, mgr.GetFieldIndexer())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		cbReconciler, err := capacitybuffer.NewController(
			mgr.GetClient(),
			mgr.GetEventRecorder("kueue-capacity-buffer-controller"), nil)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		err = cbReconciler.SetupWithManager(mgr)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		schedulerOpts := []scheduler.Option{
			scheduler.WithPreemptionExpectations(preemptionExpectations),
			scheduler.WithFairSharing(controllersCfg.FairSharing),
			scheduler.WithFailedTASReplacementRecoveryTimeout(waitforpodsready.RecoveryTimeout(controllersCfg.WaitForPodsReady)),
			scheduler.WithCustomLabels(customLabels),
		}
		if residualTASPodDeletionTolerance > 0 {
			schedulerOpts = append(schedulerOpts, scheduler.WithResidualTASPodDeletionTolerance(residualTASPodDeletionTolerance))
		}
		sched := scheduler.New(
			queues,
			cCache,
			schedClient,
			mgr.GetEventRecorder(constants.AdmissionName),
			schedulerOpts...,
		)
		err = mgr.Add(sched)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	}
}

func managerSetup(
	resourceTransformations ...config.ResourceTransformation,
) func(ctx context.Context, mgr manager.Manager) {
	ginkgo.GinkgoHelper()
	return managerSetupWithConfig(&config.Configuration{}, resourceTransformations...)
}
