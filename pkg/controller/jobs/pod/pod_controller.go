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

package pod

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	ctrlconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	deploymentconstants "sigs.k8s.io/kueue/pkg/controller/jobs/deployment/constants"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/api"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	cmputil "sigs.k8s.io/kueue/pkg/util/cmp"
	"sigs.k8s.io/kueue/pkg/util/expectations"
	utilmaps "sigs.k8s.io/kueue/pkg/util/maps"
	"sigs.k8s.io/kueue/pkg/util/parallelize"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	"sigs.k8s.io/kueue/pkg/workload"
)

const (
	FrameworkName                  = "pod"
	ConditionTypeTerminationTarget = "TerminationTarget"
)

// errIncorrectGroupRoleCount derives its message from jobframework.MaxPodSets
// so the message stays in sync with the limit.
var errIncorrectGroupRoleCount = jobframework.UnretryableError("pod group can't include more than %d roles", jobframework.MaxPodSets)

// Event reasons used by the pod controller
const (
	ReasonExcessPodDeleted       = "ExcessPodDeleted"
	ReasonOwnerReferencesAdded   = "OwnerReferencesAdded"
	ReasonWorkloadNameConflict   = "WorkloadNameConflict"
	ReasonPodExceedsRoleRequests = "PodExceedsRoleRequests"
	ReasonPausedByKueue          = "PausedByKueue"
	ReasonUnpausedByKueue        = "UnpausedByKueue"
)

const (
	// WorkloadPodsFailed means that at least one Pod are not runnable or not succeeded.
	WorkloadPodsFailed = "PodsFailed"
)

var (
	gvk                            = corev1.SchemeGroupVersion.WithKind("Pod")
	errStaleSinglePodRequest       = jobframework.UnretryableError("got a single pod reconcile request for a pod that has joined a pod group")
	errPendingOps                  = jobframework.UnretryableError("waiting to observe previous operations on pods")
	errNotPodGroupWorkload         = jobframework.UnretryableError("a workload with the pod group name already exists but was not created by the pod group framework")
	errPodGroupLabelsMismatch      = errors.New("constructing workload: pods have different label values")
	errPodGroupAnnotationsMismatch = errors.New("constructing workload: pods have different annotation values")
	realClock                      = clock.RealClock{}
)

func RegisterIntegration(m *jobframework.IntegrationManager) error {
	return m.RegisterIntegration(FrameworkName, jobframework.IntegrationCallbacks{
		SetupIndexes:      SetupIndexes,
		NewJob:            NewJob,
		NewReconciler:     NewReconciler,
		SetupWebhook:      SetupWebhook,
		JobType:           &corev1.Pod{},
		MultiKueueAdapter: &multiKueueAdapter{clock: realClock},
	})
}

// +kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=list;get;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods/status,verbs=get;patch
// +kubebuilder:rbac:groups="",resources=pods/finalizers,verbs=get;update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads/finalizers,verbs=update
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors,verbs=get;list;watch
// +kubebuilder:rbac:groups="apps",resources=deployments,verbs=get;patch
// +kubebuilder:rbac:groups="apps",resources=replicasets,verbs=get;list;watch

type Reconciler struct {
	*jobframework.JobReconciler
	integrationManager         *jobframework.IntegrationManager
	manageJobsWithoutQueueName bool
	expectationsStore          *expectations.Store
	clock                      clock.Clock
}

const controllerName = "v1_pod"

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return r.ReconcileGenericJob(ctx, req, NewPod(
		WithExcessPodExpectations(r.expectationsStore),
		WithClock(r.clock),
		WithIntegrationManager(r.integrationManager),
		WithManageJobsWithoutQueueName(r.manageJobsWithoutQueueName),
		WithRoleTracker(r.RoleTracker()),
		WithCustomLabels(r.CustomLabels()),
		WithSchedulerCache(r.Cache()),
	))
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	concurrency := mgr.GetControllerOptions().GroupKindConcurrency[gvk.GroupKind().String()]
	mgr.GetLogger().WithName(controllerName).V(1).Info("Setting up Pod reconciler", "concurrency", max(1, concurrency))
	b := ctrl.NewControllerManagedBy(mgr).
		Named(controllerName).
		Watches(&corev1.Pod{}, &podEventHandler{cleanedUpPodsExpectations: r.expectationsStore}).
		Watches(&kueue.Workload{}, &workloadHandler{}).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: concurrency,
			LogConstructor:          roletracker.NewLogConstructor(r.RoleTracker(), controllerName),
		})
	return jobframework.WatchWorkloadPriorityClasses(b, mgr.GetClient(), gvk, podToReconcileRequests).Complete(r)
}

func NewJob() jobframework.GenericJob {
	return NewPod()
}

func NewReconciler(_ context.Context, c client.Client, _ client.FieldIndexer, record events.EventRecorder, opts ...jobframework.Option) (jobframework.JobReconcilerInterface, error) {
	options := jobframework.ProcessOptions(opts...)
	return &Reconciler{
		JobReconciler:              jobframework.NewReconciler(c, record, opts...),
		integrationManager:         options.IntegrationManager,
		manageJobsWithoutQueueName: options.ManageJobsWithoutQueueName,
		expectationsStore:          expectations.NewStore("finalizedPods"),
		clock:                      options.Clock,
	}, nil
}

type Pod struct {
	integrationManager         *jobframework.IntegrationManager
	manageJobsWithoutQueueName bool
	pod                        corev1.Pod
	key                        types.NamespacedName
	isFound                    bool
	isGroup                    bool
	unretriableGroup           *bool
	list                       corev1.PodList
	absentPods                 int
	excessPodExpectations      *expectations.Store
	satisfiedExcessPods        bool
	clock                      clock.Clock
	roleTracker                *roletracker.RoleTracker
	customLabels               *metrics.CustomLabels
	schedulerCache             *schdcache.Cache
}

var (
	_ jobframework.GenericJob                              = (*Pod)(nil)
	_ jobframework.JobWithFinalize                         = (*Pod)(nil)
	_ jobframework.JobWithSkip                             = (*Pod)(nil)
	_ jobframework.ComposableJob                           = (*Pod)(nil)
	_ jobframework.JobWithCustomWorkloadConditions         = (*Pod)(nil)
	_ jobframework.TopLevelJob                             = (*Pod)(nil)
	_ jobframework.JobWithCustomQueueNameChange            = (*Pod)(nil)
	_ jobframework.JobWithCustomQueueNameChangePreparation = (*Pod)(nil)
	_ jobframework.JobWithParentSuspension                 = (*Pod)(nil)
)

// PodOption is a function type that modifies a Pod. It allows customization of a Pod's
// properties during its creation.
type PodOption func(pod *Pod)

// WithExcessPodExpectations sets the excessPodExpectations field of the Pod to the given expectations store.
// This allows customizing the expectations for excess pods that are tracked by the Pod.
func WithExcessPodExpectations(store *expectations.Store) PodOption {
	return func(pod *Pod) {
		pod.excessPodExpectations = store
	}
}

// WithClock sets the clock field of the Pod to the given clock. This allows the Pod to
// use a custom clock instead of the default one.
func WithClock(clock clock.Clock) PodOption {
	return func(pod *Pod) {
		pod.clock = clock
	}
}

func WithIntegrationManager(manager *jobframework.IntegrationManager) PodOption {
	return func(pod *Pod) {
		pod.integrationManager = manager
	}
}

// WithManageJobsWithoutQueueName tells the Pod whether an ancestor without a queue-name
// still counts as Kueue-managed when its ownership chain is walked.
func WithManageJobsWithoutQueueName(manage bool) PodOption {
	return func(pod *Pod) {
		pod.manageJobsWithoutQueueName = manage
	}
}

// WithRoleTracker sets the roleTracker field of the Pod, used to label
// metrics with the replica role of the reporting instance.
func WithRoleTracker(tracker *roletracker.RoleTracker) PodOption {
	return func(pod *Pod) {
		pod.roleTracker = tracker
	}
}

// WithCustomLabels sets the custom labels the Pod's metrics are recorded with.
func WithCustomLabels(cl *metrics.CustomLabels) PodOption {
	return func(pod *Pod) {
		pod.customLabels = cl
	}
}

// WithSchedulerCache sets the cache the Pod looks up its LocalQueue's ClusterQueue in.
func WithSchedulerCache(c *schdcache.Cache) PodOption {
	return func(pod *Pod) {
		pod.schedulerCache = c
	}
}

// NewPod creates a new Pod with the provided options. It applies all the given PodOptions
// to customize the Pod's fields. By default, the Pod is created with a real clock, unless
// overridden by a WithClock option.
func NewPod(opts ...PodOption) *Pod {
	pod := &Pod{
		clock: realClock, // Default clock is set to realClock.
	}
	for _, opt := range opts {
		opt(pod) // Apply each option to the pod.
	}
	return pod
}

func FromObject(o runtime.Object) *Pod {
	out := NewPod()
	out.pod = *o.(*corev1.Pod)
	return out
}

// Object returns the job instance.
func (p *Pod) Object() client.Object {
	return &p.pod
}

func podSuspended(p *corev1.Pod) bool {
	return utilpod.IsTerminated(p) || isGated(p)
}

func isUnretriablePod(pod corev1.Pod) bool {
	return pod.Annotations[podconstants.RetriableInGroupAnnotationKey] == podconstants.RetriableInGroupAnnotationValue
}

// isUnretriableGroup returns true if at least one pod in the group
// has a RetriableInGroupAnnotation set to 'false'.
func (p *Pod) isUnretriableGroup() bool {
	if p.unretriableGroup != nil {
		return *p.unretriableGroup
	}

	if slices.ContainsFunc(p.list.Items, isUnretriablePod) {
		p.unretriableGroup = new(true)
		return true
	}

	p.unretriableGroup = new(false)
	return false
}

// IsSuspended returns whether the job is suspended or not.
func (p *Pod) IsSuspended() bool {
	if !p.isGroup {
		return podSuspended(&p.pod)
	}

	for i := range p.list.Items {
		if podSuspended(&p.list.Items[i]) {
			return true
		}
	}

	return false
}

