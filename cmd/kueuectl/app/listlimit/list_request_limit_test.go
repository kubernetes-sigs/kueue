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
	"testing"
)

func TestListRequestLimit(t *testing.T) {
	testCases := map[string]struct {
		envValue *string
		want     int64
		wantErr  bool
	}{
		"unset env var returns default limit": {
			envValue: nil,
			want:     DefaultListRequestLimit,
		},
		"empty env var returns default limit": {
			envValue: new(string),
			want:     DefaultListRequestLimit,
		},
		"zero returns zero": {
			envValue: strPtr("0"),
			want:     0,
		},
		"positive integer returns parsed value": {
			envValue: strPtr("250"),
			want:     250,
		},
		"negative integer returns error": {
			envValue: strPtr("-1"),
			wantErr:  true,
		},
		"non-integer returns error": {
			envValue: strPtr("abc"),
			wantErr:  true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if tc.envValue == nil {
				t.Setenv(KueuectlListRequestLimitEnvName, "")
			} else {
				t.Setenv(KueuectlListRequestLimitEnvName, *tc.envValue)
			}

			got, err := ListRequestLimit()
			if (err != nil) != tc.wantErr {
				t.Fatalf("ListRequestLimit() error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Errorf("ListRequestLimit() = %d, want %d", got, tc.want)
			}
		})
	}
}

func strPtr(s string) *string {
	return &s
}
