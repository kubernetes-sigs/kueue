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
	"cmp"
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
)

// Charge native capacity scoring and member fits to the same per-group budget.
const independentGroupSearchBudget = 256

func (s *TASFlavorSnapshot) assignIndependentPodSetGroup(
	ctx context.Context,
	trs FlavorTASRequests,
	usage *assumedUsage,
	opts *findTopologyAssignmentsOption,
	result map[kueue.PodSetReference]tasPodSetAssignmentResult,
) string {
	assignments, leaves, reason := s.findIndependentGroupAssignment(ctx, trs, usage, opts, independentGroupSearchBudget)
	for _, tr := range trs {
		result[tr.PodSet.Name] = tasPodSetAssignmentResult{TopologyAssignment: assignments[tr.PodSet.Name], FailureReason: reason}
	}
	if reason != "" {
		return reason
	}
	// Keep the original maps: perDomain can be shared with overlapping flavors.
	for _, tr := range trs {
		s.addAssumedUsageForCycle(usage, assignments[tr.PodSet.Name], leaves[tr.PodSet.Name], &tr)
	}
	return ""
}

func (s *TASFlavorSnapshot) findIndependentGroupAssignment(
	ctx context.Context,
	trs FlavorTASRequests,
	usage *assumedUsage,
	opts *findTopologyAssignmentsOption,
	budget int,
) (assignments, leaves map[kueue.PodSetReference]*utiltas.TopologyAssignment, reason string) {
	if !features.Enabled(features.TASIndependentPodSetGroups) {
		return nil, nil, "independent PodSet groups require TASIndependentPodSetGroups"
	}
	if features.Enabled(features.SchedulerLibraryIntegration) || !s.leafIsNode() {
		return nil, nil, "independent PodSet groups require native node-level feasibility"
	}
	if len(trs) == 0 || len(trs) > kueue.MaxIndependentPodSetGroupSize {
		return nil, nil, fmt.Sprintf("independent PodSet groups require between 1 and %d members in the same flavor", kueue.MaxIndependentPodSetGroupSize)
	}
	trs = slices.SortedFunc(slices.Values(trs), func(a, b TASPodSetRequests) int {
		return cmp.Compare(a.PodSet.Name, b.PodSet.Name)
	})
	first := trs[0].PodSet.TopologyRequest
	if first == nil || first.PodSetGroupName == nil || *first.PodSetGroupName == "" || first.PodSetGroupRequiredTopology == nil {
		return nil, nil, "independent PodSet groups require a nonempty group name and group topology level"
	}
	groupLevel, found := s.resolveLevelIdx(*first.PodSetGroupRequiredTopology)
	if !found {
		return nil, nil, fmt.Sprintf("no group topology level: %s", *first.PodSetGroupRequiredTopology)
	}
	memberDomains := make([][]*domain, len(trs))
	for i, tr := range trs {
		req := tr.PodSet.TopologyRequest
		if req == nil || req.PodSetGroupName == nil || *req.PodSetGroupName != *first.PodSetGroupName ||
			req.PodSetGroupRequiredTopology == nil || *req.PodSetGroupRequiredTopology != *first.PodSetGroupRequiredTopology ||
			req.Required == nil || req.Preferred != nil || req.Unconstrained != nil || tr.Count <= 0 ||
			tr.Count != tr.PodSet.Count || tr.PodSet.MinCount != nil || tr.DRADelegation != nil ||
			len(tr.PodSet.Template.Spec.ResourceClaims) != 0 || slicesRequested(req) ||
			req.SubGroupCount != nil || req.SubGroupIndexLabel != nil {
			return nil, nil, "independent PodSet groups require fixed positive required-only members without slices, subgroups or DRA"
		}
		if opts.workload != nil {
			if psa := findPSA(opts.workload.Obj, tr.PodSet.Name); psa != nil && psa.TopologyAssignment != nil {
				return nil, nil, "independent PodSet group reassignment requires draining and readmitting the Workload"
			}
		}
		level, found := s.resolveLevelIdx(*req.Required)
		if !found || groupLevel > level {
			return nil, nil, fmt.Sprintf("group topology %q must exist at or above member topology %q", *first.PodSetGroupRequiredTopology, *req.Required)
		}
		memberDomains[i] = slices.SortedFunc(maps.Values(s.domainsPerLevel[level]), s.compareDomainLevelValues)
	}

	assignments = make(map[kueue.PodSetReference]*utiltas.TopologyAssignment, len(trs))
	leaves = make(map[kueue.PodSetReference]*utiltas.TopologyAssignment, len(trs))
	takeBudget := func() bool {
		if err := ctx.Err(); err != nil {
			reason = fmt.Sprintf("independent PodSet group search canceled: %v", err)
			return false
		}
		if budget == 0 {
			reason = "independent PodSet group search budget exhausted"
			return false
		}
		budget--
		return true
	}
	// Re-score after every placement: a sibling may consume a member's only
	// feasible domain. Native node packing within a domain is unchanged.
	var search func([]int, utiltas.TopologyDomainID, *assumedUsage) bool
	search = func(remaining []int, groupID utiltas.TopologyDomainID, usage *assumedUsage) bool {
		if len(remaining) == 0 {
			return true
		}
		selected, minimumNodes := -1, 0
		var choices []independentDomainChoice
		for _, i := range remaining {
			if !takeBudget() {
				return false
			}
			candidates, nodes, failure := s.independentGroupCandidates(ctx, trs[i], memberDomains[i], groupID, groupLevel, usage, opts)
			if failure != "" {
				reason = failure
				return false
			}
			if len(candidates) == 0 {
				return false
			}
			if selected == -1 || len(candidates) < len(choices) ||
				(len(candidates) == len(choices) && (nodes > minimumNodes ||
					(nodes == minimumNodes && trs[i].PodSet.Name < trs[selected].PodSet.Name))) {
				selected, choices, minimumNodes = i, candidates, nodes
			}
		}
		next := slices.DeleteFunc(slices.Clone(remaining), func(i int) bool { return i == selected })
		for _, choice := range choices {
			if !takeBudget() {
				return false
			}
			trial := cloneGroupUsage(usage)
			ta, la, failure := s.findTopologyAssignment(ctx, trs[selected], nil, trial, opts.simulateEmpty,
				new(utiltas.DomainID(choice.domain.levelValues)), opts.workload, nil, opts.nodesEvaluator, nil)
			if err := ctx.Err(); err != nil {
				reason = fmt.Sprintf("independent PodSet group search canceled: %v", err)
				return false
			}
			if failure != "" {
				continue
			}
			s.addAssumedUsageForCycle(trial, ta[trs[selected].PodSet.Name], la[trs[selected].PodSet.Name], &trs[selected])
			if search(next, groupID, trial) {
				maps.Copy(assignments, ta)
				maps.Copy(leaves, la)
				return true
			}
			if reason != "" {
				return false
			}
		}
		return false
	}
	remaining := make([]int, len(trs))
	for i := range trs {
		remaining[i] = i
	}
	for _, ancestor := range slices.SortedFunc(maps.Values(s.domainsPerLevel[groupLevel]), s.compareDomainLevelValues) {
		if search(remaining, utiltas.DomainID(ancestor.levelValues), usage) {
			return assignments, leaves, ""
		}
		if reason != "" {
			return nil, nil, reason
		}
	}
	return nil, nil, fmt.Sprintf("independent PodSet group does not fit within one %q domain", *first.PodSetGroupRequiredTopology)
}

