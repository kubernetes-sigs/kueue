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
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconsts "sigs.k8s.io/kueue/pkg/controller/constants"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	"sigs.k8s.io/kueue/pkg/util/api"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	"sigs.k8s.io/kueue/pkg/util/equality"
	"sigs.k8s.io/kueue/pkg/util/kubeversion"
	utillogging "sigs.k8s.io/kueue/pkg/util/logging"
	utilpriority "sigs.k8s.io/kueue/pkg/util/priority"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/util/slices"
	"sigs.k8s.io/kueue/pkg/util/waitforpodsready"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	FailedToStartFinishedReason = "FailedToStart"
	managedOwnersChainLimit     = 10
	scaleUpProbeExtra           = "scale-up-probe"
)

var (
	ErrCyclicOwnership                = errors.New("cyclic ownership")
	ErrWorkloadOwnerNotFound          = errors.New("workload owner not found")
	ErrManagedOwnersChainLimitReached = errors.New("managed owner chain limit reached")
	ErrNoMatchingWorkloads            = errors.New("no matching workloads")
	ErrExtraWorkloads                 = errors.New("extra workloads")
	ErrPrebuiltWorkloadNotFound       = errors.New("prebuilt workload not found")
)

type WorkloadRetentionPolicy struct {
	AfterDeactivatedByKueue *time.Duration
}

// JobReconciler reconciles a GenericJob object
type JobReconciler struct {
	workloadSlices               *workloadslicing.Manager
	integrationManager           *IntegrationManager
	queues                       *qcache.Manager
	cache                        *schdcache.Cache
	client                       client.Client
	record                       events.EventRecorder
	manageJobsWithoutQueueName   bool
	managedJobsNamespaceSelector labels.Selector
	waitForPodsReady             bool
	waitForPodsReadyConfig       *configapi.WaitForPodsReady
	labelKeysToCopy              sets.Set[string]
	annotationsToCopy            sets.Set[string]
	clock                        clock.Clock
	workloadRetentionPolicy      WorkloadRetentionPolicy
	roleTracker                  *roletracker.RoleTracker
	customLabels                 *metrics.CustomLabels
}

// RoleTracker returns the role tracker for HA logging.
func (r *JobReconciler) RoleTracker() *roletracker.RoleTracker {
	return r.roleTracker
}

// CustomLabels returns the configured custom metric labels for integrations that report their own metric.
func (r *JobReconciler) CustomLabels() *metrics.CustomLabels {
	return r.customLabels
}

// Cache returns the scheduler cache for integrations that look up ClusterQueues.
func (r *JobReconciler) Cache() *schdcache.Cache {
	return r.cache
}

func (r *JobReconciler) podsScheduledTrackingEnabled() bool {
	return waitforpodsready.PodsScheduledTrackingEnabled(r.waitForPodsReadyConfig)
}

type Options struct {
	ManageJobsWithoutQueueName   bool
	ManagedJobsNamespaceSelector labels.Selector
	WaitForPodsReady             bool
	WaitForPodsReadyConfig       *configapi.WaitForPodsReady
	KubeServerVersion            *kubeversion.ServerVersionFetcher
	IntegrationOptions           map[string]any // IntegrationOptions key is "$GROUP/$VERSION, Kind=$KIND".
	EnabledFrameworks            sets.Set[string]
	EnabledExternalFrameworks    sets.Set[string]
	ManagerName                  string
	LabelKeysToCopy              sets.Set[string]
	AnnotationsToCopy            sets.Set[string]
	Queues                       *qcache.Manager
	Cache                        *schdcache.Cache
	Clock                        clock.Clock
	WorkloadRetentionPolicy      WorkloadRetentionPolicy
	RoleTracker                  *roletracker.RoleTracker
	CustomLabels                 *metrics.CustomLabels
	IntegrationManager           *IntegrationManager
	NoopWebhook                  bool
	MaxTimeoutOnWorkload         *metav1.Duration
}

// Option configures the reconciler.
type Option func(*Options)

func ProcessOptions(opts ...Option) Options {
	options := defaultOptions
	for _, opt := range opts {
		opt(&options)
	}
	return options
}

// WithManageJobsWithoutQueueName indicates if the controller should reconcile
// jobs that don't set the queue name annotation.
func WithManageJobsWithoutQueueName(f bool) Option {
	return func(o *Options) {
		o.ManageJobsWithoutQueueName = f
	}
}

// WithManagedJobsNamespaceSelector is used for namespace-based filtering of ManagedJobsWithoutQueueName
func WithManagedJobsNamespaceSelector(ls labels.Selector) Option {
	return func(o *Options) {
		o.ManagedJobsNamespaceSelector = ls
	}
}

// WithWaitForPodsReady indicates if the controller should add the PodsReady
// condition to the workload when the corresponding job has all pods ready
// or succeeded.
func WithWaitForPodsReady(cfg *configapi.WaitForPodsReady) Option {
	return func(o *Options) {
		o.WaitForPodsReady = waitforpodsready.Enabled(cfg)
		o.WaitForPodsReadyConfig = cfg
		if cfg != nil && cfg.MaxTimeoutOnWorkload != nil {
			o.MaxTimeoutOnWorkload = cfg.MaxTimeoutOnWorkload
		}
	}
}

func WithKubeServerVersion(v *kubeversion.ServerVersionFetcher) Option {
	return func(o *Options) {
		o.KubeServerVersion = v
	}
}

// WithEnabledFrameworks adds framework names enabled in the ConfigAPI.
func WithEnabledFrameworks(frameworks []string) Option {
	return func(o *Options) {
		if len(frameworks) == 0 {
			return
		}
		o.EnabledFrameworks = sets.New(frameworks...)
	}
}

// WithEnabledExternalFrameworks adds framework names managed by external controller in the Config API.
func WithEnabledExternalFrameworks(exFrameworks []string) Option {
	return func(o *Options) {
		if len(exFrameworks) == 0 {
			return
		}
		o.EnabledExternalFrameworks = sets.New(exFrameworks...)
	}
}

// WithManagerName adds the kueue's manager name.
func WithManagerName(n string) Option {
	return func(o *Options) {
		o.ManagerName = n
	}
}

// These labels and annotations control how Kueue handles a Workload, so they
// are never copied from the Job or Pod, whose author could otherwise set them.
// The labelKeysToCopy field comment, the Workload concept page and the custom
// metric labels page list these keys by name; keep them in sync.
var (
	nonInheritableLabels = []string{
		kueue.MultiKueueOriginLabel,
		controllerconsts.ConcurrentAdmissionParentLabelKey,
		controllerconsts.JobUIDLabel,
	}
	nonInheritableAnnotations = []string{
		controllerconsts.ComponentWorkloadIndexAnnotation,
		controllerconsts.JobOwnerGVKAnnotation,
		controllerconsts.JobOwnerNameAnnotation,
		controllerconsts.WorkloadAllowedResourceFlavorAnnotation,
		kueue.WorkloadSliceNameAnnotation,
		workloadslicing.WorkloadSliceReplacementFor,
		podconstants.IsGroupWorkloadAnnotationKey,
	}
)

// NonInheritableLabelsIn returns the sorted subset of keys that WithLabelKeysToCopy drops.
func NonInheritableLabelsIn(keys []string) []string {
	return sets.List(sets.New(keys...).Intersection(sets.New(nonInheritableLabels...)))
}

// WithLabelKeysToCopy adds the label keys to copy, except nonInheritableLabels.
func WithLabelKeysToCopy(s sets.Set[string]) Option {
	return func(o *Options) {
		o.LabelKeysToCopy = s.Clone().Delete(nonInheritableLabels...)
	}
}

// WithAnnotationsToCopy adds the annotation keys to copy, except nonInheritableAnnotations.
func WithAnnotationsToCopy(s sets.Set[string]) Option {
	return func(o *Options) {
		o.AnnotationsToCopy = s.Clone().Delete(nonInheritableAnnotations...)
	}
}

// IsReservedAnnotationKey reports whether key is in ReservedAnnotationDomain or a subdomain.
func IsReservedAnnotationKey(key string) bool {
	prefix, _, hasPrefix := strings.Cut(key, "/")
	return hasPrefix && (prefix == controllerconsts.ReservedAnnotationDomain || strings.HasSuffix(prefix, "."+controllerconsts.ReservedAnnotationDomain))
}

// KeysToCopy returns the keys to copy from a job into its Workload.
// CustomMetricLabels and AnnotationKeysToCopy are checked only here.
func KeysToCopy(log logr.Logger, cfg *configapi.Configuration) (labelKeysToCopy, annotationsToCopy sets.Set[string]) {
	labelKeysToCopy = sets.New(cfg.Integrations.LabelKeysToCopy...)
	annotationsToCopy = sets.New[string]()
	if features.Enabled(features.CustomMetricLabels) {
		metricLabels, metricAnnotations := metrics.WorkloadCustomLabelSources(cfg.Metrics.CustomLabels)
		labelKeysToCopy = labelKeysToCopy.Union(metricLabels)
		annotationsToCopy = annotationsToCopy.Union(metricAnnotations)
	}
	// With the gate off, the sets are the ones built before the field existed.
	if !features.Enabled(features.AnnotationKeysToCopy) {
		if len(cfg.Integrations.AnnotationKeysToCopy) > 0 {
			log.V(1).Info("integrations.annotationKeysToCopy is ignored because the AnnotationKeysToCopy feature gate is disabled")
		}
		return labelKeysToCopy, annotationsToCopy
	}
	annotationsToCopy.Insert(cfg.Integrations.AnnotationKeysToCopy...)
	reserved := sets.New[string]()
	for key := range annotationsToCopy {
		if IsReservedAnnotationKey(key) {
			reserved.Insert(key)
		}
	}
	if reserved.Len() > 0 {
		annotationsToCopy = annotationsToCopy.Difference(reserved)
		log.V(1).Info("Annotation keys in the reserved domain are not added to the keys to copy. Kueue's own copy rules for its keys still apply",
			"domain", controllerconsts.ReservedAnnotationDomain, "annotations", sets.List(reserved))
	}
	return labelKeysToCopy, annotationsToCopy
}

// WithQueues adds the queue manager.
func WithQueues(q *qcache.Manager) Option {
	return func(o *Options) {
		o.Queues = q
	}
}

// WithCache adds the cache manager.
func WithCache(c *schdcache.Cache) Option {
	return func(o *Options) {
		o.Cache = c
	}
}

// WithClock sets the clock of the reconciler.
func WithClock(c clock.Clock) Option {
	return func(o *Options) {
		o.Clock = c
	}
}

// WithObjectRetentionPolicies sets DeactivationRetentionPeriod policy.
func WithObjectRetentionPolicies(value *configapi.ObjectRetentionPolicies) Option {
	return func(o *Options) {
		if value != nil && value.Workloads != nil && value.Workloads.AfterDeactivatedByKueue != nil {
			o.WorkloadRetentionPolicy.AfterDeactivatedByKueue = &value.Workloads.AfterDeactivatedByKueue.Duration
		}
	}
}

// WithRoleTracker sets the roleTracker for HA logging.
func WithRoleTracker(tracker *roletracker.RoleTracker) Option {
	return func(o *Options) {
		o.RoleTracker = tracker
	}
}

// WithCustomLabels sets the custom labels for metrics.
func WithCustomLabels(cl *metrics.CustomLabels) Option {
	return func(o *Options) {
		o.CustomLabels = cl
	}
}

// WithIntegrationManager sets the integration manager used by controllers and webhooks.
func WithIntegrationManager(manager *IntegrationManager) Option {
	return func(o *Options) {
		o.IntegrationManager = manager
	}
}

// WithNoopWebhook sets the integration webhook to noopWebhook.
// This is needed when the integration is disabled.
func WithNoopWebhook(noop bool) Option {
	return func(o *Options) {
		o.NoopWebhook = noop
	}
}

var defaultOptions = Options{
	Clock: clock.RealClock{},
}

func NewReconciler(
	client client.Client,
	record events.EventRecorder,
	opts ...Option) *JobReconciler {
	options := ProcessOptions(opts...)
	if options.IntegrationManager == nil {
		options.IntegrationManager = NewIntegrationManager()
	}

	return &JobReconciler{
		workloadSlices: &workloadslicing.Manager{
			Client:       client,
			Clock:        options.Clock,
			Recorder:     record,
			CustomLabels: options.CustomLabels,
			RoleTracker:  options.RoleTracker,
		},
		integrationManager:           options.IntegrationManager,
		queues:                       options.Queues,
		cache:                        options.Cache,
		client:                       client,
		record:                       record,
		manageJobsWithoutQueueName:   options.ManageJobsWithoutQueueName,
		managedJobsNamespaceSelector: options.ManagedJobsNamespaceSelector,
		waitForPodsReady:             options.WaitForPodsReady,
		waitForPodsReadyConfig:       options.WaitForPodsReadyConfig,
		labelKeysToCopy:              options.LabelKeysToCopy,
		annotationsToCopy:            options.AnnotationsToCopy,
		clock:                        options.Clock,
		workloadRetentionPolicy:      options.WorkloadRetentionPolicy,
		roleTracker:                  options.RoleTracker,
		customLabels:                 options.CustomLabels,
	}
}

func (r *JobReconciler) ReconcileGenericJob(ctx context.Context, req ctrl.Request, job GenericJob) (result ctrl.Result, err error) {
	object := job.Object()
	log := ctrl.LoggerFrom(ctx).WithValues("job", req.String(), "gvk", job.GVK())
	ctx = ctrl.LoggerInto(ctx, log)

	defer func() {
		err = r.ignoreUnretryableError(log, err)
		// controller-runtime logs the returned error without the gvk of log.
		err = utillogging.ErrorWithValues(err, "gvk", job.GVK())
	}()

	loadResult, err := r.loadJob(ctx, &req.NamespacedName, job)
	if err != nil {
		return ctrl.Result{}, err
	}

	if jws, implements := job.(JobWithSkip); implements {
		if jws.Skip(ctx) {
			return ctrl.Result{}, nil
		}
	}

	if loadResult.ShouldFinalize {
		if err := r.finalize(ctx, req.NamespacedName, job, loadResult.Found); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if done, result, err := r.reconcileNamespaceSelector(ctx, req.Namespace); done {
		return result, err
	}

	ancestorJob, isTopLevel, err := r.findTopLevelAncestor(ctx, job)
	if err != nil {
		return ctrl.Result{}, err
	}

	if ignore, err := r.shouldIgnoreJobWithoutQueueName(ctx, job, ancestorJob, isTopLevel); ignore || err != nil {
		return ctrl.Result{}, err
	}

	// if this is a non-toplevel job, suspend the job if its ancestor's workload is not found or not admitted,
	// unless SkipChildJobSuspension is enabled, in which case child job lifecycle management is left to the ancestor's controller.
	if !isTopLevel {
		return r.reconcileChildJob(ctx, job, ancestorJob)
	}

	log.V(3).Info("Reconciling Job")

	// Attempt to retrieve an existing workload (if any) for this job.
	wl, err := r.ensureOneWorkload(ctx, job)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Update workload conditions if implemented JobWithCustomWorkloadConditions interface.
	if done, result, err := r.reconcileCustomWorkloadConditions(ctx, job, wl); done {
		return result, err
	}

	if err := r.syncCustomWorkloadActivation(ctx, job, wl); err != nil {
		return ctrl.Result{}, err
	}

	if done, result, err := r.reconcileFinishedWorkload(ctx, job, wl); done {
		return result, err
	}

	// If the workload is pending deletion, suspend the job if needed
	// and drop the finalizer.
	if done, result, err := r.reconcileDeletedWorkload(ctx, job, wl); done {
		return result, err
	}

	if done, result, err := r.reconcileOnHold(ctx, job, wl); done {
		return result, err
	}

	if done, result, err := r.reconcileFinishedJob(ctx, job, wl); done {
		return result, err
	}

	if wl == nil {
		log.V(3).Info("The workload is nil, handle job with no workload")
		if err := r.handleJobWithNoWorkload(ctx, job, object); err != nil {
			return ctrl.Result{}, fmt.Errorf("handling job with no Workload: %w", err)
		}
		return ctrl.Result{}, nil
	}

	// The helpers below require a non-nil wl.
	if done, result, err := r.reconcileReclaimablePods(ctx, job, wl); done {
		return result, err
	}

	if done, result, err := r.reconcilePodsReady(ctx, job, wl); done {
		return result, err
	}

	if done, result, err := r.reconcileEvicted(ctx, job, wl); done {
		return result, err
	}

	if job.IsSuspended() {
		return r.reconcileSuspendedJob(ctx, job, wl)
	}

	if done, result, err := r.reconcileNotAdmittedJob(ctx, job, wl); done {
		return result, err
	}

	// Evict the over-target Pods of a partial-preemption target (reactive downscaling).
	if err := r.reconcilePartialPreemption(ctx, job, wl); err != nil {
		return ctrl.Result{}, err
	}

	// Workload is admitted and job is running, nothing to do. For elastic jobs,
	// pod ungating is handled by the ElasticJobUngater controller.
	log.V(3).Info("Job running with admitted workload, nothing to do")
	return ctrl.Result{}, nil
}

// loadJob loads a job from the Kubernetes cluster and determines
// if it is deleted or should be treated as absent.
func (r *JobReconciler) loadJob(ctx context.Context, key *types.NamespacedName, job GenericJob) (*LoadResult, error) {
	if cJob, isComposable := job.(ComposableJob); isComposable {
		return cJob.Load(ctx, r.client, key)
	}
	obj := job.Object()
	if err := r.client.Get(ctx, *key, obj); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		return NewLoadResult(true, false), nil
	}
	return NewLoadResult(!obj.GetDeletionTimestamp().IsZero(), true), nil
}

