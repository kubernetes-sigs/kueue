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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	gocmp "github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/events"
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
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	queueafs "sigs.k8s.io/kueue/pkg/cache/queue/afs"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/dra"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	afs "sigs.k8s.io/kueue/pkg/util/admissionfairsharing"
	"sigs.k8s.io/kueue/pkg/util/api"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	"sigs.k8s.io/kueue/pkg/util/expectations"
	"sigs.k8s.io/kueue/pkg/util/priority"
	qutil "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	stringsutils "sigs.k8s.io/kueue/pkg/util/strings"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/util/waitforpodsready"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	draMetricRestoreWindow   = 2 * time.Minute
	draMetricRestoreInterval = 10 * time.Second
)

var (
	realClock = clock.RealClock{}

	// schedulerSetReasons contains the reasons for the QuotaReserved=False condition
	// that are set by the scheduler and must be preserved by the controller during
	// reconciliation until the next scheduler cycle.
	//
	// We explicitly DO NOT include:
	// - WorkloadQuotaReservedReasonSuspended
	// - WorkloadQuotaReservedReasonMisconfigured
	// Even though the scheduler can emit them, they represent active blockages (e.g.
	// inactive or missing queues) that the controller actively re-evaluates. If we
	// preserved them, the controller would not be able to transition the workload
	// back to PendingEvaluation once the blockages are resolved.
	schedulerSetReasons = sets.New(
		kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		kueue.WorkloadQuotaReservedReasonNoMatchingFlavor,
		kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
		kueue.WorkloadQuotaReservedReasonUnrecordableResourceUsage,
		kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
		kueue.WorkloadQuotaReservedReasonSimulationFailed,
		kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
		kueue.WorkloadQuotaReservedReasonWaitingForPodsReady,
		kueue.WorkloadQuotaReservedReasonPendingEvaluation,
		kueue.PreemptionGated,
	)
)

// handleDRAConsumableCapacity processes capacity-based resources for consumable
// capacity devices and merges them into draResources.
// On success it returns the updated map and done=false.
// On failure it marks the workload inadmissible and returns done=true: the
// caller must return (result, err) immediately. Internal (retryable) errors
// return a non-nil err so the reconciler retries with backoff; deterministic
// errors return nil err (no retry).
func (r *WorkloadReconciler) handleDRAConsumableCapacity(
	ctx context.Context,
	wl *kueue.Workload,
	sliceCache *dra.ResourceSliceCache,
	draResources map[kueue.PodSetReference]corev1.ResourceList,
) (updated map[kueue.PodSetReference]corev1.ResourceList, done bool, result ctrl.Result, err error) {
	capacityResources, ccFieldErrs := dra.DetermineCapacityResourcesForWorkload(ctx, r.client, sliceCache, r.draMapper, wl)
	if len(ccFieldErrs) > 0 {
		return nil, true, ctrl.Result{}, r.markDRAInadmissible(ctx, wl, ccFieldErrs, "Failed to process DRA capacity resources for workload")
	}

	return dra.MergeDRAResources(draResources, capacityResources), false, ctrl.Result{}, nil
}

func isDRAInadmissibleReason(reason string) bool {
	// Keep WorkloadInadmissible for backwards compatibility while
	// UnadmittedWorkloadsObservability is disabled.
	return reason == kueue.WorkloadInadmissible || reason == kueue.WorkloadDRAResourcesUnresolved
}

func draConditionReasonsWithLegacyFallback() (quotaReservedReason, requeuedReason string) {
	return workload.UnadmittedWorkloadReasonWithFallback(
			kueue.WorkloadQuotaReservedReasonDRAResourcesUnresolved,
			kueue.WorkloadInadmissible,
		),
		workload.UnadmittedWorkloadReasonWithFallback(
			kueue.WorkloadDRAResourcesUnresolved,
			kueue.WorkloadInadmissible,
		)
}

// handleDRA preprocesses DRA-backed resources for a pending workload. It does not
// queue the workload; Reconcile does that once with the returned queueOptions.
// Returns done=true when reconciliation should stop (error or terminal DRA outcome).
// When done=false, queueOptions holds the InfoOptions Reconcile must pass to
// AddOrUpdateWorkload.
func (r *WorkloadReconciler) handleDRA(ctx context.Context, wl *kueue.Workload) (done bool, result ctrl.Result, queueOptions []workload.InfoOption, err error) {
	log := ctrl.LoggerFrom(ctx)

	wi := workload.NewInfoFromClient(ctx, r.client, wl, workload.WithSkipSchedulingHash())
	if workload.HasResourceClaim(wl) {
		reason := workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonMisconfigured, kueue.WorkloadInadmissible)
		message := "KueueDRAIntegration feature does not support use of resource claims"
		var changed bool
		err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			updated := workload.UnsetQuotaReservationWithCondition(wl, reason, message, r.clock.Now())
			requeuedChanged := workload.SetRequeuedCondition(wl, kueue.WorkloadInadmissible, "DRA resource claims not supported", false)
			changed = updated || requeuedChanged
			return changed, nil
		})
		if err != nil {
			return true, ctrl.Result{}, nil, fmt.Errorf("failed to update workload status for DRA resource claims error: %w", err)
		}
		if changed {
			log.V(3).Info("Workload status updated", "reason", reason, "message", message)
		}
		return true, ctrl.Result{}, nil, nil
	}

	sliceCache := dra.NewResourceSliceCache(r.client)
	skipDeviceCheck := r.hasMultiKueueAdmissionCheck(wl)

	// Process ResourceClaimTemplates (existing DRA path)
	draResources, draRequests, fieldErrs := dra.GetResourceRequestsForResourceClaimTemplates(ctx, r.client, sliceCache, r.draMapper, wl, skipDeviceCheck)
	if len(fieldErrs) > 0 {
		return true, ctrl.Result{}, nil, r.markDRAInadmissible(ctx, wl, fieldErrs, "Failed to process DRA resources for workload")
	}

	// Process Extended Resources backed by DRA
	var replacedExtendedResources map[kueue.PodSetReference]sets.Set[corev1.ResourceName]
	if features.Enabled(features.KueueDRAIntegrationExtendedResource) {
		extendedResources, replaced, extFieldErrs := dra.ResolveExtendedResourceQuota(ctx, r.client, r.draMapper, wi)
		if len(extFieldErrs) > 0 {
			return true, ctrl.Result{}, nil, r.markDRAInadmissible(ctx, wl, extFieldErrs, "Failed to process DRA extended resources for workload")
		}
		// Merge extended resources into draResources. When a DeviceClass appears
		// in both paths, the extended resources path uses the deviceClassMappings
		// logical name as the quota key, unifying quota accounting.
		draResources = dra.MergeDRAResources(draResources, extendedResources)
		replacedExtendedResources = replaced
	}

	// Process counter-based resources for partitionable devices
	if features.Enabled(features.KueueDRAIntegrationPartitionableDevices) && r.resourceSliceAPIAvailable {
		counterResources, counterFieldErrs := dra.GetCounterResourcesForWorkload(ctx, r.client, sliceCache, r.draMapper, wl)
		if len(counterFieldErrs) > 0 {
			return true, ctrl.Result{}, nil, r.markDRAInadmissible(ctx, wl, counterFieldErrs, "Failed to process DRA counter resources for workload")
		}
		draResources = dra.MergeDRAResources(draResources, counterResources)
	}

	// Process capacity-based resources for consumable capacity devices
	if features.Enabled(features.KueueDRAIntegrationConsumableCapacity) && r.resourceSliceAPIAvailable {
		ccResources, ccDone, ccResult, ccErr := r.handleDRAConsumableCapacity(ctx, wl, sliceCache, draResources)
		if ccDone {
			return true, ccResult, nil, ccErr
		}
		draResources = ccResources
	}

	// If the workload was held back due to inadmissible DRA resources (Requeued=False/Inadmissible),
	// persist Requeued=True now that DRA processing succeeded so the scheduler can pick it up.
	// Non-DRA reasons (e.g. PodsReadyTimeout) are left untouched for the backoff path to handle.
	var conditionsChanged bool
	requeuedCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadRequeued)
	if requeuedCond != nil && requeuedCond.Status == metav1.ConditionFalse && isDRAInadmissibleReason(requeuedCond.Reason) {
		if err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			conditionsChanged = workload.SetRequeuedCondition(wl, kueue.WorkloadDRAResourcesResolved, "DRA resources were resolved after a previous inadmissible marking", true)
			return conditionsChanged, nil
		}); err != nil {
			return true, ctrl.Result{}, nil, fmt.Errorf("failed to persist DRA resources resolved condition: %w", err)
		}
	}

	if conditionsChanged {
		log.V(3).Info("Updated previous inadmissible conditions after successful DRA processing")
	}

	queueOptions = []workload.InfoOption{workload.WithEffectivePodSpecs(wi.EffectivePodSpecs)}
	if len(draResources) > 0 || len(replacedExtendedResources) > 0 {
		queueOptions = append(queueOptions, workload.WithPreprocessedDRAResources(draResources, replacedExtendedResources))
	}
	if len(draRequests) > 0 {
		queueOptions = append(queueOptions, workload.WithDRADeviceRequests(draRequests))
	}
	log.V(3).Info("Successfully pre-processed DRA workload")
	return false, ctrl.Result{}, queueOptions, nil
}

func (r *WorkloadReconciler) hasMultiKueueAdmissionCheck(wl *kueue.Workload) bool {
	if wl.Spec.QueueName == "" {
		return false
	}
	cqName, ok := r.queues.ClusterQueueFromLocalQueue(qutil.KeyFromWorkload(wl))
	if !ok {
		return false
	}
	for _, ac := range r.cache.AdmissionChecksForClusterQueue(cqName) {
		if ac.Controller == kueue.MultiKueueControllerName {
			return true
		}
	}
	return false
}

func (r *WorkloadReconciler) markDRAInadmissible(ctx context.Context, wl *kueue.Workload, fieldErrs field.ErrorList, logMsg string) error {
	processingErr := fieldErrs.ToAggregate()
	quotaReservedReason, requeuedReason := draConditionReasonsWithLegacyFallback()
	existingCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
	requeuedCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadRequeued)
	shouldEmitWarning := existingCond == nil ||
		existingCond.Status != metav1.ConditionFalse ||
		existingCond.Reason != quotaReservedReason ||
		existingCond.Message != api.TruncateConditionMessage(processingErr.Error()) ||
		(requeuedCond != nil && requeuedCond.Status == metav1.ConditionTrue)
	var changed bool
	updateErr := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
		updated := workload.UnsetQuotaReservationWithCondition(wl, quotaReservedReason, processingErr.Error(), r.clock.Now())
		requeuedChanged := workload.SetRequeuedCondition(wl, requeuedReason, processingErr.Error(), false)
		changed = updated || requeuedChanged
		return changed, nil
	})
	// handleUpdate does not update the queue for DRA workloads, so remove the entry
	// queued from an earlier successful DRA processing.
	r.queues.DeleteWorkload(ctrl.LoggerFrom(ctx), workload.Key(wl))
	if updateErr != nil {
		return errors.Join(
			fmt.Errorf("%s: %w", logMsg, processingErr),
			fmt.Errorf("failed to persist DRA inadmissibility: %w", updateErr),
		)
	}
	if shouldEmitWarning {
		r.recorder.Eventf(
			wl,
			nil,
			corev1.EventTypeWarning,
			requeuedReason,
			requeuedReason,
			"%s",
			api.TruncateEventMessage(processingErr.Error()),
		)
	}
	if workload.HasInternalError(fieldErrs) {
		return fmt.Errorf("%s: %w", logMsg, processingErr)
	}
	if changed {
		ctrl.LoggerFrom(ctx).V(3).Info("Workload status updated", "reason", quotaReservedReason, "message", processingErr.Error())
	}
	return nil
}

type waitForPodsReadyConfig struct {
	timeout                     time.Duration
	recoveryTimeout             *time.Duration
	unscheduledTimeout          *time.Duration
	requeuingBackoffLimitCount  *int32
	requeuingBackoffBaseSeconds int32
	requeuingBackoffMaxDuration time.Duration
	requeuingBackoffJitter      float64
}

type workloadRetentionConfig struct {
	afterFinished *time.Duration
}

// Option configures the reconciler.
type Option func(*WorkloadReconciler)

// WithWaitForPodsReady indicates the configuration for the WaitForPodsReady feature.
func WithWaitForPodsReady(value *waitForPodsReadyConfig) Option {
	return func(r *WorkloadReconciler) {
		r.waitForPodsReady = value
	}
}

func (r *WorkloadReconciler) podsScheduledTrackingEnabled() bool {
	return features.Enabled(features.WaitForPodsReadyUnscheduledTimeout) &&
		r.waitForPodsReady != nil && r.waitForPodsReady.unscheduledTimeout != nil && *r.waitForPodsReady.unscheduledTimeout > 0
}

// WithWorkloadUpdateWatchers allows to specify the workload update watchers
func WithWorkloadUpdateWatchers(value ...WorkloadUpdateWatcher) Option {
	return func(r *WorkloadReconciler) {
		r.watchers = value
	}
}

// WithWorkloadRetention allows to specify retention for workload resources
func WithWorkloadRetention(value *workloadRetentionConfig) Option {
	return func(r *WorkloadReconciler) {
		r.workloadRetention = value
	}
}

// WithWorkloadRoleTracker sets the role tracker for HA setups.
func WithWorkloadRoleTracker(value *roletracker.RoleTracker) Option {
	return func(r *WorkloadReconciler) {
		r.roleTracker = value
	}
}

// WithWorkloadCustomLabels sets the custom labels for workload metrics.
func WithWorkloadCustomLabels(value *metrics.CustomLabels) Option {
	return func(r *WorkloadReconciler) {
		r.customLabels = value
	}
}

// WithPreemptionExpectations sets the store used to track in-flight preemptions.
func WithPreemptionExpectations(value *expectations.Store) Option {
	return func(r *WorkloadReconciler) {
		r.preemptionExpectations = value
	}
}

// WithAdmissionFairSharing sets the admission fair sharing configuration.
func WithAdmissionFairSharing(value *config.AdmissionFairSharing) Option {
	return func(r *WorkloadReconciler) {
		r.admissionFSConfig = value
	}
}

func WithDRAMapper(value *dra.ResourceMapper) Option {
	return func(r *WorkloadReconciler) {
		r.draMapper = value
	}
}

func WithDRABackedResources(value *dra.ExtendedResourceCache) Option {
	return func(r *WorkloadReconciler) {
		r.draBackedResources = value
	}
}

// WithResourceSliceAPIAvailable indicates whether the ResourceSlice API
// (resource.k8s.io/v1) is available on the cluster. When false, the
// KueueDRAIntegrationPartitionableDevices and KueueDRAIntegrationConsumableCapacity
// code paths are skipped to avoid reconciliation errors on clusters without ResourceSlice API.
func WithResourceSliceAPIAvailable(value bool) Option {
	return func(r *WorkloadReconciler) {
		r.resourceSliceAPIAvailable = value
	}
}

// WithResourceFormatter sets the formatter used for resource quantities written by the controller.
func WithResourceFormatter(value *resources.ResourceFormatter) Option {
	return func(r *WorkloadReconciler) {
		r.resourceFormatter = value
	}
}

type WorkloadUpdateWatcher interface {
	NotifyWorkloadUpdate(oldWl, newWl *kueue.Workload)
}

// WorkloadReconciler reconciles a Workload object
type WorkloadReconciler struct {
	logName                   string
	queues                    *qcache.Manager
	cache                     *schdcache.Cache
	client                    client.Client
	watchers                  []WorkloadUpdateWatcher
	waitForPodsReady          *waitForPodsReadyConfig
	recorder                  events.EventRecorder
	clock                     clock.Clock
	workloadRetention         *workloadRetentionConfig
	draReconcileChannel       chan event.TypedGenericEvent[*kueue.Workload]
	draMapper                 *dra.ResourceMapper
	draMetricRestoreDeadline  func() time.Time
	draBackedResources        *dra.ExtendedResourceCache
	resourceSliceAPIAvailable bool
	admissionFSConfig         *config.AdmissionFairSharing
	roleTracker               *roletracker.RoleTracker
	preemptionExpectations    *expectations.Store
	customLabels              *metrics.CustomLabels
	resourceFormatter         *resources.ResourceFormatter
}

var _ reconcile.Reconciler = (*WorkloadReconciler)(nil)
var _ handler.TypedEventHandler[*kueue.Workload, reconcile.Request] = (*workloadEventHandler)(nil)

func NewWorkloadReconciler(client client.Client, queues *qcache.Manager, cache *schdcache.Cache, recorder events.EventRecorder, options ...Option) *WorkloadReconciler {
	r := &WorkloadReconciler{
		logName:             "workload-reconciler",
		client:              client,
		queues:              queues,
		cache:               cache,
		recorder:            recorder,
		clock:               realClock,
		draReconcileChannel: make(chan event.TypedGenericEvent[*kueue.Workload], updateChBuffer),
		resourceFormatter:   resources.NewResourceFormatter(),
	}
	for _, option := range options {
		option(r)
	}
	r.draMetricRestoreDeadline = sync.OnceValue(func() time.Time {
		return r.clock.Now().Add(draMetricRestoreWindow)
	})
	return r
}

