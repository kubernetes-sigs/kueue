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
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	"sigs.k8s.io/kueue/pkg/util/resourcegroups"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
)

var (
	statusComparer = cmp.Comparer(func(a, b Status) bool {
		if a.err != nil || b.err != nil {
			return errors.Is(a.err, b.err) || errors.Is(b.err, a.err)
		}
		return cmp.Equal(a.reasons, b.reasons, cmpopts.SortSlices(func(x, y string) bool {
			return x < y
		}))
	})
)

// flexAssertConsidered compares Considered Flavors
// with the actual assignment, but with the rule:
//
//   - if actual has ANY Fit for that podset -> we don't require that all wanted
//     flavors appear; it's OK if actual only returned the "winning" flavor;
//   - if actual has NO Fit -> we require that all wanted flavors appear.
func flexAssertConsidered(t *testing.T, want, got Assignment, opts ...cmp.Option) {
	wantByName := make(map[string]PodSetAssignment, len(want.PodSets))
	for _, ps := range want.PodSets {
		wantByName[string(ps.Name)] = ps
	}
	gotByName := make(map[string]PodSetAssignment, len(got.PodSets))
	for _, ps := range got.PodSets {
		gotByName[string(ps.Name)] = ps
	}

	for name, wantPS := range wantByName {
		gotPS, ok := gotByName[name]
		if !ok {
			t.Errorf("podset %q: missing in actual assignment", name)
			continue
		}

		if len(wantPS.FlavorAssignmentAttempts) == 0 {
			continue
		}

		assertPodSetConsideredFlexible(t, name, wantPS.FlavorAssignmentAttempts, gotPS.FlavorAssignmentAttempts, opts...)
	}
}

func assertPodSetConsideredFlexible(t *testing.T, podSetName string, want, got []FlavorAssignmentAttempt, opts ...cmp.Option) {
	wantByFlavor := make(map[kueue.ResourceFlavorReference]FlavorAssignmentAttempt, len(want))
	for _, wa := range want {
		wantByFlavor[wa.Flavor] = wa
	}

	gotByFlavor := make(map[kueue.ResourceFlavorReference]FlavorAssignmentAttempt, len(got))
	hasFit := false
	for _, ga := range got {
		gotByFlavor[ga.Flavor] = ga
		if ga.Mode == Fit {
			hasFit = true
		}
	}

	if hasFit {
		for flavor, ga := range gotByFlavor {
			wa, ok := wantByFlavor[flavor]
			if !ok {
				t.Errorf("podset %q: unexpected flavor %q in FlavorAssignmentAttempts (fit case), got=%#v", podSetName, flavor, ga)
				continue
			}

			if ga.Mode == Fit && isDoesNotProvideOnly(wa) {
				continue
			}

			if diff := cmp.Diff(wa, ga, opts...); diff != "" {
				t.Errorf("podset %q: flavor %q mismatch (fit case) (-want +got):\n%s", podSetName, flavor, diff)
			}
		}

		return
	}

	for flavor, wa := range wantByFlavor {
		ga, ok := gotByFlavor[flavor]
		if !ok {
			t.Errorf("podset %q: expected flavor %q in FlavorAssignmentAttempts (no-fit case)", podSetName, flavor)
			continue
		}
		if diff := cmp.Diff(wa, ga, opts...); diff != "" {
			t.Errorf("podset %q: flavor %q mismatch (no-fit case) (-want +got):\n%s", podSetName, flavor, diff)
		}
	}
}

func isDoesNotProvideOnly(at FlavorAssignmentAttempt) bool {
	if at.Mode != NoFit {
		return false
	}
	if len(at.Reasons) == 0 {
		return false
	}
	for _, r := range at.Reasons {
		if !strings.Contains(r, "does not provide resource") {
			return false
		}
	}
	return true
}

type simulationResultForFlavor struct {
	preemptionPossiblity     policy.PreemptionPossibility
	borrowingAfterSimulation int
}

type testOracle struct {
	simulationResult map[resources.FlavorResource]simulationResultForFlavor
}

func (f *testOracle) SimulatePreemption(
	ctx context.Context,
	cq *schdcache.ClusterQueueSnapshot,
	wl workload.Info,
	fr resources.FlavorResource,
	quantity resources.Amount,
) (policy.PreemptionPossibility, int) {
	if f.simulationResult != nil {
		if result, ok := f.simulationResult[fr]; ok {
			return result.preemptionPossiblity, result.borrowingAfterSimulation
		}
	}
	return policy.Preempt, 0
}

