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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

const spreadCountsTestFlavor kueue.ResourceFlavorReference = "tas-flavor"

// appMainSpreading builds a spec selecting the Workloads these tests label
// app=main, and no others, so a case can add an unrelated Workload to prove it
// is not counted. It goes through NewSpreadingSpec because a hand-built
// literal would carry no compiled selector.
func appMainSpreading(t *testing.T, levelKeys ...string) *utiltas.SpreadingSpec {
	t.Helper()
	rules := make([]utiltas.SpreadingRule, 0, len(levelKeys))
	for _, key := range levelKeys {
		rules = append(rules, utiltas.SpreadingRule{TopologyKey: key})
	}
	spec, err := utiltas.NewSpreadingSpec(
		[]metav1.LabelSelectorRequirement{
			{Key: "app", Operator: metav1.LabelSelectorOpIn, Values: []string{"main"}},
		},
		rules,
		// An explicit selector, so the job-uid default is not in play here.
		"",
	)
	if err != nil {
		t.Fatalf("NewSpreadingSpec() unexpected error: %v", err)
	}
	return spec
}

// spreadKeyForGroupName is the PodSetGroupKey of a PodSet declaring the given
// group name; spreadKeyForPodSetName is the key of a PodSet that declares no
// group, so it falls back to its own name. Both go through the production
// helper, so spreading tests assert on the grouping rather than restating the
// key's string format - and a PodSet name and a group name that happen to be
// equal stay distinct here exactly as they do in production.
func spreadKeyForGroupName(name string) utiltas.PodSetGroupKey {
	return utiltas.GroupKeyForPodSet(&kueue.PodSet{
		TopologyRequest: &kueue.PodSetTopologyRequest{PodSetGroupName: &name},
	})
}

func spreadKeyForPodSetName(name kueue.PodSetReference) utiltas.PodSetGroupKey {
	return utiltas.GroupKeyForPodSet(&kueue.PodSet{Name: name})
}

func TestTopologySpreadCounts(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, true)
	levels := []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}
	log := testr.New(t)
	tasFlavor := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "topology"}, newTopologyTree(levels, []*corev1.Node{
		readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj(),
		readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n2").Obj(),
		readyTreeNode.Clone().Name("n3").Label(treeTestBlockLabel, "b2").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n3").Obj(),
	}, 0))

	incomingObj := utiltestingapi.MakeWorkload("incoming", "ns").
		PodSets(
			*utiltestingapi.MakePodSet("worker-a", 1).PodSetGroup("group-a").Obj(),
			*utiltestingapi.MakePodSet("worker-b", 1).PodSetGroup("group-b").Obj(),
		).
		Obj()
	incoming := workload.NewInfo(log, incomingObj)
	incoming.TopologySpreading = map[utiltas.PodSetGroupKey]*utiltas.SpreadingSpec{
		spreadKeyForGroupName("group-a"): appMainSpreading(t, treeTestBlockLabel, treeTestRackLabel),
		spreadKeyForGroupName("group-b"): appMainSpreading(t, treeTestBlockLabel),
	}

	requests := WorkloadTASRequests{
		spreadCountsTestFlavor: {
			{PodSet: &incomingObj.Spec.PodSets[0], PodSetGroupName: new("group-a")},
			{PodSet: &incomingObj.Spec.PodSets[1], PodSetGroupName: new("group-b")},
		},
	}

	groupA := utiltestingapi.MakeWorkload("", "ns").
		Label("app", "main").
		PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").Obj())
	existing := []*kueue.Workload{
		utiltestingapi.MakeWorkload("wl-1", "ns").
			Label("app", "main").
			PodSets(
				*utiltestingapi.MakePodSet("a-1", 1).PodSetGroup("group-a").Obj(),
				*utiltestingapi.MakePodSet("a-2", 1).PodSetGroup("group-a").Obj(),
				*utiltestingapi.MakePodSet("b", 1).PodSetGroup("group-b").Obj(),
			).
			Admission(utiltestingapi.MakeAdmission("cq").
				PodSets(
					utiltestingapi.MakePodSetAssignment("a-1").
						Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n1"}, 1).Obj()).
							Obj()).
						Obj(),
					utiltestingapi.MakePodSetAssignment("a-2").
						Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n2"}, 1).Obj()).
							Obj()).
						Obj(),
					utiltestingapi.MakePodSetAssignment("b").
						Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n3"}, 1).Obj()).
							Obj()).
						Obj(),
				).Obj()).
			Obj(),
		groupA.Clone().Name("wl-2").
			Admission(utiltestingapi.MakeAdmission("cq").
				PodSets(
					utiltestingapi.MakePodSetAssignment("a").
						Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n2"}, 1).Obj()).
							Obj()).
						Obj(),
				).Obj()).
			Obj(),
		groupA.Clone().Name("other-label").Label("app", "other").
			Admission(utiltestingapi.MakeAdmission("cq").
				PodSets(
					utiltestingapi.MakePodSetAssignment("a").
						Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n3"}, 1).Obj()).
							Obj()).
						Obj(),
				).Obj()).
			Obj(),
		utiltestingapi.MakeWorkload("other-ns", "other-ns").
			Label("app", "main").
			PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").Obj()).
			Admission(utiltestingapi.MakeAdmission("cq").
				PodSets(
					utiltestingapi.MakePodSetAssignment("a").
						Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n3"}, 1).Obj()).
							Obj()).
						Obj(),
				).Obj()).
			Obj(),
	}
	cq := &ClusterQueueSnapshot{
		Workloads:  make(map[workload.Reference]*workload.Info, len(existing)),
		TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{spreadCountsTestFlavor: tasFlavor},
	}
	for _, wl := range existing {
		cq.Workloads[workload.Key(wl)] = workload.NewInfo(log, wl)
	}

	got := cq.topologySpreadCountsForFlavor(incoming, spreadCountsTestFlavor, requests[spreadCountsTestFlavor])
	want := PodSetGroupNameToTreeCount{
		spreadKeyForGroupName("group-a"): {
			Total: 2,
			ByDomain: map[utiltas.TopologyDomainID]int32{
				"b1":    2,
				"b1,r1": 2,
			},
		},
		spreadKeyForGroupName("group-b"): {
			Total:    1,
			ByDomain: map[utiltas.TopologyDomainID]int32{"b2": 1},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("topologySpreadCountsForFlavor() mismatch (-want +got):\n%s", diff)
	}

	gotSimulateEmpty := cq.topologySpreadCountsForFlavor(incoming, spreadCountsTestFlavor, requests[spreadCountsTestFlavor], WithSpreadCountsSimulateEmpty(true))
	wantSimulateEmpty := PodSetGroupNameToTreeCount{
		spreadKeyForGroupName("group-a"): {
			Total:    0,
			ByDomain: map[utiltas.TopologyDomainID]int32{},
		},
		spreadKeyForGroupName("group-b"): {
			Total:    0,
			ByDomain: map[utiltas.TopologyDomainID]int32{},
		},
	}
	if diff := cmp.Diff(wantSimulateEmpty, gotSimulateEmpty); diff != "" {
		t.Errorf("topologySpreadCountsForFlavor(simulateEmpty=true) mismatch (-want +got):\n%s", diff)
	}
}

