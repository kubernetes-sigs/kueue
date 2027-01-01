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

package concurrentadmission

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

func TestVariants(t *testing.T) {
	flavors := []kueue.ResourceFlavorReference{"cpu-flavor", "gpu-a", "gpu-b"}
	explicitPolicy := &kueue.ConcurrentAdmissionPolicy{
		ExplicitVariants: []kueue.ConcurrentAdmissionExplicitVariant{
			{Name: "b", AllowedResourceFlavors: []kueue.ResourceFlavorReference{"gpu-b", "cpu-flavor"}},
			{Name: "a", AllowedResourceFlavors: []kueue.ResourceFlavorReference{"gpu-a", "cpu-flavor"}},
		},
	}
	perFlavor := []kueue.ConcurrentAdmissionExplicitVariant{
		{Name: "cpu-flavor", AllowedResourceFlavors: []kueue.ResourceFlavorReference{"cpu-flavor"}},
		{Name: "gpu-a", AllowedResourceFlavors: []kueue.ResourceFlavorReference{"gpu-a"}},
		{Name: "gpu-b", AllowedResourceFlavors: []kueue.ResourceFlavorReference{"gpu-b"}},
	}
	testCases := map[string]struct {
		policy       *kueue.ConcurrentAdmissionPolicy
		wantVariants []kueue.ConcurrentAdmissionExplicitVariant
		wantFlavors  []kueue.ResourceFlavorReference
	}{
		"no policy: one Variant for each flavor, in the order of flavors": {
			wantVariants: perFlavor,
			wantFlavors:  flavors,
		},
		"policy without explicitVariants: one Variant for each flavor": {
			policy:       &kueue.ConcurrentAdmissionPolicy{},
			wantVariants: perFlavor,
			wantFlavors:  flavors,
		},
		"explicitVariants: only the listed Variants, ranked by list order and identified by the first flavor": {
			policy:       explicitPolicy,
			wantVariants: explicitPolicy.ExplicitVariants,
			wantFlavors:  []kueue.ResourceFlavorReference{"gpu-b", "gpu-a"},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(tc.wantVariants, Variants(tc.policy, flavors)); diff != "" {
				t.Errorf("Variants() mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantFlavors, VariantFlavors(tc.policy, flavors)); diff != "" {
				t.Errorf("VariantFlavors() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
