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
			// One Job with three Variants, as created by the ConcurrentAdmission controller.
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

// The series of a label value that no pending Variant carries any more must be cleared, also when other Variants of the same Parent are still pending.
func TestPendingWorkloadsMetricsClearSeriesOfRemovedVariantLabels(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b").Obj(),
	})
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
	cqFilter := map[string]string{"cluster_queue": cq.Name}
	lqFilter := map[string]string{"name": lq.Name, "namespace": lq.Namespace}
	variant := utiltestingapi.MakeWorkload("", "ns").
		Queue("lq").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1")

	if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name("parent-0").Label("team", "a").Obj()); err != nil {
		t.Fatal(err)
	}
	if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name("parent-1").Label("team", "b").Obj()); err != nil {
		t.Fatal(err)
	}
	// Without the Parent Workload, the Parent counts under the smallest label set of its Variants.
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("Two labels: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("Two labels: LocalQueue series (-want,+got):\n%s", diff)
	}

	if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name("parent-1").Label("team", "a").Obj()); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("After label update: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("After label update: LocalQueue series (-want,+got):\n%s", diff)
	}

	m.DeleteWorkload(log, workload.NewReference("ns", "parent-0"))
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("After deleting one Variant: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("After deleting one Variant: LocalQueue series (-want,+got):\n%s", diff)
	}

	m.DeleteWorkload(log, workload.NewReference("ns", "parent-1"))
	if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("After deleting the last Variant: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("After deleting the last Variant: LocalQueue series (-want,+got):\n%s", diff)
	}
}

// A Parent counts once under the label values of the Parent Workload, which none of its Variants carry.
func TestPendingWorkloadsMetricsCountParentUnderItsLabels(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
	})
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
	cqFilter := map[string]string{"cluster_queue": cq.Name}
	lqFilter := map[string]string{"name": lq.Name, "namespace": lq.Namespace}
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		Queue("lq").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1")
	variant := utiltestingapi.MakeWorkload("", "ns").
		Queue("lq").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1")
	now := time.Now()

	// The Parent carries a label value that none of its Variants carry.
	m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Label("team", "c").Obj())
	if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()); err != nil {
		t.Fatal(err)
	}
	if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj()); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("Mixed labels: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("Mixed labels: LocalQueue series (-want,+got):\n%s", diff)
	}

	// The scheduler checks out the oldest Variant, and then admits it while the other one stays pending.
	heads := m.Heads(ctx)
	if len(heads) != 1 {
		t.Fatalf("Expected one head, got %d", len(heads))
	}
	if diff := cmp.Diff("parent-0", heads[0].Obj.Name); diff != "" {
		t.Fatalf("Head (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("One Variant inflight: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("One Variant inflight: LocalQueue series (-want,+got):\n%s", diff)
	}
	m.DeleteWorkload(log, workload.NewReference("ns", "parent-0"))
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("One Variant admitted: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("One Variant admitted: LocalQueue series (-want,+got):\n%s", diff)
	}

	if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name("parent-2").Label("team", "a").Creation(now.Add(2*time.Second)).Obj()); err != nil {
		t.Fatal(err)
	}
	m.DeleteWorkload(log, workload.NewReference("ns", "parent-1"))
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("One Variant deleted: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("One Variant deleted: LocalQueue series (-want,+got):\n%s", diff)
	}

	// A label change on the Parent moves its count, and clears the series of the old value.
	m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Label("team", "b").Obj())
	if diff := cmp.Diff(map[string]float64{"active/b": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("Parent label changed: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/b": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("Parent label changed: LocalQueue series (-want,+got):\n%s", diff)
	}

	// The queues that hold the Variants report the change, also after the Parent moved to another LocalQueue.
	m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Queue("other-lq").Label("team", "a").Obj())
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("Parent label changed in another LocalQueue: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("Parent label changed in another LocalQueue: LocalQueue series (-want,+got):\n%s", diff)
	}

	// Concurrent label updates of the Parent and its Variants settle on the last labels of the Parent.
	var wg sync.WaitGroup
	for i, team := range []string{"a", "b", "b"} {
		name := fmt.Sprintf("parent-%d", i+2)
		created := now.Add(time.Duration(i+2) * time.Second)
		wg.Go(func() {
			for _, flip := range []string{"c", "a", "b", team} {
				if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name(name).Label("team", flip).Creation(created).Obj()); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Go(func() {
		for _, team := range []string{"a", "b", "c"} {
			m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Label("team", team).Obj())
		}
	})
	wg.Wait()
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("After concurrent updates: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("After concurrent updates: LocalQueue series (-want,+got):\n%s", diff)
	}

	// Without the Parent Workload, the Parent counts under the smallest label set of its Variants.
	m.DeleteAndForgetWorkload(log, workload.NewReference("ns", "parent"))
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("Parent unknown: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("Parent unknown: LocalQueue series (-want,+got):\n%s", diff)
	}

	for i := range 3 {
		m.DeleteWorkload(log, workload.NewReference("ns", fmt.Sprintf("parent-%d", i+2)))
	}
	if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("All Variants deleted: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("All Variants deleted: LocalQueue series (-want,+got):\n%s", diff)
	}
}

// Without the Parent Workload, the Parent moves to the smallest label set that its pending Variants still carry.
func TestPendingWorkloadsMetricsUnknownParentAfterDeletingSmallestLabel(t *testing.T) {
	cases := map[string]struct {
		inadmissible bool
		wantBefore   map[string]float64
		wantAfter    map[string]float64
	}{
		"active Variants": {
			wantBefore: map[string]float64{"active/a": 1},
			wantAfter:  map[string]float64{"active/b": 1},
		},
		"inadmissible Variants": {
			inadmissible: true,
			wantBefore:   map[string]float64{"inadmissible/a": 1},
			wantAfter:    map[string]float64{"inadmissible/b": 1},
		},
	}
	for name, tc := range cases {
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
			cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), lq).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := m.AddLocalQueue(ctx, lq); err != nil {
				t.Fatal(err)
			}
			cqFilter := map[string]string{"cluster_queue": cq.Name}
			lqFilter := map[string]string{"name": lq.Name, "namespace": lq.Namespace}
			variant := utiltestingapi.MakeWorkload("", "ns").
				Queue("lq").
				ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
				Request(corev1.ResourceCPU, "1")
			now := time.Now()
			if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()); err != nil {
				t.Fatal(err)
			}
			if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj()); err != nil {
				t.Fatal(err)
			}
			if tc.inadmissible {
				// The fake client holds no Workloads, so requeue on the ClusterQueue directly and report as the Manager does.
				cqRef := kueue.ClusterQueueReference(cq.Name)
				cqImpl := m.getClusterQueueLockless(cqRef)
				for range 2 {
					cqImpl.requeueIfNotPresent(log, cqImpl.Pop(), false, RequeueReasonGeneric, "")
				}
				reportPendingWorkloads(m, cqRef)
			}
			if diff := cmp.Diff(tc.wantBefore, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
				t.Errorf("Two labels: ClusterQueue series (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantBefore, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
				t.Errorf("Two labels: LocalQueue series (-want,+got):\n%s", diff)
			}

			m.DeleteWorkload(log, workload.NewReference("ns", "parent-0"))
			if diff := cmp.Diff(tc.wantAfter, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
				t.Errorf("After deleting the Variant with the smallest label: ClusterQueue series (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantAfter, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
				t.Errorf("After deleting the Variant with the smallest label: LocalQueue series (-want,+got):\n%s", diff)
			}
		})
	}
}