// finalize removes finalizers from workloads and the job itself,
// ensuring proper cleanup during object deletion.
func (r *JobReconciler) finalize(ctx context.Context, key types.NamespacedName, job GenericJob, jobFound bool) error {
	if jobFound {
		if err := client.IgnoreNotFound(r.finalizeJob(ctx, job)); err != nil {
			return err
		}
	}
	return r.finalizeWorkloads(ctx, key, job, jobFound)
}

func (r *JobReconciler) reconcileNamespaceSelector(ctx context.Context, namespaceName string) (done bool, result ctrl.Result, err error) {
	log := ctrl.LoggerFrom(ctx)

	ns := corev1.Namespace{}
	if err := r.client.Get(ctx, client.ObjectKey{Name: namespaceName}, &ns); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(3).Info("Namespace not found in cache; requeueing", "namespace", namespaceName)
			return true, ctrl.Result{}, err
		}
		return true, ctrl.Result{}, fmt.Errorf("getting namespace %q for selector check: %w", namespaceName, err)
	}

	if r.managedJobsNamespaceSelector == nil {
		log.V(5).Info("ManagedJobsNamespaceSelector is nil; skipping selector enforcement")
	} else if !r.managedJobsNamespaceSelector.Matches(labels.Set(ns.GetLabels())) {
		log.V(3).Info("Namespace not opted in for Kueue management", "namespace", ns.Name)
		return true, ctrl.Result{}, nil
	}

	return false, ctrl.Result{}, nil
}

func (r *JobReconciler) findTopLevelAncestor(ctx context.Context, job GenericJob) (ancestorJob client.Object, isTopLevel bool, err error) {
	object := job.Object()

	if topLevelJob, ok := job.(TopLevelJob); ok && topLevelJob.IsTopLevel() {
		// Skipping traversal to top-level ancestor job because this is already a top-level job.
		isTopLevel = true
	} else {
		ancestorJob, err = r.integrationManager.FindAncestorJobManagedByKueue(ctx, r.client, object, r.manageJobsWithoutQueueName)
		if err != nil {
			if errors.Is(err, ErrManagedOwnersChainLimitReached) {
				errMsg := fmt.Sprintf("Terminated search for Kueue-managed Job because ancestor depth exceeded limit of %d", managedOwnersChainLimit)
				r.record.Eventf(object, nil, corev1.EventTypeWarning, ReasonJobNestingTooDeep, "JobNestingTooDeep", errMsg)
			}
			return nil, false, err
		}
		isTopLevel = ancestorJob == nil
	}

	return
}

func (r *JobReconciler) shouldIgnoreJobWithoutQueueName(ctx context.Context, job GenericJob, ancestorJob client.Object, isTopLevel bool) (ignore bool, err error) {
	log := ctrl.LoggerFrom(ctx)

	// when manageJobsWithoutQueueName is disabled we only reconcile jobs that either
	// have a queue-name label or have a kueue-managed ancestor that has a queue-name label.
	if !r.manageJobsWithoutQueueName && QueueName(job) == "" {
		if isTopLevel {
			log.V(3).Info("queue-name label is not set, ignoring the job")
			return true, nil
		}
		if QueueNameForObject(ancestorJob) == "" {
			log.V(3).Info("No kueue-managed ancestors have a queue-name label, ignoring the job")
			return true, nil
		}
	}

	// when manageJobsWithoutQueueName is enabled, standalone jobs without queue names
	// are still not managed if they don't match the namespace selector.
	if r.manageJobsWithoutQueueName && QueueName(job) == "" {
		ns := corev1.Namespace{}
		err := r.client.Get(ctx, client.ObjectKey{Name: job.Object().GetNamespace()}, &ns)
		if err != nil {
			return false, fmt.Errorf("getting job namespace: %w", err)
		}
		if !r.managedJobsNamespaceSelector.Matches(labels.Set(ns.GetLabels())) {
			log.V(3).Info("namespace selector does not match, ignoring the job", "namespace", ns.Name)
			return true, nil
		}
	}

	return false, nil
}

func (r *JobReconciler) reconcileChildJob(ctx context.Context, job GenericJob, ancestorJob client.Object) (result ctrl.Result, err error) {
	object := job.Object()

	if shouldSuspend, err := r.shouldSuspendChildJob(ctx, job, ancestorJob); err != nil {
		return ctrl.Result{}, err
	} else if shouldSuspend {
		if err := clientutil.Patch(ctx, r.client, object, func() (bool, error) {
			job.Suspend()
			return true, nil
		}); err != nil {
			return ctrl.Result{}, fmt.Errorf("suspending child job: %w", err)
		}
		r.record.Eventf(object, nil, corev1.EventTypeNormal, ReasonSuspended, "Suspended", "Kueue managed child job suspended")
	}
	return ctrl.Result{}, nil
}

func (r *JobReconciler) reconcileCustomWorkloadConditions(ctx context.Context, job GenericJob, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if jobCond, ok := job.(JobWithCustomWorkloadConditions); wl != nil && ok {
		if conditions, updated := jobCond.CustomWorkloadConditions(wl); updated {
			return true, reconcile.Result{}, workloadpatching.PatchStatus(
				ctx, r.client, wl,
				client.FieldOwner(fmt.Sprintf("%s-%s-controller", constants.KueueName, strings.ToLower(job.GVK().Kind))),
				func(wl *kueue.Workload) (bool, error) {
					for _, cond := range conditions {
						apimeta.SetStatusCondition(&wl.Status.Conditions, cond)
					}
					return true, nil
				})
		}
	}
	return false, ctrl.Result{}, nil
}

func (r *JobReconciler) syncCustomWorkloadActivation(ctx context.Context, job GenericJob, wl *kueue.Workload) error {
	if jobact, ok := job.(JobWithCustomWorkloadActivation); wl != nil && ok {
		active := jobact.IsWorkloadActive()
		if workload.IsActive(wl) != active {
			wl.Spec.Active = new(active)
			if err := r.client.Update(ctx, wl); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *JobReconciler) reconcileFinishedWorkload(ctx context.Context, job GenericJob, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if wl != nil && workload.IsFinished(wl) {
		if err := r.finalizeJob(ctx, job); err != nil {
			return true, ctrl.Result{}, err
		}

		r.record.Eventf(job.Object(), nil, corev1.EventTypeNormal, ReasonFinishedWorkload, "FinishedWorkload",
			"Workload '%s' is declared finished", workload.Key(wl))
		return true, ctrl.Result{}, workload.RemoveFinalizer(ctx, r.client, wl)
	}
	return false, ctrl.Result{}, nil
}

func (r *JobReconciler) reconcileDeletedWorkload(ctx context.Context, job GenericJob, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if wl != nil && !wl.DeletionTimestamp.IsZero() {
		ctrl.LoggerFrom(ctx).V(3).Info("Workload has a deletion timestamp")
		if err := r.stopJob(ctx, job, wl, StopReasonWorkloadDeleted, "Workload is deleted"); err != nil {
			return true, ctrl.Result{}, fmt.Errorf("suspending job with deleted Workload: %w", err)
		}
		return true, ctrl.Result{}, workload.RemoveFinalizer(ctx, r.client, wl)
	}
	return false, ctrl.Result{}, nil
}

func (r *JobReconciler) reconcileOnHold(ctx context.Context, job GenericJob, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if jobOnHold, ok := job.(JobWithOnHold); ok && jobOnHold.IsOnHold() {
		if wl != nil && workload.HasQuotaReservation(wl) {
			err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
				changed := workload.UnsetQuotaReservationWithCondition(
					wl,
					kueue.WorkloadOnHold,
					"Job is on hold",
					r.clock.Now(),
				)
				return changed, nil
			})
			if err != nil {
				return true, ctrl.Result{}, fmt.Errorf("putting workload on hold: %w", err)
			}
			ctrl.LoggerFrom(ctx).V(3).Info("Released quota reservation because the job is on hold", "workload", klog.KObj(wl))
		}
		return true, ctrl.Result{}, nil
	}
	return false, ctrl.Result{}, nil
}

func (r *JobReconciler) reconcileFinishedJob(ctx context.Context, job GenericJob, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if message, success, finished := job.Finished(ctx); finished {
		ctrl.LoggerFrom(ctx).V(3).Info("Job is finished")
		if wl != nil && !workload.IsFinished(wl) {
			reason := kueue.WorkloadFinishedReasonSucceeded
			if !success {
				reason = kueue.WorkloadFinishedReasonFailed
			}
			err := workload.Finish(ctx, r.client, wl, reason, message, r.clock)
			if err != nil && !apierrors.IsNotFound(err) {
				return true, ctrl.Result{}, err
			}
			r.record.Eventf(job.Object(), nil, corev1.EventTypeNormal, ReasonFinishedWorkload, "FinishedWorkload",
				"Workload '%s' is declared finished", workload.Key(wl))
		}

		// Execute job finalization logic
		if err := r.finalizeJob(ctx, job); err != nil {
			return true, ctrl.Result{}, err
		}

		return true, ctrl.Result{}, nil
	}
	return false, ctrl.Result{}, nil
}

func (r *JobReconciler) reconcileReclaimablePods(ctx context.Context, job GenericJob, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	log := ctrl.LoggerFrom(ctx)
	jobRecl, implementsReclaimable := job.(JobWithReclaimablePods)
	// The webhook rejects lowering reclaimablePods while the workload holds quota,
	// which would block the eviction handling below, so skip it for an evicted workload.
	evictedAndHoldingQuota := apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted) && workload.HasQuotaReservation(wl)
	if implementsReclaimable && features.Enabled(features.ReclaimablePods) && !evictedAndHoldingQuota {
		reclPods, err := jobRecl.ReclaimablePods(ctx, r.client)
		if err != nil {
			return true, ctrl.Result{}, fmt.Errorf("getting reclaimable pods: %w", err)
		}
		reclPods = workload.LimitReclaimablePodsToPodSetSizes(wl, reclPods)

		if !workload.ReclaimablePodsAreEqual(reclPods, wl.Status.ReclaimablePods) {
			err = workload.UpdateReclaimablePods(ctx, r.client, wl, reclPods)
			if err != nil {
				return true, ctrl.Result{}, fmt.Errorf("updating Workload %s reclaimable pods: %w", klog.KObj(wl), err)
			}
			log.V(3).Info("updated reclaimable pods")
			return true, ctrl.Result{}, nil
		}
		log.V(5).Info("Reclaimable pods are up-to-date")
	}
	return false, ctrl.Result{}, nil
}

func (r *JobReconciler) reconcilePodsReady(ctx context.Context, job GenericJob, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if r.waitForPodsReady || waitforpodsready.WorkloadLevelWaitForPodsReadyEnabled() {
		ctrl.LoggerFrom(ctx).V(5).Info("Handling a job when waitForPodsReady is enabled")
		updated, err := r.reconcilePodsReadyCondition(ctx, job, wl)
		if err != nil {
			return true, ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if updated {
			return true, ctrl.Result{}, nil
		}
	}
	return false, ctrl.Result{}, nil
}

func (r *JobReconciler) reconcileEvicted(ctx context.Context, job GenericJob, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if evCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted); evCond != nil && evCond.Status == metav1.ConditionTrue {
		log := ctrl.LoggerFrom(ctx)
		log.V(3).Info("Handling a job with evicted condition")
		if err := r.stopJob(ctx, job, wl, StopReasonWorkloadEvicted, evCond.Message); err != nil {
			return true, ctrl.Result{}, err
		}
		if !job.IsActive() {
			log.V(6).Info("The job is no longer active, clear the workloads admission")
			if err := r.clearAdmissionAfterEviction(ctx, job, wl); err != nil {
				return true, ctrl.Result{}, fmt.Errorf("clearing admission: %w", err)
			}
		}
		requeueAfter, err := r.handleWorkloadAfterDeactivatedPolicy(ctx, job, wl)
		return true, ctrl.Result{RequeueAfter: requeueAfter}, err
	}
	return false, ctrl.Result{}, nil
}

func (r *JobReconciler) reconcileSuspendedJob(ctx context.Context, job GenericJob, wl *kueue.Workload) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	wl, err := r.admittedSliceReplacedByProbe(ctx, job, wl)
	if err != nil {
		return ctrl.Result{}, err
	}
	// start the job if the workload has been admitted, and the job is still suspended
	if workload.IsAdmitted(wl) {
		log.V(4).Info("Job admitted, unsuspending")
		if err := r.startJob(ctx, job, job.Object(), wl); err != nil {
			// A composable job may have partially started before returning an error.
			// Finishing its Workload here would release quota while those members are still running.
			_, isComposable := job.(ComposableJob)
			if podset.IsPermanent(err) || (!isComposable && apierrors.IsInvalid(err)) {
				log.Error(err, "Job cannot start because of a permanent error")
				// Mark the workload as finished with failure since the is no point to retry.
				if errUpdateStatus := workload.Finish(ctx, r.client, wl, FailedToStartFinishedReason, err.Error(), r.clock); errUpdateStatus != nil {
					return ctrl.Result{}, fmt.Errorf("finishing Workload %s after permanent start failure: %w", klog.KObj(wl), errUpdateStatus)
				}
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, fmt.Errorf("starting job: %w", err)
		}
		return ctrl.Result{}, nil
	}

	if workload.HasQuotaReservation(wl) {
		r.recordAdmissionCheckUpdate(wl, job)
	}

	if err := r.handleQueueNameChange(ctx, job, wl); err != nil {
		return ctrl.Result{}, err
	}

	log.V(3).Info("Job is suspended and workload not yet admitted by a clusterQueue, nothing to do")
	return ctrl.Result{}, nil
}

// admittedSliceReplacedByProbe returns the admitted slice that wl replaces when wl is a pending scale-up probe.
// Otherwise it returns wl.
// The job reconciler gets the pending probe while the slice it replaces holds the admission.
// A suspended job, for example one whose previous slice was preempted, must start on that admitted slice.
func (r *JobReconciler) admittedSliceReplacedByProbe(ctx context.Context, job GenericJob, wl *kueue.Workload) (*kueue.Workload, error) {
	key := workloadslicing.ReplacementForKey(wl)
	if !WorkloadSliceEnabled(job) || key == nil || workload.HasQuotaReservation(wl) {
		return wl, nil
	}
	active, err := workloadslicing.FindLatestActiveWorkload(ctx, r.client, job.Object(), job.GVK())
	if err != nil {
		return nil, err
	}
	// A slice that is being deleted must not start the job.
	// The job reconciler does not get that slice while the probe is pending.
	// The job starts once the scheduler admits the probe and finishes the slice it replaces.
	if active != nil && workload.Key(active) == *key && workload.IsAdmitted(active) && active.DeletionTimestamp.IsZero() {
		return active, nil
	}
	return wl, nil
}