func TestTopologySpreadCountsExcludesSelf(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, true)
	levels := []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}
	log := testr.New(t)
	tasFlavor := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "topology"}, newTopologyTree(levels, []*corev1.Node{
		readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj(),
		readyTreeNode.Clone().Name("n3").Label(treeTestBlockLabel, "b2").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n3").Obj(),
	}, 0))

	// An admitted Workload being re-placed: it matches its own selector and is
	// already in the snapshot with a topology assignment.
	groupA := utiltestingapi.MakeWorkload("", "ns").
		Label("app", "main").
		PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").Obj())
	incomingObj := groupA.Clone().Name("incoming").
		Admission(utiltestingapi.MakeAdmission("cq").
			PodSets(
				utiltestingapi.MakePodSetAssignment("a").
					Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n1"}, 1).Obj()).
						Obj()).
					Obj(),
			).Obj()).
		Obj()
	incoming := workload.NewInfo(log, incomingObj)
	incoming.TopologySpreading = map[utiltas.PodSetGroupKey]*utiltas.SpreadingSpec{
		spreadKeyForGroupName("group-a"): appMainSpreading(t, treeTestBlockLabel, treeTestRackLabel),
	}

	other := groupA.Clone().Name("wl-1").
		Admission(utiltestingapi.MakeAdmission("cq").
			PodSets(
				utiltestingapi.MakePodSetAssignment("a").
					Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n3"}, 1).Obj()).
						Obj()).
					Obj(),
			).Obj()).
		Obj()
	cq := &ClusterQueueSnapshot{
		Workloads: map[workload.Reference]*workload.Info{
			workload.Key(incomingObj): incoming,
			workload.Key(other):       workload.NewInfo(log, other),
		},
		TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{spreadCountsTestFlavor: tasFlavor},
	}

	requests := WorkloadTASRequests{
		spreadCountsTestFlavor: {
			{PodSet: &incomingObj.Spec.PodSets[0], PodSetGroupName: new("group-a")},
		},
	}

	got := cq.topologySpreadCountsForFlavor(incoming, spreadCountsTestFlavor, requests[spreadCountsTestFlavor])
	want := PodSetGroupNameToTreeCount{
		spreadKeyForGroupName("group-a"): {
			Total: 1,
			ByDomain: map[utiltas.TopologyDomainID]int32{
				"b2":    1,
				"b2,r2": 1,
			},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("topologySpreadCountsForFlavor() mismatch (-want +got):\n%s", diff)
	}
}

