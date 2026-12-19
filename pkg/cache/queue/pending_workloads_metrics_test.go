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

package queue

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/component-base/featuregate"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
)

type pendingWorkloadsStatusChecker struct {
	active bool
}

func (c *pendingWorkloadsStatusChecker) ClusterQueueActive(kueue.ClusterQueueReference) bool {
	return c.active
}

func TestPendingWorkloadsMetricsWithCustomLabels(t *testing.T) {
	cases := map[string]struct {
		active        bool
		requeue       bool
		wantWorkloads map[string]float64
	}{
		"active queue reports active and inadmissible workloads separately": {
			active: true,
			wantWorkloads: map[string]float64{
				"active/kind1": 1, "active/kind2": 1, "inadmissible/kind2": 1,
			},
		},
		"stopped queue merges active and inadmissible workloads with the same labels": {
			wantWorkloads: map[string]float64{
				"inadmissible/kind1": 1, "inadmissible/kind2": 2,
			},
		},
		"resumed queue reports requeued workloads as active": {
			active:  true,
			requeue: true,
			wantWorkloads: map[string]float64{
				"active/kind1": 1, "active/kind2": 2,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team_cq").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
				utiltestingapi.MakeCustomLabel("wl_kind").SourceLabelKey("workload-kind").SourceKind(config.SourceKindWorkload).TrackedValues("kind1", "kind2").Obj(),
			})
			cq := utiltestingapi.MakeClusterQueue("cq").Label("team", "ml-team").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			wl3 := utiltestingapi.MakeWorkload("wl3", "ns").Label("workload-kind", "kind2").Queue("lq").Request(corev1.ResourceCPU, "1").Obj()
			cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace("ns"), wl3)
			checker := &pendingWorkloadsStatusChecker{active: true}
			m, requeuer := NewManagerForUnitTestsWithRequeuer(cl, checker,
				WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			customLabels.CQStore("cq", cq.Labels, cq.Annotations)
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Adding ClusterQueue: %v", err)
			}
			if err := m.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Adding LocalQueue: %v", err)
			}
			// Finish initialization retries before constructing the inadmissible state.
			requeuer.ProcessRequeues(ctx)
			if err := m.AddOrUpdateWorkload(ctx, log, wl3); err != nil {
				t.Fatalf("Adding workload: %v", err)
			}
			if popped := m.Heads(ctx); len(popped) != 1 {
				t.Fatalf("Expected one workload head, got %d", len(popped))
			}
			if !m.RequeueWorkload(ctx, workload.NewInfo(log, wl3), RequeueReasonGeneric, "") {
				t.Fatal("Expected workload to be requeued")
			}
			for name, kind := range map[string]string{"wl1": "kind1", "wl2": "kind2"} {
				wl := utiltestingapi.MakeWorkload(name, "ns").Label("workload-kind", kind).Queue("lq").Request(corev1.ResourceCPU, "1").Obj()
				if err := cl.Create(ctx, wl); err != nil {
					t.Fatalf("Creating workload: %v", err)
				}
				if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Fatalf("Adding workload: %v", err)
				}
			}
			if tc.requeue {
				// Report the stopped queue first so the retry must refresh metrics after it resumes.
				checker.active = false
				reportPendingWorkloads(m, "cq")
			}
			checker.active = tc.active
			if tc.requeue {
				requeuer.notifyClusterQueue("cq")
				if moved := requeuer.ProcessRequeues(ctx); moved != 1 {
					t.Fatalf("Expected one inadmissible workload to move, got %d", moved)
				}
			} else {
				reportPendingWorkloads(m, "cq")
			}
			for labelValues, want := range tc.wantWorkloads {
				status, kind, _ := strings.Cut(labelValues, "/")
				got := testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{
					"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone,
					"custom_team_cq": "ml-team", "status": status, "custom_wl_kind": kind,
				})
				if len(got) != 1 {
					t.Fatalf("Expected one pending workload metric for %s, got %v", labelValues, got)
				}
				if got[0].Value != want {
					t.Errorf("Pending workload metric for %s = %g, want %g", labelValues, got[0].Value, want)
				}
			}
		})
	}
}

