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

package listlimit

import (
	"os"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func TestListRequestLimit(t *testing.T) {
	testCases := map[string]struct {
		envValue *string
		want     int64
		wantErr  error
	}{
		"unset env var returns default limit": {
			envValue: nil,
			want:     DefaultListRequestLimit,
		},
		"empty env var returns default limit": {
			envValue: new(""),
			want:     DefaultListRequestLimit,
		},
		"zero returns zero": {
			envValue: new("0"),
			want:     0,
		},
		"positive integer returns parsed value": {
			envValue: new("250"),
			want:     250,
		},
		"negative integer returns error": {
			envValue: new("-1"),
			wantErr:  cmpopts.AnyError,
		},
		"non-integer returns error": {
			envValue: new("abc"),
			wantErr:  cmpopts.AnyError,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if tc.envValue == nil {
				t.Setenv(KueuectlListRequestLimitEnvName, "")
				if err := os.Unsetenv(KueuectlListRequestLimitEnvName); err != nil {
					t.Fatalf("Failed to unset %s: %v", KueuectlListRequestLimitEnvName, err)
				}
			} else {
				t.Setenv(KueuectlListRequestLimitEnvName, *tc.envValue)
			}

			got, gotErr := ListRequestLimit()
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected limit (-want,+got):\n%s", diff)
			}
		})
	}
}
