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

package behavioral

import (
	"strconv"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	gomegatypes "github.com/onsi/gomega/types"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/metrics/testutil"
	controllermetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
)

func ExpectPendingAdmissionAttempts(want int, operation string) {
	ginkgo.GinkgoHelper()
	expectAdmissionAttempts(want, operation, metrics.AdmissionResultInadmissible)
}

func ExpectSuccessfulAdmissionAttempts(want int, operation string) {
	ginkgo.GinkgoHelper()
	expectAdmissionAttempts(want, operation, metrics.AdmissionResultSuccess)
}

func expectAdmissionAttempts(want int, operation string, result metrics.AdmissionResult) {
	ginkgo.GinkgoHelper()
	metric := metrics.AdmissionAttemptsTotal.WithLabelValues(string(result), roletracker.RoleStandalone)
	gomega.Eventually(func(g gomega.Gomega) {
		v, err := testutil.GetCounterMetricValue(metric)
		g.Expect(err).ToNot(gomega.HaveOccurred())
		g.Expect(int(v)).Should(gomega.BeNumerically(operation, want), "pending_workloads with status=%s", result)
	}, Timeout, Interval).Should(gomega.Succeed())
}

var pendingStatuses = []string{metrics.PendingStatusActive, metrics.PendingStatusInadmissible}

func ExpectLQPendingWorkloadsMetric(lq *kueue.LocalQueue, active, inadmissible int, customLabels ...string) {
	ginkgo.GinkgoHelper()
	vals := []int{active, inadmissible}
	for i, status := range pendingStatuses {
		lvs := append([]string{lq.Name, lq.Namespace, status, roletracker.RoleStandalone}, customLabels...)
		expectGaugeMetric(metrics.LocalQueuePendingWorkloads, lvs, gomega.Equal(float64(vals[i])), "pending_workloads with status=%s", status)
	}
}

func ExpectLQReservingActiveWorkloadsMetric(lq *kueue.LocalQueue, value int, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{lq.Name, lq.Namespace, roletracker.RoleStandalone}, customLabels...)
	expectGaugeMetric(metrics.LocalQueueReservingActiveWorkloads, lvs, gomega.Equal(float64(value)))
}

func ExpectLQAdmittedWorkloadsTotalMetric(lq *kueue.LocalQueue, priorityClass string, value int, customLabels ...string) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.LocalQueueAdmittedWorkloadsTotal, value,
		append([]string{lq.Name, lq.Namespace, priorityClass, roletracker.RoleStandalone}, customLabels...)...)
}

func ExpectLQQuotaReservedWorkloadsTotalMetric(lq *kueue.LocalQueue, priorityClass string, value int) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.LocalQueueQuotaReservedWorkloadsTotal, value,
		lq.Name, lq.Namespace, priorityClass, roletracker.RoleStandalone)
}

func ExpectLQByStatusMetric(lq *kueue.LocalQueue, status metav1.ConditionStatus) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		for i, s := range metrics.ConditionStatusValues {
			var wantV float64
			if metrics.ConditionStatusValues[i] == status {
				wantV = 1
			}
			metric := metrics.LocalQueueByStatus.WithLabelValues(lq.Name, lq.Namespace, string(s), roletracker.RoleStandalone)
			v, err := testutil.GetGaugeMetricValue(metric)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(v).Should(gomega.Equal(wantV), "local_queue_status with status=%s", s)
		}
	}, Timeout, Interval).Should(gomega.Succeed())
}

func ExpectPendingWorkloadsMetric(cq *kueue.ClusterQueue, active, inadmissible int, customLabels ...string) {
	ginkgo.GinkgoHelper()
	if active > 0 || len(customLabels) == 0 {
		lvs := append([]string{cq.Name, metrics.PendingStatusActive, roletracker.RoleStandalone}, customLabels...)
		expectGaugeMetric(metrics.PendingWorkloads, lvs, gomega.Equal(float64(active)), "pending_workloads with status=active")
	}
	if inadmissible > 0 || len(customLabels) == 0 {
		lvs := append([]string{cq.Name, metrics.PendingStatusInadmissible, roletracker.RoleStandalone}, customLabels...)
		expectGaugeMetric(metrics.PendingWorkloads, lvs, gomega.Equal(float64(inadmissible)), "pending_workloads with status=inadmissible")
	}
}