// Suspend will suspend the job.
func (p *Pod) Suspend() {
	// Not implemented because this is not called when JobWithCustomStop is implemented.
}

// Run will inject the node affinity and podSet counts extracting from workload to job and unsuspend it.
func (p *Pod) Run(ctx context.Context, c client.Client, wl *kueue.Workload, podSetsInfo []podset.PodSetInfo, recorder events.EventRecorder, msg string) error {
	log := ctrl.LoggerFrom(ctx)

	var keepGated sets.Set[string]
	if !p.isGroup {
		if len(podSetsInfo) != 1 {
			return fmt.Errorf("%w: expecting 1 pod set got %d", podset.ErrInvalidPodsetInfo, len(podSetsInfo))
		}

		if !isGated(&p.pod) {
			return nil
		}

		if err := clientutil.Patch(ctx, c, &p.pod, func() (bool, error) {
			return true, prepare(log, &p.pod, podSetsInfo[0])
		}); err != nil {
			if apierrors.IsInvalid(err) {
				// Composable jobs retry Invalid errors because some members may have started.
				// A single Pod starts with one atomic patch, so an Invalid error is permanent.
				return podset.PermanentStartError(err)
			}
			return err
		}

		if recorder != nil {
			recorder.Eventf(&p.pod, nil, corev1.EventTypeNormal, jobframework.ReasonStarted, "Started", msg)
		}

		utilpod.RecordPodSchedulingGateRemovalSeconds(p.clock, podconstants.SchedulingGateName, wl, p.isGroup, p.customLabels, p.roleTracker)
	} else {
		var err error
		keepGated, err = validatePodsBeforeUngating(ctx, c, p.list.Items, wl, recorder)
		if err != nil {
			return err
		}
	}

	return parallelize.Until(ctx, len(p.list.Items), func(i int) error {
		pod := &p.list.Items[i]

		if !isGated(pod) || keepGated.Has(pod.Name) {
			return nil
		}

		if err := clientutil.Patch(ctx, c, pod, func() (bool, error) {
			roleHash, err := getRoleHash(*pod)
			if err != nil {
				return false, err
			}

			podSetIndex := slices.IndexFunc(podSetsInfo, func(info podset.PodSetInfo) bool {
				return string(info.Name) == roleHash
			})
			if podSetIndex == -1 {
				return false, fmt.Errorf("%w: podSetInfo with the name '%s' is not found", podset.ErrInvalidPodsetInfo, roleHash)
			}

			err = prepare(log, pod, podSetsInfo[podSetIndex])
			if err != nil {
				return false, err
			}

			return true, nil
		}); err != nil {
			return err
		}

		log.V(3).Info("Ungated pod in group", "pod", klog.KObj(pod))

		if recorder != nil {
			recorder.Eventf(pod, nil, corev1.EventTypeNormal, jobframework.ReasonStarted, "Started", msg)
		}

		utilpod.RecordPodSchedulingGateRemovalSeconds(p.clock, podconstants.SchedulingGateName, wl, p.isGroup, p.customLabels, p.roleTracker)

		return nil
	})
}

// pauseParentDeployment pauses the Deployment and records the Kueue-managed
// pause with the tracking annotation. An event reports the persisted change.
func pauseParentDeployment(ctx context.Context, c client.Client, deploy *appsv1.Deployment, recorder events.EventRecorder) error {
	if err := clientutil.Patch(ctx, c, deploy, func() (bool, error) {
		if deploy.Annotations == nil {
			deploy.Annotations = make(map[string]string, 1)
		}
		deploy.Annotations[ctrlconstants.PausedByKueueAnnotation] = "true"
		deploy.Spec.Paused = true
		return true, nil
	}); err != nil {
		return err
	}
	recorder.Eventf(deploy, nil, corev1.EventTypeNormal, ReasonPausedByKueue, ReasonPausedByKueue,
		"Kueue paused the Deployment while its pods wait for quota admission")
	return nil
}

// unpauseParentDeployment lifts a Kueue-managed pause from the Deployment.
// The message explains to the operator why the pause ended.
func unpauseParentDeployment(ctx context.Context, c client.Client, deploy *appsv1.Deployment, recorder events.EventRecorder, msg string) error {
	if err := clientutil.Patch(ctx, c, deploy, func() (bool, error) {
		delete(deploy.Annotations, ctrlconstants.PausedByKueueAnnotation)
		deploy.Spec.Paused = false
		return true, nil
	}); err != nil {
		return err
	}
	recorder.Eventf(deploy, nil, corev1.EventTypeNormal, ReasonUnpausedByKueue, ReasonUnpausedByKueue,
		"Kueue unpaused the Deployment: %s", msg)
	return nil
}

// SuspendParent pauses the parent Deployment to prevent its progress deadline
// from firing while pods are scheduling-gated. A pod in a failure state is
// never masked: the Deployment stays unpaused so progressDeadlineSeconds can
// surface the error.
func (p *Pod) SuspendParent(ctx context.Context, c client.Client, recorder events.EventRecorder) error {
	pod := p.representativePod()
	if pod == nil || pod.Annotations[podconstants.SuspendedByParentAnnotation] != deploymentconstants.FrameworkName {
		return nil
	}

	deploy, err := findParentDeployment(ctx, c, pod)
	if deploy == nil || err != nil {
		return err
	}

	hasGated, hasFailing, err := deploymentPodsState(ctx, c, deploy)
	if err != nil {
		return err
	}

	// Surface the failure through the progress deadline: never pause, and
	// lift an existing Kueue-managed pause so the deadline can fire.
	if hasFailing {
		if deploy.Annotations[ctrlconstants.PausedByKueueAnnotation] != "true" {
			return nil
		}
		return unpauseParentDeployment(ctx, c, deploy, recorder, "a pod failure must surface through the progress deadline")
	}

	// Also covers user-paused Deployments and terminated pods with no gated
	// siblings waiting for quota.
	if deploy.Spec.Paused || !hasGated {
		return nil
	}

	return pauseParentDeployment(ctx, c, deploy, recorder)
}

// ResumeParent lifts the Kueue-managed pause of the parent Deployment once
// the quota wait is over. The call is level-triggered: while the gate is on,
// gated pods with no failing sibling keep (or re-establish) the pause, so a
// failure blip that lifted it does not leave the deadline running against a
// quota wait once the failing pod recovers. A failing pod is never masked:
// the Deployment unpauses even while siblings are gated. With the gate off,
// any Kueue-managed pause is lifted: a disabled feature must not keep owning
// Deployment state.
func (p *Pod) ResumeParent(ctx context.Context, c client.Client, recorder events.EventRecorder) error {
	pod := p.representativePod()
	if pod == nil || pod.Annotations[podconstants.SuspendedByParentAnnotation] != deploymentconstants.FrameworkName {
		return nil
	}

	deploy, err := findParentDeployment(ctx, c, pod)
	if deploy == nil || err != nil {
		return err
	}

	if !features.Enabled(features.DeploymentParentSuspension) {
		// The feature is disabled: clean up any pause Kueue may own.
		if deploy.Annotations[ctrlconstants.PausedByKueueAnnotation] != "true" {
			return nil
		}
		return unpauseParentDeployment(ctx, c, deploy, recorder, "the DeploymentParentSuspension feature is disabled")
	}

	hasGated, hasFailing, err := deploymentPodsState(ctx, c, deploy)
	if err != nil {
		return err
	}

	if hasGated && !hasFailing {
		// Quota wait continues. A user-managed pause is never overridden.
		if deploy.Spec.Paused {
			return nil
		}
		return pauseParentDeployment(ctx, c, deploy, recorder)
	}

	if deploy.Annotations[ctrlconstants.PausedByKueueAnnotation] != "true" {
		return nil
	}
	msg := "no pod is waiting for quota admission"
	if hasFailing {
		msg = "a pod failure must surface through the progress deadline"
	}
	return unpauseParentDeployment(ctx, c, deploy, recorder, msg)
}

// representativePod returns a pod from this workload to inspect for owner references.
func (p *Pod) representativePod() *corev1.Pod {
	switch {
	case !p.isGroup:
		return &p.pod
	case len(p.list.Items) > 0:
		return &p.list.Items[0]
	default:
		return nil
	}
}

func (p *Pod) IsTopLevel() bool {
	return true
}

func (p *Pod) CustomQueueNameChange(ctx context.Context, c client.Client, wl *kueue.Workload) error {
	// Skipping queueName updates for serving workload
	if p.isServing() {
		return nil
	}
	return jobframework.QueueNameChange(ctx, c, p, wl)
}

// PrepareQueueNameChange stages a queue change without writing to the API server.
// Serving Pod groups retain their queue, matching CustomQueueNameChange.
// The return value reports whether the workload was changed.
func (p *Pod) PrepareQueueNameChange(wl *kueue.Workload) bool {
	if p.isServing() || wl.Spec.QueueName == jobframework.QueueName(p) {
		return false
	}
	wl.Spec.QueueName = jobframework.QueueName(p)
	return true
}

// RunWithPodSetsInfo will inject the node affinity and podSet counts extracting from workload to job and unsuspend it.
func (p *Pod) RunWithPodSetsInfo(_ context.Context, _ client.Client, _ []podset.PodSetInfo) error {
	// Not implemented because this is not called when JobWithCustomRun is implemented.
	return errors.New("RunWithPodSetsInfo is not implemented for the Pod object")
}

// RestorePodSetsInfo will restore the original node affinity and podSet counts of the job.
func (p *Pod) RestorePodSetsInfo(_ context.Context, _ []podset.PodSetInfo) bool {
	// Not implemented since Pods cannot be updated, they can only be terminated.
	return false
}