// The queues that count a Parent also refresh its series when all its Variants are inflight.
func TestPendingWorkloadsMetricsParentWithOnlyInflightVariants(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
	})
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
	cqFilter := map[string]string{"cluster_queue": cq.Name}
	lqFilter := map[string]string{"name": lq.Name, "namespace": lq.Namespace}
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
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("One Variant pending: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("One Variant pending: LocalQueue series (-want,+got):\n%s", diff)
	}

	// The scheduler checks out the last Variant, so the LocalQueue no longer holds it, while it still counts as pending.
	heads := m.Heads(ctx)
	if len(heads) != 1 {
		t.Fatalf("Expected one head, got %d", len(heads))
	}
	if diff := cmp.Diff("parent-0", heads[0].Obj.Name); diff != "" {
		t.Fatalf("Head (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("The Variant inflight: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/c": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("The Variant inflight: LocalQueue series (-want,+got):\n%s", diff)
	}

	m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Label("team", "b").Obj())
	if diff := cmp.Diff(map[string]float64{"active/b": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("Parent label changed: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/b": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("Parent label changed: LocalQueue series (-want,+got):\n%s", diff)
	}

	// Without the Parent Workload, the Parent counts under the label set of its inflight Variant.
	m.DeleteAndForgetWorkload(log, workload.NewReference("ns", "parent"))
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.PendingWorkloads, cqFilter)); diff != "" {
		t.Errorf("Parent deleted: ClusterQueue series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]float64{"active/a": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("Parent deleted: LocalQueue series (-want,+got):\n%s", diff)
	}
}

