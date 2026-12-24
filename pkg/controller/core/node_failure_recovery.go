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

package core

import (
	"context"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/nodefailurerecovery"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
)

const nodeFailureRecoveryRetryInterval = 5 * time.Second

func (r *WorkloadReconciler) reconcileNodeFailureRecovery(ctx context.Context, wl *kueue.Workload, remaining time.Duration) (bool, time.Duration, error) {
	if !features.Enabled(features.NonTASNodeFailureRecovery) || r.waitForPodsReady == nil ||
		r.waitForPodsReady.nodeFailureRecoveryGracePeriod <= 0 || r.apiReader == nil {
		return false, 0, nil
	}
	owner := metav1.GetControllerOf(wl)
	if owner == nil || owner.APIVersion != batchv1.SchemeGroupVersion.String() || owner.Kind != "Job" {
		return false, 0, nil
	}
	for _, podSet := range wl.Status.Admission.PodSetAssignments {
		if podSet.TopologyAssignment != nil {
			return false, 0, nil
		}
	}

	now := r.clock.Now()
	deadline := now.Add(remaining)
	podsReady := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsReady)
	grace := r.waitForPodsReady.nodeFailureRecoveryGracePeriod
	if wait := podsReady.LastTransitionTime.Add(grace).Sub(now); wait > 0 {
		return true, min(wait, remaining), nil
	}

	obs := r.cache.LocalCapacityObservation(wl.Status.Admission.ClusterQueue)
	retryAfter := func() time.Duration {
		return max(time.Nanosecond, min(nodeFailureRecoveryRetryInterval, deadline.Sub(r.clock.Now())))
	}
	if obs == nil {
		return true, retryAfter(), nil
	}
	// Bound both discovery reads by the same remaining recovery window.
	discoveryCtx, cancel := context.WithTimeout(ctx, min(2*time.Second, deadline.Sub(r.clock.Now())))
	node, err := r.failedJobNode(discoveryCtx, wl.Namespace, owner)
	cancel()
	if err != nil {
		ctrl.LoggerFrom(ctx).V(3).Info("Unable to observe failed Job node", "error", err)
		return true, retryAfter(), nil
	}
	if node == nil || !r.clock.Now().Before(deadline) {
		return true, retryAfter(), nil
	}
	ready := utiltas.GetNodeCondition(node, corev1.NodeReady)
	recovery := &kueue.NodeFailureRecoveryStatus{
		NodeName:         node.Name,
		NodeUID:          string(node.UID),
		FailedSince:      ready.LastTransitionTime,
		RecoveryDeadline: metav1.NewTime(deadline),
	}
	confirmed, err := nodefailurerecovery.Confirmed(ctx, r.apiReader, obs, recovery, recovery.RecoveryDeadline.Sub(r.clock.Now()))
	if err != nil {
		ctrl.LoggerFrom(ctx).V(3).Info("Unable to confirm effective quota after node failure", "error", err)
	}
	if !confirmed || !r.clock.Now().Before(deadline) {
		return true, retryAfter(), nil
	}

	return true, 0, workload.Evict(ctx, r.client, r.recorder, wl,
		kueue.WorkloadEvictedDueToNodeFailures, fmt.Sprintf("Job Pods cannot recover on node %s", node.Name),
		"", r.clock, r.cache.RecordLocalQueueMetricsForWorkload, r.roleTracker, r.customLabels,
		workload.WithEvictCustomPrepare(func(wl *kueue.Workload) {
			wl.Status.NodeFailureRecovery = recovery
		}))
}

// failedJobNode finds a single failed node that still holds all of the Job's
// non-ready, non-terminal Pods. An unbound replacement may still recover normally.
func (r *WorkloadReconciler) failedJobNode(ctx context.Context, namespace string, owner *metav1.OwnerReference) (*corev1.Node, error) {
	var pods corev1.PodList
	if err := r.apiReader.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels{
		batchv1.ControllerUidLabel: string(owner.UID),
	}); err != nil {
		return nil, err
	}
	nodeName := ""
	for i := range pods.Items {
		pod := &pods.Items[i]
		podOwner := metav1.GetControllerOf(pod)
		if podOwner == nil || podOwner.UID != owner.UID ||
			pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed ||
			podutil.IsPodReady(pod) {
			continue
		}
		if pod.Spec.NodeName == "" || (nodeName != "" && nodeName != pod.Spec.NodeName) {
			return nil, nil
		}
		nodeName = pod.Spec.NodeName
	}
	if nodeName == "" {
		return nil, nil
	}
	var node corev1.Node
	if err := r.apiReader.Get(ctx, client.ObjectKey{Name: nodeName}, &node); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	ready := utiltas.GetNodeCondition(&node, corev1.NodeReady)
	if ready == nil || ready.Status == corev1.ConditionTrue || ready.LastTransitionTime.IsZero() {
		return nil, nil
	}
	return &node, nil
}
