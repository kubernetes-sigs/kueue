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
	"maps"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/version"
)

type AdmissionResult string
type ClusterQueueStatus string

type LocalQueueReference struct {
	Name      kueue.LocalQueueName
	Namespace string
}

type PreemptionTargetRecomputationResult string

type RefillStopReason string

type TASNodeReplacementResult string

const (
	AdmissionResultSuccess      AdmissionResult = "success"
	AdmissionResultInadmissible AdmissionResult = "inadmissible"

	PendingStatusActive       = "active"
	PendingStatusInadmissible = "inadmissible"

	// PreemptionTargetRecomputationResultNewTargets is recorded when the
	// recomputation selects non-overlapping preemption targets.
	PreemptionTargetRecomputationResultNewTargets PreemptionTargetRecomputationResult = "new_targets"
	// PreemptionTargetRecomputationResultDeferredFit is recorded when the
	// workload will fit only after earlier preemptions in the cycle complete.
	PreemptionTargetRecomputationResultDeferredFit PreemptionTargetRecomputationResult = "deferred_fit"
	// PreemptionTargetRecomputationResultSkipped is recorded when the
	// recomputation does not resolve the overlap and the workload is skipped.
	PreemptionTargetRecomputationResultSkipped PreemptionTargetRecomputationResult = "skipped"

	// RefillStopReasonSecondPass is recorded when refill stops because the
	// admitted workload already held quota before the scheduling cycle.
	RefillStopReasonSecondPass RefillStopReason = "SecondPassAdmission"
	// RefillStopReasonVariantAdmitted is recorded when refill stops because a
	// concurrent admission variant was admitted in the cycle.
	RefillStopReasonVariantAdmitted RefillStopReason = "VariantAdmitted"
	// RefillStopReasonNoFreeCapacity is recorded when refill stops because the
	// ClusterQueue has no free capacity left while workloads remain queued.
	RefillStopReasonNoFreeCapacity RefillStopReason = "NoFreeCapacity"
	// RefillStopReasonBudgetExhausted is recorded when refill stops because the
	// cycle's refill budget is exhausted while workloads remain queued.
	RefillStopReasonBudgetExhausted RefillStopReason = "BudgetExhausted"
	// RefillStopReasonQueueEmpty is recorded when refill stops because the
	// ClusterQueue has no queued workloads left to pull in.
	RefillStopReasonQueueEmpty RefillStopReason = "QueueEmpty"
	// RefillStopReasonSuccessorNotNominated is recorded when a refilled
	// workload was popped mid-cycle but could not be nominated or was already accounted for.
	RefillStopReasonSuccessorNotNominated RefillStopReason = "SuccessorNotNominated"

	// TASNodeReplacementResultReplaced is recorded when a scheduling cycle
	// re-admits a workload and the new topology assignment no longer uses the
	// unhealthy node that was next in line. When TASReplaceMultipleFailedNodes
	// is enabled and every Pod in a PodSet group is on an unhealthy node, that
	// cycle places the whole group again at once instead of replacing one node
	// at a time; the counter increments once for that cycle rather than once
	// per node.
	TASNodeReplacementResultReplaced TASNodeReplacementResult = "replaced"
	// TASNodeReplacementResultNoReplacement is recorded when fail-fast eviction
	// completes because no replacement fit. A skipped eviction is not recorded.
	TASNodeReplacementResultNoReplacement TASNodeReplacementResult = "no_replacement"
	// TASNodeReplacementResultMultipleNodeFailures is recorded when the node
	// controller finishes evicting a workload because another node failed while
	// replacement was already in progress. A skipped eviction is not recorded.
	TASNodeReplacementResultMultipleNodeFailures TASNodeReplacementResult = "multiple_node_failures"

	// CQStatusPending means the ClusterQueue is accepted but not yet active,
	// this can be because of:
	// - a missing ResourceFlavor referenced by the ClusterQueue
	// - a missing or inactive AdmissionCheck referenced by the ClusterQueue
	// - the ClusterQueue is stopped
	// In this state, the ClusterQueue can't admit new workloads and its quota can't be borrowed
	// by other active ClusterQueues in the cohort.
	CQStatusPending ClusterQueueStatus = "pending"
	// CQStatusActive means the ClusterQueue can admit new workloads and its quota
	// can be borrowed by other ClusterQueues in the cohort.
	CQStatusActive ClusterQueueStatus = "active"
	// CQStatusTerminating means the clusterQueue is in pending deletion.
	CQStatusTerminating ClusterQueueStatus = "terminating"
)

var (
	CQStatuses = []ClusterQueueStatus{CQStatusPending, CQStatusActive, CQStatusTerminating}

	// Metrics tied to the Kueue process

	// Unlike the metrics below, this one is built here rather than in InitMetricVectors:
	// init() calls InitMetricVectors before the feature gates are parsed, so seeding it
	// there would record the compile-time defaults instead of the running configuration.
	// It is likewise not passed through trackGaugeVec, because feature gates describe the
	// process, not a queue, so the values must survive a leader-election role change.
	//
	// +metricsdoc:group=health
	// +metricsdoc:labels=name="the name of the Kueue feature gate",stage="one of `ALPHA`, `BETA`, `DEPRECATED`, or empty for a generally available gate"
	featureEnabled = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "feature_enabled",
			Help: `Reports the enablement of each Kueue feature gate: 1 if enabled, 0 if disabled.
The label 'stage' reports the maturity of the gate at the running version and can have the following values:
- "ALPHA" and "BETA" mean the gate is at that stage and may still be changed or removed.
- "DEPRECATED" means the gate is scheduled for removal.
- "" (empty) means the gate is generally available.`,
		}, []string{"name", "stage"},
	)

	// Metrics tied to the scheduler

	// +metricsdoc:group=health
	// +metricsdoc:labels=result="possible values are `success` or `inadmissible`",replica_role="one of `leader`, `follower`, or `standalone`"
	AdmissionAttemptsTotal *prometheus.CounterVec

	// +metricsdoc:group=health
	// +metricsdoc:labels=result="possible values are `success` or `inadmissible`",replica_role="one of `leader`, `follower`, or `standalone`"
	admissionAttemptDuration *prometheus.HistogramVec

	// +metricsdoc:group=health
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",cluster="the name of the worker cluster",replica_role="one of `leader`, `follower`, or `standalone`"
	MultiKueueWorkloadsDispatchedTotal *prometheus.CounterVec

	// +metricsdoc:group=health
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",cluster="the name of the worker cluster",replica_role="one of `leader`, `follower`, or `standalone`"
	MultiKueueWorkloadsAdmittedTotal *prometheus.CounterVec

	// +metricsdoc:group=health
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",cluster="the name of the worker cluster",reason="the eviction reason reported by the worker cluster",replica_role="one of `leader`, `follower`, or `standalone`"
	MultiKueueWorkloadsEvictedTotal *prometheus.CounterVec

	// +metricsdoc:group=health
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",dispatcher="the name of the MultiKueue dispatcher that nominated the worker clusters",replica_role="one of `leader`, `follower`, or `standalone`"
	MultiKueueWorkloadNominationRounds *prometheus.HistogramVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	AdmissionCyclePreemptionSkips *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",result="one of `new_targets`, `deferred_fit`, or `skipped`",replica_role="one of `leader`, `follower`, or `standalone`"
	PreemptionTargetRecomputationsTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",reason="one of `SecondPassAdmission`, `VariantAdmitted`, `NoFreeCapacity`, `BudgetExhausted`, `QueueEmpty`, or `SuccessorNotNominated`",replica_role="one of `leader`, `follower`, or `standalone`"
	RefillStopsTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",result="one of `replaced`, `no_replacement`, or `multiple_node_failures`",replica_role="one of `leader`, `follower`, or `standalone`"
	TASNodeReplacementsTotal *prometheus.CounterVec

	// Metrics tied to the queue system.

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=git_version="git version",git_commit="git commit",build_date="build date",go_version="go version",compiler="compiler",platform="platform"
	buildInfo *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",status="status label (varies by metric)",replica_role="one of `leader`, `follower`, or `standalone`"
	PendingWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",status="one of `active` or `inadmissible`",replica_role="one of `leader`, `follower`, or `standalone`"
	PendingSchedulingHashes *prometheus.GaugeVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",status="status label (varies by metric)",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueuePendingWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	FinishedWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueFinishedWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	QuotaReservedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueQuotaReservedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	FinishedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueFinishedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	ExecutionTimeSeconds *prometheus.HistogramVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueExecutionTimeSeconds *prometheus.HistogramVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	QuotaReservedWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",reason="eviction or preemption reason",underlying_cause="root cause for eviction",replica_role="one of `leader`, `follower`, or `standalone`"
	PodsReadyToEvictedTimeSeconds *prometheus.HistogramVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueQuotaReservedWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	AdmittedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueAdmittedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	AdmissionWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=optional_wait_for_pods_ready
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	QueuedUntilReadyWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=optional_wait_for_pods_ready
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	AdmittedUntilReadyWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=optional_wait_for_pods_ready
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	WorkloadRecoveryWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueAdmissionWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	AdmissionChecksWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueAdmissionChecksWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=optional_wait_for_pods_ready
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueQueuedUntilReadyWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=optional_wait_for_pods_ready
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueAdmittedUntilReadyWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=optional_wait_for_pods_ready
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueWorkloadRecoveryWaitTime *prometheus.HistogramVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",reason="eviction or preemption reason",underlying_cause="root cause for eviction",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	EvictedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	ReplacedWorkloadSlicesTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue, or empty when the pod group has no queue name or its LocalQueue or ClusterQueue is not found",replica_role="one of `leader`, `follower`, or `standalone`"
	ExcessPodsDeletedTotal *prometheus.CounterVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",reason="eviction or preemption reason",underlying_cause="root cause for eviction",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueEvictedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",reason="eviction or preemption reason",underlying_cause="root cause for eviction",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	EvictedWorkloadsOnceTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=preempting_cluster_queue="the ClusterQueue executing preemption",reason="eviction or preemption reason",replica_role="one of `leader`, `follower`, or `standalone`"
	PreemptedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=preempting_cluster_queue="the ClusterQueue executing preemption",reason="eviction or preemption reason",replica_role="one of `leader`, `follower`, or `standalone`"
	PartiallyPreemptedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the evicted workload's ClusterQueue from status.admission on the workload before quota was released (only present when the metric records a sample)",reason="eviction or preemption reason (same values as evicted_workloads_total)",replica_role="one of `leader`, `follower`, or `standalone`"
	WorkloadEvictionLatencySeconds *prometheus.HistogramVec

	// Metrics tied to the job framework

	// +metricsdoc:group=health
	// +metricsdoc:labels=job_kind="the kind of the job",replica_role="one of `leader`, `follower`, or `standalone`"
	WorkloadCreationLatency *prometheus.HistogramVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",job_kind="the kind of the job",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueWorkloadCreationLatency *prometheus.HistogramVec

	// +metricsdoc:group=health
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",is_group="whether the gate removal applies to a pod group or a single pod",name="one of `kueue.x-k8s.io/topology`, `kueue.x-k8s.io/admission`, or `kueue.x-k8s.io/elastic-job`",replica_role="one of `leader`, `follower`, or `standalone`"
	PodSchedulingGateRemovalSeconds *prometheus.HistogramVec

	// Metrics tied to the cache.

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	ReservingActiveWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueReservingActiveWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	AdmittedActiveWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueAdmittedActiveWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	PodsReadyActiveWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueuePodsReadyActiveWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",status="one of `pending`, `active`, or `terminated`",replica_role="one of `leader`, `follower`, or `standalone`"
	ClusterQueueByStatus *prometheus.GaugeVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",active="one of `True`, `False`, or `Unknown`",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueByStatus *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",reason="the reason why the workload is not admitted",underlying_cause="the underlying cause for the quota reservation deficit",replica_role="one of `leader`, `follower`, or `standalone`"
	UnadmittedWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",cluster_queue="the name of the ClusterQueue",reason="the reason why the workload is not admitted",underlying_cause="the underlying cause for the quota reservation deficit",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueUnadmittedWorkloads *prometheus.GaugeVec

	// Optional cluster queue metrics

	// +metricsdoc:group=optional_clusterqueue_resources
	// +metricsdoc:labels=cohort="the name of the Cohort",cluster_queue="the name of the ClusterQueue",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	ClusterQueueResourceReservations *prometheus.GaugeVec

	// +metricsdoc:group=optional_clusterqueue_resources
	// +metricsdoc:labels=cohort="the name of the Cohort",cluster_queue="the name of the ClusterQueue",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	ClusterQueueResourceUsage *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	ClusterQueueResourcePending *prometheus.GaugeVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueResourceReservations *prometheus.GaugeVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueResourceUsage *prometheus.GaugeVec

	// +metricsdoc:group=localqueue
	// +metricsdoc:labels=name="the name of the LocalQueue",namespace="the namespace of the LocalQueue",cluster_queue="the name of the ClusterQueue",replica_role="one of `leader`, `follower`, or `standalone`"
	LocalQueueAdmissionFairSharingUsage *prometheus.GaugeVec

	// +metricsdoc:group=optional_clusterqueue_resources
	// +metricsdoc:labels=cohort="the name of the Cohort",cluster_queue="the name of the ClusterQueue",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	ClusterQueueResourceNominalQuota *prometheus.GaugeVec

	// +metricsdoc:group=optional_clusterqueue_resources
	// +metricsdoc:labels=cohort="the name of the Cohort",cluster_queue="the name of the ClusterQueue",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	ClusterQueueResourceBorrowingLimit *prometheus.GaugeVec

	// +metricsdoc:group=optional_clusterqueue_resources
	// +metricsdoc:labels=cohort="the name of the Cohort",cluster_queue="the name of the ClusterQueue",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	ClusterQueueResourceLendingLimit *prometheus.GaugeVec

	// +metricsdoc:group=optional_clusterqueue_resources
	// +metricsdoc:labels=cohort="the name of the Cohort",cluster_queue="the name of the ClusterQueue",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	ClusterQueueLendableUnusedQuota *prometheus.GaugeVec

	// +metricsdoc:group=optional_clusterqueue_resources
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",cohort="the name of the Cohort",replica_role="one of `leader`, `follower`, or `standalone`"
	ClusterQueueWeightedShare *prometheus.GaugeVec

	// +metricsdoc:group=cohort
	// +metricsdoc:labels=cohort="the name of the Cohort",replica_role="one of `leader`, `follower`, or `standalone`"
	CohortWeightedShare *prometheus.GaugeVec

	// +metricsdoc:group=cohort
	// +metricsdoc:labels=cohort="the name of the Cohort",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	CohortSubtreeQuota *prometheus.GaugeVec

	// +metricsdoc:group=cohort
	// +metricsdoc:labels=cohort="the name of the Cohort",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	CohortLendableUnusedQuota *prometheus.GaugeVec

	// +metricsdoc:group=cohort
	// +metricsdoc:labels=cohort="the name of the Cohort",priority_class="the priority class name",replica_role="one of `leader`, `follower`, or `standalone`"
	CohortSubtreeAdmittedWorkloadsTotal *prometheus.CounterVec

	// +metricsdoc:group=cohort
	// +metricsdoc:labels=cohort="the name of the Cohort",flavor="the resource flavor name",resource="the resource name",replica_role="one of `leader`, `follower`, or `standalone`"
	CohortSubtreeResourceReservations *prometheus.GaugeVec

	// +metricsdoc:group=cohort
	// +metricsdoc:labels=cohort="the name of the Cohort",replica_role="one of `leader`, `follower`, or `standalone`"
	CohortSubtreeAdmittedActiveWorkloads *prometheus.GaugeVec

	// +metricsdoc:group=cohort
	// +metricsdoc:labels=cohort="the name of the Cohort",parent_cohort="the direct parent Cohort name, empty if this Cohort has no parent",root_cohort="the root Cohort name in the hierarchy",dynamic_quota_orchestrator="name of the dynamic quota orchestrator, empty if none or if its effective quota is not active",replica_role="one of `leader`, `follower`, or `standalone`"
	CohortInfo *prometheus.GaugeVec

	// +metricsdoc:group=clusterqueue
	// +metricsdoc:labels=cluster_queue="the name of the ClusterQueue",parent_cohort="the direct parent Cohort name, empty if this ClusterQueue has no Cohort",root_cohort="the root Cohort name in the hierarchy, empty if this ClusterQueue has no Cohort",dynamic_quota_orchestrator="name of the dynamic quota orchestrator, empty if none or if its effective quota is not active",replica_role="one of `leader`, `follower`, or `standalone`"
	ClusterQueueInfo *prometheus.GaugeVec
)

