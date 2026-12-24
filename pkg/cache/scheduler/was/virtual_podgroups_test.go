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
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestVirtualPodGroupName(t *testing.T) {
	tests := map[string]struct {
		wlName         string
		wantPrefix     string
		checkLen       bool
		forbidContains []string
	}{
		"short name": {
			wlName:     "wl-1",
			wantPrefix: "virtual-pg-wl-1-",
		},
		"long name capped to maxPodNameLength": {
			wlName:   strings.Repeat("a", 300),
			checkLen: true,
		},
		"long name with dot and hyphen at truncation boundary stripped": {
			wlName:         strings.Repeat("a", 234) + ".-" + strings.Repeat("b", 50),
			checkLen:       true,
			forbidContains: []string{".-", "--"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := VirtualPodGroupName(tc.wlName)
			if tc.wantPrefix != "" && !strings.HasPrefix(got, tc.wantPrefix) {
				t.Errorf("VirtualPodGroupName() = %q, want prefix %q", got, tc.wantPrefix)
			}
			if tc.checkLen && len(got) > maxPodNameLength {
				t.Errorf("VirtualPodGroupName() length = %d, exceeds max %d", len(got), maxPodNameLength)
			}
			for _, forbidden := range tc.forbidContains {
				if strings.Contains(got, forbidden) {
					t.Errorf("VirtualPodGroupName() = %q contains forbidden substring %q", got, forbidden)
				}
			}
		})
	}
}

func TestVirtualGroupName_LongNamePreservesHashSuffix(t *testing.T) {
	longWlName := strings.Repeat("a", 253)
	name1 := virtualGroupName("pg", longWlName, "group1")
	name2 := virtualGroupName("pg", longWlName, "group2")

	if len(name1) > maxPodNameLength {
		t.Errorf("name1 length %d exceeds maxPodNameLength %d", len(name1), maxPodNameLength)
	}
	if len(name2) > maxPodNameLength {
		t.Errorf("name2 length %d exceeds maxPodNameLength %d", len(name2), maxPodNameLength)
	}
	if name1 == name2 {
		t.Errorf("expected distinct names for distinct group IDs, got identical %q", name1)
	}
}

func expectedVirtualGroupHash(wlName, groupID string) string {
	h := sha1.New()
	if groupID != "" {
		h.Write([]byte(wlName + "\n" + groupID))
	} else {
		h.Write([]byte(wlName))
	}
	return hex.EncodeToString(h.Sum(nil))[:hashLength]
}

func TestVirtualGroupName_LongGroupID(t *testing.T) {
	boundaryGroupID := "g.podsetgroup." + strings.Repeat("a", 221)
	fullGroupID := "g.podsetgroup." + strings.Repeat("a", 256)
	shortGroupIDForEmptyWl := "g.podsetgroup." + strings.Repeat("a", 200)

	tests := map[string]struct {
		prefix     string
		wlName     string
		groupID    string
		wantPrefix string
	}{
		"pg exact boundary maxWlLen == 0": {
			prefix:     "pg",
			wlName:     "wl",
			groupID:    boundaryGroupID,
			wantPrefix: "virtual-pg-" + boundaryGroupID + "-",
		},
		"cpg negative maxWlLen": {
			prefix:     "cpg",
			wlName:     "wl",
			groupID:    boundaryGroupID,
			wantPrefix: "virtual-cpg-" + boundaryGroupID + "-",
		},
		"pg 256-char podSetGroupName": {
			prefix:     "pg",
			wlName:     "wl",
			groupID:    fullGroupID,
			wantPrefix: "virtual-pg-" + fullGroupID[:236] + "-",
		},
		"cpg 256-char podSetGroupName": {
			prefix:     "cpg",
			wlName:     "wl",
			groupID:    fullGroupID,
			wantPrefix: "virtual-cpg-" + fullGroupID[:235] + "-",
		},
		"pg boundary groupID (235 chars) ending in dot": {
			prefix:     "pg",
			wlName:     "wl",
			groupID:    strings.Repeat("a", 234) + ".",
			wantPrefix: "virtual-pg-" + strings.Repeat("a", 234) + "-",
		},
		"long groupID with dot and hyphen at truncation boundary": {
			prefix:     "pg",
			wlName:     "wl",
			groupID:    strings.Repeat("a", 234) + ".-" + strings.Repeat("b", 20),
			wantPrefix: "virtual-pg-" + strings.Repeat("a", 234) + "-",
		},
		"all-dot groupID exceeding maxBodyLen": {
			prefix:     "pg",
			wlName:     "wl",
			groupID:    strings.Repeat(".", 250),
			wantPrefix: "virtual-pg-",
		},
		"wlName trims to empty when truncated": {
			prefix:     "pg",
			wlName:     strings.Repeat(".", 25) + "a",
			groupID:    shortGroupIDForEmptyWl,
			wantPrefix: "virtual-pg-" + shortGroupIDForEmptyWl + "-",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := string(virtualGroupName(tc.prefix, tc.wlName, tc.groupID))
			want := tc.wantPrefix + expectedVirtualGroupHash(tc.wlName, tc.groupID)
			if len(got) > maxPodNameLength {
				t.Errorf("virtualGroupName() length = %d, exceeds maxPodNameLength %d", len(got), maxPodNameLength)
			}
			if got != want {
				t.Errorf("virtualGroupName() = %q, want %q", got, want)
			}
			for _, forbidden := range []string{".-", "--"} {
				if strings.Contains(got, forbidden) {
					t.Errorf("virtualGroupName() = %q contains forbidden substring %q", got, forbidden)
				}
			}
		})
	}

	t.Run("distinct long groupIDs and workloads produce distinct names", func(t *testing.T) {
		base := "g.podsetgroup." + strings.Repeat("a", 250)
		sameWlGroup1 := virtualGroupName("pg", "wl-1", base+"1")
		sameWlGroup2 := virtualGroupName("pg", "wl-1", base+"2")
		otherWlGroup1 := virtualGroupName("pg", "wl-2", base+"1")

		if sameWlGroup1 == sameWlGroup2 {
			t.Errorf("expected distinct names for distinct long groupIDs, got identical %q", sameWlGroup1)
		}
		if sameWlGroup1 == otherWlGroup1 {
			t.Errorf("expected distinct names for distinct workloads with identical long groupID, got identical %q", sameWlGroup1)
		}
	})
}

