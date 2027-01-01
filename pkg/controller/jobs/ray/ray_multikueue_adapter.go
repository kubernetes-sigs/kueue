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

package ray

import (
	"context"
	"fmt"
	"maps"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

type objAsPtr[T any] interface {
	client.Object
	*T
}

type adapter[PtrT objAsPtr[T], T any] struct {
	copySpec     func(dst, src PtrT)
	copyStatus   func(dst, src PtrT)
	emptyList    func() client.ObjectList
	gvk          schema.GroupVersionKind
	getManagedBy func(PtrT) *string
	setManagedBy func(PtrT, *string)
	// elastic is optional. When set, the adapter propagates manager-driven,
	// in-place worker replica changes of an elastic workload to the remote copy
	// on the worker cluster. It is left unset for job types that do not support
	// this (see ElasticReplicaSync).
	elastic *ElasticReplicaSync[PtrT, T]
	// remoteSpecSync is optional. When set, the adapter forwards manager-side spec
	// changes onto the remote copy on the worker cluster after admission (see
	// RemoteSpecSyncer).
	remoteSpecSync RemoteSpecSyncer[PtrT]
	// isTerminal enables recovery of a completed job while its worker still
	// refers to a replaced workload slice.
	isTerminal func(PtrT) bool
}

// RemoteSpecSyncer lets a job type forward selected spec changes from the manager
// copy to its worker copy after the job is admitted, via an in-place patch of the
// remote. Each job type decides which fields to forward and when a sync is needed.
type RemoteSpecSyncer[PtrT any] interface {
	// NeedsSync reports whether a manager-side change must be forwarded to the
	// worker copy. It must be side-effect free.
	NeedsSync(remote, local PtrT) bool
	// Apply copies the safe fields from local onto remote. It is invoked only when
	// NeedsSync returned true, and must be idempotent.
	Apply(remote, local PtrT)
}

// ElasticReplicaSync carries the type-specific hooks that let the MultiKueue
// adapter reconcile the worker replica counts of an elastic workload (the
// ElasticJobsViaWorkloadSlices feature) between the manager and the worker
// cluster. The forward direction (SyncReplicas/WorkerReplicas) pushes
// manager-driven replica edits onto the worker copy; the reverse direction
// (Runtime) reflects worker-side autoscaler resizes back onto the manager. A
// type may wire the forward hooks, Runtime, or both.
type ElasticReplicaSync[PtrT objAsPtr[T], T any] struct {
	// SyncReplicas copies the worker group sizing fields (replicas, bounds, hosts)
	// from src into dst and reports whether dst changed.
	SyncReplicas func(dst, src PtrT) bool
	// WorkerReplicas returns the per-worker-group replica counts keyed by PodSet
	// reference. Used to detect a replica change and its direction.
	WorkerReplicas func(PtrT) map[kueue.PodSetReference]int32
	// Runtime carries the reverse direction: worker-side autoscaler resizes are
	// reflected onto the manager copy, leaving the manager spec untouched.
	Runtime *RuntimeReplicaSync[PtrT]
	// WorkloadNameExtraPart mirrors ElasticWorkloadNameProvider for the type; it
	// is used to compute the workload name of the object's current slice.
	WorkloadNameExtraPart func(PtrT) string
	// AutoscalingEnabled reports whether the job runs the Ray Autoscaler on the
	// worker cluster, making the worker the source of truth for worker replica
	// counts. Optional; when nil the reverse (worker-to-manager) sync is disabled.
	AutoscalingEnabled func(PtrT) bool
	// IsSuspended reports whether the manager job is suspended.
	IsSuspended func(PtrT) bool
}

// FetchResult is the worker-side runtime state observed by RuntimeReplicaSync.Fetch.
type FetchResult struct {
	// Counts holds the effective pod counts keyed by PodSet reference.
	Counts map[kueue.PodSetReference]int32
	// Revision identifies the observed runtime state; it is folded into the
	// elastic workload-slice name so each reflected resize mints a fresh slice.
	Revision string
}

// RuntimeReplicaSync reflects the worker replica counts of a job's runtime
// children in the worker cluster onto the manager's copy.
type RuntimeReplicaSync[PtrT any] struct {
	// Fetch reads the runtime state from the worker cluster.
	// A nil result means the runtime object does not exist yet.
	Fetch func(ctx context.Context, remoteClient client.Client, remoteJob PtrT) (*FetchResult, error)
	// Apply records the runtime state from the worker cluster onto the manager
	// copy, returning whether anything changed.
	Apply func(localJob client.Object, result FetchResult) bool
}

// Option configures a Ray MultiKueue adapter.
type Option[PtrT objAsPtr[T], T any] func(*adapter[PtrT, T])

// WithElasticReplicaSync enables elastic replica reconciliation over MultiKueue
// for job types that support it (see ElasticReplicaSync). An incomplete wiring
// panics here so the mistake fails at startup, not at reconcile time.
func WithElasticReplicaSync[PtrT objAsPtr[T], T any](e *ElasticReplicaSync[PtrT, T]) Option[PtrT, T] {
	if e.AutoscalingEnabled != nil && (e.Runtime == nil || e.IsSuspended == nil) {
		panic("ElasticReplicaSync: Runtime and IsSuspended are required when AutoscalingEnabled is set")
	}
	if e.Runtime != nil && (e.Runtime.Fetch == nil || e.Runtime.Apply == nil) {
		panic("ElasticReplicaSync: Runtime requires Fetch and Apply")
	}
	return func(a *adapter[PtrT, T]) {
		a.elastic = e
	}
}

// WithRemoteSpecSync enables forwarding manager-side spec changes to the worker copy
// for job types that support it (see RemoteSpecSyncer).
func WithRemoteSpecSync[PtrT objAsPtr[T], T any](s RemoteSpecSyncer[PtrT]) Option[PtrT, T] {
	return func(a *adapter[PtrT, T]) {
		a.remoteSpecSync = s
	}
}

// WithTerminalStatusSync enables terminal-only status recovery for Ray adapters.
// Normal SyncJob must not run on a replaced slice: it may repoint or modify the
// still-running remote job.
func WithTerminalStatusSync[PtrT objAsPtr[T], T any](isTerminal func(PtrT) bool) Option[PtrT, T] {
	return func(a *adapter[PtrT, T]) {
		a.isTerminal = isTerminal
	}
}

type fullInterface interface {
	jobframework.MultiKueueAdapter
	jobframework.MultiKueueWatcher
	jobframework.MultiKueueLocalJobWatcher
}

// NewMKAdapter creates a generic MultiKueue adapter for Ray job types.
// It follows the same pattern as kubeflowjob.NewMKAdapter but adapted for
// Ray types (RayCluster, RayJob, RayService) which share an identical
// MultiKueue adapter structure.
func NewMKAdapter[PtrT objAsPtr[T], T any](
	copySpec func(dst, src PtrT),
	copyStatus func(dst, src PtrT),
	emptyList func() client.ObjectList,
	gvk schema.GroupVersionKind,
	getManagedBy func(PtrT) *string,
	setManagedBy func(PtrT, *string),
	opts ...Option[PtrT, T],
) fullInterface {
	a := &adapter[PtrT, T]{
		copySpec:     copySpec,
		copyStatus:   copyStatus,
		emptyList:    emptyList,
		gvk:          gvk,
		getManagedBy: getManagedBy,
		setManagedBy: setManagedBy,
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

func (a *adapter[PtrT, T]) GVK() schema.GroupVersionKind {
	return a.gvk
}

func (a *adapter[PtrT, T]) IsJobManagedByKueue(ctx context.Context, c client.Client, key types.NamespacedName) (bool, string, error) {
	job := PtrT(new(T))
	err := c.Get(ctx, key, job)
	if err != nil {
		return false, "", err
	}

	jobControllerName := ptr.Deref(a.getManagedBy(job), "")
	if jobControllerName != kueue.MultiKueueControllerName {
		return false, fmt.Sprintf("Expecting spec.managedBy to be %q not %q", kueue.MultiKueueControllerName, jobControllerName), nil
	}
	return true, "", nil
}

func (a *adapter[PtrT, T]) SyncJob(
	ctx context.Context,
	localClient client.Client,
	remoteClient client.Client,
	key types.NamespacedName,
	workloadName, origin string,
) (bool, error) {
	localJob := PtrT(new(T))
	err := localClient.Get(ctx, key, localJob)
	if err != nil {
		return false, err
	}

	localJobRaw, err := jobframework.GetUnstructured(ctx, localClient, key, a.gvk)
	if err != nil {
		return false, err
	}

	remoteJob := PtrT(new(T))
	err = remoteClient.Get(ctx, key, remoteJob)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}

	// if the remote exists, copy the status and, for elastic workloads,
	// propagate any manager-driven worker replica change to the remote.
	if err == nil {
		if _, err := a.syncJobStatus(ctx, localClient, localJob, remoteJob); err != nil {
			return false, err
		}
		if a.workerOwnsReplicas(localJob) {
			if a.elastic.IsSuspended(localJob) {
				// Do not reflect the runtime state of a suspended job, but still
				// repoint: if the job was evicted before the remote was repointed
				// onto a replacement slice, the worker keeps reconciling the
				// finished slice and never stops the job.
				return false, a.repointPrebuiltWorkload(ctx, localClient, remoteClient, workloadName, remoteJob)
			}
			changed, err := a.reflectRuntimeState(ctx, localClient, remoteClient, localJob, remoteJob)
			if err != nil {
				return false, err
			}
			// A runtime change may produce a replacement slice. Wait for its
			// reconcile before repointing, but still forward application updates.
			if !changed {
				if err := a.repointPrebuiltWorkload(ctx, localClient, remoteClient, workloadName, remoteJob); err != nil {
					return false, err
				}
			}
		} else if a.needElasticSync(ctx, workloadName, localJob, remoteJob) {
			return false, a.syncElastic(ctx, remoteClient, workloadName, localJob, remoteJob)
		}
		if a.remoteSpecSync != nil && features.Enabled(features.MultiKueueRemoteSpecSync) && a.remoteSpecSync.NeedsSync(remoteJob, localJob) {
			return false, a.syncRemoteSpec(ctx, remoteClient, localJob, remoteJob)
		}
		return false, nil
	}

	remoteJob = PtrT(new(T))
	a.copySpec(remoteJob, localJob)
	// Add prebuilt workload name and multikueue origin
	jobframework.SetMultiKueueMeta(remoteJob, workloadName, origin)

	// clearing the managedBy enables the controller to take over
	a.setManagedBy(remoteJob, nil)

	if err := jobframework.CreateWithPreservedSpec(ctx, remoteClient, localJobRaw, localJob, remoteJob); err != nil {
		return false, err
	}
	return false, nil
}

// SyncTerminalJobStatus copies only the status of a terminal worker job that
// still references the replaced slice. It neither creates nor modifies any remote
// objects and never reflects autoscaling state or repoints a workload slice.
func (a *adapter[PtrT, T]) SyncTerminalJobStatus(
	ctx context.Context,
	localClient, remoteClient client.Client,
	slice *kueue.Workload,
	origin string,
) (bool, error) {
	if a.isTerminal == nil {
		return false, nil
	}
	if origin == "" {
		return false, jobframework.ErrMultiKueueOriginEmpty
	}
	owner := metav1.GetControllerOfNoCopy(slice)
	if owner == nil || owner.UID == "" {
		return false, nil
	}
	key := types.NamespacedName{Namespace: slice.Namespace, Name: owner.Name}
	remoteJob := PtrT(new(T))
	if err := remoteClient.Get(ctx, key, remoteJob); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if remoteJob.GetLabels()[kueue.MultiKueueOriginLabel] != origin {
		return false, fmt.Errorf("%w: expected origin %q on remote %s %q",
			jobframework.ErrRemoteObjectNotOwnedByMultiKueue, origin, a.gvk.Kind, key)
	}
	if jobframework.PrebuiltWorkloadNameFor(remoteJob) != slice.Name || !a.isTerminal(remoteJob) {
		return false, nil
	}
	localJob := PtrT(new(T))
	if err := localClient.Get(ctx, key, localJob); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	// A replaced slice can outlive its manager job, including across name reuse.
	if localJob.GetUID() != owner.UID {
		return false, nil
	}
	return a.syncJobStatus(ctx, localClient, localJob, remoteJob)
}

func (a *adapter[PtrT, T]) syncJobStatus(ctx context.Context, localClient client.Client, localJob, remoteJob PtrT) (bool, error) {
	var changed bool
	if err := clientutil.PatchStatus(ctx, localClient, localJob, func() (bool, error) {
		before := localJob.DeepCopyObject()
		a.copyStatus(localJob, remoteJob)
		changed = !equality.Semantic.DeepEqual(before, localJob)
		return changed, nil
	}); err != nil {
		return false, err
	}
	return changed, nil
}

// needElasticSync reports whether the remote object must be updated to reflect
// a manager-driven worker replica change of an elastic workload. It mirrors the
// batch/Job adapter, including the stale scale-up guard.
func (a *adapter[PtrT, T]) needElasticSync(ctx context.Context, workloadName string, localJob, remoteJob PtrT) bool {
	if a.elastic == nil {
		return false
	}
	if !features.Enabled(features.ElasticJobsViaWorkloadSlices) || !workloadslicing.Enabled(localJob) {
		return false
	}
	// Without spec-based replicas there is nothing the manager could push
	// (RayJob keeps its create-once behavior when not autoscaling).
	if a.elastic.SyncReplicas == nil {
		return false
	}

	oldCounts := a.elastic.WorkerReplicas(remoteJob)
	newCounts := a.elastic.WorkerReplicas(localJob)

	// Skip stale local Workload updates caused by a scale-up event. During
	// scale-up the GenericJobReconciler creates a new, larger Workload slice that
	// finalizes the old one. If this reconcile still observes the old slice
	// (workloadName) while the local object's replicas have already grown, the
	// observed state is stale and must not be propagated to the worker cluster.
	extra := a.elastic.WorkloadNameExtraPart(localJob)
	if totalReplicas(oldCounts) < totalReplicas(newCounts) && !jobframework.MatchesWorkloadSliceName(workloadName, localJob, a.gvk, extra) {
		newWorkloadName := jobframework.GenerateWorkloadNameWithExtra(
			localJob.GetName(), localJob.GetUID(), a.gvk, extra)
		ctrl.LoggerFrom(ctx).V(3).Info("Skipping stale ElasticWorkload sync",
			"observedWorkload", klog.KRef(localJob.GetNamespace(), workloadName), "currentWorkload", klog.KRef(localJob.GetNamespace(), newWorkloadName))
		return false
	}

	return !maps.Equal(oldCounts, newCounts) || jobframework.PrebuiltWorkloadNameFor(remoteJob) != workloadName
}

// workerOwnsReplicas reports whether the worker cluster owns the job's worker
// replica counts: an elastic job that runs the Ray Autoscaler there. In
// this mode the forward direction never pushes replicas; the manager's only
// replica-related forward duty is repointing the remote's prebuilt-workload marker.
func (a *adapter[PtrT, T]) workerOwnsReplicas(localJob PtrT) bool {
	if a.elastic == nil || a.elastic.AutoscalingEnabled == nil {
		return false
	}
	if !features.Enabled(features.MultiKueueRayInTreeAutoscaling) || !workloadslicing.Enabled(localJob) {
		return false
	}
	return a.elastic.AutoscalingEnabled(localJob)
}

// repointPrebuiltWorkload ensures the remote copy's prebuilt-workload marker
// points at the currently reconciled workload slice, no-oping when it already
// does. This is slice-identity bookkeeping, not a replica sync: after a
// scale-up replacement slice is admitted, the remote must be repointed onto it
// or the worker's jobframework would keep looking up the finished slice.
// It never repoints backwards onto a slice that the current target replaces.
func (a *adapter[PtrT, T]) repointPrebuiltWorkload(ctx context.Context, localClient, remoteClient client.Client, workloadName string, remoteJob PtrT) error {
	replaced, err := pointsAtReplacementOf(ctx, localClient, remoteJob, workloadName)
	if err != nil {
		return err
	}
	if replaced {
		ctrl.LoggerFrom(ctx).V(3).Info("Skipping repoint onto a replaced workload slice",
			"currentWorkload", klog.KRef(remoteJob.GetNamespace(), jobframework.PrebuiltWorkloadNameFor(remoteJob)), "replacedWorkload", klog.KRef(remoteJob.GetNamespace(), workloadName))
		return nil
	}
	if err := clientutil.Patch(ctx, remoteClient, remoteJob, func() (bool, error) {
		if jobframework.PrebuiltWorkloadNameFor(remoteJob) == workloadName {
			return false, nil
		}
		jobframework.SetPrebuiltWorkloadName(remoteJob, workloadName)
		return true, nil
	}); err != nil {
		return fmt.Errorf("failed to repoint the prebuilt workload of remote %s: %w", a.gvk.Kind, err)
	}
	return nil
}

// pointsAtReplacementOf reports whether the remote's prebuilt workload is a
// manager slice that replaces workloadName. The scheduler finishes the old
// slice in a separate write after admitting its replacement, so until then a
// reconcile of the old slice can still reach SyncJob.
func pointsAtReplacementOf(ctx context.Context, localClient client.Client, remoteJob client.Object, workloadName string) (bool, error) {
	current := jobframework.PrebuiltWorkloadNameFor(remoteJob)
	if current == "" || current == workloadName {
		return false, nil
	}
	wl := &kueue.Workload{}
	if err := localClient.Get(ctx, types.NamespacedName{Namespace: remoteJob.GetNamespace(), Name: current}, wl); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	key := workloadslicing.ReplacementForKey(wl)
	return key != nil && *key == workload.NewReference(remoteJob.GetNamespace(), workloadName), nil
}

// reflectRuntimeState reads the job's runtime worker state from the worker
// cluster (via Runtime.Fetch) and records it onto the manager copy (via
// Runtime.Apply), so the manager's PodSets derivation and
// workload-slice naming can follow autoscaler-driven resizes of children that
// do not exist on the manager. Returns whether the manager copy was changed.
func (a *adapter[PtrT, T]) reflectRuntimeState(ctx context.Context, localClient, remoteClient client.Client, localJob, remoteJob PtrT) (bool, error) {
	result, err := a.elastic.Runtime.Fetch(ctx, remoteClient, remoteJob)
	if err != nil {
		return false, fmt.Errorf("failed to fetch runtime worker state for %s: %w", a.gvk.Kind, err)
	}
	if result == nil {
		// The runtime object does not exist on the worker yet (or is suspended).
		return false, nil
	}
	changed := false
	if err := clientutil.Patch(ctx, localClient, localJob, func() (bool, error) {
		changed = a.elastic.Runtime.Apply(localJob, *result)
		return changed, nil
	}); err != nil {
		return false, fmt.Errorf("failed to reflect runtime worker state on manager %s: %w", a.gvk.Kind, err)
	}
	return changed, nil
}

// syncElastic patches the remote object's worker replicas and prebuilt workload
// label to match the local (manager) object. It should only be called when
// needElasticSync returns true.
func (a *adapter[PtrT, T]) syncElastic(ctx context.Context, remoteClient client.Client, workloadName string, localJob, remoteJob PtrT) error {
	if err := clientutil.Patch(ctx, remoteClient, remoteJob, func() (bool, error) {
		changed := a.elastic.SyncReplicas(remoteJob, localJob)
		if jobframework.PrebuiltWorkloadNameFor(remoteJob) != workloadName {
			jobframework.SetPrebuiltWorkloadName(remoteJob, workloadName)
			changed = true
		}
		return changed, nil
	}); err != nil {
		return fmt.Errorf("failed to patch remote %s: %w", a.gvk.Kind, err)
	}
	return nil
}

// syncRemoteSpec patches the remote object's spec fields to match the local
// (manager) object via the configured RemoteSpecSyncer. It should only be called
// when the syncer's NeedsSync returns true.
func (a *adapter[PtrT, T]) syncRemoteSpec(ctx context.Context, remoteClient client.Client, localJob, remoteJob PtrT) error {
	if err := clientutil.Patch(ctx, remoteClient, remoteJob, func() (bool, error) {
		if !a.remoteSpecSync.NeedsSync(remoteJob, localJob) {
			return false, nil
		}
		a.remoteSpecSync.Apply(remoteJob, localJob)
		return true, nil
	}); err != nil {
		return fmt.Errorf("failed to sync remote %s spec: %w", a.gvk.Kind, err)
	}
	return nil
}

func totalReplicas(counts map[kueue.PodSetReference]int32) int32 {
	var total int32
	for _, c := range counts {
		total += c
	}
	return total
}

func (a *adapter[PtrT, T]) DeleteRemoteObject(ctx context.Context, _ client.Client, remoteClient client.Client, key types.NamespacedName) error {
	job := PtrT(new(T))
	job.SetName(key.Name)
	job.SetNamespace(key.Namespace)
	return client.IgnoreNotFound(remoteClient.Delete(ctx, job))
}

func (a *adapter[PtrT, T]) GetEmptyList() client.ObjectList {
	return a.emptyList()
}

// NewEmptyLocalJob lets the MultiKueue controller watch the manager job so a spec
// change promptly triggers a sync. It is wired only for types that forward spec
// changes after admission (remoteSpecSync); create-once types return nil and are
// not watched.
func (a *adapter[PtrT, T]) NewEmptyLocalJob() client.Object {
	if a.remoteSpecSync == nil {
		return nil
	}
	return PtrT(new(T))
}

func (a *adapter[PtrT, T]) WorkloadKeysFor(o runtime.Object) ([]types.NamespacedName, error) {
	job, isTheJob := o.(PtrT)
	if !isTheJob {
		return nil, fmt.Errorf("not a %s", a.gvk.Kind)
	}

	prebuiltWorkload := jobframework.PrebuiltWorkloadNameFor(job)
	if prebuiltWorkload == "" {
		return nil, fmt.Errorf("no prebuilt workload found for %s: %s", a.gvk.Kind, klog.KObj(job))
	}

	return []types.NamespacedName{{Name: prebuiltWorkload, Namespace: job.GetNamespace()}}, nil
}