// Finished means whether the job is completed/failed or not,
// condition represents the workload finished condition.
func (p *Pod) Finished(ctx context.Context) (message string, success, finished bool) {
	if p.isServing() {
		return "", true, false
	}
	log := ctrl.LoggerFrom(ctx)
	finished = true
	success = true

	if !p.isGroup {
		if finished = utilpod.IsTerminated(&p.pod); finished {
			message = p.pod.Status.Message
			success = p.pod.Status.Phase == corev1.PodSucceeded
		}
		return message, success, finished
	}
	isActive := false
	succeededCount := 0

	groupTotalCount, err := p.groupTotalCount()
	if err != nil {
		log.Error(err, "Failed to check if pod group is finished")
		message = "failed to check if pod group is finished"
		return message, success, false
	}
	for _, pod := range p.list.Items {
		if pod.Status.Phase == corev1.PodSucceeded {
			succeededCount++
		}

		if !utilpod.IsTerminated(&pod) {
			isActive = true
		}
	}

	unretriableGroup := p.isUnretriableGroup()

	if succeededCount == groupTotalCount || (!isActive && unretriableGroup) {
		message = fmt.Sprintf("Pods succeeded: %d/%d.", succeededCount, groupTotalCount)
		if features.Enabled(features.DeclareWorkloadFailureOnUnretriablePodGroups) {
			success = succeededCount == groupTotalCount
		}
	} else {
		return message, success, false
	}

	return message, success, finished
}

// PodSets will build workload podSets corresponding to the job.
func (p *Pod) PodSets(ctx context.Context, _ client.Client) ([]kueue.PodSet, error) {
	if !p.isGroup {
		return constructPodSets(&p.pod)
	} else {
		return p.constructGroupPodSets(nil)
	}
}

// IsActive reports whether a Pod or PodGroup should be considered active.
//
// For regular Pod, return value is always false.
//
// For Pod group, return true if there is at least a single Active pod in the group.
// A Pod is considered active if it is in the Running phase and has not exceeded
// its deletion grace period. Pods in other phases are ignored. If a Pod is
// terminating (has a DeletionTimestamp) and its grace period has already
// elapsed, it is treated as inactive. This prevents workloads from being
// blocked by Pods that are stuck terminating, ensuring quota can be released
// and new Pods admitted.
//
// When the FastQuotaReleaseInPodIntegration feature gate is enabled, any pod
// with a DeletionTimestamp is treated as inactive immediately, regardless of
// its grace period status. This allows quota to be released as soon as
// preempted pods begin terminating.
func (p *Pod) IsActive() bool {
	for i := range p.list.Items {
		if active, _ := PodActivity(&p.list.Items[i], p.clock.Now()); active {
			return true
		}
	}
	return false
}

// PodActivity reports whether a Pod still consumes a reservation.
// For an active Pod, recheckAfter is the delay until its known activity deadline.
// A zero delay means that activity must be rechecked on a Pod event.
func PodActivity(pod *corev1.Pod, now time.Time) (active bool, recheckAfter time.Duration) {
	if pod.Status.Phase != corev1.PodRunning {
		return false, 0
	}
	if isGated(pod) {
		return false, 0
	}
	if features.Enabled(features.FastQuotaReleaseInPodIntegration) && pod.DeletionTimestamp != nil {
		return false, 0
	}
	if pod.DeletionTimestamp == nil || pod.DeletionGracePeriodSeconds == nil {
		return true, 0
	}
	// DeletionTimestamp already marks the end of the grace period.
	deadline := pod.DeletionTimestamp.Time
	if now.After(deadline) {
		return false, 0
	}
	return true, deadline.Sub(now) + time.Nanosecond
}

func hasPodReadyTrue(conds []corev1.PodCondition) bool {
	for i := range conds {
		c := conds[i]
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// isPodReadyOrSucceeded reports whether the pod is currently ready, or has already
// completed successfully. A Succeeded pod has its PodReady condition set to False by
// the kubelet, so checking readiness alone would treat a finished pod as unhealthy.
// Serving groups are excluded: a Succeeded serving pod has terminated and won't serve
// again, and counting it as ready would suppress the recoveryTimeout eviction that
// unblocks a same-name (StatefulSet) replacement - see shouldFinalizeNow.
func (p *Pod) isPodReadyOrSucceeded(pod *corev1.Pod) bool {
	if features.Enabled(features.PodIntegrationCountSucceededPodsAsReady) && !p.isServing() && pod.Status.Phase == corev1.PodSucceeded {
		return true
	}
	return hasPodReadyTrue(pod.Status.Conditions)
}

// PodsReady reports whether the pod or pod group has reached the required number
// of ready (or succeeded) pods. For pod groups (plain Pod groups, StatefulSet,
// LeaderWorkerSet), the not-ready count is evaluated across all pods in the
// group without distinguishing between PodSet roles (e.g., leader vs. worker).
func (p *Pod) PodsReady(ctx context.Context, _ client.Client, _ ...jobframework.PodsReadyOption) bool {
	if !p.isGroup {
		return p.isPodReadyOrSucceeded(&p.pod)
	}

	tc, err := p.groupTotalCount()
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to get group total count for PodsReady check")
		return false
	}
	allowedNotReady := p.groupMaxNotReadyCount(tc)

	var readyCount int
	for i := range p.list.Items {
		if p.isPodReadyOrSucceeded(&p.list.Items[i]) {
			readyCount++
		}
	}
	notReady := tc - readyCount
	if notReady <= allowedNotReady {
		if notReady > 0 {
			ctrl.LoggerFrom(ctx).V(4).Info("Not all pods in the group are ready, but the not-ready pods count is within the allowed maximum",
				"podGroup", utilpod.GetPodGroupName(&p.pod),
				"notReadyPods", notReady,
				"maxNotReadyPods", allowedNotReady,
				"totalPods", tc,
			)
		}
		return true
	}
	return false
}

// GVK returns GVK (Group Version Kind) for the job.
func (p *Pod) GVK() schema.GroupVersionKind {
	return gvk
}

func (p *Pod) PodLabelSelector() string {
	return fmt.Sprintf("%s=%s", podconstants.GroupNameLabel, p.pod.Labels[podconstants.GroupNameLabel])
}

func (p *Pod) Stop(ctx context.Context, c client.Client, _ []podset.PodSetInfo, stopReason jobframework.StopReason, eventMsg string) ([]client.Object, error) {
	var podsInGroup []corev1.Pod

	if p.isGroup {
		podsInGroup = p.list.Items
	} else {
		podsInGroup = []corev1.Pod{p.pod}
	}

	stoppedNow := make([]client.Object, 0)
	for i := range podsInGroup {
		if !podsInGroup[i].DeletionTimestamp.IsZero() {
			// Already deleting from an earlier Stop() call; finalize now if it has since terminated.
			if p.shouldFinalizeNow(&podsInGroup[i], stopReason) {
				if _, err := removePodFinalizers(ctx, c, &podsInGroup[i]); client.IgnoreNotFound(err) != nil {
					return stoppedNow, err
				}
			}
			continue
		}
		// If the workload is being deleted, delete even finished Pods.
		if stopReason != jobframework.StopReasonWorkloadDeleted && podSuspended(&podsInGroup[i]) {
			continue
		}
		podInGroup := FromObject(&podsInGroup[i])

		// The podset info is not relevant here, since this should mark the pod's end of life
		podApplyConfig := corev1ac.Pod(podInGroup.pod.Name, podInGroup.pod.Namespace).
			WithUID(podInGroup.pod.UID).
			WithStatus(corev1ac.PodStatus().
				WithConditions(corev1ac.PodCondition().
					WithType(corev1.PodConditionType(ConditionTypeTerminationTarget)).
					WithStatus(corev1.ConditionTrue).
					WithLastTransitionTime(metav1.NewTime(p.clock.Now())).
					WithReason(string(stopReason)).
					WithMessage(eventMsg),
				),
			)
		err := c.Status().Apply(ctx, podApplyConfig, client.FieldOwner(constants.KueueName), client.ForceOwnership)
		if client.IgnoreNotFound(err) != nil {
			return stoppedNow, err
		}

		// Delete the pod if it is not already deleted.
		if err == nil {
			if err := c.Delete(ctx, podInGroup.Object()); client.IgnoreNotFound(err) != nil {
				return stoppedNow, err
			}
			if p.shouldFinalizeNow(&podInGroup.pod, stopReason) {
				if _, err := removePodFinalizers(ctx, c, &podInGroup.pod); client.IgnoreNotFound(err) != nil {
					return stoppedNow, err
				}
			}
		}

		stoppedNow = append(stoppedNow, podInGroup.Object())
	}

	return stoppedNow, nil
}

func (p *Pod) ForEach(f func(obj runtime.Object)) {
	if p.isGroup {
		for _, pod := range p.list.Items {
			f(&pod)
		}
	} else {
		f(&p.pod)
	}
}

func SetupIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &corev1.Pod{}, PodGroupNameCacheKey, IndexPodGroupName); err != nil {
		return err
	}
	if err := indexer.IndexField(ctx, &appsv1.ReplicaSet{}, deploymentconstants.ReplicaSetControllerUIDIndexKey, IndexReplicaSetControllerUID); err != nil {
		return err
	}
	if err := jobframework.SetupWorkloadOwnerIndex(ctx, indexer, gvk); err != nil {
		return err
	}
	return nil
}

func (p *Pod) Finalize(ctx context.Context, c client.Client) error {
	groupName := utilpod.GetPodGroupName(&p.pod)

	var podsInGroup corev1.PodList
	if groupName == "" {
		podsInGroup.Items = append(podsInGroup.Items, *p.Object().(*corev1.Pod))
	} else {
		if err := c.List(ctx, &podsInGroup, client.MatchingFields{
			PodGroupNameCacheKey: groupName,
		}, client.InNamespace(p.pod.Namespace)); err != nil {
			return err
		}
	}

	return parallelize.Until(ctx, len(podsInGroup.Items), func(i int) error {
		_, err := removePodFinalizers(ctx, c, &podsInGroup.Items[i])
		return err
	})
}

