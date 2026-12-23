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
	"maps"
	"math"
	"slices"
)

// evaluateGreedyAssignment simulates placement of a (leaderCount, sliceCount) request on the given domains.
// It returns whether the request fits, how many domains greedy algorithm uses and what would be the last
// used domain (with and without leader)
func evaluateGreedyAssignment(s *TASFlavorSnapshot, domains []*domain, sliceCount int32, leaderCount int32) (bool, int32, *domain, *domain) {
	var selectedDomainsCount int32
	var sortedWithoutLeader, sortedWithLeader []*domain
	var lastDomain, lastDomainWithLeader *domain
	remainingSliceCount := sliceCount
	remainingLeaderCount := leaderCount
	idx := 0
	if leaderCount > 0 {
		sortedWithLeader = s.sortedDomains(domains, obligationLeader, false, nil)
		for ; remainingLeaderCount > 0 && idx < len(sortedWithLeader) && s.domainStateOf(sortedWithLeader[idx]).leaderCount > 0; idx++ {
			selectedDomainsCount++
			lastDomainWithLeader = sortedWithLeader[idx]
			remainingLeaderCount -= s.domainStateOf(sortedWithLeader[idx]).leaderCount
			remainingSliceCount -= s.domainStateOf(sortedWithLeader[idx]).sliceCount[obligationLeader]
		}
		sortedWithoutLeader = s.sortedDomains(sortedWithLeader[idx:], obligationNone, false, nil)
	} else {
		sortedWithoutLeader = s.sortedDomains(domains, obligationNone, false, nil)
	}

	if remainingLeaderCount > 0 {
		return false, 0, nil, nil
	}

	for idx = 0; remainingSliceCount > 0 && idx < len(sortedWithoutLeader) && s.domainStateOf(sortedWithoutLeader[idx]).sliceCount[obligationNone] > 0; idx++ {
		selectedDomainsCount++
		lastDomain = sortedWithoutLeader[idx]
		remainingSliceCount -= s.domainStateOf(sortedWithoutLeader[idx]).sliceCount[obligationNone]
	}
	if remainingSliceCount > 0 {
		return false, 0, nil, nil
	}
	return true, selectedDomainsCount, lastDomainWithLeader, lastDomain
}

// The balance threshold value is maximum possible minimum number of slices placed on a domain in a balanced placement solution.
func balanceThresholdValue(s *TASFlavorSnapshot, sliceCount int32, selectedDomainsCount int32, lastDomainWithLeader *domain, lastDomain *domain) int32 {
	threshold := sliceCount / selectedDomainsCount
	if lastDomainWithLeader != nil {
		threshold = min(threshold, s.domainStateOf(lastDomainWithLeader).sliceCount[obligationLeader])
	}
	if lastDomain != nil {
		threshold = min(threshold, s.domainStateOf(lastDomain).sliceCount[obligationNone])
	}
	return threshold
}

// selectOptimalDomainSetToFit finds a subset of the provided domains that can accommodate
// the request (sliceCount, leaderCount). It uses dynamic programming to find a combination
// of domains that can fit the requested number of leaders and slices, using the minimum number
// of domains possible (as determined by a greedy assignment) and having the minimum total capacity.
func selectOptimalDomainSetToFit(s *TASFlavorSnapshot, domains []*domain, sliceCount int32, leaderCount int32, sliceSize int32, prioritizeByEntropy bool) []*domain {
	fit, optimalNumberOfDomains, _, _ := evaluateGreedyAssignment(s, domains, sliceCount, leaderCount)
	if !fit {
		return nil
	}

	placements := newPlacementTable(optimalNumberOfDomains, leaderCount, sliceCount*sliceSize)
	for _, d := range orderDomainsForPlacement(s, domains, leaderCount, prioritizeByEntropy) {
		domainState := s.domainStateOf(d)
		// Going from the most domains down adds d at most once to each placement.
		for i := optimalNumberOfDomains; i > 0; i-- {
			placements.extend(i, d, domainState)
		}
	}
	return placements.best(optimalNumberOfDomains)
}

func orderDomainsForPlacement(s *TASFlavorSnapshot, domains []*domain, leaderCount int32, prioritizeByEntropy bool) []*domain {
	orderedDomains := slices.Clone(domains)
	if prioritizeByEntropy {
		slices.SortFunc(orderedDomains, func(a, b *domain) int {
			return s.compareDomainCapacityAndEntropy(a, b, leaderCount > 0)
		})
	} else {
		slices.SortFunc(orderedDomains, compareDomainLevelValues)
	}
	return orderedDomains
}

// placementTable[i][leaders][pods] is the first placement found that uses i domains
// and leaves the given number of leaders and pods still to fit.
type placementTable []map[int32]map[int32][]*domain

