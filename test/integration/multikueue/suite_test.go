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
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	versionutil "k8s.io/apimachinery/pkg/util/version"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/multikueue"
	"sigs.k8s.io/kueue/pkg/controller/admissionchecks/provisioning"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobcontrollers "sigs.k8s.io/kueue/pkg/controller/jobs"
	workloadaw "sigs.k8s.io/kueue/pkg/controller/jobs/appwrapper"
	workloaddisaggregatedset "sigs.k8s.io/kueue/pkg/controller/jobs/disaggregatedset"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	workloadjobset "sigs.k8s.io/kueue/pkg/controller/jobs/jobset"
	workloadpaddlejob "sigs.k8s.io/kueue/pkg/controller/jobs/kubeflow/jobs/paddlejob"
	workloadpytorchjob "sigs.k8s.io/kueue/pkg/controller/jobs/kubeflow/jobs/pytorchjob"
	workloadtfjob "sigs.k8s.io/kueue/pkg/controller/jobs/kubeflow/jobs/tfjob"
	workloadxgboostjob "sigs.k8s.io/kueue/pkg/controller/jobs/kubeflow/jobs/xgboostjob"
	workloadleaderworkerset "sigs.k8s.io/kueue/pkg/controller/jobs/leaderworkerset"
	workloadmpijob "sigs.k8s.io/kueue/pkg/controller/jobs/mpijob"
	workloadpod "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	workloadraycluster "sigs.k8s.io/kueue/pkg/controller/jobs/raycluster"
	workloadrayjob "sigs.k8s.io/kueue/pkg/controller/jobs/rayjob"
	workloadrayservice "sigs.k8s.io/kueue/pkg/controller/jobs/rayservice"
	workloadsparkapplication "sigs.k8s.io/kueue/pkg/controller/jobs/sparkapplication"
	workloadtrainjob "sigs.k8s.io/kueue/pkg/controller/jobs/trainjob"
	"sigs.k8s.io/kueue/pkg/controller/workloaddispatcher"
	"sigs.k8s.io/kueue/pkg/dra"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/kubeversion"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	"sigs.k8s.io/kueue/pkg/webhooks"
	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

const (
	testingWorkerLostTimeout = 3 * time.Second
)

type cluster struct {
	cfg            *rest.Config
	client         client.Client
	ctx            context.Context
	fwk            *framework.Framework
	schedulerCache *schdcache.Cache
}

type managerSetupOptions struct {
	resourceFormatter *resources.ResourceFormatter
	cacheSink         func(*schdcache.Cache)
}

type managerSetupOptionsKey struct{}

func (c *cluster) kubeConfigBytes() ([]byte, error) {
	return utiltesting.RestConfigToKubeConfig(c.cfg)
}

func (c *cluster) stopAndTeardown() {
	if c == nil || c.fwk == nil {
		return
	}
	parentCtx := c.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, behavioral.LongTimeout)
	defer cancel()
	c.fwk.StopManager(ctx)
	c.fwk.Teardown()
}

var (
	managerK8sVersion       *versionutil.Version
	managerTestCluster      cluster
	worker1TestCluster      cluster
	worker2TestCluster      cluster
	managersConfigNamespace *corev1.Namespace
	dependencyCRDs          []*apiextensionsv1.CustomResourceDefinition
)

func TestMultiKueue(t *testing.T) {
	behavioral.RunSuite(t, "MultiKueue Suite")
}

var depCRDPathsWithoutClusterProfile = []string{
	behavioral.JobsetCrds,
	behavioral.TrainingOperatorCrds,
	behavioral.MpiOperatorCrds,
	behavioral.RayOperatorCrds,
	behavioral.AppWrapperCrds,
	behavioral.KfTrainerCrds,
	behavioral.AutoscalerCrds,
	behavioral.LeaderWorkerSetCrds,
	behavioral.SparkOperatorCrds,
}

