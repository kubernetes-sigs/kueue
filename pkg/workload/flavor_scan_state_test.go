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

package workload

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
)

func TestAssignmentClusterQueueState(t *testing.T) {
	cases := map[string]struct {
		state              *FlavorScanState
		wantPendingFlavors bool
	}{
		"no info": {
			wantPendingFlavors: false,
		},
		"all done": {
			state: &FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					{
						corev1.ResourceCPU:    nil,
						corev1.ResourceMemory: nil,
					},
					{
						corev1.ResourceMemory: nil,
					},
				},
			},
			wantPendingFlavors: false,
		},
		"some pending": {
			state: &FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					{
						corev1.ResourceCPU:    sets.New[kueue.ResourceFlavorReference]("flavor-0"),
						corev1.ResourceMemory: nil,
					},
					{
						corev1.ResourceMemory: sets.New[kueue.ResourceFlavorReference]("flavor-0", "flavor-1"),
					},
				},
			},
			wantPendingFlavors: true,
		},
		"all pending": {
			state: &FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					{
						corev1.ResourceCPU:    sets.New[kueue.ResourceFlavorReference]("flavor-0", "flavor-1"),
						corev1.ResourceMemory: sets.New[kueue.ResourceFlavorReference]("flavor-0"),
					},
					{
						corev1.ResourceMemory: sets.New[kueue.ResourceFlavorReference]("flavor-0", "flavor-1"),
					},
				},
			},
			wantPendingFlavors: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := tc.state.PendingFlavors()
			if got != tc.wantPendingFlavors {
				t.Errorf("state.PendingFlavors() = %t, want %t", got, tc.wantPendingFlavors)
			}
		})
	}
}

