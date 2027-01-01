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

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
)

// elasticPlacementResult holds the result of elastic workload placement.
type elasticPlacementResult struct {
	// applied indicates delta placement was used; false means use standard placement.
	applied     bool
	assignments map[kueue.PodSetReference]tasPodSetAssignmentResult
}

// handleElasticWorkload processes delta-only placement for elastic workloads.
// It keeps previous pods fixed and places only new pods during scale-up,
// or truncates the assignment during scale-down. laterGroups is whether more PodSet
// groups of the Workload are placed in this flavor after this one.
func (s *TASFlavorSnapshot) handleElasticWorkload(
	ctx context.Context,
	workers TASPodSetRequests,
	leader *TASPodSetRequests,
	assumedUsage *assumedUsage,
	opts *findTopologyAssignmentsOption,
	laterGroups bool,
) elasticPlacementResult {
	if workers.PreviousAssignment == nil && (leader == nil || leader.PreviousAssignment == nil) {
		return elasticPlacementResult{applied: false}
	}

	prevAssignment := utiltas.InternalFrom(workers.PreviousAssignment)
	if prevAssignment == nil {
		// Workers scaled up from zero, while the leader keeps running.
		prevAssignment = &utiltas.TopologyAssignment{}
	}

	if isStale, staleDomain := s.IsTopologyAssignmentStale(prevAssignment); isStale {
		s.log.V(3).Info("Previous TAS assignment is stale, doing fresh placement",
			"staleDomain", staleDomain)
		return elasticPlacementResult{applied: false}
	}

	// The leader's previous assignment is reused on every elastic path, so if
	// its domain is gone the whole group needs fresh placement.
	if leader != nil && leader.PreviousAssignment != nil {
		if isStale, staleDomain := s.IsTopologyAssignmentStale(utiltas.InternalFrom(leader.PreviousAssignment)); isStale {
			s.log.V(3).Info("Previous TAS assignment of the leader is stale, doing fresh placement",
				"staleDomain", staleDomain)
			return elasticPlacementResult{applied: false}
		}
	}

	previousCount := utiltas.CountPodsInAssignment(prevAssignment)
	sliceSize, _ := getSliceSizeWithSinglePodAsDefault(workers.PodSet.TopologyRequest)
	if sliceSize > 1 && (previousCount%sliceSize != 0 || workers.Count%sliceSize != 0) {
		return elasticPlacementResult{applied: false}
	}

	switch {
	case workers.Count > previousCount:
		return s.handleScaleUp(ctx, workers, leader, prevAssignment, previousCount, assumedUsage, opts, laterGroups)
	case workers.Count < previousCount:
		return s.handleScaleDown(ctx, workers, leader, prevAssignment, assumedUsage, opts, laterGroups)
	default:
		// Same count: reuse previous assignment
		return s.finalizeElasticAssignment(ctx, workers, prevAssignment, leader, assumedUsage, opts, laterGroups)
	}
}