type gaugeCleanupScope uint8

const (
	gaugeCleanupScopeRole gaugeCleanupScope = iota
	gaugeCleanupScopeClusterQueue
	gaugeCleanupScopeClusterQueueCache
	gaugeCleanupScopeClusterQueueResource
	gaugeCleanupScopeLocalQueue
	gaugeCleanupScopeLocalQueueCache
	gaugeCleanupScopeLocalQueueResource
	gaugeCleanupScopeCohort
)

var gaugeVecsByScope map[gaugeCleanupScope][]*prometheus.GaugeVec

func trackGaugeVec(g *prometheus.GaugeVec, scopes ...gaugeCleanupScope) *prometheus.GaugeVec {
	gaugeVecsByScope[gaugeCleanupScopeRole] = append(gaugeVecsByScope[gaugeCleanupScopeRole], g)
	for _, scope := range scopes {
		gaugeVecsByScope[scope] = append(gaugeVecsByScope[scope], g)
	}
	return g
}

func InitMetricVectors(cl *CustomLabels) {
	gaugeVecsByScope = make(map[gaugeCleanupScope][]*prometheus.GaugeVec)

	cohortMetricLabels := cl.LabelNames(configapi.SourceKindCohort)
	clusterQueueMetricsLabels := cl.LabelNames(configapi.SourceKindClusterQueue)
	localQueueMetricsLabels := cl.LabelNames(configapi.SourceKindLocalQueue)

	AdmissionAttemptsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "admission_attempts_total",
			Help: `The total number of attempts to admit workloads.
Each admission attempt might try to admit more than one workload.
The label 'result' can have the following values:
- 'success' means that at least one workload was admitted.,
- 'inadmissible' means that no workload was admitted.`,
		}, []string{"result", "replica_role"},
	)

	admissionAttemptDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "admission_attempt_duration_seconds",
			Help: `The latency of an admission attempt.
The label 'result' can have the following values:
- 'success' means that at least one workload was admitted.,
- 'inadmissible' means that no workload was admitted.`,
		}, []string{"result", "replica_role"},
	)

	MultiKueueWorkloadsDispatchedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.MultiKueueName,
			Name:      "workloads_dispatched_total",
			Help:      `The total number of remote workloads created by the MultiKueue manager on a worker cluster, per 'cluster_queue' and 'cluster'.`,
		}, []string{"cluster_queue", "cluster", "replica_role"},
	)

	MultiKueueWorkloadsAdmittedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.MultiKueueName,
			Name:      "workloads_admitted_total",
			Help:      `The total number of remote workload admissions on a worker cluster, per 'cluster_queue' and 'cluster'. A workload may be counted more than once if it is evicted and re-admitted.`,
		}, []string{"cluster_queue", "cluster", "replica_role"},
	)

	MultiKueueWorkloadsEvictedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.MultiKueueName,
			Name:      "workloads_evicted_total",
			Help:      `The total number of remote workload evictions on a worker cluster, per 'cluster_queue', 'cluster' and 'reason'. A workload may be counted more than once if it is re-admitted and evicted again.`,
		}, []string{"cluster_queue", "cluster", "reason", "replica_role"},
	)

	MultiKueueWorkloadNominationRounds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.MultiKueueName,
			Name:      "workload_nomination_rounds",
			Help: `The number of nomination rounds a workload went through before a worker cluster admitted it, per 'cluster_queue' and 'dispatcher'. A nomination round is a change of the workload's nominated worker clusters, so the metric covers every dispatcher, including external ones. The AllAtOnce dispatcher reports 1 unless the connected worker clusters change while the workload waits.
A workload is observed once per admission, so it is observed again if it is evicted and re-admitted. Rounds are tracked in memory, so a workload that is being dispatched while the manager restarts is not observed, or is observed with fewer rounds.`,
			// Rounds are small integers, so exponential buckets would merge adjacent values.
			Buckets: prometheus.LinearBuckets(1, 1, 10),
		}, []string{"cluster_queue", "dispatcher", "replica_role"},
	)

	AdmissionCyclePreemptionSkips = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "admission_cycle_preemption_skips",
			Help: "The number of Workloads in the ClusterQueue that got preemption candidates " +
				"but had to be skipped because other ClusterQueues needed the same resources in the same cycle",
		}, append([]string{"cluster_queue", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(AdmissionCyclePreemptionSkips, gaugeCleanupScopeClusterQueue)

	PreemptionTargetRecomputationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "preemption_target_recomputations_total",
			Help: `The total number of preemption target recomputations triggered when a workload's preemption
targets overlap with targets selected by another workload in the same scheduling cycle.
The label 'result' can have the following values:
- 'new_targets' means the recomputation resolved the overlap by selecting non-overlapping targets.
- 'deferred_fit' means the workload will fit only after earlier preemptions in the cycle complete.
- 'skipped' means recomputation produced neither a deferred fit nor a fit with non-overlapping targets, including cases where overlap is removed but the workload still fails the fit check.
Globally configured custom ClusterQueue labels are also appended to the base labels.`,
		}, append([]string{"cluster_queue", "result", "replica_role"}, clusterQueueMetricsLabels...),
	)

	RefillStopsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "refill_stops_total",
			Help: `The total number of times FairSharingRefill stopped trying to pull a ClusterQueue's next workload after an admission in a scheduling cycle. Reported only when FairSharingRefill is enabled.
The label 'reason' can have the following values:
- 'SecondPassAdmission' means the admitted workload already held quota before the cycle.
- 'VariantAdmitted' means a concurrent admission variant was admitted in the cycle.
- 'NoFreeCapacity' means the ClusterQueue has no free capacity left while workloads remain queued.
- 'BudgetExhausted' means the refill budget was exhausted while workloads remain queued. The budget is shared by all ClusterQueues in a scheduling cycle, not kept per ClusterQueue, and the counter is incremented once per stop, not once per cycle.
- 'QueueEmpty' means the ClusterQueue has no queued workloads left.
- 'SuccessorNotNominated' means the popped successor could not be nominated or was already accounted for.
Globally configured custom ClusterQueue labels are also appended to the base labels.`,
		}, append([]string{"cluster_queue", "reason", "replica_role"}, clusterQueueMetricsLabels...),
	)

	TASNodeReplacementsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "tas_node_replacements_total",
			Help: `The total number of TAS failed node replacement outcomes, per ClusterQueue.
The label 'result' can have the following values:
- 'replaced' means a scheduling cycle re-admitted the workload and the new topology assignment no longer uses the unhealthy node that was next in line. When TASReplaceMultipleFailedNodes is enabled and every Pod in a PodSet group is on an unhealthy node, that cycle places the whole group again at once instead of replacing one node at a time; the counter increments once for that cycle rather than once per node.
- 'no_replacement' means fail-fast eviction completed because no replacement node fit. The counter is not incremented when that eviction writes nothing, or when TASFailedNodeReplacementFailFast is disabled.
- 'multiple_node_failures' means the node controller evicted the workload because another node failed while replacement was already in progress. A skipped eviction is not counted.
Globally configured custom ClusterQueue labels are also appended to the base labels.`,
		}, append([]string{"cluster_queue", "result", "replica_role"}, clusterQueueMetricsLabels...),
	)

	buildInfo = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "build_info",
			Help:      "Kueue build information. 1 labeled by git version, git commit, build date, go version, compiler, platform",
		},
		[]string{"git_version", "git_commit", "build_date", "go_version", "compiler", "platform"},
	)
	versionInfo := version.Get()
	buildInfo.WithLabelValues(versionInfo.GitVersion, versionInfo.GitCommit, versionInfo.BuildDate, versionInfo.GoVersion, versionInfo.Compiler, versionInfo.Platform).Set(1)

	PendingWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "pending_workloads",
			Help: `The number of pending workloads, per 'cluster_queue' and 'status'.
'status' can have the following values:
- "active" means that the workloads are in the admission queue.
- "inadmissible" means there was a failed admission attempt for these workloads and they won't be retried until cluster conditions, which could make this workload admissible, change`,
		}, append([]string{"cluster_queue", "status", "replica_role"}, cl.LabelNames(configapi.SourceKindClusterQueue, configapi.SourceKindWorkload)...),
	)
	trackGaugeVec(PendingWorkloads, gaugeCleanupScopeClusterQueue)

	PendingSchedulingHashes = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "pending_scheduling_hashes",
			Help: `The number of unique pending scheduling equivalence hashes, per 'cluster_queue' and 'status'. Reported only when SchedulingEquivalenceHashing is enabled.
'status' can have the following values:
- "active" means that the workloads are in the admission queue.
- "inadmissible" means there was a failed admission attempt for these workloads and they won't be retried until cluster conditions, which could make this workload admissible, change`,
		}, append([]string{"cluster_queue", "status", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(PendingSchedulingHashes, gaugeCleanupScopeClusterQueue)

	LocalQueuePendingWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_pending_workloads",
			Help: `The number of pending workloads, per 'local_queue' and 'status'.
'status' can have the following values:
- "active" means that the workloads are in the admission queue.
- "inadmissible" means there was a failed admission attempt for these workloads and they won't be retried until cluster conditions, which could make this workload admissible, change`,
		}, append([]string{"name", "namespace", "status", "replica_role"}, cl.LabelNames(configapi.SourceKindLocalQueue, configapi.SourceKindWorkload)...),
	)
	trackGaugeVec(LocalQueuePendingWorkloads, gaugeCleanupScopeLocalQueue)

	FinishedWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "finished_workloads",
			Help:      `The number of finished workloads per 'cluster_queue'.`,
		}, append([]string{"cluster_queue", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(FinishedWorkloads, gaugeCleanupScopeClusterQueue)

	LocalQueueFinishedWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_finished_workloads",
			Help:      `The number of finished workloads, per 'local_queue'.`,
		}, append([]string{"name", "namespace", "replica_role"}, localQueueMetricsLabels...),
	)
	trackGaugeVec(LocalQueueFinishedWorkloads, gaugeCleanupScopeLocalQueue)

	QuotaReservedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "quota_reserved_workloads_total",
			Help:      "The total number of quota reserved workloads per 'cluster_queue'",
		}, append([]string{"cluster_queue", "priority_class", "replica_role"}, clusterQueueMetricsLabels...),
	)

	LocalQueueQuotaReservedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_quota_reserved_workloads_total",
			Help:      "The total number of quota reserved workloads per 'local_queue'",
		}, append([]string{"name", "namespace", "priority_class", "replica_role"}, localQueueMetricsLabels...),
	)

	FinishedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "finished_workloads_total",
			Help:      "The total number of finished workloads per 'cluster_queue'",
		}, append([]string{"cluster_queue", "priority_class", "replica_role"}, clusterQueueMetricsLabels...),
	)

	LocalQueueFinishedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_finished_workloads_total",
			Help:      "The total number of finished workloads per 'local_queue'",
		}, append([]string{"name", "namespace", "priority_class", "replica_role"}, localQueueMetricsLabels...),
	)

	ExecutionTimeSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "execution_time_seconds",
			Help:      "The total execution time of a finished admitted workload (from first admission to completion, including time across evict/readmit cycles), per 'cluster_queue'",
			Buckets:   generateExponentialBuckets(16),
		}, append([]string{"cluster_queue", "priority_class", "replica_role"}, clusterQueueMetricsLabels...),
	)

	LocalQueueExecutionTimeSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_execution_time_seconds",
			Help:      "The total execution time of a finished admitted workload (from first admission to completion, including time across evict/readmit cycles), per 'local_queue'",
			Buckets:   generateExponentialBuckets(16),
		}, append([]string{"name", "namespace", "priority_class", "replica_role"}, localQueueMetricsLabels...),
	)

	QuotaReservedWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "quota_reserved_wait_time_seconds",
			Help:      "The time between a workload was created or requeued until it got quota reservation, per 'cluster_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"cluster_queue", "priority_class", "replica_role"}, clusterQueueMetricsLabels...),
	)

	PodsReadyToEvictedTimeSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "pods_ready_to_evicted_time_seconds",
			Help: `The number of seconds between a workload's pods being ready and eviction workloads per 'cluster_queue',
The label 'reason' can have the following values:
- "Preempted" means that the workload was evicted in order to free resources for a workload with a higher priority or reclamation of nominal quota.
- "PodsReadyTimeout" means that the eviction took place due to a PodsReady timeout.
- "AdmissionCheck" means that the workload was evicted because at least one admission check transitioned to False.
- "ClusterQueueStopped" means that the workload was evicted because the ClusterQueue is stopped.
- "LocalQueueStopped" means that the workload was evicted because the LocalQueue is stopped.
- "NodeFailures" means that the workload was evicted due to node failures when using TopologyAwareScheduling.
- "Deactivated" means that the workload was evicted because spec.active is set to false.
The label 'underlying_cause' can have the following values:
- "" means that the value in 'reason' label is the root cause for eviction.
- "AdmissionCheck" means that the workload was evicted by Kueue due to a rejected admission check.
- "MaximumExecutionTimeExceeded" means that the workload was evicted by Kueue due to maximum execution time exceeded.
- "RequeuingLimitExceeded" means that the workload was evicted by Kueue due to requeuing limit exceeded.`,
			Buckets: generateExponentialBuckets(14),
		}, append([]string{"cluster_queue", "reason", "underlying_cause", "replica_role"}, clusterQueueMetricsLabels...),
	)

	LocalQueueQuotaReservedWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_quota_reserved_wait_time_seconds",
			Help:      "The time between a workload was created or requeued until it got quota reservation, per 'local_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"name", "namespace", "priority_class", "replica_role"}, localQueueMetricsLabels...),
	)

	AdmittedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "admitted_workloads_total",
			Help:      "The total number of admitted workloads per 'cluster_queue'",
		}, append([]string{"cluster_queue", "priority_class", "replica_role"}, cl.LabelNames(configapi.SourceKindClusterQueue, configapi.SourceKindWorkload)...),
	)

	LocalQueueAdmittedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_admitted_workloads_total",
			Help:      "The total number of admitted workloads per 'local_queue'",
		}, append([]string{"name", "namespace", "priority_class", "replica_role"}, cl.LabelNames(configapi.SourceKindLocalQueue, configapi.SourceKindWorkload)...),
	)

	AdmissionWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "admission_wait_time_seconds",
			Help:      "The time between a workload was created or requeued until admission, per 'cluster_queue'",
			Buckets:   generateExponentialBuckets(16),
		}, append([]string{"cluster_queue", "priority_class", "replica_role"}, cl.LabelNames(configapi.SourceKindClusterQueue, configapi.SourceKindWorkload)...),
	)

	QueuedUntilReadyWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "ready_wait_time_seconds",
			Help:      "The time between a workload was created or requeued until ready, per 'cluster_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"cluster_queue", "priority_class", "replica_role"}, clusterQueueMetricsLabels...),
	)

	AdmittedUntilReadyWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "admitted_until_ready_wait_time_seconds",
			Help:      "The time between a workload was admitted until ready, per 'cluster_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"cluster_queue", "priority_class", "replica_role"}, clusterQueueMetricsLabels...),
	)

	LocalQueueAdmissionWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_admission_wait_time_seconds",
			Help:      "The time between a workload was created or requeued until admission, per 'local_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"name", "namespace", "priority_class", "replica_role"}, cl.LabelNames(configapi.SourceKindLocalQueue, configapi.SourceKindWorkload)...),
	)

	AdmissionChecksWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "admission_checks_wait_time_seconds",
			Help:      "The time from when a workload got the quota reservation until admission, per 'cluster_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"cluster_queue", "priority_class", "replica_role"}, clusterQueueMetricsLabels...),
	)

	LocalQueueAdmissionChecksWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_admission_checks_wait_time_seconds",
			Help:      "The time from when a workload got the quota reservation until admission, per 'local_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"name", "namespace", "priority_class", "replica_role"}, localQueueMetricsLabels...),
	)

	LocalQueueQueuedUntilReadyWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_ready_wait_time_seconds",
			Help:      "The time between a workload was created or requeued until ready, per 'local_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"name", "namespace", "priority_class", "replica_role"}, localQueueMetricsLabels...),
	)

	LocalQueueAdmittedUntilReadyWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_admitted_until_ready_wait_time_seconds",
			Help:      "The time between a workload was admitted until ready, per 'local_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"name", "namespace", "priority_class", "replica_role"}, localQueueMetricsLabels...),
	)

	WorkloadRecoveryWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "workload_recovery_wait_time_seconds",
			Help:      "The time between a workload entered recovery until ready, per 'cluster_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"cluster_queue", "priority_class", "replica_role"}, clusterQueueMetricsLabels...),
	)

	LocalQueueWorkloadRecoveryWaitTime = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_workload_recovery_wait_time_seconds",
			Help:      "The time between a workload entered recovery until ready, per 'local_queue'",
			Buckets:   generateExponentialBuckets(14),
		}, append([]string{"name", "namespace", "priority_class", "replica_role"}, localQueueMetricsLabels...),
	)

	WorkloadCreationLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "workload_creation_latency_seconds",
			Help:      "The time between a job was created until its workload was created, per 'job_kind'. Entries are only recorded for objects with generation 1.",
			Buckets:   prometheus.ExponentialBuckets(0.01, 2, 11),
		}, []string{"job_kind", "replica_role"},
	)

	LocalQueueWorkloadCreationLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_workload_creation_latency_seconds",
			Help:      "The time between a job was created until its workload was created, per 'local_queue'. Entries are only recorded for objects with generation 1 whose LocalQueue exists and is not stopped.",
			Buckets:   prometheus.ExponentialBuckets(0.01, 2, 11),
		}, append([]string{"name", "namespace", "job_kind", "replica_role"}, localQueueMetricsLabels...),
	)

	PodSchedulingGateRemovalSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "pod_scheduling_gate_removal_seconds",
			Help:      "Duration from Workload admission to removal of a Pod scheduling gate.",
		}, append([]string{"name", "cluster_queue", "is_group", "replica_role"}, clusterQueueMetricsLabels...),
	)

	EvictedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "evicted_workloads_total",
			Help: `The number of evicted workloads per 'cluster_queue',
The label 'reason' can have the following values:
- "Preempted" means that the workload was evicted in order to free resources for a workload with a higher priority or reclamation of nominal quota.
- "PodsReadyTimeout" means that the eviction took place due to a PodsReady timeout.
- "AdmissionCheck" means that the workload was evicted because at least one admission check transitioned to False.
- "ClusterQueueStopped" means that the workload was evicted because the ClusterQueue is stopped.
- "LocalQueueStopped" means that the workload was evicted because the LocalQueue is stopped.
- "NodeFailures" means that the workload was evicted due to node failures when using TopologyAwareScheduling.
- "Deactivated" means that the workload was evicted because spec.active is set to false.
The label 'underlying_cause' can have the following values:
- "" means that the value in 'reason' label is the root cause for eviction.
- "WaitForStart" means that the pods have not been ready since admission, or the workload is not admitted.
- "WaitForRecovery" means that the Pods were ready since the workload admission, but some pod has failed.
- "WaitForScheduling" means that the workload was evicted by the PodsReady timeout while its PodsReady condition reported WaitForScheduling. This can include missing required Pods or a fallback to the regular readiness timeout.
- "AdmissionCheck" means that the workload was evicted by Kueue due to a rejected admission check.
- "MaximumExecutionTimeExceeded" means that the workload was evicted by Kueue due to maximum execution time exceeded.
- "RequeuingLimitExceeded" means that the workload was evicted by Kueue due to requeuing limit exceeded.`,
		}, append([]string{"cluster_queue", "reason", "underlying_cause", "priority_class", "replica_role"}, clusterQueueMetricsLabels...),
	)

	ReplacedWorkloadSlicesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "replaced_workload_slices_total",
			Help:      `The number of replaced workload slices per 'cluster_queue'`,
		}, append([]string{"cluster_queue", "replica_role"}, clusterQueueMetricsLabels...),
	)

	ExcessPodsDeletedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "excess_pods_deleted_total",
			Help:      `The number of Pods deleted per 'cluster_queue' because their pod group, or one of its PodSets, had more Pods than declared`,
		}, append([]string{"cluster_queue", "replica_role"}, clusterQueueMetricsLabels...),
	)

	LocalQueueEvictedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_evicted_workloads_total",
			Help: `The number of evicted workloads per 'local_queue',
The label 'reason' can have the following values:
- "Preempted" means that the workload was evicted in order to free resources for a workload with a higher priority or reclamation of nominal quota.
- "PodsReadyTimeout" means that the eviction took place due to a PodsReady timeout.
- "AdmissionCheck" means that the workload was evicted because at least one admission check transitioned to False.
- "ClusterQueueStopped" means that the workload was evicted because the ClusterQueue is stopped.
- "LocalQueueStopped" means that the workload was evicted because the LocalQueue is stopped.
- "NodeFailures" means that the workload was evicted due to node failures when using TopologyAwareScheduling.
- "Deactivated" means that the workload was evicted because spec.active is set to false.
The label 'underlying_cause' can have the following values:
- "" means that the value in 'reason' label is the root cause for eviction.
- "WaitForStart" means that the pods have not been ready since admission, or the workload is not admitted.
- "WaitForRecovery" means that the Pods were ready since the workload admission, but some pod has failed.
- "WaitForScheduling" means that the workload was evicted by the PodsReady timeout while its PodsReady condition reported WaitForScheduling. This can include missing required Pods or a fallback to the regular readiness timeout.
- "AdmissionCheck" means that the workload was evicted by Kueue due to a rejected admission check.
- "MaximumExecutionTimeExceeded" means that the workload was evicted by Kueue due to maximum execution time exceeded.
- "RequeuingLimitExceeded" means that the workload was evicted by Kueue due to requeuing limit exceeded.`,
		}, append([]string{"name", "namespace", "reason", "underlying_cause", "priority_class", "replica_role"}, localQueueMetricsLabels...),
	)

	EvictedWorkloadsOnceTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "evicted_workloads_once_total",
			Help: `The number of unique workload evictions per 'cluster_queue',
The label 'reason' can have the following values:
- "Preempted" means that the workload was evicted in order to free resources for a workload with a higher priority or reclamation of nominal quota.
- "PodsReadyTimeout" means that the eviction took place due to a PodsReady timeout.
- "AdmissionCheck" means that the workload was evicted because at least one admission check transitioned to False.
- "ClusterQueueStopped" means that the workload was evicted because the ClusterQueue is stopped.
- "LocalQueueStopped" means that the workload was evicted because the LocalQueue is stopped.
- "NodeFailures" means that the workload was evicted due to node failures when using TopologyAwareScheduling.
- "Deactivated" means that the workload was evicted because spec.active is set to false.
The label 'underlying_cause' can have the following values:
- "" means that the value in 'reason' label is the root cause for eviction.
- "WaitForStart" means that the pods have not been ready since admission, or the workload is not admitted.
- "WaitForRecovery" means that the Pods were ready since the workload admission, but some pod has failed.
- "WaitForScheduling" means that the workload was evicted by the PodsReady timeout while its PodsReady condition reported WaitForScheduling. This can include missing required Pods or a fallback to the regular readiness timeout.
- "AdmissionCheck" means that the workload was evicted by Kueue due to a rejected admission check.
- "MaximumExecutionTimeExceeded" means that the workload was evicted by Kueue due to maximum execution time exceeded.
- "RequeuingLimitExceeded" means that the workload was evicted by Kueue due to requeuing limit exceeded.`,
		}, append([]string{"cluster_queue", "reason", "underlying_cause", "priority_class", "replica_role"}, clusterQueueMetricsLabels...),
	)

	PreemptedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "preempted_workloads_total",
			Help: `The number of preempted workloads per 'preempting_cluster_queue',
The label 'reason' can have the following values:
- "InClusterQueue" means that the workload was preempted by a workload in the same ClusterQueue.
- "InCohortReclamation" means that the workload was preempted by a workload in the same cohort due to reclamation of nominal quota.
- "InCohortFairSharing" means that the workload was preempted by a workload in the same cohort Fair Sharing.
- "InCohortReclaimWhileBorrowing" means that the workload was preempted by a workload in the same cohort due to reclamation of nominal quota while borrowing.`,
		}, append([]string{"preempting_cluster_queue", "reason", "replica_role"}, clusterQueueMetricsLabels...),
	)

	PartiallyPreemptedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "partially_preempted_workloads_total",
			Help:      "The number of partial preemption requests per preempting ClusterQueue and reason. Counted only when a target is newly set or lowered.",
		}, append([]string{"preempting_cluster_queue", "reason", "replica_role"}, clusterQueueMetricsLabels...),
	)

	WorkloadEvictionLatencySeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Subsystem: constants.KueueName,
			Name:      "workload_eviction_latency_seconds",
			Help: `The time from workload eviction (WorkloadEvicted condition becomes True) until the workload returns to Pending (quota released).
Observed on status transition from admitted or quota-reserved to pending while WorkloadEvicted remains True.
Each matching update observes one latency sample (seconds) into this histogram; Prometheus aggregates samples across workloads.
Uses the eviction condition LastTransitionTime on the updated object as the start time; cluster_queue is taken from status.admission.cluster_queue on the pre-update object when set and non-empty (otherwise no sample is recorded for that update).
The label 'reason' can have the following values:
- "Preempted" means that the workload was evicted in order to free resources for a workload with a higher priority or reclamation of nominal quota.
- "PodsReadyTimeout" means that the eviction took place due to a PodsReady timeout.
- "AdmissionCheck" means that the workload was evicted because at least one admission check transitioned to False.
- "ClusterQueueStopped" means that the workload was evicted because the ClusterQueue is stopped.
- "LocalQueueStopped" means that the workload was evicted because the LocalQueue is stopped.
- "NodeFailures" means that the workload was evicted due to node failures when using TopologyAwareScheduling.
- "Deactivated" means that the workload was evicted because spec.active is set to false.`,
			Buckets: generateExponentialBuckets(14),
		}, append([]string{"cluster_queue", "reason", "replica_role"}, clusterQueueMetricsLabels...),
	)

	ReservingActiveWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "reserving_active_workloads",
			Help:      "The number of Workloads that are reserving quota, per 'cluster_queue'",
		}, append([]string{"cluster_queue", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(ReservingActiveWorkloads, gaugeCleanupScopeClusterQueueCache)

	LocalQueueReservingActiveWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_reserving_active_workloads",
			Help:      "The number of Workloads that are reserving quota, per 'localQueue'",
		}, append([]string{"name", "namespace", "replica_role"}, localQueueMetricsLabels...),
	)
	trackGaugeVec(LocalQueueReservingActiveWorkloads, gaugeCleanupScopeLocalQueueCache)

	AdmittedActiveWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "admitted_active_workloads",
			Help:      "The number of admitted Workloads that are active, per 'cluster_queue'",
		}, append([]string{"cluster_queue", "replica_role"}, cl.LabelNames(configapi.SourceKindClusterQueue, configapi.SourceKindWorkload)...),
	)
	trackGaugeVec(AdmittedActiveWorkloads, gaugeCleanupScopeClusterQueueCache)

	LocalQueueAdmittedActiveWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_admitted_active_workloads",
			Help:      "The number of admitted Workloads that are active, per 'localQueue'",
		}, append([]string{"name", "namespace", "replica_role"}, cl.LabelNames(configapi.SourceKindLocalQueue, configapi.SourceKindWorkload)...),
	)
	trackGaugeVec(LocalQueueAdmittedActiveWorkloads, gaugeCleanupScopeLocalQueueCache)

	PodsReadyActiveWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "pods_ready_active_workloads",
			Help:      "The number of admitted Workloads that are active and have the PodsReady condition set to True, per 'cluster_queue'. Kueue does not update the PodsReady condition when the DisableWaitForPodsReady feature gate is enabled.",
		}, append([]string{"cluster_queue", "replica_role"}, cl.LabelNames(configapi.SourceKindClusterQueue, configapi.SourceKindWorkload)...),
	)
	trackGaugeVec(PodsReadyActiveWorkloads, gaugeCleanupScopeClusterQueueCache)

	LocalQueuePodsReadyActiveWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_pods_ready_active_workloads",
			Help:      "The number of admitted Workloads that are active and have the PodsReady condition set to True, per 'localQueue'. Kueue does not update the PodsReady condition when the DisableWaitForPodsReady feature gate is enabled.",
		}, append([]string{"name", "namespace", "replica_role"}, cl.LabelNames(configapi.SourceKindLocalQueue, configapi.SourceKindWorkload)...),
	)
	trackGaugeVec(LocalQueuePodsReadyActiveWorkloads, gaugeCleanupScopeLocalQueueCache)

	ClusterQueueByStatus = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cluster_queue_status",
			Help: `Reports 'cluster_queue' with its 'status' (with possible values 'pending', 'active' or 'terminated').
For a ClusterQueue, the metric only reports a value of 1 for one of the statuses.`,
		}, append([]string{"cluster_queue", "status", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(ClusterQueueByStatus, gaugeCleanupScopeClusterQueueCache)

	LocalQueueByStatus = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_status",
			Help: `Reports 'localQueue' with its 'active' status (with possible values 'True', 'False', or 'Unknown').
For a LocalQueue, the metric only reports a value of 1 for one of the statuses.`,
		}, append([]string{"name", "namespace", "active", "replica_role"}, localQueueMetricsLabels...),
	)
	trackGaugeVec(LocalQueueByStatus, gaugeCleanupScopeLocalQueueCache)

	UnadmittedWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "unadmitted_workloads",
			Help:      "The number of unadmitted workloads, per 'cluster_queue', 'reason', and 'underlying_cause'. This metric is only emitted when UnadmittedWorkloadsObservability feature gate is enabled.",
		}, append([]string{"cluster_queue", "reason", "underlying_cause", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(UnadmittedWorkloads, gaugeCleanupScopeClusterQueue, gaugeCleanupScopeClusterQueueCache)

	LocalQueueUnadmittedWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_unadmitted_workloads",
			Help:      "The number of unadmitted workloads, per 'name', 'namespace', 'cluster_queue', 'reason', and 'underlying_cause'. This metric is only emitted when UnadmittedWorkloadsObservability feature gate is enabled.",
		}, append([]string{"name", "namespace", "cluster_queue", "reason", "underlying_cause", "replica_role"}, localQueueMetricsLabels...),
	)
	trackGaugeVec(LocalQueueUnadmittedWorkloads, gaugeCleanupScopeLocalQueue, gaugeCleanupScopeLocalQueueCache)

	ClusterQueueResourceReservations = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cluster_queue_resource_reservation",
			Help:      `Reports the cluster_queue's total resource reservation within all the flavors`,
		}, append([]string{"cohort", "cluster_queue", "flavor", "resource", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(ClusterQueueResourceReservations, gaugeCleanupScopeClusterQueueResource)

	ClusterQueueResourcePending = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cluster_queue_resource_pending",
			Help:      `Reports the cluster_queue's total pending resource requests. Unlike resource_reservation, pending workloads have not yet been assigned to flavors.`,
		}, append([]string{"cluster_queue", "resource", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(ClusterQueueResourcePending, gaugeCleanupScopeClusterQueue, gaugeCleanupScopeClusterQueueResource)

	ClusterQueueResourceUsage = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cluster_queue_resource_usage",
			Help:      `Reports the cluster_queue's total resource usage within all the flavors`,
		}, append([]string{"cohort", "cluster_queue", "flavor", "resource", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(ClusterQueueResourceUsage, gaugeCleanupScopeClusterQueueResource)

	LocalQueueResourceReservations = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_resource_reservation",
			Help:      `Reports the localQueue's total resource reservation within all the flavors`,
		}, append([]string{"name", "namespace", "flavor", "resource", "replica_role"}, localQueueMetricsLabels...),
	)
	trackGaugeVec(LocalQueueResourceReservations, gaugeCleanupScopeLocalQueueResource)

	LocalQueueResourceUsage = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_resource_usage",
			Help:      `Reports the localQueue's total resource usage within all the flavors`,
		}, append([]string{"name", "namespace", "flavor", "resource", "replica_role"}, localQueueMetricsLabels...),
	)
	trackGaugeVec(LocalQueueResourceUsage, gaugeCleanupScopeLocalQueueResource)

	LocalQueueAdmissionFairSharingUsage = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "local_queue_admission_fair_sharing_usage",
			Help: `Reports a value representing the LocalQueue's Admission Fair Sharing usage,
calculated from the resource-weighted sum of consumed resources and pending
admission penalties, divided by the LocalQueue's fair sharing weight`,
		}, append([]string{"name", "namespace", "cluster_queue", "replica_role"}, localQueueMetricsLabels...),
	)
	trackGaugeVec(LocalQueueAdmissionFairSharingUsage, gaugeCleanupScopeLocalQueue)

	ClusterQueueResourceNominalQuota = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cluster_queue_nominal_quota",
			Help:      `Reports the cluster_queue's resource nominal quota within all the flavors`,
		}, append([]string{"cohort", "cluster_queue", "flavor", "resource", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(ClusterQueueResourceNominalQuota, gaugeCleanupScopeClusterQueueResource)

	ClusterQueueResourceBorrowingLimit = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cluster_queue_borrowing_limit",
			Help:      `Reports the cluster_queue's resource borrowing limit within all the flavors. If borrowingLimit is unset, this metric reports +Inf.`,
		}, append([]string{"cohort", "cluster_queue", "flavor", "resource", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(ClusterQueueResourceBorrowingLimit, gaugeCleanupScopeClusterQueueResource)

	ClusterQueueResourceLendingLimit = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cluster_queue_lending_limit",
			Help:      `Reports the cluster_queue's resource lending limit within all the flavors. If lendingLimit is unset, this metric reports +Inf.`,
		}, append([]string{"cohort", "cluster_queue", "flavor", "resource", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(ClusterQueueResourceLendingLimit, gaugeCleanupScopeClusterQueueResource)

	ClusterQueueLendableUnusedQuota = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cluster_queue_lendable_unused_quota",
			Help:      `Reports the ClusterQueue's unused quota that it can lend to its cohort, per flavor-resource pair: nominal quota minus quota reservations, capped by the lending limit. Quota that other ClusterQueues already borrow is not subtracted; see kueue_cohort_lendable_unused_quota. Reports 0 for ClusterQueues that are inactive (pending/stopped/terminating) or have no cohort.`,
		}, append([]string{"cohort", "cluster_queue", "flavor", "resource", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(ClusterQueueLendableUnusedQuota, gaugeCleanupScopeClusterQueueResource)

	ClusterQueueWeightedShare = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cluster_queue_weighted_share",
			Help: `Reports a value that representing the maximum of the ratios of usage above nominal
quota to the lendable resources in the cohort, among all the resources provided by
the ClusterQueue, and divided by the weight.
If zero, it means that the usage of the ClusterQueue is below the nominal quota.
If the ClusterQueue has a weight of zero and is borrowing, this will return NaN.`,
		}, append([]string{"cluster_queue", "cohort", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(ClusterQueueWeightedShare, gaugeCleanupScopeClusterQueueResource)

	CohortWeightedShare = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cohort_weighted_share",
			Help: `Reports a value that representing the maximum of the ratios of usage above nominal
quota to the lendable resources in the Cohort, among all the resources provided by
the Cohort, and divided by the weight.
If zero, it means that the usage of the Cohort is below the nominal quota.
If the Cohort has a weight of zero and is borrowing, this will return NaN.`,
		}, append([]string{"cohort", "replica_role"}, cohortMetricLabels...),
	)
	trackGaugeVec(CohortWeightedShare, gaugeCleanupScopeCohort)

	CohortSubtreeQuota = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cohort_subtree_quota",
			Help:      `Reports the cohort's nominal quota aggregated within the cohort's subtree. The values are reported per resource and flavor`,
		}, append([]string{"cohort", "flavor", "resource", "replica_role"}, cohortMetricLabels...),
	)
	trackGaugeVec(CohortSubtreeQuota, gaugeCleanupScopeCohort)

	CohortLendableUnusedQuota = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cohort_lendable_unused_quota",
			Help:      `Reports the unused quota that the Cohort can lend, per flavor-resource pair: the quota shared within its subtree minus the quota reservations charged against it. For a Cohort with a parent, the value is capped by its lending limit, and quota that ClusterQueues outside its subtree already borrow is not subtracted. Quota left in ancestor Cohorts is not included. For a Cohort without a parent, this is the unused quota its ClusterQueues can still borrow. Inactive (pending/stopped/terminating) ClusterQueues are excluded as lenders at every level of the subtree. For inactive ClusterQueues, only reservations above nominal quota count. Series is absent when the value is zero.`,
		}, append([]string{"cohort", "flavor", "resource", "replica_role"}, cohortMetricLabels...),
	)
	trackGaugeVec(CohortLendableUnusedQuota, gaugeCleanupScopeCohort)

	CohortSubtreeAdmittedWorkloadsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Subsystem: constants.KueueName,
			Name:      "cohort_subtree_admitted_workloads_total",
			Help:      "The total number of admitted workloads per cohort's subtree",
		}, append([]string{"cohort", "priority_class", "replica_role"}, cl.LabelNames(configapi.SourceKindCohort, configapi.SourceKindWorkload)...),
	)

	CohortSubtreeResourceReservations = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cohort_subtree_resource_reservations",
			Help:      `Reports the cohort's resource reservations aggregated within the cohort's subtree. The values are reported per resource and flavor`,
		}, append([]string{"cohort", "flavor", "resource", "replica_role"}, cohortMetricLabels...),
	)
	trackGaugeVec(CohortSubtreeResourceReservations, gaugeCleanupScopeCohort)

	// The metric sources it's labels from the ClusterQueue object.
	CohortSubtreeAdmittedActiveWorkloads = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cohort_subtree_admitted_active_workloads",
			Help:      "The number of admitted Workloads that are active, per cohort's subtree",
		}, append([]string{"cohort", "replica_role"}, clusterQueueMetricsLabels...),
	)
	trackGaugeVec(CohortSubtreeAdmittedActiveWorkloads)

	CohortInfo = trackGaugeVec(prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cohort_info",
			Help:      `Reports Cohort hierarchy information. The metric has value 1 and can be joined using labels.`,
		}, append([]string{"cohort", "parent_cohort", "root_cohort", "dynamic_quota_orchestrator", "replica_role"}, cohortMetricLabels...),
	))

	ClusterQueueInfo = trackGaugeVec(prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Subsystem: constants.KueueName,
			Name:      "cluster_queue_info",
			Help:      `Reports ClusterQueue hierarchy information. The metric has value 1 and can be joined using labels.`,
		}, append([]string{"cluster_queue", "parent_cohort", "root_cohort", "dynamic_quota_orchestrator", "replica_role"}, clusterQueueMetricsLabels...),
	))
}

