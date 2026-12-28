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
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

const maxEnvStartAttempts = 3

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	if overflow := len(b.buf) + len(p) - b.max; overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func isTransientEnvStartErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (f *Framework) newTestEnv() (*envtest.Environment, *tailBuffer) {
	ginkgo.GinkgoHelper()
	baseCrdPath := filepath.Join(behavioral.ProjectBaseDir, "config", "components", "crd", "_output")
	testEnv := &envtest.Environment{
		Scheme:                  runtime.NewScheme(),
		CRDs:                    f.DepCRDs,
		CRDDirectoryPaths:       slices.Concat(f.DepCRDPaths, []string{baseCrdPath}),
		ErrorIfCRDPathMissing:   true,
		ControlPlaneStopTimeout: 90 * time.Second,
	}
	// Keep conversion webhook type registration local to this environment so
	// independent control planes can start concurrently without mutating a shared scheme.
	err := kueue.AddToScheme(testEnv.Scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = kueuealpha.AddToScheme(testEnv.Scheme)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	if len(f.WebhookPath) > 0 {
		testEnv.WebhookInstallOptions.Paths = []string{f.WebhookPath}
	}

	if len(f.APIServerFeatureGates) > 0 {
		testEnv.ControlPlane.GetAPIServer().Configure().Append("feature-gates", strings.Join(f.APIServerFeatureGates, ","))
	}

	if len(f.APIServerRuntimeConfig) > 0 {
		testEnv.ControlPlane.GetAPIServer().Configure().Append("runtime-config", strings.Join(f.APIServerRuntimeConfig, ","))
	}

	if len(f.APIServerAdmissionPlugins) > 0 {
		testEnv.ControlPlane.GetAPIServer().Configure().Append("enable-admission-plugins", strings.Join(f.APIServerAdmissionPlugins, ","))
	}

	var apiServerErr *tailBuffer
	if level, err := strconv.Atoi(os.Getenv("API_LOG_LEVEL")); err == nil && level > 0 {
		testEnv.ControlPlane.GetAPIServer().Configure().Append("v", strconv.Itoa(level))
		testEnv.ControlPlane.GetAPIServer().Out = ginkgo.GinkgoWriter
		testEnv.ControlPlane.GetAPIServer().Err = ginkgo.GinkgoWriter
	} else if !strings.EqualFold(os.Getenv("KUBEBUILDER_ATTACH_CONTROL_PLANE_OUTPUT"), "true") {
		apiServerErr = &tailBuffer{max: 16 * 1024}
		testEnv.ControlPlane.GetAPIServer().Err = apiServerErr
	}

	return testEnv, apiServerErr
}

func (f *Framework) Init() *rest.Config {
	ginkgo.GinkgoHelper()
	f.ObservedLogs = setupLoggerGetObservedLogs()

	var cfg *rest.Config
	ginkgo.By("bootstrapping test environment", func() {
		var err error
		for attempt := 1; attempt <= maxEnvStartAttempts; attempt++ {
			var apiServerErr *tailBuffer
			f.testEnv, apiServerErr = f.newTestEnv()
			cfg, err = f.testEnv.Start()
			if err == nil {
				break
			}
			stopErr := f.testEnv.Stop()
			f.testEnv = nil
			if apiServerErr != nil {
				if stderr := strings.TrimSpace(apiServerErr.String()); stderr != "" {
					ginkgo.GinkgoLogr.Info("kube-apiserver stderr on failed bootstrap", "attempt", attempt, "stderr", stderr)
				}
			}
			if stopErr != nil {
				err = errors.Join(err, fmt.Errorf("failed to stop partially started test environment on attempt %d: %w", attempt, stopErr))
				break
			}
			if !isTransientEnvStartErr(err) || attempt == maxEnvStartAttempts {
				break
			}
			ginkgo.GinkgoLogr.Info("retrying test environment bootstrap after transient error", "attempt", attempt, "error", err)
			time.Sleep(time.Duration(attempt) * time.Second)
		}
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

		// Wait for the manager to finish starting before returning, so a manager
		// started and stopped back to back is never canceled while it still waits
		// for its caches to sync. In controller-runtime v0.25.3 canceling the
		// manager during that wait leaves runnableGroup.Start spinning without
		// returning (controller-runtime#3629), so mgr.Start never returns and
		// StopManager blocks. Elected is closed only after controller-runtime has
		// started all runnables, which happens after the cache readiness checks
		// have completed.
		startTimeout := time.NewTimer(behavioral.Timeout)
		defer startTimeout.Stop()
		select {
		case <-mgr.Elected():
		case <-done:
			gomega.Expect(mgr.Elected()).To(gomega.BeClosed(), "manager stopped before it finished starting")
		case <-ctx.Done():
			gomega.Expect(ctx.Err()).NotTo(gomega.HaveOccurred(), "context ended before the manager finished starting")
		case <-startTimeout.C:
			if ctx.Err() != nil {
				gomega.Expect(ctx.Err()).NotTo(gomega.HaveOccurred(), "context ended before the manager finished starting")
			}
			gomega.Expect(mgr.Elected()).To(gomega.BeClosed(), "manager did not finish starting within %s", behavioral.Timeout)
		}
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
		stopTimeout := time.NewTimer(behavioral.Timeout)
		defer stopTimeout.Stop()
		select {
		case <-f.managerDone:
			ginkgo.GinkgoLogr.Info("manager stopped")
		case <-ctx.Done():
			ginkgo.GinkgoLogr.Info("manager stop canceled")
		case <-stopTimeout.C:
			if ctx.Err() != nil {
				ginkgo.GinkgoLogr.Info("manager stop canceled")
				return
			}
			gomega.Expect(f.managerDone).To(gomega.BeClosed(), "manager did not stop within %s", behavioral.Timeout)
		}
	})
}

func verifyLogs(observedLogs *observer.ObservedLogs) {
	ginkgo.GinkgoHelper()
	errorOrMoreSevereLogs := observedLogs.Filter(func(le observer.LoggedEntry) bool {
		return le.Level >= zapcore.ErrorLevel
	})

	concurrentModificationErrorLogs := errorOrMoreSevereLogs.Filter(behavioral.IsLoggedEntryAConcurrentModification)

	gomega.Expect(concurrentModificationErrorLogs.TakeAll()).To(gomega.BeEmpty())
}

func (f *Framework) Teardown() {
	ginkgo.GinkgoHelper()
	if f == nil {
		return
	}
	ginkgo.By("tearing down the test environment")
	if f.cancel != nil {
		f.cancel()
	}
	if f.testEnv != nil {
		err := f.testEnv.Stop()
		f.testEnv = nil
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	}
	if f.ObservedLogs != nil {
		verifyLogs(f.ObservedLogs)
	}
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
