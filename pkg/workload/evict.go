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

package workload

import (
	"context"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/api"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/workload/patching"
)

// IsEvictedByDeactivation returns true if the workload is evicted by deactivation.
func IsEvictedByDeactivation(w *kueue.Workload) bool {
	cond := apimeta.FindStatusCondition(w.Status.Conditions, kueue.WorkloadEvicted)
	return cond != nil && cond.Status == metav1.ConditionTrue && strings.HasPrefix(cond.Reason, kueue.WorkloadDeactivated)
}

// IsEvictedDueToDeactivationByKueue returns true if the workload is evicted by deactivation by kueue.
func IsEvictedDueToDeactivationByKueue(w *kueue.Workload) bool {
	cond := apimeta.FindStatusCondition(w.Status.Conditions, kueue.WorkloadEvicted)
	return cond != nil && cond.Status == metav1.ConditionTrue &&
		strings.HasPrefix(cond.Reason, patching.ReasonWithCause(kueue.WorkloadDeactivated, ""))
}

func IsEvictedByPodsReadyTimeout(w *kueue.Workload) (*metav1.Condition, bool) {
	cond := apimeta.FindStatusCondition(w.Status.Conditions, kueue.WorkloadEvicted)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != kueue.WorkloadEvictedByPodsReadyTimeout {
		return nil, false
	}
	return cond, true
}

func IsEvictedByAdmissionCheck(w *kueue.Workload) (*metav1.Condition, bool) {
	cond := apimeta.FindStatusCondition(w.Status.Conditions, kueue.WorkloadEvicted)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != kueue.WorkloadEvictedByAdmissionCheck {
		return nil, false
	}
	return cond, true
}

func IsEvicted(w *kueue.Workload) bool {
	return apimeta.IsStatusConditionTrue(w.Status.Conditions, kueue.WorkloadEvicted)
}

// workloadsWithPodsReadyToEvictedTime is the amount of time it takes a workload's pods running to getting evicted.
// This measures runtime of workloads that do not run to completion (ie are evicted).
func workloadsWithPodsReadyToEvictedTime(wl *kueue.Workload) *time.Duration {
	var podsReady *time.Time
	if c := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsReady); c != nil && c.Status == metav1.ConditionTrue {
		podsReady = &c.LastTransitionTime.Time
	} else {
		return nil
	}

	var evicted *time.Time
	if c := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted); c != nil && c.Status == metav1.ConditionTrue {
		evicted = &c.LastTransitionTime.Time
	} else {
		return nil
	}

	return new(evicted.Sub(*podsReady))
}

func SetEvictedCondition(w *kueue.Workload, now time.Time, reason string, message string) bool {
	condition := metav1.Condition{
		Type:               kueue.WorkloadEvicted,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(now),
		Reason:             reason,
		Message:            api.TruncateConditionMessage(message),
		ObservedGeneration: w.Generation,
	}
	return apimeta.SetStatusCondition(&w.Status.Conditions, condition)
}

func SetPreemptedCondition(w *kueue.Workload, now time.Time, reason string, message string) bool {
	condition := metav1.Condition{
		Type:               kueue.WorkloadPreempted,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(now),
		Reason:             reason,
		Message:            api.TruncateConditionMessage(message),
	}
	return apimeta.SetStatusCondition(&w.Status.Conditions, condition)
}

type EvictOption func(*EvictOptions)

type EvictOptions struct {
	CustomPrepare           func(wl *kueue.Workload)
	StrictApply             bool
	RetryOnConflictForPatch bool
}

func defaultEvictOptions() *EvictOptions {
	return &EvictOptions{
		CustomPrepare: nil,
		StrictApply:   true,
	}
}

func WithEvictCustomPrepare(customPrepare func(wl *kueue.Workload)) EvictOption {
	return func(o *EvictOptions) {
		if customPrepare != nil {
			o.CustomPrepare = customPrepare
		}
	}
}

func WithEvictLooseOnApply() EvictOption {
	return func(o *EvictOptions) {
		o.StrictApply = false
	}
}

func WithEvictRetryOnConflict() EvictOption {
	return func(o *EvictOptions) {
		o.RetryOnConflictForPatch = true
	}
}

