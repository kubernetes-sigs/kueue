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
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	queueafs "sigs.k8s.io/kueue/pkg/cache/queue/afs"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	afs "sigs.k8s.io/kueue/pkg/util/admissionfairsharing"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
)

const (
	localQueueIsInactiveMsg   = "LocalQueue is stopped"
	clusterQueueIsInactiveMsg = "Can't submit new workloads to clusterQueue"
)

const (
	StoppedReason                = "Stopped"
	clusterQueueIsInactiveReason = "ClusterQueueIsInactive"
)

type LocalQueueReconcilerOptions struct {
	admissionFSConfig *config.AdmissionFairSharing
	clock             clock.Clock
	roleTracker       *roletracker.RoleTracker
	customLabels      *metrics.CustomLabels
	lqMetrics         *metrics.LocalQueueMetricsConfig
}

// LocalQueueReconcilerOption configures the reconciler.
type LocalQueueReconcilerOption func(*LocalQueueReconcilerOptions)

func WithAdmissionFairSharingConfig(cfg *config.AdmissionFairSharing) LocalQueueReconcilerOption {
	return func(o *LocalQueueReconcilerOptions) {
		o.admissionFSConfig = cfg
	}
}

func WithClock(c clock.Clock) LocalQueueReconcilerOption {
	return func(o *LocalQueueReconcilerOptions) {
		o.clock = c
	}
}

func WithRoleTracker(tracker *roletracker.RoleTracker) LocalQueueReconcilerOption {
	return func(o *LocalQueueReconcilerOptions) {
		o.roleTracker = tracker
	}
}

func WithCustomLabels(cl *metrics.CustomLabels) LocalQueueReconcilerOption {
	return func(o *LocalQueueReconcilerOptions) {
		o.customLabels = cl
	}
}

func WithLocalQueueMetrics(value *metrics.LocalQueueMetricsConfig) LocalQueueReconcilerOption {
	return func(o *LocalQueueReconcilerOptions) {
		o.lqMetrics = value
	}
}

var defaultLQOptions = LocalQueueReconcilerOptions{
	clock: realClock,
}

// LocalQueueReconciler reconciles a LocalQueue object
type LocalQueueReconciler struct {
	// registrationMu coordinates reconciliation registration with LocalQueue
	// create, update, and delete events. The manager lock alone cannot guard
	// an object snapshot read before an event removes its registration.
	registrationMu    sync.Mutex
	client            client.Client
	logName           string
	queues            *qcache.Manager
	cache             *schdcache.Cache
	wlUpdateCh        chan event.GenericEvent
	admissionFSConfig *config.AdmissionFairSharing
	clock             clock.Clock
	roleTracker       *roletracker.RoleTracker
	customLabels      *metrics.CustomLabels
	lqMetrics         *metrics.LocalQueueMetricsConfig
}

var _ reconcile.Reconciler = (*LocalQueueReconciler)(nil)
var _ predicate.TypedPredicate[*kueue.LocalQueue] = (*LocalQueueReconciler)(nil)

func NewLocalQueueReconciler(
	client client.Client,
	queues *qcache.Manager,
	cache *schdcache.Cache,
	opts ...LocalQueueReconcilerOption,
) *LocalQueueReconciler {
	options := defaultLQOptions
	for _, opt := range opts {
		opt(&options)
	}
	return &LocalQueueReconciler{
		logName:           "localqueue-reconciler",
		queues:            queues,
		cache:             cache,
		client:            client,
		wlUpdateCh:        make(chan event.GenericEvent, updateChBuffer),
		admissionFSConfig: options.admissionFSConfig,
		clock:             options.clock,
		roleTracker:       options.roleTracker,
		customLabels:      options.customLabels,
		lqMetrics:         options.lqMetrics,
	}
}

func (r *LocalQueueReconciler) logger() logr.Logger {
	return roletracker.WithReplicaRole(ctrl.Log.WithName(r.logName), r.roleTracker)
}

