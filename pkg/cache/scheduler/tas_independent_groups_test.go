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
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestIndependentPodSetGroups(t *testing.T) {
	const zone, rack = "example.org/zone", "example.org/rack"
	baseNode := node.MakeNode("").Label(zone, "z1").Ready().
		StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20"), corev1.ResourcePods: resource.MustParse("30")})
	first := utiltestingapi.MakePodSet("first", 16).Request(corev1.ResourceCPU, "1").
		RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone)
	second := utiltestingapi.MakePodSet("second", 4).Request(corev1.ResourceCPU, "1").
		RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone)
	cases := map[string]struct {
		nodes         []*corev1.Node
		first, second *kueue.PodSet
		members       []*kueue.PodSet
		third         *kueue.PodSet
		gateOff       bool
		cancel        bool
		wantReason    string
		wantPlacement map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32
		existing      *kueue.Workload
		initialCPU    int64
	}{
		"best fit preserves the larger rack even when its name sorts first": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
			},
			first: first.Clone().Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r2": 16},
			},
		},
		"ancestor ordering precedes best fit across ancestors": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				baseNode.Clone().Name("n2").Label(zone, "z2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
			},
			first: first.Clone().Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r1": 16},
			},
		},
		"fewest feasible domains precedes member name and count": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20"), corev1.ResourcePods: resource.MustParse("30"),
						"example.org/gpu": resource.MustParse("4")}).Obj(),
			},
			first:  first.Clone().Count(8).Obj(),
			second: second.Clone().Name("gpu-member").Request("example.org/gpu", "1").Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r2": 8}, "gpu-member": {"z1,r2": 4},
			},
		},
		"estimated node demand precedes member name": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r1").Label(corev1.LabelHostname, "n2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
				baseNode.Clone().Name("n3").Label(rack, "r2").Label(corev1.LabelHostname, "n3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
				baseNode.Clone().Name("n4").Label(rack, "r2").Label(corev1.LabelHostname, "n4").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
			},
			first: second.Clone().Name("a-small").Obj(), second: first.Clone().Name("z-large").Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"z-large": {"z1,r1": 16}, "a-small": {"z1,r2": 4},
			},
		},
		"member name breaks ties independently of spec order": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
			},
			first: first.Clone().Name("z-last").Count(8).Obj(), second: second.Clone().Name("a-first").Count(8).Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"z-last": {"z1,r2": 8}, "a-first": {"z1,r1": 8},
			},
		},
		"pod slots determine eligible capacity before best fit": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20"), corev1.ResourcePods: resource.MustParse("15")}).Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20"), corev1.ResourcePods: resource.MustParse("16")}).Obj(),
			},
			first: first.Clone().Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r2": 16},
			},
		},
		"a single member fits its required domain": {
			nodes: []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first: first.Clone().Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r1": 16},
			},
		},
		"selects the rack-constrained member before flexible members": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
			},
			first: first.Clone().Count(4).Obj(), second: second.Clone().Obj(),
			members: []*kueue.PodSet{utiltestingapi.MakePodSet("third", 8).Request(corev1.ResourceCPU, "1").
				RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone).
				NodeSelector(map[string]string{rack: "r1"}).Obj()},
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r2": 4}, "second": {"z1,r2": 4}, "third": {"z1,r1": 8},
			},
		},
		"five members share capacity without double booking": {
			nodes:  []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first:  first.Clone().Obj(),
			second: second.Clone().Count(1).Obj(),
			members: []*kueue.PodSet{
				second.Clone().Name("third").Count(1).Obj(),
				second.Clone().Name("fourth").Count(1).Obj(),
				second.Clone().Name("fifth").Count(1).Obj(),
			},
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r1": 16}, "second": {"z1,r1": 1},
				"third": {"z1,r1": 1}, "fourth": {"z1,r1": 1}, "fifth": {"z1,r1": 1},
			},
		},
		"six members are rejected": {
			nodes:  []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first:  first.Clone().Count(1).Obj(),
			second: second.Clone().Count(1).Obj(),
			members: []*kueue.PodSet{
				second.Clone().Name("third").Count(1).Obj(),
				second.Clone().Name("fourth").Count(1).Obj(),
				second.Clone().Name("fifth").Count(1).Obj(),
				second.Clone().Name("sixth").Count(1).Obj(),
			},
			wantReason: "independent PodSet groups require between 1 and 5 members in the same flavor",
		},
		"fifth member failure rolls back every earlier member": {
			nodes:  []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first:  first.Clone().Obj(),
			second: second.Clone().Count(1).Obj(),
			members: []*kueue.PodSet{
				second.Clone().Name("third").Count(1).Obj(),
				second.Clone().Name("fourth").Count(1).Obj(),
				second.Clone().Name("fifth").Count(2).Obj(),
			},
			initialCPU: 1000,
			wantReason: `independent PodSet group does not fit within one "example.org/zone" domain`,
		},
		"third member cannot use capacity in a different zone": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				baseNode.Clone().Name("n2").Label(zone, "z2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").Obj(),
			},
			first:  first.Clone().NodeSelector(map[string]string{rack: "r1"}).Obj(),
			second: second.Clone().Count(3).NodeSelector(map[string]string{rack: "r1"}).Obj(),
			members: []*kueue.PodSet{second.Clone().Name("third").Count(1).
				NodeSelector(map[string]string{rack: "r2"}).Obj()},
			initialCPU: 1000,
			wantReason: `independent PodSet group does not fit within one "example.org/zone" domain`,
		},
		"sixteen and four fit separate racks in the same zone": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").Obj(),
			},
			first:  first.Clone().NodeSelector(map[string]string{rack: "r1"}).Obj(),
			second: second.Clone().NodeSelector(map[string]string{rack: "r2"}).Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r1": 16}, "second": {"z1,r2": 4},
			},
		},
		"members can share a sufficiently large rack": {
			nodes: []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first: first.Clone().Obj(), second: second.Clone().Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r1": 16}, "second": {"z1,r1": 4},
			},
		},
		"one member spans nodes but remains within its rack": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r1").Label(corev1.LabelHostname, "n2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
				baseNode.Clone().Name("n3").Label(rack, "r2").Label(corev1.LabelHostname, "n3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
			},
			first: first.Clone().Obj(), second: second.Clone().Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r1": 16}, "second": {"z1,r2": 4},
			},
		},
		"aggregate rack capacity cannot hide node fragmentation": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("11"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r1").Label(corev1.LabelHostname, "n2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("11"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
				baseNode.Clone().Name("n3").Label(rack, "r1").Label(corev1.LabelHostname, "n3").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("11"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
			},
			first: first.Clone().Request(corev1.ResourceCPU, "2").Obj(), second: second.Clone().Obj(),
			wantReason: `independent PodSet group does not fit within one "example.org/zone" domain`,
		},
		"ungrouped members can occupy different zones": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				baseNode.Clone().Name("n2").Label(zone, "z2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").Obj(),
			},
			first: utiltestingapi.MakePodSet("first", 16).Request(corev1.ResourceCPU, "1").
				RequiredTopologyRequest(rack).NodeSelector(map[string]string{rack: "r1"}).Obj(),
			second: utiltestingapi.MakePodSet("second", 4).Request(corev1.ResourceCPU, "1").
				RequiredTopologyRequest(rack).NodeSelector(map[string]string{rack: "r2"}).Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r1": 16}, "second": {"z2,r2": 4},
			},
		},
		"fragmented ten plus ten cannot fit sixteen": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10"), corev1.ResourcePods: resource.MustParse("30")}).Obj(),
			},
			first: first.Clone().Obj(), second: second.Clone().Obj(),
			wantReason: `independent PodSet group does not fit within one "example.org/zone" domain`,
		},
		"members feasible only in different zones are rejected": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				baseNode.Clone().Name("n2").Label(zone, "z2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").Obj(),
			},
			first:      first.Clone().NodeSelector(map[string]string{rack: "r1"}).Obj(),
			second:     second.Clone().NodeSelector(map[string]string{rack: "r2"}).Obj(),
			wantReason: `independent PodSet group does not fit within one "example.org/zone" domain`,
		},
		"empty root domain cannot let the first member escape": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				baseNode.Clone().Name("n2").Label(zone, "").Label(rack, "r2").Label(corev1.LabelHostname, "n2").Obj(),
			},
			first:      first.Clone().RequiredTopologyRequest(zone).NodeSelector(map[string]string{rack: "r1"}).Obj(),
			second:     second.Clone().NodeSelector(map[string]string{rack: "r2"}).Obj(),
			wantReason: `independent PodSet group does not fit within one "example.org/zone" domain`,
		},
		"empty root domain cannot let the second member escape": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				baseNode.Clone().Name("n2").Label(zone, "").Label(rack, "r2").Label(corev1.LabelHostname, "n2").Obj(),
			},
			first:      first.Clone().NodeSelector(map[string]string{rack: "r2"}).Obj(),
			second:     second.Clone().RequiredTopologyRequest(zone).NodeSelector(map[string]string{rack: "r1"}).Obj(),
			wantReason: `independent PodSet group does not fit within one "example.org/zone" domain`,
		},
		"members can share a zone with an empty label value": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(zone, "").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj(),
				baseNode.Clone().Name("n2").Label(zone, "").Label(rack, "r2").Label(corev1.LabelHostname, "n2").Obj(),
			},
			first:  first.Clone().RequiredTopologyRequest(zone).NodeSelector(map[string]string{rack: "r1"}).Obj(),
			second: second.Clone().NodeSelector(map[string]string{rack: "r2"}).Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {",r1": 16}, "second": {",r2": 4},
			},
		},
		"selects the GPU-constrained member before the CPU-only member": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Label("example.org/accelerator", "special").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20"), corev1.ResourcePods: resource.MustParse("30"),
						"example.org/gpu": resource.MustParse("8")}).Obj(),
				baseNode.Clone().Name("n2").Label(rack, "r2").Label(corev1.LabelHostname, "n2").Obj(),
			},
			first: first.Clone().Obj(),
			second: utiltestingapi.MakePodSet("second", 8).RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone).
				Request(corev1.ResourceCPU, "1").Request("example.org/gpu", "1").
				NodeSelector(map[string]string{"example.org/accelerator": "special"}).Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r2": 16}, "second": {"z1,r1": 8},
			},
		},
		"taints exclude a member's only rack": {
			nodes: []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").
				Taints(corev1.Taint{Key: "example.org/reserved", Effect: corev1.TaintEffectNoSchedule}).Obj()},
			first: first.Clone().Obj(), second: second.Clone().Obj(),
			wantReason: `independent PodSet group does not fit within one "example.org/zone" domain`,
		},
		"group topology must be at or above the member topology": {
			nodes:      []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first:      first.Clone().RequiredTopologyRequest(zone).GroupRequiredTopologyRequest(rack).Obj(),
			second:     second.Clone().RequiredTopologyRequest(zone).GroupRequiredTopologyRequest(rack).Obj(),
			wantReason: `group topology "example.org/rack" must exist at or above member topology "example.org/zone"`,
		},
		"missing group topology is rejected": {
			nodes:      []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first:      first.Clone().GroupRequiredTopologyRequest("example.org/absent").Obj(),
			second:     second.Clone().GroupRequiredTopologyRequest("example.org/absent").Obj(),
			wantReason: "no group topology level: example.org/absent",
		},
		"failed group does not consume preexisting shared usage": {
			nodes: []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first: first.Clone().Obj(), second: second.Clone().Obj(), initialCPU: 1000,
			wantReason: `independent PodSet group does not fit within one "example.org/zone" domain`,
		},
		"committed group capacity is unavailable to the next PodSet": {
			nodes: []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first: first.Clone().Obj(), second: second.Clone().Obj(),
			third:      utiltestingapi.MakePodSet("third", 1).RequiredTopologyRequest(rack).Request(corev1.ResourceCPU, "1").Obj(),
			wantReason: "topology",
		},
		"gate off does not fall back to singleton leader placement": {
			nodes: []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first: first.Clone().Obj(), second: second.Clone().Obj(), gateOff: true,
			wantReason: "independent PodSet groups require TASIndependentPodSetGroups",
		},
		"cancellation fails closed": {
			nodes: []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first: first.Clone().Obj(), second: second.Clone().Obj(), cancel: true,
			wantReason: "independent PodSet group search canceled: context canceled",
		},
		"admission without assignment permits delayed initial placement": {
			nodes: []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first: first.Clone().Obj(), second: second.Clone().Obj(),
			existing: utiltestingapi.MakeWorkload("wl", "default").Admission(utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment("first").Count(16).Obj(), utiltestingapi.MakePodSetAssignment("second").Count(4).Obj()).Obj()).Obj(),
			wantPlacement: map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32{
				"first": {"z1,r1": 16}, "second": {"z1,r1": 4},
			},
		},
		"active assignment is not relocated by repair": {
			nodes: []*corev1.Node{baseNode.Clone().Name("n1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").Obj()},
			first: first.Clone().Obj(), second: second.Clone().Obj(),
			existing: utiltestingapi.MakeWorkload("wl", "default").Admission(utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment("first").Count(16).TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{rack}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"r1"}, 16).Obj()).Obj()).Obj()).Obj()).Obj(),
			wantReason: "independent PodSet group reassignment requires draining and readmitting the Workload",
		},
	}
	for name, tc := range cases {
		for _, virtual := range []bool{false, true} {
			for _, vectorized := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/virtual=%t/vectorized=%t", name, virtual, vectorized), func(t *testing.T) {
					features.SetFeatureGateDuringTest(t, features.TASIndependentPodSetGroups, !tc.gateOff)
					features.SetFeatureGateDuringTest(t, features.TASNodeFeasibilityForAllLevels, true)
					features.SetFeatureGateDuringTest(t, features.VectorizedResourceRequests, vectorized)
					ctx, log := utiltesting.ContextWithLog(t)
					if tc.cancel {
						var cancel context.CancelFunc
						ctx, cancel = context.WithCancel(ctx)
						cancel()
					}
					levels := []string{zone, rack, corev1.LabelHostname}
					if virtual {
						levels = levels[:2]
					}
					snapshot := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "default"}, newTopologyTree(levels, tc.nodes, 0))
					requests := FlavorTASRequests{}
					for _, ps := range append([]*kueue.PodSet{tc.first, tc.second, tc.third}, tc.members...) {
						if ps != nil {
							requests = append(requests, TASPodSetRequests{
								PodSet: ps, Count: ps.Count, SinglePodRequests: resources.NewRequestsFromPodSpec(&ps.Template.Spec),
							})
						}
					}

					shared := make(map[utiltas.TopologyDomainID]resources.Requests)
					if tc.initialCPU != 0 {
						id := utiltas.TopologyDomainID("n1")
						if virtual {
							id = "z1,r1"
						}
						shared[id] = resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: tc.initialCPU})
					}
					before := cloneGroupUsage(newAssumedUsage(shared))
					originalPodSets := make([]kueue.PodSet, len(requests))
					for i, request := range requests {
						originalPodSets[i] = *request.PodSet.DeepCopy()
					}
					opts := []FindTopologyAssignmentsOption{
						WithNodeFeasibilityEvaluator(newNativeNodeEvaluator(nodeReadinessSnapshot(tc.nodes))),
						WithAggregatedDomainUsages(shared),
					}
					if tc.existing != nil {
						opts = append(opts, WithWorkloadInfo(workload.NewInfo(log, tc.existing)))
					}
					// Repeat on the same snapshot to exercise ordering and cached feasibility.
					for iteration := range 2 {
						clear(shared)
						for id, requests := range before.perDomain {
							shared[id] = requests.Clone()
						}
						fitRequests := slices.Clone(requests)
						if iteration == 1 && tc.third == nil {
							slices.Reverse(fitRequests)
						}
						result := snapshot.FindTopologyAssignmentsForFlavor(ctx, fitRequests, opts...)
						for i, request := range requests {
							if diff := cmp.Diff(originalPodSets[i], *request.PodSet); diff != "" {
								t.Errorf("placement mutated PodSet (-want,+got): %s", diff)
							}
						}
						if tc.third != nil {
							for _, name := range []kueue.PodSetReference{tc.first.Name, tc.second.Name} {
								if assignment := result[name]; assignment.TopologyAssignment == nil || assignment.FailureReason != "" {
									t.Fatalf("group member %q did not fit: %v", name, assignment)
								}
							}
							if assignment := result[tc.third.Name]; assignment.TopologyAssignment != nil || assignment.FailureReason == "" {
								t.Fatalf("third PodSet should fail after the group consumes capacity: %v", assignment)
							}
							continue
						}
						if tc.wantReason != "" {
							failure := result.Failure()
							if failure == nil {
								t.Fatal("expected placement failure, got assignments")
							}
							if diff := cmp.Diff(tc.wantReason, failure.Reason); diff != "" {
								t.Errorf("failure reason (-want,+got): %s", diff)
							}
							if diff := cmp.Diff(before.perDomain, shared, cmp.Comparer(resources.Equal)); diff != "" {
								t.Errorf("failed candidate changed shared usage (-want,+got): %s", diff)
							}
							continue
						}
						if failure := result.Failure(); failure != nil {
							t.Fatalf("unexpected placement failure: %v", failure)
						}
						placement := make(map[kueue.PodSetReference]map[utiltas.TopologyDomainID]int32)
						for ps, assignment := range result {
							placement[ps] = make(map[utiltas.TopologyDomainID]int32)
							for _, d := range assignment.TopologyAssignment.Domains {
								values := d.Values
								if !virtual {
									values = snapshot.leaves[utiltas.TopologyDomainID(values[0])].levelValues
								}
								placement[ps][utiltas.DomainID(values[:2])] += d.Count
							}
						}
						if diff := cmp.Diff(tc.wantPlacement, placement); diff != "" {
							t.Errorf("placement (-want,+got): %s", diff)
						}
					}
				})
			}
		}
	}
}

