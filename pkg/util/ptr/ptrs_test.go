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
	intVal := 7
	otherInt := 8
	strVal := "kueue"
	otherStr := "other"
	trueVal := true
	falseVal := false

	cases := map[string]struct {
		got  bool
		want bool
	}{
		"nil int pointer": {
			got:  ValEquals[int](nil, 7),
			want: false,
		},
		"int equal": {
			got:  ValEquals(&intVal, 7),
			want: true,
		},
		"int not equal": {
			got:  ValEquals(&intVal, otherInt),
			want: false,
		},
		"nil string pointer": {
			got:  ValEquals[string](nil, "kueue"),
			want: false,
		},
		"string equal": {
			got:  ValEquals(&strVal, "kueue"),
			want: true,
		},
		"string not equal": {
			got:  ValEquals(&strVal, otherStr),
			want: false,
		},
		"bool equal true": {
			got:  ValEquals(&trueVal, true),
			want: true,
		},
		"bool equal false": {
			got:  ValEquals(&falseVal, false),
			want: true,
		},
		"bool not equal": {
			got:  ValEquals(&trueVal, false),
			want: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("ValEquals()=%v, want %v", tc.got, tc.want)
			}
		})
	}
}