func ExpectPendingSchedulingHashesMetric(cq *kueue.ClusterQueue, active, inadmissible int, customLabels ...string) {
	ginkgo.GinkgoHelper()
	vals := []int{active, inadmissible}
	for i, status := range pendingStatuses {
		lvs := append([]string{cq.Name, status, roletracker.RoleStandalone}, customLabels...)
		expectGaugeMetric(metrics.PendingSchedulingHashes, lvs, gomega.Equal(float64(vals[i])), "pending_scheduling_hashes with status=%s", status)
	}
}

func ExpectReservingActiveWorkloadsMetric(cq *kueue.ClusterQueue, value int) {
	ginkgo.GinkgoHelper()
	lvs := []string{cq.Name, roletracker.RoleStandalone}
	expectGaugeMetric(metrics.ReservingActiveWorkloads, lvs, gomega.Equal(float64(value)))
}

// ExpectAdmittedWorkloadsTotalMetricWithTimeout asserts that the total number of admitted
// workloads in a specific ClusterQueue equals the expected value within a custom timeout window.
// This method provides an explicit configuration override for heavily throttled CI environments.
func ExpectAdmittedWorkloadsTotalMetricWithTimeout(cq *kueue.ClusterQueue, priorityClass string, v int, timeout time.Duration, customLabels ...string) {
	ginkgo.GinkgoHelper()
	expectCounterMetricWithTimeout(metrics.AdmittedWorkloadsTotal, v,
		timeout, append([]string{cq.Name, priorityClass, roletracker.RoleStandalone}, customLabels...)...)
}

func ExpectAdmittedWorkloadsTotalMetric(cq *kueue.ClusterQueue, priorityClass string, v int, customLabels ...string) {
	ginkgo.GinkgoHelper()
	ExpectAdmittedWorkloadsTotalMetricWithTimeout(cq, priorityClass, v, Timeout, customLabels...)
}

// GetMultiKueueWorkloadsAdmittedTotal reads the current value of the
// multikueue_workloads_admitted_total counter, so tests can assert on the
// delta and stay independent of metrics accumulated by earlier specs.
func GetMultiKueueWorkloadsAdmittedTotal(cq *kueue.ClusterQueue, cluster string) int {
	ginkgo.GinkgoHelper()
	v, err := testutil.GetCounterMetricValue(metrics.MultiKueueWorkloadsAdmittedTotal.WithLabelValues(cq.Name, cluster, roletracker.RoleStandalone))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return int(v)
}

func ExpectMultiKueueWorkloadsAdmittedTotalMetric(cq *kueue.ClusterQueue, cluster string, v int) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.MultiKueueWorkloadsAdmittedTotal, v,
		cq.Name, cluster, roletracker.RoleStandalone)
}

// GetMultiKueueWorkloadNominationRounds reads the number of observations and
// their sum from the multikueue_workload_nomination_rounds histogram, so tests
// can assert on the delta and stay independent of earlier specs.
func GetMultiKueueWorkloadNominationRounds(cq *kueue.ClusterQueue, dispatcherName string) (int, float64) {
	ginkgo.GinkgoHelper()
	metric := metrics.MultiKueueWorkloadNominationRounds.WithLabelValues(cq.Name, dispatcherName, roletracker.RoleStandalone)
	count, err := testutil.GetHistogramMetricCount(metric)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	sum, err := testutil.GetHistogramMetricValue(metric)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return int(count), sum
}

func ExpectMultiKueueWorkloadNominationRoundsMetric(cq *kueue.ClusterQueue, dispatcherName string, count int, sum float64) {
	ginkgo.GinkgoHelper()
	metric := metrics.MultiKueueWorkloadNominationRounds.WithLabelValues(cq.Name, dispatcherName, roletracker.RoleStandalone)
	gomega.Eventually(func(g gomega.Gomega) {
		gotCount, err := testutil.GetHistogramMetricCount(metric)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		gotSum, err := testutil.GetHistogramMetricValue(metric)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(int(gotCount)).To(gomega.Equal(count), "observations of multikueue_workload_nomination_rounds")
		g.Expect(gotSum).To(gomega.Equal(sum), "sum of multikueue_workload_nomination_rounds")
	}, Timeout, Interval).Should(gomega.Succeed())
}