func (p *Pod) Skip(ctx context.Context) bool {
	log := ctrl.LoggerFrom(ctx)
	// Skip pod reconciliation, if pod is found, and it's managed label is not set or incorrect.
	if v, ok := p.pod.GetLabels()[constants.ManagedByKueueLabelKey]; p.isFound && (!ok || v != constants.ManagedByKueueLabelValue) {
		log.V(3).Info("Skipping pod, not managed by Kueue", "managedLabel", v, "labelSet", ok)
		return true
	}
	if p.integrationManager != nil && p.integrationManager.HasImplicitlyEnabledFramework(p.pod.GroupVersionKind()) &&
		p.pod.GetAnnotations()[podconstants.SuspendedByParentAnnotation] == "" {
		log.V(3).Info("Pod Integration was implicitly enabled but object lacks parent annotation, skipping")
		return true
	}
	return false
}

// SetPodGroupName stores the pod group name on the given pod.
// When the WorkloadIdentifierAnnotations feature gate is enabled the name is
// written to the GroupNameAnnotation. Otherwise, it is written to the GroupNameLabel.
func SetPodGroupName(p *corev1.Pod, groupName string) {
	if features.Enabled(features.WorkloadIdentifierAnnotations) {
		if p.Annotations == nil {
			p.Annotations = make(map[string]string, 1)
		}
		p.Annotations[podconstants.GroupNameAnnotation] = groupName
	} else {
		if p.Labels == nil {
			p.Labels = make(map[string]string, 1)
		}
		p.Labels[podconstants.GroupNameLabel] = groupName
	}
}

// groupTotalCount returns the value of GroupTotalCountAnnotation for the pod being reconciled at the moment.
// It doesn't check if the whole group has the same total group count annotation value.
func (p *Pod) groupTotalCount() (int, error) {
	if groupName := utilpod.GetPodGroupName(&p.pod); groupName == "" {
		if features.Enabled(features.WorkloadIdentifierAnnotations) {
			return 0, fmt.Errorf("pod doesn't have a '%s' annotation/label", podconstants.GroupNameAnnotation)
		}
		return 0, fmt.Errorf("pod doesn't have a '%s' label", podconstants.GroupNameLabel)
	}

	gtcAnnotation, ok := p.Object().GetAnnotations()[podconstants.GroupTotalCountAnnotation]
	if !ok {
		return 0, fmt.Errorf("failed to extract '%s' annotation",
			podconstants.GroupTotalCountAnnotation)
	}

	gtc, err := strconv.Atoi(gtcAnnotation)
	if err != nil {
		return 0, err
	}

	if gtc < 1 {
		return 0, fmt.Errorf("incorrect annotation value '%s=%s': group total count should be greater than zero",
			podconstants.GroupTotalCountAnnotation, gtcAnnotation)
	}

	// The count becomes the int32 PodSet count, so a larger value would wrap
	// around (for example, 4294967297 becomes 1).
	if features.Enabled(features.PodGroupValidateTotalCountAnnotation) && gtc > math.MaxInt32 {
		return 0, fmt.Errorf("incorrect annotation value '%s=%s': group total count should be less than or equal to %d",
			podconstants.GroupTotalCountAnnotation, gtcAnnotation, math.MaxInt32)
	}

	return gtc, nil
}

// groupMaxNotReadyCount returns how many not-ready pods in the group are
// tolerated for the group to be PodsReady. It is 0 unless the
// WaitForPodsReadyMaxNotReady feature gate is enabled, in which case it is the
// lowest (strictest) GroupMaxNotReadyCountAnnotation value across the group,
// falling back to 0 for any pod whose annotation is missing, malformed, or
// outside [0, totalCount-1]. Reading the whole group - rather than only the
// reconciled pod - keeps the result independent of which pod triggered the
// reconcile while the annotation is being updated, and a missing or malformed
// annotation never marks an incomplete group as PodsReady.
func (p *Pod) groupMaxNotReadyCount(totalCount int) int {
	if !features.Enabled(features.WaitForPodsReadyMaxNotReady) || len(p.list.Items) == 0 {
		return 0
	}
	allowed := totalCount - 1
	for i := range p.list.Items {
		allowed = min(allowed, podMaxNotReadyCount(&p.list.Items[i], totalCount))
	}
	return allowed
}

// podMaxNotReadyCount returns the GroupMaxNotReadyCountAnnotation value of a
// single pod, or 0 when the annotation is missing, malformed, or outside
// [0, totalCount-1].
func podMaxNotReadyCount(pod *corev1.Pod, totalCount int) int {
	if v, ok := pod.GetAnnotations()[podconstants.GroupMaxNotReadyCountAnnotation]; ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < totalCount {
			return n
		}
	}
	return 0
}

// getRoleHash will filter all the fields of the pod that are relevant to admission (pod role) and return a sha256
// checksum of those fields. This is used to group the pods of the same roles when interacting with the workload.
func getRoleHash(p corev1.Pod) (string, error) {
	if roleHash, ok := p.Annotations[podconstants.RoleHashAnnotation]; ok {
		return roleHash, nil
	}
	return utilpod.GenerateRoleHash(&p.Spec)
}

// Load loads all pods in the group
func (p *Pod) Load(ctx context.Context, c client.Client, key *types.NamespacedName) (*jobframework.LoadResult, error) {
	nsKey := strings.Split(key.Namespace, "/")

	if len(nsKey) == 1 {
		if err := c.Get(ctx, *key, &p.pod); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, err
			}
			return jobframework.NewLoadResult(true, false), nil
		}
		p.isFound = true

		// A single-pod request for a pod that now has a group name is stale. The
		// group name can be set after the pod is created, as the StatefulSet and
		// LeaderWorkerSet reconcilers do, and that update event queues the group
		// request. Retrying this one would fail until the pod is deleted.
		if groupName := utilpod.GetPodGroupName(&p.pod); groupName != "" {
			return nil, errStaleSinglePodRequest
		}

		return jobframework.NewLoadResult(!p.pod.DeletionTimestamp.IsZero(), true), nil
	}

	p.isGroup = true

	key.Namespace = nsKey[1]
	p.key = *key

	// Check the expectations before listing pods, otherwise a new pod can sneak in
	// and update the expectations after we've retrieved active pods from the store.
	p.satisfiedExcessPods = p.excessPodExpectations.Satisfied(ctrl.LoggerFrom(ctx), *key)

	if err := c.List(ctx, &p.list, client.MatchingFields{
		PodGroupNameCacheKey: key.Name,
	}, client.InNamespace(key.Namespace)); err != nil {
		return nil, err
	}

	if len(p.list.Items) > 0 {
		p.isFound = true
		p.pod = p.list.Items[0]
	}

	// If none of the pods in group are found,
	// the respective workload should be finalized
	if !p.isFound {
		return jobframework.NewLoadResult(true, false), nil
	}

	if features.Enabled(features.FinalizeTerminatingPodGroups) {
		// All group pods are terminating: once no Workload remains, finalize directly - re-creating one would re-adopt the group from admission-mutated specs and wedge finalizer removal (issue #15148).
		for i := range p.list.Items {
			if p.list.Items[i].DeletionTimestamp.IsZero() {
				// A live pod represents the group: the list order is not stable across reconciles, and a terminating pod can carry another queue-name or priority.
				p.pod = p.list.Items[i]
				return jobframework.NewLoadResult(false, p.isFound), nil
			}
		}
		// Any Workload still existing under the group name (even foreign-owned) blocks finalizing the group.
		wl := &kueue.Workload{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: p.key.Namespace, Name: p.key.Name}, wl); err == nil {
			return jobframework.NewLoadResult(false, p.isFound), nil
		} else if !apierrors.IsNotFound(err) {
			return nil, err
		}
		ctrl.LoggerFrom(ctx).V(3).Info("All pod group members are terminating and no Workload remains; treating the pod group as terminating")
		return jobframework.NewLoadResult(true, p.isFound), nil
	}

	return jobframework.NewLoadResult(false, p.isFound), nil
}

// fastAdmission determines if the pod is configured for fast admission based on specific annotations.
func (p *Pod) fastAdmission() bool {
	return p.pod.GetAnnotations()[podconstants.GroupFastAdmissionAnnotationKey] == podconstants.GroupFastAdmissionAnnotationValue
}

func (p *Pod) constructGroupPodSets(referenceOrder []kueue.PodSetReference) ([]kueue.PodSet, error) {
	if p.fastAdmission() {
		tc, err := p.groupTotalCount()
		if err != nil {
			return nil, err
		}

		podSets, err := constructGroupPodSetsFast(p.list.Items, tc)
		if err != nil {
			return nil, err
		}

		return reorderPodSets(podSets, referenceOrder), nil
	}

	return constructGroupPodSets(p.list.Items, referenceOrder)
}

func podSetReferenceOrder(podSets []kueue.PodSet) []kueue.PodSetReference {
	references := make([]kueue.PodSetReference, len(podSets))
	for i := range podSets {
		references[i] = podSets[i].Name
	}
	return references
}

func reorderPodSets(podSets []kueue.PodSet, referenceOrder []kueue.PodSetReference) []kueue.PodSet {
	podSetsByName := make(map[kueue.PodSetReference]kueue.PodSet, len(podSets))
	for _, podSet := range podSets {
		podSetsByName[podSet.Name] = podSet
	}

	result := make([]kueue.PodSet, 0, len(podSets))
	used := sets.New[kueue.PodSetReference]()

	for _, referenceName := range referenceOrder {
		if podSet, found := podSetsByName[referenceName]; found {
			result = append(result, podSet)
			used.Insert(podSet.Name)
		}
	}

	// Keep any PodSets that aren't present in the Workload so
	// equivalentToWorkload can detect them.
	for _, podSet := range podSets {
		if !used.Has(podSet.Name) {
			result = append(result, podSet)
		}
	}

	return result
}
func constructPodSets(p *corev1.Pod) ([]kueue.PodSet, error) {
	podSet, err := constructPodSet(p)
	if err != nil {
		return nil, err
	}
	return []kueue.PodSet{
		podSet,
	}, nil
}

