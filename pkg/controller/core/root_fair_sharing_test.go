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
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestRootCohortClusterQueueMetricCleanup(t *testing.T) {
	cases := map[string]struct {
		globalDefault   bool
		updatedRoot     *kueue.Cohort
		wantFairSharing *kueue.FairSharingStatus
		wantMetricCount int
	}{
		"explicit opt out clears the global-on tree": {
			globalDefault:   true,
			updatedRoot:     utiltestingapi.MakeCohort("metric-root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(),
			wantFairSharing: nil, wantMetricCount: 0,
		},
		"removing opt in restores the global-off tree": {
			globalDefault:   false,
			updatedRoot:     utiltestingapi.MakeCohort("metric-root").Obj(),
			wantFairSharing: nil, wantMetricCount: 0,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.RootCohortFairSharing, true)
			ctx, _ := utiltesting.ContextWithLog(t)
			root := utiltestingapi.MakeCohort("metric-root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj()
			cq := utiltestingapi.MakeClusterQueue("metric-cq").Cohort("metric-root").Obj()
			metrics.ClearClusterQueueResourceMetrics(cq.Name)
			t.Cleanup(func() { metrics.ClearClusterQueueResourceMetrics(cq.Name) })
			cl := utiltesting.NewClientBuilder().WithObjects(cq).WithStatusSubresource(cq).Build()
			cache := schdcache.New(cl, schdcache.WithFairSharing(tc.globalDefault))
			if err := cache.AddOrUpdateCohort(root); err != nil {
				t.Fatal(err)
			}
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			queues := qcache.NewManagerForUnitTests(cl, cache)
			if err := queues.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			reconciler := NewClusterQueueReconciler(cl, queues, cache, WithFairSharing(tc.globalDefault), WithReportResourceMetrics(true))
			if _, err := reconciler.updateCqStatusIfChanged(ctx, cq, metav1.ConditionTrue, "Ready", "Can admit new workloads"); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(&kueue.FairSharingStatus{}, cq.Status.FairSharing); diff != "" {
				t.Fatalf("initial fair sharing status (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(1, len(testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueWeightedShare, map[string]string{"cluster_queue": cq.Name}))); diff != "" {
				t.Fatalf("initial metric count (-want,+got):\n%s", diff)
			}
			if err := cache.AddOrUpdateCohort(tc.updatedRoot); err != nil {
				t.Fatal(err)
			}
			if _, err := reconciler.updateCqStatusIfChanged(ctx, cq, metav1.ConditionTrue, "Ready", "Can admit new workloads"); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.wantFairSharing, cq.Status.FairSharing); diff != "" {
				t.Errorf("updated fair sharing status (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantMetricCount, len(testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueWeightedShare, map[string]string{"cluster_queue": cq.Name}))); diff != "" {
				t.Errorf("updated metric count (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestRootCohortEventsEnqueueEmptyDescendants(t *testing.T) {
	root := utiltestingapi.MakeCohort("root").FairSharingEnabled(true)
	cases := map[string]struct {
		featureGate bool
		old         *kueue.Cohort
		updated     *kueue.Cohort
		wantQueued  []kueue.CohortReference
	}{
		"creating an explicit root queues its existing empty descendants": {
			featureGate: true,
			updated:     root.Clone().Obj(),
			wantQueued:  []kueue.CohortReference{"root", "child", "grandchild"},
		},
		"changing root mode queues empty descendants": {
			featureGate: true,
			old:         root.Clone().Obj(),
			updated:     root.Clone().FairSharingEnabled(false).Obj(),
			wantQueued:  []kueue.CohortReference{"root", "child", "grandchild"},
		},
		"removing an override queues empty descendants": {
			featureGate: true,
			old:         root.Clone().Obj(),
			updated:     utiltestingapi.MakeCohort("root").Obj(),
			wantQueued:  []kueue.CohortReference{"root", "child", "grandchild"},
		},
		"moving a subtree queues empty descendants": {
			featureGate: true,
			old:         root.Clone().Obj(),
			updated:     utiltestingapi.MakeCohort("root").Parent("other").Obj(),
			wantQueued:  []kueue.CohortReference{"root", "child", "grandchild"},
		},
		"deleting a root queues descendants under its implicit replacement": {
			featureGate: true,
			old:         root.Clone().Obj(),
			wantQueued:  []kueue.CohortReference{"root", "child", "grandchild"},
		},
		"a status update does not start another notification cycle": {
			featureGate: true,
			old:         root.Clone().Obj(),
			updated:     root.Clone().Condition(kueue.EffectiveQuotaActive, metav1.ConditionTrue, kueue.EffectiveQuotaActiveReasonIssued, "").Obj(),
			wantQueued:  nil,
		},
		"gate off keeps create notifications local": {
			updated:    root.Clone().Obj(),
			wantQueued: []kueue.CohortReference{"root"},
		},
		"gate off keeps update notifications local": {
			old:        root.Clone().Obj(),
			updated:    root.Clone().FairSharingEnabled(false).Obj(),
			wantQueued: []kueue.CohortReference{"root"},
		},
		"gate off keeps delete notifications local": {
			old:        root.Clone().Obj(),
			wantQueued: []kueue.CohortReference{"root"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.RootCohortFairSharing, tc.featureGate)
			ctx, _ := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewFakeClient()
			cache := schdcache.New(cl)
			for _, cohort := range []*kueue.Cohort{
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
				utiltestingapi.MakeCohort("grandchild").Parent("child").Obj(),
				utiltestingapi.MakeCohort("other").Obj(),
				utiltestingapi.MakeCohort("unrelated").Parent("other").Obj(),
			} {
				if err := cache.AddOrUpdateCohort(cohort); err != nil {
					t.Fatal(err)
				}
			}
			if tc.old != nil {
				if err := cache.AddOrUpdateCohort(tc.old); err != nil {
					t.Fatal(err)
				}
			}
			queues := qcache.NewManagerForUnitTests(cl, cache)
			reconciler := NewCohortReconciler(cl, cache, queues)
			eventHandler := &cohortEventHandler{cache: cache}
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			t.Cleanup(queue.ShutDown)
			switch {
			case tc.old == nil:
				e := event.TypedCreateEvent[*kueue.Cohort]{Object: tc.updated}
				if reconciler.Create(e) {
					eventHandler.Create(ctx, e, queue)
				}
			case tc.updated == nil:
				e := event.TypedDeleteEvent[*kueue.Cohort]{Object: tc.old}
				if reconciler.Delete(e) {
					eventHandler.Delete(ctx, e, queue)
				}
			default:
				e := event.TypedUpdateEvent[*kueue.Cohort]{ObjectOld: tc.old, ObjectNew: tc.updated}
				if reconciler.Update(e) {
					eventHandler.Update(ctx, e, queue)
				}
			}
			var got []kueue.CohortReference
			for queue.Len() > 0 {
				request, _ := queue.Get()
				got = append(got, kueue.CohortReference(request.Name))
				queue.Done(request)
			}
			if diff := cmp.Diff(tc.wantQueued, got, cmpopts.SortSlices(func(a, b kueue.CohortReference) bool { return a < b })); diff != "" {
				t.Errorf("queued Cohorts (-want,+got):\n%s", diff)
			}
		})
	}
}
