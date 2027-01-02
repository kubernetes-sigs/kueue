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

package scheduler

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/resources"
	"testing"
)

func TestCapacityQuotaUnits(t *testing.T) {
	const name corev1.ResourceName = "example.com/shares"
	resources.SetDRACapacityResources(name)
	defer resources.SetDRACapacityResources()
	quotas := createResourceQuotas([]kueue.ResourceGroup{{
		CoveredResources: []corev1.ResourceName{name},
		Flavors: []kueue.FlavorQuotas{{
			Name: "gpu", Resources: []kueue.ResourceQuota{{
				Name: name, NominalQuota: resource.MustParse("1"),
				BorrowingLimit: new(resource.MustParse("500m")), LendingLimit: new(resource.MustParse("250m")),
			}},
		}},
	}})
	q := quotas[resources.FlavorResource{Flavor: "gpu", Resource: name}]
	pod := resources.AmountFromQuantity(name, resource.MustParse("250m"))
	if !q.Nominal.Equal(pod.MulInt64(4)) || !q.BorrowingLimit.Equal(pod.MulInt64(2)) || !q.LendingLimit.Equal(pod) {
		t.Errorf("quota %+v and per-Pod charge %s use different units", q, pod)
	}
}