// A CQ state change must refresh metrics even when the requeuer moves no
// workloads and no subsequent Workload update triggers another report.
func TestPendingWorkloadsMetricsOnClusterQueueStopResume(t *testing.T) {
	cases := map[string]struct {
		customLabelsEnabled bool
	}{
		"without custom labels": {
			customLabelsEnabled: false,
		},
		"with workload custom labels": {
			customLabelsEnabled: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.CustomMetricLabels, tc.customLabelsEnabled)
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			var customLabels *metrics.CustomLabels
			if tc.customLabelsEnabled {
				customLabels = metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
					utiltestingapi.MakeCustomLabel("wl_kind").SourceLabelKey("workload-kind").SourceKind(config.SourceKindWorkload).TrackedValues("kind1").Obj(),
				})
			}
			cq := utiltestingapi.MakeClusterQueue("cq").Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "Ready", "Ready").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").Label("workload-kind", "kind1").Request(corev1.ResourceCPU, "1").Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns")).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			checker := &pendingWorkloadsStatusChecker{active: true}
			m, requeuer := NewManagerForUnitTestsWithRequeuer(cl, checker,
				WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := m.AddLocalQueue(ctx, lq); err != nil {
				t.Fatal(err)
			}
			requeuer.ProcessRequeues(ctx)
			if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				t.Fatal(err)
			}

			checkMetrics := func(phase string, active, inadmissible float64) {
				t.Helper()
				filter := map[string]string{"cluster_queue": cq.Name, "replica_role": roletracker.RoleStandalone}
				if tc.customLabelsEnabled {
					filter["custom_wl_kind"] = "kind1"
				}
				got := make(map[string]float64)
				for _, point := range testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, filter) {
					got[point.Labels["status"]] = point.Value
				}
				want := map[string]float64{metrics.PendingStatusActive: active, metrics.PendingStatusInadmissible: inadmissible}
				for status, count := range want {
					// Cleanup of zero-count custom-label series is covered by #16670.
					// Here we verify that CQ updates publish the new positive count.
					if tc.customLabelsEnabled && count == 0 {
						continue
					}
					value, exists := got[status]
					if !exists || value != count {
						t.Errorf("%s pending metrics for %s: got (%g, %t), want %g", phase, status, value, exists, count)
					}
				}
			}
			checkMetrics("initial", 1, 0)
			for _, active := range []bool{false, true} {
				// The CQ controller updates the scheduler cache before the queue manager;
				// the API object's Active condition still reflects the previous state.
				checker.active = active
				policy := kueue.Hold
				condition := metav1.ConditionFalse
				var wantActive, wantInadmissible float64 = 0, 1
				if active {
					policy, condition = kueue.None, metav1.ConditionTrue
					wantActive, wantInadmissible = 1, 0
				}
				cq.Spec.StopPolicy = &policy
				if err := m.UpdateClusterQueue(cq, true); err != nil {
					t.Fatal(err)
				}
				if moved := requeuer.ProcessRequeues(ctx); moved != 0 {
					t.Fatalf("Moved %d workloads, want 0", moved)
				}
				checkMetrics(string(policy)+" spec update", wantActive, wantInadmissible)
				cq.Status.Conditions[0].Status = condition
				if err := m.UpdateClusterQueue(cq, false); err != nil {
					t.Fatal(err)
				}
				checkMetrics(string(policy)+" status update", wantActive, wantInadmissible)
			}
		})
	}
}

// pendingSeries returns the values of the pending workload series of gauge that match filter, keyed by status and team label.
func pendingSeries(gauge prometheus.Collector, filter map[string]string) map[string]float64 {
	got := make(map[string]float64)
	for _, point := range testingmetrics.CollectFilteredGaugeVec(gauge, filter) {
		got[point.Labels["status"]+"/"+point.Labels["custom_team"]] = point.Value
	}
	return got
}

// Without custom labels, the pending workload metrics count each Parent once while ConcurrentAdmission is enabled, also in a LocalQueue without its ClusterQueue.
// TestPendingWorkloadsMetricsParentSeries covers the same with Workload custom labels.
func TestPendingWorkloadsMetricsCountEachParentOnce(t *testing.T) {
	variant := utiltestingapi.MakeWorkload("", "ns").
		Queue("lq").
		Label("team", "a").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1")
	cases := map[string]struct {
		featureGates map[featuregate.Feature]bool
		want         float64
	}{
		"gate enabled":  {featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true}, want: 1},
		"gate disabled": {want: 3},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().
				WithObjects(utiltesting.MakeNamespace("ns"), lq).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				Build()
			m := NewManagerForUnitTests(cl, nil, WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := m.AddLocalQueue(ctx, lq); err != nil {
				t.Fatal(err)
			}
			// Recording the labels of the Parent does nothing without Workload custom labels.
			m.UpdateConcurrentAdmissionParentLabels(utiltestingapi.MakeWorkload("parent", "ns").
				UID("parent-uid").
				ParentVariant().
				Queue("lq").
				Label("team", "a").
				Request(corev1.ResourceCPU, "1").
				Obj())
			for _, wl := range []*kueue.Workload{
				variant.Clone().Name("parent-reservation").Obj(),
				variant.Clone().Name("parent-on-demand").Obj(),
				variant.Clone().Name("parent-spot").Obj(),
			} {
				if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Fatal(err)
				}
			}
			if diff := cmp.Diff(
				map[string]float64{metrics.PendingStatusActive + "/": tc.want},
				pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name, "status": metrics.PendingStatusActive}),
			); diff != "" {
				t.Errorf("ClusterQueue active series (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(
				map[string]float64{metrics.PendingStatusActive + "/": tc.want},
				pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": lq.Name, "namespace": lq.Namespace, "status": metrics.PendingStatusActive}),
			); diff != "" {
				t.Errorf("LocalQueue active series (-want,+got):\n%s", diff)
			}

			// Without the ClusterQueue, the LocalQueue metric counts the LocalQueue items.
			m.DeleteClusterQueue(log, cq)
			if diff := cmp.Diff(
				map[string]float64{metrics.PendingStatusInadmissible + "/": tc.want},
				pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": lq.Name, "namespace": lq.Namespace, "status": metrics.PendingStatusInadmissible}),
			); diff != "" {
				t.Errorf("LocalQueue inadmissible series after DeleteClusterQueue (-want,+got):\n%s", diff)
			}
		})
	}
}

