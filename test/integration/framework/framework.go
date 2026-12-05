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

package framework

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	kfmpi "github.com/kubeflow/mpi-operator/pkg/apis/kubeflow/v2beta1"
	sparkv1beta2 "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	kftrainer "github.com/kubeflow/trainer/v2/pkg/apis/trainer/v1alpha1"
	kftraining "github.com/kubeflow/training-operator/pkg/apis/kubeflow.org/v1"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	awv1beta2 "github.com/project-codeflare/appwrapper/api/v1beta2"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	resourcev1 "k8s.io/api/resource/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	capacitybuffer "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1beta1"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	inventoryv1alpha2 "sigs.k8s.io/cluster-inventory-api/apis/v1alpha2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	jobsetapi "sigs.k8s.io/jobset/api/jobset/v1alpha2"
	disaggregatedsetv1 "sigs.k8s.io/lws/api/disaggregatedset/v1"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

type ManagerSetup func(context.Context, manager.Manager)

type ManagerOption func(*manager.Options)

func WithNewClient(c client.NewClientFunc) ManagerOption {
	return func(o *manager.Options) {
		o.NewClient = c
	}
}

func WithNewCache(c cache.NewCacheFunc) ManagerOption {
	return func(o *manager.Options) {
		o.NewCache = c
	}
}

type Framework struct {
	// DepCRDs supplements DepCRDPaths with definitions that envtest copies before installation.
	DepCRDs                   []*apiextensionsv1.CustomResourceDefinition
	DepCRDPaths               []string
	WebhookPath               string
	APIServerFeatureGates     []string
	APIServerRuntimeConfig    []string
	APIServerAdmissionPlugins []string
	testEnv                   *envtest.Environment
	cancel                    context.CancelFunc
	scheme                    *runtime.Scheme

	managerCancel context.CancelFunc
	managerDone   <-chan struct{}

	ObservedLogs *observer.ObservedLogs
}

var setupLoggerGetObservedLogs = sync.OnceValue(func() *observer.ObservedLogs {
	logger, observedLogs := behavioral.NewTestingLoggerAndObservedLogs(ginkgo.GinkgoWriter)
	ctrl.SetLogger(logger)
	return observedLogs
})

func (f *Framework) Init() *rest.Config {
	ginkgo.GinkgoHelper()
	f.ObservedLogs = setupLoggerGetObservedLogs()

	var cfg *rest.Config
	ginkgo.By("bootstrapping test environment", func() {
		baseCrdPath := filepath.Join(behavioral.ProjectBaseDir, "config", "components", "crd", "_output")
		f.testEnv = &envtest.Environment{
			Scheme:                  runtime.NewScheme(),
			CRDs:                    f.DepCRDs,
			CRDDirectoryPaths:       append(f.DepCRDPaths, baseCrdPath),
			ErrorIfCRDPathMissing:   true,
			ControlPlaneStopTimeout: 90 * time.Second,
		}
		// Keep conversion webhook type registration local to this environment so
		// independent control planes can start concurrently without mutating a shared scheme.
		err := kueue.AddToScheme(f.testEnv.Scheme)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		err = kueuealpha.AddToScheme(f.testEnv.Scheme)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		if len(f.WebhookPath) > 0 {
			f.testEnv.WebhookInstallOptions.Paths = []string{f.WebhookPath}
		}

		if len(f.APIServerFeatureGates) > 0 {
			f.testEnv.ControlPlane.GetAPIServer().Configure().Append("feature-gates", strings.Join(f.APIServerFeatureGates, ","))
		}

		if len(f.APIServerRuntimeConfig) > 0 {
			f.testEnv.ControlPlane.GetAPIServer().Configure().Append("runtime-config", strings.Join(f.APIServerRuntimeConfig, ","))
		}

		if len(f.APIServerAdmissionPlugins) > 0 {
			f.testEnv.ControlPlane.GetAPIServer().Configure().Append("enable-admission-plugins", strings.Join(f.APIServerAdmissionPlugins, ","))
		}

		if level, err := strconv.Atoi(os.Getenv("API_LOG_LEVEL")); err == nil && level > 0 {
			f.testEnv.ControlPlane.GetAPIServer().Configure().Append("v", strconv.Itoa(level))
			f.testEnv.ControlPlane.GetAPIServer().Out = ginkgo.GinkgoWriter
			f.testEnv.ControlPlane.GetAPIServer().Err = ginkgo.GinkgoWriter
		}

		cfg, err = f.testEnv.Start()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(cfg).NotTo(gomega.BeNil())
	})
	f.scheme = runtime.NewScheme()
	gomega.Expect(clientgoscheme.AddToScheme(f.scheme)).NotTo(gomega.HaveOccurred())
	return cfg
}

