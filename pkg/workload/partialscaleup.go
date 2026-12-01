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
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
)

// ElasticPartialScaleUpEnabled reports whether the scheduler may use an elastic floor.
func ElasticPartialScaleUpEnabled(wl *kueue.Workload) bool {
	return features.Enabled(features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp) && IsElasticWorkload(wl)
}

// PartialScaleUpFloor returns the count down to which the scheduler may partially admit the PodSet
// of an elastic partial scale-up Workload: its stored floor capped at its count. It returns nil when
// no floor is stored, so the PodSet is admitted with all of its count or not at all.
func PartialScaleUpFloor(wl *kueue.Workload, ps *kueue.PodSet) *int32 {
	if !ElasticPartialScaleUpEnabled(wl) {
		return nil
	}
	if ps.PartialScaleUp != nil {
		if ps.PartialScaleUp.MinCount == nil {
			return nil
		}
		return new(min(*ps.PartialScaleUp.MinCount, ps.Count))
	}
	// A MultiKueue worker receives the manager's spec without its admission history.
	// Honor the dispatched legacy floor, including on a freshly redispatched initial slice.
	_, dispatched := wl.Labels[kueue.MultiKueueOriginLabel]
	if ps.MinCount != nil && (dispatched || wl.Annotations[constants.WorkloadSliceReplacementForAnnotation] != "" || HasEverBeenAdmitted(wl)) {
		return new(min(*ps.MinCount, ps.Count))
	}
	return nil
}

// HasPartialScaleUpFloor reports whether any PodSet of wl has a PartialScaleUpFloor.
func HasPartialScaleUpFloor(wl *kueue.Workload) bool {
	for i := range wl.Spec.PodSets {
		if PartialScaleUpFloor(wl, &wl.Spec.PodSets[i]) != nil {
			return true
		}
	}
	return false
}

// PartialScaleUpFloorAfterResize returns the floor for an in-place resize under
// the partial scale-up strategy. The initial slice needs its full target until
// first admission. After that, its previous target is the floor if the slice
// has no stored floor yet. A smaller target always lowers the floor.
func PartialScaleUpFloorAfterResize(wl *kueue.Workload, ps *kueue.PodSet, count int32) *int32 {
	if !ElasticPartialScaleUpEnabled(wl) {
		return nil
	}
	if floor := PartialScaleUpFloor(wl, ps); floor != nil {
		return new(min(*floor, count))
	}
	if count != ps.Count && HasEverBeenAdmitted(wl) {
		return new(min(ps.Count, count))
	}
	return nil
}

// ApplyWorkloadSliceCounts applies the Job's current targets and carries forward
// the slice's readmission floors in the same Workload update.
func ApplyWorkloadSliceCounts(wl *kueue.Workload, counts PodSetsCounts, scaleUpStrategy string) {
	partial := ElasticPartialScaleUpEnabled(wl) && scaleUpStrategy == constants.ElasticJobScaleUpStrategyPartial
	if IsElasticWorkload(wl) {
		reserved := HasQuotaReservation(wl)
		for i := range wl.Spec.PodSets {
			ps := &wl.Spec.PodSets[i]
			count, found := counts[ps.Name]
			if !found {
				continue
			}
			switch {
			case partial && ps.PartialScaleUp != nil:
				ps.PartialScaleUp.MinCount = PartialScaleUpFloorAfterResize(wl, ps, count)
			case partial && !reserved:
				if floor := PartialScaleUpFloorAfterResize(wl, ps, count); floor != nil {
					ps.MinCount = floor
				} else if ps.MinCount != nil {
					// The legacy scheduler needs the full current target until first admission.
					ps.MinCount = new(count)
				}
			case count < ps.Count:
				// Older MultiKueue workers can reject changes to reserved legacy
				// minimums. Cap stored floors only when the new count requires it,
				// including after a gate or strategy change.
				if ps.MinCount != nil {
					ps.MinCount = new(min(*ps.MinCount, count))
				}
				if ps.PartialScaleUp != nil && ps.PartialScaleUp.MinCount != nil {
					ps.PartialScaleUp.MinCount = new(min(*ps.PartialScaleUp.MinCount, count))
				}
			}
		}
	}
	ApplyPodSetCounts(wl, counts)
}