// The pending workload series of a ClusterQueue and of its LocalQueue count each Parent once.
// A Parent counts under the label values of the Parent Workload, and under those of a Workload without the custom labels while the Parent is unknown.
// Each case runs its steps in order, and checks the series of the ClusterQueue "cq" and of its LocalQueue "lq", which holds the Variants, after every step.
// The Parent can also be in "lq-b" of "cq", or in "lq-x" of "cq-x", which hold no Variant unless a step checks their series too.
func TestPendingWorkloadsMetricsParentSeries(t *testing.T) {
	now := time.Now()
	variant := utiltestingapi.MakeWorkload("", "ns").
		Queue("lq").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1")
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		UID("parent-uid").
		ParentVariant().
		Request(corev1.ResourceCPU, "1")
	type step struct {
		name string
		// apply records the label values of the Parents in it, and adds or updates the Variants in it, in order.
		apply []*kueue.Workload
		// applyConcurrently applies each of its lists like apply, all lists at the same time.
		applyConcurrently [][]*kueue.Workload
		// deleteVariants are the names of the Variants to delete.
		deleteVariants []string
		// deleteParent deletes the Parent "parent".
		deleteParent bool
		// popHead checks out the head of the ClusterQueue, which must be the Variant with this name.
		popHead string
		// requeueInadmissible checks out this many workloads and requeues them as inadmissible.
		requeueInadmissible int
		// deleteClusterQueue deletes the ClusterQueue, so the LocalQueue reports from its own items.
		deleteClusterQueue bool
		// deleteLocalQueue deletes the LocalQueue, while its Variants stay assigned to it.
		deleteLocalQueue bool
		// listedWithLocalQueue are stored in the API, and listed when the LocalQueue is deleted and added again, as on startup.
		listedWithLocalQueue []*kueue.Workload
		// want are the series of the LocalQueue, and of the ClusterQueue unless wantCQ is set.
		want map[string]float64
		// wantCQ are the series of the ClusterQueue when they differ from those of the LocalQueue, as after the ClusterQueue is deleted.
		wantCQ map[string]float64
		// wantLQB are the series of "lq-b", and wantX those of "cq-x" and of its only LocalQueue "lq-x".
		// They are checked when set, because only the cases with Variants in those queues set them.
		wantLQB, wantX map[string]float64
	}
	cases := map[string][]step{
		"Variants seen before their Parent in a LocalQueue of another ClusterQueue": {
			{
				name: "Parent unknown",
				apply: []*kueue.Workload{
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj(),
				},
				want: map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1},
			},
			{name: "Parent seen", apply: []*kueue.Workload{parent.Clone().Queue("lq-x").Label("team", "c").Obj()}, want: map[string]float64{"active/c": 1}},
			{name: "one Variant deleted", deleteVariants: []string{"parent-0"}, want: map[string]float64{"active/c": 1}},
			{name: "Parent label changed", apply: []*kueue.Workload{parent.Clone().Queue("lq-x").Label("team", "b").Obj()}, want: map[string]float64{"active/b": 1}},
			{name: "Parent deleted", deleteParent: true, want: map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1}},
			{name: "last Variant deleted", deleteVariants: []string{"parent-1"}, want: map[string]float64{}},
		},
		// After a restart, the Parent can be in another LocalQueue than its Variants, because it moved while they stayed.
		"Variants seen after their Parent in another LocalQueue of the ClusterQueue": {
			{
				name:  "Parent and Variant seen",
				apply: []*kueue.Workload{parent.Clone().Queue("lq-b").Label("team", "c").Obj(), variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()},
				want:  map[string]float64{"active/c": 1},
			},
			{name: "Parent label changed", apply: []*kueue.Workload{parent.Clone().Queue("lq-b").Label("team", "b").Obj()}, want: map[string]float64{"active/b": 1}},
			{name: "Parent deleted", deleteParent: true, want: map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1}},
		},
		"Variants listed with their LocalQueue before their Parent": {
			{
				name:                 "LocalQueue added again",
				listedWithLocalQueue: []*kueue.Workload{variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()},
				want:                 map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1},
			},
			{name: "Parent seen", apply: []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "c").Obj()}, want: map[string]float64{"active/c": 1}},
			{name: "Parent label changed", apply: []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "b").Obj()}, want: map[string]float64{"active/b": 1}},
			{name: "Parent deleted", deleteParent: true, want: map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1}},
		},
		"inadmissible Variants seen before their Parent": {
			{
				name: "Parent unknown",
				apply: []*kueue.Workload{
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj(),
				},
				requeueInadmissible: 2,
				want:                map[string]float64{"inadmissible/" + config.UntrackedCustomLabelValue: 1},
			},
			{name: "Parent seen", apply: []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "c").Obj()}, want: map[string]float64{"inadmissible/c": 1}},
		},
		"Parent label changes while one Variant is admitted": {
			{
				name: "Parent label differs from all Variant labels",
				apply: []*kueue.Workload{
					parent.Clone().Queue("lq").Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj(),
				},
				want: map[string]float64{"active/c": 1},
			},
			{name: "oldest Variant inflight", popHead: "parent-0", want: map[string]float64{"active/c": 1}},
			{name: "oldest Variant admitted", deleteVariants: []string{"parent-0"}, want: map[string]float64{"active/c": 1}},
			{
				name:           "one Variant replaced",
				apply:          []*kueue.Workload{variant.Clone().Name("parent-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj()},
				deleteVariants: []string{"parent-1"},
				want:           map[string]float64{"active/c": 1},
			},
			{name: "Parent label changed", apply: []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "b").Obj()}, want: map[string]float64{"active/b": 1}},
			// The Variants stay in the LocalQueue they were created in.
			{name: "Parent label changed in another LocalQueue", apply: []*kueue.Workload{parent.Clone().Queue("other-lq").Label("team", "a").Obj()}, want: map[string]float64{"active/a": 1}},
			{
				name: "concurrent label updates of the Parent and its Variants",
				applyConcurrently: [][]*kueue.Workload{
					{
						variant.Clone().Name("parent-2").Label("team", "c").Creation(now.Add(2 * time.Second)).Obj(),
						variant.Clone().Name("parent-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
						variant.Clone().Name("parent-2").Label("team", "b").Creation(now.Add(2 * time.Second)).Obj(),
						variant.Clone().Name("parent-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
					},
					{
						variant.Clone().Name("parent-3").Label("team", "c").Creation(now.Add(3 * time.Second)).Obj(),
						variant.Clone().Name("parent-3").Label("team", "a").Creation(now.Add(3 * time.Second)).Obj(),
						variant.Clone().Name("parent-3").Label("team", "b").Creation(now.Add(3 * time.Second)).Obj(),
						variant.Clone().Name("parent-3").Label("team", "b").Creation(now.Add(3 * time.Second)).Obj(),
					},
					{
						variant.Clone().Name("parent-4").Label("team", "c").Creation(now.Add(4 * time.Second)).Obj(),
						variant.Clone().Name("parent-4").Label("team", "a").Creation(now.Add(4 * time.Second)).Obj(),
						variant.Clone().Name("parent-4").Label("team", "b").Creation(now.Add(4 * time.Second)).Obj(),
						variant.Clone().Name("parent-4").Label("team", "b").Creation(now.Add(4 * time.Second)).Obj(),
					},
					{parent.Clone().Queue("lq").Label("team", "a").Obj(), parent.Clone().Queue("lq").Label("team", "b").Obj(), parent.Clone().Queue("lq").Label("team", "c").Obj()},
				},
				want: map[string]float64{"active/c": 1},
			},
			{name: "Parent deleted", deleteParent: true, want: map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1}},
			{name: "all Variants deleted", deleteVariants: []string{"parent-2", "parent-3", "parent-4"}, want: map[string]float64{}},
		},
		"Parent with only an inflight Variant": {
			{
				name:  "one Variant pending",
				apply: []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "c").Obj(), variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()},
				want:  map[string]float64{"active/c": 1},
			},
			// The LocalQueue no longer holds the Variant, while it still counts as pending.
			{name: "the Variant inflight", popHead: "parent-0", want: map[string]float64{"active/c": 1}},
			{name: "Parent label changed", apply: []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "b").Obj()}, want: map[string]float64{"active/b": 1}},
			{name: "Parent deleted", deleteParent: true, want: map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1}},
		},
		"Variant left another LocalQueue of the ClusterQueue": {
			{
				name: "Variants pending",
				apply: []*kueue.Workload{
					parent.Clone().Queue("lq").Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Queue("lq-b").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				},
				want:    map[string]float64{"active/c": 1},
				wantLQB: map[string]float64{"active/c": 1},
			},
			// The Variant stays assigned to "lq-b", which then has no Parent counts, while the ClusterQueue still counts the other Variant.
			{name: "Variant in lq-b left", deleteVariants: []string{"parent-0"}, want: map[string]float64{"active/c": 1}, wantLQB: map[string]float64{}},
			{name: "Parent label changed", apply: []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "b").Obj()}, want: map[string]float64{"active/b": 1}, wantLQB: map[string]float64{}},
		},
		// A Parent that moves between LocalQueues leaves its earlier Variants behind, so its Variants can be in several LocalQueues and ClusterQueues.
		// A Parent label change then recounts every LocalQueue that holds a Variant, two of them in "cq".
		"Variants in two LocalQueues of the ClusterQueue and in another ClusterQueue": {
			{
				name: "Variants pending",
				apply: []*kueue.Workload{
					parent.Clone().Queue("lq").Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Queue("lq-b").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
					variant.Clone().Name("parent-2").Queue("lq-x").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
				},
				want:    map[string]float64{"active/c": 1},
				wantLQB: map[string]float64{"active/c": 1},
				wantX:   map[string]float64{"active/c": 1},
			},
			{
				name:    "Parent label changed",
				apply:   []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "b").Obj()},
				want:    map[string]float64{"active/b": 1},
				wantLQB: map[string]float64{"active/b": 1},
				wantX:   map[string]float64{"active/b": 1},
			},
			{
				name:         "Parent deleted",
				deleteParent: true,
				want:         map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1},
				wantLQB:      map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1},
				wantX:        map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1},
			},
		},
		"Variant moved to another Parent while checked out": {
			{
				name:  "Variant pending",
				apply: []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "c").Obj(), variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()},
				want:  map[string]float64{"active/c": 1},
			},
			{name: "Variant checked out", popHead: "parent-0", want: map[string]float64{"active/c": 1}},
			{
				// The ClusterQueue keeps the checked out copy, which still has the Parent "parent", so the Variant stays indexed under it.
				name: "owner of the Variant changed",
				apply: []*kueue.Workload{utiltestingapi.MakeWorkload("parent-0", "ns").Queue("lq").Label("team", "a").Creation(now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "other-parent", "other-parent-uid").
					Request(corev1.ResourceCPU, "1").Obj()},
				want: map[string]float64{"active/c": 1},
			},
			{name: "Parent deleted", deleteParent: true, want: map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1}},
		},
		"LocalQueue of the Variants deleted": {
			{
				name:  "Variants pending",
				apply: []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "c").Obj(), variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()},
				want:  map[string]float64{"active/c": 1},
			},
			{name: "LocalQueue deleted", deleteLocalQueue: true, want: map[string]float64{}},
			{name: "Parent label changed", apply: []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "b").Obj()}, want: map[string]float64{}},
		},
		"LocalQueue without its ClusterQueue": {
			{
				name: "Variants pending",
				apply: []*kueue.Workload{
					parent.Clone().Queue("lq").Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj(),
				},
				want: map[string]float64{"active/c": 1},
			},
			{name: "ClusterQueue deleted", deleteClusterQueue: true, want: map[string]float64{"inadmissible/c": 1}, wantCQ: map[string]float64{}},
			{
				name:   "Parent label changed",
				apply:  []*kueue.Workload{parent.Clone().Queue("lq").Label("team", "b").Obj()},
				want:   map[string]float64{"inadmissible/b": 1},
				wantCQ: map[string]float64{},
			},
			{name: "Parent deleted", deleteParent: true, want: map[string]float64{"inadmissible/" + config.UntrackedCustomLabelValue: 1}, wantCQ: map[string]float64{}},
		},
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			cqX := utiltestingapi.MakeClusterQueue("cq-x").Obj()
			lqB := utiltestingapi.MakeLocalQueue("lq-b", "ns").ClusterQueue(cq.Name).Obj()
			lqX := utiltestingapi.MakeLocalQueue("lq-x", "ns").ClusterQueue(cqX.Name).Obj()
			// The custom labels replace the global metric vectors, so the next test gets the default ones back.
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().
				WithObjects(utiltesting.MakeNamespace("ns"), lq, lqB, lqX).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				Build()
			customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
			})
			m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			for _, q := range []*kueue.ClusterQueue{cq, cqX} {
				if err := m.AddClusterQueue(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			for _, q := range []*kueue.LocalQueue{lq, lqB, lqX} {
				if err := m.AddLocalQueue(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			apply := func(wl *kueue.Workload) {
				if concurrentadmission.IsParent(wl) {
					m.UpdateConcurrentAdmissionParentLabels(wl)
					return
				}
				if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Error(err)
				}
			}
			for _, s := range steps {
				for _, wl := range s.apply {
					apply(wl)
				}
				var wg sync.WaitGroup
				var applied atomic.Int32
				// stop ends the updates between two of them when the step fails at the timeout.
				stop := make(chan struct{})
				total := 0
				for _, wls := range s.applyConcurrently {
					total += len(wls)
					wg.Go(func() {
						for _, wl := range wls {
							select {
							case <-stop:
								return
							default:
							}
							apply(wl)
							applied.Add(1)
						}
					})
				}
				allDone := make(chan struct{})
				go func() {
					wg.Wait()
					close(allDone)
				}()
				// A lock that is never released would otherwise hang the package until its timeout without naming the step.
				// The ticker logs progress while the updates run longer than usual, so a stall shows where before the timeout.
				progress := time.NewTicker(5 * time.Second)
				timeout := time.After(wait.ForeverTestTimeout)
			waitLoop:
				for {
					select {
					case <-allDone:
						break waitLoop
					case <-progress.C:
						t.Logf("%s: waiting for the concurrent updates, with %d of %d applied", s.name, applied.Load(), total)
					case <-timeout:
						progress.Stop()
						close(stop)
						t.Fatalf("%s: concurrent updates still running after %v, with %d of %d applied", s.name, wait.ForeverTestTimeout, applied.Load(), total)
					}
				}
				progress.Stop()
				for _, name := range s.deleteVariants {
					m.DeleteWorkload(log, workload.NewReference("ns", name))
				}
				if s.deleteParent {
					m.DeleteAndForgetWorkload(log, workload.NewReference("ns", "parent"))
				}
				if s.popHead != "" {
					// Heads waits for a pending workload, so the deadline turns a ClusterQueue without one into a failure of this step instead of a hang.
					headsCtx, cancel := context.WithTimeout(ctx, wait.ForeverTestTimeout)
					go m.CleanUpOnContext(headsCtx)
					heads := m.Heads(headsCtx)
					cancel()
					var gotHeads []string
					for _, h := range heads {
						gotHeads = append(gotHeads, h.Obj.Name)
					}
					if diff := cmp.Diff([]string{s.popHead}, gotHeads); diff != "" {
						t.Fatalf("%s: heads (-want,+got):\n%s", s.name, diff)
					}
				}
				if s.requeueInadmissible > 0 {
					// The fake client holds no Workloads, so requeue on the ClusterQueue directly and report as the Manager does.
					cqImpl := m.getClusterQueueLockless(kueue.ClusterQueueReference(cq.Name))
					for range s.requeueInadmissible {
						cqImpl.requeueIfNotPresent(log, cqImpl.Pop(), false, RequeueReasonGeneric, "")
					}
					reportPendingWorkloads(m, cqImpl.name)
				}
				if s.deleteClusterQueue {
					m.DeleteClusterQueue(log, cq)
				}
				if s.deleteLocalQueue {
					m.DeleteLocalQueue(log, lq)
				}
				if len(s.listedWithLocalQueue) > 0 {
					m.DeleteLocalQueue(log, lq)
					for _, wl := range s.listedWithLocalQueue {
						if err := m.client.Create(ctx, wl.DeepCopy()); err != nil {
							t.Fatal(err)
						}
					}
					if err := m.AddLocalQueue(ctx, lq); err != nil {
						t.Fatal(err)
					}
				}
				wantCQ := s.want
				if s.wantCQ != nil {
					wantCQ = s.wantCQ
				}
				if diff := cmp.Diff(wantCQ, pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name})); diff != "" {
					t.Errorf("%s: ClusterQueue series (-want,+got):\n%s", s.name, diff)
				}
				if diff := cmp.Diff(s.want, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": lq.Name, "namespace": lq.Namespace})); diff != "" {
					t.Errorf("%s: LocalQueue series (-want,+got):\n%s", s.name, diff)
				}
				if s.wantLQB != nil {
					if diff := cmp.Diff(s.wantLQB, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": "lq-b", "namespace": "ns"})); diff != "" {
						t.Errorf("%s: lq-b series (-want,+got):\n%s", s.name, diff)
					}
				}
				if s.wantX != nil {
					if diff := cmp.Diff(s.wantX, pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": cqX.Name})); diff != "" {
						t.Errorf("%s: cq-x series (-want,+got):\n%s", s.name, diff)
					}
					if diff := cmp.Diff(s.wantX, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": "lq-x", "namespace": "ns"})); diff != "" {
						t.Errorf("%s: lq-x series (-want,+got):\n%s", s.name, diff)
					}
				}
			}
		})
	}
}