// handleScaleUp places only delta pods while keeping previous pods fixed.
func (s *TASFlavorSnapshot) handleScaleUp(
	ctx context.Context,
	workers TASPodSetRequests,
	leader *TASPodSetRequests,
	prevAssignment *utiltas.TopologyAssignment,
	previousCount int32,
	assumedUsage *assumedUsage,
	opts *findTopologyAssignmentsOption,
	laterGroups bool,
) elasticPlacementResult {
	result := make(map[kueue.PodSetReference]tasPodSetAssignmentResult)

	deltaCount := workers.Count - previousCount
	deltaRequest := workers
	deltaRequest.Count = deltaCount
	deltaRequest.PreviousAssignment = nil

	// Previous pods consume capacity.
	s.addAssumedUsage(assumedUsage, prevAssignment, &workers)

	// The leader pod from the previous slice keeps running during scale-up, so
	// its assignment must be preserved rather than recomputed; account for its
	// usage so the delta placement does not oversubscribe its domain.
	var leaderPrevAssignment *utiltas.TopologyAssignment
	placementLeader := leader
	if leader != nil && leader.PreviousAssignment != nil {
		leaderPrevAssignment = utiltas.InternalFrom(leader.PreviousAssignment)
		s.addAssumedUsage(assumedUsage, leaderPrevAssignment, leader)
		placementLeader = nil
	}

	// Scaling up places new pods, so the group's spreading counts apply, exactly
	// as they do on the fresh-placement path.
	podSetGroupCountByDomain := opts.topologySpreadCounts[utiltas.GroupKeyForPodSet(workers.PodSet)]
	deltaAssignments, deltaLeafAssignments, reason := s.findTopologyAssignment(
		ctx,
		deltaRequest,
		placementLeader,
		assumedUsage,
		opts.simulateEmpty,
		nil,
		opts.workload,
		podSetGroupCountByDomain,
		opts.nodesEvaluator,
		opts.draChecker,
	)
	if reason != "" {
		result[workers.PodSet.Name] = tasPodSetAssignmentResult{FailureReason: reason}
		return elasticPlacementResult{applied: true, assignments: result}
	}

	deltaAssignment := deltaAssignments[workers.PodSet.Name]
	finalAssignment := s.mergeTopologyAssignments(deltaAssignment, prevAssignment)
	result[workers.PodSet.Name] = tasPodSetAssignmentResult{TopologyAssignment: finalAssignment}

	if leader != nil {
		if leaderPrevAssignment != nil {
			result[leader.PodSet.Name] = tasPodSetAssignmentResult{TopologyAssignment: leaderPrevAssignment}
		} else {
			result[leader.PodSet.Name] = tasPodSetAssignmentResult{TopologyAssignment: deltaAssignments[leader.PodSet.Name]}
			s.addAssumedUsageForCycle(assumedUsage, deltaAssignments[leader.PodSet.Name], deltaLeafAssignments[leader.PodSet.Name], leader)
		}
	}

	// Add only delta to avoid double-counting previous pods.
	s.addAssumedUsageForCycle(assumedUsage, deltaAssignment, deltaLeafAssignments[workers.PodSet.Name], &workers)
	// Only the later groups read the devices the new Pods take. The previous Pods keep
	// theirs.
	if opts.draChecker != nil && laterGroups {
		placed := FlavorTASRequests{deltaRequest}
		if leader != nil && leaderPrevAssignment == nil {
			placed = append(placed, *leader)
		}
		s.reserveDevices(ctx, assumedUsage, placed, deltaAssignments, deltaLeafAssignments, opts.workload, opts.draChecker)
	}
	return elasticPlacementResult{applied: true, assignments: result}
}

// handleScaleDown truncates the previous assignment to fit fewer pods.
func (s *TASFlavorSnapshot) handleScaleDown(
	ctx context.Context,
	workers TASPodSetRequests,
	leader *TASPodSetRequests,
	prevAssignment *utiltas.TopologyAssignment,
	assumedUsage *assumedUsage,
	opts *findTopologyAssignmentsOption,
	laterGroups bool,
) elasticPlacementResult {
	truncatedAssignment := utiltas.TruncateAssignment(prevAssignment, workers.Count)
	return s.finalizeElasticAssignment(ctx, workers, truncatedAssignment, leader, assumedUsage, opts, laterGroups)
}

// finalizeElasticAssignment builds a result with the workers' assignment and, when
// present, the leader's previous assignment. It also accounts for the resource usage
// of both. A leader without a previous assignment is placed fresh.
func (s *TASFlavorSnapshot) finalizeElasticAssignment(
	ctx context.Context,
	workers TASPodSetRequests,
	workersAssignment *utiltas.TopologyAssignment,
	leader *TASPodSetRequests,
	assumedUsage *assumedUsage,
	opts *findTopologyAssignmentsOption,
	laterGroups bool,
) elasticPlacementResult {
	result := make(map[kueue.PodSetReference]tasPodSetAssignmentResult)
	result[workers.PodSet.Name] = tasPodSetAssignmentResult{TopologyAssignment: workersAssignment}
	s.addAssumedUsage(assumedUsage, workersAssignment, &workers)

	if leader != nil && leader.PreviousAssignment == nil {
		// The leader had no Pods in the previous slice, so it goes where the workers leave room.
		podSetGroupCounts := opts.topologySpreadCounts[utiltas.GroupKeyForPodSet(workers.PodSet)]
		state := &flavorAssignmentState{opts: opts, assumedUsage: assumedUsage, result: result}
		if reason := s.assignPodSetGroup(ctx, state, FlavorTASRequests{*leader}, podSetGroupCounts, laterGroups); reason != "" {
			// Since FindTopologyAssignmentsForFlavor stops at a failure only in the workers' entry,
			// the workers carry the group's failure.
			result[workers.PodSet.Name] = tasPodSetAssignmentResult{FailureReason: reason}
		}
		return elasticPlacementResult{applied: true, assignments: result}
	}

	if leader != nil {
		leaderPrevAssignment := utiltas.InternalFrom(leader.PreviousAssignment)
		result[leader.PodSet.Name] = tasPodSetAssignmentResult{TopologyAssignment: leaderPrevAssignment}
		s.addAssumedUsage(assumedUsage, leaderPrevAssignment, leader)
	}

	return elasticPlacementResult{applied: true, assignments: result}
}
