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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/podset"
	"sigs.k8s.io/kueue/pkg/util/equality"
)

// GenericJob is a required interface that must be implemented by all jobs
// managed by Kueue's jobframework.
type GenericJob interface {
	// Object returns the job instance.
	Object() client.Object

	// IsSuspended returns whether the job is suspended.
	IsSuspended() bool

	// Suspend suspends the job.
	Suspend()

	// RunWithPodSetsInfo injects node affinity and pod set counts extracted
	// from the workload into the job and unsuspends it.
	RunWithPodSetsInfo(ctx context.Context, c client.Client, podSetsInfo []podset.PodSetInfo) error

	// RestorePodSetsInfo restores the original node affinity and pod set counts of the job.
	// It returns whether any change was made. On a pod set count mismatch it logs
	// and returns false without applying any change.
	RestorePodSetsInfo(ctx context.Context, podSetsInfo []podset.PodSetInfo) bool

	// Finished returns whether the job is completed or failed.
	// The message describes the condition, and success indicates completion status.
	// Observed generation of the workload is set by the jobframework.
	Finished(ctx context.Context) (message string, success, finished bool)

	// PodSets builds workload pod sets corresponding to the job.
	PodSets(ctx context.Context, c client.Client) ([]kueue.PodSet, error)

	// IsActive returns true if there are any running pods.
	IsActive() bool

	// PodsReady indicates whether all job-derived pods are ready.
	// For an elastic job, it should only consider the Pods admitted by the latest
	// admitted Workload slice, and ignore the Pods of a pending scale-up, such as
	// scheduling-gated Pods. While a replacement slice is pending, Kueue records
	// PodsReady on the admitted slice and evaluates the PodsReady timeout there.
	PodsReady(ctx context.Context, c client.Client, options ...PodsReadyOption) bool

	// GVK returns the GroupVersionKind for the job.
	GVK() schema.GroupVersionKind
}

type podsReadyOptions struct {
	workload *kueue.Workload
}

// PodsReadyOption configures GenericJob.PodsReady.
type PodsReadyOption func(*podsReadyOptions)

// WithWorkload sets the admitted Workload slice whose Pods are evaluated for readiness.
func WithWorkload(wl *kueue.Workload) PodsReadyOption {
	return func(options *podsReadyOptions) {
		options.workload = wl
	}
}

// PodsReadyWorkload returns the Workload configured by the given options.
// When multiple options specify a Workload, the last one is used.
func PodsReadyWorkload(options ...PodsReadyOption) *kueue.Workload {
	var opts podsReadyOptions
	for _, option := range options {
		option(&opts)
	}
	return opts.workload
}

// JobWithPodLabelSelector is an optional interface that should be implemented by generic jobs
// when pod label selector information is needed.
type JobWithPodLabelSelector interface {
	// PodLabelSelector returns the label selector used by pods for the job.
	PodLabelSelector() string
}

// JobWithReclaimablePods is an optional interface that should be implemented by generic jobs
// when reclaimable pod information is needed.
type JobWithReclaimablePods interface {
	// ReclaimablePods returns the list of reclaimable pods.
	//
	// Note: for Jobs with ordered Pods that support elastic scaling, implementations
	// must account for which ranks remain after scaling down to prevent quota leaks.
	// See the batch Job implementation and kueue#12958, kueue#13117.
	ReclaimablePods(ctx context.Context, c client.Client) ([]kueue.ReclaimablePod, error)
}

// JobWithPartialPreemption is an optional interface implemented by elastic integrations that choose
// which Pods to evict when a partial-preemption request is set on their Workload. Without it,
// Kueue evicts no Pods for the integration.
type JobWithPartialPreemption interface {
	// PodsToReclaim returns the running Pods to evict so each PodSet shrinks to its target. wl is the
	// admitted Workload; integrations use it to find the job's Pods. The integration picks which Pods
	// leave. Terminating or gated Pods must not be returned.
	PodsToReclaim(ctx context.Context, c client.Client, wl *kueue.Workload, targets map[kueue.PodSetReference]int32) ([]*corev1.Pod, error)
}

// JobWithCustomStop is an optional interface that should be implemented by generic jobs
// when a custom stop procedure is needed.
type JobWithCustomStop interface {
	// Stop implements a custom stop procedure.
	// The function should be idempotent and must not perform any API calls if the job is already stopped.
	// Returns whether the Job was stopped by this call or an error.
	Stop(ctx context.Context, c client.Client, podSetsInfo []podset.PodSetInfo, stopReason StopReason, eventMsg string) (bool, error)
}