func (r *JobReconciler) reconcileNotAdmittedJob(ctx context.Context, job GenericJob, wl *kueue.Workload) (done bool, result ctrl.Result, err error) {
	if !workload.IsAdmitted(wl) {
		// The job must be suspended if the workload is not yet admitted,
		// unless this job is workload-slicing enabled. In workload-slicing we rely
		// on pod-scheduling gate(s) to pause workload slice pods during the workload admission process.
		if WorkloadSliceEnabled(job) {
			return true, ctrl.Result{}, nil
		}
		if err := r.stopJob(ctx, job, wl, StopReasonNotAdmitted, "Not admitted by cluster queue"); err != nil {
			return true, ctrl.Result{}, fmt.Errorf("suspending job without Workload admission: %w", err)
		}
		return true, ctrl.Result{}, nil
	}
	return false, ctrl.Result{}, nil
}

// getWorkloads retrieves a list of workloads associated with the specified job.
func (r *JobReconciler) getWorkloads(ctx context.Context, key types.NamespacedName, job GenericJob) ([]kueue.Workload, error) {
	workloads := &kueue.WorkloadList{}

	var err error
	if cJob, isComposable := job.(ComposableJob); isComposable {
		workloads, err = cJob.ListChildWorkloads(ctx, r.client, key)
	} else {
		err = r.client.List(ctx, workloads,
			client.InNamespace(key.Namespace),
			OwnerReferenceIndexFieldMatcher(job.GVK(), key.Name),
		)
	}
	if err != nil {
		return nil, fmt.Errorf("listing child Workloads for job %s: %w", key, err)
	}

	return workloads.Items, nil
}

// finalizeWorkloads removes finalizers from workloads associated with the specified job.
// When jobNotFound is false (job exists but has deletionTimestamp), only workloads that
// themselves have a deletionTimestamp are processed. This avoids a deadlock with Kubernetes
// foreground cascading deletion: the GC sets deletionTimestamp on the workload
// (blockOwnerDeletion=true via SetControllerReference) and waits for it to disappear
// before removing the foregroundDeletion finalizer from the job.
func (r *JobReconciler) finalizeWorkloads(ctx context.Context, key types.NamespacedName, job GenericJob, jobFound bool) error {
	workloads, err := r.getWorkloads(ctx, key, job)
	if err != nil {
		return err
	}
	_, isComposable := job.(ComposableJob)
	for i := range workloads {
		wl := &workloads[i]
		if jobFound && wl.DeletionTimestamp.IsZero() {
			continue
		}
		if isComposable && !jobFound && wl.DeletionTimestamp.IsZero() && !workload.IsFinished(wl) {
			// An empty composable job only means that its member Pods are gone. A
			// live owner managed by Kueue can still recreate those Pods.
			owner, err := r.liveManagedOwner(ctx, wl)
			if err != nil {
				return err
			}
			if owner != nil {
				if err := r.clearAdmissionAfterEviction(ctx, job, wl); err != nil {
					return fmt.Errorf("clearing admission for empty composable job: %w", err)
				}
				continue
			}
		}
		err := workload.FinalizeOrphanedWorkload(ctx, r.client, r.clock, wl, controllerutil.HasControllerReference(wl))
		if client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// liveManagedOwner returns the owner of the Workload that is managed by Kueue
// and is not being deleted, or nil if there is none. Pod owners are skipped.
func (r *JobReconciler) liveManagedOwner(ctx context.Context, wl *kueue.Workload) (client.Object, error) {
	if !wl.DeletionTimestamp.IsZero() {
		return nil, nil
	}

	for i := range wl.OwnerReferences {
		owner := &wl.OwnerReferences[i]
		if owner.Kind == "Pod" && owner.APIVersion == corev1.SchemeGroupVersion.String() {
			continue
		}
		ownerObject := r.integrationManager.GetEmptyOwnerObject(owner)
		if ownerObject == nil {
			continue
		}
		if err := r.client.Get(ctx, client.ObjectKey{Namespace: wl.Namespace, Name: owner.Name}, ownerObject); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		if ownerObject.GetUID() == owner.UID && ownerObject.GetDeletionTimestamp() == nil {
			return ownerObject, nil
		}
	}

	return nil, nil
}

func (r *JobReconciler) clearAdmissionAfterEviction(ctx context.Context, job GenericJob, wl *kueue.Workload) error {
	return workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(wl *kueue.Workload) (bool, error) {
		evCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
		if evCond == nil || evCond.Status != metav1.ConditionTrue {
			return false, nil
		}
		// The requeued condition status is true only for preemption or node failures.
		setRequeued := workload.IsRequeuedOnEviction(evCond.Reason)
		// A pod-owned Workload dies with its pod; requeuing it would recompute an assignment nothing can consume
		// (placement drift). A pod that is still suspended (gated) has nothing placed and Stop leaves it in place.
		// Its Workload must be requeued or both stay stuck.
		if features.Enabled(features.SkipReassignmentForPodOwnedWorkloads) && workload.OwnedBySinglePod(wl) && !job.IsSuspended() {
			setRequeued = false
		}
		if !workload.HasQuotaReservation(wl) {
			// Quota already released. Repair Workloads that an earlier version parked while the pod was still
			// gated. Nothing else flips Requeued back for these eviction reasons.
			// TODO(#16901): remove once v0.19 and v0.20 are out of support.
			reqCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadRequeued)
			if setRequeued && reqCond != nil && reqCond.Status == metav1.ConditionFalse && reqCond.Reason == evCond.Reason {
				return workload.SetRequeuedCondition(wl, evCond.Reason, evCond.Message, true), nil
			}
			return false, nil
		}
		return workload.ReleaseQuotaAfterEviction(wl, evCond, setRequeued, r.clock.Now()), nil
	})
}

func (r *JobReconciler) handleQueueNameChange(ctx context.Context, job GenericJob, wl *kueue.Workload) error {
	if jobWithCustomQueueNameChange, ok := job.(JobWithCustomQueueNameChange); ok {
		return jobWithCustomQueueNameChange.CustomQueueNameChange(ctx, r.client, wl)
	}
	return QueueNameChange(ctx, r.client, job, wl)
}

func QueueNameChange(ctx context.Context, c client.Client, job GenericJob, wl *kueue.Workload) error {
	if queueName := QueueName(job); wl.Spec.QueueName != queueName {
		prevQueueName := wl.Spec.QueueName
		wl.Spec.QueueName = queueName
		if err := c.Update(ctx, wl); err != nil {
			err = fmt.Errorf("updating Workload %s queue name from %q to %q: %w", klog.KObj(wl), prevQueueName, queueName, err)
			return utillogging.ErrorWithValues(err,
				"workload", klog.KObj(wl),
				"previousLocalQueue", klog.KRef(wl.Namespace, string(prevQueueName)),
				"localQueue", klog.KRef(wl.Namespace, string(queueName)))
		}
		ctrl.LoggerFrom(ctx).V(3).Info("Updated Workload queue name",
			"workload", klog.KObj(wl),
			"previousLocalQueue", klog.KRef(wl.Namespace, string(prevQueueName)),
			"localQueue", klog.KRef(wl.Namespace, string(queueName)))
	}
	return nil
}

// updateWorkloadPriorityAndQueueName includes eligible pending queue changes in
// each priority write to prevent admission from observing a split state.
// Lifecycle checks and custom handlers retain control over queue-change eligibility.
func (r *JobReconciler) updateWorkloadPriorityAndQueueName(ctx context.Context, job GenericJob, wls ...*kueue.Workload) error {
	prepareQueueNameChange := func(wl *kueue.Workload) {
		// A reserved workload can still change its WorkloadPriorityClass, but
		// cannot move queues. Do not let an illegal queue change block priority.
		if !job.IsSuspended() || workload.IsAdmitted(wl) || workload.HasQuotaReservation(wl) ||
			workload.IsFinished(wl) || !wl.DeletionTimestamp.IsZero() {
			return
		}
		if jobOnHold, ok := job.(JobWithOnHold); ok && jobOnHold.IsOnHold() {
			return
		}
		if _, _, finished := job.Finished(ctx); finished {
			return
		}
		if custom, ok := job.(JobWithCustomQueueNameChangePreparation); ok {
			custom.PrepareQueueNameChange(wl)
		} else if _, ok := job.(JobWithCustomQueueNameChange); !ok {
			wl.Spec.QueueName = QueueName(job)
		}
	}
	return updateWorkloadPriority(ctx, r.client, r.record, job.Object(), getCustomPriorityClassFuncFromJob(job), prepareQueueNameChange, wls...)
}

func (r *JobReconciler) shouldSuspendChildJob(ctx context.Context, childJob GenericJob, ancestorJob client.Object) (bool, error) {
	if features.Enabled(features.SkipChildJobSuspension) {
		return false, nil
	}
	_, _, finished := childJob.Finished(ctx)
	if !finished && !childJob.IsSuspended() {
		if ancestorNotFinishedWorkload, err := r.getLatestNotFinishedWorkloadForObject(ctx, ancestorJob); err != nil {
			err = fmt.Errorf("getting unfinished Workload for ancestor job %s: %w", klog.KObj(ancestorJob), err)
			// Attach ancestorJob, so that the record that logs the error keeps it as a structured key.
			return false, utillogging.ErrorWithValues(err, "ancestorJob", klog.KObj(ancestorJob))
		} else {
			if ancestorNotFinishedWorkload == nil {
				// With MultiKueue autoscaling, the ancestor can point at a prebuilt slice
				// that it has not adopted (set its owner reference) yet, or at an old
				// slice that a not-yet-adopted slice replaced. Do not suspend the child
				// job while an admitted slice of that slice chain exists.
				admittedSlice, err := r.admittedSliceOfPrebuiltWorkload(ctx, ancestorJob)
				if err != nil {
					err = fmt.Errorf("finding the admitted slice for ancestor job %s: %w", klog.KObj(ancestorJob), err)
					return false, utillogging.ErrorWithValues(err, "ancestorJob", klog.KObj(ancestorJob))
				}
				return admittedSlice == nil, nil
			}
			if workloadslicing.Enabled(childJob.Object()) || workloadslicing.Enabled(ancestorJob) {
				// With workload slicing, during autoscaling-up, there will be two workloads at certain time for workload slice
				// replacement. The old one was finished, the new one is going to be admitted. There is no admitted workload in
				// this case, and we should not suspend the job. As a workaround, check evicted status instead.
				return workload.IsEvicted(ancestorNotFinishedWorkload), nil
			}
			// For none workload slicing, suspend the job if workload not admitted
			return !workload.IsAdmitted(ancestorNotFinishedWorkload), nil
		}
	}
	return false, nil
}

func (r *JobReconciler) shouldHandleDeletionOfDeactivatedWorkload(wl *kueue.Workload) bool {
	return r.workloadRetentionPolicy.AfterDeactivatedByKueue != nil && !workload.IsActive(wl) && workload.IsEvictedDueToDeactivationByKueue(wl)
}

// deactivationRetentionRemaining returns the time left until the retention
// period of a Workload deactivated by Kueue expires.
func (r *JobReconciler) deactivationRetentionRemaining(wl *kueue.Workload) time.Duration {
	evCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted)
	return evCond.LastTransitionTime.Add(*r.workloadRetentionPolicy.AfterDeactivatedByKueue).Sub(r.clock.Now())
}

// objectToDeleteAfterDeactivation returns the object to delete when the
// deactivation retention period of the Workload has expired, or nil if nothing
// can be deleted yet.
func (r *JobReconciler) objectToDeleteAfterDeactivation(ctx context.Context, job GenericJob, wl *kueue.Workload) (client.Object, error) {
	if _, isComposable := job.(ComposableJob); !isComposable {
		return job.Object(), nil
	}
	// The members of a composable job can belong to another object managed by
	// Kueue, such as a StatefulSet or a LeaderWorkerSet, which recreates them
	// when they are deleted. Delete that owner instead.
	owner, err := r.liveManagedOwner(ctx, wl)
	if err != nil {
		return nil, err
	}
	if owner == nil {
		return job.Object(), nil
	}
	// The owner can have other Workloads, such as the other groups of a
	// LeaderWorkerSet. Keep it until all of them were deactivated by Kueue and
	// are past the retention period; the reconcile of the last one to expire
	// deletes the owner. A Workload that is finished or being deleted keeps the
	// owner even if it was deactivated before, because the owner can recreate
	// it, as a DisaggregatedSet does for a slice that finished out of sync.
	var workloads kueue.WorkloadList
	if err := r.client.List(ctx, &workloads,
		client.InNamespace(owner.GetNamespace()),
		client.MatchingFields{coreindexer.OwnerReferenceUID: string(owner.GetUID())},
	); err != nil {
		return nil, fmt.Errorf("listing Workloads owned by %s: %w", klog.KObj(owner), err)
	}
	for i := range workloads.Items {
		ownedWl := &workloads.Items[i]
		if workload.IsFinished(ownedWl) || !ownedWl.DeletionTimestamp.IsZero() ||
			!r.shouldHandleDeletionOfDeactivatedWorkload(ownedWl) || r.deactivationRetentionRemaining(ownedWl) > 0 {
			return nil, nil
		}
	}
	return owner, nil
}

func (r *JobReconciler) handleWorkloadAfterDeactivatedPolicy(ctx context.Context, job GenericJob, wl *kueue.Workload) (time.Duration, error) {
	if !r.shouldHandleDeletionOfDeactivatedWorkload(wl) {
		return 0, nil
	}

	log := ctrl.LoggerFrom(ctx)
	requeueAfter := r.deactivationRetentionRemaining(wl)

	if requeueAfter <= 0 {
		object, err := r.objectToDeleteAfterDeactivation(ctx, job, wl)
		if err != nil {
			return 0, err
		}
		if object == nil {
			log.V(3).Info("Skipping deletion: the Workload owner has a Workload that is finished, being deleted, or not past the deactivation retention period")
			return 0, nil
		}
		gvk, err := apiutil.GVKForObject(object, r.client.Scheme())
		if err != nil {
			return 0, err
		}
		log.V(4).Info(
			"Deleting job: deactivation retention period expired",
			"object", klog.KObj(object),
			"objectKind", gvk.Kind,
			"retention", *r.workloadRetentionPolicy.AfterDeactivatedByKueue,
		)
		// The UID precondition keeps the delete from reaching an object that was
		// recreated with the same name after it was read.
		if err := r.client.Delete(ctx, object,
			client.PropagationPolicy(metav1.DeletePropagationBackground),
			client.Preconditions{UID: new(object.GetUID())},
		); err != nil {
			return 0, client.IgnoreNotFound(err)
		}
		r.record.Eventf(object, nil, corev1.EventTypeNormal, ReasonDeleted, "Deleted",
			"Deleted: deactivation retention period expired")
		if err := r.finalizeJob(ctx, job); err != nil {
			return 0, err
		}
		return 0, nil
	}

	log.V(3).Info("Requeuing job for deletion", "requeueAfter", requeueAfter)
	return requeueAfter, nil
}

func (r *JobReconciler) recordAdmissionCheckUpdate(wl *kueue.Workload, job GenericJob) {
	message := ""
	object := job.Object()
	for _, check := range wl.Status.AdmissionChecks {
		if check.State == kueue.CheckStatePending && check.Message != "" {
			if message != "" {
				message += "; "
			}
			message += string(check.Name) + ": " + check.Message
		}
	}
	if message != "" {
		if cJob, isComposable := job.(ComposableJob); isComposable {
			cJob.ForEach(func(obj runtime.Object) {
				r.record.Eventf(obj, nil, corev1.EventTypeNormal, ReasonUpdatedAdmissionCheck, "UpdatedAdmissionCheck", api.TruncateEventMessage(message))
			})
		} else {
			r.record.Eventf(object, nil, corev1.EventTypeNormal, ReasonUpdatedAdmissionCheck, "UpdatedAdmissionCheck", api.TruncateEventMessage(message))
		}
	}
}

// getLatestNotFinishedWorkloadForObject returns the latest not-finished Workload associated with the given job.
// Returns nil if no such workload is found.
func (r *JobReconciler) getLatestNotFinishedWorkloadForObject(ctx context.Context, jobObj client.Object) (*kueue.Workload, error) {
	gvk, err := apiutil.GVKForObject(jobObj, r.client.Scheme())
	if err != nil {
		return nil, err
	}
	workloads, err := workloadslicing.FindNotFinishedWorkloads(ctx, r.client, jobObj, gvk)
	if err != nil {
		return nil, err
	}

	if len(workloads) == 0 {
		return nil, nil
	}

	return &workloads[len(workloads)-1], nil
}