func init() {
	InitMetricVectors(nil)
}

func generateExponentialBuckets(count int) []float64 {
	return append([]float64{1}, prometheus.ExponentialBuckets(2.5, 2, count-1)...)
}

func AdmissionAttempt(result AdmissionResult, duration time.Duration, tracker *roletracker.RoleTracker) {
	role := roletracker.GetRole(tracker)
	AdmissionAttemptsTotal.WithLabelValues(string(result), role).Inc()
	admissionAttemptDuration.WithLabelValues(string(result), role).Observe(duration.Seconds())
}

func ReportMultiKueueWorkloadDispatched(cqName kueue.ClusterQueueReference, cluster string, tracker *roletracker.RoleTracker) {
	MultiKueueWorkloadsDispatchedTotal.WithLabelValues(string(cqName), cluster, roletracker.GetRole(tracker)).Inc()
}

func ReportMultiKueueWorkloadAdmitted(cqName kueue.ClusterQueueReference, cluster string, tracker *roletracker.RoleTracker) {
	MultiKueueWorkloadsAdmittedTotal.WithLabelValues(string(cqName), cluster, roletracker.GetRole(tracker)).Inc()
}

func ReportMultiKueueWorkloadEvicted(cqName kueue.ClusterQueueReference, cluster, reason string, tracker *roletracker.RoleTracker) {
	MultiKueueWorkloadsEvictedTotal.WithLabelValues(string(cqName), cluster, reason, roletracker.GetRole(tracker)).Inc()
}

