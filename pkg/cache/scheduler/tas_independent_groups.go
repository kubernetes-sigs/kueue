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
	if len(trs) != 2 {
		return nil, nil, "independent PodSet groups require exactly two members in the same flavor"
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
			return nil, nil, "independent PodSet groups require two fixed positive required-only members without slices, subgroups or DRA"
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

	// Enumerate member domains, not fictitious homogeneous Pods. Trying every
	// first-member domain revisits choices that starve a heterogeneous sibling.
	// Node placement within each chosen domain retains the fitter's greedy
	// behavior and can therefore conservatively miss a feasible placement.
	secondDomains := make(map[utiltas.TopologyDomainID][]*domain)
	for _, d := range memberDomains[1] {
		id := utiltas.DomainID(d.levelValues[:groupLevel+1])
		secondDomains[id] = append(secondDomains[id], d)
	}
	for _, a := range memberDomains[0] {
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Sprintf("independent PodSet group search canceled: %v", err)
		}
		if budget == 0 {
			return nil, nil, "independent PodSet group search budget exhausted"
		}
		budget--
		trial := cloneGroupUsage(usage)
		ta, la, failure := s.findTopologyAssignment(ctx, trs[0], nil, trial, opts.simulateEmpty,
			new(utiltas.DomainID(a.levelValues)), opts.workload, nil, opts.nodesEvaluator, nil)
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Sprintf("independent PodSet group search canceled: %v", err)
		}
		if failure != "" {
			continue
		}
		s.addAssumedUsageForCycle(trial, ta[trs[0].PodSet.Name], la[trs[0].PodSet.Name], &trs[0])
		groupID := utiltas.DomainID(a.levelValues[:groupLevel+1])
		for _, b := range secondDomains[groupID] {
			if err := ctx.Err(); err != nil {
				return nil, nil, fmt.Sprintf("independent PodSet group search canceled: %v", err)
			}
			if budget == 0 {
				return nil, nil, "independent PodSet group search budget exhausted"
			}
			budget--
			tb, lb, failure := s.findTopologyAssignment(ctx, trs[1], nil, trial, opts.simulateEmpty,
				new(utiltas.DomainID(b.levelValues)), opts.workload, nil, opts.nodesEvaluator, nil)
			if err := ctx.Err(); err != nil {
				return nil, nil, fmt.Sprintf("independent PodSet group search canceled: %v", err)
			}
			if failure != "" {
				continue
			}
			maps.Copy(ta, tb)
			maps.Copy(la, lb)
			return ta, la, ""
		}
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
