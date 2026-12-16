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
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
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

func TestPendingWorkloadsMetricsCountEachParentOnce(t *testing.T) {
	cases := map[string]struct {
		customLabelsEnabled        bool
		disableConcurrentAdmission bool
		want                       float64
	}{
		"without custom labels": {
			want: 1,
		},
		"with workload custom labels": {
			customLabelsEnabled: true,
			want:                1,
		},
		"gate disabled, without custom labels": {
			disableConcurrentAdmission: true,
			want:                       3,
		},
		"gate disabled, with workload custom labels": {
			customLabelsEnabled:        true,
			disableConcurrentAdmission: true,
			want:                       3,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, !tc.disableConcurrentAdmission)
			features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			var customLabels *metrics.CustomLabels
			if tc.customLabelsEnabled {
				customLabels = metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
					utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a").Obj(),
				})
			}
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), lq).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := m.AddLocalQueue(ctx, lq); err != nil {
				t.Fatal(err)
			}
			// The Parent of one Job with three Variants, as created by the ConcurrentAdmission controller.
			// Recording its labels does nothing with the gate disabled or without Workload custom labels.
			m.UpdateConcurrentAdmissionParentLabels(utiltestingapi.MakeWorkload("parent", "ns").
				Queue("lq").
				Label("team", "a").
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj())
			for _, flavor := range []string{"reservation", "on-demand", "spot"} {
				variant := utiltestingapi.MakeWorkload("parent-"+flavor, "ns").
					Queue("lq").
					Label("team", "a").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
					Request(corev1.ResourceCPU, "1").
					Obj()
				if err := m.AddOrUpdateWorkload(ctx, log, variant); err != nil {
					t.Fatal(err)
				}
			}
			cqFilter := map[string]string{"cluster_queue": cq.Name, "status": metrics.PendingStatusActive}
			lqFilter := map[string]string{"name": lq.Name, "namespace": lq.Namespace, "status": metrics.PendingStatusActive}
			if tc.customLabelsEnabled {
				cqFilter["custom_team"] = "a"
				lqFilter["custom_team"] = "a"
			}

			var got []float64
			for _, point := range testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, cqFilter) {
				got = append(got, point.Value)
			}
			if diff := cmp.Diff([]float64{tc.want}, got); diff != "" {
				t.Errorf("ClusterQueue active metrics (-want,+got):\n%s", diff)
			}
			got = nil
			for _, point := range testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, lqFilter) {
				got = append(got, point.Value)
			}
			if diff := cmp.Diff([]float64{tc.want}, got); diff != "" {
				t.Errorf("LocalQueue active metrics (-want,+got):\n%s", diff)
			}

			// Without the ClusterQueue, the LocalQueue metric counts the LocalQueue items.
			m.DeleteClusterQueue(log, cq)
			lqFilter["status"] = metrics.PendingStatusInadmissible
			got = nil
			for _, point := range testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, lqFilter) {
				got = append(got, point.Value)
			}
			if diff := cmp.Diff([]float64{tc.want}, got); diff != "" {
				t.Errorf("LocalQueue inadmissible metrics after DeleteClusterQueue (-want,+got):\n%s", diff)
			}
		})
	}
}

