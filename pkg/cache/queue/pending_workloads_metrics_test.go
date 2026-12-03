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
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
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

			checkMetrics := func(phase string, gauge prometheus.Collector, filter map[string]string, status string, want float64) {
				t.Helper()
				filter["status"] = status
				if tc.customLabelsEnabled {
					filter["custom_team"] = "a"
				}
				var got []float64
				for _, point := range testingmetrics.CollectFilteredGaugeVec(gauge, filter) {
					got = append(got, point.Value)
				}
				if diff := cmp.Diff([]float64{want}, got); diff != "" {
					t.Errorf("[%s] %s metrics (-want,+got):\n%s", phase, status, diff)
				}
			}
			cqFilter := func() map[string]string { return map[string]string{"cluster_queue": cq.Name} }
			lqFilter := func() map[string]string { return map[string]string{"name": lq.Name, "namespace": lq.Namespace} }

			checkMetrics("ClusterQueue", metrics.PendingWorkloads, cqFilter(), metrics.PendingStatusActive, tc.want)
			checkMetrics("LocalQueue", metrics.LocalQueuePendingWorkloads, lqFilter(), metrics.PendingStatusActive, tc.want)

			// Without the ClusterQueue, the LocalQueue metric counts the LocalQueue items.
			m.DeleteClusterQueue(log, cq)
			checkMetrics("LocalQueue after DeleteClusterQueue", metrics.LocalQueuePendingWorkloads, lqFilter(), metrics.PendingStatusInadmissible, tc.want)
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
	makeVariant := func(name, team string) *kueue.Workload {
		return utiltestingapi.MakeWorkload(name, "ns").
			Queue("lq").
			Label("team", team).
			ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
			Request(corev1.ResourceCPU, "1").
			Obj()
	}
	addOrUpdate := func(wl *kueue.Workload) {
		t.Helper()
		if err := m.AddOrUpdateWorkload(ctx, log, wl); err != nil {
			t.Fatal(err)
		}
	}
	// checkMetrics checks every series of both gauges, keyed by status and team label.
	checkMetrics := func(phase string, want map[string]float64) {
		t.Helper()
		for gaugeName, tc := range map[string]struct {
			gauge  prometheus.Collector
			filter map[string]string
		}{
			"ClusterQueue": {metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name}},
			"LocalQueue":   {metrics.LocalQueuePendingWorkloads, map[string]string{"name": lq.Name, "namespace": lq.Namespace}},
		} {
			got := make(map[string]float64)
			for _, point := range testingmetrics.CollectFilteredGaugeVec(tc.gauge, tc.filter) {
				got[point.Labels["status"]+"/"+point.Labels["custom_team"]] = point.Value
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("[%s] %s pending workload series (-want,+got):\n%s", phase, gaugeName, diff)
			}
		}
	}

	addOrUpdate(makeVariant("parent-0", "a"))
	addOrUpdate(makeVariant("parent-1", "b"))
	// Without the Parent Workload, the Parent counts under the smallest label set of its Variants.
	checkMetrics("two labels", map[string]float64{"active/a": 1})

	addOrUpdate(makeVariant("parent-1", "a"))
	checkMetrics("after label update", map[string]float64{"active/a": 1})

	m.DeleteWorkload(log, workload.NewReference("ns", "parent-0"))
	checkMetrics("after deleting one Variant", map[string]float64{"active/a": 1})

	m.DeleteWorkload(log, workload.NewReference("ns", "parent-1"))
	checkMetrics("after deleting the last Variant", map[string]float64{})
}

// parentLabelsMetricsTest runs a queue Manager with one ClusterQueue, one LocalQueue and Workload custom labels, for the pending metrics of ConcurrentAdmission Parents.
type parentLabelsMetricsTest struct {
	t   *testing.T
	ctx context.Context
	log logr.Logger
	m   *Manager
	cq  *kueue.ClusterQueue
	lq  *kueue.LocalQueue
}

// newParentLabelsMetricsTest configures the Workload custom label "team", or labels when given.
func newParentLabelsMetricsTest(t *testing.T, labels ...config.ControllerMetricsCustomLabel) *parentLabelsMetricsTest {
	t.Helper()
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	if len(labels) == 0 {
		labels = []config.ControllerMetricsCustomLabel{
			utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
		}
	}
	customLabels := metrics.NewCustomLabels(labels)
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
	return &parentLabelsMetricsTest{t: t, ctx: ctx, log: log, m: m, cq: cq, lq: lq}
}