func ReportMultiKueueWorkloadNominationRounds(cqName kueue.ClusterQueueReference, dispatcherName string, rounds int, tracker *roletracker.RoleTracker) {
	MultiKueueWorkloadNominationRounds.WithLabelValues(string(cqName), dispatcherName, roletracker.GetRole(tracker)).Observe(float64(rounds))
}

// ClearMultiKueueClusterMetrics drops the workload counters reported for a worker
// cluster, across all ClusterQueues. Called when the cluster is removed.
func ClearMultiKueueClusterMetrics(cluster string) {
	MultiKueueWorkloadsDispatchedTotal.DeletePartialMatch(prometheus.Labels{"cluster": cluster})
	MultiKueueWorkloadsAdmittedTotal.DeletePartialMatch(prometheus.Labels{"cluster": cluster})
	MultiKueueWorkloadsEvictedTotal.DeletePartialMatch(prometheus.Labels{"cluster": cluster})
}

func RecordWorkloadCreationLatency(jobKind string, latency time.Duration, tracker *roletracker.RoleTracker) {
	WorkloadCreationLatency.WithLabelValues(jobKind, roletracker.GetRole(tracker)).Observe(latency.Seconds())
}

func RecordLocalQueueWorkloadCreationLatency(lq LocalQueueReference, jobKind string, latency time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, jobKind, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueWorkloadCreationLatency.WithLabelValues(labels...).Observe(latency.Seconds())
}