// The pending workload series of a ClusterQueue and of its LocalQueue count each Parent once.
// A Parent counts under the label values of the Parent Workload, and under those of a Workload without the custom labels while the Parent is unknown.
// Each case runs its steps in order, and checks the series of the ClusterQueue "cq" and of its LocalQueue "lq", which holds the Variants, after every step.
// The Parent can also be in "lq-b" of "cq", or in "lq-x" of "cq-x", which hold no Variant.
func TestPendingWorkloadsMetricsParentSeries(t *testing.T) {
	// A Workload without the team label counts under the untracked value, because "" is not a tracked value.
	const untracked = config.UntrackedCustomLabelValue
	now := time.Now()
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		Queue("lq").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1")
	variant := utiltestingapi.MakeWorkload("", "ns").
		Queue("lq").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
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
		wantCQ           map[string]float64
		wantLQ           map[string]float64
	}
	cases := map[string][]step{
		"Variants seen before their Parent": {
			{
				name: "Parent unknown",
				apply: []*kueue.Workload{
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj(),
				},
				wantCQ: map[string]float64{"active/" + untracked: 1},
				wantLQ: map[string]float64{"active/" + untracked: 1},
			},
			{
				name:   "Parent seen",
				apply:  []*kueue.Workload{parent.Clone().Label("team", "c").Obj()},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:           "one Variant deleted",
				deleteVariants: []string{"parent-0"},
				wantCQ:         map[string]float64{"active/c": 1},
				wantLQ:         map[string]float64{"active/c": 1},
			},
			{
				name:         "Parent deleted",
				deleteParent: true,
				wantCQ:       map[string]float64{"active/" + untracked: 1},
				wantLQ:       map[string]float64{"active/" + untracked: 1},
			},
			{
				name:           "last Variant deleted",
				deleteVariants: []string{"parent-1"},
				wantCQ:         map[string]float64{},
				wantLQ:         map[string]float64{},
			},
		},
		// After a restart, the Parent can be in another LocalQueue than its Variants, because it moved while they stayed.
		"Variants seen before their Parent in another LocalQueue of the ClusterQueue": {
			{
				name:   "Parent unknown",
				apply:  []*kueue.Workload{variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()},
				wantCQ: map[string]float64{"active/" + untracked: 1},
				wantLQ: map[string]float64{"active/" + untracked: 1},
			},
			{
				name:   "Parent seen",
				apply:  []*kueue.Workload{parent.Clone().Queue("lq-b").Label("team", "c").Obj()},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:   "Parent label changed",
				apply:  []*kueue.Workload{parent.Clone().Queue("lq-b").Label("team", "b").Obj()},
				wantCQ: map[string]float64{"active/b": 1},
				wantLQ: map[string]float64{"active/b": 1},
			},
		},
		"Variants seen before their Parent in a LocalQueue of another ClusterQueue": {
			{
				name:   "Parent unknown",
				apply:  []*kueue.Workload{variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()},
				wantCQ: map[string]float64{"active/" + untracked: 1},
				wantLQ: map[string]float64{"active/" + untracked: 1},
			},
			{
				name:   "Parent seen",
				apply:  []*kueue.Workload{parent.Clone().Queue("lq-x").Label("team", "c").Obj()},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:   "Parent label changed",
				apply:  []*kueue.Workload{parent.Clone().Queue("lq-x").Label("team", "b").Obj()},
				wantCQ: map[string]float64{"active/b": 1},
				wantLQ: map[string]float64{"active/b": 1},
			},
		},
		"Variants seen after their Parent in another LocalQueue of the ClusterQueue": {
			{
				name: "Parent and Variant seen",
				apply: []*kueue.Workload{
					parent.Clone().Queue("lq-b").Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
				},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:   "Parent label changed",
				apply:  []*kueue.Workload{parent.Clone().Queue("lq-b").Label("team", "b").Obj()},
				wantCQ: map[string]float64{"active/b": 1},
				wantLQ: map[string]float64{"active/b": 1},
			},
			{
				name:         "Parent deleted",
				deleteParent: true,
				wantCQ:       map[string]float64{"active/" + untracked: 1},
				wantLQ:       map[string]float64{"active/" + untracked: 1},
			},
		},
		"Variants seen after their Parent in a LocalQueue of another ClusterQueue": {
			{
				name: "Parent and Variant seen",
				apply: []*kueue.Workload{
					parent.Clone().Queue("lq-x").Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
				},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:   "Parent label changed",
				apply:  []*kueue.Workload{parent.Clone().Queue("lq-x").Label("team", "b").Obj()},
				wantCQ: map[string]float64{"active/b": 1},
				wantLQ: map[string]float64{"active/b": 1},
			},
			{
				name:         "Parent deleted",
				deleteParent: true,
				wantCQ:       map[string]float64{"active/" + untracked: 1},
				wantLQ:       map[string]float64{"active/" + untracked: 1},
			},
		},
		"inadmissible Variants seen before their Parent": {
			{
				name: "Parent unknown",
				apply: []*kueue.Workload{
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj(),
				},
				requeueInadmissible: 2,
				wantCQ:              map[string]float64{"inadmissible/" + untracked: 1},
				wantLQ:              map[string]float64{"inadmissible/" + untracked: 1},
			},
			{
				name:   "Parent seen",
				apply:  []*kueue.Workload{parent.Clone().Label("team", "c").Obj()},
				wantCQ: map[string]float64{"inadmissible/c": 1},
				wantLQ: map[string]float64{"inadmissible/c": 1},
			},
		},
		"Parent label changes while one Variant is admitted": {
			{
				name: "Parent label differs from all Variant labels",
				apply: []*kueue.Workload{
					parent.Clone().Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj(),
				},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:    "oldest Variant inflight",
				popHead: "parent-0",
				wantCQ:  map[string]float64{"active/c": 1},
				wantLQ:  map[string]float64{"active/c": 1},
			},
			{
				name:           "oldest Variant admitted",
				deleteVariants: []string{"parent-0"},
				wantCQ:         map[string]float64{"active/c": 1},
				wantLQ:         map[string]float64{"active/c": 1},
			},
			{
				name:           "one Variant replaced",
				apply:          []*kueue.Workload{variant.Clone().Name("parent-2").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj()},
				deleteVariants: []string{"parent-1"},
				wantCQ:         map[string]float64{"active/c": 1},
				wantLQ:         map[string]float64{"active/c": 1},
			},
			{
				name:   "Parent label changed",
				apply:  []*kueue.Workload{parent.Clone().Label("team", "b").Obj()},
				wantCQ: map[string]float64{"active/b": 1},
				wantLQ: map[string]float64{"active/b": 1},
			},
			{
				// The Variants stay in the LocalQueue they were created in.
				name:   "Parent label changed in another LocalQueue",
				apply:  []*kueue.Workload{parent.Clone().Queue("other-lq").Label("team", "a").Obj()},
				wantCQ: map[string]float64{"active/a": 1},
				wantLQ: map[string]float64{"active/a": 1},
			},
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
					{parent.Clone().Label("team", "a").Obj(), parent.Clone().Label("team", "b").Obj(), parent.Clone().Label("team", "c").Obj()},
				},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:         "Parent deleted",
				deleteParent: true,
				wantCQ:       map[string]float64{"active/" + untracked: 1},
				wantLQ:       map[string]float64{"active/" + untracked: 1},
			},
			{
				name:           "all Variants deleted",
				deleteVariants: []string{"parent-2", "parent-3", "parent-4"},
				wantCQ:         map[string]float64{},
				wantLQ:         map[string]float64{},
			},
		},
		"Parent with only an inflight Variant": {
			{
				name:   "one Variant pending",
				apply:  []*kueue.Workload{parent.Clone().Label("team", "c").Obj(), variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				// The LocalQueue no longer holds the Variant, while it still counts as pending.
				name:    "the Variant inflight",
				popHead: "parent-0",
				wantCQ:  map[string]float64{"active/c": 1},
				wantLQ:  map[string]float64{"active/c": 1},
			},
			{
				name:   "Parent label changed",
				apply:  []*kueue.Workload{parent.Clone().Label("team", "b").Obj()},
				wantCQ: map[string]float64{"active/b": 1},
				wantLQ: map[string]float64{"active/b": 1},
			},
			{
				name:         "Parent deleted",
				deleteParent: true,
				wantCQ:       map[string]float64{"active/" + untracked: 1},
				wantLQ:       map[string]float64{"active/" + untracked: 1},
			},
		},
		"Variant left another LocalQueue of the ClusterQueue": {
			{
				name: "Variants pending",
				apply: []*kueue.Workload{
					parent.Clone().Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Queue("lq-b").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Label("team", "a").Creation(now.Add(time.Second)).Obj(),
				},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				// The Variant stays assigned to "lq-b", which then has no Parent counts, while the ClusterQueue still counts the other Variant.
				name:           "Variant in lq-b left",
				deleteVariants: []string{"parent-0"},
				wantCQ:         map[string]float64{"active/c": 1},
				wantLQ:         map[string]float64{"active/c": 1},
			},
			{
				name:   "Parent label changed",
				apply:  []*kueue.Workload{parent.Clone().Label("team", "b").Obj()},
				wantCQ: map[string]float64{"active/b": 1},
				wantLQ: map[string]float64{"active/b": 1},
			},
		},
		"Variant moved to another Parent while checked out": {
			{
				name: "Variant pending",
				apply: []*kueue.Workload{
					parent.Clone().Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
				},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:    "Variant checked out",
				popHead: "parent-0",
				wantCQ:  map[string]float64{"active/c": 1},
				wantLQ:  map[string]float64{"active/c": 1},
			},
			{
				// The ClusterQueue keeps the checked out copy, which still has the Parent "parent".
				name: "owner of the Variant changed",
				apply: []*kueue.Workload{
					utiltestingapi.MakeWorkload("parent-0", "ns").
						Queue("lq").
						Label("team", "a").
						ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "other-parent", "other-parent-uid").
						Request(corev1.ResourceCPU, "1").
						Creation(now).
						Obj(),
				},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:         "Parent deleted",
				deleteParent: true,
				wantCQ:       map[string]float64{"active/" + untracked: 1},
				wantLQ:       map[string]float64{"active/" + untracked: 1},
			},
		},
		"LocalQueue of the Variants deleted": {
			{
				name: "Variants pending",
				apply: []*kueue.Workload{
					parent.Clone().Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
				},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:             "LocalQueue deleted",
				deleteLocalQueue: true,
				wantCQ:           map[string]float64{},
				wantLQ:           map[string]float64{},
			},
			{
				name:   "Parent label changed",
				apply:  []*kueue.Workload{parent.Clone().Label("team", "b").Obj()},
				wantCQ: map[string]float64{},
				wantLQ: map[string]float64{},
			},
		},
		"LocalQueue without its ClusterQueue": {
			{
				name: "Variants pending",
				apply: []*kueue.Workload{
					parent.Clone().Label("team", "c").Obj(),
					variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj(),
					variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj(),
				},
				wantCQ: map[string]float64{"active/c": 1},
				wantLQ: map[string]float64{"active/c": 1},
			},
			{
				name:               "ClusterQueue deleted",
				deleteClusterQueue: true,
				wantCQ:             map[string]float64{},
				wantLQ:             map[string]float64{"inadmissible/c": 1},
			},
			{
				name:   "Parent label changed",
				apply:  []*kueue.Workload{parent.Clone().Label("team", "b").Obj()},
				wantCQ: map[string]float64{},
				wantLQ: map[string]float64{"inadmissible/b": 1},
			},
			{
				name:         "Parent deleted",
				deleteParent: true,
				wantCQ:       map[string]float64{},
				wantLQ:       map[string]float64{"inadmissible/" + untracked: 1},
			},
		},
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
			features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
			})
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			cqX := utiltestingapi.MakeClusterQueue("cq-x").Obj()
			lqB := utiltestingapi.MakeLocalQueue("lq-b", "ns").ClusterQueue(cq.Name).Obj()
			lqX := utiltestingapi.MakeLocalQueue("lq-x", "ns").ClusterQueue(cqX.Name).Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), lq, lqB, lqX).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			for _, queue := range []*kueue.ClusterQueue{cq, cqX} {
				if err := m.AddClusterQueue(ctx, queue); err != nil {
					t.Fatal(err)
				}
			}
			for _, queue := range []*kueue.LocalQueue{lq, lqB, lqX} {
				if err := m.AddLocalQueue(ctx, queue); err != nil {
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
				for _, wls := range s.applyConcurrently {
					wg.Go(func() {
						for _, wl := range wls {
							apply(wl)
						}
					})
				}
				wg.Wait()
				for _, name := range s.deleteVariants {
					m.DeleteWorkload(log, workload.NewReference("ns", name))
				}
				if s.deleteParent {
					m.DeleteAndForgetWorkload(log, workload.NewReference("ns", "parent"))
				}
				if s.popHead != "" {
					heads := m.Heads(ctx)
					if len(heads) != 1 || heads[0].Obj.Name != s.popHead {
						t.Fatalf("%s: got %d heads, want only %s", s.name, len(heads), s.popHead)
					}
				}
				if s.requeueInadmissible > 0 {
					// The fake client holds no Workloads, so requeue on the ClusterQueue directly and report as the Manager does.
					cqRef := kueue.ClusterQueueReference(cq.Name)
					cqImpl := m.getClusterQueueLockless(cqRef)
					for range s.requeueInadmissible {
						cqImpl.requeueIfNotPresent(log, cqImpl.Pop(), false, RequeueReasonGeneric, "")
					}
					reportPendingWorkloads(m, cqRef)
				}
				if s.deleteClusterQueue {
					m.DeleteClusterQueue(log, cq)
				}
				if s.deleteLocalQueue {
					m.DeleteLocalQueue(log, lq)
				}
				if diff := cmp.Diff(s.wantCQ, pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name})); diff != "" {
					t.Errorf("%s: ClusterQueue series (-want,+got):\n%s", s.name, diff)
				}
				if diff := cmp.Diff(s.wantLQ, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": lq.Name, "namespace": lq.Namespace})); diff != "" {
					t.Errorf("%s: LocalQueue series (-want,+got):\n%s", s.name, diff)
				}
			}
		})
	}
}

