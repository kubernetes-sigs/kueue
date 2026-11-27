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

package tas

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

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
)

const (
	updateChBuffer = 10
)

type topologyReconciler struct {
	logName     string
	client      client.Client
	queues      *qcache.Manager
	cache       *schdcache.Cache
	rfUpdateCh  chan event.GenericEvent
	roleTracker *roletracker.RoleTracker
}

var _ reconcile.Reconciler = (*topologyReconciler)(nil)
var _ predicate.TypedPredicate[*kueue.Topology] = (*topologyReconciler)(nil)
var _ qcache.ResourceFlavorUpdateWatcher = (*topologyReconciler)(nil)

func newTopologyReconciler(c client.Client, queues *qcache.Manager, cache *schdcache.Cache, roleTracker *roletracker.RoleTracker) *topologyReconciler {
	return &topologyReconciler{
		logName:     "tas-topology-reconciler",
		client:      c,
		queues:      queues,
		cache:       cache,
		rfUpdateCh:  make(chan event.GenericEvent, updateChBuffer),
		roleTracker: roleTracker,
	}
}

func (r *topologyReconciler) logger() logr.Logger {
	return roletracker.WithReplicaRole(ctrl.Log.WithName(r.logName), r.roleTracker)
}

func (r *topologyReconciler) setupWithManager(mgr ctrl.Manager, cfg *configapi.Configuration) (string, error) {
	return TASTopologyController, builder.TypedControllerManagedBy[reconcile.Request](mgr).
		Named("tas_topology_controller").
		WatchesRawSource(r.cache.TrackInitialSync(source.TypedKind(
			mgr.GetCache(),
			&kueue.Topology{},
			&handler.TypedEnqueueRequestForObject[*kueue.Topology]{},
			r,
		))).
		WithOptions(controller.Options{
			NeedLeaderElection:      new(false),
			MaxConcurrentReconciles: mgr.GetControllerOptions().GroupKindConcurrency[kueue.SchemeGroupVersion.WithKind("Topology").GroupKind().String()],
		}).
		WithLogConstructor(roletracker.NewLogConstructor(r.roleTracker, "tas-topology-reconciler")).
		WatchesRawSource(source.Channel(r.rfUpdateCh, &resourceFlavorHandler{})).
		Complete(core.WithLeadingManager(mgr, r, &kueue.Topology{}, cfg))
}

// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=topologies,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=topologies/finalizers,verbs=update

func (r *topologyReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	topology := &kueue.Topology{}
	if err := r.client.Get(ctx, req.NamespacedName, topology); err != nil {
		// we'll ignore not-found errors, since there is nothing to do.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile Topology")

	if !topology.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(topology, kueue.ResourceInUseFinalizerName) {
			var flavors []kueue.ResourceFlavorReference
			for flName, flCache := range r.cache.CloneTASCache() {
				if flCache.Topology() == kueue.TopologyReference(topology.Name) {
					flavors = append(flavors, flName)
				}
			}
			if len(flavors) != 0 {
				log.V(3).Info("Topology is still in use", "resourceFlavors", flavors)
				return ctrl.Result{}, nil
			}
			controllerutil.RemoveFinalizer(topology, kueue.ResourceInUseFinalizerName)
			if err := r.client.Update(ctx, topology); err != nil {
				return ctrl.Result{}, err
			}
			log.V(5).Info("Removed finalizer")
		}
	} else if controllerutil.AddFinalizer(topology, kueue.ResourceInUseFinalizerName) {
		if err := r.client.Update(ctx, topology); err != nil {
			return ctrl.Result{}, err
		}
		log.V(5).Info("Added finalizer")
	}

	return reconcile.Result{}, nil
}

func (r *topologyReconciler) Generic(event.TypedGenericEvent[*kueue.Topology]) bool {
	return false
}

func (r *topologyReconciler) Create(e event.TypedCreateEvent[*kueue.Topology]) bool {
	log := r.logger().WithValues("topology", klog.KObj(e.Object))
	log.V(3).Info("Topology create event")

	defer r.queues.NotifyTopologyUpdateWatchers(nil, e.Object)
	r.cache.AddOrUpdateTopology(log, e.Object)
	return true
}

func (r *topologyReconciler) Update(e event.TypedUpdateEvent[*kueue.Topology]) bool {
	if equality.Semantic.DeepEqual(e.ObjectOld.Spec.Levels, e.ObjectNew.Spec.Levels) {
		return true
	}
	log := r.logger().WithValues("topology", klog.KObj(e.ObjectNew))
	log.V(4).Info("Topology levels updated",
		"previousLevels", e.ObjectOld.Spec.Levels, "levels", e.ObjectNew.Spec.Levels)

	cqNames := r.cache.AddOrUpdateTopology(log, e.ObjectNew)
	// AddOrUpdateTopology only reports ClusterQueues that transitioned from
	// pending to active. A levels change keeps the ClusterQueues active but
	// changes which workloads the topology can accommodate, so the workloads
	// left inadmissible under the previous levels would otherwise never be
	// retried. Retry the inadmissible workloads in the ClusterQueues that use
	// this topology.
	cqNames.Insert(r.cache.ClusterQueuesUsingTopology(kueue.TopologyReference(e.ObjectNew.Name))...)
	if len(cqNames) > 0 {
		qcache.NotifyRetryInadmissible(r.queues, cqNames)
	}
	return true
}

func (r *topologyReconciler) Delete(e event.TypedDeleteEvent[*kueue.Topology]) bool {
	log := r.logger().WithValues("topology", klog.KObj(e.Object))
	log.V(3).Info("Topology delete event")

	defer r.queues.NotifyTopologyUpdateWatchers(e.Object, nil)
	r.cache.DeleteTopology(log, kueue.TopologyReference(e.Object.Name))
	return true
}

// NotifyResourceFlavorUpdate notifies the topology controller after the core
// ResourceFlavor controller has updated the scheduler cache, so finalizer
// checks always observe the updated TAS cache.
func (r *topologyReconciler) NotifyResourceFlavorUpdate(oldRF, newRF *kueue.ResourceFlavor) {
	if oldRF == nil || oldRF.Spec.TopologyName == nil {
		return
	}
	if newRF != nil && ptr.Equal(oldRF.Spec.TopologyName, newRF.Spec.TopologyName) {
		return
	}
	r.rfUpdateCh <- event.GenericEvent{Object: oldRF}
}

var _ handler.EventHandler = (*resourceFlavorHandler)(nil)

type resourceFlavorHandler struct{}

func (h *resourceFlavorHandler) Generic(_ context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	resourceFlavor, isResourceFlavor := e.Object.(*kueue.ResourceFlavor)
	if !isResourceFlavor {
		return
	}
	enqueueTopologyForFlavor(q, resourceFlavor.Spec.TopologyName)
}

func (h *resourceFlavorHandler) Create(context.Context, event.CreateEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *resourceFlavorHandler) Update(context.Context, event.UpdateEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *resourceFlavorHandler) Delete(context.Context, event.DeleteEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func enqueueTopologyForFlavor(q workqueue.TypedRateLimitingInterface[reconcile.Request], topologyName *kueue.TopologyReference) {
	if topologyName == nil {
		return
	}
	q.AddAfter(reconcile.Request{
		Name: string(*topologyName),
	}, constants.UpdatesBatchPeriod)
}