func RecordPodSchedulingGateRemovalSeconds(name string, clusterQueue kueue.ClusterQueueReference, isGroup bool, latency time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	// WorkloadAdmitted.LastTransitionTime is set by the Kueue controller manager, not obtained from the Kubernetes API server.
	// Latency can be negative when the controller's current time is earlier than the recorded transition time (e.g. after a
	// leader handoff or wall-clock adjustment), so clamp negative observations to zero.
	labels := append([]string{name, string(clusterQueue), strconv.FormatBool(isGroup), roletracker.GetRole(tracker)}, customLabelValues...)
	PodSchedulingGateRemovalSeconds.WithLabelValues(labels...).Observe(max(0, latency.Seconds()))
}

func QuotaReservedWorkload(cqName kueue.ClusterQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	QuotaReservedWorkloadsTotal.WithLabelValues(labels...).Inc()
	QuotaReservedWaitTime.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

func LocalQueueQuotaReservedWorkload(lq LocalQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueQuotaReservedWorkloadsTotal.WithLabelValues(labels...).Inc()
	LocalQueueQuotaReservedWaitTime.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

// IncrementFinishedWorkloadTotal increases the counter of finished workloads
// for the given ClusterQueue, priority class, and workload role.
func IncrementFinishedWorkloadTotal(cqName kueue.ClusterQueueReference, priorityClass string, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	FinishedWorkloadsTotal.WithLabelValues(labels...).Inc()
}

// IncrementLocalQueueFinishedWorkloadTotal increases the counter of finished workloads
// for the given LocalQueue, priority class, and workload role.
func IncrementLocalQueueFinishedWorkloadTotal(lq LocalQueueReference, priorityClass string, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueFinishedWorkloadsTotal.WithLabelValues(labels...).Inc()
}

// ReportExecutionTime records the total execution time of a finished workload
// for the given ClusterQueue, priority class, and workload role.
func ReportExecutionTime(cqName kueue.ClusterQueueReference, priorityClass string, duration time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	seconds := max(0, duration.Seconds())
	ExecutionTimeSeconds.WithLabelValues(labels...).Observe(seconds)
}

// ReportLocalQueueExecutionTime records the total execution time of a finished workload
// for the given LocalQueue, priority class, and workload role.
func ReportLocalQueueExecutionTime(lq LocalQueueReference, priorityClass string, duration time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	seconds := max(0, duration.Seconds())
	LocalQueueExecutionTimeSeconds.WithLabelValues(labels...).Observe(seconds)
}

// ReportFinishedWorkloads sets the current total number of finished workloads
// for the given ClusterQueue and workload role (gauge).
func ReportFinishedWorkloads(cqName kueue.ClusterQueueReference, count int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), roletracker.GetRole(tracker)}, customLabelValues...)
	FinishedWorkloads.WithLabelValues(labels...).Set(float64(count))
}

// ReportLocalQueueFinishedWorkloads sets the current total number of finished workloads
// for the given LocalQueue and workload role (gauge).
func ReportLocalQueueFinishedWorkloads(lq LocalQueueReference, count int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueFinishedWorkloads.WithLabelValues(labels...).Set(float64(count))
}

