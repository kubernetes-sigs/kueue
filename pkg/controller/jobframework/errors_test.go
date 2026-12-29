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

package jobframework

import (
	"errors"
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestUnretryableError(t *testing.T) {
	testCases := map[string]struct {
		format  string
		args    []any
		wantMsg string
	}{
		"message without args": {
			format:  "waiting to observe previous operations on pods",
			wantMsg: "waiting to observe previous operations on pods",
		},
		"message with args is formatted": {
			format:  "pods '%s' and '%s' has different '%s' values: %d!=%d",
			args:    []any{"a", "b", "count", 2, 3},
			wantMsg: "pods 'a' and 'b' has different 'count' values: 2!=3",
		},
		"arg with a percent sign is not formatted again": {
			format:  "'%s' group has fewer runnable pods than expected",
			args:    []any{"group-%d"},
			wantMsg: "'group-%d' group has fewer runnable pods than expected",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			err := UnretryableError(tc.format, tc.args...)
			if diff := cmp.Diff(tc.wantMsg, err.Error()); diff != "" {
				t.Errorf("Unexpected message (-want,+got):\n%s", diff)
			}
			if !IsUnretryableError(err) {
				t.Error("IsUnretryableError = false, want true")
			}
		})
	}
}

func TestIsUnretryableError(t *testing.T) {
	testCases := map[string]struct {
		err  error
		want bool
	}{
		"nil error": {},
		"other error": {
			err: errors.New("lookup failed"),
		},
		"unretryable error": {
			err:  UnretryableError("pod group can't include more than %d roles", 8),
			want: true,
		},
		"wrapped unretryable error": {
			err:  fmt.Errorf("constructing workload: %w", UnretryableError("waiting to observe previous operations on pods")),
			want: true,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if got := IsUnretryableError(tc.err); got != tc.want {
				t.Errorf("IsUnretryableError = %v, want %v", got, tc.want)
			}
		})
	}
}