func TestFlavorScanStateOutdated(t *testing.T) {
	tests := map[string]struct {
		// preserveProgress enables features.FlavorFungibilityPreserveScanProgress.
		preserveProgress       bool
		currentSchedulingCycle int64
		last                   *FlavorScanState
		currentCQGeneration    int64
		currentSchedulingHash  EquivalenceHash
		want                   bool
	}{
		"Cluster queue allocatableResourceIncreasedGen increased": {
			currentSchedulingCycle: 5,
			last: &FlavorScanState{
				AllocatableResourceGeneration: 0,
				SchedulingCycle:               1,
			},
			currentCQGeneration: 1,
			want:                true,
		},
		"AllocatableResourceGeneration not increased": {
			currentSchedulingCycle: 5,
			last: &FlavorScanState{
				AllocatableResourceGeneration: 0,
				SchedulingCycle:               1,
			},
			currentCQGeneration: 0,
			want:                false,
		},
		"assignment from the immediately preceding cycle survives a generation bump": {
			preserveProgress:       true,
			currentSchedulingCycle: 5,
			last: &FlavorScanState{
				AllocatableResourceGeneration: 0,
				SchedulingCycle:               4,
			},
			currentCQGeneration: 1,
			want:                false,
		},
		"assignment from the current cycle survives a generation bump": {
			preserveProgress:       true,
			currentSchedulingCycle: 5,
			last: &FlavorScanState{
				AllocatableResourceGeneration: 0,
				SchedulingCycle:               5,
			},
			currentCQGeneration: 1,
			want:                false,
		},
		"assignment older than one cycle falls back to the generation check": {
			preserveProgress:       true,
			currentSchedulingCycle: 5,
			last: &FlavorScanState{
				AllocatableResourceGeneration: 0,
				SchedulingCycle:               3,
			},
			currentCQGeneration: 1,
			want:                true,
		},
		"a changed scheduling shape starts the scan over even in the preceding cycle": {
			preserveProgress:       true,
			currentSchedulingCycle: 5,
			last: &FlavorScanState{
				AllocatableResourceGeneration: 0,
				SchedulingCycle:               4,
				SchedulingHash:                "shape-a",
			},
			currentCQGeneration:   0,
			currentSchedulingHash: "shape-b",
			want:                  true,
		},
		"an unchanged scheduling shape keeps the preceding cycle's assignment": {
			preserveProgress:       true,
			currentSchedulingCycle: 5,
			last: &FlavorScanState{
				AllocatableResourceGeneration: 0,
				SchedulingCycle:               4,
				SchedulingHash:                "shape-a",
			},
			currentCQGeneration:   1,
			currentSchedulingHash: "shape-a",
			want:                  false,
		},
		"an unknown hash is not treated as a shape change": {
			preserveProgress:       true,
			currentSchedulingCycle: 5,
			last: &FlavorScanState{
				AllocatableResourceGeneration: 0,
				SchedulingCycle:               4,
				SchedulingHash:                SchedulingHashUnknown,
			},
			currentCQGeneration:   1,
			currentSchedulingHash: "shape-b",
			want:                  false,
		},
		"without the gate a changed scheduling shape is ignored": {
			preserveProgress:       false,
			currentSchedulingCycle: 5,
			last: &FlavorScanState{
				AllocatableResourceGeneration: 0,
				SchedulingCycle:               4,
				SchedulingHash:                "shape-a",
			},
			currentCQGeneration:   0,
			currentSchedulingHash: "shape-b",
			want:                  false,
		},
		"without the gate the preceding cycle gets no special treatment": {
			preserveProgress:       false,
			currentSchedulingCycle: 5,
			last: &FlavorScanState{
				AllocatableResourceGeneration: 0,
				SchedulingCycle:               4,
			},
			currentCQGeneration: 1,
			want:                true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.FlavorFungibilityPreserveScanProgress, tt.preserveProgress)
			if got := tt.last.IsOutdated(tt.currentCQGeneration, tt.currentSchedulingCycle, tt.currentSchedulingHash); got != tt.want {
				t.Errorf("IsOutdated() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMatchesSchedulingShape(t *testing.T) {
	tests := map[string]struct {
		recorded EquivalenceHash
		current  EquivalenceHash
		want     bool
	}{
		"same shape": {
			recorded: "shape-a",
			current:  "shape-a",
			want:     true,
		},
		"different shape": {
			recorded: "shape-a",
			current:  "shape-b",
			want:     false,
		},
		"unknown hash recorded is not a shape change": {
			recorded: SchedulingHashUnknown,
			current:  "shape-a",
			want:     true,
		},
		"unknown current hash is not a shape change": {
			recorded: "shape-a",
			current:  SchedulingHashUnknown,
			want:     true,
		},
		"both unknown": {
			recorded: SchedulingHashUnknown,
			current:  SchedulingHashUnknown,
			want:     true,
		},
		// An empty hash is not the unknown sentinel. The requeue path blanks the hash
		// only to force a recompute within the same update, so an empty value on
		// either side means the two hashes describe different things and the recorded
		// progress must not be reused.
		"empty recorded hash does not match a real one": {
			recorded: "",
			current:  "shape-a",
			want:     false,
		},
		"empty current hash does not match a real one": {
			recorded: "shape-a",
			current:  "",
			want:     false,
		},
		"both empty": {
			recorded: "",
			current:  "",
			want:     true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			state := FlavorScanState{SchedulingHash: tc.recorded}
			if got := state.MatchesSchedulingShape(tc.current); got != tc.want {
				t.Errorf("MatchesSchedulingShape(%q) = %v, want %v", tc.current, got, tc.want)
			}
		})
	}
}

func TestFlavorScanStateRecordPodSet(t *testing.T) {
	state := NewFlavorScanState(1, 3, 7, "shape-a")
	first := map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
		corev1.ResourceCPU: sets.New[kueue.ResourceFlavorReference]("flavor-a"),
	}
	state.RecordPodSet(0, first)

	// A PodSet index beyond the capacity the state was created with grows the slice
	// instead of panicking, and leaves the untouched index empty.
	third := map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
		corev1.ResourceCPU: sets.New[kueue.ResourceFlavorReference]("flavor-c"),
	}
	state.RecordPodSet(2, third)
	if len(state.TriedFlavors) != 3 {
		t.Fatalf("TriedFlavors has %d entries, want 3", len(state.TriedFlavors))
	}
	if state.TriedFlavors[1] != nil {
		t.Errorf("PodSet 1 was never recorded, got %v", state.TriedFlavors[1])
	}
	if got := state.triedFlavorsForPodSetResource(2, corev1.ResourceCPU); !got.Equal(sets.New[kueue.ResourceFlavorReference]("flavor-c")) {
		t.Errorf("PodSet 2 tried flavors = %v, want [flavor-c]", got)
	}

	// Recording the same PodSet again replaces its progress rather than merging.
	state.RecordPodSet(0, map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
		corev1.ResourceCPU: sets.New[kueue.ResourceFlavorReference]("flavor-b"),
	})
	if got := state.triedFlavorsForPodSetResource(0, corev1.ResourceCPU); !got.Equal(sets.New[kueue.ResourceFlavorReference]("flavor-b")) {
		t.Errorf("PodSet 0 tried flavors = %v, want [flavor-b] after the second record", got)
	}
}

