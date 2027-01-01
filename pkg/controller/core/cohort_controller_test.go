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

package core

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestCohortReconcileCohortNotFoundDelete(t *testing.T) {
	cl := utiltesting.NewClientBuilder().Build()
	ctx, _ := utiltesting.ContextWithLog(t)
	cache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cache)
	reconciler := NewCohortReconciler(cl, cache, qManager)

	cohort := utiltestingapi.MakeCohort("cohort").Obj()
	_ = cache.AddOrUpdateCohort(cohort)
	qManager.AddOrUpdateCohort(ctx, cohort)
	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error while building snapshot: %v", err)
	}
	if cohortSnap := snapshot.Cohort("cohort"); cohortSnap == nil {
		t.Fatal("expected Cohort in snapshot")
	}

	if _, err := reconciler.Reconcile(
		ctx,
		reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohort)},
	); err != nil {
		t.Fatal("unexpected error")
	}

	snapshot, err = cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error while building snapshot: %v", err)
	}
	if cohortSnap := snapshot.Cohort("cohort"); cohortSnap != nil {
		t.Fatal("unexpected Cohort in snapshot")
	}
}

func TestCohortReconcileCohortNotFoundIdempotentDelete(t *testing.T) {
	cl := utiltesting.NewClientBuilder().
		Build()
	ctx, _ := utiltesting.ContextWithLog(t)
	cache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cache)
	reconciler := NewCohortReconciler(cl, cache, qManager)

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error while building snapshot: %v", err)
	}
	if cohortSnap := snapshot.Cohort("cohort"); cohortSnap != nil {
		t.Fatal("unexpected Cohort in snapshot")
	}

	cohort := utiltestingapi.MakeCohort("cohort").Obj()
	if _, err := reconciler.Reconcile(
		ctx,
		reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohort)},
	); err != nil {
		t.Fatal("unexpected error")
	}

	snapshot, err = cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error while building snapshot: %v", err)
	}
	if cohortSnap := snapshot.Cohort("cohort"); cohortSnap != nil {
		t.Fatal("unexpected Cohort in snapshot")
	}
}

func TestCohortReconcileCycleReturnsSuccess(t *testing.T) {
	cohortA := utiltestingapi.MakeCohort("cohort-a").Parent("cohort-b").Obj()
	cohortB := utiltestingapi.MakeCohort("cohort-b").Parent("cohort-a").Obj()
	cl := utiltesting.NewClientBuilder().
		WithObjects(cohortA, cohortB).
		WithStatusSubresource(&kueue.Cohort{}).
		Build()
	ctx, _ := utiltesting.ContextWithLog(t)
	cache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cache)
	reconciler := NewCohortReconciler(cl, cache, qManager)

	// no cycle when creating first cohort
	if _, err := reconciler.Reconcile(
		ctx,
		reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohortA)},
	); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Cycles are persisted in the scheduler cache and handled without retrying.
	if _, err := reconciler.Reconcile(
		ctx,
		reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohortB)},
	); err != nil {
		t.Fatalf("unexpected error when adding cycle: %v", err)
	}

	// remove cycle, no error
	if err := cl.Get(ctx, client.ObjectKeyFromObject(cohortB), cohortB); err != nil {
		t.Fatal("unexpected error")
	}
	cohortB.Spec.ParentName = "cohort-c"
	if err := cl.Update(ctx, cohortB); err != nil {
		t.Fatal("unexpected error updating cohort", err)
	}
	if _, err := reconciler.Reconcile(
		ctx,
		reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohortB)},
	); err != nil {
		t.Fatal("unexpected error")
	}
}

func TestCohortReconcileCycleCacheSnapshotBehavior(t *testing.T) {
	// This test verifies the cache Snapshot state during and after a cohort cycle.
	// When AddOrUpdateCohort errors (cycle detected), the reconciler returns early
	// after recording the new parent in the queue manager. The observable effect is
	// that cyclic cohorts are excluded from cache.Snapshot until the cycle is resolved.
	cohortA := utiltestingapi.MakeCohort("cohort-a").Parent("cohort-b").Obj()
	cohortB := utiltestingapi.MakeCohort("cohort-b").Parent("cohort-a").Obj()
	cl := utiltesting.NewClientBuilder().
		WithObjects(cohortA, cohortB).
		WithStatusSubresource(&kueue.Cohort{}).
		Build()
	ctx, _ := utiltesting.ContextWithLog(t)
	cache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cache)
	reconciler := NewCohortReconciler(cl, cache, qManager)

	// Reconcile cohort-a: A -> B, no cycle yet (B is implicit).
	if _, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohortA)}); err != nil {
		t.Fatalf("unexpected error reconciling cohort-a: %v", err)
	}

	// Reconcile cohort-b: B -> A closes the cycle. The reconciler handles the
	// scheduler-cache cycle error without retrying, but still updates the queue manager.
	if _, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohortB)}); err != nil {
		t.Fatalf("unexpected error when adding cycle: %v", err)
	}

	// During cycle: Snapshot excludes both cohorts.
	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error building snapshot during cycle: %v", err)
	}
	if snap := snapshot.Cohort("cohort-a"); snap != nil {
		t.Error("cohort-a should be excluded from Snapshot while in a cycle")
	}
	if snap := snapshot.Cohort("cohort-b"); snap != nil {
		t.Error("cohort-b should be excluded from Snapshot while in a cycle")
	}

	// Resolve the cycle: point cohort-b at an unrelated cohort-c.
	if err := cl.Get(ctx, client.ObjectKeyFromObject(cohortB), cohortB); err != nil {
		t.Fatalf("unexpected error fetching cohort-b: %v", err)
	}
	cohortB.Spec.ParentName = "cohort-c"
	if err := cl.Update(ctx, cohortB); err != nil {
		t.Fatalf("unexpected error updating cohort-b: %v", err)
	}
	// Reconcile cohort-b after resolution: cache succeeds, qManager.AddOrUpdateCohort is called.
	if _, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohortB)}); err != nil {
		t.Fatalf("unexpected error reconciling cohort-b after cycle resolution: %v", err)
	}

	// After resolution: A -> B -> C, no cycle. Both cohorts appear in Snapshot.
	snapshot, err = cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error building snapshot after cycle resolution: %v", err)
	}
	if snap := snapshot.Cohort("cohort-a"); snap == nil {
		t.Error("cohort-a should appear in Snapshot after cycle resolution")
	}
	if snap := snapshot.Cohort("cohort-b"); snap == nil {
		t.Error("cohort-b should appear in Snapshot after cycle resolution")
	}
}

