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
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	kueuemetrics "sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestRecordCohortMetrics_Guards(t *testing.T) {
	type wantPoint struct {
		cohort       kueue.CohortReference
		fr           resources.FlavorResource
		quota        float64
		reservations float64
	}

	cohortLeft := kueue.CohortReference("record-left")
	cohortRight := kueue.CohortReference("record-right")
	cohortRoot := kueue.CohortReference("record-root")
	fr := resources.FlavorResource{Flavor: "flavor1", Resource: corev1.ResourceCPU}

	cases := map[string]struct {
		cohortToRecord kueue.CohortReference
		setup          func(t *testing.T, ctx context.Context, log logr.Logger, cache *Cache) []wantPoint
		wantNoMetrics  []kueue.CohortReference
	}{
		"Empty cohort name skips recording": {
			cohortToRecord: "",
			setup:          func(t *testing.T, ctx context.Context, log logr.Logger, cache *Cache) []wantPoint { return nil },
			wantNoMetrics:  []kueue.CohortReference{"empty-sentinel"},
		},
		"Unknown cohort skips recording": {
			cohortToRecord: "missing-cohort",
			setup:          func(t *testing.T, ctx context.Context, log logr.Logger, cache *Cache) []wantPoint { return nil },
			wantNoMetrics:  []kueue.CohortReference{"missing-cohort"},
		},
		"Records target cohort and ancestors only": {
			cohortToRecord: "record-left",
			setup: func(t *testing.T, ctx context.Context, log logr.Logger, cache *Cache) []wantPoint {
				t.Helper()

				setupRecordMetricsHierarchy(
					ctx, t, log, cache,
					[]*kueue.ResourceFlavor{
						utiltestingapi.MakeResourceFlavor("flavor1").Obj(),
					},
					[]*kueue.Cohort{
						utiltestingapi.MakeCohort(cohortRoot).
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").
								Resource(corev1.ResourceCPU, "30").
								Obj()).
							Obj(),
						utiltestingapi.MakeCohort(cohortLeft).
							Parent(cohortRoot).
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").
								Resource(corev1.ResourceCPU, "20").
								Obj()).
							Obj(),
						utiltestingapi.MakeCohort(cohortRight).
							Parent(cohortRoot).
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").
								Resource(corev1.ResourceCPU, "10").
								Obj()).
							Obj(),
					},
					[]*kueue.ClusterQueue{
						utiltestingapi.MakeClusterQueue("record-left-cq").
							Cohort(cohortLeft).
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").
								Resource(corev1.ResourceCPU, "10").
								Obj()).
							Obj(),
						utiltestingapi.MakeClusterQueue("record-right-cq").
							Cohort(cohortRight).
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").
								Resource(corev1.ResourceCPU, "5").
								Obj()).
							Obj(),
					},
				)

				return []wantPoint{
					{
						cohort: cohortLeft,
						fr:     fr,
						quota:  cache.hm.Cohort(cohortLeft).resourceNode.SubtreeQuota[fr].AsApproximateFloat64(fr.Resource),
					},
					{
						cohort: cohortRoot,
						fr:     fr,
						quota:  cache.hm.Cohort(cohortRoot).resourceNode.SubtreeQuota[fr].AsApproximateFloat64(fr.Resource),
					},
				}
			},
			wantNoMetrics: []kueue.CohortReference{cohortRight},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())

			wantPoints := tc.setup(t, ctx, log, cache)

			// Ensure clean slate for all cohorts referenced in this test case.
			cohortsToClear := make([]kueue.CohortReference, 0, len(tc.wantNoMetrics)+len(wantPoints)+1)
			cohortsToClear = append(cohortsToClear, tc.wantNoMetrics...)
			cohortsToClear = append(cohortsToClear, tc.cohortToRecord)
			for _, p := range wantPoints {
				cohortsToClear = append(cohortsToClear, p.cohort)
			}
			clearCohortMetricsForTest(t, cohortsToClear...)

			cache.RecordCohortMetrics(log, tc.cohortToRecord)

			for _, want := range wantPoints {
				labels := cohortQuotaMetricLabels(want.cohort, want.fr)
				expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, labels, want.quota)
				if want.reservations != 0 {
					expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, labels, want.reservations)
				} else {
					expectGaugeCount(t, kueuemetrics.CohortSubtreeResourceReservations, 0, labels)
				}
			}

			for _, cohortName := range tc.wantNoMetrics {
				expectGaugeCount(t, kueuemetrics.CohortSubtreeQuota, 0, map[string]string{"cohort": string(cohortName)})
				expectGaugeCount(t, kueuemetrics.CohortSubtreeResourceReservations, 0, map[string]string{"cohort": string(cohortName)})
			}
		})
	}
}

func TestApplyCohortMetricPointReportsUnlimitedAsInf(t *testing.T) {
	defer kueuemetrics.InitMetricVectors(nil)

	cache := New(utiltesting.NewFakeClient())
	cohortName := kueue.CohortReference("unlimited")
	fr := resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceMemory}
	labels := cohortQuotaMetricLabels(cohortName, fr)
	clearCohortMetricsForTest(t, cohortName)

	cache.applyCohortMetricPoint(cohortMetricPoint{
		cohortName:      cohortName,
		flavorResource:  fr,
		quotaQty:        resources.NewAmount(math.MaxInt64),
		reservationsQty: resources.NewAmount(math.MaxInt64),
	})

	expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, labels, math.Inf(1))
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, labels, math.Inf(1))
}

func TestRecordCohortMetrics_QuotaHierarchyLikeIntegration(t *testing.T) {
	fixture := newCohortMetricsFixture(t)
	cache := fixture.cache
	ctx, log := fixture.ctx, fixture.log

	frDefaultCPU := resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}
	frFlavor1CPU := resources.FlavorResource{Flavor: "flavor1", Resource: corev1.ResourceCPU}
	frFlavor1GPU := resources.FlavorResource{Flavor: "flavor1", Resource: corev1.ResourceName("nvidia.com/gpu")}

	setupRecordMetricsHierarchy(ctx, t, log, cache,
		[]*kueue.ResourceFlavor{
			utiltestingapi.MakeResourceFlavor("default").Obj(),
			utiltestingapi.MakeResourceFlavor("flavor1").Obj(),
		},
		[]*kueue.Cohort{
			utiltestingapi.MakeCohort("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").
					Resource(corev1.ResourceCPU, "20").
					Resource("nvidia.com/gpu", "5").
					Obj()).
				Obj(),
			utiltestingapi.MakeCohort("ch1").
				Parent("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "15").
					Obj()).
				Obj(),
			utiltestingapi.MakeCohort("ch2").
				Parent("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "10").
					Obj()).
				Obj(),
			utiltestingapi.MakeCohort("ch3").
				Parent("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor1").
					Resource(corev1.ResourceCPU, "5").
					Resource("nvidia.com/gpu", "1").
					Obj()).
				Obj(),
		},
		[]*kueue.ClusterQueue{
			utiltestingapi.MakeClusterQueue("cqa").
				Cohort("ch1").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
				Obj(),
			utiltestingapi.MakeClusterQueue("cqb").
				Cohort("ch1").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj()).
				Obj(),
			utiltestingapi.MakeClusterQueue("cqd").
				Cohort("ch2").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj()).
				Obj(),
			utiltestingapi.MakeClusterQueue("cqe").
				Cohort("ch2").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj()).
				Obj(),
		},
	)
	t.Run("QuotaHierarchyLikeIntegration", func(t *testing.T) {
		clearCohortMetricsForTest(t, "root", "ch1", "ch2", "ch3")

		cache.RecordCohortMetrics(log, "ch1")
		cache.RecordCohortMetrics(log, "ch2")
		cache.RecordCohortMetrics(log, "ch3")

		expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("ch1", frDefaultCPU), 30)
		expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("ch2", frDefaultCPU), 20)
		expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("ch3", frFlavor1CPU), 5)
		expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("ch3", frFlavor1GPU), 1)

		expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("root", frDefaultCPU), 50)
		expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("root", frFlavor1CPU), 25)
		expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("root", frFlavor1GPU), 6)
	})
}

func TestRecordCohortMetrics_ReservationsChildParentLikeIntegration(t *testing.T) {
	fixture := newCohortMetricsFixture(t)
	cache := fixture.cache
	ctx, log := fixture.ctx, fixture.log
	frDefaultCPU := resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}

	setupDefaultRootCh1Ch2Hierarchy(ctx, t, log, cache)

	clearCohortMetricsForTest(t, "root", "ch1", "ch2")

	addTestUsage(cache, []usageChange{
		{cqName: "cqa", fr: frDefaultCPU, val: 6_000},
	})
	cache.RecordCohortMetrics(log, "ch1")
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("ch1", frDefaultCPU), 6)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("root", frDefaultCPU), 6)

	addTestUsage(cache, []usageChange{
		{cqName: "cqa", fr: frDefaultCPU, val: 16_000},
	})
	cache.RecordCohortMetrics(log, "ch1")
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("ch1", frDefaultCPU), 16)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("root", frDefaultCPU), 16)

	addTestUsage(cache, []usageChange{
		{cqName: "cqb", fr: frDefaultCPU, val: 7_000},
	})
	cache.RecordCohortMetrics(log, "ch2")
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("ch2", frDefaultCPU), 7)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("root", frDefaultCPU), 23)

	addTestUsage(cache, []usageChange{
		{cqName: "cqa", fr: frDefaultCPU, val: 6_000},
	})
	cache.RecordCohortMetrics(log, "ch1")
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("ch1", frDefaultCPU), 6)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("ch2", frDefaultCPU), 7)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("root", frDefaultCPU), 13)
}

func TestClearCohortMetrics_ClearsTargetAndAncestors(t *testing.T) {
	fixture := newCohortMetricsFixture(t)
	cache := fixture.cache
	ctx, log := fixture.ctx, fixture.log
	frDefaultCPU := resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}

	setupDefaultRootCh1Ch2Hierarchy(ctx, t, log, cache)

	clearCohortMetricsForTest(t, "root", "ch1", "ch2")
	addTestUsage(cache, []usageChange{
		{cqName: "cqa", fr: frDefaultCPU, val: 6_000},
		{cqName: "cqb", fr: frDefaultCPU, val: 7_000},
	})

	cache.RecordCohortMetrics(log, "ch1")
	cache.RecordCohortMetrics(log, "ch2")
	expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("ch1", frDefaultCPU), 18)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("ch2", frDefaultCPU), 14)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("root", frDefaultCPU), 62)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("root", frDefaultCPU), 13)

	cache.ClearCohortMetrics(log, "ch1")
	expectGaugeCount(t, kueuemetrics.CohortSubtreeQuota, 0, cohortQuotaMetricLabels("ch1", frDefaultCPU))
	expectGaugeCount(t, kueuemetrics.CohortSubtreeResourceReservations, 0, cohortQuotaMetricLabels("ch1", frDefaultCPU))
	expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("ch2", frDefaultCPU), 14)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("ch2", frDefaultCPU), 7)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeQuota, cohortQuotaMetricLabels("root", frDefaultCPU), 44)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeResourceReservations, cohortQuotaMetricLabels("root", frDefaultCPU), 7)
}