func TestAssignFlavors(t *testing.T) {
	resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"default": utiltestingapi.MakeResourceFlavor("default").Obj(),
		"one":     utiltestingapi.MakeResourceFlavor("one").NodeLabel("type", "one").Obj(),
		"two":     utiltestingapi.MakeResourceFlavor("two").NodeLabel("type", "two").Obj(),
		"three":   utiltestingapi.MakeResourceFlavor("three").NodeLabel("type", "three").Obj(),
		"b_one":   utiltestingapi.MakeResourceFlavor("b_one").NodeLabel("b_type", "one").Obj(),
		"b_two":   utiltestingapi.MakeResourceFlavor("b_two").NodeLabel("b_type", "two").Obj(),
		"tainted": utiltestingapi.MakeResourceFlavor("tainted").
			Taint(corev1.Taint{
				Key:    "instance",
				Value:  "spot",
				Effect: corev1.TaintEffectNoSchedule,
			}).Obj(),
		"taint_and_toleration": utiltestingapi.MakeResourceFlavor("taint_and_toleration").
			Taint(corev1.Taint{
				Key:    "instance",
				Value:  "spot",
				Effect: corev1.TaintEffectNoSchedule,
			}).
			Toleration(corev1.Toleration{
				Key:      "instance",
				Operator: corev1.TolerationOpEqual,
				Value:    "spot",
				Effect:   corev1.TaintEffectNoSchedule,
			}).
			Obj(),
		"label-x-a":  utiltestingapi.MakeResourceFlavor("label-x-a").NodeLabel("x", "a").Obj(),
		"label-xy-b": utiltestingapi.MakeResourceFlavor("label-xy-b").NodeLabel("x", "b").NodeLabel("y", "k").Obj(),
		"tas-a":      utiltestingapi.MakeResourceFlavor("tas-a").TopologyName("tas-topo-a").Obj(),
		"tas-b":      utiltestingapi.MakeResourceFlavor("tas-b").TopologyName("tas-topo-b").Obj(),
	}

	cases := map[string]struct {
		wlPods                     []kueue.PodSet
		wlReclaimablePods          []kueue.ReclaimablePod
		counts                     workload.PodSetsCounts
		clusterQueue               kueue.ClusterQueue
		clusterQueueUsage          resources.FlavorResourceQuantities
		secondaryClusterQueue      *kueue.ClusterQueue
		secondaryClusterQueueUsage resources.FlavorResourceQuantities
		wantRepMode                FlavorAssignmentMode
		wantPendingFlavors         *bool
		wantAssignment             Assignment
		enableFairSharing          bool
		simulationResult           map[resources.FlavorResource]simulationResultForFlavor
		preemptWorkloadSlice       *workload.Info
		featureGates               map[featuregate.Feature]bool
		infoOptions                []workload.InfoOption
		flavorScanState            *workload.FlavorScanState
		topologies                 []*kueue.Topology
	}{
		"single flavor, fits": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Mi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").
						Resource(corev1.ResourceMemory, "2Mi").
						Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: kueue.DefaultPodSetName,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "default", Mode: Fit},
							corev1.ResourceMemory: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Mi"),
						},
						Count:                    1,
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{{Flavor: "default", Mode: Fit}},
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(1_000),
					{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(utiltesting.Mi),
				}}},
			},
		},
		"single flavor, fits tainted flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Toleration(corev1.Toleration{
						Key:      "instance",
						Operator: corev1.TolerationOpEqual,
						Value:    "spot",
						Effect:   corev1.TaintEffectNoSchedule,
					}).
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tainted").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),

			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "tainted", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "tainted", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "tainted", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
				}}},
			},
		},
		"single flavor, fits tainted flavor with toleration": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("taint_and_toleration").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),

			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "taint_and_toleration", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
					Count: 1,
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "taint_and_toleration", Mode: Fit},
					},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "taint_and_toleration", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
				}}},
			},
		},
		"single flavor, fits tainted flavor with toleration, PodSet tolerations have spare capacity": {
			wlPods: []kueue.PodSet{
				withSpareTolerationCapacity(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Toleration(corev1.Toleration{Key: "other", Operator: corev1.TolerationOpExists}).
					Obj()),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("taint_and_toleration").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),

			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "taint_and_toleration", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
					Count: 1,
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "taint_and_toleration", Mode: Fit},
					},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "taint_and_toleration", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
				}}},
			},
		},
		"single flavor, cpu borrows and memory needs preemption, PreemptionOverBorrowing": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "6").
					Request(corev1.ResourceMemory, "2Gi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "4Gi").
						Obj(),
				).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.TryNextFlavor,
					WhenCanPreempt: kueue.TryNextFlavor,
					Preference:     new(kueue.PreemptionOverBorrowing),
				}).
				Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(1_000),
				{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(4 * utiltesting.Gi),
			},
			// Lends cpu to the cohort, but no memory.
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "0").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "default", Mode: Fit},
						corev1.ResourceMemory: {Name: "default", Mode: Preempt},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("6"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
					Status: *NewStatus("insufficient unused quota for memory in flavor default, 2Gi more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "default",
							Mode:                  Preempt,
							Borrow:                1,
							PreemptionPossibility: new(policy.Preempt),
							Reasons:               []string{"insufficient unused quota for memory in flavor default, 2Gi more needed"},
						},
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(6_000),
					{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(2 * utiltesting.Gi),
				}}},
			},
		},
		"single flavor, cpu borrows and memory needs preemption, BorrowingOverPreemption": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "6").
					Request(corev1.ResourceMemory, "2Gi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "4Gi").
						Obj(),
				).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.TryNextFlavor,
					WhenCanPreempt: kueue.TryNextFlavor,
					Preference:     new(kueue.BorrowingOverPreemption),
				}).
				Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(1_000),
				{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(4 * utiltesting.Gi),
			},
			// Lends cpu to the cohort, but no memory.
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "0").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "default", Mode: Fit},
						corev1.ResourceMemory: {Name: "default", Mode: Preempt},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("6"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
					Status: *NewStatus("insufficient unused quota for memory in flavor default, 2Gi more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "default",
							Mode:                  Preempt,
							Borrow:                1,
							PreemptionPossibility: new(policy.Preempt),
							Reasons:               []string{"insufficient unused quota for memory in flavor default, 2Gi more needed"},
						},
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(6_000),
					{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(2 * utiltesting.Gi),
				}}},
			},
		},
		"two flavors, first needs preemption for cpu and borrowing for memory, WhenCanBorrow TryNextFlavor moves on to second": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Request(corev1.ResourceMemory, "2Gi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "4Gi").
						Obj(),
				).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.TryNextFlavor,
					WhenCanPreempt: kueue.MayStopSearch,
				}).
				Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			// Lends memory in flavor one.
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "0").
						Resource(corev1.ResourceMemory, "4Gi").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "0").
						Resource(corev1.ResourceMemory, "0").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "two", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("two")},
						corev1.ResourceMemory: {Name: "two", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("two")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							Borrow:                1,
							PreemptionPossibility: new(policy.Preempt),
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 1 more needed"},
						},
						{
							Flavor: "two",
							Mode:   Fit,
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}:    resources.NewAmount(2_000),
					{Flavor: "two", Resource: corev1.ResourceMemory}: resources.NewAmount(2 * utiltesting.Gi),
				}}},
			},
		},
		"single flavor, used resources, doesn't fit": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "default", Mode: Preempt},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor default, 1 more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "default",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Reasons:               []string{"insufficient unused quota for cpu in flavor default, 1 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				}}},
			},
		},
		"multiple resource groups, fits": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "3").
					Request(corev1.ResourceMemory, "10Mi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("b_one").
						Resource(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("b_two").
						Resource(corev1.ResourceMemory, "5Gi").
						Obj(),
				).
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "two", Mode: Fit},
						corev1.ResourceMemory: {Name: "b_one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("b_one")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("3"),
						corev1.ResourceMemory: resource.MustParse("10Mi"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)"},
							NoFitReason: "ExceedsMaxQuota",
						},
						{Flavor: "two", Mode: Fit},
						{Flavor: "b_one", Mode: Fit},
						{
							Flavor:      "b_two",
							Mode:        NoFit,
							Reasons:     []string{"flavor b_two does not provide resource memory"},
							NoFitReason: "NoMatchingFlavor",
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}:      resources.NewAmount(3_000),
					{Flavor: "b_one", Resource: corev1.ResourceMemory}: resources.NewAmount(10 * utiltesting.Mi),
				}}},
			},
		},
		"multiple flavors, leader worker set, leader and workers request the same resources fits": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker", 4).
					Request(corev1.ResourceCPU, "2").
					PodSetGroup("group1").
					Obj(),
				*utiltestingapi.MakePodSet("leader", 1).
					Request(corev1.ResourceCPU, "1").
					PodSetGroup("group1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "9").
						Obj(),
				).
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "worker",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("8"),
						},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:      "one",
								Mode:        NoFit,
								Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (9) > maximum capacity (4)"},
								NoFitReason: "ExceedsMaxQuota",
							},
							{Flavor: "two", Mode: Fit},
						},
						Count: 4,
					},
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:      "one",
								Mode:        NoFit,
								Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (9) > maximum capacity (4)"},
								NoFitReason: "ExceedsMaxQuota",
							},
							{Flavor: "two", Mode: Fit},
						},
						Count: 1,
					}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(9_000),
				}}},
			},
		},
		"multiple flavors, leader worker set, workers request GPU, leader does not request GPU, fits": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker", 4).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					Request("example.com/gpu", "1").
					PodSetGroup("group1").
					Obj(),
				*utiltestingapi.MakePodSet("leader", 1).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					PodSetGroup("group1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "10").
						Resource(corev1.ResourceMemory, "10").
						Obj(),
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "5").
						Resource(corev1.ResourceMemory, "5").
						Resource("example.com/gpu", "4").
						Obj(),
				).
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "worker",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "two", Mode: Fit},
							corev1.ResourceMemory: {Name: "two", Mode: Fit},
							"example.com/gpu":     {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("4"),
							corev1.ResourceMemory: resource.MustParse("4"),
							"example.com/gpu":     resource.MustParse("4"),
						},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:  "one",
								Mode:    NoFit,
								Reasons: []string{"flavor one does not provide resource example.com/gpu"},
							},
							{Flavor: "two", Mode: Fit},
						},
						Count: 4,
					},
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "two", Mode: Fit},
							corev1.ResourceMemory: {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1"),
						},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:  "one",
								Mode:    NoFit,
								Reasons: []string{"flavor one does not provide resource example.com/gpu"},
							},
							{Flavor: "two", Mode: Fit},
						},
						Count: 1,
					}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}:    resources.NewAmount(5_000),
					{Flavor: "two", Resource: corev1.ResourceMemory}: resources.NewAmount(5),
					{Flavor: "two", Resource: "example.com/gpu"}:     resources.NewAmount(4),
				}}},
			},
		},
		"multiple flavors, leader worker set, workers request GPU, leader does not request GPU, does not fit, without group it would fit": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker", 4).
					Request(corev1.ResourceCPU, "1").
					Request("example.com/gpu", "1").
					PodSetGroup("group1").
					Obj(),
				*utiltestingapi.MakePodSet("leader", 1).
					Request(corev1.ResourceCPU, "1").
					PodSetGroup("group1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Resource("example.com/gpu", "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "5").
						Resource("example.com/gpu", "0").
						Obj(),
				).
				Obj(),
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "worker",
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
							"example.com/gpu":  resource.MustParse("4"),
						},
						Status: *NewStatus(
							"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (5) > maximum capacity (4)",
							"insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (4) > maximum capacity (0)",
						),
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:      "one",
								Mode:        NoFit,
								Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (5) > maximum capacity (4)"},
								NoFitReason: "ExceedsMaxQuota",
							},
							{
								Flavor: "two",
								Mode:   NoFit,
								Reasons: []string{
									"insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (4) > maximum capacity (0)",
								},
								NoFitReason: "ExceedsMaxQuota",
							},
						},
						Count: 4,
					},
					{
						Name: "leader",
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
						Status: *NewStatus(
							"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (5) > maximum capacity (4)",
							"insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (4) > maximum capacity (0)",
						),
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:      "one",
								Mode:        NoFit,
								Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (5) > maximum capacity (4)"},
								NoFitReason: "ExceedsMaxQuota",
							},
							{
								Flavor: "two",
								Mode:   NoFit,
								Reasons: []string{
									"insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (4) > maximum capacity (0)",
								},
								NoFitReason: "ExceedsMaxQuota",
							},
						},
						Count: 1,
					}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "ExceedsMaxQuota",
			},
		},
		"multiple resource groups, one could fit with preemption, other doesn't fit": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "3").
					Request(corev1.ResourceMemory, "10Mi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "3").
						Obj(),
				).ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("b_one").
					Resource(corev1.ResourceMemory, "1Mi").
					Obj(),
			).Obj(),

			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
			},

			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("3"),
						corev1.ResourceMemory: resource.MustParse("10Mi"),
					},
					Status: *NewStatus(
						"insufficient quota for memory in flavor b_one, previously considered podsets requests (0) + current podset request (10Mi) > maximum capacity (1Mi)",
					),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "b_one",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for memory in flavor b_one, previously considered podsets requests (0) + current podset request (10Mi) > maximum capacity (1Mi)"},
							NoFitReason: "ExceedsMaxQuota",
						},
					},
					Count: 1,
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "ExceedsMaxQuota",
			},
		},
		"multiple resource groups with multiple resources, fits": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "3").
					Request(corev1.ResourceMemory, "10Mi").
					Request("example.com/gpu", "3").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Resource(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "15Mi").
						Obj(),
				).ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("b_one").
					Resource("example.com/gpu", "4").
					Obj(),
				*utiltestingapi.MakeFlavorQuotas("b_two").
					Resource("example.com/gpu", "2").
					Obj(),
			).Obj(),

			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "two", Mode: Fit},
						corev1.ResourceMemory: {Name: "two", Mode: Fit},
						"example.com/gpu":     {Name: "b_one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("b_one")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("3"),
						corev1.ResourceMemory: resource.MustParse("10Mi"),
						"example.com/gpu":     resource.MustParse("3"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "b_one", Mode: Fit},
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)"},
							NoFitReason: "ExceedsMaxQuota",
						},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}:    resources.NewAmount(3_000),
					{Flavor: "two", Resource: corev1.ResourceMemory}: resources.NewAmount(10 * utiltesting.Mi),
					{Flavor: "b_one", Resource: "example.com/gpu"}:   resources.NewAmount(3),
				}}},
			},
		},
		"multiple resource groups with multiple resources, fits with different modes": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "3").
					Request(corev1.ResourceMemory, "10Mi").
					Request("example.com/gpu", "3").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Resource(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "15Mi").
						Obj(),
				).ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("b_one").
					Resource("example.com/gpu", "4").
					Obj(),
			).Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "two", Resource: corev1.ResourceMemory}: resources.NewAmount(10 * utiltesting.Mi),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("b_one").
						Resource("example.com/gpu", "0").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "b_one", Resource: "example.com/gpu"}: resources.NewAmount(2),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "two", Resource: corev1.ResourceMemory}: {policy.Preempt, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "two", Mode: Fit},
						corev1.ResourceMemory: {Name: "two", Mode: Preempt},
						"example.com/gpu":     {Name: "b_one", Mode: Preempt},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("3"),
						corev1.ResourceMemory: resource.MustParse("10Mi"),
						"example.com/gpu":     resource.MustParse("3"),
					},
					Status: *NewStatus(
						"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)",
						"insufficient unused quota for memory in flavor two, 5Mi more needed",
						"insufficient unused quota for example.com/gpu in flavor b_one, 1 more needed",
					),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "b_one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Reasons:               []string{"insufficient unused quota for example.com/gpu in flavor b_one, 1 more needed"},
						},
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)"},
							NoFitReason: "ExceedsMaxQuota",
						},
						{
							Flavor:                "two",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for memory in flavor two, 5Mi more needed"},
						},
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}:    resources.NewAmount(3_000),
					{Flavor: "two", Resource: corev1.ResourceMemory}: resources.NewAmount(10 * utiltesting.Mi),
					{Flavor: "b_one", Resource: "example.com/gpu"}:   resources.NewAmount(3),
				}}},
			},
		},
		"multiple resources in a group, doesn't fit": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "3").
					Request(corev1.ResourceMemory, "10Mi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Resource(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "5Mi").
						Obj(),
				).Obj(),
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("3"),
						corev1.ResourceMemory: resource.MustParse("10Mi"),
					},
					Status: *NewStatus(
						"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)",
						"insufficient quota for memory in flavor two, previously considered podsets requests (0) + current podset request (10Mi) > maximum capacity (5Mi)",
					),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)"},
							NoFitReason: "ExceedsMaxQuota",
						},
						{
							Flavor:      "two",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for memory in flavor two, previously considered podsets requests (0) + current podset request (10Mi) > maximum capacity (5Mi)"},
							NoFitReason: "ExceedsMaxQuota",
						},
					},
					Count: 1,
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "ExceedsMaxQuota",
			},
		},
		"multiple flavors, fits while skipping tainted flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "3").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tainted").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("3"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "tainted",
							Mode:        NoFit,
							Reasons:     []string{"untolerated taint {instance spot NoSchedule <nil>} in flavor tainted"},
							NoFitReason: "NoMatchingFlavor",
						},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
				}}},
			},
		},
		"multiple flavors, fits a node selector": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					// ignored:foo should get ignored
					NodeSelector(map[string]string{"type": "two", "ignored1": "foo"}).
					RequiredDuringSchedulingIgnoredDuringExecution([]corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									// this expression should get ignored
									Key:      "ignored2",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"bar"},
								},
							},
						},
					}).
					Containers(
						utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourceCPU: "1",
						})...,
					).
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"flavor one doesn't match node affinity"},
							NoFitReason: "NoMatchingFlavor",
						},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
				}}},
			},
		},
		"multiple flavors, fits with node affinity": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"ignored1": "foo"}).
					RequiredDuringSchedulingIgnoredDuringExecution([]corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "type",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"two"},
								},
							},
						},
					}).
					Containers(
						utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourceCPU:    "1",
							corev1.ResourceMemory: "1Mi",
						})...,
					).
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "1Gi").
						Obj(),
				).Obj(),

			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "two", Mode: Fit},
						corev1.ResourceMemory: {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Mi"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"flavor one doesn't match node affinity"},
							NoFitReason: "NoMatchingFlavor",
						},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}:    resources.NewAmount(1_000),
					{Flavor: "two", Resource: corev1.ResourceMemory}: resources.NewAmount(utiltesting.Mi),
				}}},
			},
		},
		"multiple flavors, node affinity fits any flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredDuringSchedulingIgnoredDuringExecution([]corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "ignored2",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"bar"},
								},
							},
						},
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									// although this terms selects two
									// the first term practically matches
									// any flavor; and since the terms
									// are ORed, any flavor can be selected.
									Key:      "cpuType",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"two"},
								},
							},
						},
					}).
					Containers(
						utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourceCPU: "1",
						})...,
					).
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),

			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "one", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
				}}},
			},
		},
		"multiple flavors with different label keys, selector only uses flavor's own keys": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"x": "a", "y": "g"}).
					Containers(
						utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourceCPU: "1",
						})...,
					).
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("label-x-a").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("label-xy-b").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "label-x-a", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("label-x-a")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "label-x-a", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
				}}},
			},
		},
		"flavors with conflicting node labels across resource groups, no fit": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Mi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("label-x-a").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("label-xy-b").
						Resource(corev1.ResourceMemory, "4Mi").
						Obj(),
				).
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.FailAdmissionOnConflictingFlavorLabels: true,
			},
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Status: *NewStatus(
						"flavors label-x-a and label-xy-b have conflicting node labels: conflict for key=x, value1=a, value2=b",
					),
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Mi"),
					},
					Count: 1,
				}},
				NoFitReason: kueue.WorkloadQuotaReservedReasonNoMatchingFlavor,
			},
		},
		"flavors with conflicting node labels across resource groups, fit when the gate is disabled": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Mi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("label-x-a").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("label-xy-b").
						Resource(corev1.ResourceMemory, "4Mi").
						Obj(),
				).
				Obj(),
			featureGates: map[featuregate.Feature]bool{
				features.FailAdmissionOnConflictingFlavorLabels: false,
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "label-x-a", Mode: Fit},
						corev1.ResourceMemory: {Name: "label-xy-b", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Mi"),
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "label-x-a", Resource: corev1.ResourceCPU}:     resources.NewAmount(1_000),
					{Flavor: "label-xy-b", Resource: corev1.ResourceMemory}: resources.NewAmount(1 * utiltesting.Mi),
				}}},
			},
		},
		"labelless flavor in group with labeled flavor, workload uses labeled selector": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					NodeSelector(map[string]string{"type": "two"}).
					Containers(
						utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourceCPU: "1",
						})...,
					).
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "default", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("default")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
				}}},
			},
		},
		"multiple flavors, doesn't fit node affinity": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredDuringSchedulingIgnoredDuringExecution([]corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "type",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"three"},
								},
							},
						},
					}).
					Containers(
						utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{
							corev1.ResourceCPU: "1",
						})...,
					).
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),

			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
					Status: *NewStatus(
						"flavor one doesn't match node affinity",
						"flavor two doesn't match node affinity",
					),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"flavor one doesn't match node affinity"},
							NoFitReason: "NoMatchingFlavor",
						},
						{
							Flavor:      "two",
							Mode:        NoFit,
							Reasons:     []string{"flavor two doesn't match node affinity"},
							NoFitReason: "NoMatchingFlavor",
						},
					},
					Count: 1,
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "NoMatchingFlavor",
			},
		},
		"multiple specs, fit different flavors": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("driver", 1).
					Request(corev1.ResourceCPU, "5").
					Obj(),
				*utiltestingapi.MakePodSet("worker", 1).
					Request(corev1.ResourceCPU, "3").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj(),

			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "driver",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("5"),
						},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:      "one",
								Mode:        NoFit,
								Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (5) > maximum capacity (4)"},
								NoFitReason: "ExceedsMaxQuota",
							},
							{Flavor: "two", Mode: Fit},
						},
						Count: 1,
					},
					{
						Name: "worker",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{Flavor: "one", Mode: Fit},
						},
						Count: 1,
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(5_000),
				}}},
			},
		},
		"multiple specs, fits borrowing": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("driver", 1).
					Request(corev1.ResourceCPU, "4").
					Request(corev1.ResourceMemory, "1Gi").
					Obj(),
				*utiltestingapi.MakePodSet("worker", 1).
					Request(corev1.ResourceCPU, "6").
					Request(corev1.ResourceMemory, "4Gi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("2").BorrowingLimit("98").Append().
						Resource(corev1.ResourceMemory, "2Gi").
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "198").
						Resource(corev1.ResourceMemory, "198Gi").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "driver",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "default", Mode: Fit},
							corev1.ResourceMemory: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("4"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{Flavor: "default", Mode: Fit, Borrow: 1},
						},
						Count: 1,
					},
					{
						Name: "worker",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "default", Mode: Fit},
							corev1.ResourceMemory: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("6"),
							corev1.ResourceMemory: resource.MustParse("4Gi"),
						},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{Flavor: "default", Mode: Fit, Borrow: 1},
						},
						Count: 1,
					},
				},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(10_000),
					{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(5 * utiltesting.Gi),
				}}},
			},
		},
		"not enough space to borrow": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).Cohort("test-cohort").Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("10").LendingLimit("0").Append().
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(9_000),
			},
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
					Status: *NewStatus("insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (2) > maximum capacity (1)"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (2) > maximum capacity (1)"},
							NoFitReason: "ExceedsMaxQuota",
						},
					},
					Count: 1,
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "ExceedsMaxQuota",
			},
		},
		"past max, but can preempt in ClusterQueue": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("2").BorrowingLimit("8").Append().
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(9_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "98").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(9_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.Preempt, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 1 more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 1 more needed"},
						},
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				}}},
			},
		},
		"same-queue preemption while borrowing does not require BorrowWithinCohort": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "4").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt},
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 4 more needed"),
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
				}}},
			},
		},
		"same-queue preemption with no oracle candidates is no fit": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "4").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 1},
			},
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				NoFitReason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Borrow:      1,
							NoFitReason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
							Reasons: []string{
								"insufficient unused quota for cpu in flavor one, 4 more needed",
							},
						},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 4 more needed"),
					Count:  1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
			},
		},
		"same-queue preemption with no oracle candidates within nominal is preempt": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "4").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt},
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 2 more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.NoCandidates),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 2 more needed"},
						},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
				}}},
			},
		},
		"fair sharing with cohort reclaim keeps no oracle candidates as preempt": {
			enableFairSharing: true,
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "4").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt},
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 4 more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.NoCandidates),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 4 more needed"},
						},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
				}}},
			},
		},
		"fair sharing with only same-queue preemption treats no oracle candidates as no fit": {
			enableFairSharing: true,
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "4").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyNever,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 1},
			},
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				NoFitReason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Borrow:      1,
							NoFitReason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
							Reasons: []string{
								"insufficient unused quota for cpu in flavor one, 4 more needed",
							},
						},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 4 more needed"),
					Count:  1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
			},
		},
		"past min, but can preempt in ClusterQueue": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
				).Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 1 more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 1 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				}}},
			},
		},
		"past min, but can preempt in cohort and ClusterQueue": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "3").
						Obj(),
				).Cohort("test-cohort").Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "7").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(8_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.Preempt, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 2 more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 2 more needed"},
						},
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				}}},
			},
		},
		"can only preempt flavors that match affinity": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Containers(
						utiltesting.SingleContainerForRequest(map[corev1.ResourceName]string{corev1.ResourceCPU: "2"})...,
					).NodeSelector(map[string]string{"type": "two"}).
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
				{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "two", Mode: Preempt},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
					Status: *NewStatus(
						"flavor one doesn't match node affinity",
						"insufficient unused quota for cpu in flavor two, 1 more needed",
					),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"flavor one doesn't match node affinity"},
							NoFitReason: "NoMatchingFlavor",
						},
						{
							Flavor:                "two",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Reasons:               []string{"insufficient unused quota for cpu in flavor two, 1 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				}}},
			},
		},
		"each podset requires preemption on a different flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("launcher", 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
				*utiltestingapi.MakePodSet("workers", 10).
					Request(corev1.ResourceCPU, "1").
					Toleration(corev1.Toleration{
						Key:      "instance",
						Operator: corev1.TolerationOpEqual,
						Value:    "spot",
						Effect:   corev1.TaintEffectNoSchedule,
					}).
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("tainted").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}:     resources.NewAmount(3_000),
				{Flavor: "tainted", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "launcher",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Preempt},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
						Status: *NewStatus(
							"insufficient unused quota for cpu in flavor one, 1 more needed",
							"untolerated taint {instance spot NoSchedule <nil>} in flavor tainted",
						),
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:                "one",
								Mode:                  Preempt,
								PreemptionPossibility: new(policy.Preempt),
								Reasons:               []string{"insufficient unused quota for cpu in flavor one, 1 more needed"},
							},
							{
								Flavor:      "tainted",
								Mode:        NoFit,
								Reasons:     []string{"untolerated taint {instance spot NoSchedule <nil>} in flavor tainted"},
								NoFitReason: "NoMatchingFlavor",
							},
						},
						Count: 1,
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "tainted", Mode: Preempt},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("10"),
						},
						Status: *NewStatus(
							"insufficient quota for cpu in flavor one, previously considered podsets requests (2) + current podset request (10) > maximum capacity (4)",
							"insufficient unused quota for cpu in flavor tainted, 3 more needed",
						),
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:      "one",
								Mode:        NoFit,
								Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (2) + current podset request (10) > maximum capacity (4)"},
								NoFitReason: "ExceedsMaxQuota",
							},
							{
								Flavor:                "tainted",
								Mode:                  Preempt,
								PreemptionPossibility: new(policy.Preempt),
								Reasons:               []string{"insufficient unused quota for cpu in flavor tainted, 3 more needed"},
							},
						},
						Count: 10,
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}:     resources.NewAmount(2_000),
					{Flavor: "tainted", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
				}}},
			},
		},
		"resource not listed in clusterQueue": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request("example.com/gpu", "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Requests: corev1.ResourceList{
						"example.com/gpu": resource.MustParse("2"),
					},
					Status: *NewStatus("resource example.com/gpu unavailable in ClusterQueue"),
					Count:  1,
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "NoMatchingFlavor",
			},
		},
		"zero resource request not in clusterQueue should succeed": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Request("example.com/gpu", "0").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj(),
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: &FlavorAssignment{Name: "default", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
						"example.com/gpu":  resource.MustParse("0"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "default", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
				}}},
			},
			wantRepMode: Fit,
		},
		"zero resource request defined in clusterQueue should get flavor assigned": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Request("example.com/gpu", "0").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").
						Resource("example.com/gpu", "4").
						Obj(),
				).Obj(),
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: &FlavorAssignment{Name: "default", Mode: Fit},
						"example.com/gpu":  &FlavorAssignment{Name: "default", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
						"example.com/gpu":  resource.MustParse("0"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "default", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
					{Flavor: "default", Resource: "example.com/gpu"}:  resources.NewAmount(0),
				}}},
			},
			wantRepMode: Fit,
		},
		"zero-count PodSet prefers a flavor with capacity": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 0).
					Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "4").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						"example.com/gpu": {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: "example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		"zero-count workers probe independently of a running head": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "2").Obj(),
				*utiltestingapi.MakePodSet("workers", 0).
					Request(corev1.ResourceCPU, "4").Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "4").Resource("example.com/gpu", "1").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "8").Resource("example.com/gpu", "8").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "head",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
						Count:    1,
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "two", Mode: Fit},
							"example.com/gpu":  {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("0"),
							"example.com/gpu":  resource.MustParse("0"),
						},
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
					{Flavor: "two", Resource: "example.com/gpu"}:  resources.NewAmount(0),
				}}},
			},
		},
		"zero-count replacement probe includes earlier PodSet requests instead of quota deltas": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "2").Obj(),
				*utiltestingapi.MakePodSet("workers", 0).Request(corev1.ResourceCPU, "4").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "4").Obj()).Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
			},
			preemptWorkloadSlice: &workload.Info{
				TotalRequests: []workload.PodSetResources{
					{
						Name:     "head",
						Count:    2,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 4_000}),
						Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "one"},
					},
					{
						Name:     "workers",
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 0}),
						Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "one"},
					},
				},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				ZeroCountFlavorFallback: "Assigned flavor one to zero-count PodSets [workers] for resources [cpu] in ClusterQueue test-clusterqueue. " +
					"No considered flavor could satisfy one pod per PodSet: " +
					"insufficient quota for cpu in flavor one, previously considered podsets requests (2) + current podset request (4) > maximum capacity (4). " +
					"Review capacity and flavor constraints before scaling up.",
				PodSets: []PodSetAssignment{
					{
						Name: "head",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Fit},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
						Count:    1,
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Fit},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")},
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(-2_000),
				}}},
			},
		},
		"all-zero PodSet group probes one pod and its resources per member": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 0).Request(corev1.ResourceCPU, "1").PodSetGroup("ranks").Obj(),
				*utiltestingapi.MakePodSet("workers", 0).Request(corev1.ResourceCPU, "1").PodSetGroup("ranks").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "1").Resource(corev1.ResourcePods, "2").Obj(),
				*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "2").Resource(corev1.ResourcePods, "1").Obj(),
				*utiltestingapi.MakeFlavorQuotas("three").Resource(corev1.ResourceCPU, "2").Resource(corev1.ResourcePods, "2").Obj(),
			).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:  {Name: "three", Mode: Fit},
							corev1.ResourcePods: {Name: "three", Mode: Fit},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0"), corev1.ResourcePods: resource.MustParse("0")},
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:  {Name: "three", Mode: Fit},
							corev1.ResourcePods: {Name: "three", Mode: Fit},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0"), corev1.ResourcePods: resource.MustParse("0")},
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "three", Resource: corev1.ResourceCPU}:  resources.NewAmount(0),
					{Flavor: "three", Resource: corev1.ResourcePods}: resources.NewAmount(0),
				}}},
			},
		},
		"reclaimed workers do not make a mixed-count group wait for a busy flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).
					Request(corev1.ResourceCPU, "4").PodSetGroup("ranks").Obj(),
				*utiltestingapi.MakePodSet("workers", 1).
					Request("example.com/gpu", "1").PodSetGroup("ranks").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "100").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "100").Resource("example.com/gpu", "8").Obj(),
				).Obj(),
			wlReclaimablePods: []kueue.ReclaimablePod{{Name: "workers", Count: 1}},
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(100_000),
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
						Count:    1,
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							"example.com/gpu": {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
					{Flavor: "one", Resource: "example.com/gpu"}:  resources.NewAmount(0),
				}}},
			},
		},
		"mixed-count PodSet group uses actual requests": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).
					Request(corev1.ResourceCPU, "4").PodSetGroup("ranks").Obj(),
				*utiltestingapi.MakePodSet("workers", 0).
					Request("example.com/gpu", "1").PodSetGroup("ranks").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "100").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "100").Resource("example.com/gpu", "8").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
						Count:    1,
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							"example.com/gpu": {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
					{Flavor: "one", Resource: "example.com/gpu"}:  resources.NewAmount(0),
				}}},
			},
		},
		"positive-count PodSet group checks increased worker requests": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).
					Request(corev1.ResourceCPU, "4").PodSetGroup("ranks").Obj(),
				*utiltestingapi.MakePodSet("workers", 1).
					Request("example.com/gpu", "1").PodSetGroup("ranks").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "100").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "100").Resource("example.com/gpu", "8").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
						Count:    1,
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							"example.com/gpu": {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
						Count:    1,
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
					{Flavor: "two", Resource: "example.com/gpu"}:  resources.NewAmount(1),
				}}},
			},
		},
		"mixed-count PodSet group includes all positive-count replicas": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 2).
					Request(corev1.ResourceCPU, "4").PodSetGroup("ranks").Obj(),
				*utiltestingapi.MakePodSet("workers", 0).
					Request(corev1.ResourceCPU, "4").Request("example.com/gpu", "1").PodSetGroup("ranks").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "10").Resource("example.com/gpu", "8").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "20").Resource("example.com/gpu", "8").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
						Count:    2,
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
							"example.com/gpu":  {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0"), "example.com/gpu": resource.MustParse("0")},
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(8_000),
					{Flavor: "one", Resource: "example.com/gpu"}:  resources.NewAmount(0),
				}}},
			},
		},
		"mixed-count PodSet group charges only actual pod slots": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 2).
					Request(corev1.ResourceCPU, "4").PodSetGroup("ranks").Obj(),
				*utiltestingapi.MakePodSet("workers", 0).
					Request("example.com/gpu", "1").PodSetGroup("ranks").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "100").Resource("example.com/gpu", "8").Resource(corev1.ResourcePods, "2").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "100").Resource("example.com/gpu", "8").Resource(corev1.ResourcePods, "3").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourcePods: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
							corev1.ResourceCPU:  {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("2"), corev1.ResourceCPU: resource.MustParse("8")},
						Count:    2,
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							corev1.ResourcePods: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
							"example.com/gpu":   {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0"), "example.com/gpu": resource.MustParse("0")},
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourcePods}: resources.NewAmount(2),
					{Flavor: "one", Resource: corev1.ResourceCPU}:  resources.NewAmount(8_000),
					{Flavor: "one", Resource: "example.com/gpu"}:   resources.NewAmount(0),
				}}},
			},
		},
		"mixed-count PodSet group ignores capacity for zero-count workers": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).
					Request(corev1.ResourceCPU, "4").PodSetGroup("ranks").Obj(),
				*utiltestingapi.MakePodSet("workers", 0).
					Request("example.com/gpu", "1").PodSetGroup("ranks").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "100").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "100").Resource("example.com/gpu", "0").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
						Count:    1,
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							"example.com/gpu": {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
					{Flavor: "one", Resource: "example.com/gpu"}:  resources.NewAmount(0),
				}}},
			},
		},
		"mixed-count PodSet group skips a flavor too small for the leader": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).
					Request(corev1.ResourceCPU, "4").PodSetGroup("ranks").Obj(),
				*utiltestingapi.MakePodSet("workers", 0).
					Request("example.com/gpu", "1").PodSetGroup("ranks").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "1").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "4").Resource("example.com/gpu", "0").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
						Count:    1,
					},
					{
						Name: "workers",
						Flavors: ResourceAssignment{
							"example.com/gpu": {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
					{Flavor: "two", Resource: "example.com/gpu"}:  resources.NewAmount(0),
				}}},
			},
		},
		"zero-count PodSet probes transformed resource requests": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 0).
					Request("example.com/gpu", "2").Obj(),
			},
			infoOptions: []workload.InfoOption{workload.WithResourceTransformations([]configapi.ResourceTransformation{{
				Input:    "example.com/gpu",
				Strategy: new(configapi.Replace),
				Outputs:  corev1.ResourceList{"quota.example.com/gpu": resource.MustParse("3")},
			}})},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource("quota.example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource("quota.example.com/gpu", "6").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						"quota.example.com/gpu": {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{"quota.example.com/gpu": resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: "quota.example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		// 3 Pods x 4e18 overflow to the MaxInt64 saturation value. Dividing that
		// total by 3 would let 1 Pod fit at MaxInt64/3 and 2 Pods at 2*MaxInt64/3,
		// so the reduced count has to be charged by the per-Pod request instead.
		"partial admission charges the reduced count by its per-Pod request when the total saturated": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Request("example.com/gpu", "4000000000000000000").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource("example.com/gpu", "7000000000000000000").Obj(),
				).Obj(),
			counts:      workload.PodSetsCounts{kueue.DefaultPodSetName: 1},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						"example.com/gpu": {Name: "default", Mode: Fit},
					},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("4000000000000000000")},
					Count:    1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: "example.com/gpu"}: resources.NewAmount(4_000_000_000_000_000_000),
				}}},
			},
		},
		"partial admission refuses the reduced count whose per-Pod requests exceed the quota": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Request("example.com/gpu", "4000000000000000000").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource("example.com/gpu", "7000000000000000000").Obj(),
				).Obj(),
			counts:      workload.PodSetsCounts{kueue.DefaultPodSetName: 2},
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name:     kueue.DefaultPodSetName,
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("8000000000000000000")},
					Status: *NewStatus(
						"insufficient quota for example.com/gpu in flavor default, previously considered podsets requests (0) + current podset request (8E) > maximum capacity (7E)",
					),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor: "default",
							Mode:   NoFit,
							Reasons: []string{
								"insufficient quota for example.com/gpu in flavor default, previously considered podsets requests (0) + current podset request (8E) > maximum capacity (7E)",
							},
							NoFitReason: "ExceedsMaxQuota",
						},
					},
					Count: 2,
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "ExceedsMaxQuota",
			},
		},
		"partial admission scales only the PodSets present in counts": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("a", 3).Request(corev1.ResourceCPU, "1").Obj(),
				*utiltestingapi.MakePodSet("b", 2).Request(corev1.ResourceCPU, "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj(),
			counts:      workload.PodSetsCounts{"a": 0},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "a",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")},
						Count:    0,
					},
					{
						Name: "b",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
						Count:    2,
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				}}},
			},
		},
		// A successful zero-count probe does not retain retry progress, even when
		// it selects a flavor before the end of the list.
		"zero-count PodSet retains its probe with explicit counts": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 0).
					Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "4").Obj(),
					*utiltestingapi.MakeFlavorQuotas("three").Resource("example.com/gpu", "4").Obj(),
				).Obj(),
			counts:      workload.PodSetsCounts{kueue.DefaultPodSetName: 0},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						"example.com/gpu": {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: "example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		"zero-count PodSet rechecks earlier suitable flavors on retry": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 0).
					Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "4").Obj(),
					*utiltestingapi.MakeFlavorQuotas("three").Resource("example.com/gpu", "4").Obj(),
				).Obj(),
			counts: workload.PodSetsCounts{kueue.DefaultPodSetName: 0},
			flavorScanState: &workload.FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					{"example.com/gpu": sets.New[kueue.ResourceFlavorReference]("one", "two")},
				},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						"example.com/gpu": {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: "example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		"PodSet group resumes the flavor scan when leader does not request the resource": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).PodSetGroup("g").Obj(),
				*utiltestingapi.MakePodSet("worker", 1).Request("example.com/gpu", "1").PodSetGroup("g").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "1").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "1").Obj(),
				).Obj(),
			flavorScanState: &workload.FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					nil,
					{"example.com/gpu": sets.New[kueue.ResourceFlavorReference]("one")},
				},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name:     "leader",
						Requests: corev1.ResourceList{},
						Count:    1,
					},
					{
						Name: "worker",
						Flavors: ResourceAssignment{
							"example.com/gpu": {Name: "two", Mode: Fit},
						},
						Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
						Count:    1,
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: "example.com/gpu"}: resources.NewAmount(1),
				}}},
			},
		},
		"zero-count PodSet prefers a flavor with pod capacity": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 0).Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourcePods, "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourcePods, "4").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourcePods: {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourcePods}: resources.NewAmount(0),
				}}},
			},
		},
		"zero-count PodSet uses potential capacity even when quota is exhausted": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 0).
					Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "4").Obj(),
				).Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "two", Resource: "example.com/gpu"}: resources.NewAmount(4),
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						"example.com/gpu": {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: "example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		"fully reclaimed PodSet prefers a flavor with capacity": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request("example.com/gpu", "1").Obj(),
			},
			wlReclaimablePods: []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "4").Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						"example.com/gpu": {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: "example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		"zero-count PodSet falls back when no flavor has capacity": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 0).
					Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "0").Obj(),
				).Obj(),
			wantPendingFlavors: new(false),
			wantRepMode:        Fit,
			wantAssignment: Assignment{
				ZeroCountFlavorFallback: "Assigned flavor one to zero-count PodSets [main] for resources [example.com/gpu] in ClusterQueue test-clusterqueue. " +
					"No considered flavor could satisfy one pod per PodSet: " +
					"insufficient quota for example.com/gpu in flavor one, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0), " +
					"insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0). " +
					"Review capacity and flavor constraints before scaling up.",
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						"example.com/gpu": {Name: "one", Mode: Fit},
					},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: "example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		"zero-count probe revisits a suitable flavor before falling back": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker", 0).Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "2").Obj(),
				*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "0").Obj(),
			).Obj(),
			flavorScanState: &workload.FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					{"example.com/gpu": sets.New[kueue.ResourceFlavorReference]("one")},
				},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name:     "worker",
					Flavors:  ResourceAssignment{"example.com/gpu": {Name: "one", Mode: Fit}},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: "example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		"zero-count probe does not request another retry while another PodSet waits": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker", 0).Request("example.com/gpu", "1").Obj(),
				*utiltestingapi.MakePodSet("active", 1).Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "2").Obj(),
				*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "0").Obj(),
			).Obj(),
			flavorScanState: &workload.FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					{"example.com/gpu": sets.New[kueue.ResourceFlavorReference]("one")},
					{"example.com/gpu": nil},
				},
			},
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: "example.com/gpu"}: resources.NewAmount(2),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: "example.com/gpu"}: {preemptionPossiblity: policy.NoCandidates},
			},
			wantPendingFlavors: new(false),
			wantRepMode:        Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name:     "worker",
					Flavors:  ResourceAssignment{"example.com/gpu": {Name: "one", Mode: Fit}},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}, {
					Name:  "active",
					Count: 1,
					Status: *NewStatus(
						"insufficient unused quota for example.com/gpu in flavor one, 1 more needed",
						"insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0)",
					),
					Flavors:  ResourceAssignment{"example.com/gpu": {Name: "one", Mode: Preempt}},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: "example.com/gpu"}: resources.NewAmount(1),
				}}},
			},
		},
		"zero-count fallback retries from the first compatible flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker", 0).Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "0").Obj(),
				*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "0").Obj(),
				*utiltestingapi.MakeFlavorQuotas("three").Resource("example.com/gpu", "0").Obj(),
			).Obj(),
			flavorScanState: &workload.FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					{"example.com/gpu": sets.New[kueue.ResourceFlavorReference]("one", "two")},
				},
			},
			wantPendingFlavors: new(false),
			wantRepMode:        Fit,
			wantAssignment: Assignment{
				ZeroCountFlavorFallback: "Assigned flavor one to zero-count PodSets [worker] for resources [example.com/gpu] in ClusterQueue test-clusterqueue. " +
					"No considered flavor could satisfy one pod per PodSet: " +
					"insufficient quota for example.com/gpu in flavor one, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0), " +
					"insufficient quota for example.com/gpu in flavor three, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0), " +
					"insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0). " +
					"Review capacity and flavor constraints before scaling up.",
				PodSets: []PodSetAssignment{{
					Name:     "worker",
					Flavors:  ResourceAssignment{"example.com/gpu": {Name: "one", Mode: Fit}},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: "example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		"zero-count fallback does not request another retry while another PodSet waits": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker", 0).Request("example.com/gpu", "1").Obj(),
				*utiltestingapi.MakePodSet("active", 1).Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "0").Obj(),
				*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "0").Obj(),
				*utiltestingapi.MakeFlavorQuotas("three").Resource("example.com/gpu", "0").Obj(),
			).Obj(),
			flavorScanState: &workload.FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					{"example.com/gpu": sets.New[kueue.ResourceFlavorReference]("one")},
					{"example.com/gpu": nil},
				},
			},
			wantPendingFlavors: new(false),
			wantRepMode:        NoFit,
			wantAssignment: Assignment{
				ZeroCountFlavorFallback: "Assigned flavor one to zero-count PodSets [worker] for resources [example.com/gpu] in ClusterQueue test-clusterqueue. " +
					"No considered flavor could satisfy one pod per PodSet: " +
					"insufficient quota for example.com/gpu in flavor one, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0), " +
					"insufficient quota for example.com/gpu in flavor three, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0), " +
					"insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0). " +
					"Review capacity and flavor constraints before scaling up.",
				PodSets: []PodSetAssignment{{
					Name:     "worker",
					Flavors:  ResourceAssignment{"example.com/gpu": {Name: "one", Mode: Fit}},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}, {
					Name:     "active",
					Count:    1,
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					Status: *NewStatus(
						"insufficient quota for example.com/gpu in flavor one, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0)",
						"insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0)",
						"insufficient quota for example.com/gpu in flavor three, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0)",
					),
				}},
				NoFitReason: "ExceedsMaxQuota",
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: "example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		"zero-count fallback respects node affinity on retry": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker", 0).Request("example.com/gpu", "1").NodeSelector(map[string]string{"type": "two"}).Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "2").Obj(),
				*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "0").Obj(),
			).Obj(),
			flavorScanState: &workload.FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					{"example.com/gpu": sets.New[kueue.ResourceFlavorReference]("one")},
				},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				ZeroCountFlavorFallback: "Assigned flavor two to zero-count PodSets [worker] for resources [example.com/gpu] in ClusterQueue test-clusterqueue. " +
					"No considered flavor could satisfy one pod per PodSet: flavor one doesn't match node affinity, " +
					"insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0). " +
					"Review capacity and flavor constraints before scaling up.",
				PodSets: []PodSetAssignment{{
					Name:     "worker",
					Flavors:  ResourceAssignment{"example.com/gpu": {Name: "two", Mode: Fit}},
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("0")},
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: "example.com/gpu"}: resources.NewAmount(0),
				}}},
			},
		},
		"positive count continues without revisiting earlier flavors": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker", 1).Request("example.com/gpu", "1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("one").Resource("example.com/gpu", "2").Obj(),
				*utiltestingapi.MakeFlavorQuotas("two").Resource("example.com/gpu", "0").Obj(),
			).Obj(),
			flavorScanState: &workload.FlavorScanState{
				TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
					{"example.com/gpu": sets.New[kueue.ResourceFlavorReference]("one")},
				},
			},
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name:     "worker",
					Requests: corev1.ResourceList{"example.com/gpu": resource.MustParse("1")},
					Count:    1,
					Status:   *NewStatus("insufficient quota for example.com/gpu in flavor two, previously considered podsets requests (0) + current podset request (1) > maximum capacity (0)"),
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "ExceedsMaxQuota",
			},
		},
		"num pods fit": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourcePods, "3").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj(),

			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{

						corev1.ResourceCPU:  &FlavorAssignment{Name: "default", Mode: Fit},
						corev1.ResourcePods: &FlavorAssignment{Name: "default", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("3"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "default", Mode: Fit},
					},
					Count: 3,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourcePods}: resources.NewAmount(3),
					{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(3_000),
				}}},
			},
			wantRepMode: Fit,
		},
		"num pods don't fit": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourcePods, "2").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj(),

			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("3"),
					},
					Status: *NewStatus("insufficient quota for pods in flavor default, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "default",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for pods in flavor default, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)"},
							NoFitReason: "ExceedsMaxQuota",
						},
					},
					Count: 3,
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "ExceedsMaxQuota",
			},
		},
		"with reclaimable pods; reclaimablePods on": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wlReclaimablePods: []kueue.ReclaimablePod{
				{
					Name:  kueue.DefaultPodSetName,
					Count: 2,
				},
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourcePods, "3").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj(),
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{

						corev1.ResourceCPU:  &FlavorAssignment{Name: "default", Mode: Fit},
						corev1.ResourcePods: &FlavorAssignment{Name: "default", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("3"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "default", Mode: Fit},
					},
					Count: 3,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourcePods}: resources.NewAmount(3),
					{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(3_000),
				}}},
			},
			wantRepMode: Fit,
		},
		"with reclaimable pods; reclaimablePods off": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			wlReclaimablePods: []kueue.ReclaimablePod{
				{
					Name:  kueue.DefaultPodSetName,
					Count: 2,
				},
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourcePods, "5").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj(),
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{

						corev1.ResourceCPU:  &FlavorAssignment{Name: "default", Mode: Fit},
						corev1.ResourcePods: &FlavorAssignment{Name: "default", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("5"),
						corev1.ResourcePods: resource.MustParse("5"),
					},
					Count: 5,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "default", Resource: corev1.ResourcePods}: resources.NewAmount(5),
					{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(5_000),
				}}},
			},
			wantRepMode: Fit,
			featureGates: map[featuregate.Feature]bool{
				features.ReclaimablePods: false,
			}},
		"preempt before try next flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "9").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.MayStopSearch, WhenCanPreempt: kueue.MayStopSearch}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourcePods, "10").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourcePods, "10").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:  {Name: "one", Mode: Preempt, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						corev1.ResourcePods: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("1"),
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 1 more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 1 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: "cpu"}:  resources.NewAmount(9_000),
					{Flavor: "one", Resource: "pods"}: resources.NewAmount(1),
				}}},
			},
		},
		"preempt before try next flavor; using WhenCanBorrow=MayStopSearch,WhenCanPreempt=MayStopSearch": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "9").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.MayStopSearch, WhenCanPreempt: kueue.MayStopSearch}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourcePods, "10").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourcePods, "10").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:  {Name: "one", Mode: Preempt, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						corev1.ResourcePods: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("1"),
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 1 more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 1 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: "cpu"}:  resources.NewAmount(9_000),
					{Flavor: "one", Resource: "pods"}: resources.NewAmount(1),
				}}},
			},
		},
		"preempt try next flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "9").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourcePods, "10").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourcePods, "10").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:  {Name: "two", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("two")},
						corev1.ResourcePods: {Name: "two", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("two")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("1"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 1 more needed"},
						},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: "cpu"}:  resources.NewAmount(9_000),
					{Flavor: "two", Resource: "pods"}: resources.NewAmount(1),
				}}},
			},
		},
		"borrow try next flavor, found the first flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "9").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.TryNextFlavor, WhenCanPreempt: kueue.TryNextFlavor}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourcePods, "10").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("10").BorrowingLimit("1").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourcePods, "10").
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				Borrowing: 1,
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:  {Name: "one", Mode: Fit},
						corev1.ResourcePods: {Name: "one", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("1"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "one", Mode: Fit, Borrow: 1},
						{
							Flavor:      "two",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for cpu in flavor two, previously considered podsets requests (0) + current podset request (9) > maximum capacity (1)"},
							NoFitReason: "ExceedsMaxQuota",
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}:  resources.NewAmount(9_000),
					{Flavor: "one", Resource: corev1.ResourcePods}: resources.NewAmount(1),
				}}},
			},
		},
		"borrow try next flavor, found the second flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "9").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.TryNextFlavor, WhenCanPreempt: kueue.TryNextFlavor}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourcePods, "10").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("10").BorrowingLimit("1").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourcePods, "10").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},

			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:  {Name: "two", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("two")},
						corev1.ResourcePods: {Name: "two", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("two")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("1"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "one", Mode: Fit, Borrow: 1},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}:  resources.NewAmount(9_000),
					{Flavor: "two", Resource: corev1.ResourcePods}: resources.NewAmount(1),
				}}},
			},
		},
		"borrow before try next flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "9").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourcePods, "10").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("10").BorrowingLimit("1").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourcePods, "10").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				Borrowing: 1,
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:  {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						corev1.ResourcePods: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("1"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "one", Mode: Fit, Borrow: 1},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: "cpu"}:  resources.NewAmount(9_000),
					{Flavor: "one", Resource: "pods"}: resources.NewAmount(1),
				}}},
			},
		},
		"when borrowing while preemption is needed for flavor one; WhenCanBorrow=MayStopSearch": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
					},
				}).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.MayStopSearch,
					WhenCanPreempt: kueue.MayStopSearch,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("12").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).Cohort("test-cohort").Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.Preempt, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				Borrowing: 1,
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 10 more needed"),
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("12"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 10 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(12_000),
				}}},
			},
		},
		"when borrowing while preemption is needed for flavor one; WhenCanBorrow=MayStopSearch,WhenCanPreempt=MayStopSearch": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
					},
				}).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.MayStopSearch,
					WhenCanPreempt: kueue.MayStopSearch,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("12").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).Cohort("test-cohort").Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.Preempt, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				Borrowing: 1,
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 10 more needed"),
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("12"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 10 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(12_000),
				}}},
			},
		},
		"when borrowing while preemption is needed for flavor one, no borrowingLimit; WhenCanBorrow=MayStopSearch": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
					},
				}).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.MayStopSearch,
					WhenCanPreempt: kueue.MayStopSearch,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "0").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).Cohort("test-cohort").Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.Preempt, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				Borrowing: 1,
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 10 more needed"),
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("12"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 10 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(12_000),
				}}},
			},
		},
		"when borrowing while preemption is needed for flavor one, no borrowingLimit; WhenCanBorrow=MayStopSearch,WhenCanPreempt=MayStopSearch": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
					},
				}).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.MayStopSearch,
					WhenCanPreempt: kueue.MayStopSearch,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "0").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).Cohort("test-cohort").Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.Preempt, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				Borrowing: 1,
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 10 more needed"),
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("12"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 10 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(12_000),
				}}},
			},
		},
		"when borrowing while preemption is needed for flavor one; WhenCanBorrow=TryNextFlavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
					},
				}).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.TryNextFlavor,
					WhenCanPreempt: kueue.MayStopSearch,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("12").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "two", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("two")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("12"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "one", Mode: Fit, Borrow: 1},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(12_000),
				}}},
			},
		},
		"when borrowing while preemption is needed for flavor one; WhenCanBorrow=TryNextFlavor,WhenCanPreempt=MayStopSearch": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
					},
				}).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.TryNextFlavor,
					WhenCanPreempt: kueue.MayStopSearch,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("12").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "two", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("two")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("12"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "one", Mode: Fit, Borrow: 1},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(12_000),
				}}},
			},
		},
		"when borrowing while preemption is needed, but borrowingLimit exceeds the quota available in the cohort": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
					},
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("12").Append().
						Obj(),
				).Cohort("test-cohort").Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "11").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
			},
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				PodSets: []PodSetAssignment{
					{
						Name:   kueue.DefaultPodSetName,
						Status: *NewStatus("insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (12) > maximum capacity (11)"),
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("12"),
						},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:      "one",
								Mode:        NoFit,
								Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (12) > maximum capacity (11)"},
								NoFitReason: "ExceedsMaxQuota",
							},
						},
						Count: 1,
					},
				},
				NoFitReason: "ExceedsMaxQuota",
			},
		},
		"lend try next flavor, found the second flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "9").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanBorrow:  kueue.TryNextFlavor,
					WhenCanPreempt: kueue.TryNextFlavor},
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourcePods, "10").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("10").LendingLimit("1").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourcePods, "10").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("10").LendingLimit("0").Append().
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:  {Name: "two", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("two")},
						corev1.ResourcePods: {Name: "two", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("two")},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("1"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "one", Mode: Fit, Borrow: 1},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}:  resources.NewAmount(9_000),
					{Flavor: "two", Resource: corev1.ResourcePods}: resources.NewAmount(1),
				}}},
			},
		},
		"lend try next flavor, found the first flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "9").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.TryNextFlavor, WhenCanPreempt: kueue.TryNextFlavor}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourcePods, "10").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("10").LendingLimit("1").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourcePods, "10").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("1").LendingLimit("0").Append().
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "1").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:  {Name: "one", Mode: Fit},
						corev1.ResourcePods: {Name: "one", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("1"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{Flavor: "one", Mode: Fit, Borrow: 1},

						{
							Flavor:      "two",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for cpu in flavor two, previously considered podsets requests (0) + current podset request (9) > maximum capacity (1)"},
							NoFitReason: "ExceedsMaxQuota",
						},
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}:  resources.NewAmount(9_000),
					{Flavor: "one", Resource: corev1.ResourcePods}: resources.NewAmount(1),
				}}},
			},
		},
		"cannot preempt in cohort (oracle returns None) for the first flavor, tries the second flavor (which fits)": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.MayStopSearch, WhenCanPreempt: kueue.MayStopSearch}).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
					},
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("2").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("2").Append().
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("2").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("2").Append().
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 0},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.NoCandidates),
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 2 more needed"},
						},
						{Flavor: "two", Mode: Fit, Borrow: 1},
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				}}},
			},
		},
		"cannot preempt in cohort (oracle returns None) for the first flavor, tries the second flavor (which fits); using deprecated WhenCanBorrow=MayStopSearch,WhenCanPreempt=MayStopSearch": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.MayStopSearch, WhenCanPreempt: kueue.MayStopSearch}).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
					},
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("2").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("2").Append().
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("2").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("2").Append().
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 0},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.NoCandidates),
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 2 more needed"},
						},
						{Flavor: "two", Mode: Fit, Borrow: 1},
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				}}},
			},
		},
		"preemption requiring borrowing is not attempted when the ClusterQueue doesn't allow it": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("2").Append().
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("2").Append().
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				PodSets: []PodSetAssignment{
					{
						Name:   kueue.DefaultPodSetName,
						Status: *NewStatus("insufficient unused quota for cpu in flavor one, 2 more needed"),
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
						Count: 1,
					},
				},
				NoFitReason: "WaitingForQuota",
			},
		},
		"ClusterQueue referencing a PreemptionConfig and borrowWithinCohort Never may preempt while borrowing": {
			featureGates: map[featuregate.Feature]bool{
				features.ConfigurablePreemptions: true,
			},
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Annotation(kueuealpha.PreemptionConfigNameAnnotation, "test-preemption-config").
				Preemption(kueue.ClusterQueuePreemption{
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyNever,
					},
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("2").Append().
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("2").Append().
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			// The int is the height of the lowest cohort subtree that fits the request
			// after preemption, as returned by FindHeightOfLowestSubtreeThatFits: 0
			// means the ClusterQueue fits it on its own nominal quota, anything greater
			// means it only fits by borrowing from an ancestor. Here it is 1 because
			// the ClusterQueue has no nominal quota of its own, so the 2 CPU can only
			// come from test-cohort. That is what makes this case exercise the
			// borrowing relaxation granted by the PreemptionConfig.
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.Reclaim, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("2"),
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 2 more needed"),
					Count:  1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				}}},
			},
		},
		"ClusterQueue referencing a PreemptionConfig and borrowWithinCohort Never may not preempt while borrowing when ConfigurablePreemptions is disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.ConfigurablePreemptions: false,
			},
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Annotation(kueuealpha.PreemptionConfigNameAnnotation, "test-preemption-config").
				Preemption(kueue.ClusterQueuePreemption{
					BorrowWithinCohort: &kueue.BorrowWithinCohort{
						Policy: kueue.BorrowWithinCohortPolicyNever,
					},
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("2").Append().
						Obj(),
				).Cohort("test-cohort").
				Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("2").Append().
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				PodSets: []PodSetAssignment{
					{
						Name:   kueue.DefaultPodSetName,
						Status: *NewStatus("insufficient unused quota for cpu in flavor one, 2 more needed"),
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
						Count: 1,
					},
				},
				NoFitReason: "WaitingForQuota",
			},
		},
		"quota exhausted, but can preempt in cohort and ClusterQueue": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "9").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourcePods, "10").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("10").LendingLimit("0").Append().
						Obj(),
				).Cohort("test-cohort").Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourcePods, "0").
						Resource(corev1.ResourceCPU, "0").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.Preempt, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:  {Name: "one", Mode: Preempt},
						corev1.ResourcePods: {Name: "one", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("9"),
						corev1.ResourcePods: resource.MustParse("1"),
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 1 more needed"),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 1 more needed"},
						},
					},
					Count: 1,
				}},
				Borrowing: 1,
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}:  resources.NewAmount(9_000),
					{Flavor: "one", Resource: corev1.ResourcePods}: resources.NewAmount(1),
				}}},
			},
		},
		"when borrowing while preemption is needed for flavor one, fair sharing enabled, reclaimWithinCohort=Any": {
			enableFairSharing: true,
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.MayStopSearch, WhenCanPreempt: kueue.MayStopSearch}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "0").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).Cohort("test-cohort").Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.Preempt, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				Borrowing: 1,
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 10 more needed"),
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("12"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 10 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(12_000),
				}}},
			},
		},
		"when borrowing while preemption is needed for flavor one, fair sharing enabled, reclaimWithinCohort=Any; using deprecated WhenCanBorrow=MayStopSearch,WhenCanPreempt=MayStopSearch": {
			enableFairSharing: true,
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.MayStopSearch, WhenCanPreempt: kueue.MayStopSearch}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "0").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).Cohort("test-cohort").Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.Preempt, 1},
			},
			wantRepMode: Preempt,
			wantAssignment: Assignment{
				Borrowing: 1,
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "one", Mode: Preempt, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
					},
					Status: *NewStatus("insufficient unused quota for cpu in flavor one, 10 more needed"),
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("12"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:                "one",
							Mode:                  Preempt,
							PreemptionPossibility: new(policy.Preempt),
							Borrow:                1,
							Reasons:               []string{"insufficient unused quota for cpu in flavor one, 10 more needed"},
						},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(12_000),
				}}},
			},
		},
		"when borrowing while preemption is needed for flavor one, fair sharing enabled, reclaimWithinCohort=Never": {
			enableFairSharing: true,
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyNever}).
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.MayStopSearch, WhenCanPreempt: kueue.MayStopSearch}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "0").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).Cohort("test-cohort").Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 0},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("12"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Borrow:      1,
							Reasons:     []string{"insufficient unused quota for cpu in flavor one, 10 more needed"},
							NoFitReason: "WaitingForQuota",
						},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(12_000),
				}}},
			},
		},
		"when borrowing while preemption is needed for flavor one, fair sharing enabled, reclaimWithinCohort=Never; using deprecated WhenCanBorrow=MayStopSearch,WhenCanPreempt=MayStopSearch": {
			enableFairSharing: true,
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyNever}).
				FlavorFungibility(kueue.FlavorFungibility{WhenCanBorrow: kueue.MayStopSearch, WhenCanPreempt: kueue.MayStopSearch}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "0").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).Cohort("test-cohort").Obj(),
			secondaryClusterQueue: utiltestingapi.MakeClusterQueue("test-secondary-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "12").
						Obj(),
				).
				Cohort("test-cohort").
				Obj(),
			secondaryClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 0},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("12"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Borrow:      1,
							Reasons:     []string{"insufficient unused quota for cpu in flavor one, 10 more needed"},
							NoFitReason: "WaitingForQuota",
						},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(12_000),
				}}},
			},
		},
		"workload slice preemption fits in the original workload resource flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "3").
					Request(corev1.ResourceMemory, "10Mi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "3").
						Resource(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "2Gi").
						Obj(),
				).
				Obj(),
			preemptWorkloadSlice: &workload.Info{
				TotalRequests: []workload.PodSetResources{
					{
						Name:  "main",
						Count: 1,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
							corev1.ResourceCPU:    2000,
							corev1.ResourceMemory: 10 * utiltesting.Mi,
						}),
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU:    "two",
							corev1.ResourceMemory: "two",
						},
					},
				},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "two", Mode: Fit},
						corev1.ResourceMemory: {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("3"),
						corev1.ResourceMemory: resource.MustParse("10Mi"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor: "one",
							Mode:   NoFit,
							Reasons: []string{
								"could not assign one flavor since the original workload is assigned: two",
							},
							NoFitReason: "NoMatchingFlavor",
						},
						{Flavor: "two", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}:    resources.NewAmount(1_000),
					{Flavor: "two", Resource: corev1.ResourceMemory}: resources.NewAmount(0),
				}}},
			},
		},
		"workload slice replacement with a non-adjacent PodSet group": {
			// The replaced slice's requests come from its admission, which lists grouped PodSets together.
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).Request(corev1.ResourceCPU, "1").PodSetGroup("g").Obj(),
				*utiltestingapi.MakePodSet("other", 1).Request(corev1.ResourceMemory, "1Gi").Obj(),
				*utiltestingapi.MakePodSet("worker", 5).Request(corev1.ResourceCPU, "1").PodSetGroup("g").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("one").
					Resource(corev1.ResourceCPU, "3").
					Resource(corev1.ResourceMemory, "100Gi").
					Obj()).
				Obj(),
			preemptWorkloadSlice: &workload.Info{
				TotalRequests: []workload.PodSetResources{
					{
						Name:     "leader",
						Count:    1,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
						Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "one"},
					},
					{
						Name:     "worker",
						Count:    3,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 3000}),
						Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "one"},
					},
					{
						Name:     "other",
						Count:    1,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceMemory: utiltesting.Gi}),
						Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceMemory: "one"},
					},
				},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name:                     "leader",
						Flavors:                  ResourceAssignment{corev1.ResourceCPU: {Name: "one", Mode: Fit}},
						Requests:                 corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{{Flavor: "one", Mode: Fit}},
						Count:                    1,
					},
					{
						Name:                     "worker",
						Flavors:                  ResourceAssignment{corev1.ResourceCPU: {Name: "one", Mode: Fit}},
						Requests:                 corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5")},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{{Flavor: "one", Mode: Fit}},
						Count:                    5,
					},
					{
						Name:                     "other",
						Flavors:                  ResourceAssignment{corev1.ResourceMemory: {Name: "one", Mode: Fit}},
						Requests:                 corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{{Flavor: "one", Mode: Fit}},
						Count:                    1,
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourceCPU}:    resources.NewAmount(2_000),
					{Flavor: "one", Resource: corev1.ResourceMemory}: resources.NewAmount(0),
				}}},
			},
		},
		"workload slice replacement fits when growing PodSet precedes shrinking PodSet": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("head", 1).Obj(),
				*utiltestingapi.MakePodSet("workers-b", 5).Obj(),
				*utiltestingapi.MakePodSet("workers-a", 1).Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("one").
					Resource(corev1.ResourcePods, "7").
					Obj()).
				Obj(),
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourcePods}: resources.NewAmount(7),
			},
			preemptWorkloadSlice: &workload.Info{
				TotalRequests: []workload.PodSetResources{
					{
						Name:     "head",
						Count:    1,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourcePods: 1}),
						Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourcePods: "one"},
					},
					{
						Name:     "workers-b",
						Count:    2,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourcePods: 2}),
						Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourcePods: "one"},
					},
					{
						Name:     "workers-a",
						Count:    4,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourcePods: 4}),
						Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourcePods: "one"},
					},
				},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name:                     "head",
						Flavors:                  ResourceAssignment{corev1.ResourcePods: {Name: "one", Mode: Fit}},
						Requests:                 corev1.ResourceList{corev1.ResourcePods: resource.MustParse("1")},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{{Flavor: "one", Mode: Fit}},
						Count:                    1,
					},
					{
						Name:                     "workers-b",
						Flavors:                  ResourceAssignment{corev1.ResourcePods: {Name: "one", Mode: Fit}},
						Requests:                 corev1.ResourceList{corev1.ResourcePods: resource.MustParse("5")},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{{Flavor: "one", Mode: Fit}},
						Count:                    5,
					},
					{
						Name:                     "workers-a",
						Flavors:                  ResourceAssignment{corev1.ResourcePods: {Name: "one", Mode: Fit}},
						Requests:                 corev1.ResourceList{corev1.ResourcePods: resource.MustParse("1")},
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{{Flavor: "one", Mode: Fit}},
						Count:                    1,
					},
				},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "one", Resource: corev1.ResourcePods}: resources.NewAmount(0),
				}}},
			},
		},
		"workload slice preemption does not fit in the original workload resource flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "3").
					Request(corev1.ResourceMemory, "10Mi").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "500m"). // <-- does not fit after scale-up.
						Resource(corev1.ResourceMemory, "1Gi").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "2Gi").
						Obj(),
				).
				Obj(),
			preemptWorkloadSlice: &workload.Info{
				TotalRequests: []workload.PodSetResources{
					{
						Name:  "main",
						Count: 1,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
							corev1.ResourceCPU:    2000,
							corev1.ResourceMemory: 10 * utiltesting.Mi,
						}),
						Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
							corev1.ResourceCPU:    "one",
							corev1.ResourceMemory: "one",
						},
					},
				},
			},
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("3"),
						corev1.ResourceMemory: resource.MustParse("10Mi"),
					},
					Count: 1,
					Status: *NewStatus(
						"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (1) > maximum capacity (500m)",
						"could not assign two flavor since the original workload is assigned: one",
						"could not assign two flavor since the original workload is assigned: one",
					),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (1) > maximum capacity (500m)"},
							NoFitReason: "ExceedsMaxQuota",
						},
						{
							Flavor:      "two",
							Mode:        NoFit,
							Reasons:     []string{"could not assign two flavor since the original workload is assigned: one"},
							NoFitReason: "NoMatchingFlavor",
						},
					},
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "ExceedsMaxQuota",
			},
		},
		"workload slice replacing a zero-count PodSet may change resource flavor": {
			// The replaced slice was scaled to zero on flavor "one"; nothing runs there,
			// so the scale-up is free to fall through to flavor "two" when "one" is full.
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesFlavorChangeFromZero: true,
			},
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				Obj(),
			preemptWorkloadSlice: &workload.Info{
				TotalRequests: []workload.PodSetResources{
					{
						Name:     "main",
						Count:    0,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 0}),
						Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "one"},
					},
				},
			},
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "two", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("3"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)"},
							NoFitReason: "ExceedsMaxQuota",
						},
						{Flavor: "two", Mode: Fit},
					},
					Count: 3,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
				}}},
			},
		},
		"workload slice replacing a zero-count PodSet keeps resource flavor when gate is disabled": {
			// Same scenario, but without ElasticJobsViaWorkloadSlicesFlavorChangeFromZero
			// the replacement slice stays pinned to flavor "one" and does not fit.
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesFlavorChangeFromZero: false,
			},
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).
				Obj(),
			preemptWorkloadSlice: &workload.Info{
				TotalRequests: []workload.PodSetResources{
					{
						Name:     "main",
						Count:    0,
						Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 0}),
						Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "one"},
					},
				},
			},
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("3"),
					},
					Count: 3,
					Status: *NewStatus(
						"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)",
						"could not assign two flavor since the original workload is assigned: one",
					),
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "one",
							Mode:        NoFit,
							Reasons:     []string{"insufficient quota for cpu in flavor one, previously considered podsets requests (0) + current podset request (3) > maximum capacity (2)"},
							NoFitReason: "ExceedsMaxQuota",
						},
						{
							Flavor:      "two",
							Mode:        NoFit,
							Reasons:     []string{"could not assign two flavor since the original workload is assigned: one"},
							NoFitReason: "NoMatchingFlavor",
						},
					},
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "ExceedsMaxQuota",
			},
		},
		"multi-podset, one fits and another fails, fitting podset attempts skipped in resolveNoFitReason": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("fitting-podset", 1).
					Request(corev1.ResourceCPU, "1").
					NodeSelector(map[string]string{"type": "one"}).
					Obj(),
				*utiltestingapi.MakePodSet("blocking-podset", 1).
					Request(corev1.ResourceCPU, "5").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
				).Obj(),
			wantRepMode: NoFit,
			wantAssignment: Assignment{
				NoFitReason: "ExceedsMaxQuota",
				PodSets: []PodSetAssignment{
					{
						Name: "fitting-podset",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "one", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("one")},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
						Count: 1,
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor: "one",
								Mode:   Fit,
							},
							{
								Flavor:      "two",
								Mode:        NoFit,
								NoFitReason: "NoMatchingFlavor",
							},
						},
					},
					{
						Name: "blocking-podset",
						Status: Status{
							reasons: []string{
								"insufficient quota for cpu in flavor one, previously considered podsets requests (1) + current podset request (5) > maximum capacity (2)",
								"insufficient quota for cpu in flavor two, previously considered podsets requests (0) + current podset request (5) > maximum capacity (2)",
							},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("5"),
						},
						Count: 1,
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
							{
								Flavor:      "one",
								Mode:        NoFit,
								Borrow:      0,
								NoFitReason: "ExceedsMaxQuota",
								Reasons: []string{
									"insufficient quota for cpu in flavor one, previously considered podsets requests (1) + current podset request (5) > maximum capacity (2)",
								},
							},
							{
								Flavor:      "two",
								Mode:        NoFit,
								Borrow:      0,
								NoFitReason: "ExceedsMaxQuota",
								Reasons: []string{
									"insufficient quota for cpu in flavor two, previously considered podsets requests (0) + current podset request (5) > maximum capacity (2)",
								},
							},
						},
					},
				},
				Usage: workload.Usage{
					Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
						{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(1000),
					}},
				},
			},
		},
	}
	for name, tc := range cases {
		for _, unadmittedWorkloadsObservabilityEnabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/gate_%t", name, unadmittedWorkloadsObservabilityEnabled), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.UnadmittedWorkloadsObservability, unadmittedWorkloadsObservabilityEnabled)
				ctx, log := utiltesting.ContextWithLog(t)
				for fg, val := range tc.featureGates {
					features.SetFeatureGateDuringTest(t, fg, val)
				}
				wlInfo := workload.NewInfo(log, &kueue.Workload{
					Spec: kueue.WorkloadSpec{
						PodSets: tc.wlPods,
					},
					Status: kueue.WorkloadStatus{
						ReclaimablePods: tc.wlReclaimablePods,
					},
				}, tc.infoOptions...)
				wlInfo.FlavorScanState = tc.flavorScanState

				// cmp only compares up to len, so a write into spare capacity is invisible to a Workload diff.
				tolerationsBefore := make([][]corev1.Toleration, len(tc.wlPods))
				for i := range tc.wlPods {
					ts := tc.wlPods[i].Template.Spec.Tolerations
					tolerationsBefore[i] = slices.Clone(ts[:cap(ts)])
				}

				cache := schdcache.New(utiltesting.NewFakeClient())
				if err := cache.AddClusterQueue(ctx, &tc.clusterQueue); err != nil {
					t.Fatalf("Failed to add CQ to cache")
				}
				if tc.secondaryClusterQueue != nil {
					if err := cache.AddClusterQueue(ctx, tc.secondaryClusterQueue); err != nil {
						t.Fatalf("Failed to add secondary CQ to cache")
					}
				}
				for _, rf := range resourceFlavors {
					cache.AddOrUpdateResourceFlavor(log, rf)
				}
				if tc.topologies != nil {
					for _, topology := range tc.topologies {
						cache.AddOrUpdateTopology(log, topology)
					}
				}

				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort(tc.clusterQueue.Spec.CohortName).Obj()); err != nil {
					t.Fatalf("Failed to create a cohort")
				}

				snapshot, err := cache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("unexpected error while building snapshot: %v", err)
				}
				clusterQueue := snapshot.ClusterQueue(kueue.ClusterQueueReference(tc.clusterQueue.Name))

				if clusterQueue == nil {
					t.Fatalf("Failed to create CQ snapshot")
				}
				if tc.clusterQueueUsage != nil {
					clusterQueue.AddUsage(workload.Usage{Quota: workload.ResourceUsage{Assigned: tc.clusterQueueUsage}})
				}

				if tc.secondaryClusterQueue != nil {
					secondaryClusterQueue := snapshot.ClusterQueue(kueue.ClusterQueueReference(tc.secondaryClusterQueue.Name))
					if secondaryClusterQueue == nil {
						t.Fatalf("Failed to create secondary CQ snapshot")
					}
					secondaryClusterQueue.AddUsage(workload.Usage{Quota: workload.ResourceUsage{Assigned: tc.secondaryClusterQueueUsage}})
				}

				flvAssigner := New(
					wlInfo,
					clusterQueue,
					resourceFlavors,
					tc.enableFairSharing,
					&testOracle{simulationResult: tc.simulationResult},
					tc.preemptWorkloadSlice,
					configapi.QuotaCheckBlockUndeclared,
					resources.NewResourceFormatter(),
					0,
				)
				assignment := flvAssigner.AssignFlavors(ctx, log, tc.counts)
				if repMode := assignment.RepresentativeMode(); repMode != tc.wantRepMode {
					t.Errorf("e.assignFlavors(_).RepresentativeMode()=%s, want %s", repMode, tc.wantRepMode)
				}

				if tc.wantPendingFlavors != nil {
					if got := assignment.FlavorScanState.PendingFlavors(); got != *tc.wantPendingFlavors {
						t.Errorf("PendingFlavors() = %t, want %t", got, *tc.wantPendingFlavors)
					}
				}

				var cmpOpts []cmp.Option
				if !unadmittedWorkloadsObservabilityEnabled {
					cmpOpts = append(cmpOpts, cmpopts.IgnoreFields(Assignment{}, "NoFitReason"))
					cmpOpts = append(cmpOpts, cmpopts.IgnoreFields(FlavorAssignmentAttempt{}, "NoFitReason"))
				}

				if diff := cmp.Diff(tc.wantAssignment, assignment,
					append(cmpOpts,
						cmpopts.EquateEmpty(),
						cmpopts.IgnoreUnexported(Assignment{}, FlavorAssignment{}),
						statusComparer, cmpopts.IgnoreFields(Assignment{}, "FlavorScanState"),
						cmpopts.IgnoreFields(PodSetAssignment{}, "FlavorAssignmentAttempts"),
					)...,
				); diff != "" {
					t.Errorf("Unexpected assignment (-want,+got):\n%s", diff)
				}

				flexAssertConsidered(t, tc.wantAssignment, assignment, cmpOpts...)

				for i := range tc.wlPods {
					ts := tc.wlPods[i].Template.Spec.Tolerations
					if diff := cmp.Diff(tolerationsBefore[i], ts[:cap(ts)]); diff != "" {
						t.Errorf("AssignFlavors wrote into the tolerations of PodSet %d (-before,+after):\n%s", i, diff)
					}
				}
			})
		}
	}
}

