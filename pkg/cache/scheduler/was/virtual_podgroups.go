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

package was

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
)

var (
	errWorkloadIsNil        = errors.New("workload must not be nil")
	errSliceSizeNotDivisor  = errors.New("slice size must evenly divide parent size")
	errNonPositiveSliceSize = errors.New("non-positive slice size")
)

// VirtualPodGroupName returns a collision-free name for a virtual pod group
// representing the workload.
func VirtualPodGroupName(wlName string) string {
	return string(virtualGroupName("pg", wlName, ""))
}

const (
	maxWASHierarchyDepth = 4
)

type UnsupportableReason string

const (
	ReasonPreferredTopologyNotSupported UnsupportableReason = "PreferredTopologyNotSupported"
	ReasonHierarchyDepthExceeded        UnsupportableReason = "HierarchyDepthExceeded"
	ReasonInconsistentTopologyLevels    UnsupportableReason = "InconsistentTopologyLevels"
)

type ErrUnsupportableWorkload struct {
	WorkloadName string
	Reason       UnsupportableReason
	Message      string
}

func (e *ErrUnsupportableWorkload) Error() string {
	return fmt.Sprintf("workload %q is unsupportable by deep WAS: %s (%s)", e.WorkloadName, e.Reason, e.Message)
}

// WorkloadVirtualPodGroups holds the generated PodGroups, CompositePodGroups,
// and functions mapping each pod to its leaf PodGroup and index.
type WorkloadVirtualPodGroups struct {
	PodGroups          []*schedulingv1beta1.PodGroup
	CompositePodGroups []*schedulingv1alpha3.CompositePodGroup
	LeafPGForPod       func(podSetName kueue.PodSetReference, replicaIdx int) string
	// PodIndexOffset returns the offset added to the pod indexes of a PodSet whose pods share
	// a leaf PodGroup with pods of the PodSets listed before it in the same PodSet group, so
	// that the pod indexes are unique within the leaf PodGroup.
	PodIndexOffset func(podSetName kueue.PodSetReference) int
}

// schedulingGroupName identifies a virtual PodGroup or CompositePodGroup within a workload's hierarchy.
type schedulingGroupName string

// virtualGroupName generates a unique group name of at most maxPodNameLength
// characters, preserving the hash suffix and truncating wlName (and groupID if
// needed) so the result never exceeds maxPodNameLength.
func virtualGroupName(prefix, wlName, groupID string) schedulingGroupName {
	h := sha1.New()
	if groupID != "" {
		h.Write([]byte(wlName + "\n" + groupID))
	} else {
		h.Write([]byte(wlName))
	}
	hash := hex.EncodeToString(h.Sum(nil))[:hashLength]

	basePrefix := fmt.Sprintf("virtual-%s-", prefix)
	hashSuffix := "-" + hash
	maxBodyLen := maxPodNameLength - len(basePrefix) - len(hashSuffix)

	if groupID == "" {
		return formatBoundedGroupName(basePrefix, wlName, hash, maxBodyLen)
	}

	// Reserve room for "-" + groupID inside the body when possible, truncating wlName first.
	maxWlLen := maxBodyLen - len(groupID) - 1
	if maxWlLen <= 0 {
		return formatBoundedGroupName(basePrefix, groupID, hash, maxBodyLen)
	}
	if len(wlName) > maxWlLen {
		wlName = strings.TrimRight(wlName[:maxWlLen], ".-")
	}
	if wlName == "" {
		return schedulingGroupName(basePrefix + groupID + hashSuffix)
	}
	return schedulingGroupName(fmt.Sprintf("%s%s-%s%s", basePrefix, wlName, groupID, hashSuffix))
}

func formatBoundedGroupName(basePrefix, body, hash string, maxBodyLen int) schedulingGroupName {
	if len(body) > maxBodyLen {
		body = body[:maxBodyLen]
	}
	body = strings.TrimRight(body, ".-")
	if body == "" {
		return schedulingGroupName(basePrefix + hash)
	}
	return schedulingGroupName(basePrefix + body + "-" + hash)
}

// newVPG creates a leaf virtual PodGroup with gang count and optional topology constraint
func newVPG(name schedulingGroupName, namespace, topology string, count int32) *schedulingv1beta1.PodGroup {
	pg := &schedulingv1beta1.PodGroup{
		Name:      string(name),
		Namespace: namespace,
		Spec: schedulingv1beta1.PodGroupSpec{
			SchedulingPolicy: schedulingv1beta1.PodGroupSchedulingPolicy{
				Gang: &schedulingv1beta1.GangSchedulingPolicy{MinCount: count},
			},
		},
	}
	if topology != "" {
		pg.Spec.SchedulingConstraints = &schedulingv1beta1.PodGroupSchedulingConstraints{
			Topology: []schedulingv1beta1.TopologyConstraint{{Key: topology}},
		}
	}
	return pg
}

