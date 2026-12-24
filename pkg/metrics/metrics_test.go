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

package metrics

import (
	"math"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/version"
)

func expectFilteredMetricsCount(t *testing.T, vec prometheus.Collector, count int, kvs ...string) {
	labels := prometheus.Labels{}
	for i := range len(kvs) / 2 {
		labels[kvs[i*2]] = kvs[i*2+1]
	}
	all := metrics.CollectFilteredGaugeVec(vec, labels)
	if len(all) != count {
		t.Helper()
		t.Errorf("Expecting %d metrics got %d, matching labels %v", count, len(all), kvs)
	}
}

func expectHistogramSampleSum(t *testing.T, vec *prometheus.HistogramVec, expected float64, labels ...string) {
	t.Helper()
	observer, err := vec.GetMetricWithLabelValues(labels...)
	if err != nil {
		t.Fatalf("Error getting metric for labels %v: %v", labels, err)
	}
	var dto dto.Metric

	if err := observer.(prometheus.Metric).Write(&dto); err != nil {
		t.Fatalf("Error writing metric: %v", err)
	}

	if dto.Histogram == nil {
		t.Fatalf("Expected histogram metric for labels %v", labels)
	}

	if got := dto.GetHistogram().GetSampleSum(); got != expected {
		t.Errorf("got %v want %v", got, expected)
	}
}

func TestRecordPodSchedulingGateRemovalSeconds(t *testing.T) {
	// The recorded values must match the vector, which the custom label widens when the gate is on.
	cases := map[string]struct {
		gate       bool
		entries    []configapi.ControllerMetricsCustomLabel
		stored     map[string]string
		wantCustom []string
	}{
		"custom metric labels disabled": {
			entries: []configapi.ControllerMetricsCustomLabel{{Name: "team"}},
		},
		// Gate on, no entries: the store is still nil.
		"enabled with none configured": {gate: true},
		"cluster queue without a stored value": {
			gate:       true,
			entries:    []configapi.ControllerMetricsCustomLabel{{Name: "team"}},
			wantCustom: []string{"custom_team", ""},
		},
		"cluster queue with a stored value": {
			gate:       true,
			entries:    []configapi.ControllerMetricsCustomLabel{{Name: "team"}},
			stored:     map[string]string{"team": "red"},
			wantCustom: []string{"custom_team", "red"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.CustomMetricLabels, tc.gate)
			cl := NewCustomLabels(tc.entries)
			// cl is nil when the gate is off.
			InitMetricVectors(cl)
			t.Cleanup(func() { InitMetricVectors(nil) })
			if tc.stored != nil {
				cl.CQStore("cq", tc.stored, nil)
			}
			RecordPodSchedulingGateRemovalSeconds("wl", "cq", false, time.Second, cl.CQGet("cq"), nil)
			if got := testutil.CollectAndCount(PodSchedulingGateRemovalSeconds); got != 1 {
				t.Fatalf("recorded metrics = %d, want 1", got)
			}
			expectFilteredMetricsCount(t, PodSchedulingGateRemovalSeconds, 1,
				append([]string{
					"name", "wl",
					"cluster_queue", "cq",
					"is_group", "false",
				}, tc.wantCustom...)...,
			)
		})
	}
}

func TestGenerateExponentialBuckets(t *testing.T) {
	expect := []float64{1, 2.5, 5, 10, 20, 40, 80, 160, 320, 640, 1280, 2560, 5120, 10240}
	result := generateExponentialBuckets(14)
	if diff := cmp.Diff(result, expect); len(diff) != 0 {
		t.Errorf("Unexpected buckets (-want,+got):\n%s", diff)
	}
}

func TestReportAndCleanupClusterQueuePendingResources(t *testing.T) {
	const cqName = "cq-pending"

	ReportClusterQueueResourcePending(cqName, "cpu", 4, nil, nil)
	ReportClusterQueueResourcePending(cqName, "memory", 8589934592, nil, nil)

	expectFilteredMetricsCount(t, ClusterQueueResourcePending, 2, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourcePending, 1, "cluster_queue", cqName, "resource", "cpu")
	expectFilteredMetricsCount(t, ClusterQueueResourcePending, 1, "cluster_queue", cqName, "resource", "memory")

	ClearClusterQueueResourcePendingMetrics(cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourcePending, 0, "cluster_queue", cqName)

	// Verify ClearClusterQueueMetrics (gaugeCleanupScopeClusterQueue) also clears it.
	ReportClusterQueueResourcePending(cqName, "cpu", 2, nil, nil)
	expectFilteredMetricsCount(t, ClusterQueueResourcePending, 1, "cluster_queue", cqName)
	ClearClusterQueueMetrics(cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourcePending, 0, "cluster_queue", cqName)
}

func TestReportAndCleanupPendingSchedulingHashes(t *testing.T) {
	const cqName = "cq-pending-hashes"

	ReportPendingSchedulingHashes(cqName, 3, 1, nil, nil)

	expectFilteredMetricsCount(t, PendingSchedulingHashes, 2, "cluster_queue", cqName)
	gotActive := testutil.ToFloat64(PendingSchedulingHashes.WithLabelValues(cqName, PendingStatusActive, roletracker.RoleStandalone))
	if gotActive != 3 {
		t.Fatalf("PendingSchedulingHashes active = %v, want 3", gotActive)
	}
	gotInadmissible := testutil.ToFloat64(PendingSchedulingHashes.WithLabelValues(cqName, PendingStatusInadmissible, roletracker.RoleStandalone))
	if gotInadmissible != 1 {
		t.Fatalf("PendingSchedulingHashes inadmissible = %v, want 1", gotInadmissible)
	}

	ClearClusterQueueMetrics(cqName)
	expectFilteredMetricsCount(t, PendingSchedulingHashes, 0, "cluster_queue", cqName)
}

func TestReportPendingSchedulingHashesFeatureGateDisabled(t *testing.T) {
	const cqName = "cq-pending-hashes-gated"

	features.SetFeatureGateDuringTest(t, features.SchedulingEquivalenceHashing, false)

	ReportPendingSchedulingHashes(cqName, 3, 1, nil, nil)

	expectFilteredMetricsCount(t, PendingSchedulingHashes, 0, "cluster_queue", cqName)
}

func TestReportAndCleanupClusterQueueMetrics(t *testing.T) {
	ReportClusterQueueQuotas("cohort", "queue", "flavor", "res", 5, 10, 3, nil, nil)
	ReportClusterQueueQuotas("cohort", "queue", "flavor2", "res", 1, 2, 1, nil, nil)

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 2, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceBorrowingLimit, 2, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceLendingLimit, 2, "cluster_queue", "queue")

	ReportClusterQueueResourceReservations("cohort", "queue", "flavor", "res", 7, nil, nil)
	ReportClusterQueueResourceReservations("cohort", "queue", "flavor2", "res", 3, nil, nil)

	ReportClusterQueueResourceUsage("cohort", "queue", "flavor", "res", 7, nil, nil)
	ReportClusterQueueResourceUsage("cohort", "queue", "flavor2", "res", 3, nil, nil)

	expectFilteredMetricsCount(t, ClusterQueueResourceReservations, 2, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceUsage, 2, "cluster_queue", "queue")

	ClearClusterQueueResourceMetrics("queue")

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 0, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceBorrowingLimit, 0, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceLendingLimit, 0, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceReservations, 0, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceUsage, 0, "cluster_queue", "queue")
}

func TestReportAndCleanupClusterQueueQuotas(t *testing.T) {
	const cqName = "queue"

	entries := []struct {
		flavor    string
		resource  string
		nominal   float64
		borrowing float64
		lending   float64
	}{
		{flavor: "flavor", resource: "res", nominal: 5, borrowing: 10, lending: 3},
		{flavor: "flavor", resource: "res2", nominal: 5, borrowing: 10, lending: 3},
		{flavor: "flavor2", resource: "res", nominal: 1, borrowing: 2, lending: 1},
		{flavor: "flavor2", resource: "res2", nominal: 1, borrowing: 2, lending: 1},
	}

	for _, entry := range entries {
		ReportClusterQueueQuotas("cohort", cqName, entry.flavor, entry.resource, entry.nominal, entry.borrowing, entry.lending, nil, nil)
	}

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, len(entries), "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceBorrowingLimit, len(entries), "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceLendingLimit, len(entries), "cluster_queue", cqName)

	got := metrics.CollectFilteredGaugeVec(ClusterQueueResourceBorrowingLimit, prometheus.Labels{
		"cluster_queue": cqName,
		"flavor":        "flavor",
		"resource":      "res",
	})
	if len(got) != 1 {
		t.Fatalf("expected 1 borrowing-limit metric, got %d", len(got))
	}
	if got[0].Value != 10 {
		t.Fatalf("unexpected borrowing-limit metric value: got %v, want 10", got[0].Value)
	}

	// drop flavor2
	ClearClusterQueueResourceQuotas(cqName, "flavor2", "")

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 2, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceBorrowingLimit, 2, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceLendingLimit, 2, "cluster_queue", cqName)

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 0, "cluster_queue", cqName, "flavor", "flavor2")
	expectFilteredMetricsCount(t, ClusterQueueResourceBorrowingLimit, 0, "cluster_queue", cqName, "flavor", "flavor2")
	expectFilteredMetricsCount(t, ClusterQueueResourceLendingLimit, 0, "cluster_queue", cqName, "flavor", "flavor2")

	// drop res2
	ClearClusterQueueResourceQuotas(cqName, "flavor", "res2")

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceBorrowingLimit, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceLendingLimit, 1, "cluster_queue", cqName)

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 0, "cluster_queue", cqName, "flavor", "flavor", "resource", "res2")
	expectFilteredMetricsCount(t, ClusterQueueResourceBorrowingLimit, 0, "cluster_queue", cqName, "flavor", "flavor", "resource", "res2")
	expectFilteredMetricsCount(t, ClusterQueueResourceLendingLimit, 0, "cluster_queue", cqName, "flavor", "flavor", "resource", "res2")

	ClearClusterQueueResourceMetrics(cqName)
}