// withSpareTolerationCapacity leaves room past len in the PodSet's tolerations,
// where an append to them would write without reallocating.
func withSpareTolerationCapacity(ps kueue.PodSet) kueue.PodSet {
	ps.Template.Spec.Tolerations = slices.Grow(ps.Template.Spec.Tolerations, 1)
	return ps
}

// A Workload that already holds quota keeps the flavors it was admitted with,
// even when they disagree on a node label key. The scheduler re-evaluates a
// reserved Workload on the TAS node replacement path, and rejecting it there
// would evict it even when a healthy replacement node is available.
func TestAssignFlavorsKeepsReservedAssignmentWithConflictingFlavors(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.FailAdmissionOnConflictingFlavorLabels, true)
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	ctx, log := utiltesting.ContextWithLog(t)

	resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"label-x-a":  utiltestingapi.MakeResourceFlavor("label-x-a").NodeLabel("x", "a").Obj(),
		"label-xy-b": utiltestingapi.MakeResourceFlavor("label-xy-b").NodeLabel("x", "b").NodeLabel("y", "k").Obj(),
	}
	clusterQueue := utiltestingapi.MakeClusterQueue("test-clusterqueue").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("label-x-a").
				Resource(corev1.ResourceCPU, "4").
				Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("label-xy-b").
				Resource(corev1.ResourceMemory, "4Mi").
				Obj(),
		).
		Obj()
	wl := utiltestingapi.MakeWorkload("wl", "ns").
		PodSets(
			*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
				Request(corev1.ResourceCPU, "1").
				Request(corev1.ResourceMemory, "1Mi").
				Obj(),
		).
		Admission(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(clusterQueue.Name)).
			PodSets(
				utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "label-x-a", "1").
					Assignment(corev1.ResourceMemory, "label-xy-b", "1Mi").
					Count(1).
					Obj(),
			).
			Obj()).
		Obj()
	wlInfo := workload.NewInfo(log, wl)

	cache := schdcache.New(utiltesting.NewFakeClient())
	if err := cache.AddClusterQueue(ctx, clusterQueue); err != nil {
		t.Fatalf("Failed to add CQ to cache: %v", err)
	}
	for _, flavor := range resourceFlavors {
		cache.AddOrUpdateResourceFlavor(log, flavor)
	}
	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Failed to build cache snapshot: %v", err)
	}
	cq := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))
	if cq == nil {
		t.Fatal("Failed to get CQ snapshot")
	}

	assigner := New(
		wlInfo,
		cq,
		resourceFlavors,
		false,
		&testOracle{},
		nil,
		configapi.QuotaCheckBlockUndeclared,
		resources.NewResourceFormatter(),
		0,
	)
	assignment := assigner.AssignFlavors(ctx, log, nil)
	if got := assignment.RepresentativeMode(); got != Fit {
		t.Fatalf("RepresentativeMode() = %s, want %s", got, Fit)
	}
	gotFlavors := assignment.PodSets[0].Flavors
	if got := gotFlavors[corev1.ResourceCPU].Name; got != "label-x-a" {
		t.Errorf("CPU flavor = %s, want label-x-a", got)
	}
	if got := gotFlavors[corev1.ResourceMemory].Name; got != "label-xy-b" {
		t.Errorf("memory flavor = %s, want label-xy-b", got)
	}
}