// FindAncestorJobManagedByKueue traverses controllerRefs to find the top-level ancestor Job managed by Kueue.
// If manageJobsWithoutQueueName is set to false, it returns only Jobs with a queue-name.
// If manageJobsWithoutQueueName is true, it may return a Job even if it doesn't have a queue-name.
//
// Examples:
//
// With manageJobsWithoutQueueName=false:
// Job -> JobSet -> AppWrapper => nil
// Job (queue-name) -> JobSet (queue-name) -> AppWrapper => JobSet
// Job (queue-name) -> JobSet -> AppWrapper (queue-name) => AppWrapper
// Job (queue-name) -> JobSet (queue-name) -> AppWrapper (queue-name) => AppWrapper
// Job -> JobSet (disabled) -> AppWrapper (queue-name) => AppWrapper
//
// With manageJobsWithoutQueueName=true:
// Job -> JobSet -> AppWrapper => AppWrapper
// Job (queue-name) -> JobSet (queue-name) -> AppWrapper => AppWrapper
// Job (queue-name) -> JobSet -> AppWrapper (queue-name) => AppWrapper
// Job (queue-name) -> JobSet (queue-name) -> AppWrapper (queue-name) => AppWrapper
// Job -> JobSet (disabled) -> AppWrapper => AppWrapper
func (m *IntegrationManager) FindAncestorJobManagedByKueue(ctx context.Context, c client.Client, jobObj client.Object, manageJobsWithoutQueueName bool) (client.Object, error) {
	log := ctrl.LoggerFrom(ctx)
	seen := sets.New[types.UID]()
	currentObj := jobObj

	var topLevelJob client.Object
	for {
		if seen.Has(currentObj.GetUID()) {
			err := fmt.Errorf("%w: %s is its own ancestor", ErrCyclicOwnership, klog.KObj(currentObj))
			return nil, utillogging.ErrorWithValues(err, "currentObj", klog.KObj(currentObj))
		}
		seen.Insert(currentObj.GetUID())

		owner := metav1.GetControllerOf(currentObj)
		if owner == nil {
			log.V(5).Info("Stopping ancestor search because owner is not found", "currentObj", klog.KObj(currentObj))
			return topLevelJob, nil
		}

		if !m.isKnownOwner(owner) {
			log.V(5).Info(
				"Stopping ancestor search because owner is not known",
				"currentObj", klog.KObj(currentObj),
				"owner", klog.KRef(jobObj.GetNamespace(), owner.Name),
			)
			return topLevelJob, nil
		}
		parentObj := m.GetEmptyOwnerObject(owner)
		managed := parentObj != nil
		if parentObj == nil {
			parentObj = &metav1.PartialObjectMetadata{
				APIVersion: owner.APIVersion,
				Kind:       owner.Kind,
			}
		}
		if err := c.Get(ctx, client.ObjectKey{Name: owner.Name, Namespace: jobObj.GetNamespace()}, parentObj); err != nil {
			return nil, errors.Join(ErrWorkloadOwnerNotFound, err)
		}
		if parentObj.GetUID() != owner.UID {
			// Stop: owner reference UID does not match the referenced object.
			// Per-hop UID checks catch stale/mismatched refs; same-namespace ownership spoofing is out of scope.
			log.V(3).Info(
				"Stopping ancestor search because owner reference UID does not match the referenced object",
				"currentObj", klog.KObj(currentObj),
				"owner", klog.KRef(jobObj.GetNamespace(), owner.Name),
			)
			return topLevelJob, nil
		}
		if managed && (manageJobsWithoutQueueName || QueueNameForObject(parentObj) != "") {
			topLevelJob = parentObj
		}
		currentObj = parentObj
		if len(seen) > managedOwnersChainLimit {
			return nil, ErrManagedOwnersChainLimitReached
		}
	}
}

// syncWorkloadSliceState applies a priority-class label change and the partial-preemption
// opt-in to the slices a compatible scale decision leaves live. Slice compatibility only
// considers the pod set shape, so these job-level changes arrive here with the old values
// still on the slice.
//
// While a scale-up waits for quota the admitted slice is kept alongside its
// pending replacement and only the replacement is returned, but both are
// ordered against other Workloads during preemption, so updating one alone
// would split the Job's priority. wl is nil when a new slice is to be created.
func (r *JobReconciler) syncWorkloadSliceState(ctx context.Context, job GenericJob, object client.Object, wl *kueue.Workload) error {
	log := ctrl.LoggerFrom(ctx)

	// Quota-reserved rather than admitted: FindLatestActiveWorkload selects on
	// the reservation, and the distinction is what makes the skip below matter.
	retained, err := workloadslicing.FindLatestActiveWorkload(ctx, r.client, object, job.GVK())
	if err != nil {
		return err
	}
	live := []*kueue.Workload{wl}
	if retained != nil && (wl == nil || retained.Name != wl.Name) {
		log.V(4).Info("Workload slice priority applies to the replacement and to the quota-reserved slice it is waiting behind",
			"replacement", klog.KObj(wl), "retained", klog.KObj(retained))
		live = append(live, retained)
	}
	// The quota-reserved/no-priorityClassRef legality check lives in
	// UpdateWorkloadPriority so the ordinary Job and LeaderWorkerSet paths, which
	// reach the shared helper without this caller's filtering, get the same guard.
	if err := r.updateWorkloadPriorityAndQueueName(ctx, job, live...); err != nil {
		return err
	}
	return UpdatePartialPreemptionAnnotation(ctx, r.client, job.Object(), live...)
}

// workloadOwnedBy reports whether the workload is already associated with the
// job object. Regular prebuilt workloads are adopted with a controller
// reference, while composable jobs (pod groups) record plain owner references
// to their members. Check every member of a composable job so that a workload
// owned by a non-first pod is still finalized.
func workloadOwnedBy(wl *kueue.Workload, job GenericJob) bool {
	owned := false
	check := func(obj runtime.Object) {
		object, ok := obj.(metav1.Object)
		if !ok {
			return
		}
		if metav1.IsControlledBy(wl, object) {
			owned = true
			return
		}
		uid := object.GetUID()
		if uid == "" {
			return
		}
		for i := range wl.OwnerReferences {
			if wl.OwnerReferences[i].UID == uid {
				owned = true
				return
			}
		}
	}
	if cj, implements := job.(ComposableJob); implements {
		cj.ForEach(check)
	} else {
		check(job.Object())
	}
	return owned
}

// ensureOneWorkload will query for the single matched workload corresponding to job and return it.
// If there are more than one workload, we should delete the excess ones.
// The returned workload could be nil.
func (r *JobReconciler) ensureOneWorkload(ctx context.Context, job GenericJob) (*kueue.Workload, error) {
	if prebuiltWorkload := PrebuiltWorkloadNameFor(job.Object()); prebuiltWorkload != "" {
		return r.ensurePrebuiltWorkload(ctx, prebuiltWorkload, job)
	}

	// If workload slicing is enabled for this job, use the slice-based processing path.
	if WorkloadSliceEnabled(job) {
		if wl, done, err := r.ensureWorkloadSlices(ctx, job); done {
			return wl, err
		}
	}

	return r.ensureMatchingWorkload(ctx, job)
}

// ensurePrebuiltWorkload adopts the prebuilt Workload wlName for job and returns it.
// It returns nil if the Workload is missing, belongs to another object,
// is finished and not owned by the job, or is not in sync with job.
func (r *JobReconciler) ensurePrebuiltWorkload(ctx context.Context, wlName string, job GenericJob) (*kueue.Workload, error) {
	log := ctrl.LoggerFrom(ctx)
	jobObj := job.Object()

	wl := &kueue.Workload{}
	err := r.client.Get(ctx, types.NamespacedName{Name: wlName, Namespace: jobObj.GetNamespace()}, wl)
	if err != nil {
		return nil, client.IgnoreNotFound(err)
	}

	// Ignore the workload is controlled by another object.
	if controlledBy := metav1.GetControllerOfNoCopy(wl); controlledBy != nil && controlledBy.UID != jobObj.GetUID() {
		log.V(3).Info(
			"Skipping prebuilt Workload controlled by another object",
			"workload", klog.KObj(wl),
			"controlledBy", controlledBy,
		)
		msg := fmt.Sprintf("Prebuilt workload %q is controlled by %s %q and cannot be used by this job. "+
			"Select a different prebuilt workload", klog.KObj(wl), controlledBy.Kind, controlledBy.Name)
		r.record.Eventf(jobObj, nil, corev1.EventTypeWarning, ReasonPrebuiltWorkloadHasAnotherController, "PrebuiltWorkloadRefused",
			api.TruncateEventMessage(msg))
		return nil, nil
	}

	// Do not adopt a prebuilt workload that is already finished. It cannot
	// represent the execution of this job, and adopting it would finalize the
	// job immediately, leaving it running unmanaged and without a quota
	// reservation. A finished workload owned by this job is still
	// returned, so that the job is finalized and the workload finalizer is
	// removed as usual.
	if workload.IsFinished(wl) && !workloadOwnedBy(wl, job) {
		log.V(3).Info(
			"Skipping finished prebuilt Workload",
			"workload", klog.KObj(wl),
		)
		// A finished slice that an admitted slice replaced is not a refusal. The
		// job is pointed at the replacement later, so it gets no warning.
		replacement, err := r.admittedReplacementOfPrebuiltSlice(ctx, jobObj)
		if err != nil {
			return nil, err
		}
		if replacement == nil {
			msg := fmt.Sprintf("Prebuilt workload %q is already finished and cannot be used by this job. "+
				"Select a different prebuilt workload", klog.KObj(wl))
			r.record.Eventf(jobObj, nil, corev1.EventTypeWarning, ReasonPrebuiltWorkloadFinished, "PrebuiltWorkloadRefused",
				api.TruncateEventMessage(msg))
		}
		return nil, nil
	}

	if cj, implements := job.(ComposableJob); implements {
		err = cj.EnsureWorkloadOwnedByAllMembers(ctx, r.client, r.record, wl)
	} else {
		err = EnsurePrebuiltWorkloadOwnership(ctx, r.client, wl, jobObj)
	}
	if err != nil {
		return nil, err
	}

	if workloadslicing.Enabled(jobObj) {
		// TODO(kevin85421): Currently this only handles slices that the scheduler
		// failed to finish after admitting the replacement. More cases may need
		// to be handled in the future.
		if err := workloadslicing.FinishReplacedWorkloadSlices(ctx, r.client, r.clock, wl); err != nil {
			return nil, err
		}

		// Skip the in-sync check for ElasticJob workloads if the workload is a
		// newly scaled-up replacement. This prevents premature removal of remote
		// objects for a Job that has not yet been synced after scale-up.
		if workloadslicing.ScaledUp(wl) {
			log.V(5).Info("WorkloadSlice: skip in-sync check in ensurePrebuiltWorkload")
			return wl, nil
		}

		if features.Enabled(features.MultiKueueRayInTreeAutoscaling) {
			resizePending, err := hasPendingElasticResize(ctx, r.client, job, wl)
			if err != nil {
				return nil, err
			}
			if resizePending {
				log.V(5).Info("WorkloadSlice: skip in-sync check during resize handover")
				return wl, nil
			}
		}
	}

	if inSync, err := r.ensurePrebuiltWorkloadInSync(ctx, wl, job); !inSync || err != nil {
		return nil, err
	}

	return wl, nil
}

// ensureWorkloadSlices ensures the Workload slices for job and returns the current slice.
// It returns done=false when the slices are incompatible with job and the regular path must be used.
func (r *JobReconciler) ensureWorkloadSlices(ctx context.Context, job GenericJob) (*kueue.Workload, bool, error) {
	jobObj := job.Object()

	podSets, err := JobPodSets(ctx, job, r.client)
	if err != nil {
		return nil, true, fmt.Errorf("failed to retrieve pod sets from job: %w", err)
	}

	if err := r.syncCustomAnnotations(ctx, job); err != nil {
		return nil, true, err
	}

	// Workload slices allow modifications only to PodSet.Count.
	// Any other changes will result in the slice being marked as incompatible,
	// and the caller will fall back to ensureMatchingWorkload.
	wl, compatible, err := r.workloadSlices.EnsureWorkloadSlices(ctx, podSets, jobObj, job.GVK())
	if err != nil {
		return nil, true, err
	}
	if !compatible {
		return nil, false, nil
	}

	if err := r.syncWorkloadSliceState(ctx, job, jobObj, wl); err != nil {
		return nil, true, err
	}
	if wl != nil {
		if err := UpdateWaitForPodsReady(ctx, r.client, r.record, jobObj, wl); err != nil {
			return nil, true, err
		}
	}

	return wl, true, nil
}

// syncCustomAnnotations merges the custom annotations of job into its annotations and patches job if they changed.
func (r *JobReconciler) syncCustomAnnotations(ctx context.Context, job GenericJob) error {
	jobWithCustomAnnotations, ok := job.(JobWithCustomAnnotations)
	if !ok {
		return nil
	}

	jobObj := job.Object()
	customAnnotations, err := jobWithCustomAnnotations.GetCustomAnnotations(ctx, r.client)
	if err != nil {
		return fmt.Errorf("failed to get custom annotations based on pod sets from job %s: %w", jobObj.GetName(), err)
	}

	newAnnotations, updated := mergeAnnotations(job, customAnnotations)
	if !updated {
		return nil
	}
	if err := clientutil.Patch(ctx, r.client, jobObj, func() (bool, error) {
		jobObj.SetAnnotations(newAnnotations)
		return true, nil
	}); err != nil {
		return fmt.Errorf("failed to update custom annotations on job %s: %w", jobObj.GetName(), err)
	}

	return nil
}

// ensureMatchingWorkload returns the Workload that matches job, stopping job and deleting
// the Workloads that do not match. The returned Workload could be nil.
func (r *JobReconciler) ensureMatchingWorkload(ctx context.Context, job GenericJob) (*kueue.Workload, error) {
	match, toDelete, err := r.findMatchingWorkloads(ctx, job)
	if err != nil {
		return nil, err
	}

	var toUpdate *kueue.Workload
	if match == nil && len(toDelete) > 0 && job.IsSuspended() && !workload.HasQuotaReservation(toDelete[0]) {
		toUpdate = toDelete[0]
		toDelete = toDelete[1:]
	}

	// If there is no matching workload and the job is running, suspend it.
	if match == nil && !job.IsSuspended() {
		if err := r.stopJobWithoutMatchingWorkload(ctx, job, toDelete); err != nil {
			return nil, err
		}
	}

	// Delete duplicate workload instances.
	if err := r.deleteNotMatchingWorkloads(ctx, job, match, toDelete); err != nil {
		return nil, err
	}

	if toUpdate != nil {
		return r.updateWorkloadToMatchJob(ctx, job, job.Object(), toUpdate)
	}

	if match != nil {
		if err := r.syncMatchingWorkload(ctx, job, match); err != nil {
			return nil, err
		}
	}

	return match, nil
}

// findMatchingWorkloads returns the Workload that matches job and the Workloads to delete.
func (r *JobReconciler) findMatchingWorkloads(ctx context.Context, job GenericJob) (*kueue.Workload, []*kueue.Workload, error) {
	if cj, implements := job.(ComposableJob); implements {
		match, toDelete, err := cj.FindMatchingWorkloads(ctx, r.client, r.record)
		if err != nil {
			return nil, nil, fmt.Errorf("finding matching Workloads for composable job: %w", err)
		}
		return match, toDelete, nil
	}

	match, toDelete, err := FindMatchingWorkloads(ctx, r.client, job)
	if err != nil {
		return nil, nil, fmt.Errorf("finding matching child Workloads: %w", err)
	}

	return match, toDelete, nil
}

// stopJobWithoutMatchingWorkload stops an unfinished job that has no matching Workload,
// restoring its pod templates from toDelete when it holds exactly one Workload.
func (r *JobReconciler) stopJobWithoutMatchingWorkload(ctx context.Context, job GenericJob, toDelete []*kueue.Workload) error {
	if _, _, finished := job.Finished(ctx); finished {
		return nil
	}

	var w *kueue.Workload
	if len(toDelete) == 1 {
		// The job may have been modified and hence the existing workload
		// doesn't match the job anymore. All bets are off if there are more
		// than one workload...
		w = toDelete[0]
	}

	var msg string
	if w == nil {
		msg = "Missing Workload; unable to restore pod templates"
	} else {
		msg = "No matching Workload; restoring pod templates according to existent Workload"
	}

	if err := r.stopJob(ctx, job, w, StopReasonNoMatchingWorkload, msg); err != nil {
		return fmt.Errorf("stopping job with no matching workload: %w", err)
	}

	return nil
}