// TestTopologySpreadCountsHostnameLessTopology covers a Topology that does not
// declare kubernetes.io/hostname. TASNodeFeasibilityForAllLevels injects a
// virtual hostname leaf into the tree, but buildAssignment publishes the
// assignment rolled up to the declared levels, so the assignment is shallower
// than the tree. Counting must still attribute it, or every domain reads as
// empty and spreading silently stops constraining anything.
func TestTopologySpreadCountsHostnameLessTopology(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, true)
	declaredLevels := []string{treeTestBlockLabel, treeTestRackLabel}
	log := testr.New(t)
	tree := newTopologyTree(declaredLevels, []*corev1.Node{
		readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj(),
		readyTreeNode.Clone().Name("n2").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n2").Obj(),
		readyTreeNode.Clone().Name("n3").Label(treeTestBlockLabel, "b2").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n3").Obj(),
	}, 0)
	if !tree.virtualHostname {
		t.Fatalf("expected a virtual hostname level to be injected for levels %v", declaredLevels)
	}
	tasFlavor := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "topology"}, tree)

	incomingObj := utiltestingapi.MakeWorkload("incoming", "ns").
		PodSets(*utiltestingapi.MakePodSet("worker", 1).PodSetGroup("group-a").Obj()).
		Obj()
	incoming := workload.NewInfo(log, incomingObj)
	incoming.TopologySpreading = map[utiltas.PodSetGroupKey]*utiltas.SpreadingSpec{
		spreadKeyForGroupName("group-a"): appMainSpreading(t, treeTestBlockLabel, treeTestRackLabel),
	}

	requests := WorkloadTASRequests{
		spreadCountsTestFlavor: {
			{PodSet: &incomingObj.Spec.PodSets[0], PodSetGroupName: new("group-a")},
		},
	}

	groupA := utiltestingapi.MakeWorkload("", "ns").
		Label("app", "main").
		PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").Obj())
	existing := []*kueue.Workload{
		groupA.Clone().Name("wl-1").
			Admission(utiltestingapi.MakeAdmission("cq").
				PodSets(
					utiltestingapi.MakePodSetAssignment("a").
						Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(declaredLevels).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1", "r1"}, 1).Obj()).
							Obj()).
						Obj(),
				).Obj()).
			Obj(),
		groupA.Clone().Name("wl-2").
			Admission(utiltestingapi.MakeAdmission("cq").
				PodSets(
					utiltestingapi.MakePodSetAssignment("a").
						Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(declaredLevels).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b2", "r2"}, 1).Obj()).
							Obj()).
						Obj(),
				).Obj()).
			Obj(),
	}
	cq := &ClusterQueueSnapshot{
		Workloads:  make(map[workload.Reference]*workload.Info, len(existing)),
		TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{spreadCountsTestFlavor: tasFlavor},
	}
	for _, wl := range existing {
		cq.Workloads[workload.Key(wl)] = workload.NewInfo(log, wl)
	}

	got := cq.topologySpreadCountsForFlavor(incoming, spreadCountsTestFlavor, requests[spreadCountsTestFlavor])
	want := PodSetGroupNameToTreeCount{
		spreadKeyForGroupName("group-a"): {
			Total: 2,
			ByDomain: map[utiltas.TopologyDomainID]int32{
				"b1":    1,
				"b1,r1": 1,
				"b2":    1,
				"b2,r2": 1,
			},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("topologySpreadCountsForFlavor() mismatch (-want +got):\n%s", diff)
	}
}

