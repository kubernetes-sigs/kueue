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

package workload

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"sigs.k8s.io/kueue/pkg/constants"
)

func TestParsePartialScaleUpMinStartCount(t *testing.T) {
	testCases := map[string]struct {
		annotations map[string]string
		want        *int32
		wantErr     error
	}{
		"annotation absent": {
			annotations: map[string]string{"other": "1"},
		},
		"zero": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "0"},
			want:        new(int32(0)),
		},
		"positive value": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "3"},
			want:        new(int32(3)),
		},
		"negative value": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "-1"},
			wantErr:     errInvalidPartialScaleUpMinStartCount,
		},
		"not an integer": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "abc"},
			wantErr:     errInvalidPartialScaleUpMinStartCount,
		},
		"empty value": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: ""},
			wantErr:     errInvalidPartialScaleUpMinStartCount,
		},
		"outside the int32 range": {
			annotations: map[string]string{constants.PodSetPartialScaleUpMinStartCountAnnotation: "2147483648"},
			wantErr:     errInvalidPartialScaleUpMinStartCount,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got, err := ParsePartialScaleUpMinStartCount(tc.annotations)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("ParsePartialScaleUpMinStartCount() error mismatch (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("ParsePartialScaleUpMinStartCount() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}