// deleteNotMatchingWorkloads deletes the Workloads in toDelete and returns ErrNoMatchingWorkloads
// or ErrExtraWorkloads if any of them still existed.
func (r *JobReconciler) deleteNotMatchingWorkloads(
	ctx context.Context,
	job GenericJob,
	match *kueue.Workload,
	toDelete []*kueue.Workload,
) error {
	existedWls := 0
	for _, wl := range toDelete {
		wlKey := workload.Key(wl)
		deleteRequested, err := workload.Delete(ctx, r.client, wl)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting not matching workload: %w", err)
		}
		if deleteRequested {
			existedWls++
			r.record.Eventf(job.Object(), nil, corev1.EventTypeNormal, ReasonDeletedWorkload, "DeletedWorkload",
				"Deleted not matching Workload: %v", wlKey)
		}
	}

	if existedWls == 0 {
		return nil
	}

	if match == nil {
		return fmt.Errorf("%w: deleted %d workloads", ErrNoMatchingWorkloads, len(toDelete))
	}

	return fmt.Errorf("%w: deleted %d workloads", ErrExtraWorkloads, len(toDelete))
}

// syncMatchingWorkload updates match with the current annotations, priority, queue name and
// WaitForPodsReady settings of job.
func (r *JobReconciler) syncMatchingWorkload(ctx context.Context, job GenericJob, match *kueue.Workload) error {
	jobObj := job.Object()

	if err := UpdateAdmissionGatedBy(ctx, r.client, r.record, jobObj, match); err != nil {
		return err
	}

	if err := UpdatePartialPreemptionAnnotation(ctx, r.client, jobObj, match); err != nil {
		return err
	}

	if err := r.updateWorkloadPriorityAndQueueName(ctx, job, match); err != nil {
		return err
	}

	return UpdateWaitForPodsReady(ctx, r.client, r.record, jobObj, match)
}

// UpdateAdmissionGatedBy propagates the AdmissionGatedBy annotation from the job object
// to its associated workload. Emits an event only if the annotation was actually changed
// and the update succeeded.
// The function returnes immediately if the AdmissionGatedBy feature is not enabled.
func UpdateAdmissionGatedBy(ctx context.Context, c client.Client, r events.EventRecorder, obj client.Object, wl *kueue.Workload) error {
	if !features.Enabled(features.AdmissionGatedBy) {
		return nil
	}

	var propagated bool
	if err := clientutil.Patch(ctx, c, wl, func() (bool, error) {
		propagated = PropagateAdmissionGatedByAnnotation(obj, wl)
		return propagated, nil
	}); err != nil {
		return fmt.Errorf("updating the AdmissionGatedBy of existing workload: %w", err)
	}

	if propagated {
		RecordAdmissionGatedByUpdateEvent(r, obj)
	}

	return nil
}

// RecordAdmissionGatedByUpdateEvent records a successful AdmissionGatedBy
// propagation to a workload.
func RecordAdmissionGatedByUpdateEvent(r events.EventRecorder, obj client.Object) {
	r.Eventf(obj, nil,
		corev1.EventTypeNormal, ReasonUpdatedWorkload, ReasonUpdatedWorkload,
		"Updated workload AdmissionGatedBy to %q", obj.GetAnnotations()[constants.AdmissionGatedByAnnotation],
	)
}

// PropagateAdmissionGatedByAnnotation copies the AdmissionGatedBy annotation from the given object to
// workload object but only in memory. It does not persist the changes to the API server.
func PropagateAdmissionGatedByAnnotation(obj client.Object, wl *kueue.Workload) bool {
	if !features.Enabled(features.AdmissionGatedBy) {
		return false
	}

	jobGateValue := ""
	if val, exists := obj.GetAnnotations()[constants.AdmissionGatedByAnnotation]; exists {
		jobGateValue = val
	}

	wlGateValue := ""
	if val, exists := wl.Annotations[constants.AdmissionGatedByAnnotation]; exists {
		wlGateValue = val
	}

	if jobGateValue != wlGateValue {
		if wl.Annotations == nil {
			wl.Annotations = make(map[string]string)
		}
		if jobGateValue == "" {
			delete(wl.Annotations, constants.AdmissionGatedByAnnotation)
		} else {
			wl.Annotations[constants.AdmissionGatedByAnnotation] = jobGateValue
		}
		return true
	}

	return false
}

// UpdateWaitForPodsReady migrates the WaitForPodsReady configuration from the job object
// to its associated workload spec, removing the legacy annotation from the workload.
// It emits an event only when the effective configuration changed; removing a legacy annotation
// that is redundant with the spec is persisted silently.
// The function returns immediately if the WorkloadLevelWaitForPodsReady feature is not enabled.
func UpdateWaitForPodsReady(ctx context.Context, c client.Client, r events.EventRecorder, obj client.Object, wl *kueue.Workload) error {
	if !waitforpodsready.WorkloadLevelWaitForPodsReadyEnabled() {
		return nil
	}

	var event WaitForPodsReadyEvent
	var invalidErr error
	if err := clientutil.Patch(ctx, c, wl, func() (bool, error) {
		var persist bool
		persist, event, invalidErr = SyncWaitForPodsReady(ctx, obj, wl)
		return persist, nil
	}); err != nil {
		return fmt.Errorf("updating the WaitForPodsReady of existing workload: %w", err)
	}

	if event != WaitForPodsReadyEventNone {
		RecordWaitForPodsReadyUpdateEvent(r, obj, wl, event, invalidErr)
	}

	return nil
}

// WaitForPodsReadyEvent is the kind of user-facing change SyncWaitForPodsReady made to a Workload's
// WaitForPodsReady configuration.
type WaitForPodsReadyEvent string

const (
	// WaitForPodsReadyEventNone means no user-facing event should be recorded.
	WaitForPodsReadyEventNone WaitForPodsReadyEvent = ""
	// WaitForPodsReadyEventUpdated means the Workload's WaitForPodsReady spec was set or changed.
	WaitForPodsReadyEventUpdated WaitForPodsReadyEvent = "Updated"
	// WaitForPodsReadyEventCleared means the Workload's WaitForPodsReady configuration was removed.
	WaitForPodsReadyEventCleared WaitForPodsReadyEvent = "Cleared"
	// WaitForPodsReadyEventInvalid means the object's WaitForPodsReady annotation is invalid and was
	// ignored, leaving the Workload's WaitForPodsReady unchanged.
	WaitForPodsReadyEventInvalid WaitForPodsReadyEvent = "Invalid"
)

// SyncWaitForPodsReady migrates the WaitForPodsReady configuration from the given
// object into the workload spec, in memory only; it does not persist the changes to the API server.
// The legacy wait-for-pods-ready annotation is deleted from the workload if present.
// It returns persist=true when the workload must be written back and the kind of event the change
// warrants: WaitForPodsReadyEventUpdated or WaitForPodsReadyEventCleared, WaitForPodsReadyEventInvalid
// when the object's annotation is invalid and was ignored, or WaitForPodsReadyEventNone when the change
// is silent (for example removing an annotation that is redundant with the spec).
// With WaitForPodsReadyEventInvalid, invalidErr says why the annotation was ignored.
func SyncWaitForPodsReady(ctx context.Context, obj client.Object, wl *kueue.Workload) (persist bool, event WaitForPodsReadyEvent, invalidErr error) {
	desiredCfg, err := waitforpodsready.ParseWaitForPodsReady(obj)
	if err != nil {
		ctrl.LoggerFrom(ctx).V(3).Info("Invalid WaitForPodsReady annotation; leaving workload WaitForPodsReady unchanged", "error", err)
		return false, WaitForPodsReadyEventInvalid, err
	}

	// Remove the legacy annotation as the configuration moves to the workload spec.
	_, annotationRemoved := wl.Annotations[controllerconsts.WaitForPodsReadyAnnotation]
	delete(wl.Annotations, controllerconsts.WaitForPodsReadyAnnotation)

	specChanged := !apiequality.Semantic.DeepEqual(wl.Spec.WaitForPodsReady, desiredCfg)
	if specChanged {
		wl.Spec.WaitForPodsReady = desiredCfg
	}

	persist = specChanged || annotationRemoved
	// An event is warranted when the spec gained a value (updated) or the effective configuration
	// was dropped (cleared). Removing an annotation that is redundant with the spec is silent.
	switch {
	case specChanged && wl.Spec.WaitForPodsReady != nil:
		event = WaitForPodsReadyEventUpdated
	case persist && wl.Spec.WaitForPodsReady == nil:
		event = WaitForPodsReadyEventCleared
	}
	return persist, event, nil
}

// RecordWaitForPodsReadyUpdateEvent records the given WaitForPodsReady event on obj, describing the
// resulting workload spec. WaitForPodsReadyEventUpdated implies wl.Spec.WaitForPodsReady is set.
// invalidErr is the reason SyncWaitForPodsReady returned with WaitForPodsReadyEventInvalid.
func RecordWaitForPodsReadyUpdateEvent(r events.EventRecorder, obj client.Object, wl *kueue.Workload, event WaitForPodsReadyEvent, invalidErr error) {
	switch event {
	case WaitForPodsReadyEventInvalid:
		msg := fmt.Sprintf("Ignored invalid WaitForPodsReady annotation: %v", invalidErr)
		r.Eventf(obj, nil, corev1.EventTypeWarning, ReasonInvalidWaitForPodsReady, ReasonInvalidWaitForPodsReady,
			"%s", api.TruncateEventMessage(msg))
	case WaitForPodsReadyEventCleared:
		r.Eventf(obj, nil, corev1.EventTypeNormal, ReasonUpdatedWorkload, ReasonUpdatedWorkload,
			"Cleared workload WaitForPodsReady")
	case WaitForPodsReadyEventUpdated:
		cfg := wl.Spec.WaitForPodsReady
		switch {
		case cfg.TimeoutSeconds != nil && cfg.RecoveryTimeoutSeconds != nil:
			r.Eventf(obj, nil, corev1.EventTypeNormal, ReasonUpdatedWorkload, ReasonUpdatedWorkload,
				"Updated workload spec WaitForPodsReady to timeoutSeconds=%d, recoveryTimeoutSeconds=%d",
				*cfg.TimeoutSeconds, *cfg.RecoveryTimeoutSeconds)
		case cfg.TimeoutSeconds != nil:
			r.Eventf(obj, nil, corev1.EventTypeNormal, ReasonUpdatedWorkload, ReasonUpdatedWorkload,
				"Updated workload spec WaitForPodsReady to timeoutSeconds=%d", *cfg.TimeoutSeconds)
		case cfg.RecoveryTimeoutSeconds != nil:
			r.Eventf(obj, nil, corev1.EventTypeNormal, ReasonUpdatedWorkload, ReasonUpdatedWorkload,
				"Updated workload spec WaitForPodsReady to recoveryTimeoutSeconds=%d", *cfg.RecoveryTimeoutSeconds)
		}
	}
}

// UpdateWorkloadPriority reconciles the priority of each workload that still
// follows the object's kueue.x-k8s.io/priority-class label. Every workload
// passed must belong to obj, since the class is resolved once for the whole set
// rather than per workload, so one batch cannot itself write two different
// values. The resolved value is applied to every eligible workload whose full
// priority state has drifted, so a partial write followed by a class-value
// change converges on retry instead of leaving same-name workloads pinned to a
// stale value. The workloads are written one by one rather than atomically, and
// a class edited once every workload already names it is not re-resolved here.
func UpdateWorkloadPriority(ctx context.Context, c client.Client, r events.EventRecorder, obj client.Object, customPriorityClassFunc func() string, wls ...*kueue.Workload) error {
	return updateWorkloadPriority(ctx, c, r, obj, customPriorityClassFunc, nil, wls...)
}

// updateWorkloadPriority resolves one priority for the batch and repairs stale
// same-class workloads before name-changing ones, preserving a retry marker.
// The optional callback may prepare a queue mutation without an API write; it
// runs only when priority changes, immediately before the combined update.
func updateWorkloadPriority(
	ctx context.Context,
	c client.Client,
	r events.EventRecorder,
	obj client.Object,
	customPriorityClassFunc func() string,
	prepareQueueNameChange func(*kueue.Workload),
	wls ...*kueue.Workload,
) error {
	sameClassName, needsClassChange := classifyWorkloadsForPriorityUpdate(ctrl.LoggerFrom(ctx), WorkloadPriorityClassName(obj), wls)

	// Resolving only when at least one workload needs a transition keeps
	// steady-state reconciles from re-resolving and overwriting the
	// otherwise-mutable priority value.
	if len(needsClassChange) == 0 {
		return nil
	}

	priorityClassRef, priority, err := ExtractPriority(ctx, c, r, obj, needsClassChange[0].Spec.PodSets, customPriorityClassFunc)
	if err != nil {
		return fmt.Errorf("prepare workload priority: %w", err)
	}

	// Apply the resolved ref/value to every eligible workload whose full priority
	// state differs. Same-name workloads with a stale value are repaired before the
	// name-changing ones, so a name mismatch survives as the retry marker if a
	// write in this batch fails.
	targets := make([]*kueue.Workload, 0, len(sameClassName)+len(needsClassChange))
	targets = append(targets, sameClassName...)
	targets = append(targets, needsClassChange...)
	log := ctrl.LoggerFrom(ctx)
	for _, wl := range targets {
		if priorityStateEqual(wl, priorityClassRef, priority) {
			continue
		}
		if workload.HasQuotaReservation(wl) && !hasSameOrEmptyPriorityClass(wl.Spec.PriorityClassRef, priorityClassRef) {
			log.V(4).Info("Leaving a workload that reserved quota on its current priority class, since the transition the owner asks for is immutable while quota is reserved",
				"workload", klog.KObj(wl))
			continue
		}
		wl.Spec.PriorityClassRef = priorityClassRef.DeepCopy()
		wl.Spec.Priority = new(priority)
		if prepareQueueNameChange != nil {
			prepareQueueNameChange(wl)
		}
		if err := c.Update(ctx, wl); err != nil {
			return fmt.Errorf("updating priority of workload %s: %w", klog.KObj(wl), err)
		}
		r.Eventf(obj,
			nil,
			corev1.EventTypeNormal, ReasonUpdatedWorkload,
			"UpdatedWorkload",
			"Updated workload priority class: %v", klog.KObj(wl),
		)
	}
	return nil
}

// classifyWorkloadsForPriorityUpdate splits the workloads this helper may manage
// into those that already carry the object's class name, whose value may still be
// stale, and those whose class name has to transition. The rest are left out: a
// Pod PriorityClass-backed workload does not follow the label at all, and one that
// reserved quota without a priorityClassRef can no longer be given one.
func classifyWorkloadsForPriorityUpdate(log logr.Logger, jobPriorityClassName string, wls []*kueue.Workload) (sameClassName, needsClassChange []*kueue.Workload) {
	for _, wl := range wls {
		if wl == nil {
			continue
		}
		// The API server refuses to add a priorityClassRef once quota is reserved
		// (Workload CEL), so retrying would only fail the reconcile for good. The
		// skip is unconditional, so that even under an empty label a name-changing
		// sibling in the same batch cannot drag this workload into a nil -> ref
		// update; only the log is gated on a non-empty label, to keep ordinary
		// no-class reserved workloads quiet. Keeping the guard here covers the
		// ordinary Job and LeaderWorkerSet paths, which reach the helper directly.
		if workload.HasQuotaReservation(wl) && workload.HasNoPriority(wl) {
			if jobPriorityClassName != "" {
				log.V(4).Info("Leaving a workload that reserved quota with no priority class alone, since one can no longer be added",
					"workload", klog.KObj(wl))
			}
			continue
		}
		if !workload.HasNoPriority(wl) && !workload.IsWorkloadPriorityClass(wl) {
			continue
		}
		if workloadpatching.PriorityClassName(wl) == jobPriorityClassName {
			sameClassName = append(sameClassName, wl)
		} else {
			needsClassChange = append(needsClassChange, wl)
		}
	}
	return sameClassName, needsClassChange
}