func (r *WorkloadReconciler) logger() logr.Logger {
	return roletracker.WithReplicaRole(ctrl.Log.WithName(r.logName), r.roleTracker)
}

// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch
// +kubebuilder:rbac:groups="",resources=limitranges,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/finalizers,verbs=update
// +kubebuilder:rbac:groups=node.k8s.io,resources=runtimeclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceclaims,verbs=get;list;watch
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceclaimtemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=resource.k8s.io,resources=deviceclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=resource.k8s.io,resources=resourceslices,verbs=get;list;watch
// +kubebuilder:rbac:groups=resource.k8s.io,resources=devicetaintrules,verbs=get;list;watch

func (r *WorkloadReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	// WithLeadingManager only delegates after leader election. Start the bounded
	// metrics recovery window with the first real reconciliation, not while
	// a follower is warming its cache and requeuing Workload events.
	r.draMetricRestoreDeadline()
	var wl kueue.Workload
	var getErr error
	wlKey := workload.NewReference(req.Namespace, req.Name)
	defer func() {
		r.syncUnadmittedWorkloadObservability(ctx, &wl, wlKey, getErr, retErr)
	}()

	getErr = r.client.Get(ctx, req.NamespacedName, &wl)
	if getErr != nil {
		// we'll ignore not-found errors, since there is nothing to do.
		return ctrl.Result{}, client.IgnoreNotFound(getErr)
	}

	ctrl.LoggerFrom(ctx).V(3).Info("Reconcile Workload")

	if done, result, err := r.finalizeOrphanedWorkload(ctx, &wl); done {
		return result, err
	}

	if done, result, err := r.pruneOrphanedPreemptionGateStates(ctx, &wl); done {
		return result, err
	}

	if done, result, err := r.setConcurrentAdmissionParentLabel(ctx, &wl); done {
		return result, err
	}

	if done, result, err := r.reconcileFinished(ctx, &wl); done {
		return result, err
	}

	if done, result, err := r.reconcileRequeueAtUpdate(ctx, &wl); done {
		return result, err
	}

	draOut := r.reconcileDRA(ctx, &wl)
	if draOut.done {
		return draOut.result, draOut.err
	}

	if workload.IsActive(&wl) {
		if done, result, err := r.reconcileActive(ctx, &wl, draOut.preprocessed, draOut.queueOptions); done {
			return result, err
		}
	} else if done, result, err := r.reconcileInactive(ctx, &wl); done {
		return result, err
	}

	if done, err := r.reconcileEvictedWithoutOwner(ctx, &wl); done {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	lq, lqExists, err := r.getLocalQueue(ctx, &wl)
	if err != nil {
		return ctrl.Result{}, err
	}
	lqActive := ptr.Deref(lq.Spec.StopPolicy, kueue.None) == kueue.None
	if done, result, err := r.setRequeuedConditionForLocalQueue(ctx, &wl, lqExists, lqActive); done {
		return result, err
	}

	if done, result, err := r.mayUpdateConditionForAdmissionGatedBy(ctx, &wl); done {
		return result, err
	}

	cqName, cq, err := r.getClusterQueue(ctx, &wl)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if done, result, err := r.setRequeuedConditionForClusterQueue(ctx, &wl, cq); done {
		return result, err
	}
	if done, result, err := r.reconcileSyncAdmissionChecks(ctx, &wl, cq); done {
		return result, err
	}

	if done, result, err := r.syncAdmittedCondition(ctx, &wl, lqExists, lqActive, cqName, cq); done {
		return result, err
	}

	if done, result, err := r.queueDRAPreprocessedWorkload(ctx, &wl, draOut.preprocessed, draOut.queueOptions); done {
		return result, err
	}

	if workload.HasQuotaReservation(&wl) {
		return r.reconcileQuotaReserved(ctx, req, &wl, lqExists, &lq, cqName)
	}

	return ctrl.Result{}, nil
}

// syncUnadmittedWorkloadObservability updates the unadmitted Workload in the queue
// manager after a successful reconcile, or removes it when the Workload was not found.
// It is a no-op unless the UnadmittedWorkloadsObservability feature gate is enabled.
func (r *WorkloadReconciler) syncUnadmittedWorkloadObservability(
	ctx context.Context,
	wl *kueue.Workload,
	wlKey workload.Reference,
	getErr, retErr error,
) {
	if !features.Enabled(features.UnadmittedWorkloadsObservability) {
		return
	}

	log := ctrl.LoggerFrom(ctx)
	if getErr == nil && retErr == nil {
		r.queues.UpdateUnadmittedWorkload(log, wl)
	} else if apierrors.IsNotFound(getErr) {
		r.queues.RemoveUnadmittedWorkload(log, wlKey)
	}
}

// finalizeOrphanedWorkload finalizes a Workload without OwnerReferences that is
// pending finalization.
// Returns done=true when finalization fails, when the Workload is being deleted,
// or when the FinishOrphanedWorkloads feature gate is disabled. Otherwise,
// reconciliation continues, so the finished Workload logic still runs.
func (r *WorkloadReconciler) finalizeOrphanedWorkload(ctx context.Context, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if !workload.IsOrphanedPendingFinalization(wl) {
		return false, ctrl.Result{}, nil
	}

	err = workload.FinalizeOrphanedWorkload(ctx, r.client, r.clock, wl, true)
	if err != nil {
		return true, ctrl.Result{}, err
	}
	// If it was deleted, there is nothing to do.
	// Otherwise, we still need to handle finished workload logic.
	if !features.Enabled(features.FinishOrphanedWorkloads) || !wl.DeletionTimestamp.IsZero() {
		return true, ctrl.Result{}, nil
	}

	return false, ctrl.Result{}, nil
}

// pruneOrphanedPreemptionGateStates removes preemption gate states whose gates are
// no longer in the spec. It is a no-op unless the MultiKueueOrchestratedPreemption
// feature gate is enabled.
// Returns done=true only when patching fails; otherwise reconciliation continues.
func (r *WorkloadReconciler) pruneOrphanedPreemptionGateStates(ctx context.Context, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if !features.Enabled(features.MultiKueueOrchestratedPreemption) {
		return false, ctrl.Result{}, nil
	}

	updateErr := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
		updated := r.removeOrphanedPreemptionGateStates(wl)
		return updated, nil
	})
	if updateErr != nil {
		return true, ctrl.Result{}, fmt.Errorf("failed to remove orphaned preemption gate states: %w", updateErr)
	}

	return false, ctrl.Result{}, nil
}

// setConcurrentAdmissionParentLabel marks a Workload as a concurrent admission
// Parent when concurrent admission is enabled for it and it is neither a Parent
// nor a Variant yet. It is a no-op unless the ConcurrentAdmission feature gate
// is enabled.
// Returns done=true when it updated the Workload or the update failed; a
// successful update triggers a new reconcile.
func (r *WorkloadReconciler) setConcurrentAdmissionParentLabel(ctx context.Context, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if !features.Enabled(features.ConcurrentAdmission) {
		return false, ctrl.Result{}, nil
	}

	enabled := r.queues.ConcurrentAdmissionEnabledFor(wl)
	if enabled && !concurrentadmission.IsVariant(wl) && !concurrentadmission.IsParent(wl) {
		// Workload is a Parent without set Parent annotation yet
		concurrentadmission.SetParentVariantLabel(wl)
		err := r.client.Update(ctx, wl)
		return true, ctrl.Result{}, client.IgnoreNotFound(err)
	}

	return false, ctrl.Result{}, nil
}

// reconcileFinished deletes a finished workload once its retention period has
// elapsed, and requeues it until then.
// Returns done=true when the workload is finished and reconciliation should stop.
func (r *WorkloadReconciler) reconcileFinished(ctx context.Context, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	finishedCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadFinished)
	if finishedCond == nil || finishedCond.Status != metav1.ConditionTrue {
		return false, ctrl.Result{}, nil
	}

	if r.workloadRetention == nil || r.workloadRetention.afterFinished == nil {
		return true, ctrl.Result{}, nil
	}

	now := r.clock.Now()
	expirationTime := finishedCond.LastTransitionTime.Add(*r.workloadRetention.afterFinished)
	if now.Before(expirationTime) {
		remainingTime := expirationTime.Sub(now)
		ctrl.LoggerFrom(ctx).V(3).Info("Requeueing workload for deletion after retention period", "remainingTime", remainingTime)
		return true, ctrl.Result{RequeueAfter: remainingTime}, nil
	}

	// Finished Workloads should no longer need Kueue's resource-in-use finalizer.
	// However, WorkloadSlices and other paths can mark a Workload as Finished without
	// going through the job finalization path that normally removes it. Remove only
	// Kueue's finalizer before deleting; otherwise Kubernetes may only set
	// deletionTimestamp and the Workload can remain stuck until the finalizer is removed.
	deleteRequested, err := workload.Delete(ctx, r.client, wl)
	if err != nil {
		return true, ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if deleteRequested {
		r.recorder.Eventf(wl, nil, corev1.EventTypeNormal, "Deleted", "Deleted", "Deleted finished workload due to elapsed retention")
	}

	return true, ctrl.Result{}, nil
}

// reconcileRequeueAtUpdate persists the admission-check retry time returned by
// workload.NeedsRequeueAtUpdate.
// Returns done=true when a retry time was due and reconciliation should stop.
func (r *WorkloadReconciler) reconcileRequeueAtUpdate(ctx context.Context, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	requeueAt := workload.NeedsRequeueAtUpdate(wl, r.clock)
	if requeueAt == nil {
		return false, ctrl.Result{}, nil
	}

	var changed bool
	err = workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
		changed = workload.SetRequeueState(wl, *requeueAt, false)
		return changed, nil
	})
	if err != nil {
		return true, reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if changed {
		ctrl.LoggerFrom(ctx).V(3).Info("Updated admission-check retry time", "requeueAt", *requeueAt)
	}
	return true, reconcile.Result{}, nil
}

// reconcileDRAResult is the outcome of reconcileDRA. done, result and err
// tell Reconcile whether to stop and what to return. queueOptions and
// preprocessed carry the DRA preprocessing output to the later queueing steps.
type reconcileDRAResult struct {
	done         bool
	result       ctrl.Result
	err          error
	queueOptions []workload.InfoOption
	preprocessed bool
}

// reconcileDRA handles the DRA resources of a pending Workload. It rejects the
// Workload when it uses DRA while the KueueDRAIntegration feature gate is disabled
// and KueueDRARejectWorkloadsWhenDRADisabled is enabled. Otherwise, it preprocesses
// the DRA resources when needed and returns the queue options to use.
// Returns done=true when the Workload was rejected or handleDRA stopped
// reconciliation.
func (r *WorkloadReconciler) reconcileDRA(ctx context.Context, wl *kueue.Workload) reconcileDRAResult {
	if workload.Status(wl) != workload.StatusPending {
		return reconcileDRAResult{}
	}

	rejectWhenDisabled := !features.Enabled(features.KueueDRAIntegration) && features.Enabled(features.KueueDRARejectWorkloadsWhenDRADisabled)
	if rejectWhenDisabled && workload.HasDRA(wl) {
		rejectRes, rejectErr := r.rejectDRAWhenDisabled(ctx, wl)
		return reconcileDRAResult{done: true, result: rejectRes, err: rejectErr}
	}

	var queueOpts []workload.InfoOption
	var preprocessed bool
	if r.needsDRAReconcile(ctx, wl) {
		done, handleRes, opts, handleErr := r.handleDRA(ctx, wl)
		if done {
			return reconcileDRAResult{done: true, result: handleRes, err: handleErr}
		}
		queueOpts = opts
		preprocessed = true
	}

	return reconcileDRAResult{queueOptions: queueOpts, preprocessed: preprocessed}
}

// reconcileEvictedWithoutOwner releases the quota reservation of an evicted
// Workload that has no OwnerReferences and is not admitted.
//
// For owned Workloads, the job reconciler completes eviction after stopping the job.
//
// Returns done=true when the Workload status was updated (or patching failed)
// and reconciliation should stop.
func (r *WorkloadReconciler) reconcileEvictedWithoutOwner(ctx context.Context, wl *kueue.Workload) (done bool, err error) {
	if len(wl.OwnerReferences) > 0 || workload.IsAdmitted(wl) || !workload.HasQuotaReservation(wl) {
		return false, nil
	}
	evCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
	if evCond == nil || evCond.Status != metav1.ConditionTrue {
		return false, nil
	}
	ctrl.LoggerFrom(ctx).V(3).Info("Releasing quota reservation for evicted workload without owner")
	var updated bool
	err = workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
		updated = workload.ReleaseQuotaAfterEviction(wl, evCond, workload.IsRequeuedOnEviction(evCond.Reason), r.clock.Now())
		return updated, nil
	})
	if err != nil {
		return true, err
	}
	return updated, nil
}

// getLocalQueue returns the LocalQueue of the Workload and whether it exists.
// When the LocalQueue is not found, it returns the zero value and exists=false
// without an error; callers rely on the zero value having no StopPolicy.
func (r *WorkloadReconciler) getLocalQueue(ctx context.Context, wl *kueue.Workload) (kueue.LocalQueue, bool, error) {
	lq := kueue.LocalQueue{}
	err := r.client.Get(ctx, types.NamespacedName{Namespace: wl.Namespace, Name: string(wl.Spec.QueueName)}, &lq)
	if apierrors.IsNotFound(err) {
		return lq, false, nil
	}
	return lq, err == nil, err
}

// setRequeuedConditionForLocalQueue sets the Requeued condition to true for a
// Workload that was requeue-disabled by a stopped LocalQueue, once that LocalQueue
// exists and is active again.
// Returns done=true when the condition was set or patching failed.
func (r *WorkloadReconciler) setRequeuedConditionForLocalQueue(ctx context.Context, wl *kueue.Workload, lqExists, lqActive bool) (done bool, result ctrl.Result, err error) {
	if lqExists && lqActive && isDisabledRequeuedByLocalQueueStopped(wl) {
		return true, ctrl.Result{}, client.IgnoreNotFound(workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			return workload.SetRequeuedCondition(wl, kueue.WorkloadLocalQueueRestarted, "The LocalQueue was restarted after being stopped", true), nil
		}))
	}
	return false, ctrl.Result{}, nil
}

// getClusterQueue returns the name of the Workload's ClusterQueue and the
// ClusterQueue read from the API server. cq is nil when the queue manager knows
// no ClusterQueue for the Workload. A NotFound error is returned to the caller.
func (r *WorkloadReconciler) getClusterQueue(ctx context.Context, wl *kueue.Workload) (kueue.ClusterQueueReference, *kueue.ClusterQueue, error) {
	cqName, ok := r.queues.ClusterQueueForWorkload(wl)
	if !ok {
		return cqName, nil, nil
	}
	cq := &kueue.ClusterQueue{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: string(cqName)}, cq); err != nil {
		return cqName, nil, err
	}
	return cqName, cq, nil
}

// setRequeuedConditionForClusterQueue sets the Requeued condition to true for a
// Workload that was requeue-disabled by a stopped ClusterQueue, once that
// ClusterQueue is active again. It is a no-op when cq is nil.
// Returns done=true when the condition was set or patching failed.
func (r *WorkloadReconciler) setRequeuedConditionForClusterQueue(ctx context.Context, wl *kueue.Workload, cq *kueue.ClusterQueue) (done bool, result ctrl.Result, err error) {
	if cq == nil {
		return false, ctrl.Result{}, nil
	}
	if isDisabledRequeuedByClusterQueueStopped(wl) && ptr.Deref(cq.Spec.StopPolicy, kueue.None) == kueue.None {
		return true, ctrl.Result{}, client.IgnoreNotFound(workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			return workload.SetRequeuedCondition(wl, kueue.WorkloadClusterQueueRestarted, "The ClusterQueue was restarted after being stopped", true), nil
		}))
	}
	return false, ctrl.Result{}, nil
}

// syncAdmittedCondition updates the conditions of a Workload that is not admitted:
// it marks a Workload without quota reservation as unadmitted when its queues block it,
// and syncs the Admitted condition of a Workload with quota reservation that is not evicted.
// Returns done=true when patching fails and reconciliation should stop.
func (r *WorkloadReconciler) syncAdmittedCondition(
	ctx context.Context,
	wl *kueue.Workload,
	lqExists, lqActive bool,
	cqName kueue.ClusterQueueReference,
	cq *kueue.ClusterQueue,
) (done bool, result ctrl.Result, err error) {
	// If the workload is admitted, updating the status here would set the Admitted condition to
	// false before the workload's eviction.
	if workload.IsAdmitted(wl) {
		return false, ctrl.Result{}, nil
	}

	if !workload.HasQuotaReservation(wl) {
		reason, message, err := r.resolveUnadmittedQuotaReservedCondition(ctx, wl, lqExists, lqActive, cq)
		if err != nil {
			return true, ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if reason != "" {
			if err := r.markUnadmitted(ctx, wl, reason, message); err != nil {
				return true, ctrl.Result{}, client.IgnoreNotFound(err)
			}
		}
	} else if !workload.IsEvicted(wl) {
		if err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			return workload.SyncAdmittedCondition(wl, r.clock.Now()), nil
		}); err != nil {
			return true, ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if workload.IsAdmitted(wl) {
			log := ctrl.LoggerFrom(ctx)
			r.reportAdmittedWorkload(log, wl, cqName)
		}
	}

	return false, ctrl.Result{}, nil
}

