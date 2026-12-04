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

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/resourcegroups"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
)

type ResourceFlavorUpdateWatcher interface {
	NotifyResourceFlavorUpdate(oldRF, newRF *kueue.ResourceFlavor)
}

// ResourceFlavorReconciler reconciles a ResourceFlavor object
type ResourceFlavorReconciler struct {
	logName     string
	qManager    *qcache.Manager
	cache       *schdcache.Cache
	client      client.Client
	cqUpdateCh  chan event.GenericEvent
	watchers    []ResourceFlavorUpdateWatcher
	roleTracker *roletracker.RoleTracker
}

var _ reconcile.Reconciler = (*ResourceFlavorReconciler)(nil)
var _ predicate.TypedPredicate[*kueue.ResourceFlavor] = (*ResourceFlavorReconciler)(nil)

func NewResourceFlavorReconciler(
	client client.Client,
	qMgr *qcache.Manager,
	cache *schdcache.Cache,
	roleTracker *roletracker.RoleTracker,
) *ResourceFlavorReconciler {
	return &ResourceFlavorReconciler{
		logName:     "resourceflavor-reconciler",
		cache:       cache,
		client:      client,
		qManager:    qMgr,
		cqUpdateCh:  make(chan event.GenericEvent, updateChBuffer),
		roleTracker: roleTracker,
	}
}

func (r *ResourceFlavorReconciler) logger() logr.Logger {
	return roletracker.WithReplicaRole(ctrl.Log.WithName(r.logName), r.roleTracker)
}

// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors/finalizers,verbs=update