// TestTopologySpreadCountsHostnameLevelRule covers a rule naming the hostname
// level of a Topology that declares it. A leaf's domain ID is the hostname
// alone, not its full level-values path, so the count has to be keyed the way
// the tree keys the domain - which is what populateSpreadCounts reads back.
func TestTopologySpreadCountsHostnameLevelRule(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, true)
	levels := []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}
	log := testr.New(t)
	tasFlavor := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "topology"}, newTopologyTree(levels, []*corev1.Node{
		readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj(),
		readyTreeNode.Clone().Name("n3").Label(treeTestBlockLabel, "b2").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n3").Obj(),
	}, 0))

	incomingObj := utiltestingapi.MakeWorkload("incoming", "ns").
		PodSets(*utiltestingapi.MakePodSet("worker", 1).PodSetGroup("group-a").Obj()).
		Obj()
	incoming := workload.NewInfo(log, incomingObj)
	incoming.TopologySpreading = map[utiltas.PodSetGroupKey]*utiltas.SpreadingSpec{
		spreadKeyForGroupName("group-a"): appMainSpreading(t, corev1.LabelHostname),
	}

	requests := WorkloadTASRequests{
		spreadCountsTestFlavor: {
			{PodSet: &incomingObj.Spec.PodSets[0], PodSetGroupName: new("group-a")},
		},
	}

	groupA := utiltestingapi.MakeWorkload("", "ns").
		Label("app", "main").
		PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").Obj())
	existing := groupA.Clone().Name("wl-1").
		Admission(utiltestingapi.MakeAdmission("cq").
			PodSets(
				utiltestingapi.MakePodSetAssignment("a").
					Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n1"}, 1).Obj()).
						Obj()).
					Obj(),
			).Obj()).
		Obj()
	cq := &ClusterQueueSnapshot{
		Workloads: map[workload.Reference]*workload.Info{
			workload.Key(existing): workload.NewInfo(log, existing),
		},
		TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{spreadCountsTestFlavor: tasFlavor},
	}

	got := cq.topologySpreadCountsForFlavor(incoming, spreadCountsTestFlavor, requests[spreadCountsTestFlavor])
	want := PodSetGroupNameToTreeCount{
		spreadKeyForGroupName("group-a"): {
			Total: 1,
			ByDomain: map[utiltas.TopologyDomainID]int32{
				// The leaf, keyed as the tree keys it, plus its parent rack
				// as the denominator for a hostname-level rule.
				"n1":    1,
				"b1,r1": 1,
			},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("topologySpreadCountsForFlavor() mismatch (-want +got):\n%s", diff)
	}
}

