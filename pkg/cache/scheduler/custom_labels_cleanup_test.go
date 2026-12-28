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
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

// customLabelsCleanupCache builds a cache configured with one ClusterQueue label
// and one Workload label, mirroring the shape of a real configuration. The
// Workload entry is the one at risk of accumulating values, since every workload
// adds an entry to the store.
func customLabelsCleanupCache(t *testing.T) (*Cache, *metrics.CustomLabels) {
	t.Helper()
	customLabels := metrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceKind(configapi.SourceKindClusterQueue).Obj(),
		utiltestingapi.MakeCustomLabel("wl_kind").SourceLabelKey("kind").
			SourceKind(configapi.SourceKindWorkload).TrackedValues("training", "inference").Obj(),
	})
	t.Cleanup(func() {
		metrics.InitMetricVectors(nil)
	})
	return New(utiltesting.NewFakeClient(), WithCustomLabels(customLabels)), customLabels
}

// TestWorkloadCustomLabelsCleanup verifies that the cached custom label values of
// a Workload are dropped from the store whenever the cache stops tracking that
// Workload. The store is keyed by workload and shared by all ClusterQueues, so a
// missed deletion keeps user-supplied label values alive for the lifetime of the
// process.
func TestWorkloadCustomLabelsCleanup(t *testing.T) {
	now := time.Now()
	wl1 := utiltestingapi.MakeWorkload("wl1", "ns").
		Label("kind", "training").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq", "default", now).
		AdmittedAt(true, now).
		PodsReadyAt(true, now)
	wl2 := utiltestingapi.MakeWorkload("wl2", "ns").
		Label("kind", "inference").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq", "default", now).
		AdmittedAt(true, now).
		PodsReadyAt(true, now)
	wl1OtherCQ := utiltestingapi.MakeWorkload("wl1", "ns").
		Label("kind", "training").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("other-cq", "default", now).
		AdmittedAt(true, now).
		PodsReadyAt(true, now)
	wl1Key := workload.Key(wl1.Obj())

	cases := map[string]struct {
		operation func(log logr.Logger, cache *Cache, cq *kueue.ClusterQueue) error
		wantRefs  []string
	}{
		"workload deleted from the cache": {
			operation: func(log logr.Logger, cache *Cache, _ *kueue.ClusterQueue) error {
				return cache.DeleteWorkload(log, wl1Key)
			},
			wantRefs: []string{"ns/wl2"},
		},
		"workload finished": {
			operation: func(log logr.Logger, cache *Cache, _ *kueue.ClusterQueue) error {
				cache.AddOrUpdateWorkload(t.Context(), log, wl1.Clone().Finished().Obj())
				return nil
			},
			wantRefs: []string{"ns/wl2"},
		},
		"workload deactivated": {
			operation: func(log logr.Logger, cache *Cache, _ *kueue.ClusterQueue) error {
				cache.AddOrUpdateWorkload(t.Context(), log, wl1.Clone().Active(false).Obj())
				return nil
			},
			wantRefs: []string{"ns/wl2"},
		},
		// The workload is still tracked, just by another ClusterQueue: the entry
		// must be re-stored rather than dropped when it moves.
		"workload moved to another ClusterQueue": {
			operation: func(log logr.Logger, cache *Cache, _ *kueue.ClusterQueue) error {
				cache.AddOrUpdateWorkload(t.Context(), log, wl1OtherCQ.Clone().Obj())
				return nil
			},
			wantRefs: []string{"ns/wl1", "ns/wl2"},
		},
		"ClusterQueue holding the workloads deleted": {
			operation: func(_ logr.Logger, cache *Cache, cq *kueue.ClusterQueue) error {
				cache.DeleteClusterQueue(cq)
				return nil
			},
			wantRefs: nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cache, customLabels := customLabelsCleanupCache(t)

			cq := utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
				Label("team", "platform").
				Obj()
			otherCQ := utiltestingapi.MakeClusterQueue("other-cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
				Label("team", "platform").
				Obj()
			for _, q := range []*kueue.ClusterQueue{cq, otherCQ} {
				if err := cache.AddClusterQueue(ctx, q); err != nil {
					t.Fatalf("Failed to add ClusterQueue %s: %v", q.Name, err)
				}
			}
			cache.AddOrUpdateWorkload(t.Context(), log, wl1.Clone().Obj())
			cache.AddOrUpdateWorkload(t.Context(), log, wl2.Clone().Obj())
			if diff := cmp.Diff([]string{"ns/wl1", "ns/wl2"}, storedWorkloadRefs(customLabels)); diff != "" {
				t.Fatalf("Unexpected stored workload references before the operation (-want +got):\n%s", diff)
			}

			if err := tc.operation(log, cache, cq); err != nil {
				t.Fatalf("Operation failed: %v", err)
			}

			if diff := cmp.Diff(tc.wantRefs, storedWorkloadRefs(customLabels)); diff != "" {
				t.Errorf("Unexpected stored workload references (-want +got):\n%s", diff)
			}
		})
	}
}