func TestCohortMetricsWrittenUnderCacheLock(t *testing.T) {
	fixture := newCohortMetricsFixture(t)
	cache := fixture.cache
	ctx, log := fixture.ctx, fixture.log

	setupDefaultRootCh1Ch2Hierarchy(ctx, t, log, cache)

	originalQuota := kueuemetrics.CohortSubtreeQuota
	t.Cleanup(func() { kueuemetrics.CohortSubtreeQuota = originalQuota })
	writes, writesWithoutLock := 0, 0
	// The label constraint runs inside every gauge write, so it can check whether the cache lock is held.
	kueuemetrics.CohortSubtreeQuota = prometheus.V2.NewGaugeVec(prometheus.GaugeVecOpts{
		Name: "cohort_subtree_quota_lock_check",
		VariableLabels: prometheus.ConstrainedLabels{
			{Name: "cohort", Constraint: func(v string) string {
				writes++
				if cache.TryLock() {
					writesWithoutLock++
					cache.Unlock()
				}
				return v
			}},
			{Name: "flavor"}, {Name: "resource"}, {Name: "replica_role"},
		},
	})

	cache.RecordCohortMetrics(log, "ch1")
	cache.ClearCohortMetrics(log, "ch1")

	if writes != 4 {
		t.Errorf("got %d cohort quota gauge writes, want 4", writes)
	}
	if writesWithoutLock != 0 {
		t.Errorf("%d of %d cohort quota gauge writes ran without the cache lock", writesWithoutLock, writes)
	}
}

func TestAddOrUpdateCohort_Table(t *testing.T) {
	tests := map[string]struct {
		run func(t *testing.T, cache *Cache)
	}{
		"IntegratedInfoMetricsOnReparent": {
			run: func(t *testing.T, cache *Cache) {
				clearCohortMetricsForTest(t, "child", "new-root")
				clearClusterQueueInfoMetricsForTest(t, "cq1")

				newRoot := utiltestingapi.MakeCohort("new-root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "20").Obj()).
					Obj()
				if err := cache.AddOrUpdateCohort(newRoot); err != nil {
					t.Fatalf("adding new-root: %v", err)
				}

				child := utiltestingapi.MakeCohort("child").Parent("new-root").Obj()
				if err := cache.AddOrUpdateCohort(child); err != nil {
					t.Fatalf("reparenting child: %v", err)
				}

				expectGaugeCount(t, kueuemetrics.CohortInfo, 0, cohortMetricInfoLabels("child", "root", "root"))
				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("new-root", "", "new-root"), 1)
				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("child", "new-root", "new-root"), 1)
				expectGaugeValue(t, kueuemetrics.ClusterQueueInfo, cqMetricInfoLabels("cq1", "child", "new-root"), 1)
				// root is explicit: handleParentUpdate must not clear its CohortInfo even though child moved away.
				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("root", "", "root"), 1)
			},
		},
		"DeleteAndRecreateWithDifferentHierarchy": {
			run: func(t *testing.T, cache *Cache) {
				clearCohortMetricsForTest(t, "child", "root2")
				clearClusterQueueInfoMetricsForTest(t, "cq1")

				cache.DeleteCohort(kueue.CohortReference("child"))

				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("child").Parent("root2").Obj()); err != nil {
					t.Fatalf("recreating child under root2: %v", err)
				}

				childImpl := cache.hm.Cohort("child")
				if childImpl == nil {
					t.Fatal("child cohort not found after recreation")
				}

				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("child", "root2", "root2"), 1)
				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("root2", "", "root2"), 1)
				expectGaugeValue(t, kueuemetrics.ClusterQueueInfo, cqMetricInfoLabels("cq1", "child", "root2"), 1)
				expectGaugeCount(t, kueuemetrics.CohortInfo, 0, cohortMetricInfoLabels("child", "root", "root"))
			},
		},
		"ClearsInfoForRemovedImplicitOldParent": {
			run: func(t *testing.T, cache *Cache) {
				clearCohortMetricsForTest(t, "implicit-old", "child", "root")

				childWithImplicitParent := utiltestingapi.MakeCohort("child").Parent("implicit-old").Obj()
				if err := cache.AddOrUpdateCohort(childWithImplicitParent); err != nil {
					t.Fatalf("setting child parent to implicit-old: %v", err)
				}

				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("child", "implicit-old", "implicit-old"), 1)
				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("implicit-old", "", "implicit-old"), 1)

				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("child").Parent("root").Obj()); err != nil {
					t.Fatalf("moving child to root: %v", err)
				}

				if cache.hm.Cohort("implicit-old") != nil {
					t.Fatal("implicit-old should be removed from hierarchy manager")
				}
				expectGaugeCount(t, kueuemetrics.CohortInfo, 0, cohortMetricInfoLabels("implicit-old", "", "implicit-old"))
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			fixture := newCohortMetricsFixture(t)
			setupDefaultRootChildCQHierarchy(fixture.ctx, t, fixture.log, fixture.cache)
			tc.run(t, fixture.cache)
		})
	}
}

func TestUpdateClusterQueue_Table(t *testing.T) {
	tests := map[string]struct {
		run func(t *testing.T, cache *Cache, ctx context.Context, log logr.Logger)
	}{
		"UpdatesInfoMetricsOnHierarchyChange": {
			run: func(t *testing.T, cache *Cache, ctx context.Context, log logr.Logger) {
				clearCohortMetricsForTest(t, "old-root", "old-child", "new-root", "new-child")
				clearClusterQueueInfoMetricsForTest(t, "cq1")

				setupRecordMetricsHierarchy(ctx, t, log, cache,
					[]*kueue.ResourceFlavor{
						utiltestingapi.MakeResourceFlavor("default").Obj(),
					},
					[]*kueue.Cohort{
						utiltestingapi.MakeCohort("old-root").
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "10").Obj()).
							Obj(),
						utiltestingapi.MakeCohort("old-child").Parent("old-root").Obj(),
						utiltestingapi.MakeCohort("new-root").
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "20").Obj()).
							Obj(),
						utiltestingapi.MakeCohort("new-child").Parent("new-root").Obj(),
					},
					[]*kueue.ClusterQueue{
						utiltestingapi.MakeClusterQueue("cq1").
							Cohort("old-child").
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "5").Obj()).
							Obj(),
					},
				)

				updatedCQ := utiltestingapi.MakeClusterQueue("cq1").
					Cohort("new-child").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Obj()
				if err := cache.UpdateClusterQueue(log, updatedCQ); err != nil {
					t.Fatalf("moving cq1 to new-child: %v", err)
				}

				expectGaugeCount(t, kueuemetrics.ClusterQueueInfo, 0, cqMetricInfoLabels("cq1", "old-child", "old-root"))
				expectGaugeValue(t, kueuemetrics.ClusterQueueInfo, cqMetricInfoLabels("cq1", "new-child", "new-root"), 1)
			},
		},
		"ExplicitParentRetainsCohortInfoAfterCQMoves": {
			run: func(t *testing.T, cache *Cache, ctx context.Context, log logr.Logger) {
				clearCohortMetricsForTest(t, "source", "dest")
				clearClusterQueueInfoMetricsForTest(t, "cq1")

				setupRecordMetricsHierarchy(ctx, t, log, cache,
					[]*kueue.ResourceFlavor{
						utiltestingapi.MakeResourceFlavor("default").Obj(),
					},
					[]*kueue.Cohort{
						utiltestingapi.MakeCohort("source").
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "10").Obj()).
							Obj(),
						utiltestingapi.MakeCohort("dest").
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "20").Obj()).
							Obj(),
					},
					[]*kueue.ClusterQueue{
						utiltestingapi.MakeClusterQueue("cq1").
							Cohort("source").
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "5").Obj()).
							Obj(),
					},
				)

				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("source", "", "source"), 1)

				updatedCQ := utiltestingapi.MakeClusterQueue("cq1").
					Cohort("dest").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					Obj()
				if err := cache.UpdateClusterQueue(log, updatedCQ); err != nil {
					t.Fatalf("moving cq1 to dest: %v", err)
				}

				// source is explicit: its CohortInfo must be retained even though cq1 left.
				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("source", "", "source"), 1)
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			fixture := newCohortMetricsFixture(t)
			tc.run(t, fixture.cache, fixture.ctx, fixture.log)
		})
	}
}

type cohortMetricsFixture struct {
	ctx   context.Context
	log   logr.Logger
	cache *Cache
}

func newCohortMetricsFixture(t *testing.T) cohortMetricsFixture {
	t.Helper()
	ctx, log := utiltesting.ContextWithLog(t)
	return cohortMetricsFixture{ctx: ctx, log: log, cache: New(utiltesting.NewFakeClient())}
}

func setupDefaultRootChildCQHierarchy(
	ctx context.Context,
	t *testing.T,
	log logr.Logger,
	cache *Cache,
) {
	t.Helper()
	setupRecordMetricsHierarchy(ctx, t, log, cache,
		[]*kueue.ResourceFlavor{
			utiltestingapi.MakeResourceFlavor("default").Obj(),
		},
		[]*kueue.Cohort{
			utiltestingapi.MakeCohort("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "10").Obj()).
				Obj(),
			utiltestingapi.MakeCohort("child").Parent("root").Obj(),
		},
		[]*kueue.ClusterQueue{
			utiltestingapi.MakeClusterQueue("cq1").
				Cohort("child").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "5").Obj()).
				Obj(),
		},
	)
}