// TestTopologySpreadCountsSkipped covers the inputs that make counting bail
// out or skip a PodSet: either spreading does not apply at all, and the result
// is nil, or it applies but nothing an existing Workload holds can be
// attributed to a rule's domain, and the group's counts stay empty.
func TestTopologySpreadCountsSkipped(t *testing.T) {
	levels := []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}
	nodes := []*corev1.Node{
		readyTreeNode.Clone().Name("n1").Label(treeTestBlockLabel, "b1").Label(treeTestRackLabel, "r1").Label(corev1.LabelHostname, "n1").Obj(),
		readyTreeNode.Clone().Name("n3").Label(treeTestBlockLabel, "b2").Label(treeTestRackLabel, "r2").Label(corev1.LabelHostname, "n3").Obj(),
	}
	groupA := utiltestingapi.MakeWorkload("", "ns").
		Label("app", "main").
		PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").Obj())
	// A group whose counts exist but stay at zero, so a skipped PodSet is
	// distinguishable from spreading not applying at all.
	emptyCounts := PodSetGroupNameToTreeCount{
		spreadKeyForGroupName("group-a"): {ByDomain: map[utiltas.TopologyDomainID]int32{}},
	}

	cases := map[string]struct {
		gateOff bool
		// nilWorkload and noSpreadingSpec make spreading inapplicable to the
		// incoming Workload; unknownFlavor and requestWithoutSpec make it
		// inapplicable to the flavor or the PodSets asking for it.
		nilWorkload        bool
		noSpreadingSpec    bool
		unknownFlavor      bool
		requestWithoutSpec bool

		// ruleKeys defaults to the rack level when empty.
		ruleKeys []string
		existing []*kueue.Workload

		want PodSetGroupNameToTreeCount
	}{
		"feature gate disabled": {
			gateOff: true,
			want:    nil,
		},
		"no incoming Workload": {
			nilWorkload: true,
			want:        nil,
		},
		"incoming Workload carries no spreading spec": {
			noSpreadingSpec: true,
			want:            nil,
		},
		"flavor is not a TAS flavor": {
			unknownFlavor: true,
			want:          nil,
		},
		"no PodSet requesting the flavor carries a spreading spec": {
			requestWithoutSpec: true,
			want:               nil,
		},
		"existing Workload is not admitted": {
			existing: []*kueue.Workload{
				groupA.Clone().Name("wl-1").
					Obj(),
			},
			want: emptyCounts,
		},
		"existing Workload is admitted to another flavor": {
			existing: []*kueue.Workload{
				groupA.Clone().Name("wl-1").
					Admission(utiltestingapi.MakeAdmission("cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("a").
								Flavor(corev1.ResourceCPU, "other-flavor").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n1"}, 1).Obj()).
									Obj()).
								Obj(),
						).Obj()).
					Obj(),
			},
			want: emptyCounts,
		},
		"existing Workload holds a domain absent from the flavor topology": {
			existing: []*kueue.Workload{
				groupA.Clone().Name("wl-1").
					Admission(utiltestingapi.MakeAdmission("cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("a").
								Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"deleted-node"}, 1).Obj()).
									Obj()).
								Obj(),
						).Obj()).
					Obj(),
			},
			want: emptyCounts,
		},
		"rule names a level absent from the flavor topology": {
			ruleKeys: []string{"cloud.provider.com/topology-zone"},
			existing: []*kueue.Workload{
				groupA.Clone().Name("wl-1").
					Admission(utiltestingapi.MakeAdmission("cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("a").
								Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n1"}, 1).Obj()).
									Obj()).
								Obj(),
						).Obj()).
					Obj(),
			},
			want: emptyCounts,
		},
		// Placed above the rule's level, the Workload spans every domain there
		// and pins none of them.
		"existing Workload is placed above the rule's level": {
			ruleKeys: []string{treeTestRackLabel},
			existing: []*kueue.Workload{
				groupA.Clone().Name("wl-1").
					Admission(utiltestingapi.MakeAdmission("cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("a").
								Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{treeTestBlockLabel}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1"}, 1).Obj()).
									Obj()).
								Obj(),
						).Obj()).
					Obj(),
			},
			want: emptyCounts,
		},
		// A PodSet of a different group is not counted towards this one.
		"existing Workload belongs to another PodSet group": {
			existing: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-1", "ns").
					Label("app", "main").
					PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-b").Obj()).
					Admission(utiltestingapi.MakeAdmission("cq").
						PodSets(
							utiltestingapi.MakePodSetAssignment("a").
								Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n1"}, 1).Obj()).
									Obj()).
								Obj(),
						).Obj()).
					Obj(),
			},
			want: emptyCounts,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, !tc.gateOff)

			log := testr.New(t)
			tasFlavor := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "topology"},
				newTopologyTree(levels, nodes, 0))

			podSetName := kueue.PodSetReference("worker")
			groupName := "group-a"
			incomingObj := utiltestingapi.MakeWorkload("incoming", "ns").
				PodSets(*utiltestingapi.MakePodSet(podSetName, 1).PodSetGroup(groupName).Obj()).
				Obj()
			incoming := workload.NewInfo(log, incomingObj)
			if !tc.noSpreadingSpec {
				ruleKeys := tc.ruleKeys
				if len(ruleKeys) == 0 {
					ruleKeys = []string{treeTestRackLabel}
				}
				incoming.TopologySpreading = map[utiltas.PodSetGroupKey]*utiltas.SpreadingSpec{
					spreadKeyForGroupName(groupName): appMainSpreading(t, ruleKeys...),
				}
			}
			if tc.nilWorkload {
				incoming = nil
			}

			// A PodSet declaring no group falls back to its own name, a key the
			// incoming Workload's spreading map has no entry for.
			requestedPodSet := &incomingObj.Spec.PodSets[0]
			requests := FlavorTASRequests{{PodSet: requestedPodSet, PodSetGroupName: new(groupName)}}
			if tc.requestWithoutSpec {
				ungrouped := *utiltestingapi.MakePodSet("ungrouped", 1).Obj()
				requests = FlavorTASRequests{{PodSet: &ungrouped}}
			}

			cq := &ClusterQueueSnapshot{
				Workloads:  make(map[workload.Reference]*workload.Info, len(tc.existing)),
				TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{spreadCountsTestFlavor: tasFlavor},
			}
			for _, wl := range tc.existing {
				cq.Workloads[workload.Key(wl)] = workload.NewInfo(log, wl)
			}

			flavor := spreadCountsTestFlavor
			if tc.unknownFlavor {
				flavor = "not-a-tas-flavor"
			}

			got := cq.topologySpreadCountsForFlavor(incoming, flavor, requests)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("topologySpreadCountsForFlavor() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRecordAdmittedThisCycle(t *testing.T) {
	levels := []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}
	nodes := []*corev1.Node{
		makeTreeTestNode("n1", "b1", "r1"),
		makeTreeTestNode("n2", "b2", "r2"),
	}

	t.Run("fresh admission is counted without mutating Workloads", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, true)
		log := testr.New(t)
		tasFlavor := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "topology"}, newTopologyTree(levels, nodes, 0))
		cq := &ClusterQueueSnapshot{
			Workloads:  make(map[workload.Reference]*workload.Info),
			TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{spreadCountsTestFlavor: tasFlavor},
		}

		admitted := makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{
			{name: "a", group: "group-a", node: "n1"},
		})
		cq.RecordAdmittedThisCycle(admitted, nil)

		if got := cq.SpreadingCycleGeneration(); got != 1 {
			t.Errorf("SpreadingCycleGeneration() = %d, want 1", got)
		}
		if len(cq.Workloads) != 0 {
			t.Errorf("len(cq.Workloads) = %d, want 0", len(cq.Workloads))
		}

		incomingObj := utiltestingapi.MakeWorkload("incoming", "ns").
			PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").Obj()).
			Obj()
		incoming := workload.NewInfo(log, incomingObj)
		incoming.TopologySpreading = map[utiltas.PodSetGroupKey]*utiltas.SpreadingSpec{
			spreadKeyForGroupName("group-a"): appMainSpreading(t, treeTestBlockLabel, treeTestRackLabel),
		}
		requests := FlavorTASRequests{{PodSet: &incomingObj.Spec.PodSets[0], PodSetGroupName: new("group-a")}}

		got := cq.topologySpreadCountsForFlavor(incoming, spreadCountsTestFlavor, requests)
		want := PodSetGroupNameToTreeCount{
			spreadKeyForGroupName("group-a"): {
				Total: 1,
				ByDomain: map[utiltas.TopologyDomainID]int32{
					"b1":    1,
					"b1,r1": 1,
				},
			},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("topologySpreadCountsForFlavor() mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("readmission replaces snapshot entry and stops counting once removed", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, true)
		log := testr.New(t)
		tasFlavor := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "topology"}, newTopologyTree(levels, nodes, 0))

		original := makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{
			{name: "a", group: "group-a", node: "n1"},
		})
		readmitted := makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{
			{name: "a", group: "group-a", node: "n2"},
		})
		cq := &ClusterQueueSnapshot{
			Workloads: map[workload.Reference]*workload.Info{
				workload.Key(original): workload.NewInfo(log, original),
			},
			TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{spreadCountsTestFlavor: tasFlavor},
		}
		cq.RecordAdmittedThisCycle(readmitted, nil)

		incomingObj := utiltestingapi.MakeWorkload("incoming", "ns").
			PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").Obj()).
			Obj()
		incoming := workload.NewInfo(log, incomingObj)
		incoming.TopologySpreading = map[utiltas.PodSetGroupKey]*utiltas.SpreadingSpec{
			spreadKeyForGroupName("group-a"): appMainSpreading(t, treeTestBlockLabel),
		}
		requests := FlavorTASRequests{{PodSet: &incomingObj.Spec.PodSets[0], PodSetGroupName: new("group-a")}}

		got := cq.topologySpreadCountsForFlavor(incoming, spreadCountsTestFlavor, requests)
		want := PodSetGroupNameToTreeCount{
			spreadKeyForGroupName("group-a"): {
				Total:    1,
				ByDomain: map[utiltas.TopologyDomainID]int32{"b2": 1},
			},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("topologySpreadCountsForFlavor() after readmission mismatch (-want +got):\n%s", diff)
		}

		// Simulating preemption removes the workload from Workloads; its
		// readmission record must stop counting once it leaves Workloads.
		delete(cq.Workloads, workload.Key(original))
		gotAfterRemoval := cq.topologySpreadCountsForFlavor(incoming, spreadCountsTestFlavor, requests)
		wantAfterRemoval := PodSetGroupNameToTreeCount{
			spreadKeyForGroupName("group-a"): {
				Total:    0,
				ByDomain: map[utiltas.TopologyDomainID]int32{},
			},
		}
		if diff := cmp.Diff(wantAfterRemoval, gotAfterRemoval); diff != "" {
			t.Errorf("topologySpreadCountsForFlavor() after removal mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("replaced workload slice is counted once through replacement", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, true)
		log := testr.New(t)
		tasFlavor := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "topology"}, newTopologyTree(levels, nodes, 0))

		oldSlice := makeSpreadCountsWorkload("old", "ns", "main", []spreadCountsPodSetPlacement{
			{name: "a", group: "group-a", node: "n1"},
		})
		oldInfo := workload.NewInfo(log, oldSlice)
		growSlice := makeSpreadCountsWorkload("grow", "ns", "main", []spreadCountsPodSetPlacement{
			{name: "a", group: "group-a", node: "n1"},
		})
		cq := &ClusterQueueSnapshot{
			Workloads: map[workload.Reference]*workload.Info{
				workload.Key(oldSlice): oldInfo,
			},
			TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{spreadCountsTestFlavor: tasFlavor},
		}
		cq.RecordAdmittedThisCycle(growSlice, oldInfo)

		incomingObj := utiltestingapi.MakeWorkload("incoming", "ns").
			PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").Obj()).
			Obj()
		incoming := workload.NewInfo(log, incomingObj)
		incoming.TopologySpreading = map[utiltas.PodSetGroupKey]*utiltas.SpreadingSpec{
			spreadKeyForGroupName("group-a"): appMainSpreading(t, treeTestBlockLabel),
		}
		requests := FlavorTASRequests{{PodSet: &incomingObj.Spec.PodSets[0], PodSetGroupName: new("group-a")}}

		got := cq.topologySpreadCountsForFlavor(incoming, spreadCountsTestFlavor, requests)
		want := PodSetGroupNameToTreeCount{
			spreadKeyForGroupName("group-a"): {
				Total:    1,
				ByDomain: map[utiltas.TopologyDomainID]int32{"b1": 1},
			},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("topologySpreadCountsForFlavor() mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("feature gate disabled is a no-op", func(t *testing.T) {
		features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, false)
		cq := &ClusterQueueSnapshot{
			Workloads: make(map[workload.Reference]*workload.Info),
		}
		admitted := makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{
			{name: "a", group: "group-a", node: "n1"},
		})
		cq.RecordAdmittedThisCycle(admitted, nil)

		if got := cq.SpreadingCycleGeneration(); got != 0 {
			t.Errorf("SpreadingCycleGeneration() = %d, want 0", got)
		}
		if len(cq.admittedThisCycle) != 0 || len(cq.readmittedThisCycle) != 0 {
			t.Errorf("expected no same-cycle records while gate is disabled")
		}
	})
}