// queueDRAPreprocessedWorkload queues a DRA-preprocessed Workload that is not admitted
// with the options from handleDRA, or adds it to the scheduler cache when it is not admissible.
// Workloads that entered reconcileBackoff have already been queued
// or returned early.
// Returns done=true when queueing fails and reconciliation should stop.
func (r *WorkloadReconciler) queueDRAPreprocessedWorkload(
	ctx context.Context,
	wl *kueue.Workload,
	draPreprocessed bool,
	draQueueOptions []workload.InfoOption,
) (done bool, result ctrl.Result, err error) {
	if !draPreprocessed || workload.IsAdmitted(wl) {
		return false, ctrl.Result{}, nil
	}

	log := ctrl.LoggerFrom(ctx)
	if workload.IsAdmissible(wl) {
		if err := r.queues.AddOrUpdateWorkload(ctx, log, wl.DeepCopy(), draQueueOptions...); err != nil {
			return true, ctrl.Result{}, fmt.Errorf("failed to add DRA-preprocessed workload to queue: %w", err)
		}
	} else if !r.cache.AddOrUpdateWorkload(ctx, log, wl.DeepCopy(), draQueueOptions...) {
		log.V(3).Info("Workload was not added to the scheduler cache")
	}

	return false, ctrl.Result{}, nil
}

// rejectDRAWhenDisabled marks a pending workload that uses DRA resources as
// inadmissible because the KueueDRAIntegration feature gate is not enabled.
func (r *WorkloadReconciler) rejectDRAWhenDisabled(ctx context.Context, wl *kueue.Workload) (ctrl.Result, error) {
	quotaReservedReason := workload.UnadmittedWorkloadReasonWithFallback(
		kueue.WorkloadQuotaReservedReasonMisconfigured,
		kueue.WorkloadInadmissible,
	)
	message := "Workload uses DRA resources but the KueueDRAIntegration feature gate is not enabled"
	var changed bool
	err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
		updated := workload.UnsetQuotaReservationWithCondition(wl, quotaReservedReason, message, r.clock.Now())
		requeuedChanged := workload.SetRequeuedCondition(wl, kueue.WorkloadInadmissible, message, false)
		changed = updated || requeuedChanged
		return changed, nil
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update workload status for DRA rejection: %w", err)
	}
	if changed {
		ctrl.LoggerFrom(ctx).V(3).Info("Workload status updated", "reason", quotaReservedReason, "message", message)
	}
	return ctrl.Result{}, nil
}

// reconcileActive handles an active workload: it applies a pending deactivation,
// requeues the workload once its backoff has elapsed, and sets Requeued=True after
// a reactivation or a finished backoff.
// Returns done=true when reconciliation should stop.
func (r *WorkloadReconciler) reconcileActive(ctx context.Context, wl *kueue.Workload, draPreprocessed bool, draQueueOptions []workload.InfoOption) (done bool, result ctrl.Result, err error) {
	if apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadDeactivationTarget) {
		// Patch only the field this branch owns to preserve the user's spec.
		err := clientutil.Patch(ctx, r.client, wl, func() (bool, error) {
			wl.Spec.Active = new(false)
			return true, nil
		})
		return true, ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if done, result, err := r.reconcileBackoff(ctx, wl, draPreprocessed, draQueueOptions); done {
		return true, result, err
	}

	if done, err := r.reconcileScaleDown(ctx, wl); done {
		return true, ctrl.Result{}, client.IgnoreNotFound(err)
	}

	var updated bool
	var requeueAfter time.Duration
	err = workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
		if cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadRequeued); cond != nil && cond.Status == metav1.ConditionFalse {
			switch {
			// Matches both the base "Deactivated" reason and derived "DeactivatedDueTo<Cause>" reasons.
			case strings.HasPrefix(cond.Reason, kueue.WorkloadDeactivated):
				workload.SetRequeuedCondition(wl, kueue.WorkloadReactivated, "The workload was reactivated", true)
				updated = true
			case cond.Reason == kueue.WorkloadEvictedByPodsReadyTimeout || cond.Reason == kueue.WorkloadEvictedByAdmissionCheck:

				if wl.Status.RequeueState != nil && wl.Status.RequeueState.RequeueAt != nil {
					requeueAfter = wl.Status.RequeueState.RequeueAt.Sub(r.clock.Now())
				}
				if requeueAfter > 0 {
					return updated, nil
				}
				if wl.Status.RequeueState != nil {
					wl.Status.RequeueState.RequeueAt = nil
				}
				workload.SetRequeuedCondition(wl, kueue.WorkloadBackoffFinished, "The workload backoff was finished", true)
				updated = true
			}
		}
		return updated, nil
	})

	if requeueAfter > 0 {
		return true, reconcile.Result{RequeueAfter: requeueAfter}, nil
	}
	if updated {
		return true, ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return false, ctrl.Result{}, nil
}

// reconcileScaleDown completes a partial-preemption request once the PodSet's effective count -
// the smaller of its spec-derived count and its admitted count psa.Count - has fallen to the target,
// and flips the PartiallyPreempted condition to False with reason QuotaReleased.
func (r *WorkloadReconciler) reconcileScaleDown(ctx context.Context, wl *kueue.Workload) (done bool, err error) {
	if !workload.IsPartialPreemptionJob(wl) || wl.Status.Admission == nil || !apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadPartiallyPreempted) {
		return false, nil
	}
	updated := false
	err = workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
		updated = workload.MarkPartialPreemptionSatisfied(wl, r.clock.Now())
		return updated, nil
	}, workloadpatching.WithLooseOnApply())
	if err != nil {
		return true, err
	}
	return updated, nil
}

// reconcileBackoff handles a workload whose requeue backoff was set. It waits for
// the backoff to elapse and then, for a pending workload, clears RequeueAt and
// requeues it with the DRA queue options from handleDRA.
// Returns done=true when reconciliation should stop.
func (r *WorkloadReconciler) reconcileBackoff(ctx context.Context, wl *kueue.Workload, draPreprocessed bool, draQueueOptions []workload.InfoOption) (done bool, result ctrl.Result, err error) {
	if workload.HasQuotaReservation(wl) {
		return false, ctrl.Result{}, nil
	}

	log := ctrl.LoggerFrom(ctx)

	if workload.IsEvicted(wl) && workload.HasRejectedChecks(wl) {
		// Quota release clears the selected flavors. Only discard checks removed
		// from the ClusterQueue before handling rejection.
		if cqName, cqOk := r.queues.ClusterQueueForWorkload(wl); cqOk {
			cq := &kueue.ClusterQueue{}
			if err := r.client.Get(ctx, types.NamespacedName{Name: string(cqName)}, cq); err != nil {
				return true, ctrl.Result{}, client.IgnoreNotFound(err)
			}
			configuredChecks := admissioncheck.NewAdmissionChecks(cq)
			oldCheckCount := len(wl.Status.AdmissionChecks)
			wl.Status.AdmissionChecks = slices.DeleteFunc(wl.Status.AdmissionChecks, func(check kueue.AdmissionCheckState) bool {
				_, configured := configuredChecks[check.Name]
				return !configured
			})
			if len(wl.Status.AdmissionChecks) != oldCheckCount {
				return true, ctrl.Result{}, client.IgnoreNotFound(r.client.Status().Update(ctx, wl))
			}
			_, err := r.reconcileCheckBasedEviction(ctx, wl)
			return true, ctrl.Result{}, client.IgnoreNotFound(err)
		}
		return true, ctrl.Result{}, nil
	}
	if wl.Status.RequeueState != nil && wl.Status.RequeueState.RequeueAt != nil {
		if requeueAfter := wl.Status.RequeueState.RequeueAt.Sub(r.clock.Now()); requeueAfter > 0 {
			log.V(3).Info("Waiting for backoff to finish", "backoff", requeueAfter)
			return true, reconcile.Result{RequeueAfter: requeueAfter}, nil
		}
	}
	if workload.IsEvicted(wl) && workload.HasRetryChecks(wl) {
		// A check can request Retry after eviction has already reset the checks.
		if err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			workload.ResetChecksOnEviction(wl, r.clock.Now())
			return true, nil
		}); err != nil {
			return true, ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}

	if wl.Status.RequeueState != nil && wl.Status.RequeueState.RequeueAt != nil && workload.Status(wl) == workload.StatusPending {
		// Clear RequeueAt since backoff has elapsed
		err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			if wl.Status.RequeueState != nil {
				wl.Status.RequeueState.RequeueAt = nil
			}
			return true, nil
		})
		if err != nil {
			return true, ctrl.Result{}, client.IgnoreNotFound(err)
		}

		if !workload.IsAdmissible(wl) {
			log.V(3).Info("Workload is inadmissible after backoff, waiting for condition change")
			return true, ctrl.Result{}, nil
		}

		if draPreprocessed && apimeta.IsStatusConditionFalse(wl.Status.Conditions, kueue.WorkloadRequeued) {
			// DRA queue options would be lost on a second reconcile,
			// so persist Requeued=True now instead of relying on the
			// two-cycle path that non-DRA workloads use.
			if err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
				return workload.SetRequeuedCondition(wl, kueue.WorkloadBackoffFinished, "The workload backoff was finished", true), nil
			}); err != nil {
				return true, ctrl.Result{}, client.IgnoreNotFound(err)
			}
		}
		if err := r.queues.AddOrUpdateWorkload(ctx, log, wl.DeepCopy(), draQueueOptions...); err != nil {
			return true, ctrl.Result{}, fmt.Errorf("failed to requeue workload after backoff: %w", err)
		}

		log.V(3).Info("Workload requeued after backoff")
		return true, ctrl.Result{}, nil
	}
	return false, ctrl.Result{}, nil
}

// reconcileInactive evicts a deactivated workload, or, when it is already
// evicted, consumes its DeactivationTarget condition and clears its RequeueState.
// Returns done=true when the workload status was updated and reconciliation should stop.
func (r *WorkloadReconciler) reconcileInactive(ctx context.Context, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	var updated, evicted bool
	var underlyingCause kueue.EvictionUnderlyingCause
	reason := kueue.WorkloadDeactivated
	message := "The workload is deactivated"
	dtCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadDeactivationTarget)
	if dtCond != nil {
		underlyingCause = kueue.EvictionUnderlyingCause(dtCond.Reason)
		message = fmt.Sprintf("%s due to %s", message, dtCond.Message)
	}
	if !workload.IsEvicted(wl) {
		updated = true
		evicted = true
	}
	// If the Workload is already evicted, the branch below calls `clientutil.PatchStatus`
	// instead of Evict(), which is the only place that clears DeactivationTarget.
	// Left in place, that condition would still be true the next time this Workload is
	// activated, causing it to be deactivated again immediately.
	if dtCond != nil || wl.Status.RequeueState != nil {
		updated = true
	}
	prepare := func(wl *kueue.Workload) {
		if dtCond != nil {
			apimeta.RemoveStatusCondition(&wl.Status.Conditions, kueue.WorkloadDeactivationTarget)
			// Consuming a DeactivationTarget on an already-evicted Workload (evicted is
			// false) skips Evict(), so record the deactivation reason and reset the checks
			// here. Otherwise the Evicted condition keeps the reason of the earlier
			// eviction, and a Rejected check would re-deactivate the Workload as soon as it
			// is reactivated.
			if !evicted {
				workload.SetEvictedCondition(wl, r.clock.Now(),
					workloadpatching.ReasonWithCause(reason, string(underlyingCause)), message)
				workload.ResetChecksOnEviction(wl, r.clock.Now())
			}
		}
		if wl.Status.RequeueState != nil {
			// Clear RequeueState using Merge Patch instead of SSA.
			// SSA cannot delete a pointer field with json:",omitempty" when it's owned
			// by a different field manager. Merge Patch handles this correctly.
			wl.Status.RequeueState = nil
		}
	}
	if updated {
		if evicted {
			if err := workload.Evict(
				ctx,
				r.client,
				r.recorder,
				wl,
				reason,
				message,
				underlyingCause,
				r.clock,
				r.cache.RecordLocalQueueMetricsForWorkload,
				r.roleTracker,
				r.customLabels,
				workload.WithEvictCustomPrepare(prepare),
			); err != nil {
				if !apierrors.IsNotFound(err) {
					return true, ctrl.Result{}, fmt.Errorf("setting eviction: %w", err)
				}
			}
		} else {
			if err := clientutil.PatchStatus(ctx, r.client, wl, func() (bool, error) {
				prepare(wl)
				return true, nil
			}); err != nil {
				if !apierrors.IsNotFound(err) {
					return true, ctrl.Result{}, fmt.Errorf("updating workload: %w", err)
				}
			}
		}
		return true, ctrl.Result{}, nil
	}
	return false, ctrl.Result{}, nil
}

// reconcileQuotaReserved runs the checks for a workload that holds a quota
// reservation: admission-check based eviction, stopped LocalQueue and ClusterQueue,
// the PodsReady timeout and the maximum execution time. It returns when to
// recheck the workload.
func (r *WorkloadReconciler) reconcileQuotaReserved(
	ctx context.Context,
	req ctrl.Request,
	wl *kueue.Workload,
	lqExists bool,
	lq *kueue.LocalQueue,
	cqName kueue.ClusterQueueReference,
) (ctrl.Result, error) {
	if evictionTriggered, err := r.reconcileCheckBasedEviction(ctx, wl); evictionTriggered || err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if updated, err := r.reconcileOnLocalQueueActiveState(ctx, wl, lqExists, lq); updated || err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if updated, err := r.reconcileOnClusterQueueActiveState(ctx, wl, cqName); updated || err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	podsReadyRecheckAfter, err := r.reconcileNotReadyTimeout(ctx, req, wl)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	maxExecRecheckAfter, err := r.reconcileMaxExecutionTime(ctx, wl)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Retry missing metrics without changing quota or delaying normal timeout checks.
	metricsRetry := r.retryDRADeviceRequests(ctx, wl)
	return ctrl.Result{RequeueAfter: earliestWorkloadRecheck(podsReadyRecheckAfter, maxExecRecheckAfter, metricsRetry)}, nil
}

func (r *WorkloadReconciler) tryRestoreDRADeviceRequests(ctx context.Context, wl *kueue.Workload, retryNotFound bool) bool {
	reqs, err := r.getDRADeviceRequestsWithRetryPolicy(ctx, wl, retryNotFound)
	if err != nil {
		ctrl.LoggerFrom(ctx).V(3).Info("Could not restore DRA reservation metrics for workload", "error", err)
		return false
	}
	return r.cache.RestoreDRADeviceRequests(ctrl.LoggerFrom(ctx), wl, reqs)
}

func (r *WorkloadReconciler) retryDRADeviceRequests(ctx context.Context, wl *kueue.Workload) time.Duration {
	if !r.cache.ResourceMetricsEnabled() || !features.Enabled(features.KueueDRAIntegration) || !workload.HasResourceClaimTemplates(wl) {
		return 0
	}
	missing, pending := r.cache.DRADeviceRequestsRestoreState(wl)
	deadline := r.draMetricRestoreDeadline()
	if pending.After(deadline) {
		deadline = pending
	}
	if !deadline.After(r.clock.Now()) {
		return 0
	}
	if missing {
		if r.tryRestoreDRADeviceRequests(ctx, wl, pending.After(r.clock.Now())) {
			return 0
		}
	} else if pending.IsZero() {
		return 0
	}

	// A successful fresh write, quota release, or changed reference set can end
	// this recovery while the lookup is in flight. Stale version rejection alone
	// leaves the deadline in the cache for the next reconciliation.
	if !pending.IsZero() {
		if _, current := r.cache.DRADeviceRequestsRestoreState(wl); current.IsZero() {
			return 0
		}
	}
	if deadline.Sub(r.clock.Now()) > draMetricRestoreInterval {
		return draMetricRestoreInterval
	}
	return 0
}

func earliestWorkloadRecheck(delays ...time.Duration) time.Duration {
	var earliest time.Duration
	for _, delay := range delays {
		if delay > 0 && (earliest == 0 || delay < earliest) {
			earliest = delay
		}
	}
	return earliest
}

// isDisabledRequeuedByClusterQueueStopped returns true if the workload is unset requeued by cluster queue stopped.
func isDisabledRequeuedByClusterQueueStopped(w *kueue.Workload) bool {
	return isDisabledRequeuedByReason(w, kueue.WorkloadEvictedByClusterQueueStopped)
}

// isDisabledRequeuedByLocalQueueStopped returns true if the workload is unset requeued by local queue stopped.
func isDisabledRequeuedByLocalQueueStopped(w *kueue.Workload) bool {
	return isDisabledRequeuedByReason(w, kueue.WorkloadEvictedByLocalQueueStopped)
}

// isDisabledRequeuedByReason returns true if the workload is unset requeued by reason.
func isDisabledRequeuedByReason(w *kueue.Workload, reason string) bool {
	cond := apimeta.FindStatusCondition(w.Status.Conditions, kueue.WorkloadRequeued)
	return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == reason
}

