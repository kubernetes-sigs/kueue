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

package preemption

import (
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/component-base/featuregate"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

// TestPreemptionRespectsPodDisruptionBudgets runs Story 1 of KEP-5273 through
// the classical preemption strategy: three Deployments of the same priority,
// each with a PDB that allows one disruption, and a preemptor that needs three
// Pods' worth of quota.
func TestPreemptionRespectsPodDisruptionBudgets(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	// In today's order the most recently admitted come first: web, then api,
	// then db.
	victims := []pdbVictim{
		{"web-3", "web", 0, 1}, {"web-2", "web", -time.Second, 1}, {"web-1", "web", -2 * time.Second, 1},
		{"api-3", "api", -time.Minute, 1}, {"api-2", "api", -time.Minute - time.Second, 1},
		{"db-3", "db", -2 * time.Minute, 1},
	}

	cases := map[string]struct {
		enabled bool
		pdbs    []client.Object
		want    []string
	}{
		"feature disabled: the newest Deployment loses three Pods": {
			pdbs: []client.Object{makePDB("web", 1), makePDB("api", 1), makePDB("db", 1)},
			want: []string{"web-1", "web-2", "web-3"},
		},
		"feature enabled: one Pod from each Deployment": {
			enabled: true,
			pdbs:    []client.Object{makePDB("web", 1), makePDB("api", 1), makePDB("db", 1)},
			want:    []string{"api-3", "db-3", "web-3"},
		},
		"feature enabled, not enough budget: one PDB is exceeded, the fewest possible": {
			enabled: true,
			pdbs:    []client.Object{makePDB("web", 1), makePDB("api", 1), makePDB("db", 0)},
			want:    []string{"api-3", "web-2", "web-3"},
		},
	}
	for name, tc := range cases {
		for _, orderCache := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, candidate order cache %t", name, orderCache), func(t *testing.T) {
				features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
					features.PreemptionRespectsPodDisruptionBudgets: tc.enabled,
					features.ClassicalPreemptionCandidateOrderCache: orderCache,
				})
				runPDBPreemptionCase(t, now, victims, tc.pdbs, tc.want)
			})
		}
	}
}

// TestPreemptionFillBackPutsBackOverBudgetVictimsFirst checks that fill-back,
// which tries to put victims back in the reverse of the order they were chosen
// in, tries over-budget victims before within-budget ones of the same priority:
// the PDB-aware order chooses within-budget victims first.
func TestPreemptionFillBackPutsBackOverBudgetVictimsFirst(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	// over-1 and over-2 are under a PDB with no budget left, within under one
	// that allows a disruption. In today's order over-1 comes first.
	victims := []pdbVictim{
		{"over-1", "over", 0, 1}, {"over-2", "over", -time.Second, 2}, {"within", "within", -2 * time.Second, 1},
	}
	pdbs := []client.Object{makePDB("over", 0), makePDB("within", 1)}

	cases := map[string]struct {
		enabled bool
		want    []string
	}{
		// over-1 and over-2 free 3 CPUs; putting over-1 back leaves 2.
		"feature disabled: two victims exceed their PDB": {
			want: []string{"over-1", "over-2"},
		},
		// The victims are chosen as within, over-1, over-2. Fill-back tries
		// over-1 first and can put it back, then keeps within.
		"feature enabled: only one victim exceeds its PDB": {
			enabled: true,
			want:    []string{"over-2", "within"},
		},
	}
	for name, tc := range cases {
		for _, orderCache := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, candidate order cache %t", name, orderCache), func(t *testing.T) {
				features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
					features.PreemptionRespectsPodDisruptionBudgets: tc.enabled,
					features.ClassicalPreemptionCandidateOrderCache: orderCache,
				})
				runPDBPreemptionCase(t, now, victims, pdbs, tc.want)
			})
		}
	}
}

// pdbVictim is an admitted single-Pod Workload of priority 0, with its Pod
// labeled app=<app>, admitted at now+admitted and using cpu CPUs.
type pdbVictim struct {
	name, app string
	admitted  time.Duration
	cpu       int
}

// runPDBPreemptionCase admits the victims in a ClusterQueue whose CPU quota
// they use up, and checks the targets chosen for a preemptor of priority 10
// that needs 3 CPUs.
func runPDBPreemptionCase(t *testing.T, now time.Time, victims []pdbVictim, pdbs []client.Object, want []string) {
	t.Helper()
	ctx, log := utiltesting.ContextWithLog(t)

	objs := slices.Clone(pdbs)
	var admitted []kueue.Workload
	quota := 0
	for _, v := range victims {
		quota += v.cpu
		cpu := strconv.Itoa(v.cpu)
		objs = append(objs, makeAppPod(v.name, v.app))
		admitted = append(admitted, *utiltestingapi.MakeWorkload(v.name, pdbTestNamespace).
			OwnerReference(podGVK, v.name, v.name).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, cpu).Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", cpu).Obj()).
				Obj(), now.Add(v.admitted)).
			Obj())
	}
	cl := utiltesting.NewClientBuilder().
		WithObjects(objs...).
		WithLists(&kueue.WorkloadList{Items: admitted}).
		Build()

	cqCache := schdcache.New(cl)
	cqCache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, strconv.Itoa(quota)).Obj()).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		Obj()
	if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("adding ClusterQueue to cache: %v", err)
	}
	snapshot, err := cqCache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	incoming := utiltestingapi.MakeWorkload("incoming", pdbTestNamespace).
		Priority(10).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).Request(corev1.ResourceCPU, "1").Obj()).
		Obj()
	wlInfo := workload.NewInfo(log, incoming)
	wlInfo.ClusterQueue = "cq"
	assignment := flavorassigner.Assignment{
		PodSets: []flavorassigner.PodSetAssignment{{
			Name:    kueue.DefaultPodSetName,
			Flavors: flavorassigner.ResourceAssignment{corev1.ResourceCPU: {Name: "default", Mode: flavorassigner.Preempt}},
			Count:   3,
		}},
	}

	preemptor := New(cl, workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false, clocktesting.NewFakeClock(now), nil, preemptexpectations.New(), nil, nil)
	strategies := preemptor.GetPreemptionStrategyIterator(ctx, *wlInfo, snapshot, assignment, WithNodeFeasibilityEvaluator(snapshot.NativeNodeEvaluator))
	var got []string
	for _, target := range preemptor.GetTargetsWithStrategy(ctx, strategies) {
		got = append(got, target.WorkloadInfo.Obj.Name)
	}
	slices.Sort(got)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("targets (-want +got):\n%s", diff)
	}
}
