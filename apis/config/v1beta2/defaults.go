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

package v1beta2

import (
	"cmp"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	configv1alpha1 "k8s.io/component-base/config/v1alpha1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/kueue/pkg/features"
)

const (
	DefaultNamespace                                       = "kueue-system"
	DefaultWebhookServiceName                              = "kueue-webhook-service"
	DefaultWebhookSecretName                               = "kueue-webhook-server-cert"
	DefaultWebhookPort                                     = 9443
	DefaultWebhookCertDir                                  = "/tmp/k8s-webhook-server/serving-certs"
	DefaultHealthProbeBindAddress                          = ":8081"
	DefaultMetricsBindAddress                              = ":8443"
	DefaultLeaderElectionID                                = "c1f6bfd2.kueue.x-k8s.io"
	DefaultLeaderElectionLeaseDuration                     = 15 * time.Second
	DefaultLeaderElectionRenewDeadline                     = 10 * time.Second
	DefaultLeaderElectionRetryPeriod                       = 2 * time.Second
	DefaultClientConnectionQPS                     float32 = 1000.0
	DefaultClientConnectionBurst                   int32   = 1000
	defaultJobFrameworkName                                = "batch/job"
	DefaultMultiKueueGCInterval                            = time.Minute
	DefaultWaitForPodsReadyTimeout                         = 30 * time.Minute
	DefaultMultiKueueOrigin                                = "multikueue"
	DefaultMultiKueueWorkerLostTimeout                     = 15 * time.Minute
	DefaultRequeuingBackoffBaseSeconds                     = 60
	DefaultRequeuingBackoffMaxSeconds                      = 3600
	DefaultResourceTransformationStrategy                  = Retain
	DefaultVisibilityBindPort                              = 8082
	DefaultCustomMetricLabelSourceKind                     = SourceKindClusterQueue
	DefaultMaxTimeoutOnWorkload                            = 2 * time.Hour
	DefaultInadmissibleWorkloadRequeuerBatchPeriod         = time.Second
	DefaultKubeSchedulerConfigMapKey                       = "config.yaml"
)

// Must match resourcelock.LeasesResourceLock. Keep it local so API documentation
// generation does not load the Kubernetes clients.
const defaultLeaderElectionResourceLock = "leases"

func getOperatorNamespace() string {
	if data, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		if ns := strings.TrimSpace(string(data)); len(ns) > 0 {
			return ns
		}
	}
	return DefaultNamespace
}