// JobWithPendingStop is an optional interface for jobs whose Stop can return
// before it has restored the PodSetsInfo, for example while the job's Pods are
// still terminating.
//
// IsStopPending only reports whether such a stop is still in progress; it does
// not stop the job. While it reports true, the reconciler keeps the finalizer
// of a Workload that is being deleted, so a later Stop can still restore the
// PodSetsInfo from it. An implementation must make sure the job is reconciled
// again once the stop can complete, for example through a status update the
// reconciler watches.
type JobWithPendingStop interface {
	IsStopPending() bool
}

// JobWithFinalize is an optional interface that should be implemented by generic jobs
// when custom finalization logic is needed for a job after it has finished.
type JobWithFinalize interface {
	Finalize(ctx context.Context, c client.Client) error
}

// JobWithSkip is an optional interface that should be implemented by generic jobs
// when reconciliation should be skipped depending on the job's state.
type JobWithSkip interface {
	Skip(ctx context.Context) bool
}

// JobWithOnHold is an optional interface that should be implemented by generic jobs
// when the job can request its Workload to be put on hold.
type JobWithOnHold interface {
	// IsOnHold returns whether the job should be put on hold.
	IsOnHold() bool
}

// JobWithPriorityClass is an optional interface that should be implemented by generic jobs
// when a custom priority class is needed.
type JobWithPriorityClass interface {
	// PriorityClass returns the name of the job's priority class.
	PriorityClass() string
}

// JobWithCustomValidation is an optional interface that allows custom webhook validation
// for jobs that use BaseWebhook.
type JobWithCustomValidation interface {
	// ValidateOnCreate returns a list of webhook create validation errors.
	ValidateOnCreate(ctx context.Context) (field.ErrorList, error)

	// ValidateOnUpdate returns a list of webhook update validation errors.
	ValidateOnUpdate(ctx context.Context, oldJob GenericJob) (field.ErrorList, error)
}

// LoadResult contains the result of loading a job.
type LoadResult struct {
	// ShouldFinalize indicates whether the Workload corresponding to the Job should be finalized,
	// i.e. have "resource-in-use" removed.
	ShouldFinalize bool
	// Found indicates whether the Job exists, or at least one member of the composable job exists.
	Found bool
}

func NewLoadResult(shouldFinalize bool, found bool) *LoadResult {
	return &LoadResult{ShouldFinalize: shouldFinalize, Found: found}
}

// ComposableJob is an optional interface that should be implemented by generic jobs
// composed of multiple API objects.
type ComposableJob interface {
	// Load loads all members of the composable job.
	Load(ctx context.Context, c client.Client, key *types.NamespacedName) (*LoadResult, error)

	// Run unsuspends all members of the ComposableJob and injects node affinity
	// with pod set counts extracted from the workload into all members of the job.
	Run(ctx context.Context, c client.Client, wl *kueue.Workload, podSetsInfo []podset.PodSetInfo, r events.EventRecorder, msg string) error

	// ConstructComposableWorkload builds a new Workload from all members of the ComposableJob.
	ConstructComposableWorkload(ctx context.Context, c client.Client, r events.EventRecorder, labelKeysToCopy, annotationsToCopy sets.Set[string]) (*kueue.Workload, error)

	// ListChildWorkloads returns the workloads owned by the composable job. A workload
	// that matches the job, for example by name, but is owned by another object is left
	// out, so an empty result doesn't mean that no such workload exists.
	ListChildWorkloads(ctx context.Context, c client.Client, parent types.NamespacedName) (*kueue.WorkloadList, error)

	// FindMatchingWorkloads returns related workloads: the matching ComposableJob workload
	// and any duplicates that should be deleted.
	FindMatchingWorkloads(ctx context.Context, c client.Client, r events.EventRecorder) (match *kueue.Workload, toDelete []*kueue.Workload, err error)

	// Stop implements the custom stop procedure for ComposableJob.
	Stop(ctx context.Context, c client.Client, podSetsInfo []podset.PodSetInfo, stopReason StopReason, eventMsg string) ([]client.Object, error)

	// ForEach calls f on each member of the ComposableJob.
	ForEach(f func(obj runtime.Object))

	// EnsureWorkloadOwnedByAllMembers ensures that the provided workload is owned by all specified members.
	// If not, it adds missing owner references and returns an error if any issue occurs.
	EnsureWorkloadOwnedByAllMembers(ctx context.Context, c client.Client, r events.EventRecorder, workload *kueue.Workload) error

	// EquivalentToWorkload checks whether the provided workload is equivalent to the target workload.
	// Returns true if they are equivalent and an error if any issues occur.
	EquivalentToWorkload(ctx context.Context, c client.Client, wl *kueue.Workload) (bool, error)
}