// hasSameOrEmptyPriorityClass reports whether cur and ref agree on everything the
// Workload CEL rules freeze while quota is reserved: presence, group and kind, and
// for a Pod PriorityClass the name as well.
func hasSameOrEmptyPriorityClass(cur, ref *kueue.PriorityClassRef) bool {
	if (cur == nil) != (ref == nil) {
		return false
	}
	if cur == nil {
		return true
	}
	if cur.Group != ref.Group || cur.Kind != ref.Kind {
		return false
	}
	if ref.Group == kueue.PodPriorityClassGroup && ref.Kind == kueue.PodPriorityClassKind {
		return cur.Name == ref.Name
	}
	return true
}

// priorityStateEqual reports whether the workload's priority already matches the
// resolved ref and value. It compares the full ref (group, kind, name) and the
// numeric value, so a same-name workload whose value drifted is not mistaken for
// up to date.
func priorityStateEqual(wl *kueue.Workload, ref *kueue.PriorityClassRef, priority int32) bool {
	if wl.Spec.Priority == nil || *wl.Spec.Priority != priority {
		return false
	}
	return apiequality.Semantic.DeepEqual(wl.Spec.PriorityClassRef, ref)
}

func FindMatchingWorkloads(ctx context.Context, c client.Client, job GenericJob) (match *kueue.Workload, toDelete []*kueue.Workload, err error) {
	object := job.Object()
	gvk := job.GVK()

	workloads := &kueue.WorkloadList{}
	if err := c.List(ctx, workloads, client.InNamespace(object.GetNamespace()), OwnerReferenceIndexFieldMatcher(gvk, object.GetName())); err != nil {
		return nil, nil, err
	}

	log := ctrl.LoggerFrom(ctx)
	for i := range workloads.Items {
		w := &workloads.Items[i]
		if owner := metav1.GetControllerOfNoCopy(w); !ownerMatchesJob(owner, gvk, object.GetName()) {
			log.V(5).Info("Skipping workload not controlled by the job", "workload", klog.KObj(w))
			continue
		}
		isEquivalent, err := EquivalentToWorkload(ctx, c, job, w)
		if err != nil {
			return nil, nil, err
		}
		if match == nil && isEquivalent {
			match = w
		} else {
			toDelete = append(toDelete, w)
		}
	}

	return match, toDelete, nil
}

// ownerMatchesJob reports whether owner identifies the job by Kind, APIVersion and name.
func ownerMatchesJob(owner *metav1.OwnerReference, gvk schema.GroupVersionKind, name string) bool {
	return owner != nil &&
		owner.Kind == gvk.Kind &&
		owner.APIVersion == gvk.GroupVersion().String() &&
		owner.Name == name
}

func EnsurePrebuiltWorkloadOwnership(ctx context.Context, c client.Client, wl *kueue.Workload, object client.Object) error {
	if !metav1.IsControlledBy(wl, object) {
		if err := ctrl.SetControllerReference(object, wl, c.Scheme()); err != nil {
			return err
		}

		if errs := content.IsLabelValue(string(object.GetUID())); len(errs) == 0 {
			if wl.Labels == nil {
				wl.Labels = make(map[string]string, 1)
			}
			wl.Labels[controllerconsts.JobUIDLabel] = string(object.GetUID())
		}

		if err := c.Update(ctx, wl); err != nil {
			return err
		}
	}
	return nil
}

// hasPendingElasticResize reports whether the elastic job's pod sets have the
// same keys as its pinned workload slice but at least one count differs.
// For worker-side autoscaling (e.g. the Ray autoscaler resizing the worker copy
// directly), the workload is owned by the manager cluster, so the resize is only
// complete once the manager updates the worker's workload slice to match. Until
// then the count mismatch on a MultiKueue-dispatched copy (identified by the
// origin label) is expected, not out-of-sync. A change that alters the pod set
// structure (different keys) is not a resize and still fails the in-sync check.
func hasPendingElasticResize(ctx context.Context, c client.Client, job GenericJob, wl *kueue.Workload) (bool, error) {
	if job.Object().GetLabels()[kueue.MultiKueueOriginLabel] == "" {
		return false, nil
	}
	jobPodSets, err := JobPodSets(ctx, job, c)
	if err != nil {
		return false, err
	}
	jobCounts := workload.ExtractPodSetCounts(jobPodSets)
	wlCounts := workload.ExtractPodSetCountsFromWorkload(wl)
	if !jobCounts.HasSamePodSetKeys(wlCounts) {
		return false, nil
	}
	return !jobCounts.EqualTo(wlCounts), nil
}

func (r *JobReconciler) ensurePrebuiltWorkloadInSync(ctx context.Context, wl *kueue.Workload, job GenericJob) (bool, error) {
	var (
		equivalent bool
		err        error
	)

	if cj, implements := job.(ComposableJob); implements {
		equivalent, err = cj.EquivalentToWorkload(ctx, r.client, wl)
	} else {
		equivalent, err = EquivalentToWorkload(ctx, r.client, job, wl)
	}

	if !equivalent || err != nil {
		if err != nil {
			return false, err
		}
		// mark the workload as finished
		msg := "The prebuilt workload is out of sync with its user job"
		return false, workload.Finish(ctx, r.client, wl, kueue.WorkloadFinishedReasonOutOfSync, msg, r.clock)
	}
	return true, nil
}

// expectedRunningPodSets gets the expected podsets during the job execution, returns nil if the workload has no reservation or
// the admission does not match.
func expectedRunningPodSets(ctx context.Context, c client.Client, wl *kueue.Workload) []kueue.PodSet {
	if !workload.HasQuotaReservation(wl) {
		return nil
	}
	info, err := getPodSetsInfoFromStatus(ctx, c, wl)
	if err != nil {
		return nil
	}
	infoMap := slices.ToRefMap(info, func(psi *podset.PodSetInfo) kueue.PodSetReference { return psi.Name })
	runningPodSets := wl.Spec.DeepCopy().PodSets
	canBePartiallyAdmitted := workload.CanBePartiallyAdmitted(wl)
	for i := range runningPodSets {
		ps := &runningPodSets[i]
		psi, found := infoMap[ps.Name]
		if !found {
			return nil
		}
		err := podset.Merge(ctrl.LoggerFrom(ctx), &ps.Template.ObjectMeta, &ps.Template.Spec, *psi)
		if err != nil {
			return nil
		}
		// FromAssignment injects this annotation for implicit TAS. Mirror it in
		// the structured request used to compare against the running Job.
		if psi.Annotations[kueue.PodSetUnconstrainedTopologyAnnotation] == "true" {
			if ps.TopologyRequest == nil {
				ps.TopologyRequest = &kueue.PodSetTopologyRequest{}
			}
			ps.TopologyRequest.Unconstrained = new(true)
		}
		if canBePartiallyAdmitted && ps.MinCount != nil {
			// update the expected running count
			ps.Count = psi.Count
		}
	}
	return runningPodSets
}

// EquivalentToWorkload checks if the job corresponds to the workload.
func EquivalentToWorkload(ctx context.Context, c client.Client, job GenericJob, wl *kueue.Workload) (bool, error) {
	owner := metav1.GetControllerOf(wl)
	// A Workload without a controller owner reference cannot belong to this job.
	// The owner index that selects candidates matches any owner reference, not only
	// controller ones, so wl may reach here with no controller owner.
	if owner == nil || !ownerMatchesJob(owner, job.GVK(), job.Object().GetName()) {
		return false, nil
	}

	if features.Enabled(features.FinishOrphanedWorkloads) && owner.UID != job.Object().GetUID() {
		return false, nil
	}

	defaultDuration := int32(-1)
	if ptr.Deref(wl.Spec.MaximumExecutionTimeSeconds, defaultDuration) != ptr.Deref(MaximumExecutionTimeSeconds(job), defaultDuration) {
		return false, nil
	}

	getPodSets, err := JobPodSets(ctx, job, c)
	if err != nil {
		return false, err
	}
	jobPodSets := clearUnusableMinCounts(getPodSets, wl)

	opts := make([]equality.ComparePodSetsOption, 0, 4)
	if workload.IsAdmitted(wl) {
		opts = append(opts, equality.WithIgnoreTolerations())
	}
	// A running Job may have been admitted before RuntimeClassName became part
	// of this comparison. Keep its reservation while Pods may still be running;
	// otherwise an upgrade could finish the Workload and release its quota first.
	if workload.HasQuotaReservation(wl) && (!job.IsSuspended() || job.IsActive()) {
		opts = append(opts, equality.WithIgnoreRuntimeClassName())
	}
	if !features.Enabled(features.TopologyAwareScheduling) || admittedWithoutTAS(wl) {
		opts = append(opts, equality.WithIgnoreTopologyRequest())
	}
	if optJob, ok := job.(JobWithCustomEquivalenceOptions); ok {
		opts = append(opts, optJob.CustomEquivalenceOptions(ctx, c, wl)...)
	}

	if runningPodSets := expectedRunningPodSets(ctx, c, wl); runningPodSets != nil {
		if equality.ComparePodSetSlices(jobPodSets, runningPodSets, opts...) {
			return true, nil
		}
		// If the workload is admitted but the job is suspended, do the check
		// against the non-running info.
		// This might allow some violating jobs to pass equivalency checks, but their
		// workloads would be invalidated in the next sync after unsuspending.
		return job.IsSuspended() && equality.ComparePodSetSlices(jobPodSets, wl.Spec.PodSets, opts...), nil
	}

	return equality.ComparePodSetSlices(jobPodSets, wl.Spec.PodSets, opts...), nil
}

// admittedWithoutTAS reports whether wl was admitted without TAS, for example
// while the TopologyAwareScheduling gate was disabled. Its topology request
// did not affect where its Pods run, so a mismatch must not stop the job.
func admittedWithoutTAS(wl *kueue.Workload) bool {
	return workload.IsAdmitted(wl) && !workload.IsAdmittedByTAS(wl)
}

func (r *JobReconciler) updateWorkloadToMatchJob(ctx context.Context, job GenericJob, object client.Object, wl *kueue.Workload) (*kueue.Workload, error) {
	newWl, err := r.constructWorkload(ctx, job)
	if err != nil {
		return nil, fmt.Errorf("can't construct workload for update: %w", err)
	}
	err = r.prepareWorkload(ctx, job, newWl, wl.Spec.Active)
	if err != nil {
		return nil, fmt.Errorf("can't construct workload for update: %w", err)
	}
	// The priority boost is not derived from the job, so keep the value set on the workload.
	newWl.Spec.PriorityBoost = wl.Spec.PriorityBoost
	wl.Spec = newWl.Spec
	PropagatePartialPreemptionAnnotation(job.Object(), wl)
	if err = r.client.Update(ctx, wl); err != nil {
		return nil, fmt.Errorf("updating existed workload: %w", err)
	}

	r.record.Eventf(object, nil, corev1.EventTypeNormal, ReasonUpdatedWorkload, "UpdatedWorkload",
		"Updated not matching Workload for suspended job: %v", klog.KObj(wl))
	return wl, nil
}

// startJob will unsuspend the job, and also inject the node affinity.
func (r *JobReconciler) startJob(ctx context.Context, job GenericJob, object client.Object, wl *kueue.Workload) error {
	info, err := getPodSetsInfoFromStatus(ctx, r.client, wl)
	if err != nil {
		return err
	}
	if workloadslicing.IsEnabledForProvisioningRequests(wl) {
		if err := deferAdmissionCheckNodeSelectorsToPods(ctx, r.client, wl, info); err != nil {
			return err
		}
	}
	msg := fmt.Sprintf("Admitted by clusterQueue %v", wl.Status.Admission.ClusterQueue)

	log := ctrl.LoggerFrom(ctx)
	if features.Enabled(features.MultiKueue) {
		_, isComposable := job.(ComposableJob)

		if isComposable {
			skip, err := admissioncheck.ShouldSkipLocalExecution(ctx, r.client, wl)
			if err != nil {
				return fmt.Errorf("checking MultiKueue admission check for Workload %s: %w", klog.KObj(wl), err)
			}
			if skip {
				log.V(3).Info("Workload has MultiKueue admission check, skipping local execution", "workload", klog.KObj(wl))
				return nil
			}
		}
	}

	if cj, implements := job.(ComposableJob); implements {
		if err := cj.Run(ctx, r.client, wl, info, r.record, msg); err != nil {
			return err
		}
	} else {
		if err := clientutil.Patch(ctx, r.client, object, func() (bool, error) {
			return true, job.RunWithPodSetsInfo(ctx, r.client, info)
		}); err != nil {
			return err
		}
		r.record.Eventf(object, nil, corev1.EventTypeNormal, ReasonStarted, "Started", msg)
	}

	return nil
}

// deferAdmissionCheckNodeSelectorsToPods keeps request-specific placement out
// of a long-lived elastic job template. A Job template is immutable once
// created, and the API server only allows *adding* nodeSelector keys to a
// gated Pod, never changing an existing one; see ValidatePodUpdate:
// https://github.com/kubernetes/kubernetes/blob/f54c212e3a2f75d674b717a9b29052b20b60aefc/pkg/apis/core/validation/validation.go#L5952-L5954
// If the first ProvisioningRequest's selector were baked into the template,
// every later slice's pods would inherit it and the ElasticJobUngater could
// not retarget them to the new request. So the selectors are added to each
// gated Pod by the ungater instead, while stable selectors supplied by
// ResourceFlavors stay on the template.
func deferAdmissionCheckNodeSelectorsToPods(ctx context.Context, c client.Client, wl *kueue.Workload, info []podset.PodSetInfo) error {
	infoByName := make(map[kueue.PodSetReference]*podset.PodSetInfo, len(info))
	for i := range info {
		infoByName[info[i].Name] = &info[i]
	}
	assignments, err := podSetAssignmentsInSpecOrder(wl)
	if err != nil {
		return err
	}
	baseByName := make(map[kueue.PodSetReference]podset.PodSetInfo, len(assignments))
	for i := range assignments {
		base, err := podset.FromAssignment(ctx, c, &assignments[i], &wl.Spec.PodSets[i])
		if err != nil {
			return err
		}
		baseByName[base.Name] = base
	}
	for _, check := range wl.Status.AdmissionChecks {
		for _, update := range check.PodSetUpdates {
			podSetInfo := infoByName[update.Name]
			if podSetInfo == nil {
				continue
			}
			for key := range update.NodeSelector {
				if stableValue, stable := baseByName[update.Name].NodeSelector[key]; stable {
					podSetInfo.NodeSelector[key] = stableValue
				} else {
					delete(podSetInfo.NodeSelector, key)
				}
			}
		}
	}
	return nil
}

// stopJob will suspend the job, and also restore node affinity, reset job status if needed.
// Returns whether any operation was done to stop the job or an error.
func (r *JobReconciler) stopJob(ctx context.Context, job GenericJob, wl *kueue.Workload, stopReason StopReason, eventMsg string) error {
	object := job.Object()

	info := GetPodSetsInfoFromWorkload(wl)

	if jws, implements := job.(JobWithCustomStop); implements {
		stoppedNow, err := jws.Stop(ctx, r.client, info, stopReason, eventMsg)
		if stoppedNow {
			r.record.Eventf(object, nil, corev1.EventTypeNormal, ReasonStopped, "Stopped", api.TruncateEventMessage(eventMsg))
		}
		return err
	}

	if jws, implements := job.(ComposableJob); implements {
		reason := stopReason
		if stopReason == StopReasonWorkloadEvicted {
			if evCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted); evCond != nil && evCond.Status == metav1.ConditionTrue {
				reason = StopReason(string(StopReasonWorkloadEvicted) + "DueTo" + evCond.Reason)
			}
		}
		stoppedNow, err := jws.Stop(ctx, r.client, info, reason, eventMsg)
		for _, objStoppedNow := range stoppedNow {
			r.record.Eventf(objStoppedNow, nil, corev1.EventTypeNormal, ReasonStopped, "Stopped", api.TruncateEventMessage(eventMsg))
		}
		return err
	}

	if job.IsSuspended() {
		return nil
	}

	if err := clientutil.Patch(ctx, r.client, object, func() (bool, error) {
		job.Suspend()
		if info != nil {
			job.RestorePodSetsInfo(ctx, info)
		}
		return true, nil
	}); err != nil {
		return err
	}

	r.record.Eventf(object, nil, corev1.EventTypeNormal, ReasonStopped, "Stopped", api.TruncateEventMessage(eventMsg))
	return nil
}