// walkPendingBreakdown counts the active and inadmissible pending workloads of the ClusterQueue per label set, and counts the Parent of the Variants instead of the Variants.
// It counts only the workloads of the LocalQueue lqRef when lqRef is not empty.
// The active workloads include the inflight ones.
// A Parent counts in one state only, like in variantExcess.
// It is active when any of its Variants is active or inflight, and inadmissible otherwise.
// It counts under the label values of the Parent Workload, or under those of a Workload without the custom labels while the Parent is unknown.
// It walks over the queued workloads and the Parents, so it relies on none of the counts that the queues keep, and parentCounts must keep the same result up to date.
// Must be called with the ClusterQueue lock held.
func walkPendingBreakdown(cl *metrics.CustomLabels, parents *parentLabels, cq *ClusterQueue, lqRef utilqueue.LocalQueueReference) (*metrics.LabelValsTracker, *metrics.LabelValsTracker) {
	activeTracker, inadmissibleTracker := metrics.NewLabelValsTracker(), metrics.NewLabelValsTracker()
	activeParents, inadmissibleParents := sets.New[workload.Reference](), sets.New[workload.Reference]()
	count := func(tracker *metrics.LabelValsTracker, parentsOfStatus sets.Set[workload.Reference], wInfo *workload.Info) {
		if lqRef != "" && utilqueue.KeyFromWorkload(wInfo.Obj) != lqRef {
			return
		}
		if key := variantParentKey(wInfo); key != "" {
			parentsOfStatus.Insert(key)
			return
		}
		metrics.TrackWorkload(cl, tracker, wInfo.Obj)
	}
	for _, wInfo := range cq.workloads.active.List() {
		count(activeTracker, activeParents, wInfo)
	}
	for _, wInfo := range cq.workloads.inflight {
		count(activeTracker, activeParents, wInfo)
	}
	for _, wInfo := range cq.workloads.inadmissible {
		count(inadmissibleTracker, inadmissibleParents, wInfo)
	}
	countParent := func(tracker *metrics.LabelValsTracker, key workload.Reference) {
		vals, known := parents.get(key)
		if !known {
			noLabels := cl.MakeValsSet(config.SourceKindWorkload, nil, nil)
			vals = noLabels.OrderedList()
		}
		tracker.Add(metrics.ValsSetFrom(vals), 1)
	}
	for key := range activeParents {
		countParent(activeTracker, key)
	}
	for key := range inadmissibleParents.Difference(activeParents) {
		countParent(inadmissibleTracker, key)
	}
	return activeTracker, inadmissibleTracker
}