func TestReportClusterQueueQuotasUnlimitedBorrowing(t *testing.T) {
	const cqName = "queue-unlimited-borrowing"

	ReportClusterQueueQuotas("cohort", cqName, "flavor", "res", 5, math.Inf(1), 3, nil, nil)

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceBorrowingLimit, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceLendingLimit, 1, "cluster_queue", cqName)

	got := metrics.CollectFilteredGaugeVec(ClusterQueueResourceBorrowingLimit, prometheus.Labels{
		"cluster_queue": cqName,
		"flavor":        "flavor",
		"resource":      "res",
	})
	if len(got) != 1 {
		t.Fatalf("expected 1 borrowing-limit metric, got %d", len(got))
	}
	if !math.IsInf(got[0].Value, 1) {
		t.Fatalf("expected borrowing-limit metric to be +Inf for unlimited borrowing, got %v", got[0].Value)
	}

	ClearClusterQueueResourceMetrics(cqName)
}

func TestReportAndCleanupClusterQueueUsage(t *testing.T) {
	ReportClusterQueueResourceReservations("cohort", "queue", "flavor", "res", 5, nil, nil)
	ReportClusterQueueResourceReservations("cohort", "queue", "flavor", "res2", 5, nil, nil)
	ReportClusterQueueResourceReservations("cohort", "queue", "flavor2", "res", 1, nil, nil)
	ReportClusterQueueResourceReservations("cohort", "queue", "flavor2", "res2", 1, nil, nil)

	expectFilteredMetricsCount(t, ClusterQueueResourceReservations, 4, "cluster_queue", "queue")

	// drop flavor2
	ClearClusterQueueResourceReservations("queue", "flavor2", "")

	expectFilteredMetricsCount(t, ClusterQueueResourceReservations, 2, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceReservations, 0, "cluster_queue", "queue", "flavor", "flavor2")

	// drop res2
	ClearClusterQueueResourceReservations("queue", "flavor", "res2")

	expectFilteredMetricsCount(t, ClusterQueueResourceReservations, 1, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceReservations, 0, "cluster_queue", "queue", "flavor", "flavor", "resource", "res2")

	ReportClusterQueueResourceUsage("cohort", "queue", "flavor", "res", 5, nil, nil)
	ReportClusterQueueResourceUsage("cohort", "queue", "flavor", "res2", 5, nil, nil)
	ReportClusterQueueResourceUsage("cohort", "queue", "flavor2", "res", 1, nil, nil)
	ReportClusterQueueResourceUsage("cohort", "queue", "flavor2", "res2", 1, nil, nil)

	expectFilteredMetricsCount(t, ClusterQueueResourceUsage, 4, "cluster_queue", "queue")

	// drop flavor2
	ClearClusterQueueResourceUsage("queue", "flavor2", "")

	expectFilteredMetricsCount(t, ClusterQueueResourceUsage, 2, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceUsage, 0, "cluster_queue", "queue", "flavor", "flavor2")

	// drop res2
	ClearClusterQueueResourceUsage("queue", "flavor", "res2")

	expectFilteredMetricsCount(t, ClusterQueueResourceUsage, 1, "cluster_queue", "queue")
	expectFilteredMetricsCount(t, ClusterQueueResourceUsage, 0, "cluster_queue", "queue", "flavor", "flavor", "resource", "res2")
}

func TestReportMultiKueueWorkloadDispatched(t *testing.T) {
	leaderTracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)

	ReportMultiKueueWorkloadDispatched("dispatch-cq1", "dispatch-worker1", leaderTracker)
	ReportMultiKueueWorkloadDispatched("dispatch-cq1", "dispatch-worker1", leaderTracker)
	ReportMultiKueueWorkloadDispatched("dispatch-cq1", "dispatch-worker2", leaderTracker)

	if got := testutil.ToFloat64(MultiKueueWorkloadsDispatchedTotal.WithLabelValues("dispatch-cq1", "dispatch-worker1", roletracker.RoleLeader)); got != 2 {
		t.Errorf("expected 2 dispatched workloads for dispatch-worker1, got %v", got)
	}
	if got := testutil.ToFloat64(MultiKueueWorkloadsDispatchedTotal.WithLabelValues("dispatch-cq1", "dispatch-worker2", roletracker.RoleLeader)); got != 1 {
		t.Errorf("expected 1 dispatched workload for dispatch-worker2, got %v", got)
	}

	// A nil tracker must be reported as standalone and not panic.
	ReportMultiKueueWorkloadDispatched("dispatch-cq2", "dispatch-worker3", nil)
	if got := testutil.ToFloat64(MultiKueueWorkloadsDispatchedTotal.WithLabelValues("dispatch-cq2", "dispatch-worker3", roletracker.RoleStandalone)); got != 1 {
		t.Errorf("expected 1 dispatched workload for dispatch-worker3 with standalone role, got %v", got)
	}
}

func TestReportMultiKueueWorkloadAdmitted(t *testing.T) {
	leaderTracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)

	ReportMultiKueueWorkloadAdmitted("admit-cq1", "admit-worker1", leaderTracker)
	ReportMultiKueueWorkloadAdmitted("admit-cq1", "admit-worker1", leaderTracker)
	ReportMultiKueueWorkloadAdmitted("admit-cq1", "admit-worker2", leaderTracker)

	if got := testutil.ToFloat64(MultiKueueWorkloadsAdmittedTotal.WithLabelValues("admit-cq1", "admit-worker1", roletracker.RoleLeader)); got != 2 {
		t.Errorf("expected 2 admitted workloads for admit-worker1, got %v", got)
	}
	if got := testutil.ToFloat64(MultiKueueWorkloadsAdmittedTotal.WithLabelValues("admit-cq1", "admit-worker2", roletracker.RoleLeader)); got != 1 {
		t.Errorf("expected 1 admitted workload for admit-worker2, got %v", got)
	}

	// A nil tracker must be reported as standalone and not panic.
	ReportMultiKueueWorkloadAdmitted("admit-cq2", "admit-worker3", nil)
	if got := testutil.ToFloat64(MultiKueueWorkloadsAdmittedTotal.WithLabelValues("admit-cq2", "admit-worker3", roletracker.RoleStandalone)); got != 1 {
		t.Errorf("expected 1 admitted workload for admit-worker3 with standalone role, got %v", got)
	}
}

func TestClearMultiKueueClusterMetrics(t *testing.T) {
	tracker := roletracker.NewFakeRoleTracker(roletracker.RoleStandalone)
	counters := []*prometheus.CounterVec{MultiKueueWorkloadsDispatchedTotal, MultiKueueWorkloadsAdmittedTotal, MultiKueueWorkloadsEvictedTotal}
	for _, vec := range counters {
		vec.Reset()
		t.Cleanup(vec.Reset)
	}
	// worker1 is shared by cq1 and cq2.
	for _, s := range []struct {
		cq      kueue.ClusterQueueReference
		cluster string
	}{{"cq1", "worker1"}, {"cq2", "worker1"}, {"cq1", "worker2"}} {
		ReportMultiKueueWorkloadDispatched(s.cq, s.cluster, tracker)
		ReportMultiKueueWorkloadAdmitted(s.cq, s.cluster, tracker)
		ReportMultiKueueWorkloadEvicted(s.cq, s.cluster, kueue.WorkloadEvictedByPreemption, tracker)
	}

	ClearMultiKueueClusterMetrics("worker1")

	// worker1 series are gone, worker2 is untouched.
	for _, vec := range counters {
		expectFilteredMetricsCount(t, vec, 0, "cluster", "worker1")
		expectFilteredMetricsCount(t, vec, 1, "cluster", "worker2")
	}
}

func TestReportMultiKueueWorkloadEvicted(t *testing.T) {
	leaderTracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)

	ReportMultiKueueWorkloadEvicted("evict-cq1", "evict-worker1", kueue.WorkloadEvictedByPreemption, leaderTracker)
	ReportMultiKueueWorkloadEvicted("evict-cq1", "evict-worker1", kueue.WorkloadEvictedByPreemption, leaderTracker)
	ReportMultiKueueWorkloadEvicted("evict-cq1", "evict-worker1", kueue.WorkloadEvictedByPodsReadyTimeout, leaderTracker)

	if got := testutil.ToFloat64(MultiKueueWorkloadsEvictedTotal.WithLabelValues("evict-cq1", "evict-worker1", kueue.WorkloadEvictedByPreemption, roletracker.RoleLeader)); got != 2 {
		t.Errorf("expected 2 evictions by preemption for evict-worker1, got %v", got)
	}
	if got := testutil.ToFloat64(MultiKueueWorkloadsEvictedTotal.WithLabelValues("evict-cq1", "evict-worker1", kueue.WorkloadEvictedByPodsReadyTimeout, roletracker.RoleLeader)); got != 1 {
		t.Errorf("expected 1 eviction by PodsReadyTimeout for evict-worker1, got %v", got)
	}

	// A nil tracker must be reported as standalone and not panic.
	ReportMultiKueueWorkloadEvicted("evict-cq2", "evict-worker2", kueue.WorkloadEvictedByPreemption, nil)
	if got := testutil.ToFloat64(MultiKueueWorkloadsEvictedTotal.WithLabelValues("evict-cq2", "evict-worker2", kueue.WorkloadEvictedByPreemption, roletracker.RoleStandalone)); got != 1 {
		t.Errorf("expected 1 eviction for evict-worker2 with standalone role, got %v", got)
	}
}

