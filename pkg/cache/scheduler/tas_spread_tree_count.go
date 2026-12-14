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
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
)

// PodSetGroupNameToTreeCount stores topology spread counts for one flavor by
// PodSet group. An entry present with an empty ByDomain means spreading
// applies to the group but nothing is admitted yet - distinct from an absent
// entry, which means spreading does not apply at all.
type PodSetGroupNameToTreeCount map[utiltas.PodSetGroupKey]*SpreadTreeCount

// SpreadTreeCount is how many Workloads matching a PodSet group's spreading
// selector already occupy each topology domain of one flavor.
type SpreadTreeCount struct {
	// Total is the number of matching Workloads, each counted once. It is not
	// the sum of ByDomain: a Workload occupies one domain per rule level, so
	// it contributes to several entries there but only one here. Total is the
	// denominator for a rule at the topology's root level.
	Total int32

	// ByDomain is the number of matching Workloads occupying each domain.
	ByDomain map[utiltas.TopologyDomainID]int32
}

type TopologySpreadCountsOption func(*topologySpreadCountsOptions)

type topologySpreadCountsOptions struct {
	simulateEmpty bool
}

// WithSpreadCountsSimulateEmpty allows looking for the assignment under the
// assumption that all TAS workloads are preempted.
func WithSpreadCountsSimulateEmpty(simulateEmpty bool) TopologySpreadCountsOption {
	return func(o *topologySpreadCountsOptions) {
		o.simulateEmpty = simulateEmpty
	}
}

// inCycleTopologySpreading lets topology spreading count the placements made
// earlier in this cycle. It is kept apart from Workloads so preemption
// candidates don't change.
type inCycleTopologySpreading struct {
	admitted       map[workload.Reference]*kueue.Workload
	readmitted     map[workload.Reference]*kueue.Workload
	replacedSlices sets.Set[workload.Reference]
}

func (s *inCycleTopologySpreading) record(wl *kueue.Workload, replacedSlice *workload.Info, readmitted bool) {
	if replacedSlice != nil {
		if s.replacedSlices == nil {
			s.replacedSlices = sets.New[workload.Reference]()
		}
		s.replacedSlices.Insert(workload.Key(replacedSlice.Obj))
	}
	key := workload.Key(wl)
	if readmitted {
		if s.readmitted == nil {
			s.readmitted = make(map[workload.Reference]*kueue.Workload)
		}
		s.readmitted[key] = wl
		return
	}
	if s.admitted == nil {
		s.admitted = make(map[workload.Reference]*kueue.Workload)
	}
	s.admitted[key] = wl
}

// forEach calls fn for each Workload that topology spreading counts: those in
// workloads, with this cycle's readmissions in place of their entries and
// replaced slices left out, then this cycle's new admissions.
func (s *inCycleTopologySpreading) forEach(workloads map[workload.Reference]*workload.Info, fn func(workload.Reference, *kueue.Workload)) {
	for key, existing := range workloads {
		if s.replacedSlices.Has(key) {
			continue
		}
		obj := existing.Obj
		if readmitted, ok := s.readmitted[key]; ok {
			obj = readmitted
		}
		fn(key, obj)
	}
	for key, admitted := range s.admitted {
		fn(key, admitted)
	}
}

// RecordAdmittedThisCycle makes topology spreading count a Workload admitted
// earlier in the same cycle, assuming its admission write succeeds. Call it
// outside removal simulations: it checks Workloads to spot readmissions.
// replacedSlice is the workload slice wl replaces, if any. It stays in
// Workloads with its usage released, but is no longer counted, so the job is
// counted once, through wl.
func (c *ClusterQueueSnapshot) RecordAdmittedThisCycle(wl *kueue.Workload, replacedSlice *workload.Info) {
	if !features.Enabled(features.TASTopologySpreading) {
		return
	}
	_, readmitted := c.Workloads[workload.Key(wl)]
	c.inCycleTopologySpreading.record(wl, replacedSlice, readmitted)
}