// The running count of Parents gives the same pending breakdown as a walk over the Parents, after every step of random sequences of Variant, Parent and queue changes.
// The reported series also match, so no series of a label set that no Parent counts under any more is left behind.
func TestPendingBreakdownMatchesWalkOverParents(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.CustomMetricLabels, true)
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
	teams := []string{"a", "b", "c"}
	parentNames := []string{"p0", "p1", "p2"}
	lqNames := []string{"lq0", "lq1"}
	for seed := range uint64(20) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues(teams...).Obj(),
			})
			cqAPI := utiltestingapi.MakeClusterQueue("cq").Obj()
			builder := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns")).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType)
			var lqs []*kueue.LocalQueue
			for _, name := range lqNames {
				lq := utiltestingapi.MakeLocalQueue(name, "ns").ClusterQueue(cqAPI.Name).Obj()
				lqs = append(lqs, lq)
				builder = builder.WithObjects(lq)
			}
			m := NewManagerForUnitTests(builder.Build(), nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cqAPI); err != nil {
				t.Fatal(err)
			}
			for _, lq := range lqs {
				if err := m.AddLocalQueue(ctx, lq); err != nil {
					t.Fatal(err)
				}
			}
			cq := m.getClusterQueueLockless(kueue.ClusterQueueReference(cqAPI.Name))
			rng := rand.New(rand.NewPCG(seed, 0))
			now := time.Now()

			for step := range 300 {
				parent := parentNames[rng.IntN(len(parentNames))]
				variant := fmt.Sprintf("%s-%d", parent, rng.IntN(3))
				var op string
				switch rng.IntN(10) {
				case 0, 1:
					// A new request also moves an inadmissible Variant back to the heap.
					op = "add or update " + variant
					wl := utiltestingapi.MakeWorkload(variant, "ns").
						Queue(kueue.LocalQueueName(lqNames[rng.IntN(len(lqNames))])).
						Label("team", teams[rng.IntN(len(teams))]).
						Creation(now.Add(time.Duration(step)*time.Millisecond)).
						ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parent, parent+"-uid").
						Request(corev1.ResourceCPU, strconv.Itoa(1+rng.IntN(2))).
						Obj()
					if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil {
						t.Fatal(err)
					}
				case 2:
					op = "delete " + variant
					m.DeleteWorkload(log, workload.NewReference("ns", variant))
				case 3:
					op = "pop"
					if wInfo := cq.Pop(); wInfo != nil {
						op += " " + wInfo.Obj.Name
						switch rng.IntN(3) {
						case 0:
							op += " and requeue it as inadmissible"
							cq.requeueIfNotPresent(log, wInfo, false, RequeueReasonGeneric, "")
						case 1:
							op += " and requeue it as active"
							cq.requeueIfNotPresent(log, wInfo, true, RequeueReasonGeneric, "")
						}
					}
				case 4:
					op = "forget inflight " + variant
					cq.forgetInflight(workload.NewReference("ns", variant))
				case 5, 6:
					team := teams[rng.IntN(len(teams))]
					op = "label Parent " + parent + " with team " + team
					m.UpdateConcurrentAdmissionParentLabels(utiltestingapi.MakeWorkload(parent, "ns").
						Queue(kueue.LocalQueueName(lqNames[rng.IntN(len(lqNames))])).
						Label("team", team).
						Label(constants.ConcurrentAdmissionParentLabelKey, "true").
						Obj())
				case 7:
					op = "delete Parent " + parent
					m.DeleteAndForgetWorkload(log, workload.NewReference("ns", parent))
				case 8:
					op = "move the inadmissible workloads to the heap"
					queueInadmissibleWorkloads(ctx, cq, m.client)
				case 9:
					// The scheduler moves the active workloads of an equivalence class to inadmissible.
					op = "move the workloads with the hash of an active workload to inadmissible"
					cq.rwm.Lock()
					if active := cq.workloads.active.List(); len(active) > 0 {
						cq.handleInadmissibleHash(active[0].SchedulingHash, "")
					}
					cq.rwm.Unlock()
				}
				phase := fmt.Sprintf("step %d, %s", step, op)

				// The walk counts the queued workloads afresh, and replaces the Variants of every Parent with the Parent.
				cq.rwm.RLock()
				wantActive, wantInadmissible := walkPendingBreakdown(customLabels, m.parentLabels, cq, "")
				type breakdown struct{ active, inadmissible *metrics.LabelValsTracker }
				wantLQ := make(map[utilqueue.LocalQueueReference]breakdown, len(lqs))
				for _, lq := range lqs {
					lqRef := utilqueue.Key(lq)
					active, inadmissible := walkPendingBreakdown(customLabels, m.parentLabels, cq, lqRef)
					wantLQ[lqRef] = breakdown{active: active, inadmissible: inadmissible}
				}
				cq.rwm.RUnlock()
				gotActive, gotInadmissible := cq.PendingBreakdown()
				if diff := cmp.Diff(nonZeroCounts(wantActive), nonZeroCounts(gotActive)); diff != "" {
					t.Fatalf("[%s] ClusterQueue active breakdown (-walk,+running):\n%s", phase, diff)
				}
				if diff := cmp.Diff(nonZeroCounts(wantInadmissible), nonZeroCounts(gotInadmissible)); diff != "" {
					t.Fatalf("[%s] ClusterQueue inadmissible breakdown (-walk,+running):\n%s", phase, diff)
				}
				m.Lock()
				reportPendingWorkloads(m, cq.name)
				m.Unlock()
				want := make(map[string]float64)
				for team, n := range nonZeroCounts(wantActive) {
					want[metrics.PendingStatusActive+"/"+team] = float64(n)
				}
				for team, n := range nonZeroCounts(wantInadmissible) {
					want[metrics.PendingStatusInadmissible+"/"+team] = float64(n)
				}
				if diff := cmp.Diff(want, pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": cqAPI.Name})); diff != "" {
					t.Fatalf("[%s] ClusterQueue pending workload series (-want,+got):\n%s", phase, diff)
				}
				for _, lq := range lqs {
					lqRef := utilqueue.Key(lq)
					gotActive, gotInadmissible := cq.PendingBreakdownInLocalQueue(lqRef)
					if diff := cmp.Diff(nonZeroCounts(wantLQ[lqRef].active), nonZeroCounts(gotActive)); diff != "" {
						t.Fatalf("[%s] LocalQueue %s active breakdown (-walk,+running):\n%s", phase, lq.Name, diff)
					}
					if diff := cmp.Diff(nonZeroCounts(wantLQ[lqRef].inadmissible), nonZeroCounts(gotInadmissible)); diff != "" {
						t.Fatalf("[%s] LocalQueue %s inadmissible breakdown (-walk,+running):\n%s", phase, lq.Name, diff)
					}
				}
			}
		})
	}
}