func (r *LocalQueueReconciler) NotifyWorkloadUpdate(oldWl, newWl *kueue.Workload) {
	if oldWl != nil {
		r.wlUpdateCh <- event.GenericEvent{Object: oldWl}
		if newWl != nil && oldWl.Spec.QueueName != newWl.Spec.QueueName {
			r.wlUpdateCh <- event.GenericEvent{Object: newWl}
		}
		return
	}
	if newWl != nil {
		r.wlUpdateCh <- event.GenericEvent{Object: newWl}
	}
}

// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=localqueues,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=localqueues/status,verbs=get;update;patch

func (r *LocalQueueReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var queueObj kueue.LocalQueue
	if err := r.client.Get(ctx, req.NamespacedName, &queueObj); err != nil {
		// we'll ignore not-found errors, since there is nothing to do.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile LocalQueue")

	if features.Enabled(features.CustomMetricLabels) {
		r.customLabels.LQStore(
			utilqueue.Key(&queueObj),
			queueObj.GetLabels(), queueObj.GetAnnotations(),
		)
	}

	if ptr.Deref(queueObj.Spec.StopPolicy, kueue.None) != kueue.None {
		err := r.UpdateStatusIfChanged(ctx, &queueObj, metav1.ConditionFalse, StoppedReason, localQueueIsInactiveMsg)
		if err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if afs.Enabled(r.admissionFSConfig) {
			// Admitted Workloads can keep running or finish while the queue is stopped.
			return r.reconcileAfsUsage(ctx, &queueObj)
		}
		return ctrl.Result{}, nil
	}

	// The initial read can become stale if a stop or delete event removes the
	// LocalQueue before registration. Coordinate with the event handlers and
	// re-read the latest object before recovering a missing registration.
	lqKey := utilqueue.Key(&queueObj)
	if !r.queues.LocalQueueExists(lqKey) {
		r.registrationMu.Lock()
		var current kueue.LocalQueue
		if err := r.client.Get(ctx, req.NamespacedName, &current); err != nil {
			r.registrationMu.Unlock()
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		queueObj = current
		if features.Enabled(features.CustomMetricLabels) {
			r.customLabels.LQStore(lqKey, queueObj.GetLabels(), queueObj.GetAnnotations())
		}
		if ptr.Deref(queueObj.Spec.StopPolicy, kueue.None) == kueue.None && !r.queues.LocalQueueExists(lqKey) {
			if err := r.queues.AddLocalQueue(ctx, &queueObj); err != nil && !r.queues.LocalQueueExists(lqKey) {
				r.registrationMu.Unlock()
				return ctrl.Result{}, fmt.Errorf("registering localQueue in queue manager: %w", err)
			}
		}
		r.registrationMu.Unlock()

		// The queue could have been stopped while the earlier snapshot was
		// being processed. Do not continue with its former active state.
		if ptr.Deref(queueObj.Spec.StopPolicy, kueue.None) != kueue.None {
			err := r.UpdateStatusIfChanged(ctx, &queueObj, metav1.ConditionFalse, StoppedReason, localQueueIsInactiveMsg)
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}

	var cq kueue.ClusterQueue
	if err := r.client.Get(ctx, client.ObjectKey{Name: string(queueObj.Spec.ClusterQueue)}, &cq); err != nil {
		if apierrors.IsNotFound(err) {
			err = r.updateStatusIfChanged(ctx, &queueObj, &schdcache.LocalQueueUsageStats{}, metav1.ConditionFalse, "ClusterQueueDoesNotExist", clusterQueueIsInactiveMsg)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if apimeta.IsStatusConditionTrue(cq.Status.Conditions, kueue.ClusterQueueActive) {
		if err := r.UpdateStatusIfChanged(ctx, &queueObj, metav1.ConditionTrue, "Ready", "Can submit new workloads to localQueue"); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	} else {
		if err := r.UpdateStatusIfChanged(ctx, &queueObj, metav1.ConditionFalse, clusterQueueIsInactiveReason, clusterQueueIsInactiveMsg); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		// Admitted Workloads of an inactive ClusterQueue, for example one on
		// Hold, keep running, so keep sampling their AFS usage below.
	}

	if afs.Enabled(r.admissionFSConfig) {
		return r.reconcileAfsUsage(ctx, &queueObj)
	}
	return ctrl.Result{}, nil
}

// reconcileAfsUsage samples AFS consumed usage and returns when to requeue.
func (r *LocalQueueReconciler) reconcileAfsUsage(ctx context.Context, lq *kueue.LocalQueue) (ctrl.Result, error) {
	hadCache, entry := r.initializeAfsIfNeeded(lq)
	sinceLastUpdate := r.clock.Now().Sub(entry.LastUpdate)
	// Enforce the sampling interval when the cache already existed
	// before this reconcile. Without this, self-triggered status
	// updates cause sub-millisecond reconciles where the decay math
	// truncates CPU consumed resources to zero.
	if interval := r.admissionFSConfig.UsageSamplingInterval.Duration; hadCache && sinceLastUpdate < interval {
		return ctrl.Result{RequeueAfter: interval - sinceLastUpdate}, nil
	}
	if err := r.reconcileConsumedUsage(ctx, lq); err != nil {
		if errors.Is(err, schdcache.ErrCqNotFound) {
			// The ClusterQueue isn't cached yet, for example when it is new
			// or right after a restart. Retry the sample later.
			ctrl.LoggerFrom(ctx).V(3).Info("Skipping the AFS usage sample of a LocalQueue whose ClusterQueue isn't cached")
			return ctrl.Result{RequeueAfter: r.admissionFSConfig.UsageSamplingInterval.Duration}, nil
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{RequeueAfter: r.admissionFSConfig.UsageSamplingInterval.Duration}, nil
}

func (r *LocalQueueReconciler) Create(e event.TypedCreateEvent[*kueue.LocalQueue]) bool {
	r.registrationMu.Lock()
	defer r.registrationMu.Unlock()

	log := r.logger().WithValues("localQueue", klog.KObj(e.Object))
	log.V(3).Info("LocalQueue create event")

	if features.Enabled(features.CustomMetricLabels) {
		r.customLabels.LQStore(utilqueue.Key(e.Object), e.Object.GetLabels(), e.Object.GetAnnotations())
	}

	if ptr.Deref(e.Object.Spec.StopPolicy, kueue.None) == kueue.None {
		ctx := logr.NewContext(context.Background(), log)
		if err := r.queues.AddLocalQueue(ctx, e.Object); err != nil {
			log.Error(err, "Failed to add localQueue to the queueing system")
		}
	}

	if err := r.cache.AddLocalQueue(e.Object); err != nil {
		log.Error(err, "Failed to add localQueue to the cache")
	}

	if r.lqMetrics.ShouldExposeLocalQueueMetrics(e.Object.GetLabels()) {
		r.cache.RecordLocalQueueResourceMetrics(log, e.Object.Spec.ClusterQueue, utilqueue.Key(e.Object))
	}

	return true
}

func (r *LocalQueueReconciler) Delete(e event.TypedDeleteEvent[*kueue.LocalQueue]) bool {
	r.registrationMu.Lock()
	defer r.registrationMu.Unlock()

	if features.Enabled(features.CustomMetricLabels) {
		r.customLabels.LQDelete(utilqueue.Key(e.Object))
	}

	log := r.logger().WithValues("localQueue", klog.KObj(e.Object))
	log.V(3).Info("LocalQueue delete event")
	r.queues.DeleteLocalQueue(log, e.Object)
	// The cache clears the LocalQueue metrics, so it goes after the queue manager,
	// which records the workload creation latency until it drops the LocalQueue.
	r.cache.DeleteLocalQueue(e.Object)
	if r.lqMetrics.IsEnabled() {
		metrics.ClearLocalQueueResourceMetrics(localQueueReferenceFromLocalQueue(e.Object))
	}
	if afs.Enabled(r.admissionFSConfig) {
		// Last, after the caches: a concurrent settlement that already passed
		// its cache lookup could otherwise recreate the entry we just deleted.
		r.queues.AfsUsageLedger.Delete(utilqueue.Key(e.Object))
	}
	return true
}

func (r *LocalQueueReconciler) Update(e event.TypedUpdateEvent[*kueue.LocalQueue]) bool {
	r.registrationMu.Lock()
	defer r.registrationMu.Unlock()

	log := r.logger().WithValues("localQueue", klog.KObj(e.ObjectNew))
	log.V(3).Info("LocalQueue update event")
	oldMetricsExposed := r.lqMetrics.ShouldExposeLocalQueueMetrics(e.ObjectOld.GetLabels())
	newMetricsExposed := r.lqMetrics.ShouldExposeLocalQueueMetrics(e.ObjectNew.GetLabels())

	var customLabelsChanged bool
	if features.Enabled(features.CustomMetricLabels) {
		storeUpdated := r.customLabels.LQStore(
			utilqueue.Key(e.ObjectNew),
			e.ObjectNew.GetLabels(), e.ObjectNew.GetAnnotations(),
		)
		customLabelsChanged = storeUpdated || r.customLabels.LQValuesChanged(
			e.ObjectOld.GetLabels(), e.ObjectOld.GetAnnotations(),
			e.ObjectNew.GetLabels(), e.ObjectNew.GetAnnotations(),
		)
	}

	oldStopPolicy := ptr.Deref(e.ObjectOld.Spec.StopPolicy, kueue.None)
	newStopPolicy := ptr.Deref(e.ObjectNew.Spec.StopPolicy, kueue.None)

	// The cache reads its own copy of the LocalQueue labels to decide whether
	// to report metrics, so it needs the new labels on every update.
	if err := r.cache.UpdateLocalQueue(e.ObjectOld, e.ObjectNew); err != nil {
		log.Error(err, "Failed to update localQueue in the cache")
	}
	switch {
	case oldStopPolicy == newStopPolicy:
		if newStopPolicy == kueue.None {
			if err := r.queues.UpdateLocalQueue(log, e.ObjectNew); err != nil {
				log.Error(err, "Failed to update queue in the queueing system")
			}
		}
	case newStopPolicy == kueue.None:
		ctx := logr.NewContext(context.Background(), log)
		if err := r.queues.AddLocalQueue(ctx, e.ObjectNew); err != nil {
			log.Error(err, "Failed to add localQueue to the queueing system")
		}
	default:
		r.queues.DeleteLocalQueue(log, e.ObjectOld)
	}

	// Clear after manager update to avoid race with concurrent metric reports.
	switch {
	case !newMetricsExposed:
		if oldMetricsExposed {
			clearAllLocalQueueMetrics(e.ObjectOld)
		}
	case customLabelsChanged:
		if r.customLabels.AllLabelsHaveTrackedValues(config.SourceKindLocalQueue) {
			clearLocalQueueGauges(e.ObjectOld)
		} else {
			clearAllLocalQueueMetrics(e.ObjectOld)
		}
	default:
		r.updateLocalQueueResourceMetrics(log, e.ObjectNew)
	}

	switch {
	case newMetricsExposed && (customLabelsChanged || !oldMetricsExposed):
		r.resyncLocalQueueGaugeMetrics(e.ObjectNew)
	case oldStopPolicy != kueue.None && newStopPolicy == kueue.None:
		// Stopping the LocalQueue cleared its AFS usage series, and the samples
		// taken while it was stopped don't report it. Report it from the ledger
		// now, so it isn't missing until the next sample.
		if entry, found := r.queues.AfsUsageLedger.Get(utilqueue.Key(e.ObjectNew)); found {
			r.reportAfsUsage(e.ObjectNew, entry.Usage, entry.PendingPenalty())
		}
	}

	return true
}

func (r *LocalQueueReconciler) initializeAfsIfNeeded(lq *kueue.LocalQueue) (hadCache bool, entry queueafs.UsageLedgerEntry) {
	if lq.Status.FairSharing == nil {
		lq.Status.FairSharing = &kueue.LocalQueueFairSharingStatus{}
	}

	lqKey := utilqueue.Key(lq)
	hasStatus := lq.Status.FairSharing.AdmissionFairSharingStatus != nil

	now := r.clock.Now()

	if !hasStatus {
		lq.Status.FairSharing.AdmissionFairSharingStatus = &kueue.LocalQueueAdmissionFairSharingStatus{
			LastUpdate: metav1.NewTime(now),
		}
	}

	// Seed from persisted history only. Live usage can overlap with pending entry
	// penalties during startup and double-count the same Workload (#12783).
	// Start the decay clock at now so the first sample does not fold live usage
	// into the seed.
	// If settlement created the entry first (post-restart admission), the persisted
	// history is merged into it exactly once per process, tracked by StatusAccounted.
	// The merge can slightly over-count: a second settlement before this reconcile
	// folds alpha(elapsed) of live usage, which after a restart overlaps the persisted
	// status; bounded by the short pre-reconcile window and decaying within a half-life.
	seeded := queueafs.Usage{}
	if hasStatus {
		seeded = queueafs.UsageFromResourceList(lq.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources)
	}
	entry = r.queues.AfsUsageLedger.Update(lqKey, func(old queueafs.UsageLedgerEntry, found bool) queueafs.UsageLedgerEntry {
		hadCache = found
		switch {
		case !found:
			return queueafs.UsageLedgerEntry{Usage: seeded, LastUpdate: now, StatusAccounted: true}
		case !old.StatusAccounted:
			old.Usage = old.Usage.Add(seeded)
			old.StatusAccounted = true
			return old
		default:
			return old
		}
	})

	return hadCache, entry
}

func (r *LocalQueueReconciler) reconcileConsumedUsage(ctx context.Context, lq *kueue.LocalQueue) error {
	log := ctrl.LoggerFrom(ctx)
	lqKey := utilqueue.Key(lq)
	halfLifeTime := r.admissionFSConfig.UsageHalfLifeTime.Seconds()
	now := r.clock.Now()

	if halfLifeTime == 0 {
		entry, _ := r.queues.AfsUsageLedger.Get(lqKey)
		if err := r.updateAdmissionFsStatus(ctx, lq, queueafs.Usage{}, entry.PendingPenalty(), now); err != nil {
			return fmt.Errorf("resetting LocalQueue status: %w", err)
		}
		if _, err := r.queues.UpdateLocalQueueAfsUsage(log, lqKey, func(old queueafs.UsageLedgerEntry, found bool) queueafs.UsageLedgerEntry {
			old.Usage = queueafs.Usage{}
			old.LastUpdate = now
			old.StatusAccounted = old.StatusAccounted || !found
			return old
		}); err != nil {
			return err
		}
		log.V(3).Info("Reset AFS consumed resources cache")
		return nil
	}

	entry, _ := r.queues.AfsUsageLedger.Get(lqKey)

	cacheLq, err := r.cache.GetCacheLocalQueue(lq.Spec.ClusterQueue, lqKey)
	if err != nil {
		return err
	}

	oldUsage := entry.Usage
	newUsage := afsAccountedUsage(r.cache, lq.Spec.ClusterQueue, cacheLq)
	// A concurrent settlement can stamp an entry's LastUpdate later than now.
	// A negative elapsed would drive the decay alpha outside [0, 1] and inflate
	// consumed usage, so every elapsed derived from a stored LastUpdate is
	// clamped to a non-negative value (here, the in-lock recompute below, and
	// updateAfsConsumedUsage). Those cache writes also keep the stored timestamp
	// monotonic so the next decay does not over-elapse; this pre-lock path
	// persists LastUpdate=now to the status, so it only needs the clamp.
	elapsed := max(0, now.Sub(entry.LastUpdate).Seconds())
	newConsumed := afs.CalculateDecayedConsumed(oldUsage, newUsage, elapsed, halfLifeTime)

	if err := r.updateAdmissionFsStatus(ctx, lq, newConsumed, entry.PendingPenalty(), now); err != nil {
		return fmt.Errorf("updating LocalQueue status: %w", err)
	}
	// Recompute inside the lock rather than storing newConsumed: a settlement can
	// land between the Get above and this write (the status update is an API call),
	// and its folded penalty must not be overwritten. The persisted status may lag
	// the stored value by one interval in that case; the next tick converges it.
	stored, err := r.queues.UpdateLocalQueueAfsUsage(log, lqKey, func(old queueafs.UsageLedgerEntry, found bool) queueafs.UsageLedgerEntry {
		if !found {
			return queueafs.UsageLedgerEntry{Usage: newConsumed, LastUpdate: now, StatusAccounted: true}
		}
		// Clamp elapsed and keep the stored timestamp monotonic; see the
		// canonical note above.
		elapsed := max(0, now.Sub(old.LastUpdate).Seconds())
		storedLastUpdate := now
		if old.LastUpdate.After(now) {
			storedLastUpdate = old.LastUpdate
		}
		old.Usage = afs.CalculateDecayedConsumed(old.Usage, newUsage, elapsed, halfLifeTime)
		old.LastUpdate = storedLastUpdate
		return old
	})
	if err != nil {
		return err
	}
	log.V(4).Info("Updated AFS consumed resources cache", "consumedResources", stored.Usage)
	return nil
}

// reportAfsUsage takes both halves from the caller's single ledger read so the
// reported pair is consistent.
func (r *LocalQueueReconciler) reportAfsUsage(lq *kueue.LocalQueue, consumedResources, penalty queueafs.Usage) {
	if !afs.Enabled(r.admissionFSConfig) {
		return
	}
	// Stopping a LocalQueue clears its gauges, and its usage is still sampled
	// while it is stopped, so don't recreate the series until it resumes.
	if ptr.Deref(lq.Spec.StopPolicy, kueue.None) != kueue.None {
		return
	}
	if !r.lqMetrics.ShouldExposeLocalQueueMetrics(lq.GetLabels()) {
		return
	}
	lqKey := utilqueue.Key(lq)
	metrics.ReportLocalQueueAdmissionFairSharingUsage(
		localQueueReferenceFromLocalQueue(lq),
		lq.Spec.ClusterQueue,
		afs.CalculateUsage(consumedResources, penalty, afs.LQWeightAsFloat64(lq), r.admissionFSConfig.ResourceWeights),
		r.customLabels.LQGet(lqKey),
		r.roleTracker,
	)
}

func (r *LocalQueueReconciler) updateAdmissionFsStatus(ctx context.Context, lq *kueue.LocalQueue, consumedResources, penalty queueafs.Usage, lastUpdate time.Time) error {
	lq.Status.FairSharing.AdmissionFairSharingStatus.ConsumedResources = consumedResources.AsResourceList()
	lq.Status.FairSharing.AdmissionFairSharingStatus.LastUpdate = metav1.NewTime(lastUpdate)
	if err := r.client.Status().Update(ctx, lq); err != nil {
		return err
	}
	r.reportAfsUsage(lq, consumedResources, penalty)
	return nil
}

func localQueueReferenceFromLocalQueue(lq *kueue.LocalQueue) metrics.LocalQueueReference {
	return metrics.LocalQueueReference{
		Name:      kueue.LocalQueueName(lq.Name),
		Namespace: lq.Namespace,
	}
}

func (r *LocalQueueReconciler) updateLocalQueueResourceMetrics(log logr.Logger, queue *kueue.LocalQueue) {
	lqRef := localQueueReferenceFromLocalQueue(queue)
	metrics.ClearLocalQueueResourceMetrics(lqRef)
	r.cache.RecordLocalQueueResourceMetrics(log, queue.Spec.ClusterQueue, utilqueue.Key(queue))
}

// clearAllLocalQueueMetrics removes every series keyed by the LocalQueue,
// including counters and histograms.
func clearAllLocalQueueMetrics(lq *kueue.LocalQueue) {
	lqRef := localQueueReferenceFromLocalQueue(lq)
	metrics.ClearLocalQueueMetrics(lqRef)
	metrics.ClearLocalQueueCacheMetrics(lqRef)
	metrics.ClearLocalQueueResourceMetrics(lqRef)
}

// clearLocalQueueGauges removes the LocalQueue gauges and keeps counters and
// histograms.
func clearLocalQueueGauges(lq *kueue.LocalQueue) {
	lqRef := localQueueReferenceFromLocalQueue(lq)
	metrics.ClearLocalQueueGaugeMetrics(lqRef)
	metrics.ClearLocalQueueCacheMetrics(lqRef)
	metrics.ClearLocalQueueResourceMetrics(lqRef)
}

// resyncLocalQueueGaugeMetrics re-records the LocalQueue gauges from the queue
// manager, the cache and lq.Status. Unlike resyncClusterQueueGaugeMetrics it
// does not clear stale series; Update does that.
func (r *LocalQueueReconciler) resyncLocalQueueGaugeMetrics(lq *kueue.LocalQueue) {
	lqKey := utilqueue.Key(lq)
	r.queues.ResyncLocalQueueGaugeMetrics(lqKey)
	r.cache.ResyncLocalQueueGaugeMetrics(lq.Spec.ClusterQueue, lqKey)

	if !r.lqMetrics.ShouldExposeLocalQueueMetrics(lq.GetLabels()) {
		return
	}
	if entry, found := r.queues.AfsUsageLedger.Get(lqKey); found {
		r.reportAfsUsage(lq, entry.Usage, entry.PendingPenalty())
	}
	condition := apimeta.FindStatusCondition(lq.Status.Conditions, kueue.LocalQueueActive)
	if condition == nil {
		return
	}
	metrics.ReportLocalQueueStatus(
		localQueueReferenceFromLocalQueue(lq),
		condition.Status,
		r.customLabels.LQGet(lqKey),
		r.roleTracker,
	)
}

func (r *LocalQueueReconciler) Generic(e event.TypedGenericEvent[*kueue.LocalQueue]) bool {
	r.logger().V(5).Info("LocalQueue generic event", "localQueue", klog.KObj(e.Object))
	return true
}

// qWorkloadHandler signals the controller to reconcile the Queue associated
// to the workload in the event.
// Since the events come from a channel Source, only the Generic handler will
// receive events.
type qWorkloadHandler struct{}

func (h *qWorkloadHandler) Create(context.Context, event.CreateEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *qWorkloadHandler) Update(context.Context, event.UpdateEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *qWorkloadHandler) Delete(context.Context, event.DeleteEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *qWorkloadHandler) Generic(_ context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	w := e.Object.(*kueue.Workload)
	if w.Name == "" {
		return
	}
	req := reconcile.Request{
		Name:      string(w.Spec.QueueName),
		Namespace: w.Namespace,
	}
	q.AddAfter(req, constants.UpdatesBatchPeriod)
}

// qCQHandler signals the controller to reconcile the Queue associated
// to the workload in the event.
type qCQHandler struct {
	reconciler *LocalQueueReconciler
}

func (h *qCQHandler) Create(ctx context.Context, e event.CreateEvent, wq workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	cq, ok := e.Object.(*kueue.ClusterQueue)
	if !ok {
		return
	}
	h.addLocalQueueToWorkQueue(ctx, cq, wq)
}

func (h *qCQHandler) Update(ctx context.Context, e event.UpdateEvent, wq workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	newCq, ok := e.ObjectNew.(*kueue.ClusterQueue)
	if !ok {
		return
	}
	oldCq, ok := e.ObjectOld.(*kueue.ClusterQueue)
	if !ok {
		return
	}
	// Iff .status.conditions of the clusterQueue is updated,
	// this handler sends all queues related to the clusterQueue to workqueue.
	if equality.Semantic.DeepEqual(oldCq.Status.Conditions, newCq.Status.Conditions) {
		return
	}
	h.addLocalQueueToWorkQueue(ctx, newCq, wq)
}

func (h *qCQHandler) Delete(ctx context.Context, e event.DeleteEvent, wq workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	cq, ok := e.Object.(*kueue.ClusterQueue)
	if !ok {
		return
	}
	h.addLocalQueueToWorkQueue(ctx, cq, wq)
}

func (h *qCQHandler) Generic(context.Context, event.GenericEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *qCQHandler) addLocalQueueToWorkQueue(ctx context.Context, cq *kueue.ClusterQueue, wq workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	var queues kueue.LocalQueueList
	err := h.reconciler.client.List(ctx, &queues, client.MatchingFields{indexer.QueueClusterQueueKey: cq.Name})
	if err != nil {
		h.reconciler.logger().Error(err, "Could not list queues that match the clusterQueue", "clusterQueue", klog.KObj(cq))
		return
	}
	for _, q := range queues.Items {
		wq.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&q)})
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *LocalQueueReconciler) SetupWithManager(mgr ctrl.Manager, cfg *config.Configuration) error {
	queueCQHandler := qCQHandler{
		reconciler: r,
	}
	return builder.TypedControllerManagedBy[reconcile.Request](mgr).
		Named("localqueue_controller").
		// The scheduler also waits for this source, so that pending workloads
		// of every LocalQueue are queued before the first cycle picks heads.
		WatchesRawSource(r.cache.TrackInitialSync(source.TypedKind(
			mgr.GetCache(),
			&kueue.LocalQueue{},
			&handler.TypedEnqueueRequestForObject[*kueue.LocalQueue]{},
			r,
		))).
		WithOptions(controller.Options{
			NeedLeaderElection:      new(false),
			MaxConcurrentReconciles: mgr.GetControllerOptions().GroupKindConcurrency[kueue.SchemeGroupVersion.WithKind("LocalQueue").GroupKind().String()],
			LogConstructor:          roletracker.NewLogConstructor(r.roleTracker, "localqueue-reconciler"),
		}).
		WatchesRawSource(source.Channel(r.wlUpdateCh, &qWorkloadHandler{})).
		Watches(&kueue.ClusterQueue{}, &queueCQHandler).
		Complete(WithLeadingManager(mgr, r, &kueue.LocalQueue{}, cfg))
}

func (r *LocalQueueReconciler) UpdateStatusIfChanged(
	ctx context.Context,
	queue *kueue.LocalQueue,
	conditionStatus metav1.ConditionStatus,
	reason, msg string,
) error {
	return r.updateStatusIfChanged(ctx, queue, nil, conditionStatus, reason, msg)
}

// updateStatusIfChanged recomputes the LocalQueue status from the queue manager and the given usage
// stats (or the cache when usage is nil), and writes it to the API server only when it differs from
// the current status.
func (r *LocalQueueReconciler) updateStatusIfChanged(
	ctx context.Context,
	queue *kueue.LocalQueue,
	usage *schdcache.LocalQueueUsageStats,
	conditionStatus metav1.ConditionStatus,
	reason, msg string,
) error {
	oldStatus := queue.Status.DeepCopy()
	var (
		pendingWls int32
		err        error
	)
	if ptr.Deref(queue.Spec.StopPolicy, kueue.None) == kueue.None {
		pendingWls, err = r.queues.PendingWorkloads(queue)
		if err != nil {
			return fmt.Errorf("getting pending workloads from queue manager: %w", err)
		}
	}
	stats := usage
	if stats == nil {
		stats, err = r.cache.LocalQueueUsage(queue)
		if err != nil {
			return fmt.Errorf("getting localQueue usage from cache: %w", err)
		}
	}
	queue.Status.PendingWorkloads = pendingWls
	queue.Status.ReservingWorkloads = int32(stats.ReservingWorkloads)
	queue.Status.AdmittedWorkloads = int32(stats.AdmittedWorkloads)
	queue.Status.FlavorsReservation = stats.ReservedResources
	queue.Status.FlavorsUsage = stats.AdmittedResources
	if len(conditionStatus) != 0 && len(reason) != 0 && len(msg) != 0 {
		apimeta.SetStatusCondition(&queue.Status.Conditions, metav1.Condition{
			Type:               kueue.LocalQueueActive,
			Status:             conditionStatus,
			Reason:             reason,
			Message:            msg,
			ObservedGeneration: queue.Generation,
		})
		if r.lqMetrics.ShouldExposeLocalQueueMetrics(queue.GetLabels()) {
			metrics.ReportLocalQueueStatus(metrics.LocalQueueReference{
				Name:      kueue.LocalQueueName(queue.Name),
				Namespace: queue.Namespace,
			}, conditionStatus, r.customLabels.LQGet(utilqueue.Key(queue)), r.roleTracker)
		}
	}
	if !equality.Semantic.DeepEqual(oldStatus, &queue.Status) {
		return r.client.Status().Update(ctx, queue)
	}
	return nil
}
