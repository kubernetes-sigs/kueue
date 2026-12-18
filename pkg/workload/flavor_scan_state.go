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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utilmaps "sigs.k8s.io/kueue/pkg/util/maps"
)

type FlavorScanState struct {
	// TriedFlavors records the set of flavors already tried in the current scan pass
	// for each PodSet and resource. An empty/nil set means that pair's scan reached
	// the end (or has not started), so its next attempt considers all flavors.
	TriedFlavors []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]

	// PlacementRejected records, per PodSet, the flavors whose topology placement
	// failed. The quota scan can stop on such a flavor before it tries the others
	// (FlavorFungibility.MayStopSearch), so without this record the next attempt
	// starts on the same flavor and never reaches the ones behind it.
	PlacementRejected []sets.Set[kueue.ResourceFlavorReference]

	// AllocatableResourceGeneration records the ClusterQueue's allocatable resource
	// generation at the time of the scan, used to check whether the scan progress is stale.
	AllocatableResourceGeneration int64

	// SchedulingCycle is the scheduling cycle that computed this assignment. It lets the
	// assignment from the immediately preceding cycle be treated as current even when the
	// ClusterQueue generation has moved on.
	SchedulingCycle int64

	// SchedulingHash is the scheduling equivalence hash of the Workload this assignment was
	// computed for. TriedFlavors is indexed by PodSet and holds flavors tried
	// for a particular set of requests, so it only carries meaning while the Workload keeps
	// the shape it had then.
	SchedulingHash EquivalenceHash
}

func NewFlavorScanState(
	podSetsCount int,
	allocatableResourceGeneration int64,
	schedulingCycle int64,
	schedulingHash EquivalenceHash,
) FlavorScanState {
	return FlavorScanState{
		TriedFlavors:                  make([]map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference], 0, podSetsCount),
		PlacementRejected:             make([]sets.Set[kueue.ResourceFlavorReference], podSetsCount),
		AllocatableResourceGeneration: allocatableResourceGeneration,
		SchedulingCycle:               schedulingCycle,
		SchedulingHash:                schedulingHash,
	}
}

func (s *FlavorScanState) Clone() *FlavorScanState {
	c := FlavorScanState{
		AllocatableResourceGeneration: s.AllocatableResourceGeneration,
		SchedulingCycle:               s.SchedulingCycle,
		SchedulingHash:                s.SchedulingHash,
	}
	// Both slices are left nil when the source is nil: a state that recorded nothing has
	// to compare equal to a zero-valued one, and cloning must not turn "no rejections"
	// into an empty slice that a later comparison reads as a difference.
	if s.TriedFlavors != nil {
		c.TriedFlavors = make([]map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference], len(s.TriedFlavors))
		for ps, resFlavors := range s.TriedFlavors {
			if resFlavors != nil {
				c.TriedFlavors[ps] = utilmaps.DeepCopySets(resFlavors)
			}
		}
	}
	if s.PlacementRejected != nil {
		c.PlacementRejected = make([]sets.Set[kueue.ResourceFlavorReference], len(s.PlacementRejected))
		for ps, rejected := range s.PlacementRejected {
			if len(rejected) > 0 {
				c.PlacementRejected[ps] = rejected.Clone()
			}
		}
	}
	return &c
}

// IsOutdated reports whether the recorded flavor assignment no longer describes
// the current state, in which case the flavor scan has to start over.
func (s *FlavorScanState) IsOutdated(
	currentCQGeneration int64,
	currentSchedulingCycle int64,
	currentSchedulingHash EquivalenceHash,
) bool {
	if features.Enabled(features.FlavorFungibilityPreserveScanProgress) {
		// Checked before the cycle age, so that a Workload whose shape changed starts over
		// even when it was assigned in the preceding cycle.
		if !s.MatchesSchedulingShape(currentSchedulingHash) {
			return true
		}
		// An assignment computed in the current or the immediately preceding cycle is not
		// treated as outdated. The ClusterQueue generation advances on every admission or
		// eviction in the Cohort, which on a busy cluster discards the flavor progress
		// recorded one cycle earlier before it can be used.
		if currentSchedulingCycle-s.SchedulingCycle <= 1 {
			return false
		}
	}
	return currentCQGeneration > s.AllocatableResourceGeneration
}

// MatchesSchedulingShape reports whether this assignment was computed for the scheduling
// shape the Workload has now. A change to the PodSets or their requests makes the recorded
// flavors describe a search that no longer applies: resuming from them could skip a
// flavor the changed Workload would now fit.
//
// An unknown hash on either side means SchedulingEquivalenceHashing is disabled and there is
// nothing to compare, so the shape is taken to be unchanged. That keeps the two features
// independent, and triedFlavorsForPodSetResource still bounds-checks the PodSet index.
func (s *FlavorScanState) MatchesSchedulingShape(current EquivalenceHash) bool {
	if s.SchedulingHash == SchedulingHashUnknown || current == SchedulingHashUnknown {
		return true
	}
	return s.SchedulingHash == current
}