// reconcileMaxExecutionTime deactivates the workload if its MaximumExecutionTimeSeconds is exceeded or returns a retry after value.
func (r *WorkloadReconciler) reconcileMaxExecutionTime(ctx context.Context, wl *kueue.Workload) (time.Duration, error) {
	admittedCondition := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
	// A deactivated Workload keeps its Admitted condition until the Job controller releases the
	// quota reservation, so without the IsActive check this would re-target it — and re-emit the
	// warning — on every reconcile once the deactivation cleared the DeactivationTarget.
	if !workload.IsActive(wl) || admittedCondition == nil || admittedCondition.Status != metav1.ConditionTrue || wl.Spec.MaximumExecutionTimeSeconds == nil {
		return 0, nil
	}

	remainingTime := time.Duration(
		*wl.Spec.MaximumExecutionTimeSeconds-ptr.Deref(wl.Status.AccumulatedPastExecutionTimeSeconds, 0),
	)*time.Second - r.clock.Since(
		admittedCondition.LastTransitionTime.Time,
	)
	if remainingTime > 0 {
		return remainingTime, nil
	}

	if !apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadDeactivationTarget) {
		err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			updated := workload.SetDeactivationTarget(wl, kueue.WorkloadMaximumExecutionTimeExceeded, "exceeding the maximum execution time")
			if wl.Status.AccumulatedPastExecutionTimeSeconds != nil {
				wl.Status.AccumulatedPastExecutionTimeSeconds = nil
				updated = true
			}
			return updated, nil
		})
		if err != nil {
			return 0, err
		}
		r.recorder.Eventf(
			wl,
			nil,
			corev1.EventTypeWarning,
			kueue.WorkloadMaximumExecutionTimeExceeded,
			"MaximumExecutionTimeExceeded",
			"The maximum execution time (%ds) exceeded",
			*wl.Spec.MaximumExecutionTimeSeconds,
		)
	}
	return 0, nil
}

// buildAdmissionChecksMessage formats a human-readable message
// describing the list of admission checks in the given state.
func buildAdmissionChecksMessage(checks []kueue.AdmissionCheckState, state kueue.CheckState) string {
	slices.SortFunc(checks, func(a, b kueue.AdmissionCheckState) int {
		return cmp.Compare(a.Name, b.Name)
	})
	parts := make([]string, 0, len(checks))
	for _, ac := range checks {
		if ac.Message != "" {
			parts = append(parts, fmt.Sprintf("%q (%s)", ac.Name, ac.Message))
		} else {
			parts = append(parts, fmt.Sprintf("%q", ac.Name))
		}
	}
	noun := "AdmissionCheck"
	if len(checks) > 1 {
		noun = "AdmissionChecks"
	}
	return fmt.Sprintf("%s in %s state: %s", noun, state, stringsutils.Join(parts, "; "))
}

// reconcileCheckBasedEviction evicts or deactivates the given Workload if any admission checks have failed.
// Returns true if the Workload was rejected or deactivated, and false otherwise.
func (r *WorkloadReconciler) reconcileCheckBasedEviction(ctx context.Context, wl *kueue.Workload) (bool, error) {
	if features.Enabled(features.ConcurrentAdmission) && concurrentadmission.IsParent(wl) {
		// Parent admission checks mirror the admitted Variant and are managed by the Concurrent Admission controller.
		return false, nil
	}
	if !workload.HasRetryChecks(wl) && !workload.HasRejectedChecks(wl) {
		return false, nil
	}
	// Rejected is terminal, so it applies even mid-eviction: an external controller can set it
	// after an earlier Retry already evicted the Workload and reset the checks to Pending.
	if workload.HasRejectedChecks(wl) {
		// A deactivated Workload is already in its terminal state; re-targeting it would
		// undo the DeactivationTarget cleanup and leave it permanently un-reactivatable.
		if !workload.IsActive(wl) {
			return false, nil
		}
		rejectedChecks := workload.RejectedChecks(wl)
		message := buildAdmissionChecksMessage(rejectedChecks, kueue.CheckStateRejected)
		err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			return workload.SetDeactivationTarget(wl, kueue.WorkloadEvictedByAdmissionCheck, message), nil
		})
		if err != nil {
			return false, err
		}
		r.recorder.Eventf(wl, nil, corev1.EventTypeWarning, "AdmissionCheckRejected", "AdmissionCheckRejected", api.TruncateEventMessage(fmt.Sprintf("Deactivated due to %s", message)))
		return true, nil
	}
	// at this point we know a Workload has at least one Retry AdmissionCheck
	// Retry evicts, so skip it while an eviction is already in flight.
	if workload.IsEvicted(wl) {
		return false, nil
	}
	retryChecks := workload.RetryChecks(wl)
	message := fmt.Sprintf("Evicted due to %s", buildAdmissionChecksMessage(retryChecks, kueue.CheckStateRetry))
	if err := workload.Evict(
		ctx, r.client, r.recorder, wl, kueue.WorkloadEvictedByAdmissionCheck, message, "", r.clock,
		r.cache.RecordLocalQueueMetricsForWorkload, r.roleTracker, r.customLabels,
	); err != nil {
		return false, err
	}
	return true, nil
}

// reconcileSyncAdmissionChecks syncs the admission check states of the Workload
// with the admission checks of its ClusterQueue. It is a no-op when cq is nil or
// when the Workload is a concurrent admission Parent, whose checks the Concurrent
// Admission controller manages.
// Returns done=true when it updated the admission check states or the update failed.
func (r *WorkloadReconciler) reconcileSyncAdmissionChecks(ctx context.Context, wl *kueue.Workload, cq *kueue.ClusterQueue) (done bool, result ctrl.Result, err error) {
	if cq == nil {
		return false, ctrl.Result{}, nil
	}
	if features.Enabled(features.ConcurrentAdmission) && concurrentadmission.IsParent(wl) {
		// Parent admission checks mirror the admitted Variant and are managed by the Concurrent Admission controller.
		return false, ctrl.Result{}, nil
	}
	log := ctrl.LoggerFrom(ctx)
	admissionChecks := workload.AdmissionChecksForWorkload(log, wl, cq)
	newChecks, shouldUpdate := syncAdmissionCheckConditions(wl.Status.AdmissionChecks, admissionChecks, r.clock)
	if shouldUpdate {
		wl.Status.AdmissionChecks = newChecks
		if err := r.client.Status().Update(ctx, wl); err != nil {
			return true, ctrl.Result{}, client.IgnoreNotFound(err)
		}
		log.V(3).Info("Updated admission check states", "clusterQueue", klog.KRef("", cq.Name), "admissionChecks", admissionChecks)
		return true, ctrl.Result{}, nil
	}
	return false, ctrl.Result{}, nil
}

// removeOrphanedPreemptionGateStates removes states of gates that are no longer in the spec.
// Gates without a state are closed, so no Closed state is added for them; doing so
// would cost extra status writes for every gated workload.
func (r *WorkloadReconciler) removeOrphanedPreemptionGateStates(wl *kueue.Workload) bool {
	changed := false

	preemptionGates := make(map[string]kueue.PreemptionGate)
	for _, gate := range wl.Spec.PreemptionGates {
		preemptionGates[gate.Name] = gate
	}
	wl.Status.PreemptionGates = slices.DeleteFunc(wl.Status.PreemptionGates, func(gateState kueue.PreemptionGateState) bool {
		_, ok := preemptionGates[gateState.Name]
		if !ok {
			changed = true
		}

		return !ok
	})

	return changed
}

func (r *WorkloadReconciler) reconcileOnLocalQueueActiveState(ctx context.Context, wl *kueue.Workload, lqExists bool, lq *kueue.LocalQueue) (bool, error) {
	queueStopPolicy := ptr.Deref(lq.Spec.StopPolicy, kueue.None)

	log := ctrl.LoggerFrom(ctx)

	if workload.IsAdmitted(wl) {
		if queueStopPolicy != kueue.HoldAndDrain {
			return false, nil
		}
		if workload.IsEvicted(wl) {
			log.V(3).Info("Workload is already evicted.")
			return false, nil
		}
		err := workload.Evict(
			ctx, r.client, r.recorder, wl, kueue.WorkloadEvictedByLocalQueueStopped, "The LocalQueue is stopped", "", r.clock,
			r.cache.RecordLocalQueueMetricsForWorkload, r.roleTracker, r.customLabels,
		)
		return true, err
	}

	if !lqExists || !lq.DeletionTimestamp.IsZero() {
		reason := workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonMisconfigured, kueue.WorkloadInadmissible)
		return true, r.markUnadmitted(ctx, wl, reason, fmt.Sprintf("LocalQueue %s is terminating or missing", wl.Spec.QueueName))
	}

	if queueStopPolicy != kueue.None {
		reason := workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonSuspended, kueue.WorkloadInadmissible)
		return true, r.markUnadmitted(ctx, wl, reason, fmt.Sprintf("LocalQueue %s is stopped", wl.Spec.QueueName))
	}

	return false, nil
}

func (r *WorkloadReconciler) reconcileOnClusterQueueActiveState(ctx context.Context, wl *kueue.Workload, cqName kueue.ClusterQueueReference) (bool, error) {
	cq := kueue.ClusterQueue{}
	err := r.client.Get(ctx, types.NamespacedName{Name: string(cqName)}, &cq)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}
	cqExists := err == nil

	queueStopPolicy := ptr.Deref(cq.Spec.StopPolicy, kueue.None)

	log := ctrl.LoggerFrom(ctx)
	if workload.IsAdmitted(wl) {
		if queueStopPolicy != kueue.HoldAndDrain {
			return false, nil
		}
		if workload.IsEvicted(wl) {
			log.V(3).Info("Workload is already evicted.")
			return false, nil
		}
		message := "The ClusterQueue is stopped"
		err := workload.Evict(
			ctx, r.client, r.recorder, wl, kueue.WorkloadEvictedByClusterQueueStopped, message, "", r.clock,
			r.cache.RecordLocalQueueMetricsForWorkload, r.roleTracker, r.customLabels,
		)
		return true, err
	}

	if !cqExists || !cq.DeletionTimestamp.IsZero() {
		reason := workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonMisconfigured, kueue.WorkloadInadmissible)
		return true, r.markUnadmitted(ctx, wl, reason, fmt.Sprintf("ClusterQueue %s is terminating or missing", cqName))
	}

	if queueStopPolicy != kueue.None {
		reason := workload.UnadmittedWorkloadReasonWithFallback(kueue.WorkloadQuotaReservedReasonSuspended, kueue.WorkloadInadmissible)
		return true, r.markUnadmitted(ctx, wl, reason, fmt.Sprintf("ClusterQueue %s is stopped", cqName))
	}

	return false, nil
}

// markUnadmitted saves QuotaReserved=False with the given reason and message, and
// logs them when the write changed the Workload status.
func (r *WorkloadReconciler) markUnadmitted(ctx context.Context, wl *kueue.Workload, reason, message string) error {
	var changed bool
	err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
		changed = workload.UnsetQuotaReservationWithCondition(wl, reason, message, r.clock.Now())
		return changed, nil
	})
	if err == nil && changed {
		ctrl.LoggerFrom(ctx).V(3).Info("Workload status updated", "reason", reason, "message", message)
	}
	return err
}

// mayUpdateConditionForAdmissionGatedBy updates the Condition of a Workload when it first detects that it is
// gated by an AdmissionGate or it detects that its AdmissionGate just got removed.
// The function also emits Events after it successfully updates the Condition.
// Returns done=true when it updated the condition or patching failed.
func (r *WorkloadReconciler) mayUpdateConditionForAdmissionGatedBy(ctx context.Context, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if !features.Enabled(features.AdmissionGatedBy) {
		return false, ctrl.Result{}, nil
	}
	// The job integration owns the hold. Keep its reason stable; the annotation
	// still prevents admission after the integration clears OnHold.
	if workload.IsOnHold(wl) {
		return false, ctrl.Result{}, nil
	}

	hasGatedAnnotation := workload.HasAdmissionGate(wl)
	hasGatedCondition := hasAdmissionGatedCondition(wl)

	if !hasGatedAnnotation && hasGatedCondition {
		// This previously gated workload is becoming admissible because its AdmissionGatedBy annotation is cleared
		err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			reason := workload.UnadmittedWorkloadReasonWithFallback(
				kueue.WorkloadQuotaReservedReasonPendingEvaluation,
				kueue.WorkloadPending, //nolint:staticcheck // SA1019: fallback
			)
			// Update the condition to indicate the gate is cleared, rather than removing it
			return workload.UnsetQuotaReservationWithCondition(wl, reason, "AdmissionGatedBy cleared, waiting for quota reservation", r.clock.Now()), nil
		})
		if err != nil {
			return true, ctrl.Result{}, err
		}
		r.recorder.Eventf(wl, nil, corev1.EventTypeNormal, "AdmissionGateCleared", "AdmissionGateCleared",
			"Admission gate cleared, workload is now admissible")
		return true, ctrl.Result{}, nil
	} else if hasGatedAnnotation && !hasGatedCondition {
		// This is the first detection we see a non-empty AdmissionGatedBy annotation
		err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			return workload.UnsetQuotaReservationWithCondition(
				wl,
				kueue.WorkloadAdmissionGated,
				fmt.Sprintf("Admission is gated by: %s", wl.Annotations[constants.AdmissionGatedByAnnotation]),
				r.clock.Now(),
			), nil
		})
		if err != nil {
			return true, ctrl.Result{}, err
		}
		r.recorder.Eventf(wl, nil, corev1.EventTypeNormal, "AdmissionGated", "AdmissionGated",
			"Workload admission is gated by: %s", wl.Annotations[constants.AdmissionGatedByAnnotation])

		return true, ctrl.Result{}, nil
	}

	return false, ctrl.Result{}, nil
}

// hasAdmissionGatedCondition returns true if the workload has a QuotaReserved
// condition with reason AdmissionGated.
func hasAdmissionGatedCondition(wl *kueue.Workload) bool {
	condition := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
	return condition != nil && condition.Reason == kueue.WorkloadAdmissionGated
}

func syncAdmissionCheckConditions(conds []kueue.AdmissionCheckState, admissionChecks sets.Set[kueue.AdmissionCheckReference], c clock.Clock) ([]kueue.AdmissionCheckState, bool) {
	if len(admissionChecks) == 0 {
		return nil, len(conds) > 0
	}

	shouldUpdate := false
	currentChecks := utilslices.ToRefMap(conds, func(c *kueue.AdmissionCheckState) kueue.AdmissionCheckReference { return c.Name })
	for t := range admissionChecks {
		if _, found := currentChecks[t]; !found {
			workloadpatching.SetAdmissionCheckState(&conds, kueue.AdmissionCheckState{
				Name:  t,
				State: kueue.CheckStatePending,
			}, c)
			shouldUpdate = true
		}
	}

	// if the workload conditions length is bigger, then some cleanup should be done
	if len(conds) > len(admissionChecks) {
		newConds := make([]kueue.AdmissionCheckState, 0, len(admissionChecks))
		shouldUpdate = true
		for i := range conds {
			c := &conds[i]
			if admissionChecks.Has(c.Name) {
				newConds = append(newConds, *c)
			}
		}
		conds = newConds
	}
	slices.SortFunc(conds, func(state1, state2 kueue.AdmissionCheckState) int {
		return cmp.Compare(state1.Name, state2.Name)
	})
	return conds, shouldUpdate
}

func (r *WorkloadReconciler) reconcileNotReadyTimeout(ctx context.Context, req ctrl.Request, wl *kueue.Workload) (time.Duration, error) {
	if features.Enabled(features.ConcurrentAdmission) && concurrentadmission.IsVariant(wl) {
		// Variant Workloads are not supposed to have PodsReady condition, it's Parent Workload responsibility.
		return 0, nil
	}
	log := ctrl.LoggerFrom(ctx)

	if !workload.IsActive(wl) || workload.IsEvicted(wl) {
		// the workload has already been evicted by the PodsReadyTimeout or been deactivated.
		return 0, nil
	}

	underlyingCause, recheckAfter := r.admittedNotReadyWorkload(ctx, wl)
	if underlyingCause == "" {
		return 0, nil
	}
	if recheckAfter > 0 {
		log.V(4).Info("Workload not yet ready and did not exceed its timeout", "recheckAfter", recheckAfter)
		return recheckAfter, nil
	}

	deactivated, err := r.triggerDeactivation(ctx, wl)
	if err != nil || deactivated {
		return 0, err
	}

	// Increments a re-queueing count and update a time to be re-queued.
	message := fmt.Sprintf("Exceeded the PodsReady timeout %s", req.String())
	err = workload.Evict(
		ctx,
		r.client,
		r.recorder,
		wl,
		kueue.WorkloadEvictedByPodsReadyTimeout,
		message,
		underlyingCause,
		r.clock,
		r.cache.RecordLocalQueueMetricsForWorkload,
		r.roleTracker,
		r.customLabels,
		workload.WithEvictCustomPrepare(func(wl *kueue.Workload) {
			workload.UpdateRequeueState(wl, r.waitForPodsReady.requeuingBackoffBaseSeconds, int32(r.waitForPodsReady.requeuingBackoffMaxDuration.Seconds()), r.clock)
		}),
	)

	return 0, err
}

