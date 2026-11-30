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

package job

import (
	"context"
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/concurrentadmission"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/elasticjobs"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobcontrollers "sigs.k8s.io/kueue/pkg/controller/jobs"
	"sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/controller/tas"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/controller/unscheduledpods"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/scheduler"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/waitforpodsready"
	"sigs.k8s.io/kueue/pkg/webhooks"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var (
	cfg       *rest.Config
	k8sClient client.Client
	ctx       context.Context
	fwk       *framework.Framework
)

func TestAPIs(t *testing.T) {
	behavioral.RunSuite(t, "Job Controller Suite")
}

var _ = ginkgo.BeforeSuite(func() {
	fwk = &framework.Framework{
		// Lets the ElasticJobUngater watch ProvisioningRequests when
		// ElasticJobsViaWorkloadSlicesForProvisioningRequests is enabled.
		DepCRDPaths: []string{behavioral.AutoscalerCrds},
	}
	cfg = fwk.Init()
	ctx, k8sClient = fwk.SetupClient(cfg)
})

var _ = ginkgo.AfterSuite(func() {
	fwk.Teardown()
})

func managerSetup(opts ...jobframework.Option) framework.ManagerSetup {
	ginkgo.GinkgoHelper()
	return managerSetupWithConfiguration(nil, opts...)
}

func managerSetupWithConfiguration(configuration *config.Configuration, opts ...jobframework.Option) framework.ManagerSetup {
	ginkgo.GinkgoHelper()
	return func(ctx context.Context, mgr manager.Manager) {
		if configuration == nil {
			configuration = &config.Configuration{}
		}
		mgr.GetScheme().Default(configuration)
		trackPodsScheduled := waitforpodsready.PodsScheduledTrackingEnabled(configuration.WaitForPodsReady)
		var indexerOpts []indexer.Option
		if trackPodsScheduled {
			indexerOpts = append(indexerOpts, indexer.WithPodWorkloadSliceNameIndex())
		}
		integrationManager := jobcontrollers.NewIntegrationManager()
		opts = append(opts, jobframework.WithIntegrationManager(integrationManager))
		reconciler, err := job.NewReconciler(
			ctx,
			mgr.GetClient(),
			mgr.GetFieldIndexer(),
			mgr.GetEventRecorder(constants.JobControllerName),
			opts...)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		err = indexer.Setup(ctx, mgr.GetFieldIndexer(), indexerOpts...)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		err = job.SetupIndexes(ctx, mgr.GetFieldIndexer())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		err = reconciler.SetupWithManager(mgr)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		err = job.SetupWebhook(mgr, opts...)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		failedWebhook, err := webhooks.Setup(mgr, nil)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "webhook", failedWebhook)
		integrationManager.EnableIntegration(job.FrameworkName)
		if trackPodsScheduled {
			failedCtrl, err := unscheduledpods.NewTracker(mgr.GetClient(), nil, configuration.WaitForPodsReady).SetupWithManager(mgr, configuration)
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)
		}
	}
}

func managerAndControllersSetup(
	setupTASControllers bool,
	enableScheduler bool,
	configuration *config.Configuration,
	opts ...jobframework.Option,
) framework.ManagerSetup {
	ginkgo.GinkgoHelper()
	return func(ctx context.Context, mgr manager.Manager) {
		if configuration == nil {
			configuration = &config.Configuration{}
		}
		mgr.GetScheme().Default(configuration)

		lqMetrics, err := metrics.NewLocalQueueMetricsConfig(configuration.Metrics.LocalQueueMetrics)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		customLabels := metrics.NewCustomLabels(configuration.Metrics.CustomLabels)

		cCache := schdcache.New(mgr.GetClient(),
			schdcache.WithLocalQueueMetrics(lqMetrics),
			schdcache.WithCustomLabels(customLabels),
		)
		preemptionExpectations := preemptexpectations.New()
		queueOptions := []qcache.Option{
			qcache.WithPreemptionExpectations(preemptionExpectations),
			qcache.WithLocalQueueMetrics(lqMetrics),
			qcache.WithCustomLabels(customLabels),
		}
		queues := integration.NewManager(ctx, mgr.GetClient(), cCache, queueOptions...)

		opts = append(opts, jobframework.WithCache(cCache), jobframework.WithQueues(queues), jobframework.WithCustomLabels(customLabels))
		managerSetupWithConfiguration(configuration, opts...)(ctx, mgr)

		failedCtrl, err := core.SetupControllers(
			mgr,
			queues,
			cCache,
			configuration,
			core.SetupControllersOpts{PreemptionExpectations: preemptionExpectations, CustomLabels: customLabels},
		)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)

		if features.Enabled(features.ConcurrentAdmission) {
			failedCtrl, err = concurrentadmission.SetupControllers(mgr, queues, configuration, nil)
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)
		}

		if setupTASControllers {
			failedCtrl, err = tas.SetupControllers(mgr, queues, cCache, configuration, nil, tas.WithCustomLabels(customLabels))
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "TAS controller", failedCtrl)

			err = tasindexer.SetupIndexes(ctx, mgr.GetFieldIndexer())
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		}

		if features.Enabled(features.ElasticJobsViaWorkloadSlices) {
			failedCtrl, err = elasticjobs.SetupWithManager(mgr, configuration, nil, customLabels)
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "ElasticJobUngater controller", failedCtrl)
			failedCtrl, err = elasticjobs.SetupProvisioningRequestDetacher(mgr, configuration, nil)
			gomega.Expect(err).ToNot(gomega.HaveOccurred(), "ElasticJobProvisioningRequestDetacher controller", failedCtrl)
		}

		if enableScheduler {
			sched := scheduler.New(queues, cCache, mgr.GetClient(), mgr.GetEventRecorder(constants.AdmissionName),
				scheduler.WithPreemptionExpectations(preemptionExpectations),
				scheduler.WithCustomLabels(customLabels))
			err = mgr.Add(sched)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		}
	}
}