func TestAssignFlavors_ReclaimBeforePriorityPreemption(t *testing.T) {
	type rfMap = map[corev1.ResourceName]kueue.ResourceFlavorReference
	cases := map[string]struct {
		workloadRequests       *utiltestingapi.PodSetWrapper
		testClusterQueueUsage  resources.FlavorResourceQuantities
		otherClusterQueueUsage resources.FlavorResourceQuantities
		flavorFungibility      *kueue.FlavorFungibility
		wantMode               FlavorAssignmentMode
		wantAssigment          rfMap
		simulationResult       map[resources.FlavorResource]simulationResultForFlavor
	}{
		"Select first flavor which fits": {
			workloadRequests: utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("gpu", "10"),
			testClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "uno", Resource: "gpu"}: resources.NewAmount(1),
			},
			otherClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "due", Resource: "gpu"}: resources.NewAmount(1),
			},
			wantMode:      Fit,
			wantAssigment: rfMap{"gpu": "tre"},
		},
		"Select first flavor where gpu reclamation is possible": {
			workloadRequests: utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("gpu", "10"),
			testClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "uno", Resource: "gpu"}: resources.NewAmount(1),
			},
			otherClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "due", Resource: "gpu"}: resources.NewAmount(1),
				{Flavor: "tre", Resource: "gpu"}: resources.NewAmount(1),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "uno", Resource: "gpu"}: {policy.Preempt, 0},
				{Flavor: "due", Resource: "gpu"}: {policy.Reclaim, 0},
			},
			wantMode:      Preempt,
			wantAssigment: rfMap{"gpu": "due"},
		},
		"Select first flavor when flavor fungibility is disabled": {
			workloadRequests: utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("gpu", "10"),
			testClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "uno", Resource: "gpu"}: resources.NewAmount(1),
			},
			otherClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "due", Resource: "gpu"}: resources.NewAmount(1),
				{Flavor: "tre", Resource: "gpu"}: resources.NewAmount(1),
			},
			flavorFungibility: &kueue.FlavorFungibility{
				WhenCanPreempt: kueue.MayStopSearch,
			},
			wantMode:      Preempt,
			wantAssigment: rfMap{"gpu": "uno"},
		},
		"Select first flavor when flavor fungibility is disabled; using deprecated WhenCanPreempt=MayStopSearch": {
			workloadRequests: utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("gpu", "10"),
			testClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "uno", Resource: "gpu"}: resources.NewAmount(1),
			},
			otherClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "due", Resource: "gpu"}: resources.NewAmount(1),
				{Flavor: "tre", Resource: "gpu"}: resources.NewAmount(1),
			},
			flavorFungibility: &kueue.FlavorFungibility{
				WhenCanPreempt: kueue.MayStopSearch,
			},
			wantMode:      Preempt,
			wantAssigment: rfMap{"gpu": "uno"},
		},
		"Select first flavor where priority based preemption is possible": {
			workloadRequests: utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("gpu", "10"),
			testClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "uno", Resource: "gpu"}: resources.NewAmount(1),
				{Flavor: "due", Resource: "gpu"}: resources.NewAmount(1),
				{Flavor: "tre", Resource: "gpu"}: resources.NewAmount(1),
			},
			wantMode:      Preempt,
			wantAssigment: rfMap{"gpu": "uno"},
		},
		"Select second flavor where gpu reclamation is possible, as compute Fits": {
			workloadRequests: utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request("gpu", "10").Request("compute", "10"),
			testClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "uno", Resource: "gpu"}:     resources.NewAmount(1),
				{Flavor: "uno", Resource: "compute"}: resources.NewAmount(1),
				{Flavor: "due", Resource: "compute"}: resources.NewAmount(1),
			},
			otherClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "due", Resource: "gpu"}: resources.NewAmount(1),
				{Flavor: "tre", Resource: "gpu"}: resources.NewAmount(1),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "uno", Resource: "gpu"}: {policy.Preempt, 0},
				{Flavor: "due", Resource: "gpu"}: {policy.Reclaim, 0},
				{Flavor: "tre", Resource: "gpu"}: {policy.Reclaim, 0},
			},
			wantMode:      Preempt,
			wantAssigment: rfMap{"gpu": "tre", "compute": "tre"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			log := testr.NewWithOptions(t, testr.Options{Verbosity: 2})
			resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
				"uno": utiltestingapi.MakeResourceFlavor("uno").Obj(),
				"due": utiltestingapi.MakeResourceFlavor("due").Obj(),
				"tre": utiltestingapi.MakeResourceFlavor("tre").Obj(),
			}
			testCq := *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Cohort("cohort").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
				}).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanPreempt: kueue.TryNextFlavor,
				}).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("uno").Resource("compute", "10").Resource("gpu", "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("due").Resource("compute", "10").Resource("gpu", "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("tre").Resource("compute", "10").Resource("gpu", "10").Obj(),
				).Obj()
			otherCq := *utiltestingapi.MakeClusterQueue("other-clusterqueue").
				Cohort("cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("uno").Resource("compute", "0").Resource("gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("due").Resource("compute", "0").Resource("gpu", "0").Obj(),
					*utiltestingapi.MakeFlavorQuotas("tre").Resource("compute", "0").Resource("gpu", "0").Obj(),
				).Obj()

			wlInfo := workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						tc.workloadRequests.PodSet,
					},
				},
			})

			if tc.flavorFungibility != nil {
				testCq.Spec.FlavorFungibility = tc.flavorFungibility
			}

			cache := schdcache.New(utiltesting.NewFakeClient())
			if err := cache.AddClusterQueue(ctx, &testCq); err != nil {
				t.Fatalf("Failed to add CQ to cache")
			}
			if err := cache.AddClusterQueue(ctx, &otherCq); err != nil {
				t.Fatalf("Failed to add CQ to cache")
			}
			for _, rf := range resourceFlavors {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}

			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			otherClusterQueue := snapshot.ClusterQueue("other-clusterqueue")
			otherClusterQueue.AddUsage(workload.Usage{Quota: workload.ResourceUsage{Assigned: tc.otherClusterQueueUsage}})

			testClusterQueue := snapshot.ClusterQueue("test-clusterqueue")
			testClusterQueue.AddUsage(workload.Usage{Quota: workload.ResourceUsage{Assigned: tc.testClusterQueueUsage}})

			flvAssigner := New(wlInfo, testClusterQueue, resourceFlavors, false, &testOracle{tc.simulationResult}, nil, configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0)
			assignment := flvAssigner.AssignFlavors(ctx, log, nil)
			if gotRepMode := assignment.RepresentativeMode(); gotRepMode != tc.wantMode {
				t.Errorf("Unexpected RepresentativeMode. got %s, want %s", gotRepMode, tc.wantMode)
			}
			if len(assignment.PodSets[0].Flavors) != len(tc.wantAssigment) {
				t.Errorf("Wrong number of flavors. got %d, want %d", len(assignment.PodSets[0].Flavors), len(tc.wantAssigment))
			}
			for resourceName, wantFlavor := range tc.wantAssigment {
				if gotFlavor := assignment.PodSets[0].Flavors[resourceName].Name; gotFlavor != wantFlavor {
					t.Errorf("Unexpected flavor. got %s, want %s", gotFlavor, wantFlavor)
				}
			}
		})
	}
}

// Tests the case where the Cache's flavors and CQs flavors
// fall out of sync, so that the CQ has flavors which no-longer exist.
func TestAssignFlavors_DeletedFlavors(t *testing.T) {
	cases := map[string]struct {
		wlPods            []kueue.PodSet
		wlReclaimablePods []kueue.ReclaimablePod
		clusterQueue      kueue.ClusterQueue
		wantRepMode       FlavorAssignmentMode
		wantAssignment    Assignment
	}{
		"multiple flavors, skip missing ResourceFlavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "3").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("deleted-flavor").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("4").Append().
						Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("4").Append().
						Obj(),
				).Obj(),
			wantRepMode: Fit,
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "flavor", Mode: Fit},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("3"),
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "deleted-flavor",
							Mode:        NoFit,
							Reasons:     []string{"flavor deleted-flavor not found"},
							NoFitReason: "NoMatchingFlavor",
						},
						{Flavor: "flavor", Mode: Fit},
					},
					Count: 1,
				}},
				Usage: workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{
					{Flavor: "flavor", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
				}}},
			},
		},
		"flavor not found": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("deleted-flavor").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("4").Append().
						Obj(),
				).Obj(),
			wantAssignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					},
					Status: *NewStatus("flavor deleted-flavor not found"),
					Count:  1,
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{
						{
							Flavor:      "deleted-flavor",
							Mode:        NoFit,
							Reasons:     []string{"flavor deleted-flavor not found"},
							NoFitReason: "NoMatchingFlavor",
						},
					},
				}},
				Usage:       workload.Usage{Quota: workload.ResourceUsage{Assigned: resources.FlavorResourceQuantities{}}},
				NoFitReason: "NoMatchingFlavor",
			},
		},
	}

	for name, tc := range cases {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/gate_%t", name, enabled), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.UnadmittedWorkloadsObservability, enabled)
				ctx, _ := utiltesting.ContextWithLog(t)
				log := testr.NewWithOptions(t, testr.Options{
					Verbosity: 2,
				})
				wlInfo := workload.NewInfo(log, &kueue.Workload{
					Spec: kueue.WorkloadSpec{
						PodSets: tc.wlPods,
					},
					Status: kueue.WorkloadStatus{
						ReclaimablePods: tc.wlReclaimablePods,
					},
				})

				cache := schdcache.New(utiltesting.NewFakeClient())
				if err := cache.AddClusterQueue(ctx, &tc.clusterQueue); err != nil {
					t.Fatalf("Failed to add CQ to cache")
				}

				flavorMap := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
					"flavor":         utiltestingapi.MakeResourceFlavor("flavor").Obj(),
					"deleted-flavor": utiltestingapi.MakeResourceFlavor("deleted-flavor").Obj(),
				}

				// we have to add the deleted flavor to the cache before snapshot,
				// or else snapshot will fail
				for _, flavor := range flavorMap {
					cache.AddOrUpdateResourceFlavor(log, flavor)
				}
				snapshot, err := cache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("unexpected error while building snapshot: %v", err)
				}
				clusterQueue := snapshot.ClusterQueue(kueue.ClusterQueueReference(tc.clusterQueue.Name))
				if clusterQueue == nil {
					t.Fatalf("Failed to create CQ snapshot")
				}

				// and we delete it
				cache.DeleteResourceFlavor(log, flavorMap["deleted-flavor"])
				delete(flavorMap, "deleted-flavor")

				flvAssigner := New(wlInfo, clusterQueue, flavorMap, false, &testOracle{}, nil, configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0)
				assignment := flvAssigner.AssignFlavors(ctx, log, nil)
				if repMode := assignment.RepresentativeMode(); repMode != tc.wantRepMode {
					t.Errorf("e.assignFlavors(_).RepresentativeMode()=%s, want %s", repMode, tc.wantRepMode)
				}

				var cmpOpts []cmp.Option
				if !enabled {
					cmpOpts = append(cmpOpts, cmpopts.IgnoreFields(Assignment{}, "NoFitReason"))
					cmpOpts = append(cmpOpts, cmpopts.IgnoreFields(FlavorAssignmentAttempt{}, "NoFitReason"))
				}

				if diff := cmp.Diff(tc.wantAssignment, assignment,
					append(cmpOpts,
						cmpopts.EquateEmpty(),
						cmpopts.IgnoreUnexported(Assignment{}, FlavorAssignment{}), statusComparer, cmpopts.IgnoreFields(Assignment{}, "FlavorScanState"),
					)...,
				); diff != "" {
					t.Errorf("Unexpected assignment (-want,+got):\n%s", diff)
				}
			})
		}
	}
}

// We have 3 flavors: one, two, three and a 3-level cohort hierarchy where
// each cohort get 4 units of CPU in a different flavor.
func TestAssignFlavors_Hierarchical(t *testing.T) {
	type rfMap = map[corev1.ResourceName]kueue.ResourceFlavorReference
	defaultTestClusterQueueFlavors := func() []kueue.FlavorQuotas {
		return []kueue.FlavorQuotas{
			*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "0").Obj(),
			*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "0").Obj(),
			*utiltestingapi.MakeFlavorQuotas("three").Resource(corev1.ResourceCPU, "0").Obj(),
		}
	}
	cases := map[string]struct {
		workloadRequests        *utiltestingapi.PodSetWrapper
		testClusterQueueFlavors []kueue.FlavorQuotas
		testClusterQueueUsage   resources.FlavorResourceQuantities
		otherClusterQueueUsage  resources.FlavorResourceQuantities
		flavorFungibility       *kueue.FlavorFungibility
		simulationResult        map[resources.FlavorResource]simulationResultForFlavor
		wantMode                FlavorAssignmentMode
		wantAssigment           rfMap
	}{
		"Select the top flavor": {
			workloadRequests:        utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "4"),
			testClusterQueueFlavors: defaultTestClusterQueueFlavors(),
			testClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
			},
			otherClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "two", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
			},
			wantMode:      Fit,
			wantAssigment: rfMap{corev1.ResourceCPU: "three"},
		},
		"Select the first flavor which fits": {
			workloadRequests:        utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "4"),
			testClusterQueueFlavors: defaultTestClusterQueueFlavors(),
			testClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
			},
			wantMode:      Fit,
			wantAssigment: rfMap{corev1.ResourceCPU: "two"},
		},
		"Select deeper-borrowing flavor that fits when shallower-borrowing flavor has no preemption candidates": {
			workloadRequests: utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "4"),
			testClusterQueueFlavors: []kueue.FlavorQuotas{
				*utiltestingapi.MakeFlavorQuotas("one").
					ResourceQuotaWrapper(corev1.ResourceCPU).
					NominalQuota("4").
					BorrowingLimit("0").
					Append().
					Obj(),
				*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "0").Obj(),
				*utiltestingapi.MakeFlavorQuotas("three").Resource(corev1.ResourceCPU, "0").Obj(),
			},
			testClusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "one", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
			},
			flavorFungibility: &kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "one", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 1},
			},
			wantMode:      Fit,
			wantAssigment: rfMap{corev1.ResourceCPU: "two"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			log := testr.NewWithOptions(t, testr.Options{Verbosity: 2})
			resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
				"one":   utiltestingapi.MakeResourceFlavor("one").Obj(),
				"two":   utiltestingapi.MakeResourceFlavor("two").Obj(),
				"three": utiltestingapi.MakeResourceFlavor("three").Obj(),
			}
			cohorts := []*kueue.Cohort{
				utiltestingapi.MakeCohort("three").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("three").
						Resource(corev1.ResourceCPU, "4").
						Obj()).Obj(),
				utiltestingapi.MakeCohort("two").
					Parent("three").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("two").
						Resource(corev1.ResourceCPU, "4").
						Obj()).Obj(),
				utiltestingapi.MakeCohort("one").
					Parent("two").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("one").
						Resource(corev1.ResourceCPU, "4").
						Obj()).Obj(),
			}
			testCq := *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				Cohort("one").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
				}).
				ResourceGroup(tc.testClusterQueueFlavors...).
				FlavorFungibility(kueue.FlavorFungibility{
					WhenCanPreempt: kueue.TryNextFlavor,
				}).Obj()
			otherCq := *utiltestingapi.MakeClusterQueue("other-clusterqueue").
				Cohort("two").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "0").Obj(),
				*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "0").Obj(),
				*utiltestingapi.MakeFlavorQuotas("three").Resource(corev1.ResourceCPU, "0").Obj(),
			).Obj()

			wlInfo := workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						tc.workloadRequests.PodSet,
					},
				},
			})

			if tc.flavorFungibility != nil {
				testCq.Spec.FlavorFungibility = tc.flavorFungibility
			}
			cache := schdcache.New(utiltesting.NewFakeClient())
			for _, cohort := range cohorts {
				if err := cache.AddOrUpdateCohort(cohort); err != nil {
					t.Fatalf("Couldn't add Cohort to cache: %v", err)
				}
			}
			if err := cache.AddClusterQueue(ctx, &testCq); err != nil {
				t.Fatalf("Failed to add CQ to cache")
			}
			if err := cache.AddClusterQueue(ctx, &otherCq); err != nil {
				t.Fatalf("Failed to add CQ to cache")
			}
			for _, rf := range resourceFlavors {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}

			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			otherClusterQueue := snapshot.ClusterQueue("other-clusterqueue")
			otherClusterQueue.AddUsage(workload.Usage{Quota: workload.ResourceUsage{Assigned: tc.otherClusterQueueUsage}})

			testClusterQueue := snapshot.ClusterQueue("test-clusterqueue")
			testClusterQueue.AddUsage(workload.Usage{Quota: workload.ResourceUsage{Assigned: tc.testClusterQueueUsage}})

			flvAssigner := New(wlInfo, testClusterQueue, resourceFlavors, false, &testOracle{tc.simulationResult}, nil, configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0)
			assignment := flvAssigner.AssignFlavors(ctx, log, nil)
			if gotRepMode := assignment.RepresentativeMode(); gotRepMode != tc.wantMode {
				t.Errorf("Unexpected RepresentativeMode. got %s, want %s", gotRepMode, tc.wantMode)
			}
			if len(assignment.PodSets[0].Flavors) != len(tc.wantAssigment) {
				t.Errorf("Wrong number of flavors. got %d, want %d", len(assignment.PodSets[0].Flavors), len(tc.wantAssigment))
			}
			for resourceName, wantFlavor := range tc.wantAssigment {
				if gotFlavor := assignment.PodSets[0].Flavors[resourceName].Name; gotFlavor != wantFlavor {
					t.Errorf("Unexpected flavor. got %s, want %s", gotFlavor, wantFlavor)
				}
			}
		})
	}
}

func TestIsPreferred(t *testing.T) {
	makePref := func(p kueue.FlavorFungibilityPreference) *kueue.FlavorFungibilityPreference {
		return &p
	}

	cases := map[string]struct {
		a             granularMode
		b             granularMode
		config        kueue.FlavorFungibility
		wantPreferred bool
	}{
		"feature gate disabled prioritises preemption": {
			a: granularMode{preemptionMode: fit, borrowingLevel: 0},
			b: granularMode{preemptionMode: preempt, borrowingLevel: 0},
			config: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
			},
			wantPreferred: true,
		},
		"explicit BorrowingOverPreemption prioritises borrowing distance": {
			a: granularMode{preemptionMode: preempt, borrowingLevel: 1},
			b: granularMode{preemptionMode: fit, borrowingLevel: 2},
			config: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     makePref(kueue.BorrowingOverPreemption),
			},
			wantPreferred: false,
		},
		"explicit PreemptionOverBorrowing prioritises lower preemption": {
			a: granularMode{preemptionMode: preempt, borrowingLevel: 1},
			b: granularMode{preemptionMode: fit, borrowingLevel: 2},
			config: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     makePref(kueue.PreemptionOverBorrowing),
			},
			wantPreferred: true,
		},
		"explicit PreemptionOverBorrowing breaks borrowing ties with preemption": {
			a: granularMode{preemptionMode: preempt, borrowingLevel: 1},
			b: granularMode{preemptionMode: fit, borrowingLevel: 1},
			config: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     makePref(kueue.PreemptionOverBorrowing),
			},
			wantPreferred: false,
		},
		"explicit PreemptionOverBorrowing rejects no-candidate flavor before borrowing comparison": {
			a: granularMode{preemptionMode: noPreemptionCandidates, borrowingLevel: 1},
			b: granularMode{preemptionMode: fit, borrowingLevel: 2},
			config: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     makePref(kueue.PreemptionOverBorrowing),
			},
			wantPreferred: false,
		},
		"explicit PreemptionOverBorrowing prefers fit over shallower-borrowing no-candidate flavor": {
			a: granularMode{preemptionMode: fit, borrowingLevel: 2},
			b: granularMode{preemptionMode: noPreemptionCandidates, borrowingLevel: 1},
			config: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     makePref(kueue.PreemptionOverBorrowing),
			},
			wantPreferred: true,
		},
		"no-candidate flavor remains preferable to no-fit flavor": {
			a:             granularMode{preemptionMode: noPreemptionCandidates, borrowingLevel: 1},
			b:             granularMode{preemptionMode: noFit, borrowingLevel: 0},
			wantPreferred: true,
		},
		"no-fit flavor remains worse than no-candidate flavor": {
			a:             granularMode{preemptionMode: noFit, borrowingLevel: 0},
			b:             granularMode{preemptionMode: noPreemptionCandidates, borrowingLevel: 1},
			wantPreferred: false,
		},
		"no-candidate flavors retain borrowing preference": {
			a: granularMode{preemptionMode: noPreemptionCandidates, borrowingLevel: 1},
			b: granularMode{preemptionMode: noPreemptionCandidates, borrowingLevel: 2},
			config: kueue.FlavorFungibility{
				Preference: makePref(kueue.PreemptionOverBorrowing),
			},
			wantPreferred: true,
		},
		"no-candidate flavors retain borrowing preference in reverse": {
			a: granularMode{preemptionMode: noPreemptionCandidates, borrowingLevel: 2},
			b: granularMode{preemptionMode: noPreemptionCandidates, borrowingLevel: 1},
			config: kueue.FlavorFungibility{
				Preference: makePref(kueue.PreemptionOverBorrowing),
			},
			wantPreferred: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := isPreferred(tc.a, tc.b, tc.config); got != tc.wantPreferred {
				t.Fatalf("isPreferred(%+v, %+v, %+v)=%t, want %t", tc.a, tc.b, tc.config, got, tc.wantPreferred)
			}
		})
	}
}

func TestWorkloadsTopologyRequests_ErrorBranches(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	cases := map[string]struct {
		cq         schdcache.ClusterQueueSnapshot
		assignment Assignment
		workload   workload.Info
		wantErr    error
	}{
		"workload requires Topology, but there is no TAS cache information": {
			cq: schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{},
			},
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "default", Mode: Fit},
					},
					Count:  1,
					Status: *NewStatus(),
				}},
			},
			workload: *workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							RequiredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			wantErr: ErrNoTASCacheInformation,
		},
		"workload requires Topology, but there is no TAS flavor assigned": {
			cq: schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{"tas": nil},
			},
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "tas", Mode: Fit},
					},
					Count:  1,
					Status: *NewStatus(),
				}},
			},
			workload: *workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							RequiredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			wantErr: ErrNoTASFlavorAssigned,
		},
		"more than one TAS flavor assigned (onlyTASFlavor fails); RepresentativeMode must be NoFit": {
			cq: schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{
					"flavor-a": {},
					"flavor-b": {},
				},
			},
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "flavor-a", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-a")},
						corev1.ResourceMemory: {Name: "flavor-b", Mode: Fit, TriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-b")},
					},
					Count:  1,
					Status: *NewStatus(),
				}},
			},
			workload: *workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							RequiredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			wantErr: &MultipleTASFlavorsAssignedError{Flavors: []kueue.ResourceFlavorReference{"flavor-a", "flavor-b"}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tasReqs := tc.assignment.WorkloadsTopologyRequests(testr.New(t), &tc.workload, &tc.cq)
			if len(tasReqs) != 0 {
				t.Errorf("expected no TAS requests, got: %+v", tasReqs)
			}
			if tc.wantErr != nil && !errors.Is(tc.assignment.PodSets[0].Status.err, tc.wantErr) && !errors.Is(tc.wantErr, tc.assignment.PodSets[0].Status.err) {
				t.Errorf("got error %v, want error %v", tc.assignment.PodSets[0].Status.err, tc.wantErr)
			}
			// When TAS request build fails, the assignment should be unfit so the workload is not admitted.
			if got := tc.assignment.RepresentativeMode(); got != NoFit {
				t.Errorf("RepresentativeMode() = %v, want NoFit (workload must not be admitted when TAS request build fails)", got)
			}
		})
	}
}

func TestWorkloadsTopologyRequests_ElasticJobsValidation(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithTAS, true)

	// Create a mock TAS flavor snapshot
	tasFlavor := &schdcache.TASFlavorSnapshot{}

	cases := map[string]struct {
		cq         schdcache.ClusterQueueSnapshot
		assignment Assignment
		workload   workload.Info
		wantErr    error
	}{
		"required topology is rejected with ElasticJobsViaWorkloadSlices": {
			cq: schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{"tas": tasFlavor},
			},
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "tas", Mode: Fit},
					},
					Count:  2,
					Status: *NewStatus(),
				}},
				representativeMode: new(Fit),
				replaceWorkloadSlice: workload.NewInfo(log, &kueue.Workload{
					Status: kueue.WorkloadStatus{
						Admission: &kueue.Admission{
							PodSetAssignments: []kueue.PodSetAssignment{{
								Name:               kueue.DefaultPodSetName,
								TopologyAssignment: &kueue.TopologyAssignment{},
							}},
						},
					},
				}),
			},
			workload: *workload.NewInfo(log, &kueue.Workload{
				Annotations: map[string]string{
					"kueue.x-k8s.io/elastic-job": "true",
				},
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							Request(corev1.ResourceCPU, "1").
							RequiredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			wantErr: ErrElasticRequiredTopologyNotSupported,
		},
		"preferred topology is rejected with ElasticJobsViaWorkloadSlices": {
			cq: schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{"tas": tasFlavor},
			},
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "tas", Mode: Fit},
					},
					Count:  2,
					Status: *NewStatus(),
				}},
				representativeMode: new(Fit),
				replaceWorkloadSlice: workload.NewInfo(log, &kueue.Workload{
					Status: kueue.WorkloadStatus{
						Admission: &kueue.Admission{
							PodSetAssignments: []kueue.PodSetAssignment{{
								Name:               kueue.DefaultPodSetName,
								TopologyAssignment: &kueue.TopologyAssignment{},
							}},
						},
					},
				}),
			},
			workload: *workload.NewInfo(log, &kueue.Workload{
				Annotations: map[string]string{
					"kueue.x-k8s.io/elastic-job": "true",
				},
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							Request(corev1.ResourceCPU, "1").
							PreferredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			wantErr: ErrElasticPreferredTopologyNotSupported,
		},
		"preferred topology is rejected for new elastic workload": {
			cq: schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{"tas": tasFlavor},
			},
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "tas", Mode: Fit},
					},
					Count:  2,
					Status: *NewStatus(),
				}},
			},
			workload: *workload.NewInfo(log, &kueue.Workload{
				Annotations: map[string]string{
					"kueue.x-k8s.io/elastic-job": "true",
				},
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							Request(corev1.ResourceCPU, "1").
							PreferredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			wantErr: ErrElasticPreferredTopologyNotSupported,
		},
		"unconstrained topology is accepted with ElasticJobsViaWorkloadSlices": {
			cq: schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{"tas": tasFlavor},
			},
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "tas", Mode: Fit},
					},
					Count:  2,
					Status: *NewStatus(),
				}},
				replaceWorkloadSlice: workload.NewInfo(log, &kueue.Workload{
					Status: kueue.WorkloadStatus{
						Admission: &kueue.Admission{
							PodSetAssignments: []kueue.PodSetAssignment{{
								Name:               kueue.DefaultPodSetName,
								TopologyAssignment: &kueue.TopologyAssignment{},
							}},
						},
					},
				}),
			},
			workload: *workload.NewInfo(log, &kueue.Workload{
				Annotations: map[string]string{
					"kueue.x-k8s.io/elastic-job": "true",
				},
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							Request(corev1.ResourceCPU, "1").
							UnconstrainedTopologyRequest().
							Obj(),
					},
				},
			}),
		},
		"required topology is accepted for regular jobs with ElasticJobsViaWorkloadSlicesWithTAS": {
			cq: schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{"tas": tasFlavor},
			},
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "tas", Mode: Fit},
					},
					Count:  2,
					Status: *NewStatus(),
				}},
			},
			workload: *workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							Request(corev1.ResourceCPU, "1").
							RequiredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
		},
		"preferred topology is accepted for regular jobs with ElasticJobsViaWorkloadSlicesWithTAS": {
			cq: schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{"tas": tasFlavor},
			},
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "tas", Mode: Fit},
					},
					Count:  2,
					Status: *NewStatus(),
				}},
			},
			workload: *workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							Request(corev1.ResourceCPU, "1").
							PreferredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tasReqs := tc.assignment.WorkloadsTopologyRequests(testr.New(t), &tc.workload, &tc.cq)
			if tc.wantErr != nil {
				if len(tasReqs) != 0 {
					t.Errorf("expected no TAS requests, got: %+v", tasReqs)
				}
				if !errors.Is(tc.assignment.PodSets[0].Status.err, tc.wantErr) && !errors.Is(tc.wantErr, tc.assignment.PodSets[0].Status.err) {
					t.Errorf("got error %v, want error %v", tc.assignment.PodSets[0].Status.err, tc.wantErr)
				}
				if got := tc.assignment.RepresentativeMode(); got != NoFit {
					t.Errorf("RepresentativeMode() = %v, want NoFit (workload must not be admitted when elastic job validation fails)", got)
				}
			} else {
				if tc.assignment.PodSets[0].Status.err != nil {
					t.Errorf("expected no error, got: %v", tc.assignment.PodSets[0].Status.err)
				}
				if got := tc.assignment.RepresentativeMode(); got != Fit {
					t.Errorf("RepresentativeMode() = %v, want Fit", got)
				}
			}
		})
	}
}