func TestIndependentPodSetGroupNodeEstimateAboveRack(t *testing.T) {
	const zone, rack = "example.org/zone", "example.org/rack"
	features.SetFeatureGateDuringTest(t, features.TASIndependentPodSetGroups, true)
	features.SetFeatureGateDuringTest(t, features.TASNodeFeasibilityForAllLevels, true)
	makeNode := func(name, rackName, cpu string) *corev1.Node {
		return node.MakeNode(name).Label(zone, "z1").Label(rack, rackName).Label(corev1.LabelHostname, name).Ready().
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourcePods: resource.MustParse("30")}).Obj()
	}
	nodes := []*corev1.Node{makeNode("n1", "r1", "8"), makeNode("n2", "r1", "8"), makeNode("n3", "r1", "8"), makeNode("n4", "r2", "3")}
	members := map[string]struct {
		ps        *kueue.PodSet
		level     int
		wantNodes int
	}{
		"zone-level member counts nodes below its racks": {
			ps:    utiltestingapi.MakePodSet("zone-member", 16).RequiredTopologyRequest(zone).Request(corev1.ResourceCPU, "1").Obj(),
			level: 0, wantNodes: 2,
		},
		"rack-level member": {
			ps:    utiltestingapi.MakePodSet("rack-member", 4).RequiredTopologyRequest(rack).Request(corev1.ResourceCPU, "1").Obj(),
			level: 1, wantNodes: 1,
		},
	}
	for name, tc := range members {
		for _, virtual := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/virtual=%t", name, virtual), func(t *testing.T) {
				ctx, log := utiltesting.ContextWithLog(t)
				levels := []string{zone, rack, corev1.LabelHostname}
				if virtual {
					levels = levels[:2]
				}
				snapshot := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "default"}, newTopologyTree(levels, nodes, 0))
				tr := TASPodSetRequests{PodSet: tc.ps, Count: tc.ps.Count, SinglePodRequests: resources.NewRequestsFromPodSpec(&tc.ps.Template.Spec)}
				domains := slices.SortedFunc(maps.Values(snapshot.domainsPerLevel[tc.level]), snapshot.compareDomainLevelValues)
				choices, nodeCount, reason := snapshot.independentGroupCandidates(ctx, tr, domains, "z1", 0, newAssumedUsage(nil),
					&findTopologyAssignmentsOption{nodesEvaluator: newNativeNodeEvaluator(nodeReadinessSnapshot(nodes))})
				if reason != "" {
					t.Fatalf("unexpected failure: %s", reason)
				}
				if len(choices) != 1 {
					t.Fatalf("expected one fitting domain, got %d", len(choices))
				}
				if nodeCount != tc.wantNodes {
					t.Errorf("estimated nodes = %d, want %d", nodeCount, tc.wantNodes)
				}
			})
		}
	}
}