func (*parentLabelsMetricsTest) makeParent(queueName, team string) *kueue.Workload {
	return utiltestingapi.MakeWorkload("parent", "ns").
		Queue(kueue.LocalQueueName(queueName)).
		Label("team", team).
		Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1").
		Obj()
}

func (*parentLabelsMetricsTest) makeVariant(name, team string, created time.Time) *kueue.Workload {
	return utiltestingapi.MakeWorkload(name, "ns").
		Queue("lq").
		Label("team", team).
		Creation(created).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1").
		Obj()
}

func (f *parentLabelsMetricsTest) addOrUpdate(wl *kueue.Workload) {
	f.t.Helper()
	if err := f.m.AddOrUpdateWorkload(f.ctx, f.log, wl); err != nil {
		f.t.Fatal(err)
	}
}

// checkMetrics checks every series of both gauges, and that the series of each status add up to the total of that status.
func (f *parentLabelsMetricsTest) checkMetrics(phase string, want map[string]float64) {
	f.t.Helper()
	cqImpl := f.m.getClusterQueueLockless(kueue.ClusterQueueReference(f.cq.Name))
	for gaugeName, tc := range map[string]struct {
		gauge   prometheus.Collector
		filter  map[string]string
		pending func() (int, int)
	}{
		"ClusterQueue": {metrics.PendingWorkloads, map[string]string{"cluster_queue": f.cq.Name}, cqImpl.Pending},
		"LocalQueue": {metrics.LocalQueuePendingWorkloads, map[string]string{"name": f.lq.Name, "namespace": f.lq.Namespace}, func() (int, int) {
			return cqImpl.PendingInLocalQueue(utilqueue.Key(f.lq))
		}},
	} {
		got := make(map[string]float64)
		sums := make(map[string]float64)
		for _, point := range testingmetrics.CollectFilteredGaugeVec(tc.gauge, tc.filter) {
			got[point.Labels["status"]+"/"+point.Labels["custom_team"]] = point.Value
			sums[point.Labels["status"]] += point.Value
		}
		if diff := cmp.Diff(want, got); diff != "" {
			f.t.Errorf("[%s] %s pending workload series (-want,+got):\n%s", phase, gaugeName, diff)
		}
		active, inadmissible := tc.pending()
		wantSums := []float64{float64(active), float64(inadmissible)}
		gotSums := []float64{sums[metrics.PendingStatusActive], sums[metrics.PendingStatusInadmissible]}
		if diff := cmp.Diff(wantSums, gotSums); diff != "" {
			f.t.Errorf("[%s] %s series sums differ from the totals (-want,+got):\n%s", phase, gaugeName, diff)
		}
	}
}