func ExpectAdmissionWaitTimeMetric(cq *kueue.ClusterQueue, priorityClass string, count int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.AdmissionWaitTime, gomega.Equal(count), cq.Name, priorityClass, roletracker.RoleStandalone)
}

func ExpectAdmissionChecksWaitTimeMetric(cq *kueue.ClusterQueue, priorityClass string, count int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.AdmissionChecksWaitTime, gomega.Equal(count), cq.Name, priorityClass, roletracker.RoleStandalone)
}

func ExpectAdmissionChecksWaitTimeMetricAtLeast(cq *kueue.ClusterQueue, priorityClass string, seconds float64) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		value, err := testutil.GetHistogramMetricValue(metrics.AdmissionChecksWaitTime.WithLabelValues(cq.Name, priorityClass, roletracker.RoleStandalone))
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(value).To(gomega.BeNumerically(">=", seconds))
	}, Timeout, Interval).Should(gomega.Succeed())
}

func ExpectExecutionTimeMetric(cq *kueue.ClusterQueue, priorityClass string, count int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.ExecutionTimeSeconds, gomega.Equal(count), cq.Name, priorityClass, roletracker.RoleStandalone)
}

func ExpectLQExecutionTimeMetric(lq *kueue.LocalQueue, priorityClass string, count int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.LocalQueueExecutionTimeSeconds, gomega.Equal(count), lq.Name, lq.Namespace, priorityClass, roletracker.RoleStandalone)
}

func ExpectLQAdmissionChecksWaitTimeMetric(lq *kueue.LocalQueue, priorityClass string, count int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.LocalQueueAdmissionChecksWaitTime, gomega.Equal(count), lq.Name, lq.Namespace, priorityClass, roletracker.RoleStandalone)
}

func ExpectReadyWaitTimeMetricAtLeast(cq *kueue.ClusterQueue, priorityClass string, minCount int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.QueuedUntilReadyWaitTime, gomega.BeNumerically(">=", minCount), cq.Name, priorityClass, roletracker.RoleStandalone)
}

func ExpectAdmittedUntilReadyWaitTimeMetricAtLeast(cq *kueue.ClusterQueue, priorityClass string, minCount int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.AdmittedUntilReadyWaitTime, gomega.BeNumerically(">=", minCount), cq.Name, priorityClass, roletracker.RoleStandalone)
}

func ExpectLocalQueueReadyWaitTimeMetricAtLeast(lq *kueue.LocalQueue, priorityClass string, minCount int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.LocalQueueQueuedUntilReadyWaitTime, gomega.BeNumerically(">=", minCount), lq.Name, lq.Namespace, priorityClass, roletracker.RoleStandalone)
}

func ExpectLocalQueueAdmittedUntilReadyWaitTimeMetricAtLeast(lq *kueue.LocalQueue, priorityClass string, minCount int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.LocalQueueAdmittedUntilReadyWaitTime, gomega.BeNumerically(">=", minCount), lq.Name, lq.Namespace, priorityClass, roletracker.RoleStandalone)
}

func ExpectLocalQueueReservedWaitTimeMetric(lq *kueue.LocalQueue, priorityClass string, count int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.LocalQueueQuotaReservedWaitTime, gomega.Equal(count), lq.Name, lq.Namespace, priorityClass, roletracker.RoleStandalone)
}

func ExpectEvictedWorkloadsTotalMetric(cqName, reason, underlyingCause, priorityClass string, v int) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.EvictedWorkloadsTotal, v,
		cqName, reason, underlyingCause, priorityClass, roletracker.RoleStandalone)
}