func TestIndependentPodSetGroupSearchBudget(t *testing.T) {
	const zone, rack = "example.org/zone", "example.org/rack"
	features.SetFeatureGateDuringTest(t, features.TASIndependentPodSetGroups, true)
	features.SetFeatureGateDuringTest(t, features.TASNodeFeasibilityForAllLevels, true)
	ctx, log := utiltesting.ContextWithLog(t)
	nodes := []*corev1.Node{node.MakeNode("n1").Label(zone, "z1").Label(rack, "r1").Label(corev1.LabelHostname, "n1").
		StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20"), corev1.ResourcePods: resource.MustParse("30")}).Ready().Obj()}
	requests := FlavorTASRequests{
		{PodSet: utiltestingapi.MakePodSet("first", 16).RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone).Obj(),
			Count: 16, SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000})},
		{PodSet: utiltestingapi.MakePodSet("second", 1).RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone).Obj(),
			Count: 1, SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000})},
		{PodSet: utiltestingapi.MakePodSet("third", 1).RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone).Obj(),
			Count: 1, SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000})},
		{PodSet: utiltestingapi.MakePodSet("fourth", 1).RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone).Obj(),
			Count: 1, SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000})},
		{PodSet: utiltestingapi.MakePodSet("fifth", 1).RequiredTopologyRequest(rack).PodSetGroup("pair").GroupRequiredTopologyRequest(zone).Obj(),
			Count: 1, SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000})},
	}
	for name, budget := range map[string]int{
		"before scoring": 0, "during initial member scoring": 1, "before last initial score": 4,
		"before first candidate fit": 5, "before rescoring siblings": 6, "during sibling scoring": 9,
		"before second candidate fit": 10, "before final score": 18, "before final candidate fit": 19,
		"complete five-member fit": 20,
	} {
		t.Run(name, func(t *testing.T) {
			snapshot := newTASFlavorSnapshot(log, flavorInformation{TopologyName: "default"}, newTopologyTree([]string{zone, rack}, nodes, 0))
			usage := newAssumedUsage(nil)
			assignments, leaves, reason := snapshot.findIndependentGroupAssignment(ctx, requests, usage,
				&findTopologyAssignmentsOption{nodesEvaluator: newNativeNodeEvaluator(nodeReadinessSnapshot(nodes))}, budget)
			if budget == 20 {
				if reason != "" {
					t.Fatalf("five-member fit failed with sufficient scoring/placement budget: %s", reason)
				}
				counts := make(map[kueue.PodSetReference]int32)
				for name, assignment := range assignments {
					counts[name] = utiltas.CountPodsInAssignment(assignment)
				}
				if diff := cmp.Diff(map[kueue.PodSetReference]int32{
					"first": 16, "second": 1, "third": 1, "fourth": 1, "fifth": 1,
				}, counts); diff != "" {
					t.Errorf("assignment counts (-want,+got): %s", diff)
				}
				if diff := cmp.Diff(newAssumedUsage(nil), usage, cmp.AllowUnexported(assumedUsage{})); diff != "" {
					t.Errorf("search changed caller capacity (-want,+got): %s", diff)
				}
				return
			}
			if diff := cmp.Diff("independent PodSet group search budget exhausted", reason); diff != "" {
				t.Errorf("failure reason (-want,+got): %s", diff)
			}
			if diff := cmp.Diff(map[kueue.PodSetReference]*utiltas.TopologyAssignment(nil), assignments); diff != "" {
				t.Errorf("partial assignments (-want,+got): %s", diff)
			}
			if diff := cmp.Diff(map[kueue.PodSetReference]*utiltas.TopologyAssignment(nil), leaves); diff != "" {
				t.Errorf("partial leaf assignments (-want,+got): %s", diff)
			}
			if diff := cmp.Diff(newAssumedUsage(nil), usage, cmp.AllowUnexported(assumedUsage{})); diff != "" {
				t.Errorf("search changed caller capacity (-want,+got): %s", diff)
			}
		})
	}
}
