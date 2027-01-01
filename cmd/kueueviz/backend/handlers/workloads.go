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

package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"kueueviz/middleware"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

type workloadResult struct {
	*kueue.Workload

	Preemption       map[string]any   `json:"preemption"`
	ClusterQueueName string           `json:"clusterQueueName,omitempty"`
	Pods             []map[string]any `json:"pods,omitempty"`
}

func (h *Handlers) WorkloadsWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		namespace := c.Query("namespace")
		identity, _ := middleware.IdentityFromContext(c)
		includeCounts := c.Query("includePodCounts") == "true"
		h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchWorkloads(ctx, namespace, identity, includeCounts)
		}, WorkloadsGVK())(c)
	}
}

func (h *Handlers) WorkloadDetailsWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		namespace := c.Param("namespace")
		workloadName := c.Param("workload_name")
		identity, _ := middleware.IdentityFromContext(c)

		h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchWorkloadDetails(ctx, namespace, workloadName, identity)
		}, WorkloadsGVK())(c)
	}
}

// Pod counts are optional; don't delay workload rows indefinitely on a cold pod informer.
const podCountTimeout = 2 * time.Second

type workloadsResponse struct {
	PodCountsOmitted       bool                `json:"podCountsOmitted,omitempty"`
	Workloads              *kueue.WorkloadList `json:"workloads"`
	UnschedulablePodCounts map[types.UID]int   `json:"unschedulablePodCounts,omitempty"`
}

func (h *Handlers) fetchWorkloads(ctx context.Context, namespace string, identity middleware.Identity, includeCounts bool) (*workloadsResponse, error) {
	wl := &kueue.WorkloadList{}
	if err := h.client.List(ctx, wl, ctrlclient.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("error fetching workloads: %w", err)
	}
	result := &workloadsResponse{Workloads: wl}
	if !includeCounts || namespace == "" {
		return result, nil
	}

	// The workload list refreshes on workload changes. A cluster-wide pod watch would
	// rescan this namespace after unrelated pod churn.
	var pods namespacePods[bool]
	havePods := false
	for i := range wl.Items {
		w := &wl.Items[i]
		if !apimeta.IsStatusConditionTrue(w.Status.Conditions, kueue.WorkloadAdmitted) ||
			apimeta.IsStatusConditionTrue(w.Status.Conditions, kueue.WorkloadFinished) {
			continue
		}
		if !havePods {
			var err error
			podCtx, cancel := context.WithTimeout(ctx, podCountTimeout)
			pods, result.PodCountsOmitted, err = fetchNamespacePods(podCtx, h, identity, namespace, isPodUnschedulable)
			cancel()
			if err != nil || result.PodCountsOmitted {
				result.PodCountsOmitted = true
				break
			}
			havePods = true
		}
		for _, blocked := range pods.podsFor(w) {
			if blocked {
				if result.UnschedulablePodCounts == nil {
					result.UnschedulablePodCounts = make(map[types.UID]int)
				}
				result.UnschedulablePodCounts[w.UID]++
			}
		}
	}
	return result, nil
}

func isPodUnschedulable(p *corev1.Pod) bool {
	if p.Status.Phase == corev1.PodPending {
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodScheduled {
				return c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable
			}
		}
	}
	return false
}

func (h *Handlers) fetchWorkloadDetails(ctx context.Context, namespace, workloadName string, identity middleware.Identity) (any, error) {
	// Fetch the workload details
	w := &kueue.Workload{}
	err := h.client.Get(ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: workloadName}, w)
	if err != nil {
		return nil, fmt.Errorf("error fetching workload %s: %w", workloadName, err)
	}

	// Add preemption details if available
	preempted := apimeta.FindStatusCondition(w.Status.Conditions, kueue.WorkloadPreempted)

	res := workloadResult{
		Workload:         w,
		ClusterQueueName: "Unknown",
		Preemption:       map[string]any{},
	}
	if preempted != nil {
		res.Preemption["preempted"] = preempted.Status == metav1.ConditionTrue
		res.Preemption["reason"] = preempted.Reason
	}

	// Get the local queue name from workload's spec
	localQueueName := string(w.Spec.QueueName)

	if w.Status.Admission != nil && w.Status.Admission.ClusterQueue != "" {
		res.ClusterQueueName = string(w.Status.Admission.ClusterQueue)
	} else if localQueueName != "" {
		hasLocalQueueAccess := true
		if h.authorizer != nil {
			allowed, err := h.authorizer.Authorize(ctx, identity, middleware.ResourceAccess("get", LocalQueuesGVR(), namespace, localQueueName))
			hasLocalQueueAccess = err == nil && allowed
		}
		if hasLocalQueueAccess {
			lq := &kueue.LocalQueue{}
			err := h.client.Get(ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: localQueueName}, lq)
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("error fetching local queue %s: %w", localQueueName, err)
			}
			if err == nil {
				res.ClusterQueueName = string(lq.Spec.ClusterQueue)
			}
		}
	}
	if res.ClusterQueueName == "" {
		res.ClusterQueueName = "Unknown"
	}

	return res, nil
}

func (h *Handlers) WorkloadEventsWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		namespace := c.Param("namespace")
		workloadName := c.Param("workload_name")

		h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchWorkloadEvents(ctx, namespace, workloadName)
		}, EventsGVK())(c)
	}
}

func (h *Handlers) fetchWorkloadEvents(ctx context.Context, namespace, workloadName string) (any, error) {
	el := &corev1.EventList{}
	err := h.client.List(ctx, el, &ctrlclient.ListOptions{
		Namespace:     namespace,
		FieldSelector: fields.OneTermEqualSelector("involvedObject.name", workloadName),
	})
	if err != nil {
		return nil, fmt.Errorf("error fetching events for workload %s: %w", workloadName, err)
	}

	return el.Items, nil
}