// SetDefaults_Configuration sets default values for ComponentConfig.
//
//nolint:revive // format required by generated code for defaulting
func SetDefaults_Configuration(cfg *Configuration) {
	cfg.Namespace = cmp.Or(cfg.Namespace, new(getOperatorNamespace()))
	cfg.Webhook.Port = cmp.Or(cfg.Webhook.Port, new(DefaultWebhookPort))
	cfg.Webhook.CertDir = cmp.Or(cfg.Webhook.CertDir, DefaultWebhookCertDir)
	if features.Enabled(features.MetricsAccessControl) && cfg.Metrics.AccessControlMode == nil {
		cfg.Metrics.AccessControlMode = new(MetricsAccessControlModeDelegated)
	}
	cfg.Metrics.BindAddress = cmp.Or(cfg.Metrics.BindAddress, DefaultMetricsBindAddress)
	cfg.Health.HealthProbeBindAddress = cmp.Or(cfg.Health.HealthProbeBindAddress, DefaultHealthProbeBindAddress)
	cfg.LeaderElection = cmp.Or(cfg.LeaderElection, &configv1alpha1.LeaderElectionConfiguration{})
	cfg.LeaderElection.ResourceName = cmp.Or(cfg.LeaderElection.ResourceName, DefaultLeaderElectionID)

	cfg.Metrics.LocalQueueMetrics = cmp.Or(cfg.Metrics.LocalQueueMetrics, &LocalQueueMetrics{Enable: true})

	// Default to Lease as component-base still defaults to endpoint resources
	// until core components migrate to using Leases. See k/k #80289 for more details.
	cfg.LeaderElection.ResourceLock = cmp.Or(cfg.LeaderElection.ResourceLock, defaultLeaderElectionResourceLock)

	// Use the default LeaderElectionConfiguration options
	configv1alpha1.RecommendedDefaultLeaderElectionConfiguration(cfg.LeaderElection)

	cfg.InternalCertManagement = cmp.Or(cfg.InternalCertManagement, &InternalCertManagement{})
	cfg.InternalCertManagement.Enable = cmp.Or(cfg.InternalCertManagement.Enable, new(true))
	if *cfg.InternalCertManagement.Enable {
		cfg.InternalCertManagement.WebhookServiceName = cmp.Or(cfg.InternalCertManagement.WebhookServiceName, new(DefaultWebhookServiceName))
		cfg.InternalCertManagement.WebhookSecretName = cmp.Or(cfg.InternalCertManagement.WebhookSecretName, new(DefaultWebhookSecretName))
	}

	cfg.ClientConnection = cmp.Or(cfg.ClientConnection, &ClientConnection{})
	cfg.ClientConnection.QPS = cmp.Or(cfg.ClientConnection.QPS, new(DefaultClientConnectionQPS))
	cfg.ClientConnection.Burst = cmp.Or(cfg.ClientConnection.Burst, new(DefaultClientConnectionBurst))

	cfg.WaitForPodsReady = cmp.Or(
		cfg.WaitForPodsReady,
		&WaitForPodsReady{},
	)

	if cfg.WaitForPodsReady.Timeout.Duration == 0 {
		cfg.WaitForPodsReady.Timeout = metav1.Duration{
			Duration: DefaultWaitForPodsReadyTimeout,
		}
	}

	if cfg.WaitForPodsReady != nil {
		cfg.WaitForPodsReady.BlockAdmission = cmp.Or(cfg.WaitForPodsReady.BlockAdmission, new(false))
		cfg.WaitForPodsReady.RecoveryTimeout = cmp.Or(cfg.WaitForPodsReady.RecoveryTimeout, &cfg.WaitForPodsReady.Timeout)
		cfg.WaitForPodsReady.RequeuingStrategy = cmp.Or(cfg.WaitForPodsReady.RequeuingStrategy, &RequeuingStrategy{})
		cfg.WaitForPodsReady.RequeuingStrategy.Timestamp = cmp.Or(cfg.WaitForPodsReady.RequeuingStrategy.Timestamp, new(EvictionTimestamp))
		cfg.WaitForPodsReady.RequeuingStrategy.BackoffBaseSeconds = cmp.Or(cfg.WaitForPodsReady.RequeuingStrategy.BackoffBaseSeconds, new(int32(DefaultRequeuingBackoffBaseSeconds)))
		cfg.WaitForPodsReady.RequeuingStrategy.BackoffMaxSeconds = cmp.Or(cfg.WaitForPodsReady.RequeuingStrategy.BackoffMaxSeconds, new(int32(DefaultRequeuingBackoffMaxSeconds)))
		cfg.WaitForPodsReady.MaxTimeoutOnWorkload = cmp.Or(cfg.WaitForPodsReady.MaxTimeoutOnWorkload, &metav1.Duration{Duration: DefaultMaxTimeoutOnWorkload})
	}

	cfg.Integrations = cmp.Or(cfg.Integrations, &Integrations{})
	if len(cfg.Integrations.Frameworks) == 0 {
		cfg.Integrations.Frameworks = []string{defaultJobFrameworkName}
	}

	cfg.ManagedJobsNamespaceSelector = cmp.Or(cfg.ManagedJobsNamespaceSelector, &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      corev1.LabelMetadataName,
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"kube-system", *cfg.Namespace},
			},
		},
	})

	cfg.MultiKueue = cmp.Or(cfg.MultiKueue, &MultiKueue{})
	cfg.MultiKueue.GCInterval = cmp.Or(cfg.MultiKueue.GCInterval, &metav1.Duration{Duration: DefaultMultiKueueGCInterval})
	cfg.MultiKueue.Origin = new(cmp.Or(ptr.Deref(cfg.MultiKueue.Origin, ""), DefaultMultiKueueOrigin))
	cfg.MultiKueue.WorkerLostTimeout = cmp.Or(cfg.MultiKueue.WorkerLostTimeout, &metav1.Duration{Duration: DefaultMultiKueueWorkerLostTimeout})
	cfg.MultiKueue.DispatcherName = cmp.Or(cfg.MultiKueue.DispatcherName, new(MultiKueueDispatcherModeAllAtOnce))

	if ptr.Deref(cfg.MultiKueue.DispatcherName, "") == MultiKueueDispatcherModeIncremental {
		cfg.MultiKueue.IncrementalDispatcherConfig = cmp.Or(cfg.MultiKueue.IncrementalDispatcherConfig, &IncrementalDispatcherConfig{})
		cfg.MultiKueue.IncrementalDispatcherConfig.StepSize = cmp.Or(cfg.MultiKueue.IncrementalDispatcherConfig.StepSize, new(int32(3)))
	}

	if afs := cfg.AdmissionFairSharing; afs != nil {
		afs.UsageSamplingInterval.Duration = cmp.Or(afs.UsageSamplingInterval.Duration, 5*time.Minute)
	}
	if features.Enabled(features.ConfigurableInadmissibleWorkloadRequeuer) {
		cfg.InadmissibleWorkloadRequeuer = cmp.Or(cfg.InadmissibleWorkloadRequeuer, &InadmissibleWorkloadRequeuer{})
		cfg.InadmissibleWorkloadRequeuer.BatchPeriod = cmp.Or(cfg.InadmissibleWorkloadRequeuer.BatchPeriod, &metav1.Duration{Duration: DefaultInadmissibleWorkloadRequeuerBatchPeriod})
	}
	cfg.VisibilityServer = cmp.Or(cfg.VisibilityServer, &VisibilityServerConfiguration{})
	cfg.VisibilityServer.BindPort = cmp.Or(cfg.VisibilityServer.BindPort, new(int32(DefaultVisibilityBindPort)))

	if cfg.Resources != nil {
		for idx := range cfg.Resources.Transformations {
			cfg.Resources.Transformations[idx].Strategy = new(cmp.Or(ptr.Deref(cfg.Resources.Transformations[idx].Strategy, ""), DefaultResourceTransformationStrategy))
		}
	}

	if cfg.KubeScheduler != nil && cfg.KubeScheduler.ConfigMap != nil {
		cfg.KubeScheduler.ConfigMap.Namespace = cmp.Or(cfg.KubeScheduler.ConfigMap.Namespace, *cfg.Namespace)
		cfg.KubeScheduler.ConfigMap.Key = cmp.Or(cfg.KubeScheduler.ConfigMap.Key, DefaultKubeSchedulerConfigMapKey)
	}
}