// triggerDeactivation trigger deactivation of workload
// if a re-queued number has already exceeded the limit of re-queuing backoff.
// It returns true as a first value if a workload triggered deactivation.
func (r *WorkloadReconciler) triggerDeactivation(ctx context.Context, wl *kueue.Workload) (bool, error) {
	requeueState := ptr.Deref(wl.Status.RequeueState, kueue.RequeueState{})
	// If requeuingBackoffLimitCount equals to null, the workloads is repeatedly and endless re-queued.
	if r.waitForPodsReady.requeuingBackoffLimitCount != nil && ptr.Deref(requeueState.Count, 0)+1 > *r.waitForPodsReady.requeuingBackoffLimitCount {
		if err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			return workload.SetDeactivationTarget(wl, kueue.WorkloadRequeuingLimitExceeded, "exceeding the maximum number of re-queuing retries"), nil
		}); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func (r *WorkloadReconciler) handleCreate(ctx context.Context, e event.TypedCreateEvent[*kueue.Workload]) bool {
	defer r.notifyWatchers(nil, e.Object)
	status := workload.Status(e.Object)
	log := r.logger().WithValues("workload", klog.KObj(e.Object), "localQueue", klog.KRef(e.Object.Namespace, string(e.Object.Spec.QueueName)), "status", status)
	log.V(3).Info("Workload create event")

	if status == workload.StatusFinished {
		r.queues.AddFinishedWorkload(e.Object)
		return true
	}

	ctx = ctrl.LoggerInto(ctx, log)
	wl := e.Object
	if !workload.HasActiveQuotaReservation(wl) {
		// Rebuild eviction intent for residual bound Pods on informer startup,
		// even when a pending Workload goes directly to the scheduling queue.
		r.cache.ObserveTASWorkloadIntent(wl)
	}

	if status == workload.StatusPending && r.needsDRAReconcile(ctx, e.Object) {
		log.V(3).Info("Skipping DRA workload in Create event - will be handled in Reconcile")
		return true
	}

	if workload.IsAdmissible(e.Object) {
		if err := r.queues.AddOrUpdateWorkload(ctx, log, wl); err != nil {
			log.V(3).Info("Workload was not added to the scheduling queue", "error", err)
		}
		return true
	}
	var opts []workload.InfoOption
	if r.cache.ResourceMetricsEnabled() {
		draReqs, err := r.getDRADeviceRequests(ctx, wl)
		if err != nil {
			log.V(3).Info("Could not restore DRA reservation metrics for workload", "error", err)
		} else if len(draReqs) > 0 {
			opts = append(opts, workload.WithDRADeviceRequests(draReqs))
		}
	}
	if !r.cache.AddOrUpdateWorkload(ctx, log, wl, opts...) {
		log.V(3).Info("Workload was not added to the scheduler cache")
	}
	r.queues.QueueSecondPassIfNeeded(ctx, wl, 0)
	return true
}

func (r *WorkloadReconciler) handleDelete(ctx context.Context, e event.TypedDeleteEvent[*kueue.Workload]) bool {
	status := "unknown"
	if !e.DeleteStateUnknown {
		status = workload.Status(e.Object)
	}
	log := r.logger().WithValues("workload", klog.KObj(e.Object), "localQueue", klog.KRef(e.Object.Namespace, string(e.Object.Spec.QueueName)), "status", status)
	log.V(3).Info("Workload delete event")
	r.preemptionExpectations.ObservedUID(log,
		client.ObjectKeyFromObject(e.Object), e.Object.UID)

	ctx = ctrl.LoggerInto(ctx, log)
	wlKey := workload.Key(e.Object)
	deleted := e.Object

	// Delete from cache unconditionally. Pending workloads may have been "assumed"
	// by the scheduler, and leaving them blocks ClusterQueue finalizer removal.
	// The operation is idempotent if the workload was never in the cache.
	r.queues.QueueAssociatedInadmissibleWorkloadsAfter(ctx, wlKey, func() {
		cached, err := r.cache.ForgetWorkload(log, e.Object)
		if err != nil {
			log.Error(err, "Failed to delete workload from cache")
		} else if cached != nil {
			// Only the cached copy of an assumed workload names the ClusterQueue whose quota it held.
			deleted = cached
		}
	})

	// Even if the state is unknown, the last cached state tells us whether the
	// workload was in the queues and should be cleared from them.
	r.queues.DeleteAndForgetWorkload(log, wlKey)

	if afs.Enabled(r.admissionFSConfig) {
		// Drop any entry penalty that never reached the accounting anchor;
		// otherwise it stays charged until restart.
		r.queues.AfsUsageLedger.SubPenalty(qutil.KeyFromWorkload(e.Object), queueafs.WorkloadReference(wlKey))
	}
	// e.Object names the queue the Workload moved to after the scheduler assumed it.
	r.notifyWatchers(deleted, e.Object)
	return true
}

func (r *WorkloadReconciler) handleUpdate(ctx context.Context, e event.TypedUpdateEvent[*kueue.Workload]) bool {
	defer r.notifyWatchers(e.ObjectOld, e.ObjectNew)

	wl := e.ObjectNew
	status := workload.Status(wl)
	prevStatus := workload.Status(e.ObjectOld)

	log := r.buildLoggerWithValues(prevStatus, status, e.ObjectOld, e.ObjectNew)
	ctx = ctrl.LoggerInto(ctx, log)

	if logV := log.V(3); logV.Enabled() {
		if workload.HasUnhealthyNodes(wl) {
			logV = logV.WithValues("unhealthyNodes", workload.UnhealthyNodeNames(wl))
		}
		logV.Info("Workload update event")
	}

	active := workload.IsActive(wl)
	wlKey := workload.Key(wl)

	switch {
	case status == workload.StatusFinished || !active:
		r.handleFinishedOrInactiveWorkload(ctx, wl, wlKey, active, prevStatus, status)
	case prevStatus == workload.StatusPending && status == workload.StatusPending:
		r.handlePendingWorkload(ctx, wl, wlKey)
	case prevStatus == workload.StatusPending && (status == workload.StatusQuotaReserved || status == workload.StatusAdmitted):
		r.queues.DeleteWorkload(log, wlKey)
		if !r.cache.AddOrUpdateWorkload(ctx, log, wl) {
			log.V(3).Info("Workload was not added to the scheduler cache")
		}
	case workload.FromQuotaReservedOrAdmittedToPending(prevStatus, status):
		r.handleBackToPendingWorkload(ctx, e.ObjectOld, wl, wlKey)
	case shouldRequeueInadmissibleWorkloads(log, prevStatus, status, e.ObjectOld, wl):
		// trigger the move of associated inadmissibleWorkloads, if there are any.
		r.queues.QueueAssociatedInadmissibleWorkloadsAfter(ctx, wlKey, func() {
			// Update the workload from cache while holding the queues lock
			// to guarantee that requeued workloads are taken into account before
			// the next scheduling cycle.
			r.cache.AddOrUpdateWorkload(ctx, log, wl)
		})
	default:
		// Workload update in the cache is handled here; however, some fields are immutable
		// and are not supposed to actually change anything.
		r.cache.AddOrUpdateWorkload(ctx, log, wl)
	}

	// A relist can skip quota release and edits to the pending Workload before
	// observing its next reservation. Recover metrics for changed references now
	// even if the startup retry window has expired. Restore rechecks the cached
	// version and preserves fresh requests published during the template lookup.
	if r.cache.ResourceMetricsEnabled() && e.ObjectOld.UID == wl.UID &&
		workload.HasActiveQuotaReservation(e.ObjectOld) && workload.HasActiveQuotaReservation(wl) &&
		workload.HasResourceClaimTemplates(wl) &&
		!workload.SameResourceClaimTemplateReferences(e.ObjectOld, wl) &&
		r.cache.StartDRADeviceRequestsRestore(wl, r.clock.Now().Add(draMetricRestoreWindow)) {
		r.tryRestoreDRADeviceRequests(ctx, wl, true)
	}

	r.reconcileAfsPenaltiesOnUpdate(log, e, wl, active, status, prevStatus, e.ObjectOld.Spec.QueueName)
	r.queues.QueueSecondPassIfNeeded(ctx, wl, 0)

	return true
}

// buildLoggerWithValues returns the logger for a Workload update event, with the old and new queue and status.
func (r *WorkloadReconciler) buildLoggerWithValues(prevStatus, status string, objectOld, objectNew *kueue.Workload) logr.Logger {
	log := r.logger().WithValues("workload", klog.KObj(objectNew), "localQueue", klog.KRef(objectNew.Namespace, string(objectNew.Spec.QueueName)), "status", status)

	prevQueue := objectOld.Spec.QueueName
	if prevQueue != objectNew.Spec.QueueName {
		log = log.WithValues("previousLocalQueue", klog.KRef(objectOld.Namespace, string(prevQueue)))
	}
	if prevStatus != status {
		log = log.WithValues("previousStatus", prevStatus)
	}
	if workload.HasQuotaReservation(objectNew) {
		log = log.WithValues("clusterQueue", klog.KRef("", string(objectNew.Status.Admission.ClusterQueue)))
	}
	if workload.HasQuotaReservation(objectOld) && (!workload.HasQuotaReservation(objectNew) || objectNew.Status.Admission.ClusterQueue != objectOld.Status.Admission.ClusterQueue) {
		log = log.WithValues("previousClusterQueue", klog.KRef("", string(objectOld.Status.Admission.ClusterQueue)))
	}

	return log
}

// handleFinishedOrInactiveWorkload handles a Workload that finished or became inactive.
func (r *WorkloadReconciler) handleFinishedOrInactiveWorkload(
	ctx context.Context,
	wl *kueue.Workload,
	wlKey workload.Reference,
	active bool,
	prevStatus, status string,
) {
	log := ctrl.LoggerFrom(ctx)

	if !active {
		log.V(3).Info("Workload will not be queued because the workload is not active")
	}

	if status == workload.StatusFinished && prevStatus != workload.StatusFinished {
		r.reportFinishedWorkload(log, wl)
	}

	// The workload could have been in the queues if we missed an event.
	r.queues.DeleteWorkload(log, wlKey)
	r.queues.AddFinishedWorkload(wl)

	// trigger the move of associated inadmissibleWorkloads, if there are any.
	r.queues.QueueAssociatedInadmissibleWorkloadsAfter(ctx, wlKey, func() {
		// Delete the workload from cache while holding the queues lock
		// to guarantee that requeued workloads are taken into account before
		// the next scheduling cycle.
		if err := r.cache.DeleteWorkload(log, wlKey, wl); err != nil && prevStatus == workload.StatusAdmitted {
			log.Error(err, "Failed to delete workload from cache")
		}
	})
}

// handlePendingWorkload handles a Workload that stays pending.
func (r *WorkloadReconciler) handlePendingWorkload(
	ctx context.Context,
	wl *kueue.Workload,
	wlKey workload.Reference,
) {
	log := ctrl.LoggerFrom(ctx)

	// Keep residual-Pod eviction intent current without clearing a newer
	// scheduler assumption while the informer still reports pending.
	r.cache.ObserveTASWorkloadIntent(wl)
	switch {
	case !workload.IsAdmissible(wl):
		log.V(3).Info("Removing workload from queue because it is not admissible")
		r.queues.DeleteWorkload(log, wlKey)
	case r.needsDRAReconcile(ctx, wl):
		log.V(3).Info("Skipping queue update for DRA workload - handled in Reconcile")
	default:
		if err := r.queues.AddOrUpdateWorkload(ctx, log, wl); err != nil {
			log.V(3).Info("Workload was not added to the scheduling queue", "error", err)
		}
	}
}

// handleBackToPendingWorkload handles a Workload that goes from quota reserved or admitted back to pending.
func (r *WorkloadReconciler) handleBackToPendingWorkload(
	ctx context.Context,
	objectOld, objectNew *kueue.Workload,
	wlKey workload.Reference,
) {
	log := ctrl.LoggerFrom(ctx)

	if cq, reason, latency, ok := workload.EvictionPendingLatency(objectOld, objectNew, r.clock.Now()); ok {
		metrics.ReportWorkloadEvictionLatency(cq, reason, latency, r.customLabels.CQGet(cq), r.roleTracker)
	}
	var backoff time.Duration
	if objectNew.Status.RequeueState != nil && objectNew.Status.RequeueState.RequeueAt != nil {
		backoff = time.Until(objectNew.Status.RequeueState.RequeueAt.Time)
	}
	immediate := backoff <= 0
	log.V(3).Info("Workload transitioned back to pending", "backoff", backoff, "immediate", immediate)
	// trigger the move of associated inadmissibleWorkloads, if there are any.
	r.queues.QueueAssociatedInadmissibleWorkloadsAfter(ctx, wlKey, func() {
		// Delete the workload from cache while holding the queues lock
		// to guarantee that requeued workloads are taken into account before
		// the next scheduling cycle.
		if err := r.cache.DeleteWorkload(log, wlKey, objectNew); err != nil {
			log.Error(err, "Failed to delete workload from cache")
		}
		// Here we don't take the lock as it is already taken by the wrapping function.
		// The delayed requeue is done in the Reconcile function, but we need to
		// keep the immediate retry here because it will ensure that
		// AddOrUpdateWorkload is only called once. When moving it to the main
		// reconciler, we would execute it on every run, which might mess up the state.
		if immediate {
			switch {
			case !workload.IsAdmissible(objectNew):
				log.V(3).Info("Skipping immediate requeue for inadmissible workload")
			case r.needsDRAReconcile(ctx, objectNew):
				log.V(3).Info("Skipping immediate requeue for DRA workload - handled in Reconcile")
			default:
				if err := r.queues.AddOrUpdateWorkloadWithoutLock(ctx, log, objectNew); err != nil {
					log.V(3).Info("Workload was not added to the scheduling queue", "error", err)
				}
				r.queues.DeleteSecondPassWithoutLock(wlKey)
			}
		}

		// Clean up second pass when the updated workload no longer needs it.
		if !workload.NeedsSecondPass(objectNew) {
			r.queues.DeleteSecondPassWithoutLock(wlKey)
		}
	})
}

// shouldRequeueInadmissibleWorkloads reports whether the Workload update should requeue inadmissible Workloads.
func shouldRequeueInadmissibleWorkloads(
	log logr.Logger,
	prevStatus, status string,
	objectOld, objectNew *kueue.Workload,
) bool {
	if prevStatus == workload.StatusAdmitted && status == workload.StatusAdmitted &&
		!equality.Semantic.DeepEqual(objectOld.Status.ReclaimablePods, objectNew.Status.ReclaimablePods) {
		return true
	}

	if features.Enabled(features.ElasticJobsViaWorkloadSlices) &&
		workloadslicing.ScaledDown(
			workload.ExtractPodSetCountsFromWorkload(objectOld),
			workload.ExtractPodSetCountsFromWorkload(objectNew),
		) {
		return true
	}

	if features.Enabled(features.ElasticJobsViaWorkloadSlicesWithTAS) && workload.IsElasticWorkload(objectNew) &&
		workload.IsAdmittedByTAS(objectOld) && workload.IsAdmitted(objectNew) &&
		topologyAssignmentShrank(objectOld, objectNew) {
		return true
	}

	if workload.PriorityChanged(log, objectOld, objectNew) {
		return true
	}

	return features.Enabled(features.PriorityBoost) && podPriorityBoostChanged(objectOld, objectNew)
}

func podPriorityBoostChanged(oldWl, newWl *kueue.Workload) bool {
	if !workload.IsPodPriorityClass(oldWl) && !workload.IsPodPriorityClass(newWl) {
		return false
	}
	return priority.PriorityBoost(oldWl) != priority.PriorityBoost(newWl)
}

func topologyAssignmentShrank(oldWl, newWl *kueue.Workload) bool {
	if oldWl.Status.Admission == nil || newWl.Status.Admission == nil {
		return false
	}
	oldCounts := make(map[kueue.PodSetReference]int32, len(oldWl.Status.Admission.PodSetAssignments))
	for _, psa := range oldWl.Status.Admission.PodSetAssignments {
		oldCounts[psa.Name] = utiltas.CountPodsInAssignment(utiltas.InternalFrom(psa.TopologyAssignment))
	}
	for _, psa := range newWl.Status.Admission.PodSetAssignments {
		if utiltas.CountPodsInAssignment(utiltas.InternalFrom(psa.TopologyAssignment)) < oldCounts[psa.Name] {
			return true
		}
	}
	return false
}

