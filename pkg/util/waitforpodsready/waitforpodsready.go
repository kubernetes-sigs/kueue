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

package waitforpodsready

import (
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utilmath "sigs.k8s.io/kueue/pkg/util/math"
)

func Enabled(cfg *configapi.WaitForPodsReady) bool {
	if features.Enabled(features.DisableWaitForPodsReady) {
		return false
	}
	return cfg != nil
}

func PodsScheduledTrackingEnabled(cfg *configapi.WaitForPodsReady) bool {
	return cfg != nil && features.Enabled(features.WaitForPodsReadyUnscheduledTimeout) &&
		cfg.UnscheduledTimeout != nil && cfg.UnscheduledTimeout.Duration > 0
}

// RecoveryTimeout returns the configured recovery timeout, or nil when no
// recovery eviction is possible and the regular timeout alone applies.
func RecoveryTimeout(cfg *configapi.WaitForPodsReady) *time.Duration {
	if !Enabled(cfg) || cfg.RecoveryTimeout == nil || cfg.RecoveryTimeout.Duration <= 0 {
		return nil
	}
	timeout := cfg.RecoveryTimeout.Duration
	return &timeout
}

// WorkloadLevelConfig holds the parsed content of the WaitForPodsReadyAnnotation,
// with integer seconds already converted to time.Duration. A nil timeout means
// the corresponding field was omitted from the annotation.
type WorkloadLevelConfig struct {
	Timeout         *time.Duration
	RecoveryTimeout *time.Duration
}

// ParseAnnotation parses the JSON value of the WaitForPodsReadyAnnotation into
// a WorkloadLevelConfig. Returns nil, nil when the annotation value is empty or
// the WorkloadLevelWaitForPodsReady feature is not enabled.
func ParseAnnotation(value string) (*WorkloadLevelConfig, error) {
	if !WorkloadLevelWaitForPodsReadyEnabled() {
		return nil, nil
	}
	if value == "" {
		return nil, nil
	}
	var raw struct {
		TimeoutSeconds         *int64 `json:"timeoutSeconds,omitempty"`
		RecoveryTimeoutSeconds *int64 `json:"recoveryTimeoutSeconds,omitempty"`
	}
	if err := json.Unmarshal([]byte(value), &raw); err != nil {
		return nil, err
	}
	cfg := &WorkloadLevelConfig{}
	if raw.TimeoutSeconds != nil {
		cfg.Timeout = new(secondsToDuration(*raw.TimeoutSeconds))
	}
	if raw.RecoveryTimeoutSeconds != nil {
		cfg.RecoveryTimeout = new(secondsToDuration(*raw.RecoveryTimeoutSeconds))
	}
	return cfg, nil
}

// secondsToDuration converts seconds to a time.Duration, saturating instead of
// wrapping around on overflow. A wrapped value could turn a huge, user-provided
// number of seconds into a small positive Duration that passes validation.
func secondsToDuration(seconds int64) time.Duration {
	return time.Duration(utilmath.SaturatingMul(seconds, int64(time.Second)))
}

func WorkloadLevelWaitForPodsReadyEnabled() bool {
	return features.Enabled(features.WorkloadLevelWaitForPodsReady) &&
		!features.Enabled(features.DisableWaitForPodsReady)
}

// ParseWaitForPodsReady parses the JSON value of the WaitForPodsReadyAnnotation into
// a WaitForPodsReady.
func ParseWaitForPodsReady(obj client.Object) (*kueue.WaitForPodsReady, error) {
	cfg, err := ParseAnnotation(
		obj.GetAnnotations()[controllerconstants.WaitForPodsReadyAnnotation],
	)
	if err != nil {
		return nil, err
	}
	return ToWaitForPodsReady(cfg), nil
}

var annotationPath = field.NewPath("metadata", "annotations").Key(controllerconstants.WaitForPodsReadyAnnotation)

// ValidateWorkloadLevelConfig checks the values of an already parsed
// wait-for-pods-ready annotation. A nil maxTimeout skips the maximum timeout
// check. It does not check the feature gate.
func ValidateWorkloadLevelConfig(cfg *WorkloadLevelConfig, annotationValue string, maxTimeout *metav1.Duration) field.ErrorList {
	if cfg == nil {
		return nil
	}
	var allErrs field.ErrorList
	if cfg.Timeout == nil && cfg.RecoveryTimeout == nil {
		allErrs = append(allErrs, field.Invalid(annotationPath, annotationValue, "at least one of timeoutSeconds or recoveryTimeoutSeconds must be set"))
	}
	if cfg.Timeout != nil && *cfg.Timeout <= 0 {
		allErrs = append(allErrs, field.Invalid(annotationPath, annotationValue, "timeoutSeconds must be greater than 0"))
	}
	if cfg.RecoveryTimeout != nil && *cfg.RecoveryTimeout <= 0 {
		allErrs = append(allErrs, field.Invalid(annotationPath, annotationValue, "recoveryTimeoutSeconds must be greater than 0 seconds"))
	}
	if maxTimeout != nil && cfg.Timeout != nil && *cfg.Timeout > maxTimeout.Duration {
		errMsg := fmt.Sprintf("timeoutSeconds must be less than or equal to %d seconds", int64(maxTimeout.Seconds()))
		allErrs = append(allErrs, field.Invalid(annotationPath, annotationValue, errMsg))
	}
	if maxTimeout != nil && cfg.RecoveryTimeout != nil && *cfg.RecoveryTimeout > maxTimeout.Duration {
		errMsg := fmt.Sprintf("recoveryTimeoutSeconds must be less than or equal to %d seconds", int64(maxTimeout.Seconds()))
		allErrs = append(allErrs, field.Invalid(annotationPath, annotationValue, errMsg))
	}
	return allErrs
}

// ParseValidWaitForPodsReady returns the WaitForPodsReady configuration from the
// annotation on obj, or an error when the webhook would reject the annotation.
// An object created while WorkloadLevelWaitForPodsReady was disabled can carry
// such an annotation, and copying it to the Workload spec would make the API
// server reject the Workload. The maximum timeout is a webhook policy that the
// Workload API does not enforce, so it is not checked here.
func ParseValidWaitForPodsReady(obj client.Object) (*kueue.WaitForPodsReady, error) {
	annotationValue := obj.GetAnnotations()[controllerconstants.WaitForPodsReadyAnnotation]
	cfg, err := ParseAnnotation(annotationValue)
	if err != nil {
		return nil, err
	}
	if errs := ValidateWorkloadLevelConfig(cfg, annotationValue, nil); len(errs) > 0 {
		return nil, errs.ToAggregate()
	}
	return ToWaitForPodsReady(cfg), nil
}

// ToWaitForPodsReady converts a parsed WorkloadLevelConfig into the Workload's
// WaitForPodsReady spec. It returns nil for a nil config.
func ToWaitForPodsReady(cfg *WorkloadLevelConfig) *kueue.WaitForPodsReady {
	if cfg == nil {
		return nil
	}
	result := &kueue.WaitForPodsReady{}
	if cfg.Timeout != nil {
		result.TimeoutSeconds = new(int64(*cfg.Timeout / time.Second))
	}
	if cfg.RecoveryTimeout != nil {
		result.RecoveryTimeoutSeconds =
			new(int64(*cfg.RecoveryTimeout / time.Second))
	}
	return result
}