// Evict marks wl as evicted and reports the eviction. If a retry after a conflict
// reads wl without a quota reservation, Evict writes and reports nothing, and
// returns wl with a nil status.admission.
func Evict(
	ctx context.Context,
	c client.Client,
	recorder events.EventRecorder,
	wl *kueue.Workload,
	reason, msg string,
	underlyingCause kueue.EvictionUnderlyingCause,
	clock clock.Clock,
	recordLocalQueueMetrics func(logr.Logger, *kueue.Workload, func()),
	tracker *roletracker.RoleTracker,
	cl *metrics.CustomLabels,
	options ...EvictOption,
) error {
	opts := defaultEvictOptions()
	for _, opt := range options {
		opt(opts)
	}

	var (
		hadAdmission              = wl.Status.Admission != nil
		reportWorkloadEvictedOnce bool
	)

	var patchOpts []patching.PatchStatusOption

	if !opts.StrictApply {
		patchOpts = append(patchOpts, patching.WithLooseOnApply())
	}

	if opts.RetryOnConflictForPatch {
		patchOpts = append(patchOpts, patching.WithRetryOnConflict())
	}

	if err := patching.PatchAdmissionStatus(ctx, c, wl, clock, func(wl *kueue.Workload) (bool, error) {
		// A retry after a conflict reads the Workload again. Without a quota
		// reservation, there is nothing left to evict.
		if hadAdmission && wl.Status.Admission == nil {
			return false, nil
		}
		if opts.CustomPrepare != nil {
			opts.CustomPrepare(wl)
		}

		evictionReason := reason
		if reason == kueue.WorkloadDeactivated && underlyingCause != "" {
			evictionReason = patching.ReasonWithCause(evictionReason, string(underlyingCause))
		}
		prepareForEviction(wl, clock.Now(), evictionReason, msg)
		reportWorkloadEvictedOnce = workloadEvictionStateInc(wl, reason, underlyingCause)
		return true, nil
	}, patchOpts...); err != nil {
		return err
	}
	if !hadAdmission {
		// This is an extra safeguard for access to `wl.Status.Admission`.
		// This function is expected to be called only for workload which have
		// Admission.
		log := log.FromContext(ctx)
		log.V(1).Info("Unexpected eviction of workload without status.Admission", "workload", klog.KObj(wl))
		return nil
	}
	if wl.Status.Admission == nil {
		log.FromContext(ctx).V(3).Info("Skipped the eviction of a workload without a quota reservation", "workload", klog.KObj(wl))
		return nil
	}
	reportEvictedWorkload(log.FromContext(ctx), recorder, wl, wl.Status.Admission.ClusterQueue, reason, msg, underlyingCause, recordLocalQueueMetrics, tracker, cl)
	if reportWorkloadEvictedOnce {
		metrics.ReportEvictedWorkloadsOnce(wl.Status.Admission.ClusterQueue, reason, string(underlyingCause), patching.PriorityClassName(wl), cl.CQGet(wl.Status.Admission.ClusterQueue), tracker)
	}
	return nil
}

// IsRequeuedOnEviction reports whether a Workload evicted for the given reason
// can be requeued immediately. Other eviction reasons wait for a backoff or for
// the underlying condition (such as queue stop or deactivation) to clear.
func IsRequeuedOnEviction(evictionReason string) bool {
	return evictionReason == kueue.WorkloadEvictedByPreemption || evictionReason == kueue.WorkloadEvictedDueToNodeFailures
}

// ReleaseQuotaAfterEviction completes eviction by recording the WorkloadRequeued
// condition from evCond and unsetting the quota reservation.
// Returns whether any change was done.
func ReleaseQuotaAfterEviction(wl *kueue.Workload, evCond *metav1.Condition, requeued bool, now time.Time) bool {
	updated := SetRequeuedCondition(wl, evCond.Reason, evCond.Message, requeued)
	reason := UnadmittedWorkloadReasonWithFallback(
		kueue.WorkloadQuotaReservedReasonPendingEvaluation,
		kueue.WorkloadPending, //nolint:staticcheck // SA1019: fallback
	)
	if UnsetQuotaReservationWithCondition(wl, reason, evCond.Message, now) {
		updated = true
	}
	return updated
}