func newPlacementTable(maxDomains, leaderCount, podCount int32) placementTable {
	placements := make(placementTable, maxDomains+1)
	for i := range placements {
		placements[i] = make(map[int32]map[int32][]*domain)
	}
	placements[0][leaderCount] = map[int32][]*domain{podCount: {}}
	return placements
}

// extend adds d to every placement that uses i-1 domains and still has leaders or
// pods to fit, both with and without a leader on d when d can take them.
// Placements are visited in sorted order, so the first one recorded wins ties.
func (placements placementTable) extend(i int32, d *domain, domainState *domainState) {
	for _, leaders := range slices.Sorted(maps.Keys(placements[i-1])) {
		for _, pods := range slices.Sorted(maps.Keys(placements[i-1][leaders])) {
			if leaders <= 0 && pods <= 0 {
				continue
			}
			before := placements[i-1][leaders][pods]
			placement := make([]*domain, len(before), len(before)+1)
			copy(placement, before)
			placement = append(placement, d)
			if leaders > 0 && domainState.leaderCount > 0 {
				placements.addIfAbsent(i, leaders-domainState.leaderCount, pods-domainState.podCount[obligationLeader], placement)
			}
			if domainState.sliceCount[obligationNone] > 0 {
				placements.addIfAbsent(i, leaders, pods-domainState.podCount[obligationNone], placement)
			}
		}
	}
}

func (placements placementTable) addIfAbsent(i, leaders, pods int32, placement []*domain) {
	if placements[i][leaders] == nil {
		placements[i][leaders] = make(map[int32][]*domain)
	}
	if _, found := placements[i][leaders][pods]; !found {
		placements[i][leaders][pods] = placement
	}
}

// best returns the placement that uses i domains and fits all leaders and pods
// with the least spare pod capacity.
func (placements placementTable) best(i int32) []*domain {
	byPods := placements[i][0]
	bestPods := int32(math.MinInt32)
	var bestPlacement []*domain
	for _, pods := range slices.Sorted(maps.Keys(byPods)) {
		if pods > bestPods && pods <= 0 {
			bestPods = pods
			bestPlacement = byPods[pods]
		}
	}
	return bestPlacement
}

func placeSlicesOnDomainsBalanced(s *TASFlavorSnapshot, domains []*domain, sliceCount int32, leaderCount int32, sliceSize int32, threshold int32) ([]*domain, string) {
	resultDomains := selectOptimalDomainSetToFit(s, domains, sliceCount, leaderCount, sliceSize, false)
	if resultDomains == nil {
		return nil, "TAS Balanced Placement: Cannot find optimal domain set to fit the request"
	}
	if sliceCount < int32(len(resultDomains))*threshold {
		return nil, "TAS Balanced Placement: Not enough slices to meet the threshold"
	}
	resultDomains = s.sortedDomains(resultDomains, leaderObligation(leaderCount > 0), false, nil)
	extraSlicesLeft := sliceCount - int32(len(resultDomains))*threshold
	leadersLeft := leaderCount
	var extraSlicesToTake int32
	for _, domain := range resultDomains {
		domainState := s.domainStateOf(domain)
		switch {
		case leadersLeft > 0:
			extraSlicesToTake = min(domainState.sliceCount[obligationLeader]-threshold, extraSlicesLeft)
			domainState.leaderCount = 1
			leadersLeft--
		case extraSlicesLeft > 0:
			extraSlicesToTake = min(domainState.sliceCount[obligationNone]-threshold, extraSlicesLeft)
			domainState.leaderCount = 0
		default:
			domainState.leaderCount = 0
			extraSlicesToTake = 0
		}
		domainState.podCount[obligationNone] = (threshold + extraSlicesToTake) * sliceSize
		domainState.sliceCount[obligationNone] = (threshold + extraSlicesToTake)
		if leaderCount > 0 {
			domainState.sliceCount[obligationLeader] = domainState.sliceCount[obligationNone]
			domainState.podCount[obligationLeader] = domainState.podCount[obligationNone] - domainState.leaderCount
		}
		extraSlicesLeft -= extraSlicesToTake
	}
	if extraSlicesLeft > 0 || leadersLeft > 0 {
		return nil, "TAS Balanced Placement: Not all slices or leaders could be placed"
	}
	return resultDomains, ""
}

func (s *TASFlavorSnapshot) calculateDomainsEntropy(domains []*domain) float64 {
	if len(domains) == 0 {
		return 0.0
	}

	var total int32
	for _, d := range domains {
		total += s.domainStateOf(d).podCount[obligationNone]
	}

	if total == 0 {
		return 0.0
	}

	var entropy float64
	totalF := float64(total)
	for _, d := range domains {
		if podCount := s.domainStateOf(d).podCount[obligationNone]; podCount > 0 {
			pI := float64(podCount) / totalF
			entropy += -pI * math.Log2(pI)
		}
	}
	return entropy
}