// newVCPG creates a CompositePodGroup with gang group count and optional topology constraint
func newVCPG(name schedulingGroupName, namespace, topology string, groupCount int32) *schedulingv1alpha3.CompositePodGroup {
	cpg := &schedulingv1alpha3.CompositePodGroup{
		Name:      string(name),
		Namespace: namespace,
		Spec: schedulingv1alpha3.CompositePodGroupSpec{
			SchedulingPolicy: schedulingv1alpha3.CompositePodGroupSchedulingPolicy{
				Gang: &schedulingv1alpha3.CompositeGangSchedulingPolicy{MinGroupCount: groupCount},
			},
		},
	}
	if topology != "" {
		cpg.Spec.SchedulingConstraints = &schedulingv1alpha3.CompositePodGroupSchedulingConstraints{
			Topology: []schedulingv1alpha3.TopologyConstraint{{Key: topology}},
		}
	}
	return cpg
}

// TopologyInfo contains the ordered topology levels and the levels whose domain
// values repeat across different ancestor paths.
type TopologyInfo struct {
	Levels         []string
	RepeatedValues map[string]bool
}

// BuildVirtualPodGroups creates the virtual PodGroup hierarchy for a workload
func BuildVirtualPodGroups(wl *kueue.Workload, topologyLevels map[kueue.PodSetReference]TopologyInfo) (*WorkloadVirtualPodGroups, error) {
	if wl == nil {
		return nil, errWorkloadIsNil
	}

	totalPods, err := validateNonNegativePodCount(wl)
	if err != nil {
		return nil, err
	}
	if totalPods == 0 {
		return nil, nil
	}

	groups, psgOrder, err := groupPodSets(wl)
	if err != nil {
		return nil, err
	}

	f := newVirtualPodGroupFactory(wl, topologyLevels)
	return f.build(groups, psgOrder)
}

func validateNonNegativePodCount(wl *kueue.Workload) (int64, error) {
	var totalPods int64
	for i := range wl.Spec.PodSets {
		totalPods += int64(wl.Spec.PodSets[i].Count)
	}
	if totalPods < 0 {
		return 0, fmt.Errorf("workload %q has negative total pods count %d", wl.Name, totalPods)
	}
	return totalPods, nil
}

// groupPodSets groups non-empty PodSets by group name and rejects preferred topology
func groupPodSets(wl *kueue.Workload) (map[utiltas.PodSetGroupKey][]*kueue.PodSet, []utiltas.PodSetGroupKey, error) {
	groups := make(map[utiltas.PodSetGroupKey][]*kueue.PodSet)
	var psgOrder []utiltas.PodSetGroupKey

	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		if tr := ps.TopologyRequest; tr != nil && tr.Preferred != nil {
			return nil, nil, &ErrUnsupportableWorkload{
				WorkloadName: wl.Name,
				Reason:       ReasonPreferredTopologyNotSupported,
				Message:      fmt.Sprintf("podset %q specified preferred topology, which is not supported with SchedulerLibraryDeepIntegration", ps.Name),
			}
		}
		if ps.Count == 0 {
			continue
		}

		psgName := utiltas.GroupKeyForPodSet(ps)
		if _, ok := groups[psgName]; !ok {
			psgOrder = append(psgOrder, psgName)
		}
		groups[psgName] = append(groups[psgName], ps)
	}
	return groups, psgOrder, nil
}

type podSetLeafMapping struct {
	sliceSize   int32
	leafPGs     []schedulingGroupName
	indexOffset int32
}

// virtualPodGroupFactory builds and tracks the virtual PodGroup hierarchy for a workload
type virtualPodGroupFactory struct {
	wl             *kueue.Workload
	topologyLevels map[kueue.PodSetReference]TopologyInfo
	podToLeafPG    map[kueue.PodSetReference]podSetLeafMapping
	vpgMap         map[schedulingGroupName]*schedulingv1beta1.PodGroup
	vcpgMap        map[schedulingGroupName]*schedulingv1alpha3.CompositePodGroup
	cpgHeights     map[schedulingGroupName]int
}