func TestReportAndCleanupClusterQueueMultiKueueWorkloads(t *testing.T) {
	leaderTracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)
	followerTracker := roletracker.NewFakeRoleTracker(roletracker.RoleFollower)

	for _, tracker := range []*roletracker.RoleTracker{leaderTracker, followerTracker} {
		for _, cluster := range []string{"cleanup-worker1", "cleanup-worker2"} {
			ReportMultiKueueWorkloadDispatched("cleanup-cq1", cluster, tracker)
			ReportMultiKueueWorkloadAdmitted("cleanup-cq1", cluster, tracker)
			ReportMultiKueueWorkloadEvicted("cleanup-cq1", cluster, kueue.WorkloadEvictedByPreemption, tracker)
		}
		for _, dispatcher := range []string{"incremental", "all-at-once"} {
			ReportMultiKueueWorkloadNominationRounds("cleanup-cq1", dispatcher, 1, tracker)
		}
	}
	// cleanup-cq2 shares cleanup-worker1 with cleanup-cq1.
	ReportMultiKueueWorkloadDispatched("cleanup-cq2", "cleanup-worker1", leaderTracker)
	ReportMultiKueueWorkloadAdmitted("cleanup-cq2", "cleanup-worker1", leaderTracker)
	ReportMultiKueueWorkloadEvicted("cleanup-cq2", "cleanup-worker1", kueue.WorkloadEvictedByPreemption, leaderTracker)
	ReportMultiKueueWorkloadNominationRounds("cleanup-cq2", "incremental", 1, leaderTracker)

	expectFilteredMetricsCount(t, MultiKueueWorkloadsDispatchedTotal, 4, "cluster_queue", "cleanup-cq1")
	expectFilteredMetricsCount(t, MultiKueueWorkloadsAdmittedTotal, 4, "cluster_queue", "cleanup-cq1")
	expectFilteredMetricsCount(t, MultiKueueWorkloadsEvictedTotal, 4, "cluster_queue", "cleanup-cq1")
	expectFilteredMetricsCount(t, MultiKueueWorkloadNominationRounds, 4, "cluster_queue", "cleanup-cq1")

	// A label resync clears only the gauge metrics, so the histogram must survive it.
	ClearClusterQueueMetrics("cleanup-cq1")
	expectFilteredMetricsCount(t, MultiKueueWorkloadNominationRounds, 4, "cluster_queue", "cleanup-cq1")

	ClearDeletedClusterQueueMetrics("cleanup-cq1")

	expectFilteredMetricsCount(t, MultiKueueWorkloadsDispatchedTotal, 0, "cluster_queue", "cleanup-cq1")
	expectFilteredMetricsCount(t, MultiKueueWorkloadsAdmittedTotal, 0, "cluster_queue", "cleanup-cq1")
	expectFilteredMetricsCount(t, MultiKueueWorkloadsEvictedTotal, 0, "cluster_queue", "cleanup-cq1")
	expectFilteredMetricsCount(t, MultiKueueWorkloadNominationRounds, 0, "cluster_queue", "cleanup-cq1")
	expectFilteredMetricsCount(t, MultiKueueWorkloadsDispatchedTotal, 1, "cluster_queue", "cleanup-cq2")
	expectFilteredMetricsCount(t, MultiKueueWorkloadsAdmittedTotal, 1, "cluster_queue", "cleanup-cq2")
	expectFilteredMetricsCount(t, MultiKueueWorkloadsEvictedTotal, 1, "cluster_queue", "cleanup-cq2")
	expectFilteredMetricsCount(t, MultiKueueWorkloadNominationRounds, 1, "cluster_queue", "cleanup-cq2")
}

func TestReportMultiKueueWorkloadNominationRounds(t *testing.T) {
	MultiKueueWorkloadNominationRounds.Reset()
	t.Cleanup(MultiKueueWorkloadNominationRounds.Reset)
	leaderTracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)

	ReportMultiKueueWorkloadNominationRounds("rounds-cq1", "incremental", 1, leaderTracker)
	ReportMultiKueueWorkloadNominationRounds("rounds-cq1", "incremental", 3, leaderTracker)
	ReportMultiKueueWorkloadNominationRounds("rounds-cq1", "all-at-once", 1, leaderTracker)

	expectHistogramSampleSum(t, MultiKueueWorkloadNominationRounds, 4, "rounds-cq1", "incremental", roletracker.RoleLeader)
	expectHistogramSampleSum(t, MultiKueueWorkloadNominationRounds, 1, "rounds-cq1", "all-at-once", roletracker.RoleLeader)

	// A nil tracker must be reported as standalone and not panic.
	ReportMultiKueueWorkloadNominationRounds("rounds-cq2", "incremental", 2, nil)
	expectHistogramSampleSum(t, MultiKueueWorkloadNominationRounds, 2, "rounds-cq2", "incremental", roletracker.RoleStandalone)
}

func TestReportAndCleanupWorkloadEvictionLatency(t *testing.T) {
	ReportWorkloadEvictionLatency("cq-preempt-unique", kueue.WorkloadEvictedByPreemption, time.Second, nil, nil)
	n := testutil.CollectAndCount(WorkloadEvictionLatencySeconds)
	if n == 0 {
		t.Fatal("expected workload_eviction_latency_seconds histogram to emit metrics")
	}
	ClearClusterQueueMetrics("cq-preempt-unique")
	nAfter := testutil.CollectAndCount(WorkloadEvictionLatencySeconds)
	if nAfter >= n {
		t.Fatalf("expected fewer histogram metrics after clear, before=%d after=%d", n, nAfter)
	}
}

func TestReportAndCleanupClusterQueueEvictedNumber(t *testing.T) {
	ReportEvictedWorkloads("cluster_queue1", "Preempted", "", "", nil, nil)
	ReportEvictedWorkloads("cluster_queue1", "Evicted", "", "", nil, nil)

	expectFilteredMetricsCount(t, EvictedWorkloadsTotal, 2, "cluster_queue", "cluster_queue1")
	expectFilteredMetricsCount(t, EvictedWorkloadsTotal, 1, "cluster_queue", "cluster_queue1", "reason", "Preempted")
	expectFilteredMetricsCount(t, EvictedWorkloadsTotal, 1, "cluster_queue", "cluster_queue1", "reason", "Evicted")

	ClearClusterQueueMetrics("cluster_queue1")
	expectFilteredMetricsCount(t, EvictedWorkloadsTotal, 0, "cluster_queue", "cluster_queue1")
}

func TestReportAndCleanupClusterQueuePreemptedNumber(t *testing.T) {
	ReportPreemption("cluster_queue1", "InClusterQueue", "cluster_queue1", nil, nil)
	ReportPreemption("cluster_queue1", "InCohortReclamation", "cluster_queue1", nil, nil)
	ReportPreemption("cluster_queue1", "InCohortFairSharing", "cluster_queue1", nil, nil)
	ReportPreemption("cluster_queue1", "InCohortReclaimWhileBorrowing", "cluster_queue1", nil, nil)

	expectFilteredMetricsCount(t, PreemptedWorkloadsTotal, 4, "preempting_cluster_queue", "cluster_queue1")
	expectFilteredMetricsCount(t, PreemptedWorkloadsTotal, 1, "preempting_cluster_queue", "cluster_queue1", "reason", "InClusterQueue")
	expectFilteredMetricsCount(t, PreemptedWorkloadsTotal, 1, "preempting_cluster_queue", "cluster_queue1", "reason", "InCohortFairSharing")
	expectFilteredMetricsCount(t, PreemptedWorkloadsTotal, 1, "preempting_cluster_queue", "cluster_queue1", "reason", "InCohortReclamation")
	expectFilteredMetricsCount(t, PreemptedWorkloadsTotal, 1, "preempting_cluster_queue", "cluster_queue1", "reason", "InCohortReclaimWhileBorrowing")

	ClearClusterQueueMetrics("cluster_queue1")
	expectFilteredMetricsCount(t, PreemptedWorkloadsTotal, 0, "preempting_cluster_queue", "cluster_queue1")
}

func TestReportAndCleanupPreemptionTargetRecomputations(t *testing.T) {
	ReportPreemptionTargetRecomputation("cluster_queue1", PreemptionTargetRecomputationResultNewTargets, nil, nil)
	ReportPreemptionTargetRecomputation("cluster_queue1", PreemptionTargetRecomputationResultDeferredFit, nil, nil)
	ReportPreemptionTargetRecomputation("cluster_queue1", PreemptionTargetRecomputationResultSkipped, nil, nil)

	expectFilteredMetricsCount(t, PreemptionTargetRecomputationsTotal, 3, "cluster_queue", "cluster_queue1")
	expectFilteredMetricsCount(t, PreemptionTargetRecomputationsTotal, 1, "cluster_queue", "cluster_queue1", "result", string(PreemptionTargetRecomputationResultNewTargets))
	expectFilteredMetricsCount(t, PreemptionTargetRecomputationsTotal, 1, "cluster_queue", "cluster_queue1", "result", string(PreemptionTargetRecomputationResultDeferredFit))
	expectFilteredMetricsCount(t, PreemptionTargetRecomputationsTotal, 1, "cluster_queue", "cluster_queue1", "result", string(PreemptionTargetRecomputationResultSkipped))

	ClearClusterQueueMetrics("cluster_queue1")
	expectFilteredMetricsCount(t, PreemptionTargetRecomputationsTotal, 0, "cluster_queue", "cluster_queue1")
}

func TestReportAndCleanupRefillStops(t *testing.T) {
	ReportRefillStop("cluster_queue1", RefillStopReasonBudgetExhausted, nil, nil)
	ReportRefillStop("cluster_queue1", RefillStopReasonNoFreeCapacity, nil, nil)
	ReportRefillStop("cluster_queue1", RefillStopReasonQueueEmpty, nil, nil)

	expectFilteredMetricsCount(t, RefillStopsTotal, 3, "cluster_queue", "cluster_queue1")
	expectFilteredMetricsCount(t, RefillStopsTotal, 1, "cluster_queue", "cluster_queue1", "reason", string(RefillStopReasonBudgetExhausted))
	expectFilteredMetricsCount(t, RefillStopsTotal, 1, "cluster_queue", "cluster_queue1", "reason", string(RefillStopReasonNoFreeCapacity))
	expectFilteredMetricsCount(t, RefillStopsTotal, 1, "cluster_queue", "cluster_queue1", "reason", string(RefillStopReasonQueueEmpty))

	ClearClusterQueueMetrics("cluster_queue1")
	expectFilteredMetricsCount(t, RefillStopsTotal, 0, "cluster_queue", "cluster_queue1")
}

