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
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	kueuemetrics "sigs.k8s.io/kueue/pkg/metrics"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	metricstesting "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

// infoSeries returns the info metrics as "<kind> <name>" to the parent and root
// of each of its series.
func infoSeries() map[string][]string {
	series := make(map[string][]string)
	for _, m := range metricstesting.CollectFilteredGaugeVec(kueuemetrics.CohortInfo, nil) {
		key := "cohort " + m.Labels["cohort"]
		series[key] = append(series[key], fmt.Sprintf("parent=%s root=%s", m.Labels["parent_cohort"], m.Labels["root_cohort"]))
	}
	for _, m := range metricstesting.CollectFilteredGaugeVec(kueuemetrics.ClusterQueueInfo, nil) {
		key := "cq " + m.Labels["cluster_queue"]
		series[key] = append(series[key], fmt.Sprintf("parent=%s root=%s", m.Labels["parent_cohort"], m.Labels["root_cohort"]))
	}
	return series
}

func TestInfoMetricsOnTreeChange(t *testing.T) {
	update := func(cohort *utiltestingapi.CohortWrapper) func(*testing.T, *Cache) {
		return func(t *testing.T, cache *Cache) {
			if err := cache.AddOrUpdateCohort(cohort.Obj()); err != nil && !errors.Is(err, ErrCohortHasCycle) {
				t.Fatal(err)
			}
		}
	}
	remove := func(name kueue.CohortReference) func(*testing.T, *Cache) {
		return func(_ *testing.T, cache *Cache) { cache.DeleteCohort(name) }
	}
	cases := map[string]struct {
		cohorts []*kueue.Cohort
		cqs     []*kueue.ClusterQueue
		change  func(*testing.T, *Cache)
		// want are all info metrics after the change.
		want map[string][]string
		// wantRecorded are the ones that the change itself recorded.
		wantRecorded map[string][]string
	}{
		"unchanged Cohort records only itself": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("right").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("left-cq").Cohort("left").Obj(),
				utiltestingapi.MakeClusterQueue("right-cq").Cohort("right").Obj(),
			},
			change: update(utiltestingapi.MakeCohort("left").Parent("root")),
			want: map[string][]string{
				"cohort root":  {"parent= root=root"},
				"cohort left":  {"parent=root root=root"},
				"cohort right": {"parent=root root=root"},
				"cq left-cq":   {"parent=left root=root"},
				"cq right-cq":  {"parent=right root=root"},
			},
			wantRecorded: map[string][]string{"cohort left": {"parent=root root=root"}},
		},
		"Cohort with a new weight records only itself": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("left").Parent("root").Obj(),
			},
			cqs:    []*kueue.ClusterQueue{utiltestingapi.MakeClusterQueue("left-cq").Cohort("left").Obj()},
			change: update(utiltestingapi.MakeCohort("left").Parent("root").FairWeight(resource.MustParse("2"))),
			want: map[string][]string{
				"cohort root": {"parent= root=root"},
				"cohort left": {"parent=root root=root"},
				"cq left-cq":  {"parent=left root=root"},
			},
			wantRecorded: map[string][]string{"cohort left": {"parent=root root=root"}},
		},
		"moved Cohort records only its subtree": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("old").Obj(),
				utiltestingapi.MakeCohort("new").Obj(),
				utiltestingapi.MakeCohort("sibling").Parent("new").Obj(),
				utiltestingapi.MakeCohort("moved").Parent("old").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("moved-cq").Cohort("moved").Obj(),
				utiltestingapi.MakeClusterQueue("sibling-cq").Cohort("sibling").Obj(),
			},
			change: update(utiltestingapi.MakeCohort("moved").Parent("new")),
			want: map[string][]string{
				"cohort old":     {"parent= root=old"},
				"cohort new":     {"parent= root=new"},
				"cohort sibling": {"parent=new root=new"},
				"cohort moved":   {"parent=new root=new"},
				"cq moved-cq":    {"parent=moved root=new"},
				"cq sibling-cq":  {"parent=sibling root=new"},
			},
			wantRecorded: map[string][]string{
				"cohort moved": {"parent=new root=new"},
				"cq moved-cq":  {"parent=moved root=new"},
			},
		},
		"moved Cohort records its new implicit parent": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("moved").Parent("old-implicit").Obj()},
			change:  update(utiltestingapi.MakeCohort("moved").Parent("new-implicit")),
			want: map[string][]string{
				"cohort new-implicit": {"parent= root=new-implicit"},
				"cohort moved":        {"parent=new-implicit root=new-implicit"},
			},
			wantRecorded: map[string][]string{
				"cohort new-implicit": {"parent= root=new-implicit"},
				"cohort moved":        {"parent=new-implicit root=new-implicit"},
			},
		},
		"implicit Cohort that became explicit outlives its ClusterQueue": {
			cqs: []*kueue.ClusterQueue{utiltestingapi.MakeClusterQueue("deleted-cq").Cohort("new-explicit").Obj()},
			change: func(t *testing.T, cache *Cache) {
				// Weight 0 is also what an implicit Cohort has.
				update(utiltestingapi.MakeCohort("new-explicit").FairWeight(resource.MustParse("0")))(t, cache)
				cache.DeleteClusterQueue(utiltestingapi.MakeClusterQueue("deleted-cq").Obj())
			},
			want:         map[string][]string{"cohort new-explicit": {"parent= root=new-explicit"}},
			wantRecorded: map[string][]string{"cohort new-explicit": {"parent= root=new-explicit"}},
		},
		"deleted Cohort becomes the root of its children": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("deleted").Parent("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("deleted").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("root-cq").Cohort("root").Obj(),
				utiltestingapi.MakeClusterQueue("child-cq").Cohort("child").Obj(),
			},
			change: remove("deleted"),
			want: map[string][]string{
				"cohort root":    {"parent= root=root"},
				"cohort deleted": {"parent= root=deleted"},
				"cohort child":   {"parent=deleted root=deleted"},
				"cq root-cq":     {"parent=root root=root"},
				"cq child-cq":    {"parent=child root=deleted"},
			},
			wantRecorded: map[string][]string{
				"cohort deleted": {"parent= root=deleted"},
				"cohort child":   {"parent=deleted root=deleted"},
				"cq child-cq":    {"parent=child root=deleted"},
			},
		},
		"deleted ClusterQueue records nothing": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("root").Obj()},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("deleted-cq").Cohort("root").Obj(),
				utiltestingapi.MakeClusterQueue("other-cq").Cohort("root").Obj(),
			},
			change: func(_ *testing.T, cache *Cache) {
				cache.DeleteClusterQueue(utiltestingapi.MakeClusterQueue("deleted-cq").Obj())
			},
			want: map[string][]string{
				"cohort root": {"parent= root=root"},
				"cq other-cq": {"parent=root root=root"},
			},
			wantRecorded: map[string][]string{},
		},
		"Cohort entering a cycle clears its subtree and the removed implicit parent": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("top").Parent("implicit").Obj(),
				utiltestingapi.MakeCohort("bottom").Parent("top").Obj(),
				utiltestingapi.MakeCohort("side").Parent("bottom").Obj(),
			},
			cqs:    []*kueue.ClusterQueue{utiltestingapi.MakeClusterQueue("side-cq").Cohort("side").Obj()},
			change: update(utiltestingapi.MakeCohort("top").Parent("bottom")),
			want: map[string][]string{
				"cq side-cq": {"parent= root="},
			},
			wantRecorded: map[string][]string{
				"cq side-cq": {"parent= root="},
			},
		},
		"Cohort leaving a cycle records the tree": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("top").Parent("bottom").Obj(),
				utiltestingapi.MakeCohort("bottom").Parent("top").Obj(),
			},
			cqs:    []*kueue.ClusterQueue{utiltestingapi.MakeClusterQueue("bottom-cq").Cohort("bottom").Obj()},
			change: update(utiltestingapi.MakeCohort("top")),
			want: map[string][]string{
				"cohort top":    {"parent= root=top"},
				"cohort bottom": {"parent=top root=top"},
				"cq bottom-cq":  {"parent=bottom root=top"},
			},
			wantRecorded: map[string][]string{
				"cohort top":    {"parent= root=top"},
				"cohort bottom": {"parent=top root=top"},
				"cq bottom-cq":  {"parent=bottom root=top"},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { kueuemetrics.InitMetricVectors(nil) })
			for _, onlyRecorded := range []bool{false, true} {
				kueuemetrics.InitMetricVectors(nil)
				cache := New(utiltesting.NewFakeClient())
				for _, cohort := range tc.cohorts {
					if err := cache.AddOrUpdateCohort(cohort); err != nil && !errors.Is(err, ErrCohortHasCycle) {
						t.Fatal(err)
					}
				}
				for _, cq := range tc.cqs {
					if err := cache.AddClusterQueue(t.Context(), cq); err != nil {
						t.Fatal(err)
					}
				}
				want := tc.want
				if onlyRecorded {
					want = tc.wantRecorded
					kueuemetrics.CohortInfo.Reset()
					kueuemetrics.ClusterQueueInfo.Reset()
				}
				tc.change(t, cache)
				if diff := cmp.Diff(want, infoSeries()); diff != "" {
					t.Errorf("Unexpected info metrics, onlyRecorded=%t (-want,+got):\n%s", onlyRecorded, diff)
				}
			}
		})
	}
}