// A Parent counts once under the label values of the Parent Workload, so the per-label series add up to the totals.
func TestPendingWorkloadsMetricsCountParentUnderItsLabels(t *testing.T) {
	f := newParentLabelsMetricsTest(t)
	ctx, log, m := f.ctx, f.log, f.m
	makeParent, makeVariant, addOrUpdate, checkMetrics := f.makeParent, f.makeVariant, f.addOrUpdate, f.checkMetrics
	now := time.Now()

	// The Parent carries a label value that none of its Variants carry.
	m.UpdateConcurrentAdmissionParentLabels(makeParent("lq", "c"))
	addOrUpdate(makeVariant("parent-0", "a", now))
	addOrUpdate(makeVariant("parent-1", "b", now.Add(time.Second)))
	checkMetrics("mixed labels", map[string]float64{"active/c": 1})

	// The scheduler checks out the oldest Variant, and then admits it while the other one stays pending.
	if diff := cmp.Diff([]string{"parent-0"}, headNames(m.Heads(ctx))); diff != "" {
		t.Fatalf("Heads (-want,+got):\n%s", diff)
	}
	checkMetrics("one Variant inflight", map[string]float64{"active/c": 1})
	m.DeleteWorkload(log, workload.NewReference("ns", "parent-0"))
	checkMetrics("one Variant admitted", map[string]float64{"active/c": 1})

	addOrUpdate(makeVariant("parent-2", "a", now.Add(2*time.Second)))
	m.DeleteWorkload(log, workload.NewReference("ns", "parent-1"))
	checkMetrics("one Variant deleted", map[string]float64{"active/c": 1})

	// A label change on the Parent moves its count, and clears the series of the old value.
	m.UpdateConcurrentAdmissionParentLabels(makeParent("lq", "b"))
	checkMetrics("Parent label changed", map[string]float64{"active/b": 1})

	// The queues that hold the Variants report the change, also after the Parent moved to another LocalQueue.
	m.UpdateConcurrentAdmissionParentLabels(makeParent("other-lq", "a"))
	checkMetrics("Parent label changed in another LocalQueue", map[string]float64{"active/a": 1})

	// Concurrent label updates of the Parent and its Variants settle on the last labels of the Parent.
	var wg sync.WaitGroup
	for i, team := range []string{"a", "b", "b"} {
		name := fmt.Sprintf("parent-%d", i+2)
		wg.Go(func() {
			for _, flip := range []string{"c", "a", "b", team} {
				if err := m.AddOrUpdateWorkload(ctx, log, makeVariant(name, flip, now.Add(time.Duration(i+2)*time.Second))); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Go(func() {
		for _, team := range []string{"a", "b", "c"} {
			m.UpdateConcurrentAdmissionParentLabels(makeParent("lq", team))
		}
	})
	wg.Wait()
	checkMetrics("after concurrent updates", map[string]float64{"active/c": 1})

	// Without the Parent Workload, the Parent counts under the smallest label set of its Variants.
	m.DeleteAndForgetWorkload(log, workload.NewReference("ns", "parent"))
	checkMetrics("Parent unknown", map[string]float64{"active/a": 1})

	for i := range 3 {
		m.DeleteWorkload(log, workload.NewReference("ns", fmt.Sprintf("parent-%d", i+2)))
	}
	checkMetrics("all Variants deleted", map[string]float64{})
}

// Without the Parent Workload, the Parent moves to the smallest label set that its pending Variants still carry.
func TestPendingWorkloadsMetricsUnknownParentAfterDeletingSmallestLabel(t *testing.T) {
	for _, status := range []string{metrics.PendingStatusActive, metrics.PendingStatusInadmissible} {
		t.Run(status, func(t *testing.T) {
			f := newParentLabelsMetricsTest(t)
			now := time.Now()
			f.addOrUpdate(f.makeVariant("parent-0", "a", now))
			f.addOrUpdate(f.makeVariant("parent-1", "b", now.Add(time.Second)))
			if status == metrics.PendingStatusInadmissible {
				// The fake client holds no Workloads, so requeue on the ClusterQueue directly and report as the Manager does.
				cqRef := kueue.ClusterQueueReference(f.cq.Name)
				cqImpl := f.m.getClusterQueueLockless(cqRef)
				for range 2 {
					cqImpl.requeueIfNotPresent(f.log, cqImpl.Pop(), false, RequeueReasonGeneric, "")
				}
				reportPendingWorkloads(f.m, cqRef)
			}
			f.checkMetrics("two labels", map[string]float64{status + "/a": 1})

			f.m.DeleteWorkload(f.log, workload.NewReference("ns", "parent-0"))
			f.checkMetrics("after deleting the Variant with the smallest label", map[string]float64{status + "/b": 1})
		})
	}
}

// The queues that count a Parent also refresh its series when all its Variants are inflight.
func TestPendingWorkloadsMetricsParentWithOnlyInflightVariants(t *testing.T) {
	f := newParentLabelsMetricsTest(t)
	f.m.UpdateConcurrentAdmissionParentLabels(f.makeParent("lq", "c"))
	f.addOrUpdate(f.makeVariant("parent-0", "a", time.Now()))
	f.checkMetrics("one Variant pending", map[string]float64{"active/c": 1})

	// The scheduler checks out the last Variant, so the LocalQueue no longer holds it, while it still counts as pending.
	if diff := cmp.Diff([]string{"parent-0"}, headNames(f.m.Heads(f.ctx))); diff != "" {
		t.Fatalf("Heads (-want,+got):\n%s", diff)
	}
	f.checkMetrics("the Variant inflight", map[string]float64{"active/c": 1})

	f.m.UpdateConcurrentAdmissionParentLabels(f.makeParent("lq", "b"))
	f.checkMetrics("Parent label changed", map[string]float64{"active/b": 1})

	// Without the Parent Workload, the Parent counts under the label set of its inflight Variant.
	f.m.DeleteAndForgetWorkload(f.log, workload.NewReference("ns", "parent"))
	f.checkMetrics("Parent deleted", map[string]float64{"active/a": 1})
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
			pick := func(values []string) string { return values[rng.IntN(len(values))] }
			now := time.Now()

			for step := range 300 {
				parent := pick(parentNames)
				variant := fmt.Sprintf("%s-%d", parent, rng.IntN(3))
				var op string
				switch rng.IntN(10) {
				case 0, 1:
					// A new request also moves an inadmissible Variant back to the heap.
					op = "add or update " + variant
					wl := utiltestingapi.MakeWorkload(variant, "ns").
						Queue(kueue.LocalQueueName(pick(lqNames))).
						Label("team", pick(teams)).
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
					team := pick(teams)
					op = "label Parent " + parent + " with team " + team
					m.UpdateConcurrentAdmissionParentLabels(utiltestingapi.MakeWorkload(parent, "ns").
						Queue(kueue.LocalQueueName(pick(lqNames))).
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

				wantActive, wantInadmissible := walkPendingBreakdown(cq, m.parentLabels)
				gotActive, gotInadmissible := cq.PendingBreakdown()
				checkBreakdown(t, phase+", ClusterQueue", wantActive, wantInadmissible, gotActive, gotInadmissible)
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
				got := make(map[string]float64)
				for _, point := range testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{"cluster_queue": cqAPI.Name}) {
					got[point.Labels["status"]+"/"+point.Labels["custom_team"]] = point.Value
				}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Fatalf("[%s] ClusterQueue pending workload series (-want,+got):\n%s", phase, diff)
				}
				for _, lq := range lqs {
					lqRef := utilqueue.Key(lq)
					wantActive, wantInadmissible := walkPendingBreakdownInLocalQueue(cq, lqRef, m.parentLabels)
					gotActive, gotInadmissible := cq.PendingBreakdownInLocalQueue(lqRef)
					checkBreakdown(t, phase+", LocalQueue "+lq.Name, wantActive, wantInadmissible, gotActive, gotInadmissible)
				}
			}
		})
	}
}

// walkPendingBreakdown computes the pending breakdown of cq by walking every Parent with pending Variants.
func walkPendingBreakdown(cq *ClusterQueue, parents *parentLabels) (*metrics.LabelValsTracker, *metrics.LabelValsTracker) {
	cq.rwm.RLock()
	defer cq.rwm.RUnlock()
	p, vp := cq.workloads, cq.workloads.variantParents
	active, inadmissible := p.pendingActive(), p.pendingInadmissible()
	subtractVariantExcess(active, inadmissible, vp.activeLabels, vp.inadmissibleLabels, vp.inflightLabels, parents)
	return active, inadmissible
}

// walkPendingBreakdownInLocalQueue computes the pending breakdown of the LocalQueue lqRef by walking every Parent with pending Variants.
func walkPendingBreakdownInLocalQueue(cq *ClusterQueue, lqRef utilqueue.LocalQueueReference, parents *parentLabels) (*metrics.LabelValsTracker, *metrics.LabelValsTracker) {
	c := cq.workloads.localQueueCounts
	active, inadmissible := metrics.Copy(c.active[lqRef]), metrics.Copy(c.inadmissible[lqRef])
	subtractVariantExcess(active, inadmissible, c.activeVariantLabels[lqRef], c.inadmissibleVariantLabels[lqRef], nil, parents)
	return active, inadmissible
}

func checkBreakdown(t *testing.T, phase string, wantActive, wantInadmissible, gotActive, gotInadmissible *metrics.LabelValsTracker) {
	t.Helper()
	if diff := cmp.Diff(nonZeroCounts(wantActive), nonZeroCounts(gotActive)); diff != "" {
		t.Fatalf("[%s] active breakdown (-walk,+running):\n%s", phase, diff)
	}
	if diff := cmp.Diff(nonZeroCounts(wantInadmissible), nonZeroCounts(gotInadmissible)); diff != "" {
		t.Fatalf("[%s] inadmissible breakdown (-walk,+running):\n%s", phase, diff)
	}
}

// BenchmarkPendingBreakdown measures one read of the labelled pending counts of a ClusterQueue and of its LocalQueue.
// Each Parent has three pending Variants and its own Parent Workload labels.
// The "noVariants" cases hold the same number of plain workloads instead.
func BenchmarkPendingBreakdown(b *testing.B) {
	for _, parents := range []int{10, 100, 1000} {
		for _, variants := range []bool{true, false} {
			name := fmt.Sprintf("parents=%d", parents)
			if !variants {
				name = fmt.Sprintf("noVariants/workloads=%d", parents*3)
			}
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
				for p := range parents {
					parentName := fmt.Sprintf("parent-%d", p)
					if variants {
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
						if variants {
							wl = wl.ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parentName, parentName+"-uid")
						}
						if err := m.AddOrUpdateWorkload(ctx, log, wl.Obj()); err != nil {
							b.Fatal(err)
						}
					}
				}
				cqImpl := m.getClusterQueueLockless(kueue.ClusterQueueReference(cq.Name))
				lqRef := utilqueue.Key(lq)
				wantActive := parents * 3
				if variants {
					wantActive = parents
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
}

// headNames returns the names of the heads.
func headNames(heads []Head) []string {
	names := make([]string, 0, len(heads))
	for _, head := range heads {
		names = append(names, head.Obj.Name)
	}
	return names
}

// pendingSeries returns the pending workload series of gauge that match filter, keyed by status and team label.
func pendingSeries(gauge prometheus.Collector, filter map[string]string) map[string]float64 {
	got := make(map[string]float64)
	for _, point := range testingmetrics.CollectFilteredGaugeVec(gauge, filter) {
		got[point.Labels["status"]+"/"+point.Labels["custom_team"]] = point.Value
	}
	return got
}

// Without its ClusterQueue, a LocalQueue counts a Parent under the label values of the Parent Workload, and follows their changes and removal.
func TestPendingWorkloadsMetricsParentLabelsWithoutClusterQueue(t *testing.T) {
	f := newParentLabelsMetricsTest(t)
	now := time.Now()
	lqFilter := map[string]string{"name": f.lq.Name, "namespace": f.lq.Namespace}
	checkLocalQueueMetrics := func(phase string, want map[string]float64) {
		t.Helper()
		if diff := cmp.Diff(want, pendingSeries(metrics.LocalQueuePendingWorkloads, lqFilter)); diff != "" {
			t.Errorf("[%s] LocalQueue pending workload series (-want,+got):\n%s", phase, diff)
		}
	}

	f.m.UpdateConcurrentAdmissionParentLabels(f.makeParent("lq", "c"))
	f.addOrUpdate(f.makeVariant("parent-0", "a", now))
	f.addOrUpdate(f.makeVariant("parent-1", "b", now.Add(time.Second)))
	f.m.DeleteClusterQueue(f.log, f.cq)
	checkLocalQueueMetrics("ClusterQueue deleted", map[string]float64{"inadmissible/c": 1})

	f.m.UpdateConcurrentAdmissionParentLabels(f.makeParent("lq", "b"))
	checkLocalQueueMetrics("Parent label changed", map[string]float64{"inadmissible/b": 1})

	// Without the Parent Workload, the Parent counts under the smallest label set of its Variants.
	f.m.DeleteAndForgetWorkload(f.log, workload.NewReference("ns", "parent"))
	checkLocalQueueMetrics("Parent deleted", map[string]float64{"inadmissible/a": 1})
}

// The Parent label updates and deletions that change nothing neither record label values nor report the pending workloads.
func TestUpdateConcurrentAdmissionParentLabelsSkipsUnchangedState(t *testing.T) {
	parentKey := workload.NewReference("ns", "parent")
	cases := map[string]struct {
		// labels replace the Workload custom label "team" when given.
		labels []config.ControllerMetricsCustomLabel
		// setup runs after the Parent "parent" with label "c" got a pending Variant with label "a" in "lq".
		setup func(f *parentLabelsMetricsTest)
		act   func(f *parentLabelsMetricsTest)
		// wantParents are the Parents with recorded label values after act.
		wantParents []workload.Reference
	}{
		"ConcurrentAdmission disabled": {
			setup: func(f *parentLabelsMetricsTest) {
				features.SetFeatureGateDuringTest(f.t, features.ConcurrentAdmission, false)
			},
			act: func(f *parentLabelsMetricsTest) {
				f.m.UpdateConcurrentAdmissionParentLabels(f.makeParent("lq", "b"))
			},
		},
		"not a Parent": {
			act: func(f *parentLabelsMetricsTest) {
				f.m.UpdateConcurrentAdmissionParentLabels(f.makeVariant("parent-0", "b", time.Now()))
			},
		},
		"no Workload custom labels": {
			labels: []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindLocalQueue).Obj(),
			},
			act: func(f *parentLabelsMetricsTest) {
				f.m.UpdateConcurrentAdmissionParentLabels(f.makeParent("lq", "b"))
			},
		},
		"unchanged labels": {
			setup: func(f *parentLabelsMetricsTest) {
				f.m.UpdateConcurrentAdmissionParentLabels(f.makeParent("lq", "c"))
			},
			act: func(f *parentLabelsMetricsTest) {
				f.m.UpdateConcurrentAdmissionParentLabels(f.makeParent("lq", "c"))
			},
			wantParents: []workload.Reference{parentKey},
		},
		"unknown Parent deleted": {
			act: func(f *parentLabelsMetricsTest) {
				f.m.DeleteAndForgetWorkload(f.log, parentKey)
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newParentLabelsMetricsTest(t, tc.labels...)
			if tc.setup != nil {
				tc.setup(f)
			}
			f.addOrUpdate(f.makeVariant("parent-0", "a", time.Now()))
			// Clear the series, so that any report while acting shows up again.
			metrics.PendingWorkloads.DeletePartialMatch(prometheus.Labels{"cluster_queue": f.cq.Name})
			metrics.ClearLocalQueuePendingWorkloadsSeries(metrics.LocalQueueReference{Name: kueue.LocalQueueName(f.lq.Name), Namespace: f.lq.Namespace})

			tc.act(f)

			for gaugeName, series := range map[string]map[string]float64{
				"ClusterQueue": pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": f.cq.Name}),
				"LocalQueue":   pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": f.lq.Name, "namespace": f.lq.Namespace}),
			} {
				if diff := cmp.Diff(map[string]float64{}, series); diff != "" {
					t.Errorf("%s pending workloads reported (-want,+got):\n%s", gaugeName, diff)
				}
			}
			gotParents := slices.Sorted(maps.Keys(f.m.parentLabels.byParent))
			if diff := cmp.Diff(tc.wantParents, gotParents, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Parents with recorded labels (-want,+got):\n%s", diff)
			}
		})
	}
}

// A label change of a Parent reports only the queues that count a pending Variant of it.
func TestUpdateConcurrentAdmissionParentLabelsSkipsOtherQueues(t *testing.T) {
	f := newParentLabelsMetricsTest(t)
	otherCQ := utiltestingapi.MakeClusterQueue("other-cq").Obj()
	otherLQ := utiltestingapi.MakeLocalQueue("other-lq", "ns").ClusterQueue(otherCQ.Name).Obj()
	if err := f.m.AddClusterQueue(f.ctx, otherCQ); err != nil {
		t.Fatal(err)
	}
	if err := f.m.AddLocalQueue(f.ctx, otherLQ); err != nil {
		t.Fatal(err)
	}
	f.m.UpdateConcurrentAdmissionParentLabels(f.makeParent("lq", "c"))
	f.addOrUpdate(f.makeVariant("parent-0", "a", time.Now()))
	other := f.makeVariant("other-0", "a", time.Now())
	other.Spec.QueueName = kueue.LocalQueueName(otherLQ.Name)
	other.OwnerReferences[0].Name = "other"
	other.OwnerReferences[0].UID = "other-uid"
	f.addOrUpdate(other)
	// Clear the series of the other queues, so that any report of them shows up again.
	metrics.PendingWorkloads.DeletePartialMatch(prometheus.Labels{"cluster_queue": otherCQ.Name})
	metrics.ClearLocalQueuePendingWorkloadsSeries(metrics.LocalQueueReference{Name: kueue.LocalQueueName(otherLQ.Name), Namespace: otherLQ.Namespace})

	f.m.UpdateConcurrentAdmissionParentLabels(f.makeParent("lq", "b"))
	f.checkMetrics("Parent label changed", map[string]float64{"active/b": 1})
	for gaugeName, series := range map[string]map[string]float64{
		"ClusterQueue": pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": otherCQ.Name}),
		"LocalQueue":   pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": otherLQ.Name, "namespace": otherLQ.Namespace}),
	} {
		if diff := cmp.Diff(map[string]float64{}, series); diff != "" {
			t.Errorf("Other %s pending workloads reported (-want,+got):\n%s", gaugeName, diff)
		}
	}
}