func TestCohortReconcileErrorOtherThanNotFoundNotDeleted(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	funcs := interceptor.Funcs{
		Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return errors.New("error")
		},
	}
	cl := utiltesting.NewClientBuilder().WithInterceptorFuncs(funcs).Build()

	cache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cache)
	reconciler := NewCohortReconciler(cl, cache, qManager)
	cohort := utiltestingapi.MakeCohort("cohort").Obj()
	_ = cache.AddOrUpdateCohort(cohort)
	qManager.AddOrUpdateCohort(ctx, cohort)
	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error while building snapshot: %v", err)
	}
	if cohortSnap := snapshot.Cohort("cohort"); cohortSnap == nil {
		t.Fatal("expected Cohort in snapshot")
	}

	if _, err := reconciler.Reconcile(
		ctx,
		reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohort)},
	); err == nil {
		t.Fatal("expected error")
	}

	snapshot, err = cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error while building snapshot: %v", err)
	}
	if cohortSnap := snapshot.Cohort("cohort"); cohortSnap == nil {
		t.Fatal("expected Cohort in snapshot")
	}
}

func TestCohortReconcileLifecycle(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	cohort := utiltestingapi.MakeCohort("cohort").ResourceGroup(
		*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
	).Obj()
	cl := utiltesting.NewClientBuilder().WithObjects(cohort).WithStatusSubresource(&kueue.Cohort{}).Build()
	cache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cache)
	reconciler := NewCohortReconciler(cl, cache, qManager)
	labels := map[string]string{"cohort": cohort.Name, "flavor": "red", "resource": "cpu", "replica_role": "standalone"}

	// create
	{
		if _, err := reconciler.Reconcile(
			ctx,
			reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohort)},
		); err != nil {
			t.Fatal("unexpected error")
		}

		snapshot, err := cache.Snapshot(ctx)
		if err != nil {
			t.Fatalf("unexpected error while building snapshot: %v", err)
		}
		cohortSnap := snapshot.Cohort("cohort")
		if cohortSnap == nil {
			t.Fatal("expected Cohort in snapshot")
		}

		wantQuotas := resources.FlavorResourceQuantities{
			{Flavor: "red", Resource: "cpu"}: resources.NewAmount(10_000),
		}
		if diff := cmp.Diff(wantQuotas, cohortSnap.ResourceNode.SubtreeQuota); diff != "" {
			t.Fatalf("unexpected quota (-want +got) %s", diff)
		}

		cnq := testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeQuota, labels)
		if cnq == nil {
			t.Fatal("expected metric value")
		}
		wantCNQ := []testingmetrics.MetricDataPoint{
			{Labels: labels, Value: 10},
		}
		checkMetricDataPoints(t, cnq, wantCNQ)
	}

	// update
	{
		if err := cl.Get(ctx, client.ObjectKeyFromObject(cohort), cohort); err != nil {
			t.Fatal("unexpected error")
		}
		cohort.Spec.ResourceGroups[0] = utiltestingapi.ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
		)
		if err := cl.Update(ctx, cohort); err != nil {
			t.Fatal("unexpected error updating cohort", err)
		}
		if _, err := reconciler.Reconcile(
			ctx,
			reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohort)},
		); err != nil {
			t.Fatal("unexpected error")
		}

		snapshot, err := cache.Snapshot(ctx)
		if err != nil {
			t.Fatalf("unexpected error while building snapshot: %v", err)
		}
		cohortSnap := snapshot.Cohort("cohort")
		if cohortSnap == nil {
			t.Fatal("expected Cohort in snapshot")
		}

		wantQuotas := resources.FlavorResourceQuantities{
			{Flavor: "red", Resource: "cpu"}: resources.NewAmount(5_000),
		}
		if diff := cmp.Diff(wantQuotas, cohortSnap.ResourceNode.SubtreeQuota); diff != "" {
			t.Fatalf("unexpected quota (-want +got) %s", diff)
		}

		cnq := testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeQuota, labels)
		if cnq == nil {
			t.Fatal("expected metric value")
		}
		wantCNQ := []testingmetrics.MetricDataPoint{
			{Labels: labels, Value: 5},
		}
		checkMetricDataPoints(t, cnq, wantCNQ)
	}

	// delete
	{
		if err := cl.Delete(ctx, cohort); err != nil {
			t.Fatal("unexpected error during deletion")
		}
		if _, err := reconciler.Reconcile(
			ctx,
			reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohort)},
		); err != nil {
			t.Fatal("unexpected error")
		}

		snapshot, err := cache.Snapshot(ctx)
		if err != nil {
			t.Fatalf("unexpected error while building snapshot: %v", err)
		}
		if cohortSnap := snapshot.Cohort("cohort"); cohortSnap != nil {
			t.Fatal("unexpected Cohort in snapshot")
		}

		cnq := testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeQuota, labels)
		if cnq == nil {
			t.Fatal("expected metric value")
		}
		wantCNQ := []testingmetrics.MetricDataPoint{}
		checkMetricDataPoints(t, cnq, wantCNQ)
	}
}

