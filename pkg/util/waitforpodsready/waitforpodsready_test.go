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
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
)

func TestPodsScheduledTrackingEnabled(t *testing.T) {
	testCases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		cfg          *configapi.WaitForPodsReady
		want         bool
	}{
		"nil config": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady:            false,
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
		},
		"feature gate disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady:            false,
				features.WaitForPodsReadyUnscheduledTimeout: false,
			},
			cfg: &configapi.WaitForPodsReady{
				Timeout:            metav1.Duration{Duration: 5 * time.Minute},
				UnscheduledTimeout: &metav1.Duration{Duration: time.Minute},
			},
		},
		"unscheduledTimeout unset": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady:            false,
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			cfg: &configapi.WaitForPodsReady{Timeout: metav1.Duration{Duration: 5 * time.Minute}},
		},
		"unscheduledTimeout zero": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady:            false,
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			cfg: &configapi.WaitForPodsReady{
				Timeout:            metav1.Duration{Duration: 5 * time.Minute},
				UnscheduledTimeout: &metav1.Duration{},
			},
		},
		"unscheduledTimeout positive": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady:            false,
				features.WaitForPodsReadyUnscheduledTimeout: true,
			},
			cfg: &configapi.WaitForPodsReady{
				Timeout:            metav1.Duration{Duration: 5 * time.Minute},
				UnscheduledTimeout: &metav1.Duration{Duration: time.Minute},
			},
			want: true,
		},
		"legacy readiness disabled without scheduling tracking": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady:            true,
				features.WaitForPodsReadyUnscheduledTimeout: false,
			},
			cfg: &configapi.WaitForPodsReady{
				Timeout: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			if got := PodsScheduledTrackingEnabled(tc.cfg); got != tc.want {
				t.Errorf("PodsScheduledTrackingEnabled() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestRecoveryTimeout(t *testing.T) {
	testCases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		cfg          *configapi.WaitForPodsReady
		want         *time.Duration
	}{
		"nil config": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady: false,
			},
		},
		"waitForPodsReady disabled by feature gate": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady: true,
			},
			cfg: &configapi.WaitForPodsReady{
				Timeout:         metav1.Duration{Duration: 5 * time.Minute},
				RecoveryTimeout: &metav1.Duration{Duration: 2 * time.Minute},
			},
		},
		"recovery timeout unset": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady: false,
			},
			cfg: &configapi.WaitForPodsReady{
				Timeout: metav1.Duration{Duration: 5 * time.Minute},
			},
		},
		"recovery timeout zero": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady: false,
			},
			cfg: &configapi.WaitForPodsReady{
				Timeout:         metav1.Duration{Duration: 5 * time.Minute},
				RecoveryTimeout: &metav1.Duration{},
			},
		},
		"recovery timeout positive": {
			featureGates: map[featuregate.Feature]bool{
				features.DisableWaitForPodsReady: false,
			},
			cfg: &configapi.WaitForPodsReady{
				Timeout:         metav1.Duration{Duration: 5 * time.Minute},
				RecoveryTimeout: &metav1.Duration{Duration: 2 * time.Minute},
			},
			want: new(2 * time.Minute),
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			got := RecoveryTimeout(tc.cfg)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("RecoveryTimeout() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestParseAnnotation(t *testing.T) {
	testCases := map[string]struct {
		annotation string
		want       *WorkloadLevelConfig
		wantErrMsg string
	}{
		"empty annotation": {
			annotation: "",
			want:       nil,
		},
		"valid annotation": {
			annotation: `{"timeoutSeconds":100}`,
			want: &WorkloadLevelConfig{
				Timeout: new(100 * time.Second),
			},
		},
		"valid annotation with recoveryTimeoutSeconds": {
			annotation: `{"timeoutSeconds":100,"recoveryTimeoutSeconds":50}`,
			want: &WorkloadLevelConfig{
				Timeout:         new(100 * time.Second),
				RecoveryTimeout: new(50 * time.Second),
			},
		},
		"no timeoutSeconds": {
			annotation: `{"recoveryTimeoutSeconds":100}`,
			want: &WorkloadLevelConfig{
				RecoveryTimeout: new(100 * time.Second),
			},
		},
		"zero timeoutSeconds remains present for validation": {
			annotation: `{"timeoutSeconds":0}`,
			want: &WorkloadLevelConfig{
				Timeout: new(time.Duration(0)),
			},
		},
		// ParseAnnotation does not validate values; negative timeouts are
		// rejected by the webhook (ValidateWaitForPodsReadyAnnotation).
		"negative timeoutSeconds parses without error": {
			annotation: `{"timeoutSeconds":-1}`,
			want: &WorkloadLevelConfig{
				Timeout: new(-1 * time.Second),
			},
		},
		// 36028797018963969 is 2^55+1: multiplied by time.Second it wraps around to exactly 1s.
		"timeoutSeconds that would wrap around to a small duration is clamped": {
			annotation: `{"timeoutSeconds":36028797018963969}`,
			want: &WorkloadLevelConfig{
				Timeout: new(time.Duration(math.MaxInt64)),
			},
		},
		"max int64 timeoutSeconds is clamped instead of wrapping to a negative duration": {
			annotation: `{"timeoutSeconds":9223372036854775807}`,
			want: &WorkloadLevelConfig{
				Timeout: new(time.Duration(math.MaxInt64)),
			},
		},
		"recoveryTimeoutSeconds that would wrap around to a small duration is clamped": {
			annotation: `{"timeoutSeconds":100,"recoveryTimeoutSeconds":36028797018963969}`,
			want: &WorkloadLevelConfig{
				Timeout:         new(100 * time.Second),
				RecoveryTimeout: new(time.Duration(math.MaxInt64)),
			},
		},
		"min int64 timeoutSeconds is clamped": {
			annotation: `{"timeoutSeconds":-9223372036854775808}`,
			want: &WorkloadLevelConfig{
				Timeout: new(time.Duration(math.MinInt64)),
			},
		},
		"unexpected end of JSON input": {
			annotation: `{"timeoutSeconds":`,
			wantErrMsg: "unexpected end of JSON input",
		},
		"wrong type for timeoutSeconds": {
			annotation: `{"timeoutSeconds":"foo"}`,
			wantErrMsg: "json: cannot unmarshal string into Go struct field .timeoutSeconds of type int64",
		},
		"invalid character in json": {
			annotation: `{timeoutSeconds:100,recoveryTimeoutSeconds:50}`,
			wantErrMsg: "invalid character 't' looking for beginning of object key string",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			})
			got, err := ParseAnnotation(tc.annotation)
			gotErrMsg := ""
			if err != nil {
				gotErrMsg = err.Error()
			}
			if diff := cmp.Diff(tc.wantErrMsg, gotErrMsg); diff != "" {
				t.Errorf("ParseAnnotation() error mismatch (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("ParseAnnotation() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestParseWaitForPodsReady(t *testing.T) {
	testCases := map[string]struct {
		annotation string
		want       *kueue.WaitForPodsReady
		wantErrMsg string
	}{
		"no annotation": {
			annotation: "",
			want:       nil,
		},
		"timeout only": {
			annotation: `{"timeoutSeconds":100}`,
			want:       &kueue.WaitForPodsReady{TimeoutSeconds: new(int64(100))},
		},
		"timeout and recoveryTimeout": {
			annotation: `{"timeoutSeconds":100,"recoveryTimeoutSeconds":50}`,
			want: &kueue.WaitForPodsReady{
				TimeoutSeconds:         new(int64(100)),
				RecoveryTimeoutSeconds: new(int64(50)),
			},
		},
		"missing timeoutSeconds remains nil": {
			annotation: `{"recoveryTimeoutSeconds":10}`,
			want: &kueue.WaitForPodsReady{
				RecoveryTimeoutSeconds: new(int64(10)),
			},
		},
		"malformed JSON returns an error": {
			annotation: `{"timeoutSeconds":`,
			wantErrMsg: "unexpected end of JSON input",
		},
		"no timeouts returns an error": {
			annotation: `{}`,
			wantErrMsg: "at least one of timeoutSeconds or recoveryTimeoutSeconds must be set",
		},
		"zero timeoutSeconds returns an error": {
			annotation: `{"timeoutSeconds":0}`,
			wantErrMsg: "timeoutSeconds must be greater than 0",
		},
		"every invalid value is listed without the annotation value": {
			annotation: `{"timeoutSeconds":0,"recoveryTimeoutSeconds":-1,"unknown":"` + strings.Repeat("x", 2048) + `"}`,
			wantErrMsg: "timeoutSeconds must be greater than 0, recoveryTimeoutSeconds must be greater than 0 seconds",
		},
		"timeout above the webhook maximum is not checked": {
			annotation: `{"timeoutSeconds":999999999}`,
			want:       &kueue.WaitForPodsReady{TimeoutSeconds: new(int64(999999999))},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.WorkloadLevelWaitForPodsReady: true,
			})
			obj := &metav1.PartialObjectMetadata{}
			if tc.annotation != "" {
				obj.Annotations = map[string]string{
					controllerconstants.WaitForPodsReadyAnnotation: tc.annotation,
				}
			}
			got, err := ParseWaitForPodsReady(obj)
			gotErrMsg := ""
			if err != nil {
				gotErrMsg = err.Error()
			}
			if diff := cmp.Diff(tc.wantErrMsg, gotErrMsg); diff != "" {
				t.Errorf("ParseWaitForPodsReady() error mismatch (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("ParseWaitForPodsReady() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}
