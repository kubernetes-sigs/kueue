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
	"time"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	"sigs.k8s.io/kueue/pkg/util/waitforpodsready"
)

// WithWaitForPodsReadyConfig sets the WaitForPodsReady configuration from the
// Kueue configuration.
func WithWaitForPodsReadyConfig(cfg *configapi.WaitForPodsReady) Option {
	return WithWaitForPodsReady(waitForPodsReady(cfg))
}

// WithObjectRetentionPolicies sets the workload retention from the Kueue
// object retention policies.
func WithObjectRetentionPolicies(cfg *configapi.ObjectRetentionPolicies) Option {
	return WithWorkloadRetention(workloadRetention(cfg))
}

func waitForPodsReady(cfg *configapi.WaitForPodsReady) *waitForPodsReadyConfig {
	if !waitforpodsready.Enabled(cfg) {
		return nil
	}
	result := waitForPodsReadyConfig{
		timeout: cfg.Timeout.Duration,
	}
	result.recoveryTimeout = waitforpodsready.RecoveryTimeout(cfg)
	if waitforpodsready.PodsScheduledTrackingEnabled(cfg) {
		result.unscheduledTimeout = &cfg.UnscheduledTimeout.Duration
	}
	if cfg.RequeuingStrategy != nil {
		result.requeuingBackoffBaseSeconds = *cfg.RequeuingStrategy.BackoffBaseSeconds
		result.requeuingBackoffLimitCount = cfg.RequeuingStrategy.BackoffLimitCount
		result.requeuingBackoffMaxDuration = time.Duration(*cfg.RequeuingStrategy.BackoffMaxSeconds) * time.Second
		result.requeuingBackoffJitter = 0.0001
	}
	return &result
}

func workloadRetention(cfg *configapi.ObjectRetentionPolicies) *workloadRetentionConfig {
	if cfg == nil || cfg.Workloads == nil || cfg.Workloads.AfterFinished == nil {
		return nil
	}

	return &workloadRetentionConfig{
		afterFinished: &cfg.Workloads.AfterFinished.Duration,
	}
}