// The Parent label updates and deletions that change nothing, and those of a Parent without pending Variants, report no pending workloads.
// Each case starts with a pending Variant with label "a" of the Parent "parent" and a regular pending Workload in "lq", and a regular pending Workload in "orphan-lq", whose ClusterQueue does not exist.
// The regular Workloads make any report show up in the series.
func TestUpdateConcurrentAdmissionParentLabelsSkipsUnchangedState(t *testing.T) {
	parentKey := workload.NewReference("ns", "parent")
	variant := utiltestingapi.MakeWorkload("", "ns").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1")
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		UID("parent-uid").
		ParentVariant().
		Request(corev1.ResourceCPU, "1")
	otherParent := utiltestingapi.MakeWorkload("other-parent", "ns").
		UID("other-parent-uid").
		ParentVariant().
		Queue("lq").
		Label("team", "b").
		Obj()
	cases := map[string]struct {
		featureGates    map[featuregate.Feature]bool
		labelSourceKind config.SourceKind
		// recordedParent is the Parent whose label values are recorded before the Variant is added.
		recordedParent *kueue.Workload
		// leftVariants are added and then deleted without being forgotten, as after their admission, so they stay assigned to their LocalQueue.
		leftVariants []*kueue.Workload
		// update is passed to UpdateConcurrentAdmissionParentLabels.
		update *kueue.Workload
		// deleteParent deletes the Parent "parent" instead of an update.
		deleteParent bool
		// wantParents are the Parents with recorded label values at the end.
		wantParents []workload.Reference
	}{
		"ConcurrentAdmission disabled": {
			labelSourceKind: config.SourceKindWorkload,
			update:          parent.Clone().Queue("lq").Label("team", "b").Obj(),
		},
		"not a Parent": {
			featureGates:    map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			labelSourceKind: config.SourceKindWorkload,
			update:          variant.Clone().Name("parent-0").Queue("lq").Label("team", "b").Obj(),
		},
		"no Workload custom labels": {
			featureGates:    map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			labelSourceKind: config.SourceKindLocalQueue,
			update:          parent.Clone().Queue("lq").Label("team", "b").Obj(),
		},
		"unchanged labels": {
			featureGates:    map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			labelSourceKind: config.SourceKindWorkload,
			recordedParent:  parent.Clone().Queue("lq").Label("team", "c").Obj(),
			update:          parent.Clone().Queue("lq").Label("team", "c").Obj(),
			wantParents:     []workload.Reference{parentKey},
		},
		"Parent without pending Variants": {
			featureGates:    map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			labelSourceKind: config.SourceKindWorkload,
			update:          otherParent,
			wantParents:     []workload.Reference{workload.Key(otherParent)},
		},
		"unknown Parent deleted": {
			featureGates:    map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			labelSourceKind: config.SourceKindWorkload,
			deleteParent:    true,
		},
		"Parent whose Variants left LocalQueues with and without their ClusterQueue": {
			featureGates:    map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
			labelSourceKind: config.SourceKindWorkload,
			leftVariants:    []*kueue.Workload{variant.Clone().Name("parent-0").Queue("lq").Label("team", "a").Obj(), variant.Clone().Name("parent-1").Queue("orphan-lq").Label("team", "a").Obj()},
			update:          parent.Clone().Queue("lq").Label("team", "b").Obj(),
			wantParents:     []workload.Reference{parentKey},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			orphanLQ := utiltestingapi.MakeLocalQueue("orphan-lq", "ns").ClusterQueue("missing-cq").Obj()
			// The custom labels replace the global metric vectors, so the next test gets the default ones back.
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().
				WithObjects(utiltesting.MakeNamespace("ns"), lq, orphanLQ).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				Build()
			customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(tc.labelSourceKind).TrackedValues("a", "b", "c").Obj(),
			})
			m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			for _, q := range []*kueue.LocalQueue{lq, orphanLQ} {
				if err := m.AddLocalQueue(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			regular := utiltestingapi.MakeWorkload("", "ns").Label("team", "a").Request(corev1.ResourceCPU, "1")
			if err := m.AddOrUpdateWorkload(ctx, log, regular.Clone().Name("orphan").Queue("orphan-lq").Obj()); !errors.Is(err, ErrClusterQueueDoesNotExist) {
				t.Fatalf("Adding a Workload to a LocalQueue without its ClusterQueue: got %v, want %v", err, ErrClusterQueueDoesNotExist)
			}
			if tc.recordedParent != nil {
				m.UpdateConcurrentAdmissionParentLabels(tc.recordedParent)
			}
			for _, wl := range []*kueue.Workload{variant.Clone().Name("parent-0").Queue("lq").Label("team", "a").Obj(), regular.Clone().Name("regular").Queue("lq").Obj()} {
				if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Fatal(err)
				}
			}
			for _, wl := range tc.leftVariants {
				if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil && !errors.Is(err, ErrClusterQueueDoesNotExist) {
					t.Fatal(err)
				}
				m.DeleteWorkload(log, workload.Key(wl))
			}
			// Clear the series, so that any report while acting shows up again.
			metrics.PendingWorkloads.DeletePartialMatch(prometheus.Labels{"cluster_queue": cq.Name})
			for _, q := range []*kueue.LocalQueue{lq, orphanLQ} {
				metrics.ClearLocalQueuePendingWorkloadsSeries(metrics.LocalQueueReference{Name: kueue.LocalQueueName(q.Name), Namespace: q.Namespace})
			}

			if tc.update != nil {
				m.UpdateConcurrentAdmissionParentLabels(tc.update)
			}
			if tc.deleteParent {
				m.DeleteAndForgetWorkload(log, parentKey)
			}

			if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name})); diff != "" {
				t.Errorf("ClusterQueue pending workloads reported (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"namespace": "ns"})); diff != "" {
				t.Errorf("LocalQueue pending workloads reported (-want,+got):\n%s", diff)
			}
			gotParents := slices.Sorted(maps.Keys(m.parentLabels.byParent))
			if diff := cmp.Diff(tc.wantParents, gotParents, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Parents with recorded labels (-want,+got):\n%s", diff)
			}
		})
	}
}