// TestCohortEventHandlersUpdateCacheWithoutReconcile checks that the event
// handlers alone keep the Cohort and its quota in the cache. On a follower,
// WithLeadingManager does not call Reconcile, so this is what a warm
// follower holds when it takes the lease.
func TestCohortEventHandlersUpdateCacheWithoutReconcile(t *testing.T) {
	red := resources.FlavorResource{Flavor: "red", Resource: "cpu"}
	quota := func(cpu string) kueue.FlavorQuotas {
		return *utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", cpu).Obj()
	}
	root10 := utiltestingapi.MakeCohort("root").ResourceGroup(quota("10")).Obj()
	root5 := utiltestingapi.MakeCohort("root").ResourceGroup(quota("5")).Obj()
	rootToA := utiltestingapi.MakeCohort("root").Parent("cohort-a").Obj()
	aToRoot := utiltestingapi.MakeCohort("cohort-a").Parent("root").Obj()
	aNoParent := utiltestingapi.MakeCohort("cohort-a").Obj()
	rootActive := utiltestingapi.MakeCohort("root").
		ResourceGroup(quota("5")).
		EffectiveQuotas(quota("10")).
		Condition(kueue.EffectiveQuotaActive, metav1.ConditionTrue, kueue.EffectiveQuotaActiveReasonIssued, "").
		Obj()
	rootExpired := utiltestingapi.MakeCohort("root").
		ResourceGroup(quota("5")).
		EffectiveQuotas(quota("10")).
		Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "").
		Obj()

	type cohortEvent struct {
		create *kueue.Cohort
		old    *kueue.Cohort
		update *kueue.Cohort
		delete *kueue.Cohort
	}
	tests := map[string]struct {
		dynamicQuota bool
		events       []cohortEvent
		// reconcile runs the leader's Reconcile for root after the events.
		reconcile bool
		// wantSubtreeQuota is the red cpu quota of root in the snapshot, nil
		// when root is not in the snapshot.
		wantSubtreeQuota *resources.Amount
		wantCQActive     bool
	}{
		"create adds the quota of an explicit Cohort": {
			events:           []cohortEvent{{create: root10}},
			wantSubtreeQuota: new(resources.NewAmount(10_000)),
			wantCQActive:     true,
		},
		"update replaces the quota": {
			events:           []cohortEvent{{create: root10}, {old: root10, update: root5}},
			wantSubtreeQuota: new(resources.NewAmount(5_000)),
			wantCQActive:     true,
		},
		"delete keeps an implicit Cohort without quota": {
			events:           []cohortEvent{{create: root10}, {delete: root10}},
			wantSubtreeQuota: new(resources.NewAmount(0)),
			wantCQActive:     true,
		},
		"delete followed by the leader's Reconcile": {
			events:           []cohortEvent{{create: root10}, {delete: root10}},
			reconcile:        true,
			wantSubtreeQuota: new(resources.NewAmount(0)),
			wantCQActive:     true,
		},
		"the effective quota is used while it is active": {
			dynamicQuota:     true,
			events:           []cohortEvent{{create: rootActive}},
			wantSubtreeQuota: new(resources.NewAmount(10_000)),
			wantCQActive:     true,
		},
		"the effective quota turning inactive switches to the spec quota": {
			dynamicQuota:     true,
			events:           []cohortEvent{{create: rootActive}, {old: rootActive, update: rootExpired}},
			wantSubtreeQuota: new(resources.NewAmount(5_000)),
			wantCQActive:     true,
		},
		"a cycle deactivates the ClusterQueue": {
			events:       []cohortEvent{{create: rootToA}, {create: aToRoot}},
			wantCQActive: false,
		},
		"breaking the cycle reactivates the ClusterQueue": {
			events: []cohortEvent{
				{create: rootToA},
				{create: aToRoot},
				{old: aToRoot, update: aNoParent},
			},
			wantSubtreeQuota: new(resources.NewAmount(0)),
			wantCQActive:     true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.DynamicQuotaOrchestration, tc.dynamicQuota)
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().Build()
			cache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cache)
			reconciler := NewCohortReconciler(cl, cache, qManager)

			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("red").Obj())
			borrower := utiltestingapi.MakeClusterQueue("borrower").
				Cohort("root").
				ResourceGroup(quota("0")).
				Obj()
			if err := cache.AddClusterQueue(ctx, borrower); err != nil {
				t.Fatalf("AddClusterQueue() = %v", err)
			}

			for _, e := range tc.events {
				switch {
				case e.create != nil:
					reconciler.Create(event.TypedCreateEvent[*kueue.Cohort]{Object: e.create.DeepCopy()})
				case e.update != nil:
					reconciler.Update(event.TypedUpdateEvent[*kueue.Cohort]{ObjectOld: e.old.DeepCopy(), ObjectNew: e.update.DeepCopy()})
				case e.delete != nil:
					reconciler.Delete(event.TypedDeleteEvent[*kueue.Cohort]{Object: e.delete.DeepCopy()})
				}
			}
			if tc.reconcile {
				if _, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(root10)}); err != nil {
					t.Fatalf("Reconcile() = %v", err)
				}
			}

			if got := cache.ClusterQueueActive("borrower"); got != tc.wantCQActive {
				t.Errorf("ClusterQueueActive() = %v, want %v", got, tc.wantCQActive)
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Snapshot() = %v", err)
			}
			cohortSnap := snapshot.Cohort("root")
			if tc.wantSubtreeQuota == nil {
				if cohortSnap != nil {
					t.Errorf("Cohort root in snapshot, want it excluded")
				}
				return
			}
			if cohortSnap == nil {
				t.Fatal("Cohort root missing from snapshot")
			}
			if got := cohortSnap.ResourceNode.SubtreeQuota[red]; !got.Equal(*tc.wantSubtreeQuota) {
				t.Errorf("subtree quota = %v, want %v", got, *tc.wantSubtreeQuota)
			}
		})
	}
}

func checkMetricDataPoints(t *testing.T, got, want []testingmetrics.MetricDataPoint) {
	if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b testingmetrics.MetricDataPoint) bool { return a.Less(&b) })); diff != "" {
		t.Fatalf("unexpected metrics (-want +got) %s", diff)
	}
}