func constructPodSet(p *corev1.Pod) (kueue.PodSet, error) {
	podSet := kueue.PodSet{
		Name:  kueue.DefaultPodSetName,
		Count: 1,
		Template: corev1.PodTemplateSpec{
			Spec: *p.Spec.DeepCopy(),
		},
	}
	if features.Enabled(features.TopologyAwareScheduling) {
		topologyRequest, err := jobframeworktas.NewPodSetTopologyRequest(
			&p.ObjectMeta).PodIndexLabel(
			new(kueue.PodGroupPodIndexLabel)).Build()
		if err != nil {
			return kueue.PodSet{}, err
		}
		podSet.TopologyRequest = topologyRequest
	}
	if features.Enabled(features.TASTopologySpreading) {
		if v, ok := p.Annotations[kueue.PodSetTopologySpreadingAnnotation]; ok {
			podSet.Template.Annotations = map[string]string{kueue.PodSetTopologySpreadingAnnotation: v}
		}
	}
	return podSet, nil
}

func constructGroupPodSetsFast(pods []corev1.Pod, groupTotalCount int) ([]kueue.PodSet, error) {
	for _, podInGroup := range pods {
		if !IsPodRunnableOrSucceeded(&podInGroup) {
			continue
		}
		roleHash, err := getRoleHash(podInGroup)
		if err != nil {
			return nil, fmt.Errorf("failed to calculate pod role hash: %w", err)
		}
		podSets, err := constructPodSets(&podInGroup)
		if err != nil {
			return nil, err
		}
		podSets[0].Name = kueue.NewPodSetReference(roleHash)
		podSets[0].Count = int32(groupTotalCount)
		return podSets, nil
	}

	return nil, errors.New("failed to find a runnable pod in the group")
}

// firstExceededResource returns the first resource the pod requests above the reservation.
// A resource absent from the reservation is treated as zero.
func firstExceededResource(pod *corev1.Pod, reserved resources.Requests) (corev1.ResourceName, bool) {
	actual := resources.NewRequestsFromPodSpec(&pod.Spec)
	if reserved == nil {
		reserved = resources.NewRequests()
	}
	for name, val := range actual.Iter() {
		if val.Cmp(reserved.ResourceValue(name)) > 0 {
			return name, true
		}
	}
	return "", false
}

// validatePodsBeforeUngating verifies that every gated pod fits the PodSet its
// role-hash annotation names, and returns the names of the pods that do not. The
// annotation is user-supplied and is treated as an untrusted PodSet name: it selects
// the reservation to check against, it does not assert anything about the pod.
// Verifying here rather than at admission means the pod is in its final shape
// (admission-check nodeSelectors already applied) and no pod annotation has to be
// rewritten to make the check sound. A pod exceeding its reservation gets a Warning
// event and is left gated instead of failing the group, so that such a pod cannot
// disrupt an already admitted group.
// The role bound comes from the effective PodSet spec, but an overhead recorded
// in the template takes precedence over the current RuntimeClass overhead. A
// RuntimeClass update may therefore keep a valid pod gated when the template
// did not record the overhead used at admission; this errs on the safe side.
// ResourceUsage can contain transformed resources, so it cannot be compared with
// Pod requests.
func validatePodsBeforeUngating(ctx context.Context, c client.Client, pods []corev1.Pod, wl *kueue.Workload, recorder events.EventRecorder) (sets.Set[string], error) {
	if !features.Enabled(features.PodIntegrationVerifyRoleRequests) {
		return nil, nil
	}
	if !slices.ContainsFunc(pods, func(pod corev1.Pod) bool { return isGated(&pod) }) {
		return nil, nil
	}
	in, errs := workload.ResolveAdjustmentInputs(ctx, c, wl)
	for _, err := range errs {
		ctrl.LoggerFrom(ctx).Error(err, "Could not resolve workload resource defaults", "workload", klog.KObj(wl))
	}
	effectiveSpecs := workload.EffectivePodSpecs(wl, in)
	podSpecs := make(map[kueue.PodSetReference]*corev1.PodSpec, len(wl.Spec.PodSets))
	for i := range wl.Spec.PodSets {
		// A RuntimeClass update must not increase the overhead allowed for an
		// existing role: its Pods and quota reservation may still use the old value.
		if overhead := wl.Spec.PodSets[i].Template.Spec.Overhead; len(overhead) > 0 {
			effectiveSpecs[i].Overhead = overhead.DeepCopy()
		}
		podSpecs[wl.Spec.PodSets[i].Name] = &effectiveSpecs[i]
	}
	oversized := sets.New[string]()
	for i := range pods {
		pod := &pods[i]
		if !isGated(pod) {
			continue
		}
		role, err := getRoleHash(*pod)
		if err != nil {
			return nil, errRoleHashCalculationForPod(pod.Name, err)
		}
		podSpec, found := podSpecs[kueue.NewPodSetReference(role)]
		if !found {
			return nil, fmt.Errorf("%w: no podset named %q for pod %q", podset.ErrInvalidPodsetInfo, role, pod.Name)
		}
		reserved := resources.NewRequestsFromPodSpec(podSpec)
		resourceName, exceeds := firstExceededResource(pod, reserved)
		if !exceeds {
			continue
		}
		msg := fmt.Sprintf("Pod %q requests more %s than podset %q reserves", pod.Name, resourceName, role)
		recorder.Eventf(pod, nil, corev1.EventTypeWarning, ReasonPodExceedsRoleRequests, "Admission", api.TruncateEventMessage(msg))
		oversized.Insert(pod.Name)
	}
	return oversized, nil
}

func errRoleHashCalculationForPod(podName string, err error) error {
	return fmt.Errorf("failed to calculate pod role hash for pod %q: %w", podName, err)
}

func errRoleHashCalculation(errs []error) error {
	return fmt.Errorf("failed to calculate pod role hash: %w", errors.Join(errs...))
}

type podSetWithShapeHash struct {
	podSet    kueue.PodSet
	shapeHash string
}

func constructGroupPodSets(pods []corev1.Pod, referenceOrder []kueue.PodSetReference) ([]kueue.PodSet, error) {
	var resultPodSets []podSetWithShapeHash

	for _, podInGroup := range pods {
		if !IsPodRunnableOrSucceeded(&podInGroup) {
			continue
		}

		roleHash, err := getRoleHash(podInGroup)
		if err != nil {
			return nil, fmt.Errorf("failed to calculate pod role hash: %w", err)
		}

		podRoleFound := false
		for psi := range resultPodSets {
			if string(resultPodSets[psi].podSet.Name) == roleHash {
				podRoleFound = true
				resultPodSets[psi].podSet.Count++

				break
			}
		}

		if !podRoleFound {
			podSet, err := constructPodSet(&podInGroup)
			if err != nil {
				return nil, err
			}

			shapeHash, err := utilpod.GenerateRoleHash(&podInGroup.Spec)
			if err != nil {
				return nil, fmt.Errorf("failed to calculate pod scheduling shape hash: %w", err)
			}

			podSet.Name = kueue.NewPodSetReference(roleHash)

			resultPodSets = append(resultPodSets, podSetWithShapeHash{
				podSet:    podSet,
				shapeHash: shapeHash,
			})
		}
	}

	if referenceOrder != nil {
		podSets := make([]kueue.PodSet, len(resultPodSets))
		for i := range resultPodSets {
			podSets[i] = resultPodSets[i].podSet
		}
		return reorderPodSets(podSets, referenceOrder), nil
	}

	slices.SortFunc(resultPodSets, func(a, b podSetWithShapeHash) int {
		if features.Enabled(features.PodGroupSchedulingShapeOrdering) {
			if byShape := cmp.Compare(a.shapeHash, b.shapeHash); byShape != 0 {
				return byShape
			}

			if byCount := cmp.Compare(a.podSet.Count, b.podSet.Count); byCount != 0 {
				return byCount
			}

			return cmp.Compare(string(a.podSet.Name), string(b.podSet.Name))
		}

		return cmp.Compare(string(a.podSet.Name), string(b.podSet.Name))
	})

	podSets := make([]kueue.PodSet, len(resultPodSets))
	for i := range resultPodSets {
		podSets[i] = resultPodSets[i].podSet
	}

	return podSets, nil
}

// validatePodGroupMetadata validates metadata of all members of the pod group
func (p *Pod) validatePodGroupMetadata(r events.EventRecorder, activePods []corev1.Pod) error {
	groupTotalCount, err := p.groupTotalCount()
	if err != nil {
		return err
	}

	_, err = utilpod.ReadUIntFromLabelBelowBound(p.Object(), kueue.PodGroupPodIndexLabel, groupTotalCount)
	if utilpod.IgnoreLabelNotFoundError(err) != nil {
		return err
	}

	originalQueue := jobframework.QueueName(p)

	if !p.fastAdmission() && len(activePods) < groupTotalCount {
		err := jobframework.UnretryableError("'%s' group has fewer runnable pods than expected", utilpod.GetPodGroupName(&p.pod))
		r.Eventf(p.Object(), nil, corev1.EventTypeWarning, jobframework.ReasonErrWorkloadCompose, "ErrWorkloadCompose", err.Error())
		return err
	}

	for _, podInGroup := range p.list.Items {
		// Skip failed pods
		if podInGroup.Status.Phase == corev1.PodFailed {
			continue
		}

		if podInGroupQueue := jobframework.QueueNameForObject(&podInGroup); podInGroupQueue != originalQueue {
			return jobframework.UnretryableError("pods '%s' and '%s' has different queue names: %s!=%s",
				p.pod.GetName(), podInGroup.GetName(),
				originalQueue, podInGroupQueue)
		}

		tc, err := strconv.Atoi(podInGroup.GetAnnotations()[podconstants.GroupTotalCountAnnotation])
		if err != nil {
			return fmt.Errorf("failed to extract '%s' annotation from the pod '%s': %w",
				podconstants.GroupTotalCountAnnotation,
				podInGroup.GetName(),
				err)
		}
		if tc != groupTotalCount {
			return jobframework.UnretryableError("pods '%s' and '%s' has different '%s' values: %d!=%d",
				p.pod.GetName(), podInGroup.GetName(),
				podconstants.GroupTotalCountAnnotation,
				groupTotalCount, tc)
		}
	}

	return nil
}

