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
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1beta1"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
)

var errDiscoveryTimeout = errors.New("discovery timeout")

// fakeRESTMapper returns the errors in errs from its first RESTMapping calls,
// then returns alwaysErr, or delegates to RESTMapper when alwaysErr is nil.
type fakeRESTMapper struct {
	apimeta.RESTMapper
	errs      []error
	alwaysErr error
	calls     int
}

func (m *fakeRESTMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*apimeta.RESTMapping, error) {
	m.calls++
	if len(m.errs) > 0 {
		err := m.errs[0]
		m.errs = m.errs[1:]
		return nil, err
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
	noMatch := &apimeta.NoKindMatchError{GroupKind: bufferGVK.GroupKind(), SearchedVersions: []string{bufferGVK.Version}}

	cases := map[string]struct {
		errs      []error
		alwaysErr error
		wantErr   error
		wantCalls int
	}{
		"both APIs are served": {
			wantCalls: 2,
		},
		"an API is not served": {
			errs:      []error{noMatch},
			wantErr:   noMatch,
			wantCalls: 1,
		},
		"a temporary error is retried until the APIs are served": {
			errs:      []error{errDiscoveryTimeout, errDiscoveryTimeout},
			wantCalls: 4,
		},
		"a temporary error is retried until an API is not served": {
			errs:      []error{errDiscoveryTimeout, noMatch},
			wantErr:   noMatch,
			wantCalls: 2,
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
			if tc.wantCalls > 0 && mapper.calls != tc.wantCalls {
				t.Errorf("Unexpected RESTMapping calls, want %d, got %d", tc.wantCalls, mapper.calls)
			}
			if tc.alwaysErr != nil && mapper.calls < 2 {
				t.Errorf("Expected the persistent error to be retried, got %d RESTMapping calls", mapper.calls)
			}
		})
	}
}