func initCluster(c *cluster, setupFnc framework.ManagerSetup, depCRDPaths []string, apiFeatureGates ...string) {
	ginkgo.GinkgoHelper()
	c.fwk = &framework.Framework{
		WebhookPath:               behavioral.WebhookPath,
		DepCRDPaths:               depCRDPaths,
		APIServerFeatureGates:     apiFeatureGates,
		APIServerAdmissionPlugins: []string{"MutatingAdmissionPolicy"},
	}
	if depCRDPaths == nil {
		// envtest deep-copies these definitions before setting cluster-specific
		// conversion webhook addresses and installing the CRDs.
		c.fwk.DepCRDs = dependencyCRDs
	}
	c.cfg = c.fwk.Init()
	c.ctx, c.client = c.fwk.SetupClient(c.cfg)

	// skip the manager setup if setup func is not provided
	if setupFnc != nil {
		c.fwk.StartManager(c.ctx, c.cfg, setupFnc)
	}
}

func createClusterWithDepCRDs(setupFnc framework.ManagerSetup, depCRDPaths []string, apiFeatureGates ...string) cluster {
	ginkgo.GinkgoHelper()
	var c cluster
	initCluster(&c, setupFnc, depCRDPaths, apiFeatureGates...)
	return c
}

func managerSetupWithResourceFormatter(formatter *resources.ResourceFormatter, cacheSink func(*schdcache.Cache)) framework.ManagerSetup {
	ginkgo.GinkgoHelper()
	return func(ctx context.Context, mgr manager.Manager) {
		ctx = context.WithValue(ctx, managerSetupOptionsKey{}, managerSetupOptions{
			resourceFormatter: formatter,
			cacheSink:         cacheSink,
		})
		managerSetup(ctx, mgr)
	}
}

func resourceFormatterForCounterResource(resourceName corev1.ResourceName) *resources.ResourceFormatter {
	ginkgo.GinkgoHelper()
	mapper := dra.NewResourceMapper()
	gomega.Expect(mapper.PopulateFromConfiguration([]config.DeviceClassMapping{
		{
			Name:             resourceName,
			DeviceClassNames: []corev1.ResourceName{"example.com/worker-device"},
			Sources: []config.DeviceClassSourceConfig{{
				Counter: &config.DeviceClassCounterSource{
					Name:   "memory",
					Driver: "example.com/driver",
				},
			}},
		},
	})).To(gomega.Succeed())

	formatter := resources.NewResourceFormatter()
	for _, name := range mapper.CounterBasedResourceNames() {
		formatter.RegisterBinaryFormattedResource(name)
	}
	return formatter
}

func managerSetup(ctx context.Context, mgr manager.Manager) {
	ginkgo.GinkgoHelper()
	setupManager(ctx, mgr)
}