func ExpectTASNodeReplacementsTotalMetric(cqName string, result metrics.TASNodeReplacementResult, v int) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.TASNodeReplacementsTotal, v,
		cqName, string(result), roletracker.RoleStandalone)
}

func ExpectPodsReadyToEvictedTimeSeconds(cqName, reason, underlyingCause string, v int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.PodsReadyToEvictedTimeSeconds, gomega.Equal(v), cqName, reason, underlyingCause, roletracker.RoleStandalone)
}

func ExpectEvictedWorkloadsOnceTotalMetric(cqName string, reason, underlyingCause, priorityClass string, v int) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.EvictedWorkloadsOnceTotal, v,
		cqName, reason, underlyingCause, priorityClass, roletracker.RoleStandalone)
}

func ExpectLQEvictedWorkloadsTotalMetric(lq *kueue.LocalQueue, reason, underlyingCause, priorityClass string, v int, customLabels ...string) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.LocalQueueEvictedWorkloadsTotal, v,
		append([]string{lq.Name, lq.Namespace, reason, underlyingCause, priorityClass, roletracker.RoleStandalone}, customLabels...)...)
}

func ExpectPreemptedWorkloadsTotalMetric(preemptorCqName, reason string, v int) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.PreemptedWorkloadsTotal, v,
		preemptorCqName, reason, roletracker.RoleStandalone)
}

// ExpectWorkloadEvictionLatencyHistogramMetricAtLeast asserts bucket sample count for workload_eviction_latency_seconds.
func ExpectWorkloadEvictionLatencyHistogramMetricAtLeast(cqName kueue.ClusterQueueReference, reason string, minCount int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.WorkloadEvictionLatencySeconds, gomega.BeNumerically(">=", minCount), string(cqName), reason, roletracker.RoleStandalone)
}

func ExpectQuotaReservedWorkloadsTotalMetric(cq *kueue.ClusterQueue, priorityClass string, v int) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.QuotaReservedWorkloadsTotal, v,
		cq.Name, priorityClass, roletracker.RoleStandalone)
}

func ExpectQuotaReservedWaitTimeMetric(cq *kueue.ClusterQueue, priorityClass string, count int) {
	ginkgo.GinkgoHelper()
	expectHistogramMetric(metrics.QuotaReservedWaitTime, gomega.Equal(count), cq.Name, priorityClass, roletracker.RoleStandalone)
}

func ExpectFinishedWorkloadsTotalMetric(cq *kueue.ClusterQueue, priorityClass string, v int) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.FinishedWorkloadsTotal, v,
		cq.Name, priorityClass, roletracker.RoleStandalone)
}

func ExpectLQFinishedWorkloadsTotalMetric(lq *kueue.LocalQueue, priorityClass string, value int) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.LocalQueueFinishedWorkloadsTotal, value,
		lq.Name, lq.Namespace, priorityClass, roletracker.RoleStandalone)
}

func ExpectFinishedWorkloadsGaugeMetric(cq *kueue.ClusterQueue, count int) {
	ginkgo.GinkgoHelper()
	lvs := []string{cq.Name, roletracker.RoleStandalone}
	expectGaugeMetric(metrics.FinishedWorkloads, lvs, gomega.Equal(float64(count)))
}

func ExpectLQFinishedWorkloadsGaugeMetric(lq *kueue.LocalQueue, count int) {
	ginkgo.GinkgoHelper()
	lvs := []string{lq.Name, lq.Namespace, roletracker.RoleStandalone}
	expectGaugeMetric(metrics.LocalQueueFinishedWorkloads, lvs, gomega.Equal(float64(count)))
}

// expectCounterMetricWithTimeout polls a Prometheus counter metric until its value
// matches the expected count or the custom timeout duration expires. It utilizes
// gomega.Eventually to gracefully retry assertions without crashing the test harness.
func expectCounterMetricWithTimeout(metric *prometheus.CounterVec, count int, timeout time.Duration, lvs ...string) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		v, err := testutil.GetCounterMetricValue(metric.WithLabelValues(lvs...))
		g.Expect(err).ToNot(gomega.HaveOccurred())
		g.Expect(int(v)).Should(gomega.Equal(count))
	}, timeout, Interval).Should(gomega.Succeed())
}