// ResetPodsReadyCondition sets PodsReady=False/WaitForStart. Returns whether
// any change was done.
func ResetPodsReadyCondition(wl *kueue.Workload, now time.Time) bool {
	return apimeta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{
		Type:               kueue.WorkloadPodsReady,
		Status:             metav1.ConditionFalse,
		Reason:             kueue.WorkloadWaitForStart,
		Message:            PodsNotReadyMessage,
		LastTransitionTime: metav1.NewTime(now),
		ObservedGeneration: wl.Generation,
	})
}

func prepareForEviction(w *kueue.Workload, now time.Time, reason, message string) {
	SetEvictedCondition(w, now, reason, message)
	resetClusterNomination(w)
	ResetChecksOnEviction(w, now)
	resetUnhealthyNodes(w)
	unsetBlockedOnPreemptionGatesCondition(w, now, reason, message)
	closeAllPreemptionGates(w, now)
}

func resetClusterNomination(w *kueue.Workload) {
	w.Status.ClusterName = nil
	w.Status.NominatedClusterNames = nil
}

// ResetChecksOnEviction sets all AdmissionChecks to Pending. Exported for the deactivation
// path in the Workload controller, which bypasses Evict when the Workload is already evicted.
func ResetChecksOnEviction(w *kueue.Workload, now time.Time) {
	checks := w.Status.AdmissionChecks
	for i := range checks {
		if checks[i].State == kueue.CheckStatePending {
			continue
		}
		var retryCount *int32
		if checks[i].State == kueue.CheckStateRetry {
			tmpRetryCount := ptr.Deref(checks[i].RetryCount, 0) + 1
			retryCount = new(tmpRetryCount)
		}
		checks[i] = kueue.AdmissionCheckState{
			Name:                checks[i].Name,
			State:               kueue.CheckStatePending,
			Message:             "Reset to Pending after eviction. Previously: " + string(checks[i].State),
			LastTransitionTime:  metav1.NewTime(now),
			RequeueAfterSeconds: checks[i].RequeueAfterSeconds,
			RetryCount:          retryCount,
		}
	}
}

func resetUnhealthyNodes(w *kueue.Workload) {
	w.Status.UnhealthyNodes = nil
}

func unsetBlockedOnPreemptionGatesCondition(w *kueue.Workload, now time.Time, reason, message string) {
	preemptionSignalCond := apimeta.FindStatusCondition(w.Status.Conditions, kueue.WorkloadBlockedOnPreemptionGates)
	if preemptionSignalCond == nil || preemptionSignalCond.Status != metav1.ConditionTrue {
		return
	}

	condition := metav1.Condition{
		Type:               kueue.WorkloadBlockedOnPreemptionGates,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.NewTime(now),
		Reason:             reason,
		Message:            api.TruncateConditionMessage(message),
		ObservedGeneration: w.Generation,
	}
	apimeta.SetStatusCondition(&w.Status.Conditions, condition)
}

func closeAllPreemptionGates(w *kueue.Workload, now time.Time) {
	for i := range w.Status.PreemptionGates {
		w.Status.PreemptionGates[i].Position = kueue.PreemptionGatePositionClosed
		w.Status.PreemptionGates[i].LastTransitionTime = metav1.NewTime(now)
	}
}

// EvictionPendingLatency returns cluster queue, eviction reason, and latency from the WorkloadEvicted
// condition's last transition until now when oldWl→newWl is the quota-release eviction→pending
// transition that should record workload_eviction_latency_seconds. Otherwise ok is false and other
// return values are zero.
func EvictionPendingLatency(oldWl, newWl *kueue.Workload, now time.Time) (kueue.ClusterQueueReference, string, time.Duration, bool) {
	if oldWl == nil || newWl == nil {
		return "", "", 0, false
	}
	prevStatus := Status(oldWl)
	newStatus := Status(newWl)
	if !FromQuotaReservedOrAdmittedToPending(prevStatus, newStatus) {
		return "", "", 0, false
	}
	c := apimeta.FindStatusCondition(newWl.Status.Conditions, kueue.WorkloadEvicted)
	if c == nil || c.Status != metav1.ConditionTrue {
		return "", "", 0, false
	}
	if oldWl.Status.Admission == nil {
		return "", "", 0, false
	}
	cq := oldWl.Status.Admission.ClusterQueue
	if cq == "" {
		return "", "", 0, false
	}
	return cq, c.Reason, now.Sub(c.LastTransitionTime.Time), true
}

