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

package capacitybuffer

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1beta1"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
)

var errDiscoveryTimeout = errors.New("discovery timeout")

// fakeRESTMapper returns the errors in errs[gk] from its first RESTMapping calls
// for gk, then returns alwaysErr, or delegates to RESTMapper when alwaysErr is nil.
type fakeRESTMapper struct {
	apimeta.RESTMapper
	errs      map[schema.GroupKind][]error
	alwaysErr error
	calls     []schema.GroupKind
}

func (m *fakeRESTMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*apimeta.RESTMapping, error) {
	m.calls = append(m.calls, gk)
	if errs := m.errs[gk]; len(errs) > 0 {
		m.errs[gk] = errs[1:]
		return nil, errs[0]
	}
	if m.alwaysErr != nil {
		return nil, m.alwaysErr
	}
	return m.RESTMapper.RESTMapping(gk, versions...)
}

func TestCheckAPIsServed(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := autoscaling.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := kueuealpha.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	bufferGVK := autoscaling.SchemeGroupVersion.WithKind("CapacityBuffer")
	buffer := bufferGVK.GroupKind()
	config := configGVK.GroupKind()
	bufferNoMatch := &apimeta.NoKindMatchError{GroupKind: buffer, SearchedVersions: []string{bufferGVK.Version}}
	configNoMatch := &apimeta.NoKindMatchError{GroupKind: config, SearchedVersions: []string{configGVK.Version}}

	cases := map[string]struct {
		errs      map[schema.GroupKind][]error
		alwaysErr error
		wantErr   error
		wantCalls []schema.GroupKind
	}{
		"both APIs are served": {
			wantCalls: []schema.GroupKind{buffer, config},
		},
		"the CapacityBuffer API is not served": {
			errs:      map[schema.GroupKind][]error{buffer: {bufferNoMatch}},
			wantErr:   bufferNoMatch,
			wantCalls: []schema.GroupKind{buffer},
		},
		"the CapacityBufferConfig API is not served": {
			errs:      map[schema.GroupKind][]error{config: {configNoMatch}},
			wantErr:   configNoMatch,
			wantCalls: []schema.GroupKind{buffer, config},
		},
		"a temporary CapacityBuffer error is retried until the APIs are served": {
			errs:      map[schema.GroupKind][]error{buffer: {errDiscoveryTimeout, errDiscoveryTimeout}},
			wantCalls: []schema.GroupKind{buffer, buffer, buffer, config},
		},
		"a temporary CapacityBufferConfig error is retried until the APIs are served": {
			errs:      map[schema.GroupKind][]error{config: {errDiscoveryTimeout}},
			wantCalls: []schema.GroupKind{buffer, config, buffer, config},
		},
		"a temporary CapacityBufferConfig error is retried until the API is not served": {
			errs:      map[schema.GroupKind][]error{config: {errDiscoveryTimeout, configNoMatch}},
			wantErr:   configNoMatch,
			wantCalls: []schema.GroupKind{buffer, config, buffer, config},
		},
		"a persistent error is retried until the context is done": {
			alwaysErr: errDiscoveryTimeout,
			wantErr:   context.DeadlineExceeded,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			served := apimeta.NewDefaultRESTMapper(nil)
			served.Add(bufferGVK, apimeta.RESTScopeNamespace)
			served.Add(configGVK, apimeta.RESTScopeRoot)
			mapper := &fakeRESTMapper{RESTMapper: served, errs: tc.errs, alwaysErr: tc.alwaysErr}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			backoff := wait.Backoff{Duration: time.Millisecond, Factor: 1, Steps: math.MaxInt32}

			err := checkAPIsServed(ctx, scheme, mapper, logr.Discard(), backoff)

			if !errors.Is(err, tc.wantErr) {
				t.Errorf("Unexpected error, want %v, got %v", tc.wantErr, err)
			}
			if tc.alwaysErr != nil {
				if len(mapper.calls) < 2 {
					t.Errorf("Expected the persistent error to be retried, got %d RESTMapping calls", len(mapper.calls))
				}
				return
			}
			if diff := cmp.Diff(tc.wantCalls, mapper.calls); diff != "" {
				t.Errorf("Unexpected RESTMapping calls (-want,+got):\n%s", diff)
			}
		})
	}
}