// BenchmarkPendingBreakdown measures one read of the labelled pending counts of a ClusterQueue and of its LocalQueue.
// Each Parent has three pending Variants and its own Parent Workload labels.
// The "noVariants" cases hold the same number of plain workloads instead.
func BenchmarkPendingBreakdown(b *testing.B) {
	cases := map[string]struct {
		parents  int
		variants bool
	}{
		"parents=10":                {parents: 10, variants: true},
		"parents=100":               {parents: 100, variants: true},
		"parents=1000":              {parents: 1000, variants: true},
		"noVariants/workloads=30":   {parents: 10},
		"noVariants/workloads=300":  {parents: 100},
		"noVariants/workloads=3000": {parents: 1000},
	}
	for name, tc := range cases {
		b.Run(name, func(b *testing.B) {
			features.SetFeatureGateDuringTest(b, features.ConcurrentAdmission, true)
			features.SetFeatureGateDuringTest(b, features.CustomMetricLabels, true)
			b.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(b)
			teams := []string{"a", "b", "c"}
			customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues(teams...).Obj(),
			})
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), lq).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				b.Fatal(err)
			}
			if err := m.AddLocalQueue(ctx, lq); err != nil {
				b.Fatal(err)
			}
			now := time.Now()
			for p := range tc.parents {
				parentName := fmt.Sprintf("parent-%d", p)
				if tc.variants {
					m.UpdateConcurrentAdmissionParentLabels(utiltestingapi.MakeWorkload(parentName, "ns").
						Queue("lq").
						Label("team", teams[p%len(teams)]).
						Label(constants.ConcurrentAdmissionParentLabelKey, "true").
						Obj())
				}
				for v := range 3 {
					wl := utiltestingapi.MakeWorkload(fmt.Sprintf("%s-%d", parentName, v), "ns").
						Queue("lq").
						Label("team", teams[(p+v)%len(teams)]).
						Creation(now.Add(time.Duration(p*3+v)*time.Millisecond)).
						Request(corev1.ResourceCPU, "1")
					if tc.variants {
						wl = wl.ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parentName, parentName+"-uid")
					}
					if err := m.AddOrUpdateWorkload(ctx, log, wl.Obj()); err != nil {
						b.Fatal(err)
					}
				}
			}
			cqImpl := m.getClusterQueueLockless(kueue.ClusterQueueReference(cq.Name))
			lqRef := utilqueue.Key(lq)
			wantActive := tc.parents * 3
			if tc.variants {
				wantActive = tc.parents
			}
			if active, _ := cqImpl.PendingBreakdown(); active.Total() != wantActive {
				b.Fatalf("ClusterQueue counts %d active pending workloads, want %d", active.Total(), wantActive)
			}
			if active, _ := cqImpl.PendingBreakdownInLocalQueue(lqRef); active.Total() != wantActive {
				b.Fatalf("LocalQueue counts %d active pending workloads, want %d", active.Total(), wantActive)
			}

			b.Run("ClusterQueue", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					cqImpl.PendingBreakdown()
				}
			})
			b.Run("LocalQueue", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					cqImpl.PendingBreakdownInLocalQueue(lqRef)
				}
			})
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