// reconcileAfsPenaltiesOnUpdate advances the AFS entry-penalty lifecycle against
// the Workload's post-update cache state. It must run once the cache reflects
// the update, since settlement reads live usage from it.
func (r *WorkloadReconciler) reconcileAfsPenaltiesOnUpdate(
	log logr.Logger,
	e event.TypedUpdateEvent[*kueue.Workload],
	wlCopy *kueue.Workload,
	active bool,
	status, prevStatus string,
	prevQueue kueue.LocalQueueName,
) {
	if !afs.Enabled(r.admissionFSConfig) {
		return
	}
	if reachedAfsAnchor(e, status, prevStatus) &&
		r.cache.ClusterQueueUsesAdmissionFairSharing(wlCopy.Status.Admission.ClusterQueue) {
		r.updateAfsConsumedUsage(log, wlCopy)
	}
	// Keep a pending penalty while its Workload can still reach the anchor without
	// a new scheduler assumption; drop it once it cannot. A LocalQueue move also
	// requires removing the record from the previous queue.
	wlRef := queueafs.WorkloadReference(workload.Key(e.ObjectNew))
	if prevQueue != e.ObjectNew.Spec.QueueName {
		r.queues.AfsUsageLedger.SubPenalty(qutil.NewLocalQueueReference(e.ObjectOld.Namespace, prevQueue), wlRef)
	}
	inactiveUnreserved := !active && !workload.HasQuotaReservation(e.ObjectNew)
	wasActiveOrReserved := workload.IsActive(e.ObjectOld) || workload.HasQuotaReservation(e.ObjectOld)
	if (inactiveUnreserved && wasActiveOrReserved) ||
		(status == workload.StatusFinished && prevStatus != workload.StatusFinished) {
		r.queues.AfsUsageLedger.SubPenalty(qutil.KeyFromWorkload(e.ObjectNew), wlRef)
	}
}

// reachedAfsAnchor reports whether the Workload crossed the configured AFS
// accounting boundary (#12539): admission by default, or actively holding a
// quota reservation under AdmissionFairSharingAnchorAtQuotaReservation. Reactivation
// with an existing reservation crosses the quota-reservation anchor.
func reachedAfsAnchor(e event.TypedUpdateEvent[*kueue.Workload], status, prevStatus string) bool {
	if features.Enabled(features.AdmissionFairSharingAnchorAtQuotaReservation) {
		return workload.HasActiveQuotaReservation(e.ObjectNew) && !workload.HasActiveQuotaReservation(e.ObjectOld)
	}
	return workload.IsActive(e.ObjectNew) &&
		status == workload.StatusAdmitted && prevStatus != workload.StatusAdmitted
}

// afsAccountedUsage keeps the live usage AFS decays towards aligned with the
// entry-penalty anchor: both move to quota reservation only for ClusterQueues
// that admit on usage. Sampling behind the anchor would let a Workload's cost
// decay away while it still holds quota.
func afsAccountedUsage(cache *schdcache.Cache, cqName kueue.ClusterQueueReference, lq *schdcache.LocalQueue) queueafs.Usage {
	if features.Enabled(features.AdmissionFairSharingAnchorAtQuotaReservation) &&
		cache.ClusterQueueUsesAdmissionFairSharing(cqName) {
		return lq.ReservedUsage()
	}
	return lq.AdmittedUsage()
}

func (r *WorkloadReconciler) updateAfsConsumedUsage(log logr.Logger, wl *kueue.Workload) {
	lqKey := qutil.KeyFromWorkload(wl)
	wlKey := queueafs.WorkloadReference(workload.Key(wl))
	now := r.clock.Now()

	cacheLq, err := r.cache.GetCacheLocalQueue(wl.Status.Admission.ClusterQueue, lqKey)
	if err != nil {
		log.V(3).Info("Skipping AFS consumed-usage update because the queue is missing from the cache", "error", err)
		return
	}
	// Preserve the cache -> ledger lock ordering: scheduler snapshots read the
	// ledger while holding the cache lock, so do not read the cache inside Update.
	newUsage := afsAccountedUsage(r.cache, wl.Status.Admission.ClusterQueue, cacheLq)

	var settled queueafs.Usage
	updated := r.queues.AfsUsageLedger.Update(lqKey, func(old queueafs.UsageLedgerEntry, found bool) queueafs.UsageLedgerEntry {
		lastUpdate := old.LastUpdate
		if !found {
			lastUpdate = now
		}
		// Clamp elapsed and keep the stored timestamp monotonic against a
		// concurrent writer stamping a future LastUpdate; see the canonical note
		// in reconcileConsumedUsage (localqueue_controller.go).
		elapsed := max(0, now.Sub(lastUpdate).Seconds())
		storedLastUpdate := now
		if lastUpdate.After(now) {
			storedLastUpdate = lastUpdate
		}
		newConsumed := afs.CalculateDecayedConsumed(old.Usage, newUsage, elapsed, r.admissionFSConfig.UsageHalfLifeTime.Seconds())
		// Fold exactly the pushed amount and drop the record in the same write,
		// so a repeated settlement folds nothing and other Workloads' pending
		// penalties are untouched. No record (e.g. pushed before a manager
		// restart) folds nothing; restart recovery is out of scope.
		remaining, penalty := old.WithoutPenalty(wlKey)
		settled = penalty
		remaining.Usage = newConsumed.Add(penalty)
		remaining.LastUpdate = storedLastUpdate
		return remaining
	})
	if len(settled) > 0 {
		log.V(5).Info("Entry penalty settled into consumed usage", "penalty", settled, "remaining", updated.PendingPenalty())
	}
	log.V(5).Info("Updated AFS consumed usage", "consumed", updated.Usage)
}

func (r *WorkloadReconciler) notifyWatchers(oldWl, newWl *kueue.Workload) {
	for _, w := range r.watchers {
		w.NotifyWorkloadUpdate(oldWl, newWl)
	}
}

func (r *WorkloadReconciler) reportAdmittedWorkload(log logr.Logger, wl *kueue.Workload, cqName kueue.ClusterQueueReference) {
	queuedWaitTime := workload.QueuedWaitTime(wl, r.clock)
	quotaReservedWaitTime := workload.QuotaReservedWaitTime(wl, r.clock)
	r.recorder.Eventf(
		wl,
		nil,
		corev1.EventTypeNormal,
		"Admitted",
		"Admitted",
		"Admitted by ClusterQueue %v, wait time since reservation was %.0fs",
		wl.Status.Admission.ClusterQueue,
		quotaReservedWaitTime.Seconds(),
	)
	priorityClassName := workloadpatching.PriorityClassName(wl)
	// The workload label values are derived on the fly instead of being stored in
	// the custom labels storage, since these metrics are not gauges and nothing
	// would clear the stored entry afterwards.
	wlLabelVals := r.customLabels.MakeValsSet(config.SourceKindWorkload, wl.Labels, wl.Annotations)
	cqWlCustomLabels := r.customLabels.CombineLabelValues(map[config.SourceKind][]string{
		config.SourceKindClusterQueue: r.customLabels.CQGet(cqName),
		config.SourceKindWorkload:     wlLabelVals.OrderedList(),
	})
	r.cache.ReportCohortSubtreeAdmittedWorkload(log, wl)
	metrics.AdmittedWorkload(cqName, priorityClassName, queuedWaitTime, cqWlCustomLabels, r.roleTracker)
	metrics.ReportAdmissionChecksWaitTime(cqName, priorityClassName, quotaReservedWaitTime, r.customLabels.CQGet(cqName), r.roleTracker)
	r.cache.RecordLocalQueueMetricsForWorkload(log, wl, func() {
		lqRef := metrics.LQRefFromWorkload(wl)
		lqKey := qutil.KeyFromWorkload(wl)

		metrics.LocalQueueAdmittedWorkload(
			lqRef,
			priorityClassName,
			queuedWaitTime,
			r.customLabels.CombineLabelValues(map[config.SourceKind][]string{
				config.SourceKindLocalQueue: r.customLabels.LQGet(lqKey),
				config.SourceKindWorkload:   wlLabelVals.OrderedList(),
			}),
			r.roleTracker,
		)
		metrics.ReportLocalQueueAdmissionChecksWaitTime(
			lqRef,
			priorityClassName,
			quotaReservedWaitTime,
			r.customLabels.LQGet(lqKey),
			r.roleTracker,
		)
	})
}

func (r *WorkloadReconciler) reportFinishedWorkload(log logr.Logger, wl *kueue.Workload) {
	priorityClassName := workloadpatching.PriorityClassName(wl)
	cqName := ptr.Deref(wl.Status.Admission, kueue.Admission{}).ClusterQueue
	cqCustomLabels := r.customLabels.CQGet(cqName)
	metrics.IncrementFinishedWorkloadTotal(cqName, priorityClassName, cqCustomLabels, r.roleTracker)
	totalExecutionTime := workload.TotalExecutionTime(wl)
	if totalExecutionTime != nil {
		metrics.ReportExecutionTime(cqName, priorityClassName, *totalExecutionTime, cqCustomLabels, r.roleTracker)
	}
	r.cache.RecordLocalQueueMetricsForWorkload(log, wl, func() {
		lqRef := metrics.LQRefFromWorkload(wl)
		lqCustomLabels := r.customLabels.LQGet(qutil.KeyFromWorkload(wl))
		metrics.IncrementLocalQueueFinishedWorkloadTotal(lqRef, priorityClassName, lqCustomLabels, r.roleTracker)
		if totalExecutionTime != nil {
			metrics.ReportLocalQueueExecutionTime(lqRef, priorityClassName, *totalExecutionTime, lqCustomLabels, r.roleTracker)
		}
	})
}

// workloadEventSource binds the handler to the controller lifetime before the
// informer starts delivering events. Per-event contexts are cancelled when the
// callback returns, too early for delayed second-pass resource lookups.
type workloadEventSource struct {
	source.SyncingSource
	handler *workloadEventHandler
}

func (s *workloadEventSource) Start(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	s.handler.ctx = ctx
	return s.SyncingSource.Start(ctx, q)
}

// workloadEventHandler updates the queues and cache before enqueuing reconciliation.
type workloadEventHandler struct {
	r       *WorkloadReconciler
	ctx     context.Context // Set once by workloadEventSource.Start before event delivery.
	enqueue handler.TypedEnqueueRequestForObject[*kueue.Workload]
}

func (h *workloadEventHandler) Create(ctx context.Context, e event.TypedCreateEvent[*kueue.Workload], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	//nolint:contextcheck // Event contexts end before delayed resource lookups.
	if h.r.handleCreate(h.ctx, e) {
		h.enqueue.Create(ctx, e, q)
	}
}

func (h *workloadEventHandler) Update(ctx context.Context, e event.TypedUpdateEvent[*kueue.Workload], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	//nolint:contextcheck // Event contexts end before delayed resource lookups.
	if h.r.handleUpdate(h.ctx, e) {
		h.enqueue.Update(ctx, e, q)
	}
}

func (h *workloadEventHandler) Delete(ctx context.Context, e event.TypedDeleteEvent[*kueue.Workload], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	//nolint:contextcheck // Event contexts end before delayed resource lookups.
	if h.r.handleDelete(h.ctx, e) {
		h.enqueue.Delete(ctx, e, q)
	}
}

func (h *workloadEventHandler) Generic(_ context.Context, e event.TypedGenericEvent[*kueue.Workload], _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.r.logger().V(5).Info("Ignore Workload generic event", "workload", klog.KObj(e.Object))
}

// SetupWithManager sets up the controller with the Manager.
func (r *WorkloadReconciler) SetupWithManager(mgr ctrl.Manager, cfg *config.Configuration) error {
	ruh := &resourceUpdatesHandler{r: r}
	wqh := &workloadQueueHandler{r: r}
	deh := &draEventHandler{}
	dch := &deviceClassHandler{r: r}
	rcth := &resourceClaimTemplateHandler{r: r}
	weh := &workloadEventHandler{r: r}
	workloadSource := &workloadEventSource{
		SyncingSource: r.cache.TrackInitialSync(source.TypedKind(mgr.GetCache(), &kueue.Workload{}, weh)),
		handler:       weh,
	}
	bld := builder.TypedControllerManagedBy[reconcile.Request](mgr).
		Named("workload_controller").
		WatchesRawSource(workloadSource).
		WatchesRawSource(source.Channel(r.draReconcileChannel, deh)).
		WithOptions(controller.Options{
			NeedLeaderElection:      new(false),
			MaxConcurrentReconciles: mgr.GetControllerOptions().GroupKindConcurrency[kueue.SchemeGroupVersion.WithKind("Workload").GroupKind().String()],
			LogConstructor:          roletracker.NewLogConstructor(r.roleTracker, "workload-reconciler"),
		}).
		Watches(&corev1.LimitRange{}, ruh).
		Watches(&nodev1.RuntimeClass{}, ruh).
		Watches(&kueue.ClusterQueue{}, wqh).
		Watches(&kueue.LocalQueue{}, wqh)
	if features.Enabled(features.KueueDRAIntegration) {
		if _, err := mgr.GetRESTMapper().RESTMapping(resourcev1.SchemeGroupVersion.WithKind("DeviceClass").GroupKind()); err != nil && apimeta.IsNoMatchError(err) {
			r.logger().V(1).Info("DeviceClass API not available, skipping DeviceClass and ResourceClaimTemplate watchers")
		} else if err != nil {
			return err
		} else {
			bld = bld.Watches(&resourcev1.DeviceClass{}, dch).
				Watches(&resourcev1.ResourceClaimTemplate{}, rcth)
		}
	}
	return bld.Complete(WithLeadingManager(mgr, r, &kueue.Workload{}, cfg))
}

// parseWorkloadTimeouts defines the workload timeouts either from workload
// spec or the annotation.
func parseWorkloadTimeouts(ctx context.Context, wl *kueue.Workload) (*int64, *int64) {
	if !waitforpodsready.WorkloadLevelWaitForPodsReadyEnabled() {
		return nil, nil
	}
	cfg := wl.Spec.WaitForPodsReady
	if cfg == nil {
		// Not yet migrated to the spec field: fall back to the legacy annotation.
		var err error
		cfg, err = waitforpodsready.ParseWaitForPodsReady(wl)
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "Failed to parse WaitForPodsReady annotation; falling back to cluster-level configuration")
			return nil, nil
		}
	}
	if cfg == nil {
		return nil, nil
	}
	return cfg.TimeoutSeconds, cfg.RecoveryTimeoutSeconds
}

// determineTimeouts returns the timeout and recovery timeout for the workload.
// It relies first on the per-workload spec, then on the legacy per-workload annotation,
// and finally falls back to the cluster-level configuration.
// It returns ok=false when no workload timeout or cluster configuration is available.
func (r *WorkloadReconciler) determineTimeouts(ctx context.Context, wl *kueue.Workload) (timeout time.Duration, recoveryTimeout *time.Duration, ok bool) {
	workloadTimeoutSeconds, workloadRecoveryTimeoutSeconds := parseWorkloadTimeouts(ctx, wl)
	hasClusterConfig := r.waitForPodsReady != nil

	// Resolve the timeout, preferring the per-workload value over the cluster-level one.
	switch {
	case workloadTimeoutSeconds != nil && *workloadTimeoutSeconds > 0:
		timeout = time.Duration(*workloadTimeoutSeconds) * time.Second
	case hasClusterConfig:
		timeout = r.waitForPodsReady.timeout
	default:
		// No start timeout is configured at either level.
		return 0, nil, false
	}

	// Resolve the recovery timeout with the same per-workload-over-cluster precedence.
	switch {
	case workloadRecoveryTimeoutSeconds != nil && *workloadRecoveryTimeoutSeconds > 0:
		recoveryTimeout = new(time.Duration(*workloadRecoveryTimeoutSeconds) * time.Second)
	case hasClusterConfig:
		recoveryTimeout = r.waitForPodsReady.recoveryTimeout
	}

	return timeout, recoveryTimeout, true
}

// admittedNotReadyWorkload returns the underlying cause and remaining time for
// a workload that is admitted but not yet in PodsReady condition.
//
// If the workload is not admitted, PodsReady is true, or no timeout is configured,
// it returns an empty underlyingCause and zero duration.
func (r *WorkloadReconciler) admittedNotReadyWorkload(ctx context.Context, wl *kueue.Workload) (kueue.EvictionUnderlyingCause, time.Duration) {
	timeout, recoveryTimeout, ok := r.determineTimeouts(ctx, wl)
	if !ok {
		return "", 0
	}
	if !workload.IsAdmitted(wl) {
		// the workload is not admitted so there is no need to time it out
		return "", 0
	}

	podsReadyCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsReady)
	if podsReadyCond != nil && podsReadyCond.Status == metav1.ConditionTrue {
		return "", 0
	}

	admittedAt := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted).LastTransitionTime.Time
	if r.podsScheduledTrackingEnabled() && podsReadyCond != nil && podsReadyCond.Reason == kueue.WorkloadWaitForScheduling {
		return kueue.WorkloadWaitForScheduling, r.remainingUntil(r.schedulingDeadline(wl, admittedAt, timeout))
	}

	switch {
	case podsReadyCond == nil, podsReadyCond.Reason == kueue.WorkloadWaitForStart, podsReadyCond.Reason == kueue.WorkloadPodsReady,
		podsReadyCond.Reason == kueue.WorkloadWaitForScheduling:
		return kueue.WorkloadWaitForStart, r.remainingUntil(admittedAt.Add(timeout))
	case podsReadyCond.Reason == kueue.WorkloadWaitForRecovery && recoveryTimeout != nil:
		// A pod has failed and the workload is waiting for recovery
		elapsedTime := r.clock.Since(podsReadyCond.LastTransitionTime.Time)
		return kueue.WorkloadWaitForRecovery, max(*recoveryTimeout-elapsedTime, 0)
	}
	return "", 0
}