// TestDeleteClusterQueueClearsCustomLabelledSeries verifies that removing a
// ClusterQueue removes its metric series whatever custom label values they
// carry, so that no queue or workload metadata is left exposed at /metrics.
func TestDeleteClusterQueueClearsCustomLabelledSeries(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)

	cache, customLabels := customLabelsCleanupCache(t)
	now := time.Now()
	wl1 := utiltestingapi.MakeWorkload("wl1", "ns").
		Label("kind", "training").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq", "default", now).
		AdmittedAt(true, now).
		PodsReadyAt(true, now)
	wl2 := utiltestingapi.MakeWorkload("wl2", "ns").
		Label("kind", "inference").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq", "default", now).
		AdmittedAt(true, now).
		PodsReadyAt(true, now)
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
		Label("team", "platform").
		Obj()
	customLabels.CQStore(kueue.ClusterQueueReference(cq.Name), cq.Labels, cq.Annotations)
	if err := cache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed to add ClusterQueue: %v", err)
	}
	cache.AddOrUpdateWorkload(t.Context(), log, wl1.Clone().Obj())
	cache.AddOrUpdateWorkload(t.Context(), log, wl2.Clone().Obj())

	cqSeries := map[string]string{"cluster_queue": cq.Name}
	cqScopedMetrics := map[string]*prometheus.GaugeVec{
		"kueue_admitted_active_workloads":   metrics.AdmittedActiveWorkloads,
		"kueue_pods_ready_active_workloads": metrics.PodsReadyActiveWorkloads,
		"kueue_reserving_active_workloads":  metrics.ReservingActiveWorkloads,
		"kueue_cluster_queue_status":        metrics.ClusterQueueByStatus,
	}

	// Checked before the deletion so that the assertions below cannot pass just
	// because a vector never held a series for this ClusterQueue.
	for name, vec := range cqScopedMetrics {
		if got := testingmetrics.CollectFilteredGaugeVec(vec, cqSeries); len(got) == 0 {
			t.Fatalf("Expected %s to hold series for the ClusterQueue before the deletion", name)
		}
	}
	// kueue_reserving_active_workloads, kueue_admitted_active_workloads and kueue_pods_ready_active_workloads split per distinct workload label value.
	if got := testingmetrics.CollectFilteredGaugeVec(metrics.ReservingActiveWorkloads, cqSeries); len(got) != 2 {
		t.Fatalf("Expected 2 kueue_reserving_active_workloads series before the deletion, got %v", got)
	}
	if got := testingmetrics.CollectFilteredGaugeVec(metrics.AdmittedActiveWorkloads, cqSeries); len(got) != 2 {
		t.Fatalf("Expected 2 kueue_admitted_active_workloads series before the deletion, got %v", got)
	}
	if got := testingmetrics.CollectFilteredGaugeVec(metrics.PodsReadyActiveWorkloads, cqSeries); len(got) != 2 {
		t.Fatalf("Expected 2 kueue_pods_ready_active_workloads series before the deletion, got %v", got)
	}

	cache.DeleteClusterQueue(cq)

	for name, vec := range cqScopedMetrics {
		if got := testingmetrics.CollectFilteredGaugeVec(vec, cqSeries); len(got) != 0 {
			t.Errorf("Expected no %s series for the deleted ClusterQueue, got %v", name, got)
		}
	}
}