func TestAssignment_TotalRequestsFor(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	type fields struct {
		PodSets              []PodSetAssignment
		replaceWorkloadSlice *workload.Info
	}
	type args struct {
		wl *workload.Info
	}
	tests := map[string]struct {
		fields fields
		args   args
		want   resources.FlavorResourceQuantities
	}{
		"RegularWorkload": {
			// Regular workload without replacement workload-slice and with full admission (vs. partial).
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name: kueue.DefaultPodSetName,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "default", Mode: Fit},
							corev1.ResourceMemory: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Mi"),
						},
						Count: 2, // Assigned 2 pods.
					},
				},
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()). // Has 2 pods.
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Mi").
					Obj()),
			},
			want: resources.FlavorResourceQuantities{ // Want quantities for 2 pods.
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(2 * 1000),
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(2 * 1048576),
			},
		},
		"WorkloadWithNonAdjacentPodSetGroup": {
			// The assignment lists grouped PodSets together, so its order differs from the Workload's.
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name:    "leader",
						Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "default", Mode: Fit}},
						Count:   1,
					},
					{
						Name:    "worker",
						Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "default", Mode: Fit}},
						Count:   3,
					},
					{
						Name:    "other",
						Flavors: ResourceAssignment{corev1.ResourceMemory: {Name: "default", Mode: Fit}},
						Count:   1,
					},
				},
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).Request(corev1.ResourceCPU, "1").PodSetGroup("g").Obj(),
						*utiltestingapi.MakePodSet("other", 1).Request(corev1.ResourceMemory, "1Mi").Obj(),
						*utiltestingapi.MakePodSet("worker", 3).Request(corev1.ResourceCPU, "1").PodSetGroup("g").Obj(),
					).
					Obj()),
			},
			want: resources.FlavorResourceQuantities{
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(4 * 1000),
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(1048576),
			},
		},
		"WorkloadWithNonAdjacentPodSetGroupAndSameResources": {
			// Without a missing flavor to fail on, pairing by position would swap the counts of other and worker.
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name:    "leader",
						Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "default", Mode: Fit}},
						Count:   1,
					},
					{
						Name:    "worker",
						Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "default", Mode: Fit}},
						Count:   4,
					},
					{
						Name:    "other",
						Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "default", Mode: Fit}},
						Count:   1,
					},
				},
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).Request(corev1.ResourceCPU, "1").PodSetGroup("g").Obj(),
						*utiltestingapi.MakePodSet("other", 1).Request(corev1.ResourceCPU, "3").Obj(),
						*utiltestingapi.MakePodSet("worker", 4).Request(corev1.ResourceCPU, "1").PodSetGroup("g").Obj(),
					).
					Obj()),
			},
			want: resources.FlavorResourceQuantities{
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(8 * 1000),
			},
		},
		"WorkloadWithReplacementAndNonAdjacentPodSetGroup": {
			// The replaced slice's requests come from its admission, so they are in group order too.
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name:    "leader",
						Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "default", Mode: Fit}},
						Count:   1,
					},
					{
						Name:    "worker",
						Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "default", Mode: Fit}},
						Count:   5,
					},
					{
						Name:    "other",
						Flavors: ResourceAssignment{corev1.ResourceMemory: {Name: "default", Mode: Fit}},
						Count:   1,
					},
				},
				replaceWorkloadSlice: &workload.Info{
					TotalRequests: []workload.PodSetResources{
						{Name: "leader", Count: 1},
						{Name: "worker", Count: 3},
						{Name: "other", Count: 1},
					},
				},
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).Request(corev1.ResourceCPU, "1").PodSetGroup("g").Obj(),
						*utiltestingapi.MakePodSet("other", 1).Request(corev1.ResourceMemory, "1Mi").Obj(),
						*utiltestingapi.MakePodSet("worker", 5).Request(corev1.ResourceCPU, "1").PodSetGroup("g").Obj(),
					).
					Obj()),
			},
			want: resources.FlavorResourceQuantities{ // Only the 2 new worker pods.
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(2 * 1000),
			},
		},
		"WorkloadWithPartialAdmission": {
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name: kueue.DefaultPodSetName,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "default", Mode: Fit},
							corev1.ResourceMemory: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Mi"),
						},
						Count: 1, // Assigned 1 pod (partial assignment).
					},
				},
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()). // Has 2 pods.
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Mi").
					Obj()),
			},
			want: resources.FlavorResourceQuantities{ // Want quantity for 1 pod.
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(1000),
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(1048576),
			},
		},
		"WorkloadWithReplacement": {
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name: kueue.DefaultPodSetName,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "default", Mode: Fit},
							corev1.ResourceMemory: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Mi"),
						},
						Count: 3, // Assigned the full 3 pods.
					},
				},
				replaceWorkloadSlice: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Obj()).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Mi").
					Obj()),
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Obj()).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Mi").
					Obj()),
			},
			want: resources.FlavorResourceQuantities{
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(2 * 1000),
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(2 * 1048576),
			},
		},
		"WorkloadWithReplacementAndPartialAdmission": {
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name: kueue.DefaultPodSetName,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "default", Mode: Preempt},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("6"),
						},
						Count: 6, // Partially assigned 6 of the 10 pods.
					},
				},
				replaceWorkloadSlice: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()).
					Request(corev1.ResourceCPU, "1").
					Obj()),
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 10).Obj()).
					Request(corev1.ResourceCPU, "1").
					Obj()),
			},
			want: resources.FlavorResourceQuantities{ // Want the 4 pods added to the replaced 2.
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(4 * 1000),
			},
		},
		"WorkloadWithPodsQuota": {
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name: kueue.DefaultPodSetName,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:  {Name: "default", Mode: Fit},
							corev1.ResourcePods: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:  resource.MustParse("2"),
							corev1.ResourcePods: resource.MustParse("2"),
						},
						Count: 2,
					},
				},
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()).
					Request(corev1.ResourceCPU, "1").
					Obj()),
			},
			want: resources.FlavorResourceQuantities{
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(2 * 1000),
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourcePods}: resources.NewAmount(2),
			},
		},
		"WorkloadWithQuotaReservationAndPodsQuota": {
			// A workload taking a second pass gets its requests from its admission,
			// which already counts Pods.
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name: kueue.DefaultPodSetName,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:  {Name: "default", Mode: Preempt},
							corev1.ResourcePods: {Name: "default", Mode: Preempt},
						},
						Count: 3,
					},
				},
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Obj()).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "3").
							Assignment(corev1.ResourcePods, "default", "3").
							Count(3).
							Obj()).
						Obj(), time.Now()).
					Obj()),
			},
			want: resources.FlavorResourceQuantities{
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(3 * 1000),
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourcePods}: resources.NewAmount(3),
			},
		},
		"WorkloadWithZeroQuantityResourceNotInClusterQueueSkipsResourceWithoutFlavor": {
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name: kueue.DefaultPodSetName,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "default", Mode: Fit},
							corev1.ResourceMemory: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Mi"),
						},
						Count: 2,
					},
				},
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Obj()).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Mi").
					Request("example.com/gpu", "0").
					Obj()),
			},
			want: resources.FlavorResourceQuantities{
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(2 * 1000),
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(2 * 1048576),
			},
		},
		"WorkloadWithMultiplePodSetsOneUnchangedReplacement": {
			fields: fields{
				PodSets: []PodSetAssignment{
					{
						Name: "worker",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "default", Mode: Fit},
							corev1.ResourceMemory: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Mi"),
						},
						Count: 2, // Unchanged: was 2, still 2
					},
					{
						Name: "coordinator",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "default", Mode: Fit},
							corev1.ResourceMemory: {Name: "default", Mode: Fit},
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("2Mi"),
						},
						Count: 3, // Changed: was 1, now 3
					},
				},
				replaceWorkloadSlice: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(
						*utiltestingapi.MakePodSet("worker", 2).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Mi").
							Obj(),
						*utiltestingapi.MakePodSet("coordinator", 1).
							Request(corev1.ResourceCPU, "2").
							Request(corev1.ResourceMemory, "2Mi").
							Obj(),
					).
					Obj()),
			},
			args: args{
				wl: workload.NewInfo(log, utiltestingapi.MakeWorkload("test", "default").
					PodSets(
						*utiltestingapi.MakePodSet("worker", 2).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Mi").
							Obj(),
						*utiltestingapi.MakePodSet("coordinator", 3).
							Request(corev1.ResourceCPU, "2").
							Request(corev1.ResourceMemory, "2Mi").
							Obj(),
					).
					Obj()),
			},
			want: resources.FlavorResourceQuantities{
				// worker: (2 - 2) * 1 CPU = 0 (no additional quota needed)
				// coordinator: (3 - 1) * 2 CPU = 4 (need 2 more pods worth of resources)
				// Total CPU: 0 + 4000m = 4000m
				// Total Memory: 0 + 4Mi = 4Mi
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}:    resources.NewAmount(4 * 1000),
				resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceMemory}: resources.NewAmount(4 * 1048576),
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			a := &Assignment{
				PodSets:              tt.fields.PodSets,
				replaceWorkloadSlice: tt.fields.replaceWorkloadSlice,
			}
			got := a.TotalRequestsFor(log, tt.args.wl)
			if diff := cmp.Diff(got, tt.want); diff != "" {
				t.Errorf("TotalRequestsFor() (-want +got):\n%s", diff)
			}
		})
	}
}

func TestAssignment_ComputeTASNetUsage(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	tests := map[string]struct {
		assignment    Assignment
		wl            *workload.Info
		cq            *schdcache.ClusterQueueSnapshot
		prevAdmission *kueue.Admission
		want          workload.TASUsage
	}{
		"records actual pod requests when assignment requests differ": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:        {Name: "tas"},
						corev1.ResourceMemory:     {Name: "tas"},
						"example.com/logical-gpu": {Name: "quota"},
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:        resource.MustParse("2"),
						corev1.ResourceMemory:     resource.MustParse("2Gi"),
						"example.com/logical-gpu": resource.MustParse("2"),
					},
					Count: 2,
					TopologyAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{{
							Values: []string{"node-a"},
							Count:  2,
						}},
					},
				}},
			},
			wl: workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							// In assignment requests, example.com/gpu is transformed to
							// example.com/logical-gpu and networking.example.com/vpc is excluded.
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Request("example.com/gpu", "1").
							Request("networking.example.com/vpc", "1").
							RequiredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			cq: &schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{
					"tas": {},
				},
			},
			want: workload.TASUsage{
				"tas": []workload.TopologyDomainRequests{{
					Values: []string{"node-a"},
					SinglePodRequests: resources.NewRequestsFromResourceList(corev1.ResourceList{
						corev1.ResourceCPU:           resource.MustParse("1"),
						corev1.ResourceMemory:        resource.MustParse("1Gi"),
						"example.com/gpu":            resource.MustParse("1"),
						"networking.example.com/vpc": resource.MustParse("1"),
					}),
					Count: 2,
				}},
			},
		},
		"accounts for a domain the recomputed assignment moved to, when the previous admission held a different domain": {
			// A second pass replacing an unhealthy node moves the PodSet to a domain
			// nothing has accounted for yet. That claim has to reach the net usage,
			// otherwise the fits check never validates it and AddUsage never records it.
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "tas"},
						corev1.ResourceMemory: {Name: "tas"},
					},
					Count: 2,
					TopologyAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{{
							Values: []string{"node-b"},
							Count:  2,
						}},
					},
				}},
			},
			wl: workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							RequiredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			cq: &schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{
					"tas": {},
				},
			},
			prevAdmission: &kueue.Admission{
				PodSetAssignments: []kueue.PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					TopologyAssignment: utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 2).Obj()).
						Obj(),
				}},
			},
			want: workload.TASUsage{
				"tas": []workload.TopologyDomainRequests{{
					Values: []string{"node-b"},
					SinglePodRequests: resources.NewRequestsFromResourceList(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
					}),
					Count: 2,
				}},
			},
		},
		"counts only the additional pods when the recomputed assignment grew an already admitted domain": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "tas"},
					},
					Count: 3,
					TopologyAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{{
							Values: []string{"node-a"},
							Count:  3,
						}},
					},
				}},
			},
			wl: workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).
							Request(corev1.ResourceCPU, "1").
							RequiredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			cq: &schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{
					"tas": {},
				},
			},
			prevAdmission: &kueue.Admission{
				PodSetAssignments: []kueue.PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					TopologyAssignment: utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 1).Obj()).
						Obj(),
				}},
			},
			want: workload.TASUsage{
				"tas": []workload.TopologyDomainRequests{{
					Values: []string{"node-a"},
					SinglePodRequests: resources.NewRequestsFromResourceList(corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1"),
					}),
					Count: 2,
				}},
			},
		},
		"skips usage already present in previous admission": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "tas"},
						corev1.ResourceMemory: {Name: "tas"},
						"example.com/gpu":     {Name: "quota"},
					},
					Count: 2,
					TopologyAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{{
							Values: []string{"node-a"},
							Count:  2,
						}},
					},
				}},
			},
			wl: workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Request("example.com/gpu", "1").
							RequiredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			cq: &schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{
					"tas": {},
				},
			},
			prevAdmission: &kueue.Admission{
				PodSetAssignments: []kueue.PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					// Same domain and count as the new assignment, so the snapshot
					// already accounts for all of it.
					TopologyAssignment: utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 2).Obj()).
						Obj(),
				}},
			},
			want: workload.TASUsage{},
		},
		"skips a domain whose recomputed count is lower than what the previous admission already accounted for": {
			// Defensive path: current replacement behavior is expected to
			// produce equal or increased per-domain counts, but a negative
			// delta must not be recorded as usage, let alone subtracted.
			assignment: Assignment{
				PodSets: []PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "tas"},
					},
					Count: 1,
					TopologyAssignment: &tas.TopologyAssignment{
						Levels: []string{corev1.LabelHostname},
						Domains: []tas.TopologyDomainAssignment{{
							Values: []string{"node-a"},
							Count:  1,
						}},
					},
				}},
			},
			wl: workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
							Request(corev1.ResourceCPU, "1").
							RequiredTopologyRequest(corev1.LabelHostname).
							Obj(),
					},
				},
			}),
			cq: &schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{
					"tas": {},
				},
			},
			prevAdmission: &kueue.Admission{
				PodSetAssignments: []kueue.PodSetAssignment{{
					Name: kueue.DefaultPodSetName,
					// The previous admission held 3 pods in node-a; the
					// recomputed assignment only claims 1.
					TopologyAssignment: utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-a"}, 3).Obj()).
						Obj(),
				}},
			},
			want: workload.TASUsage{},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := tt.assignment.ComputeTASNetUsage(testr.New(t), tt.cq, tt.wl, tt.prevAdmission)

			if diff := cmp.Diff(tt.want, got, cmp.Comparer(resources.Equal)); diff != "" {
				t.Errorf("Unexpected TAS usage (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestAssignment_RequiresBorrowing(t *testing.T) {
	tests := map[string]struct {
		borrowing int
		want      bool
	}{
		"no borrowing": {
			borrowing: 0,
			want:      false,
		},
		"borrows at level 1": {
			borrowing: 1,
			want:      true,
		},
		"borrows at level 2": {
			borrowing: 2,
			want:      true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			a := &Assignment{Borrowing: tc.borrowing}
			if got := a.RequiresBorrowing(); got != tc.want {
				t.Errorf("RequiresBorrowing() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestWorkloadsTopologyRequests_ZeroCountPodSetSkipped verifies that count=0
// podSets (completed/reclaimable after preemption) are skipped in TAS request
// generation, preventing empty TopologyAssignment slices that cause CRD
// validation errors and infinite scheduling loops.
func TestWorkloadsTopologyRequests_ZeroCountPodSetSkipped(t *testing.T) {
	tasFlavor := &schdcache.TASFlavorSnapshot{}

	cases := map[string]struct {
		podSets        []PodSetAssignment
		wlPodSets      []kueue.PodSet
		wantTASPodSets []string // names of podSets that should have TAS requests
	}{
		"mixed: 1 completed (count=0) + 1 running (count=1)": {
			podSets: []PodSetAssignment{
				{Name: "completed-job", Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "tas", Mode: Fit}}, Count: 0, Status: *NewStatus()},
				{Name: "running-job", Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "tas", Mode: Fit}}, Count: 1, Status: *NewStatus()},
			},
			wlPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("completed-job", 1).Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("running-job", 1).Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj(),
			},
			wantTASPodSets: []string{"running-job"},
		},
		"all completed (count=0): no TAS requests": {
			podSets: []PodSetAssignment{
				{Name: "sampler-0", Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "tas", Mode: Fit}}, Count: 0, Status: *NewStatus()},
				{Name: "controller", Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "tas", Mode: Fit}}, Count: 0, Status: *NewStatus()},
			},
			wlPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("sampler-0", 1).Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("controller", 1).Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj(),
			},
			wantTASPodSets: nil,
		},
		"3 podSets: 2 completed + 1 running": {
			podSets: []PodSetAssignment{
				{Name: "sampler-0", Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "tas", Mode: Fit}}, Count: 0, Status: *NewStatus()},
				{Name: "sampler-1", Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "tas", Mode: Fit}}, Count: 1, Status: *NewStatus()},
				{Name: "controller", Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "tas", Mode: Fit}}, Count: 0, Status: *NewStatus()},
			},
			wlPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("sampler-0", 1).Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("sampler-1", 1).Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("controller", 1).Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj(),
			},
			wantTASPodSets: []string{"sampler-1"},
		},
		"all running: all get TAS requests": {
			podSets: []PodSetAssignment{
				{Name: "worker-0", Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "tas", Mode: Fit}}, Count: 2, Status: *NewStatus()},
				{Name: "worker-1", Flavors: ResourceAssignment{corev1.ResourceCPU: {Name: "tas", Mode: Fit}}, Count: 3, Status: *NewStatus()},
			},
			wlPodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker-0", 2).Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("worker-1", 3).Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj(),
			},
			wantTASPodSets: []string{"worker-0", "worker-1"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			cq := schdcache.ClusterQueueSnapshot{
				TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{"tas": tasFlavor},
			}
			assignment := Assignment{PodSets: tc.podSets}
			wl := workload.NewInfo(log, &kueue.Workload{
				Spec: kueue.WorkloadSpec{PodSets: tc.wlPodSets},
			})

			tasReqs := assignment.WorkloadsTopologyRequests(testr.New(t), wl, &cq)

			// Collect which podSets got TAS requests
			var gotPodSets []string
			for _, flavorReqs := range tasReqs {
				for _, req := range flavorReqs {
					gotPodSets = append(gotPodSets, string(req.PodSet.Name))
				}
			}

			if diff := cmp.Diff(tc.wantTASPodSets, gotPodSets, cmpopts.SortSlices(func(a, b string) bool { return a < b }), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("TAS request podSets mismatch (-want +got):\n%s", diff)
			}

			// Verify no errors on count=0 podSets
			for _, ps := range assignment.PodSets {
				if ps.Count == 0 && ps.Status.IsError() {
					t.Errorf("count=0 podSet %q should not have error, got: %v", ps.Name, ps.Status.err)
				}
			}
		})
	}
}
func TestAssignFlavors_AllowedFlavors(t *testing.T) {
	resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"f1":       utiltestingapi.MakeResourceFlavor("f1").Obj(),
		"f2":       utiltestingapi.MakeResourceFlavor("f2").Obj(),
		"occupied": utiltestingapi.MakeResourceFlavor("occupied").Obj(),
	}

	cq := *utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas("f2").Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas("occupied").Resource(corev1.ResourceCPU, "1").Obj(),
		).Obj()

	tests := map[string]struct {
		allowedFlavors []kueue.ResourceFlavorReference
		wantFlavor     kueue.ResourceFlavorReference
		wantRepMode    FlavorAssignmentMode
	}{
		"allow only f2": {
			allowedFlavors: []kueue.ResourceFlavorReference{"f2"},
			wantFlavor:     "f2",
			wantRepMode:    Fit,
		},
		"allow only f1": {
			allowedFlavors: []kueue.ResourceFlavorReference{"f1"},
			wantFlavor:     "f1",
			wantRepMode:    Fit,
		},
		"allow only the occupied flavor": {
			allowedFlavors: []kueue.ResourceFlavorReference{"occupied"},
			wantFlavor:     "",
			wantRepMode:    NoFit,
		},
		"allow f1 and f2": {
			allowedFlavors: []kueue.ResourceFlavorReference{"f1", "f2"},
			wantFlavor:     "f1", // first fit
			wantRepMode:    Fit,
		},
		"no constraints": {
			allowedFlavors: nil,
			wantFlavor:     "f1",
			wantRepMode:    Fit,
		},
		"allow non-existent": {
			allowedFlavors: []kueue.ResourceFlavorReference{"non-existent"},
			wantFlavor:     "",
			wantRepMode:    NoFit,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
			wlBuilder := utiltestingapi.MakeWorkload("wl", "ns").
				PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "2").Obj())
			if tc.allowedFlavors != nil {
				wlBuilder = wlBuilder.AllowedFlavors(tc.allowedFlavors...)
			}
			wl := wlBuilder.Obj()

			wlInfo := workload.NewInfo(log, wl)

			cache := schdcache.New(utiltesting.NewFakeClient())
			if err := cache.AddClusterQueue(ctx, &cq); err != nil {
				t.Fatalf("Failed to add CQ to cache: %v", err)
			}
			for _, rf := range resourceFlavors {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			cqSnapshot := snapshot.ClusterQueue(kueue.ClusterQueueReference(cq.Name))

			assigner := New(wlInfo, cqSnapshot, resourceFlavors, false, &testOracle{}, nil, configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0)
			gotAssignment := assigner.AssignFlavors(ctx, log, nil)

			if gotAssignment.RepresentativeMode() != tc.wantRepMode {
				t.Errorf("RepresentativeMode() = %v, want %v", gotAssignment.RepresentativeMode(), tc.wantRepMode)
			}

			if tc.wantRepMode == Fit {
				psAssignment := gotAssignment.PodSets[0]
				gotFlavor := psAssignment.Flavors[corev1.ResourceCPU].Name
				if gotFlavor != tc.wantFlavor {
					t.Errorf("Assigned flavor = %v, want %v", gotFlavor, tc.wantFlavor)
				}
			}
		})
	}
}

// TestAssignFlavors_NoFitDueToCapacityAndLimits covers the NoFitReason that AssignFlavors
// resolves for itself before returning: every case here is blocked at quota time, by a
// structural mismatch or by a capacity limit.
//
// Reasons that only appear once topology placement has failed are not in scope, because
// AssignFlavors cannot know about them yet. The demotion that produces them belongs to
// TestAssignTopology and the aggregation to TestResolveNoFitReason.
func TestAssignFlavors_NoFitDueToCapacityAndLimits(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"flavor-a": utiltestingapi.MakeResourceFlavor("flavor-a").NodeLabel("type", "a").Obj(),
		"flavor-b": utiltestingapi.MakeResourceFlavor("flavor-b").
			Taint(corev1.Taint{
				Key:    "key",
				Value:  "val",
				Effect: corev1.TaintEffectNoSchedule,
			}).Obj(),
		"flavor-tas": utiltestingapi.MakeResourceFlavor("flavor-tas").TopologyName("topology-tas").Obj(),
	}

	cq := *utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("flavor-a").Resource(corev1.ResourceCPU, "2", "4").Obj(),
			*utiltestingapi.MakeFlavorQuotas("flavor-b").Resource(corev1.ResourceCPU, "2", "4").Obj(),
		).Obj()

	tasCQ := utiltestingapi.MakeClusterQueue("cq-tas").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("flavor-a").Resource(corev1.ResourceCPU, "2", "2").Obj(),
			*utiltestingapi.MakeFlavorQuotas("flavor-b").Resource(corev1.ResourceCPU, "2", "2").Obj(),
			*utiltestingapi.MakeFlavorQuotas("flavor-tas").Resource(corev1.ResourceCPU, "2", "2").Obj(),
		).Obj()
	tasFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"flavor-a":   resourceFlavors["flavor-a"],
		"flavor-b":   resourceFlavors["flavor-b"],
		"flavor-tas": resourceFlavors["flavor-tas"],
	}

	sharedCQ := *utiltestingapi.MakeClusterQueue("shared-cq").
		Cohort("cohort").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("flavor-shared").Resource(corev1.ResourceCPU, "2", "4").Obj(),
			*utiltestingapi.MakeFlavorQuotas("flavor-a").Resource(corev1.ResourceCPU, "2", "4").Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("flavor-shared").Resource(corev1.ResourceMemory, "2Gi", "4Gi").Obj(),
		).Obj()

	siblingCQ := utiltestingapi.MakeClusterQueue("sibling").
		Cohort("cohort").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("flavor-shared").Resource(corev1.ResourceCPU, "2", "2").Obj(),
			*utiltestingapi.MakeFlavorQuotas("flavor-a").Resource(corev1.ResourceCPU, "2", "2").Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("flavor-shared").Resource(corev1.ResourceMemory, "2Gi", "2Gi").Obj(),
		).Obj()

	sharedFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"flavor-shared": utiltestingapi.MakeResourceFlavor("flavor-shared").NodeLabel("type", "shared").Obj(),
		"flavor-a":      utiltestingapi.MakeResourceFlavor("flavor-a").NodeLabel("type", "a").Obj(),
	}

	tests := map[string]struct {
		podSet             kueue.PodSet
		cq                 *kueue.ClusterQueue
		siblingCQs         []*kueue.ClusterQueue
		resourceFlavors    map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor
		cqUsage            resources.FlavorResourceQuantities
		siblingCQUsage     map[kueue.ClusterQueueReference]resources.FlavorResourceQuantities
		replaceWl          *workload.Info
		topologies         []*kueue.Topology
		allowedFlavors     []kueue.ResourceFlavorReference
		featureGates       map[featuregate.Feature]bool
		simulationResult   map[resources.FlavorResource]simulationResultForFlavor
		wantNoFitReason    string
		wantFlavorAttempts map[kueue.ResourceFlavorReference]string
	}{
		"succeeds to schedule on flavor-a": {
			podSet:          *utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "1").Obj(),
			wantNoFitReason: "",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "",
				"flavor-b": "NoMatchingFlavor",
			},
		},
		"insufficient quota": {
			podSet:          *utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "3").Obj(),
			wantNoFitReason: "ExceedsMaxQuota",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "ExceedsMaxQuota",
				"flavor-b": "NoMatchingFlavor",
			},
		},
		"exceeds max capacity limits": {
			podSet:          *utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "5").Obj(),
			wantNoFitReason: "ExceedsMaxQuota",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "ExceedsMaxQuota",
				"flavor-b": "NoMatchingFlavor",
			},
		},
		"taints mismatch": {
			podSet: *utiltestingapi.MakePodSet("main", 1).
				Request(corev1.ResourceCPU, "1").
				NodeSelector(map[string]string{"type": "wrong"}).
				Obj(),
			wantNoFitReason: "NoMatchingFlavor",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "NoMatchingFlavor",
				"flavor-b": "NoMatchingFlavor",
			},
		},
		"succeeds to schedule on flavor-b with a tolerated taint": {
			podSet: *utiltestingapi.MakePodSet("main", 1).
				Request(corev1.ResourceCPU, "1").
				NodeSelector(map[string]string{"type": "non-existent"}).
				Toleration(corev1.Toleration{Key: "key", Operator: corev1.TolerationOpEqual, Value: "val", Effect: corev1.TaintEffectNoSchedule}).
				Obj(),
			// flavor-b has no label keys so the workload's "type" selector is
			// irrelevant to it; it matches and the workload is admitted there.
			wantNoFitReason: "",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "NoMatchingFlavor",
			},
		},
		"node affinity mismatch when both flavors declare same key": {
			podSet: *utiltestingapi.MakePodSet("main", 1).
				Request(corev1.ResourceCPU, "1").
				NodeSelector(map[string]string{"type": "non-existent"}).
				Obj(),
			resourceFlavors: map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
				"flavor-a": utiltestingapi.MakeResourceFlavor("flavor-a").NodeLabel("type", "a").Obj(),
				"flavor-b": utiltestingapi.MakeResourceFlavor("flavor-b").NodeLabel("type", "b").Obj(),
			},
			wantNoFitReason: "NoMatchingFlavor",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "NoMatchingFlavor",
				"flavor-b": "NoMatchingFlavor",
			},
		},
		"flavor mismatch for workload slices": {
			podSet: *utiltestingapi.MakePodSet("main", 1).
				Request(corev1.ResourceCPU, "2").
				NodeSelector(map[string]string{"type": "a"}).
				Obj(),
			replaceWl: workload.NewInfo(log,
				utiltestingapi.MakeWorkload("wl-old", "ns").
					PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "1").Obj()).
					Admission(utiltestingapi.MakeAdmission("cq", "main").
						PodSets(kueue.PodSetAssignment{
							Name: "main",
							Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
								corev1.ResourceCPU: "flavor-b",
							},
						}).Obj()).
					Obj(),
			),
			wantNoFitReason: "NoMatchingFlavor",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "NoMatchingFlavor",
			},
		},
		"prioritization of structural mismatch over capacity mismatch": {
			podSet: *utiltestingapi.MakePodSet("main", 1).
				Request(corev1.ResourceCPU, "3").
				Request(corev1.ResourceMemory, "20Gi").
				NodeSelector(map[string]string{"type": "wrong"}).
				Obj(),
			wantNoFitReason: "NoMatchingFlavor",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "NoMatchingFlavor",
				"flavor-b": "NoMatchingFlavor",
			},
		},
		"TAS not supported": {
			podSet: *utiltestingapi.MakePodSet("main", 1).
				Request(corev1.ResourceCPU, "1").
				RequiredTopologyRequest("rack").
				Obj(),
			wantNoFitReason: "NoMatchingFlavor",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "NoMatchingFlavor",
			},
		},
		"TAS level not supported": {
			podSet: *utiltestingapi.MakePodSet("main", 1).
				Request(corev1.ResourceCPU, "1").
				RequiredTopologyRequest("block").
				Obj(),
			cq:              tasCQ,
			resourceFlavors: tasFlavors,
			topologies: []*kueue.Topology{
				utiltestingapi.MakeTopology("topology-tas").Levels("rack").Obj(),
			},
			wantNoFitReason: "NoMatchingFlavor",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a":   "NoMatchingFlavor",
				"flavor-b":   "NoMatchingFlavor",
				"flavor-tas": "NoMatchingFlavor",
			},
		},
		"TAS only flavor mismatch": {
			podSet: *utiltestingapi.MakePodSet("main", 1).
				Request(corev1.ResourceCPU, "1").
				NodeSelector(map[string]string{"type": "wrong"}).
				Obj(),
			cq:              tasCQ,
			resourceFlavors: tasFlavors,
			topologies: []*kueue.Topology{
				utiltestingapi.MakeTopology("topology-tas").Levels("rack").Obj(),
			},
			wantNoFitReason: "NoMatchingFlavor",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a":   "NoMatchingFlavor",
				"flavor-b":   "NoMatchingFlavor",
				"flavor-tas": "NoMatchingFlavor",
			},
		},
		"tas placement fails, cohort has no capacity": {
			resourceFlavors: tasFlavors,
			cq:              tasCQ,
			topologies: []*kueue.Topology{
				utiltestingapi.MakeTopology("topology-tas").Levels("rack").Obj(),
			},
			podSet: *utiltestingapi.MakePodSet("main", 1).
				Request(corev1.ResourceCPU, "3").
				RequiredTopologyRequest("rack").
				Obj(),
			wantNoFitReason: "ExceedsMaxQuota",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a":   "NoMatchingFlavor",
				"flavor-b":   "NoMatchingFlavor",
				"flavor-tas": "ExceedsMaxQuota",
			},
		},
		"flavor not allowed by annotations": {
			podSet: *utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "1").Obj(),
			cqUsage: resources.FlavorResourceQuantities{
				{Flavor: "flavor-a", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
			},
			allowedFlavors: []kueue.ResourceFlavorReference{"flavor-a"},
			featureGates: map[featuregate.Feature]bool{
				features.ConcurrentAdmission: true,
			},
			wantNoFitReason: "",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-b": "NoMatchingFlavor",
			},
		},
		"insufficient capacity, cohort has available capacity (waiting for quota)": {
			podSet: *utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "3").Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").
				Cohort("cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor-a").Resource(corev1.ResourceCPU, "2", "2").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor-b").Resource(corev1.ResourceCPU, "2", "2").Obj(),
				).Obj(),
			siblingCQs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("sibling").
					Cohort("cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("flavor-a").Resource(corev1.ResourceCPU, "2", "2").Obj(),
						*utiltestingapi.MakeFlavorQuotas("flavor-b").Resource(corev1.ResourceCPU, "2", "2").Obj(),
					).Obj(),
			},
			siblingCQUsage: map[kueue.ClusterQueueReference]resources.FlavorResourceQuantities{
				"sibling": {
					{Flavor: "flavor-a", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
					{Flavor: "flavor-b", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				},
			},
			wantNoFitReason: "WaitingForQuota",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "WaitingForQuota",
				"flavor-b": "NoMatchingFlavor",
			},
		},
		"exceeds cohort max capacity limits": {
			podSet: *utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "5").Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").
				Cohort("cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor-a").Resource(corev1.ResourceCPU, "2", "2").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor-b").Resource(corev1.ResourceCPU, "2", "2").Obj(),
				).Obj(),
			siblingCQs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("sibling").
					Cohort("cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("flavor-a").Resource(corev1.ResourceCPU, "2", "2").Obj(),
						*utiltestingapi.MakeFlavorQuotas("flavor-b").Resource(corev1.ResourceCPU, "2", "2").Obj(),
					).Obj(),
			},
			wantNoFitReason: "ExceedsMaxQuota",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "ExceedsMaxQuota",
				"flavor-b": "NoMatchingFlavor",
			},
		},
		"exceeds borrowing limit but cohort has capacity": {
			podSet: *utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "4").Obj(),
			cq: utiltestingapi.MakeClusterQueue("cq").
				Cohort("cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("flavor-a").Resource(corev1.ResourceCPU, "2", "1").Obj(),
					*utiltestingapi.MakeFlavorQuotas("flavor-b").Resource(corev1.ResourceCPU, "2", "1").Obj(),
				).Obj(),
			siblingCQs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("sibling").
					Cohort("cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("flavor-a").Resource(corev1.ResourceCPU, "5", "5").Obj(),
						*utiltestingapi.MakeFlavorQuotas("flavor-b").Resource(corev1.ResourceCPU, "5", "5").Obj(),
					).Obj(),
			},
			wantNoFitReason: "ExceedsMaxQuota",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-a": "ExceedsMaxQuota",
				"flavor-b": "NoMatchingFlavor",
			},
		},
		"flavor spanning multiple resource groups": {
			podSet: *utiltestingapi.MakePodSet("main", 1).
				Request(corev1.ResourceCPU, "3").
				Request(corev1.ResourceMemory, "3Gi").
				NodeSelector(map[string]string{"type": "a"}).
				Obj(),
			cq:         &sharedCQ,
			siblingCQs: []*kueue.ClusterQueue{siblingCQ},
			siblingCQUsage: map[kueue.ClusterQueueReference]resources.FlavorResourceQuantities{
				"sibling": {
					{Flavor: "flavor-shared", Resource: corev1.ResourceCPU}:    resources.NewAmount(2_000),
					{Flavor: "flavor-shared", Resource: corev1.ResourceMemory}: resources.NewAmount(2 * utiltesting.Gi),
					{Flavor: "flavor-a", Resource: corev1.ResourceCPU}:         resources.NewAmount(2_000),
				},
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "flavor-shared", Resource: corev1.ResourceCPU}: {
					preemptionPossiblity: policy.NoCandidates,
				},
				{Flavor: "flavor-shared", Resource: corev1.ResourceMemory}: {
					preemptionPossiblity: policy.NoCandidates,
				},
				{Flavor: "flavor-a", Resource: corev1.ResourceCPU}: {
					preemptionPossiblity: policy.NoCandidates,
				},
			},
			resourceFlavors: sharedFlavors,
			wantNoFitReason: "NoMatchingFlavor",
			wantFlavorAttempts: map[kueue.ResourceFlavorReference]string{
				"flavor-shared": "NoMatchingFlavor",
				"flavor-a":      "WaitingForQuota",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			for fg, val := range tc.featureGates {
				features.SetFeatureGateDuringTest(t, fg, val)
			}

			testCQ := cq
			if tc.cq != nil {
				testCQ = *tc.cq
			}
			testFlavors := resourceFlavors
			if tc.resourceFlavors != nil {
				testFlavors = tc.resourceFlavors
			}

			wlBuilder := utiltestingapi.MakeWorkload("wl", "ns").
				PodSets(tc.podSet)
			if len(tc.allowedFlavors) > 0 {
				wlBuilder = wlBuilder.AllowedFlavors(tc.allowedFlavors...)
			}
			wl := wlBuilder.Obj()
			wlInfo := workload.NewInfo(log, wl)

			cache := schdcache.New(utiltesting.NewFakeClient())
			if err := cache.AddClusterQueue(ctx, &testCQ); err != nil {
				t.Fatalf("Failed to add CQ to cache: %v", err)
			}
			for _, sibling := range tc.siblingCQs {
				if err := cache.AddClusterQueue(ctx, sibling); err != nil {
					t.Fatalf("Failed to add sibling CQ to cache: %v", err)
				}
			}
			for _, rf := range testFlavors {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}
			for _, topology := range tc.topologies {
				cache.AddOrUpdateTopology(log, topology)
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			cqSnapshot := snapshot.ClusterQueue(kueue.ClusterQueueReference(testCQ.Name))
			if len(tc.cqUsage) > 0 {
				cqSnapshot.AddUsage(workload.Usage{Quota: workload.ResourceUsage{Assigned: tc.cqUsage}})
			}
			for siblingName, usage := range tc.siblingCQUsage {
				siblingSnapshot := snapshot.ClusterQueue(siblingName)
				if siblingSnapshot == nil {
					t.Fatalf("Sibling ClusterQueue %s not found in snapshot", siblingName)
				}
				siblingSnapshot.AddUsage(workload.Usage{Quota: workload.ResourceUsage{Assigned: usage}})
			}

			assigner := New(
				wlInfo, cqSnapshot, testFlavors, false, &testOracle{simulationResult: tc.simulationResult},
				tc.replaceWl, configapi.QuotaCheckBlockUndeclared,
				resources.NewResourceFormatter(), 0,
			)
			gotAssignment := assigner.AssignFlavors(ctx, log, nil)

			if gotAssignment.NoFitReason != tc.wantNoFitReason {
				t.Errorf("gotAssignment.NoFitReason = %q, want %q", gotAssignment.NoFitReason, tc.wantNoFitReason)
			}

			if len(tc.wantFlavorAttempts) > 0 {
				for _, ps := range gotAssignment.PodSets {
					for _, att := range ps.FlavorAssignmentAttempts {
						if wantReason, ok := tc.wantFlavorAttempts[att.Flavor]; ok {
							if att.NoFitReason != wantReason {
								t.Errorf("attempt for flavor %q got reason %q, want %q", att.Flavor, att.NoFitReason, wantReason)
							}
						}
					}
				}
			}
		})
	}
}