func TestReportAndCleanupTASNodeReplacements(t *testing.T) {
	ReportTASNodeReplacement("cluster_queue1", TASNodeReplacementResultReplaced, nil, nil)
	ReportTASNodeReplacement("cluster_queue1", TASNodeReplacementResultNoReplacement, nil, nil)
	ReportTASNodeReplacement("cluster_queue1", TASNodeReplacementResultMultipleNodeFailures, nil, nil)

	expectFilteredMetricsCount(t, TASNodeReplacementsTotal, 3, "cluster_queue", "cluster_queue1")
	expectFilteredMetricsCount(t, TASNodeReplacementsTotal, 1, "cluster_queue", "cluster_queue1", "result", string(TASNodeReplacementResultReplaced))
	expectFilteredMetricsCount(t, TASNodeReplacementsTotal, 1, "cluster_queue", "cluster_queue1", "result", string(TASNodeReplacementResultNoReplacement))
	expectFilteredMetricsCount(t, TASNodeReplacementsTotal, 1, "cluster_queue", "cluster_queue1", "result", string(TASNodeReplacementResultMultipleNodeFailures))

	ClearClusterQueueMetrics("cluster_queue1")
	expectFilteredMetricsCount(t, TASNodeReplacementsTotal, 0, "cluster_queue", "cluster_queue1")
}

func TestReportAndCleanupReplacedWorkloadSlices(t *testing.T) {
	ReportReplacedWorkloadSlices("cluster_queue1", nil, nil)

	expectFilteredMetricsCount(t, ReplacedWorkloadSlicesTotal, 1, "cluster_queue", "cluster_queue1")

	ClearClusterQueueMetrics("cluster_queue1")
	expectFilteredMetricsCount(t, ReplacedWorkloadSlicesTotal, 0, "cluster_queue", "cluster_queue1")
}

func TestClearClusterQueueGaugeMetricsOnlyClearsClusterQueueScopedGauges(t *testing.T) {
	const cqName = "cq-gauge-only"

	ReportPendingWorkloads(cqName, PendingStatusActive, 1, nil, nil)
	ReportFinishedWorkloads(cqName, 2, nil, nil)
	AdmittedWorkload(cqName, "", time.Second, nil, nil)
	ReportEvictedWorkloads(cqName, "Preempted", "", "", nil, nil)
	ReportReplacedWorkloadSlices(cqName, nil, nil)
	ReportWorkloadEvictionLatency(cqName, kueue.WorkloadEvictedByPreemption, time.Second, nil, nil)

	expectFilteredMetricsCount(t, PendingWorkloads, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, FinishedWorkloads, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, AdmittedWorkloadsTotal, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, AdmissionWaitTime, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, EvictedWorkloadsTotal, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ReplacedWorkloadSlicesTotal, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, WorkloadEvictionLatencySeconds, 1, "cluster_queue", cqName)

	ClearClusterQueueGaugeMetrics(cqName)

	expectFilteredMetricsCount(t, PendingWorkloads, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, FinishedWorkloads, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, AdmittedWorkloadsTotal, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, AdmissionWaitTime, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, EvictedWorkloadsTotal, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ReplacedWorkloadSlicesTotal, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, WorkloadEvictionLatencySeconds, 1, "cluster_queue", cqName)

	ClearClusterQueueMetrics(cqName)
}

func TestClearLocalQueueGaugeMetricsOnlyClearsLocalQueueScopedGauges(t *testing.T) {
	lq := LocalQueueReference{Name: kueue.LocalQueueName("lq-gauge-only"), Namespace: "ns1"}

	ReportLocalQueuePendingWorkloads(lq, 1, 0, nil, nil)
	ReportLocalQueueFinishedWorkloads(lq, 2, nil, nil)
	LocalQueueAdmittedWorkload(lq, "", time.Second, nil, nil)
	ReportLocalQueueEvictedWorkloads(lq, "Preempted", "", "", nil, nil)

	expectFilteredMetricsCount(t, LocalQueuePendingWorkloads, 2, "name", "lq-gauge-only", "namespace", "ns1")
	expectFilteredMetricsCount(t, LocalQueueFinishedWorkloads, 1, "name", "lq-gauge-only", "namespace", "ns1")
	expectFilteredMetricsCount(t, LocalQueueAdmittedWorkloadsTotal, 1, "name", "lq-gauge-only", "namespace", "ns1")
	expectFilteredMetricsCount(t, LocalQueueAdmissionWaitTime, 1, "name", "lq-gauge-only", "namespace", "ns1")
	expectFilteredMetricsCount(t, LocalQueueEvictedWorkloadsTotal, 1, "name", "lq-gauge-only", "namespace", "ns1")

	ClearLocalQueueGaugeMetrics(lq)

	expectFilteredMetricsCount(t, LocalQueuePendingWorkloads, 0, "name", "lq-gauge-only", "namespace", "ns1")
	expectFilteredMetricsCount(t, LocalQueueFinishedWorkloads, 0, "name", "lq-gauge-only", "namespace", "ns1")
	expectFilteredMetricsCount(t, LocalQueueAdmittedWorkloadsTotal, 1, "name", "lq-gauge-only", "namespace", "ns1")
	expectFilteredMetricsCount(t, LocalQueueAdmissionWaitTime, 1, "name", "lq-gauge-only", "namespace", "ns1")
	expectFilteredMetricsCount(t, LocalQueueEvictedWorkloadsTotal, 1, "name", "lq-gauge-only", "namespace", "ns1")

	ClearLocalQueueMetrics(lq)
}

func TestReportAndCleanupExcessPodsDeleted(t *testing.T) {
	ReportExcessPodDeleted("cluster_queue1", nil, nil)

	expectFilteredMetricsCount(t, ExcessPodsDeletedTotal, 1, "cluster_queue", "cluster_queue1")

	ClearClusterQueueMetrics("cluster_queue1")
	expectFilteredMetricsCount(t, ExcessPodsDeletedTotal, 0, "cluster_queue", "cluster_queue1")
}

func TestReportAndCleanupLocalQueueEvictedNumber(t *testing.T) {
	lq := LocalQueueReference{Name: kueue.LocalQueueName("lq1"), Namespace: "ns1"}
	ReportLocalQueueEvictedWorkloads(lq, "Preempted", "", "", nil, nil)

	expectFilteredMetricsCount(t, LocalQueueEvictedWorkloadsTotal, 1, "name", "lq1", "namespace", "ns1", "reason", "Preempted")

	ClearLocalQueueMetrics(lq)
	expectFilteredMetricsCount(t, LocalQueueEvictedWorkloadsTotal, 0, "name", "lq1", "namespace", "ns1")
}

func TestGitVersionMetric(t *testing.T) {
	versionInfo := version.Get()
	expectFilteredMetricsCount(t, buildInfo, 1, "git_version", versionInfo.GitVersion)
	expectFilteredMetricsCount(t, buildInfo, 1, "git_commit", versionInfo.GitCommit)
	expectFilteredMetricsCount(t, buildInfo, 1, "build_date", versionInfo.BuildDate)
	expectFilteredMetricsCount(t, buildInfo, 1, "go_version", versionInfo.GoVersion)
	expectFilteredMetricsCount(t, buildInfo, 1, "compiler", versionInfo.Compiler)
	expectFilteredMetricsCount(t, buildInfo, 1, "platform", versionInfo.Platform)
}

func TestRecordWorkloadCreationLatency(t *testing.T) {
	RecordWorkloadCreationLatency("Job", 5*time.Second, nil)
	expectFilteredMetricsCount(t, WorkloadCreationLatency, 1, "job_kind", "Job")
}

func TestRecordLocalQueueWorkloadCreationLatency(t *testing.T) {
	cases := map[string]struct {
		gate       bool
		stored     map[string]string
		wantCustom []string
	}{
		"custom metric labels disabled": {},
		"LocalQueue with a stored value": {
			gate:       true,
			stored:     map[string]string{"team": "red"},
			wantCustom: []string{"custom_team", "red"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.CustomMetricLabels, tc.gate)
			cl := NewCustomLabels([]configapi.ControllerMetricsCustomLabel{
				{Name: "team", SourceKind: new(configapi.SourceKindLocalQueue)},
			})
			InitMetricVectors(cl)
			registry := prometheus.NewRegistry()
			originalRegistry := ctrlmetrics.Registry
			ctrlmetrics.Registry = registry
			t.Cleanup(func() {
				ctrlmetrics.Registry = originalRegistry
				InitMetricVectors(nil)
			})
			RegisterLQMetrics()
			if tc.stored != nil {
				cl.LQStore("ns/lq", tc.stored, nil)
			}
			lq := LocalQueueReference{Name: "lq", Namespace: "ns"}

			// Panics if the global histogram still carries the LocalQueue custom label.
			RecordWorkloadCreationLatency("Job", time.Second, nil)
			RecordLocalQueueWorkloadCreationLatency(lq, "Job", time.Second, cl.LQGet("ns/lq"), nil)
			expectFilteredMetricsCount(t, LocalQueueWorkloadCreationLatency, 1,
				append([]string{
					"name", "lq",
					"namespace", "ns",
					"job_kind", "Job",
				}, tc.wantCustom...)...,
			)
			if count, err := testutil.GatherAndCount(registry, "kueue_local_queue_workload_creation_latency_seconds"); err != nil || count != 1 {
				t.Errorf("Registered series = %d, err %v, want 1", count, err)
			}

			ClearLocalQueueMetrics(lq)
			expectFilteredMetricsCount(t, LocalQueueWorkloadCreationLatency, 0, "name", "lq", "namespace", "ns")
			expectFilteredMetricsCount(t, WorkloadCreationLatency, 1, "job_kind", "Job")
		})
	}
}

func TestReportLocalQueueAdmissionChecksWaitTimeHasPriorityLabel(t *testing.T) {
	lq := LocalQueueReference{Name: "lq3", Namespace: "ns3"}
	ReportLocalQueueAdmissionChecksWaitTime(lq, "p2", 0, nil, nil)
	expectFilteredMetricsCount(t, LocalQueueAdmissionChecksWaitTime, 1, "name", "lq3", "namespace", "ns3")
	ClearLocalQueueMetrics(lq)
	expectFilteredMetricsCount(t, LocalQueueAdmissionChecksWaitTime, 0, "name", "lq3", "namespace", "ns3")
}