func expectCounterMetric(metric *prometheus.CounterVec, count int, lvs ...string) {
	ginkgo.GinkgoHelper()
	expectCounterMetricWithTimeout(metric, count, Timeout, lvs...)
}

func ExpectLQAdmissionWaitTimeMetric(lq *kueue.LocalQueue, priorityClass string, count int, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{lq.Name, lq.Namespace, priorityClass, roletracker.RoleStandalone}, customLabels...)
	expectHistogramMetric(metrics.LocalQueueAdmissionWaitTime, gomega.Equal(count), lvs...)
}

func ExpectLQWorkloadCreationLatencyMetric(lq *kueue.LocalQueue, jobKind string, count int, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{lq.Name, lq.Namespace, jobKind, roletracker.RoleStandalone}, customLabels...)
	expectHistogramMetric(metrics.LocalQueueWorkloadCreationLatency, gomega.Equal(count), lvs...)
}

// ExpectNoLQWorkloadCreationLatencyMetric collects the series instead of calling
// WithLabelValues, which would create the series it checks for.
func ExpectNoLQWorkloadCreationLatencyMetric(lq *kueue.LocalQueue) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueWorkloadCreationLatency,
			map[string]string{"name": lq.Name, "namespace": lq.Namespace})).To(gomega.BeEmpty())
	}, Timeout, Interval).Should(gomega.Succeed())
}

func ExpectClusterQueueStatusMetric(cq *kueue.ClusterQueue, status metrics.ClusterQueueStatus, customLabelValues ...string) {
	ginkgo.GinkgoHelper()
	for i, s := range metrics.CQStatuses {
		var wantV float64
		if metrics.CQStatuses[i] == status {
			wantV = 1
		}
		lvs := append([]string{cq.Name, string(s), roletracker.RoleStandalone}, customLabelValues...)
		expectGaugeMetric(metrics.ClusterQueueByStatus, lvs, gomega.Equal(wantV), "cluster_queue_status with status=%s", s)
	}
}

func ExpectClusterQueueWeightedShareMetric(cq *kueue.ClusterQueue, value float64) {
	ginkgo.GinkgoHelper()
	lvs := []string{cq.Name, string(cq.Spec.CohortName), roletracker.RoleStandalone}
	expectGaugeMetric(metrics.ClusterQueueWeightedShare, lvs, gomega.Equal(value))
}

func ExpectLocalQueueResourceMetric(queue *kueue.LocalQueue, flavorName, resourceName string, value float64) {
	ginkgo.GinkgoHelper()
	lvs := []string{queue.Name, queue.Namespace, flavorName, resourceName, roletracker.RoleStandalone}
	expectGaugeMetric(metrics.LocalQueueResourceUsage, lvs, gomega.Equal(value))
}

func ExpectLocalQueueResourceReservationsMetric(queue *kueue.LocalQueue, flavorName, resourceName string, value float64) {
	ginkgo.GinkgoHelper()
	lvs := []string{queue.Name, queue.Namespace, flavorName, resourceName, roletracker.RoleStandalone}
	expectGaugeMetric(metrics.LocalQueueResourceReservations, lvs, gomega.Equal(value))
}

func ExpectCQResourceNominalQuota(cq *kueue.ClusterQueue, flavor, resource string, value float64) {
	ginkgo.GinkgoHelper()
	lvs := []string{string(cq.Spec.CohortName), cq.Name, flavor, resource, roletracker.RoleStandalone}
	expectGaugeMetric(metrics.ClusterQueueResourceNominalQuota, lvs, gomega.Equal(value))
}

func ExpectCQResourceBorrowingQuota(cq *kueue.ClusterQueue, flavor, resource string, value float64) {
	ginkgo.GinkgoHelper()
	lvs := []string{string(cq.Spec.CohortName), cq.Name, flavor, resource, roletracker.RoleStandalone}
	expectGaugeMetric(metrics.ClusterQueueResourceBorrowingLimit, lvs, gomega.Equal(value))
}