// The Parent label updates and deletions that change nothing, and those of a Parent without pending Variants, report no pending workloads.
// Each case starts with a pending Variant with label "a" of the Parent "parent" and a regular pending Workload in "lq", and a regular pending Workload in "orphan-lq", whose ClusterQueue does not exist.
// The regular Workloads make any report show up in the series.
func TestUpdateConcurrentAdmissionParentLabelsSkipsUnchangedState(t *testing.T) {
	parentKey := workload.NewReference("ns", "parent")
	otherParent := utiltestingapi.MakeWorkload("other-parent", "ns").
		Label("team", "b").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true")
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		Queue("lq").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1")
	variant := utiltestingapi.MakeWorkload("", "ns").
		Label("team", "a").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1")
	cases := map[string]struct {
		disableConcurrentAdmission bool
		labelSourceKind            config.SourceKind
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
			disableConcurrentAdmission: true,
			labelSourceKind:            config.SourceKindWorkload,
			update:                     parent.Clone().Label("team", "b").Obj(),
		},
		"not a Parent": {
			labelSourceKind: config.SourceKindWorkload,
			update: utiltestingapi.MakeWorkload("parent-0", "ns").
				Queue("lq").
				Label("team", "b").
				ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
				Request(corev1.ResourceCPU, "1").
				Obj(),
		},
		"no Workload custom labels": {
			labelSourceKind: config.SourceKindLocalQueue,
			update:          parent.Clone().Label("team", "b").Obj(),
		},
		"unchanged labels": {
			labelSourceKind: config.SourceKindWorkload,
			recordedParent:  parent.Clone().Label("team", "c").Obj(),
			update:          parent.Clone().Label("team", "c").Obj(),
			wantParents:     []workload.Reference{parentKey},
		},
		"Parent without pending Variants seen in a LocalQueue with its ClusterQueue": {
			labelSourceKind: config.SourceKindWorkload,
			update:          otherParent.Clone().Queue("lq").Obj(),
			wantParents:     []workload.Reference{workload.NewReference("ns", "other-parent")},
		},
		"Parent without pending Variants seen in a LocalQueue without its ClusterQueue": {
			labelSourceKind: config.SourceKindWorkload,
			update:          otherParent.Clone().Queue("orphan-lq").Obj(),
			wantParents:     []workload.Reference{workload.NewReference("ns", "other-parent")},
		},
		"unknown Parent deleted": {
			labelSourceKind: config.SourceKindWorkload,
			deleteParent:    true,
		},
		"Parent whose Variant left a LocalQueue with its ClusterQueue": {
			labelSourceKind: config.SourceKindWorkload,
			leftVariants:    []*kueue.Workload{variant.Clone().Name("parent-0").Queue("lq").Obj()},
			update:          parent.Clone().Label("team", "b").Obj(),
			wantParents:     []workload.Reference{parentKey},
		},
		"Parent whose Variants left a LocalQueue without its ClusterQueue": {
			labelSourceKind: config.SourceKindWorkload,
			leftVariants: []*kueue.Workload{
				variant.Clone().Name("parent-0").Queue("lq").Obj(),
				variant.Clone().Name("parent-1").Queue("orphan-lq").Obj(),
			},
			update:      parent.Clone().Label("team", "b").Obj(),
			wantParents: []workload.Reference{parentKey},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, !tc.disableConcurrentAdmission)
			features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(tc.labelSourceKind).TrackedValues("a", "b", "c").Obj(),
			})
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			orphanLQ := utiltestingapi.MakeLocalQueue("orphan-lq", "ns").ClusterQueue("missing-cq").Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), lq, orphanLQ).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			for _, queue := range []*kueue.LocalQueue{lq, orphanLQ} {
				if err := m.AddLocalQueue(ctx, queue); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.AddOrUpdateWorkload(ctx, log, utiltestingapi.MakeWorkload("orphan", "ns").
				Queue("orphan-lq").
				Label("team", "a").
				Request(corev1.ResourceCPU, "1").
				Obj()); !errors.Is(err, ErrClusterQueueDoesNotExist) {
				t.Fatalf("Adding a Workload to a LocalQueue without its ClusterQueue: got %v, want %v", err, ErrClusterQueueDoesNotExist)
			}
			if tc.recordedParent != nil {
				m.UpdateConcurrentAdmissionParentLabels(tc.recordedParent)
			}
			if err := m.AddOrUpdateWorkload(ctx, log, utiltestingapi.MakeWorkload("parent-0", "ns").
				Queue("lq").
				Label("team", "a").
				ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
				Request(corev1.ResourceCPU, "1").
				Obj()); err != nil {
				t.Fatal(err)
			}
			if err := m.AddOrUpdateWorkload(ctx, log, utiltestingapi.MakeWorkload("regular", "ns").
				Queue("lq").
				Label("team", "a").
				Request(corev1.ResourceCPU, "1").
				Obj()); err != nil {
				t.Fatal(err)
			}
			for _, wl := range tc.leftVariants {
				if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil && !errors.Is(err, ErrClusterQueueDoesNotExist) {
					t.Fatal(err)
				}
				m.DeleteWorkload(log, workload.Key(wl))
			}
			// Clear the series, so that any report while acting shows up again.
			metrics.PendingWorkloads.DeletePartialMatch(prometheus.Labels{"cluster_queue": cq.Name})
			metrics.ClearLocalQueuePendingWorkloadsSeries(metrics.LocalQueueReference{Name: kueue.LocalQueueName(lq.Name), Namespace: lq.Namespace})
			metrics.ClearLocalQueuePendingWorkloadsSeries(metrics.LocalQueueReference{Name: kueue.LocalQueueName(orphanLQ.Name), Namespace: orphanLQ.Namespace})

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

// A label change or deletion of a Parent reports only the queues that count a pending Variant of it.
// This includes a LocalQueue whose ClusterQueue does not exist.
func TestUpdateConcurrentAdmissionParentLabelsSkipsOtherQueues(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
	})
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
	otherCQ := utiltestingapi.MakeClusterQueue("other-cq").Obj()
	otherLQ := utiltestingapi.MakeLocalQueue("other-lq", "ns").ClusterQueue(otherCQ.Name).Obj()
	orphanLQ := utiltestingapi.MakeLocalQueue("orphan-lq", "ns").ClusterQueue("missing-cq").Obj()
	cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), lq, otherLQ, orphanLQ).
		WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
	m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
	for _, queue := range []*kueue.ClusterQueue{cq, otherCQ} {
		if err := m.AddClusterQueue(ctx, queue); err != nil {
			t.Fatal(err)
		}
	}
	for _, queue := range []*kueue.LocalQueue{lq, otherLQ, orphanLQ} {
		if err := m.AddLocalQueue(ctx, queue); err != nil {
			t.Fatal(err)
		}
	}
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		Queue("lq").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1")
	m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Label("team", "c").Obj())
	if err := m.AddOrUpdateWorkload(ctx, log, utiltestingapi.MakeWorkload("parent-0", "ns").
		Queue("lq").
		Label("team", "a").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1").
		Obj()); err != nil {
		t.Fatal(err)
	}
	if err := m.AddOrUpdateWorkload(ctx, log, utiltestingapi.MakeWorkload("other-0", "ns").
		Queue("other-lq").
		Label("team", "a").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "other", "other-uid").
		Request(corev1.ResourceCPU, "1").
		Obj()); err != nil {
		t.Fatal(err)
	}
	if err := m.AddOrUpdateWorkload(ctx, log, utiltestingapi.MakeWorkload("orphan-0", "ns").
		Queue("orphan-lq").
		Label("team", "a").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "orphan", "orphan-uid").
		Request(corev1.ResourceCPU, "1").
		Obj()); !errors.Is(err, ErrClusterQueueDoesNotExist) {
		t.Fatalf("Adding a Workload to a LocalQueue without its ClusterQueue: got %v, want %v", err, ErrClusterQueueDoesNotExist)
	}
	// Clear the series of the other queues, so that any report of them shows up again.
	metrics.PendingWorkloads.DeletePartialMatch(prometheus.Labels{"cluster_queue": otherCQ.Name})
	metrics.ClearLocalQueuePendingWorkloadsSeries(metrics.LocalQueueReference{Name: kueue.LocalQueueName(otherLQ.Name), Namespace: otherLQ.Namespace})
	metrics.ClearLocalQueuePendingWorkloadsSeries(metrics.LocalQueueReference{Name: kueue.LocalQueueName(orphanLQ.Name), Namespace: orphanLQ.Namespace})

	m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Label("team", "b").Obj())
	if diff := cmp.Diff(map[string]float64{"active/b": 1}, pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name})); diff != "" {
		t.Errorf("ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/b": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": lq.Name, "namespace": lq.Namespace})); diff != "" {
		t.Errorf("LocalQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": otherCQ.Name})); diff != "" {
		t.Errorf("Other ClusterQueue pending workloads reported (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": otherLQ.Name, "namespace": otherLQ.Namespace})); diff != "" {
		t.Errorf("Other LocalQueue pending workloads reported (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": orphanLQ.Name, "namespace": orphanLQ.Namespace})); diff != "" {
		t.Errorf("LocalQueue without ClusterQueue reported after the label change (-want,+got):\n%s", diff)
	}

	m.DeleteAndForgetWorkload(log, workload.NewReference("ns", "parent"))
	if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": orphanLQ.Name, "namespace": orphanLQ.Namespace})); diff != "" {
		t.Errorf("LocalQueue without ClusterQueue reported after the Parent deletion (-want,+got):\n%s", diff)
	}
}