// The manager indexes the Variants under their Parent while they are assigned to a LocalQueue, so a Parent label change finds their LocalQueues.
// Each case starts with the Variant "parent-0" in "lq", the Variant "parent-1" in "lq-b" and a regular Workload in "lq".
func TestManagerIndexesVariantsUnderTheirParent(t *testing.T) {
	parentKey := workload.NewReference("ns", "parent")
	variant := utiltestingapi.MakeWorkload("", "ns").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1")
	movedVariant := utiltestingapi.MakeWorkload("parent-0", "ns").
		Queue("lq").
		Label("team", "a").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "other-parent", "other-parent-uid").
		Request(corev1.ResourceCPU, "1").
		Obj()
	cases := map[string]struct {
		labelSourceKind config.SourceKind
		// update are the Workloads updated after the start.
		update []*kueue.Workload
		// forget are the Workloads deleted and forgotten after the updates, as after their deletion.
		forget []string
		want   map[workload.Reference][]workload.Reference
	}{
		"Variant updated under the same Parent": {
			labelSourceKind: config.SourceKindWorkload,
			update:          []*kueue.Workload{variant.Clone().Name("parent-0").Queue("lq").Label("team", "b").Obj()},
			want:            map[workload.Reference][]workload.Reference{parentKey: {"ns/parent-0", "ns/parent-1"}},
		},
		// The Variant stays under its earlier Parent until it is forgotten.
		"Variant moved to another Parent": {
			labelSourceKind: config.SourceKindWorkload,
			update:          []*kueue.Workload{movedVariant},
			want: map[workload.Reference][]workload.Reference{
				parentKey: {"ns/parent-0", "ns/parent-1"},
				workload.NewReference("ns", "other-parent"): {"ns/parent-0"},
			},
		},
		"Variant moved to another Parent and forgotten": {
			labelSourceKind: config.SourceKindWorkload,
			update:          []*kueue.Workload{movedVariant},
			forget:          []string{"parent-0"},
			want:            map[workload.Reference][]workload.Reference{parentKey: {"ns/parent-1"}},
		},
		"all Variants forgotten": {
			labelSourceKind: config.SourceKindWorkload,
			forget:          []string{"parent-0", "parent-1"},
		},
		"no Workload custom labels": {
			labelSourceKind: config.SourceKindLocalQueue,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			lqB := utiltestingapi.MakeLocalQueue("lq-b", "ns").ClusterQueue(cq.Name).Obj()
			// The custom labels replace the global metric vectors, so the next test gets the default ones back.
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().
				WithObjects(utiltesting.MakeNamespace("ns"), lq, lqB).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				Build()
			customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(tc.labelSourceKind).TrackedValues("a", "b", "c").Obj(),
			})
			m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			for _, q := range []*kueue.LocalQueue{lq, lqB} {
				if err := m.AddLocalQueue(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			for _, wl := range append([]*kueue.Workload{
				variant.Clone().Name("parent-0").Queue("lq").Label("team", "a").Obj(),
				variant.Clone().Name("parent-1").Queue("lq-b").Label("team", "a").Obj(),
				utiltestingapi.MakeWorkload("regular", "ns").Queue("lq").Label("team", "a").Request(corev1.ResourceCPU, "1").Obj(),
			}, tc.update...) {
				if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range tc.forget {
				m.DeleteAndForgetWorkload(log, workload.NewReference("ns", name))
			}
			// Both maps must index the same Variants.
			byParent, byVariant := make(map[workload.Reference][]workload.Reference), make(map[workload.Reference][]workload.Reference)
			for parent, variants := range m.variantsOfParent {
				byParent[parent] = sets.List(variants)
			}
			for variant, parents := range m.parentsOfVariant {
				for _, parent := range parents {
					byVariant[parent] = append(byVariant[parent], variant)
				}
			}
			for _, variants := range byVariant {
				slices.Sort(variants)
			}
			if diff := cmp.Diff(tc.want, byParent, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Variants indexed under their Parent (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, byVariant, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Parents indexed for their Variants (-want,+got):\n%s", diff)
			}
		})
	}
}
