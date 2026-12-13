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
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/workload"
)

// markResidualTASPod counts the Pod as residual if no reservation covers it,
// including a reservation whose removal is pending.
// Must be called under the write lock.
func (n *nonTasUsageCache) markResidualTASPod(pod tasPodUsageValue) {
	if n.reservations.covers(&pod) || n.pendingRemovals.covers(&pod) {
		return
	}
	if n.residualTASPods == nil {
		n.residualTASPods = make(map[client.ObjectKey]tasPodUsageValue)
	}
	n.residualTASPods[pod.podKey] = pod
	if n.residualTASNodeUsage == nil {
		n.residualTASNodeUsage = make(map[string]resources.Requests)
	}
	usage := n.residualTASNodeUsage[pod.node]
	if usage == nil {
		usage = resources.NewRequests()
		n.residualTASNodeUsage[pod.node] = usage
	}
	usage.Add(pod.usage)
	usage.Add(resources.OnePodRequest)
}

// unmarkResidualTASPod stops counting the Pod as residual, if it was. It
// returns the node of the Pod and the count of residual Pods left on it.
// Must be called under the write lock.
func (n *nonTasUsageCache) unmarkResidualTASPod(key client.ObjectKey) (string, resources.Amount) {
	pod, found := n.residualTASPods[key]
	if !found {
		return "", resources.Amount{}
	}
	delete(n.residualTASPods, key)
	usage := n.residualTASNodeUsage[pod.node]
	usage.Sub(pod.usage)
	usage.Sub(resources.OnePodRequest)
	pods := usage.ResourceValue(corev1.ResourcePods)
	if pods.Sign() <= 0 {
		delete(n.residualTASNodeUsage, pod.node)
	}
	return pod.node, pods
}

// refreshResidualTASPods checks again whether a reservation covers the Pods
// that carry one of the references as their Workload or slice reference.
// Must be called under the write lock.
func (n *nonTasUsageCache) refreshResidualTASPods(refs []workload.Reference) {
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		for _, pod := range n.tasPodsByWorkload[ref] {
			n.unmarkResidualTASPod(pod.podKey)
			n.markResidualTASPod(*pod)
		}
		for _, pod := range n.tasPodsBySliceWorkload[ref] {
			n.unmarkResidualTASPod(pod.podKey)
			n.markResidualTASPod(*pod)
		}
	}
}

// applyPendingTASRemovals checks again the Pods of the reservations whose
// removal is pending. A snapshot calls it under the Cache read lock, so no
// Workload update is between the removal and the add of its reservation.
// Must be called under the write lock.
func (n *nonTasUsageCache) applyPendingTASRemovals() {
	if len(n.pendingRemovals) == 0 {
		return
	}
	refs := slices.Collect(maps.Keys(n.pendingRemovals))
	n.pendingRemovals = nil
	n.refreshResidualTASPods(refs)
}

// appendUncoveredPartialNonHostnamePods checks Pods belonging to Workloads
// whose reservation is partial and retains at least one non-hostname-leaf
// PodSet. Event-time coverage treats those Pods as covered until a snapshot
// provides the flavor domain mapping needed to resolve each Pod's node to
// its usage domain. Must be called under the write lock after
// applyPendingTASRemovals.
func (n *nonTasUsageCache) appendUncoveredPartialNonHostnamePods(
	tasSnapshots map[kueue.ResourceFlavorReference]*TASFlavorSnapshot,
	releasing tasReservations,
	releasingPods map[client.ObjectKey]types.UID,
	result map[string]resources.Requests,
	residualPods *[]tasPodUsageValue,
) {
	seen := make(map[client.ObjectKey]struct{})
	checkPod := func(pod *tasPodUsageValue) {
		if _, alreadyResidual := n.residualTASPods[pod.podKey]; alreadyResidual {
			return
		}
		if _, checked := seen[pod.podKey]; checked {
			return
		}
		seen[pod.podKey] = struct{}{}
		if n.reservations.coversInSnapshots(pod, tasSnapshots) {
			return
		}
		usage := result[pod.node]
		if usage == nil {
			usage = resources.NewRequests()
			result[pod.node] = usage
		}
		usage.Add(pod.usage)
		usage.Add(resources.OnePodRequest)
		podVal := *pod
		uid, known := releasingPods[podVal.podKey]
		podVal.releasing = (known && uid == podVal.podUID) || releasing.covers(&podVal)
		*residualPods = append(*residualPods, podVal)
	}
	for wlRef := range n.partialNonHostnameRefs {
		for _, ref := range n.reservations.listedUnder(wlRef) {
			for _, pod := range n.tasPodsByWorkload[ref] {
				checkPod(pod)
			}
			for _, pod := range n.tasPodsBySliceWorkload[ref] {
				checkPod(pod)
			}
		}
	}
}