// The manager indexes the Variants under their Parent while they are assigned to a LocalQueue, so a Parent label change finds their LocalQueues.
// Each case starts with the Variant "parent-0" in "lq", the Variant "parent-1" in "lq-b" and a regular Workload in "lq".
func TestManagerIndexesVariantsUnderTheirParent(t *testing.T) {
	parentKey := workload.NewReference("ns", "parent")
	otherParentKey := workload.NewReference("ns", "other-parent")
	regular := utiltestingapi.MakeWorkload("", "ns").
		Label("team", "a").
		Request(corev1.ResourceCPU, "1")
	variant := regular.Clone().
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid")
	cases := map[string]struct {
		labelSourceKind config.SourceKind
		// update are the Workloads updated after the start.
		update []*kueue.Workload
		// forget are the Workloads deleted and forgotten after the updates, as after their deletion.
		forget []string
		want   map[workload.Reference][]workload.Reference
	}{
		"Variant moved to another Parent": {
			labelSourceKind: config.SourceKindWorkload,
			update: []*kueue.Workload{
				regular.Clone().Name("parent-0").Queue("lq").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "other-parent", "other-parent-uid").
					Obj(),
			},
			// The Variant stays under its earlier Parent until it is forgotten.
			want: map[workload.Reference][]workload.Reference{
				parentKey:      {"ns/parent-0", "ns/parent-1"},
				otherParentKey: {"ns/parent-0"},
			},
		},
		"Variant updated under the same Parent": {
			labelSourceKind: config.SourceKindWorkload,
			update:          []*kueue.Workload{variant.Clone().Name("parent-0").Queue("lq").Label("team", "b").Obj()},
			want:            map[workload.Reference][]workload.Reference{parentKey: {"ns/parent-0", "ns/parent-1"}},
		},
		"Variant moved to another Parent and forgotten": {
			labelSourceKind: config.SourceKindWorkload,
			update: []*kueue.Workload{
				regular.Clone().Name("parent-0").Queue("lq").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "other-parent", "other-parent-uid").
					Obj(),
			},
			forget: []string{"parent-0"},
			want:   map[workload.Reference][]workload.Reference{parentKey: {"ns/parent-1"}},
		},
		"owner reference of a Variant removed": {
			labelSourceKind: config.SourceKindWorkload,
			update:          []*kueue.Workload{regular.Clone().Name("parent-0").Queue("lq").Obj()},
			want:            map[workload.Reference][]workload.Reference{parentKey: {"ns/parent-0", "ns/parent-1"}},
		},
		"owner reference of a Variant removed and the Workload forgotten": {
			labelSourceKind: config.SourceKindWorkload,
			update:          []*kueue.Workload{regular.Clone().Name("parent-0").Queue("lq").Obj()},
			forget:          []string{"parent-0"},
			want:            map[workload.Reference][]workload.Reference{parentKey: {"ns/parent-1"}},
		},
		"owner references of all Variants removed": {
			labelSourceKind: config.SourceKindWorkload,
			update: []*kueue.Workload{
				regular.Clone().Name("parent-0").Queue("lq").Obj(),
				regular.Clone().Name("parent-1").Queue("lq-b").Obj(),
			},
			want: map[workload.Reference][]workload.Reference{parentKey: {"ns/parent-0", "ns/parent-1"}},
		},
		"Variants and a regular Workload": {
			labelSourceKind: config.SourceKindWorkload,
			want:            map[workload.Reference][]workload.Reference{parentKey: {"ns/parent-0", "ns/parent-1"}},
		},
		"one Variant forgotten": {
			labelSourceKind: config.SourceKindWorkload,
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
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(tc.labelSourceKind).TrackedValues("a").Obj(),
			})
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			lqB := utiltestingapi.MakeLocalQueue("lq-b", "ns").ClusterQueue(cq.Name).Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), lq, lqB).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			for _, queue := range []*kueue.LocalQueue{lq, lqB} {
				if err := m.AddLocalQueue(ctx, queue); err != nil {
					t.Fatal(err)
				}
			}
			for _, wl := range []*kueue.Workload{
				variant.Clone().Name("parent-0").Queue("lq").Obj(),
				variant.Clone().Name("parent-1").Queue("lq-b").Obj(),
				regular.Clone().Name("regular").Queue("lq").Obj(),
			} {
				if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Fatal(err)
				}
			}
			for _, wl := range tc.update {
				if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range tc.forget {
				m.DeleteAndForgetWorkload(log, workload.NewReference("ns", name))
			}
			got := make(map[workload.Reference][]workload.Reference)
			for parent, variants := range m.variantsOfParent {
				got[parent] = sets.List(variants)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Variants indexed under their Parent (-want,+got):\n%s", diff)
			}
			// Both maps index the same Variants.
			gotParents := make(map[workload.Reference][]workload.Reference)
			for variant, parents := range m.parentsOfVariant {
				for _, parent := range parents {
					gotParents[parent] = append(gotParents[parent], variant)
				}
			}
			for _, variants := range gotParents {
				slices.Sort(variants)
			}
			if diff := cmp.Diff(tc.want, gotParents, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Parents indexed for their Variants (-want,+got):\n%s", diff)
			}
		})
	}
}