func (r *WorkloadReconciler) schedulingDeadline(wl *kueue.Workload, admittedAt time.Time, timeout time.Duration) time.Time {
	deadline := metav1.NewTime(admittedAt.Add(timeout))
	if r.waitForPodsReady.unscheduledTimeout == nil {
		return deadline.Time
	}
	cur := workload.CurrentPodsScheduledCondition(wl, admittedAt)
	if cur == nil || cur.Status != metav1.ConditionFalse {
		return deadline.Time
	}
	schedulingDeadline := metav1.NewTime(admittedAt.Add(*r.waitForPodsReady.unscheduledTimeout))
	if schedulingDeadline.Before(&deadline) {
		return schedulingDeadline.Time
	}
	return deadline.Time
}

func (r *WorkloadReconciler) remainingUntil(deadline time.Time) time.Duration {
	return max(deadline.Sub(r.clock.Now()), 0)
}

type resourceUpdatesHandler struct {
	r *WorkloadReconciler
}

func (h *resourceUpdatesHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	log := ctrl.LoggerFrom(ctx).WithValues("kind", e.Object.GetObjectKind())
	ctx = ctrl.LoggerInto(ctx, log)
	log.V(5).Info("Create event")
	h.handle(ctx, e.Object, q)
	if lr, isLr := e.Object.(*corev1.LimitRange); isLr {
		h.notifyForLimitRangeSchedulingChange(ctx, nil, lr)
	}
}

func (h *resourceUpdatesHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	log := ctrl.LoggerFrom(ctx).WithValues("kind", e.ObjectNew.GetObjectKind())
	ctx = ctrl.LoggerInto(ctx, log)
	log.V(5).Info("Update event")
	h.handle(ctx, e.ObjectNew, q)
	if oldLr, isLr := e.ObjectOld.(*corev1.LimitRange); isLr {
		if newLr, isNewLr := e.ObjectNew.(*corev1.LimitRange); isNewLr {
			h.notifyForLimitRangeSchedulingChange(ctx, oldLr, newLr)
		}
	}
}

func (h *resourceUpdatesHandler) Delete(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	log := ctrl.LoggerFrom(ctx).WithValues("kind", e.Object.GetObjectKind())
	ctx = ctrl.LoggerInto(ctx, log)
	log.V(5).Info("Delete event")
	h.handle(ctx, e.Object, q)
	if lr, isLr := e.Object.(*corev1.LimitRange); isLr {
		h.notifyForLimitRangeSchedulingChange(ctx, lr, nil)
	}
}

func (h *resourceUpdatesHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// notifyForLimitRangeSchedulingChange requeues the inadmissible workloads of
// the LimitRange's namespace when fields used by resource adjustment or
// admission validation changed. This also records the change for workloads
// currently checked out by the scheduler, so they return to the active queue
// instead of becoming inadmissible based on a stale evaluation.
func (h *resourceUpdatesHandler) notifyForLimitRangeSchedulingChange(ctx context.Context, oldLr, newLr *corev1.LimitRange) {
	if !limitRangeSchedulingFieldsChanged(oldLr, newLr) {
		return
	}
	lr := newLr
	if lr == nil {
		lr = oldLr
	}
	var oldLimits, newLimits []corev1.LimitRangeItem
	if oldLr != nil {
		oldLimits = oldLr.Spec.Limits
	}
	if newLr != nil {
		newLimits = newLr.Spec.Limits
	}
	ctrl.LoggerFrom(ctx).V(3).Info("LimitRange scheduling fields changed",
		"limitRange", klog.KObj(lr),
		"previousLimits", oldLimits, "limits", newLimits)
	h.retryInadmissibleForNamespace(ctx, lr.Namespace)
}

// limitRangeSchedulingFieldsChanged reports whether any LimitRange field used
// to compute effective resources or validate admission changed. A nil
// LimitRange stands for the object not existing (creation or deletion).
func limitRangeSchedulingFieldsChanged(oldLr, newLr *corev1.LimitRange) bool {
	var oldItems, newItems []corev1.LimitRangeItem
	if oldLr != nil {
		oldItems = oldLr.Spec.Limits
	}
	if newLr != nil {
		newItems = newLr.Spec.Limits
	}
	if len(oldItems) != len(newItems) {
		return true
	}
	for i := range oldItems {
		if oldItems[i].Type != newItems[i].Type ||
			!equality.Semantic.DeepEqual(oldItems[i].Max, newItems[i].Max) ||
			!equality.Semantic.DeepEqual(oldItems[i].Min, newItems[i].Min) ||
			!equality.Semantic.DeepEqual(oldItems[i].Default, newItems[i].Default) ||
			!equality.Semantic.DeepEqual(oldItems[i].DefaultRequest, newItems[i].DefaultRequest) ||
			!equality.Semantic.DeepEqual(oldItems[i].MaxLimitRequestRatio, newItems[i].MaxLimitRequestRatio) {
			return true
		}
	}
	return false
}

// retryInadmissibleForNamespace requeues the inadmissible workloads of every
// ClusterQueue that has pending workloads in the given namespace. A workload
// rejected against the previous LimitRange constraints keeps a byte-identical
// spec when only the constraints change, so it has to be retried explicitly.
func (h *resourceUpdatesHandler) retryInadmissibleForNamespace(ctx context.Context, namespace string) {
	log := ctrl.LoggerFrom(ctx)
	lst := kueue.WorkloadList{}
	err := h.r.client.List(ctx, &lst, client.InNamespace(namespace),
		client.MatchingFields{indexer.WorkloadQuotaReservedKey: string(metav1.ConditionFalse)})
	if err != nil {
		log.Error(err, "Could not list pending workloads")
		return
	}
	cqNames := sets.New[kueue.ClusterQueueReference]()
	for i := range lst.Items {
		if cqName, ok := h.r.queues.ClusterQueueForWorkload(&lst.Items[i]); ok {
			cqNames.Insert(cqName)
		}
	}
	if len(cqNames) > 0 {
		qcache.NotifyRetryInadmissible(h.r.queues, cqNames)
	}
}

func (h *resourceUpdatesHandler) handle(ctx context.Context, obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	switch v := obj.(type) {
	case *corev1.LimitRange:
		log := ctrl.LoggerFrom(ctx).WithValues("limitRange", klog.KObj(v))
		ctx = ctrl.LoggerInto(ctx, log)
		h.queueReconcileForPending(ctx, q, nil, client.InNamespace(v.Namespace))
	case *nodev1.RuntimeClass:
		log := ctrl.LoggerFrom(ctx).WithValues("runtimeClass", klog.KObj(v))
		ctx = ctrl.LoggerInto(ctx, log)
		h.queueReconcileForPending(ctx, q, client.MatchingFields{indexer.WorkloadRuntimeClassKey: v.Name})
	default:
		panic(v)
	}
}

// queueReconcileForPending takes the field selectors in fields rather than in opts,
// because each client.MatchingFields option replaces the field selector of the previous one.
func (h *resourceUpdatesHandler) queueReconcileForPending(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request], fields client.MatchingFields, opts ...client.ListOption) {
	log := ctrl.LoggerFrom(ctx)
	lst := kueue.WorkloadList{}
	pendingFields := client.MatchingFields{}
	maps.Copy(pendingFields, fields)
	pendingFields[indexer.WorkloadQuotaReservedKey] = string(metav1.ConditionFalse)
	err := h.r.client.List(ctx, &lst, append(opts, pendingFields)...)
	if err != nil {
		log.Error(err, "Could not list pending workloads")
		return
	}
	log.V(4).Info("Planning queue updates for pending workloads", "count", len(lst.Items))
	for i := range lst.Items {
		wl := &lst.Items[i]
		log := log.WithValues("workload", klog.KObj(wl))
		log.V(5).Info("Processing pending workload after resource update")

		if h.r.needsDRAReconcile(ctx, wl) {
			req := reconcile.Request{
				Name:      wl.Name,
				Namespace: wl.Namespace,
			}
			q.Add(req)
			log.V(5).Info("Queued reconcile for DRA workload due to resource update")
			continue
		}

		if workload.IsAdmissible(wl) {
			if err = h.r.queues.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				log.V(5).Info("Workload was not added to the scheduling queue after resource update", "error", err)
			}
		}
	}
}

type workloadQueueHandler struct {
	r *WorkloadReconciler
}

var _ handler.EventHandler = (*workloadQueueHandler)(nil)

// Create is called in response to a create event.
func (w *workloadQueueHandler) Create(ctx context.Context, ev event.CreateEvent, wq workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if cq, isCq := ev.Object.(*kueue.ClusterQueue); isCq {
		log := ctrl.LoggerFrom(ctx).WithValues("clusterQueue", klog.KObj(cq))
		ctx = ctrl.LoggerInto(ctx, log)
		w.queueReconcileForWorkloadsOfClusterQueue(ctx, cq.Name, wq)
		return
	}
	if lq, isLq := ev.Object.(*kueue.LocalQueue); isLq {
		log := ctrl.LoggerFrom(ctx).WithValues("localQueue", klog.KObj(lq))
		ctx = ctrl.LoggerInto(ctx, log)
		w.queueReconcileForWorkloadsOfLocalQueue(ctx, lq, wq)
	}
}

// Update is called in response to an update event.
func (w *workloadQueueHandler) Update(ctx context.Context, ev event.UpdateEvent, wq workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	oldCq, oldIsCq := ev.ObjectOld.(*kueue.ClusterQueue)
	newCq, newIsCq := ev.ObjectNew.(*kueue.ClusterQueue)
	if oldIsCq && newIsCq {
		log := ctrl.LoggerFrom(ctx).WithValues("clusterQueue", klog.KObj(ev.ObjectNew))
		ctx = ctrl.LoggerInto(ctx, log)
		log.V(5).Info("Workload cluster queue update event")

		if !newCq.DeletionTimestamp.IsZero() ||
			!gocmp.Equal(oldCq.Spec.AdmissionChecksStrategy, newCq.Spec.AdmissionChecksStrategy) ||
			!ptr.Equal(oldCq.Spec.StopPolicy, newCq.Spec.StopPolicy) {
			w.queueReconcileForWorkloadsOfClusterQueue(ctx, newCq.Name, wq)
		}
		return
	}

	oldLq, oldIsLq := ev.ObjectOld.(*kueue.LocalQueue)
	newLq, newIsLq := ev.ObjectNew.(*kueue.LocalQueue)
	if oldIsLq && newIsLq {
		log := ctrl.LoggerFrom(ctx).WithValues("localQueue", klog.KObj(ev.ObjectNew))
		ctx = ctrl.LoggerInto(ctx, log)
		log.V(5).Info("Workload local queue update event")

		if !newLq.DeletionTimestamp.IsZero() || !ptr.Equal(oldLq.Spec.StopPolicy, newLq.Spec.StopPolicy) {
			w.queueReconcileForWorkloadsOfLocalQueue(ctx, newLq, wq)
		}
	}
}

// Delete is called in response to a delete event.
func (w *workloadQueueHandler) Delete(ctx context.Context, ev event.DeleteEvent, wq workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if cq, isCq := ev.Object.(*kueue.ClusterQueue); isCq {
		w.queueReconcileForWorkloadsOfClusterQueue(ctx, cq.Name, wq)
		return
	}
	if lq, isLq := ev.Object.(*kueue.LocalQueue); isLq {
		log := ctrl.LoggerFrom(ctx).WithValues("localQueue", klog.KObj(lq))
		ctx = ctrl.LoggerInto(ctx, log)
		w.queueReconcileForWorkloadsOfLocalQueue(ctx, lq, wq)
	}
}

// Generic is called in response to an event of an unknown type or a synthetic event triggered as a cron or
// external trigger request.
func (w *workloadQueueHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	// nothing to do here
}

func (w *workloadQueueHandler) queueReconcileForWorkloadsOfClusterQueue(ctx context.Context, cqName string, wq workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	log := ctrl.LoggerFrom(ctx)
	lst := kueue.LocalQueueList{}
	err := w.r.client.List(ctx, &lst, client.MatchingFields{indexer.QueueClusterQueueKey: cqName})
	if err != nil {
		log.Error(err, "Could not list LocalQueues of ClusterQueue")
	}
	for _, lq := range lst.Items {
		log := log.WithValues("localQueue", klog.KObj(&lq))
		ctx := ctrl.LoggerInto(ctx, log)
		w.queueReconcileForWorkloadsOfLocalQueue(ctx, &lq, wq)
	}

	// A Workload whose LocalQueue was deleted is only reachable through the
	// ClusterQueue it reserved quota in.
	wlList := kueue.WorkloadList{}
	if err := w.r.client.List(ctx, &wlList, client.MatchingFields{indexer.WorkloadClusterQueueKey: cqName}); err != nil {
		log.Error(err, "Could not list workloads with quota reserved in the cluster queue")
	}
	for _, wl := range wlList.Items {
		wq.Add(reconcile.Request{Name: wl.Name, Namespace: wl.Namespace})
	}
}

func (w *workloadQueueHandler) queueReconcileForWorkloadsOfLocalQueue(ctx context.Context, lq *kueue.LocalQueue, wq workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	log := ctrl.LoggerFrom(ctx)
	lst := kueue.WorkloadList{}
	err := w.r.client.List(ctx, &lst, &client.ListOptions{Namespace: lq.Namespace}, client.MatchingFields{indexer.WorkloadQueueKey: lq.Name})
	if err != nil {
		log.Error(err, "Could not list Workloads of LocalQueue")
	}
	for _, wl := range lst.Items {
		log := log.WithValues("workload", klog.KObj(&wl))
		req := reconcile.Request{
			Name:      wl.Name,
			Namespace: wl.Namespace,
		}
		wq.Add(req)
		log.V(5).Info("Queued reconcile for workload")
	}
}

type draEventHandler struct{}

var _ handler.TypedEventHandler[*kueue.Workload, reconcile.Request] = (*draEventHandler)(nil)

func (h *draEventHandler) Create(ctx context.Context, e event.TypedCreateEvent[*kueue.Workload], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *draEventHandler) Update(ctx context.Context, e event.TypedUpdateEvent[*kueue.Workload], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *draEventHandler) Delete(ctx context.Context, e event.TypedDeleteEvent[*kueue.Workload], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *draEventHandler) Generic(ctx context.Context, e event.TypedGenericEvent[*kueue.Workload], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	reconcileReq := reconcile.Request{
		Name:      e.Object.Name,
		Namespace: e.Object.Namespace,
	}
	q.Add(reconcileReq)
	log := ctrl.LoggerFrom(ctx).WithValues("workload", klog.KObj(e.Object))
	log.V(5).Info("Queued reconcile for DRA workload from event channel")
}

// GetDRAReconcileChannel returns the DRA reconcile channel for connecting to the queue manager.
func (r *WorkloadReconciler) GetDRAReconcileChannel() chan<- event.TypedGenericEvent[*kueue.Workload] {
	return r.draReconcileChannel
}

// resourceClaimTemplateHandler requeues pending Workloads when a ResourceClaimTemplate
// they use is created, so that their DRA charge follows the new template.
type resourceClaimTemplateHandler struct {
	r *WorkloadReconciler
}

var _ handler.EventHandler = (*resourceClaimTemplateHandler)(nil)

func (h *resourceClaimTemplateHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.requeuePendingWorkloadsUsing(ctx, q, e.Object)
}

// Update acts only on a new UID: the spec is immutable, and a relist can report
// a recreated template as an update.
func (h *resourceClaimTemplateHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if e.ObjectOld.GetUID() != e.ObjectNew.GetUID() {
		h.requeuePendingWorkloadsUsing(ctx, q, e.ObjectNew)
	}
}

// Delete does nothing; a recreated template arrives as a Create or an Update.
func (h *resourceClaimTemplateHandler) Delete(_ context.Context, _ event.DeleteEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *resourceClaimTemplateHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// requeuePendingWorkloadsUsing skips Workloads whose Pods exist before admission:
// the resource claim controller does not wait for scheduling gates, so some of
// those Pods can already have claims from the old template.
func (h *resourceClaimTemplateHandler) requeuePendingWorkloadsUsing(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request], tmpl client.Object) {
	log := h.r.logger().WithValues("resourceClaimTemplate", klog.KObj(tmpl))
	lst := kueue.WorkloadList{}
	err := h.r.client.List(ctx, &lst,
		client.InNamespace(tmpl.GetNamespace()),
		client.MatchingFields{
			indexer.WorkloadResourceClaimTemplateKey: tmpl.GetName(),
			indexer.WorkloadQuotaReservedKey:         string(metav1.ConditionFalse),
		},
	)
	if err != nil {
		log.Error(err, "Could not list workloads for ResourceClaimTemplate")
		return
	}
	log.V(4).Info("Found pending workloads that use the ResourceClaimTemplate", "count", len(lst.Items))
	for i := range lst.Items {
		w := &lst.Items[i]
		if workload.OwnedBySinglePod(w) || workload.IsGroupWorkload(w) || workloadslicing.ScaledUp(w) {
			log.V(5).Info("Skipping workload whose Pods exist before admission", "workload", klog.KObj(w))
			continue
		}
		log.V(3).Info("Requeuing workload after its ResourceClaimTemplate was created", "workload", klog.KObj(w))
		q.AddAfter(reconcile.Request{Name: w.Name, Namespace: w.Namespace}, time.Second)
	}
}