func testPG(wlName, groupID, topology string, count int32, parentGroupID string) *schedulingv1beta1.PodGroup {
	pg := newVPG(virtualGroupName("pg", wlName, groupID), "default", topology, count)
	if parentGroupID != "" {
		pg.Spec.ParentCompositePodGroupName = new(string(virtualGroupName("cpg", wlName, parentGroupID)))
	}
	return pg
}

func testCPG(wlName, groupID, topology string, groupCount int32, parentGroupID string) *schedulingv1alpha3.CompositePodGroup {
	cpg := newVCPG(virtualGroupName("cpg", wlName, groupID), "default", topology, groupCount)
	if parentGroupID != "" {
		cpg.Spec.ParentCompositePodGroupName = new(string(virtualGroupName("cpg", wlName, parentGroupID)))
	}
	return cpg
}

func testLeafName(wlName, groupID string) string {
	return string(virtualGroupName("pg", wlName, groupID))
}

func TestBuildVirtualPodGroups(t *testing.T) {
	longGroupName := strings.Repeat("a", 256)
	longGroupID := "g.podsetgroup." + longGroupName
	checkGroupNameLengths := func(t *testing.T, res *WorkloadVirtualPodGroups) {
		t.Helper()
		for _, pg := range res.PodGroups {
			if len(pg.Name) > maxPodNameLength {
				t.Errorf("PodGroup %q length %d exceeds maxPodNameLength %d", pg.Name, len(pg.Name), maxPodNameLength)
			}
		}
		for _, cpg := range res.CompositePodGroups {
			if len(cpg.Name) > maxPodNameLength {
				t.Errorf("CompositePodGroup %q length %d exceeds maxPodNameLength %d", cpg.Name, len(cpg.Name), maxPodNameLength)
			}
		}
	}

	cases := map[string]struct {
		workload               *kueue.Workload
		topologyLevels         []string
		topologyLevelsByPodSet map[kueue.PodSetReference]TopologyInfo
		repeatedTopologyValues map[string]bool
		wantPodGroups          []*schedulingv1beta1.PodGroup
		wantCompositePodGroups []*schedulingv1alpha3.CompositePodGroup
		wantUnsupportable      *UnsupportableReason
		wantErr                error
		checkFn                func(t *testing.T, res *WorkloadVirtualPodGroups)
	}{
		"unsupported preferred topology": {
			workload: utiltestingapi.MakeWorkload("wl-pref", "default").
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						PreferredTopologyRequest("cloud.com/rack").
						Obj(),
				).Obj(),
			wantUnsupportable: new(ReasonPreferredTopologyNotSupported),
		},
		"plain non-TAS workload": {
			workload: utiltestingapi.MakeWorkload("wl-plain", "default").
				PodSets(
					*utiltestingapi.MakePodSet("main", 3).Obj(),
				).Obj(),
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-plain", "p.main", "", 3, ""),
			},
			checkFn: func(t *testing.T, res *WorkloadVirtualPodGroups) {
				wantLeaf := testLeafName("wl-plain", "p.main")
				for i := range 3 {
					if got := res.LeafPGForPod("main", i); got != wantLeaf {
						t.Errorf("expected leaf PG for replica %d to be %q, got %q", i, wantLeaf, got)
					}
				}
			},
		},
		"single-level required topology": {
			workload: utiltestingapi.MakeWorkload("wl-single", "default").
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						RequiredTopologyRequest("cloud.com/rack").
						Obj(),
				).Obj(),
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-single", "p.main", "cloud.com/rack", 4, ""),
			},
			checkFn: func(t *testing.T, res *WorkloadVirtualPodGroups) {
				wantLeaf := testLeafName("wl-single", "p.main")
				for i := range 4 {
					if got := res.LeafPGForPod("main", i); got != wantLeaf {
						t.Errorf("expected leaf PG for replica %d to be %q, got %q", i, wantLeaf, got)
					}
				}
			},
		},
		"required topology adds ancestors when domain values repeat": {
			workload: utiltestingapi.MakeWorkload("wl-ancestor", "default").
				PodSets(
					*utiltestingapi.MakePodSet("main", 3).
						RequiredTopologyRequest("cloud.com/rack").
						Obj(),
				).Obj(),
			topologyLevels:         []string{"cloud.com/datacenter", "cloud.com/block", "cloud.com/rack", "kubernetes.io/hostname"},
			repeatedTopologyValues: map[string]bool{"cloud.com/rack": true},
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-ancestor", "p.main", "cloud.com/rack", 3, "a.podset.main.1"),
			},
			wantCompositePodGroups: []*schedulingv1alpha3.CompositePodGroup{
				testCPG("wl-ancestor", "a.podset.main.1", "cloud.com/block", 1, "a.podset.main.0"),
				testCPG("wl-ancestor", "a.podset.main.0", "cloud.com/datacenter", 1, ""),
			},
		},
		"unique domain values do not add ancestors": {
			workload: utiltestingapi.MakeWorkload("wl-unique", "default").
				PodSets(*utiltestingapi.MakePodSet("main", 2).RequiredTopologyRequest("cloud.com/rack").Obj()).Obj(),
			topologyLevels: []string{"cloud.com/region", "cloud.com/datacenter", "cloud.com/block", "cloud.com/room", "cloud.com/rack", "kubernetes.io/hostname"},
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-unique", "p.main", "cloud.com/rack", 2, ""),
			},
		},
		"top-level topology does not add ancestor groups": {
			workload: utiltestingapi.MakeWorkload("wl-top-level", "default").
				PodSets(*utiltestingapi.MakePodSet("main", 2).RequiredTopologyRequest("cloud.com/datacenter").Obj()).Obj(),
			topologyLevels: []string{"cloud.com/datacenter", "cloud.com/block"},
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-top-level", "p.main", "cloud.com/datacenter", 2, ""),
			},
		},
		"long topology key uses a short ancestor index": {
			workload: utiltestingapi.MakeWorkload("wl-long-topology", "default").
				PodSets(*utiltestingapi.MakePodSet("main", 2).RequiredTopologyRequest(strings.Repeat("t", 240)).Obj()).Obj(),
			topologyLevels:         []string{"cloud.com/block", strings.Repeat("t", 240)},
			repeatedTopologyValues: map[string]bool{strings.Repeat("t", 240): true},
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-long-topology", "p.main", strings.Repeat("t", 240), 2, "a.podset.main.0"),
			},
			wantCompositePodGroups: []*schedulingv1alpha3.CompositePodGroup{
				testCPG("wl-long-topology", "a.podset.main.0", "cloud.com/block", 1, ""),
			},
		},
		"ancestor constraints are isolated between PodSet groups": {
			workload: utiltestingapi.MakeWorkload("wl-per-podset", "default").
				PodSets(
					*utiltestingapi.MakePodSet("main", 1).RequiredTopologyRequest("cloud.com/rack").Obj(),
					*utiltestingapi.MakePodSet("other", 1).RequiredTopologyRequest("cloud.com/rack").Obj(),
				).Obj(),
			topologyLevelsByPodSet: map[kueue.PodSetReference]TopologyInfo{
				"main": {
					Levels:         []string{"cloud.com/block", "cloud.com/rack", "kubernetes.io/hostname"},
					RepeatedValues: map[string]bool{"cloud.com/rack": true},
				},
				"other": {Levels: []string{"cloud.com/rack", "kubernetes.io/hostname"}},
			},
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-per-podset", "p.main", "cloud.com/rack", 1, "a.podset.main.0"),
				testPG("wl-per-podset", "p.other", "cloud.com/rack", 1, "r.root"),
			},
			wantCompositePodGroups: []*schedulingv1alpha3.CompositePodGroup{
				testCPG("wl-per-podset", "a.podset.main.0", "cloud.com/block", 1, "r.root"),
				testCPG("wl-per-podset", "r.root", "", 2, ""),
			},
		},
		"hostname required topology skips ancestor constraints": {
			workload: utiltestingapi.MakeWorkload("wl-hostname", "default").
				PodSets(*utiltestingapi.MakePodSet("main", 1).RequiredTopologyRequest("kubernetes.io/hostname").Obj()).Obj(),
			topologyLevels: []string{"cloud.com/datacenter", "cloud.com/block", "cloud.com/rack", "kubernetes.io/hostname"},
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-hostname", "p.main", "kubernetes.io/hostname", 1, ""),
			},
		},
		"grouped PodSets with mixed topology levels are unsupportable": {
			workload: utiltestingapi.MakeWorkload("wl-grouped-mixed", "default").
				PodSets(
					*utiltestingapi.MakePodSet("leader", 1).
						RequiredTopologyRequest("cloud.com/rack").
						PodSetGroup("group-a").
						Obj(),
					*utiltestingapi.MakePodSet("workers", 2).
						RequiredTopologyRequest("cloud.com/rack").
						PodSetGroup("group-a").
						Obj(),
				).Obj(),
			topologyLevelsByPodSet: map[kueue.PodSetReference]TopologyInfo{
				"leader": {
					Levels:         []string{"cloud.com/rack", "kubernetes.io/hostname"},
					RepeatedValues: map[string]bool{"cloud.com/rack": true},
				},
				"workers": {
					Levels:         []string{"cloud.com/block", "cloud.com/rack", "kubernetes.io/hostname"},
					RepeatedValues: map[string]bool{"cloud.com/rack": true},
				},
			},
			wantUnsupportable: new(ReasonInconsistentTopologyLevels),
		},
		"four ancestor levels exceed the hierarchy depth limit": {
			workload: utiltestingapi.MakeWorkload("wl-depth-exceeded", "default").
				PodSets(*utiltestingapi.MakePodSet("main", 1).RequiredTopologyRequest("cloud.com/rack").Obj()).Obj(),
			topologyLevels:         []string{"cloud.com/region", "cloud.com/datacenter", "cloud.com/block", "cloud.com/room", "cloud.com/rack", "kubernetes.io/hostname"},
			repeatedTopologyValues: map[string]bool{"cloud.com/rack": true},
			wantUnsupportable:      new(ReasonHierarchyDepthExceeded),
		},
		"hostname ancestor skipping keeps independent PodSets within the depth limit": {
			workload: utiltestingapi.MakeWorkload("wl-depth-root", "default").
				PodSets(
					*utiltestingapi.MakePodSet("main", 1).RequiredTopologyRequest("kubernetes.io/hostname").Obj(),
					*utiltestingapi.MakePodSet("other", 1).RequiredTopologyRequest("kubernetes.io/hostname").Obj(),
				).Obj(),
			topologyLevels: []string{"cloud.com/datacenter", "cloud.com/block", "cloud.com/rack", "kubernetes.io/hostname"},
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-depth-root", "p.main", "kubernetes.io/hostname", 1, "r.root"),
				testPG("wl-depth-root", "p.other", "kubernetes.io/hostname", 1, "r.root"),
			},
			wantCompositePodGroups: []*schedulingv1alpha3.CompositePodGroup{
				testCPG("wl-depth-root", "r.root", "", 2, ""),
			},
		},
		"multi-level TAS slices": {
			workload: utiltestingapi.MakeWorkload("wl-multi", "default").
				PodSets(
					*utiltestingapi.MakePodSet("workers", 8).
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/block", Size: 8},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/rack", Size: 4},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2},
						).
						Obj(),
				).Obj(),
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-multi", "s.psworkers-l2-s0", "kubernetes.io/hostname", 2, "s.psworkers-l1-s0"),
				testPG("wl-multi", "s.psworkers-l2-s1", "kubernetes.io/hostname", 2, "s.psworkers-l1-s0"),
				testPG("wl-multi", "s.psworkers-l2-s2", "kubernetes.io/hostname", 2, "s.psworkers-l1-s1"),
				testPG("wl-multi", "s.psworkers-l2-s3", "kubernetes.io/hostname", 2, "s.psworkers-l1-s1"),
			},
			wantCompositePodGroups: []*schedulingv1alpha3.CompositePodGroup{
				testCPG("wl-multi", "s.psworkers-l0-s0", "cloud.com/block", 2, ""),
				testCPG("wl-multi", "s.psworkers-l1-s0", "cloud.com/rack", 2, "s.psworkers-l0-s0"),
				testCPG("wl-multi", "s.psworkers-l1-s1", "cloud.com/rack", 2, "s.psworkers-l0-s0"),
			},
			checkFn: func(t *testing.T, res *WorkloadVirtualPodGroups) {
				wantLeaves := []string{
					testLeafName("wl-multi", "s.psworkers-l2-s0"),
					testLeafName("wl-multi", "s.psworkers-l2-s0"),
					testLeafName("wl-multi", "s.psworkers-l2-s1"),
					testLeafName("wl-multi", "s.psworkers-l2-s1"),
					testLeafName("wl-multi", "s.psworkers-l2-s2"),
					testLeafName("wl-multi", "s.psworkers-l2-s2"),
					testLeafName("wl-multi", "s.psworkers-l2-s3"),
					testLeafName("wl-multi", "s.psworkers-l2-s3"),
				}
				for i, want := range wantLeaves {
					if got := res.LeafPGForPod("workers", i); got != want {
						t.Errorf("expected leaf PG for replica %d to be %q, got %q", i, want, got)
					}
				}
			},
		},
		"podset group name sharing a required topology shares one leaf PodGroup": {
			workload: utiltestingapi.MakeWorkload("wl-grouped", "default").
				PodSets(
					*utiltestingapi.MakePodSet("launcher", 1).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group-a").
						Obj(),
					*utiltestingapi.MakePodSet("worker", 4).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group-a").
						Obj(),
				).Obj(),
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-grouped", "g.podsetgroup.group-a", "cloud.com/block", 5, ""),
			},
			checkFn: func(t *testing.T, res *WorkloadVirtualPodGroups) {
				wantLeaf := testLeafName("wl-grouped", "g.podsetgroup.group-a")
				if got := res.LeafPGForPod("launcher", 0); got != wantLeaf {
					t.Errorf("expected leaf PG for launcher to be %q, got %q", wantLeaf, got)
				}
				for i := range 4 {
					if got := res.LeafPGForPod("worker", i); got != wantLeaf {
						t.Errorf("expected leaf PG for worker %d to be %q, got %q", i, wantLeaf, got)
					}
				}
				if got := res.PodIndexOffset("launcher"); got != 0 {
					t.Errorf("PodIndexOffset(launcher) = %d, want 0", got)
				}
				if got := res.PodIndexOffset("worker"); got != 1 {
					t.Errorf("PodIndexOffset(worker) = %d, want 1", got)
				}
			},
		},
		"podset group with differing required topologies keeps separate leaf PodGroups": {
			workload: utiltestingapi.MakeWorkload("wl-diff-topo", "default").
				PodSets(
					*utiltestingapi.MakePodSet("launcher", 1).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup("group-a").
						Obj(),
					*utiltestingapi.MakePodSet("worker", 2).
						RequiredTopologyRequest("kubernetes.io/hostname").
						PodSetGroup("group-a").
						Obj(),
				).Obj(),
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-diff-topo", "p.launcher", "cloud.com/block", 1, "g.podsetgroup.group-a"),
				testPG("wl-diff-topo", "p.worker", "kubernetes.io/hostname", 2, "g.podsetgroup.group-a"),
			},
			wantCompositePodGroups: []*schedulingv1alpha3.CompositePodGroup{
				testCPG("wl-diff-topo", "g.podsetgroup.group-a", "cloud.com/block", 2, ""),
			},
		},
		"multi-level slices with single-level required topology": {
			workload: utiltestingapi.MakeWorkload("wl-combined", "default").
				PodSets(
					*utiltestingapi.MakePodSet("workers", 8).
						RequiredTopologyRequest("cloud.com/block").
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/rack", Size: 4},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 2},
						).
						Obj(),
				).Obj(),
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-combined", "s.psworkers-l1-s0", "kubernetes.io/hostname", 2, "s.psworkers-l0-s0"),
				testPG("wl-combined", "s.psworkers-l1-s1", "kubernetes.io/hostname", 2, "s.psworkers-l0-s0"),
				testPG("wl-combined", "s.psworkers-l1-s2", "kubernetes.io/hostname", 2, "s.psworkers-l0-s1"),
				testPG("wl-combined", "s.psworkers-l1-s3", "kubernetes.io/hostname", 2, "s.psworkers-l0-s1"),
			},
			wantCompositePodGroups: []*schedulingv1alpha3.CompositePodGroup{
				testCPG("wl-combined", "g.podset.workers", "cloud.com/block", 2, ""),
				testCPG("wl-combined", "s.psworkers-l0-s0", "cloud.com/rack", 2, "g.podset.workers"),
				testCPG("wl-combined", "s.psworkers-l0-s1", "cloud.com/rack", 2, "g.podset.workers"),
			},
			checkFn: func(t *testing.T, res *WorkloadVirtualPodGroups) {
				wantLeaves := []string{
					testLeafName("wl-combined", "s.psworkers-l1-s0"),
					testLeafName("wl-combined", "s.psworkers-l1-s0"),
					testLeafName("wl-combined", "s.psworkers-l1-s1"),
					testLeafName("wl-combined", "s.psworkers-l1-s1"),
					testLeafName("wl-combined", "s.psworkers-l1-s2"),
					testLeafName("wl-combined", "s.psworkers-l1-s2"),
					testLeafName("wl-combined", "s.psworkers-l1-s3"),
					testLeafName("wl-combined", "s.psworkers-l1-s3"),
				}
				for i, want := range wantLeaves {
					if got := res.LeafPGForPod("workers", i); got != want {
						t.Errorf("expected leaf PG for replica %d to be %q, got %q", i, want, got)
					}
				}
			},
		},
		"supports >8 children per group": {
			workload: utiltestingapi.MakeWorkload("wl-limit", "default").
				PodSets(
					*utiltestingapi.MakePodSet("large", 18).
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/block", Size: 18},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/rack", Size: 2},
						).
						Obj(),
				).Obj(),
			wantPodGroups: func() []*schedulingv1beta1.PodGroup {
				var pgs []*schedulingv1beta1.PodGroup
				for s := range 9 {
					pgs = append(pgs, testPG("wl-limit", fmt.Sprintf("s.pslarge-l1-s%d", s), "cloud.com/rack", 2, "s.pslarge-l0-s0"))
				}
				return pgs
			}(),
			wantCompositePodGroups: []*schedulingv1alpha3.CompositePodGroup{
				testCPG("wl-limit", "s.pslarge-l0-s0", "cloud.com/block", 9, ""),
			},
			checkFn: func(t *testing.T, res *WorkloadVirtualPodGroups) {
				for i := range 18 {
					wantLeaf := testLeafName("wl-limit", fmt.Sprintf("s.pslarge-l1-s%d", i/2))
					if got := res.LeafPGForPod("large", i); got != wantLeaf {
						t.Errorf("expected leaf PG for replica %d to be %q, got %q", i, wantLeaf, got)
					}
				}
			},
		},
		"exceeds hierarchy depth (>4 levels)": {
			workload: utiltestingapi.MakeWorkload("wl-depth", "default").
				PodSets(
					*utiltestingapi.MakePodSet("workers", 8).
						RequiredTopologyRequest("cloud.com/datacenter").
						PodSetGroup("group-a").
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/block", Size: 4},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/rack", Size: 2},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 1},
						).
						Obj(),
					*utiltestingapi.MakePodSet("other", 1).Obj(),
				).Obj(),
			wantUnsupportable: new(ReasonHierarchyDepthExceeded),
		},
		"JobSet with launcher and 3-level sliced workers produces valid depth-4 hierarchy": {
			workload: utiltestingapi.MakeWorkload("wl-jobset-sliced", "default").
				PodSets(
					*utiltestingapi.MakePodSet("launcher", 1).Obj(),
					*utiltestingapi.MakePodSet("workers", 8).
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/block", Size: 4},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/rack", Size: 2},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "kubernetes.io/hostname", Size: 1},
						).
						Obj(),
				).Obj(),
			wantPodGroups: func() []*schedulingv1beta1.PodGroup {
				pgs := []*schedulingv1beta1.PodGroup{
					testPG("wl-jobset-sliced", "p.launcher", "", 1, "r.root"),
				}
				for s := range 8 {
					pgs = append(pgs, testPG("wl-jobset-sliced", fmt.Sprintf("s.psworkers-l2-s%d", s), "kubernetes.io/hostname", 1, fmt.Sprintf("s.psworkers-l1-s%d", s/2)))
				}
				return pgs
			}(),
			wantCompositePodGroups: func() []*schedulingv1alpha3.CompositePodGroup {
				cpgs := []*schedulingv1alpha3.CompositePodGroup{
					testCPG("wl-jobset-sliced", "r.root", "", 3, ""),
					testCPG("wl-jobset-sliced", "s.psworkers-l0-s0", "cloud.com/block", 2, "r.root"),
					testCPG("wl-jobset-sliced", "s.psworkers-l0-s1", "cloud.com/block", 2, "r.root"),
				}
				for s := range 4 {
					cpgs = append(cpgs, testCPG("wl-jobset-sliced", fmt.Sprintf("s.psworkers-l1-s%d", s), "cloud.com/rack", 2, fmt.Sprintf("s.psworkers-l0-s%d", s/2)))
				}
				return cpgs
			}(),
			checkFn: func(t *testing.T, res *WorkloadVirtualPodGroups) {
				if got, want := res.LeafPGForPod("launcher", 0), testLeafName("wl-jobset-sliced", "p.launcher"); got != want {
					t.Errorf("expected leaf PG for launcher to be %q, got %q", want, got)
				}
				for i := range 8 {
					want := testLeafName("wl-jobset-sliced", fmt.Sprintf("s.psworkers-l2-s%d", i))
					if got := res.LeafPGForPod("workers", i); got != want {
						t.Errorf("expected leaf PG for worker %d to be %q, got %q", i, want, got)
					}
				}
			},
		},
		"nil workload": {
			workload: nil,
			wantErr:  errWorkloadIsNil,
		},
		"zero total pod count": {
			workload: utiltestingapi.MakeWorkload("wl-zero", "default").
				PodSets(*utiltestingapi.MakePodSet("main", 0).Obj()).
				Obj(),
		},
		"zero-count PodSet alongside non-zero PodSet": {
			workload: utiltestingapi.MakeWorkload("wl-zero-mixed", "default").
				PodSets(
					*utiltestingapi.MakePodSet("empty", 0).Obj(),
					*utiltestingapi.MakePodSet("main", 3).Obj(),
				).Obj(),
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-zero-mixed", "p.main", "", 3, ""),
			},
			checkFn: func(t *testing.T, res *WorkloadVirtualPodGroups) {
				wantLeaf := testLeafName("wl-zero-mixed", "p.main")
				for i := range 3 {
					if got := res.LeafPGForPod("main", i); got != wantLeaf {
						t.Errorf("expected leaf PG for replica %d to be %q, got %q", i, wantLeaf, got)
					}
				}
			},
		},
		"invalid slice size non-positive": {
			workload: utiltestingapi.MakeWorkload("wl-invalid-size", "default").
				PodSets(
					*utiltestingapi.MakePodSet("main", 4).
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/rack", Size: 0},
						).
						Obj(),
				).Obj(),
			wantErr: errNonPositiveSliceSize,
		},
		"invalid slice size not evenly divisible": {
			workload: utiltestingapi.MakeWorkload("wl-indivisible", "default").
				PodSets(
					*utiltestingapi.MakePodSet("main", 12).
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/block", Size: 6},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/rack", Size: 4},
						).
						Obj(),
				).Obj(),
			wantErr: errSliceSizeNotDivisor,
		},
		"podset named root does not collide with root composite podgroup": {
			workload: utiltestingapi.MakeWorkload("wl-root-name", "default").
				PodSets(
					*utiltestingapi.MakePodSet("root", 4).
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/block", Size: 4},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/rack", Size: 2},
						).
						Obj(),
					*utiltestingapi.MakePodSet("other", 1).Obj(),
				).Obj(),
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-root-name", "s.psroot-l1-s0", "cloud.com/rack", 2, "s.psroot-l0-s0"),
				testPG("wl-root-name", "s.psroot-l1-s1", "cloud.com/rack", 2, "s.psroot-l0-s0"),
				testPG("wl-root-name", "p.other", "", 1, "r.root"),
			},
			wantCompositePodGroups: []*schedulingv1alpha3.CompositePodGroup{
				testCPG("wl-root-name", "r.root", "", 2, ""),
				testCPG("wl-root-name", "s.psroot-l0-s0", "cloud.com/block", 2, "r.root"),
			},
			checkFn: func(t *testing.T, res *WorkloadVirtualPodGroups) {
				if got, want := res.LeafPGForPod("other", 0), testLeafName("wl-root-name", "p.other"); got != want {
					t.Errorf("expected leaf PG for other to be %q, got %q", want, got)
				}
				if got, want := res.LeafPGForPod("root", 0), testLeafName("wl-root-name", "s.psroot-l1-s0"); got != want {
					t.Errorf("expected leaf PG for root 0 to be %q, got %q", want, got)
				}
				if got, want := res.LeafPGForPod("root", 1), testLeafName("wl-root-name", "s.psroot-l1-s0"); got != want {
					t.Errorf("expected leaf PG for root 1 to be %q, got %q", want, got)
				}
				if got, want := res.LeafPGForPod("root", 2), testLeafName("wl-root-name", "s.psroot-l1-s1"); got != want {
					t.Errorf("expected leaf PG for root 2 to be %q, got %q", want, got)
				}
				if got, want := res.LeafPGForPod("root", 3), testLeafName("wl-root-name", "s.psroot-l1-s1"); got != want {
					t.Errorf("expected leaf PG for root 3 to be %q, got %q", want, got)
				}
			},
		},
		"long podset group name sharing a required topology shares one leaf PodGroup": {
			workload: utiltestingapi.MakeWorkload("wl-long-group", "default").
				PodSets(
					*utiltestingapi.MakePodSet("leader", 1).
						RequiredTopologyRequest("kubernetes.io/hostname").
						PodSetGroup(longGroupName).
						Obj(),
					*utiltestingapi.MakePodSet("workers", 2).
						RequiredTopologyRequest("kubernetes.io/hostname").
						PodSetGroup(longGroupName).
						Obj(),
				).Obj(),
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-long-group", longGroupID, "kubernetes.io/hostname", 3, ""),
			},
			checkFn: func(t *testing.T, res *WorkloadVirtualPodGroups) {
				checkGroupNameLengths(t, res)
				wantLeaf := testLeafName("wl-long-group", longGroupID)
				if got := res.LeafPGForPod("leader", 0); got != wantLeaf {
					t.Errorf("expected leaf PG for leader to be %q, got %q", wantLeaf, got)
				}
				for i := range 2 {
					if got := res.LeafPGForPod("workers", i); got != wantLeaf {
						t.Errorf("expected leaf PG for worker %d to be %q, got %q", i, wantLeaf, got)
					}
				}
			},
		},
		"long podset group name with enclosing CompositePodGroup and sliced PodSet": {
			workload: utiltestingapi.MakeWorkload("wl-long-group-cpg", "default").
				PodSets(
					*utiltestingapi.MakePodSet("leader", 1).
						RequiredTopologyRequest("cloud.com/block").
						PodSetGroup(longGroupName).
						Obj(),
					*utiltestingapi.MakePodSet("workers", 4).
						RequiredTopologyRequest("cloud.com/block").
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: "cloud.com/rack", Size: 2},
						).
						PodSetGroup(longGroupName).
						Obj(),
				).Obj(),
			wantPodGroups: []*schedulingv1beta1.PodGroup{
				testPG("wl-long-group-cpg", "p.leader", "cloud.com/block", 1, longGroupID),
				testPG("wl-long-group-cpg", "s.psworkers-l0-s0", "cloud.com/rack", 2, longGroupID),
				testPG("wl-long-group-cpg", "s.psworkers-l0-s1", "cloud.com/rack", 2, longGroupID),
			},
			wantCompositePodGroups: []*schedulingv1alpha3.CompositePodGroup{
				testCPG("wl-long-group-cpg", longGroupID, "cloud.com/block", 3, ""),
			},
			checkFn: checkGroupNameLengths,
		},
	}

	cmpOpts := cmp.Options{
		cmpopts.EquateEmpty(),
		cmpopts.SortSlices(func(a, b *schedulingv1beta1.PodGroup) bool {
			return a.Name < b.Name
		}),
		cmpopts.SortSlices(func(a, b *schedulingv1alpha3.CompositePodGroup) bool {
			return a.Name < b.Name
		}),
		cmpopts.IgnoreFields(schedulingv1beta1.PodGroup{}, "TypeMeta", "Status"),
		cmpopts.IgnoreFields(schedulingv1alpha3.CompositePodGroup{}, "TypeMeta", "Status"),
		cmpopts.IgnoreFields(metav1.ObjectMeta{}, "CreationTimestamp"),
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			topologyLevels := tc.topologyLevelsByPodSet
			if topologyLevels == nil && len(tc.topologyLevels) > 0 {
				topologyLevels = make(map[kueue.PodSetReference]TopologyInfo, len(tc.workload.Spec.PodSets))
				for _, podSet := range tc.workload.Spec.PodSets {
					topologyLevels[podSet.Name] = TopologyInfo{
						Levels:         tc.topologyLevels,
						RepeatedValues: tc.repeatedTopologyValues,
					}
				}
			}
			res, err := BuildVirtualPodGroups(tc.workload, topologyLevels)

			if tc.wantErr != nil {
				if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
					t.Errorf("unexpected error (-want,+got):\n%s", diff)
				}
				return
			}

			if tc.wantUnsupportable != nil {
				if err == nil {
					t.Fatalf("expected unsupportable error %s, got nil", *tc.wantUnsupportable)
				}
				var unsuppErr *ErrUnsupportableWorkload
				if !errors.As(err, &unsuppErr) {
					t.Fatalf("expected ErrUnsupportableWorkload, got: %v", err)
				}
				if diff := cmp.Diff(*tc.wantUnsupportable, unsuppErr.Reason); diff != "" {
					t.Errorf("unexpected unsupportable reason (-want,+got):\n%s", diff)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if res == nil {
				if tc.wantPodGroups != nil || tc.wantCompositePodGroups != nil {
					t.Fatalf("expected non-nil result, got nil")
				}
				return
			}
			if diff := cmp.Diff(tc.wantPodGroups, res.PodGroups, cmpOpts); diff != "" {
				t.Errorf("unexpected PodGroups (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantCompositePodGroups, res.CompositePodGroups, cmpOpts); diff != "" {
				t.Errorf("unexpected CompositePodGroups (-want,+got):\n%s", diff)
			}
			if tc.checkFn != nil {
				tc.checkFn(t, res)
			}
		})
	}
}
