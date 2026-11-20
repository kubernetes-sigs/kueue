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

package was

import (
	schedcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/workload"
)

// committedVictimsFilter wraps the PreemptionFilter of the search for
// preemption targets, i.e. the preemption strategy, to handle the committed
// victims: the search runs with them removed from the snapshot (see
// Snapshot.SimulateCommittedVictimsRemoval), and scheduler-library unpreempts
// them to check whether the Workload fits without waiting for them. Other
// Workloads go to the wrapped filter.
type committedVictimsFilter struct {
	simulator.PreemptionFilter
	snapshot *schedcache.Snapshot
}

var _ simulator.PreemptionFilter = (*committedVictimsFilter)(nil)

func withCommittedVictims(snapshot *schedcache.Snapshot, filter simulator.PreemptionFilter) *committedVictimsFilter {
	return &committedVictimsFilter{PreemptionFilter: filter, snapshot: snapshot}
}

func (f *committedVictimsFilter) PreemptWorkload(wlKey workload.Reference) {
	if wl, found := f.snapshot.CommittedVictims().Workloads[wlKey]; found {
		if f.snapshot.HasWorkload(wl) {
			f.snapshot.RemoveWorkload(wl)
		}
		return
	}
	f.PreemptionFilter.PreemptWorkload(wlKey)
}

func (f *committedVictimsFilter) UnpreemptWorkload(wlKey workload.Reference) {
	if wl, found := f.snapshot.CommittedVictims().Workloads[wlKey]; found {
		if !f.snapshot.HasWorkload(wl) {
			f.snapshot.AddWorkload(wl)
		}
		return
	}
	f.PreemptionFilter.UnpreemptWorkload(wlKey)
}

// Reset removes again the committed victims left unpreempted.
// scheduler-library does not guarantee the final state of the filter
// when the Workload does not fit.
func (f *committedVictimsFilter) Reset() {
	for wlKey := range f.snapshot.CommittedVictims().Workloads {
		f.PreemptWorkload(wlKey)
	}
}