// TestAssignFlavors_LeaderWorkerSetTASFlavor covers how AssignFlavors resolves flavors for
// PodSet groups where one member - e.g. an LWS leader - requests none of the group's
// managed resources. Such a PodSet has nothing of its own to match against, so it has to
// inherit the flavor its group resolved to, or it cannot be placed later.
//
// The second-pass cases start from an admission, which keeps each group's PodSets together
// even when they are not adjacent in the Workload. Each PodSet must keep its own flavor and
// count, and the admission's order must not change, as the Workload webhook rejects that.
//
// Only the resolved flavors are in scope. Whether a resolution is usable for topology is
// AssignTopology's judgement, and the rejections it raises are asserted in TestAssignTopology.
func TestAssignFlavors_LeaderWorkerSetTASFlavor(t *testing.T) {
	resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"tas-a":   utiltestingapi.MakeResourceFlavor("tas-a").TopologyName("tas-topo-a").Obj(),
		"tas-b":   utiltestingapi.MakeResourceFlavor("tas-b").TopologyName("tas-topo-b").Obj(),
		"non-tas": utiltestingapi.MakeResourceFlavor("non-tas").Obj(),
	}
	topologies := []*kueue.Topology{
		utiltestingapi.MakeTopology("tas-topo-a").Levels(corev1.LabelHostname).Obj(),
		utiltestingapi.MakeTopology("tas-topo-b").Levels(corev1.LabelHostname).Obj(),
	}

	cases := map[string]struct {
		wlPods            []kueue.PodSet
		admission         *kueue.Admission
		counts            workload.PodSetsCounts
		clusterQueue      kueue.ClusterQueue
		wantPodSetFlavors map[kueue.PodSetReference]ResourceAssignment
		wantPodSets       []kueue.PodSetReference
		wantCounts        map[kueue.PodSetReference]int32
	}{
		"leader without a managed request infers the group's TAS flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group1").
					Obj(),
				*utiltestingapi.MakePodSet("worker", 1).
					Request("example.com/gpu-a", "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-a").
						Resource("example.com/gpu-a", "4").
						Obj(),
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-b").
						Resource(corev1.ResourceMemory, "8Gi").
						Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				"leader": {"example.com/gpu-a": {Name: "tas-a", Mode: Fit}},
				"worker": {"example.com/gpu-a": {Name: "tas-a", Mode: Fit}},
			},
		},
		"leader without a group is rejected (ClusterQueue-wide fallback is not supported)": {
			// Current behavior: a no-request PodSet without PodSetGroup does not inherit
			// a TAS flavor from ClusterQueue-wide state.
			// Potential future support: allow a ClusterQueue-wide fallback if requested.
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj(),
				*utiltestingapi.MakePodSet("worker", 1).
					Request("example.com/gpu-a", "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-a").
						Resource("example.com/gpu-a", "4").
						Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				"leader": {},
				"worker": {"example.com/gpu-a": {Name: "tas-a", Mode: Fit}},
			},
		},
		"peers in the same group resolving to different TAS flavors are rejected": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group1").
					Obj(),
				*utiltestingapi.MakePodSet("worker-a", 1).
					Request("example.com/gpu-a", "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group1").
					Obj(),
				*utiltestingapi.MakePodSet("worker-b", 1).
					Request("example.com/gpu-b", "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-a").
						Resource("example.com/gpu-a", "4").
						Obj(),
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-b").
						Resource("example.com/gpu-b", "4").
						Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				"leader":   {"example.com/gpu-a": {Name: "tas-a", Mode: Fit}, "example.com/gpu-b": {Name: "tas-b", Mode: Fit}},
				"worker-a": {"example.com/gpu-a": {Name: "tas-a", Mode: Fit}},
				"worker-b": {"example.com/gpu-b": {Name: "tas-b", Mode: Fit}},
			},
		},
		"multiple groups: leaders infer flavors from their own groups": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader1", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group1").
					Obj(),
				*utiltestingapi.MakePodSet("worker1", 1).
					Request("example.com/gpu-a", "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group1").
					Obj(),
				*utiltestingapi.MakePodSet("leader2", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group2").
					Obj(),
				*utiltestingapi.MakePodSet("worker2", 1).
					Request("example.com/gpu-b", "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group2").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-a").
						Resource("example.com/gpu-a", "4").
						Obj(),
				).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-b").
						Resource("example.com/gpu-b", "4").
						Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				// Verify both leaders inferred their flavors from their groups
				"leader1": {"example.com/gpu-a": {Name: "tas-a", Mode: Fit}},
				"worker1": {"example.com/gpu-a": {Name: "tas-a", Mode: Fit}},
				"leader2": {"example.com/gpu-b": {Name: "tas-b", Mode: Fit}},
				"worker2": {"example.com/gpu-b": {Name: "tas-b", Mode: Fit}},
			},
		},
		"leader in group where peer resolves to non-TAS flavor is rejected": {
			// Exercises the topology-group TAS fallback path in resolvePodSetFlavors:
			// tasFlavorsOnly returns empty because the group's resolved flavor is non-TAS.
			// With no TAS flavors available in cq.TASFlavors, the leader ends up with empty
			// Flavors and podSetTopologyRequest returns ErrNoTASCacheInformation (checked
			// before onlyTASFlavor).
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group1").
					Obj(),
				*utiltestingapi.MakePodSet("worker", 1).
					Request("example.com/gpu-a", "1").
					PodSetGroup("group1").
					Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("non-tas").
						Resource("example.com/gpu-a", "4").
						Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				"leader": {},
				"worker": {"example.com/gpu-a": {Name: "non-tas", Mode: Fit}},
			},
		},
		"second pass: a non-adjacent group keeps its own flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("g").Obj(),
				*utiltestingapi.MakePodSet("other", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("worker", 2).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("g").Obj(),
			},
			admission: utiltestingapi.MakeAdmission("test-clusterqueue").PodSets(
				utiltestingapi.MakePodSetAssignment("leader").Count(1).Assignment(corev1.ResourceCPU, "tas-a", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("worker").Count(2).Assignment(corev1.ResourceCPU, "tas-a", "2").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("other").Count(1).Assignment(corev1.ResourceCPU, "tas-b", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
			).Obj(),
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-a").Resource(corev1.ResourceCPU, "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("tas-b").Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				"leader": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"worker": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"other":  {corev1.ResourceCPU: {Name: "tas-b", Mode: Fit}},
			},
			wantPodSets: []kueue.PodSetReference{"leader", "worker", "other"},
		},
		"second pass: a non-adjacent leader without requests keeps the group's TAS flavor": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("worker", 2).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("g").Obj(),
				*utiltestingapi.MakePodSet("other", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("leader", 1).
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("g").Obj(),
			},
			admission: utiltestingapi.MakeAdmission("test-clusterqueue").PodSets(
				utiltestingapi.MakePodSetAssignment("worker").Count(2).Assignment(corev1.ResourceCPU, "tas-a", "2").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("leader").Count(1).Flavor(corev1.ResourceCPU, "tas-a").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("other").Count(1).Assignment(corev1.ResourceCPU, "tas-b", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
			).Obj(),
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-a").Resource(corev1.ResourceCPU, "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("tas-b").Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				"worker": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"leader": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"other":  {corev1.ResourceCPU: {Name: "tas-b", Mode: Fit}},
			},
			wantPodSets: []kueue.PodSetReference{"worker", "leader", "other"},
		},
		"second pass: a numeric group name does not match an ungrouped PodSet's admission position": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("x", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("3").Obj(),
				*utiltestingapi.MakePodSet("p", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("q", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("z", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("3").Obj(),
			},
			admission: utiltestingapi.MakeAdmission("test-clusterqueue").PodSets(
				utiltestingapi.MakePodSetAssignment("x").Count(1).Assignment(corev1.ResourceCPU, "tas-a", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("z").Count(1).Assignment(corev1.ResourceCPU, "tas-a", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("p").Count(1).Assignment(corev1.ResourceCPU, "tas-b", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("q").Count(1).Assignment(corev1.ResourceCPU, "tas-b", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
			).Obj(),
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-a").Resource(corev1.ResourceCPU, "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("tas-b").Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				"x": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"z": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"p": {corev1.ResourceCPU: {Name: "tas-b", Mode: Fit}},
				"q": {corev1.ResourceCPU: {Name: "tas-b", Mode: Fit}},
			},
			wantPodSets: []kueue.PodSetReference{"x", "z", "p", "q"},
		},
		"second pass: a numeric group name does not match an ungrouped PodSet's spec position": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("x", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("1").Obj(),
				*utiltestingapi.MakePodSet("p", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("q", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("z", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("1").Obj(),
			},
			admission: utiltestingapi.MakeAdmission("test-clusterqueue").PodSets(
				utiltestingapi.MakePodSetAssignment("x").Count(1).Assignment(corev1.ResourceCPU, "tas-a", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("z").Count(1).Assignment(corev1.ResourceCPU, "tas-a", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("p").Count(1).Assignment(corev1.ResourceCPU, "tas-b", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("q").Count(1).Assignment(corev1.ResourceCPU, "tas-b", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
			).Obj(),
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-a").Resource(corev1.ResourceCPU, "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("tas-b").Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				"x": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"z": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"p": {corev1.ResourceCPU: {Name: "tas-b", Mode: Fit}},
				"q": {corev1.ResourceCPU: {Name: "tas-b", Mode: Fit}},
			},
			wantPodSets: []kueue.PodSetReference{"x", "z", "p", "q"},
		},
		"a numeric group name does not match an ungrouped PodSet's spec position": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("x", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("1").Obj(),
				*utiltestingapi.MakePodSet("p", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("z", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("1").Obj(),
			},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-a").Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				"x": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"z": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"p": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
			},
			wantPodSets: []kueue.PodSetReference{"x", "z", "p"},
		},
		"second pass: reduced counts apply to their own non-adjacent PodSets": {
			wlPods: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("g").Obj(),
				*utiltestingapi.MakePodSet("other", 3).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).Obj(),
				*utiltestingapi.MakePodSet("worker", 4).Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).PodSetGroup("g").Obj(),
			},
			admission: utiltestingapi.MakeAdmission("test-clusterqueue").PodSets(
				utiltestingapi.MakePodSetAssignment("leader").Count(1).Assignment(corev1.ResourceCPU, "tas-a", "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("worker").Count(4).Assignment(corev1.ResourceCPU, "tas-a", "4").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
				utiltestingapi.MakePodSetAssignment("other").Count(3).Assignment(corev1.ResourceCPU, "tas-b", "3").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
			).Obj(),
			counts: workload.PodSetsCounts{"leader": 1, "other": 2, "worker": 3},
			clusterQueue: *utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-a").Resource(corev1.ResourceCPU, "10").Obj(),
					*utiltestingapi.MakeFlavorQuotas("tas-b").Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj(),
			wantPodSetFlavors: map[kueue.PodSetReference]ResourceAssignment{
				"leader": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"worker": {corev1.ResourceCPU: {Name: "tas-a", Mode: Fit}},
				"other":  {corev1.ResourceCPU: {Name: "tas-b", Mode: Fit}},
			},
			wantPodSets: []kueue.PodSetReference{"leader", "worker", "other"},
			wantCounts:  map[kueue.PodSetReference]int32{"leader": 1, "worker": 3, "other": 2},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			wl := &kueue.Workload{Spec: kueue.WorkloadSpec{PodSets: tc.wlPods}}
			if tc.admission != nil {
				wl = utiltestingapi.MakeWorkload("wl", "default").PodSets(tc.wlPods...).ReserveQuotaAt(tc.admission, time.Now()).Obj()
			}
			wlInfo := workload.NewInfo(log, wl)

			cache := schdcache.New(utiltesting.NewFakeClient())
			if err := cache.AddClusterQueue(ctx, &tc.clusterQueue); err != nil {
				t.Fatalf("Failed to add CQ to cache: %v", err)
			}
			for _, rf := range resourceFlavors {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}
			for _, topology := range topologies {
				cache.AddOrUpdateTopology(log, topology)
			}
			nodes := []corev1.Node{
				*testingnode.MakeNode("tas-node-a").
					Label(corev1.LabelHostname, "tas-node-a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourcePods: resource.MustParse("32"),
						"example.com/gpu-a": resource.MustParse("4"),
						"example.com/gpu-b": resource.MustParse("4"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("tas-node-b").
					Label(corev1.LabelHostname, "tas-node-b").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourcePods: resource.MustParse("32"),
						"example.com/gpu-a": resource.MustParse("4"),
						"example.com/gpu-b": resource.MustParse("4"),
					}).
					Ready().
					Obj(),
			}
			for i := range nodes {
				cache.TASCache().SyncNode(&nodes[i])
			}
			if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort(tc.clusterQueue.Spec.CohortName).Obj()); err != nil {
				t.Fatalf("Failed to create a cohort: %v", err)
			}

			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			cq := snapshot.ClusterQueue(kueue.ClusterQueueReference(tc.clusterQueue.Name))
			if cq == nil {
				t.Fatalf("Failed to create CQ snapshot")
			}

			assigner := New(wlInfo, cq, resourceFlavors, false, &testOracle{}, nil, configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0)
			assignment := assigner.AssignFlavors(ctx, log, tc.counts)

			gotFlavors := map[kueue.PodSetReference]ResourceAssignment{}
			gotPodSets := make([]kueue.PodSetReference, 0, len(assignment.PodSets))
			gotCounts := make(map[kueue.PodSetReference]int32, len(assignment.PodSets))
			for _, ps := range assignment.PodSets {
				gotFlavors[ps.Name] = ps.Flavors
				gotPodSets = append(gotPodSets, ps.Name)
				gotCounts[ps.Name] = ps.Count
			}
			if diff := cmp.Diff(tc.wantPodSetFlavors, gotFlavors, cmpopts.IgnoreUnexported(FlavorAssignment{}), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("podSet flavors mismatch (-want,+got):\n%s", diff)
			}
			if tc.wantPodSets != nil {
				if diff := cmp.Diff(tc.wantPodSets, gotPodSets); diff != "" {
					t.Errorf("podSet order mismatch (-want,+got):\n%s", diff)
				}
			}
			if tc.wantCounts != nil {
				if diff := cmp.Diff(tc.wantCounts, gotCounts); diff != "" {
					t.Errorf("podSet counts mismatch (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

// TestAssignFlavorsConflictingNodeLabelsAcrossPodSetsAreAllowed verifies that
// the conflicting node label check runs per PodSet: two PodSets of one topology
// group may use flavors that set the same node label key to different values,
// because each PodSet runs on its own nodes within the shared topology domain.
// Only flavors resolved for the same PodSet have to agree.
func TestAssignFlavorsConflictingNodeLabelsAcrossPodSetsAreAllowed(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.FailAdmissionOnConflictingFlavorLabels, true)
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	ctx, log := utiltesting.ContextWithLog(t)

	resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"tas-a": utiltestingapi.MakeResourceFlavor("tas-a").
			TopologyName("tas-topo").
			NodeLabel("pool", "a").
			Obj(),
		"tas-b": utiltestingapi.MakeResourceFlavor("tas-b").
			TopologyName("tas-topo").
			NodeLabel("pool", "b").
			Obj(),
	}
	topology := utiltestingapi.MakeTopology("tas-topo").Levels("rack", corev1.LabelHostname).Obj()
	wl := utiltestingapi.MakeWorkload("wl", "default").
		PodSets(
			*utiltestingapi.MakePodSet("a", 1).
				Request("example.com/gpu-a", "1").
				RequiredTopologyRequest("rack").
				PodSetGroup("group1").
				Obj(),
			*utiltestingapi.MakePodSet("b", 1).
				Request("example.com/gpu-b", "1").
				RequiredTopologyRequest("rack").
				PodSetGroup("group1").
				Obj(),
		).Obj()
	clusterQueue := utiltestingapi.MakeClusterQueue("test-clusterqueue").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("tas-a").
				Resource("example.com/gpu-a", "1").
				Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("tas-b").
				Resource("example.com/gpu-b", "1").
				Obj(),
		).Obj()

	wlInfo := workload.NewInfo(log, wl)
	cache := schdcache.New(utiltesting.NewFakeClient())
	if err := cache.AddClusterQueue(ctx, clusterQueue); err != nil {
		t.Fatalf("Failed to add CQ to cache: %v", err)
	}
	for _, rf := range resourceFlavors {
		cache.AddOrUpdateResourceFlavor(log, rf)
	}
	cache.AddOrUpdateTopology(log, topology)
	nodes := []corev1.Node{
		*testingnode.MakeNode("node-a").
			Label(corev1.LabelHostname, "node-a").
			Label("rack", "rack-1").
			Label("pool", "a").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourcePods: resource.MustParse("32"),
				"example.com/gpu-a": resource.MustParse("1"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("node-b").
			Label(corev1.LabelHostname, "node-b").
			Label("rack", "rack-1").
			Label("pool", "b").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourcePods: resource.MustParse("32"),
				"example.com/gpu-b": resource.MustParse("1"),
			}).
			Ready().
			Obj(),
	}
	for i := range nodes {
		cache.TASCache().SyncNode(&nodes[i])
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error while building snapshot: %v", err)
	}
	cq := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))
	if cq == nil {
		t.Fatal("Failed to get CQ snapshot")
	}

	assigner := New(wlInfo, cq, resourceFlavors, false, &testOracle{}, nil, configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0)
	assignment := assigner.AssignFlavors(ctx, log, nil)
	if got := assignment.RepresentativeMode(); got != Fit {
		t.Fatalf("RepresentativeMode() = %v, want Fit; podSets = %+v", got, assignment.PodSets)
	}
	wantFlavors := map[kueue.PodSetReference]ResourceAssignment{
		"a": {"example.com/gpu-a": {Name: "tas-a", Mode: Fit}},
		"b": {"example.com/gpu-b": {Name: "tas-b", Mode: Fit}},
	}
	gotFlavors := make(map[kueue.PodSetReference]ResourceAssignment, len(assignment.PodSets))
	for _, ps := range assignment.PodSets {
		gotFlavors[ps.Name] = ps.Flavors
	}
	if diff := cmp.Diff(wantFlavors, gotFlavors, cmpopts.IgnoreUnexported(FlavorAssignment{}), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("podSet flavors mismatch (-want,+got):\n%s", diff)
	}
}

// TestAssignFlavors_TopologySpreadingRequiresLevel verifies that a flavor whose
// topology is missing a level named by a Required topology-spreading rule is
// rejected during flavor assignment, rather than silently admitted with
// spreading left unenforced.
func TestAssignFlavors_TopologySpreadingRequiresLevel(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASTopologySpreading, true)

	const spreadingAnnotation = `{"workloadLabelSelectors":[{"key":"app","operator":"In","values":["main"]}],"rules":[{"topologyKey":"rack","maxShareAllowingPlacement":"0.5","enforcementMode":"Required"}]}`

	resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"tas-with-rack":    utiltestingapi.MakeResourceFlavor("tas-with-rack").TopologyName("topo-with-rack").Obj(),
		"tas-without-rack": utiltestingapi.MakeResourceFlavor("tas-without-rack").TopologyName("topo-without-rack").Obj(),
	}
	topologies := []*kueue.Topology{
		utiltestingapi.MakeTopology("topo-with-rack").Levels("rack", corev1.LabelHostname).Obj(),
		utiltestingapi.MakeTopology("topo-without-rack").Levels(corev1.LabelHostname).Obj(),
	}

	cases := map[string]struct {
		flavor           kueue.ResourceFlavorReference
		explicitTopology bool
		wantFit          bool
		wantErrIn        string
	}{
		"explicit TAS: flavor's topology lacks the rule's level: rejected": {
			flavor:           "tas-without-rack",
			explicitTopology: true,
			wantFit:          false,
			wantErrIn:        "topology spreading",
		},
		"explicit TAS: flavor's topology has the rule's level: admitted": {
			flavor:           "tas-with-rack",
			explicitTopology: true,
			wantFit:          true,
		},
		"implied TAS: flavor's topology lacks the rule's level: rejected": {
			flavor:           "tas-without-rack",
			explicitTopology: false,
			wantFit:          false,
			wantErrIn:        "topology spreading",
		},
		"implied TAS: flavor's topology has the rule's level: admitted": {
			flavor:           "tas-with-rack",
			explicitTopology: false,
			wantFit:          true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			psBuilder := utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
				Request(corev1.ResourceCPU, "1").
				Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: spreadingAnnotation})
			if tc.explicitTopology {
				psBuilder = psBuilder.RequiredTopologyRequest(corev1.LabelHostname)
			}
			wlPods := []kueue.PodSet{*psBuilder.Obj()}
			wlInfo := workload.NewInfo(log, &kueue.Workload{Spec: kueue.WorkloadSpec{PodSets: wlPods}})

			clusterQueue := utiltestingapi.MakeClusterQueue("test-clusterqueue").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas(string(tc.flavor)).
						Resource(corev1.ResourceCPU, "4").
						Obj(),
				).Obj()

			cache := schdcache.New(utiltesting.NewFakeClient())
			if err := cache.AddClusterQueue(ctx, clusterQueue); err != nil {
				t.Fatalf("Failed to add CQ to cache: %v", err)
			}
			for _, rf := range resourceFlavors {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}
			for _, topology := range topologies {
				cache.AddOrUpdateTopology(log, topology)
			}
			node := testingnode.MakeNode("tas-node").
				Label("rack", "rack-a").
				Label(corev1.LabelHostname, "tas-node").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourcePods: resource.MustParse("32"),
					corev1.ResourceCPU:  resource.MustParse("4"),
				}).
				Ready().
				Obj()
			cache.TASCache().SyncNode(node)
			if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort(clusterQueue.Spec.CohortName).Obj()); err != nil {
				t.Fatalf("Failed to create a cohort: %v", err)
			}

			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			cq := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))
			if cq == nil {
				t.Fatalf("Failed to create CQ snapshot")
			}

			flvAssigner := New(wlInfo, cq, resourceFlavors, false, &testOracle{}, nil, configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0)
			assignment := flvAssigner.AssignFlavors(ctx, log, nil)

			status := assignment.PodSets[0].Status
			if got := status.IsFit(); got != tc.wantFit {
				t.Errorf("PodSet fit = %v, want %v (message: %q)", got, tc.wantFit, status.Message())
			}
			if tc.wantErrIn != "" && !strings.Contains(status.Message(), tc.wantErrIn) {
				t.Errorf("PodSet status message = %q, want it to contain %q", status.Message(), tc.wantErrIn)
			}
		})
	}
}