func TestCohortReconcilerFilters(t *testing.T) {
	cl := utiltesting.NewClientBuilder().
		Build()
	cache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cache)
	reconciler := NewCohortReconciler(cl, cache, qManager)

	t.Run("delete returns true", func(t *testing.T) {
		if !reconciler.Delete(event.TypedDeleteEvent[*kueue.Cohort]{}) {
			t.Fatal("expected delete to return true")
		}
	})

	t.Run("create returns true", func(t *testing.T) {
		if !reconciler.Create(event.TypedCreateEvent[*kueue.Cohort]{}) {
			t.Fatal("expected create to return true")
		}
	})

	t.Run("generic returns true", func(t *testing.T) {
		if !reconciler.Generic(event.TypedGenericEvent[*kueue.Cohort]{}) {
			t.Fatal("expected generic to return true")
		}
	})

	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		old          *kueue.Cohort
		new          *kueue.Cohort
		want         bool
	}{
		"unchanged returns false": {
			old: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).Obj(),
			new: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).Obj(),
			want: false,
		},
		"changed resource returns true": {
			old: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).Obj(),
			new: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
			).Obj(),
			want: true,
		},
		"adding parent returns true": {
			old:  utiltestingapi.MakeCohort("cohort").Obj(),
			new:  utiltestingapi.MakeCohort("cohort").Parent("parent").Obj(),
			want: true,
		},
		"changing parent returns true": {
			old:  utiltestingapi.MakeCohort("cohort").Parent("old").Obj(),
			new:  utiltestingapi.MakeCohort("cohort").Parent("new").Obj(),
			want: true,
		},
		"deleting parent returns true": {
			old:  utiltestingapi.MakeCohort("cohort").Parent("parent").Obj(),
			new:  utiltestingapi.MakeCohort("cohort").Obj(),
			want: true,
		},
		"adding weight returns true": {
			old:  utiltestingapi.MakeCohort("cohort").Obj(),
			new:  utiltestingapi.MakeCohort("cohort").FairWeight(resource.MustParse("1")).Obj(),
			want: true,
		},
		"deleting weight returns true": {
			old:  utiltestingapi.MakeCohort("cohort").FairWeight(resource.MustParse("1")).Obj(),
			new:  utiltestingapi.MakeCohort("cohort").Obj(),
			want: true,
		},
		"updating weight returns true": {
			old:  utiltestingapi.MakeCohort("cohort").FairWeight(resource.MustParse("1")).Obj(),
			new:  utiltestingapi.MakeCohort("cohort").FairWeight(resource.MustParse("2")).Obj(),
			want: true,
		},
		"updating status.effectiveQuotas with DynamicQuotaOrchestration enabled returns true": {
			featureGates: map[featuregate.Feature]bool{features.DynamicQuotaOrchestration: true},
			old: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).Obj(),
			new: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).EffectiveQuotas(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
			).Obj(),
			want: true,
		},
		"updating status.effectiveQuotas with DynamicQuotaOrchestration disabled returns false": {
			featureGates: map[featuregate.Feature]bool{features.DynamicQuotaOrchestration: false},
			old: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).Obj(),
			new: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).EffectiveQuotas(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
			).Obj(),
			want: false,
		},
		"updating only status.effectiveQuotas.expirationTime with DynamicQuotaOrchestration enabled returns true": {
			featureGates: map[featuregate.Feature]bool{features.DynamicQuotaOrchestration: true},
			old: utiltestingapi.MakeCohort("cohort").EffectiveQuotaStatus(
				utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
				)).Obj(),
			).Obj(),
			new: utiltestingapi.MakeCohort("cohort").EffectiveQuotaStatus(
				utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
				)).ExpirationTime(time.Now().Add(10 * time.Minute)).Obj(),
			).Obj(),
			want: true,
		},
		"updating only status.effectiveQuotas.expirationTime with DynamicQuotaOrchestration disabled returns false": {
			featureGates: map[featuregate.Feature]bool{features.DynamicQuotaOrchestration: false},
			old: utiltestingapi.MakeCohort("cohort").EffectiveQuotaStatus(
				utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
				)).Obj(),
			).Obj(),
			new: utiltestingapi.MakeCohort("cohort").EffectiveQuotaStatus(
				utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
				)).ExpirationTime(time.Now().Add(10 * time.Minute)).Obj(),
			).Obj(),
			want: false,
		},
		"effective quota turning inactive with DynamicQuotaOrchestration enabled returns true": {
			featureGates: map[featuregate.Feature]bool{features.DynamicQuotaOrchestration: true},
			old: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).EffectiveQuotas(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
			).Condition(kueue.EffectiveQuotaActive, metav1.ConditionTrue, kueue.EffectiveQuotaActiveReasonIssued, "").Obj(),
			new: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).EffectiveQuotas(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
			).Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "").Obj(),
			want: true,
		},
		"effective quota turning inactive when spec and effective quotas are equal returns true": {
			featureGates: map[featuregate.Feature]bool{features.DynamicQuotaOrchestration: true},
			old: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).EffectiveQuotas(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).Condition(kueue.EffectiveQuotaActive, metav1.ConditionTrue, kueue.EffectiveQuotaActiveReasonIssued, "").Obj(),
			new: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).EffectiveQuotas(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "").Obj(),
			want: true,
		},
		"updating unrelated status returns false": {
			featureGates: map[featuregate.Feature]bool{features.DynamicQuotaOrchestration: true},
			old: utiltestingapi.MakeCohort("cohort").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
			).Obj(),
			new: func() *kueue.Cohort {
				c := utiltestingapi.MakeCohort("cohort").ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "5").Obj(),
				).Obj()
				c.Status.FairSharing = &kueue.FairSharingStatus{WeightedShare: 10}
				return c
			}(),
			want: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			e := event.TypedUpdateEvent[*kueue.Cohort]{
				ObjectOld: tc.old,
				ObjectNew: tc.new,
			}
			if reconciler.Update(e) != tc.want {
				t.Fatalf("expected %v, got %v", tc.want, !tc.want)
			}
		})
	}
}