func TestAddOrUpdateCohortUnchangedKeepsGeneration(t *testing.T) {
	quota := *utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()
	cache := New(utiltesting.NewFakeClient())
	t.Cleanup(func() { kueuemetrics.InitMetricVectors(nil) })
	// The parent is implicit, so detaching its only child would recreate it.
	cohort := utiltestingapi.MakeCohort("cohort").Parent("implicit").ResourceGroup(quota)
	if err := cache.AddOrUpdateCohort(cohort.Obj()); err != nil {
		t.Fatal(err)
	}
	if err := cache.AddClusterQueue(t.Context(), utiltestingapi.MakeClusterQueue("cq").Cohort("cohort").ResourceGroup(quota).Obj()); err != nil {
		t.Fatal(err)
	}
	cq, parent := cache.hm.ClusterQueue("cq"), cache.hm.Cohort("implicit")
	generation := cq.AllocatableResourceGeneration

	if err := cache.AddOrUpdateCohort(cohort.Obj()); err != nil {
		t.Fatal(err)
	}
	if cq.AllocatableResourceGeneration != generation {
		t.Errorf("AllocatableResourceGeneration moved from %d to %d for an unchanged Cohort", generation, cq.AllocatableResourceGeneration)
	}
	if cache.hm.Cohort("implicit") != parent {
		t.Error("The implicit parent was recreated for an unchanged Cohort")
	}

	quota.Resources[0].NominalQuota = resource.MustParse("11")
	if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("cohort").Parent("implicit").ResourceGroup(quota).Obj()); err != nil {
		t.Fatal(err)
	}
	if cq.AllocatableResourceGeneration == generation {
		t.Error("AllocatableResourceGeneration did not move for a changed quota")
	}
}