func setupDefaultRootCh1Ch2Hierarchy(
	ctx context.Context,
	t *testing.T,
	log logr.Logger,
	cache *Cache,
) {
	t.Helper()
	setupRecordMetricsHierarchy(ctx, t, log, cache,
		[]*kueue.ResourceFlavor{
			utiltestingapi.MakeResourceFlavor("default").Obj(),
		},
		[]*kueue.Cohort{
			utiltestingapi.MakeCohort("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "30").Obj()).
				Obj(),
			utiltestingapi.MakeCohort("ch1").
				Parent("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "8").Obj()).
				Obj(),
			utiltestingapi.MakeCohort("ch2").
				Parent("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "6").Obj()).
				Obj(),
		},
		[]*kueue.ClusterQueue{
			utiltestingapi.MakeClusterQueue("cqa").
				Cohort("ch1").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
				Obj(),
			utiltestingapi.MakeClusterQueue("cqb").
				Cohort("ch2").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "8").Obj()).
				Obj(),
		},
	)
}

func setupRecordMetricsHierarchy(
	ctx context.Context,
	t *testing.T,
	log logr.Logger,
	cache *Cache,
	flavors []*kueue.ResourceFlavor,
	cohorts []*kueue.Cohort,
	cqs []*kueue.ClusterQueue,
) {
	t.Helper()
	for _, flavor := range flavors {
		cache.AddOrUpdateResourceFlavor(log, flavor)
	}

	for _, ch := range cohorts {
		if err := cache.AddOrUpdateCohort(ch); err != nil {
			t.Fatalf("adding cohort %q: %v", ch.Name, err)
		}
	}

	for _, cq := range cqs {
		if err := cache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("adding clusterQueue %q: %v", cq.Name, err)
		}
	}
}

type usageChange struct {
	cqName kueue.ClusterQueueReference
	fr     resources.FlavorResource
	val    int64
}

// addUsage adds usage to the current node, and adds usage past localQuota
// to its Cohort.
func addTestUsage(cache *Cache, fr []usageChange) {
	for _, val := range fr {
		cache.hm.ClusterQueue(val.cqName).resourceNode.Usage[val.fr] = resources.NewAmount(val.val)
	}
}

func clearCohortMetricsForTest(t *testing.T, cohorts ...kueue.CohortReference) {
	t.Helper()
	for _, cohort := range cohorts {
		if cohort != "" {
			kueuemetrics.ClearCohortMetrics(cohort)
			kueuemetrics.ClearCohortInfo(cohort)
		}
	}
	t.Cleanup(func() {
		for _, cohort := range cohorts {
			if cohort != "" {
				kueuemetrics.ClearCohortMetrics(cohort)
				kueuemetrics.ClearCohortInfo(cohort)
			}
		}
	})
}
func clearClusterQueueInfoMetricsForTest(t *testing.T, cqs ...kueue.ClusterQueueReference) {
	t.Helper()
	for _, cq := range cqs {
		if cq != "" {
			kueuemetrics.ClearClusterQueueInfo(cq)
		}
	}
	t.Cleanup(func() {
		for _, cq := range cqs {
			if cq != "" {
				kueuemetrics.ClearClusterQueueInfo(cq)
			}
		}
	})
}

func cohortQuotaMetricLabels(cohortName kueue.CohortReference, fr resources.FlavorResource) map[string]string {
	return map[string]string{
		"cohort":       string(cohortName),
		"flavor":       string(fr.Flavor),
		"resource":     string(fr.Resource),
		"replica_role": "standalone",
	}
}

func cohortMetricInfoLabels(cohortName kueue.CohortReference, parentCohort, rootCohort string) map[string]string {
	return map[string]string{
		"cohort":                     string(cohortName),
		"parent_cohort":              parentCohort,
		"root_cohort":                rootCohort,
		"dynamic_quota_orchestrator": "",
		"replica_role":               "standalone",
	}
}

func cqMetricInfoLabels(cqName kueue.ClusterQueueReference, parentCohort, rootCohort string) map[string]string {
	return map[string]string{
		"cluster_queue":              string(cqName),
		"parent_cohort":              parentCohort,
		"root_cohort":                rootCohort,
		"dynamic_quota_orchestrator": "",
		"replica_role":               "standalone",
	}
}

func expectGaugeCount(t *testing.T, collector prometheus.Collector, want int, labels map[string]string) {
	t.Helper()
	got := len(utiltestingmetrics.CollectFilteredGaugeVec(collector, labels))
	if got != want {
		t.Fatalf("unexpected metric count for labels %v: got=%d want=%d", labels, got, want)
	}
}

func expectGaugeValue(t *testing.T, collector prometheus.Collector, labels map[string]string, want float64) {
	t.Helper()
	dps := utiltestingmetrics.CollectFilteredGaugeVec(collector, labels)
	if len(dps) != 1 {
		t.Fatalf("expected exactly one metric for labels %v, got=%d", labels, len(dps))
	}
	if dps[0].Value != want {
		t.Fatalf("unexpected metric value for labels %v: got=%v want=%v", labels, dps[0].Value, want)
	}
}

func expectGaugeSum(t *testing.T, collector prometheus.Collector, labels map[string]string, want float64) {
	t.Helper()
	var sum float64
	for _, dp := range utiltestingmetrics.CollectFilteredGaugeVec(collector, labels) {
		sum += dp.Value
	}
	if sum != want {
		t.Fatalf("unexpected metric sum for labels %v: got=%v want=%v", labels, sum, want)
	}
}

func TestDeleteClusterQueue_Table(t *testing.T) {
	tests := map[string]struct {
		run func(t *testing.T, cache *Cache, ctx context.Context, log logr.Logger)
	}{
		"ClearsInfoForImplicitParentAfterCQDeleted": {
			run: func(t *testing.T, cache *Cache, ctx context.Context, log logr.Logger) {
				clearCohortMetricsForTest(t, "implicit")
				clearClusterQueueInfoMetricsForTest(t, "cq1")

				setupRecordMetricsHierarchy(ctx, t, log, cache,
					[]*kueue.ResourceFlavor{
						utiltestingapi.MakeResourceFlavor("default").Obj(),
					},
					nil,
					[]*kueue.ClusterQueue{
						utiltestingapi.MakeClusterQueue("cq1").
							Cohort("implicit").
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "5").Obj()).
							Obj(),
					},
				)

				expectGaugeValue(t, kueuemetrics.ClusterQueueInfo, cqMetricInfoLabels("cq1", "implicit", "implicit"), 1)
				expectGaugeCount(t, kueuemetrics.CohortInfo, 0, cohortMetricInfoLabels("implicit", "", "implicit"))

				cache.DeleteClusterQueue(utiltestingapi.MakeClusterQueue("cq1").Cohort("implicit").Obj())

				if cache.hm.ClusterQueue("cq1") != nil {
					t.Fatal("cq1 should be deleted from hierarchy manager")
				}
				if cache.hm.Cohort("implicit") != nil {
					t.Fatal("implicit cohort should be removed from hierarchy manager")
				}

				expectGaugeCount(t, kueuemetrics.ClusterQueueInfo, 0, cqMetricInfoLabels("cq1", "implicit", "implicit"))
				expectGaugeCount(t, kueuemetrics.CohortInfo, 0, cohortMetricInfoLabels("implicit", "", "implicit"))
			},
		},
		"RetainsCohortInfoForExplicitParentAfterLastCQDeleted": {
			run: func(t *testing.T, cache *Cache, ctx context.Context, log logr.Logger) {
				clearCohortMetricsForTest(t, "explicit-root")
				clearClusterQueueInfoMetricsForTest(t, "sole-cq")

				setupRecordMetricsHierarchy(ctx, t, log, cache,
					[]*kueue.ResourceFlavor{
						utiltestingapi.MakeResourceFlavor("default").Obj(),
					},
					[]*kueue.Cohort{
						utiltestingapi.MakeCohort("explicit-root").
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "10").Obj()).
							Obj(),
					},
					[]*kueue.ClusterQueue{
						utiltestingapi.MakeClusterQueue("sole-cq").
							Cohort("explicit-root").
							ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "5").Obj()).
							Obj(),
					},
				)

				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("explicit-root", "", "explicit-root"), 1)

				cache.DeleteClusterQueue(utiltestingapi.MakeClusterQueue("sole-cq").Cohort("explicit-root").Obj())

				// CohortInfo must be retained even though it now has no CQs.
				expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("explicit-root", "", "explicit-root"), 1)
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			fixture := newCohortMetricsFixture(t)
			tc.run(t, fixture.cache, fixture.ctx, fixture.log)
		})
	}
}

func TestAddClusterQueue_RecordsInfoOnCreateWithoutCohort(t *testing.T) {
	fixture := newCohortMetricsFixture(t)
	cache := fixture.cache
	ctx, log := fixture.ctx, fixture.log

	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())

	clearClusterQueueInfoMetricsForTest(t, "cqa")
	if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cqa").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
			Resource(corev1.ResourceCPU, "10").
			Obj()).
		Obj()); err != nil {
		t.Fatalf("adding clusterQueue cqa: %v", err)
	}

	expectGaugeValue(t, kueuemetrics.ClusterQueueInfo, cqMetricInfoLabels("cqa", "", ""), 1)
}

func TestResyncGaugeMetrics_ReportsHierarchyInfoWithFairSharing(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	cache := New(utiltesting.NewFakeClient(), WithFairSharing(true))

	setupDefaultRootChildCQHierarchy(ctx, t, log, cache)

	clearCohortMetricsForTest(t, "root", "child")
	clearClusterQueueInfoMetricsForTest(t, "cq1")

	cache.ResyncGaugeMetrics(log)

	expectGaugeValue(t, kueuemetrics.ClusterQueueInfo, cqMetricInfoLabels("cq1", "child", "root"), 1)
	expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("root", "", "root"), 1)
	expectGaugeValue(t, kueuemetrics.CohortInfo, cohortMetricInfoLabels("child", "root", "root"), 1)

	weightedShareLabels := map[string]string{
		"cohort":       "child",
		"replica_role": "standalone",
	}
	if got := len(utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.CohortWeightedShare, weightedShareLabels)); got != 1 {
		t.Fatalf("expected one weighted-share metric for child cohort, got=%d", got)
	}
}

func TestResyncCohortGaugeMetrics_ZeroWeightBorrowingReportsNaN(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	cache := New(utiltesting.NewFakeClient(), WithFairSharing(true))

	clearCohortMetricsForTest(t, "root", "child")
	clearClusterQueueInfoMetricsForTest(t, "cq1")

	setupRecordMetricsHierarchy(ctx, t, log, cache,
		[]*kueue.ResourceFlavor{
			utiltestingapi.MakeResourceFlavor("default").Obj(),
		},
		[]*kueue.Cohort{
			utiltestingapi.MakeCohort("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "4").Obj()).
				Obj(),
			utiltestingapi.MakeCohort("child").
				Parent("root").
				FairWeight(resource.MustParse("0")).
				Obj(),
		},
		[]*kueue.ClusterQueue{
			utiltestingapi.MakeClusterQueue("cq1").
				Cohort("child").
				FairWeight(resource.MustParse("0")).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "0").Obj()).
				Obj(),
		},
	)

	now := time.Now()
	wl := utiltestingapi.MakeWorkload("wl1", "ns").
		Request(corev1.ResourceCPU, "2").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq1").
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, "default", "2").
				Obj()).
			Obj(), now).
		AdmittedAt(true, now).
		Obj()
	if !cache.AddOrUpdateWorkload(ctx, log, wl) {
		t.Fatal("expected workload to be added to cache")
	}

	cache.ResyncCohortGaugeMetrics(log, "child")

	weightedShareLabels := map[string]string{
		"cohort":       "child",
		"replica_role": "standalone",
	}
	dps := utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.CohortWeightedShare, weightedShareLabels)
	if len(dps) != 1 {
		t.Fatalf("expected one weighted-share metric for child cohort, got=%d", len(dps))
	}
	if !math.IsNaN(dps[0].Value) {
		t.Fatalf("expected NaN weighted-share metric for zero-weight borrowing cohort, got=%v", dps[0].Value)
	}

	if err := cache.DeleteWorkload(log, workload.Key(wl)); err != nil {
		t.Fatalf("unexpected error deleting workload from cache: %v", err)
	}
	cache.ResyncCohortGaugeMetrics(log, "child")
	expectGaugeValue(t, kueuemetrics.CohortWeightedShare, weightedShareLabels, 0)
}

