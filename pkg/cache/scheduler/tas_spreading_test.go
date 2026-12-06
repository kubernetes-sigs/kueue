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
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
)

// newSpreadingTestSnapshot builds a snapshot over block/rack/hostname, the
// level set the spreading helpers are keyed against.
func newSpreadingTestSnapshot(t *testing.T) *TASFlavorSnapshot {
	t.Helper()
	readyTreeNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}).
		Ready()
	levels := []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}
	return newTASFlavorSnapshot(testr.New(t), flavorInformation{TopologyName: "topology"},
		newTopologyTree(levels, []*corev1.Node{
			readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj(),
			readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b2").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n2").Obj(),
		}, 0))
}

func spreadingRule(key string, mode utiltas.TopologySpreadingEnforcementMode) utiltas.SpreadingRule {
	return utiltas.SpreadingRule{TopologyKey: key, EnforcementMode: mode}
}

// spreadingSpecFor builds a spec directly, since these cases exercise the
// rules rather than the selector.
func spreadingSpecFor(t *testing.T, rules ...utiltas.SpreadingRule) *utiltas.SpreadingSpec {
	t.Helper()
	spec, err := utiltas.NewSpreadingSpec(nil, rules, "")
	if err != nil {
		t.Fatalf("NewSpreadingSpec() unexpected error: %v", err)
	}
	return spec
}