func (r *JobReconciler) finalizeJob(ctx context.Context, job GenericJob) error {
	if jwf, implements := job.(JobWithFinalize); implements {
		if err := jwf.Finalize(ctx, r.client); err != nil {
			return err
		}
	}

	return nil
}

// constructWorkload will derive a workload from the corresponding job.
func (r *JobReconciler) constructWorkload(ctx context.Context, job GenericJob) (*kueue.Workload, error) {
	if cj, implements := job.(ComposableJob); implements {
		wl, err := cj.ConstructComposableWorkload(ctx, r.client, r.record, r.labelKeysToCopy, r.annotationsToCopy)
		if err != nil {
			return nil, err
		}
		return wl, nil
	}
	return ConstructWorkload(ctx, r.client, job, r.labelKeysToCopy, r.annotationsToCopy)
}

// newWorkloadName generates a new workload name for the given job, incorporating the job's name, UID,
// and GroupVersionKind (GVK). If workload slicing is enabled, it includes the job's generation
// in the generated workload name.
func newWorkloadName(job GenericJob, probeExtra string) string {
	object := job.Object()
	if WorkloadSliceEnabled(job) {
		// Keep both the job revision and admitted level in probe names to avoid
		// collisions between revisions and successive partial admissions.
		baseExtra := strconv.FormatInt(object.GetGeneration(), 10)
		if provider, ok := job.(ElasticWorkloadNameProvider); ok {
			baseExtra = provider.GetWorkloadNameExtraPart()
		}
		if probeExtra != "" {
			baseExtra += "-" + probeExtra
		}
		return GenerateWorkloadNameWithExtra(object.GetName(), object.GetUID(), job.GVK(), baseExtra)
	}
	return GetWorkloadNameForOwnerWithGVK(object.GetName(), object.GetUID(), job.GVK())
}

func ConstructWorkload(ctx context.Context, c client.Client, job GenericJob, labelKeysToCopy, annotationsToCopy sets.Set[string]) (*kueue.Workload, error) {
	log := ctrl.LoggerFrom(ctx)
	object := job.Object()

	podSets, err := JobPodSets(ctx, job, c)
	if err != nil {
		return nil, err
	}
	extra := ""
	if ElasticPartialScaleUpEnabled(job) {
		extra, err = prepareWorkloadSliceForScaleUp(ctx, c, job, podSets)
		if err != nil {
			return nil, err
		}
	}

	wl := NewWorkload(newWorkloadName(job, extra), object, podSets, labelKeysToCopy, annotationsToCopy)
	if wl.Labels == nil {
		wl.Labels = make(map[string]string)
	}
	jobUID := string(job.Object().GetUID())
	if errs := content.IsLabelValue(jobUID); len(errs) == 0 {
		wl.Labels[controllerconsts.JobUIDLabel] = jobUID
	} else {
		log.V(1).Info("Creating Workload without the job UID label because the UID is not a valid label value",
			"jobUID", jobUID, "validationErrors", errs)
	}

	if err := ctrl.SetControllerReference(object, wl, c.Scheme()); err != nil {
		return nil, err
	}

	return wl, nil
}

func prepareWorkloadSliceForScaleUp(ctx context.Context, c client.Client, job GenericJob, podSets []kueue.PodSet) (string, error) {
	object := job.Object()
	prevWl, err := workloadslicing.FindLatestActiveWorkload(ctx, c, object, job.GVK())
	if err != nil {
		return "", err
	}
	extra := ""
	if prevWl != nil {
		extra = scaleUpProbeExtra
		grantedCounts := workload.ExtractGrantedPodSetCounts(prevWl)
		prevPodSets := slices.ToRefMap(prevWl.Spec.PodSets, func(ps *kueue.PodSet) kueue.PodSetReference {
			return ps.Name
		})
		admitted := int32(0)
		for i := range podSets {
			if prevAdmittedCount, ok := grantedCounts[podSets[i].Name]; ok {
				admitted += prevAdmittedCount
			}
			// Matched by name, not position: predecessor PodSets can be reordered, added,
			// or removed, so index-aligned comparison (including a same-length check) would misfire.
			prevPodSet := prevPodSets[podSets[i].Name]
			if prevPodSet != nil && prevPodSet.Count != podSets[i].Count {
				extra = ""
			}
			// The baseline is copied forward from the matching predecessor's own floor, not
			// recomputed from its live grant, so it keeps tracing back to the chain's
			// origin even once every live predecessor is gone. The scheduler still
			// enforces that a scale-up must grow at least one PodSet, using the
			// predecessor's live grant while it's still around (see getInitialAssignments).
			// Capped at the new Count in case this PodSet shrank while another grew.
			if prevPodSet != nil && prevPodSet.MinCount != nil {
				podSets[i].MinCount = new(min(*prevPodSet.MinCount, podSets[i].Count))
			}
		}
		if extra != "" {
			// The admitted level the probe is issued against. It grows with every partial
			// admission, so successive probes within one scale event get distinct names,
			// while a retry against an unchanged level reuses the same one.
			extra = fmt.Sprintf("%s-%d", extra, admitted)
		}
	}
	return extra, nil
}

// prepareWorkloadSlice adds necessary workload slice annotations.
func prepareWorkloadSlice(ctx context.Context, clnt client.Client, job GenericJob, wl *kueue.Workload) error {
	// Annotate the workload to indicate that elastic-job support is enabled.
	// This annotation makes it possible to distinguish workloads with elastic-job
	// support directly at the workload level, without requiring access to the
	// associated Job object. This is particularly useful in contexts such as the
	// MultiKueue workload controller, where the Job may not be immediately available.
	metav1.SetMetaDataAnnotation(&wl.ObjectMeta, workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue)

	// Lookup existing slice for a given job.
	workloadSlices, err := workloadslicing.FindNotFinishedWorkloads(ctx, clnt, job.Object(), job.GVK())
	if err != nil {
		return fmt.Errorf("failure looking up workload slices: %w", err)
	}

	switch len(workloadSlices) {
	case 0:
		// First workload - set origin name to itself.
		metav1.SetMetaDataAnnotation(&wl.ObjectMeta, kueue.WorkloadSliceNameAnnotation, wl.Name)
		return nil
	case 1:
		// Scale-up event - link to old slice and carry origin name.
		oldSlice := workloadSlices[0]
		metav1.SetMetaDataAnnotation(&wl.ObjectMeta, workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(&oldSlice)))
		originName := oldSlice.Annotations[kueue.WorkloadSliceNameAnnotation]
		if originName == "" {
			originName = oldSlice.Name
		}
		metav1.SetMetaDataAnnotation(&wl.ObjectMeta, kueue.WorkloadSliceNameAnnotation, originName)
		return nil
	default:
		// Any other slices length is invalid. I.E, we expect to have at most 1 "current/old" workload slice.
		// Failing here, would trigger job re-processing, and hopefully giving a chance to clear up (preempt/deactivate)
		// old slice.
		return fmt.Errorf("unexpected workload-slices count: %d", len(workloadSlices))
	}
}

func getCustomPriorityClassFuncFromJob(job GenericJob) func() string {
	if jobWithPriorityClass, isImplemented := job.(JobWithPriorityClass); isImplemented {
		return jobWithPriorityClass.PriorityClass
	}
	return nil
}

func PrepareWorkloadPriority(ctx context.Context, c client.Client, r events.EventRecorder, obj client.Object, wl *kueue.Workload, customPriorityClassFunc func() string) error {
	priorityClassRef, priority, err := ExtractPriority(ctx, c, r, obj, wl.Spec.PodSets, customPriorityClassFunc)
	if err != nil {
		return err
	}

	wl.Spec.PriorityClassRef = priorityClassRef
	wl.Spec.Priority = &priority

	return nil
}

// prepareWorkload adds the priority information for the constructed workload and
// the AdmissionGatedBy annotation when the feature is on.
// active is used to set the active field of the workload. If active is nil, the workload will be set to active by default.
// for the existing workload, the original active status should be retained.
func (r *JobReconciler) prepareWorkload(ctx context.Context, job GenericJob, wl *kueue.Workload, active *bool) error {
	if features.Enabled(features.AdmissionGatedBy) {
		PropagateAdmissionGatedByAnnotation(job.Object(), wl)
	}

	if err := PrepareWorkloadPriority(ctx, r.client, r.record, job.Object(), wl, getCustomPriorityClassFuncFromJob(job)); err != nil {
		return err
	}

	PropagatePartialPreemptionAnnotation(job.Object(), wl)

	// Elastic jobs only get their elastic annotation in prepareWorkloadSlice, so it must run before
	// clearUnusableMinCounts: MinCountsUsable recognizes elastic workloads by that annotation and
	// would otherwise drop the minCounts of elastic partial scale-up workloads before the annotation
	// exists to protect them.
	workloadSliceEnabled := WorkloadSliceEnabled(job)
	if workloadSliceEnabled {
		if err := prepareWorkloadSlice(ctx, r.client, job, wl); err != nil {
			return err
		}
	}

	wl.Spec.PodSets = clearUnusableMinCounts(wl.Spec.PodSets, wl)

	if !workloadSliceEnabled {
		wl.Spec.Active = active
	}
	return nil
}

// ExtractPriority resolves the priority the Workload should carry: from the
// WorkloadPriorityClass the kueue.x-k8s.io/priority-class label names, and
// otherwise from the scheduling.k8s.io PriorityClass the job names, either
// through the integration's own accessor or through the first PodSet template
// that sets one.
//
// A named class that does not exist is reported as a Warning event on the
// object, here rather than from the error, which the callers aggregate and can
// drop. Only a lookup a name sent us on reports, since that is the only case
// where the missing class is known to be the one the object asked for rather
// than a guess: an empty name resolves the cluster default, which names no
// class, and a NotFound raised anywhere else keeps its existing handling.
//
// The event does not stand in for the error, which is returned unchanged, so
// the reconcile still fails and no Workload is created or updated. A later
// reconciliation succeeds once the class exists.
func ExtractPriority(
	ctx context.Context,
	c client.Client,
	r events.EventRecorder,
	obj client.Object,
	podSets []kueue.PodSet,
	customPriorityClassFunc func() string,
) (*kueue.PriorityClassRef, int32, error) {
	if workloadPriorityClass := WorkloadPriorityClassName(obj); len(workloadPriorityClass) > 0 {
		ref, priority, err := utilpriority.GetPriorityFromWorkloadPriorityClass(ctx, c, workloadPriorityClass)
		if apierrors.IsNotFound(err) {
			r.Eventf(obj, nil, corev1.EventTypeWarning, ReasonWorkloadPriorityClassNotFound,
				"WorkloadPriorityClassNotFound", "WorkloadPriorityClass %q not found", workloadPriorityClass)
		}
		return ref, priority, err
	}

	priorityClassName := resolvePriorityClassName(podSets, customPriorityClassFunc)
	// A name the integration's accessor returns may appear in no Pod template, and
	// even a name from a Pod template is only refused by the API server once a Pod
	// is created, which a suspended job never does, so this lookup is where a
	// missing class has to be noticed.
	ref, priority, err := utilpriority.GetPriorityFromPriorityClass(ctx, c, priorityClassName)
	// An empty name resolved the cluster default instead, so there is no class
	// the object asked for that a message could name.
	if len(priorityClassName) > 0 && apierrors.IsNotFound(err) {
		r.Eventf(obj, nil, corev1.EventTypeWarning, ReasonPriorityClassNotFound,
			"PriorityClassNotFound", "PriorityClass %q not found", priorityClassName)
	}
	return ref, priority, err
}

// resolvePriorityClassName returns the PriorityClass name the object asks for.
// The integration's own accessor wins over the PodSets, and can name a class
// that no Pod template carries: MPIJob and the Kubeflow jobs read
// .spec.runPolicy.schedulingPolicy.priorityClass ahead of their replica
// templates.
func resolvePriorityClassName(podSets []kueue.PodSet, customPriorityClassFunc func() string) string {
	if customPriorityClassFunc != nil {
		return customPriorityClassFunc()
	}
	return extractPriorityFromPodSets(podSets)
}

func extractPriorityFromPodSets(podSets []kueue.PodSet) string {
	for _, podSet := range podSets {
		if len(podSet.Template.Spec.PriorityClassName) > 0 {
			return podSet.Template.Spec.PriorityClassName
		}
	}
	return ""
}

// getPodSetsInfoFromStatus extracts podSetsInfo from workload status, based on
// admission, and admission checks.
func getPodSetsInfoFromStatus(ctx context.Context, c client.Client, w *kueue.Workload) ([]podset.PodSetInfo, error) {
	if len(w.Status.Admission.PodSetAssignments) == 0 {
		return nil, nil
	}

	assignments, err := podSetAssignmentsInSpecOrder(w)
	if err != nil {
		return nil, err
	}
	podSetsInfo := make([]podset.PodSetInfo, len(assignments))

	for i, psAssignment := range assignments {
		info, err := podset.FromAssignment(ctx, c, &psAssignment, &w.Spec.PodSets[i])
		if err != nil {
			return nil, err
		}
		info.Annotations[kueue.WorkloadAnnotation] = w.Name
		if workloadslicing.IsElasticWorkload(w) {
			info.Annotations[kueue.WorkloadSliceNameAnnotation] = workloadslicing.SliceName(w)
		}

		info.Labels[constants.PodSetLabel] = string(psAssignment.Name)

		if _, exists := w.Labels[kueue.MultiKueueOriginLabel]; exists {
			info.Labels[kueue.MultiKueueWorkerWorkloadPodLabel] = kueue.MultiKueueWorkerWorkloadPodValue
		}

		assignQueueLabels(ctx, info.Labels, w)

		for _, admissionCheck := range w.Status.AdmissionChecks {
			for _, podSetUpdate := range admissionCheck.PodSetUpdates {
				if podSetUpdate.Name == info.Name {
					if err := info.Merge(podset.FromUpdate(&podSetUpdate)); err != nil {
						return nil, fmt.Errorf("in admission check %q: %w", admissionCheck.Name, err)
					}
					break
				}
			}
		}
		addCapacityBufferGate(&info)
		podSetsInfo[i] = info
	}
	return podSetsInfo, nil
}

// The CapacityBuffer check cannot set scheduling gates through PodSetUpdate,
// so it marks the PodSet with an annotation instead. The gate lets the
// CapacityBuffer keep the capacity until all the Pods of the PodSet exist.
func addCapacityBufferGate(info *podset.PodSetInfo) {
	if !features.Enabled(features.CapacityBufferACC) {
		return
	}
	if info.Annotations[kueuealpha.CapacityBufferGatedAnnotation] != "true" {
		return
	}
	info.SchedulingGates = append(info.SchedulingGates, corev1.PodSchedulingGate{Name: kueuealpha.CapacityBufferSchedulingGate})
}

// podSetAssignmentsInSpecOrder reorders the admission, which lists the members
// of a PodSet group together, into the spec order in which integrations apply
// PodSet info.
func podSetAssignmentsInSpecOrder(wl *kueue.Workload) ([]kueue.PodSetAssignment, error) {
	byName := slices.ToRefMap(wl.Status.Admission.PodSetAssignments, func(psa *kueue.PodSetAssignment) kueue.PodSetReference { return psa.Name })
	ordered := make([]kueue.PodSetAssignment, len(wl.Spec.PodSets))
	for i := range wl.Spec.PodSets {
		psa, found := byName[wl.Spec.PodSets[i].Name]
		if !found {
			return nil, fmt.Errorf("%w: admission has no assignment for PodSet %q", podset.ErrInvalidPodsetInfo, wl.Spec.PodSets[i].Name)
		}
		ordered[i] = *psa
	}
	return ordered, nil
}

func assignQueueLabels(ctx context.Context, labels map[string]string, wl *kueue.Workload) {
	labels[constants.LocalQueueLabel] = string(wl.Spec.QueueName)

	clusterQueueName := string(wl.Status.Admission.ClusterQueue)
	labelValidationErrors := validation.IsDNS1123Label(clusterQueueName)
	if len(labelValidationErrors) == 0 {
		labels[constants.ClusterQueueLabel] = clusterQueueName
	} else {
		log := ctrl.LoggerFrom(ctx)
		log.V(4).Info("Skipped the ClusterQueue label for pods because the name is not a valid label value",
			"clusterQueue", klog.KRef("", clusterQueueName), "validationErrors", labelValidationErrors)
	}
}