func TestResyncGaugeMetrics_SkipsCohortInfoForCycle(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	cache := New(utiltesting.NewFakeClient())
	clearCohortMetricsForTest(t, "cohort-a", "cohort-b")

	if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("cohort-a").Parent("cohort-b").Obj()); err != nil {
		t.Fatal("Expected success: no cycle yet")
	}
	// cohort-b -> cohort-a closes the cycle; error is expected.
	_ = cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("cohort-b").Parent("cohort-a").Obj())

	// ResyncGaugeMetrics bulk-resets info metrics then selectively re-emits.
	// Cycle cohorts are skipped (HasCycle=true), so they end up with no CohortInfo.
	cache.ResyncGaugeMetrics(log)

	expectGaugeCount(t, kueuemetrics.CohortInfo, 0, map[string]string{"cohort": "cohort-a"})
	expectGaugeCount(t, kueuemetrics.CohortInfo, 0, map[string]string{"cohort": "cohort-b"})
}

func TestCohortAdmittedWorkloadsFollowHierarchyChanges(t *testing.T) {
	now := time.Now()
	cq1Workload := utiltestingapi.MakeWorkload("cq1-wl", "ns").
		Request(corev1.ResourceCPU, "1").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq1").
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, "default", "1").
				Obj()).
			Obj(), now).
		AdmittedAt(true, now)
	cq2Workload := utiltestingapi.MakeWorkload("cq2-wl", "ns").
		Request(corev1.ResourceCPU, "1").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, "default", "1").
				Obj()).
			Obj(), now).
		AdmittedAt(true, now)
	cq0 := utiltestingapi.MakeClusterQueue("cq0").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj())
	cq1 := utiltestingapi.MakeClusterQueue("cq1").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj())
	cq2 := utiltestingapi.MakeClusterQueue("cq2").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj())
	// A Cohort closing a cycle is rejected but stays in the hierarchy.
	addCohortMayCycle := func(t *testing.T, cache *Cache, ch *kueue.Cohort) {
		t.Helper()
		if err := cache.AddOrUpdateCohort(ch); err != nil && !errors.Is(err, ErrCohortHasCycle) {
			t.Fatal(err)
		}
	}
	gaugeLabels := func(cohort kueue.CohortReference) map[string]string {
		return map[string]string{"cohort": string(cohort), "replica_role": "standalone"}
	}

	cases := map[string]struct {
		cohorts   []*kueue.Cohort
		cqs       []*kueue.ClusterQueue
		workloads []*kueue.Workload
		change    func(t *testing.T, log logr.Logger, cache *Cache)
		// want is each Cohort's count and gauge after change, except that
		// Cohorts in wantNoGauge have no gauge series.
		want        map[kueue.CohortReference]int
		wantNoGauge []kueue.CohortReference
	}{
		"cohort reconciled with unchanged parent keeps implicit root count": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("ch1").Parent("root1").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("ch1").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache) {
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("ch1").Parent("root1").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			want: map[kueue.CohortReference]int{"ch1": 3, "root1": 3},
		},
		"cluster queue updated with unchanged implicit parent keeps its count": {
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("implicit").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache) {
				if err := cache.UpdateClusterQueue(log, cq1.Clone().Cohort("implicit").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			want: map[kueue.CohortReference]int{"implicit": 3},
		},
		"cluster queue moved to another cohort": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("a").Obj(),
				utiltestingapi.MakeCohort("b").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache) {
				if err := cache.UpdateClusterQueue(log, cq1.Clone().Cohort("b").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			want:        map[kueue.CohortReference]int{"a": 0, "b": 3},
			wantNoGauge: []kueue.CohortReference{"a"},
		},
		"cohort moved to another root": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root1").Obj(),
				utiltestingapi.MakeCohort("root2").Obj(),
				utiltestingapi.MakeCohort("ch1").Parent("root1").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("ch1").Obj(), cq2.Clone().Cohort("root2").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
				cq2Workload.Clone().Name("cq2-wl-0").Obj(),
				cq2Workload.Clone().Name("cq2-wl-1").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache) {
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("ch1").Parent("root2").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			want:        map[kueue.CohortReference]int{"root1": 0, "root2": 5, "ch1": 3},
			wantNoGauge: []kueue.CohortReference{"root1"},
		},
		"explicit cohort with children deleted": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("mid").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("mid").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(_ *testing.T, _ logr.Logger, cache *Cache) {
				cache.DeleteCohort("mid")
			},
			want:        map[kueue.CohortReference]int{"root": 0, "mid": 3},
			wantNoGauge: []kueue.CohortReference{"root"},
		},
		"workloads admitted while the hierarchy has a cycle": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("x").Parent("y").Obj(),
				utiltestingapi.MakeCohort("y").Parent("x").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("x").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache) {
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("y").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			want: map[kueue.CohortReference]int{"x": 3, "y": 3},
		},
		"workloads finished while the hierarchy has a cycle": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("x").Parent("y").Obj(),
				utiltestingapi.MakeCohort("y").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("x").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache) {
				addCohortMayCycle(t, cache, utiltestingapi.MakeCohort("y").Parent("x").Obj())
				for _, name := range []string{"cq1-wl-0", "cq1-wl-1", "cq1-wl-2"} {
					if err := cache.DeleteWorkload(log, workload.NewReference("ns", name)); err != nil {
						t.Fatal(err)
					}
				}
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("y").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			want: map[kueue.CohortReference]int{"x": 0, "y": 0},
		},
		"cluster queue deleted while holding workloads": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(_ *testing.T, _ logr.Logger, cache *Cache) {
				cache.DeleteClusterQueue(cq1.Clone().Cohort("a").Obj())
			},
			want:        map[kueue.CohortReference]int{"a": 0},
			wantNoGauge: []kueue.CohortReference{"a"},
		},
		"cohort moved into a cycle": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("p").Obj(),
				utiltestingapi.MakeCohort("a").Parent("p").Obj(),
				utiltestingapi.MakeCohort("b").Parent("a").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq0.Clone().Cohort("p").Obj(), cq1.Clone().Cohort("a").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache) {
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("a").Parent("b").Obj()); !errors.Is(err, ErrCohortHasCycle) {
					t.Fatalf("got error %v, want %v", err, ErrCohortHasCycle)
				}
			},
			want: map[kueue.CohortReference]int{"p": 0},
		},
		"cohort moved into a cycle and out of it again": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("p").Obj(),
				utiltestingapi.MakeCohort("a").Parent("p").Obj(),
				utiltestingapi.MakeCohort("b").Parent("a").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq0.Clone().Cohort("p").Obj(), cq1.Clone().Cohort("a").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache) {
				addCohortMayCycle(t, cache, utiltestingapi.MakeCohort("a").Parent("b").Obj())
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("a").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			want:        map[kueue.CohortReference]int{"p": 0, "a": 3, "b": 0},
			wantNoGauge: []kueue.CohortReference{"b"},
		},
		"cohort moved into a cycle leaves explicit root without cluster queues": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("p").Obj(),
				utiltestingapi.MakeCohort("a").Parent("p").Obj(),
				utiltestingapi.MakeCohort("b").Parent("a").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache) {
				addCohortMayCycle(t, cache, utiltestingapi.MakeCohort("a").Parent("b").Obj())
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("a").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			want:        map[kueue.CohortReference]int{"p": 0, "a": 3},
			wantNoGauge: []kueue.CohortReference{"p"},
		},
		"cycle resolved by deleting a cohort": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("x").Parent("y").Obj(),
				utiltestingapi.MakeCohort("y").Parent("x").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("x").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(_ *testing.T, _ logr.Logger, cache *Cache) {
				cache.DeleteCohort("y")
			},
			want: map[kueue.CohortReference]int{"x": 3, "y": 3},
		},
		"cycle of three resolved by deleting a cohort": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("x").Parent("y").Obj(),
				utiltestingapi.MakeCohort("y").Parent("z").Obj(),
				utiltestingapi.MakeCohort("z").Parent("x").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("x").Obj(), cq2.Clone().Cohort("z").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
				cq2Workload.Clone().Name("cq2-wl-0").Obj(),
				cq2Workload.Clone().Name("cq2-wl-1").Obj(),
			},
			change: func(_ *testing.T, _ logr.Logger, cache *Cache) {
				cache.DeleteCohort("x")
			},
			want:        map[kueue.CohortReference]int{"x": 5, "y": 0, "z": 2},
			wantNoGauge: []kueue.CohortReference{"y"},
		},
		"cohort added with a parent after its cluster queue has workloads": {
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("c").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache) {
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("c").Parent("p").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			want: map[kueue.CohortReference]int{"c": 3, "p": 3},
		},
		"cluster queue moved into a cycle that is then resolved": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("a").Obj(),
				utiltestingapi.MakeCohort("x").Parent("y").Obj(),
				utiltestingapi.MakeCohort("y").Parent("x").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Name("cq1-wl-0").Obj(),
				cq1Workload.Clone().Name("cq1-wl-1").Obj(),
				cq1Workload.Clone().Name("cq1-wl-2").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache) {
				if err := cache.UpdateClusterQueue(log, cq1.Clone().Cohort("x").Obj()); err != nil {
					t.Fatal(err)
				}
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("y").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			want:        map[kueue.CohortReference]int{"a": 0, "x": 3, "y": 3},
			wantNoGauge: []kueue.CohortReference{"a"},
		},
		"without custom labels the single series stays the cohort count": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Obj(), cq2.Clone().Cohort("a").Obj()},
			workloads: []*kueue.Workload{
				cq1Workload.Clone().Obj(),
				cq2Workload.Clone().Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache) {
				if err := cache.DeleteWorkload(log, workload.NewReference("ns", "cq2-wl")); err != nil {
					t.Fatal(err)
				}
			},
			want: map[kueue.CohortReference]int{"a": 1},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			kueuemetrics.CohortSubtreeAdmittedActiveWorkloads.Reset()
			t.Cleanup(kueuemetrics.CohortSubtreeAdmittedActiveWorkloads.Reset)
			fixture := newCohortMetricsFixture(t)
			ctx, log, cache := fixture.ctx, fixture.log, fixture.cache

			for _, ch := range tc.cohorts {
				addCohortMayCycle(t, cache, ch)
			}
			for _, cq := range tc.cqs {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatal(err)
				}
			}
			for _, wl := range tc.workloads {
				if !cache.AddOrUpdateWorkload(ctx, log, wl) {
					t.Fatalf("workload %s not added", wl.Name)
				}
			}

			tc.change(t, log, cache)

			for name, want := range tc.want {
				got := 0
				if ch := cache.hm.Cohort(name); ch != nil {
					got = ch.admittedWorkloadsCount
				}
				if got != want {
					t.Errorf("cohort %s admittedWorkloadsCount = %d, want %d", name, got, want)
				}
				if !slices.Contains(tc.wantNoGauge, name) {
					expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, gaugeLabels(name), float64(want))
				}
			}
			for _, name := range tc.wantNoGauge {
				expectGaugeCount(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, 0, gaugeLabels(name))
			}
		})
	}
}

