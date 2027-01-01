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

package simulator

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestBuildOptions(t *testing.T) {
	wl1 := utiltestingapi.MakeWorkload("wl-1", "default").Obj()
	wl2 := utiltestingapi.MakeWorkload("wl-2", "default").Obj()

	cases := map[string]struct {
		options []Option

		want *SimulatorOptions
	}{
		"no options returns zero defaults": {
			want: &SimulatorOptions{},
		},
		"nil options are ignored": {
			options: []Option{nil, WithShallow(), nil},

			want: &SimulatorOptions{
				ConfigureShallow: true,
			},
		},
		"WithShallow enables shallow mode": {
			options: []Option{WithShallow()},

			want: &SimulatorOptions{
				ConfigureShallow: true,
			},
		},
		"WithDeep enables deep mode": {
			options: []Option{WithDeep()},

			want: &SimulatorOptions{
				ConfigureDeep: true,
			},
		},
		"WithAssumedWorkloads sets assumed workloads": {
			options: []Option{WithAssumedWorkloads([]*kueue.Workload{wl1.DeepCopy(), wl2.DeepCopy()})},

			want: &SimulatorOptions{
				AssumedWorkloads: []*kueue.Workload{wl1, wl2},
			},
		},
		"combining all options applies each one": {
			options: []Option{
				WithAssumedWorkloads([]*kueue.Workload{wl1.DeepCopy()}),
				WithShallow(),
				WithDeep(),
			},

			want: &SimulatorOptions{
				AssumedWorkloads: []*kueue.Workload{wl1},
				ConfigureShallow: true,
				ConfigureDeep:    true,
			},
		},
		"later WithAssumedWorkloads overrides earlier value": {
			options: []Option{
				WithAssumedWorkloads([]*kueue.Workload{wl1.DeepCopy()}),
				WithAssumedWorkloads([]*kueue.Workload{wl2.DeepCopy()}),
			},

			want: &SimulatorOptions{
				AssumedWorkloads: []*kueue.Workload{wl2},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := BuildOptions(tc.options...)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("BuildOptions() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}
