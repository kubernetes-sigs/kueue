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
	"maps"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
)

// PreemptionConfigReconciler keeps the PreemptionConfigs in the scheduler
// cache and the queue manager, and retries the inadmissible Workloads of the
// ClusterQueues that reference a PreemptionConfig when that PreemptionConfig is
// created, deleted, or its rules or labels change.
type PreemptionConfigReconciler struct {
	client      client.Client
	qManager    *qcache.Manager
	cache       *schdcache.Cache
	roleTracker *roletracker.RoleTracker
}

var _ reconcile.Reconciler = (*PreemptionConfigReconciler)(nil)
var _ predicate.TypedPredicate[*kueuealpha.PreemptionConfig] = (*PreemptionConfigReconciler)(nil)

func NewPreemptionConfigReconciler(client client.Client, qManager *qcache.Manager, cache *schdcache.Cache, roleTracker *roletracker.RoleTracker) *PreemptionConfigReconciler {
	return &PreemptionConfigReconciler{
		client:      client,
		qManager:    qManager,
		cache:       cache,
		roleTracker: roleTracker,
	}
}

// Reconcile stores the PreemptionConfig in the scheduler cache and in the queue
// manager, which derives the scheduling hashes of the Workloads from it, or
// removes it when it no longer exists, and then retries the inadmissible
// Workloads of the ClusterQueues that reference it, so they are evaluated with
// the new rules.
// It runs on every replica: it only changes the in-memory state of the cache
// and the queues, which a follower keeps so it is ready when it takes the lease.
func (r *PreemptionConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile PreemptionConfig", "preemptionConfig", req.Name)
	var pc kueuealpha.PreemptionConfig
	if err := r.client.Get(ctx, req.NamespacedName, &pc); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		r.cache.DeletePreemptionConfig(req.Name)
		r.qManager.DeletePreemptionConfig(log, req.Name)
	} else {
		r.cache.AddOrUpdatePreemptionConfig(&pc)
		r.qManager.AddOrUpdatePreemptionConfig(log, &pc)
	}
	if cqNames := r.cache.ClusterQueuesUsingPreemptionConfig(req.Name); len(cqNames) > 0 {
		qcache.NotifyRetryInadmissible(r.qManager, sets.New(cqNames...))
	}
	return ctrl.Result{}, nil
}

func (r *PreemptionConfigReconciler) Create(event.TypedCreateEvent[*kueuealpha.PreemptionConfig]) bool {
	return true
}

// Update lets through spec changes and, with ConfigurablePreemptionLimits,
// label changes. PreemptionConfig has no status subresource, so the generation
// changes only when the rules change. Labels don't bump the generation, but
// PreemptionLimits select PreemptionConfigs by label, so a label change can
// stop or start a limit from applying to the PreemptionConfig.
func (r *PreemptionConfigReconciler) Update(e event.TypedUpdateEvent[*kueuealpha.PreemptionConfig]) bool {
	if e.ObjectOld.Generation != e.ObjectNew.Generation {
		return true
	}
	return features.Enabled(features.ConfigurablePreemptionLimits) &&
		!maps.Equal(e.ObjectOld.Labels, e.ObjectNew.Labels)
}

func (r *PreemptionConfigReconciler) Delete(event.TypedDeleteEvent[*kueuealpha.PreemptionConfig]) bool {
	return true
}

func (r *PreemptionConfigReconciler) Generic(event.TypedGenericEvent[*kueuealpha.PreemptionConfig]) bool {
	return false
}

// SetupWithManager does not make the scheduler wait for the initial
// PreemptionConfigs (TrackInitialSync): that would only cover the event
// handlers, while the cache is updated in Reconcile. Until Reconcile has stored
// a PreemptionConfig, the ClusterQueues that reference it skip configurable
// preemption, so the first scheduling cycles after a start may preempt later,
// but never with other rules. In exchange the scheduler starts without waiting,
// and can admit Workloads that fit in the free quota sooner.
func (r *PreemptionConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return builder.TypedControllerManagedBy[reconcile.Request](mgr).
		Named("preemptionconfig_controller").
		WatchesRawSource(source.TypedKind(
			mgr.GetCache(),
			&kueuealpha.PreemptionConfig{},
			&handler.TypedEnqueueRequestForObject[*kueuealpha.PreemptionConfig]{},
			r,
		)).
		WithOptions(controller.Options{
			NeedLeaderElection: new(false),
			LogConstructor:     roletracker.NewLogConstructor(r.roleTracker, "preemptionconfig-reconciler"),
		}).
		Complete(r)
}