func (f *Framework) SetupClient(cfg *rest.Config) (context.Context, client.WithWatch) {
	ginkgo.GinkgoHelper()
	err := config.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = kueue.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = kueuealpha.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = awv1beta2.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = kfmpi.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = rayv1.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = jobsetapi.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = kftraining.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = autoscaling.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = capacitybuffer.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = kftrainer.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = resourcev1.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = inventoryv1alpha2.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = leaderworkersetv1.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = disaggregatedsetv1.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	err = sparkv1beta2.AddToScheme(f.scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	k8sClient, err := client.NewWithWatch(cfg, client.Options{Scheme: f.scheme})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(k8sClient).NotTo(gomega.BeNil())

	ctx, cancel := context.WithCancel(ginkgo.GinkgoT().Context())
	f.cancel = cancel

	return ctx, k8sClient
}

func (f *Framework) StartManager(ctx context.Context, cfg *rest.Config, managerSetup ManagerSetup, opts ...ManagerOption) {
	ginkgo.GinkgoHelper()
	ginkgo.By("starting the manager", func() {
		webhookInstallOptions := &f.testEnv.WebhookInstallOptions
		mgrOptions := manager.Options{
			Scheme: f.scheme,
			Metrics: metricsserver.Options{
				BindAddress: "0", // disable metrics to avoid conflicts between packages.
			},
			WebhookServer: webhook.NewServer(
				webhook.Options{
					Host:    webhookInstallOptions.LocalServingHost,
					Port:    webhookInstallOptions.LocalServingPort,
					CertDir: webhookInstallOptions.LocalServingCertDir,
				}),
			Controller: crconfig.Controller{
				SkipNameValidation: new(true),
			},
		}
		for _, opt := range opts {
			opt(&mgrOptions)
		}
		mgr, err := ctrl.NewManager(cfg, mgrOptions)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to create manager")

		managerCtx, managerCancel := context.WithCancel(ctx)
		managerSetup(managerCtx, mgr)

		done := make(chan struct{})

		f.managerCancel = managerCancel
		f.managerDone = done

		go func() {
			defer close(done)
			defer ginkgo.GinkgoRecover()
			err := mgr.Start(managerCtx)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to run manager")
		}()

		// wait for the webhook server to get ready
		dialer := &net.Dialer{Timeout: time.Second}
		addrPort := fmt.Sprintf("%s:%d", webhookInstallOptions.LocalServingHost, webhookInstallOptions.LocalServingPort)
		gomega.Eventually(func(g gomega.Gomega) {
			conn, err := tls.DialWithDialer(dialer, "tcp", addrPort, &tls.Config{InsecureSkipVerify: true})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			conn.Close()
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})
}

// StartManagerForSpec starts the manager and stops it when the current spec ends.
// It registers the stop before starting, so a failed setup still stops the manager,
// and the stop runs after AfterEach, so the manager is running while resources are deleted.
func (f *Framework) StartManagerForSpec(ctx context.Context, cfg *rest.Config, managerSetup ManagerSetup, opts ...ManagerOption) {
	ginkgo.GinkgoHelper()
	ginkgo.DeferCleanup(f.StopManager, ctx)
	f.StartManager(ctx, cfg, managerSetup, opts...)
}

func (f *Framework) StopManager(ctx context.Context) {
	ginkgo.GinkgoHelper()
	ginkgo.By("stopping the manager", func() {
		if f.managerCancel == nil {
			return
		}

		f.managerCancel()
		select {
		case <-f.managerDone:
			ginkgo.GinkgoLogr.Info("manager stopped")
		case <-ctx.Done():
			ginkgo.GinkgoLogr.Info("manager stop canceled")
		}
	})
}

func verifyLogs(observedLogs *observer.ObservedLogs) {
	ginkgo.GinkgoHelper()
	errorOrMoreSevereLogs := slices.DeleteFunc(observedLogs.TakeAll(), func(le observer.LoggedEntry) bool {
		return le.Level < zapcore.ErrorLevel ||
			behavioral.IsLoggedEntryAConcurrentModification(le) ||
			isExpectedIntegrationErrorLog(le)
	})

	gomega.Expect(errorOrMoreSevereLogs).To(gomega.BeEmpty())
}

func isExpectedIntegrationErrorLog(le observer.LoggedEntry) bool {
	errLog := loggedEntryErrorString(le)
	switch {
	case le.Message == "Failed to get LocalQueue for metrics" && strings.Contains(errLog, "queue not found"):
		return true
	case le.Message == "Updating workload in cache" && strings.Contains(errLog, "cluster queue not found"):
		return true
	case le.Message == "Failed getting ancestors for cohort" && strings.Contains(errLog, "cohort has a cycle"):
		return true
	case (le.Message == "Failed to deactivate variants" || le.Message == "Reconciler error") &&
		strings.Contains(errLog, "workloads.kueue.x-k8s.io") &&
		strings.Contains(errLog, "not found"):
		return true
	case (strings.HasPrefix(le.Message, "Failed to process DRA") || le.Message == "Reconciler error") &&
		strings.Contains(errLog, "ResourceClaimTemplate.resource.k8s.io") &&
		strings.Contains(errLog, "not found"):
		return true
	case le.LoggerName == "multikueue-multikueuecluster-reconciler" && le.Message == "Reconciler error" &&
		le.ContextMap()["name"] == "testing-cluster-secret-config" &&
		errLog == `failed to update MultiKueueCluster status: multikueueclusters.kueue.x-k8s.io "testing-cluster-secret-config" not found after failing to load client config: Secret "testing-secret" not found`:
		return true
	case le.LoggerName == "multikueue-multikueuecluster-reconciler" &&
		strings.Contains(errLog, "kubeconfig path is not under the allowed prefix"):
		context := le.ContextMap()
		for _, name := range []string{"testing-cluster-invalid-path", "testing-cluster-relative", "testing-cluster-traversal"} {
			switch le.Message {
			case "loading client config failed":
				if context["name"] == name {
					return true
				}
			case "Reconciler error":
				if context["name"] == name && strings.HasPrefix(errLog, "failed to load client config, reason: BadKubeConfig, error: kubeconfig path is not under the allowed prefix") {
					return true
				}
			case "Rejecting FS watch for invalid path":
				if reflect.DeepEqual(context["multiKueueCluster"], klog.KRef("", name).MarshalLog()) {
					return true
				}
			}
		}
		return false
	case (le.Message == "loading client config failed" || le.Message == "Reconciler error") &&
		(strings.Contains(errLog, "ClusterProfile.multicluster.x-k8s.io") && strings.Contains(errLog, "not found") ||
			strings.Contains(errLog, "failed to load client config, reason: BadClusterProfile") ||
			strings.Contains(errLog, "no access provider configured")):
		return true
	case le.Message == "Reconciler error" &&
		strings.Contains(errLog, "Job.batch") &&
		strings.Contains(errLog, "not found"):
		return true
	case le.Message == "Could not wait for Cache to sync" && strings.Contains(errLog, "cache did not sync"):
		return true
	case le.Message == "error received after stop sequence was engaged" && strings.Contains(errLog, "failed waiting for"):
		return true
	default:
		return false
	}
}

func loggedEntryErrorString(le observer.LoggedEntry) string {
	errValue, ok := le.ContextMap()["error"]
	if !ok {
		return ""
	}
	return fmt.Sprint(errValue)
}

func (f *Framework) Teardown() {
	ginkgo.GinkgoHelper()
	ginkgo.By("tearing down the test environment")
	if f.cancel != nil {
		f.cancel()
	}
	err := f.testEnv.Stop()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	verifyLogs(f.ObservedLogs)
}

var (
	// SlowSpec label used to decorate test specs that take a long time to be run and
	// should be skipped in PR builds
	//
	// Initial list base on:
	//  curl https://storage.googleapis.com/kubernetes-jenkins/pr-logs/pull/kubernetes-sigs_kueue/3054/pull-kueue-test-integration-main/1836045641336229888/artifacts/integration-top.yaml \
	// | yq '.[] | select(.name != "") | .f.duration = .duration | .f.name = .name | .f.suite=.suite | .f | [] + .' | yq '.[0:30]' -oc
	//
	// taking the item which run for more than 5 sec
	SlowSpec = ginkgo.Label("slow")

	// RedundantSpec label used to decorate test specs that largely cover generic code covered by other specs also. (eg. Kubeflow jobs)
	RedundantSpec = ginkgo.Label("Redundant")
)
