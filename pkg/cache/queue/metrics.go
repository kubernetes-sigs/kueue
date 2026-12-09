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
	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/queue"
	utilresource "sigs.k8s.io/kueue/pkg/util/resource"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
)

// RecordLocalQueueMetrics calls record if the manager holds the LocalQueue and
// the LocalQueue metrics configuration selects it. It holds the read lock while
// recording, so no record runs after DeleteLocalQueue returns.
func (m *Manager) RecordLocalQueueMetrics(localQueueKey queue.LocalQueueReference, record func()) {
	if !m.lqMetrics.IsEnabled() {
		return
	}
	m.RLock()
	defer m.RUnlock()
	if lq, ok := m.localQueues[localQueueKey]; ok && m.lqMetrics.ShouldExposeLocalQueueMetrics(lq.labels) {
		record()
	}
}

// reportPendingWorkloads reports metrics for both ClusterQueue,
// and all of its matching LocalQueues.
func reportPendingWorkloads(m *Manager, cqRef kueue.ClusterQueueReference) {
	cq := m.hm.ClusterQueue(cqRef)
	if cq == nil {
		return
	}
	reportCQPendingWorkloads(m, cq)

	if !m.lqMetrics.IsEnabled() {
		return
	}
	for _, lq := range m.localQueues {
		if lq.ClusterQueue == cqRef {
			reportLQPendingWorkloads(m, lq)
		}
	}
}

func reportCQPendingWorkloads(m *Manager, cq *ClusterQueue) {
	cqActive := m.statusChecker == nil || m.statusChecker.ClusterQueueActive(cq.name)
	cqCustomLabels := m.customLabels.CQGet(cq.name)

	if features.Enabled(features.CustomMetricLabels) && m.customLabels.KindConfigured(config.SourceKindWorkload) {
		active, inadmissible := cq.PendingBreakdown()
		// The trackers keep label sets whose count dropped to zero, so the label sets of
		// both trackers cover every series reported for this ClusterQueue, including
		// series of a status the workloads moved out of when the ClusterQueue was
		// stopped or resumed.
		allLabelVals := metrics.MergedTracker(inadmissible, active)
		if !cqActive {
			inadmissible = metrics.Copy(allLabelVals)
			active = metrics.NewLabelValsTracker()
		}
		for wlLabelVals := range allLabelVals.Iter() {
			customLabels := m.customLabels.WithWorkloadValues(config.SourceKindClusterQueue, cqCustomLabels, wlLabelVals)
			reportOrClearPendingWorkloads(m, cq.name, metrics.PendingStatusActive, active.Count(wlLabelVals), customLabels)
			reportOrClearPendingWorkloads(m, cq.name, metrics.PendingStatusInadmissible, inadmissible.Count(wlLabelVals), customLabels)
		}
	} else {
		active, inadmissible := cq.Pending()
		if !cqActive {
			inadmissible += active
			active = 0
		}
		metrics.ReportPendingWorkloads(cq.name, metrics.PendingStatusActive, active, cqCustomLabels, m.roleTracker)
		metrics.ReportPendingWorkloads(cq.name, metrics.PendingStatusInadmissible, inadmissible, cqCustomLabels, m.roleTracker)
	}

	if features.Enabled(features.SchedulingEquivalenceHashing) {
		var activeHashes, inadmissibleHashes int
		if !cqActive {
			activeHashes, inadmissibleHashes = cq.pendingSchedulingHashesForInactiveClusterQueue()
		} else {
			activeHashes, inadmissibleHashes = cq.PendingSchedulingHashes()
		}
		metrics.ReportPendingSchedulingHashes(cq.name, activeHashes, inadmissibleHashes, cqCustomLabels, m.roleTracker)
	}

	if m.resourceMetricsEnabled {
		// pendingResourcesTotal carries 0 entries for configured resources (seeded by
		// Update), so iterating it once covers both the zero-series and actual pending.
		pendingResources := cq.pendingResources()
		for resourceName, v := range pendingResources {
			q := m.resourceFormatter.AmountQuantity(resourceName, v)
			metrics.ReportClusterQueueResourcePending(string(cq.name), string(resourceName), utilresource.QuantityToFloat(&q), cqCustomLabels, m.roleTracker)
		}
	}
}

func reportOrClearPendingWorkloads(m *Manager, cq kueue.ClusterQueueReference, pendingStatus string, count int, customLabels []string) {
	if count == 0 {
		metrics.ClearPendingWorkloads(cq, pendingStatus, customLabels, m.roleTracker)
		return
	}
	metrics.ReportPendingWorkloads(cq, pendingStatus, count, customLabels, m.roleTracker)
}

