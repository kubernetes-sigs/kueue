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

package queue

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"k8s.io/apimachinery/pkg/util/sets"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

func TestAllFlavors(t *testing.T) {
	cases := map[string]struct {
		rgs  []kueue.ResourceGroup
		want sets.Set[kueue.ResourceFlavorReference]
	}{
		"nil resource groups": {
			want: sets.New[kueue.ResourceFlavorReference](),
		},
		"empty resource groups": {
			rgs:  []kueue.ResourceGroup{},
			want: sets.New[kueue.ResourceFlavorReference](),
		},
		"single group single flavor": {
			rgs: []kueue.ResourceGroup{{
				Flavors: []kueue.FlavorQuotas{{Name: "default"}},
			}},
			want: sets.New[kueue.ResourceFlavorReference]("default"),
		},
		"deduplicates flavors across groups": {
			rgs: []kueue.ResourceGroup{
				{Flavors: []kueue.FlavorQuotas{{Name: "spot"}, {Name: "on-demand"}}},
				{Flavors: []kueue.FlavorQuotas{{Name: "spot"}, {Name: "reserved"}}},
			},
			want: sets.New[kueue.ResourceFlavorReference]("spot", "on-demand", "reserved"),
		},
		"group with no flavors": {
			rgs:  []kueue.ResourceGroup{{}},
			want: sets.New[kueue.ResourceFlavorReference](),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := AllFlavors(tc.rgs)
			if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("AllFlavors() mismatch (-want,+got):\n%s", diff)
			}
		})
	}
}