func TestCohortAdmittedWorkloadsDropsSeriesOfMovedClusterQueueCustomLabels(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	defer kueuemetrics.InitMetricVectors(nil)

	customLabels := kueuemetrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{{Name: "team"}})
	cache := New(utiltesting.NewFakeClient(), WithCustomLabels(customLabels))

	for _, name := range []kueue.CohortReference{"a", "b"} {
		if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort(name).Obj()); err != nil {
			t.Fatal(err)
		}
	}
	cq1 := utiltestingapi.MakeClusterQueue("cq1").
		Cohort("a").
		Label("team", "alpha").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj())
	cq2 := utiltestingapi.MakeClusterQueue("cq2").
		Cohort("a").
		Label("team", "beta").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj())
	now := time.Now()
	for _, cq := range []*kueue.ClusterQueue{cq1.Clone().Obj(), cq2.Clone().Obj()} {
		customLabels.CQStore(kueue.ClusterQueueReference(cq.Name), cq.Labels, cq.Annotations)
		if err := cache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatal(err)
		}
		wl := utiltestingapi.MakeWorkload(cq.Name+"-wl", "ns").
			Request(corev1.ResourceCPU, "1").
			ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "1").
					Obj()).
				Obj(), now).
			AdmittedAt(true, now).
			Obj()
		if !cache.AddOrUpdateWorkload(ctx, log, wl) {
			t.Fatalf("workload %s not added", wl.Name)
		}
	}

	if err := cache.UpdateClusterQueue(log, cq1.Clone().Cohort("b").Obj()); err != nil {
		t.Fatal(err)
	}

	gaugeLabels := func(cohort kueue.CohortReference, team string) map[string]string {
		return map[string]string{"cohort": string(cohort), "custom_team": team}
	}
	expectGaugeCount(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, 0, gaugeLabels("a", "alpha"))
	expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, gaugeLabels("a", "beta"), 1)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, gaugeLabels("b", "alpha"), 1)
}

func TestCohortAdmittedWorkloadsCustomLabelsCountMatchingClusterQueues(t *testing.T) {
	now := time.Now()
	flavorQuotas := *utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj()
	baseWorkload := utiltestingapi.MakeWorkload("wl", "ns").
		Request(corev1.ResourceCPU, "1").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq1").
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, "default", "1").
				Obj()).
			Obj(), now).
		AdmittedAt(true, now)
	cq1 := utiltestingapi.MakeClusterQueue("cq1").
		ResourceGroup(flavorQuotas)
	cq2 := utiltestingapi.MakeClusterQueue("cq2").
		ResourceGroup(flavorQuotas)
	cq3 := utiltestingapi.MakeClusterQueue("cq3").
		ResourceGroup(flavorQuotas)
	teamLabels := func(cohort kueue.CohortReference, team string) map[string]string {
		return map[string]string{"cohort": string(cohort), "custom_team": team}
	}
	cohortOnly := func(cohort kueue.CohortReference) map[string]string {
		return map[string]string{"cohort": string(cohort)}
	}

	cases := map[string]struct {
		cohorts    []*kueue.Cohort
		cqs        []*kueue.ClusterQueue
		workloads  []*kueue.Workload
		change     func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels)
		wantValues []struct {
			labels map[string]string
			value  float64
		}
		wantSums []struct {
			labels map[string]string
			value  float64
		}
		wantCounts []struct {
			labels map[string]string
			count  int
		}
	}{
		"two cluster queues with different labels sum to the real count": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "beta").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("a", "alpha"), value: 1},
				{labels: teamLabels("a", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("a"), value: 2},
			},
		},
		"deleting a workload updates only its series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "beta").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("a", "alpha"), 1)
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("a", "beta"), 1)
				if err := cache.DeleteWorkload(log, workload.NewReference("ns", "cq2-wl")); err != nil {
					t.Fatal(err)
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("a", "alpha"), value: 1},
				{labels: teamLabels("a", "beta"), value: 0},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("a"), value: 1},
			},
		},
		"ancestor subtree counts only matching cluster queues": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("child").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("child").Label("team", "beta").Obj(),
				cq3.Clone().Cohort("root").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
				baseWorkload.Clone().Name("cq3-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq3").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("child", "alpha"), value: 1},
				{labels: teamLabels("child", "beta"), value: 1},
				{labels: teamLabels("root", "alpha"), value: 2},
				{labels: teamLabels("root", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("child"), value: 2},
				{labels: cohortOnly("root"), value: 3},
			},
		},
		"one-pass rebuild matches nested matching counts": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("child").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("child").Label("team", "beta").Obj(),
				cq3.Clone().Cohort("root").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
				baseWorkload.Clone().Name("cq3-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq3").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				// Reconcile the root so reportTreeAdmittedActiveWorkloads runs the
				// one-pass rebuild instead of the per-ClusterQueue walk.
				// Clear first so wantValues cannot pass on leftover setup series.
				for _, name := range []kueue.CohortReference{"child", "root"} {
					kueuemetrics.ClearCohortSubtreeAdmittedActiveWorkloads(name)
				}
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("root").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("child", "alpha"), value: 1},
				{labels: teamLabels("child", "beta"), value: 1},
				{labels: teamLabels("root", "alpha"), value: 2},
				{labels: teamLabels("root", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("child"), value: 2},
				{labels: cohortOnly("root"), value: 3},
			},
		},
		"one-pass rebuild sums sibling cohorts with different labels": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("right").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("left").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("right").Label("team", "beta").Obj(),
				cq3.Clone().Cohort("right").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
				baseWorkload.Clone().Name("cq3-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq3").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				for _, name := range []kueue.CohortReference{"left", "right", "root"} {
					kueuemetrics.ClearCohortSubtreeAdmittedActiveWorkloads(name)
				}
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("root").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("left", "alpha"), value: 1},
				{labels: teamLabels("right", "alpha"), value: 1},
				{labels: teamLabels("right", "beta"), value: 1},
				{labels: teamLabels("root", "alpha"), value: 2},
				{labels: teamLabels("root", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("left"), value: 1},
				{labels: cohortOnly("right"), value: 2},
				{labels: cohortOnly("root"), value: 3},
			},
			wantCounts: []struct {
				labels map[string]string
				count  int
			}{
				{labels: teamLabels("left", "beta"), count: 0},
			},
		},
		"deleting a cluster queue drops its series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "beta").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("a", "alpha"), 1)
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("a", "beta"), 1)
				cache.DeleteClusterQueue(cq1.Clone().Cohort("a").Label("team", "alpha").Obj())
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("a", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("a"), value: 1},
			},
			wantCounts: []struct {
				labels map[string]string
				count  int
			}{
				{labels: teamLabels("a", "alpha"), count: 0},
			},
		},
		"deleting one of two cluster queues sharing a label keeps the series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("a", "alpha"), 2)
				cache.DeleteClusterQueue(cq1.Clone().Cohort("a").Label("team", "alpha").Obj())
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("a", "alpha"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("a"), value: 1},
			},
		},
		"relabeling a cluster queue moves its series before any workload event": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("a", "alpha"), 1)
				relabeled := cq1.Clone().Cohort("a").Label("team", "beta").Obj()
				customLabels.CQStore(kueue.ClusterQueueReference(relabeled.Name), relabeled.Labels, relabeled.Annotations)
				if err := cache.UpdateClusterQueue(log, relabeled); err != nil {
					t.Fatal(err)
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("a", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("a"), value: 1},
			},
			wantCounts: []struct {
				labels map[string]string
				count  int
			}{
				{labels: teamLabels("a", "alpha"), count: 0},
			},
		},
		"relabeling a cluster queue sharing labels with an idle cluster queue keeps the zero series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("a", "alpha"), 1)
				relabeled := cq1.Clone().Cohort("a").Label("team", "beta").Obj()
				customLabels.CQStore(kueue.ClusterQueueReference(relabeled.Name), relabeled.Labels, relabeled.Annotations)
				if err := cache.UpdateClusterQueue(log, relabeled); err != nil {
					t.Fatal(err)
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("a", "alpha"), value: 0},
				{labels: teamLabels("a", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("a"), value: 1},
			},
		},
		"relabeling one of two cluster queues sharing a label keeps the other series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("a", "alpha"), 2)
				relabeled := cq1.Clone().Cohort("a").Label("team", "beta").Obj()
				customLabels.CQStore(kueue.ClusterQueueReference(relabeled.Name), relabeled.Labels, relabeled.Annotations)
				if err := cache.UpdateClusterQueue(log, relabeled); err != nil {
					t.Fatal(err)
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("a", "alpha"), value: 1},
				{labels: teamLabels("a", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("a"), value: 2},
			},
		},
		"relabeling a nested cluster queue updates ancestor series": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("child").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("child").Label("team", "beta").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				relabeled := cq1.Clone().Cohort("child").Label("team", "gamma").Obj()
				customLabels.CQStore(kueue.ClusterQueueReference(relabeled.Name), relabeled.Labels, relabeled.Annotations)
				if err := cache.UpdateClusterQueue(log, relabeled); err != nil {
					t.Fatal(err)
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("child", "gamma"), value: 1},
				{labels: teamLabels("child", "beta"), value: 1},
				{labels: teamLabels("root", "gamma"), value: 1},
				{labels: teamLabels("root", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("child"), value: 2},
				{labels: cohortOnly("root"), value: 2},
			},
			wantCounts: []struct {
				labels map[string]string
				count  int
			}{
				{labels: teamLabels("child", "alpha"), count: 0},
				{labels: teamLabels("root", "alpha"), count: 0},
			},
		},
		"moving a relabeled cluster queue drops the old parent series": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("a").Obj(),
				utiltestingapi.MakeCohort("b").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "beta").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				moved := cq1.Clone().Cohort("b").Label("team", "gamma").Obj()
				customLabels.CQStore(kueue.ClusterQueueReference(moved.Name), moved.Labels, moved.Annotations)
				if err := cache.UpdateClusterQueue(log, moved); err != nil {
					t.Fatal(err)
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("a", "beta"), value: 1},
				{labels: teamLabels("b", "gamma"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("a"), value: 1},
				{labels: cohortOnly("b"), value: 1},
			},
			wantCounts: []struct {
				labels map[string]string
				count  int
			}{
				{labels: teamLabels("a", "alpha"), count: 0},
				{labels: teamLabels("a", "gamma"), count: 0},
				{labels: teamLabels("b", "alpha"), count: 0},
			},
		},
		"deleting an explicit cohort keeps per-label counts on the implicit replacement": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "beta").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				cache.DeleteCohort("a")
				if cache.hm.Cohort("a") == nil {
					t.Fatal("implicit cohort a should remain after deleting the explicit cohort")
				}
				extra := baseWorkload.Clone().Name("cq1-wl-2").Obj()
				if !cache.AddOrUpdateWorkload(t.Context(), log, extra) {
					t.Fatal("workload cq1-wl-2 not added")
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("a", "alpha"), value: 2},
				{labels: teamLabels("a", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("a"), value: 3},
			},
		},
		"relabeling the only cluster queue of an implicit cohort keeps the count": {
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("implicit").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("implicit", "alpha"), 1)
				relabeled := cq1.Clone().Cohort("implicit").Label("team", "beta").Obj()
				customLabels.CQStore(kueue.ClusterQueueReference(relabeled.Name), relabeled.Labels, relabeled.Annotations)
				if err := cache.UpdateClusterQueue(log, relabeled); err != nil {
					t.Fatal(err)
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("implicit", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("implicit"), value: 1},
			},
			wantCounts: []struct {
				labels map[string]string
				count  int
			}{
				{labels: teamLabels("implicit", "alpha"), count: 0},
			},
		},
		"updating a cluster queue on an implicit parent keeps per-label counts": {
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("implicit").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("implicit").Label("team", "beta").Obj(),
			},
			workloads: []*kueue.Workload{
				baseWorkload.Clone().Name("cq1-wl").Obj(),
				baseWorkload.Clone().Name("cq2-wl").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "1").
						Obj()).
					Obj(), now).AdmittedAt(true, now).Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				unchanged := cq1.Clone().Cohort("implicit").Label("team", "alpha").Obj()
				customLabels.CQStore(kueue.ClusterQueueReference(unchanged.Name), unchanged.Labels, unchanged.Annotations)
				if err := cache.UpdateClusterQueue(log, unchanged); err != nil {
					t.Fatal(err)
				}
				extra := baseWorkload.Clone().Name("cq1-wl-2").Obj()
				if !cache.AddOrUpdateWorkload(t.Context(), log, extra) {
					t.Fatal("workload cq1-wl-2 not added")
				}
			},
			wantValues: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: teamLabels("implicit", "alpha"), value: 2},
				{labels: teamLabels("implicit", "beta"), value: 1},
			},
			wantSums: []struct {
				labels map[string]string
				value  float64
			}{
				{labels: cohortOnly("implicit"), value: 3},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			defer kueuemetrics.InitMetricVectors(nil)

			customLabels := kueuemetrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{{Name: "team"}})
			cache := New(utiltesting.NewFakeClient(), WithCustomLabels(customLabels))
			for _, ch := range tc.cohorts {
				if err := cache.AddOrUpdateCohort(ch); err != nil {
					t.Fatal(err)
				}
			}
			for _, cq := range tc.cqs {
				customLabels.CQStore(kueue.ClusterQueueReference(cq.Name), cq.Labels, cq.Annotations)
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatal(err)
				}
			}
			for _, wl := range tc.workloads {
				if !cache.AddOrUpdateWorkload(ctx, log, wl) {
					t.Fatalf("workload %s not added", wl.Name)
				}
			}
			if tc.change != nil {
				tc.change(t, log, cache, customLabels)
			}
			for _, want := range tc.wantValues {
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, want.labels, want.value)
			}
			for _, want := range tc.wantSums {
				expectGaugeSum(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, want.labels, want.value)
			}
			for _, want := range tc.wantCounts {
				expectGaugeCount(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, want.count, want.labels)
			}
		})
	}
}