type independentDomainChoice struct {
	domain   *domain
	capacity int32
}

func (s *TASFlavorSnapshot) independentGroupCandidates(
	ctx context.Context,
	tr TASPodSetRequests,
	domains []*domain,
	groupID utiltas.TopologyDomainID,
	groupLevel int,
	usage *assumedUsage,
	opts *findTopologyAssignmentsOption,
) ([]independentDomainChoice, int, string) {
	info, reason := podSetInfo(tr)
	if reason != "" {
		return nil, 0, reason
	}
	state, reason := s.newFindTopologyAssignmentState(tr, nil, opts.workload, nil)
	if reason != "" {
		return nil, 0, reason
	}
	requirements, reason := s.newTopologyAssignmentPodRequirements(info, tr, nil, usage, opts.simulateEmpty, &groupID, opts.workload, nil)
	if reason != "" {
		return nil, 0, reason
	}
	if err := s.fillInCounts(ctx, requirements, state, opts.nodesEvaluator); err != nil {
		return nil, 0, fmt.Sprintf("independent PodSet group capacity scoring failed: %v", err)
	}
	// Capture scores before the next native fitter pass clears domainStates.
	var choices []independentDomainChoice
	minimumNodes := len(s.leaves) + 1
	for _, d := range domains {
		if err := ctx.Err(); err != nil {
			return nil, 0, fmt.Sprintf("independent PodSet group search canceled: %v", err)
		}
		if utiltas.DomainID(d.levelValues[:groupLevel+1]) != groupID {
			continue
		}
		capacity := s.domainStateOf(d).podCount[obligationNone]
		if capacity < tr.Count {
			continue
		}
		var leafCapacities []int32
		for leaf := range s.descendantLeavesOf(d) {
			if err := ctx.Err(); err != nil {
				return nil, 0, fmt.Sprintf("independent PodSet group search canceled: %v", err)
			}
			if count := s.domainStateOf(&leaf.domain).podCount[obligationNone]; count > 0 {
				leafCapacities = append(leafCapacities, count)
			}
		}
		slices.SortFunc(leafCapacities, func(a, b int32) int { return cmp.Compare(b, a) })
		remaining, nodes := int64(tr.Count), 0
		for _, count := range leafCapacities {
			remaining -= int64(count)
			nodes++
			if remaining <= 0 {
				break
			}
		}
		minimumNodes = min(minimumNodes, nodes)
		choices = append(choices, independentDomainChoice{domain: d, capacity: capacity})
	}
	slices.SortFunc(choices, func(a, b independentDomainChoice) int {
		if c := cmp.Compare(a.capacity, b.capacity); c != 0 {
			return c
		}
		return s.compareDomainLevelValues(a.domain, b.domain)
	})
	if err := ctx.Err(); err != nil {
		return nil, 0, fmt.Sprintf("independent PodSet group search canceled: %v", err)
	}
	return choices, minimumNodes, ""
}

// descendantLeavesOf yields every physical leaf below dom. Unlike leavesOf, it
// descends through intermediate levels, e.g. from a zone through its racks.
func (s *TASFlavorSnapshot) descendantLeavesOf(dom *domain) iter.Seq[*leafDomain] {
	return func(yield func(*leafDomain) bool) {
		var walk func(*domain) bool
		walk = func(d *domain) bool {
			if len(d.children) == 0 || s.leaves[d.children[0].id] != nil {
				for leaf := range s.leavesOf(d) {
					if !yield(leaf) {
						return false
					}
				}
				return true
			}
			for _, child := range d.children {
				if !walk(child) {
					return false
				}
			}
			return true
		}
		walk(dom)
	}
}

func cloneGroupUsage(usage *assumedUsage) *assumedUsage {
	clone := &assumedUsage{
		perDomain: make(map[utiltas.TopologyDomainID]resources.Requests, len(usage.perDomain)),
		perLeaf:   make(map[utiltas.TopologyDomainID]resources.Requests, len(usage.perLeaf)),
	}
	for id, requests := range usage.perDomain {
		clone.perDomain[id] = requests.Clone()
	}
	for id, requests := range usage.perLeaf {
		clone.perLeaf[id] = requests.Clone()
	}
	return clone
}
