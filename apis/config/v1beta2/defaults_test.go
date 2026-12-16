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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	componentconfigv1alpha1 "k8s.io/component-base/config/v1alpha1"
	"k8s.io/component-base/featuregate"

	"sigs.k8s.io/kueue/pkg/features"
)

const (
	overwriteNamespace                           = "kueue-tenant-a"
	overwriteWebhookPort                         = 9444
	overwriteWebhookCertDir                      = "/tmp/test"
	overwriteMetricBindAddress                   = ":38081"
	overwriteHealthProbeBindAddress              = ":38080"
	overwriteLeaderElectionID                    = "foo.kueue.x-k8s.io"
	expectedDefaultClientConnectionQPS   float32 = 1000.0
	expectedDefaultClientConnectionBurst int32   = 1000
)

func TestSetDefaults_Configuration(t *testing.T) {
	defaultCtrlManagerConfigurationSpec := ControllerManager{
		LeaderElection: &componentconfigv1alpha1.LeaderElectionConfiguration{
			LeaderElect:   new(true),
			LeaseDuration: metav1.Duration{Duration: DefaultLeaderElectionLeaseDuration},
			RenewDeadline: metav1.Duration{Duration: DefaultLeaderElectionRenewDeadline},
			RetryPeriod:   metav1.Duration{Duration: DefaultLeaderElectionRetryPeriod},
			ResourceLock:  resourcelock.LeasesResourceLock,
			ResourceName:  "c1f6bfd2.kueue.x-k8s.io",
		},
		Webhook: ControllerWebhook{
			Port:    new(DefaultWebhookPort),
			CertDir: DefaultWebhookCertDir,
		},
		Metrics: ControllerMetrics{
			BindAddress: DefaultMetricsBindAddress,
			LocalQueueMetrics: &LocalQueueMetrics{
				Enable: true,
			},
		},
		Health: ControllerHealth{
			HealthProbeBindAddress: DefaultHealthProbeBindAddress,
		},
	}
	defaultClientConnection := &ClientConnection{
		QPS:   new(expectedDefaultClientConnectionQPS),
		Burst: new(expectedDefaultClientConnectionBurst),
	}
	defaultIntegrations := &Integrations{
		Frameworks: []string{defaultJobFrameworkName},
	}
	defaultManagedJobsNamespaceSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      corev1.LabelMetadataName,
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"kube-system", "kueue-system"},
			},
		},
	}

	overwriteNamespaceIntegrations := &Integrations{
		Frameworks: []string{defaultJobFrameworkName},
	}

	overwriteNamespaceSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{
				Key:      corev1.LabelMetadataName,
				Operator: metav1.LabelSelectorOpNotIn,
				Values:   []string{"kube-system", overwriteNamespace},
			},
		},
	}

	defaultMultiKueue := &MultiKueue{
		GCInterval:        &metav1.Duration{Duration: DefaultMultiKueueGCInterval},
		Origin:            new(DefaultMultiKueueOrigin),
		WorkerLostTimeout: &metav1.Duration{Duration: DefaultMultiKueueWorkerLostTimeout},
		DispatcherName:    new(MultiKueueDispatcherModeAllAtOnce),
	}

	defaultVisibilityServer := &VisibilityServerConfiguration{
		BindPort: new(int32(8082)),
	}
	defaultWaitForPodsReady := &WaitForPodsReady{
		Timeout: metav1.Duration{
			Duration: 30 * time.Minute,
		},
		BlockAdmission: new(false),
		RecoveryTimeout: &metav1.Duration{
			Duration: 30 * time.Minute,
		},
		MaxTimeoutOnWorkload: &metav1.Duration{
			Duration: DefaultMaxTimeoutOnWorkload,
		},
		RequeuingStrategy: &RequeuingStrategy{
			Timestamp:          new(EvictionTimestamp),
			BackoffBaseSeconds: new(int32(DefaultRequeuingBackoffBaseSeconds)),
			BackoffMaxSeconds:  new(int32(DefaultRequeuingBackoffMaxSeconds)),
		},
	}

	defaultInadmissibleWorkloadRequeuer := &InadmissibleWorkloadRequeuer{
		BatchPeriod: &metav1.Duration{Duration: DefaultInadmissibleWorkloadRequeuerBatchPeriod},
	}

	podsReadyTimeoutOverwrite := metav1.Duration{Duration: time.Minute}
	customTimeout := metav1.Duration{Duration: 5 * time.Minute}

	testCases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		original     *Configuration
		want         *Configuration
	}{
		"defaulting namespace": {
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"defaulting ControllerManager": {
			original: &Configuration{
				LeaderElection: &componentconfigv1alpha1.LeaderElectionConfiguration{
					LeaderElect: new(true),
				},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
			},
			want: &Configuration{
				Namespace: new(DefaultNamespace),
				Webhook: ControllerWebhook{
					Port:    new(DefaultWebhookPort),
					CertDir: DefaultWebhookCertDir,
				},
				Metrics: ControllerMetrics{
					BindAddress: DefaultMetricsBindAddress,
					LocalQueueMetrics: &LocalQueueMetrics{
						Enable: true,
					},
				},
				Health: ControllerHealth{
					HealthProbeBindAddress: DefaultHealthProbeBindAddress,
				},
				LeaderElection: &componentconfigv1alpha1.LeaderElectionConfiguration{
					LeaderElect:   new(true),
					LeaseDuration: metav1.Duration{Duration: DefaultLeaderElectionLeaseDuration},
					RenewDeadline: metav1.Duration{Duration: DefaultLeaderElectionRenewDeadline},
					RetryPeriod:   metav1.Duration{Duration: DefaultLeaderElectionRetryPeriod},
					ResourceLock:  "leases",
					ResourceName:  DefaultLeaderElectionID,
				},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"should not default ControllerManager": {
			original: &Configuration{
				Webhook: ControllerWebhook{
					Port:    new(overwriteWebhookPort),
					CertDir: overwriteWebhookCertDir,
				},
				Metrics: ControllerMetrics{
					AccessControlMode: new(MetricsAccessControlModeNone),
					BindAddress:       overwriteMetricBindAddress,
					LocalQueueMetrics: &LocalQueueMetrics{
						Enable: false,
					},
				},
				Health: ControllerHealth{
					HealthProbeBindAddress: overwriteHealthProbeBindAddress,
				},
				LeaderElection: &componentconfigv1alpha1.LeaderElectionConfiguration{
					LeaderElect:   new(true),
					LeaseDuration: metav1.Duration{Duration: DefaultLeaderElectionLeaseDuration},
					RenewDeadline: metav1.Duration{Duration: DefaultLeaderElectionRenewDeadline},
					RetryPeriod:   metav1.Duration{Duration: DefaultLeaderElectionRetryPeriod},
					ResourceLock:  "leases",
					ResourceName:  overwriteLeaderElectionID,
				},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				Integrations:     defaultIntegrations,
				VisibilityServer: defaultVisibilityServer,
			},
			want: &Configuration{
				Namespace: new(DefaultNamespace),
				Webhook: ControllerWebhook{
					Port:    new(overwriteWebhookPort),
					CertDir: overwriteWebhookCertDir,
				},
				Metrics: ControllerMetrics{
					AccessControlMode: new(MetricsAccessControlModeNone),
					BindAddress:       overwriteMetricBindAddress,
					LocalQueueMetrics: &LocalQueueMetrics{
						Enable: false,
					},
				},
				Health: ControllerHealth{
					HealthProbeBindAddress: overwriteHealthProbeBindAddress,
				},
				LeaderElection: &componentconfigv1alpha1.LeaderElectionConfiguration{
					LeaderElect:   new(true),
					LeaseDuration: metav1.Duration{Duration: DefaultLeaderElectionLeaseDuration},
					RenewDeadline: metav1.Duration{Duration: DefaultLeaderElectionRenewDeadline},
					RetryPeriod:   metav1.Duration{Duration: DefaultLeaderElectionRetryPeriod},
					ResourceLock:  "leases",
					ResourceName:  overwriteLeaderElectionID,
				},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"should not set LeaderElectionID": {
			original: &Configuration{
				LeaderElection: &componentconfigv1alpha1.LeaderElectionConfiguration{
					LeaderElect: new(false),
				},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
			},
			want: &Configuration{
				Namespace: new(DefaultNamespace),
				Webhook: ControllerWebhook{
					Port:    new(DefaultWebhookPort),
					CertDir: DefaultWebhookCertDir,
				},
				Metrics: ControllerMetrics{
					BindAddress: DefaultMetricsBindAddress,
					LocalQueueMetrics: &LocalQueueMetrics{
						Enable: true,
					},
				},
				Health: ControllerHealth{
					HealthProbeBindAddress: DefaultHealthProbeBindAddress,
				},
				LeaderElection: &componentconfigv1alpha1.LeaderElectionConfiguration{
					LeaderElect:   new(false),
					LeaseDuration: metav1.Duration{Duration: DefaultLeaderElectionLeaseDuration},
					RenewDeadline: metav1.Duration{Duration: DefaultLeaderElectionRenewDeadline},
					RetryPeriod:   metav1.Duration{Duration: DefaultLeaderElectionRetryPeriod},
					ResourceLock:  "leases",
					ResourceName:  "c1f6bfd2.kueue.x-k8s.io",
				},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"defaulting InternalCertManagement": {
			original: &Configuration{
				Namespace: new(overwriteNamespace),
			},
			want: &Configuration{
				Namespace:         new(overwriteNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable:             new(true),
					WebhookServiceName: new(DefaultWebhookServiceName),
					WebhookSecretName:  new(DefaultWebhookSecretName),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 overwriteNamespaceIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: overwriteNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"should not default InternalCertManagement": {
			original: &Configuration{
				Namespace: new(overwriteNamespace),
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
			},
			want: &Configuration{
				Namespace:         new(overwriteNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 overwriteNamespaceIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: overwriteNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"should not default values in custom ClientConnection": {
			original: &Configuration{
				Namespace: new(overwriteNamespace),
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection: &ClientConnection{
					QPS:   new(float32(123.0)),
					Burst: new(int32(456)),
				},
			},
			want: &Configuration{
				Namespace:         new(overwriteNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection: &ClientConnection{
					QPS:   new(float32(123.0)),
					Burst: new(int32(456)),
				},
				Integrations:                 overwriteNamespaceIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: overwriteNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"should not default zero values in custom ClientConnection": {
			original: &Configuration{
				ClientConnection: &ClientConnection{
					QPS:   new(float32(0)),
					Burst: new(int32(0)),
				},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection: &ClientConnection{
					QPS:   new(float32(0)),
					Burst: new(int32(0)),
				},
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"should default empty custom ClientConnection": {
			original: &Configuration{
				Namespace: new(overwriteNamespace),
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection: &ClientConnection{},
			},
			want: &Configuration{
				Namespace:         new(overwriteNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 overwriteNamespaceIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: overwriteNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"defaulting waitForPodsReady values": {
			original: &Configuration{
				WaitForPodsReady: &WaitForPodsReady{},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
			},
			want: &Configuration{
				WaitForPodsReady: &WaitForPodsReady{
					Timeout: metav1.Duration{
						Duration: 30 * time.Minute,
					},
					BlockAdmission: new(false),
					RecoveryTimeout: &metav1.Duration{
						Duration: 30 * time.Minute,
					},
					MaxTimeoutOnWorkload: &metav1.Duration{
						Duration: DefaultMaxTimeoutOnWorkload,
					},
					RequeuingStrategy: &RequeuingStrategy{
						Timestamp:          new(EvictionTimestamp),
						BackoffBaseSeconds: new(int32(DefaultRequeuingBackoffBaseSeconds)),
						BackoffMaxSeconds:  new(int32(DefaultRequeuingBackoffMaxSeconds)),
					},
				},
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
			},
		},
		"defaulting waitForPodsReady recoveryTimeout to timeout": {
			original: &Configuration{
				WaitForPodsReady: &WaitForPodsReady{
					Timeout: customTimeout,
				},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
			},
			want: &Configuration{
				WaitForPodsReady: &WaitForPodsReady{
					Timeout:         customTimeout,
					BlockAdmission:  new(false),
					RecoveryTimeout: &customTimeout,
					MaxTimeoutOnWorkload: &metav1.Duration{
						Duration: DefaultMaxTimeoutOnWorkload,
					},
					RequeuingStrategy: &RequeuingStrategy{
						Timestamp:          new(EvictionTimestamp),
						BackoffBaseSeconds: new(int32(DefaultRequeuingBackoffBaseSeconds)),
						BackoffMaxSeconds:  new(int32(DefaultRequeuingBackoffMaxSeconds)),
					},
				},
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
			},
		},
		"respecting provided waitForPodsReady values": {
			original: &Configuration{
				WaitForPodsReady: &WaitForPodsReady{
					Timeout: podsReadyTimeoutOverwrite,
					MaxTimeoutOnWorkload: &metav1.Duration{
						Duration: 1 * time.Hour,
					},
					RequeuingStrategy: &RequeuingStrategy{
						Timestamp:          new(CreationTimestamp),
						BackoffBaseSeconds: new(int32(63)),
						BackoffMaxSeconds:  new(int32(1800)),
					},
					RecoveryTimeout:    &metav1.Duration{Duration: time.Minute},
					UnscheduledTimeout: &metav1.Duration{Duration: 30 * time.Second},
				},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
			},
			want: &Configuration{
				WaitForPodsReady: &WaitForPodsReady{
					BlockAdmission:     new(false),
					Timeout:            podsReadyTimeoutOverwrite,
					RecoveryTimeout:    &metav1.Duration{Duration: time.Minute},
					UnscheduledTimeout: &metav1.Duration{Duration: 30 * time.Second},
					MaxTimeoutOnWorkload: &metav1.Duration{
						Duration: 1 * time.Hour,
					},
					RequeuingStrategy: &RequeuingStrategy{
						Timestamp:          new(CreationTimestamp),
						BackoffBaseSeconds: new(int32(63)),
						BackoffMaxSeconds:  new(int32(1800)),
					},
				},
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
			},
		},
		"disabling waitForPodsReady recoveryTimeout with zero value": {
			original: &Configuration{
				WaitForPodsReady: &WaitForPodsReady{
					Timeout:         customTimeout,
					RecoveryTimeout: &metav1.Duration{Duration: 0},
				},
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
			},
			want: &Configuration{
				WaitForPodsReady: &WaitForPodsReady{
					Timeout:         customTimeout,
					BlockAdmission:  new(false),
					RecoveryTimeout: &metav1.Duration{Duration: 0},
					MaxTimeoutOnWorkload: &metav1.Duration{
						Duration: DefaultMaxTimeoutOnWorkload,
					},
					RequeuingStrategy: &RequeuingStrategy{
						Timestamp:          new(EvictionTimestamp),
						BackoffBaseSeconds: new(int32(DefaultRequeuingBackoffBaseSeconds)),
						BackoffMaxSeconds:  new(int32(DefaultRequeuingBackoffMaxSeconds)),
					},
				},
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
			},
		},
		"integrations": {
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				Integrations: &Integrations{
					Frameworks: []string{"a", "b"},
				},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection: defaultClientConnection,
				Integrations: &Integrations{
					Frameworks: []string{"a", "b"},
				},
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"multiKueue": {
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				MultiKueue: &MultiKueue{
					GCInterval:        &metav1.Duration{Duration: time.Second},
					Origin:            new("multikueue-manager1"),
					WorkerLostTimeout: &metav1.Duration{Duration: time.Minute},
					DispatcherName:    new(MultiKueueDispatcherModeIncremental),
				},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection: defaultClientConnection,
				Integrations:     defaultIntegrations,
				MultiKueue: &MultiKueue{
					GCInterval:        &metav1.Duration{Duration: time.Second},
					Origin:            new("multikueue-manager1"),
					WorkerLostTimeout: &metav1.Duration{Duration: time.Minute},
					DispatcherName:    new(MultiKueueDispatcherModeIncremental),
					IncrementalDispatcherConfig: &IncrementalDispatcherConfig{
						StepSize: new(int32(3)),
					},
				},
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"multiKueue origin is an empty value": {
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				MultiKueue: &MultiKueue{
					GCInterval:        &metav1.Duration{Duration: time.Second},
					Origin:            new(""),
					WorkerLostTimeout: &metav1.Duration{Duration: time.Minute},
					DispatcherName:    defaultMultiKueue.DispatcherName,
				},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection: defaultClientConnection,
				Integrations:     defaultIntegrations,
				MultiKueue: &MultiKueue{
					GCInterval:        &metav1.Duration{Duration: time.Second},
					Origin:            new(DefaultMultiKueueOrigin),
					WorkerLostTimeout: &metav1.Duration{Duration: time.Minute},
					DispatcherName:    defaultMultiKueue.DispatcherName,
				},
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"multiKueue GCInterval 0": {
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				MultiKueue: &MultiKueue{
					GCInterval: &metav1.Duration{},
					Origin:     new("multikueue-manager1"),
				},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection: defaultClientConnection,
				Integrations:     defaultIntegrations,
				MultiKueue: &MultiKueue{
					GCInterval:        &metav1.Duration{},
					Origin:            new("multikueue-manager1"),
					WorkerLostTimeout: &metav1.Duration{Duration: 15 * time.Minute},
					DispatcherName:    defaultMultiKueue.DispatcherName,
				},
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"set object retention policy for workloads": {
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ObjectRetentionPolicies: &ObjectRetentionPolicies{
					Workloads: &WorkloadRetentionPolicy{
						AfterFinished:           &metav1.Duration{Duration: 30 * time.Minute},
						AfterDeactivatedByKueue: &metav1.Duration{Duration: 30 * time.Minute},
					},
				},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				ObjectRetentionPolicies: &ObjectRetentionPolicies{
					Workloads: &WorkloadRetentionPolicy{
						AfterFinished:           &metav1.Duration{Duration: 30 * time.Minute},
						AfterDeactivatedByKueue: &metav1.Duration{Duration: 30 * time.Minute},
					},
				},
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"resources.transformations strategy": {
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				Resources: &Resources{
					Transformations: []ResourceTransformation{
						{Input: corev1.ResourceCPU},
						{Input: corev1.ResourceMemory, Strategy: new(Replace)},
						{Input: corev1.ResourceEphemeralStorage, Strategy: new(ResourceTransformationStrategy(""))},
					},
				},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				Resources: &Resources{
					Transformations: []ResourceTransformation{
						{Input: corev1.ResourceCPU, Strategy: new(DefaultResourceTransformationStrategy)},
						{Input: corev1.ResourceMemory, Strategy: new(Replace)},
						{Input: corev1.ResourceEphemeralStorage, Strategy: new(DefaultResourceTransformationStrategy)},
					},
				},
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"not defaulting inadmissibleWorkloadRequeuer without the feature gate": {
			featureGates: map[featuregate.Feature]bool{features.ConfigurableInadmissibleWorkloadRequeuer: false},
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"not defaulting an empty inadmissibleWorkloadRequeuer without the feature gate": {
			featureGates: map[featuregate.Feature]bool{features.ConfigurableInadmissibleWorkloadRequeuer: false},
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				InadmissibleWorkloadRequeuer: &InadmissibleWorkloadRequeuer{},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: &InadmissibleWorkloadRequeuer{},
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"respecting provided inadmissibleWorkloadRequeuer.batchPeriod without the feature gate": {
			featureGates: map[featuregate.Feature]bool{features.ConfigurableInadmissibleWorkloadRequeuer: false},
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				InadmissibleWorkloadRequeuer: &InadmissibleWorkloadRequeuer{BatchPeriod: &metav1.Duration{Duration: 30 * time.Second}},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: &InadmissibleWorkloadRequeuer{BatchPeriod: &metav1.Duration{Duration: 30 * time.Second}},
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"defaulting an empty inadmissibleWorkloadRequeuer": {
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				InadmissibleWorkloadRequeuer: &InadmissibleWorkloadRequeuer{},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: defaultInadmissibleWorkloadRequeuer,
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
		"respecting provided inadmissibleWorkloadRequeuer.batchPeriod": {
			original: &Configuration{
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				InadmissibleWorkloadRequeuer: &InadmissibleWorkloadRequeuer{BatchPeriod: &metav1.Duration{Duration: 30 * time.Second}},
			},
			want: &Configuration{
				Namespace:         new(DefaultNamespace),
				ControllerManager: defaultCtrlManagerConfigurationSpec,
				InternalCertManagement: &InternalCertManagement{
					Enable: new(false),
				},
				ClientConnection:             defaultClientConnection,
				Integrations:                 defaultIntegrations,
				MultiKueue:                   defaultMultiKueue,
				ManagedJobsNamespaceSelector: defaultManagedJobsNamespaceSelector,
				VisibilityServer:             defaultVisibilityServer,
				InadmissibleWorkloadRequeuer: &InadmissibleWorkloadRequeuer{BatchPeriod: &metav1.Duration{Duration: 30 * time.Second}},
				WaitForPodsReady:             defaultWaitForPodsReady,
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			SetDefaults_Configuration(tc.original)
			if diff := cmp.Diff(tc.want, tc.original); diff != "" {
				t.Errorf("unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestSetDefaults_ConfigurationMetricsAccessControl(t *testing.T) {
	cases := map[string]struct {
		gate bool
		mode *MetricsAccessControlMode
		want *MetricsAccessControlMode
	}{
		"unset without gate":              {},
		"unset with gate":                 {gate: true, want: new(MetricsAccessControlModeDelegated)},
		"explicit delegated without gate": {mode: new(MetricsAccessControlModeDelegated), want: new(MetricsAccessControlModeDelegated)},
		"explicit none without gate":      {mode: new(MetricsAccessControlModeNone), want: new(MetricsAccessControlModeNone)},
		"explicit none with gate":         {gate: true, mode: new(MetricsAccessControlModeNone), want: new(MetricsAccessControlModeNone)},
		"explicit empty with gate":        {gate: true, mode: new(MetricsAccessControlMode("")), want: new(MetricsAccessControlMode(""))},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.MetricsAccessControl, tc.gate)
			cfg := &Configuration{Metrics: ControllerMetrics{AccessControlMode: tc.mode}}
			SetDefaults_Configuration(cfg)
			if diff := cmp.Diff(tc.want, cfg.Metrics.AccessControlMode); diff != "" {
				t.Errorf("unexpected metrics access control mode (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestSetDefaults_KubeSchedulerConfigMap(t *testing.T) {
	cases := map[string]struct {
		namespace *string
		in        *KubeSchedulerOptions
		want      *KubeSchedulerOptions
	}{
		"nil stays nil": {},
		"nil configMap stays nil": {
			in:   &KubeSchedulerOptions{},
			want: &KubeSchedulerOptions{},
		},
		"defaults namespace to operator namespace and key to config.yaml": {
			in: &KubeSchedulerOptions{ConfigMap: &ConfigMapReference{Name: "my-sched"}},
			want: &KubeSchedulerOptions{ConfigMap: &ConfigMapReference{
				Name:      "my-sched",
				Namespace: DefaultNamespace,
				Key:       DefaultKubeSchedulerConfigMapKey,
			}},
		},
		"defaults namespace to custom Kueue namespace": {
			namespace: new("custom-ns"),
			in:        &KubeSchedulerOptions{ConfigMap: &ConfigMapReference{Name: "my-sched"}},
			want: &KubeSchedulerOptions{ConfigMap: &ConfigMapReference{
				Name:      "my-sched",
				Namespace: "custom-ns",
				Key:       DefaultKubeSchedulerConfigMapKey,
			}},
		},
		"preserves explicit namespace and key": {
			in: &KubeSchedulerOptions{ConfigMap: &ConfigMapReference{
				Name:      "my-sched",
				Namespace: "kube-system",
				Key:       "scheduler.yaml",
			}},
			want: &KubeSchedulerOptions{ConfigMap: &ConfigMapReference{
				Name:      "my-sched",
				Namespace: "kube-system",
				Key:       "scheduler.yaml",
			}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := &Configuration{
				Namespace:     tc.namespace,
				KubeScheduler: tc.in,
			}
			SetDefaults_Configuration(cfg)
			if diff := cmp.Diff(tc.want, cfg.KubeScheduler); diff != "" {
				t.Errorf("unexpected KubeScheduler (-want,+got):\n%s", diff)
			}
		})
	}
}