func TestReportAndCleanupLocalQueueAdmissionFairSharingUsage(t *testing.T) {
	lq := LocalQueueReference{Name: "lq-afs-usage", Namespace: "ns-afs-usage"}
	cq := kueue.ClusterQueueReference("cq-afs-usage")
	ReportLocalQueueAdmissionFairSharingUsage(lq, cq, 7, nil, nil)

	expectFilteredMetricsCount(t, LocalQueueAdmissionFairSharingUsage, 1, "name", string(lq.Name), "namespace", lq.Namespace, "cluster_queue", string(cq))

	ClearLocalQueueMetrics(lq)
	expectFilteredMetricsCount(t, LocalQueueAdmissionFairSharingUsage, 0, "name", string(lq.Name), "namespace", lq.Namespace, "cluster_queue", string(cq))
}

func TestReportAndCleanupLocalQueueQuotaReservedNumber(t *testing.T) {
	lq := LocalQueueReference{Name: kueue.LocalQueueName("lq1"), Namespace: "ns1"}
	LocalQueueQuotaReservedWorkload(lq, "", 0, nil, nil)

	expectFilteredMetricsCount(t, LocalQueueQuotaReservedWorkloadsTotal, 1, "name", "lq1", "namespace", "ns1")

	ClearLocalQueueMetrics(lq)
	expectFilteredMetricsCount(t, LocalQueueQuotaReservedWorkloadsTotal, 0, "name", "lq1", "namespace", "ns1")
}

func TestLocalQueueQuotaReservedWaitTimeHasPriorityLabel(t *testing.T) {
	lq := LocalQueueReference{Name: kueue.LocalQueueName("lq2"), Namespace: "ns2"}
	LocalQueueQuotaReservedWorkload(lq, "p1", 0, nil, nil)
	expectFilteredMetricsCount(t, LocalQueueQuotaReservedWaitTime, 1, "name", "lq2", "namespace", "ns2")
	ClearLocalQueueMetrics(lq)
	expectFilteredMetricsCount(t, LocalQueueQuotaReservedWaitTime, 0, "name", "lq2", "namespace", "ns2")
}

func TestMetricsWithReplicaRoleLabel(t *testing.T) {
	ReportClusterQueueQuotas("cohort", "queue_standalone", "flavor", "res", 5, 10, 3, nil, nil)
	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 1, "cluster_queue", "queue_standalone", "replica_role", "standalone")

	ReportEvictedWorkloads("cq_standalone", "Preempted", "", "", nil, nil)
	expectFilteredMetricsCount(t, EvictedWorkloadsTotal, 1, "cluster_queue", "cq_standalone", "replica_role", "standalone")

	ReportPreemption("cq_standalone", "InClusterQueue", "cq_standalone", nil, nil)
	expectFilteredMetricsCount(t, PreemptedWorkloadsTotal, 1, "preempting_cluster_queue", "cq_standalone", "replica_role", "standalone")

	lq := LocalQueueReference{Name: "lq_standalone", Namespace: "ns"}
	ReportLocalQueueEvictedWorkloads(lq, "Preempted", "", "", nil, nil)
	expectFilteredMetricsCount(t, LocalQueueEvictedWorkloadsTotal, 1, "name", "lq_standalone", "replica_role", "standalone")

	ClearClusterQueueResourceMetrics("queue_standalone")
	ClearClusterQueueMetrics("cq_standalone")
	ClearLocalQueueMetrics(lq)
}

func TestStaleMetricsAfterRoleTransition(t *testing.T) {
	followerTracker := roletracker.NewFakeRoleTracker(roletracker.RoleFollower)
	leaderTracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)

	ReportClusterQueueQuotas("cohort", "stale-test-cq", "flavor", "cpu", 10, 5, 3, nil, followerTracker)
	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 1, "cluster_queue", "stale-test-cq", "replica_role", "follower")

	ClearGaugeMetricsForRole(roletracker.RoleFollower)

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 0, "cluster_queue", "stale-test-cq", "replica_role", "follower")

	ReportClusterQueueQuotas("cohort", "stale-test-cq", "flavor", "cpu", 10, 5, 3, nil, leaderTracker)
	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 1, "cluster_queue", "stale-test-cq", "replica_role", "leader")

	ClearClusterQueueResourceMetrics("stale-test-cq")
}

func TestMetricsWithDifferentRoles(t *testing.T) {
	leaderTracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)
	followerTracker := roletracker.NewFakeRoleTracker(roletracker.RoleFollower)

	ReportClusterQueueQuotas("cohort", "queue_leader", "flavor", "res", 5, 10, 3, nil, leaderTracker)
	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 1, "cluster_queue", "queue_leader", "replica_role", "leader")

	ReportEvictedWorkloads("cq_leader", "Preempted", "", "", nil, leaderTracker)
	expectFilteredMetricsCount(t, EvictedWorkloadsTotal, 1, "cluster_queue", "cq_leader", "replica_role", "leader")

	ReportClusterQueueQuotas("cohort", "queue_follower", "flavor", "res", 5, 10, 3, nil, followerTracker)
	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 1, "cluster_queue", "queue_follower", "replica_role", "follower")

	ReportEvictedWorkloads("cq_follower", "Preempted", "", "", nil, followerTracker)
	expectFilteredMetricsCount(t, EvictedWorkloadsTotal, 1, "cluster_queue", "cq_follower", "replica_role", "follower")

	ClearClusterQueueResourceMetrics("queue_leader")
	ClearClusterQueueResourceMetrics("queue_follower")
	ClearClusterQueueMetrics("cq_leader")
	ClearClusterQueueMetrics("cq_follower")
}

func TestRegisterExposesReplacedWorkloadSlicesTotal(t *testing.T) {
	const cqName = "cq-registered"

	registry := prometheus.NewRegistry()
	originalRegistry := ctrlmetrics.Registry
	ctrlmetrics.Registry = registry
	t.Cleanup(func() {
		ctrlmetrics.Registry = originalRegistry
		ClearClusterQueueMetrics(cqName)
	})

	Register()
	ReportReplacedWorkloadSlices(cqName, nil, nil)

	count, err := testutil.GatherAndCount(registry, "kueue_replaced_workload_slices_total")
	if err != nil {
		t.Fatalf("Failed to gather metrics: %v", err)
	}
	if count != 1 {
		t.Errorf("Unexpected number of kueue_replaced_workload_slices_total series in the registry: got %d, want 1", count)
	}
}

func TestClearCacheMetricsOnlyClearsCacheScopedGauges(t *testing.T) {
	const cqName = "cq-cache-scope"

	ReportClusterQueueStatus(cqName, CQStatusActive, nil, nil)
	ReportAdmittedActiveWorkloads(cqName, 3, nil, nil)
	ReportPodsReadyActiveWorkloads(cqName, 2, nil, nil)
	ReportReservingActiveWorkloads(cqName, 1, nil, nil)
	ReportClusterQueueQuotas("cohort", cqName, "flavor", "cpu", 10, 5, 3, nil, nil)
	ReportPendingWorkloads(cqName, PendingStatusActive, 4, nil, nil)
	ReportPendingWorkloads(cqName, PendingStatusInadmissible, 2, nil, nil)

	expectFilteredMetricsCount(t, ClusterQueueByStatus, 3, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, AdmittedActiveWorkloads, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, PodsReadyActiveWorkloads, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ReservingActiveWorkloads, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, PendingWorkloads, 2, "cluster_queue", cqName)

	ClearCacheMetrics(cqName)

	expectFilteredMetricsCount(t, ClusterQueueByStatus, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, AdmittedActiveWorkloads, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, PodsReadyActiveWorkloads, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ReservingActiveWorkloads, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, PendingWorkloads, 2, "cluster_queue", cqName)

	ClearClusterQueueResourceMetrics(cqName)
	ClearClusterQueueMetrics(cqName)
}

func TestClearClusterQueueResourceMetricsOnlyClearsResourceScopedGauges(t *testing.T) {
	const cqName = "cq-resource-scope"

	ReportClusterQueueQuotas("cohort", cqName, "flavor", "cpu", 10, 5, 3, nil, nil)
	ReportClusterQueueResourceReservations("cohort", cqName, "flavor", "cpu", 7, nil, nil)
	ReportClusterQueueResourceUsage("cohort", cqName, "flavor", "cpu", 6, nil, nil)
	ReportClusterQueueResourcePending(cqName, "cpu", 4, nil, nil)
	ReportClusterQueueWeightedShare(cqName, "cohort", 7, nil, nil)
	ReportClusterQueueStatus(cqName, CQStatusActive, nil, nil)

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceBorrowingLimit, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceLendingLimit, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceReservations, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceUsage, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourcePending, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueWeightedShare, 1, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueByStatus, 3, "cluster_queue", cqName)

	ClearClusterQueueResourceMetrics(cqName)

	expectFilteredMetricsCount(t, ClusterQueueResourceNominalQuota, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceBorrowingLimit, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceLendingLimit, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceReservations, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourceUsage, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueResourcePending, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueWeightedShare, 0, "cluster_queue", cqName)
	expectFilteredMetricsCount(t, ClusterQueueByStatus, 3, "cluster_queue", cqName)

	ClearCacheMetrics(cqName)
}