func (s *TASFlavorSnapshot) compareDomainCapacityAndEntropy(a, b *domain, leaderRequired bool) int {
	aState, bState := s.domainStateOf(a), s.domainStateOf(b)
	if leaderRequired {
		if r := bState.leaderCount - aState.leaderCount; r != 0 {
			return int(r)
		}
	}
	obligation := leaderObligation(leaderRequired)
	aCapacity, bCapacity := aState.sliceCount[obligation], bState.sliceCount[obligation]
	if r := bCapacity - aCapacity; r != 0 {
		return int(r)
	}
	aEntropy := s.calculateDomainsEntropy(a.children)
	bEntropy := s.calculateDomainsEntropy(b.children)
	if bEntropy > aEntropy {
		return 1
	}
	if bEntropy < aEntropy {
		return -1
	}
	return compareDomainLevelValues(a, b)
}

// findBestDomainsForBalancedPlacement evaluates domains for balanced placement.
// It returns the best set of domains and the balance threshold.
// A threshold greater than zero means balanced placement is possible.
func findBestDomainsForBalancedPlacement(s *TASFlavorSnapshot, params *topologyAssignmentParameters) ([]*domain, int32) {
	// check if balanced placement is possible: look one level above the preferred level
	// see if any (single) domain on that level fits the request and compute for each of
	// them the balance threshold value
	sliceCount := params.count / params.sliceSize
	var requestedLevelDomainsToConsider [][]*domain
	if params.requestedLevelIdx == 0 {
		requestedLevelDomainsToConsider = [][]*domain{slices.Collect(maps.Values(s.domainsPerLevel[0]))}
	} else {
		higherLevelDomains := slices.Collect(maps.Values(s.domainsPerLevel[params.requestedLevelIdx-1]))
		slices.SortFunc(higherLevelDomains, compareDomainLevelValues)
		for _, higherLevelDomain := range higherLevelDomains {
			requestedLevelDomainsToConsider = append(requestedLevelDomainsToConsider, higherLevelDomain.children)
		}
	}

	var bestThreshold int32
	var bestDomainCountOnRequestedLevel int32
	var currFitDomain []*domain

	for _, requestedLevelSiblingDomains := range requestedLevelDomainsToConsider {
		candidateDomains := s.cloneDomains(requestedLevelSiblingDomains)
		lowerLevelDomains := getLowerLevelDomains(s, candidateDomains, params.requestedLevelIdx, params.sliceLevelIdx)
		fits, selectedDomainsCount, lastDomainWithLeader, lastDomain := evaluateGreedyAssignment(s, lowerLevelDomains, sliceCount, params.leaderCount)
		if !fits {
			continue
		}
		threshold := balanceThresholdValue(s, sliceCount, selectedDomainsCount, lastDomainWithLeader, lastDomain)
		thresholdWithLeaderReservation := threshold
		if params.leaderCount > 0 && lastDomain != nil {
			thresholdWithLeaderReservation = min(threshold, s.domainStateOf(lastDomain).sliceCount[obligationLeader])
		}
		if threshold >= bestThreshold {
			s.pruneDomainsBelowThreshold(candidateDomains, threshold, params.sliceSize, params.sliceLevelIdx, params.requestedLevelIdx, params.sliceSizeAtLevel, params.leaderCount > 0)
			fitsAfterPruning, requestedLevelDomainCount, _, _ := evaluateGreedyAssignment(s, candidateDomains, sliceCount, params.leaderCount)
			if !fitsAfterPruning && params.leaderCount > 0 && thresholdWithLeaderReservation < threshold {
				// Retry with a lower threshold that reserves leader capacity.
				if thresholdWithLeaderReservation <= 0 || thresholdWithLeaderReservation < bestThreshold {
					continue
				}
				threshold = thresholdWithLeaderReservation
				candidateDomains = s.cloneDomains(requestedLevelSiblingDomains)
				s.pruneDomainsBelowThreshold(candidateDomains, threshold, params.sliceSize, params.sliceLevelIdx, params.requestedLevelIdx, params.sliceSizeAtLevel, params.leaderCount > 0)
				fitsAfterPruning, requestedLevelDomainCount, _, _ = evaluateGreedyAssignment(s, candidateDomains, sliceCount, params.leaderCount)
			}
			if !fitsAfterPruning {
				continue
			}
			if threshold > bestThreshold || (threshold == bestThreshold && requestedLevelDomainCount < bestDomainCountOnRequestedLevel) {
				bestThreshold = threshold
				bestDomainCountOnRequestedLevel = requestedLevelDomainCount
				currFitDomain = candidateDomains
			}
		}
	}
	return currFitDomain, bestThreshold
}

