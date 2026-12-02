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

package ptr

import "testing"

func TestValEquals(t *testing.T) {
	seven := 7
	zero := 0
	cases := map[string]struct {
		ptr  *int
		val  int
		want bool
	}{
		"nil":         {ptr: nil, val: 7, want: false},
		"nil vs zero": {ptr: nil, val: 0, want: false},
		"equal":       {ptr: &seven, val: 7, want: true},
		"zero equal":  {ptr: &zero, val: 0, want: true},
		"not equal":   {ptr: &seven, val: 8, want: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := ValEquals(tc.ptr, tc.val); got != tc.want {
				t.Errorf("ValEquals() = %v, want %v", got, tc.want)
			}
		})
	}
}