func TestClearLocalQueueResourceMetricsOnlyClearsResourceScopedGauges(t *testing.T) {
	lq := LocalQueueReference{Name: "lq-resource-scope", Namespace: "ns-resource-scope"}
	cq := kueue.ClusterQueueReference("cq-resource-scope")

	ReportLocalQueueResourceReservations(lq, "flavor", "cpu", 7, nil, nil)
	ReportLocalQueueResourceUsage(lq, "flavor", "cpu", 6, nil, nil)
	ReportLocalQueueStatus(lq, "True", nil, nil)
	ReportLocalQueuePendingWorkloads(lq, 4, 2, nil, nil)
	ReportLocalQueueAdmissionFairSharingUsage(lq, cq, 5, nil, nil)

	expectFilteredMetricsCount(t, LocalQueueResourceReservations, 1, "name", string(lq.Name), "namespace", lq.Namespace)
	expectFilteredMetricsCount(t, LocalQueueResourceUsage, 1, "name", string(lq.Name), "namespace", lq.Namespace)
	expectFilteredMetricsCount(t, LocalQueueByStatus, 3, "name", string(lq.Name), "namespace", lq.Namespace)
	expectFilteredMetricsCount(t, LocalQueuePendingWorkloads, 2, "name", string(lq.Name), "namespace", lq.Namespace)
	expectFilteredMetricsCount(t, LocalQueueAdmissionFairSharingUsage, 1, "name", string(lq.Name), "namespace", lq.Namespace, "cluster_queue", string(cq))

	ClearLocalQueueResourceMetrics(lq)

	expectFilteredMetricsCount(t, LocalQueueResourceReservations, 0, "name", string(lq.Name), "namespace", lq.Namespace)
	expectFilteredMetricsCount(t, LocalQueueResourceUsage, 0, "name", string(lq.Name), "namespace", lq.Namespace)
	expectFilteredMetricsCount(t, LocalQueueByStatus, 3, "name", string(lq.Name), "namespace", lq.Namespace)
	expectFilteredMetricsCount(t, LocalQueuePendingWorkloads, 2, "name", string(lq.Name), "namespace", lq.Namespace)
	expectFilteredMetricsCount(t, LocalQueueAdmissionFairSharingUsage, 1, "name", string(lq.Name), "namespace", lq.Namespace, "cluster_queue", string(cq))

	ClearLocalQueueCacheMetrics(lq)
	ClearLocalQueueMetrics(lq)
}

func TestClearLocalQueueGaugeMetricsOnlyClearsGauges(t *testing.T) {
	lq := LocalQueueReference{Name: "lq-gauge-scope", Namespace: "ns-gauge-scope"}

	ReportLocalQueuePendingWorkloads(lq, 3, 1, nil, nil)
	ReportLocalQueueEvictedWorkloads(lq, "LocalQueueStopped", "", "", nil, nil)

	expectFilteredMetricsCount(t, LocalQueuePendingWorkloads, 2, "name", string(lq.Name), "namespace", lq.Namespace)
	expectFilteredMetricsCount(t, LocalQueueEvictedWorkloadsTotal, 1, "name", string(lq.Name), "namespace", lq.Namespace)

	ClearLocalQueueGaugeMetrics(lq)

	expectFilteredMetricsCount(t, LocalQueuePendingWorkloads, 0, "name", string(lq.Name), "namespace", lq.Namespace)
	expectFilteredMetricsCount(t, LocalQueueEvictedWorkloadsTotal, 1, "name", string(lq.Name), "namespace", lq.Namespace)

	ClearLocalQueueMetrics(lq)

	expectFilteredMetricsCount(t, LocalQueueEvictedWorkloadsTotal, 0, "name", string(lq.Name), "namespace", lq.Namespace)
}

func TestCohortMetrics(t *testing.T) {
	leaderTracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)
	followerTracker := roletracker.NewFakeRoleTracker(roletracker.RoleFollower)

	ReportCohortSubtreeQuota("cohort", "flavor", "res", 5, nil, leaderTracker)
	expectFilteredMetricsCount(t, CohortSubtreeQuota, 1, "cohort", "cohort", "replica_role", "leader")

	ReportCohortSubtreeQuota("cohort", "flavor", "res", 3, nil, followerTracker)
	expectFilteredMetricsCount(t, CohortSubtreeQuota, 1, "cohort", "cohort", "replica_role", "follower")

	ReportCohortSubtreeQuota("cohort_two", "flavor", "res", 5, nil, leaderTracker)
	expectFilteredMetricsCount(t, CohortSubtreeQuota, 1, "cohort", "cohort_two", "replica_role", "leader")

	ReportCohortSubtreeResourceReservations("cohort", "flavor", "res", 5, nil, leaderTracker)
	expectFilteredMetricsCount(t, CohortSubtreeResourceReservations, 1, "cohort", "cohort", "replica_role", "leader")

	ReportCohortSubtreeResourceReservations("cohort", "flavor", "res", 3, nil, followerTracker)
	expectFilteredMetricsCount(t, CohortSubtreeResourceReservations, 1, "cohort", "cohort", "replica_role", "follower")

	ReportCohortSubtreeResourceReservations("cohort_two", "flavor", "res", 3, nil, leaderTracker)
	expectFilteredMetricsCount(t, CohortSubtreeResourceReservations, 1, "cohort", "cohort_two", "replica_role", "leader")

	ClearCohortSubtreeResourceReservations("cohort", "", "")
	expectFilteredMetricsCount(t, CohortSubtreeResourceReservations, 1, "cohort", "cohort_two", "replica_role", "leader")

	ClearCohortMetrics("cohort")
	expectFilteredMetricsCount(t, CohortSubtreeQuota, 0, "cohort", "cohort")
	expectFilteredMetricsCount(t, CohortSubtreeResourceReservations, 0, "cohort", "cohort")

	expectFilteredMetricsCount(t, CohortSubtreeQuota, 1, "cohort", "cohort_two", "replica_role", "leader")
	expectFilteredMetricsCount(t, CohortSubtreeResourceReservations, 1, "cohort", "cohort_two", "replica_role", "leader")

	ClearCohortMetrics("cohort_two")
	expectFilteredMetricsCount(t, CohortSubtreeQuota, 0, "cohort", "cohort_two")
	expectFilteredMetricsCount(t, CohortSubtreeResourceReservations, 0, "cohort", "cohort_two")
}

func TestClearCohortMetricsOnlyClearsScopedGauges(t *testing.T) {
	const cohortName = "cohort-scope"

	ReportCohortWeightedShare(cohortName, 7, nil, nil)
	ReportCohortSubtreeQuota(cohortName, "flavor", "cpu", 10, nil, nil)
	ReportCohortSubtreeResourceReservations(cohortName, "flavor", "cpu", 6, nil, nil)
	ReportCohortSubtreeAdmittedActiveWorkloads(cohortName, 4, nil, nil)

	expectFilteredMetricsCount(t, CohortWeightedShare, 1, "cohort", cohortName)
	expectFilteredMetricsCount(t, CohortSubtreeQuota, 1, "cohort", cohortName)
	expectFilteredMetricsCount(t, CohortSubtreeResourceReservations, 1, "cohort", cohortName)
	expectFilteredMetricsCount(t, CohortSubtreeAdmittedActiveWorkloads, 1, "cohort", cohortName)

	ClearCohortMetrics(cohortName)

	expectFilteredMetricsCount(t, CohortWeightedShare, 0, "cohort", cohortName)
	expectFilteredMetricsCount(t, CohortSubtreeQuota, 0, "cohort", cohortName)
	expectFilteredMetricsCount(t, CohortSubtreeResourceReservations, 0, "cohort", cohortName)
	expectFilteredMetricsCount(t, CohortSubtreeAdmittedActiveWorkloads, 1, "cohort", cohortName)

	ClearCohortAdmittedWorkloadsMetrics(cohortName)
}

func TestClearCohortCounterMetricsOnlyClearsCohortCounters(t *testing.T) {
	const cohortName = "cohort-counters"
	const otherCohortName = "cohort-counters-other"

	ReportCohortSubtreeAdmittedWorkload(cohortName, "", nil, nil)
	ReportCohortSubtreeAdmittedWorkload(otherCohortName, "", nil, nil)
	ReportCohortSubtreeAdmittedActiveWorkloads(cohortName, 1, nil, nil)

	expectFilteredMetricsCount(t, CohortSubtreeAdmittedWorkloadsTotal, 1, "cohort", cohortName)
	expectFilteredMetricsCount(t, CohortSubtreeAdmittedWorkloadsTotal, 1, "cohort", otherCohortName)
	expectFilteredMetricsCount(t, CohortSubtreeAdmittedActiveWorkloads, 1, "cohort", cohortName)

	ClearCohortCounterMetrics(cohortName, nil)

	expectFilteredMetricsCount(t, CohortSubtreeAdmittedWorkloadsTotal, 0, "cohort", cohortName)
	expectFilteredMetricsCount(t, CohortSubtreeAdmittedWorkloadsTotal, 1, "cohort", otherCohortName)
	expectFilteredMetricsCount(t, CohortSubtreeAdmittedActiveWorkloads, 1, "cohort", cohortName)

	ClearCohortAdmittedWorkloadsMetrics(cohortName)
	ClearCohortAdmittedWorkloadsMetrics(otherCohortName)
}

func TestClearCohortCounterMetricsMatchesCustomLabels(t *testing.T) {
	NewCustomLabels([]configapi.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceKind(configapi.SourceKindCohort).Obj(),
	})
	t.Cleanup(func() { InitMetricVectors(nil) })
	const cohortName = "cohort-counters-labels"

	ReportCohortSubtreeAdmittedWorkload(cohortName, "", []string{"alpha"}, nil)
	ReportCohortSubtreeAdmittedWorkload(cohortName, "", []string{"beta"}, nil)

	ClearCohortCounterMetrics(cohortName, map[string]string{"custom_team": "alpha"})

	expectFilteredMetricsCount(t, CohortSubtreeAdmittedWorkloadsTotal, 0, "cohort", cohortName, "custom_team", "alpha")
	expectFilteredMetricsCount(t, CohortSubtreeAdmittedWorkloadsTotal, 1, "cohort", cohortName, "custom_team", "beta")
}

func TestWorkloadRecoveryWaitTimeMetrics(t *testing.T) {
	cqName := kueue.ClusterQueueReference("cq-recovery-test")
	lqRef := LocalQueueReference{Name: "lq-recovery-test", Namespace: "default"}

	// Positive wait times
	ReportWorkloadRecoveryWaitTime(cqName, "default", 5*time.Second, nil, nil)
	expectHistogramSampleSum(t, WorkloadRecoveryWaitTime, 5.0, "cq-recovery-test", "default", roletracker.RoleStandalone)

	ReportLocalQueueWorkloadRecoveryWaitTime(lqRef, "default", 5*time.Second, nil, nil)
	expectHistogramSampleSum(t, LocalQueueWorkloadRecoveryWaitTime, 5.0, "lq-recovery-test", "default", "default", roletracker.RoleStandalone)

	// Negative wait times
	ReportWorkloadRecoveryWaitTime(cqName, "default", -5*time.Second, nil, nil)
	expectHistogramSampleSum(t, WorkloadRecoveryWaitTime, 5.0, "cq-recovery-test", "default", roletracker.RoleStandalone)

	ReportLocalQueueWorkloadRecoveryWaitTime(lqRef, "default", -5*time.Second, nil, nil)
	expectHistogramSampleSum(t, LocalQueueWorkloadRecoveryWaitTime, 5.0, "lq-recovery-test", "default", "default", roletracker.RoleStandalone)

	ClearClusterQueueMetrics(cqName)
	expectFilteredMetricsCount(t, WorkloadRecoveryWaitTime, 0, "cluster_queue", "cq-recovery-test")

	ClearLocalQueueMetrics(lqRef)
	expectFilteredMetricsCount(t, LocalQueueWorkloadRecoveryWaitTime, 0, "name", "lq-recovery-test", "namespace", "default")
}