// walkPendingBreakdown counts the active and inadmissible pending workloads of the ClusterQueue per label set, and replaces the Variants of each Parent with one count under one label set.
// It counts only the workloads of the LocalQueue lqRef when lqRef is not empty.
// The active workloads include the inflight ones.
// A Parent counts in one state only, like in variantExcess.
// It is active when any of its Variants is active or inflight, and inadmissible otherwise.
// It counts under the label values of the Parent Workload, so the per-label counts add up to the totals.
// It walks over the queued workloads and the Parents, so it relies on none of the counts that the queues keep, and parentCounts must keep the same result up to date.
// Must be called with the ClusterQueue lock held.
func walkPendingBreakdown(cl *metrics.CustomLabels, parents *parentLabels, cq *ClusterQueue, lqRef utilqueue.LocalQueueReference) (*metrics.LabelValsTracker, *metrics.LabelValsTracker) {
	activeTracker, inadmissibleTracker := metrics.NewLabelValsTracker(), metrics.NewLabelValsTracker()
	activeVariants, inadmissibleVariants := make(variantLabelCounts), make(variantLabelCounts)
	count := func(tracker *metrics.LabelValsTracker, variants variantLabelCounts, wInfo *workload.Info) {
		if lqRef == "" || utilqueue.KeyFromWorkload(wInfo.Obj) == lqRef {
			metrics.TrackWorkload(cl, tracker, wInfo.Obj)
			if key := variantParentKey(wInfo); key != "" {
				variants.add(cl, key, wInfo)
			}
		}
	}
	for _, wInfo := range cq.workloads.active.List() {
		count(activeTracker, activeVariants, wInfo)
	}
	for _, wInfo := range cq.workloads.inflight {
		count(activeTracker, activeVariants, wInfo)
	}
	for _, wInfo := range cq.workloads.inadmissible {
		count(inadmissibleTracker, inadmissibleVariants, wInfo)
	}
	for key, variants := range activeVariants {
		subtractCounts(activeTracker, variants)
		subtractCounts(inadmissibleTracker, inadmissibleVariants[key])
		activeTracker.Add(metrics.ValsSetFrom(parentLabelVals(parents, key, variants)), 1)
	}
	for key, variants := range inadmissibleVariants {
		if _, isActive := activeVariants[key]; isActive {
			continue
		}
		subtractCounts(inadmissibleTracker, variants)
		inadmissibleTracker.Add(metrics.ValsSetFrom(parentLabelVals(parents, key, variants)), 1)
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

// Without its ClusterQueue, a LocalQueue counts a Parent under the label values of the Parent Workload, and follows their changes and removal.
func TestPendingWorkloadsMetricsParentLabelsWithoutClusterQueue(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
	})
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
	lqFilter := map[string]string{"name": lq.Name, "namespace": lq.Namespace}
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		Queue("lq").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1")
	variant := utiltestingapi.MakeWorkload("", "ns").
		Queue("lq").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1")
	now := time.Now()

	m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Label("team", "c").Obj())
	if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name("parent-0").Label("team", "a").Creation(now).Obj()); err != nil {
		t.Fatal(err)
	}
	if err := m.AddOrUpdateWorkload(ctx, log, variant.Clone().Name("parent-1").Label("team", "b").Creation(now.Add(time.Second)).Obj()); err != nil {
		t.Fatal(err)
	}
	m.DeleteClusterQueue(log, cq)
	if diff := cmp.Diff(map[string]float64{"inadmissible/c": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("ClusterQueue deleted: LocalQueue series (-want,+got):\n%s", diff)
	}

	m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Label("team", "b").Obj())
	if diff := cmp.Diff(map[string]float64{"inadmissible/b": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("Parent label changed: LocalQueue series (-want,+got):\n%s", diff)
	}

	// Without the Parent Workload, the Parent counts under the smallest label set of its Variants.
	m.DeleteAndForgetWorkload(log, workload.NewReference("ns", "parent"))
	if diff := cmp.Diff(map[string]float64{"inadmissible/a": 1}, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
		t.Errorf("Parent deleted: LocalQueue series (-want,+got):\n%s", diff)
	}
}

// The Parent label updates and deletions that change nothing neither record label values nor report the pending workloads.
// Each case starts with a pending Variant with label "a" of the Parent "parent" in "lq".
func TestUpdateConcurrentAdmissionParentLabelsSkipsUnchangedState(t *testing.T) {
	parentKey := workload.NewReference("ns", "parent")
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		Queue("lq").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1")
	cases := map[string]struct {
		disableConcurrentAdmission bool
		labelSourceKind            config.SourceKind
		// recordedParent is the Parent whose label values are recorded before the Variant is added.
		recordedParent *kueue.Workload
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
		"unknown Parent deleted": {
			labelSourceKind: config.SourceKindWorkload,
			deleteParent:    true,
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
			cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns"), lq).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := m.AddLocalQueue(ctx, lq); err != nil {
				t.Fatal(err)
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
			// Clear the series, so that any report while acting shows up again.
			metrics.PendingWorkloads.DeletePartialMatch(prometheus.Labels{"cluster_queue": cq.Name})
			metrics.ClearLocalQueuePendingWorkloadsSeries(metrics.LocalQueueReference{Name: kueue.LocalQueueName(lq.Name), Namespace: lq.Namespace})

			if tc.update != nil {
				m.UpdateConcurrentAdmissionParentLabels(tc.update)
			}
			if tc.deleteParent {
				m.DeleteAndForgetWorkload(log, parentKey)
			}

			if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name})); diff != "" {
				t.Errorf("ClusterQueue pending workloads reported (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(map[string]float64{}, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": lq.Name, "namespace": lq.Namespace})); diff != "" {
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
