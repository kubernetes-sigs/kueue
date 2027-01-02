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

package resources

import (
	"strings"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

// The Kueue manager configures capacity names before constructing any
// requests or quotas. Readers only see an immutable snapshot. A nil snapshot
// keeps the default path free of locking and map lookups.
var capacityResources atomic.Pointer[sets.Set[corev1.ResourceName]]

// SetDRACapacityResources sets the full list of configured DRA capacity
// names for this process. Call it only at startup, before accounting starts.
// A change to the scale would invalidate any Amounts already held in memory.
func SetDRACapacityResources(names ...corev1.ResourceName) {
	next := sets.New[corev1.ResourceName]()
	for _, name := range names {
		// Never change the units of native byte and Pod counts.
		switch name {
		case corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage, corev1.ResourceStorage, corev1.ResourcePods:
			continue
		}
		if !strings.HasPrefix(string(name), corev1.ResourceHugePagesPrefix) {
			next.Insert(name)
		}
	}
	if len(next) == 0 {
		capacityResources.Store(nil)
		return
	}
	capacityResources.Store(&next)
}

// AccountingScale returns the decimal scale of the unit used internally.
// It depends on the resource, never on whether its current value is integral.
func AccountingScale(name corev1.ResourceName) int {
	if name == corev1.ResourceCPU {
		return 3
	}
	if names := capacityResources.Load(); names != nil && names.Has(name) {
		return 3
	}
	return 0
}