func TestAdmittedWorkloadsTotalWithWorkloadCustomLabel(t *testing.T) {
	wlType := new(configapi.SourceKindWorkload)
	cl := NewCustomLabels([]configapi.ControllerMetricsCustomLabel{
		{
			Name:           "wl_type",
			SourceLabelKey: "company.com/wl-type",
			SourceKind:     wlType,
			TrackedValues:  []string{"batch", "inference"},
		},
	})
	// NewCustomLabels re-creates all package-global metric vectors with the custom
	// labels, so restore all of them for subsequent tests.
	t.Cleanup(func() { InitMetricVectors(nil) })

	const cqName kueue.ClusterQueueReference = "cq-wl-label-test"

	// batch workload
	cl.Store(configapi.SourceKindWorkload, "ns/wl-batch", map[string]string{"company.com/wl-type": "batch"}, nil)
	cqWlVals := cl.GetFor(map[configapi.SourceKind]string{
		configapi.SourceKindClusterQueue: string(cqName),
		configapi.SourceKindWorkload:     "ns/wl-batch",
	})
	AdmittedWorkload(cqName, "default", time.Second, cqWlVals, nil)

	// inference workload
	cl.Store(configapi.SourceKindWorkload, "ns/wl-inference", map[string]string{"company.com/wl-type": "inference"}, nil)
	cqWlVals = cl.GetFor(map[configapi.SourceKind]string{
		configapi.SourceKindClusterQueue: string(cqName),
		configapi.SourceKindWorkload:     "ns/wl-inference",
	})
	AdmittedWorkload(cqName, "default", time.Second, cqWlVals, nil)

	// untracked workload
	cl.Store(configapi.SourceKindWorkload, "ns/wl-other", map[string]string{"company.com/wl-type": "finetune"}, nil)
	cqWlVals = cl.GetFor(map[configapi.SourceKind]string{
		configapi.SourceKindClusterQueue: string(cqName),
		configapi.SourceKindWorkload:     "ns/wl-other",
	})
	AdmittedWorkload(cqName, "default", time.Second, cqWlVals, nil)

	expectFilteredMetricsCount(t, AdmittedWorkloadsTotal, 1, "cluster_queue", string(cqName), "custom_wl_type", "batch")
	expectFilteredMetricsCount(t, AdmittedWorkloadsTotal, 1, "cluster_queue", string(cqName), "custom_wl_type", "inference")
	expectFilteredMetricsCount(t, AdmittedWorkloadsTotal, 1, "cluster_queue", string(cqName), "custom_wl_type", configapi.UntrackedCustomLabelValue)
}

func TestReportFeatureGates(t *testing.T) {
	// Gates are process-wide, so restore the snapshot the other tests may observe.
	t.Cleanup(reportFeatureGates)

	features.SetFeatureGateDuringTest(t, features.PartialAdmission, false)
	reportFeatureGates()

	gates := features.KueueFeatureGates()
	wantPoints := make([]metrics.MetricDataPoint, 0, len(gates))
	for f, spec := range gates {
		value := 0.0
		if features.Enabled(f) {
			value = 1.0
		}
		wantPoints = append(wantPoints, metrics.MetricDataPoint{
			Labels: map[string]string{"name": string(f), "stage": string(spec.PreRelease)},
			Value:  value,
		})
	}

	gotPoints := metrics.CollectFilteredGaugeVec(featureEnabled, nil)
	sortDataPoints := cmpopts.SortSlices(func(a, b metrics.MetricDataPoint) bool { return a.Less(&b) })
	if diff := cmp.Diff(wantPoints, gotPoints, sortDataPoints); diff != "" {
		t.Errorf("Unexpected feature gate metrics (-want,+got):\n%s", diff)
	}

	// A disabled gate is reported as 0 rather than dropped, so that operators can
	// tell "gate off" apart from "this Kueue is too old to know the gate".
	disabled := metrics.CollectFilteredGaugeVec(featureEnabled, map[string]string{"name": string(features.PartialAdmission)})
	if len(disabled) != 1 || disabled[0].Value != 0 {
		t.Errorf("Disabled gate %q: got %v, want exactly one data point with value 0", features.PartialAdmission, disabled)
	}

	// The meta gates the apiserver libraries register are not Kueue's to report.
	expectFilteredMetricsCount(t, featureEnabled, 0, "name", "AllAlpha")
	expectFilteredMetricsCount(t, featureEnabled, 0, "name", "AllBeta")
}

func TestFeatureEnabledMetricName(t *testing.T) {
	// `kueue_feature_enabled` deliberately mirrors upstream `kubernetes_feature_enabled`,
	// the name operators already grep for; renaming it silently breaks their queries.
	// Going through Register catches a removed reportFeatureGates call; the Reset is
	// needed so that values left behind by other tests do not hide that failure.
	registry := prometheus.NewRegistry()
	originalRegistry := ctrlmetrics.Registry
	ctrlmetrics.Registry = registry
	t.Cleanup(func() { ctrlmetrics.Registry = originalRegistry })
	featureEnabled.Reset()

	Register()

	want := len(features.KueueFeatureGates())
	got, err := testutil.GatherAndCount(registry, "kueue_feature_enabled")
	if err != nil {
		t.Fatalf("Failed to gather metrics: %v", err)
	}
	if got != want {
		t.Errorf("Series named kueue_feature_enabled: got %d, want %d", got, want)
	}
}