func newVirtualPodGroupFactory(wl *kueue.Workload, topologyLevels map[kueue.PodSetReference]TopologyInfo) *virtualPodGroupFactory {
	return &virtualPodGroupFactory{
		wl:             wl,
		topologyLevels: topologyLevels,
		podToLeafPG:    make(map[kueue.PodSetReference]podSetLeafMapping),
		vpgMap:         make(map[schedulingGroupName]*schedulingv1beta1.PodGroup),
		vcpgMap:        make(map[schedulingGroupName]*schedulingv1alpha3.CompositePodGroup),
		cpgHeights:     make(map[schedulingGroupName]int),
	}
}

// build creates subtrees for all groups, adds a root CompositePodGroup if needed, and checks WAS limits
func (f *virtualPodGroupFactory) build(groups map[utiltas.PodSetGroupKey][]*kueue.PodSet, psgOrder []utiltas.PodSetGroupKey) (*WorkloadVirtualPodGroups, error) {
	var topLevelGroupNames []schedulingGroupName

	for _, psgName := range psgOrder {
		roots, err := f.buildSubtrees(psgName, groups[psgName])
		if err != nil {
			return nil, err
		}
		topLevelGroupNames = append(topLevelGroupNames, roots...)
	}

	f.buildRootCPG(topLevelGroupNames)

	for _, h := range f.cpgHeights {
		if h > maxWASHierarchyDepth {
			return nil, &ErrUnsupportableWorkload{
				WorkloadName: f.wl.Name,
				Reason:       ReasonHierarchyDepthExceeded,
				Message:      fmt.Sprintf("depth %d exceeds maximum of %d", h, maxWASHierarchyDepth),
			}
		}
	}

	allPGs := slices.Collect(maps.Values(f.vpgMap))
	allCPGs := slices.Collect(maps.Values(f.vcpgMap))

	return &WorkloadVirtualPodGroups{
		PodGroups:          allPGs,
		CompositePodGroups: allCPGs,
		LeafPGForPod: func(podSetName kueue.PodSetReference, replicaIdx int) string {
			mapping, ok := f.podToLeafPG[podSetName]
			if !ok || len(mapping.leafPGs) == 0 || replicaIdx < 0 {
				return ""
			}
			if mapping.sliceSize <= 0 {
				return string(mapping.leafPGs[0])
			}
			idx := replicaIdx / int(mapping.sliceSize)
			if idx >= len(mapping.leafPGs) {
				return ""
			}
			return string(mapping.leafPGs[idx])
		},
		PodIndexOffset: func(podSetName kueue.PodSetReference) int {
			return int(f.podToLeafPG[podSetName].indexOffset)
		},
	}, nil
}

func hasPodSetSlices(podSets []*kueue.PodSet) bool {
	for _, ps := range podSets {
		if len(utiltas.PodSetSliceRequiredTopologyConstraints(ps.TopologyRequest)) > 0 {
			return true
		}
	}
	return false
}

func groupRequiredTopology(podSets []*kueue.PodSet) string {
	for _, ps := range podSets {
		if ps.TopologyRequest != nil && ps.TopologyRequest.Required != nil {
			return *ps.TopologyRequest.Required
		}
	}
	return ""
}

func allPodSetsShareRequiredTopology(podSets []*kueue.PodSet, topology string) bool {
	if topology == "" {
		return false
	}
	for _, ps := range podSets {
		if ps.TopologyRequest == nil || ps.TopologyRequest.Required == nil || *ps.TopologyRequest.Required != topology {
			return false
		}
	}
	return true
}

// buildSubtrees builds the PodGroups for a group of PodSets, wrapping them in a CompositePodGroup if needed
func (f *virtualPodGroupFactory) buildSubtrees(psgName utiltas.PodSetGroupKey, podSets []*kueue.PodSet) ([]schedulingGroupName, error) {
	hasSlices := hasPodSetSlices(podSets)
	groupTopology := groupRequiredTopology(podSets)

	// PodSets that must share one required topology domain (for example the leader and workers
	// of a LeaderWorkerSet group) form a single gang, so they share one leaf PodGroup.
	if !hasSlices && len(podSets) > 1 && allPodSetsShareRequiredTopology(podSets, groupTopology) {
		roots := []schedulingGroupName{f.buildSharedLeafPodGroup(psgName, podSets, groupTopology)}
		return f.withAncestorTopologies(psgName, podSets, roots, groupTopology)
	}

	roots, err := f.buildPodSetRoots(podSets)
	if err != nil {
		return nil, err
	}

	// Wrap in an enclosing CompositePodGroup if needed
	needsEnclosingCPG := (hasSlices && groupTopology != "") || (!hasSlices && len(roots) > 1)
	if needsEnclosingCPG {
		cpgName := virtualGroupName("cpg", f.wl.Name, "g."+strings.ReplaceAll(string(psgName), "/", "."))
		for _, child := range roots {
			f.setParent(child, cpgName)
		}
		f.vcpgMap[cpgName] = newVCPG(cpgName, f.wl.Namespace, groupTopology, int32(len(roots)))
		roots = []schedulingGroupName{cpgName}
	}
	return f.withAncestorTopologies(psgName, podSets, roots, groupTopology)
}