func TestReservingActiveWorkloadsWithWorkloadLabels(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	cache, customLabels := customLabelsCleanupCache(t)
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
		Label("team", "platform").
		Obj()
	customLabels.CQStore("cq", cq.Labels, cq.Annotations)
	if err := cache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed to add ClusterQueue: %v", err)
	}
	cache.AddOrUpdateWorkload(ctx, log, utiltestingapi.MakeWorkload("wl1", "ns").
		Label("kind", "training").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq", "default", now).
		AdmittedAt(true, now).
		PodsReadyAt(true, now).
		Obj())
	cache.AddOrUpdateWorkload(ctx, log, utiltestingapi.MakeWorkload("wl2", "ns").
		Label("kind", "inference").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq", "default", now).
		AdmittedAt(true, now).
		PodsReadyAt(true, now).
		Obj())
	waiting := utiltestingapi.MakeWorkload("waiting", "ns").Label("kind", "training").
		Request(corev1.ResourceCPU, "1").SimpleReserveQuota("cq", "default", now).
		AdmissionCheck(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStatePending})
	cache.AddOrUpdateWorkload(ctx, log, waiting.Obj())

	sortPoints := cmpopts.SortSlices(func(a, b testingmetrics.MetricDataPoint) bool { return a.Less(&b) })
	cqSeries := map[string]string{"cluster_queue": "cq"}
	// The waiting workload reserves quota but is not admitted, so it never counts in admitted.
	if diff := cmp.Diff([]testingmetrics.MetricDataPoint{
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "training"},
			Value:  2,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "inference"},
			Value:  1,
		},
	}, testingmetrics.CollectFilteredGaugeVec(metrics.ReservingActiveWorkloads, cqSeries), sortPoints); diff != "" {
		t.Errorf("Unexpected reserving active workloads after adding the workloads (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff([]testingmetrics.MetricDataPoint{
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "training"},
			Value:  1,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "inference"},
			Value:  1,
		},
	}, testingmetrics.CollectFilteredGaugeVec(metrics.AdmittedActiveWorkloads, cqSeries), sortPoints); diff != "" {
		t.Errorf("Unexpected admitted active workloads after adding the workloads (-want,+got):\n%s", diff)
	}

	cache.AddOrUpdateWorkload(ctx, log, waiting.Clone().Label("kind", "other").Obj())
	if diff := cmp.Diff([]testingmetrics.MetricDataPoint{
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "training"},
			Value:  1,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "inference"},
			Value:  1,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": configapi.UntrackedCustomLabelValue},
			Value:  1,
		},
	}, testingmetrics.CollectFilteredGaugeVec(metrics.ReservingActiveWorkloads, cqSeries), sortPoints); diff != "" {
		t.Errorf("Unexpected reserving active workloads after relabeling the waiting workload (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff([]testingmetrics.MetricDataPoint{
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "training"},
			Value:  1,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "inference"},
			Value:  1,
		},
	}, testingmetrics.CollectFilteredGaugeVec(metrics.AdmittedActiveWorkloads, cqSeries), sortPoints); diff != "" {
		t.Errorf("Unexpected admitted active workloads after relabeling the waiting workload (-want,+got):\n%s", diff)
	}

	// A resync after a leader change runs without clearing the metrics first,
	// so the rebuild must not add on top of the existing series.
	cache.ResyncClusterQueueGaugeMetrics("cq")
	if diff := cmp.Diff([]testingmetrics.MetricDataPoint{
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "training"},
			Value:  1,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "inference"},
			Value:  1,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": configapi.UntrackedCustomLabelValue},
			Value:  1,
		},
	}, testingmetrics.CollectFilteredGaugeVec(metrics.ReservingActiveWorkloads, cqSeries), sortPoints); diff != "" {
		t.Errorf("Unexpected reserving active workloads after resync (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff([]testingmetrics.MetricDataPoint{
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "training"},
			Value:  1,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "inference"},
			Value:  1,
		},
	}, testingmetrics.CollectFilteredGaugeVec(metrics.AdmittedActiveWorkloads, cqSeries), sortPoints); diff != "" {
		t.Errorf("Unexpected admitted active workloads after resync (-want,+got):\n%s", diff)
	}

	if err := cache.DeleteWorkload(log, workload.Key(waiting.Obj())); err != nil {
		t.Fatalf("Failed to delete workload: %v", err)
	}
	if diff := cmp.Diff([]testingmetrics.MetricDataPoint{
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "training"},
			Value:  1,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "inference"},
			Value:  1,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": configapi.UntrackedCustomLabelValue},
			Value:  0,
		},
	}, testingmetrics.CollectFilteredGaugeVec(metrics.ReservingActiveWorkloads, cqSeries), sortPoints); diff != "" {
		t.Errorf("Unexpected reserving active workloads after deleting the waiting workload (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff([]testingmetrics.MetricDataPoint{
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "training"},
			Value:  1,
		},
		{
			Labels: map[string]string{"cluster_queue": "cq", "replica_role": roletracker.RoleStandalone, "custom_team": "platform", "custom_wl_kind": "inference"},
			Value:  1,
		},
	}, testingmetrics.CollectFilteredGaugeVec(metrics.AdmittedActiveWorkloads, cqSeries), sortPoints); diff != "" {
		t.Errorf("Unexpected admitted active workloads after deleting the waiting workload (-want,+got):\n%s", diff)
	}
}

func TestReservingActiveWorkloadsWithCustomMetricLabelsDisabled(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.CustomMetricLabels, false)
	ctx, log := utiltesting.ContextWithLog(t)
	cache, _ := customLabelsCleanupCache(t)
	cq := utiltestingapi.MakeClusterQueue("cq-disabled").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
		Label("team", "platform").
		Obj()
	if err := cache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed to add ClusterQueue: %v", err)
	}
	now := time.Now()
	cache.AddOrUpdateWorkload(ctx, log, utiltestingapi.MakeWorkload("wl1", "ns").
		Label("kind", "training").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq-disabled", "default", now).
		AdmittedAt(true, now).
		PodsReadyAt(true, now).
		Obj())
	cache.AddOrUpdateWorkload(ctx, log, utiltestingapi.MakeWorkload("wl2", "ns").
		Label("kind", "inference").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq-disabled", "default", now).
		AdmittedAt(true, now).
		PodsReadyAt(true, now).
		Obj())
	want := []testingmetrics.MetricDataPoint{{
		Labels: map[string]string{"cluster_queue": cq.Name, "replica_role": roletracker.RoleStandalone},
		Value:  2,
	}}
	got := testingmetrics.CollectFilteredGaugeVec(metrics.ReservingActiveWorkloads, map[string]string{"cluster_queue": cq.Name})
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Unexpected reserving active workloads with CustomMetricLabels disabled (-want,+got):\n%s", diff)
	}
}

func storedWorkloadRefs(cl *metrics.CustomLabels) []string {
	refs := cl.StoredRefsForTest(configapi.SourceKindWorkload)
	slices.Sort(refs)
	return refs
}
