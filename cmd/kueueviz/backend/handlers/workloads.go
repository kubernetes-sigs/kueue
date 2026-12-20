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
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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
		target := cache.NewObjectName(c.Param("namespace"), c.Param("workload_name"))
		identity, _ := middleware.IdentityFromContext(c)
		// A Workload can be recreated under the same name before its first Event arrives.
		gvks := h.gvksWithAuthorizedSecondaryWatches(c, identity, []schema.GroupVersionKind{EventsGVK()},
			secondaryWatch{gvk: WorkloadsGVK(), gvr: WorkloadsGVR(), key: target},
		)

		watchWorkload := slices.Contains(gvks, WorkloadsGVK())
		h.webSocketHandler(func(ctx context.Context) (any, error) {
			return h.fetchWorkloadEvents(ctx, target, watchWorkload)
		}, gvks, workloadEventFilter(target))(c)
	}
}

func workloadEventFilter(target cache.ObjectName) informerFilter {
	return func(gvk schema.GroupVersionKind, oldObj, obj any) bool {
		if gvk == EventsGVK() {
			return eventMayReferToWorkload(obj, target) || (oldObj != nil && eventMayReferToWorkload(oldObj, target))
		}
		// Only a change of identity can affect the Event lookup. An informer
		// can report a delete followed by a create as a single update.
		if oldObj != nil && oldObj.(*kueue.Workload).UID == obj.(*kueue.Workload).UID {
			return false
		}
		key, err := cache.DeletionHandlingObjectToName(obj)
		return err == nil && key == target
	}
}

// Match the reference by name here. A viewer without a Workload watch may
// first learn of a new UID from the replacement's first Event.
func eventMayReferToWorkload(obj any, target cache.ObjectName) bool {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		if tombstone.Obj == nil {
			// The Event key alone only tells us the namespace.
			key, err := cache.ParseObjectName(tombstone.Key)
			return err == nil && key.Namespace == target.Namespace
		}
		obj = tombstone.Obj
	}
	return eventMatchesWorkload(obj.(*corev1.Event), target)
}

func eventMatchesWorkload(event *corev1.Event, target cache.ObjectName) bool {
	ref := event.InvolvedObject
	return event.Namespace == target.Namespace && ref.Name == target.Name && ref.Kind == WorkloadsGVK().Kind
}

const workloadMetadataTimeout = 5 * time.Second

func (h *Handlers) workloadUID(ctx context.Context, key ctrlclient.ObjectKey, watchWorkload bool) (types.UID, error) {
	if watchWorkload {
		wl := &kueue.Workload{}
		err := h.client.Get(ctx, key, wl)
		return wl.UID, err
	}
	// The first Event may arrive before the Workload cache sees a new UID.
	// Without a Workload watch there is no second notification to correct it.
	meta := &metav1.PartialObjectMetadata{}
	meta.SetGroupVersionKind(WorkloadsGVK())
	// This request shares the socket loop with heartbeats and token revalidation.
	ctx, cancel := context.WithTimeout(ctx, workloadMetadataTimeout)
	defer cancel()
	err := h.client.GetAPIReader().Get(ctx, key, meta)
	return meta.UID, err
}

func (h *Handlers) fetchWorkloadEvents(ctx context.Context, target cache.ObjectName, watchWorkload bool) ([]corev1.Event, error) {
	uid, err := h.workloadUID(ctx, target.AsNamespacedName(), watchWorkload)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return []corev1.Event{}, nil
		}
		return nil, fmt.Errorf("error fetching workload %s: %w", target, err)
	}

	el := &corev1.EventList{}
	if err := h.client.List(ctx, el, ctrlclient.InNamespace(target.Namespace), ctrlclient.MatchingFields{EventInvolvedObjectUIDField: string(uid)}); err != nil {
		return nil, fmt.Errorf("error fetching events for workload %s: %w", target, err)
	}
	return slices.DeleteFunc(el.Items, func(event corev1.Event) bool {
		return !eventMatchesWorkload(&event, target)
	}), nil
}