func TestCheckTopologySpreading(t *testing.T) {
	half := resource.MustParse("0.5")

	fullLevels := []string{treeTestBlockLabel, treeTestRackLabel, corev1.LabelHostname}
	hostnameLessLevels := []string{treeTestBlockLabel, treeTestRackLabel}

	cases := map[string]struct {
		gateOff           bool
		levels            []string
		existing          []*kueue.Workload
		admittedThisCycle []*kueue.Workload
		candidate         *kueue.Workload
		rules             []utiltas.SpreadingRule
		placementLevels   []string
		placementValues   []string
		want              TopologySpreadingCheckResult
	}{
		"feature gate disabled": {
			gateOff: true,
			levels:  fullLevels,
			admittedThisCycle: []*kueue.Workload{
				makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{{name: "a", group: "group-a", node: "n1"}}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModeRequired},
			},
			placementLevels: []string{corev1.LabelHostname},
			placementValues: []string{"n1"},
			want:            TopologySpreadingCheckOk,
		},
		"Required rule satisfied when domain is free": {
			levels: fullLevels,
			admittedThisCycle: []*kueue.Workload{
				makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{{name: "a", group: "group-a", node: "n1"}}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModeRequired},
			},
			placementLevels: []string{corev1.LabelHostname},
			placementValues: []string{"n2"},
			want:            TopologySpreadingCheckOk,
		},
		"Required rule violated after same-cycle admission": {
			levels: fullLevels,
			admittedThisCycle: []*kueue.Workload{
				makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{{name: "a", group: "group-a", node: "n1"}}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModeRequired},
			},
			placementLevels: []string{corev1.LabelHostname},
			placementValues: []string{"n1"},
			want:            TopologySpreadingCheckRequiredViolated,
		},
		"Required rule violated after same-cycle second-pass readmission": {
			levels: fullLevels,
			existing: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl-1", "ns").Label("app", "main").
					PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).
					Admission(utiltestingapi.MakeAdmission("cq").PodSets(
						utiltestingapi.MakePodSetAssignment("a").Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
					).Obj()).Obj(),
			},
			admittedThisCycle: []*kueue.Workload{
				makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{{name: "a", group: "group-a", node: "n1"}}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").PodSets(
					utiltestingapi.MakePodSetAssignment("a").Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				).Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModeRequired},
			},
			placementLevels: []string{corev1.LabelHostname},
			placementValues: []string{"n1"},
			want:            TopologySpreadingCheckRequiredViolated,
		},
		"Preferred rule exceeded after same-cycle admission": {
			levels: fullLevels,
			admittedThisCycle: []*kueue.Workload{
				makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{{name: "a", group: "group-a", node: "n1"}}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModePreferred},
			},
			placementLevels: []string{corev1.LabelHostname},
			placementValues: []string{"n1"},
			want:            TopologySpreadingCheckPreferredExceeded,
		},
		"Required rule takes precedence over Preferred rule": {
			levels: fullLevels,
			admittedThisCycle: []*kueue.Workload{
				makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{{name: "a", group: "group-a", node: "n1"}}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestRackLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModePreferred},
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModeRequired},
			},
			placementLevels: []string{corev1.LabelHostname},
			placementValues: []string{"n1"},
			want:            TopologySpreadingCheckRequiredViolated,
		},
		"hostname-less topology catches Required violation": {
			levels: hostnameLessLevels,
			admittedThisCycle: []*kueue.Workload{
				makeSpreadCountsWorkloadAtLevels("wl-1", "ns", "main", hostnameLessLevels, []spreadCountsPodSetPlacement{
					{name: "a", group: "group-a", values: []string{"b1", "r1"}},
				}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModeRequired},
			},
			placementLevels: hostnameLessLevels,
			placementValues: []string{"b1", "r1"},
			want:            TopologySpreadingCheckRequiredViolated,
		},
		"node replacement workload skips spreading check": {
			levels: fullLevels,
			admittedThisCycle: []*kueue.Workload{
				makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{{name: "a", group: "group-a", node: "n2"}}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				UnhealthyNodes("n1").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").PodSets(
					utiltestingapi.MakePodSetAssignment("a").Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n1"}, 1).Obj()).Obj()).Obj(),
				).Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModeRequired},
			},
			placementLevels: []string{corev1.LabelHostname},
			placementValues: []string{"n2"},
			want:            TopologySpreadingCheckOk,
		},
		"PodSet with existing topology assignment is skipped": {
			levels: fullLevels,
			admittedThisCycle: []*kueue.Workload{
				makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{{name: "a", group: "group-a", node: "n1"}}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").PodSets(
					utiltestingapi.MakePodSetAssignment("a").Flavor(corev1.ResourceCPU, spreadCountsTestFlavor).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"n1"}, 1).Obj()).Obj()).Obj(),
				).Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModeRequired},
			},
			placementLevels: []string{corev1.LabelHostname},
			placementValues: []string{"n1"},
			want:            TopologySpreadingCheckOk,
		},
		"workload excludes itself from counts": {
			levels: fullLevels,
			existing: []*kueue.Workload{
				makeSpreadCountsWorkload("wl-2", "ns", "main", []spreadCountsPodSetPlacement{{name: "a", group: "group-a", node: "n1"}}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").RequiredTopologyRequest(treeTestRackLabel).Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModeRequired},
			},
			placementLevels: []string{corev1.LabelHostname},
			placementValues: []string{"n1"},
			want:            TopologySpreadingCheckOk,
		},
		"PodSet without Required topology request is skipped": {
			levels: fullLevels,
			admittedThisCycle: []*kueue.Workload{
				makeSpreadCountsWorkload("wl-1", "ns", "main", []spreadCountsPodSetPlacement{{name: "a", group: "group-a", node: "n1"}}),
			},
			candidate: utiltestingapi.MakeWorkload("wl-2", "ns").Label("app", "main").
				PodSets(*utiltestingapi.MakePodSet("a", 1).PodSetGroup("group-a").UnconstrainedTopologyRequest().Obj()).Obj(),
			rules: []utiltas.SpreadingRule{
				{TopologyKey: treeTestBlockLabel, MaxShareAllowingPlacement: half, EnforcementMode: utiltas.TopologySpreadingEnforcementModeRequired},
			},
			placementLevels: []string{corev1.LabelHostname},
			placementValues: []string{"n1"},
			want:            TopologySpreadingCheckOk,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, !tc.gateOff)
			log := testr.New(t)
			tasFlavor := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "topology"}, newTopologyTree(tc.levels, []*corev1.Node{
				makeTreeTestNode("n1", "b1", "r1"),
				makeTreeTestNode("n2", "b2", "r2"),
			}, 0))
			cq := &ClusterQueueSnapshot{
				Workloads:  make(map[workload.Reference]*workload.Info, len(tc.existing)),
				TASFlavors: map[kueue.ResourceFlavorReference]*TASFlavorSnapshot{spreadCountsTestFlavor: tasFlavor},
			}
			for _, wl := range tc.existing {
				cq.Workloads[workload.Key(wl)] = workload.NewInfo(log, wl)
			}
			for _, wl := range tc.admittedThisCycle {
				cq.RecordAdmittedThisCycle(wl, nil)
			}

			spec, err := utiltas.NewSpreadingSpec(
				[]metav1.LabelSelectorRequirement{
					{Key: "app", Operator: metav1.LabelSelectorOpIn, Values: []string{"main"}},
				},
				tc.rules,
				"",
			)
			if err != nil {
				t.Fatalf("NewSpreadingSpec() unexpected error: %v", err)
			}
			candidate := workload.NewInfo(log, tc.candidate)
			candidate.TopologySpreading = map[utiltas.PodSetGroupKey]*utiltas.SpreadingSpec{
				spreadKeyForGroupName("group-a"): spec,
			}
			placements := []PodSetTopologyPlacement{
				{
					PodSetName: "a",
					Flavor:     spreadCountsTestFlavor,
					TopologyAssignment: &utiltas.TopologyAssignment{
						Levels: tc.placementLevels,
						Domains: []utiltas.TopologyDomainAssignment{
							{Values: tc.placementValues, Count: 1},
						},
					},
				},
			}

			if got := cq.CheckTopologySpreading(candidate, placements); got != tc.want {
				t.Errorf("CheckTopologySpreading() = %v, want %v", got, tc.want)
			}
		})
	}
}