func ExpectCQResourceReservations(cq *kueue.ClusterQueue, flavor, resource string, value float64) {
	ginkgo.GinkgoHelper()
	lvs := []string{string(cq.Spec.CohortName), cq.Name, flavor, resource, roletracker.RoleStandalone}
	expectGaugeMetric(metrics.ClusterQueueResourceReservations, lvs, gomega.Equal(value))
}

func ExpectCQResourcePendingMetric(cq *kueue.ClusterQueue, resource string, matcher gomegatypes.GomegaMatcher) {
	ginkgo.GinkgoHelper()
	lvs := []string{cq.Name, resource, roletracker.RoleStandalone}
	expectGaugeMetric(metrics.ClusterQueueResourcePending, lvs, matcher)
}

func expectHistogramMetric(metric *prometheus.HistogramVec, matcher gomegatypes.GomegaMatcher, lvs ...string) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		v, err := testutil.GetHistogramMetricCount(metric.WithLabelValues(lvs...))
		g.Expect(err).ToNot(gomega.HaveOccurred())
		g.Expect(int(v)).Should(matcher)
	}, Timeout, Interval).Should(gomega.Succeed())
}

func expectGaugeMetric(metric *prometheus.GaugeVec, lvs []string, matcher gomegatypes.GomegaMatcher, msgAndArgs ...any) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		v, err := testutil.GetGaugeMetricValue(metric.WithLabelValues(lvs...))
		g.Expect(err).ToNot(gomega.HaveOccurred())
		g.Expect(v).Should(matcher, msgAndArgs...)
	}, Timeout, Interval).Should(gomega.Succeed())
}

func ExpectCohortSubtreeQuotaGaugeMetric(cohortName string, flavor, resource string, count float64, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{cohortName, flavor, resource, roletracker.RoleStandalone}, customLabels...)
	expectGaugeMetric(metrics.CohortSubtreeQuota, lvs, gomega.Equal(count))
}

func ExpectCohortSubtreeQuotaGaugeMetricCleaned(cohortName, flavor, resource string, customLabels ...string) {
	ginkgo.GinkgoHelper()
	ExpectCohortSubtreeQuotaGaugeMetric(cohortName, flavor, resource, 0, customLabels...)
}

func ExpectCohortSubtreeAdmittedWorkloadsTotalMetric(cohortName kueue.CohortReference, priorityClass string, v int, customLabels ...string) {
	ginkgo.GinkgoHelper()
	expectCounterMetric(metrics.CohortSubtreeAdmittedWorkloadsTotal, v,
		append([]string{string(cohortName), priorityClass, roletracker.RoleStandalone}, customLabels...)...)
}

func ExpectCohortSubtreeResourceReservationsGaugeMetric(cohortName string, flavor, resource string, count float64, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{cohortName, flavor, resource, roletracker.RoleStandalone}, customLabels...)
	expectGaugeMetric(metrics.CohortSubtreeResourceReservations, lvs, gomega.Equal(count))
}

func ExpectCohortSubtreeResourceReservationsGaugeMetricCleaned(cohortName, flavor, resource string, customLabels ...string) {
	ginkgo.GinkgoHelper()
	ExpectCohortSubtreeResourceReservationsGaugeMetric(cohortName, flavor, resource, 0, customLabels...)
}

func ExpectAdmittedActiveWorkloadsGaugeMetric(clusterQueue kueue.ClusterQueueReference, count float64, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{string(clusterQueue), roletracker.RoleStandalone}, customLabels...)
	expectGaugeMetric(metrics.AdmittedActiveWorkloads, lvs, gomega.Equal(count))
}

func ExpectLQAdmittedActiveWorkloadsGaugeMetric(lq *kueue.LocalQueue, count float64, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{lq.Name, lq.Namespace, roletracker.RoleStandalone}, customLabels...)
	expectGaugeMetric(metrics.LocalQueueAdmittedActiveWorkloads, lvs, gomega.Equal(count))
}