// Renewing expirationTime without changing the quota reconciles the Cohort, so it
// requeues for the new time, but does not notify its ClusterQueues.
func TestCohortReconcilerExpirationTimeOnlyUpdateSkipsClusterQueueNotification(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.DynamicQuotaOrchestration, true)
	// The fake client stores timestamps with second precision.
	now := time.Now().Truncate(time.Second)
	effectiveQuotas := utiltestingapi.MakeEffectiveQuotaStatus().
		ResourceGroups(utiltestingapi.ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("red").Resource(corev1.ResourceCPU, "10").Obj(),
		))
	cohort := utiltestingapi.MakeCohort("cohort").EffectiveQuotaStatus(effectiveQuotas.Clone().ExpirationTime(now.Add(5 * time.Minute)).Obj()).Obj()

	cl := utiltesting.NewClientBuilder().WithObjects(cohort).WithStatusSubresource(cohort).Build()
	ctx, _ := utiltesting.ContextWithLog(t)
	cache := schdcache.New(cl)
	qManager := qcache.NewManagerForUnitTests(cl, cache)
	reconciler := NewCohortReconciler(cl, cache, qManager)
	reconciler.clock = testingclock.NewFakeClock(now)
	recorder := &cohortUpdateRecorder{}
	reconciler.AddUpdateWatcher(recorder)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohort)}

	if !reconciler.Create(event.TypedCreateEvent[*kueue.Cohort]{Object: cohort}) {
		t.Fatal("cohort create event was filtered out")
	}
	result, err := reconciler.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error reconciling cohort: %v", err)
	}
	if result.RequeueAfter != 5*time.Minute || len(recorder.updates) != 1 {
		t.Fatalf("after create: RequeueAfter = %v, notifications = %d, want 5m0s, 1", result.RequeueAfter, len(recorder.updates))
	}

	var current kueue.Cohort
	if err := cl.Get(ctx, req.NamespacedName, &current); err != nil {
		t.Fatalf("unexpected error getting cohort: %v", err)
	}
	renewed := current.DeepCopy()
	renewed.Status.EffectiveQuotas.ExpirationTime = &metav1.Time{Time: now.Add(10 * time.Minute)}
	if err := cl.Status().Update(ctx, renewed); err != nil {
		t.Fatalf("unexpected error renewing expirationTime: %v", err)
	}
	if !reconciler.Update(event.TypedUpdateEvent[*kueue.Cohort]{ObjectOld: &current, ObjectNew: renewed}) {
		t.Fatal("expirationTime-only update event was filtered out")
	}
	result, err = reconciler.Reconcile(ctx, req)
	if err != nil {
		t.Fatalf("unexpected error reconciling cohort: %v", err)
	}
	if result.RequeueAfter != 10*time.Minute || len(recorder.updates) != 1 {
		t.Errorf("after renewal: RequeueAfter = %v, notifications = %d, want 10m0s, 1", result.RequeueAfter, len(recorder.updates))
	}
}

