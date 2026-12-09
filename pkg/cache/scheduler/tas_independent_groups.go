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
	"context"
	"fmt"
	"maps"
	"slices"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
)

// Bound the extra work per group independently of Pod counts. Each attempt runs
// the normal member fitter; exhausting the budget leaves the Workload pending.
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
	// Backtrack member domains with private usage for each branch. Node packing
	// inside a domain remains greedy and can miss a feasible placement.
	var search func(int, utiltas.TopologyDomainID, *assumedUsage) bool
	search = func(i int, groupID utiltas.TopologyDomainID, usage *assumedUsage) bool {
		if err := ctx.Err(); err != nil {
			reason = fmt.Sprintf("independent PodSet group search canceled: %v", err)
			return false
		}
		if i == len(trs) {
			return true
		}
		for _, d := range memberDomains[i] {
			ancestor := utiltas.DomainID(d.levelValues[:groupLevel+1])
			if i > 0 && ancestor != groupID {
				continue
			}
			if err := ctx.Err(); err != nil {
				reason = fmt.Sprintf("independent PodSet group search canceled: %v", err)
				return false
			}
			if budget == 0 {
				reason = "independent PodSet group search budget exhausted"
				return false
			}
			budget--
			trial := cloneGroupUsage(usage)
			ta, la, failure := s.findTopologyAssignment(ctx, trs[i], nil, trial, opts.simulateEmpty,
				new(utiltas.DomainID(d.levelValues)), opts.workload, nil, opts.nodesEvaluator, nil)
			if err := ctx.Err(); err != nil {
				reason = fmt.Sprintf("independent PodSet group search canceled: %v", err)
				return false
			}
			if failure != "" {
				continue
			}
			s.addAssumedUsageForCycle(trial, ta[trs[i].PodSet.Name], la[trs[i].PodSet.Name], &trs[i])
			if search(i+1, ancestor, trial) {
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
	if search(0, "", usage) {
		return assignments, leaves, ""
	}
	if reason != "" {
		return nil, nil, reason
	}
	return nil, nil, fmt.Sprintf("independent PodSet group does not fit within one %q domain", *first.PodSetGroupRequiredTopology)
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