// partitionPods splits pods in the group into active and inactive pods
func (p *Pod) partitionPods() (active, inactive []corev1.Pod) {
	for i := range p.list.Items {
		if IsPodRunnableOrSucceeded(&p.list.Items[i]) {
			active = append(active, p.list.Items[i])
		} else {
			inactive = append(inactive, p.list.Items[i])
		}
	}
	return active, inactive
}

// shouldFinalizeNow reports whether a group pod's finalizer can be removed as part of this
// Stop() call rather than waiting for FindMatchingWorkloads. Deletion always qualifies. An
// eviction only qualifies for serving groups (issue #13830): a batch pod that succeeds
// mid-eviction must stay listed for the group's "all succeeded" accounting, whereas a serving
// group has no such accounting and would otherwise deadlock same-name (StatefulSet) replacements.
// stopJob() rewrites StopReasonWorkloadEvicted into a compound reason, hence the prefix check.
func (p *Pod) shouldFinalizeNow(pod *corev1.Pod, stopReason jobframework.StopReason) bool {
	isDeletion := stopReason == jobframework.StopReasonWorkloadDeleted
	isServingEviction := p.isServing() && strings.HasPrefix(string(stopReason), string(jobframework.StopReasonWorkloadEvicted))
	return p.isGroup && (isDeletion || (isServingEviction && utilpod.IsTerminated(pod)))
}

// IsPodRunnableOrSucceeded returns whether the Pod can eventually run, is Running or Succeeded.
// A Pod cannot run if it's gated or has no node assignment while having a deletionTimestamp.
// For serving groups, a terminated pod that's being deleted also can't run, even if it kept
// its NodeName - see shouldFinalizeNow for why this is scoped to serving groups.
func IsPodRunnableOrSucceeded(p *corev1.Pod) bool {
	if !p.DeletionTimestamp.IsZero() {
		serving := p.Annotations[podconstants.GroupServingAnnotationKey] == podconstants.GroupServingAnnotationValue
		if len(p.Spec.NodeName) == 0 || (serving && utilpod.IsTerminated(p)) {
			return false
		}
	}
	return p.Status.Phase != corev1.PodFailed
}

// lastActiveTime returns the last timestamp on which the pod was observed active:
// - the time the pod was declared Failed
// - the deletion time
func lastActiveTime(clock clock.Clock, p *corev1.Pod) time.Time {
	now := clock.Now()
	lastTransition := metav1.NewTime(now)
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.ContainersReady {
			if c.Status == corev1.ConditionFalse && c.Reason == string(corev1.PodFailed) {
				lastTransition = c.LastTransitionTime
			}
			break
		}
	}
	deletionTime := ptr.Deref(p.DeletionTimestamp, metav1.NewTime(now))
	if lastTransition.Before(&deletionTime) {
		return lastTransition.Time
	}
	return deletionTime.Time
}

// sortInactivePods sorts the provided pods slice based on:
// - finalizer state (pods with finalizers are first)
// - lastActiveTime (pods that were active last are first)
// - creation timestamp (newer pods are first)
func sortInactivePods(clock clock.Clock, inactivePods []corev1.Pod) {
	slices.SortFunc(inactivePods, func(pi, pj corev1.Pod) int {
		return cmputil.LazyOr(
			func() int {
				return cmputil.CompareBool(
					slices.Contains(pj.Finalizers, podconstants.PodFinalizer),
					slices.Contains(pi.Finalizers, podconstants.PodFinalizer),
				)
			},
			func() int {
				return lastActiveTime(clock, &pj).Compare(lastActiveTime(clock, &pi))
			},
			func() int {
				return pi.CreationTimestamp.Compare(pj.CreationTimestamp.Time)
			},
		)
	})
}

// sortActivePods sorts the provided pods slice based on:
// - finalizer state (pods with no finalizers are last)
// - gated state (pods that are still gated are last)
// - creation timestamp (newer pods are last)
func sortActivePods(activePods []corev1.Pod) {
	// Sort active pods by creation timestamp
	slices.SortFunc(activePods, func(pi, pj corev1.Pod) int {
		return cmputil.LazyOr(
			func() int {
				// Prefer to keep pods that have a finalizer.
				return cmputil.CompareBool(
					slices.Contains(pj.Finalizers, podconstants.PodFinalizer),
					slices.Contains(pi.Finalizers, podconstants.PodFinalizer),
				)
			},
			func() int {
				// Prefer to keep pods that aren't gated.
				return cmputil.CompareBool(
					isGated(&pi),
					isGated(&pj),
				)
			},
			func() int {
				return pi.CreationTimestamp.Compare(pj.CreationTimestamp.Time)
			},
		)
	})
}

// removePodFinalizers removes the Kueue finalizer from the Pod. It returns true if the Pod had this finalizer.
//
// The patch includes the resourceVersion of the Pod, so it cannot delete finalizers that another client
// added after Kueue read the Pod. If the API server rejects the patch with a conflict, the function gets
// the latest Pod and tries again, up to a limited number of times.
func removePodFinalizers(ctx context.Context, c client.Client, pod *corev1.Pod) (bool, error) {
	var removed bool
	err := clientutil.Patch(ctx, c, pod, func() (bool, error) {
		removed = controllerutil.RemoveFinalizer(pod, podconstants.PodFinalizer)
		return removed, nil
	}, clientutil.WithRetryOnConflict())

	return removed, err
}

// reportExcessPodDeleted counts a deleted excess pod. Call it after the delete,
// so a ClusterQueue deleted meanwhile is not recorded again after its metrics
// were cleared. Without a scheduler cache, the pod is counted with an empty
// ClusterQueue.
func (p *Pod) reportExcessPodDeleted(lqKey utilqueue.LocalQueueReference) {
	report := func(cqName kueue.ClusterQueueReference) {
		metrics.ReportExcessPodDeleted(cqName, p.customLabels.CQGet(cqName), p.roleTracker)
	}
	if p.schedulerCache == nil {
		report("")
		return
	}
	p.schedulerCache.RecordClusterQueueMetricsForLocalQueue(lqKey, report)
}