// TestUpdateCohortStatusIfChanged verifies the recomputed Cohort status and that the status is
// written to the API server only when it changes.
func TestUpdateCohortStatusIfChanged(t *testing.T) {
	cases := map[string]struct {
		fairSharingEnabled      bool
		featureGates            map[featuregate.Feature]bool
		cohort                  *kueue.Cohort
		setupCache              func(ctx context.Context, t *testing.T, cache *schdcache.Cache)
		cohortStatus            kueue.CohortStatus
		wantCohortStatus        kueue.CohortStatus
		wantStatusUpdates       int
		wantWeightedShareMetric *float64
	}{
		"fair sharing disabled and status unchanged": {},
		"local opt in reports status with global disabled": {
			featureGates:            map[featuregate.Feature]bool{features.RootCohortFairSharing: true},
			cohort:                  utiltestingapi.MakeCohort("cohort").FairSharingEnabled(true).Obj(),
			wantCohortStatus:        kueue.CohortStatus{FairSharing: &kueue.FairSharingStatus{}},
			wantStatusUpdates:       1,
			wantWeightedShareMetric: new(0.0),
		},
		"local opt out clears status with global enabled": {
			featureGates:       map[featuregate.Feature]bool{features.RootCohortFairSharing: true},
			fairSharingEnabled: true,
			cohort:             utiltestingapi.MakeCohort("cohort").FairSharingEnabled(false).Obj(),
			cohortStatus:       kueue.CohortStatus{FairSharing: &kueue.FairSharingStatus{WeightedShare: 3}},
			wantStatusUpdates:  1,
		},
		"fair sharing disabled clears stale weighted share": {
			cohortStatus:      kueue.CohortStatus{FairSharing: &kueue.FairSharingStatus{WeightedShare: 3}},
			wantStatusUpdates: 1,
		},
		"fair sharing enabled and weighted share unchanged": {
			fairSharingEnabled:      true,
			cohortStatus:            kueue.CohortStatus{FairSharing: &kueue.FairSharingStatus{}},
			wantCohortStatus:        kueue.CohortStatus{FairSharing: &kueue.FairSharingStatus{}},
			wantWeightedShareMetric: new(0.0),
		},
		"fair sharing enabled populates weighted share": {
			fairSharingEnabled:      true,
			wantCohortStatus:        kueue.CohortStatus{FairSharing: &kueue.FairSharingStatus{}},
			wantStatusUpdates:       1,
			wantWeightedShareMetric: new(0.0),
		},
		"fair sharing enabled with zero weight borrowing cohort reports NaN metric and MaxInt64 status": {
			fairSharingEnabled: true,
			cohort: utiltestingapi.MakeCohort("cohort").
				Parent("root").
				FairWeight(resource.MustParse("0")).
				Obj(),
			setupCache: func(ctx context.Context, t *testing.T, cache *schdcache.Cache) {
				_, log := utiltesting.ContextWithLog(t)
				cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("red").Obj())
				root := utiltestingapi.MakeCohort("root").ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("red").Resource(corev1.ResourceCPU, "10").Obj(),
				).Obj()
				if err := cache.AddOrUpdateCohort(root); err != nil {
					t.Fatalf("Inserting root cohort in cache: %v", err)
				}
				cq := utiltestingapi.MakeClusterQueue("cq").
					Cohort("cohort").
					FairWeight(resource.MustParse("0")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("red").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj()
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Inserting clusterQueue in cache: %v", err)
				}
				now := time.Now()
				wl := utiltestingapi.MakeWorkload("wl", "ns").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "red", "2").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj()
				if !cache.AddOrUpdateWorkload(ctx, log, wl) {
					t.Fatal("Failed adding workload to cache")
				}
			},
			wantCohortStatus:        kueue.CohortStatus{FairSharing: &kueue.FairSharingStatus{WeightedShare: math.MaxInt64}},
			wantStatusUpdates:       1,
			wantWeightedShareMetric: new(math.NaN()),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, _ := utiltesting.ContextWithLog(t)
			cohort := tc.cohort
			if cohort == nil {
				cohort = utiltestingapi.MakeCohort("cohort").ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("red").Resource("cpu", "10").Obj(),
				).Obj()
			}
			cohort.Status = tc.cohortStatus
			metrics.ClearCohortMetrics(kueue.CohortReference(cohort.Name))
			t.Cleanup(func() {
				metrics.ClearCohortMetrics(kueue.CohortReference(cohort.Name))
			})
			var statusUpdates int
			cl := utiltesting.NewClientBuilder().
				WithObjects(cohort).
				WithStatusSubresource(cohort).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: utiltesting.CountSubResourceUpdates(&statusUpdates)}).
				Build()
			cache := schdcache.New(cl, schdcache.WithFairSharing(tc.fairSharingEnabled))
			if err := cache.AddOrUpdateCohort(cohort); err != nil {
				t.Fatalf("Inserting cohort in cache: %v", err)
			}
			if tc.setupCache != nil {
				tc.setupCache(ctx, t, cache)
			}
			qManager := qcache.NewManagerForUnitTests(cl, cache)
			reconciler := NewCohortReconciler(cl, cache, qManager, CohortReconcilerWithFairSharing(tc.fairSharingEnabled))

			if _, err := reconciler.updateCohortStatusIfChanged(ctx, cohort); err != nil {
				t.Fatalf("Updating cohort status: %v", err)
			}
			if diff := cmp.Diff(tc.wantCohortStatus, cohort.Status); diff != "" {
				t.Errorf("unexpected CohortStatus (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantStatusUpdates, statusUpdates); diff != "" {
				t.Errorf("number of status updates (-want,+got):\n%s", diff)
			}
			if tc.wantWeightedShareMetric != nil {
				dps := testingmetrics.CollectFilteredGaugeVec(metrics.CohortWeightedShare, map[string]string{
					"cohort":       cohort.Name,
					"replica_role": "standalone",
				})
				if len(dps) != 1 {
					t.Fatalf("expected 1 CohortWeightedShare metric data point, got %d", len(dps))
				}
				if diff := cmp.Diff(*tc.wantWeightedShareMetric, dps[0].Value, cmpopts.EquateNaNs()); diff != "" {
					t.Errorf("unexpected CohortWeightedShare metric value (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

// The Cohort controller owns the EffectiveQuotaActive condition and requeues
// the Cohort for expirationTime while the effective quota is active.
func TestCohortReconcileEffectiveQuotaActive(t *testing.T) {
	// The fake client stores timestamps with second precision.
	now := time.Now().Truncate(time.Second)

	cohort := utiltestingapi.MakeCohort("cohort").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("red").Resource(corev1.ResourceCPU, "10").Obj())
	effectiveQuotas := utiltestingapi.MakeEffectiveQuotaStatus().
		ResourceGroups(utiltestingapi.ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("red").Resource(corev1.ResourceCPU, "20").Obj(),
		))
	expired := &metav1.Condition{
		Type:    kueue.EffectiveQuotaActive,
		Status:  metav1.ConditionFalse,
		Reason:  kueue.EffectiveQuotaActiveReasonExpired,
		Message: "status.effectiveQuotas.expirationTime has passed",
	}

	cases := map[string]struct {
		disableFeatureGate bool
		cohort             *kueue.Cohort
		wantCondition      *metav1.Condition
		wantRequeueAfter   time.Duration
	}{
		"expirationTime in the future: Issued and requeued for expirationTime": {
			cohort: cohort.Clone().EffectiveQuotaStatus(effectiveQuotas.Clone().ExpirationTime(now.Add(4 * time.Minute)).Obj()).Obj(),
			wantCondition: &metav1.Condition{
				Type:    kueue.EffectiveQuotaActive,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.EffectiveQuotaActiveReasonIssued,
				Message: "status.effectiveQuotas.expirationTime has not passed",
			},
			wantRequeueAfter: 4 * time.Minute,
		},
		"expirationTime passed: Expired": {
			cohort:        cohort.Clone().EffectiveQuotaStatus(effectiveQuotas.Clone().ExpirationTime(now.Add(-time.Second)).Obj()).Obj(),
			wantCondition: expired,
		},
		"Cohort without spec.resourceGroups follows the same rules": {
			cohort:        utiltestingapi.MakeCohort("cohort").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().ExpirationTime(now.Add(-time.Second)).Obj()).Obj(),
			wantCondition: expired,
		},
		"Issued when expirationTime is cleared": {
			cohort: cohort.Clone().
				EffectiveQuotaStatus(effectiveQuotas.Clone().Obj()).
				Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "").
				Obj(),
			wantCondition: &metav1.Condition{
				Type:    kueue.EffectiveQuotaActive,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.EffectiveQuotaActiveReasonIssued,
				Message: "status.effectiveQuotas.expirationTime is not set",
			},
		},
		"condition removed when effectiveQuotas is cleared": {
			cohort: cohort.Clone().
				Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "").
				Obj(),
		},
		"condition removed when the feature gate is disabled": {
			disableFeatureGate: true,
			cohort: cohort.Clone().
				EffectiveQuotaStatus(effectiveQuotas.Clone().ExpirationTime(now.Add(-time.Second)).Obj()).
				Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "").
				Obj(),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.DynamicQuotaOrchestration, !tc.disableFeatureGate)
			ctx, _ := utiltesting.ContextWithLog(t)

			cl := utiltesting.NewClientBuilder().WithObjects(tc.cohort).WithStatusSubresource(&kueue.Cohort{}).Build()
			cache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cache)
			reconciler := NewCohortReconciler(cl, cache, qManager)
			reconciler.clock = testingclock.NewFakeClock(now)

			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(tc.cohort)})
			if err != nil {
				t.Fatalf("Reconcile failed: %v", err)
			}
			if result.RequeueAfter != tc.wantRequeueAfter {
				t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, tc.wantRequeueAfter)
			}

			got := &kueue.Cohort{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(tc.cohort), got); err != nil {
				t.Fatalf("Failed to get Cohort: %v", err)
			}
			gotCondition := apimeta.FindStatusCondition(got.Status.Conditions, kueue.EffectiveQuotaActive)
			if diff := cmp.Diff(tc.wantCondition, gotCondition, cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime")); diff != "" {
				t.Errorf("Unexpected EffectiveQuotaActive condition (-want,+got):\n%s", diff)
			}
		})
	}
}