// withAncestorTopologies scopes identically named topology domains to their ancestors.
func (f *virtualPodGroupFactory) withAncestorTopologies(psgName utiltas.PodSetGroupKey, podSets []*kueue.PodSet, roots []schedulingGroupName, groupTopology string) ([]schedulingGroupName, error) {
	ancestors, err := f.ancestorTopologies(podSets, groupTopology)
	if err != nil {
		return nil, err
	}
	for ancestorIndex, topology := range slices.Backward(ancestors) {
		groupID := fmt.Sprintf("a.%s.%d", strings.ReplaceAll(string(psgName), "/", "."), ancestorIndex)
		cpgName := virtualGroupName("cpg", f.wl.Name, groupID)
		for _, root := range roots {
			f.setParent(root, cpgName)
		}
		f.vcpgMap[cpgName] = newVCPG(cpgName, f.wl.Namespace, topology, int32(len(roots)))
		roots = []schedulingGroupName{cpgName}
	}
	return roots, nil
}

func (f *virtualPodGroupFactory) ancestorTopologies(podSets []*kueue.PodSet, groupTopology string) ([]string, error) {
	if groupTopology == "" || groupTopology == corev1.LabelHostname {
		return nil, nil
	}
	var ancestors []string
	for _, podSet := range podSets {
		info := f.topologyLevels[podSet.Name]
		if len(info.Levels) == 0 || !info.RepeatedValues[groupTopology] {
			return nil, nil
		}
		idx := slices.Index(info.Levels, groupTopology)
		if idx < 0 {
			return nil, nil
		}
		candidate := info.Levels[:idx]
		if ancestors != nil && !slices.Equal(ancestors, candidate) {
			return nil, &ErrUnsupportableWorkload{
				WorkloadName: f.wl.Name,
				Reason:       ReasonInconsistentTopologyLevels,
				Message:      fmt.Sprintf("podset %q has inconsistent topology levels for required topology %q", podSet.Name, groupTopology),
			}
		}
		ancestors = candidate
	}
	return ancestors, nil
}

func (f *virtualPodGroupFactory) buildPodSetRoots(podSets []*kueue.PodSet) ([]schedulingGroupName, error) {
	var roots []schedulingGroupName
	for _, ps := range podSets {
		psRoots, err := f.buildTreesForPodSet(ps)
		if err != nil {
			return nil, err
		}
		roots = append(roots, psRoots...)
	}
	return roots, nil
}

// buildSharedLeafPodGroup creates one leaf PodGroup holding the pods of all podSets, constrained to
// topology. The pods of each PodSet are indexed after the pods of the PodSets before it.
func (f *virtualPodGroupFactory) buildSharedLeafPodGroup(psgName utiltas.PodSetGroupKey, podSets []*kueue.PodSet, topology string) schedulingGroupName {
	pgName := virtualGroupName("pg", f.wl.Name, "g."+strings.ReplaceAll(string(psgName), "/", "."))
	var count int32
	for _, ps := range podSets {
		f.podToLeafPG[ps.Name] = podSetLeafMapping{
			leafPGs:     []schedulingGroupName{pgName},
			indexOffset: count,
		}
		count += ps.Count
	}
	f.vpgMap[pgName] = newVPG(pgName, f.wl.Namespace, topology, count)
	return pgName
}

// buildTreesForPodSet creates the PodGroups for one PodSet (either sliced or a single leaf)
func (f *virtualPodGroupFactory) buildTreesForPodSet(ps *kueue.PodSet) ([]schedulingGroupName, error) {
	sliceConstraints := utiltas.PodSetSliceRequiredTopologyConstraints(ps.TopologyRequest)

	if len(sliceConstraints) > 0 {
		return f.buildSlicedTrees(ps, sliceConstraints)
	}

	topology := ""
	if ps.TopologyRequest != nil && ps.TopologyRequest.Required != nil {
		topology = *ps.TopologyRequest.Required
	}
	pgName := virtualGroupName("pg", f.wl.Name, "p."+string(ps.Name))
	f.podToLeafPG[ps.Name] = podSetLeafMapping{
		leafPGs: []schedulingGroupName{pgName},
	}
	f.vpgMap[pgName] = newVPG(pgName, f.wl.Namespace, topology, ps.Count)
	return []schedulingGroupName{pgName}, nil
}