// expectCollectedGaugeMetric asserts on an existing GaugeVec series via Collect
// without calling WithLabelValues, which would materialize a missing series at 0.
func expectCollectedGaugeMetric(metric *prometheus.GaugeVec, lvs []string, matcher gomegatypes.GomegaMatcher, msgAndArgs ...any) {
	ginkgo.GinkgoHelper()
	descCh := make(chan *prometheus.Desc, 1)
	metric.Describe(descCh)
	desc := <-descCh

	expectedMetric, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, 0, lvs...)
	gomega.Expect(err).ToNot(gomega.HaveOccurred())
	var expectedDTO dto.Metric
	gomega.Expect(expectedMetric.Write(&expectedDTO)).To(gomega.Succeed())
	expectedLabels := make(map[string]string, len(expectedDTO.Label))
	for _, lp := range expectedDTO.Label {
		expectedLabels[lp.GetName()] = lp.GetValue()
	}

	gomega.Eventually(func(g gomega.Gomega) {
		dps := testingmetrics.CollectFilteredGaugeVec(metric, expectedLabels)
		var exact []testingmetrics.MetricDataPoint
		for _, dp := range dps {
			if len(dp.Labels) == len(expectedLabels) {
				exact = append(exact, dp)
			}
		}
		g.Expect(exact).To(gomega.HaveLen(1), "expected 1 series with labels %v", expectedLabels)
		g.Expect(exact[0].Value).Should(matcher, msgAndArgs...)
	}, Timeout, Interval).Should(gomega.Succeed())
}

func ExpectPodsReadyActiveWorkloadsGaugeMetric(clusterQueue kueue.ClusterQueueReference, count float64, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{string(clusterQueue), roletracker.RoleStandalone}, customLabels...)
	expectCollectedGaugeMetric(metrics.PodsReadyActiveWorkloads, lvs, gomega.Equal(count))
}

func ExpectLQPodsReadyActiveWorkloadsGaugeMetric(lq *kueue.LocalQueue, count float64, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{lq.Name, lq.Namespace, roletracker.RoleStandalone}, customLabels...)
	expectCollectedGaugeMetric(metrics.LocalQueuePodsReadyActiveWorkloads, lvs, gomega.Equal(count))
}

func ExpectCohortSubtreeAdmittedActiveWorkloadsGaugeMetric(cohortName kueue.CohortReference, count float64) {
	ginkgo.GinkgoHelper()
	lvs := []string{string(cohortName), roletracker.RoleStandalone}
	expectGaugeMetric(metrics.CohortSubtreeAdmittedActiveWorkloads, lvs, gomega.Equal(count))
}

func ExpectCohortInfoMetric(cohortName, parentCohort, rootCohort string, count float64, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{cohortName, parentCohort, rootCohort, "", roletracker.RoleStandalone}, customLabels...)
	expectGaugeMetric(metrics.CohortInfo, lvs, gomega.Equal(count))
}

func ExpectCohortInfoWithDynamicQuotaOrchestratorMetric(cohortName, parentCohort, rootCohort, dynamicQuotaOrchestrator string, count float64, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{cohortName, parentCohort, rootCohort, dynamicQuotaOrchestrator, roletracker.RoleStandalone}, customLabels...)
	expectGaugeMetric(metrics.CohortInfo, lvs, gomega.Equal(count))
}

func ExpectClusterQueueInfoMetric(cqName, parentCohort, rootCohort string, count float64, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{cqName, parentCohort, rootCohort, "", roletracker.RoleStandalone}, customLabels...)
	expectGaugeMetric(metrics.ClusterQueueInfo, lvs, gomega.Equal(count))
}

func ExpectClusterQueueInfoWithDynamicQuotaOrchestratorMetric(cqName, parentCohort, rootCohort, dynamicQuotaOrchestrator string, count float64, customLabels ...string) {
	ginkgo.GinkgoHelper()
	lvs := append([]string{cqName, parentCohort, rootCohort, dynamicQuotaOrchestrator, roletracker.RoleStandalone}, customLabels...)
	expectGaugeMetric(metrics.ClusterQueueInfo, lvs, gomega.Equal(count))
}

