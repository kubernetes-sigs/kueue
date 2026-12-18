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
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"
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
		h.GenericWebSocketHandler(func(ctx context.Context) (any, error) {
			workloads, err := h.fetchWorkloads(ctx, namespace, identity)
			result := map[string]any{
				"workloads": workloads,
			}
			return result, err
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

func (h *Handlers) fetchWorkloads(ctx context.Context, namespace string, identity middleware.Identity) (any, error) {
	wl := &kueue.WorkloadList{}
	err := h.client.List(ctx, wl, ctrlclient.InNamespace(namespace))

	if err != nil {
		return nil, fmt.Errorf("error fetching workloads: %w", err)
	}

	return wl, nil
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

// EventInvolvedObjectUIDField indexes Events by the object they refer to.
const EventInvolvedObjectUIDField = "involvedObject.uid"

// IndexEventByInvolvedObjectUID returns the UID of the object referenced by the Event.
func IndexEventByInvolvedObjectUID(obj ctrlclient.Object) []string {
	return []string{string(obj.(*corev1.Event).InvolvedObject.UID)}
}

func (h *Handlers) WorkloadEventsWebSocketHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		namespace := c.Param("namespace")
		workloadName := c.Param("workload_name")
		identity, _ := middleware.IdentityFromContext(c)
		// A Workload can be recreated under the same name before its first Event arrives.
		gvks := h.gvksWithAuthorizedSecondaryWatches(c, identity, []schema.GroupVersionKind{EventsGVK()},
			secondaryWatch{gvk: WorkloadsGVK(), gvr: WorkloadsGVR()},
		)

		h.webSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchWorkloadEvents(ctx, namespace, workloadName)
		}, gvks, workloadEventTrigger(namespace, workloadName))(c)
	}
}

func workloadEventTrigger(namespace, name string) informerTrigger {
	target := cache.NewObjectName(namespace, name)
	var pending atomic.Bool
	return func(gvk schema.GroupVersionKind, oldObj, obj any, notify func()) {
		if gvk == WorkloadsGVK() {
			// An informer can report a delete and recreate as a single update.
			if oldObj != nil && oldObj.(*kueue.Workload).UID == obj.(*kueue.Workload).UID {
				return
			}
			if key, err := cache.DeletionHandlingObjectToName(obj); err != nil || key != target {
				return
			}
		} else if !eventMayReferToWorkload(obj, target) && (oldObj == nil || !eventMayReferToWorkload(oldObj, target)) {
			return
		}

		// Start the window at the first notification. Waiting for a quiet
		// period can leave the previous Workload's events visible indefinitely.
		if pending.CompareAndSwap(false, true) {
			time.AfterFunc(debounceDelay, func() {
				pending.Store(false)
				notify()
			})
		}
	}
}

// The UID is resolved when fetching the snapshot, since the Workload may
// have been recreated without the viewer having permission to watch it.
func eventMayReferToWorkload(obj any, target cache.ObjectName) bool {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	event, ok := obj.(*corev1.Event)
	if !ok {
		// A tombstone without an object cannot rule out a relevant deletion.
		return true
	}
	ref := event.InvolvedObject
	return event.Namespace == target.Namespace && (ref.Name == "" || ref.Name == target.Name) &&
		(ref.Kind == "" || ref.Kind == WorkloadsGVK().Kind)
}

func (h *Handlers) fetchWorkloadEvents(ctx context.Context, namespace, workloadName string) ([]corev1.Event, error) {
	wl := &kueue.Workload{}
	if err := h.client.Get(ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: workloadName}, wl); err != nil {
		if apierrors.IsNotFound(err) {
			return []corev1.Event{}, nil
		}
		return nil, fmt.Errorf("error fetching workload %s: %w", workloadName, err)
	}

	el := &corev1.EventList{}
	if err := h.client.List(ctx, el, ctrlclient.InNamespace(namespace), ctrlclient.MatchingFields{EventInvolvedObjectUIDField: string(wl.UID)}); err != nil {
		return nil, fmt.Errorf("error fetching events for workload %s: %w", workloadName, err)
	}
	return el.Items, nil
}