// topologySpreadCountsForFlavor counts, for a single flavor, how many
// Workloads matching each spreading PodSet group's selector already occupy the
// flavor's domains. Returns nil when spreading applies to none of the PodSets
// requesting the flavor.
func (c *ClusterQueueSnapshot) topologySpreadCountsForFlavor(
	wl *workload.Info,
	flavor kueue.ResourceFlavorReference,
	flavorRequests FlavorTASRequests,
	options ...TopologySpreadCountsOption,
) PodSetGroupNameToTreeCount {
	// Gated in the callee rather than at the call site, so every current and
	// future caller is covered and the scan below never runs while the feature
	// is off.
	if !features.Enabled(features.TASTopologySpreading) {
		return nil
	}
	if wl == nil || len(wl.TopologySpreading) == 0 {
		return nil
	}
	tasFlavor := c.TASFlavors[flavor]
	if tasFlavor == nil {
		return nil
	}

	opts := &topologySpreadCountsOptions{}
	for _, opt := range options {
		opt(opts)
	}

	groupCounts := make(PodSetGroupNameToTreeCount)
	for i := range flavorRequests {
		groupKey := utiltas.GroupKeyForPodSet(flavorRequests[i].PodSet)
		if wl.TopologySpreading[groupKey] != nil {
			groupCounts[groupKey] = &SpreadTreeCount{ByDomain: make(map[utiltas.TopologyDomainID]int32)}
		}
	}
	if len(groupCounts) == 0 {
		return nil
	}
	if opts.simulateEmpty {
		return groupCounts
	}

	// A Workload being re-placed - an elastic scale-up, or a re-nomination
	// after its first pass - is already in the snapshot and matches its own
	// selector, so counting it would let it exhaust the share of the very
	// domain it is running in and ban itself from staying there.
	selfKey := workload.Key(wl.Obj)

	for groupKey, counts := range groupCounts {
		spec := wl.TopologySpreading[groupKey]
		selector := spec.Selector()
		count := func(key workload.Reference, obj *kueue.Workload) {
			if key == selfKey {
				return
			}
			if obj.Namespace != wl.Obj.Namespace || !selector.Matches(labels.Set(obj.Labels)) {
				return
			}

			occupied := tasFlavor.occupiedDomainsForGroup(obj, flavor, groupKey, spec.Rules)
			if occupied.Len() == 0 {
				return
			}
			counts.Total++
			for domainID := range occupied {
				counts.ByDomain[domainID]++
			}
		}
		c.inCycleTopologySpreading.forEach(c.Workloads, count)
	}
	return groupCounts
}

func (s *TASFlavorSnapshot) occupiedDomainsForGroup(
	obj *kueue.Workload,
	flavor kueue.ResourceFlavorReference,
	groupKey utiltas.PodSetGroupKey,
	rules []utiltas.SpreadingRule,
) sets.Set[utiltas.TopologyDomainID] {
	occupied := sets.New[utiltas.TopologyDomainID]()
	for i := range obj.Spec.PodSets {
		ps := &obj.Spec.PodSets[i]
		if utiltas.GroupKeyForPodSet(ps) != groupKey {
			continue
		}
		psa := findPSA(obj, ps.Name)
		// Tested before the assignment itself so that the ordinary case - a
		// Workload admitted to some other flavor - stays out of the log below.
		if psa != nil && !podSetAssignmentUsesFlavor(psa, flavor) {
			continue
		}
		if psa == nil || psa.TopologyAssignment == nil {
			s.log.V(4).Info("Skipping PodSet while counting topology spreading, no topology assignment",
				"workload", klog.KObj(obj), "podSet", ps.Name, "resourceFlavor", klog.KRef("", string(flavor)),
				"hasPodSetAssignment", psa != nil)
			continue
		}

		for domain := range utiltas.InternalSeqFrom(psa.TopologyAssignment) {
			// Resolved through the tree's own index rather than by rebuilding a
			// level-values path: a published assignment names the declared
			// levels, the hostname level, or the whole tree depending on the
			// Topology, and only the tree knows a domain's ID at each level -
			// a leaf's is the hostname or node name alone, not its full path.
			assignedDomain := s.domainForAssignmentValues(psa.TopologyAssignment.Levels, domain.Values)
			if assignedDomain == nil {
				s.log.V(4).Info("Skipping domain while counting topology spreading, it is not in the flavor topology",
					"workload", klog.KObj(obj), "podSet", ps.Name, "topology", klog.KRef("", string(s.topologyName)),
					"levels", psa.TopologyAssignment.Levels, "values", domain.Values)
				continue
			}
			for _, rule := range rules {
				levelIdx, found := s.resolveLevelIdx(rule.TopologyKey)
				if !found {
					continue
				}
				ruleDomain := ancestorAtLevel(assignedDomain, levelIdx)
				if ruleDomain == nil {
					// The Workload is placed above this rule's level, so it
					// spans every domain there and pins none of them.
					continue
				}
				occupied.Insert(ruleDomain.id)
				// Also record the parent domain: evaluateSpreadRule needs its
				// occupancy as the denominator for this rule's threshold check.
				if parent := ruleDomain.parent; parent != nil {
					occupied.Insert(parent.id)
				}
			}
		}
	}
	return occupied
}

func podSetAssignmentUsesFlavor(psa *kueue.PodSetAssignment, flavor kueue.ResourceFlavorReference) bool {
	for _, assignedFlavor := range psa.Flavors {
		if assignedFlavor == flavor {
			return true
		}
	}
	return false
}
