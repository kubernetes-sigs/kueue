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
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/capacitybuffer/autoscaling.x-k8s.io/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

func TestControllersToStart(t *testing.T) {
	bufferGVK := autoscaling.SchemeGroupVersion.WithKind("CapacityBuffer")
	discoveryUnavailable := &apiutil.ErrResourceDiscoveryFailed{
		autoscaling.SchemeGroupVersion: apierrors.NewServiceUnavailable("the server is currently unable to handle the request"),
	}
	cases := map[string]struct {
		gateEnabled bool
		apiErr      error
		want        controllerSet
		wantErr     error
	}{
		"gate disabled on a cluster that serves the CapacityBuffer API": {
			want: ungaterOnly,
		},
		"gate enabled on a cluster that does not serve the CapacityBuffer API": {
			gateEnabled: true,
			apiErr:      &apimeta.NoKindMatchError{GroupKind: bufferGVK.GroupKind(), SearchedVersions: []string{bufferGVK.Version}},
			want:        ungaterOnly,
		},
		"gate enabled, and API discovery does not find the CapacityBuffer API version": {
			gateEnabled: true,
			apiErr: &apiutil.ErrResourceDiscoveryFailed{
				autoscaling.SchemeGroupVersion: apierrors.NewNotFound(autoscaling.SchemeGroupVersion.WithResource("").GroupResource(), ""),
			},
			want: ungaterOnly,
		},
		"gate enabled, and API discovery fails": {
			gateEnabled: true,
			apiErr:      discoveryUnavailable,
			wantErr:     discoveryUnavailable,
		},
		"gate enabled on a cluster that serves the CapacityBuffer API": {
			gateEnabled: true,
			want:        capacityBufferControllerOnly,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := controllersToStart(tc.gateEnabled, tc.apiErr)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected controllers to start (-want,+got):\n%s", diff)
			}
		})
	}
}