// buildSlicedTrees builds the hierarchy for sliced topology, from leaf PodGroups up to parent CompositePodGroups
func (f *virtualPodGroupFactory) buildSlicedTrees(ps *kueue.PodSet, sliceConstraints []kueue.PodsetSliceRequiredTopologyConstraint) ([]schedulingGroupName, error) {
	// Slice sizes must be positive and each child size must evenly divide parent size
	for i, constraint := range sliceConstraints {
		if constraint.Size <= 0 {
			return nil, fmt.Errorf("%w: slice constraint %d has size %d", errNonPositiveSliceSize, i, constraint.Size)
		}
		if i > 0 && sliceConstraints[i-1].Size%constraint.Size != 0 {
			return nil, fmt.Errorf("%w: slice constraint size %d, parent size %d",
				errSliceSizeNotDivisor, constraint.Size, sliceConstraints[i-1].Size)
		}
	}

	podSetName := string(ps.Name)
	var currentLevelNames []schedulingGroupName
	for lvl, constraint := range slices.Backward(sliceConstraints) {
		sliceSize := constraint.Size
		numSlices := (ps.Count + sliceSize - 1) / sliceSize

		if lvl == len(sliceConstraints)-1 {
			// Leaf level: PodGroups mapped to individual pods
			for s := range numSlices {
				pgName := virtualGroupName("pg", f.wl.Name, fmt.Sprintf("s.ps%s-l%d-s%d", podSetName, lvl, s))
				start := s * sliceSize
				end := min((s+1)*sliceSize, ps.Count)
				f.vpgMap[pgName] = newVPG(pgName, f.wl.Namespace, constraint.Topology, end-start)
				currentLevelNames = append(currentLevelNames, pgName)
			}
			f.podToLeafPG[ps.Name] = podSetLeafMapping{
				sliceSize: sliceSize,
				leafPGs:   currentLevelNames,
			}
		} else {
			// Higher level: CompositePodGroups grouping the children from the level below
			var nextLevelNames []schedulingGroupName
			childSize := sliceConstraints[lvl+1].Size
			childrenPerParent := sliceSize / childSize

			for s := range numSlices {
				cpgName := virtualGroupName("cpg", f.wl.Name, fmt.Sprintf("s.ps%s-l%d-s%d", podSetName, lvl, s))
				startChild := int(s * childrenPerParent)
				endChild := min(int((s+1)*childrenPerParent), len(currentLevelNames))

				for _, child := range currentLevelNames[startChild:endChild] {
					f.setParent(child, cpgName)
				}
				f.vcpgMap[cpgName] = newVCPG(cpgName, f.wl.Namespace, constraint.Topology, int32(endChild-startChild))
				nextLevelNames = append(nextLevelNames, cpgName)
			}
			currentLevelNames = nextLevelNames
		}
	}
	return currentLevelNames, nil
}

// buildRootCPG creates a root CompositePodGroup if there is more than one top-level group
func (f *virtualPodGroupFactory) buildRootCPG(topLevelGroupNames []schedulingGroupName) {
	if len(topLevelGroupNames) > 1 {
		rootCPGName := virtualGroupName("cpg", f.wl.Name, "r.root")
		for _, child := range topLevelGroupNames {
			f.setParent(child, rootCPGName)
		}
		f.vcpgMap[rootCPGName] = newVCPG(rootCPGName, f.wl.Namespace, "", int32(len(topLevelGroupNames)))
	}
}

// setParent sets the parent CompositePodGroup name on a child group and updates parent height
func (f *virtualPodGroupFactory) setParent(child, parent schedulingGroupName) {
	if pg, ok := f.vpgMap[child]; ok {
		pg.Spec.ParentCompositePodGroupName = new(string(parent))
		f.cpgHeights[parent] = max(f.cpgHeights[parent], 2)
	}
	if cpg, ok := f.vcpgMap[child]; ok {
		cpg.Spec.ParentCompositePodGroupName = new(string(parent))
		f.cpgHeights[parent] = max(f.cpgHeights[parent], f.cpgHeights[child]+1)
	}
}
