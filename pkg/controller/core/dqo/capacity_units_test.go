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

package dqo

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	"sigs.k8s.io/kueue/pkg/resources"
	"testing"
)

func TestCapacityDistributionUnits(t *testing.T) {
	const name corev1.ResourceName = "example.com/shares"
	resources.SetDRACapacityResources(name)
	defer resources.SetDRACapacityResources()
	participants := []quotaParticipant{
		{kind: kueuealpha.ClusterQueueSubtreeRootRefKind, name: "a", uid: "a", specNominalQuota: resource.MustParse("1")},
		{kind: kueuealpha.ClusterQueueSubtreeRootRefKind, name: "b", uid: "b", specNominalQuota: resource.MustParse("1")},
	}
	got := distributeCapacityProportionally(name, resource.MustParse("501m"), participants)
	for i, want := range []string{"251m", "250m"} {
		p := participants[i]
		amount := got[getParticipantID(p.kind, p.name)]
		if !amount.Equal(resource.MustParse(want)) {
			t.Errorf("quota for %s = %s, want %s", p.name, amount.String(), want)
		}
	}
}
