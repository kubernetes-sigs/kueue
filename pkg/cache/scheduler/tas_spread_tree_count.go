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
	utilpodset "sigs.k8s.io/kueue/pkg/util/podset"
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

// PodSetTopologyPlacement describes one PodSet's planned TAS flavor and
// topology assignment, for verifying that a nominated placement still
// satisfies topology spreading rules later in the scheduling cycle.
type PodSetTopologyPlacement struct {
	PodSetName         kueue.PodSetReference
	Flavor             kueue.ResourceFlavorReference
	TopologyAssignment *utiltas.TopologyAssignment
}

// TopologySpreadingCheckResult describes whether a Workload's planned topology
// placements still satisfy its topology spreading rules against the
// ClusterQueue's current counts.
type TopologySpreadingCheckResult int

const (
	// TopologySpreadingCheckOk indicates every planned placement satisfies
	// all Required and Preferred spreading rules.
	TopologySpreadingCheckOk TopologySpreadingCheckResult = iota

	// TopologySpreadingCheckPreferredExceeded indicates no Required rule is
	// violated, but at least one planned placement now exceeds a Preferred
	// rule's maxShareAllowingPlacement threshold.
	TopologySpreadingCheckPreferredExceeded

	// TopologySpreadingCheckRequiredViolated indicates at least one planned
	// placement now violates a Required spreading rule.
	TopologySpreadingCheckRequiredViolated
)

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
	c.spreadingCycleGeneration++
	if replacedSlice != nil {
		if c.replacedSlicesThisCycle == nil {
			c.replacedSlicesThisCycle = sets.New[workload.Reference]()
		}
		c.replacedSlicesThisCycle.Insert(workload.Key(replacedSlice.Obj))
	}
	key := workload.Key(wl)
	if _, readmitted := c.Workloads[key]; readmitted {
		if c.readmittedThisCycle == nil {
			c.readmittedThisCycle = make(map[workload.Reference]*kueue.Workload)
		}
		c.readmittedThisCycle[key] = wl
		return
	}
	if c.admittedThisCycle == nil {
		c.admittedThisCycle = make(map[workload.Reference]*kueue.Workload)
	}
	c.admittedThisCycle[key] = wl
}

// SpreadingCycleGeneration returns a monotonically increasing counter that
// advances each time a Workload is recorded as admitted in this ClusterQueue
// during the current scheduling cycle.
func (c *ClusterQueueSnapshot) SpreadingCycleGeneration() uint64 {
	return c.spreadingCycleGeneration
}

// CheckTopologySpreading checks whether wl's planned topology placements still
// satisfy its topology spreading rules against this ClusterQueue's current
// counts, including workloads admitted earlier in the same scheduling cycle.
func (c *ClusterQueueSnapshot) CheckTopologySpreading(
	wl *workload.Info,
	placements []PodSetTopologyPlacement,
) TopologySpreadingCheckResult {
	if !features.Enabled(features.TASTopologySpreading) {
		return TopologySpreadingCheckOk
	}
	if wl == nil || wl.Obj == nil || len(wl.TopologySpreading) == 0 || len(placements) == 0 {
		return TopologySpreadingCheckOk
	}
	// Node replacement repairs an already-admitted Workload without applying
	// topology spreading (matching findGroupAssignments).
	if workload.HasUnhealthyNodes(wl.Obj) && wl.Obj.Status.Admission != nil {
		return TopologySpreadingCheckOk
	}

	type checkedPlacement struct {
		placement PodSetTopologyPlacement
		groupKey  utiltas.PodSetGroupKey
	}
	byFlavor := make(map[kueue.ResourceFlavorReference][]checkedPlacement)
	requestsByFlavor := make(map[kueue.ResourceFlavorReference]FlavorTASRequests)

	for _, p := range placements {
		if p.TopologyAssignment == nil || len(p.TopologyAssignment.Domains) == 0 {
			continue
		}
		ps := utilpodset.FindPodSetByName(wl.Obj.Spec.PodSets, p.PodSetName)
		if ps == nil || !isRequired(ps.TopologyRequest) {
			continue
		}
		// Skip PodSets that already held a topology assignment before this
		// scheduling pass: WorkloadsTopologyRequests leaves them untouched.
		if existingPSA := findPSA(wl.Obj, ps.Name); existingPSA != nil && existingPSA.TopologyAssignment != nil {
			continue
		}
		groupKey := utiltas.GroupKeyForPodSet(ps)
		if wl.TopologySpreading[groupKey] == nil {
			continue
		}
		if c.TASFlavors[p.Flavor] == nil {
			continue
		}
		byFlavor[p.Flavor] = append(byFlavor[p.Flavor], checkedPlacement{
			placement: p,
			groupKey:  groupKey,
		})
		requestsByFlavor[p.Flavor] = append(requestsByFlavor[p.Flavor], TASPodSetRequests{PodSet: ps})
	}
	if len(byFlavor) == 0 {
		return TopologySpreadingCheckOk
	}

	result := TopologySpreadingCheckOk
	for flavor, checked := range byFlavor {
		tasFlavor := c.TASFlavors[flavor]
		groupCounts := c.topologySpreadCountsForFlavor(wl, flavor, requestsByFlavor[flavor])
		if len(groupCounts) == 0 {
			continue
		}
		for _, item := range checked {
			counts := groupCounts[item.groupKey]
			if counts == nil {
				continue
			}
			rules := tasFlavor.resolveSpreadLevelRules(wl.TopologySpreading[item.groupKey])
			if len(rules) == 0 {
				continue
			}
			for _, assigned := range item.placement.TopologyAssignment.Domains {
				assignedDomain := tasFlavor.domainForAssignmentValues(item.placement.TopologyAssignment.Levels, assigned.Values)
				for d := assignedDomain; d != nil; d = d.parent {
					rule, ok := rules[len(d.levelValues)-1]
					if !ok {
						continue
					}
					parentCount := counts.Total
					if d.parent != nil {
						parentCount = counts.ByDomain[d.parent.id]
					}
					if !rule.ExceedsShare(counts.ByDomain[d.id], parentCount) {
						continue
					}
					if rule.EnforcementMode == utiltas.TopologySpreadingEnforcementModeRequired {
						return TopologySpreadingCheckRequiredViolated
					}
					result = TopologySpreadingCheckPreferredExceeded
				}
			}
		}
	}
	return result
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
		for key, existing := range c.Workloads {
			if c.replacedSlicesThisCycle.Has(key) {
				continue
			}
			obj := existing.Obj
			if readmitted, ok := c.readmittedThisCycle[key]; ok {
				obj = readmitted
			}
			count(key, obj)
		}
		for key, admitted := range c.admittedThisCycle {
			count(key, admitted)
		}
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