type cohortUpdateRecorder struct {
	updates []*kueue.Cohort
}

func (w *cohortUpdateRecorder) NotifyCohortUpdate(_, newCohort *kueue.Cohort) {
	w.updates = append(w.updates, newCohort)
}

// The Cohort reconciler notifies its ClusterQueues when the Cohort changes
// spec or quotas, and, with fair sharing, the tree when a ClusterQueue under it
// is created, deleted or changes spec or quotas, and the tree a Cohort left. It
// does not when a ClusterQueue only wrote its status: the ClusterQueues' own
// status writes would otherwise requeue the Cohort and the Cohort would
// reconcile them all again, forever.
func TestCohortReconcileNotifiesClusterQueuesOnQuotaChangesOnly(t *testing.T) {
	// Notifications after each step, with fair sharing off and on.
	steps := []struct {
		name    string
		wantOff int
		wantOn  int
	}{
		{"cohort created", 1, 1},
		{"cohort requeued", 1, 1},
		{"clusterqueue status write", 1, 1},
		{"clusterqueue quota change", 1, 2},
		{"clusterqueue created", 1, 3},
		{"clusterqueue deleted", 1, 4},
		{"clusterqueue moved", 1, 6},
		{"clusterqueue under the root quota change", 1, 7},
		{"cohort status write", 1, 7},
		{"cohort quota change", 2, 8},
		{"cohort moved", 3, 10},
		{"cohort deleted", 4, 11},
		{"cohort delete event", 4, 12},
	}
	for name, fairSharing := range map[string]bool{"fair sharing off": false, "fair sharing on": true} {
		t.Run(name, func(t *testing.T) {
			cohort := utiltestingapi.MakeCohort("cohort").Parent("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).Obj()
			cq := utiltestingapi.MakeClusterQueue("cq").Cohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj()).Obj()
			rootCQ := utiltestingapi.MakeClusterQueue("root-cq").Cohort("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj()).Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(cohort, cq, rootCQ).WithStatusSubresource(cohort).Build()
			ctx, _ := utiltesting.ContextWithLog(t)
			cache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cache)
			for _, cq := range []*kueue.ClusterQueue{cq, rootCQ} {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("unexpected error adding ClusterQueue to cache: %v", err)
				}
			}
			if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("other").Parent("root").Obj()); err != nil {
				t.Fatalf("unexpected error adding Cohort to cache: %v", err)
			}
			reconciler := NewCohortReconciler(cl, cache, qManager, CohortReconcilerWithFairSharing(fairSharing))
			recorder := &cohortUpdateRecorder{}
			reconciler.AddUpdateWatcher(recorder)
			cqHandler := &cohortCqHandler{reconciler: reconciler}
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohort)}

			expectNotified := func(step string) {
				t.Helper()
				want := 0
				for _, s := range steps {
					if s.name == step {
						want = s.wantOff
						if fairSharing {
							want = s.wantOn
						}
					}
				}
				if got := len(recorder.updates); got != want {
					t.Fatalf("%s: ClusterQueues notified %d times, want %d", step, got, want)
				}
			}
			runReconcile := func(step string) {
				t.Helper()
				if _, err := reconciler.Reconcile(ctx, req); err != nil {
					t.Fatalf("%s: unexpected error reconciling cohort: %v", step, err)
				}
				expectNotified(step)
			}
			forwardClusterQueue := func(step string, oldCQ, newCQ *kueue.ClusterQueue, wantRequeued ...kueue.CohortReference) {
				t.Helper()
				cqHandler.Generic(ctx, event.TypedGenericEvent[clusterQueueUpdate]{Object: clusterQueueUpdate{oldCQ: oldCQ, newCQ: newCQ}}, queue)
				requeued := make([]kueue.CohortReference, 0, queue.Len())
				for queue.Len() > 0 {
					item, _ := queue.Get()
					queue.Done(item)
					requeued = append(requeued, kueue.CohortReference(item.Name))
				}
				if diff := cmp.Diff(wantRequeued, requeued, cmpopts.EquateEmpty(), cmpopts.SortSlices(func(a, b kueue.CohortReference) bool { return a < b })); diff != "" {
					t.Fatalf("%s: unexpected Cohorts requeued (-want/+got)\n%s", step, diff)
				}
			}

			if !reconciler.Create(event.TypedCreateEvent[*kueue.Cohort]{Object: cohort}) {
				t.Fatal("cohort create event was filtered out")
			}
			runReconcile("cohort created")
			runReconcile("cohort requeued")

			cqWithStatus := cq.DeepCopy()
			cqWithStatus.Status.AdmittedWorkloads = 1
			forwardClusterQueue("clusterqueue status write", cq, cqWithStatus, "cohort")
			runReconcile("clusterqueue status write")

			cqWithQuota := cq.DeepCopy()
			cqWithQuota.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("2")
			forwardClusterQueue("clusterqueue quota change", cq, cqWithQuota, "cohort")
			runReconcile("clusterqueue quota change")

			forwardClusterQueue("clusterqueue created", nil, cq, "cohort")
			runReconcile("clusterqueue created")
			forwardClusterQueue("clusterqueue deleted", cq, nil, "cohort")
			runReconcile("clusterqueue deleted")

			cqMoved := cq.DeepCopy()
			cqMoved.Spec.CohortName = "other"
			forwardClusterQueue("clusterqueue moved", cq, cqMoved, "other", "cohort")
			runReconcile("clusterqueue moved")

			// The root is not an ancestor to requeue, so the handler notifies the tree.
			rootCQWithQuota := rootCQ.DeepCopy()
			rootCQWithQuota.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("2")
			forwardClusterQueue("clusterqueue under the root quota change", rootCQ, rootCQWithQuota)
			runReconcile("clusterqueue under the root quota change")

			cohortWithStatus := cohort.DeepCopy()
			cohortWithStatus.Status.FairSharing = &kueue.FairSharingStatus{WeightedShare: 1}
			if reconciler.Update(event.TypedUpdateEvent[*kueue.Cohort]{ObjectOld: cohort, ObjectNew: cohortWithStatus}) {
				t.Fatal("cohort status-only update event was not filtered out")
			}
			runReconcile("cohort status write")

			cohortWithQuota := cohort.DeepCopy()
			cohortWithQuota.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("20")
			if !reconciler.Update(event.TypedUpdateEvent[*kueue.Cohort]{ObjectOld: cohort, ObjectNew: cohortWithQuota}) {
				t.Fatal("cohort quota update event was filtered out")
			}
			runReconcile("cohort quota change")

			// The tree left is notified by the event, the tree joined by Reconcile.
			cohortMoved := cohort.DeepCopy()
			cohortMoved.Spec.ParentName = "other-root"
			if !reconciler.Update(event.TypedUpdateEvent[*kueue.Cohort]{ObjectOld: cohort, ObjectNew: cohortMoved}) {
				t.Fatal("cohort parent update event was filtered out")
			}
			runReconcile("cohort moved")

			if err := cl.Delete(ctx, cohort); err != nil {
				t.Fatalf("unexpected error deleting cohort: %v", err)
			}
			runReconcile("cohort deleted")
			if recorder.updates[len(recorder.updates)-1] != nil {
				t.Fatal("cohort deletion was not notified as a deletion")
			}
			if !reconciler.Delete(event.TypedDeleteEvent[*kueue.Cohort]{Object: cohort}) {
				t.Fatal("cohort delete event was filtered out")
			}
			expectNotified("cohort delete event")
		})
	}
}