// PendingFlavors returns whether there are pending flavors to try
// after the last attempt.
func (s *FlavorScanState) PendingFlavors() bool {
	if s == nil {
		// This is only reached in unit tests.
		return false
	}
	for _, podSetFlavors := range s.TriedFlavors {
		for _, flavors := range podSetFlavors {
			if len(flavors) > 0 {
				return true
			}
		}
	}
	return false
}

func (s *FlavorScanState) triedFlavorsForPodSetResource(
	ps int,
	res corev1.ResourceName,
) sets.Set[kueue.ResourceFlavorReference] {
	if !features.Enabled(features.FlavorFungibility) {
		return nil
	}
	if s == nil || ps >= len(s.TriedFlavors) {
		return nil
	}
	return s.TriedFlavors[ps][res]
}

func (s *FlavorScanState) TriedFlavorsForGroup(
	psIDs []int,
	resName corev1.ResourceName,
	currentFlavors []kueue.ResourceFlavorReference,
) sets.Set[kueue.ResourceFlavorReference] {
	for _, psID := range psIDs {
		tried := s.triedFlavorsForPodSetResource(psID, resName)
		if len(tried) == 0 {
			continue
		}
		if !tried.HasAll(currentFlavors...) {
			return tried.Clone()
		}
		break
	}
	return sets.New[kueue.ResourceFlavorReference]()
}

func (s *FlavorScanState) RestoreAfterRecompute(previous FlavorScanState) {
	for psID, recomputed := range s.TriedFlavors {
		for resName, tried := range recomputed {
			if len(tried) > 0 {
				recomputed[resName] =
					previous.triedFlavorsForPodSetResource(psID, resName).Clone()
			}
		}
	}
}

func (s *FlavorScanState) RecordPodSet(
	psID int,
	progress map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference],
) {
	if missing := psID + 1 - len(s.TriedFlavors); missing > 0 {
		s.TriedFlavors = append(s.TriedFlavors, make([]map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference], missing)...)
	}
	s.TriedFlavors[psID] = progress
}

// PlacementRejectedForGroup returns the flavors whose topology placement failed
// for any PodSet of the group. They are skipped the same way as the flavors the
// quota scan already tried.
func (s *FlavorScanState) PlacementRejectedForGroup(psIDs []int) sets.Set[kueue.ResourceFlavorReference] {
	rejected := sets.New[kueue.ResourceFlavorReference]()
	if s == nil {
		return rejected
	}
	for _, psID := range psIDs {
		if psID < 0 || psID >= len(s.PlacementRejected) {
			continue
		}
		for fName := range s.PlacementRejected[psID] {
			rejected.Insert(fName)
		}
	}
	return rejected
}

// RecordPlacementRejection marks flavor as unusable for the PodSet because its
// topology placement failed, and reports whether that is new information. A
// flavor already recorded returns false, which is what stops the caller from
// retrying the same rejection forever.
func (s *FlavorScanState) RecordPlacementRejection(psID int, flavor kueue.ResourceFlavorReference) bool {
	if s == nil || psID < 0 || flavor == "" {
		return false
	}
	if missing := psID + 1 - len(s.PlacementRejected); missing > 0 {
		s.PlacementRejected = append(s.PlacementRejected, make([]sets.Set[kueue.ResourceFlavorReference], missing)...)
	}
	if s.PlacementRejected[psID] == nil {
		s.PlacementRejected[psID] = sets.New[kueue.ResourceFlavorReference]()
	}
	if s.PlacementRejected[psID].Has(flavor) {
		return false
	}
	s.PlacementRejected[psID].Insert(flavor)
	return true
}

// InheritPlacementRejections copies the placement failures recorded in previous
// into this state. A recompute builds a fresh state, so without this the flavors
// rejected earlier in the same cycle are considered again, and a scan that needs
// two rejections to reach a usable flavor goes back to the first one instead.
func (s *FlavorScanState) InheritPlacementRejections(previous *FlavorScanState) {
	if s == nil || previous == nil {
		return
	}
	for psID, rejected := range previous.PlacementRejected {
		if len(rejected) == 0 {
			continue
		}
		if missing := psID + 1 - len(s.PlacementRejected); missing > 0 {
			s.PlacementRejected = append(s.PlacementRejected, make([]sets.Set[kueue.ResourceFlavorReference], missing)...)
		}
		if s.PlacementRejected[psID] == nil {
			s.PlacementRejected[psID] = sets.New[kueue.ResourceFlavorReference]()
		}
		s.PlacementRejected[psID] = s.PlacementRejected[psID].Union(rejected)
	}
}

// ClearPlacementRejections forgets the placement failures recorded for the
// PodSet, so the next attempt considers every flavor again. It is used once the
// scan has rejected every flavor it can: keeping the record would skip them all
// and leave the Workload with no candidate.
func (s *FlavorScanState) ClearPlacementRejections(psID int) {
	if s == nil || psID < 0 || psID >= len(s.PlacementRejected) {
		return
	}
	s.PlacementRejected[psID] = nil
}