// JobWithCustomWorkloadConditions is an optional interface that should be implemented
// by generic jobs when custom workload conditions need to be updated after ensuring
// the workload exists.
type JobWithCustomWorkloadConditions interface {
	// CustomWorkloadConditions returns custom workload conditions and whether the status changed.
	CustomWorkloadConditions(wl *kueue.Workload) ([]metav1.Condition, bool)
}

// JobWithCustomEquivalenceOptions is an optional interface that should be implemented
// by generic jobs when custom ComparePodSetsOption need to be passed to EquivalentToWorkload.
type JobWithCustomEquivalenceOptions interface {
	// CustomEquivalenceOptions returns custom ComparePodSetsOption for checking job equivalency.
	CustomEquivalenceOptions(ctx context.Context, c client.Client, wl *kueue.Workload) []equality.ComparePodSetsOption
}

// JobWithCustomWorkloadActivation is an optional interface that should be implemented
// by generic jobs when custom logic is needed to determine whether the workload is active.
type JobWithCustomWorkloadActivation interface {
	// IsWorkloadActive returns true if the workload is active.
	IsWorkloadActive() bool
}

// JobWithManagedBy is an optional interface that should be implemented
// by generic jobs that support the managedBy protocol for Multi-Kueue.
type JobWithManagedBy interface {
	// CanDefaultManagedBy returns true if ManagedBy() would return nil
	// or the default controller for the framework.
	CanDefaultManagedBy() bool

	// ManagedBy returns the name of the controller managing the Job.
	ManagedBy() *string

	// SetManagedBy sets the spec field containing the name
	// of the managing controller.
	SetManagedBy(*string)
}

// JobWithCustomAnnotations is an optional interface that should be implemented
// by generic jobs when custom annotations need to be updated in the API server
// after changes occur.
//
// For example, RayJob may have the "kueue.x-k8s.io/raycluster-generation"
// annotation, which reflects the generation of the underlying RayCluster.
// The job reconciler calls GetCustomAnnotations to update such annotations
// in the API server.
type JobWithCustomAnnotations interface {
	// GetCustomAnnotations returns additional annotations
	// that should be added to the job.
	GetCustomAnnotations(ctx context.Context, c client.Client) (map[string]string, error)
}

// ElasticWorkloadNameProvider is an optional interface that provides additional
// information for building workload names for elastic jobs.
type ElasticWorkloadNameProvider interface {
	// GetWorkloadNameExtraPart returns additional information used
	// to build the workload name.
	GetWorkloadNameExtraPart() string
}

// TopLevelJob is an optional interface used to indicate
// that the Job owns or manages the Workload object, regardless of the Job's
// owner references.
type TopLevelJob interface {
	// IsTopLevel returns true if the Job owns or manages the Workload.
	IsTopLevel() bool
}

// JobWithCustomQueueNameChange is an optional interface that allows jobs
// to provide custom queue-name change logic.
type JobWithCustomQueueNameChange interface {
	// CustomQueueNameChange is called by the jobframework to allow the job
	// to customize the workload queue-name using custom logic.
	CustomQueueNameChange(ctx context.Context, c client.Client, wl *kueue.Workload) error
}

// JobWithCustomQueueNameChangePreparation optionally allows a custom queue-name
// handler to include its change in the update that changes workload priority.
// Without it, JobWithCustomQueueNameChange retains its separate update.
type JobWithCustomQueueNameChangePreparation interface {
	// PrepareQueueNameChange mutates only the workload's queue name, without
	// writing it to the API server, and reports whether it changed. It must
	// agree with CustomQueueNameChange and is called only when updating priority
	// for a suspended job's workload without a quota reservation.
	PrepareQueueNameChange(wl *kueue.Workload) bool
}