func (r *JobReconciler) handleJobWithNoWorkload(ctx context.Context, job GenericJob, object client.Object) error {
	log := ctrl.LoggerFrom(ctx)

	prebuiltWorkload := PrebuiltWorkloadNameFor(job.Object())
	if prebuiltWorkload != "" {
		replacement, err := r.admittedReplacementOfPrebuiltSlice(ctx, object)
		if err != nil {
			return err
		}
		if replacement == nil {
			// Stop the job if not already suspended
			if stopErr := r.stopJob(ctx, job, nil, StopReasonNoMatchingWorkload, "missing workload"); stopErr != nil {
				return stopErr
			}
		} else {
			// With MultiKueue autoscaling, an old slice can be finished as replaced
			// before this Job adopts it (sets its owner reference). The MultiKueue
			// manager then repoints the Job to the new slice, so do not stop the Job.
			// The ErrPrebuiltWorkloadNotFound below retries this reconcile until then.
			log.V(3).Info("Waiting for the Job to be pointed at the replacement of its prebuilt Workload",
				"workload", klog.KRef(object.GetNamespace(), prebuiltWorkload),
				"replacement", klog.KObj(replacement),
			)
		}
	}

	// Wait until there are no active pods, unless this is a workload-slice job.
	// For workload-slice enabled jobs, we allow the job to remain "Active" to accommodate
	// the scale-up case, where the new workload slice replaces the old workload slice.
	if job.IsActive() && !WorkloadSliceEnabled(job) {
		log.V(3).Info("Job is suspended but still has active pods, waiting")
		return nil
	}

	if prebuiltWorkload != "" {
		return ErrPrebuiltWorkloadNotFound
	}

	// Create the corresponding workload.
	wl, err := r.constructWorkload(ctx, job)
	if err != nil {
		return err
	}
	err = r.prepareWorkload(ctx, job, wl, wl.Spec.Active)
	if err != nil {
		return err
	}
	_, err = workload.Create(ctx, r.client, r.record, object, job.GVK().Kind, wl, RecordLocalQueueMetrics(r.queues, wl), r.customLabels, r.RoleTracker())
	return err
}

// admittedReplacementOfPrebuiltSlice returns the admitted, unfinished slice
// that replaces the prebuilt workload of a workload-slice Job, when that
// prebuilt workload was finished by a slice replacement. Otherwise, it returns nil.
func (r *JobReconciler) admittedReplacementOfPrebuiltSlice(ctx context.Context, object client.Object) (*kueue.Workload, error) {
	if !workloadslicing.Enabled(object) {
		return nil, nil
	}
	wl, err := r.getPrebuiltWorkload(ctx, object)
	if err != nil {
		return nil, err
	}
	if wl == nil || !workloadslicing.IsReplaced(wl.Status) {
		return nil, nil
	}
	return workloadslicing.FindLatestAdmittedWorkload(ctx, r.client, wl, false)
}

// admittedSliceOfPrebuiltWorkload returns the latest admitted, unfinished slice
// in the slice chain of the prebuilt workload of a workload-slice job, whether
// or not the job owns that slice. Otherwise, it returns nil.
func (r *JobReconciler) admittedSliceOfPrebuiltWorkload(ctx context.Context, object client.Object) (*kueue.Workload, error) {
	if !workloadslicing.Enabled(object) {
		return nil, nil
	}
	wl, err := r.getPrebuiltWorkload(ctx, object)
	if err != nil {
		return nil, err
	}
	return workloadslicing.FindLatestAdmittedWorkload(ctx, r.client, wl, false)
}

// getPrebuiltWorkload returns the prebuilt workload of the job, or nil when the
// job has no prebuilt workload or the workload is not found.
func (r *JobReconciler) getPrebuiltWorkload(ctx context.Context, object client.Object) (*kueue.Workload, error) {
	prebuiltWorkload := PrebuiltWorkloadNameFor(object)
	if prebuiltWorkload == "" {
		return nil, nil
	}
	wl := &kueue.Workload{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: prebuiltWorkload, Namespace: object.GetNamespace()}, wl); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("getting the prebuilt Workload %s: %w", klog.KRef(object.GetNamespace(), prebuiltWorkload), err)
	}
	return wl, nil
}

func (r *JobReconciler) ignoreUnretryableError(log logr.Logger, err error) error {
	if IsUnretryableError(err) {
		log.V(3).Info("Received an unretryable error", "error", err)
		return nil
	}
	return err
}

// podsReadyWorkload returns the workload that receives the PodsReady condition.
// While a replacement slice is pending, it returns the latest admitted slice,
// because the workload controller evaluates the PodsReady timeout there.
// This assumes that job.PodsReady() reflects the readiness of the admitted Pods.
// If job.PodsReady() also waits for the Pods of the pending scale-up, such as
// scheduling-gated Pods, the admitted slice still gets PodsReady=False and can
// be evicted on PodsReady timeout.
func (r *JobReconciler) podsReadyWorkload(ctx context.Context, job GenericJob, wl *kueue.Workload) (*kueue.Workload, error) {
	if !WorkloadSliceEnabled(job) || workload.IsAdmitted(wl) {
		return wl, nil
	}
	admittedWl, err := workloadslicing.FindLatestAdmittedWorkload(ctx, r.client, wl, true)
	if err != nil {
		return nil, fmt.Errorf("finding the admitted workload slice for PodsReady: %w", err)
	}
	if admittedWl == nil {
		return wl, nil
	}
	return admittedWl, nil
}

// reconcilePodsReadyCondition sets the PodsReady condition on the workload
// returned by podsReadyWorkload and records the readiness metrics.
// It returns true if the workload was updated.
func (r *JobReconciler) reconcilePodsReadyCondition(ctx context.Context, job GenericJob, wl *kueue.Workload) (bool, error) {
	log := ctrl.LoggerFrom(ctx)
	wl, err := r.podsReadyWorkload(ctx, job, wl)
	if err != nil {
		return false, err
	}
	condition := generatePodsReadyCondition(ctx, r.client, job, wl, r.clock, r.podsScheduledTrackingEnabled())
	if workload.HasConditionWithTypeAndReason(wl, &condition) {
		log.V(5).Info("No update for PodsReady condition")
		return false, nil
	}
	var prevPodsReadyReason string
	var prevPodsReadyTransitionTime time.Time
	if prevCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsReady); prevCond != nil {
		prevPodsReadyReason = prevCond.Reason
		prevPodsReadyTransitionTime = prevCond.LastTransitionTime.Time
	}
	err = workload.SetConditionAndUpdate(ctx, r.client, wl, condition.Type, condition.Status, condition.Reason, condition.Message, constants.JobControllerName, r.clock)
	if err != nil {
		return false, fmt.Errorf("updating Workload %s PodsReady condition: %w", klog.KObj(wl), err)
	}
	log.V(3).Info("Updated PodsReady condition", "workload", klog.KObj(wl), "reason", condition.Reason, "status", condition.Status)
	// update the metrics only when PodsReady condition status is true and the workload started for the first time.
	// This avoids re-emitting the time-to-readiness metrics when the workload recovered readiness (`kueue.WorkloadRecovered`).
	if condition.Status == metav1.ConditionTrue && (condition.Reason == kueue.WorkloadStarted || condition.Reason == kueue.WorkloadRecovered) {
		cqName := wl.Status.Admission.ClusterQueue
		priorityClassName := workloadpatching.PriorityClassName(wl)
		switch condition.Reason {
		case kueue.WorkloadStarted:
			queuedUntilReadyWaitTime := workload.QueuedWaitTime(wl, r.clock)
			metrics.ReadyWaitTime(cqName, priorityClassName, queuedUntilReadyWaitTime, r.customLabels.CQGet(cqName), r.roleTracker)
			admittedCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted)
			admittedUntilReadyWaitTime := condition.LastTransitionTime.Sub(admittedCond.LastTransitionTime.Time)
			metrics.ReportAdmittedUntilReadyWaitTime(cqName, priorityClassName, admittedUntilReadyWaitTime, r.customLabels.CQGet(cqName), r.roleTracker)
			r.cache.RecordLocalQueueMetricsForWorkload(log, wl, func() {
				lqRef := metrics.LQRefFromWorkload(wl)
				lqCustomLabels := r.customLabels.LQGet(utilqueue.KeyFromWorkload(wl))
				metrics.LocalQueueReadyWaitTime(lqRef, priorityClassName, queuedUntilReadyWaitTime, lqCustomLabels, r.roleTracker)
				metrics.ReportLocalQueueAdmittedUntilReadyWaitTime(lqRef, priorityClassName, admittedUntilReadyWaitTime, lqCustomLabels, r.roleTracker)
			})
		case kueue.WorkloadRecovered:
			if prevPodsReadyReason == kueue.WorkloadWaitForRecovery {
				recoveryWaitTime := condition.LastTransitionTime.Sub(prevPodsReadyTransitionTime)
				metrics.ReportWorkloadRecoveryWaitTime(cqName, priorityClassName, recoveryWaitTime, r.customLabels.CQGet(cqName), r.roleTracker)
				r.cache.RecordLocalQueueMetricsForWorkload(log, wl, func() {
					lqRef := metrics.LQRefFromWorkload(wl)
					lqCustomLabels := r.customLabels.LQGet(utilqueue.KeyFromWorkload(wl))
					metrics.ReportLocalQueueWorkloadRecoveryWaitTime(lqRef, priorityClassName, recoveryWaitTime, lqCustomLabels, r.roleTracker)
				})
			}
		}
	}
	return true, nil
}

func generatePodsReadyCondition(ctx context.Context, c client.Client, job GenericJob, wl *kueue.Workload, clock clock.Clock, podsScheduledTracking bool) metav1.Condition {
	log := ctrl.LoggerFrom(ctx)
	const (
		notReadyMsg           = workload.PodsNotReadyMessage
		waitingForRecoveryMsg = "At least one pod has failed, waiting for recovery"
		readyMsg              = "All pods reached readiness and the workload is running"
	)
	if !workload.IsAdmitted(wl) {
		// The workload has not been admitted yet
		// or it was admitted in the past but it's evicted/requeued
		return workload.CreatePodsReadyCondition(metav1.ConditionFalse,
			kueue.WorkloadWaitForStart,
			notReadyMsg,
			clock)
	}

	podsReadyCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadPodsReady)
	podsReady := job.PodsReady(ctx, c, WithWorkload(wl))
	if logV := log.V(5); logV.Enabled() {
		if podsReadyCond != nil {
			logV = logV.WithValues("previousPodsReadyStatus", podsReadyCond.Status, "previousPodsReadyReason", podsReadyCond.Reason)
		}
		logV.Info("Generating PodsReady condition", "podsReady", podsReady)
	}

	if podsReady {
		reason := kueue.WorkloadStarted
		if podsReadyCond != nil && (podsReadyCond.Reason == kueue.WorkloadWaitForRecovery || podsReadyCond.Reason == kueue.WorkloadRecovered) {
			reason = kueue.WorkloadRecovered
		}
		return workload.CreatePodsReadyCondition(metav1.ConditionTrue,
			reason,
			readyMsg,
			clock)
	}

	switch {
	case podsReadyCond == nil:
		return waitForSchedulingOrStartPodsReadyCondition(wl, clock, podsScheduledTracking)

	case podsReadyCond.Status == metav1.ConditionTrue:
		return workload.CreatePodsReadyCondition(metav1.ConditionFalse,
			kueue.WorkloadWaitForRecovery,
			waitingForRecoveryMsg,
			clock)

	case podsReadyCond.Reason == kueue.WorkloadWaitForRecovery:
		return workload.CreatePodsReadyCondition(metav1.ConditionFalse,
			kueue.WorkloadWaitForRecovery,
			waitingForRecoveryMsg,
			clock)

	default:
		return waitForSchedulingOrStartPodsReadyCondition(wl, clock, podsScheduledTracking)
	}
}

func waitForSchedulingOrStartPodsReadyCondition(wl *kueue.Workload, clock clock.Clock, podsScheduledTracking bool) metav1.Condition {
	reason := kueue.WorkloadWaitForStart
	if podsScheduledTracking && features.Enabled(features.WaitForPodsReadyUnscheduledTimeout) {
		admittedAt := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted).LastTransitionTime.Time
		if cur := workload.CurrentPodsScheduledCondition(wl, admittedAt); cur != nil && cur.Status == metav1.ConditionFalse {
			reason = kueue.WorkloadWaitForScheduling
		}
	}
	return workload.CreatePodsReadyCondition(metav1.ConditionFalse, reason, workload.PodsNotReadyMessage, clock)
}

// GetPodSetsInfoFromWorkload retrieve the podSetsInfo slice from the
// provided workload's spec
func GetPodSetsInfoFromWorkload(wl *kueue.Workload) []podset.PodSetInfo {
	if wl == nil {
		return nil
	}

	return slices.Map(wl.Spec.PodSets, podset.FromPodSet)
}

type ReconcilerSetup func(*builder.Builder, client.Client) *builder.Builder

// NewGenericReconcilerFactory creates a new reconciler factory for a concrete GenericJob type.
// newJob should return a new empty job.
func NewGenericReconcilerFactory(newJob func() GenericJob, setup ...ReconcilerSetup) ReconcilerFactory {
	return func(ctx context.Context, client client.Client, indexer client.FieldIndexer, record events.EventRecorder, opts ...Option) (JobReconcilerInterface, error) {
		return &genericReconciler{
			jr:     NewReconciler(client, record, opts...),
			newJob: newJob,
			setup:  setup,
		}, nil
	}
}

type genericReconciler struct {
	jr     *JobReconciler
	newJob func() GenericJob
	setup  []ReconcilerSetup
}

func (r *genericReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return r.jr.ReconcileGenericJob(ctx, req, r.newJob())
}

func (r *genericReconciler) SetupWithManager(mgr ctrl.Manager) error {
	controllerName := strings.ToLower(r.newJob().GVK().Kind)
	b := ctrl.NewControllerManagedBy(mgr).
		For(r.newJob().Object()).Owns(&kueue.Workload{}).
		WithOptions(controller.Options{
			LogConstructor: roletracker.NewLogConstructor(r.jr.RoleTracker(), controllerName),
		})
	c := mgr.GetClient()
	b = WatchWorkloadPriorityClasses(b, c, r.newJob().GVK(), nil)
	for _, f := range r.setup {
		b = f(b, c)
	}
	return b.Complete(r)
}

// clearUnusableMinCounts sets the minCount for all podSets to nil when no feature honors MinCount
// for wl, so that a disabled feature's leftover minCount cannot be acted upon. The podSets are
// passed separately from wl because callers compare job-derived podSets against wl, which supplies
// only the feature/annotation state for the decision.
func clearUnusableMinCounts(in []kueue.PodSet, wl *kueue.Workload) []kueue.PodSet {
	if len(in) == 0 || workload.MinCountsUsable(wl) {
		return in
	}
	for i := range in {
		in[i].MinCount = nil
	}
	return in
}

// WorkloadSliceEnabled returns true if all the following conditions are met:
//   - The ElasticJobsViaWorkloadSlices feature is enabled.
//   - The provided job is not nil.
//   - The job's underlying object is not nil.
//   - The job's object has opted in for WorkloadSlice processing.
func WorkloadSliceEnabled(job GenericJob) bool {
	if job == nil {
		return false
	}
	jobObject := job.Object()
	if jobObject == nil {
		return false
	}
	return workloadslicing.Enabled(jobObject)
}

// mergeAnnotations merges customAnnotations into the job's existing annotations.
// It returns a new merged annotation map and true only if there are effective changes to apply.
// The job's existing annotations are not modified.
func mergeAnnotations(job GenericJob, customAnnotations map[string]string) (map[string]string, bool) {
	if len(customAnnotations) == 0 {
		return nil, false
	}

	existing := job.Object().GetAnnotations()

	var merged map[string]string
	changed := false

	for k, v := range customAnnotations {
		if cur, ok := existing[k]; !ok || cur != v {
			if !changed {
				merged = maps.Clone(existing)
				if merged == nil {
					merged = make(map[string]string)
				}
				changed = true
			}
			merged[k] = v
		}
	}
	return merged, changed
}
