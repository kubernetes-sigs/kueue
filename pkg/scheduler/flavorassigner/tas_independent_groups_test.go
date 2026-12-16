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

package flavorassigner

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestIndependentPodSetGroupFlavors(t *testing.T) {
	const zone, rack = "example.org/zone", "example.org/rack"
	first := utiltestingapi.MakePodSet("cpu-member", 2).Request(corev1.ResourceCPU, "1").
		RequiredTopologyRequest(rack).PodSetGroup("group").GroupRequiredTopologyRequest(zone)
	second := utiltestingapi.MakePodSet("gpu-member", 3).Request("example.org/gpu", "1").
		RequiredTopologyRequest(rack).PodSetGroup("group").GroupRequiredTopologyRequest(zone)
	split := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("cpu").Resource(corev1.ResourceCPU, "10").Obj()).
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("gpu").Resource("example.org/gpu", "10").Obj()).Obj()
	cases := map[string]struct {
		podSets []*kueue.PodSet
		cq      *kueue.ClusterQueue
		want    FlavorAssignmentMode
	}{
		"disjoint resources cannot split a group across flavors": {
			podSets: []*kueue.PodSet{first.Clone().Obj(), second.Clone().Obj()},
			cq:      split,
			want:    NoFit,
		},
		"a multi-member flavor bucket cannot hide a split group": {
			podSets: []*kueue.PodSet{first.Clone().Obj(), first.Clone().Name("another-cpu-member").Obj(), second.Clone().Obj()},
			cq:      split,
			want:    NoFit,
		},
		"disjoint resources can share one flavor": {
			podSets: []*kueue.PodSet{first.Clone().Obj(), second.Clone().Obj()},
			cq: utiltestingapi.MakeClusterQueue("cq").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("cpu").Resource(corev1.ResourceCPU, "10").Resource("example.org/gpu", "10").Obj()).Obj(),
			want: Fit,
		},
		"genuine singleton is accepted": {
			podSets: []*kueue.PodSet{first.Clone().Obj()},
			cq:      split,
			want:    Fit,
		},
		"separate groups may use different flavors": {
			podSets: []*kueue.PodSet{first.Clone().Obj(), second.Clone().PodSetGroup("other").Obj()},
			cq:      split,
			want:    Fit,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
			features.SetFeatureGateDuringTest(t, features.TASNodeFeasibilityForAllLevels, true)
			features.SetFeatureGateDuringTest(t, features.TASIndependentPodSetGroups, true)
			ctx, log := utiltesting.ContextWithLog(t)
			cache := schdcache.New(utiltesting.NewFakeClient())
			topology := utiltestingapi.MakeTopology("topology").Levels(zone, rack).Obj()
			cpu := utiltestingapi.MakeResourceFlavor("cpu").NodeLabel("example.org/pool", "cpu").TopologyName(topology.Name).Obj()
			gpu := utiltestingapi.MakeResourceFlavor("gpu").NodeLabel("example.org/pool", "gpu").TopologyName(topology.Name).Obj()
			cache.AddOrUpdateResourceFlavor(log, cpu)
			cache.AddOrUpdateResourceFlavor(log, gpu)
			cache.AddOrUpdateTopology(log, topology)
			baseNode := testingnode.MakeNode("").Ready().StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("10"), "example.org/gpu": resource.MustParse("10"), corev1.ResourcePods: resource.MustParse("20"),
			})
			cache.TASCache().SyncNode(baseNode.Clone().Name("cpu-node").Label("example.org/pool", "cpu").
				Label(zone, "z1").Label(rack, "r1").Label(corev1.LabelHostname, "cpu-node").Obj())
			cache.TASCache().SyncNode(baseNode.Clone().Name("gpu-node").Label("example.org/pool", "gpu").
				Label(zone, "z2").Label(rack, "r2").Label(corev1.LabelHostname, "gpu-node").Obj())
			if err := cache.AddClusterQueue(ctx, tc.cq); err != nil {
				t.Fatal(err)
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			wl := utiltestingapi.MakeWorkload("incoming", "default").Obj()
			wl.Spec.PodSets = nil
			for _, ps := range tc.podSets {
				wl.Spec.PodSets = append(wl.Spec.PodSets, *ps)
			}
			info := workload.NewInfo(log, wl)
			assigner := New(info, snapshot.ClusterQueue("cq"),
				map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{"cpu": cpu, "gpu": gpu},
				false, &testOracle{}, nil, configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0)
			assignment := assigner.AssignFlavors(ctx, log, nil)
			if diff := cmp.Diff(tc.want, assignment.RepresentativeMode()); diff != "" {
				t.Errorf("flavor fit (-want,+got): %s; %s", diff, assignment.Message())
			}
			assigner.AssignTopology(ctx, log, &assignment, schdcache.WithNodeFeasibilityEvaluator(snapshot.NativeNodeEvaluator))
			if diff := cmp.Diff(tc.want, assignment.RepresentativeMode()); diff != "" {
				t.Errorf("topology fit (-want,+got): %s; %s", diff, assignment.Message())
			}
			if tc.want == NoFit {
				for _, ps := range assignment.PodSets {
					if ps.TopologyAssignment != nil {
						t.Errorf("rejected group member %q has an assignment: %+v", ps.Name, ps.TopologyAssignment)
					}
				}
			}
		})
	}
}