func TestFlavorScanStateTriedFlavorsForGroup(t *testing.T) {
	flavorA := kueue.ResourceFlavorReference("flavor-a")
	flavorB := kueue.ResourceFlavorReference("flavor-b")
	state := NewFlavorScanState(2, 0, 0, "shape-a")
	state.RecordPodSet(0, map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
		corev1.ResourceCPU: sets.New(flavorA),
	})

	// The first PodSet with progress answers for the group, so a current flavor it
	// has not tried yet comes back as the set to skip.
	got := state.TriedFlavorsForGroup([]int{0, 1}, corev1.ResourceCPU, []kueue.ResourceFlavorReference{flavorA, flavorB})
	if !got.Equal(sets.New(flavorA)) {
		t.Errorf("TriedFlavorsForGroup = %v, want [flavor-a]", got)
	}

	// Once that progress already covers the current flavors there is nothing left to
	// skip, so the group reports an empty set rather than a dead end.
	got = state.TriedFlavorsForGroup([]int{0, 1}, corev1.ResourceCPU, []kueue.ResourceFlavorReference{flavorA})
	if len(got) != 0 {
		t.Errorf("TriedFlavorsForGroup = %v, want empty", got)
	}

	// A PodSet with no progress is skipped in favour of the next one in the group.
	got = state.TriedFlavorsForGroup([]int{1, 0}, corev1.ResourceCPU, []kueue.ResourceFlavorReference{flavorB})
	if !got.Equal(sets.New(flavorA)) {
		t.Errorf("TriedFlavorsForGroup = %v, want [flavor-a] from the second PodSet", got)
	}

	// With no progress anywhere the group has nothing to skip.
	if got := state.TriedFlavorsForGroup([]int{1, 2}, corev1.ResourceCPU, []kueue.ResourceFlavorReference{flavorA}); len(got) != 0 {
		t.Errorf("TriedFlavorsForGroup = %v, want empty when no PodSet has progress", got)
	}
}

func TestFlavorScanStateRestoreAfterRecompute(t *testing.T) {
	flavorA := kueue.ResourceFlavorReference("flavor-a")
	flavorB := kueue.ResourceFlavorReference("flavor-b")
	flavorC := kueue.ResourceFlavorReference("flavor-c")

	previous := NewFlavorScanState(2, 0, 1, "shape-a")
	previous.RecordPodSet(0, map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
		corev1.ResourceCPU: sets.New(flavorA),
	})
	previous.RecordPodSet(1, map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
		corev1.ResourceCPU: sets.New(flavorB),
	})

	recomputed := NewFlavorScanState(2, 0, 1, "shape-a")
	recomputed.RecordPodSet(0, map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
		corev1.ResourceCPU: sets.New(flavorC),
	})
	recomputed.RecordPodSet(1, map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{})

	recomputed.RestoreAfterRecompute(previous)

	// A PodSet the recompute touched keeps the nomination's progress.
	if got := recomputed.triedFlavorsForPodSetResource(0, corev1.ResourceCPU); !got.Equal(sets.New(flavorA)) {
		t.Errorf("PodSet 0 tried flavors = %v, want the nomination's [flavor-a]", got)
	}
	// A PodSet the recompute left empty loses the earlier progress: the restore only
	// fills entries the recompute recorded something for.
	if got := recomputed.triedFlavorsForPodSetResource(1, corev1.ResourceCPU); len(got) != 0 {
		t.Errorf("PodSet 1 tried flavors = %v, want empty after the recompute", got)
	}
}

func TestFlavorScanStateClone(t *testing.T) {
	flavorA := kueue.ResourceFlavorReference("flavor-a")
	source := NewFlavorScanState(1, 4, 9, "shape-a")
	source.RecordPodSet(0, map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
		corev1.ResourceCPU: sets.New(flavorA),
	})

	clone := source.Clone()
	if clone == &source {
		t.Fatal("Clone returned the same pointer")
	}
	if clone.SchedulingHash != source.SchedulingHash ||
		clone.SchedulingCycle != source.SchedulingCycle ||
		clone.AllocatableResourceGeneration != source.AllocatableResourceGeneration {
		t.Errorf("Clone did not copy the scalar fields: %+v", clone)
	}
	if len(clone.TriedFlavors) != len(source.TriedFlavors) {
		t.Fatalf("Clone has %d PodSet entries, want %d", len(clone.TriedFlavors), len(source.TriedFlavors))
	}

	// The inner sets are copied, so recording more progress on the source does not
	// change the clone.
	source.RecordPodSet(0, map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
		corev1.ResourceCPU: sets.New[kueue.ResourceFlavorReference]("flavor-b"),
	})
	source.TriedFlavors[0][corev1.ResourceCPU].Insert("flavor-c")
	if got := clone.triedFlavorsForPodSetResource(0, corev1.ResourceCPU); !got.Equal(sets.New(flavorA)) {
		t.Errorf("clone tried flavors = %v, want [flavor-a] unaffected by the source", got)
	}

	// A state that recorded nothing still clones to an empty slice; the length is what
	// callers rely on, whether the copy is nil or empty.
	empty := NewFlavorScanState(0, 0, 0, "shape-a")
	if got := empty.Clone(); len(got.TriedFlavors) != 0 {
		t.Errorf("cloning an empty state produced %d PodSet entries", len(got.TriedFlavors))
	}
}
