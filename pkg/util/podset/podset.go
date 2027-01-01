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

package podset

import (
	"slices"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

func FindPodSetByName(podSets []kueue.PodSet, name kueue.PodSetReference) *kueue.PodSet {
	for i := range podSets {
		if podSets[i].Name == name {
			return new(podSets[i])
		}
	}
	return nil
}

// SpecIndexes maps items identified by PodSet name to their indexes in podSets.
// It returns -1 for items with no matching PodSet.
func SpecIndexes[T any](podSets []kueue.PodSet, items []T, name func(*T) kueue.PodSetReference) []int {
	indexes := make([]int, len(items))
	for i := range items {
		itemName := name(&items[i])
		indexes[i] = slices.IndexFunc(podSets, func(ps kueue.PodSet) bool { return ps.Name == itemName })
	}
	return indexes
}