func setupManager(ctx context.Context, mgr manager.Manager) *jobframework.IntegrationManager {
	ginkgo.GinkgoHelper()
	options, _ := ctx.Value(managerSetupOptionsKey{}).(managerSetupOptions)
	resourceFormatter := options.resourceFormatter
	if resourceFormatter == nil {
		resourceFormatter = resources.NewResourceFormatter()
	}

	integrationManager := jobcontrollers.NewIntegrationManager()
	err := indexer.Setup(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	cCache := schdcache.New(mgr.GetClient(), schdcache.WithResourceFormatter(resourceFormatter))
	if options.cacheSink != nil {
		options.cacheSink(cCache)
	}
	preemptionExpecations := preemptexpectations.New()
	queueOptions := []qcache.Option{
		qcache.WithPreemptionExpectations(preemptionExpecations),
		qcache.WithResourceFormatter(resourceFormatter),
	}
	queues := integration.NewManager(ctx, mgr.GetClient(), cCache, queueOptions...)
	jobOptions := []jobframework.Option{
		jobframework.WithIntegrationManager(integrationManager),
		jobframework.WithCache(cCache),
		jobframework.WithQueues(queues),
	}
	for _, frameworkName := range []string{
		workloadjob.FrameworkName,
		workloadjobset.FrameworkName,
		workloadtfjob.FrameworkName,
		workloadpaddlejob.FrameworkName,
		workloadpytorchjob.FrameworkName,
		workloadxgboostjob.FrameworkName,
		workloadmpijob.FrameworkName,
		workloadpod.FrameworkName,
		workloadrayjob.FrameworkName,
		workloadraycluster.FrameworkName,
		workloadrayservice.FrameworkName,
		workloadaw.FrameworkName,
		workloadtrainjob.FrameworkName,
		workloadleaderworkerset.FrameworkName,
		workloaddisaggregatedset.FrameworkName,
		workloadsparkapplication.FrameworkName,
	} {
		integrationManager.EnableIntegration(frameworkName)
	}

	configuration := &config.Configuration{}
	mgr.GetScheme().Default(configuration)

	failedCtrl, err := core.SetupControllers(
		mgr,
		queues,
		cCache,
		configuration,
		core.SetupControllersOpts{
			PreemptionExpectations: preemptionExpecations,
			ResourceFormatter:      resourceFormatter,
		},
	)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "controller", failedCtrl)

	failedWebhook, err := webhooks.Setup(mgr, nil)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "webhook", failedWebhook)

	err = workloadjob.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	jobReconciler, err := workloadjob.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = jobReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadjob.SetupWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadjobset.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	jobsetReconciler, err := workloadjobset.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = jobsetReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadjobset.SetupJobSetWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadtfjob.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	tfjobReconciler, err := workloadtfjob.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = tfjobReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadtfjob.SetupTFJobWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadpaddlejob.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	paddleJobReconciler, err := workloadpaddlejob.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = paddleJobReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadpaddlejob.SetupPaddleJobWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadpytorchjob.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	pyTorchJobReconciler, err := workloadpytorchjob.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = pyTorchJobReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadpytorchjob.SetupPyTorchJobWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadxgboostjob.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	xgboostJobReconciler, err := workloadxgboostjob.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = xgboostJobReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadxgboostjob.SetupXGBoostJobWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadmpijob.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	mpiJobReconciler, err := workloadmpijob.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = mpiJobReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadmpijob.SetupMPIJobWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadpod.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	podReconciller, err := workloadpod.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = podReconciller.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	nsSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      corev1.LabelMetadataName,
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"kube-system", "kueue-system"},
			},
		},
	}
	mjnsSelector, err := metav1.LabelSelectorAsSelector(nsSelector)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	podWebhookOptions := append([]jobframework.Option{}, jobOptions...)
	podWebhookOptions = append(podWebhookOptions, jobframework.WithManagedJobsNamespaceSelector(mjnsSelector))
	err = workloadpod.SetupWebhook(mgr, podWebhookOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadrayjob.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	rayJobReconciler, err := workloadrayjob.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = rayJobReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadrayjob.SetupRayJobWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadraycluster.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	rayClusterReconciler, err := workloadraycluster.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = rayClusterReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadraycluster.SetupRayClusterWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadrayservice.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	rayServiceReconciler, err := workloadrayservice.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = rayServiceReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadrayservice.SetupRayServiceWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadaw.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	appwrapperReconciler, err := workloadaw.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = appwrapperReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadaw.SetupAppWrapperWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadtrainjob.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	trainjobreconciler, err := workloadtrainjob.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = trainjobreconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadtrainjob.SetupTrainJobWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadleaderworkerset.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	lwsReconciler, err := workloadleaderworkerset.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = lwsReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadleaderworkerset.SetupWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloaddisaggregatedset.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	disaggregatedSetReconciler, err := workloaddisaggregatedset.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = disaggregatedSetReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloaddisaggregatedset.SetupWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadsparkapplication.SetupIndexes(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	sparkApplicationReconciler, err := workloadsparkapplication.NewReconciler(
		ctx,
		mgr.GetClient(),
		mgr.GetFieldIndexer(),
		mgr.GetEventRecorder(constants.JobControllerName), jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = sparkApplicationReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = workloadsparkapplication.SetupWebhook(mgr, jobOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = provisioning.SetupIndexer(ctx, mgr.GetFieldIndexer())
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	provReconciler, err := provisioning.NewController(
		mgr.GetClient(),
		mgr.GetEventRecorder("kueue-provisioning-request-controller"), nil)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = provReconciler.SetupWithManager(mgr)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	return integrationManager
}

func managerAndMultiKueueSetup(
	ctx context.Context,
	mgr manager.Manager,
	gcInterval time.Duration,
	enabledIntegrations sets.Set[string],
	dispatcherName string,
	extraOptions ...multikueue.SetupOption,
) {
	ginkgo.GinkgoHelper()
	integrationManager := setupManager(ctx, mgr)

	err := multikueue.SetupIndexer(ctx, mgr.GetFieldIndexer(), managersConfigNamespace.Name)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	adapters, err := integrationManager.GetMultiKueueAdapters(enabledIntegrations)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	controllerOptions := []multikueue.SetupOption{
		multikueue.WithGCInterval(gcInterval),
		multikueue.WithWorkerLostTimeout(testingWorkerLostTimeout),
		multikueue.WithEventsBatchPeriod(250 * time.Millisecond),
		multikueue.WithAdapters(adapters),
		multikueue.WithDispatcherName(dispatcherName),
	}
	controllerOptions = append(controllerOptions, extraOptions...)
	err = multikueue.SetupControllers(mgr, managersConfigNamespace.Name, controllerOptions...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	configuration := &config.Configuration{
		MultiKueue: &config.MultiKueue{
			DispatcherName: &dispatcherName,
		},
	}
	mgr.GetScheme().Default(configuration)
	_, err = workloaddispatcher.SetupControllers(mgr, configuration, nil)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

var _ = ginkgo.BeforeSuite(func() {
	features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DQOMultiKueueCapacityProvider, true)
	features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.SparkApplicationIntegration, true)

	ginkgo.By("reading dependency CRDs once for all clusters", func() {
		options := envtest.CRDInstallOptions{
			Paths:              append([]string{behavioral.ClusterProfileCrds}, depCRDPathsWithoutClusterProfile...),
			ErrorIfPathMissing: true,
		}
		gomega.Expect(envtest.ReadCRDFiles(&options)).To(gomega.Succeed())
		dependencyCRDs = options.CRDs
	})

	ginkgo.By("creating the clusters", func() {
		wg := sync.WaitGroup{}
		wg.Go(func() {
			defer ginkgo.GinkgoRecover()
			// pass nil setup since the manager for the manage cluster is different in some specs.
			initCluster(&managerTestCluster, nil, nil, "MutatingAdmissionPolicy=true")
		})
		wg.Go(func() {
			defer ginkgo.GinkgoRecover()
			formatter := resourceFormatterForCounterResource(worker1CounterResource)
			var schedulerCache *schdcache.Cache
			initCluster(&worker1TestCluster, managerSetupWithResourceFormatter(formatter, func(cache *schdcache.Cache) {
				schedulerCache = cache
			}), nil)
			worker1TestCluster.schedulerCache = schedulerCache
		})
		wg.Go(func() {
			defer ginkgo.GinkgoRecover()
			formatter := resourceFormatterForCounterResource(worker2CounterResource)
			var schedulerCache *schdcache.Cache
			initCluster(&worker2TestCluster, managerSetupWithResourceFormatter(formatter, func(cache *schdcache.Cache) {
				schedulerCache = cache
			}), nil)
			worker2TestCluster.schedulerCache = schedulerCache
		})
		wg.Wait()
	})

	if ginkgo.CurrentSpecReport().Failed() ||
		managerTestCluster.client == nil ||
		worker1TestCluster.client == nil ||
		worker2TestCluster.client == nil {
		return
	}

	discoveryClient, err := discovery.NewDiscoveryClientForConfig(managerTestCluster.cfg)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	managerK8sVersion, err = kubeversion.FetchServerVersion(discoveryClient)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	managersConfigNamespace = utiltesting.MakeNamespace("kueue-system")
	behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, managersConfigNamespace)

	ginkgo.By("deploying MutatingAdmissionPolicy manifests to manager cluster", func() {
		mapManifestPath := filepath.Join(behavioral.ProjectBaseDir, "config", "components", "map", "manifests.yaml")
		manifestBytes, err := os.ReadFile(mapManifestPath)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifestBytes), 4096)
		for {
			var rawObj unstructured.Unstructured
			if err := decoder.Decode(&rawObj); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
			}
			if len(rawObj.Object) == 0 {
				continue
			}
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, &rawObj)
		}
	})
})

var _ = ginkgo.AfterSuite(func() {
	managerTestCluster.stopAndTeardown()
	worker1TestCluster.stopAndTeardown()
	worker2TestCluster.stopAndTeardown()
})