func TestCohortAdmittedWorkloadsRelabelSynchronizesWithCacheLock(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	defer kueuemetrics.InitMetricVectors(nil)

	customLabels := kueuemetrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{{Name: "team"}})
	cache := New(utiltesting.NewFakeClient(), WithCustomLabels(customLabels))
	if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("a").Obj()); err != nil {
		t.Fatal(err)
	}

	flavorQuotas := *utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "100").Obj()
	cqAlpha := utiltestingapi.MakeClusterQueue("cq-alpha").
		Cohort("a").
		Label("team", "alpha").
		ResourceGroup(flavorQuotas).
		Obj()
	cqBeta := utiltestingapi.MakeClusterQueue("cq-beta").
		Cohort("a").
		Label("team", "beta").
		ResourceGroup(flavorQuotas).
		Obj()
	now := time.Now()
	requested := utiltestingapi.MakeWorkload("", "ns").Request(corev1.ResourceCPU, "1")
	alpha0 := requested.Clone().Name("cq-alpha-wl-0").SimpleReserveQuota("cq-alpha", "default", now).AdmittedAt(true, now).Obj()
	beta0 := requested.Clone().Name("cq-beta-wl-0").SimpleReserveQuota("cq-beta", "default", now).AdmittedAt(true, now).Obj()
	alpha1 := requested.Clone().Name("cq-alpha-wl-1").SimpleReserveQuota("cq-alpha", "default", now).AdmittedAt(true, now).Obj()
	beta1 := requested.Clone().Name("cq-beta-wl-1").SimpleReserveQuota("cq-beta", "default", now).AdmittedAt(true, now).Obj()
	for _, item := range []struct {
		cq *kueue.ClusterQueue
		wl *kueue.Workload
	}{
		{cqAlpha, alpha0},
		{cqBeta, beta0},
	} {
		customLabels.CQStore(kueue.ClusterQueueReference(item.cq.Name), item.cq.Labels, item.cq.Annotations)
		if err := cache.AddClusterQueue(ctx, item.cq); err != nil {
			t.Fatal(err)
		}
		if !cache.AddOrUpdateWorkload(ctx, log, item.wl) {
			t.Fatalf("workload %s not added", item.wl.Name)
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		relabeled := utiltestingapi.MakeClusterQueue("cq-alpha").
			Cohort("a").
			Label("team", "gamma").
			ResourceGroup(flavorQuotas).
			Obj()
		customLabels.CQStore(kueue.ClusterQueueReference(relabeled.Name), relabeled.Labels, relabeled.Annotations)
		if !cache.AddOrUpdateWorkload(ctx, log, alpha1) {
			t.Error("workload cq-alpha-wl-1 not added")
		}
		if err := cache.UpdateClusterQueue(log, relabeled); err != nil {
			t.Errorf("relabel UpdateClusterQueue: %v", err)
		}
	})
	wg.Go(func() {
		<-start
		if !cache.AddOrUpdateWorkload(ctx, log, beta1) {
			t.Error("workload cq-beta-wl-1 not added")
		}
	})
	wg.Go(func() {
		<-start
		if err := cache.DeleteWorkload(log, workload.NewReference("ns", "cq-beta-wl-0")); err != nil {
			t.Errorf("DeleteWorkload cq-beta-wl-0: %v", err)
		}
	})
	close(start)
	wg.Wait()

	teamLabels := func(team string) map[string]string {
		return map[string]string{"cohort": "a", "custom_team": team}
	}
	expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("gamma"), 2)
	expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, teamLabels("beta"), 1)
	expectGaugeCount(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, 0, teamLabels("alpha"))

	wantAdmitted := 0
	if ch := cache.hm.Cohort("a"); ch != nil {
		wantAdmitted = ch.admittedWorkloadsCount
	}
	if wantAdmitted != 3 {
		t.Fatalf("admittedWorkloadsCount = %d, want 3", wantAdmitted)
	}
	expectGaugeSum(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, map[string]string{"cohort": "a"}, float64(wantAdmitted))
}