func (p *Pod) removeExcessPods(ctx context.Context, c client.Client, r events.EventRecorder, extraPods []corev1.Pod) error {
	if len(extraPods) == 0 {
		return nil
	}

	log := ctrl.LoggerFrom(ctx)
	lqKey := utilqueue.NewLocalQueueReference(p.pod.Namespace, jobframework.QueueName(p))

	// Extract all the latest created extra pods
	extraPodsUIDs := utilslices.Map(extraPods, func(p *corev1.Pod) types.UID { return p.UID })
	p.excessPodExpectations.ExpectUIDs(log, p.key, extraPodsUIDs)

	// Finalize and delete the active pods created last
	err := parallelize.Until(ctx, len(extraPods), func(i int) error {
		pod := &extraPods[i]

		removed, err := removePodFinalizers(ctx, c, pod)
		if err != nil {
			// We won't observe this cleanup in the event handler.
			p.excessPodExpectations.ObservedUID(log, p.key, pod.UID)
			return err
		}
		if !removed && !pod.DeletionTimestamp.IsZero() {
			// Nothing was patched or deleted, so don't wait for an event that may come only when the pod is gone.
			p.excessPodExpectations.ObservedUID(log, p.key, pod.UID)
		}
		if removed {
			log.V(3).Info("Finalized excess pod in group", "pod", klog.KObj(pod))
		}

		if pod.DeletionTimestamp.IsZero() {
			if err := c.Delete(ctx, pod); err != nil {
				// We won't observe this cleanup in the event handler.
				p.excessPodExpectations.ObservedUID(log, p.key, pod.UID)
				return err
			}
			log.V(3).Info("Requested deletion of excess pod in group", "pod", klog.KObj(pod))
			r.Eventf(pod, nil, corev1.EventTypeNormal, ReasonExcessPodDeleted, "ExcessPodDeleted", "Excess pod deleted")
			p.reportExcessPodDeleted(lqKey)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

func (p *Pod) finalizePods(ctx context.Context, c client.Client, extraPods []corev1.Pod) error {
	if len(extraPods) == 0 {
		return nil
	}

	log := ctrl.LoggerFrom(ctx)

	// Extract all the latest created extra pods
	extraPodsUIDs := utilslices.Map(extraPods, func(p *corev1.Pod) types.UID { return p.UID })
	p.excessPodExpectations.ExpectUIDs(log, p.key, extraPodsUIDs)

	err := parallelize.Until(ctx, len(extraPods), func(i int) error {
		pod := &extraPods[i]

		removed, err := removePodFinalizers(ctx, c, pod)
		if err != nil || !removed {
			// We won't observe this cleanup in the event handler.
			p.excessPodExpectations.ObservedUID(log, p.key, pod.UID)
			return err
		}
		log.V(3).Info("Finalized pod in group", "pod", klog.KObj(pod))
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

func (p *Pod) EnsureWorkloadOwnedByAllMembers(ctx context.Context, c client.Client, r events.EventRecorder, workload *kueue.Workload) error {
	if !p.isGroup {
		return jobframework.EnsurePrebuiltWorkloadOwnership(ctx, c, workload, &p.pod)
	}

	oldOwnersCnt := len(workload.GetOwnerReferences())
	for _, pod := range p.list.Items {
		if err := controllerutil.SetOwnerReference(&pod, workload, c.Scheme()); err != nil {
			return err
		}
	}
	newOwnersCnt := len(workload.GetOwnerReferences())
	if addedOwnersCnt := newOwnersCnt - oldOwnersCnt; addedOwnersCnt > 0 {
		if logV := ctrl.LoggerFrom(ctx).V(4); logV.Enabled() {
			logV.Info("Adding owner references for workload", "workload", klog.KObj(workload), "count", addedOwnersCnt)
		}
		err := c.Update(ctx, workload)
		if err == nil {
			r.Eventf(workload, nil, corev1.EventTypeNormal, ReasonOwnerReferencesAdded, "OwnerReferencesAdded", "Added %d owner reference(s)", addedOwnersCnt)
		}
		return err
	}
	return nil
}

func (p *Pod) getByKey(
	keysToCopy []string,
	extractValueMap func(*corev1.Pod) map[string]string,
	mismatchErr error,
) (map[string]string, error) {
	if len(keysToCopy) == 0 {
		return nil, nil
	}
	if !p.isGroup {
		return utilmaps.FilterKeys(extractValueMap(&p.pod), keysToCopy), nil
	}
	workloadMap := make(map[string]string, len(keysToCopy))
	for _, pod := range p.list.Items {
		for _, key := range keysToCopy {
			valuePod, foundInPod := extractValueMap(&pod)[key]
			valueWorkload, foundInWorkload := workloadMap[key]
			if foundInPod && foundInWorkload && (valuePod != valueWorkload) {
				return nil, fmt.Errorf("%w: %q", mismatchErr, key)
			}
			if foundInPod {
				workloadMap[key] = valuePod
			}
		}
	}
	return workloadMap, nil
}

func (p *Pod) ConstructComposableWorkload(ctx context.Context, c client.Client, r events.EventRecorder, labelKeysToCopy, annotationsToCopy sets.Set[string]) (*kueue.Workload, error) {
	if !p.isGroup {
		wl, err := jobframework.ConstructWorkload(ctx, c, p, labelKeysToCopy, annotationsToCopy)
		if err != nil {
			return nil, err
		}
		if features.Enabled(features.DeploymentJobUIDLabel) {
			if err := p.applyDeploymentJobUID(ctx, c, wl); err != nil {
				return nil, err
			}
		}
		return wl, nil
	}

	var terminatingPods []corev1.Pod
	if features.Enabled(features.FinalizeTerminatingPodGroups) {
		terminatingPods = p.dropTerminatingPods()
	}

	activePods, inactivePods := p.partitionPods()

	if err := p.finalizePods(ctx, c, append(inactivePods, terminatingPods...)); err != nil {
		return nil, err
	}

	err := p.validatePodGroupMetadata(r, activePods)
	if err != nil {
		return nil, err
	}

	groupTotalCount, err := p.groupTotalCount()
	if err != nil {
		return nil, err
	}

	// Cleanup extra pods if there's any
	if excessPodsCount := len(activePods) - groupTotalCount; excessPodsCount > 0 {
		sortActivePods(activePods)
		err = p.removeExcessPods(ctx, c, r, activePods[len(activePods)-excessPodsCount:])
		if err != nil {
			return nil, err
		}
		p.list.Items = activePods[:len(activePods)-excessPodsCount]
	}

	podSets, err := jobframework.JobPodSets(ctx, p, nil)
	if err != nil {
		if jobframework.IsUnretryableError(err) {
			r.Eventf(p.Object(), nil, corev1.EventTypeWarning, jobframework.ReasonErrWorkloadCompose, "ErrWorkloadCompose", api.TruncateEventMessage(err.Error()))
		}
		return nil, err
	}
	if len(podSets) > jobframework.MaxPodSets {
		return nil, errIncorrectGroupRoleCount
	}

	wl := NewGroupWorkload(p.workloadName(), p.Object(), podSets, nil, nil)

	for _, pod := range p.list.Items {
		if err := controllerutil.SetOwnerReference(&pod, wl, c.Scheme()); err != nil {
			return nil, err
		}
	}

	labelsToCopy, err := p.getByKey(
		sets.List(labelKeysToCopy),
		func(pod *corev1.Pod) map[string]string { return pod.Labels },
		errPodGroupLabelsMismatch,
	)
	if err != nil {
		return nil, err
	}
	utilmaps.Copy(&wl.Labels, labelsToCopy)

	annotationsToCopyList, err := p.getByKey(
		sets.List(annotationsToCopy),
		func(pod *corev1.Pod) map[string]string { return pod.Annotations },
		errPodGroupAnnotationsMismatch,
	)
	if err != nil {
		return nil, err
	}
	utilmaps.Copy(&wl.Annotations, annotationsToCopyList)
	return wl, nil
}

// dropTerminatingPods removes from the group the pods that are being deleted but still count as
// runnable, and returns them. Such a pod never runs again, but its spec carries the placement of
// its earlier admission, so it must not shape a new Workload.
func (p *Pod) dropTerminatingPods() []corev1.Pod {
	var terminatingPods []corev1.Pod
	p.list.Items = slices.DeleteFunc(p.list.Items, func(pod corev1.Pod) bool {
		terminating := !pod.DeletionTimestamp.IsZero() && IsPodRunnableOrSucceeded(&pod)
		if terminating {
			terminatingPods = append(terminatingPods, pod)
		}
		return terminating
	})
	return terminatingPods
}

// applyDeploymentJobUID replaces the Pod UID that ConstructWorkload put in the job-uid
// label with the UID of the Deployment the Pod belongs to, so that every Workload of one
// Deployment shares a single value. The ancestor walk yields only an object Kueue manages
// on the user's behalf, so its type is what decides whether the Deployment UID applies.
func (p *Pod) applyDeploymentJobUID(ctx context.Context, c client.Client, wl *kueue.Workload) error {
	if p.integrationManager == nil {
		return nil
	}
	// The annotation value is free-form and may refer to an external controller.
	if p.pod.Annotations[podconstants.SuspendedByParentAnnotation] != deploymentconstants.FrameworkName {
		return nil
	}

	ancestor, err := p.integrationManager.FindAncestorJobManagedByKueue(ctx, c, &p.pod, p.manageJobsWithoutQueueName)
	if err != nil {
		return err
	}
	deployment, ownedByDeployment := ancestor.(*appsv1.Deployment)
	if !ownedByDeployment {
		return nil
	}

	if wl.Labels == nil {
		wl.Labels = make(map[string]string, 1)
	}
	wl.Labels[ctrlconstants.JobUIDLabel] = string(deployment.UID)
	return nil
}

func (p *Pod) workloadName() string {
	if prebuiltWorkloadName := jobframework.PrebuiltWorkloadNameFor(p.Object()); prebuiltWorkloadName != "" {
		return prebuiltWorkloadName
	}

	if !p.isGroup {
		return GetWorkloadNameForPod(p.pod.GetName(), p.pod.GetUID())
	}

	return utilpod.GetPodGroupName(&p.pod)
}

func (p *Pod) ListChildWorkloads(ctx context.Context, c client.Client, key types.NamespacedName) (*kueue.WorkloadList, error) {
	log := ctrl.LoggerFrom(ctx)

	workloads := &kueue.WorkloadList{}

	// Get related workloads for the pod group
	if p.isGroup {
		workload := &kueue.Workload{}
		if err := c.Get(ctx, types.NamespacedName{Name: key.Name, Namespace: key.Namespace}, workload); err != nil {
			if apierrors.IsNotFound(err) {
				return workloads, nil
			}
			return nil, fmt.Errorf("getting related workload for the pod group: %w", err)
		}

		// The Workload named after the group is a child only if the group owns it. A pod
		// group adds only non-controller owner references to its Workload, prebuilt ones
		// included, so a controller reference means another object owns it. The
		// is-group-workload annotation doesn't change that, since whoever creates the
		// Workload can set it.
		if features.Enabled(features.PodIntegrationValidateGroupOwner) && metav1.GetControllerOfNoCopy(workload) != nil {
			log.V(3).Info("Workload with the pod group name is controlled by another object, so it is not a child of the pod group",
				"workload", klog.KObj(workload))
			return workloads, nil
		}

		workloads.Items = []kueue.Workload{*workload}
		return workloads, nil
	}

	// List related workloads for the single pod
	if err := c.List(ctx, workloads, client.InNamespace(key.Namespace),
		client.MatchingFields{jobframework.OwnerReferenceIndexKey(gvk): key.Name}); err != nil {
		return nil, fmt.Errorf("listing related workloads for the single pod: %w", err)
	}

	return workloads, nil
}

func (p *Pod) FindMatchingWorkloads(ctx context.Context, c client.Client, r events.EventRecorder) (*kueue.Workload, []*kueue.Workload, error) {
	log := ctrl.LoggerFrom(ctx)

	groupName := utilpod.GetPodGroupName(&p.pod)
	if groupName == "" {
		return jobframework.FindMatchingWorkloads(ctx, c, p)
	}

	// Find a matching workload first if there is one.
	workload := &kueue.Workload{}
	if err := c.Get(ctx, types.NamespacedName{Name: groupName, Namespace: p.pod.GetNamespace()}, workload); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("getting related workload: %w", err)
	}

	// Only adopt Workloads created by the pod-group framework. Refuse without putting the
	// foreign Workload in toDelete, or the reconciler would delete the victim's Workload.
	if features.Enabled(features.PodIntegrationValidateGroupOwner) &&
		workload.Annotations[podconstants.IsGroupWorkloadAnnotationKey] != podconstants.IsGroupWorkloadAnnotationValue {
		log.V(4).Info("Existing workload with the pod group name was not created by the pod group framework; refusing adoption",
			"workload", klog.KObj(workload))
		r.Eventf(&p.pod, nil, corev1.EventTypeWarning, ReasonWorkloadNameConflict, "Admission",
			"A Workload named %q already exists but is not a pod group workload; this pod group cannot be admitted", groupName)
		// A refused group is never ungated, so its pods stay gated and unschedulable. Without
		// stripping the finalizer here, deleting them leaves them Terminating forever.
		if _, inactivePods := p.partitionPods(); len(inactivePods) > 0 {
			if err := p.finalizePods(ctx, c, inactivePods); err != nil {
				return nil, nil, err
			}
		}
		return nil, nil, errNotPodGroupWorkload
	}

	defaultDuration := int32(-1)
	if ptr.Deref(workload.Spec.MaximumExecutionTimeSeconds, defaultDuration) != ptr.Deref(jobframework.MaximumExecutionTimeSeconds(p), defaultDuration) {
		return nil, []*kueue.Workload{workload}, nil
	}

	// Cleanup excess pods for each workload pod set (role)
	activePods, inactivePods := p.partitionPods()

	var absentPods int
	var keptPods []corev1.Pod
	var excessActivePods []corev1.Pod
	var replacedInactivePods []corev1.Pod

	for _, ps := range workload.Spec.PodSets {
		// Find all the active and inactive pods of the role
		var roleHashErrors []error
		hasRoleFunc := func(p *corev1.Pod) bool {
			hash, err := getRoleHash(*p)
			if err != nil {
				roleHashErrors = append(roleHashErrors, err)
				return false
			}
			return hash == string(ps.Name)
		}
		roleActivePods := utilslices.Pick(activePods, hasRoleFunc)
		roleInactivePods := utilslices.Pick(inactivePods, hasRoleFunc)
		if len(roleHashErrors) > 0 {
			return nil, nil, errRoleHashCalculation(roleHashErrors)
		}

		absentPods += p.countAbsentPods(ps, len(roleActivePods))

		if excessCount := len(roleActivePods) - int(ps.Count); excessCount > 0 {
			sortActivePods(roleActivePods)
			excessActivePods = append(excessActivePods, roleActivePods[len(roleActivePods)-excessCount:]...)
			keptPods = append(keptPods, roleActivePods[:len(roleActivePods)-excessCount]...)
		} else {
			keptPods = append(keptPods, roleActivePods...)
		}

		if finalizeablePodsCount := min(len(roleInactivePods), len(roleInactivePods)+len(roleActivePods)-int(ps.Count)); finalizeablePodsCount > 0 {
			sortInactivePods(p.clock, roleInactivePods)
			replacedInactivePods = append(replacedInactivePods, roleInactivePods[len(roleInactivePods)-finalizeablePodsCount:]...)
			keptPods = append(keptPods, roleInactivePods[:len(roleInactivePods)-finalizeablePodsCount]...)
		} else {
			keptPods = append(keptPods, roleInactivePods...)
		}
	}

	jobPodSets, err := constructGroupPodSets(keptPods, podSetReferenceOrder(workload.Spec.PodSets))
	if err != nil {
		return nil, nil, err
	}

	if len(keptPods) == 0 || !p.equivalentToWorkload(workload, jobPodSets) {
		return nil, []*kueue.Workload{workload}, nil
	}

	// Do not clean up more pods until observing previous operations
	if !p.satisfiedExcessPods {
		return nil, nil, errPendingOps
	}

	p.absentPods = absentPods
	p.list.Items = keptPods
	if err := p.EnsureWorkloadOwnedByAllMembers(ctx, c, r, workload); err != nil {
		return nil, nil, err
	}

	if err := p.removeExcessPods(ctx, c, r, excessActivePods); err != nil {
		return nil, nil, err
	}

	if err := p.finalizePods(ctx, c, replacedInactivePods); err != nil {
		return nil, nil, err
	}
	return workload, []*kueue.Workload{}, nil
}

func (p *Pod) countAbsentPods(ps kueue.PodSet, activePods int) int {
	if p.fastAdmission() {
		if ps.Count > 0 && activePods == 0 {
			return 1
		}
		return 0
	}
	return max(0, int(ps.Count)-activePods)
}

func (p *Pod) equivalentToWorkload(wl *kueue.Workload, jobPodSets []kueue.PodSet) bool {
	workloadFinished := workload.IsFinished(wl)

	if wl.GetName() != p.workloadName() {
		return false
	}

	if !workloadFinished && len(wl.Spec.PodSets) < len(jobPodSets) {
		return false
	}

	// Match the current state of pod sets
	// to the pod set info in the workload
	j := -1
	for i := range jobPodSets {
		for j++; j < len(wl.Spec.PodSets); j++ {
			if jobPodSets[i].Name == wl.Spec.PodSets[j].Name {
				break
			}
		}
		// If actual pod set info has a role that workload doesn't have,
		// consider workload not an equivalent to the pod group
		if j == len(wl.Spec.PodSets) {
			return false
		}
		// Check counts for found pod sets
		if !workloadFinished && wl.Spec.PodSets[j].Count < jobPodSets[i].Count {
			return false
		}
	}

	return true
}

func (p *Pod) isServing() bool {
	return p.isGroup && p.pod.Annotations[podconstants.GroupServingAnnotationKey] == podconstants.GroupServingAnnotationValue
}

func (p *Pod) isReclaimable() bool {
	return p.isGroup && !p.isServing()
}

func (p *Pod) ReclaimablePods(ctx context.Context, _ client.Client) ([]kueue.ReclaimablePod, error) {
	if !p.isReclaimable() {
		return []kueue.ReclaimablePod{}, nil
	}

	var result []kueue.ReclaimablePod
	for _, pod := range p.list.Items {
		if pod.Status.Phase == corev1.PodSucceeded {
			roleHash, err := getRoleHash(pod)
			if err != nil {
				return nil, err
			}

			roleFound := false
			for i := range result {
				if string(result[i].Name) == roleHash {
					result[i].Count++
					roleFound = true
				}
			}

			if !roleFound {
				result = append(result, kueue.ReclaimablePod{Name: kueue.NewPodSetReference(roleHash), Count: 1})
			}
		}
	}

	return result, nil
}

func (p *Pod) CustomWorkloadConditions(wl *kueue.Workload) ([]metav1.Condition, bool) {
	var (
		conditions           []metav1.Condition
		needToUpdateWorkload bool
	)
	if condition, updated := p.waitingForReplacementPodsCondition(wl); condition != nil {
		conditions = append(conditions, *condition)
		if updated {
			needToUpdateWorkload = true
		}
	}
	return conditions, needToUpdateWorkload
}

func (p *Pod) waitingForReplacementPodsCondition(wl *kueue.Workload) (*metav1.Condition, bool) {
	if !p.isGroup {
		return nil, false
	}

	replCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadWaitingForReplacementPods)
	replCondStatus := p.absentPods > 0

	// Nothing to change.
	if replCond == nil && !replCondStatus {
		return nil, false
	}

	var updated bool

	if replCond == nil {
		replCond = &metav1.Condition{
			Type: kueue.WorkloadWaitingForReplacementPods,
		}
		updated = true
	} else {
		replCond = replCond.DeepCopy()
	}

	if replCondStatus {
		if evictCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadEvicted); evictCond != nil && evictCond.Status == metav1.ConditionTrue {
			if replCond.Reason != evictCond.Reason {
				replCond.Reason = evictCond.Reason
				updated = true
			}
			if replCond.Message != evictCond.Message {
				replCond.Message = evictCond.Message
				updated = true
			}
		} else if replCond.Status != metav1.ConditionTrue {
			replCond.Reason = WorkloadPodsFailed
			replCond.Message = "Some Failed pods need replacement"
			updated = true
		}

		if replCond.Status != metav1.ConditionTrue {
			replCond.Status = metav1.ConditionTrue
			updated = true
		}
	} else if replCond.Status != metav1.ConditionFalse {
		replCond.Status = metav1.ConditionFalse
		replCond.Reason = kueue.WorkloadPodsReady
		replCond.Message = "No pods need replacement"
		updated = true
	}

	if updated {
		replCond.ObservedGeneration = wl.Generation
		replCond.LastTransitionTime = metav1.NewTime(p.clock.Now())
	}

	return replCond, updated
}

func (p *Pod) EquivalentToWorkload(ctx context.Context, c client.Client, wl *kueue.Workload) (bool, error) {
	if !p.isGroup {
		return jobframework.EquivalentToWorkload(ctx, c, p, wl)
	}

	podSets, err := p.constructGroupPodSets(podSetReferenceOrder(wl.Spec.PodSets))
	if err != nil {
		return false, err
	}

	return p.equivalentToWorkload(wl, podSets), nil
}

func GetWorkloadNameForPod(podName string, podUID types.UID) string {
	return jobframework.GetWorkloadNameForOwnerWithGVK(podName, podUID, gvk)
}

func NewGroupWorkload(name string, obj client.Object, podSets []kueue.PodSet, labelKeysToCopy, annotationsToCopy sets.Set[string]) *kueue.Workload {
	wl := jobframework.NewWorkload(name, obj, podSets, labelKeysToCopy, annotationsToCopy)
	wl.Annotations[podconstants.IsGroupWorkloadAnnotationKey] = podconstants.IsGroupWorkloadAnnotationValue

	if features.Enabled(features.AdmissionGatedBy) {
		jobframework.PropagateAdmissionGatedByAnnotation(obj, wl)
	}

	return wl
}

func isGated(pod *corev1.Pod) bool {
	return utilpod.HasGate(pod, podconstants.SchedulingGateName)
}

func prepare(log logr.Logger, pod *corev1.Pod, info podset.PodSetInfo) error {
	// A scheduling gate cannot be added to an existing Pod.
	info.SchedulingGates = slices.DeleteFunc(slices.Clone(info.SchedulingGates), func(g corev1.PodSchedulingGate) bool {
		return g.Name == kueuealpha.CapacityBufferSchedulingGate
	})
	if err := podset.Merge(log, &pod.ObjectMeta, &pod.Spec, info); err != nil {
		return err
	}
	utilpod.Ungate(pod, podconstants.SchedulingGateName)
	// Remove the TopologySchedulingGate if the Pod is scheduled without using TAS
	found := slices.ContainsFunc(info.SchedulingGates, func(g corev1.PodSchedulingGate) bool {
		return g.Name == kueue.TopologySchedulingGate
	})
	if !found {
		utilpod.Ungate(pod, kueue.TopologySchedulingGate)
	}
	return nil
}

func gate(pod *corev1.Pod) bool {
	return utilpod.Gate(pod, podconstants.SchedulingGateName)
}
