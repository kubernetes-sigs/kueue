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

package concurrentadmission

import (
	"context"
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/concurrentadmission"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/scheduler"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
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

func TestSchedulerWithConcurrentAdmission(t *testing.T) {
	behavioral.RunSuite(t, "Concurrent Admission Suite")
}

var _ = ginkgo.BeforeSuite(func() {
	fwk = &framework.Framework{
		WebhookPath: behavioral.WebhookPath,
	}
	cfg = fwk.Init()
	ctx, k8sClient = fwk.SetupClient(cfg)
})

var _ = ginkgo.AfterSuite(func() {
	fwk.Teardown()
})

func managerAndSchedulerSetup(configuration *configapi.Configuration) framework.ManagerSetup {
	ginkgo.GinkgoHelper()
	if configuration == nil {
		configuration = &configapi.Configuration{}
	}
	return func(ctx context.Context, mgr manager.Manager) {
		mgr.GetScheme().Default(configuration)

		err := indexer.Setup(ctx, mgr.GetFieldIndexer())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		customLabels := metrics.NewCustomLabels(configuration.Metrics.CustomLabels)
		cCache := schdcache.New(mgr.GetClient(), schdcache.WithCustomLabels(customLabels))
		preemptionExpectations := preemptexpectations.New()
		queuesOpts := []qcache.Option{
			qcache.WithPreemptionExpectations(preemptionExpectations),
			qcache.WithResourceMetrics(true),
			qcache.WithCustomLabels(customLabels),
		}
		queues := integration.NewManager(ctx, mgr.GetClient(), cCache, queuesOpts...)

		failedCtrl, err := core.SetupControllers(
			mgr,
			queues,
			cCache,
			configuration,
			core.SetupControllersOpts{PreemptionExpectations: preemptionExpectations, CustomLabels: customLabels},
		)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)

		// Setup Concurrent Admission Controller
		failedCtrl, err = concurrentadmission.SetupControllers(mgr, queues, configuration, nil)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)

		failedWebhook, err := webhooks.Setup(mgr, nil)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "webhook", failedWebhook)

		err = workloadjob.SetupIndexes(ctx, mgr.GetFieldIndexer())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		schedOpts := []scheduler.Option{
			scheduler.WithPreemptionExpectations(preemptionExpectations),
			scheduler.WithCustomLabels(customLabels),
		}
		sched := scheduler.New(
			queues,
			cCache,
			mgr.GetClient(),
			mgr.GetEventRecorder(constants.AdmissionName),
			schedOpts...)

		err = mgr.Add(sched)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	}
}
