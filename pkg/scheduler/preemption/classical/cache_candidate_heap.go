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

package classical

import schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"

// bucketHeap merges bucket heads in comparator order, preserving bucket order
// when candidates compare equal.
type bucketHeap struct {
	buckets []*bucket
	cmp     schdcache.CandidateOrderComparator
}

func (h *bucketHeap) Len() int { return len(h.buckets) }

func (h *bucketHeap) lessBuckets(a, b *bucket) bool {
	if cmp := h.cmp(a.top(), b.top()); cmp != 0 {
		return cmp < 0
	}
	return a.heapOrder < b.heapOrder
}

func (h *bucketHeap) init() {
	for i := len(h.buckets)/2 - 1; i >= 0; i-- {
		h.down(i)
	}
}

func (h *bucketHeap) push(b *bucket) {
	h.buckets = append(h.buckets, b)
	for i := len(h.buckets) - 1; i > 0; {
		parent := (i - 1) / 2
		if !h.lessBuckets(h.buckets[i], h.buckets[parent]) {
			break
		}
		h.buckets[i], h.buckets[parent] = h.buckets[parent], h.buckets[i]
		i = parent
	}
}

func (h *bucketHeap) pop() *bucket {
	last := len(h.buckets) - 1
	b := h.buckets[0]
	h.buckets[0] = h.buckets[last]
	h.buckets[last] = nil
	h.buckets = h.buckets[:last]
	if last > 0 {
		h.down(0)
	}
	return b
}

func (h *bucketHeap) down(i int) {
	for {
		left := 2*i + 1
		if left >= len(h.buckets) {
			return
		}
		best := left
		if right := left + 1; right < len(h.buckets) && h.lessBuckets(h.buckets[right], h.buckets[left]) {
			best = right
		}
		if !h.lessBuckets(h.buckets[best], h.buckets[i]) {
			return
		}
		h.buckets[i], h.buckets[best] = h.buckets[best], h.buckets[i]
		i = best
	}
}