// applyBalancedPlacementAlgorithm applies the balanced placement algorithm to determine domain assignments
// on the requested level(s) and returns the selected domains, the starting level index, and
// failure reason.
func applyBalancedPlacementAlgorithm(s *TASFlavorSnapshot, params *topologyAssignmentParameters, bestThreshold int32, currFitDomain []*domain) ([]*domain, int, string) {
	sliceCount := params.count / params.sliceSize
	var fitLevelIdx int
	if params.requestedLevelIdx < params.sliceLevelIdx {
		resultDomains := selectOptimalDomainSetToFit(s, currFitDomain, sliceCount, params.leaderCount, params.sliceSize, true)
		if resultDomains == nil {
			return nil, 0, "TAS Balanced Placement: Cannot find optimal domain set to fit the request"
		}
		currFitDomain = s.lowerLevelDomains(resultDomains)
		fitLevelIdx = params.requestedLevelIdx + 1
	} else {
		fitLevelIdx = params.requestedLevelIdx
	}
	var reason string
	currFitDomain, reason = placeSlicesOnDomainsBalanced(s, currFitDomain, sliceCount, params.leaderCount, params.sliceSize, bestThreshold)
	if len(reason) > 0 {
		return nil, 0, reason
	}
	return currFitDomain, fitLevelIdx, ""
}

func getLowerLevelDomains(s *TASFlavorSnapshot, domains []*domain, levelIdx, sliceLevelIdx int) []*domain {
	if levelIdx < sliceLevelIdx {
		return s.lowerLevelDomains(domains)
	}
	return domains
}

func (s *TASFlavorSnapshot) clearState(d *domain) {
	st := s.domainStateOf(d)
	*st = domainState{affinityScore: st.affinityScore}
	for _, child := range d.children {
		s.clearState(child)
	}
}

func (s *TASFlavorSnapshot) clearLeaderCapacity(d *domain) {
	domainState := s.domainStateOf(d)
	domainState.podCount[obligationLeader] = 0
	domainState.sliceCount[obligationLeader] = 0
	domainState.leaderCount = 0
	for _, child := range d.children {
		s.clearLeaderCapacity(child)
	}
}

// cloneDomains deep-copies the given domain subtrees, giving every copied
// domain its own per-snapshot state slot initialized from the original's
// current state. This lets the balanced-placement algorithm speculatively
// mutate (e.g. prune) the copies without corrupting the state of the shared
// domains, which other candidate sets and the fallback path still need.
func (s *TASFlavorSnapshot) cloneDomains(domains []*domain) []*domain {
	result := make([]*domain, len(domains))
	for i, d := range domains {
		result[i] = s.cloneDomain(d, nil)
	}
	return result
}

func (s *TASFlavorSnapshot) cloneDomain(d *domain, parent *domain) *domain {
	clone := s.shallowCloneWithState(d)
	clone.parent = parent
	clone.children = make([]*domain, len(d.children))
	for i, child := range d.children {
		clone.children[i] = s.cloneDomain(child, clone)
	}
	return clone
}

func (s *TASFlavorSnapshot) pruneDomainNodeBelowThreshold(d *domain, threshold int32, leaderRequired bool) {
	domainState := s.domainStateOf(d)
	if domainState.sliceCount[obligationNone] < threshold {
		s.clearState(d)
		return
	}
	// The domain can still be used for workers, but not as the leader host at this threshold.
	if leaderRequired && domainState.leaderCount > 0 && domainState.sliceCount[obligationLeader] < threshold {
		s.clearLeaderCapacity(d)
	}
}

func (s *TASFlavorSnapshot) pruneDomainsBelowThreshold(domains []*domain, threshold int32, sliceSize int32, sliceLevelIdx int, level int, sliceSizeAtLevel map[int]int32, leaderRequired bool) {
	// sliceCount is only computed down to the slice level. Children below it,
	// such as an injected hostname level or the nodes of a rack when slices are
	// counted per rack, carry no sliceCount and pruning would clear every one of them.
	if level < sliceLevelIdx && (!s.virtualHostname || level != s.usageLevelIdx()) {
		for _, d := range domains {
			for _, c := range d.children {
				s.pruneDomainNodeBelowThreshold(c, threshold, leaderRequired)
			}
		}
	}
	for _, d := range domains {
		// Balanced placement runs on a count padded to whole slices, so there
		// is no partial slice to reserve room for here. The inner slice
		// layers still have to round the children down, as fillInCounts
		// does, or the recomputed counts include pods the inner layers
		// cannot group.
		s.fillInCountsHelper(d, sliceShape{size: sliceSize}, sliceLevelIdx, level, sliceSizeAtLevel, leaderRequired)
		s.pruneDomainNodeBelowThreshold(d, threshold, leaderRequired)
	}
}