func TestAddOrUpdateCohortNewOrchestratorWithSameQuotas(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.DynamicQuotaOrchestration, true)
	t.Cleanup(func() { kueuemetrics.InitMetricVectors(nil) })
	kueuemetrics.InitMetricVectors(nil)
	cache := New(utiltesting.NewFakeClient())
	for _, orchestrator := range []string{"first", "second"} {
		cohort := utiltestingapi.MakeCohort("cohort").
			EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().
				Name(orchestrator).
				ResourceGroups(utiltestingapi.ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj(),
				)).
				Obj()).
			Obj()
		if err := cache.AddOrUpdateCohort(cohort); err != nil {
			t.Fatal(err)
		}
		expectGaugeCount(t, kueuemetrics.CohortInfo, 1, map[string]string{"cohort": "cohort"})
		expectGaugeCount(t, kueuemetrics.CohortInfo, 1, map[string]string{"cohort": "cohort", "dynamic_quota_orchestrator": orchestrator})
	}
}

// TestInfoMetricsMatchResync applies random changes to the Cohorts and
// ClusterQueues, and after each one compares the info metrics with the ones
// that ResyncGaugeMetrics reports from scratch.
func TestInfoMetricsMatchResync(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	t.Cleanup(func() { kueuemetrics.InitMetricVectors(nil) })
	for seed := range int64(200) {
		rng := rand.New(rand.NewSource(seed))
		kueuemetrics.InitMetricVectors(nil)
		cache := New(utiltesting.NewFakeClient())
		cohortName := func() kueue.CohortReference {
			if i := rng.Intn(7); i > 0 {
				return kueue.CohortReference(fmt.Sprintf("c%d", i))
			}
			return ""
		}
		for step := range 40 {
			var op string
			switch rng.Intn(6) {
			case 0, 1, 2:
				name, parent := cohortName(), cohortName()
				if name == "" || name == parent {
					continue
				}
				op = fmt.Sprintf("set cohort %s parent %q", name, parent)
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort(name).Parent(parent).Obj()); err != nil && !errors.Is(err, ErrCohortHasCycle) {
					t.Fatal(err)
				}
			case 3:
				name := cohortName()
				op = fmt.Sprintf("delete cohort %s", name)
				cache.DeleteCohort(name)
			case 4:
				cq := utiltestingapi.MakeClusterQueue(fmt.Sprintf("q%d", rng.Intn(5))).Cohort(cohortName()).Obj()
				op = fmt.Sprintf("set clusterQueue %s cohort %q", cq.Name, cq.Spec.CohortName)
				var err error
				if cache.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name)) == nil {
					err = cache.AddClusterQueue(t.Context(), cq)
				} else {
					err = cache.UpdateClusterQueue(log, cq)
				}
				if err != nil {
					t.Fatal(err)
				}
			case 5:
				cq := utiltestingapi.MakeClusterQueue(fmt.Sprintf("q%d", rng.Intn(5))).Obj()
				op = "delete clusterQueue " + cq.Name
				cache.DeleteClusterQueue(cq)
			}

			got := infoSeries()
			cache.ResyncGaugeMetrics(log)
			want := infoSeries()
			for name, cohort := range cache.hm.Cohorts() {
				// An implicit Cohort created by a ClusterQueue is reported only by the resync.
				if key := "cohort " + string(name); !cohort.IsExplicit() && got[key] == nil {
					delete(want, key)
				}
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("seed %d step %d (%s): unexpected info metrics (-want,+got):\n%s", seed, step, op, diff)
			}
		}
	}
}