func (r *ResourceFlavorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var flavor kueue.ResourceFlavor
	if err := r.client.Get(ctx, req.NamespacedName, &flavor); err != nil {
		// we'll ignore not-found errors, since there is nothing to do.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile ResourceFlavor")

	if flavor.DeletionTimestamp.IsZero() {
		// Although we'll add the finalizer via webhook mutation now, this is still useful
		// as a fallback.
		if controllerutil.AddFinalizer(&flavor, kueue.ResourceInUseFinalizerName) {
			if err := r.client.Update(ctx, &flavor); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
			log.V(5).Info("Added finalizer")
		}
	} else {
		if controllerutil.ContainsFinalizer(&flavor, kueue.ResourceInUseFinalizerName) {
			if cqs := r.cache.ClusterQueuesUsingFlavor(kueue.ResourceFlavorReference(flavor.Name)); len(cqs) != 0 {
				log.V(3).Info("ResourceFlavor is still in use", "clusterQueues", cqs)
				// We avoid to return error here to prevent backoff requeue, which is passive and wasteful.
				// Instead, we drive the removal of finalizer by ClusterQueue Update/Delete events
				// when resourceFlavor is no longer in use.
				return ctrl.Result{}, nil
			}

			controllerutil.RemoveFinalizer(&flavor, kueue.ResourceInUseFinalizerName)
			if err := r.client.Update(ctx, &flavor); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
			log.V(5).Info("Removed finalizer")
		}
	}

	return ctrl.Result{}, nil
}

func (r *ResourceFlavorReconciler) AddUpdateWatcher(watchers ...ResourceFlavorUpdateWatcher) {
	r.watchers = append(r.watchers, watchers...)
}

func (r *ResourceFlavorReconciler) notifyWatchers(oldRF, newRF *kueue.ResourceFlavor) {
	for _, w := range r.watchers {
		w.NotifyResourceFlavorUpdate(oldRF, newRF)
	}
	if r.qManager != nil {
		r.qManager.NotifyResourceFlavorUpdateWatchers(oldRF, newRF)
	}
}

func (r *ResourceFlavorReconciler) Create(e event.TypedCreateEvent[*kueue.ResourceFlavor]) bool {
	defer r.notifyWatchers(nil, e.Object)

	log := r.logger().WithValues("resourceFlavor", klog.KObj(e.Object))
	log.V(3).Info("ResourceFlavor create event")

	// As long as one clusterQueue becomes active,
	// we should inform clusterQueue controller to broadcast the event.
	if cqNames := r.cache.AddOrUpdateResourceFlavor(log, e.Object.DeepCopy()); len(cqNames) > 0 {
		qcache.NotifyRetryInadmissible(r.qManager, cqNames)
		// If at least one CQ becomes active, then those CQs should now get evaluated by the scheduler;
		// note that the workloads in those CQs are not necessarily "inadmissible", and hence we trigger a
		// broadcast here in all cases.
		r.qManager.Broadcast()
	}
	return true
}

func (r *ResourceFlavorReconciler) Delete(e event.TypedDeleteEvent[*kueue.ResourceFlavor]) bool {
	defer r.notifyWatchers(e.Object, nil)

	log := r.logger().WithValues("resourceFlavor", klog.KObj(e.Object))
	log.V(3).Info("ResourceFlavor delete event")

	if cqNames := r.cache.DeleteResourceFlavor(log, e.Object); len(cqNames) > 0 {
		qcache.NotifyRetryInadmissible(r.qManager, cqNames)
	}
	return false
}

func (r *ResourceFlavorReconciler) Update(e event.TypedUpdateEvent[*kueue.ResourceFlavor]) bool {
	defer r.notifyWatchers(e.ObjectOld, e.ObjectNew)

	log := r.logger().WithValues("resourceFlavor", klog.KObj(e.ObjectNew))
	log.V(3).Info("ResourceFlavor update event")

	terminating := !e.ObjectNew.DeletionTimestamp.IsZero()
	schedulingFieldsChanged := flavorSchedulingFieldsChanged(e.ObjectOld, e.ObjectNew)
	if terminating && !schedulingFieldsChanged {
		return true
	}

	activeCQs := r.cache.AddOrUpdateResourceFlavor(log, e.ObjectNew.DeepCopy())
	cqNames := activeCQs.Clone()
	// AddOrUpdateResourceFlavor only reports ClusterQueues that transitioned
	// from pending to active. Editing the spec fields the flavor assigner
	// consults (nodeTaints, tolerations, nodeLabels, topologyName) can keep the
	// ClusterQueues active while changing which workloads the flavor can admit,
	// so workloads left inadmissible by the previous spec would otherwise never
	// be retried. Retry the inadmissible workloads in the ClusterQueues that use
	// this flavor.
	if schedulingFieldsChanged {
		log.V(4).Info("ResourceFlavor scheduling-relevant fields changed",
			"previousNodeTaints", e.ObjectOld.Spec.NodeTaints, "nodeTaints", e.ObjectNew.Spec.NodeTaints,
			"previousTolerations", e.ObjectOld.Spec.Tolerations, "tolerations", e.ObjectNew.Spec.Tolerations,
			"previousNodeLabels", e.ObjectOld.Spec.NodeLabels, "nodeLabels", e.ObjectNew.Spec.NodeLabels,
			"previousTopologyName", ptr.Deref(e.ObjectOld.Spec.TopologyName, ""), "topologyName", ptr.Deref(e.ObjectNew.Spec.TopologyName, ""))
		cqNames.Insert(r.cache.ClusterQueuesUsingFlavor(kueue.ResourceFlavorReference(e.ObjectNew.Name))...)
	}
	if len(cqNames) > 0 {
		qcache.NotifyRetryInadmissible(r.qManager, cqNames)
	}
	if len(activeCQs) > 0 {
		r.qManager.Broadcast()
	}
	return terminating
}

// flavorSchedulingFieldsChanged reports whether any of the ResourceFlavor spec
// fields the flavor assigner consults when matching workloads to the flavor
// (nodeTaints, tolerations, nodeLabels, topologyName) changed.
func flavorSchedulingFieldsChanged(oldRF, newRF *kueue.ResourceFlavor) bool {
	return !equality.Semantic.DeepEqual(oldRF.Spec.NodeTaints, newRF.Spec.NodeTaints) ||
		!equality.Semantic.DeepEqual(oldRF.Spec.Tolerations, newRF.Spec.Tolerations) ||
		!equality.Semantic.DeepEqual(oldRF.Spec.NodeLabels, newRF.Spec.NodeLabels) ||
		!ptr.Equal(oldRF.Spec.TopologyName, newRF.Spec.TopologyName)
}

func (r *ResourceFlavorReconciler) Generic(e event.TypedGenericEvent[*kueue.ResourceFlavor]) bool {
	r.logger().V(5).Info("Got ResourceFlavor generic event", "resourceFlavor", klog.KObj(e.Object))
	return true
}

// NotifyClusterQueueUpdate will listen for the update/delete events of clusterQueues to help
// verifying whether resourceFlavors are no longer in use by clusterQueues. There are mainly
// two reasons for this, 1) a clusterQueue is deleted 2) a clusterQueue is updated with
// the resourceFlavors in use.
func (r *ResourceFlavorReconciler) NotifyClusterQueueUpdate(oldCQ, newCQ *kueue.ClusterQueue) {
	// if oldCQ is nil, it's a create event.
	if oldCQ == nil {
		return
	}

	// if newCQ is nil, it's a delete event.
	if newCQ == nil {
		r.cqUpdateCh <- event.GenericEvent{Object: oldCQ}
		return
	}

	oldFlavors := utilqueue.AllFlavors(resourcegroups.EffectiveResourceGroups(oldCQ))
	newFlavors := utilqueue.AllFlavors(resourcegroups.EffectiveResourceGroups(newCQ))
	if !oldFlavors.Equal(newFlavors) {
		r.cqUpdateCh <- event.GenericEvent{Object: oldCQ}
	}
}

// cqHandler signals the controller to reconcile the resourceFlavor
// associated to the clusterQueue in the event.
// Since the events come from a channel Source, only the Generic handler will
// receive events.
type cqHandler struct {
	cache *schdcache.Cache
}

func (h *cqHandler) Create(context.Context, event.CreateEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *cqHandler) Update(context.Context, event.UpdateEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *cqHandler) Delete(context.Context, event.DeleteEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// Generic accepts update/delete events from clusterQueue via channel.
// For update events, we only check the old obj to see whether old resourceFlavors
// are still in use since new resourceFlavors are always in use.
// For delete events, we check the original obj since new obj is nil.
func (h *cqHandler) Generic(_ context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	cq := e.Object.(*kueue.ClusterQueue)
	if cq.Name == "" {
		return
	}

	for _, rg := range resourcegroups.EffectiveResourceGroups(cq) {
		for _, flavor := range rg.Flavors {
			if cqs := h.cache.ClusterQueuesUsingFlavor(flavor.Name); len(cqs) == 0 {
				req := reconcile.Request{
					Name: string(flavor.Name),
				}
				q.Add(req)
			}
		}
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ResourceFlavorReconciler) SetupWithManager(mgr ctrl.Manager, cfg *config.Configuration) error {
	h := cqHandler{
		cache: r.cache,
	}
	return builder.TypedControllerManagedBy[reconcile.Request](mgr).
		Named("resourceflavor_controller").
		WatchesRawSource(r.cache.TrackInitialSync(source.TypedKind(
			mgr.GetCache(),
			&kueue.ResourceFlavor{},
			&handler.TypedEnqueueRequestForObject[*kueue.ResourceFlavor]{},
			r,
		))).
		WithOptions(controller.Options{
			NeedLeaderElection:      new(false),
			MaxConcurrentReconciles: mgr.GetControllerOptions().GroupKindConcurrency[kueue.SchemeGroupVersion.WithKind("ResourceFlavor").GroupKind().String()],
			LogConstructor:          roletracker.NewLogConstructor(r.roleTracker, "resourceflavor-reconciler"),
		}).
		WatchesRawSource(source.Channel(r.cqUpdateCh, &h)).
		Complete(WithLeadingManager(mgr, r, &kueue.ResourceFlavor{}, cfg))
}