func AdmittedWorkload(cqName kueue.ClusterQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	AdmittedWorkloadsTotal.WithLabelValues(labels...).Inc()
	AdmissionWaitTime.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

func LocalQueueAdmittedWorkload(lq LocalQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueAdmittedWorkloadsTotal.WithLabelValues(labels...).Inc()
	LocalQueueAdmissionWaitTime.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

func ReportAdmissionChecksWaitTime(cqName kueue.ClusterQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	AdmissionChecksWaitTime.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

func ReportLocalQueueAdmissionChecksWaitTime(lq LocalQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueAdmissionChecksWaitTime.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

func ReadyWaitTime(cqName kueue.ClusterQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	QueuedUntilReadyWaitTime.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

func LocalQueueReadyWaitTime(lq LocalQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueQueuedUntilReadyWaitTime.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

func ReportAdmittedUntilReadyWaitTime(cqName kueue.ClusterQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	AdmittedUntilReadyWaitTime.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

func ReportLocalQueueAdmittedUntilReadyWaitTime(lq LocalQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueAdmittedUntilReadyWaitTime.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

func ReportPendingWorkloads(cqName kueue.ClusterQueueReference, pendingStatus string, count int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	role := roletracker.GetRole(tracker)
	labels := append([]string{string(cqName), pendingStatus, role}, customLabelValues...)
	PendingWorkloads.WithLabelValues(labels...).Set(float64(count))
}

func ReportWorkloadRecoveryWaitTime(cqName kueue.ClusterQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	WorkloadRecoveryWaitTime.WithLabelValues(labels...).Observe(max(0, waitTime.Seconds()))
}

func ReportLocalQueueWorkloadRecoveryWaitTime(lq LocalQueueReference, priorityClass string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueWorkloadRecoveryWaitTime.WithLabelValues(labels...).Observe(max(0, waitTime.Seconds()))
}

func ReportPendingSchedulingHashes(cqName kueue.ClusterQueueReference, active, inadmissible int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	if !features.Enabled(features.SchedulingEquivalenceHashing) {
		return
	}
	role := roletracker.GetRole(tracker)
	activeLabels := append([]string{string(cqName), PendingStatusActive, role}, customLabelValues...)
	inadmissibleLabels := append([]string{string(cqName), PendingStatusInadmissible, role}, customLabelValues...)
	PendingSchedulingHashes.WithLabelValues(activeLabels...).Set(float64(active))
	PendingSchedulingHashes.WithLabelValues(inadmissibleLabels...).Set(float64(inadmissible))
}

// ReportWorkloadEvictionLatency records latency from eviction (WorkloadEvicted True) until the workload returns to Pending (quota released).
func ReportWorkloadEvictionLatency(cqName kueue.ClusterQueueReference, reason string, latency time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), reason, roletracker.GetRole(tracker)}, customLabelValues...)
	// LastTransitionTime comes from the API object (apiserver clock). This path compares it to the
	// controller's clock.Now(), so skew between apiserver and controller (or delayed watch delivery)
	// can make the transition time appear after "now" and yield a negative duration. Clamp to zero.
	seconds := max(0, latency.Seconds())
	WorkloadEvictionLatencySeconds.WithLabelValues(labels...).Observe(seconds)
}

func ReportLocalQueuePendingWorkloads(lq LocalQueueReference, active, inadmissible int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	role := roletracker.GetRole(tracker)
	activeLabels := append([]string{string(lq.Name), lq.Namespace, PendingStatusActive, role}, customLabelValues...)
	inadmissibleLabels := append([]string{string(lq.Name), lq.Namespace, PendingStatusInadmissible, role}, customLabelValues...)
	LocalQueuePendingWorkloads.WithLabelValues(activeLabels...).Set(float64(active))
	LocalQueuePendingWorkloads.WithLabelValues(inadmissibleLabels...).Set(float64(inadmissible))
}

func ReportLocalQueuePendingWorkloadsByWorkload(lq LocalQueueReference, status string, count int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, status, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueuePendingWorkloads.WithLabelValues(labels...).Set(float64(count))
}

// ClearLocalQueuePendingWorkloadsSeries removes all pending workload series for lq.
func ClearLocalQueuePendingWorkloadsSeries(lq LocalQueueReference) {
	LocalQueuePendingWorkloads.DeletePartialMatch(prometheus.Labels{
		"name":      string(lq.Name),
		"namespace": lq.Namespace,
	})
}

func ReportEvictedWorkloads(cqName kueue.ClusterQueueReference, evictionReason, underlyingCause, priorityClass string, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), evictionReason, underlyingCause, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	EvictedWorkloadsTotal.WithLabelValues(labels...).Inc()
}

func ReportReplacedWorkloadSlices(cqName kueue.ClusterQueueReference, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), roletracker.GetRole(tracker)}, customLabelValues...)
	ReplacedWorkloadSlicesTotal.WithLabelValues(labels...).Inc()
}

func ReportExcessPodDeleted(cqName kueue.ClusterQueueReference, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), roletracker.GetRole(tracker)}, customLabelValues...)
	ExcessPodsDeletedTotal.WithLabelValues(labels...).Inc()
}

func ReportLocalQueueEvictedWorkloads(lq LocalQueueReference, reason, underlyingCause string, priorityClass string, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, reason, underlyingCause, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueEvictedWorkloadsTotal.WithLabelValues(labels...).Inc()
}

func ReportEvictedWorkloadsOnce(cqName kueue.ClusterQueueReference, reason, underlyingCause, priorityClass string, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), reason, underlyingCause, priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	EvictedWorkloadsOnceTotal.WithLabelValues(labels...).Inc()
}

func ReportPreemption(preemptingCqName kueue.ClusterQueueReference, preemptingReason string, targetCqName kueue.ClusterQueueReference, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(preemptingCqName), preemptingReason, roletracker.GetRole(tracker)}, customLabelValues...)
	PreemptedWorkloadsTotal.WithLabelValues(labels...).Inc()
}

func ReportPartialPreemption(preemptingCqName kueue.ClusterQueueReference, preemptingReason string, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(preemptingCqName), preemptingReason, roletracker.GetRole(tracker)}, customLabelValues...)
	PartiallyPreemptedWorkloadsTotal.WithLabelValues(labels...).Inc()
}

func LQRefFromWorkload(wl *kueue.Workload) LocalQueueReference {
	return LocalQueueReference{
		Name:      wl.Spec.QueueName,
		Namespace: wl.Namespace,
	}
}

func ClearPendingWorkloads(cqName kueue.ClusterQueueReference, pendingStatus string, customLabelVals []string, tracker *roletracker.RoleTracker) {
	role := roletracker.GetRole(tracker)
	labels := append([]string{string(cqName), pendingStatus, role}, customLabelVals...)
	PendingWorkloads.DeleteLabelValues(labels...)
}

// ClearClusterQueueGaugeMetrics removes the cluster_queue-scoped gauges for cq.
// Cache and resource gauges are cleared by ClearCacheMetrics and
// ClearClusterQueueResourceMetrics. Counters and histograms are left intact
// because they cannot be re-recorded from cache state.
func ClearClusterQueueGaugeMetrics(cq kueue.ClusterQueueReference) {
	clearScopedGaugeMetrics(gaugeCleanupScopeClusterQueue, prometheus.Labels{"cluster_queue": string(cq)})
}

// ClearClusterQueueMetrics removes the gauges cleared by
// ClearClusterQueueGaugeMetrics, and the counters and histograms that carry
// ClusterQueue custom labels for cq.
func ClearClusterQueueMetrics(cq kueue.ClusterQueueReference) {
	cqName := string(cq)
	ClearClusterQueueGaugeMetrics(cq)
	QuotaReservedWorkloadsTotal.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	QuotaReservedWaitTime.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	FinishedWorkloadsTotal.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	ExecutionTimeSeconds.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	PodsReadyToEvictedTimeSeconds.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	AdmittedWorkloadsTotal.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	AdmissionWaitTime.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	AdmissionChecksWaitTime.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	WorkloadRecoveryWaitTime.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	QueuedUntilReadyWaitTime.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	AdmittedUntilReadyWaitTime.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	EvictedWorkloadsTotal.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	EvictedWorkloadsOnceTotal.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	PreemptedWorkloadsTotal.DeletePartialMatch(prometheus.Labels{"preempting_cluster_queue": cqName})
	PartiallyPreemptedWorkloadsTotal.DeletePartialMatch(prometheus.Labels{"preempting_cluster_queue": cqName})
	PreemptionTargetRecomputationsTotal.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	RefillStopsTotal.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	TASNodeReplacementsTotal.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	ReplacedWorkloadSlicesTotal.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	ExcessPodsDeletedTotal.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	// Histogram vec, not cleared by gauge cleanup above.
	WorkloadEvictionLatencySeconds.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
	PodSchedulingGateRemovalSeconds.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
}

// ClearDeletedClusterQueueMetrics also clears the MultiKueue counters and the
// nomination rounds histogram, which carry no ClusterQueue custom labels and so
// must survive a label resync.
func ClearDeletedClusterQueueMetrics(cq kueue.ClusterQueueReference) {
	ClearClusterQueueMetrics(cq)
	lbls := prometheus.Labels{"cluster_queue": string(cq)}
	MultiKueueWorkloadsDispatchedTotal.DeletePartialMatch(lbls)
	MultiKueueWorkloadsAdmittedTotal.DeletePartialMatch(lbls)
	MultiKueueWorkloadsEvictedTotal.DeletePartialMatch(lbls)
	MultiKueueWorkloadNominationRounds.DeletePartialMatch(lbls)
}

// ClearLocalQueueGaugeMetrics removes the LocalQueue-scoped gauges for lq.
// Cache and resource gauges are cleared by ClearLocalQueueCacheMetrics and
// ClearLocalQueueResourceMetrics. Counters and histograms are left intact
// because they cannot be re-recorded from cache state.
func ClearLocalQueueGaugeMetrics(lq LocalQueueReference) {
	clearScopedGaugeMetrics(gaugeCleanupScopeLocalQueue, prometheus.Labels{"name": string(lq.Name), "namespace": lq.Namespace})
}

// ClearLocalQueueMetrics removes the gauges cleared by
// ClearLocalQueueGaugeMetrics, and the counters and histograms keyed by lq.
func ClearLocalQueueMetrics(lq LocalQueueReference) {
	lbls := prometheus.Labels{"name": string(lq.Name), "namespace": lq.Namespace}
	ClearLocalQueueGaugeMetrics(lq)
	LocalQueueQuotaReservedWorkloadsTotal.DeletePartialMatch(lbls)
	LocalQueueQuotaReservedWaitTime.DeletePartialMatch(lbls)
	LocalQueueFinishedWorkloadsTotal.DeletePartialMatch(lbls)
	LocalQueueExecutionTimeSeconds.DeletePartialMatch(lbls)
	LocalQueueAdmittedWorkloadsTotal.DeletePartialMatch(lbls)
	LocalQueueAdmissionWaitTime.DeletePartialMatch(lbls)
	LocalQueueWorkloadRecoveryWaitTime.DeletePartialMatch(lbls)
	LocalQueueAdmissionChecksWaitTime.DeletePartialMatch(lbls)
	LocalQueueQueuedUntilReadyWaitTime.DeletePartialMatch(lbls)
	LocalQueueAdmittedUntilReadyWaitTime.DeletePartialMatch(lbls)
	LocalQueueEvictedWorkloadsTotal.DeletePartialMatch(lbls)
	LocalQueueWorkloadCreationLatency.DeletePartialMatch(lbls)
}

func ClearCohortMetrics(cohortName kueue.CohortReference) {
	clearScopedGaugeMetrics(gaugeCleanupScopeCohort, prometheus.Labels{"cohort": string(cohortName)})
}

// ClearCohortCounterMetrics removes the counters keyed by cohortName whose
// labels also match customLabels. A nil customLabels matches every series of
// the Cohort.
func ClearCohortCounterMetrics(cohortName kueue.CohortReference, customLabels map[string]string) {
	lbls := prometheus.Labels{"cohort": string(cohortName)}
	maps.Copy(lbls, customLabels)
	CohortSubtreeAdmittedWorkloadsTotal.DeletePartialMatch(lbls)
}

func ClearCohortAdmittedWorkloadsMetrics(cohortName kueue.CohortReference) {
	ClearCohortCounterMetrics(cohortName, nil)
	CohortSubtreeAdmittedActiveWorkloads.DeletePartialMatch(prometheus.Labels{"cohort": string(cohortName)})
}