func ExpectPodSchedulingGateRemovalSecondsMetricLessOrEqual(name string, cqName kueue.ClusterQueueReference, isGroup bool, count int) {
	ginkgo.GinkgoHelper()
	matcher := gomega.Equal(count)
	expectHistogramMetric(metrics.PodSchedulingGateRemovalSeconds, matcher, name, string(cqName), strconv.FormatBool(isGroup), roletracker.RoleStandalone)
}

// SuccessfulReconciles returns the current value of
// controller_runtime_reconcile_total{controller=controllerName, result="success"}.
// The counter is controller-wide and increments on a successful reconcile of
// any object handled by controllerName, not only a specific object created by
// the caller.
func SuccessfulReconciles(controllerName string) float64 {
	ginkgo.GinkgoHelper()
	families, err := controllermetrics.Registry.Gather()
	gomega.Expect(err).Should(gomega.Succeed())
	for _, family := range families {
		if family.GetName() != "controller_runtime_reconcile_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			var controller, result string
			for _, label := range metric.GetLabel() {
				switch label.GetName() {
				case "controller":
					controller = label.GetValue()
				case "result":
					result = label.GetValue()
				}
			}
			if controller == controllerName && result == "success" {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// ExpectSuccessfulReconcile waits until SuccessfulReconciles(controllerName) is above before.
func ExpectSuccessfulReconcile(controllerName string, before float64) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(SuccessfulReconciles(controllerName)).Should(gomega.BeNumerically(">", before))
	}, Timeout, Interval).Should(gomega.Succeed())
}

func ExpectCQDRADevicesReservedMetric(cq *kueue.ClusterQueue, deviceClass, flavor string, value float64) {
	ginkgo.GinkgoHelper()
	expectDRAGauge("kueue_cluster_queue_dra_devices_reserved", map[string]string{
		"cluster_queue": cq.Name, "device_class": deviceClass, "replica_role": roletracker.RoleStandalone, "flavor": flavor,
	}, gomega.Equal(value))
}

func ExpectCQDRADevicesPendingMetric(cq *kueue.ClusterQueue, deviceClass string, matcher gomegatypes.GomegaMatcher) {
	ginkgo.GinkgoHelper()
	expectDRAGauge("kueue_cluster_queue_dra_devices_pending", map[string]string{
		"cluster_queue": cq.Name, "device_class": deviceClass, "replica_role": roletracker.RoleStandalone,
	}, matcher)
}

// ExpectNoCQDRADevicesReservedMetric observes removal without touching the GaugeVec.
func ExpectNoCQDRADevicesReservedMetric(cq *kueue.ClusterQueue, deviceClass, flavor string) {
	ginkgo.GinkgoHelper()
	labels := map[string]string{
		"cluster_queue": cq.Name, "device_class": deviceClass, "replica_role": roletracker.RoleStandalone, "flavor": flavor,
	}
	gomega.Eventually(func(g gomega.Gomega) {
		_, found, err := findDRAGauge("kueue_cluster_queue_dra_devices_reserved", labels)
		g.Expect(err).To(gomega.Succeed())
		g.Expect(found).To(gomega.BeFalse())
	}, Timeout, Interval).Should(gomega.Succeed())
}

// Observe the registered series without creating a zero-valued series during lookup.
func expectDRAGauge(name string, labels map[string]string, matcher gomegatypes.GomegaMatcher) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(func(g gomega.Gomega) {
		value, found, err := findDRAGauge(name, labels)
		g.Expect(err).To(gomega.Succeed())
		g.Expect(found).To(gomega.BeTrue(), "missing metric %s with labels %v", name, labels)
		g.Expect(value).To(matcher)
	}, Timeout, Interval).Should(gomega.Succeed())
}

func findDRAGauge(name string, labels map[string]string) (float64, bool, error) {
	families, err := controllermetrics.Registry.Gather()
	if err != nil {
		return 0, false, err
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			matched := 0
			for _, label := range metric.GetLabel() {
				if v, ok := labels[label.GetName()]; ok && v == label.GetValue() {
					matched++
				}
			}
			if matched == len(labels) {
				return metric.GetGauge().GetValue(), true, nil
			}
		}
	}
	return 0, false, nil
}