func TestHasRequiredSpreadingLevels(t *testing.T) {
	cases := map[string]struct {
		rules   []utiltas.SpreadingRule
		nilSpec bool
		want    bool
	}{
		"no spreading spec": {
			nilSpec: true,
			want:    true,
		},
		"Required rule naming a level of this topology": {
			rules: []utiltas.SpreadingRule{spreadingRule(treeTestRackLabel, utiltas.TopologySpreadingEnforcementModeRequired)},
			want:  true,
		},
		"Required rule naming a level absent from this topology": {
			rules: []utiltas.SpreadingRule{spreadingRule("cloud.provider.com/topology-zone", utiltas.TopologySpreadingEnforcementModeRequired)},
			want:  false,
		},
		// A Preferred rule is a preference, so a flavor missing its level
		// stays usable with the rule skipped.
		"Preferred rule naming a level absent from this topology": {
			rules: []utiltas.SpreadingRule{spreadingRule("cloud.provider.com/topology-zone", utiltas.TopologySpreadingEnforcementModePreferred)},
			want:  true,
		},
		"one Required rule present, one Preferred rule absent": {
			rules: []utiltas.SpreadingRule{
				spreadingRule(treeTestBlockLabel, utiltas.TopologySpreadingEnforcementModeRequired),
				spreadingRule("cloud.provider.com/topology-zone", utiltas.TopologySpreadingEnforcementModePreferred),
			},
			want: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			snapshot := newSpreadingTestSnapshot(t)
			var spec *utiltas.SpreadingSpec
			if !tc.nilSpec {
				spec = spreadingSpecFor(t, tc.rules...)
			}
			if got := snapshot.HasRequiredSpreadingLevels(spec); got != tc.want {
				t.Errorf("HasRequiredSpreadingLevels() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveSpreadLevelRules(t *testing.T) {
	cases := map[string]struct {
		rules   []utiltas.SpreadingRule
		nilSpec bool
		want    map[int]utiltas.SpreadingRule
	}{
		"no spreading spec": {
			nilSpec: true,
			want:    nil,
		},
		"rules keyed by the level index they resolve to": {
			rules: []utiltas.SpreadingRule{
				spreadingRule(treeTestBlockLabel, utiltas.TopologySpreadingEnforcementModeRequired),
				spreadingRule(treeTestRackLabel, utiltas.TopologySpreadingEnforcementModePreferred),
			},
			want: map[int]utiltas.SpreadingRule{
				0: spreadingRule(treeTestBlockLabel, utiltas.TopologySpreadingEnforcementModeRequired),
				1: spreadingRule(treeTestRackLabel, utiltas.TopologySpreadingEnforcementModePreferred),
			},
		},
		// A level absent from this flavor's topology is skipped, so one
		// annotation stays usable across flavors with different topologies.
		"rule naming a level absent from this topology is skipped": {
			rules: []utiltas.SpreadingRule{
				spreadingRule(treeTestBlockLabel, utiltas.TopologySpreadingEnforcementModeRequired),
				spreadingRule("cloud.provider.com/topology-zone", utiltas.TopologySpreadingEnforcementModeRequired),
			},
			want: map[int]utiltas.SpreadingRule{
				0: spreadingRule(treeTestBlockLabel, utiltas.TopologySpreadingEnforcementModeRequired),
			},
		},
		// An empty result must be empty rather than absent: a non-empty map is
		// the signal that spreading applies at all.
		"no rule resolves": {
			rules: []utiltas.SpreadingRule{
				spreadingRule("cloud.provider.com/topology-zone", utiltas.TopologySpreadingEnforcementModeRequired),
			},
			want: map[int]utiltas.SpreadingRule{},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			snapshot := newSpreadingTestSnapshot(t)
			var spec *utiltas.SpreadingSpec
			if !tc.nilSpec {
				spec = spreadingSpecFor(t, tc.rules...)
			}
			got := snapshot.resolveSpreadLevelRules(spec)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("resolveSpreadLevelRules() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAncestorAtLevel(t *testing.T) {
	snapshot := newSpreadingTestSnapshot(t)
	blockIdx, rackIdx, hostIdx := 0, 1, 2
	block := snapshot.domainsPerLevel[blockIdx]["b1"]
	rack := snapshot.domainsPerLevel[rackIdx]["b1,r1"]
	// A leaf is keyed by its hostname alone, not by its full level-values path.
	leaf := snapshot.domainsPerLevel[hostIdx]["n1"]
	if block == nil || rack == nil || leaf == nil {
		t.Fatalf("test topology is missing a domain: block=%v rack=%v leaf=%v", block, rack, leaf)
	}

	cases := map[string]struct {
		domain   *domain
		levelIdx int
		want     *domain
	}{
		"leaf to its own level": {domain: leaf, levelIdx: hostIdx, want: leaf},
		"leaf to its rack":      {domain: leaf, levelIdx: rackIdx, want: rack},
		"leaf to its block":     {domain: leaf, levelIdx: blockIdx, want: block},
		"rack to its own level": {domain: rack, levelIdx: rackIdx, want: rack},
		// The domain is above the requested level, so it spans every domain
		// there and pins none of them.
		"block to a level below it": {domain: block, levelIdx: rackIdx, want: nil},
		"rack to a level below it":  {domain: rack, levelIdx: hostIdx, want: nil},
		"nil domain":                {domain: nil, levelIdx: blockIdx, want: nil},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := ancestorAtLevel(tc.domain, tc.levelIdx); got != tc.want {
				t.Errorf("ancestorAtLevel() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestCompareSpreadPriorityAboveRuleLevel covers comparing domains that sit
// above a rule's level: neither has an ancestor there, so the rule cannot
// order them and the capacity order the caller established is preserved.
func TestCompareSpreadPriorityAboveRuleLevel(t *testing.T) {
	snapshot := newSpreadingTestSnapshot(t)
	rackIdx := 1
	rules := map[int]utiltas.SpreadingRule{
		rackIdx: spreadingRule(treeTestRackLabel, utiltas.TopologySpreadingEnforcementModeRequired),
	}

	b1, b2 := snapshot.domainsPerLevel[0]["b1"], snapshot.domainsPerLevel[0]["b2"]
	if b1 == nil || b2 == nil {
		t.Fatalf("test topology is missing a block domain: b1=%v b2=%v", b1, b2)
	}
	// Occupancy that would order the two blocks if the rule applied to them.
	snapshot.domainStateOf(b1).spread = spreadOccupancy{count: 2, parentCount: 2}
	snapshot.domainStateOf(b2).spread = spreadOccupancy{count: 0, parentCount: 2}

	if got := snapshot.compareSpreadPriority(b1, b2, []int{rackIdx}, rules); got != 0 {
		t.Errorf("compareSpreadPriority() = %d, want 0 for domains above the rule's level", got)
	}
	if got := snapshot.sortedBySpreadPriority([]*domain{b1, b2}, rules); got[0] != b1 {
		t.Errorf("sortedBySpreadPriority() reordered domains above the rule's level")
	}
}

func TestFilterOutBannedDomains(t *testing.T) {
	cases := map[string]struct {
		spread      map[utiltas.TopologyDomainID]spreadOccupancy
		wantAllowed []string
		wantBanned  []string
	}{
		"no domain over its share": {
			spread: map[utiltas.TopologyDomainID]spreadOccupancy{
				"b1": {count: 1, parentCount: 2},
				"b2": {count: 1, parentCount: 2},
			},
			wantAllowed: []string{"b1", "b2"},
		},
		"one domain over its share": {
			spread: map[utiltas.TopologyDomainID]spreadOccupancy{
				"b1": {count: 1, parentCount: 1},
				"b2": {count: 0, parentCount: 1},
			},
			wantAllowed: []string{"b2"},
			wantBanned:  []string{"b1"},
		},
		"every domain over its share": {
			spread: map[utiltas.TopologyDomainID]spreadOccupancy{
				"b1": {count: 2, parentCount: 2},
				"b2": {count: 2, parentCount: 2},
			},
			wantAllowed: []string{},
			wantBanned:  []string{"b1", "b2"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			snapshot := newSpreadingTestSnapshot(t)
			rule := spreadingRule(treeTestBlockLabel, utiltas.TopologySpreadingEnforcementModeRequired)
			rule.MaxShareAllowingPlacement = resource.MustParse("0.5")
			rules := map[int]utiltas.SpreadingRule{0: rule}

			blocks := []*domain{snapshot.domainsPerLevel[0]["b1"], snapshot.domainsPerLevel[0]["b2"]}
			for _, d := range blocks {
				snapshot.domainStateOf(d).spread = tc.spread[d.id]
			}

			allowed, banned := snapshot.filterOutBannedDomains(blocks, rules)
			if diff := cmp.Diff(tc.wantAllowed, domainIDs(allowed)); diff != "" {
				t.Errorf("Unexpected allowed domains (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantBanned, domainIDs(banned)); diff != "" {
				t.Errorf("Unexpected banned domains (-want,+got):\n%s", diff)
			}
		})
	}
}