func reportLQPendingWorkloads(m *Manager, lq *LocalQueue) {
	if !m.lqMetrics.ShouldExposeLocalQueueMetrics(lq.labels) {
		return
	}
	namespace, lqName := queue.MustParseLocalQueueReference(lq.Key)
	lqRef := metrics.LocalQueueReference{Name: lqName, Namespace: namespace}
	cqActive := m.statusChecker == nil || m.statusChecker.ClusterQueueActive(lq.ClusterQueue)

	if features.Enabled(features.CustomMetricLabels) && m.customLabels.KindConfigured(config.SourceKindWorkload) {
		var active, inadmissible *metrics.LabelValsTracker
		if cq := m.getClusterQueueLockless(lq.ClusterQueue); cq != nil {
			active, inadmissible = cq.PendingBreakdownInLocalQueue(lq.Key)
		} else {
			// Without its ClusterQueue, every workload of the LocalQueue is inadmissible.
			// The Parents are counted by the same parentCounts as in a ClusterQueue, built from the items.
			active, inadmissible = metrics.NewLabelValsTracker(), metrics.NewLabelValsTracker()
			counts := newParentCounts()
			variants := make(variantLabelCounts)
			for _, wInfo := range lq.items {
				metrics.TrackWorkload(m.customLabels, inadmissible, wInfo.Obj)
				variants.add(m.customLabels, wInfo)
				counts.trackVariant(m.customLabels, false, wInfo)
			}
			for key, tracker := range variants {
				counts.refresh(key, m.parentLabels, tracker)
			}
			counts.replaceVariants(active, inadmissible)
			// The label sets of the Variants replaced by their Parents can drop to zero, and must not be reported.
			active, inadmissible = copyNonZero(active), copyNonZero(inadmissible)
		}
		if !cqActive {
			inadmissible = metrics.MergedTracker(inadmissible, active)
			active = metrics.NewLabelValsTracker()
		}
		// Clear all existing series before re-reporting to remove stale label combinations.
		metrics.ClearLocalQueuePendingWorkloadsSeries(lqRef)
		lqCustomLabels := m.customLabels.LQGet(lq.Key)
		reportLQPendingWorkloadCounts(m, lqRef, lqCustomLabels, active, metrics.PendingStatusActive)
		reportLQPendingWorkloadCounts(m, lqRef, lqCustomLabels, inadmissible, metrics.PendingStatusInadmissible)
	} else {
		var active, inadmissible int
		if cq := m.getClusterQueueLockless(lq.ClusterQueue); cq != nil {
			active, inadmissible = cq.PendingInLocalQueue(lq.Key)
		} else {
			inadmissible = lq.pendingCount()
		}
		if !cqActive {
			inadmissible += active
			active = 0
		}
		metrics.ReportLocalQueuePendingWorkloads(lqRef, active, inadmissible, m.customLabels.LQGet(lq.Key), m.roleTracker)
	}
}

func reportLQPendingWorkloadCounts(m *Manager, lqRef metrics.LocalQueueReference, lqCustomLabels []string, tracker *metrics.LabelValsTracker, status string) {
	for wlLabelVals, count := range tracker.Iter() {
		customLabels := m.customLabels.WithWorkloadValues(config.SourceKindLocalQueue, lqCustomLabels, wlLabelVals)
		metrics.ReportLocalQueuePendingWorkloadsByWorkload(lqRef, status, count, customLabels, m.roleTracker)
	}
}

func reportLQFinishedWorkloads(m *Manager, lq *LocalQueue) {
	if !m.lqMetrics.ShouldExposeLocalQueueMetrics(lq.labels) {
		return
	}
	namespace, lqName := queue.MustParseLocalQueueReference(lq.Key)
	metrics.ReportLocalQueueFinishedWorkloads(metrics.LocalQueueReference{
		Name:      lqName,
		Namespace: namespace,
	}, lq.finishedWorkloads.Len(), m.customLabels.LQGet(lq.Key), m.roleTracker)
}

func reportCQFinishedWorkloads(cq *ClusterQueue, roleTracker *roletracker.RoleTracker, cl *metrics.CustomLabels) {
	metrics.ReportFinishedWorkloads(cq.name, cq.finishedWorkloads.Len(), cl.CQGet(cq.name), roleTracker)
}

func clearCQMetrics(cqRef kueue.ClusterQueueReference) {
	metrics.ClearDeletedClusterQueueMetrics(cqRef)
}

func clearLQMetrics(lqRef queue.LocalQueueReference) {
	namespace, lqName := queue.MustParseLocalQueueReference(lqRef)
	metrics.ClearLocalQueueGaugeMetrics(metrics.LocalQueueReference{
		Name:      lqName,
		Namespace: namespace,
	})
}