func TestCohortReconcileCustomLabelChangeCounters(t *testing.T) {
	unbounded := []configapi.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team_cohort").SourceLabelKey("team").SourceKind(configapi.SourceKindCohort).Obj(),
	}
	bounded := []configapi.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team_cohort").SourceLabelKey("team").SourceKind(configapi.SourceKindCohort).TrackedValues("alpha", "beta").Obj(),
	}
	mixed := []configapi.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team_cohort").SourceLabelKey("team").SourceKind(configapi.SourceKindCohort).TrackedValues("alpha", "beta").Obj(),
		utiltestingapi.MakeCustomLabel("cost_cohort").SourceLabelKey("cost").SourceKind(configapi.SourceKindCohort).Obj(),
	}

	testCases := map[string]struct {
		clConfig           []configapi.ControllerMetricsCustomLabel
		inCycle            bool
		wantOldCounterKept bool
	}{
		"unbounded labels": {
			clConfig: unbounded,
		},
		"bounded labels": {
			clConfig:           bounded,
			wantOldCounterKept: true,
		},
		"mixed labels": {
			clConfig: mixed,
		},
		"unbounded labels, Cohort in a cycle": {
			clConfig: unbounded,
			inCycle:  true,
		},
		"bounded labels, Cohort in a cycle": {
			clConfig:           bounded,
			inCycle:            true,
			wantOldCounterKept: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cLabels := metrics.NewCustomLabels(tc.clConfig)
			t.Cleanup(func() {
				metrics.InitMetricVectors(nil)
			})

			cohortWrapper := utiltestingapi.MakeCohort("cohort-a").Label("team", "alpha")
			cohortB := utiltestingapi.MakeCohort("cohort-b").Parent("cohort-a").Obj()
			objs := []client.Object{}
			if tc.inCycle {
				cohortWrapper = cohortWrapper.Parent("cohort-b")
				objs = append(objs, cohortB)
			}
			cohort := cohortWrapper.Obj()
			objs = append(objs, cohort)
			cl := utiltesting.NewClientBuilder().
				WithObjects(objs...).
				WithStatusSubresource(&kueue.Cohort{}).
				Build()
			cache := schdcache.New(cl, schdcache.WithCustomLabels(cLabels))
			qManager := qcache.NewManagerForUnitTests(cl, cache)
			reconciler := NewCohortReconciler(cl, cache, qManager, CohortReconcilerWithCustomLabels(cLabels))

			if tc.inCycle {
				if _, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohortB)}); err != nil {
					t.Fatalf("Reconcile error: %v", err)
				}
			}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cohort)}
			if _, err := reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("Reconcile error: %v", err)
			}
			cohortRef := kueue.CohortReference(cohort.Name)
			metrics.ReportCohortSubtreeAdmittedWorkload(cohortRef, "", cLabels.CohortGet(cohortRef), nil)

			if err := cl.Get(ctx, client.ObjectKeyFromObject(cohort), cohort); err != nil {
				t.Fatalf("Getting cohort: %v", err)
			}
			cohort.Labels["team"] = "beta"
			if err := cl.Update(ctx, cohort); err != nil {
				t.Fatalf("Updating cohort: %v", err)
			}
			// An admission recorded under the new value must survive the clear.
			newVals := cLabels.MakeValsSet(configapi.SourceKindCohort, cohort.Labels, cohort.Annotations)
			metrics.ReportCohortSubtreeAdmittedWorkload(cohortRef, "", newVals.OrderedList(), nil)
			if _, err := reconciler.Reconcile(ctx, req); err != nil {
				t.Fatalf("Reconcile error: %v", err)
			}

			wantSeries := 0
			if tc.wantOldCounterKept {
				wantSeries = 1
			}
			got := testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedWorkloadsTotal, map[string]string{
				"cohort":             cohort.Name,
				"custom_team_cohort": "alpha",
			})
			if len(got) != wantSeries {
				t.Errorf("Unexpected subtree admitted workloads counter with custom_team_cohort=alpha: want %d series, got %v", wantSeries, got)
			}
			if len(got) == 1 && got[0].Value != 1 {
				t.Errorf("Expected the kept subtree admitted workloads counter with custom_team_cohort=alpha to keep value 1, got %v", got)
			}
			gotNew := testingmetrics.CollectFilteredGaugeVec(metrics.CohortSubtreeAdmittedWorkloadsTotal, map[string]string{
				"cohort":             cohort.Name,
				"custom_team_cohort": "beta",
			})
			if len(gotNew) != 1 || gotNew[0].Value != 1 {
				t.Errorf("Expected the subtree admitted workloads counter with custom_team_cohort=beta to be kept with value 1, got %v", gotNew)
			}
		})
	}
}