func ReportClusterQueueStatus(cqName kueue.ClusterQueueReference, cqStatus ClusterQueueStatus, customLabelValues []string, tracker *roletracker.RoleTracker) {
	role := roletracker.GetRole(tracker)
	for _, status := range CQStatuses {
		var v float64
		if status == cqStatus {
			v = 1
		}
		labels := append([]string{string(cqName), string(status), role}, customLabelValues...)
		ClusterQueueByStatus.WithLabelValues(labels...).Set(v)
	}
}

var (
	ConditionStatusValues = []metav1.ConditionStatus{metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionUnknown}
)

func ReportLocalQueueStatus(lq LocalQueueReference, conditionStatus metav1.ConditionStatus, customLabelValues []string, tracker *roletracker.RoleTracker) {
	role := roletracker.GetRole(tracker)
	for _, status := range ConditionStatusValues {
		var v float64
		if status == conditionStatus {
			v = 1
		}
		labels := append([]string{string(lq.Name), lq.Namespace, string(status), role}, customLabelValues...)
		LocalQueueByStatus.WithLabelValues(labels...).Set(v)
	}
}

func ClearCacheMetrics(cqName string) {
	clearScopedGaugeMetrics(gaugeCleanupScopeClusterQueueCache, prometheus.Labels{"cluster_queue": cqName})
}

func ClearLocalQueueCacheMetrics(lq LocalQueueReference) {
	clearScopedGaugeMetrics(gaugeCleanupScopeLocalQueueCache, prometheus.Labels{"name": string(lq.Name), "namespace": lq.Namespace})
}

func ReportClusterQueueQuotas(cohort kueue.CohortReference, queue, flavor, resource string, nominal, borrowing, lending float64, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cohort), queue, flavor, resource, roletracker.GetRole(tracker)}, customLabelValues...)
	ClusterQueueResourceNominalQuota.WithLabelValues(labels...).Set(nominal)
	ClusterQueueResourceBorrowingLimit.WithLabelValues(labels...).Set(borrowing)
	ClusterQueueResourceLendingLimit.WithLabelValues(labels...).Set(lending)
}

func ReportClusterQueueLendableUnusedQuota(
	cohort kueue.CohortReference,
	queue, flavor,
	resource string,
	lendable float64,
	customLabelValues []string,
	tracker *roletracker.RoleTracker,
) {
	labels := append([]string{string(cohort), queue, flavor, resource, roletracker.GetRole(tracker)}, customLabelValues...)
	ClusterQueueLendableUnusedQuota.WithLabelValues(labels...).Set(lendable)
}

func ReportCohortSubtreeQuota(
	cohort kueue.CohortReference,
	flavor kueue.ResourceFlavorReference,
	resource corev1.ResourceName,
	quota float64,
	customLabelValues []string,
	tracker *roletracker.RoleTracker,
) {
	labels := append([]string{string(cohort), string(flavor), string(resource), roletracker.GetRole(tracker)}, customLabelValues...)
	CohortSubtreeQuota.WithLabelValues(labels...).Set(quota)
}

func ReportCohortSubtreeAdmittedWorkload(cohort kueue.CohortReference, priorityClass string, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cohort), priorityClass, roletracker.GetRole(tracker)}, customLabelValues...)
	CohortSubtreeAdmittedWorkloadsTotal.WithLabelValues(labels...).Inc()
}

func ReportCohortLendableUnusedQuota(
	cohort kueue.CohortReference,
	flavor kueue.ResourceFlavorReference,
	resource corev1.ResourceName,
	lendable float64,
	customLabelValues []string,
	tracker *roletracker.RoleTracker,
) {
	labels := append([]string{string(cohort), string(flavor), string(resource), roletracker.GetRole(tracker)}, customLabelValues...)
	CohortLendableUnusedQuota.WithLabelValues(labels...).Set(lendable)
}

func cohortPartialMatchLabels(cohort kueue.CohortReference, flavor, resource string) prometheus.Labels {
	lbls := prometheus.Labels{"cohort": string(cohort)}
	if len(flavor) != 0 {
		lbls["flavor"] = flavor
	}
	if len(resource) != 0 {
		lbls["resource"] = resource
	}
	return lbls
}

func ClearCohortSubtreeQuota(cohort kueue.CohortReference, flavor kueue.ResourceFlavorReference, resource corev1.ResourceName) {
	lbls := cohortPartialMatchLabels(cohort, string(flavor), string(resource))
	CohortSubtreeQuota.DeletePartialMatch(lbls)
}

func ClearCohortLendableUnusedQuota(cohort kueue.CohortReference, flavor kueue.ResourceFlavorReference, resource corev1.ResourceName) {
	lbls := cohortPartialMatchLabels(cohort, string(flavor), string(resource))
	CohortLendableUnusedQuota.DeletePartialMatch(lbls)
}

func ReportCohortSubtreeResourceReservations(
	cohort kueue.CohortReference,
	flavor kueue.ResourceFlavorReference,
	resource corev1.ResourceName,
	usage float64,
	customLabelValues []string,
	tracker *roletracker.RoleTracker,
) {
	labels := append([]string{string(cohort), string(flavor), string(resource), roletracker.GetRole(tracker)}, customLabelValues...)
	CohortSubtreeResourceReservations.WithLabelValues(labels...).Set(usage)
}

func ClearCohortSubtreeResourceReservations(cohort kueue.CohortReference, flavor kueue.ResourceFlavorReference, resource corev1.ResourceName) {
	lbls := cohortPartialMatchLabels(cohort, string(flavor), string(resource))
	CohortSubtreeResourceReservations.DeletePartialMatch(lbls)
}

func ReportCohortInfo(
	cohort, parentCohort, rootCohort kueue.CohortReference,
	dynamicQuotaOrchestrator kueuealpha.DynamicQuotaOrchestratorReference,
	customLabelValues []string,
	tracker *roletracker.RoleTracker,
) {
	labels := make([]string, 0, 5+len(customLabelValues))
	labels = append(labels, string(cohort), string(parentCohort), string(rootCohort), string(dynamicQuotaOrchestrator), roletracker.GetRole(tracker))
	labels = append(labels, customLabelValues...)
	CohortInfo.WithLabelValues(labels...).Set(1)
}

func ClearCohortInfo(cohort kueue.CohortReference) {
	CohortInfo.DeletePartialMatch(prometheus.Labels{"cohort": string(cohort)})
}

func ReportClusterQueueInfo(
	cqName kueue.ClusterQueueReference,
	parentCohort, rootCohort kueue.CohortReference,
	dynamicQuotaOrchestrator kueuealpha.DynamicQuotaOrchestratorReference,
	customLabelValues []string,
	tracker *roletracker.RoleTracker,
) {
	labels := make([]string, 0, 5+len(customLabelValues))
	labels = append(labels, string(cqName), string(parentCohort), string(rootCohort), string(dynamicQuotaOrchestrator), roletracker.GetRole(tracker))
	labels = append(labels, customLabelValues...)
	ClusterQueueInfo.WithLabelValues(labels...).Set(1)
}

func ClearClusterQueueInfo(cqName kueue.ClusterQueueReference) {
	ClusterQueueInfo.DeletePartialMatch(prometheus.Labels{"cluster_queue": string(cqName)})
}

func ReportClusterQueueResourceReservations(cohort kueue.CohortReference, queue, flavor, resource string, usage float64, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cohort), queue, flavor, resource, roletracker.GetRole(tracker)}, customLabelValues...)
	ClusterQueueResourceReservations.WithLabelValues(labels...).Set(usage)
}

func ReportClusterQueueResourcePending(queue, resource string, pending float64, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{queue, resource, roletracker.GetRole(tracker)}, customLabelValues...)
	ClusterQueueResourcePending.WithLabelValues(labels...).Set(pending)
}

func ClearClusterQueueResourcePendingMetrics(cqName string) {
	ClusterQueueResourcePending.DeletePartialMatch(prometheus.Labels{"cluster_queue": cqName})
}

func ReportLocalQueueResourceReservations(lq LocalQueueReference, flavor, resource string, usage float64, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, flavor, resource, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueResourceReservations.WithLabelValues(labels...).Set(usage)
}

func ReportClusterQueueResourceUsage(cohort kueue.CohortReference, queue, flavor, resource string, usage float64, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cohort), queue, flavor, resource, roletracker.GetRole(tracker)}, customLabelValues...)
	ClusterQueueResourceUsage.WithLabelValues(labels...).Set(usage)
}

func ReportLocalQueueResourceUsage(lq LocalQueueReference, flavor, resource string, usage float64, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, flavor, resource, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueResourceUsage.WithLabelValues(labels...).Set(usage)
}

func ReportLocalQueueAdmissionFairSharingUsage(lq LocalQueueReference, clusterQueue kueue.ClusterQueueReference, usage float64, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, string(clusterQueue), roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueAdmissionFairSharingUsage.WithLabelValues(labels...).Set(usage)
}

func ReportClusterQueueWeightedShare(cq kueue.ClusterQueueReference, cohort kueue.CohortReference, weightedShare float64, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cq), string(cohort), roletracker.GetRole(tracker)}, customLabelValues...)
	ClusterQueueWeightedShare.WithLabelValues(labels...).Set(weightedShare)
}

func ReportCohortWeightedShare(cohort kueue.CohortReference, weightedShare float64, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cohort), roletracker.GetRole(tracker)}, customLabelValues...)
	CohortWeightedShare.WithLabelValues(labels...).Set(weightedShare)
}

func ReportCohortSubtreeAdmittedActiveWorkloads(cohort kueue.CohortReference, count int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cohort), roletracker.GetRole(tracker)}, customLabelValues...)
	CohortSubtreeAdmittedActiveWorkloads.WithLabelValues(labels...).Set(float64(count))
}

func ClearCohortSubtreeAdmittedActiveWorkloads(cohort kueue.CohortReference) {
	CohortSubtreeAdmittedActiveWorkloads.DeletePartialMatch(prometheus.Labels{"cohort": string(cohort)})
}

// DeleteCohortSubtreeAdmittedActiveWorkloads removes the cohort subtree
// admitted-active series for the given custom-label values.
func DeleteCohortSubtreeAdmittedActiveWorkloads(cohort kueue.CohortReference, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cohort), roletracker.GetRole(tracker)}, customLabelValues...)
	CohortSubtreeAdmittedActiveWorkloads.DeleteLabelValues(labels...)
}

func ReportAdmittedActiveWorkloads(cqName kueue.ClusterQueueReference, incr int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), roletracker.GetRole(tracker)}, customLabelValues...)
	AdmittedActiveWorkloads.WithLabelValues(labels...).Add(float64(incr))
}

func ReportReservingActiveWorkloads(cqName kueue.ClusterQueueReference, count int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), roletracker.GetRole(tracker)}, customLabelValues...)
	ReservingActiveWorkloads.WithLabelValues(labels...).Set(float64(count))
}

func ReportLocalQueueAdmittedActiveWorkloads(lq LocalQueueReference, incr int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueAdmittedActiveWorkloads.WithLabelValues(labels...).Add(float64(incr))
}

// ClearClusterQueueAdmittedActiveWorkloadsSeries removes all admitted active workload series for cqName.
func ClearClusterQueueAdmittedActiveWorkloadsSeries(cqName kueue.ClusterQueueReference) {
	AdmittedActiveWorkloads.DeletePartialMatch(prometheus.Labels{"cluster_queue": string(cqName)})
}

// ClearLocalQueueAdmittedActiveWorkloadsSeries removes all admitted active workload series for lq.
func ClearLocalQueueAdmittedActiveWorkloadsSeries(lq LocalQueueReference) {
	LocalQueueAdmittedActiveWorkloads.DeletePartialMatch(prometheus.Labels{
		"name":      string(lq.Name),
		"namespace": lq.Namespace,
	})
}

func ReportLocalQueueReservingActiveWorkloads(lq LocalQueueReference, count int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueueReservingActiveWorkloads.WithLabelValues(labels...).Set(float64(count))
}

func ReportPodsReadyActiveWorkloads(cqName kueue.ClusterQueueReference, incr int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), roletracker.GetRole(tracker)}, customLabelValues...)
	PodsReadyActiveWorkloads.WithLabelValues(labels...).Add(float64(incr))
}

func ReportLocalQueuePodsReadyActiveWorkloads(lq LocalQueueReference, incr int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(lq.Name), lq.Namespace, roletracker.GetRole(tracker)}, customLabelValues...)
	LocalQueuePodsReadyActiveWorkloads.WithLabelValues(labels...).Add(float64(incr))
}