func TestPodsReadyActiveWorkloadsMetrics(t *testing.T) {
	cl := NewCustomLabels([]configapi.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceKind(configapi.SourceKindClusterQueue).Obj(),
		utiltestingapi.MakeCustomLabel("lq_team").SourceKind(configapi.SourceKindLocalQueue).Obj(),
		utiltestingapi.MakeCustomLabel("wl_type").SourceLabelKey("company.com/wl-type").
			SourceKind(configapi.SourceKindWorkload).TrackedValues("batch", "inference").Obj(),
	})
	t.Cleanup(func() { InitMetricVectors(nil) })

	registry := prometheus.NewRegistry()
	originalRegistry := ctrlmetrics.Registry
	ctrlmetrics.Registry = registry
	t.Cleanup(func() { ctrlmetrics.Registry = originalRegistry })

	Register()

	const cqName kueue.ClusterQueueReference = "cq-pods-ready"
	lqRef := LocalQueueReference{Name: "lq-pods-ready", Namespace: "ns-pods-ready"}
	followerTracker := roletracker.NewFakeRoleTracker(roletracker.RoleFollower)
	leaderTracker := roletracker.NewFakeRoleTracker(roletracker.RoleLeader)

	cl.CQStore(cqName, map[string]string{"team": "platform"}, nil)
	cl.Store(configapi.SourceKindLocalQueue, "ns-pods-ready/lq-pods-ready", map[string]string{"lq_team": "ml"}, nil)
	cl.Store(configapi.SourceKindWorkload, "ns-pods-ready/wl-batch", map[string]string{"company.com/wl-type": "batch"}, nil)

	cqVals := cl.GetFor(map[configapi.SourceKind]string{
		configapi.SourceKindClusterQueue: string(cqName),
		configapi.SourceKindWorkload:     "ns-pods-ready/wl-batch",
	})
	lqVals := cl.GetFor(map[configapi.SourceKind]string{
		configapi.SourceKindLocalQueue: "ns-pods-ready/lq-pods-ready",
		configapi.SourceKindWorkload:   "ns-pods-ready/wl-batch",
	})

	// Reporting via .Add accumulates positive and negative deltas.
	ReportPodsReadyActiveWorkloads(cqName, 1, cqVals, followerTracker)
	ReportPodsReadyActiveWorkloads(cqName, 1, cqVals, followerTracker)
	ReportPodsReadyActiveWorkloads(cqName, -1, cqVals, followerTracker)
	ReportLocalQueuePodsReadyActiveWorkloads(lqRef, 1, lqVals, followerTracker)
	ReportLocalQueuePodsReadyActiveWorkloads(lqRef, 1, lqVals, followerTracker)
	ReportLocalQueuePodsReadyActiveWorkloads(lqRef, -1, lqVals, followerTracker)

	for _, metricName := range []string{"kueue_pods_ready_active_workloads", "kueue_local_queue_pods_ready_active_workloads"} {
		count, err := testutil.GatherAndCount(registry, metricName)
		if err != nil {
			t.Fatalf("Failed to gather %s: %v", metricName, err)
		}
		if diff := cmp.Diff(1, count); diff != "" {
			t.Errorf("Unexpected %s series count (-want,+got):\n%s", metricName, diff)
		}
	}

	wantCQFollower := []metrics.MetricDataPoint{{
		Labels: map[string]string{
			"cluster_queue":  string(cqName),
			"replica_role":   roletracker.RoleFollower,
			"custom_team":    "platform",
			"custom_wl_type": "batch",
		},
		Value: 1,
	}}
	if diff := cmp.Diff(wantCQFollower, metrics.CollectFilteredGaugeVec(PodsReadyActiveWorkloads, map[string]string{"cluster_queue": string(cqName)})); diff != "" {
		t.Errorf("Unexpected PodsReadyActiveWorkloads follower series (-want,+got):\n%s", diff)
	}
	wantLQFollower := []metrics.MetricDataPoint{{
		Labels: map[string]string{
			"name":           string(lqRef.Name),
			"namespace":      lqRef.Namespace,
			"replica_role":   roletracker.RoleFollower,
			"custom_lq_team": "ml",
			"custom_wl_type": "batch",
		},
		Value: 1,
	}}
	if diff := cmp.Diff(wantLQFollower, metrics.CollectFilteredGaugeVec(LocalQueuePodsReadyActiveWorkloads, map[string]string{"name": string(lqRef.Name), "namespace": lqRef.Namespace})); diff != "" {
		t.Errorf("Unexpected LocalQueuePodsReadyActiveWorkloads follower series (-want,+got):\n%s", diff)
	}

	// HA role transition clears follower series cleanly.
	ClearGaugeMetricsForRole(roletracker.RoleFollower)
	if diff := cmp.Diff([]metrics.MetricDataPoint{}, metrics.CollectFilteredGaugeVec(PodsReadyActiveWorkloads, map[string]string{"cluster_queue": string(cqName)}), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("Unexpected PodsReadyActiveWorkloads series after clearing follower role (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(
		[]metrics.MetricDataPoint{},
		metrics.CollectFilteredGaugeVec(LocalQueuePodsReadyActiveWorkloads, map[string]string{"name": string(lqRef.Name), "namespace": lqRef.Namespace}),
		cmpopts.EquateEmpty(),
	); diff != "" {
		t.Errorf("Unexpected LocalQueuePodsReadyActiveWorkloads series after clearing follower role (-want,+got):\n%s", diff)
	}

	ReportPodsReadyActiveWorkloads(cqName, 3, cqVals, leaderTracker)
	ReportLocalQueuePodsReadyActiveWorkloads(lqRef, 3, lqVals, leaderTracker)
	wantCQLeader := []metrics.MetricDataPoint{{
		Labels: map[string]string{
			"cluster_queue":  string(cqName),
			"replica_role":   roletracker.RoleLeader,
			"custom_team":    "platform",
			"custom_wl_type": "batch",
		},
		Value: 3,
	}}
	wantLQLeader := []metrics.MetricDataPoint{{
		Labels: map[string]string{
			"name":           string(lqRef.Name),
			"namespace":      lqRef.Namespace,
			"replica_role":   roletracker.RoleLeader,
			"custom_lq_team": "ml",
			"custom_wl_type": "batch",
		},
		Value: 3,
	}}
	if diff := cmp.Diff(wantCQLeader, metrics.CollectFilteredGaugeVec(PodsReadyActiveWorkloads, map[string]string{"cluster_queue": string(cqName)})); diff != "" {
		t.Errorf("Unexpected PodsReadyActiveWorkloads leader series (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(wantLQLeader, metrics.CollectFilteredGaugeVec(LocalQueuePodsReadyActiveWorkloads, map[string]string{"name": string(lqRef.Name), "namespace": lqRef.Namespace})); diff != "" {
		t.Errorf("Unexpected LocalQueuePodsReadyActiveWorkloads leader series (-want,+got):\n%s", diff)
	}

	// Clearing LocalQueue series must not affect the ClusterQueue series.
	ClearLocalQueuePodsReadyActiveWorkloadsSeries(lqRef)
	if diff := cmp.Diff(
		[]metrics.MetricDataPoint{},
		metrics.CollectFilteredGaugeVec(LocalQueuePodsReadyActiveWorkloads, map[string]string{"name": string(lqRef.Name), "namespace": lqRef.Namespace}),
		cmpopts.EquateEmpty(),
	); diff != "" {
		t.Errorf("Unexpected LocalQueuePodsReadyActiveWorkloads series after ClearLocalQueuePodsReadyActiveWorkloadsSeries (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(wantCQLeader, metrics.CollectFilteredGaugeVec(PodsReadyActiveWorkloads, map[string]string{"cluster_queue": string(cqName)})); diff != "" {
		t.Errorf("ClearLocalQueuePodsReadyActiveWorkloadsSeries affected ClusterQueue series (-want,+got):\n%s", diff)
	}

	ReportLocalQueuePodsReadyActiveWorkloads(lqRef, 1, lqVals, leaderTracker)
	ClearLocalQueueCacheMetrics(lqRef)
	if diff := cmp.Diff(
		[]metrics.MetricDataPoint{},
		metrics.CollectFilteredGaugeVec(LocalQueuePodsReadyActiveWorkloads, map[string]string{"name": string(lqRef.Name), "namespace": lqRef.Namespace}),
		cmpopts.EquateEmpty(),
	); diff != "" {
		t.Errorf("Unexpected LocalQueuePodsReadyActiveWorkloads series after ClearLocalQueueCacheMetrics (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(wantCQLeader, metrics.CollectFilteredGaugeVec(PodsReadyActiveWorkloads, map[string]string{"cluster_queue": string(cqName)})); diff != "" {
		t.Errorf("ClearLocalQueueCacheMetrics affected ClusterQueue series (-want,+got):\n%s", diff)
	}

	// Clearing ClusterQueue series must not affect the LocalQueue series.
	ReportLocalQueuePodsReadyActiveWorkloads(lqRef, 1, lqVals, leaderTracker)
	wantLQLeaderOne := []metrics.MetricDataPoint{{
		Labels: wantLQLeader[0].Labels,
		Value:  1,
	}}
	ClearClusterQueuePodsReadyActiveWorkloadsSeries(cqName)
	if diff := cmp.Diff([]metrics.MetricDataPoint{}, metrics.CollectFilteredGaugeVec(PodsReadyActiveWorkloads, map[string]string{"cluster_queue": string(cqName)}), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("Unexpected PodsReadyActiveWorkloads series after ClearClusterQueuePodsReadyActiveWorkloadsSeries (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(wantLQLeaderOne, metrics.CollectFilteredGaugeVec(LocalQueuePodsReadyActiveWorkloads, map[string]string{"name": string(lqRef.Name), "namespace": lqRef.Namespace})); diff != "" {
		t.Errorf("ClearClusterQueuePodsReadyActiveWorkloadsSeries affected LocalQueue series (-want,+got):\n%s", diff)
	}

	ReportPodsReadyActiveWorkloads(cqName, 1, cqVals, leaderTracker)
	ClearCacheMetrics(string(cqName))
	if diff := cmp.Diff([]metrics.MetricDataPoint{}, metrics.CollectFilteredGaugeVec(PodsReadyActiveWorkloads, map[string]string{"cluster_queue": string(cqName)}), cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("Unexpected PodsReadyActiveWorkloads series after ClearCacheMetrics (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(wantLQLeaderOne, metrics.CollectFilteredGaugeVec(LocalQueuePodsReadyActiveWorkloads, map[string]string{"name": string(lqRef.Name), "namespace": lqRef.Namespace})); diff != "" {
		t.Errorf("ClearCacheMetrics affected LocalQueue series (-want,+got):\n%s", diff)
	}
}

func TestRegisterMultiKueueClusterStatus(t *testing.T) {
	for name, enabled := range map[string]bool{"enabled": true, "disabled": false} {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.MultiKueueMetricForClusterByStatus, enabled)
			features.SetFeatureGateDuringTest(t, features.DQOMultiKueueCapacityProvider, false)
			registry := prometheus.NewRegistry()
			originalRegistry := ctrlmetrics.Registry
			ctrlmetrics.Registry = registry
			MultiKueueClusterByStatus.Reset()
			t.Cleanup(func() {
				ctrlmetrics.Registry = originalRegistry
				ReportMultiKueueClusterStatuses(nil, nil)
			})
			Register()
			// Populate even when disabled to verify that the collector is not exposed.
			ReportMultiKueueClusterStatuses(map[kueue.ClusterQueueReference]map[string]metav1.ConditionStatus{
				"cq": {"worker": metav1.ConditionTrue},
			}, nil)
			count, err := testutil.GatherAndCount(registry, "multikueue_cluster_status")
			if err != nil {
				t.Fatalf("Gathering metrics: %v", err)
			}
			want := 0
			if enabled {
				want = len(ConditionStatusValues)
			}
			if count != want {
				t.Errorf("Registered series = %d, want %d", count, want)
			}
		})
	}
}

func TestReportMultiKueueClusterStatusesDropsPreviousRole(t *testing.T) {
	t.Cleanup(func() { ReportMultiKueueClusterStatuses(nil, nil) })
	snapshot := map[kueue.ClusterQueueReference]map[string]metav1.ConditionStatus{
		"cq": {"worker": metav1.ConditionTrue},
	}

	ReportMultiKueueClusterStatuses(snapshot, roletracker.NewFakeRoleTracker(roletracker.RoleFollower))
	ReportMultiKueueClusterStatuses(snapshot, roletracker.NewFakeRoleTracker(roletracker.RoleLeader))

	if got := testutil.CollectAndCount(MultiKueueClusterByStatus); got != len(ConditionStatusValues) {
		t.Errorf("Expected only leader series after the role change, got %d series", got)
	}
	if got := testutil.ToFloat64(MultiKueueClusterByStatus.WithLabelValues("cq", "worker", string(metav1.ConditionTrue), roletracker.RoleLeader)); got != 1 {
		t.Errorf("Leader active series = %v, want 1", got)
	}
}

func TestMultiKueueClusterStatusCleanup(t *testing.T) {
	t.Cleanup(func() { ReportMultiKueueClusterStatuses(nil, nil) })
	snapshot := map[kueue.ClusterQueueReference]map[string]metav1.ConditionStatus{
		"cq": {"worker": metav1.ConditionTrue},
	}
	tracker := roletracker.NewFakeRoleTracker(roletracker.RoleFollower)
	ReportMultiKueueClusterStatuses(snapshot, tracker)
	ClearGaugeMetricsForRole(roletracker.RoleLeader)
	if got := testutil.CollectAndCount(MultiKueueClusterByStatus); got != len(ConditionStatusValues) {
		t.Errorf("Follower series after clearing leader = %d, want %d", got, len(ConditionStatusValues))
	}
	ClearGaugeMetricsForRole(roletracker.RoleFollower)
	if got := testutil.CollectAndCount(MultiKueueClusterByStatus); got != 0 {
		t.Errorf("Follower series after clearing follower = %d, want 0", got)
	}
	InitMetricVectors(nil)
	if got := len(multiKueueClusterStatusKeys); got != 0 {
		t.Errorf("Tracked keys after initializing metric vectors = %d, want 0", got)
	}
}