func TestCohortSubtreeAdmittedActiveWorkloadsWorkloadLabels(t *testing.T) {
	now := time.Now()
	flavorQuotas := *utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()
	podSetAssignment := utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
		Assignment(corev1.ResourceCPU, "default", "1").
		Obj()
	baseWl := utiltestingapi.MakeWorkload("", "ns").Request(corev1.ResourceCPU, "1")
	wlOnCQ1 := baseWl.Clone().
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq1").PodSets(podSetAssignment).Obj(), now).
		AdmittedAt(true, now)
	wlOnCQ2 := baseWl.Clone().
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq2").PodSets(podSetAssignment).Obj(), now).
		AdmittedAt(true, now)
	cq1 := utiltestingapi.MakeClusterQueue("cq1").ResourceGroup(flavorQuotas)
	cq2 := utiltestingapi.MakeClusterQueue("cq2").ResourceGroup(flavorQuotas)
	teamAndKind := []configapi.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").Obj(),
		utiltestingapi.MakeCustomLabel("kind").SourceKind(configapi.SourceKindWorkload).TrackedValues("training", "inference").Obj(),
	}
	series := func(cohort kueue.CohortReference, team, kind string) map[string]string {
		return map[string]string{"cohort": string(cohort), "custom_team": team, "custom_kind": kind}
	}
	teamOnly := func(cohort kueue.CohortReference, team string) map[string]string {
		return map[string]string{"cohort": string(cohort), "custom_team": team}
	}
	cohortOnly := func(cohort kueue.CohortReference) map[string]string {
		return map[string]string{"cohort": string(cohort)}
	}
	relabel := func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels, cq *kueue.ClusterQueue) {
		t.Helper()
		customLabels.CQStore(kueue.ClusterQueueReference(cq.Name), cq.Labels, cq.Annotations)
		if err := cache.UpdateClusterQueue(log, cq); err != nil {
			t.Fatal(err)
		}
	}

	type seriesValue struct {
		labels map[string]string
		value  float64
	}
	type seriesCount struct {
		labels map[string]string
		count  int
	}
	cases := map[string]struct {
		// entries defaults to teamAndKind.
		entries   []configapi.ControllerMetricsCustomLabel
		cohorts   []*kueue.Cohort
		cqs       []*kueue.ClusterQueue
		workloads []*kueue.Workload
		change    func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels)
		// wantAdmitted is the subtree admitted count of each Cohort, which the
		// Cohort's series must also sum to.
		wantAdmitted map[kueue.CohortReference]int
		wantValues   []seriesValue
		wantCounts   []seriesCount
	}{
		"two workload values in one cluster queue": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl3").Label("kind", "inference").Obj(),
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 3},
			wantValues: []seriesValue{
				{labels: series("a", "alpha", "training"), value: 2},
				{labels: series("a", "alpha", "inference"), value: 1},
			},
			wantCounts: []seriesCount{{labels: cohortOnly("a"), count: 2}},
		},
		"nested cohorts both carry the breakdown": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("child").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("root").Label("team", "beta").Obj(),
			},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
				wlOnCQ2.Clone().Name("wl3").Label("kind", "training").Obj(),
			},
			wantAdmitted: map[kueue.CohortReference]int{"child": 2, "root": 3},
			wantValues: []seriesValue{
				{labels: series("child", "alpha", "training"), value: 1},
				{labels: series("child", "alpha", "inference"), value: 1},
				{labels: series("root", "alpha", "training"), value: 1},
				{labels: series("root", "alpha", "inference"), value: 1},
				{labels: series("root", "beta", "training"), value: 1},
			},
			wantCounts: []seriesCount{
				{labels: cohortOnly("child"), count: 2},
				{labels: cohortOnly("root"), count: 3},
			},
		},
		"untracked and missing values share the untracked series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "finetune").Obj(),
				wlOnCQ1.Clone().Name("wl2").Obj(),
				wlOnCQ1.Clone().Name("wl3").Label("kind", "training").Obj(),
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 3},
			wantValues: []seriesValue{
				{labels: series("a", "alpha", configapi.UntrackedCustomLabelValue), value: 2},
				{labels: series("a", "alpha", "training"), value: 1},
			},
			wantCounts: []seriesCount{{labels: cohortOnly("a"), count: 2}},
		},
		"a workload label change moves the count and leaves the old series at zero": {
			cohorts:   []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:       []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj()},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, series("a", "alpha", "training"), 1)
				if !cache.AddOrUpdateWorkload(t.Context(), log, wlOnCQ1.Clone().Name("wl1").Label("kind", "inference").Obj()) {
					t.Fatal("workload wl1 not updated")
				}
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 1},
			wantValues: []seriesValue{
				{labels: series("a", "alpha", "training"), value: 0},
				{labels: series("a", "alpha", "inference"), value: 1},
			},
		},
		"a workload deletion leaves its series at zero": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				if err := cache.DeleteWorkload(log, workload.NewReference("ns", "wl2")); err != nil {
					t.Fatal(err)
				}
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 1},
			wantValues: []seriesValue{
				{labels: series("a", "alpha", "training"), value: 1},
				{labels: series("a", "alpha", "inference"), value: 0},
			},
		},
		"a rebuild keeps the incremental series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "training").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				if !cache.AddOrUpdateWorkload(t.Context(), log, wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj()) {
					t.Fatal("workload wl2 not updated")
				}
				// Clear first so the values cannot come from the incremental reports.
				kueuemetrics.ClearCohortSubtreeAdmittedActiveWorkloads("a")
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("a").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 2},
			wantValues: []seriesValue{
				{labels: series("a", "alpha", "training"), value: 1},
				{labels: series("a", "alpha", "inference"), value: 1},
			},
		},
		"a resync reports every workload series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				kueuemetrics.ClearCohortSubtreeAdmittedActiveWorkloads("a")
				cache.ResyncClusterQueueGaugeMetrics("cq1")
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 2},
			wantValues: []seriesValue{
				{labels: series("a", "alpha", "training"), value: 1},
				{labels: series("a", "alpha", "inference"), value: 1},
			},
			wantCounts: []seriesCount{{labels: cohortOnly("a"), count: 2}},
		},
		"a cluster queue relabel moves every workload series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl3").Label("kind", "inference").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				relabel(t, log, cache, customLabels, cq1.Clone().Cohort("a").Label("team", "beta").Obj())
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 3},
			wantValues: []seriesValue{
				{labels: series("a", "beta", "training"), value: 2},
				{labels: series("a", "beta", "inference"), value: 1},
			},
			wantCounts: []seriesCount{
				{labels: teamOnly("a", "alpha"), count: 0},
				{labels: cohortOnly("a"), count: 2},
			},
		},
		"a cluster queue relabel keeps old series another cluster queue still reports": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
				wlOnCQ2.Clone().Name("wl3").Label("kind", "training").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				relabel(t, log, cache, customLabels, cq1.Clone().Cohort("a").Label("team", "beta").Obj())
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 3},
			wantValues: []seriesValue{
				{labels: series("a", "alpha", "training"), value: 1},
				{labels: series("a", "beta", "training"), value: 1},
				{labels: series("a", "beta", "inference"), value: 1},
			},
			wantCounts: []seriesCount{
				{labels: series("a", "alpha", "inference"), count: 0},
				{labels: cohortOnly("a"), count: 3},
			},
		},
		"a nested relabel deletes the old child series and keeps the root one a sibling reports": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("child").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("root").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ2.Clone().Name("wl2").Label("kind", "training").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				relabel(t, log, cache, customLabels, cq1.Clone().Cohort("child").Label("team", "beta").Obj())
			},
			wantAdmitted: map[kueue.CohortReference]int{"child": 1, "root": 2},
			wantValues: []seriesValue{
				{labels: series("child", "beta", "training"), value: 1},
				{labels: series("root", "alpha", "training"), value: 1},
				{labels: series("root", "beta", "training"), value: 1},
			},
			wantCounts: []seriesCount{
				{labels: teamOnly("child", "alpha"), count: 0},
				{labels: cohortOnly("child"), count: 1},
				{labels: cohortOnly("root"), count: 2},
			},
		},
		"a nested relabel keeps a zero root series a sibling still reports": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("child").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("root").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ2.Clone().Name("wl2").Label("kind", "training").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				if err := cache.DeleteWorkload(log, workload.NewReference("ns", "wl2")); err != nil {
					t.Fatal(err)
				}
				relabel(t, log, cache, customLabels, cq1.Clone().Cohort("child").Label("team", "beta").Obj())
			},
			wantAdmitted: map[kueue.CohortReference]int{"child": 1, "root": 1},
			wantValues: []seriesValue{
				{labels: series("child", "beta", "training"), value: 1},
				{labels: series("root", "alpha", "training"), value: 0},
				{labels: series("root", "beta", "training"), value: 1},
			},
			wantCounts: []seriesCount{
				{labels: teamOnly("child", "alpha"), count: 0},
				{labels: cohortOnly("child"), count: 1},
				{labels: cohortOnly("root"), count: 2},
			},
		},
		"a relabel leaves no zero series behind": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("child").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				if err := cache.DeleteWorkload(log, workload.NewReference("ns", "wl2")); err != nil {
					t.Fatal(err)
				}
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, series("child", "alpha", "inference"), 0)
				relabel(t, log, cache, customLabels, cq1.Clone().Cohort("child").Label("team", "beta").Obj())
			},
			wantAdmitted: map[kueue.CohortReference]int{"child": 1, "root": 1},
			wantValues: []seriesValue{
				{labels: series("child", "beta", "training"), value: 1},
				{labels: series("root", "beta", "training"), value: 1},
			},
			wantCounts: []seriesCount{
				{labels: cohortOnly("child"), count: 1},
				{labels: cohortOnly("root"), count: 1},
			},
		},
		"a relabel under an implicit cohort leaves no zero series behind": {
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("implicit").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				if err := cache.DeleteWorkload(log, workload.NewReference("ns", "wl2")); err != nil {
					t.Fatal(err)
				}
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, series("implicit", "alpha", "inference"), 0)
				relabel(t, log, cache, customLabels, cq1.Clone().Cohort("implicit").Label("team", "beta").Obj())
			},
			wantAdmitted: map[kueue.CohortReference]int{"implicit": 1},
			wantValues:   []seriesValue{{labels: series("implicit", "beta", "training"), value: 1}},
			wantCounts:   []seriesCount{{labels: cohortOnly("implicit"), count: 1}},
		},
		"a resync leaves no zero series behind": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("child").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				if err := cache.DeleteWorkload(log, workload.NewReference("ns", "wl2")); err != nil {
					t.Fatal(err)
				}
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, series("child", "alpha", "inference"), 0)
				cache.ResyncGaugeMetrics(log)
				expectGaugeCount(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, 1, cohortOnly("child"))
				// A later rebuild must not bring the dropped series back.
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("root").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			wantAdmitted: map[kueue.CohortReference]int{"child": 1, "root": 1},
			wantValues: []seriesValue{
				{labels: series("child", "alpha", "training"), value: 1},
				{labels: series("root", "alpha", "training"), value: 1},
			},
			wantCounts: []seriesCount{
				{labels: cohortOnly("child"), count: 1},
				{labels: cohortOnly("root"), count: 1},
			},
		},
		"a resync keeps a zero series that another cluster queue still holds": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("child").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("child").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ2.Clone().Name("wl2").Label("kind", "training").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				for _, wl := range []string{"wl1", "wl2"} {
					if err := cache.DeleteWorkload(log, workload.NewReference("ns", wl)); err != nil {
						t.Fatal(err)
					}
				}
				cache.ResyncClusterQueueGaugeMetrics("cq1")
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, series("child", "alpha", "training"), 0)
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, series("root", "alpha", "training"), 0)
				// Once no cluster queue holds the series, a resync drops it.
				cache.ResyncClusterQueueGaugeMetrics("cq2")
			},
			wantAdmitted: map[kueue.CohortReference]int{"child": 0, "root": 0},
			wantCounts: []seriesCount{
				{labels: cohortOnly("child"), count: 0},
				{labels: cohortOnly("root"), count: 0},
			},
		},
		"a resync keeps a zero series that a cluster queue in a sibling cohort holds": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child1").Parent("root").Obj(),
				utiltestingapi.MakeCohort("child2").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("child1").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("child2").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ2.Clone().Name("wl2").Label("kind", "training").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				for _, wl := range []string{"wl1", "wl2"} {
					if err := cache.DeleteWorkload(log, workload.NewReference("ns", wl)); err != nil {
						t.Fatal(err)
					}
				}
				cache.ResyncClusterQueueGaugeMetrics("cq1")
				expectGaugeCount(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, 0, cohortOnly("child1"))
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, series("child2", "alpha", "training"), 0)
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, series("root", "alpha", "training"), 0)
				cache.ResyncClusterQueueGaugeMetrics("cq2")
			},
			wantAdmitted: map[kueue.CohortReference]int{"child1": 0, "child2": 0, "root": 0},
			wantCounts: []seriesCount{
				{labels: cohortOnly("child1"), count: 0},
				{labels: cohortOnly("child2"), count: 0},
				{labels: cohortOnly("root"), count: 0},
			},
		},
		"a resync under a cohort cycle drops the zero series": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("x").Parent("y").Obj(),
				utiltestingapi.MakeCohort("y").Obj(),
			},
			cqs:       []*kueue.ClusterQueue{cq1.Clone().Cohort("x").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj()},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				if err := cache.DeleteWorkload(log, workload.NewReference("ns", "wl1")); err != nil {
					t.Fatal(err)
				}
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("y").Parent("x").Obj()); !errors.Is(err, ErrCohortHasCycle) {
					t.Fatalf("Creating Cohort cycle: got error %v, want %v", err, ErrCohortHasCycle)
				}
				cache.ResyncClusterQueueGaugeMetrics("cq1")
			},
			wantAdmitted: map[kueue.CohortReference]int{"x": 0, "y": 0},
			wantCounts: []seriesCount{
				{labels: cohortOnly("x"), count: 0},
				{labels: cohortOnly("y"), count: 0},
			},
		},
		"a cohort update keeps the zero series of a finished workload": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				if err := cache.DeleteWorkload(log, workload.NewReference("ns", "wl2")); err != nil {
					t.Fatal(err)
				}
				// Every Cohort reconcile does this, also after a ClusterQueue status write.
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("a").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 1},
			wantValues: []seriesValue{
				{labels: series("a", "alpha", "training"), value: 1},
				{labels: series("a", "alpha", "inference"), value: 0},
			},
		},
		"a cluster queue moved to another cohort takes its series along": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("a").Obj(),
				utiltestingapi.MakeCohort("b").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "beta").Obj(),
			},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
				wlOnCQ2.Clone().Name("wl3").Label("kind", "training").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, customLabels *kueuemetrics.CustomLabels) {
				relabel(t, log, cache, customLabels, cq1.Clone().Cohort("b").Label("team", "alpha").Obj())
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 1, "b": 2},
			wantValues: []seriesValue{
				{labels: series("a", "beta", "training"), value: 1},
				{labels: series("b", "alpha", "training"), value: 1},
				{labels: series("b", "alpha", "inference"), value: 1},
			},
			wantCounts: []seriesCount{
				{labels: teamOnly("a", "alpha"), count: 0},
				{labels: cohortOnly("a"), count: 1},
			},
		},
		"a reparented cohort takes its series to the new root": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root1").Obj(),
				utiltestingapi.MakeCohort("root2").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root1").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("child").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("child").Parent("root2").Obj()); err != nil {
					t.Fatal(err)
				}
			},
			wantAdmitted: map[kueue.CohortReference]int{"root1": 0, "root2": 2, "child": 2},
			wantValues: []seriesValue{
				{labels: series("child", "alpha", "training"), value: 1},
				{labels: series("child", "alpha", "inference"), value: 1},
				{labels: series("root2", "alpha", "training"), value: 1},
				{labels: series("root2", "alpha", "inference"), value: 1},
			},
			wantCounts: []seriesCount{{labels: cohortOnly("root1"), count: 0}},
		},
		"a deleted cluster queue drops its series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "beta").Obj(),
			},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
				wlOnCQ2.Clone().Name("wl3").Label("kind", "inference").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				cache.DeleteClusterQueue(cq1.Clone().Cohort("a").Label("team", "alpha").Obj())
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 1},
			wantValues:   []seriesValue{{labels: series("a", "beta", "inference"), value: 1}},
			wantCounts: []seriesCount{
				{labels: teamOnly("a", "alpha"), count: 0},
				{labels: cohortOnly("a"), count: 1},
			},
		},
		"a deleted cluster queue with residual pod accounting decrements each workload series": {
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").Label("team", "alpha").Obj(),
				cq2.Clone().Cohort("a").Label("team", "alpha").Obj(),
			},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl3").Label("kind", "inference").Obj(),
				wlOnCQ2.Clone().Name("wl4").Label("kind", "training").Obj(),
			},
			change: func(t *testing.T, _ logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				features.SetFeatureGateDuringTest(t, features.TASResidualPodAccounting, true)
				deleted := cache.hm.ClusterQueue("cq1")
				cache.DeleteClusterQueue(cq1.Clone().Cohort("a").Label("team", "alpha").Obj())
				// The rebuild after the delete hides the decrements, so check them on the removed queue.
				if deleted.admittedWorkloadsCount != 0 {
					t.Errorf("deleted cq1 admittedWorkloadsCount = %d, want 0", deleted.admittedWorkloadsCount)
				}
				entries := 0
				for _, count := range deleted.admittedWorkloadLabelCounts.Iter() {
					entries++
					if count != 0 {
						t.Errorf("deleted cq1 still counts %d admitted workloads for a Workload label set", count)
					}
				}
				if entries != 2 {
					t.Errorf("deleted cq1 tracks %d Workload label sets, want 2", entries)
				}
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 1},
			wantValues:   []seriesValue{{labels: series("a", "alpha", "training"), value: 1}},
			wantCounts: []seriesCount{
				{labels: series("a", "alpha", "inference"), count: 0},
				{labels: cohortOnly("a"), count: 1},
			},
		},
		"a deleted cohort keeps its series on the implicit replacement only": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{cq1.Clone().Cohort("child").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
			},
			change: func(t *testing.T, log logr.Logger, cache *Cache, _ *kueuemetrics.CustomLabels) {
				cache.DeleteCohort("child")
				if !cache.AddOrUpdateWorkload(t.Context(), log, wlOnCQ1.Clone().Name("wl3").Label("kind", "training").Obj()) {
					t.Fatal("workload wl3 not added")
				}
			},
			wantAdmitted: map[kueue.CohortReference]int{"root": 0, "child": 3},
			wantValues: []seriesValue{
				{labels: series("child", "alpha", "training"), value: 2},
				{labels: series("child", "alpha", "inference"), value: 1},
			},
			wantCounts: []seriesCount{{labels: cohortOnly("root"), count: 0}},
		},
		"workload labels only": {
			entries: []configapi.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("kind").SourceKind(configapi.SourceKindWorkload).TrackedValues("training", "inference").Obj(),
			},
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs:     []*kueue.ClusterQueue{cq1.Clone().Cohort("a").Label("team", "alpha").Obj()},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Obj(),
				wlOnCQ1.Clone().Name("wl2").Label("kind", "inference").Obj(),
				wlOnCQ1.Clone().Name("wl3").Label("kind", "inference").Obj(),
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 3},
			wantValues: []seriesValue{
				{labels: map[string]string{"cohort": "a", "custom_kind": "training"}, value: 1},
				{labels: map[string]string{"cohort": "a", "custom_kind": "inference"}, value: 2},
			},
			wantCounts: []seriesCount{{labels: cohortOnly("a"), count: 2}},
		},
		"six cluster queue labels and two workload labels keep every value": {
			entries: []configapi.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("l1").Obj(),
				utiltestingapi.MakeCustomLabel("l2").Obj(),
				utiltestingapi.MakeCustomLabel("l3").Obj(),
				utiltestingapi.MakeCustomLabel("l4").Obj(),
				utiltestingapi.MakeCustomLabel("l5").Obj(),
				utiltestingapi.MakeCustomLabel("l6").Obj(),
				utiltestingapi.MakeCustomLabel("kind").SourceKind(configapi.SourceKindWorkload).TrackedValues("training").Obj(),
				utiltestingapi.MakeCustomLabel("tier").SourceKind(configapi.SourceKindWorkload).TrackedValues("gold").Obj(),
			},
			cohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("a").Obj()},
			cqs: []*kueue.ClusterQueue{
				cq1.Clone().Cohort("a").
					Label("l1", "v1").Label("l2", "v2").Label("l3", "v3").
					Label("l4", "v4").Label("l5", "v5").Label("l6", "v6").
					Obj(),
			},
			workloads: []*kueue.Workload{
				wlOnCQ1.Clone().Name("wl1").Label("kind", "training").Label("tier", "gold").Obj(),
			},
			wantAdmitted: map[kueue.CohortReference]int{"a": 1},
			wantValues: []seriesValue{{
				labels: map[string]string{
					"cohort":    "a",
					"custom_l1": "v1", "custom_l2": "v2", "custom_l3": "v3",
					"custom_l4": "v4", "custom_l5": "v5", "custom_l6": "v6",
					"custom_kind": "training", "custom_tier": "gold",
				},
				value: 1,
			}},
			wantCounts: []seriesCount{{labels: cohortOnly("a"), count: 1}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			defer kueuemetrics.InitMetricVectors(nil)

			entries := tc.entries
			if entries == nil {
				entries = teamAndKind
			}
			customLabels := kueuemetrics.NewCustomLabels(entries)
			cache := New(utiltesting.NewFakeClient(), WithCustomLabels(customLabels))
			for _, ch := range tc.cohorts {
				if err := cache.AddOrUpdateCohort(ch); err != nil {
					t.Fatal(err)
				}
			}
			for _, cq := range tc.cqs {
				customLabels.CQStore(kueue.ClusterQueueReference(cq.Name), cq.Labels, cq.Annotations)
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatal(err)
				}
			}
			for _, wl := range tc.workloads {
				if !cache.AddOrUpdateWorkload(ctx, log, wl) {
					t.Fatalf("workload %s not added", wl.Name)
				}
			}
			if tc.change != nil {
				tc.change(t, log, cache, customLabels)
			}
			for _, want := range tc.wantValues {
				expectGaugeValue(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, want.labels, want.value)
			}
			for _, want := range tc.wantCounts {
				expectGaugeCount(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, want.count, want.labels)
			}
			for name, want := range tc.wantAdmitted {
				ch := cache.hm.Cohort(name)
				if ch == nil {
					t.Fatalf("cohort %s not found", name)
				}
				if ch.admittedWorkloadsCount != want {
					t.Errorf("cohort %s admittedWorkloadsCount = %d, want %d", name, ch.admittedWorkloadsCount, want)
				}
				expectGaugeSum(t, kueuemetrics.CohortSubtreeAdmittedActiveWorkloads, cohortOnly(name), float64(want))
			}
		})
	}
}
