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

package jobframework

import (
	"context"
	"fmt"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
)

// workloadPriorityClassHandler enqueues the objects that name a newly created
// WorkloadPriorityClass, which would otherwise wait out the retry backoff.
type workloadPriorityClassHandler struct {
	client     client.Client
	gvk        schema.GroupVersionKind
	toRequests handler.MapFunc
}

var _ handler.EventHandler = (*workloadPriorityClassHandler)(nil)

// NewWorkloadPriorityClassHandler returns the handler for a controller of gvk
// objects. A nil toRequests enqueues each object under its own key; toRequests
// gets the cached object and must not modify it.
func NewWorkloadPriorityClassHandler(c client.Client, gvk schema.GroupVersionKind, toRequests handler.MapFunc) handler.EventHandler {
	if toRequests == nil {
		toRequests = ownKeyRequests
	}
	return &workloadPriorityClassHandler{client: c, gvk: gvk, toRequests: toRequests}
}

// WatchWorkloadPriorityClasses adds the WorkloadPriorityClass watch of a controller
// of gvk objects, unless the JobsWatchWorkloadPriorityClasses feature gate is disabled.
func WatchWorkloadPriorityClasses(b *builder.Builder, c client.Client, gvk schema.GroupVersionKind, toRequests handler.MapFunc) *builder.Builder {
	if !features.Enabled(features.JobsWatchWorkloadPriorityClasses) {
		return b
	}
	return b.Watches(&kueue.WorkloadPriorityClass{}, NewWorkloadPriorityClassHandler(c, gvk, toRequests))
}

func ownKeyRequests(_ context.Context, obj client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(obj)}}
}

func (h *workloadPriorityClassHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	// At startup, the controller enqueues every object from its own informer.
	if e.IsInInitialList {
		return
	}
	log := ctrl.LoggerFrom(ctx).WithValues("workloadPriorityClass", klog.KObj(e.Object), "gvk", h.gvk)
	count, err := h.enqueue(ctx, e.Object.GetName(), q)
	if err != nil {
		log.Error(err, "Failed to enqueue the objects that name a created WorkloadPriorityClass")
		return
	}
	log.V(4).Info("Enqueued the objects that name a created WorkloadPriorityClass", "requests", count)
}

func (h *workloadPriorityClassHandler) Update(context.Context, event.UpdateEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *workloadPriorityClassHandler) Delete(context.Context, event.DeleteEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *workloadPriorityClassHandler) Generic(context.Context, event.GenericEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *workloadPriorityClassHandler) enqueue(ctx context.Context, className string, q workqueue.TypedRateLimitingInterface[reconcile.Request]) (int, error) {
	obj, err := h.client.Scheme().New(h.gvk.GroupVersion().WithKind(h.gvk.Kind + "List"))
	if err != nil {
		return 0, err
	}
	list, ok := obj.(client.ObjectList)
	if !ok {
		return 0, fmt.Errorf("%T is not a list", obj)
	}
	if err := h.client.List(ctx, list, client.MatchingLabels{controllerconstants.WorkloadPriorityClassLabel: className}, client.UnsafeDisableDeepCopy); err != nil {
		return 0, err
	}
	items, err := apimeta.ExtractList(list)
	if err != nil {
		return 0, err
	}
	// The Pods of a group map to the same request.
	requests := sets.New[reconcile.Request]()
	for _, item := range items {
		o, ok := item.(client.Object)
		if !ok {
			return 0, fmt.Errorf("%T is not an object", item)
		}
		requests.Insert(h.toRequests(ctx, o)...)
	}
	for req := range requests {
		q.AddAfter(req, constants.UpdatesBatchPeriod)
	}
	return requests.Len(), nil
}