// BenchmarkAddOrUpdateCohortUnchanged measures the update that each ClusterQueue
// status change triggers for the ancestors of the ClusterQueue.
func BenchmarkAddOrUpdateCohortUnchanged(b *testing.B) {
	for _, customLabels := range []bool{false, true} {
		for _, cqs := range []int{100, 500, 1000} {
			b.Run(fmt.Sprintf("customLabels=%t/clusterQueues=%d", customLabels, cqs), func(b *testing.B) {
				features.SetFeatureGateDuringTest(b, features.CustomMetricLabels, customLabels)
				var labels *kueuemetrics.CustomLabels
				if customLabels {
					labels = kueuemetrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{{Name: "team"}})
				}
				kueuemetrics.InitMetricVectors(labels)
				b.Cleanup(func() { kueuemetrics.InitMetricVectors(nil) })
				cache := New(utiltesting.NewFakeClient(), WithCustomLabels(labels))
				child := utiltestingapi.MakeCohort("child0").Parent("root").Obj()
				for i := range 5 {
					if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort(kueue.CohortReference(fmt.Sprintf("child%d", i))).Parent("root").Obj()); err != nil {
						b.Fatal(err)
					}
				}
				for i := range cqs {
					cq := utiltestingapi.MakeClusterQueue(fmt.Sprintf("cq%d", i)).
						Cohort(kueue.CohortReference(fmt.Sprintf("child%d", i%5))).
						Label("team", fmt.Sprintf("team%d", i)).
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
						Obj()
					labels.CQStore(kueue.ClusterQueueReference(cq.Name), cq.Labels, cq.Annotations)
					if err := cache.AddClusterQueue(b.Context(), cq); err != nil {
						b.Fatal(err)
					}
				}
				for b.Loop() {
					if err := cache.AddOrUpdateCohort(child); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