type deviceClassHandler struct {
	r *WorkloadReconciler
}

func (h *deviceClassHandler) Create(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.requeuePendingWorkloadsWithClaimTemplates(ctx, q)
	if !features.Enabled(features.KueueDRAIntegrationExtendedResource) {
		return
	}
	dc := e.Object.(*resourcev1.DeviceClass)
	implicitERN := implicitExtendedResourceName(dc)
	h.r.draBackedResources.Add(corev1.ResourceName(implicitERN), dc.Name)
	ern := extendedResourceName(dc)
	if ern != "" {
		h.r.draBackedResources.Add(corev1.ResourceName(ern), dc.Name)
	}
	h.reconcileWorkloads(ctx, q, ern, implicitERN)
}

// Update leaves the implicit extended resource name alone, since it derives from
// the DeviceClass name, which cannot change.
func (h *deviceClassHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
		h.requeuePendingWorkloadsWithClaimTemplates(ctx, q)
	}
	if !features.Enabled(features.KueueDRAIntegrationExtendedResource) {
		return
	}
	oldDC := e.ObjectOld.(*resourcev1.DeviceClass)
	newDC := e.ObjectNew.(*resourcev1.DeviceClass)
	if oldERN := extendedResourceName(oldDC); oldERN != "" {
		h.r.draBackedResources.Remove(corev1.ResourceName(oldERN), oldDC.Name)
	}
	if newERN := extendedResourceName(newDC); newERN != "" {
		h.r.draBackedResources.Add(corev1.ResourceName(newERN), newDC.Name)
	}
	h.reconcileWorkloads(ctx, q, extendedResourceName(oldDC), extendedResourceName(newDC))
}

func (h *deviceClassHandler) Delete(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.requeuePendingWorkloadsWithClaimTemplates(ctx, q)
	if !features.Enabled(features.KueueDRAIntegrationExtendedResource) {
		return
	}
	dc := e.Object.(*resourcev1.DeviceClass)
	implicitERN := implicitExtendedResourceName(dc)
	h.r.draBackedResources.Remove(corev1.ResourceName(implicitERN), dc.Name)
	ern := extendedResourceName(dc)
	if ern != "" {
		h.r.draBackedResources.Remove(corev1.ResourceName(ern), dc.Name)
	}
	h.reconcileWorkloads(ctx, q, ern, implicitERN)
}

func (h *deviceClassHandler) Generic(_ context.Context, _ event.GenericEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

// requeuePendingWorkloadsWithClaimTemplates reconciles the pending Workloads that use ResourceClaimTemplates,
// so that handleDRA checks the DeviceClasses their templates name again.
func (h *deviceClassHandler) requeuePendingWorkloadsWithClaimTemplates(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	log := h.r.logger()
	lst := kueue.WorkloadList{}
	if err := h.r.client.List(ctx, &lst, client.MatchingFields{indexer.WorkloadQuotaReservedKey: string(metav1.ConditionFalse)}); err != nil {
		log.Error(err, "Could not list pending workloads with ResourceClaimTemplates")
		return
	}
	for i := range lst.Items {
		w := &lst.Items[i]
		if !workload.HasResourceClaimTemplates(w) {
			continue
		}
		log.V(3).Info("Requeuing workload with ResourceClaimTemplates due to DeviceClass change", "workload", klog.KObj(w))
		q.AddAfter(reconcile.Request{Name: w.Name, Namespace: w.Namespace}, time.Second)
	}
}

func extendedResourceName(dc *resourcev1.DeviceClass) string {
	if dc.Spec.ExtendedResourceName != nil {
		return *dc.Spec.ExtendedResourceName
	}
	return ""
}

// implicitExtendedResourceName returns the name every DeviceClass can be requested
// by, whether or not it sets spec.extendedResourceName.
func implicitExtendedResourceName(dc *resourcev1.DeviceClass) string {
	return resourcev1.ResourceDeviceClassPrefix + dc.Name
}

func (h *deviceClassHandler) reconcileWorkloads(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request], resourceNames ...string) {
	log := h.r.logger()

	// Requeue only workloads that request the affected extended resources and have
	// not reserved quota yet. A reserved Workload keeps the quota key resolved at
	// reservation time: re-admitting it would need the DeviceClass the scheduler
	// actually allocated from, which we don't watch today (#14563).
	for _, name := range resourceNames {
		if name == "" {
			continue
		}
		lst := kueue.WorkloadList{}
		err := h.r.client.List(ctx, &lst,
			client.MatchingFields{
				indexer.WorkloadExtendedResourceKey: name,
				indexer.WorkloadQuotaReservedKey:    string(metav1.ConditionFalse),
			},
		)
		if err != nil {
			log.Error(err, "Could not list workloads for extended resource", "resource", name)
			continue
		}
		for i := range lst.Items {
			w := &lst.Items[i]
			wlLog := log.WithValues("workload", klog.KObj(w), "resource", name)
			wlLog.V(3).Info("Requeuing workload due to DeviceClass change")
			if !h.r.needsDRAReconcile(ctx, w) && workload.IsAdmissible(w) {
				if err := h.r.queues.AddOrUpdateWorkload(ctx, wlLog, w); err != nil {
					// An admissible Workload fails only while its LocalQueue is missing or stopped, or
					// its ClusterQueue is missing. The queue manager queues it once that queue is added,
					// and the Reconcile requested below records the reason in the Workload status.
					wlLog.V(3).Info("Workload was not added to the scheduling queue after DeviceClass change", "error", err)
				}
			}
			q.AddAfter(reconcile.Request{
				Name:      w.Name,
				Namespace: w.Namespace,
			}, time.Second)
		}
	}

	// LimitRange defaults are absent from the raw Workload resource index.
	// Refresh pending workloads in namespaces whose defaults use an affected resource.
	namespaces, err := h.namespacesWithDefaultedResources(ctx, resourceNames...)
	if err != nil {
		log.Error(err, "Could not list LimitRanges for extended resources", "resources", resourceNames)
		return
	}
	resourceHandler := &resourceUpdatesHandler{r: h.r}
	for namespace := range namespaces {
		resourceHandler.queueReconcileForPending(ctx, q, nil, client.InNamespace(namespace))
	}
}

func (h *deviceClassHandler) namespacesWithDefaultedResources(ctx context.Context, resourceNames ...string) (sets.Set[string], error) {
	limitRanges := corev1.LimitRangeList{}
	if err := h.r.client.List(ctx, &limitRanges,
		client.MatchingFields{indexer.LimitRangeHasContainerOrPodType: "true"}); err != nil {
		return nil, err
	}
	namespaces := sets.New[string]()
	for _, lr := range limitRanges.Items {
		for _, limit := range lr.Spec.Limits {
			if limit.Type != corev1.LimitTypeContainer {
				continue
			}
			for _, name := range resourceNames {
				defaultRequest := limit.DefaultRequest[corev1.ResourceName(name)]
				defaultLimit := limit.Default[corev1.ResourceName(name)]
				if !defaultRequest.IsZero() || !defaultLimit.IsZero() {
					namespaces.Insert(lr.Namespace)
				}
			}
		}
	}
	return namespaces, nil
}

func (r *WorkloadReconciler) resolveUnadmittedQuotaReservedCondition(
	ctx context.Context,
	wl *kueue.Workload,
	lqExists, lqActive bool,
	cq *kueue.ClusterQueue,
) (string, string, error) {
	if features.Enabled(features.UnadmittedWorkloadsObservability) {
		return r.resolveGranularUnadmittedQuotaReservedCondition(ctx, wl, lqExists, lqActive, cq)
	}
	if workload.IsOnHold(wl) {
		return "", "", nil
	}
	if _, message := r.getQueueBlocker(wl, lqExists, lqActive, cq); message != "" {
		return kueue.WorkloadInadmissible, message, nil
	}
	return "", "", nil
}

func (r *WorkloadReconciler) resolveGranularUnadmittedQuotaReservedCondition(
	ctx context.Context,
	wl *kueue.Workload,
	lqExists, lqActive bool,
	cq *kueue.ClusterQueue,
) (string, string, error) {
	cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)

	switch {
	case !workload.IsActive(wl):
		return kueue.WorkloadDeactivated, "The workload is deactivated", nil
	case workload.IsOnHold(wl):
		return cond.Reason, cond.Message, nil
	}

	if reason, message := r.getQueueBlocker(wl, lqExists, lqActive, cq); reason != "" {
		return reason, message, nil
	}

	var admissibilityErr error
	if cq != nil {
		var selector labels.Selector
		var err error
		selector, err = metav1.LabelSelectorAsSelector(cq.Spec.NamespaceSelector)
		if err != nil {
			log := ctrl.LoggerFrom(ctx)
			log.Error(err, "Invalid ClusterQueue NamespaceSelector", "clusterQueue", cq.Name)
			return kueue.WorkloadQuotaReservedReasonMisconfigured, fmt.Sprintf("invalid namespace selector: %v", err), nil
		}
		wlInfo := workload.NewInfoFromClient(ctx, r.client, wl, workload.WithSkipSchedulingHash())
		admissibilityErr = workload.ValidateAdmissibility(ctx, r.client, wlInfo, selector)
		if admissibilityErr != nil && errors.Is(admissibilityErr, workload.ErrInternal) {
			return "", "", admissibilityErr
		}
	}
	switch {
	case admissibilityErr != nil:
		return kueue.WorkloadQuotaReservedReasonMisconfigured, admissibilityErr.Error(), nil //nolint:nilerr // admissibility validation failure does not require retry
	case workload.HasAdmissionGate(wl):
		return kueue.WorkloadAdmissionGated, fmt.Sprintf("Admission is gated by: %s", wl.Annotations[constants.AdmissionGatedByAnnotation]), nil
	}

	if shouldCheckEquivalenceHash(cond) {
		if reason, ok := r.queues.GetNoFitReason(wl); ok {
			return reason, "Bypassed scheduling evaluation because an equivalent workload recently failed", nil
		}
	}

	switch {
	case cond != nil && cond.Reason != "" && schedulerSetReasons.Has(cond.Reason):
		// Preserve scheduler feedback reasons until the next scheduler cycle.
		return cond.Reason, cond.Message, nil
	default:
		// Stamping the condition on creation is gated by UnadmittedWorkloadsExplicitStatus.
		if cond == nil && !features.Enabled(features.UnadmittedWorkloadsExplicitStatus) {
			return "", "", nil
		}
		return kueue.WorkloadQuotaReservedReasonPendingEvaluation, "Workload is pending evaluation in the scheduling queue", nil
	}
}

func (r *WorkloadReconciler) getQueueBlocker(wl *kueue.Workload, lqExists, lqActive bool, cq *kueue.ClusterQueue) (reason string, message string) {
	switch {
	case !lqExists:
		return kueue.WorkloadQuotaReservedReasonMisconfigured, fmt.Sprintf("LocalQueue %s doesn't exist", wl.Spec.QueueName)
	case !lqActive:
		return kueue.WorkloadQuotaReservedReasonSuspended, fmt.Sprintf("LocalQueue %s is inactive", wl.Spec.QueueName)
	case cq == nil:
		cqName, _ := r.queues.ClusterQueueForWorkload(wl)
		return kueue.WorkloadQuotaReservedReasonMisconfigured, fmt.Sprintf("ClusterQueue %s doesn't exist", cqName)
	case !r.cache.ClusterQueueActive(kueue.ClusterQueueReference(cq.Name)):
		return kueue.WorkloadQuotaReservedReasonSuspended, fmt.Sprintf("ClusterQueue %s is inactive", cq.Name)
	default:
		return "", ""
	}
}

// shouldCheckEquivalenceHash returns true if the workload is eligible to be
// checked against the scheduling equivalence cache.
func shouldCheckEquivalenceHash(cond *metav1.Condition) bool {
	if !features.Enabled(features.SchedulingEquivalenceHashing) {
		return false
	}
	// For newly created workloads (cond == nil), checking the equivalence cache
	// on creation is gated by UnadmittedWorkloadsExplicitStatus.
	if cond == nil {
		return features.Enabled(features.UnadmittedWorkloadsExplicitStatus)
	}
	if cond.Reason == "" {
		return true
	}
	// We only query the equivalence cache for workloads that are pending scheduling
	// or transitioning back to the queue (stale states).
	// We explicitly exclude:
	// - Statically blocked states (Misconfigured, AdmissionGated): We want to keep
	//   these blocking reasons visible instead of hiding them behind a bypassed message.
	// - Scheduler diagnostics (WaitingForQuota, etc.): We want to preserve the
	//   detailed resource breakdown messages set by the scheduler.
	//
	// This leaves only:
	// - PendingEvaluation / Pending (legacy): The workload is actively in the queue waiting for scheduler.
	// - Deactivated / Suspended: The workload was blocked but is now transitioning
	//   back to active scheduling (the previous block is resolved, so we check the cache).
	switch cond.Reason {
	case kueue.WorkloadDeactivated,
		kueue.WorkloadQuotaReservedReasonPendingEvaluation,
		kueue.WorkloadQuotaReservedReasonSuspended,
		kueue.WorkloadPending: //nolint:staticcheck // SA1019: legacy reason
		return true
	default:
		return false
	}
}

func (r *WorkloadReconciler) needsDRAReconcile(ctx context.Context, wl *kueue.Workload) bool {
	wi := &workload.Info{Obj: wl}
	// The effective PodSpecs only matter when a DeviceClass backs an extended
	// resource. This runs on every Workload event, so skip building the Info otherwise.
	if features.Enabled(features.KueueDRAIntegration) && features.Enabled(features.KueueDRAIntegrationExtendedResource) &&
		r.draBackedResources != nil && !r.draBackedResources.IsEmpty() {
		wi = workload.NewInfoFromClient(ctx, r.client, wl, workload.WithSkipSchedulingHash())
	}
	return dra.NeedsDRAReconcile(wi, r.draBackedResources)
}

func (r *WorkloadReconciler) getDRADeviceRequests(ctx context.Context, wl *kueue.Workload) ([]workload.DRADeviceRequest, error) {
	return r.getDRADeviceRequestsWithRetryPolicy(ctx, wl, false)
}

func (r *WorkloadReconciler) getDRADeviceRequestsWithRetryPolicy(ctx context.Context, wl *kueue.Workload, retryNotFound bool) ([]workload.DRADeviceRequest, error) {
	if !features.Enabled(features.KueueDRAIntegration) || !workload.HasResourceClaimTemplates(wl) || r.draMapper == nil || r.client == nil {
		return nil, nil
	}
	if wl.Status.Admission == nil || wl.CreationTimestamp.IsZero() {
		return nil, nil
	}
	guarded := &draRestartReader{Client: r.client, before: wl.CreationTimestamp.Time, retryNotFound: retryNotFound}
	sliceCache := dra.NewResourceSliceCache(guarded)
	forPodSet, draRequests, errs := dra.GetResourceRequestsForResourceClaimTemplates(ctx, guarded, sliceCache, r.draMapper, wl, true)
	if guarded.unknown {
		return nil, nil
	}
	if guarded.readErr != nil {
		return nil, guarded.readErr
	}
	if len(errs) > 0 {
		return nil, nil
	}
	granted := workload.ExtractGrantedPodSetCounts(wl)
	for _, assignment := range wl.Status.Admission.PodSetAssignments {
		for name, perPod := range forPodSet[assignment.Name] {
			usage, present := assignment.ResourceUsage[name]
			estimate := resources.AmountFromQuantity(name, perPod).MulInt64(int64(granted[assignment.Name]))
			if !present || assignment.Flavors[name] == "" || estimate.Cmp(resources.AmountFromQuantity(name, usage)) > 0 {
				return nil, nil
			}
		}
	}
	return draRequests, nil
}

// draRestartReader rejects definitely incompatible or timestamp-ambiguous
// template reads. This is a best-effort metric, not a historical snapshot.
type draRestartReader struct {
	client.Client
	before time.Time
	// A changed-reference relist can outrun the independent template informer.
	// Retry its NotFound only during the reservation's bounded recovery window.
	retryNotFound bool
	unknown       bool
	readErr       error
}

func (r *draRestartReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Client.Get(ctx, key, obj, opts...)
	tmpl, isTemplate := obj.(*resourcev1.ResourceClaimTemplate)
	if !isTemplate {
		return err
	}
	if err != nil {
		if (!r.retryNotFound && apierrors.IsNotFound(err)) || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			r.unknown = true
		} else {
			r.readErr = err
		}
		return err
	}
	if tmpl.CreationTimestamp.IsZero() || !tmpl.CreationTimestamp.Time.Before(r.before) {
		if tmpl.CreationTimestamp.Time.Equal(r.before) {
			ctrl.LoggerFrom(ctx).V(3).Info("Skipping historical DRA metric recovery: template and workload have the same creation timestamp", "template", key, "creationTimestamp", r.before)
		}
		r.unknown = true
		return fmt.Errorf("cannot recover historical DRA counts for template %s", key)
	}
	return nil
}
