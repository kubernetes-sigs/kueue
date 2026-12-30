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
	"iter"

	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/workload"
)

// variantPendingResources tracks, per ConcurrentAdmission Parent, its Variants
// in the active workloads heap, the inadmissible workloads list, and inflight.
// The Variants copy the spec of their Parent, so the pending resources hold the
// requests of each Parent with pending Variants once, taken from the Variant
// added last. The requests are kept while only inflight Variants remain, so
// they are counted the same way.
//
// It has no lock of its own: PendingWorkloads calls it while holding its lock.
type variantPendingResources struct {
	parents map[workload.Reference]*parentPendingResources
}

// parentPendingResources holds the number of pending and inflight Variants of
// a Parent and its requests, which are in the pending resources total while a
// Variant is pending.
type parentPendingResources struct {
	variants    int
	inflight    int
	requests    resources.MapRequests
	draRequests map[string]resources.Amount
}

func newVariantPendingResources() *variantPendingResources {
	return &variantPendingResources{
		parents: make(map[workload.Reference]*parentPendingResources),
	}
}

// addPending records a pending Variant of the Parent key and updates total, so
// that it holds the Parent's requests once, taken from wInfo.
func (v *variantPendingResources) addPending(total resources.MapRequests, draTotal map[string]resources.Amount, key workload.Reference, wInfo *workload.Info) {
	parent, ok := v.parents[key]
	if !ok {
		parent = &parentPendingResources{}
		v.parents[key] = parent
	}
	// Replace the Parent's requests with the ones of this Variant, so an
	// update of the Variant's requests is reflected in the total.
	if parent.variants > 0 {
		total.Sub(parent.requests)
		if draTotal != nil {
			subtractDRADeviceCounts(draTotal, parent.draRequests)
		}
	}
	parent.requests = resources.MapRequests{}
	addRequests(parent.requests, wInfo)
	parent.draRequests = wInfo.DRADevicePendingCounts()
	total.Add(parent.requests)
	if draTotal != nil {
		addDRADeviceCounts(draTotal, parent.draRequests)
	}
	parent.variants++
}

// removePending removes a pending Variant of the Parent key, and removes the
// Parent's requests from total when it was the last pending Variant.
func (v *variantPendingResources) removePending(total resources.MapRequests, draTotal map[string]resources.Amount, key workload.Reference) {
	parent, ok := v.parents[key]
	if !ok {
		return
	}
	parent.variants--
	if parent.variants > 0 {
		return
	}
	total.Sub(parent.requests)
	if draTotal != nil {
		subtractDRADeviceCounts(draTotal, parent.draRequests)
	}
	if parent.inflight == 0 {
		delete(v.parents, key)
	}
}

// addInflight records that a Variant of the Parent key was checked out. Call
// it before removePending for that Variant, so the Parent's requests are kept
// when its last pending Variant is checked out. It does nothing when the
// Parent is not tracked.
func (v *variantPendingResources) addInflight(key workload.Reference) {
	if parent, ok := v.parents[key]; ok {
		parent.inflight++
	}
}

// removeInflight records that an inflight Variant of the Parent key is no
// longer inflight.
func (v *variantPendingResources) removeInflight(key workload.Reference) {
	parent, ok := v.parents[key]
	if !ok {
		return
	}
	parent.inflight--
	if parent.variants == 0 && parent.inflight == 0 {
		delete(v.parents, key)
	}
}

// inflightOnlyParents yields each Parent whose Variants are all inflight once,
// as their requests are not included in the pending totals. Look only at the
// inflight workloads, which are few, rather than at every tracked Parent.
func (v *variantPendingResources) inflightOnlyParents(inflight map[workload.Reference]*workload.Info) iter.Seq[*parentPendingResources] {
	return func(yield func(*parentPendingResources) bool) {
		var counted sets.Set[workload.Reference]
		for _, wl := range inflight {
			key := variantParentKey(wl)
			if key == "" || counted.Has(key) {
				continue
			}
			parent, ok := v.parents[key]
			if !ok || parent.variants > 0 {
				continue
			}
			if counted == nil {
				counted = sets.New[workload.Reference]()
			}
			counted.Insert(key)
			if !yield(parent) {
				return
			}
		}
	}
}