func reportEvictedWorkload(log logr.Logger, recorder events.EventRecorder, wl *kueue.Workload, cqName kueue.ClusterQueueReference,
	reason, message string, underlyingCause kueue.EvictionUnderlyingCause, recordLocalQueueMetrics func(logr.Logger, *kueue.Workload, func()),
	tracker *roletracker.RoleTracker, cl *metrics.CustomLabels,
) {
	priorityClassName := patching.PriorityClassName(wl)
	cqCustomLabels := cl.CQGet(cqName)
	metrics.ReportEvictedWorkloads(cqName, reason, string(underlyingCause), priorityClassName, cqCustomLabels, tracker)
	if podsReadyToEvictionTime := workloadsWithPodsReadyToEvictedTime(wl); podsReadyToEvictionTime != nil {
		metrics.ReportPodsReadyToEvictedTimeSeconds(cqName, reason, string(underlyingCause), *podsReadyToEvictionTime, cqCustomLabels, tracker)
	}
	if recordLocalQueueMetrics != nil {
		recordLocalQueueMetrics(log, wl, func() {
			lqRef := metrics.LQRefFromWorkload(wl)
			metrics.ReportLocalQueueEvictedWorkloads(
				lqRef,
				reason,
				string(underlyingCause),
				priorityClassName,
				cl.LQGet(utilqueue.KeyFromWorkload(wl)),
				tracker,
			)
		})
	}
	eventReason := patching.ReasonWithCause(kueue.WorkloadEvicted, reason)
	if reason == kueue.WorkloadDeactivated && underlyingCause != "" {
		eventReason = patching.ReasonWithCause(eventReason, string(underlyingCause))
	}
	if features.Enabled(features.WaitForPodsReadyUnscheduledTimeout) && reason == kueue.WorkloadEvictedByPodsReadyTimeout && underlyingCause == kueue.WorkloadWaitForScheduling {
		eventReason = patching.ReasonWithCause(eventReason, string(underlyingCause))
	}
	recorder.Eventf(wl, nil, corev1.EventTypeNormal, eventReason, eventReason, api.TruncateEventMessage(message))
}

func ReportPreemption(preemptingCqName kueue.ClusterQueueReference, preemptingReason string, targetCqName kueue.ClusterQueueReference, tracker *roletracker.RoleTracker, cl *metrics.CustomLabels) {
	metrics.ReportPreemption(preemptingCqName, preemptingReason, targetCqName, cl.CQGet(preemptingCqName), tracker)
}

func workloadEvictionStateInc(wl *kueue.Workload, reason string, underlyingCause kueue.EvictionUnderlyingCause) bool {
	evictionState := findSchedulingStatsEvictionByReason(wl, reason, underlyingCause)
	if evictionState == nil {
		evictionState = &kueue.WorkloadSchedulingStatsEviction{
			Reason:          reason,
			UnderlyingCause: underlyingCause,
		}
	}
	report := evictionState.Count == 0
	evictionState.Count++
	setSchedulingStatsEviction(wl, *evictionState)
	return report
}

func findSchedulingStatsEvictionByReason(wl *kueue.Workload, reason string, underlyingCause kueue.EvictionUnderlyingCause) *kueue.WorkloadSchedulingStatsEviction {
	if wl.Status.SchedulingStats != nil {
		for i := range wl.Status.SchedulingStats.Evictions {
			if wl.Status.SchedulingStats.Evictions[i].Reason == reason && wl.Status.SchedulingStats.Evictions[i].UnderlyingCause == underlyingCause {
				return &wl.Status.SchedulingStats.Evictions[i]
			}
		}
	}
	return nil
}

func setSchedulingStatsEviction(wl *kueue.Workload, newEvictionState kueue.WorkloadSchedulingStatsEviction) bool {
	if wl.Status.SchedulingStats == nil {
		wl.Status.SchedulingStats = &kueue.SchedulingStats{}
	}
	evictionState := findSchedulingStatsEvictionByReason(wl, newEvictionState.Reason, newEvictionState.UnderlyingCause)
	if evictionState == nil {
		wl.Status.SchedulingStats.Evictions = append(wl.Status.SchedulingStats.Evictions, newEvictionState)
		return true
	}
	if evictionState.Count != newEvictionState.Count {
		evictionState.Count = newEvictionState.Count
		return true
	}
	return false
}