func TestWorkloadsTopologyRequests_RequiredTopologyRejectedForElasticWorkloadSlices(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithTAS, true)

	assignment := Assignment{
		PodSets: []PodSetAssignment{
			{Name: "leader", Flavors: ResourceAssignment{}, Count: 1, Status: *NewStatus()},
			{Name: "worker", Flavors: ResourceAssignment{"example.com/gpu": {Name: "tas", Mode: Fit}}, Count: 1, Status: *NewStatus()},
		},
	}
	wl := workload.NewInfo(log, &kueue.Workload{
		Annotations: map[string]string{
			"kueue.x-k8s.io/elastic-job": "true",
		},
		Spec: kueue.WorkloadSpec{
			PodSets: []kueue.PodSet{
				*utiltestingapi.MakePodSet("leader", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group1").
					Obj(),
				*utiltestingapi.MakePodSet("worker", 1).
					Request("example.com/gpu", "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					PodSetGroup("group1").
					Obj(),
			},
		},
	})
	cq := schdcache.ClusterQueueSnapshot{
		TASFlavors: map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{
			"tas": {},
		},
		ResourceGroups: []resourcegroups.ResourceGroup{
			{
				CoveredResources: sets.New(corev1.ResourceName("example.com/gpu")),
				Flavors:          []kueue.ResourceFlavorReference{"tas"},
			},
		},
	}

	_ = assignment.WorkloadsTopologyRequests(testr.New(t), wl, &cq)

	if !errors.Is(assignment.PodSets[0].Status.err, ErrElasticRequiredTopologyNotSupported) {
		t.Fatalf("expected leader podSet error to be %v, got %v", ErrElasticRequiredTopologyNotSupported, assignment.PodSets[0].Status.err)
	}
}

func TestTasFlavorsOnly(t *testing.T) {
	tasFlavors := map[kueue.ResourceFlavorReference]*schdcache.TASFlavorSnapshot{"tas": {}}
	in := ResourceAssignment{
		"example.com/gpu":  {Name: "tas", Mode: Fit},
		corev1.ResourceCPU: {Name: "quota", Mode: Fit},
	}
	want := ResourceAssignment{
		"example.com/gpu": {Name: "tas", Mode: Fit},
	}
	got := tasFlavorsOnly(in, tasFlavors)
	if diff := cmp.Diff(want, got, cmpopts.IgnoreUnexported(FlavorAssignment{})); diff != "" {
		t.Errorf("tasFlavorsOnly() mismatch (-want,+got):\n%s", diff)
	}
}

// Two TAS flavors with one node each, addressed by hostname. Each node holds 4 CPU, so a
// request above that cannot be placed however much quota the ClusterQueue has.
func bookmarkTestFlavors() map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor {
	return map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"flavor-1": utiltestingapi.MakeResourceFlavor("flavor-1").
			NodeLabel("flavor", "one").TopologyName("topology-1").Obj(),
		"flavor-2": utiltestingapi.MakeResourceFlavor("flavor-2").
			NodeLabel("flavor", "two").TopologyName("topology-2").Obj(),
	}
}

func bookmarkTestNodes() []corev1.Node {
	return []corev1.Node{
		*testingnode.MakeNode("node-1").
			Label("flavor", "one").
			Label(corev1.LabelHostname, "node-1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("32"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("node-2").
			Label("flavor", "two").
			Label(corev1.LabelHostname, "node-2").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("32"),
			}).
			Ready().
			Obj(),
	}
}

// newBookmarkSnapshot builds a snapshot with the two TAS flavors above, a ClusterQueue
// holding nominalPerFlavor on each of them, and a sibling ClusterQueue in the same cohort
// lending cohortSpare, so that a request beyond nominal is reachable by borrowing.
func newBookmarkSnapshot(
	ctx context.Context,
	t *testing.T,
	log logr.Logger,
	nominalPerFlavor, cohortSpare string,
	fungibility kueue.FlavorFungibility,
) (*schdcache.ClusterQueueSnapshot, *schdcache.Snapshot) {
	t.Helper()

	clusterQueue := utiltestingapi.MakeClusterQueue("cq").
		Cohort("cohort").
		FlavorFungibility(fungibility).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("flavor-1").Resource(corev1.ResourceCPU, nominalPerFlavor).Obj(),
			*utiltestingapi.MakeFlavorQuotas("flavor-2").Resource(corev1.ResourceCPU, nominalPerFlavor).Obj(),
		).
		Obj()
	sibling := utiltestingapi.MakeClusterQueue("sibling").
		Cohort("cohort").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("flavor-1").Resource(corev1.ResourceCPU, cohortSpare).Obj(),
			*utiltestingapi.MakeFlavorQuotas("flavor-2").Resource(corev1.ResourceCPU, cohortSpare).Obj(),
		).
		Obj()

	cache := schdcache.New(utiltesting.NewFakeClient())
	for _, rf := range bookmarkTestFlavors() {
		cache.AddOrUpdateResourceFlavor(log, rf)
	}
	for _, topology := range []*kueue.Topology{
		utiltestingapi.MakeTopology("topology-1").Levels(corev1.LabelHostname).Obj(),
		utiltestingapi.MakeTopology("topology-2").Levels(corev1.LabelHostname).Obj(),
	} {
		cache.AddOrUpdateTopology(log, topology)
	}
	nodes := bookmarkTestNodes()
	for i := range nodes {
		cache.TASCache().SyncNode(&nodes[i])
	}
	if err := cache.AddClusterQueue(ctx, clusterQueue); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}
	if err := cache.AddClusterQueue(ctx, sibling); err != nil {
		t.Fatalf("adding sibling ClusterQueue: %v", err)
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}
	cqSnapshot := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))
	if cqSnapshot == nil {
		t.Fatalf("ClusterQueue missing from snapshot")
	}
	return cqSnapshot, snapshot
}

// bookmarkTestWorkload is a single pod requesting cpu on a required hostname topology.
func bookmarkTestWorkload(log logr.Logger, request string) *workload.Info {
	return workload.NewInfo(log, utiltestingapi.MakeWorkload("wl", "default").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, request).
			Obj()).
		Obj())
}

// nodeUsageOnFlavorOne consumes cpu on node-1 without charging the ClusterQueue's quota,
// as happens when another ClusterQueue shares the nodes through the same flavor.
func nodeUsageOnFlavorOne(cpu string) workload.TASUsage {
	return workload.TASUsage{
		"flavor-1": []workload.TopologyDomainRequests{{
			Values: []string{"node-1"},
			SinglePodRequests: resources.NewRequestsFromResourceList(corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse(cpu),
			}),
			Count: 1,
		}},
	}
}

// bookmarkTestCycle is the scheduling cycle these tests assign in. Nomination and any
// in-cycle recomputation share it, matching the scheduler.
const bookmarkTestCycle int64 = 7

// triedFlavors reads the bookmark the assignment recorded for the first PodSet.
func triedFlavors(a Assignment, res corev1.ResourceName) (sets.Set[kueue.ResourceFlavorReference], bool) {
	if len(a.FlavorScanState.TriedFlavors) == 0 {
		return nil, false
	}
	tried, ok := a.FlavorScanState.TriedFlavors[0][res]
	return tried, ok
}

// TestAssignFlavors_RecordsTriedFlavors pins down what the cross-cycle flavor
// bookmark holds for each shape the flavor scan can take.
//
// TriedFlavors records the set of flavors attempted for a PodSet resource across cycles,
// so it carries progress whenever at least one flavor remains untried in the ResourceGroup.
// When all flavors in the ResourceGroup have been tried it is reset to nil, which means
// "start over from the first flavor".
//
// The bookmark is written inside findFlavorForPodSets, so it is settled by the time
// AssignFlavors returns and nothing the topology pass does afterwards can change it. That
// is the point of the two "quota fits but ..." cases: quota accepts flavor-1 and records
// it, and the assignment is still requeued later carrying that usable bookmark because TAS
// went on to reject the flavor. What TAS then decides is asserted in TestAssignTopology.
func TestAssignFlavors_RecordsTriedFlavors(t *testing.T) {
	cases := map[string]struct {
		// nominalPerFlavor is the ClusterQueue's nominal quota on each flavor.
		nominalPerFlavor string
		// cohortSpare is the sibling ClusterQueue's nominal quota, lendable to ours.
		cohortSpare string
		// request is what the Workload's single pod asks for.
		request string
		// clusterQueueUsage pre-consumes quota so the request cannot fit outright.
		// CPU amounts are milli-units, so 10 CPU is 10_000.
		clusterQueueUsage resources.FlavorResourceQuantities
		// nodeUsage pre-consumes capacity on node-1 without charging quota.
		nodeUsage workload.TASUsage
		// simulationResult lets a flavor report whether preemption could help.
		simulationResult map[resources.FlavorResource]simulationResultForFlavor
		fungibility      kueue.FlavorFungibility
		// initialTriedFlavors simulates resuming a scan with flavors already tried in previous cycles.
		initialTriedFlavors sets.Set[kueue.ResourceFlavorReference]

		// wantMode is the mode as the quota scan leaves it, which is not always the mode
		// the workload ends the cycle in.
		wantMode           FlavorAssignmentMode
		wantAssignedFlavor kueue.ResourceFlavorReference
		wantTriedFlavors   sets.Set[kueue.ResourceFlavorReference]
	}{
		"quota and topology both fit on the first flavor: bookmark names it": {
			nominalPerFlavor: "10",
			cohortSpare:      "0",
			request:          "2",
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			wantMode:         Fit,
			wantTriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-1"),
		},
		"quota fits but the pod is larger than any node: bookmark still names the first flavor": {
			nominalPerFlavor: "10",
			cohortSpare:      "0",
			request:          "6",
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			// Quota alone is happy: 6 CPU is well within the nominal 10, so the scan stops
			// on flavor-1 at Fit and records it. No node has 6 CPU, so TAS will later
			// demote this all the way to NoFit - see TestAssignTopology - but by then the
			// bookmark has been written and still points at flavor-1.
			wantMode:         Fit,
			wantTriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-1"),
		},
		"quota fits but the topology is fragmented: bookmark still names the first flavor": {
			nominalPerFlavor: "10",
			cohortSpare:      "0",
			// The pod would fit node-1 on its own, so this is fragmentation rather than a
			// pod that is structurally too large: 2 of the node's 4 CPU are already taken,
			// leaving too little for a required-topology request of 3.
			request:   "3",
			nodeUsage: nodeUsageOnFlavorOne("2"),
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			// nodeUsage consumes node capacity without charging quota, so the quota scan
			// is unaware of the fragmentation and stops on flavor-1 at Fit. TAS later
			// demotes it to Preempt, the shape reported in #13658, and the bookmark
			// written here still points at flavor-1.
			wantMode:         Fit,
			wantTriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-1"),
		},
		"fits only by borrowing: bookmark records only the selected flavor": {
			nominalPerFlavor: "1",
			cohortSpare:      "20",
			request:          "2",
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			// Both flavors are viable borrowing candidates; only the selected bestAssignment
			// (flavor-1) is marked as tried so flavor-2 remains untried for the next cycle.
			wantMode:         Fit,
			wantTriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-1"),
		},
		"fits only by borrowing, but WhenCanBorrow is MayStopSearch: bookmark names the first flavor": {
			nominalPerFlavor: "1",
			cohortSpare:      "20",
			request:          "2",
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.MayStopSearch,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			wantMode:         Fit,
			wantTriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-1"),
		},
		"needs preemption and candidates exist: bookmark names the first flavor": {
			nominalPerFlavor: "2",
			cohortSpare:      "0",
			request:          "2",
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				{Flavor: "flavor-2", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: {policy.Preempt, 0},
				{Flavor: "flavor-2", Resource: corev1.ResourceCPU}: {policy.Preempt, 0},
			},
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.MayStopSearch,
				WhenCanPreempt: kueue.MayStopSearch,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			wantMode:         Preempt,
			wantTriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-1"),
		},
		"needs preemption but no candidates: bookmark says start over whatever the policy": {
			nominalPerFlavor: "2",
			cohortSpare:      "0",
			request:          "2",
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				{Flavor: "flavor-2", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 0},
				{Flavor: "flavor-2", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 0},
			},
			// Both knobs are the conservative setting, yet shouldTryNextFlavor returns
			// true for noPreemptionCandidates before either policy is consulted, so no
			// fungibility configuration can stop the scan here.
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.MayStopSearch,
				WhenCanPreempt: kueue.MayStopSearch,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			wantMode:         Preempt,
			wantTriedFlavors: nil,
		},
		"needs preemption and candidates exist on multiple flavors; WhenCanPreempt=TryNextFlavor: bookmark records only the selected candidate": {
			nominalPerFlavor: "2",
			cohortSpare:      "0",
			request:          "2",
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				{Flavor: "flavor-2", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: {policy.Preempt, 0},
				{Flavor: "flavor-2", Resource: corev1.ResourceCPU}: {policy.Preempt, 0},
			},
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			wantMode:           Preempt,
			wantAssignedFlavor: "flavor-1",
			wantTriedFlavors:   sets.New[kueue.ResourceFlavorReference]("flavor-1"),
		},
		"needs preemption and previous flavor was already tried; WhenCanPreempt=TryNextFlavor: advances to next flavor and resets bookmark": {
			nominalPerFlavor: "2",
			cohortSpare:      "0",
			request:          "2",
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
				{Flavor: "flavor-2", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: {policy.Preempt, 0},
				{Flavor: "flavor-2", Resource: corev1.ResourceCPU}: {policy.Preempt, 0},
			},
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			initialTriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-1"),
			wantMode:            Preempt,
			wantAssignedFlavor:  "flavor-2",
			wantTriedFlavors:    nil,
		},
		"first flavor requires preemption and second flavor fits quota with WhenCanPreempt=TryNextFlavor: selects second flavor and records it as tried": {
			nominalPerFlavor: "2",
			cohortSpare:      "0",
			request:          "2",
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: {policy.Preempt, 0},
			},
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			wantMode:           Fit,
			wantAssignedFlavor: "flavor-2",
			wantTriedFlavors:   sets.New[kueue.ResourceFlavorReference]("flavor-2"),
		},
		"first flavor requires preemption and second flavor with ghost quota was already tried with WhenCanPreempt=TryNextFlavor: falls back to first flavor with preemption": {
			nominalPerFlavor: "2",
			cohortSpare:      "0",
			request:          "2",
			clusterQueueUsage: resources.FlavorResourceQuantities{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: {policy.Preempt, 0},
			},
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			initialTriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-2"),
			wantMode:            Preempt,
			wantAssignedFlavor:  "flavor-1",
			wantTriedFlavors:    nil,
		},
		"remaining untried flavor was removed from ClusterQueue: scan starts over from the first flavor": {
			nominalPerFlavor: "10",
			cohortSpare:      "0",
			request:          "2",
			fungibility: kueue.FlavorFungibility{
				WhenCanBorrow:  kueue.TryNextFlavor,
				WhenCanPreempt: kueue.TryNextFlavor,
				Preference:     new(kueue.PreemptionOverBorrowing),
			},
			// In previous cycles the ClusterQueue had [flavor-1, flavor-2, flavor-3] and
			// flavor-1 and flavor-2 were tried. Before this cycle, the untried flavor-3
			// was removed from the ClusterQueue, leaving only [flavor-1, flavor-2].
			initialTriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-1", "flavor-2"),
			wantMode:            Fit,
			wantAssignedFlavor:  "flavor-1",
			wantTriedFlavors:    sets.New[kueue.ResourceFlavorReference]("flavor-1"),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			cqSnapshot, _ := newBookmarkSnapshot(ctx, t, log, tc.nominalPerFlavor, tc.cohortSpare, tc.fungibility)
			if tc.clusterQueueUsage != nil {
				cqSnapshot.AddUsage(workload.Usage{Quota: workload.ResourceUsage{Assigned: tc.clusterQueueUsage}})
			}
			if tc.nodeUsage != nil {
				cqSnapshot.AddUsage(workload.Usage{TAS: tc.nodeUsage})
			}

			wlInfo := bookmarkTestWorkload(log, tc.request)
			if len(tc.initialTriedFlavors) > 0 {
				wlInfo.FlavorScanState = &workload.FlavorScanState{
					TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
						{corev1.ResourceCPU: tc.initialTriedFlavors},
					},
				}
			}
			assigner := New(wlInfo, cqSnapshot, bookmarkTestFlavors(), false,
				&testOracle{simulationResult: tc.simulationResult}, nil,
				configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), bookmarkTestCycle)
			assignment := assigner.AssignFlavors(ctx, log, nil)

			if gotMode := assignment.RepresentativeMode(); gotMode != tc.wantMode {
				t.Errorf("RepresentativeMode() = %s, want %s", gotMode, tc.wantMode)
			}
			if tc.wantAssignedFlavor != "" {
				if gotFlavor := assignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != tc.wantAssignedFlavor {
					t.Errorf("Assigned flavor for cpu = %s, want %s", gotFlavor, tc.wantAssignedFlavor)
				}
			}
			got, ok := triedFlavors(assignment, corev1.ResourceCPU)
			if !ok {
				t.Fatalf("no bookmark recorded for cpu; mode was %s", assignment.RepresentativeMode())
			}
			if !got.Equal(tc.wantTriedFlavors) {
				t.Errorf("TriedFlavors for cpu = %v, want %v", got, tc.wantTriedFlavors)
			}
		})
	}
}

// TestRecomputeRecordsTriedFlavors covers the case where quota and topology both fit
// at nomination and the placement is invalidated later in the same cycle, which is what
// triggers the in-cycle recomputation.
//
// This suite deliberately chains both flavor and topology assignment stages
// instead of performing them in isolation.
//
// The recomputation replays flavor assignment with e.FlavorScanState cleared and
// NominationMapping populated so that the nominated flavor is re-evaluated in isolation.
// Whether that second pass still records a non-empty TriedFlavors set for a resource
// tells updateAssignmentIfNeeded whether to retain the nomination's scan state for the
// next cycle or reset it.
//
// Which bookmark that is depends on whether quota still accepts the nominated flavor. If
// quota still accepts it, the bookmark continues to name the nominated flavor while skipping
// non-nominated flavors via NominationMapping without marking them as tried. If quota has
// since tightened so that the nominated flavor has no preemption candidates, the bookmark
// resets to nil ("start over"). Both report the same newMode: Preempt, so a log line alone
// cannot tell them apart.
func TestRecomputeRecordsTriedFlavors(t *testing.T) {
	fungibility := kueue.FlavorFungibility{
		WhenCanBorrow:  kueue.TryNextFlavor,
		WhenCanPreempt: kueue.TryNextFlavor,
		Preference:     new(kueue.PreemptionOverBorrowing),
	}

	cases := map[string]struct {
		// quotaUsageAtRecompute tightens quota before the assignment is replayed.
		quotaUsageAtRecompute resources.FlavorResourceQuantities
		// simulationResult applies to the replayed assignment.
		simulationResult map[resources.FlavorResource]simulationResultForFlavor

		wantRecomputedTriedFlavors sets.Set[kueue.ResourceFlavorReference]
	}{
		"quota still accepts the nominated flavor: bookmark keeps naming it": {
			wantRecomputedTriedFlavors: sets.New[kueue.ResourceFlavorReference]("flavor-1"),
		},
		"quota tightened as well: bookmark says start over": {
			quotaUsageAtRecompute: resources.FlavorResourceQuantities{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
				{Flavor: "flavor-2", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
			},
			simulationResult: map[resources.FlavorResource]simulationResultForFlavor{
				{Flavor: "flavor-1", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 0},
				{Flavor: "flavor-2", Resource: corev1.ResourceCPU}: {policy.NoCandidates, 0},
			},
			// The nominated flavor no longer fits or has preemption candidates on quota,
			// so the bookmark resets to start over.
			wantRecomputedTriedFlavors: nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.TASRecomputeAssignmentWithinSchedulingCycle, true)
			features.SetFeatureGateDuringTest(t, features.RecomputeAssignmentUponPreemptionTargetsOverlap, false)
			ctx, log := utiltesting.ContextWithLog(t)

			// Quota is generous at nomination, so both flavors are accepted on quota
			// grounds and the pod fits an empty node.
			cqSnapshot, snapshot := newBookmarkSnapshot(ctx, t, log, "10", "0", fungibility)
			wlInfo := bookmarkTestWorkload(log, "3")
			flavors := bookmarkTestFlavors()

			// Nomination: quota fits, topology fits, and a placement is produced.
			assigner := New(wlInfo, cqSnapshot, flavors, false, &testOracle{}, nil,
				configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), bookmarkTestCycle)
			// The placement invalidated further down has to
			// be one a real nomination produced, because the whole point is what the
			// second, replayed pass records after the first pass's result goes stale.
			nominated := assigner.AssignFlavors(ctx, log, nil)
			assigner.AssignTopology(ctx, log, &nominated, schdcache.WithNodeFeasibilityEvaluator(snapshot.NativeNodeEvaluator))
			if got := nominated.RepresentativeMode(); got != Fit {
				t.Fatalf("nomination RepresentativeMode() = %s, want %s", got, Fit)
			}
			if nominated.PodSets[0].TopologyAssignment == nil {
				t.Fatal("nomination produced no TopologyAssignment, so there is no placement to invalidate")
			}
			nominatedTried, ok := triedFlavors(nominated, corev1.ResourceCPU)
			if !ok {
				t.Fatal("nomination recorded no bookmark for cpu")
			}
			wantNominated := sets.New[kueue.ResourceFlavorReference]("flavor-1")
			if !nominatedTried.Equal(wantNominated) {
				t.Errorf("nomination TriedFlavors = %v, want %v", nominatedTried, wantNominated)
			}

			// Another Workload admitted later in the same cycle takes most of node-1, so
			// the placement chosen at nomination no longer fits.
			cqSnapshot.AddUsage(workload.Usage{TAS: nodeUsageOnFlavorOne("2")})
			if tc.quotaUsageAtRecompute != nil {
				cqSnapshot.AddUsage(workload.Usage{Quota: workload.ResourceUsage{Assigned: tc.quotaUsageAtRecompute}})
			}

			// The scheduler clears FlavorScanState and pins the nominated flavors before
			// replaying the assignment, so that the recomputation stays on the flavor
			// quota was computed for.
			wlInfo.FlavorScanState = nil
			mapping := workload.PodSetResourcesToFlavors{}
			for _, psa := range nominated.PodSets {
				perResource := workload.ResourceToFlavor{}
				for res, fa := range psa.Flavors {
					perResource[res] = fa.Name
				}
				mapping[psa.Name] = perResource
			}
			wlInfo.NominationMapping = mapping

			assigner = New(wlInfo, cqSnapshot, flavors, false,
				&testOracle{simulationResult: tc.simulationResult}, nil,
				configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), bookmarkTestCycle)
			recomputed := assigner.AssignFlavors(ctx, log, nil)
			if recomputed.RepresentativeMode() != NoFit {
				assigner.AssignTopology(ctx, log, &recomputed, schdcache.WithNodeFeasibilityEvaluator(snapshot.NativeNodeEvaluator))
			}

			recomputedTried, ok := triedFlavors(recomputed, corev1.ResourceCPU)
			if !ok {
				t.Fatalf("recomputation recorded no bookmark for cpu; mode was %s", recomputed.RepresentativeMode())
			}
			if !recomputedTried.Equal(tc.wantRecomputedTriedFlavors) {
				t.Errorf("recomputation TriedFlavors = %v, want %v", recomputedTried, tc.wantRecomputedTriedFlavors)
			}
			// Both shapes report the same mode, which is why a mode log line alone cannot
			// distinguish them.
			if got := recomputed.RepresentativeMode(); got != Preempt {
				t.Errorf("recomputation RepresentativeMode() = %s, want %s", got, Preempt)
			}
		})
	}
}

// TestAssignFlavors_ResumesScanForNonAdjacentPodSetGroup covers that each PodSet resumes
// its own flavor scan when its group's members are not adjacent in the Workload.
func TestAssignFlavors_ResumesScanForNonAdjacentPodSetGroup(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"one":   utiltestingapi.MakeResourceFlavor("one").Obj(),
		"two":   utiltestingapi.MakeResourceFlavor("two").Obj(),
		"three": utiltestingapi.MakeResourceFlavor("three").Obj(),
	}
	clusterQueue := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("one").Resource(corev1.ResourceCPU, "5").Obj(),
			*utiltestingapi.MakeFlavorQuotas("two").Resource(corev1.ResourceCPU, "3").Obj(),
			*utiltestingapi.MakeFlavorQuotas("three").Resource(corev1.ResourceCPU, "3").Obj(),
		).
		Obj()
	cache := schdcache.New(utiltesting.NewFakeClient())
	if err := cache.AddClusterQueue(ctx, clusterQueue); err != nil {
		t.Fatalf("Failed to add CQ to cache: %v", err)
	}
	for _, rf := range resourceFlavors {
		cache.AddOrUpdateResourceFlavor(log, rf)
	}
	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error while building snapshot: %v", err)
	}
	cqSnapshot := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))

	wlInfo := workload.NewInfo(log, utiltestingapi.MakeWorkload("wl", "default").
		PodSets(
			*utiltestingapi.MakePodSet("leader", 1).Request(corev1.ResourceCPU, "1").PodSetGroup("g").Obj(),
			*utiltestingapi.MakePodSet("other", 1).Request(corev1.ResourceCPU, "4").Obj(),
			*utiltestingapi.MakePodSet("worker", 1).Request(corev1.ResourceCPU, "1").PodSetGroup("g").Obj(),
		).
		Obj())
	assignFlavors := func() Assignment {
		return New(wlInfo, cqSnapshot, resourceFlavors, false, &testOracle{}, nil,
			configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0).AssignFlavors(ctx, log, nil)
	}

	// The group stops at flavor one, which leaves too little for other there, and other
	// does not fit on two or three.
	first := assignFlavors()
	if mode := first.RepresentativeMode(); mode != NoFit {
		t.Fatalf("Unexpected representative mode of the first scan: got %s, want %s", mode, NoFit)
	}

	// The group resumes at flavor two, and other starts its scan over and fits on one.
	wlInfo.FlavorScanState = &first.FlavorScanState
	second := assignFlavors()
	if mode := second.RepresentativeMode(); mode != Fit {
		t.Fatalf("Unexpected representative mode of the resumed scan: got %s, want %s", mode, Fit)
	}
	got := make(map[kueue.PodSetReference]kueue.ResourceFlavorReference, len(second.PodSets))
	for _, psa := range second.PodSets {
		got[psa.Name] = psa.Flavors[corev1.ResourceCPU].Name
	}
	want := map[kueue.PodSetReference]kueue.ResourceFlavorReference{"leader": "two", "other": "one", "worker": "two"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Unexpected flavors of the resumed scan (-want,+got):\n%s", diff)
	}
}