// ClearClusterQueuePodsReadyActiveWorkloadsSeries removes all pods-ready active workload series for cqName.
func ClearClusterQueuePodsReadyActiveWorkloadsSeries(cqName kueue.ClusterQueueReference) {
	PodsReadyActiveWorkloads.DeletePartialMatch(prometheus.Labels{"cluster_queue": string(cqName)})
}

// ClearLocalQueuePodsReadyActiveWorkloadsSeries removes all pods-ready active workload series for lq.
func ClearLocalQueuePodsReadyActiveWorkloadsSeries(lq LocalQueueReference) {
	LocalQueuePodsReadyActiveWorkloads.DeletePartialMatch(prometheus.Labels{
		"name":      string(lq.Name),
		"namespace": lq.Namespace,
	})
}

func ReportPodsReadyToEvictedTimeSeconds(cqName kueue.ClusterQueueReference, reason, underlyingCause string, waitTime time.Duration, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), reason, underlyingCause, roletracker.GetRole(tracker)}, customLabelValues...)
	PodsReadyToEvictedTimeSeconds.WithLabelValues(labels...).Observe(waitTime.Seconds())
}

func ReportAdmissionCyclePreemptionSkips(cqName kueue.ClusterQueueReference, count int, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), roletracker.GetRole(tracker)}, customLabelValues...)
	AdmissionCyclePreemptionSkips.WithLabelValues(labels...).Set(float64(count))
}

// ReportPreemptionTargetRecomputation increments the counter for a preemption
// target recomputation result. The result must be one of
// PreemptionTargetRecomputationResultNewTargets, PreemptionTargetRecomputationResultDeferredFit,
// or PreemptionTargetRecomputationResultSkipped.
func ReportPreemptionTargetRecomputation(cqName kueue.ClusterQueueReference, result PreemptionTargetRecomputationResult, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), string(result), roletracker.GetRole(tracker)}, customLabelValues...)
	PreemptionTargetRecomputationsTotal.WithLabelValues(labels...).Inc()
}

// ReportRefillStop increments the counter for a FairSharingRefill stop reason
// after an admission in a scheduling cycle.
func ReportRefillStop(cqName kueue.ClusterQueueReference, reason RefillStopReason, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), string(reason), roletracker.GetRole(tracker)}, customLabelValues...)
	RefillStopsTotal.WithLabelValues(labels...).Inc()
}

// ReportTASNodeReplacement increments the counter for a TAS failed node
// replacement outcome. The result must be one of TASNodeReplacementResultReplaced,
// TASNodeReplacementResultNoReplacement, or TASNodeReplacementResultMultipleNodeFailures.
func ReportTASNodeReplacement(cqName kueue.ClusterQueueReference, result TASNodeReplacementResult, customLabelValues []string, tracker *roletracker.RoleTracker) {
	labels := append([]string{string(cqName), string(result), roletracker.GetRole(tracker)}, customLabelValues...)
	TASNodeReplacementsTotal.WithLabelValues(labels...).Inc()
}

func clearScopedGaugeMetrics(scope gaugeCleanupScope, lbls prometheus.Labels) {
	for _, g := range gaugeVecsByScope[scope] {
		g.DeletePartialMatch(lbls)
	}
}

// ClearGaugeMetricsForRole deletes all gauge metric time series matching
// replica_role=role. Called during HA role transitions to remove stale
// time series reported under the old role.
func ClearGaugeMetricsForRole(role string) {
	clearScopedGaugeMetrics(gaugeCleanupScopeRole, prometheus.Labels{"replica_role": role})
}

func ClearClusterQueueResourceMetrics(cqName string) {
	clearScopedGaugeMetrics(gaugeCleanupScopeClusterQueueResource, prometheus.Labels{"cluster_queue": cqName})
}

func ClearLocalQueueResourceMetrics(lq LocalQueueReference) {
	clearScopedGaugeMetrics(gaugeCleanupScopeLocalQueueResource, prometheus.Labels{
		"name":      string(lq.Name),
		"namespace": lq.Namespace,
	})
}

func ClearClusterQueueResourceQuotas(cqName, flavor, resource string) {
	lbls := prometheus.Labels{
		"cluster_queue": cqName,
		"flavor":        flavor,
	}

	if len(resource) != 0 {
		lbls["resource"] = resource
	}

	ClusterQueueResourceNominalQuota.DeletePartialMatch(lbls)
	ClusterQueueResourceBorrowingLimit.DeletePartialMatch(lbls)
	ClusterQueueResourceLendingLimit.DeletePartialMatch(lbls)
	ClusterQueueLendableUnusedQuota.DeletePartialMatch(lbls)
}

func ClearClusterQueueResourceUsage(cqName, flavor, resource string) {
	lbls := prometheus.Labels{
		"cluster_queue": cqName,
		"flavor":        flavor,
	}

	if len(resource) != 0 {
		lbls["resource"] = resource
	}

	ClusterQueueResourceUsage.DeletePartialMatch(lbls)
}

func ClearClusterQueueResourceReservations(cqName, flavor, resource string) {
	lbls := prometheus.Labels{
		"cluster_queue": cqName,
		"flavor":        flavor,
	}

	if len(resource) != 0 {
		lbls["resource"] = resource
	}

	ClusterQueueResourceReservations.DeletePartialMatch(lbls)
}

func Register() {
	metrics.Registry.MustRegister(
		buildInfo,
		featureEnabled,
		AdmissionAttemptsTotal,
		admissionAttemptDuration,
		MultiKueueWorkloadsDispatchedTotal,
		MultiKueueWorkloadsAdmittedTotal,
		MultiKueueWorkloadsEvictedTotal,
		MultiKueueWorkloadNominationRounds,
		AdmissionCyclePreemptionSkips,
		PreemptionTargetRecomputationsTotal,
		RefillStopsTotal,
		TASNodeReplacementsTotal,
		PendingWorkloads,
		PendingSchedulingHashes,
		FinishedWorkloads,
		QuotaReservedWorkloadsTotal,
		FinishedWorkloadsTotal,
		QuotaReservedWaitTime,
		PodsReadyToEvictedTimeSeconds,
		AdmittedWorkloadsTotal,
		AdmissionWaitTime,
		WorkloadRecoveryWaitTime,
		AdmissionChecksWaitTime,
		QueuedUntilReadyWaitTime,
		AdmittedUntilReadyWaitTime,
		EvictedWorkloadsTotal,
		ReplacedWorkloadSlicesTotal,
		ExcessPodsDeletedTotal,
		EvictedWorkloadsOnceTotal,
		PreemptedWorkloadsTotal,
		PartiallyPreemptedWorkloadsTotal,
		WorkloadEvictionLatencySeconds,
		ReservingActiveWorkloads,
		AdmittedActiveWorkloads,
		PodsReadyActiveWorkloads,
		ClusterQueueByStatus,
		ClusterQueueResourceReservations,
		ClusterQueueResourcePending,
		ClusterQueueResourceUsage,
		ClusterQueueResourceNominalQuota,
		ClusterQueueResourceBorrowingLimit,
		ClusterQueueResourceLendingLimit,
		ClusterQueueLendableUnusedQuota,
		ClusterQueueWeightedShare,
		ClusterQueueInfo,
		CohortInfo,
		CohortWeightedShare,
		CohortSubtreeQuota,
		CohortLendableUnusedQuota,
		CohortSubtreeAdmittedWorkloadsTotal,
		CohortSubtreeResourceReservations,
		CohortSubtreeAdmittedActiveWorkloads,
		PodSchedulingGateRemovalSeconds,
		UnadmittedWorkloads,
		ExecutionTimeSeconds,
	)
	metrics.Registry.MustRegister(WorkloadCreationLatency)
	if features.Enabled(features.LocalQueueMetrics) {
		RegisterLQMetrics()
	}

	// Feature gates are finalized only after the --feature-gates flag and the
	// configuration file are merged, which happens long after this package is
	// initialized, so the gauge is seeded here rather than at declaration.
	reportFeatureGates()
}

// reportFeatureGates records a snapshot of Kueue's feature gates. Gates are immutable
// once the process has started, so there is nothing to refresh afterwards.
func reportFeatureGates() {
	featureEnabled.Reset()
	for f, spec := range features.KueueFeatureGates() {
		value := 0.0
		if features.Enabled(f) {
			value = 1.0
		}
		featureEnabled.WithLabelValues(string(f), string(spec.PreRelease)).Set(value)
	}
}

func RegisterLQMetrics() {
	metrics.Registry.MustRegister(
		LocalQueuePendingWorkloads,
		LocalQueueFinishedWorkloads,
		LocalQueueQuotaReservedWorkloadsTotal,
		LocalQueueFinishedWorkloadsTotal,
		LocalQueueQuotaReservedWaitTime,
		LocalQueueAdmittedWorkloadsTotal,
		LocalQueueAdmissionWaitTime,
		LocalQueueAdmissionChecksWaitTime,
		LocalQueueQueuedUntilReadyWaitTime,
		LocalQueueAdmittedUntilReadyWaitTime,
		LocalQueueEvictedWorkloadsTotal,
		LocalQueueWorkloadRecoveryWaitTime,
		LocalQueueReservingActiveWorkloads,
		LocalQueueAdmittedActiveWorkloads,
		LocalQueuePodsReadyActiveWorkloads,
		LocalQueueByStatus,
		LocalQueueResourceReservations,
		LocalQueueResourceUsage,
		LocalQueueAdmissionFairSharingUsage,
		LocalQueueUnadmittedWorkloads,
		LocalQueueExecutionTimeSeconds,
		LocalQueueWorkloadCreationLatency,
	)
}

func ReportUnadmittedWorkload(
	cqName kueue.ClusterQueueReference,
	reason, underlyingCause string,
	customLabelValues []string,
	tracker *roletracker.RoleTracker,
	count int,
) {
	labels := append(
		[]string{string(cqName), reason, underlyingCause, roletracker.GetRole(tracker)},
		customLabelValues...,
	)
	UnadmittedWorkloads.WithLabelValues(labels...).Set(float64(count))
}

func ClearUnadmittedWorkloadLabelValues(
	cqName kueue.ClusterQueueReference,
	reason, underlyingCause string,
	customLabelValues []string,
	tracker *roletracker.RoleTracker,
) {
	labels := append(
		[]string{string(cqName), reason, underlyingCause, roletracker.GetRole(tracker)},
		customLabelValues...,
	)
	UnadmittedWorkloads.DeleteLabelValues(labels...)
}

func ReportLocalQueueUnadmittedWorkload(
	lq LocalQueueReference,
	cqName kueue.ClusterQueueReference,
	reason, underlyingCause string,
	customLabelValues []string,
	tracker *roletracker.RoleTracker,
	count int,
) {
	labels := append(
		[]string{
			string(lq.Name),
			lq.Namespace,
			string(cqName),
			reason,
			underlyingCause,
			roletracker.GetRole(tracker),
		},
		customLabelValues...,
	)
	LocalQueueUnadmittedWorkloads.WithLabelValues(labels...).Set(float64(count))
}

func ClearLocalQueueUnadmittedWorkloadLabelValues(
	lq LocalQueueReference,
	cqName kueue.ClusterQueueReference,
	reason, underlyingCause string,
	customLabelValues []string,
	tracker *roletracker.RoleTracker,
) {
	labels := append(
		[]string{
			string(lq.Name),
			lq.Namespace,
			string(cqName),
			reason,
			underlyingCause,
			roletracker.GetRole(tracker),
		},
		customLabelValues...,
	)
	LocalQueueUnadmittedWorkloads.DeleteLabelValues(labels...)
}

func TrackWorkload(cl *CustomLabels, tracker *LabelValsTracker, w *kueue.Workload) {
	if cl.KindConfigured(configapi.SourceKindWorkload) {
		tracker.Incr(cl.MakeValsSet(configapi.SourceKindWorkload, w.Labels, w.Annotations))
	} else {
		tracker.Incr(EmptyValsSet())
	}
}

func UntrackWorkload(cl *CustomLabels, tracker *LabelValsTracker, w *kueue.Workload) {
	if cl.KindConfigured(configapi.SourceKindWorkload) {
		tracker.Decr(cl.MakeValsSet(configapi.SourceKindWorkload, w.Labels, w.Annotations))
	} else {
		tracker.Decr(EmptyValsSet())
	}
}