// The Variants that exist before their LocalQueue is added are listed with it, and their Parent label changes and deletion still reach their series.
func TestPendingWorkloadsMetricsParentSeriesOfVariantsListedWithTheirLocalQueue(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
	})
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		Queue("lq").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1")
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
	variant := utiltestingapi.MakeWorkload("parent-0", "ns").
		Queue("lq").
		Label("team", "a").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1").
		Obj()
	cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), lq, variant).
		WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
	m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
	if err := m.AddClusterQueue(ctx, cq); err != nil {
		t.Fatal(err)
	}
	if err := m.AddLocalQueue(ctx, lq); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		name string
		// parent records the label values of the Parent, unless deleteParent is set.
		parent       *kueue.Workload
		deleteParent bool
		want         map[string]float64
	}{
		{
			name:   "Parent seen",
			parent: parent.Clone().Label("team", "c").Obj(),
			want:   map[string]float64{"active/c": 1},
		},
		{
			name:   "Parent label changed",
			parent: parent.Clone().Label("team", "b").Obj(),
			want:   map[string]float64{"active/b": 1},
		},
		{
			name:         "Parent deleted",
			deleteParent: true,
			want:         map[string]float64{"active/" + config.UntrackedCustomLabelValue: 1},
		},
	}
	for _, s := range steps {
		if s.deleteParent {
			m.DeleteAndForgetWorkload(log, workload.NewReference("ns", "parent"))
		} else {
			m.UpdateConcurrentAdmissionParentLabels(s.parent)
		}
		if diff := cmp.Diff(s.want, pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name})); diff != "" {
			t.Errorf("%s: ClusterQueue series (-want,+got):\n%s", s.name, diff)
		}
		if diff := cmp.Diff(s.want, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": lq.Name, "namespace": lq.Namespace})); diff != "" {
			t.Errorf("%s: LocalQueue series (-want,+got):\n%s", s.name, diff)
		}
	}
}