// TestAssignTopology exercises FlavorAssigner.AssignTopology on its own. Each case builds
// the Assignment that a previous AssignFlavors pass would have produced, by hand, so the
// entry state is pinned exactly and no quota scan runs.
//
// Note that the inputs of the test cases drop details that do not affect the logic
// of AssignTopology. This means the proposed test case inputs can look similar
// yet expect the prior AssignFLavor to return a different RepresentativeMode
// (e.g. Fit vs Preempt). This would be possible via the existence of other
// nodes with pods reserving quota, affecting the free space available
// on the CQ and thus the initial assignment outcome.
func TestAssignTopology(t *testing.T) {
	// fixture is the entry state a case hands to the runner. cq is kept so the runner can
	// check that the pass left the shared snapshot's capacity as it found it.
	type fixture struct {
		assigner   *FlavorAssigner
		assignment *Assignment
		cq         *schdcache.ClusterQueueSnapshot
		snapshot   *schdcache.Snapshot
	}

	// newFixture builds the entry state for a single bookmarkTestWorkload pod placed on
	// flavor-1 in the given mode. otherUsage is cpu already consumed on node-1 from outside
	// this ClusterQueue's quota, which is what makes "fits on an empty cluster but not on
	// this one" reachable.
	newFixture := func(ctx context.Context, t *testing.T, log logr.Logger, mode FlavorAssignmentMode, request, otherUsage string) fixture {
		t.Helper()
		cq, snapshot := newBookmarkSnapshot(ctx, t, log, "10", "0", kueue.FlavorFungibility{})
		if otherUsage != "" {
			cq.AddUsage(workload.Usage{TAS: nodeUsageOnFlavorOne(otherUsage)})
		}
		wlInfo := bookmarkTestWorkload(log, request)
		ps := PodSetAssignment{
			Name:     kueue.DefaultPodSetName,
			Count:    1,
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(request)},
			Flavors: ResourceAssignment{
				corev1.ResourceCPU: &FlavorAssignment{Name: "flavor-1", Mode: mode},
			},
			// Pre-seeded because markFlavorAttempt only updates an attempt that already
			// exists; it never appends one.
			FlavorAssignmentAttempts: []FlavorAssignmentAttempt{{Flavor: "flavor-1", Mode: mode}},
		}
		if mode != Fit {
			// PodSetAssignment.RepresentativeMode reports Fit whenever the Status carries
			// no reasons, whatever the flavor modes say, so a non-Fit entry needs one.
			ps.Status = *NewStatus("insufficient unused quota")
		}
		return fixture{
			assigner: New(wlInfo, cq, bookmarkTestFlavors(), false, &testOracle{}, nil,
				configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), bookmarkTestCycle),
			assignment: &Assignment{PodSets: []PodSetAssignment{ps}},
			cq:         cq,
			snapshot:   snapshot,
		}
	}

	// newElasticFixture builds the entry state for an elastic workload slice replacing an
	// admitted 2-pod slice with a 4-pod one. The old slice already occupies node-1, so the
	// replacement only fits because AssignTopology simulates the old slice's usage away
	// first. otherUsage is cpu consumed on node-1 by an unrelated workload, which is not
	// simulated away and therefore decides whether the replacement still fits.
	newElasticFixture := func(ctx context.Context, t *testing.T, log logr.Logger, otherUsage string) fixture {
		t.Helper()
		features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithTAS, true)

		cq, snapshot := newBookmarkSnapshot(ctx, t, log, "10", "0", kueue.FlavorFungibility{})
		topologyAssignment := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
			Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 2).Obj()).
			Obj()
		psAssignment := utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
			Count(2).
			Assignment(corev1.ResourceCPU, "flavor-1", "2").
			TopologyAssignment(topologyAssignment).
			Obj()
		admission := utiltestingapi.MakeAdmission("cq").PodSets(psAssignment).Obj()
		old := utiltestingapi.MakeWorkload("old", "default").
			UID("old-uid").
			Annotation(constants.ElasticJobAnnotation, "true").
			PodSets(
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			).
			ReserveQuotaAt(admission, time.Now()).
			AdmittedAt(true, time.Now()).
			Obj()
		oldInfo := workload.NewInfo(log, old)
		cq.Workloads[workload.Key(old)] = oldInfo
		cq.AddUsage(oldInfo.Usage())
		cq.AddUsage(workload.Usage{TAS: nodeUsageOnFlavorOne(otherUsage)})

		next := workload.NewInfo(
			log,
			utiltestingapi.MakeWorkload("new", "default").
				Annotation(constants.ElasticJobAnnotation, "true").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
				Obj(),
		)
		ps := PodSetAssignment{
			Name:     kueue.DefaultPodSetName,
			Count:    4,
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
			Flavors: ResourceAssignment{
				corev1.ResourceCPU: &FlavorAssignment{Name: "flavor-1", Mode: Fit},
			},
			FlavorAssignmentAttempts: []FlavorAssignmentAttempt{{Flavor: "flavor-1", Mode: Fit}},
		}
		return fixture{
			assigner: New(next, cq, bookmarkTestFlavors(), false, &testOracle{}, oldInfo,
				configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), bookmarkTestCycle),
			assignment: &Assignment{PodSets: []PodSetAssignment{ps}, replaceWorkloadSlice: oldInfo},
			cq:         cq,
			snapshot:   snapshot,
		}
	}

	cases := map[string]struct {
		setup    func(ctx context.Context, t *testing.T, log logr.Logger) fixture
		wantMode FlavorAssignmentMode
		// wantPlan is whether nomination produced a TopologyAssignment. Only an
		// assignment that carries a plan can later be invalidated mid-cycle, which is
		// what the in-cycle recomputation is triggered by.
		wantPlan bool
		// wantAttemptReason, when non-empty, is the NoFitReason expected on the flavor-1 attempt.
		wantAttemptReason string
		// wantStatusErrMsg, when non-empty, is the expected pod set Status message, which is
		// how an error raised while building the topology requests surfaces.
		wantStatusErrMsg string
	}{
		"a fitting assignment receives a topology assignment": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				return newFixture(ctx, t, log, Fit, "1", "")
			},
			wantMode: Fit,
			wantPlan: true,
		},
		// node-1 has 4 cpu with 3 already taken, so a 2 cpu pod cannot be placed now but
		// would fit on an empty node. The Fit branch demotes to Preempt and the Preempt
		// branch then succeeds, leaving it there.
		"a fitting assignment that no node can host right now is demoted to Preempt": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				return newFixture(ctx, t, log, Fit, "2", "3")
			},
			wantMode: Preempt,
			wantPlan: false,
		},
		"an assignment needing preemption stays Preempt when an empty cluster could host it": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				return newFixture(ctx, t, log, Preempt, "2", "3")
			},
			wantMode: Preempt,
			wantPlan: false,
		},
		// 5 cpu exceeds node-1's 4 cpu outright, so no amount of preemption helps.
		"an assignment needing preemption becomes NoFit when even an empty cluster is too small": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				return newFixture(ctx, t, log, Preempt, "5", "")
			},
			wantMode:          NoFit,
			wantPlan:          false,
			wantAttemptReason: kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
		},
		// The two branches are sequential, not exclusive: the demotion the first one
		// performs is what makes the second one run. A pod set that quota says fits but
		// that no node can ever host therefore has to fall all the way through to NoFit
		// in a single pass.
		"a fitting assignment no cluster could ever host falls through to NoFit": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				return newFixture(ctx, t, log, Fit, "5", "")
			},
			wantMode:          NoFit,
			wantPlan:          false,
			wantAttemptReason: kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
		},
		// Verifies that the !HasUnhealthyNodes check prevents demoting an
		// unhealthy node replacement from Preempt to NoFit.
		// - The workload must be admitted because TAS node replacement reads existing
		//   placement from wl.Status.Admission.
		// - We request 5 CPU against node-1's 4 CPU to ensure placement fails.
		//   In this test fixture, node-1 is still marked Ready in the TAS snapshot
		//   (only wl.Status.UnhealthyNodes was set), so a smaller request would
		//   just be re-placed on node-1 (leading to Fit), which would obscure
		//   a missing !HasUnhealthyNodes check.
		"a replacement for an unhealthy node is not demoted": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				cq, snapshot := newBookmarkSnapshot(ctx, t, log, "10", "0", kueue.FlavorFungibility{})
				plan := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domains(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
					Obj()
				wl := utiltestingapi.MakeWorkload("wl", "default").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
						utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Count(1).
							Assignment(corev1.ResourceCPU, "flavor-1", "5").
							TopologyAssignment(plan).
							Obj()).Obj(), time.Now()).
					AdmittedAt(true, time.Now()).
					Obj()
				wl.Status.UnhealthyNodes = []kueue.UnhealthyNode{{Name: "node-1"}}
				wlInfo := workload.NewInfo(log, wl)
				ps := PodSetAssignment{
					Name:     kueue.DefaultPodSetName,
					Count:    1,
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5")},
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: &FlavorAssignment{Name: "flavor-1", Mode: Preempt},
					},
					FlavorAssignmentAttempts: []FlavorAssignmentAttempt{{Flavor: "flavor-1", Mode: Preempt}},
					Status:                   *NewStatus("insufficient unused quota"),
					// Non-nil so WorkloadsTopologyRequests re-queues this pod set instead
					// of treating it as already placed.
					TopologyAssignment: tas.InternalFrom(plan),
				}
				return fixture{
					assigner: New(wlInfo, cq, bookmarkTestFlavors(), false, &testOracle{}, nil,
						configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), bookmarkTestCycle),
					assignment: &Assignment{PodSets: []PodSetAssignment{ps}},
					snapshot:   snapshot,
				}
			},
			wantMode: Preempt,
			wantPlan: true,
		},
		// An elastic slice replaces its predecessor, so the predecessor's usage has to be
		// simulated away before the replacement is placed. Without that, the old slice's
		// 2 cpu on node-1 would be counted against the replacement that is superseding it,
		// and a 4-pod replacement could never fit a 4 cpu node.
		"an elastic replacement is placed as if its predecessor had already released the node": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				return newElasticFixture(ctx, t, log, "0")
			},
			wantMode: Fit,
			wantPlan: true,
		},
		// Only the predecessor's own usage is simulated away. 1 cpu held by an unrelated
		// workload stays, leaving 3 of node-1's 4 cpu for a replacement that needs 4.
		"an elastic replacement is demoted when an unrelated workload holds the difference": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				return newElasticFixture(ctx, t, log, "1")
			},
			wantMode: Preempt,
			wantPlan: false,
		},
		// Topology is a property of a flavor, so a pod set whose resources landed on two
		// different TAS flavors has no single topology to be placed in.
		"a pod set split across two TAS flavors is rejected": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				f := newFixture(ctx, t, log, Fit, "1", "")
				f.assignment.PodSets[0].Flavors[corev1.ResourceMemory] =
					&FlavorAssignment{Name: "flavor-2", Mode: Fit}
				return f
			},
			wantMode: NoFit,
			wantPlan: false,
			wantStatusErrMsg: (&MultipleTASFlavorsAssignedError{
				Flavors: []kueue.ResourceFlavorReference{"flavor-1", "flavor-2"},
			}).Error(),
		},
		"a pod set left on no TAS flavor is rejected": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				f := newFixture(ctx, t, log, Fit, "1", "")
				f.assignment.PodSets[0].Flavors = ResourceAssignment{}
				return f
			},
			wantMode:         NoFit,
			wantPlan:         false,
			wantStatusErrMsg: ErrNoTASFlavorAssigned.Error(),
		},
		"a pod set is rejected when the ClusterQueue has no TAS flavors": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				ps := PodSetAssignment{
					Name:     kueue.DefaultPodSetName,
					Count:    1,
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: &FlavorAssignment{Name: "non-tas", Mode: Fit},
					},
				}
				return fixture{
					assigner: New(bookmarkTestWorkload(log, "1"), &schdcache.ClusterQueueSnapshot{},
						bookmarkTestFlavors(), false, &testOracle{}, nil, configapi.QuotaCheckBlockUndeclared,
						resources.NewResourceFormatter(), bookmarkTestCycle),
					assignment: &Assignment{PodSets: []PodSetAssignment{ps}},
				}
			},
			wantMode:         NoFit,
			wantPlan:         false,
			wantStatusErrMsg: ErrNoTASCacheInformation.Error(),
		},
		// Neither branch matches NoFit. The scheduler skips the call entirely in this
		// situation, so the method only has to leave the assignment alone.
		"an assignment that is already NoFit is left untouched": {
			setup: func(ctx context.Context, t *testing.T, log logr.Logger) fixture {
				return newFixture(ctx, t, log, NoFit, "1", "")
			},
			wantMode: NoFit,
			wantPlan: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			f := tc.setup(ctx, t, log)

			// The snapshot is shared with every other Workload in the cycle, so whatever
			// AssignTopology does to it while searching has to be undone.
			var before string
			if f.cq != nil && f.cq.TASFlavors["flavor-1"] != nil {
				var err error
				if before, err = f.cq.TASFlavors["flavor-1"].SerializeFreeCapacityPerDomain(); err != nil {
					t.Fatalf("reading free capacity before the pass: %v", err)
				}
			}

			var opts []schdcache.FindTopologyAssignmentsOption
			if f.snapshot != nil {
				opts = append(opts, schdcache.WithNodeFeasibilityEvaluator(f.snapshot.NativeNodeEvaluator))
			}
			f.assigner.AssignTopology(ctx, log, f.assignment, opts...)

			if before != "" {
				after, err := f.cq.TASFlavors["flavor-1"].SerializeFreeCapacityPerDomain()
				if err != nil {
					t.Fatalf("reading free capacity after the pass: %v", err)
				}
				if before != after {
					t.Errorf("shared snapshot capacity changed: before=%s after=%s", before, after)
				}
			}

			if got := f.assignment.RepresentativeMode(); got != tc.wantMode {
				t.Errorf("RepresentativeMode() = %s, want %s", got, tc.wantMode)
			}
			if got := f.assignment.PodSets[0].TopologyAssignment != nil; got != tc.wantPlan {
				t.Errorf("has TopologyAssignment = %t, want %t", got, tc.wantPlan)
			}
			if tc.wantAttemptReason != "" {
				attemptRecorded := false
				for _, att := range f.assignment.PodSets[0].FlavorAssignmentAttempts {
					if att.Flavor == "flavor-1" {
						attemptRecorded = true
						if att.NoFitReason != tc.wantAttemptReason {
							t.Errorf("flavor-1 attempt NoFitReason = %q, want %q", att.NoFitReason, tc.wantAttemptReason)
						}
						break
					}
				}
				if !attemptRecorded {
					t.Error("Expeccted failed attempt for flavor-1, but none was recorded.")
				}
			}
			if tc.wantStatusErrMsg != "" {
				if got := f.assignment.PodSets[0].Status.Message(); got != tc.wantStatusErrMsg {
					t.Errorf("pod set Status = %q, want %q", got, tc.wantStatusErrMsg)
				}
			}
		})
	}
}

// TestResolveNoFitReason exercises Assignment.ResolveNoFitReason on its own. Every case
// starts from a hand-built Assignment, so no quota scan and no topology pass runs and the
// only behaviour under test is the reason aggregation.
//
// The aggregation combines reasons in two opposite directions, which is the part that is
// easy to get backwards:
//
//   - Flavors within one resource group are alternatives, so the *least* severe blocker
//     wins. If one flavor is merely waiting for quota, the group is not permanently blocked.
//   - Resource groups are co-requisites, so across groups the *most* severe blocker wins.
//     Every group has to be satisfiable for the pod set to fit.
//     The same "most severe" rule then applies across pod sets.
func TestResolveNoFitReason(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	cqWithGroups := func(groups ...[]kueue.ResourceFlavorReference) *schdcache.ClusterQueueSnapshot {
		cache := schdcache.New(utiltesting.NewFakeClient())
		cqBuilder := utiltestingapi.MakeClusterQueue("cq")
		for i, flavors := range groups {
			res := corev1.ResourceName(fmt.Sprintf("res-%d", i))
			flavorQuotas := make([]kueue.FlavorQuotas, 0, len(flavors))
			for _, f := range flavors {
				cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(f)).Obj())
				flavorQuotas = append(flavorQuotas, *utiltestingapi.MakeFlavorQuotas(string(f)).Resource(res, "1").Obj())
			}
			cqBuilder.ResourceGroup(flavorQuotas...)
		}
		if err := cache.AddClusterQueue(ctx, cqBuilder.Obj()); err != nil {
			t.Fatalf("adding ClusterQueue: %v", err)
		}
		snapshot, err := cache.Snapshot(ctx)
		if err != nil {
			t.Fatalf("building snapshot: %v", err)
		}
		return snapshot.ClusterQueue("cq")
	}
	noFitAttempt := func(flavor kueue.ResourceFlavorReference, reason string) FlavorAssignmentAttempt {
		return FlavorAssignmentAttempt{Flavor: flavor, Mode: NoFit, NoFitReason: reason}
	}
	// noFitPodSet reports NoFit because its Status carries a reason and it has no assigned
	// flavors. See PodSetAssignment.RepresentativeMode: a Status without reasons would make
	// the pod set report Fit no matter what the attempts say.
	noFitPodSet := func(name kueue.PodSetReference, attempts ...FlavorAssignmentAttempt) PodSetAssignment {
		return PodSetAssignment{
			Name:                     name,
			Status:                   *NewStatus("no fit"),
			FlavorAssignmentAttempts: attempts,
		}
	}
	withStatusReason := func(ps PodSetAssignment, reason string) PodSetAssignment {
		ps.Status.noFitReason = reason
		return ps
	}

	cases := map[string]struct {
		assignment Assignment
		cq         *schdcache.ClusterQueueSnapshot
		want       string
	}{
		"an assignment that is not NoFit is left untouched": {
			assignment: Assignment{
				PodSets:     []PodSetAssignment{{Name: "main"}},
				NoFitReason: "untouched",
			},
			cq:   cqWithGroups([]kueue.ResourceFlavorReference{"flavor-a"}),
			want: "untouched",
		},
		"an assignment with no pod sets resolves to no reason": {
			assignment: Assignment{NoFitReason: "stale"},
			cq:         cqWithGroups([]kueue.ResourceFlavorReference{"flavor-a"}),
			want:       "",
		},
		"pod sets that are not NoFit are skipped": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name:                     "fits",
						FlavorAssignmentAttempts: []FlavorAssignmentAttempt{noFitAttempt("flavor-a", kueue.WorkloadQuotaReservedReasonNoMatchingFlavor)},
					},
					noFitPodSet("blocked", noFitAttempt("flavor-a", kueue.WorkloadQuotaReservedReasonWaitingForQuota)),
				},
			},
			cq:   cqWithGroups([]kueue.ResourceFlavorReference{"flavor-a"}),
			want: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
		"a pod set with no recorded attempts falls back to NoMatchingFlavor": {
			assignment: Assignment{PodSets: []PodSetAssignment{noFitPodSet("main")}},
			cq:         cqWithGroups([]kueue.ResourceFlavorReference{"flavor-a"}),
			want:       kueue.WorkloadQuotaReservedReasonNoMatchingFlavor,
		},
		"within a resource group the least severe blocker wins": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{noFitPodSet("main",
					noFitAttempt("flavor-a", kueue.WorkloadQuotaReservedReasonExceedsMaxQuota),
					noFitAttempt("flavor-b", kueue.WorkloadQuotaReservedReasonWaitingForQuota),
				)},
			},
			cq:   cqWithGroups([]kueue.ResourceFlavorReference{"flavor-a", "flavor-b"}),
			want: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
		// The same two reasons in separate groups invert the outcome, because now both
		// groups have to be satisfied.
		"across resource groups the most severe blocker wins": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{noFitPodSet("main",
					noFitAttempt("flavor-a", kueue.WorkloadQuotaReservedReasonWaitingForQuota),
					noFitAttempt("flavor-b", kueue.WorkloadQuotaReservedReasonExceedsMaxQuota),
				)},
			},
			cq: cqWithGroups(
				[]kueue.ResourceFlavorReference{"flavor-a"},
				[]kueue.ResourceFlavorReference{"flavor-b"},
			),
			want: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
		},
		"a flavor in no resource group forms its own group": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{noFitPodSet("main",
					noFitAttempt("flavor-a", kueue.WorkloadQuotaReservedReasonWaitingForQuota),
					noFitAttempt("deleted-flavor", kueue.WorkloadQuotaReservedReasonExceedsMaxQuota),
				)},
			},
			cq:   cqWithGroups([]kueue.ResourceFlavorReference{"flavor-a"}),
			want: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
		},
		"attempts that are not NoFit are ignored": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{noFitPodSet("main",
					FlavorAssignmentAttempt{Flavor: "flavor-a", Mode: Preempt, NoFitReason: kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed},
					noFitAttempt("flavor-b", kueue.WorkloadQuotaReservedReasonWaitingForQuota),
				)},
			},
			cq:   cqWithGroups([]kueue.ResourceFlavorReference{"flavor-a", "flavor-b"}),
			want: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
		"the pod set status reason seeds the aggregation": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{withStatusReason(
					noFitPodSet("main", noFitAttempt("flavor-a", kueue.WorkloadQuotaReservedReasonWaitingForQuota)),
					kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
				)},
			},
			cq:   cqWithGroups([]kueue.ResourceFlavorReference{"flavor-a"}),
			want: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
		},
		"the most severe reason across pod sets wins": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{
					noFitPodSet("blocked", noFitAttempt("flavor-a", kueue.WorkloadQuotaReservedReasonExceedsMaxQuota)),
					noFitPodSet("waiting", noFitAttempt("flavor-a", kueue.WorkloadQuotaReservedReasonWaitingForQuota)),
				},
			},
			cq:   cqWithGroups([]kueue.ResourceFlavorReference{"flavor-a"}),
			want: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
		},
		"a topology demotion resolves to TopologyPlacementFailed": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{noFitPodSet("main",
					noFitAttempt("flavor-a", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed),
				)},
			},
			cq:   cqWithGroups([]kueue.ResourceFlavorReference{"flavor-a"}),
			want: kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assignment := tc.assignment
			assignment.ResolveNoFitReason(tc.cq)
			if diff := cmp.Diff(tc.want, assignment.NoFitReason); diff != "" {
				t.Errorf("unexpected NoFitReason (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestAssignment_DemoteTo(t *testing.T) {
	nonFitStatus := *NewStatus("insufficient quota")
	cases := map[string]struct {
		assignment             Assignment
		targetMode             FlavorAssignmentMode
		wantPodSets            []PodSetAssignment
		wantRepresentativeMode FlavorAssignmentMode
	}{
		"lowers Fit and DeferredFit flavors to Preempt": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "leader",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "flavor-a", Mode: Fit},
						},
					},
					{
						Name:   "worker",
						Status: nonFitStatus,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "flavor-a", Mode: DeferredFit},
							corev1.ResourceMemory: {Name: "flavor-a", Mode: Preempt},
						},
					},
				},
			},
			targetMode: Preempt,
			wantPodSets: []PodSetAssignment{
				{
					Name: "leader",
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "flavor-a", Mode: Preempt},
					},
				},
				{
					Name:   "worker",
					Status: nonFitStatus,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "flavor-a", Mode: Preempt},
						corev1.ResourceMemory: {Name: "flavor-a", Mode: Preempt},
					},
				},
			},
			wantRepresentativeMode: Preempt,
		},
		"does not promote NoFit flavors or NoFit representative mode": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name: "ps-fit",
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "flavor-a", Mode: Fit},
						},
					},
					{
						Name:   "ps-nofit",
						Status: nonFitStatus,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU:    {Name: "flavor-a", Mode: NoFit},
							corev1.ResourceMemory: {Name: "flavor-a", Mode: Fit},
						},
					},
				},
			},
			targetMode: Preempt,
			wantPodSets: []PodSetAssignment{
				{
					Name: "ps-fit",
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "flavor-a", Mode: Preempt},
					},
				},
				{
					Name:   "ps-nofit",
					Status: nonFitStatus,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU:    {Name: "flavor-a", Mode: NoFit},
						corev1.ResourceMemory: {Name: "flavor-a", Mode: Preempt},
					},
				},
			},
			wantRepresentativeMode: NoFit,
		},
		"no-op when all modes are already below target": {
			assignment: Assignment{
				PodSets: []PodSetAssignment{
					{
						Name:   "main",
						Status: nonFitStatus,
						Flavors: ResourceAssignment{
							corev1.ResourceCPU: {Name: "flavor-a", Mode: Preempt},
						},
					},
				},
			},
			targetMode: Fit,
			wantPodSets: []PodSetAssignment{
				{
					Name:   "main",
					Status: nonFitStatus,
					Flavors: ResourceAssignment{
						corev1.ResourceCPU: {Name: "flavor-a", Mode: Preempt},
					},
				},
			},
			wantRepresentativeMode: Preempt,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assignment := tc.assignment
			assignment.DemoteTo(tc.targetMode)
			if gotMode := assignment.RepresentativeMode(); gotMode != tc.wantRepresentativeMode {
				t.Errorf("RepresentativeMode() = %v, want %v", gotMode, tc.wantRepresentativeMode)
			}
			if diff := cmp.Diff(tc.wantPodSets, assignment.PodSets, cmp.AllowUnexported(Status{}, FlavorAssignment{})); diff != "" {
				t.Errorf("PodSets mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestAssignFlavorsConflictingNodeLabelsInheritedBySlice verifies a scale-up
// slice keeps the flavors of the slice it replaces even when those flavors
// conflict: the running slice already carries the same assignment, so rejecting
// the new slice would only block the scale-up. A PodSet scaled to zero can pick
// a new flavor with ElasticJobsViaWorkloadSlicesFlavorChangeFromZero, so a
// conflict it picks is still rejected.
func TestAssignFlavorsConflictingNodeLabelsInheritedBySlice(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)

	resourceFlavors := map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"label-x-a":  utiltestingapi.MakeResourceFlavor("label-x-a").NodeLabel("x", "a").Obj(),
		"label-xy-b": utiltestingapi.MakeResourceFlavor("label-xy-b").NodeLabel("x", "b").NodeLabel("y", "k").Obj(),
	}
	clusterQueue := utiltestingapi.MakeClusterQueue("test-clusterqueue").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("label-x-a").
				Resource(corev1.ResourceCPU, "4").
				Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("label-xy-b").
				Resource(corev1.ResourceMemory, "4Mi").
				Obj(),
		).
		Obj()

	cases := map[string]struct {
		featureGates  map[featuregate.Feature]bool
		replacedCount int32
		wantMode      FlavorAssignmentMode
	}{
		"scale-up inherits the conflicting flavors of the running slice": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices:           true,
				features.FailAdmissionOnConflictingFlavorLabels: true,
			},
			replacedCount: 1,
			wantMode:      Fit,
		},
		"PodSet scaled to zero inherits when the flavor cannot change from zero": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices:           true,
				features.FailAdmissionOnConflictingFlavorLabels: true,
			},
			replacedCount: 0,
			wantMode:      Fit,
		},
		"PodSet scaled to zero picking a new conflicting flavor is rejected": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices:                     true,
				features.ElasticJobsViaWorkloadSlicesFlavorChangeFromZero: true,
				features.FailAdmissionOnConflictingFlavorLabels:           true,
			},
			replacedCount: 0,
			wantMode:      NoFit,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)

			wl := &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Mi").
							Obj(),
					},
				},
			}
			preemptedSlice := &workload.Info{
				TotalRequests: []workload.PodSetResources{{
					Name:  kueue.DefaultPodSetName,
					Count: tc.replacedCount,
					Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{
						corev1.ResourceCPU:    1_000,
						corev1.ResourceMemory: 1 * utiltesting.Mi,
					}),
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						corev1.ResourceCPU:    "label-x-a",
						corev1.ResourceMemory: "label-xy-b",
					},
				}},
			}

			cache := schdcache.New(utiltesting.NewFakeClient())
			if err := cache.AddClusterQueue(ctx, clusterQueue); err != nil {
				t.Fatalf("Failed to add CQ to cache: %v", err)
			}
			for _, flavor := range resourceFlavors {
				cache.AddOrUpdateResourceFlavor(log, flavor)
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Failed to build cache snapshot: %v", err)
			}
			cq := snapshot.ClusterQueue(kueue.ClusterQueueReference(clusterQueue.Name))
			if cq == nil {
				t.Fatal("Failed to get CQ snapshot")
			}

			assigner := New(
				workload.NewInfo(log, wl),
				cq,
				resourceFlavors,
				false,
				&testOracle{},
				preemptedSlice,
				configapi.QuotaCheckBlockUndeclared,
				resources.NewResourceFormatter(),
				0,
			)
			assignment := assigner.AssignFlavors(ctx, log, nil)
			if got := assignment.RepresentativeMode(); got != tc.wantMode {
				t.Fatalf("RepresentativeMode() = %v, want %v", got, tc.wantMode)
			}
			if tc.wantMode != Fit {
				if got := assignment.PodSets[0].Status.noFitReason; got != kueue.WorkloadQuotaReservedReasonNoMatchingFlavor {
					t.Errorf("NoFit reason = %q, want %q", got, kueue.WorkloadQuotaReservedReasonNoMatchingFlavor)
				}
				return
			}
			flavors := assignment.PodSets[0].Flavors
			if got := flavors[corev1.ResourceCPU].Name; got != "label-x-a" {
				t.Errorf("cpu flavor = %q, want label-x-a", got)
			}
			if got := flavors[corev1.ResourceMemory].Name; got != "label-xy-b" {
				t.Errorf("memory flavor = %q, want label-xy-b", got)
			}
		})
	}
}

// TestConflictingFlavorsReportsFirstKeyInSortedOrder verifies the conflict
// message only depends on the sorted key order, not on Go map iteration: the
// message is patched into the Workload status, so a varying key would cause a
// new patch on every scheduling cycle.
func TestConflictingFlavorsReportsFirstKeyInSortedOrder(t *testing.T) {
	assigner := &FlavorAssigner{resourceFlavors: map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
		"flavor-a": utiltestingapi.MakeResourceFlavor("flavor-a").NodeLabel("zone", "a").NodeLabel("provisioning", "a").Obj(),
		"flavor-b": utiltestingapi.MakeResourceFlavor("flavor-b").NodeLabel("zone", "b").NodeLabel("provisioning", "b").Obj(),
	}}
	assignment := ResourceAssignment{
		corev1.ResourceCPU:    {Name: "flavor-a"},
		corev1.ResourceMemory: {Name: "flavor-b"},
	}

	// The key is the part that depends on iteration order; the wording is not
	// under test here.
	wantKey := "conflict for key=provisioning"
	for range 100 {
		err := assigner.conflictingFlavors(assignment)
		if err == nil {
			t.Fatal("conflictingFlavors() = nil, want a conflict")
		}
		if !strings.Contains(err.Error(), wantKey) {
			t.Fatalf("conflictingFlavors() = %q, want it to report %q", err, wantKey)
		}
	}
}
