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

package multikueue

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	mkindexer "sigs.k8s.io/kueue/pkg/controller/admissionchecks/multikueue/indexer"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	"sigs.k8s.io/kueue/pkg/util/api"
	utillogging "sigs.k8s.io/kueue/pkg/util/logging"
	utilmaps "sigs.k8s.io/kueue/pkg/util/maps"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltolerations "sigs.k8s.io/kueue/pkg/util/tolerations"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

var (
	realClock                      = clock.RealClock{}
	singleClusterPreemptionTimeout = 5 * time.Minute
)

// syncDeferredRequeueAfter is the delay used to re-reconcile a workload after
// the Job adapter reports a deferred sync: the local Job was still suspended
// when SyncJob ran, so the remote status.Active was not propagated. The local
// Job is unsuspended shortly afterwards by the jobframework reconciler, but
// that transition does not wake this reconciler (we don't watch local Jobs),
// so without a short requeue the next reconcile could be up to workerLostTimeout
// away and status.Active would never catch up.
//
// Both directions are soft: the requeue loop self-terminates as soon as the
// local Job is unsuspended, and any value here is bounded above by
// workerLostTimeout, so neither too-short nor too-long is a correctness
// problem. 2 s is just a comfortable middle ground: above the sub-second
// unsuspend latency (so we don't spin), and well below anything a user would
// notice. See https://github.com/kubernetes-sigs/kueue/issues/11115.
//
// This is the canonical explanation of the deferred-sync handling; other sites
// in this package point here rather than repeating it.
const syncDeferredRequeueAfter = 2 * time.Second

// noWorkerReservedQuotaMessagePrefix starts the admission check message that reports
// why no worker reserved quota.
const noWorkerReservedQuotaMessagePrefix = "No worker cluster reserved quota: "

// deactivatedOnAllWorkersMessagePrefix starts the admission check message of a
// workload rejected because every worker deactivated its remote workload.
const deactivatedOnAllWorkersMessagePrefix = "The workload was deactivated on all worker clusters: "

// dispatchAttemptAnnotation records the local workload's quota-reservation attempt
// on remote workloads created by MultiKueue, so a stale deactivated remote from an
// earlier attempt is recreated instead of carrying its rejection over to a new attempt.
const dispatchAttemptAnnotation = "kueue.x-k8s.io/multikueue-dispatch-attempt"

type wlReconciler struct {
	client            client.Client
	helper            *admissioncheck.MultiKueueStoreHelper
	clusters          *clustersReconciler
	origin            string
	workerLostTimeout time.Duration
	deletedWlCache    *utilmaps.SyncMap[string, *kueue.Workload]
	eventsBatchPeriod time.Duration
	adapters          map[string]jobframework.MultiKueueAdapter
	recorder          events.EventRecorder
	clock             clock.Clock
	dispatcherName    string
	roleTracker       *roletracker.RoleTracker

	// previousClusterNames keeps the clusters a workload was admitted on after evictions
	// clear its status.clusterName, so its remote objects there can still be removed.
	// It only caches what the worker clusters hold: after a restart of the manager, the
	// garbage collector adds back the clusters that still hold remote objects of the workload.
	// A workload can be evicted again before the cleanup on an earlier cluster finishes.
	// The sets are replaced, never modified in place, so a reader can range over one
	// without holding the lock.
	previousClusterNames *utilmaps.SyncMap[string, sets.Set[string]]

	// nominationRounds counts how many times the nominated worker clusters of a
	// workload changed since it was last admitted. It is filled from update events
	// rather than in the dispatchers, so it also covers external dispatchers.
	nominationRounds *utilmaps.SyncMap[workload.Reference, int]
}

var _ reconcile.Reconciler = (*wlReconciler)(nil)

type wlGroup struct {
	local               *kueue.Workload
	localClient         client.Client
	remotes             map[string]*kueue.Workload
	remoteClients       map[string]*remoteClient
	acName              kueue.AdmissionCheckReference
	jobAdapter          jobframework.MultiKueueAdapter
	controllerKey       types.NamespacedName
	unavailableClusters []string
	dispatchAttempt     string
}

type Option func(reconciler *wlReconciler)

func WithClock(_ testing.TB, c clock.Clock) Option {
	return func(r *wlReconciler) {
		r.clock = c
	}
}

// mayHaveUnreadRemotes reports whether some worker cluster could not be read,
// so remote objects of the workload may still exist there.
// TODO(kevin85421): Track the clusters that may hold remote objects of the workload,
// and check only those clusters instead of requiring every cluster to be available.
func (g *wlGroup) mayHaveUnreadRemotes() bool {
	return len(g.unavailableClusters) > 0
}

// IsFinished returns true if the local workload is finished.
func (g *wlGroup) IsFinished() bool {
	return workload.IsFinished(g.local)
}

// localStatusResetter returns the job adapter as a MultiKueueLocalStatusResetter
// when the status copied from a remote object onto the local job can be reset.
//
// All slices of an elastic workload share one job. A remote job may still run
// while a slice has no admitted remote, for example when a new slice waits for
// admission or is evicted, so keep the status of an elastic job.
// Currently, no integration that supports MultiKueue autoscaling, such as
// RayCluster, implements MultiKueueLocalStatusResetter.
//
// TODO(kevin85421): Revisit this if such an integration adds support for it.
func (g *wlGroup) localStatusResetter() (jobframework.MultiKueueLocalStatusResetter, bool) {
	resetter, ok := g.jobAdapter.(jobframework.MultiKueueLocalStatusResetter)
	if !ok || g.IsElasticWorkload() {
		return nil, false
	}
	return resetter, true
}

// IsElasticWorkload returns true if the workload is considered elastic,
// meaning the ElasticJobsViaWorkloadSlices feature is enabled and the
// workload has the corresponding annotation set.
func (g *wlGroup) IsElasticWorkload() bool {
	return workloadslicing.IsElasticWorkload(g.local)
}

// isElasticReplacedOrScalingUp returns true when the group is an elastic workload
// that is finished because a new workload slice replaced it, or that is scaling up
// and is not evicted.
func (g *wlGroup) isElasticReplacedOrScalingUp() bool {
	scaleUpInProgress := !g.IsFinished() &&
		!workload.HasQuotaReservation(g.local) &&
		workloadslicing.ScaledUp(g.local) &&
		!workload.IsEvicted(g.local)
	return g.IsElasticWorkload() &&
		((g.IsFinished() && workloadslicing.IsReplaced(g.local.Status)) ||
			scaleUpInProgress)
}

// bestMatchByCondition returns the earliest true condition and its worker.
// With preferActive, inactive workloads are considered only if no active workload matches.
func (g *wlGroup) bestMatchByCondition(conditionType string, preferActive bool) (*metav1.Condition, string) {
	var (
		bestMatchCond   *metav1.Condition
		bestMatchRemote string
		bestPreferred   bool
	)
	for remote, wl := range g.remotes {
		if wl == nil {
			continue
		}
		cond := apimeta.FindStatusCondition(wl.Status.Conditions, conditionType)
		if cond == nil || cond.Status != metav1.ConditionTrue {
			continue
		}
		preferred := preferActive && workload.IsActive(wl)
		if bestMatchCond == nil || (preferred && !bestPreferred) ||
			(preferred == bestPreferred && cond.LastTransitionTime.Before(&bestMatchCond.LastTransitionTime)) {
			bestMatchCond = cond
			bestMatchRemote = remote
			bestPreferred = preferred
		}
	}
	return bestMatchCond, bestMatchRemote
}

// quotaReservationFailuresMessage returns the reasons reported by the remote workloads
// for not reserving quota. It returns an empty string if a remote workload reserved
// quota or no remote workload reported a reason. It also names the unreachable
// workers, because one of them may have reserved quota.
func (g *wlGroup) quotaReservationFailuresMessage() string {
	var failures []string
	for _, remote := range slices.Sorted(maps.Keys(g.remotes)) {
		wl := g.remotes[remote]
		if wl == nil {
			continue
		}
		if workload.HasQuotaReservation(wl) {
			return ""
		}
		if cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved); cond != nil {
			failures = append(failures, fmt.Sprintf("%s (%s): %s", remote, cond.Reason, cond.Message))
		}
	}
	if len(failures) == 0 {
		return ""
	}
	if len(g.unavailableClusters) > 0 {
		failures = append(failures, "unreachable: "+strings.Join(g.unavailableClusters, ", "))
	}
	return api.TruncateConditionMessage(noWorkerReservedQuotaMessagePrefix + strings.Join(failures, "; "))
}

// hasRemoteDeactivatedOnWorker reports whether a worker deactivated its remote workload.
func (g *wlGroup) hasRemoteDeactivatedOnWorker() bool {
	for _, wl := range g.remotes {
		if wl != nil && isDeactivatedOnWorker(g.local, wl, g.dispatchAttempt) {
			return true
		}
	}
	return false
}

// pendingAdmission restricts the preferred admission to the workers the workload
// can run on. It returns the worker to use, a rejection message if none can run
// the workload, or two empty strings to keep waiting for other candidates.
func (g *wlGroup) pendingAdmission(admittingRemote, targetCluster string) (string, string) {
	if targetCluster != "" {
		target := g.remotes[targetCluster]
		if target == nil {
			return "", ""
		}
		deactivated := isDeactivatedOnWorker(g.local, target, g.dispatchAttempt)
		if workload.IsAdmitted(target) && (workload.IsActive(target) || deactivated) {
			return targetCluster, ""
		}
		if deactivated {
			return "", g.deactivatedOnAllWorkersMessage([]string{targetCluster})
		}
		return "", ""
	}

	if admittingRemote != "" && workload.IsActive(g.remotes[admittingRemote]) {
		return admittingRemote, ""
	}
	if g.mayHaveUnreadRemotes() {
		return "", ""
	}
	for _, wl := range g.remotes {
		if wl == nil || !isDeactivatedOnWorker(g.local, wl, g.dispatchAttempt) {
			return "", ""
		}
	}

	// Every worker deactivated its workload. The worker cannot release quota
	// for an admitted, ownerless workload until the job controller completes eviction.
	if admittingRemote != "" {
		return admittingRemote, ""
	}
	return "", g.deactivatedOnAllWorkersMessage(slices.Sorted(maps.Keys(g.remotes)))
}

func (g *wlGroup) deactivatedOnAllWorkersMessage(targets []string) string {
	reasons := make([]string, 0, len(targets))
	for _, remote := range targets {
		reasons = append(reasons, deactivationReason(remote, g.remotes[remote]))
	}
	return api.TruncateConditionMessage(deactivatedOnAllWorkersMessagePrefix + strings.Join(reasons, "; "))
}

// deactivationReason names the worker and, when the remote workload records it, the
// reason for its deactivation. The worker replaces the DeactivationTarget condition
// with the Evicted condition when it evicts the workload, and an Evicted condition
// next to a DeactivationTarget one is left from an earlier eviction.
func deactivationReason(remote string, wl *kueue.Workload) string {
	for _, condType := range []string{kueue.WorkloadDeactivationTarget, kueue.WorkloadEvicted} {
		if cond := apimeta.FindStatusCondition(wl.Status.Conditions, condType); cond != nil && cond.Status == metav1.ConditionTrue {
			return fmt.Sprintf("%s (%s): %s", remote, cond.Reason, cond.Message)
		}
	}
	return remote
}

// jobHasMultipleWorkloads reports whether the job creates a workload per component,
// e.g. one per LeaderWorkerSet group.
func (g *wlGroup) jobHasMultipleWorkloads() bool {
	_, ok := g.jobAdapter.(jobframework.MultiKueueMultiWorkloadAdapter)
	return ok
}

// RemoveRemoteObjects deletes the remote controller object and workload for a cluster.
func (g *wlGroup) RemoveRemoteObjects(ctx context.Context, cluster string) error {
	if err := g.removeRemoteObjects(ctx, g.remoteClients[cluster], g.remotes[cluster]); err != nil {
		return err
	}
	g.remotes[cluster] = nil
	return nil
}

// removeRemoteObjects deletes the remote controller object and remWl through rc.
// The controller object is deleted first to handle cases where GC has already removed
// the remote workload.
func (g *wlGroup) removeRemoteObjects(ctx context.Context, rc *remoteClient, remWl *kueue.Workload) error {
	adapter, controllerKey := g.jobAdapter, g.controllerKey
	if adapter == nil && remWl != nil {
		// The local workload has no owner, e.g. when the job was deleted with the orphan
		// propagation policy, but the remote controller object still controls remWl.
		_, adapter, controllerKey = rc.remoteControllerOf(remWl)
	}
	if adapter != nil {
		if err := jobframework.DeleteRemoteObjectIfOwned(ctx, g.localClient, rc.getClient(), adapter, controllerKey, rc.origin); err != nil {
			return fmt.Errorf("deleting remote controller object: %w", err)
		}
	}
	return deleteRemoteWorkload(ctx, rc, remWl)
}

// removeUnsharedRemoteObjects deletes the remote workload for a cluster, and the remote
// controller object unless another workload of the job still uses it.
func (g *wlGroup) removeUnsharedRemoteObjects(ctx context.Context, cluster string) error {
	if err := g.removeUnsharedObjects(ctx, cluster, g.remoteClients[cluster], g.remotes[cluster]); err != nil {
		return err
	}
	g.remotes[cluster] = nil
	return nil
}

// removeUnsharedObjects deletes remWl through rc, and the remote controller object on cluster
// unless another workload of the job still uses it. A job with several workloads (e.g. a
// LeaderWorkerSet with a workload per group) has a single remote controller object shared by
// all of them.
func (g *wlGroup) removeUnsharedObjects(ctx context.Context, cluster string, rc *remoteClient, remWl *kueue.Workload) error {
	if g.jobHasMultipleWorkloads() {
		shared, err := g.hasOtherWorkloadsOnCluster(ctx, cluster)
		if err != nil {
			return err
		}
		if shared {
			return deleteRemoteWorkload(ctx, rc, remWl)
		}
	}
	return g.removeRemoteObjects(ctx, rc, remWl)
}

// deleteRemoteWorkload removes the finalizer of remWl and deletes it through rc.
func deleteRemoteWorkload(ctx context.Context, rc *remoteClient, remWl *kueue.Workload) error {
	if remWl == nil {
		return nil
	}

	remoteClient := rc.getClient()
	if controllerutil.RemoveFinalizer(remWl, kueue.ResourceInUseFinalizerName) {
		if err := remoteClient.Update(ctx, remWl); err != nil {
			return fmt.Errorf("removing remote workloads finalizer: %w", err)
		}
	}

	err := remoteClient.Delete(ctx, remWl)
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting remote workload: %w", err)
	}
	return nil
}

// hasOtherWorkloadsOnCluster reports whether another workload of the same job, not being
// deleted, finished, or evicted, is admitted on or nominated to the cluster. It reads the
// local workloads only, so that no remote cluster is listed.
func (g *wlGroup) hasOtherWorkloadsOnCluster(ctx context.Context, cluster string) (bool, error) {
	componentWorkloads, err := listComponentWorkloads(ctx, g.localClient, g.local)
	if err != nil || componentWorkloads == nil {
		return false, err
	}
	for i := range componentWorkloads.Items {
		member := &componentWorkloads.Items[i]
		if member.Name == g.local.Name || !member.DeletionTimestamp.IsZero() ||
			workload.IsFinished(member) || !workload.HasQuotaReservation(member) {
			continue
		}
		if workload.ClusterName(member) == cluster || slices.Contains(member.Status.NominatedClusterNames, cluster) {
			return true, nil
		}
	}
	return false, nil
}

func (w *wlReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile Workload")

	wl := &kueue.Workload{}
	isDeleted := false
	err := w.client.Get(ctx, req.NamespacedName, wl)
	switch {
	case client.IgnoreNotFound(err) != nil:
		return reconcile.Result{}, err
	case err != nil:
		oldWl, found := w.deletedWlCache.Get(req.String())
		if !found {
			// The garbage collector can record a previous cluster after the delete event
			// dropped the earlier ones. It removes the remote objects of a deleted workload
			// itself, so the record is not needed.
			w.previousClusterNames.Delete(req.String())
			return reconcile.Result{}, nil
		}
		wl = oldWl
		isDeleted = true

	default:
		isDeleted = !wl.DeletionTimestamp.IsZero()
	}

	mkAc, err := admissioncheck.GetMultiKueueAdmissionCheck(ctx, w.client, wl)
	if err != nil {
		return reconcile.Result{}, err
	}

	if mkAc == nil || mkAc.State == kueue.CheckStateRejected {
		log.V(3).Info("Skipping Workload without an active MultiKueue admission check", "isDeleted", isDeleted)
		if isDeleted {
			// Delete the workload from the cache considering the following case:
			//    The workload is not admitted by MultiKueue and so there are
			//    no workloads on worker clusters created, we can safely drop it
			//    from the cache.
			//    TODO(#3840): Ideally, we would not add it to the cache in the
			//    first place.
			w.deletedWlCache.Delete(req.String())
		}
		return reconcile.Result{}, nil
	}

	// A deleted or finished workload only needs its remote objects removed. Its owner might
	// already be gone, e.g. when the job was deleted with the orphan propagation policy.
	cleanupOnly := isDeleted || workload.IsFinished(wl)

	adapter, owner := w.adapter(wl)
	if adapter == nil && !cleanupOnly {
		if workload.IsOrphanedPendingFinalization(wl) {
			// The workload is finished soon, and then its remote objects are removed.
			log.V(3).Info("Skipping orphaned Workload until it is finished")
			return reconcile.Result{}, nil
		}
		// Reject the workload since there is no chance for it to run.
		var rejectionMessage string
		if owner != nil {
			rejectionMessage = fmt.Sprintf("No multikueue adapter found for owner kind %q", schema.FromAPIVersionAndKind(owner.APIVersion, owner.Kind).String())
		} else {
			rejectionMessage = "No multikueue adapter found"
		}
		return reconcile.Result{}, w.updateACS(ctx, wl, mkAc, kueue.CheckStateRejected, rejectionMessage)
	}

	// If the workload is deleted or finished there is a chance that its owner is also deleted. In that case
	// we skip calling `IsJobManagedByKueue` as its output would not be reliable.
	if !cleanupOnly {
		managed, unmanagedReason, err := adapter.IsJobManagedByKueue(ctx, w.client, types.NamespacedName{Name: owner.Name, Namespace: wl.Namespace})
		if err != nil {
			return reconcile.Result{}, err
		}

		if !managed {
			return reconcile.Result{}, w.updateACS(ctx, wl, mkAc, kueue.CheckStateRejected, fmt.Sprintf("The owner is not managed by Kueue: %s", unmanagedReason))
		}
	}

	// Avoid normal reconciliation on a replaced slice, which could delete or
	// repoint a still-running remote job. It may nevertheless be the slice
	// referenced by that worker when the job reaches a terminal state.
	if !isDeleted && workloadslicing.IsElasticWorkload(wl) && workloadslicing.IsReplaced(wl.Status) {
		return reconcile.Result{}, w.syncReplacedSliceTerminalStatus(ctx, wl, mkAc.Name, adapter)
	}

	// Without an adapter, the remote controller objects are found through the remote workloads.
	var controllerName string
	if adapter != nil {
		controllerName = owner.Name
	}
	grp, err := w.readGroup(ctx, wl, mkAc.Name, adapter, controllerName)
	if err != nil {
		return reconcile.Result{}, err
	}

	retryCleanupAfter, err := w.removeObjectsOnPreviousClusters(ctx, grp, req.String())
	if err != nil {
		return reconcile.Result{}, err
	}

	if isDeleted {
		for cluster := range grp.remotes {
			err := grp.removeUnsharedRemoteObjects(ctx, cluster)
			if err != nil {
				return reconcile.Result{}, err
			}
		}
		// A scale down deletes this workload but leaves the other workloads of the job
		// unchanged, so enqueue them to sync the shared remote controller object.
		if grp.jobHasMultipleWorkloads() {
			w.enqueueComponentWorkloads(ctx, wl)
		}
		// Remote workloads on unavailable clusters will be cleaned up by
		// the per-cluster GC once the cluster reconnects.
		w.deletedWlCache.Delete(req.String())
		return reconcile.Result{}, nil
	}

	res, err := w.reconcileGroup(ctx, grp)
	if retryCleanupAfter > 0 && (res.RequeueAfter == 0 || retryCleanupAfter < res.RequeueAfter) {
		res.RequeueAfter = retryCleanupAfter
	}
	return res, err
}

// removeObjectsOnPreviousClusters deletes the remote objects on the clusters the workload was
// admitted on before evictions cleared its cluster name, if those clusters are no longer in the
// MultiKueueConfig. The group no longer reads those clusters, so nothing else stops the remote
// jobs there, and they would keep running after the workload is dispatched again.
// The clusters come from the evictions seen by this process, and from the garbage collector,
// which finds the remote objects left by the evictions that an earlier process saw.
// It returns how long to wait before retrying the cleanup.
func (w *wlReconciler) removeObjectsOnPreviousClusters(ctx context.Context, group *wlGroup, key string) (time.Duration, error) {
	clusterNames, _ := w.previousClusterNames.Get(key)
	var retryAfter time.Duration
	for _, clusterName := range sets.List(clusterNames) {
		if clusterName == workload.ClusterName(group.local) {
			// group.local still names clusterName: it was either read before the eviction that
			// recorded clusterName, or admitted there again. Nothing can be removed yet, so keep
			// the entry for a later reconcile.
			ctrl.LoggerFrom(ctx).V(3).Info("Deferring removal of remote objects on a previous cluster the workload still names", "workerCluster", clusterName)
			continue
		}
		retry, err := w.removeObjectsOnPreviousCluster(ctx, group, clusterName)
		if err != nil {
			return 0, err
		}
		if retry {
			retryAfter = w.workerLostTimeout
			continue
		}
		// Drop only clusterName, so a cluster added by a concurrent eviction is kept.
		w.previousClusterNames.UpdateOrDelete(key, func(clusterNames sets.Set[string]) (sets.Set[string], bool) {
			remaining := clusterNames.Difference(sets.New(clusterName))
			return remaining, remaining.Len() == 0
		})
	}
	return retryAfter, nil
}

// removeObjectsOnPreviousCluster deletes the remote objects on clusterName that no other workload
// of the job uses, unless the group still reads that worker cluster, under this name or through
// another MultiKueueCluster, or it has no MultiKueueCluster.
// It returns true if the cleanup needs another attempt.
func (w *wlReconciler) removeObjectsOnPreviousCluster(ctx context.Context, group *wlGroup, clusterName string) (bool, error) {
	if _, inGroup := group.remoteClients[clusterName]; inGroup || slices.Contains(group.unavailableClusters, clusterName) {
		// The group reads this cluster, so the regular flow removes its remote objects.
		return false, nil
	}
	rc, found := w.clusters.controllerFor(clusterName)
	if !found {
		// Without a MultiKueueCluster the cluster cannot be reached.
		return false, nil
	}
	if !rc.connState.isConnected() {
		// A reconnected watch does not replay the remote workloads, so only the garbage
		// collector, which can be disabled, triggers a reconcile once the cluster is back.
		return true, nil
	}

	remWl := &kueue.Workload{}
	err := rc.getClient().Get(ctx, client.ObjectKeyFromObject(group.local), remWl)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}
	if err != nil {
		remWl = nil
	}
	if remWl != nil {
		for groupCluster, groupRemote := range group.remotes {
			if groupRemote != nil && groupRemote.UID == remWl.UID {
				// Both MultiKueueClusters point at one worker cluster. The group reads it, so the
				// remote objects are in use and the regular flow removes them.
				ctrl.LoggerFrom(ctx).V(3).Info("Keeping remote objects on a worker cluster the workload still reads",
					"workerCluster", clusterName, "readThrough", groupCluster)
				return false, nil
			}
		}
		if admitting := workload.ClusterName(group.local); admitting != "" && !group.IsFinished() && slices.Contains(group.unavailableClusters, admitting) {
			// clusterName may point at the same worker, so the cleanup could delete a running job.
			// Unrelated cleanup waits too, until the workload is evicted.
			ctrl.LoggerFrom(ctx).V(3).Info("Deferring removal of remote objects while the cluster of the workload is disconnected",
				"workerCluster", clusterName, "admittingWorkerCluster", admitting)
			return true, nil
		}
	}
	if err := group.removeUnsharedObjects(ctx, clusterName, rc, remWl); err != nil {
		return false, fmt.Errorf("removing remote objects on cluster %q: %w", clusterName, err)
	}
	ctrl.LoggerFrom(ctx).V(3).Info("Removed remote objects on a cluster removed from the MultiKueueConfig", "workerCluster", clusterName)
	return false, nil
}

func (w *wlReconciler) updateACS(ctx context.Context, wl *kueue.Workload, acs *kueue.AdmissionCheckState, status kueue.CheckState, message string) error {
	// Record the state being transitioned away from; acs.Message is set below for callers to reuse in events.
	message = api.TruncateConditionMessage(fmt.Sprintf("%s, Previously: %q", message, acs.State))
	return workloadpatching.PatchStatus(ctx, w.client, wl, kueue.MultiKueueControllerName, func(wl *kueue.Workload) (bool, error) {
		acs.State = status
		acs.Message = message
		acs.LastTransitionTime = metav1.NewTime(w.clock.Now())
		return workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, *acs, w.clock), nil
	})
}

func (w *wlReconciler) admittingWorkerLostSince(clusterName string) time.Time {
	if rc, found := w.clusters.controllerFor(clusterName); found {
		if since := rc.connState.lostSince(); since != nil {
			return *since
		}
	}
	return w.clock.Now()
}

// remoteClientsForWorkload returns the clients of the clusters in the admission check's MultiKueueConfig,
// plus the cluster that admitted the workload if it was removed from the config since.
// Removing a cluster from the config only stops new dispatches to it, so the workload keeps
// running there instead of being dispatched again while its remote objects are left behind.
func (w *wlReconciler) remoteClientsForWorkload(
	ctx context.Context,
	acName kueue.AdmissionCheckReference,
	local *kueue.Workload,
) (availableClients map[string]*remoteClient, unavailableClusters []string, err error) {
	cfg, err := w.helper.ConfigForAdmissionCheck(ctx, acName)
	if err != nil {
		return nil, nil, err
	}
	clusterNames := cfg.Spec.Clusters
	if admitting := workload.ClusterName(local); admitting != "" && !slices.Contains(clusterNames, admitting) {
		// Without a MultiKueueCluster the admitting cluster cannot be reached,
		// so leave it out and let the workload be retried right away.
		// Check the object rather than w.clusters: after a restart, the clusters reconciler
		// may not have added the cluster yet, while the cached Get waits for the informer to sync.
		err := w.client.Get(ctx, types.NamespacedName{Name: admitting}, &kueue.MultiKueueCluster{})
		if client.IgnoreNotFound(err) != nil {
			return nil, nil, err
		}
		if err == nil {
			clusterNames = append(clusterNames, admitting)
		}
	}
	availableClients = make(map[string]*remoteClient, len(clusterNames))
	for _, clusterName := range clusterNames {
		if client, found := w.clusters.controllerFor(clusterName); found && client.connState.isConnected() {
			availableClients[clusterName] = client
		} else {
			unavailableClusters = append(unavailableClusters, clusterName)
		}
	}
	return availableClients, unavailableClusters, nil
}

func (w *wlReconciler) adapter(local *kueue.Workload) (jobframework.MultiKueueAdapter, *metav1.OwnerReference) {
	// Try job owner annotations for multi-owner workloads (e.g., LWS).
	if gvkStr, ok := local.Annotations[constants.JobOwnerGVKAnnotation]; ok {
		if adapter, found := w.adapters[gvkStr]; found {
			if jobName, ok := local.Annotations[constants.JobOwnerNameAnnotation]; ok && jobName != "" {
				apiVersion, kind := adapter.GVK().ToAPIVersionAndKind()
				return adapter, &metav1.OwnerReference{
					APIVersion: apiVersion,
					Kind:       kind,
					Name:       jobName,
				}
			}
		}
	}

	if controller := metav1.GetControllerOf(local); controller != nil {
		adapterKey := schema.FromAPIVersionAndKind(controller.APIVersion, controller.Kind).String()
		return w.adapters[adapterKey], controller
	} else if refs := local.GetOwnerReferences(); len(refs) > 0 {
		adapterKey := schema.FromAPIVersionAndKind(refs[0].APIVersion, refs[0].Kind).String()
		return w.adapters[adapterKey], &refs[0]
	}
	return nil, nil
}

// syncReplacedSliceTerminalStatus recovers worker completion during an elastic
// slice handover. The replacement may have manager quota but still be waiting
// for worker admission, so ordinary replacement reconciliation cannot sync
// the job. Do not dispatch, clean up, or repoint objects via the old slice.
func (w *wlReconciler) syncReplacedSliceTerminalStatus(
	ctx context.Context,
	wl *kueue.Workload,
	acName kueue.AdmissionCheckReference,
	adapter jobframework.MultiKueueAdapter,
) error {
	syncer, ok := adapter.(jobframework.MultiKueueTerminalJobStatusSyncer)
	if !ok || wl.Status.ClusterName == nil || *wl.Status.ClusterName == "" {
		return nil
	}

	remoteClients, _, err := w.remoteClientsForWorkload(ctx, acName, wl)
	if err != nil {
		return err
	}
	remoteClient, found := remoteClients[*wl.Status.ClusterName]
	if !found {
		ctrl.LoggerFrom(ctx).V(3).Info("Skipping terminal job status recovery because the admitting worker is unavailable",
			"workload", workload.Key(wl), "workerCluster", *wl.Status.ClusterName)
		return nil
	}
	synced, err := syncer.SyncTerminalJobStatus(ctx, w.client, remoteClient.getClient(), wl, w.origin)
	if err != nil {
		return fmt.Errorf("syncing terminal status from replaced workload slice %s on worker %s: %w",
			workload.Key(wl), *wl.Status.ClusterName, err)
	}
	if synced {
		ctrl.LoggerFrom(ctx).V(3).Info("Recovered terminal job status from replaced workload slice",
			"workload", workload.Key(wl), "workerCluster", *wl.Status.ClusterName)
	}
	return nil
}

// readGroup builds the wlGroup of the local workload. It reads the remote workload from each
// connected cluster returned by remoteClientsForWorkload, storing nil when the cluster has no
// remote workload, and records the clusters that cannot be read.
func (w *wlReconciler) readGroup(ctx context.Context, local *kueue.Workload, acName kueue.AdmissionCheckReference, adapter jobframework.MultiKueueAdapter, controllerName string) (*wlGroup, error) {
	rClients, unavailable, err := w.remoteClientsForWorkload(ctx, acName, local)
	if err != nil {
		return nil, fmt.Errorf("admission check %q: %w", acName, err)
	}

	grp := wlGroup{
		local:               local,
		localClient:         w.client,
		remotes:             make(map[string]*kueue.Workload, len(rClients)),
		remoteClients:       rClients,
		acName:              acName,
		jobAdapter:          adapter,
		controllerKey:       types.NamespacedName{Name: controllerName, Namespace: local.Namespace},
		unavailableClusters: unavailable,
		dispatchAttempt:     dispatchAttempt(local),
	}

	for remote, rClient := range rClients {
		wl := &kueue.Workload{}
		err := rClient.getClient().Get(ctx, client.ObjectKeyFromObject(local), wl)
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		if err != nil {
			wl = nil
		}
		grp.remotes[remote] = wl
	}
	return &grp, nil
}

func (w *wlReconciler) reconcileGroup(ctx context.Context, group *wlGroup) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx).WithValues("op", "reconcileGroup")
	log.V(3).Info("Reconcile Workload Group")

	acs := admissioncheck.FindAdmissionCheck(group.local.Status.AdmissionChecks, group.acName)

	// 1. Ignore Elastic workloads Finished when:
	// - Workload is "Finished" as a result workload slice replacement, OR
	// - Workload doesn't have quota reservation as a result of scale-up, i.e., scaling-up in progress,
	//   unless it was evicted and its remote objects need cleanup.
	if group.isElasticReplacedOrScalingUp() {
		return reconcile.Result{}, nil
	}

	// 2. Delete all remote workloads when the local workload is finished or has no quota reservation.
	if group.IsFinished() || !workload.HasQuotaReservation(group.local) {
		return w.deleteRemoteWorkloads(ctx, log, group)
	}

	// 3. Finish the local workload when the remote workload is finished.
	if remoteFinishedCond, remote := group.bestMatchByCondition(kueue.WorkloadFinished, false); remoteFinishedCond != nil {
		return w.reconcileRemoteFinished(ctx, log, group, acs, remote, remoteFinishedCond)
	}

	// 4. Handle workload eviction
	remoteEvictCond, evictedRemote := group.bestMatchByCondition(kueue.WorkloadEvicted, false)
	if remoteEvictCond != nil {
		log = log.WithValues("remote", evictedRemote, "remoteWorkload", klog.KObj(group.remotes[evictedRemote]))
		ctx = ctrl.LoggerInto(ctx, log)
		if done, result, err := w.reconcileRemoteEviction(ctx, log, group, acs, evictedRemote, remoteEvictCond); done {
			return result, err
		}
	}

	// 5. Delete workloads that are out of sync or are not in the chosen worker,
	// except for four cases (in which we'll update the remote workload accordingly):
	// - elastic workloads which have been scaled down
	// - workloads for which workload priority has changed
	// - workloads for which the priority boost has changed
	// - workloads with tolerations added to their PodSets
	// Remote workloads deactivated by their worker are kept. Recreating them would
	// reset their admission check retry history, and the worker would reject them again.
	for rem, remWl := range group.remotes {
		if remWl != nil && !isDeactivatedOnWorker(group.local, remWl, group.dispatchAttempt) &&
			(isRemoteSpecOutOfSync(group.local.Spec, remWl.Spec) || !ptr.Equal(group.local.Spec.PriorityBoost, remWl.Spec.PriorityBoost)) {
			updated, err := updateRemoteWorkload(ctrl.LoggerInto(ctx, log), group.remoteClients[rem].getClient(), group.local, remWl)
			if err != nil {
				return reconcile.Result{}, fmt.Errorf("updating remote workload on worker cluster %q: %w", rem, err)
			}
			if updated {
				continue
			}

			if err := client.IgnoreNotFound(group.RemoveRemoteObjects(ctx, rem)); err != nil {
				err = fmt.Errorf("removing out of sync remote objects on worker cluster %q: %w", rem, err)
				return reconcile.Result{}, utillogging.ErrorWithValues(err, "workerCluster", rem)
			}
			group.remotes[rem] = nil
		}
	}

	// 6. While Pending, selecting a deactivated admission would delete other
	// candidates before they can admit. Keep the existing eviction path once
	// the manager has started evicting the local workload.
	pending := acs.State == kueue.CheckStatePending
	_, admittingRemote := group.bestMatchByCondition(kueue.WorkloadAdmitted, pending)
	if pending && workload.IsActive(group.local) && !workload.IsEvicted(group.local) &&
		(admittingRemote != "" || group.hasRemoteDeactivatedOnWorker()) {
		targetCluster, err := w.singleTargetCluster(ctx, group)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("getting the target worker cluster: %w", err)
		}
		var rejectionMessage string
		admittingRemote, rejectionMessage = group.pendingAdmission(admittingRemote, targetCluster)
		if rejectionMessage != "" {
			return reconcile.Result{}, w.updateACS(ctx, group.local, acs, kueue.CheckStateRejected, rejectionMessage)
		}
	}

	// 6a. Converge onto the admitting worker or handle its loss.
	if admittingRemote != "" {
		return w.reconcileAdmittingRemote(ctx, log, group, acs, admittingRemote)
	}
	if acs.State == kueue.CheckStateReady {
		return w.reconcileAdmittingRemoteLost(ctx, log, group, acs)
	}

	// 6b. No admitting remote was selected, so the copied status is stale.
	// Eviction clears status.clusterName, so while any worker is unreachable a
	// remote there may still run: keep the status, and retry an evicted workload later.
	var resetErr error
	if _, canReset := group.localStatusResetter(); canReset {
		if group.mayHaveUnreadRemotes() {
			if workload.IsEvicted(group.local) {
				log.V(3).Info("Deferring the reset of the local job status, some clusters are unavailable", "unavailableClusters", group.unavailableClusters, "retryAfter", w.workerLostTimeout)
				return reconcile.Result{RequeueAfter: w.workerLostTimeout}, nil
			}
		} else if err := w.resetLocalStatus(ctx, group); err != nil {
			resetErr = fmt.Errorf("resetting local job status: %w", err)
		}
	}

	// 7. Open the preemption gate if applicable
	requeueAfterSynchronize, err := w.openNextPreemptionGate(ctx, group)
	if err != nil {
		return reconcile.Result{}, errors.Join(resetErr, err)
	}

	// 8. Skip nomination while eviction is still in progress or the
	// admission check is not yet Pending.
	if workload.ShouldSkipClusterNomination(acs, group.local, group.IsElasticWorkload()) {
		log.V(3).Info("Skipping cluster nomination phase")
		return reconcile.Result{RequeueAfter: requeueAfterSynchronize}, resetErr
	}

	// 9. Report why no worker reserved quota. This runs before the nomination, which
	// patches the local workload and so invalidates acs.
	var reportErr error
	if err := w.syncQuotaReservationFailures(ctx, group, acs); err != nil {
		reportErr = fmt.Errorf("syncing quota reservation failures: %w", err)
	}

	if err := w.nominateAndSynchronizeWorkers(ctx, group); err != nil {
		return reconcile.Result{}, errors.Join(resetErr, reportErr, err)
	}
	return reconcile.Result{RequeueAfter: requeueAfterSynchronize}, errors.Join(resetErr, reportErr)
}

// deleteRemoteWorkloads deletes the remote workloads of a group whose local workload
// is finished or has no quota reservation. When the local workload is not finished,
// it also resets the status copied from a remote object onto the local job. It
// requeues after workerLostTimeout while some worker clusters are unavailable.
func (w *wlReconciler) deleteRemoteWorkloads(ctx context.Context, log klog.Logger, group *wlGroup) (reconcile.Result, error) {
	var errs []error
	for rem := range group.remotes {
		if err := group.removeUnsharedRemoteObjects(ctx, rem); err != nil {
			err = fmt.Errorf("removing remote objects on worker cluster %q: %w", rem, err)
			errs = append(errs, utillogging.ErrorWithValues(err, "workerCluster", rem))
		}
	}
	if !group.IsFinished() {
		if err := w.resetLocalStatus(ctx, group); err != nil {
			errs = append(errs, fmt.Errorf("resetting local job status: %w", err))
		}
	}
	if group.mayHaveUnreadRemotes() {
		log.V(3).Info("Retrying remote workload cleanup, some clusters are unavailable", "unavailableClusters", group.unavailableClusters, "retryAfter", w.workerLostTimeout)
		return reconcile.Result{RequeueAfter: w.workerLostTimeout}, errors.Join(errs...)
	}
	return reconcile.Result{}, errors.Join(errs...)
}

// reconcileRemoteFinished finishes the local workload when a remote workload is
// finished. When the remote workload finished because of a sync failure, it resets
// the admission check to Retry instead, so that the workload is dispatched again.
func (w *wlReconciler) reconcileRemoteFinished(
	ctx context.Context,
	log klog.Logger,
	group *wlGroup,
	acs *kueue.AdmissionCheckState,
	remote string,
	remoteFinishedCond *metav1.Condition,
) (result reconcile.Result, retErr error) {
	defer func() {
		retErr = utillogging.ErrorWithValues(retErr, "workerCluster", remote)
	}()

	// A remote OutOfSync or OwnerNotFound finish is a sync failure, not a job completion:
	// reset to Retry to re-dispatch rather than finishing (which would strand the manager
	// Job/Pod). Always return so it never falls through to Finish; patch only while still
	// Ready so a re-reconcile can't see Retry and wrongly finish. Elastic workloads use
	// OutOfSync for slice replacement, so they are excluded from that reason's reset.
	isSyncFailure := (remoteFinishedCond.Reason == kueue.WorkloadFinishedReasonOutOfSync && !group.IsElasticWorkload()) ||
		remoteFinishedCond.Reason == kueue.WorkloadFinishedReasonOwnerNotFound
	if isSyncFailure {
		if acs == nil || acs.State != kueue.CheckStateReady {
			log.V(3).Info("Skipping remote sync-failure reset, admission check is not Ready", "workerCluster", remote, "reason", remoteFinishedCond.Reason)
			return reconcile.Result{}, nil
		}
		msg := fmt.Sprintf("Remote workload on worker cluster %q is out of sync with its user job, resetting for re-dispatch", remote)
		if err := w.updateACS(ctx, group.local, acs, kueue.CheckStateRetry, msg); err != nil {
			err = fmt.Errorf("resetting admission check after sync failure on worker cluster %q: %w", remote, err)
			return reconcile.Result{}, utillogging.ErrorWithValues(err, "reason", remoteFinishedCond.Reason)
		}
		w.recorder.Eventf(group.local, nil, corev1.EventTypeWarning, "MultiKueue", "MultiKueue", api.TruncateEventMessage(acs.Message))
		return reconcile.Result{}, nil
	}

	// NOTE: we can have a race condition setting the wl status here, and it being updated by the job controller,
	// it should not be problematic, but the "From remote xxxx:" could be lost ....

	if group.jobAdapter != nil {
		remoteCl := group.remoteClients[remote].getClient()
		if _, err := jobframework.ValidateRemoteObjectOwnership(ctx, remoteCl, group.controllerKey, group.jobAdapter.GVK(), w.origin); err != nil {
			return reconcile.Result{}, fmt.Errorf("validating remote controller object on worker cluster %q: %w", remote, err)
		}

		// The deferred flag is irrelevant here: the remote workload is
		// Finished, so determineStatusUpdate always syncs (never defers).
		if _, err := group.jobAdapter.SyncJob(ctx, w.client, remoteCl, group.controllerKey, group.local.Name, w.origin); err != nil {
			// we should retry this
			return reconcile.Result{}, fmt.Errorf("copying remote controller status from worker cluster %q: %w", remote, err)
		}
	} else {
		log.V(3).Info("Skipping owner status copy for a group with no adapter", "workerCluster", remote)
	}

	// finish workload and copy the status to the local one
	return reconcile.Result{}, workload.Finish(ctx, w.client, group.local, remoteFinishedCond.Reason, remoteFinishedCond.Message, w.clock)
}

// reconcileRemoteEviction handles a workload whose remote workload is evicted.
// When the workload is also evicted on the manager cluster, it syncs the remote job
// status. When the admission check is Ready, it resets the check to Retry so that
// the workload is admitted again.
// Returns done=true when reconciliation should stop.
func (w *wlReconciler) reconcileRemoteEviction(
	ctx context.Context,
	log klog.Logger,
	group *wlGroup,
	acs *kueue.AdmissionCheckState,
	evictedRemote string,
	remoteEvictCond *metav1.Condition,
) (done bool, result reconcile.Result, retErr error) {
	remoteCl := group.remoteClients[evictedRemote].getClient()
	remoteWl := group.remotes[evictedRemote]
	defer func() {
		retErr = utillogging.ErrorWithValues(retErr, "workerCluster", evictedRemote, "remoteWorkload", klog.KObj(remoteWl))
	}()

	// workload evicted on manager cluster
	if workload.IsEvicted(group.local) {
		if group.jobAdapter == nil {
			return true, reconcile.Result{}, nil
		}
		exists, err := jobframework.ValidateRemoteObjectOwnership(ctx, remoteCl, group.controllerKey, group.jobAdapter.GVK(), w.origin)
		if err != nil {
			return true, reconcile.Result{}, fmt.Errorf("validating remote controller object on worker cluster %q: %w", evictedRemote, err)
		}
		if !exists {
			return true, reconcile.Result{}, nil
		}

		deferred, err := group.jobAdapter.SyncJob(ctx, w.client, remoteCl, group.controllerKey, group.local.Name, w.origin)
		if err != nil {
			// We'll retry this in the next reconciling.
			return true, reconcile.Result{}, fmt.Errorf("syncing remote controller object on worker cluster %q: %w", evictedRemote, err)
		}
		if deferred {
			// Eviction re-suspended the local Job; requeue short to retry the
			// status sync instead of dropping it. See syncDeferredRequeueAfter.
			log.V(3).Info("Sync deferred until local job is unsuspended; requeuing on short timer")
			return true, reconcile.Result{RequeueAfter: syncDeferredRequeueAfter}, nil
		}
		return true, reconcile.Result{}, nil
	}

	if acs.State == kueue.CheckStateReady {
		// workload evicted on worker cluster
		if err := workloadpatching.PatchAdmissionStatus(ctx, w.client, group.local, w.clock, func(wl *kueue.Workload) (bool, error) {
			acs.Message = fmt.Sprintf("Workload evicted on worker cluster: %q, resetting for re-admission. Previously: %q", *group.local.Status.ClusterName, acs.State)
			acs.State = kueue.CheckStateRetry
			acs.LastTransitionTime = metav1.NewTime(w.clock.Now())
			return workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, *acs, w.clock), nil
		}); err != nil {
			return true, reconcile.Result{}, fmt.Errorf("resetting admission check after eviction on worker cluster %q: %w", evictedRemote, err)
		}

		metrics.ReportMultiKueueWorkloadEvicted(admittedClusterQueue(group.local), evictedRemote, remoteEvictCond.Reason, w.roleTracker)

		w.recorder.Eventf(group.local, nil, corev1.EventTypeNormal, "MultiKueue", "MultiKueue", acs.Message)
		return true, reconcile.Result{}, nil
	}
	return false, reconcile.Result{}, nil
}

// reconcileAdmittingRemoteLost handles a Ready admission check when no remote workload
// is admitted. The reachability of the admitting worker decides the response:
//   - A known admitting worker that is unreachable (e.g. its watch is reconnecting): the
//     remote is likely still running, so keep the workload admitted and retry only once the
//     worker stays unreachable past workerLostTimeout, measured from when the loss was first
//     observed.
//   - An empty ClusterName: this cannot arise from normal admission, so surface it and retry.
//   - Otherwise (reachable with no admitted remote, e.g. reconcileGroup deleted its remote
//     as out of sync): the admitted remote is gone, so retry immediately.
func (w *wlReconciler) reconcileAdmittingRemoteLost(ctx context.Context, log klog.Logger, group *wlGroup, acs *kueue.AdmissionCheckState) (reconcile.Result, error) {
	admitting := ptr.Deref(group.local.Status.ClusterName, "")
	if admitting != "" && slices.Contains(group.unavailableClusters, admitting) {
		lostSince := w.admittingWorkerLostSince(admitting)
		if remainingWaitTime := w.workerLostTimeout - w.clock.Since(lostSince); remainingWaitTime > 0 {
			log.V(3).Info("Admitting remote temporarily unreachable, waiting before retry", "workerCluster", admitting, "retryAfter", remainingWaitTime)
			return reconcile.Result{RequeueAfter: remainingWaitTime}, nil
		}
		return reconcile.Result{}, w.updateACS(ctx, group.local, acs, kueue.CheckStateRetry, "Admitting remote lost")
	}
	if admitting == "" {
		// Under normal operation this is unreachable: A Ready check with no ClusterName indicates a bug in Kueue
		// (or an externally modified / stale workload), so surface it and retry instead of looping silently.
		log.V(1).Info("Admission check is Ready but ClusterName is empty")
		return reconcile.Result{}, w.updateACS(ctx, group.local, acs, kueue.CheckStateRetry,
			"Admission check is Ready but no admitting cluster is recorded; this is unexpected, please report it")
	}
	return reconcile.Result{}, w.updateACS(ctx, group.local, acs, kueue.CheckStateRetry, "Admitting remote no longer exists")
}

// reconcileAdmittingRemote converges the group onto the admitting remote workload. It
// deletes the remote workloads on the other worker clusters, syncs the remote job
// status, and syncs the admission check with the admitting remote workload. When the
// workload is evicted on the manager cluster, it sets a deactivation target on the
// admitting remote workload instead.
func (w *wlReconciler) reconcileAdmittingRemote(
	ctx context.Context,
	log klog.Logger,
	group *wlGroup,
	acs *kueue.AdmissionCheckState,
	admittingRemote string,
) (result reconcile.Result, retErr error) {
	// remove the non-selected worker workloads
	for rem, remWl := range group.remotes {
		if remWl != nil && rem != admittingRemote {
			if err := client.IgnoreNotFound(group.RemoveRemoteObjects(ctx, rem)); err != nil {
				err = fmt.Errorf("removing remote objects on non-admitting worker cluster %q: %w", rem, err)
				return reconcile.Result{}, utillogging.ErrorWithValues(err, "workerCluster", rem)
			}
			group.remotes[rem] = nil
		}
	}

	remoteCl := group.remoteClients[admittingRemote].getClient()
	remoteWl := group.remotes[admittingRemote]

	log = log.WithValues("remote", admittingRemote, "remoteWorkload", klog.KObj(remoteWl))
	ctx = ctrl.LoggerInto(ctx, log)
	defer func() {
		retErr = utillogging.ErrorWithValues(retErr, "workerCluster", admittingRemote, "remoteWorkload", klog.KObj(remoteWl))
	}()

	evictedCond := apimeta.FindStatusCondition(group.local.Status.Conditions, kueue.WorkloadEvicted)
	if workload.HasQuotaReservation(group.local) && evictedCond != nil && evictedCond.Status == metav1.ConditionTrue {
		err := workloadpatching.PatchAdmissionStatus(ctx, remoteCl, remoteWl, w.clock, func(remoteWl *kueue.Workload) (bool, error) {
			return workload.SetDeactivationTarget(
				remoteWl,
				kueue.WorkloadEvictedOnManagerCluster,
				fmt.Sprintf("Evicted on manager: %s", evictedCond.Message),
			), nil
		})
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("setting deactivation target on remote workload on worker cluster %q: %w", admittingRemote, err)
		}
		return reconcile.Result{}, nil
	}

	if _, err := jobframework.ValidateRemoteObjectOwnership(ctx, remoteCl, group.controllerKey, group.jobAdapter.GVK(), w.origin); err != nil {
		return reconcile.Result{}, fmt.Errorf("validating remote controller object on worker cluster %q: %w", admittingRemote, err)
	}

	syncDeferred, err := group.jobAdapter.SyncJob(ctx, w.client, remoteCl, group.controllerKey, group.local.Name, w.origin)
	if err != nil {
		// We'll retry this in the next reconciling.
		return reconcile.Result{}, fmt.Errorf("syncing remote controller object on worker cluster %q: %w", admittingRemote, err)
	}

	// Count an admission only when the sync actually flips the admission check
	// to Ready in this reconcile.
	wasReady := acs.State == kueue.CheckStateReady

	if err := w.syncAdmittingRemoteState(ctx, group, admittingRemote, acs); err != nil {
		return reconcile.Result{}, err
	}
	if !wasReady && acs.State == kueue.CheckStateReady {
		metrics.ReportMultiKueueWorkloadAdmitted(admittedClusterQueue(group.local), admittingRemote, w.roleTracker)
		w.reportNominationRounds(group.local)
	}
	if syncDeferred {
		// The local Job is still suspended; requeue short so the next SyncJob
		// can propagate the remote status. See syncDeferredRequeueAfter.
		log.V(3).Info("Sync deferred until local job is unsuspended; requeuing on short timer")
		return reconcile.Result{RequeueAfter: syncDeferredRequeueAfter}, nil
	}
	// The periodic sync of an admitted workload is background work, so requeue it at
	// low priority. The queue keeps the highest priority of a queued workload, so a
	// default priority here would raise the low priority reconnect events of every
	// admitted workload of the worker, and new workloads would wait behind them.
	return reconcile.Result{RequeueAfter: w.workerLostTimeout, Priority: new(handler.LowPriority)}, nil
}

// openNextPreemptionGate opens the next MultiKueue preemption gate on a remote workload
// when the MultiKueueOrchestratedPreemption feature gate is enabled. It returns when to
// reconcile again, so that the next preemption gate is considered.
func (w *wlReconciler) openNextPreemptionGate(ctx context.Context, group *wlGroup) (time.Duration, error) {
	if !features.Enabled(features.MultiKueueOrchestratedPreemption) {
		return 0, nil
	}
	remWlName, requeueIn := w.workloadToOpenPreemptionGate(ctx, group)
	if remWlName != nil {
		remWl := group.remotes[*remWlName]
		remClient := group.remoteClients[*remWlName]
		workload.OpenPreemptionGate(remWl, constants.MultiKueuePreemptionGate, metav1.NewTime(w.clock.Now()))
		if err := remClient.getClient().Status().Update(ctx, remWl); err != nil {
			return 0, fmt.Errorf("opening preemption gate of remote workload on worker cluster %q: %w", *remWlName, err)
		}
	}
	// Ensure there is a reconcile that considers the next preemption gate.
	return requeueIn, nil
}

// syncQuotaReservationFailures sets the admission check message to the reasons the
// workers reported for not reserving quota. Once these reasons no longer apply, it
// clears the message, but only if this function set it. This keeps messages set on
// other transitions, such as the reset to Pending after an eviction.
func (w *wlReconciler) syncQuotaReservationFailures(ctx context.Context, group *wlGroup, acs *kueue.AdmissionCheckState) error {
	message := group.quotaReservationFailuresMessage()
	if message == acs.Message {
		return nil
	}
	// Keep messages set on other transitions, e.g. the reset to Pending after an eviction.
	if message == "" && !strings.HasPrefix(acs.Message, noWorkerReservedQuotaMessagePrefix) {
		return nil
	}
	return workloadpatching.PatchAdmissionStatus(ctx, w.client, group.local, w.clock, func(wl *kueue.Workload) (bool, error) {
		acs.Message = message
		return workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, *acs, w.clock), nil
	})
}

// resetLocalStatus resets the status copied from a remote object onto the local
// job, for adapters that support it.
func (w *wlReconciler) resetLocalStatus(ctx context.Context, group *wlGroup) error {
	resetter, ok := group.localStatusResetter()
	if !ok {
		return nil
	}
	return resetter.ResetLocalStatus(ctx, w.client, group.controllerKey)
}

// updateRemoteWorkload updates the remote Workload in the cases that keep its
// admission valid (elastic scale-down, priority change, priority boost change,
// added tolerations), and reports whether the remote Workload was updated
// instead of needing recreation.
func updateRemoteWorkload(ctx context.Context, remoteClient client.Client, local, remote *kueue.Workload) (bool, error) {
	updated := remote.DeepCopy()
	specUpdated := applyInPlaceSpecUpdates(ctrl.LoggerFrom(ctx), local, updated)
	if specUpdated {
		if err := remoteClient.Update(ctx, updated); err != nil {
			return false, err
		}
		*remote = *updated
	}

	// Added tolerations keep the remote admission valid, so the remote
	// Workload is updated instead of being recreated. They are updated
	// separately, so that a rejection does not block the updates above.
	tolerationsAdded, err := addRemoteTolerations(ctx, remoteClient, local, updated)
	if err != nil {
		return false, fmt.Errorf("adding tolerations: %w", err)
	}
	if tolerationsAdded {
		*remote = *updated
	}
	return specUpdated || tolerationsAdded, nil
}

// applyInPlaceSpecUpdates applies in-place spec changes from local to remote
// (priority boost, elastic scale-down, and workload priority) and reports
// whether remote needs to be updated.
func applyInPlaceSpecUpdates(log klog.Logger, local, remote *kueue.Workload) bool {
	var remotePreemptionGates []kueue.PreemptionGate
	if features.Enabled(features.MultiKueueOrchestratedPreemption) {
		remotePreemptionGates = remote.Spec.PreemptionGates
	}

	specOutOfSync := isRemoteSpecOutOfSync(local.Spec, remote.Spec)
	boostOutOfSync := !ptr.Equal(local.Spec.PriorityBoost, remote.Spec.PriorityBoost)

	// The priority boost is updated in place. Set it first, so that the
	// priority check below only detects other priority changes. Only mark
	// remote for update when no other spec field is out of sync.
	remote.Spec.PriorityBoost = local.Spec.PriorityBoost
	updated := boostOutOfSync && !specOutOfSync

	// For elastic workloads detect a scale-down event and propagate changes to the remote.
	if workloadslicing.IsElasticWorkload(local) && workloadslicing.ScaledDown(workload.ExtractPodSetCountsFromWorkload(remote), workload.ExtractPodSetCountsFromWorkload(local)) {
		local.Spec.DeepCopyInto(&remote.Spec)
		updated = true
	}

	// Update the workload priority class and priority if needed.
	if workload.PriorityChanged(log, local, remote) {
		remote.Spec.PriorityClassRef = local.Spec.PriorityClassRef
		remote.Spec.Priority = local.Spec.Priority
		updated = true
	}

	if updated && features.Enabled(features.MultiKueueOrchestratedPreemption) {
		// Make sure to not overwrite preemption gates which are managed by the worker.
		remote.Spec.PreemptionGates = remotePreemptionGates
	}

	return updated
}

// addRemoteTolerations copies the tolerations added to the local Workload to the
// remote Workload, and reports whether the local Workload added any.
func addRemoteTolerations(ctx context.Context, remoteClient client.Client, local, remote *kueue.Workload) (bool, error) {
	if !features.Enabled(features.AllowAddingPodTemplateTolerations) {
		return false, nil
	}
	updated := remote.DeepCopy()
	if !utiltolerations.CopyAddedByName(workload.PodTemplates(updated), workload.PodTemplates(local)) {
		return false, nil
	}
	err := remoteClient.Update(ctx, updated)
	if apierrors.IsForbidden(err) {
		// A Forbidden error is permanent: the worker rejects the tolerations,
		// for example when it runs an older Kueue or has the feature gate
		// disabled. Retrying cannot fix it, and returning the error would keep
		// MultiKueue from syncing the job and the admission state, so the error
		// is only logged and the remote Workload is kept.
		ctrl.LoggerFrom(ctx).Error(err, "Worker rejected the added tolerations of the remote Workload", "remoteWorkload", klog.KObj(remote))
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("updating remote workload: %w", err)
	}
	*remote = *updated
	return true, nil
}

// isDeactivatedOnWorker reports whether the worker deactivated the remote workload
// during the local workload's current dispatch attempt, for example because an
// admission check of the worker was rejected. A deactivated remote with a missing or
// different attempt annotation is stale (left over from an earlier attempt or created
// before this annotation existed) and is recreated instead. The manager deactivates a
// remote workload only after it evicts or deactivates the local one.
func isDeactivatedOnWorker(local, remote *kueue.Workload, attempt string) bool {
	if workload.IsActive(remote) || !workload.IsActive(local) || workload.IsEvicted(local) ||
		isDeactivatedByManagerEviction(remote) {
		return false
	}
	return attempt != "" && remote.Annotations[dispatchAttemptAnnotation] == attempt
}

// A quota release ends a dispatch attempt, even if the workload reserves quota
// again in the same second without an eviction. Read both values from the same
// persisted workload so the marker survives manager restarts and missed events.
func dispatchAttempt(wl *kueue.Workload) string {
	if !workload.HasQuotaReservation(wl) {
		return ""
	}
	var releases int64
	if stats := wl.Status.SchedulingStats; stats != nil {
		releases = ptr.Deref(stats.QuotaReleaseCount, 0)
	}
	return fmt.Sprintf("%s/%d", wl.UID, releases)
}

// isDeactivatedByManagerEviction reports whether the remote workload was deactivated
// because the manager evicted the local workload. The local workload can reserve quota
// again, which clears its Evicted condition, before the manager deletes such a remote.
// The worker records the cause in the DeactivationTarget condition until it evicts the
// remote workload, and then in the reason of the Evicted condition.
func isDeactivatedByManagerEviction(remote *kueue.Workload) bool {
	if cond := apimeta.FindStatusCondition(remote.Status.Conditions, kueue.WorkloadDeactivationTarget); cond != nil && cond.Status == metav1.ConditionTrue {
		return cond.Reason == kueue.WorkloadEvictedOnManagerCluster
	}
	cond := apimeta.FindStatusCondition(remote.Status.Conditions, kueue.WorkloadEvicted)
	return cond != nil && cond.Status == metav1.ConditionTrue &&
		cond.Reason == workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadEvictedOnManagerCluster)
}

func isRemoteSpecOutOfSync(local, remote kueue.WorkloadSpec) bool {
	// The priority boost is updated in place, so a difference in it is not
	// considered as out-of-sync.
	local.PriorityBoost = nil
	remote.PriorityBoost = nil
	// Preemption gates should be treated independently on the remotes and manager,
	// so any differences should not be considered as out-of-sync.
	local.PreemptionGates = nil
	remote.PreemptionGates = nil
	// WaitForPodsReady is not updated in place on existing remotes (e.g. after
	// upgrade migration or post-dispatch edits), so differences should not mark
	// the remote out of sync.
	// TODO(#21307): Revisit before Beta removes the annotation fallback.
	local.WaitForPodsReady = nil
	remote.WaitForPodsReady = nil
	return !equality.Semantic.DeepEqual(local, remote)
}

func listComponentWorkloads(ctx context.Context, c client.Client, wl *kueue.Workload) (*kueue.WorkloadList, error) {
	log := ctrl.LoggerFrom(ctx)

	ownerGVK, hasGVK := wl.Annotations[constants.JobOwnerGVKAnnotation]
	if !hasGVK {
		return nil, nil
	}

	var ownerUID string
	for _, ref := range wl.OwnerReferences {
		refGVK := schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind).String()
		if refGVK == ownerGVK {
			ownerUID = string(ref.UID)
			break
		}
	}
	if ownerUID == "" {
		log.V(3).Info("Workload has JobOwnerGVKAnnotation but no matching owner reference", "ownerGVK", ownerGVK)
		return nil, nil
	}

	componentWorkloads := &kueue.WorkloadList{}
	if err := c.List(ctx, componentWorkloads,
		client.InNamespace(wl.Namespace),
		client.MatchingFields{indexer.OwnerReferenceUID: ownerUID},
	); err != nil {
		return nil, err
	}

	log.V(5).Info("Listed component workloads", "count", len(componentWorkloads.Items))
	return componentWorkloads, nil
}

// singleTargetCluster returns the only worker cluster that nominateAndSynchronizeWorkers
// dispatches the workload to: the cluster of its component workloads or, for an elastic
// workload, the cluster it runs on. It returns an empty string when there is no such
// cluster.
func (w *wlReconciler) singleTargetCluster(ctx context.Context, group *wlGroup) (string, error) {
	componentWorkloads, err := listComponentWorkloads(ctx, w.client, group.local)
	if err != nil {
		return "", err
	}
	if clusterName, err := w.getComponentWorkloadsClusterName(group.local, componentWorkloads); clusterName != "" || err != nil {
		return clusterName, err
	}
	if group.IsElasticWorkload() {
		return workload.ClusterName(group.local), nil
	}
	return "", nil
}

func (w *wlReconciler) getComponentWorkloadsClusterName(wl *kueue.Workload, componentWorkloads *kueue.WorkloadList) (string, error) {
	if componentWorkloads == nil {
		return "", nil
	}

	var clusterName string
	for i := range componentWorkloads.Items {
		member := &componentWorkloads.Items[i]
		if member.Name == wl.Name {
			continue
		}

		if memberCluster := workload.ClusterName(member); memberCluster != "" {
			if clusterName != "" && clusterName != memberCluster {
				err := fmt.Errorf("component workloads assigned to different clusters: %q and %q (workload %s)", clusterName, memberCluster, klog.KObj(member))
				return "", utillogging.ErrorWithValues(err,
					"workerCluster", clusterName, "otherWorkerCluster", memberCluster, "componentWorkload", klog.KObj(member))
			}
			clusterName = memberCluster
		}
	}

	return clusterName, nil
}

func isPrimaryComponentWorkload(wl *kueue.Workload, adapter jobframework.MultiKueueAdapter, componentWorkloads *kueue.WorkloadList) bool {
	multiWorkloadAdapter, hasMultiWorkload := adapter.(jobframework.MultiKueueMultiWorkloadAdapter)
	if !hasMultiWorkload || componentWorkloads == nil {
		return true
	}

	if multiWorkloadAdapter.GetWorkloadIndex(wl) < 0 {
		return false
	}

	for i := range componentWorkloads.Items {
		member := &componentWorkloads.Items[i]
		if member.Name == wl.Name {
			continue
		}

		if hasLowerIndex(multiWorkloadAdapter, member, wl) {
			return false
		}
	}

	return true
}

func hasLowerIndex(adapter jobframework.MultiKueueMultiWorkloadAdapter, member, wl *kueue.Workload) bool {
	memberIndex := adapter.GetWorkloadIndex(member)
	wlIndex := adapter.GetWorkloadIndex(wl)
	return memberIndex >= 0 && wlIndex >= 0 && memberIndex < wlIndex
}

func (w *wlReconciler) allExpectedWorkloadsExist(ctx context.Context, wl *kueue.Workload, adapter jobframework.MultiKueueAdapter, actualCount int) (bool, error) {
	multiWorkloadAdapter, ok := adapter.(jobframework.MultiKueueMultiWorkloadAdapter)
	if !ok {
		return true, nil
	}

	ownerName := wl.Annotations[constants.JobOwnerNameAnnotation]
	if ownerName == "" {
		return true, nil
	}

	expectedCount, err := multiWorkloadAdapter.GetExpectedWorkloadCount(ctx, w.client, types.NamespacedName{
		Name:      ownerName,
		Namespace: wl.Namespace,
	})
	if err != nil {
		return false, err
	}

	return actualCount >= expectedCount, nil
}

func (w *wlReconciler) enqueueComponentWorkloads(ctx context.Context, wl *kueue.Workload) {
	log := ctrl.LoggerFrom(ctx)

	componentWorkloads, err := listComponentWorkloads(ctx, w.client, wl)
	if err != nil || componentWorkloads == nil {
		return
	}
	for i := range componentWorkloads.Items {
		member := &componentWorkloads.Items[i]
		if member.Name != wl.Name {
			log.V(5).Info("Enqueueing component workload", "componentWorkload", klog.KObj(member))
			w.clusters.wlUpdateCh <- event.TypedGenericEvent[workloadEvent]{Object: workloadEvent{workload: member}}
		}
	}
}

// admittedClusterQueue returns the ClusterQueue which reserved quota for the
// workload, or an empty reference if quota is not reserved.
func admittedClusterQueue(wl *kueue.Workload) kueue.ClusterQueueReference {
	if wl.Status.Admission == nil {
		return ""
	}
	return wl.Status.Admission.ClusterQueue
}

func (w *wlReconciler) syncToSingleCluster(ctx context.Context, group *wlGroup, targetCluster string) error {
	var errs []error

	for clusterName, remoteWl := range group.remotes {
		if clusterName == targetCluster {
			if remoteWl == nil {
				clone := cloneForCreate(group.local, group.remoteClients[clusterName].origin, group.dispatchAttempt, false)
				if err := group.remoteClients[clusterName].getClient().Create(ctx, clone); err != nil {
					err = fmt.Errorf("creating remote workload on worker cluster %q: %w", clusterName, err)
					errs = append(errs, utillogging.ErrorWithValues(err, "workerCluster", clusterName))
				} else {
					metrics.ReportMultiKueueWorkloadDispatched(admittedClusterQueue(group.local), clusterName, w.roleTracker)
				}
			}
			continue
		}

		if remoteWl != nil {
			if err := client.IgnoreNotFound(group.RemoveRemoteObjects(ctx, clusterName)); err != nil {
				err = fmt.Errorf("removing remote objects on worker cluster %q: %w", clusterName, err)
				errs = append(errs, utillogging.ErrorWithValues(err, "workerCluster", clusterName))
			}
			group.remotes[clusterName] = nil
		}
	}

	return errors.Join(errs...)
}

func (w *wlReconciler) nominateAndSynchronizeWorkers(ctx context.Context, group *wlGroup) error {
	log := ctrl.LoggerFrom(ctx).WithValues("op", "nominateAndSynchronizeWorkers")
	log.V(3).Info("Nominate and Synchronize Worker Clusters")

	componentWorkloads, err := listComponentWorkloads(ctx, w.client, group.local)
	if err != nil {
		return err
	}

	// check nonMK AdmissionChecks are Ready before nominating clusters, to avoid nominating clusters for workloads that are not fully admitted yet.
	if ready, ac := allNonMKAdmissionChecksReady(group.local, group.acName); !ready {
		log.V(3).Info("Waiting for all non-MultiKueue admission checks to be ready before nominating clusters", "admissionCheck", ac)
		return nil
	}

	if group.jobHasMultipleWorkloads() && componentWorkloads != nil {
		allExist, err := w.allExpectedWorkloadsExist(ctx, group.local, group.jobAdapter, len(componentWorkloads.Items))
		if err != nil {
			return err
		}
		if !allExist {
			log.V(3).Info("Waiting for all component workloads to exist")
			return nil
		}
		w.enqueueComponentWorkloads(ctx, group.local)
	}

	assignedWorkerCluster, err := w.getComponentWorkloadsClusterName(group.local, componentWorkloads)
	if err != nil {
		return fmt.Errorf("checking component workloads: %w", err)
	}
	isPrimary := isPrimaryComponentWorkload(group.local, group.jobAdapter, componentWorkloads)

	if assignedWorkerCluster != "" {
		log.V(3).Info("Using cluster from component workloads", "workerCluster", assignedWorkerCluster)
		if _, ok := group.remotes[assignedWorkerCluster]; ok {
			if !slices.Contains(group.local.Status.NominatedClusterNames, assignedWorkerCluster) {
				if err := workloadpatching.PatchAdmissionStatus(ctx, w.client, group.local, w.clock, func(wl *kueue.Workload) (bool, error) {
					wl.Status.NominatedClusterNames = []string{assignedWorkerCluster}
					return true, nil
				}); err != nil {
					return err
				}
			}
			return w.syncToSingleCluster(ctx, group, assignedWorkerCluster)
		}
		log.V(3).Info("Worker cluster not available", "workerCluster", assignedWorkerCluster)
		return fmt.Errorf("assigned worker cluster %q is not available", assignedWorkerCluster)
	}

	if !isPrimary {
		log.V(3).Info("Waiting for primary workload to nominate cluster")
		return nil
	}

	var nominatedWorkers []string

	// For elastic workloads, retrieve the remote cluster where the original workload was scheduled.
	// For now, new workload slices will continue to be assigned to the same cluster.
	// In the future, we may introduce more nuanced remote workload propagation policies,
	// supporting preferred or required placement constraints.
	if clusterName := workload.ClusterName(group.local); group.IsElasticWorkload() && clusterName != "" {
		nominatedWorkers = []string{clusterName}
	} else if w.dispatcherName == config.MultiKueueDispatcherModeAllAtOnce {
		for workerName := range group.remotes {
			nominatedWorkers = append(nominatedWorkers, workerName)
		}

		// group.remotes is a map, so iteration order is non-deterministic; sort only
		// when we are about to persist, for a stable stored nomination.
		slices.Sort(nominatedWorkers)
		if err := workloadpatching.PatchAdmissionStatus(ctx, w.client, group.local, w.clock, func(wl *kueue.Workload) (bool, error) {
			if sets.New(wl.Status.NominatedClusterNames...).Equal(sets.New(nominatedWorkers...)) {
				return false, nil
			}
			wl.Status.NominatedClusterNames = nominatedWorkers
			return true, nil
		}); err != nil {
			return fmt.Errorf("patching nominated clusters: %w", err)
		}
		if len(nominatedWorkers) == 0 && len(group.unavailableClusters) > 0 {
			return fmt.Errorf("no connected cluster to nominate, unavailable clusters: %v", group.unavailableClusters)
		}
	} else {
		// Incremental dispatcher and External dispatcher path
		nominatedWorkers = group.local.Status.NominatedClusterNames
	}

	var errs []error
	for _, nom := range nominatedWorkers {
		if _, ok := group.remoteClients[nom]; !ok {
			log.V(3).Info("Nominated cluster not yet connected", "workerCluster", nom)
			errs = append(errs, fmt.Errorf("cluster %s: %w", nom, admissioncheck.ErrNoRemoteClientForNominatedCluster))
		}
	}

	log.V(4).Info("Synchronize nominated worker clusters", "dispatcherName", w.dispatcherName, "nominatedWorkerClusterNames", nominatedWorkers)

	for rem, remoteWl := range group.remotes {
		if slices.Contains(nominatedWorkers, rem) {
			if remoteWl == nil {
				clone := cloneForCreate(group.local, group.remoteClients[rem].origin, group.dispatchAttempt, true)
				if err := group.remoteClients[rem].getClient().Create(ctx, clone); err != nil {
					err = fmt.Errorf("creating remote workload on worker cluster %q: %w", rem, err)
					errs = append(errs, utillogging.ErrorWithValues(err, "workerCluster", rem))
				} else {
					metrics.ReportMultiKueueWorkloadDispatched(admittedClusterQueue(group.local), rem, w.roleTracker)
				}
			}
		} else if remoteWl != nil {
			if err := client.IgnoreNotFound(group.RemoveRemoteObjects(ctx, rem)); err != nil {
				err = fmt.Errorf("removing remote objects on non-nominated worker cluster %q: %w", rem, err)
				errs = append(errs, utillogging.ErrorWithValues(err, "workerCluster", rem))
			}
			group.remotes[rem] = nil
		}
	}
	return errors.Join(errs...)
}

func (w *wlReconciler) Create(_ event.CreateEvent) bool {
	return true
}

func (w *wlReconciler) Delete(de event.DeleteEvent) bool {
	if wl, isWl := de.Object.(*kueue.Workload); isWl {
		key := client.ObjectKeyFromObject(wl).String()
		// Dropped here rather than in Reconcile, which can return early for a deleted workload.
		// The garbage collector removes the remote objects of a deleted workload.
		w.previousClusterNames.Delete(key)
		w.nominationRounds.Delete(workload.Key(wl))
		if !de.DeleteStateUnknown {
			w.deletedWlCache.Add(key, wl)
		}
	}
	return true
}

func (w *wlReconciler) Update(e event.UpdateEvent) bool {
	oldWl, isOldWl := e.ObjectOld.(*kueue.Workload)
	newWl, isNewWl := e.ObjectNew.(*kueue.Workload)
	if isOldWl && isNewWl {
		if clusterName := workload.ClusterName(oldWl); clusterName != "" && workload.ClusterName(newWl) == "" {
			w.addPreviousClusterName(client.ObjectKeyFromObject(newWl).String(), clusterName)
		}
		w.trackNominationRounds(oldWl, newWl)
	}
	return true
}

// addPreviousClusterName records that clusterName may still hold remote objects of the
// workload with the given key.
func (w *wlReconciler) addPreviousClusterName(key, clusterName string) {
	w.previousClusterNames.Update(key, func(clusterNames sets.Set[string], _ bool) sets.Set[string] {
		return sets.New(clusterName).Union(clusterNames)
	})
}

// trackNominationRounds counts a nomination round, for the
// multikueue_workload_nomination_rounds metric, each time the nominated worker
// clusters of the workload change to a nonempty set.
func (w *wlReconciler) trackNominationRounds(oldWl, newWl *kueue.Workload) {
	key := workload.Key(newWl)
	// The informer can report a workload that was deleted and created again under
	// the same name as one update, with no delete event. The new workload must not
	// inherit the rounds of the old one.
	recreated := oldWl.UID != newWl.UID
	if recreated {
		w.nominationRounds.Delete(key)
	}
	// Clearing the nominations, for example after admission, does not open a round.
	newNominated := sets.New(newWl.Status.NominatedClusterNames...)
	if newNominated.Len() > 0 && (recreated || !newNominated.Equal(sets.New(oldWl.Status.NominatedClusterNames...))) {
		w.nominationRounds.Update(key, func(rounds int, _ bool) int {
			return rounds + 1
		})
	}
}

// reportNominationRounds observes the rounds the workload needed for this
// admission and resets its count, so a re-admission after eviction starts from 0.
// Only the rounds since the last manager restart are known.
func (w *wlReconciler) reportNominationRounds(wl *kueue.Workload) {
	var rounds int
	w.nominationRounds.UpdateOrDelete(workload.Key(wl), func(existing int) (int, bool) {
		rounds = existing
		return 0, true
	})
	if rounds > 0 {
		metrics.ReportMultiKueueWorkloadNominationRounds(admittedClusterQueue(wl), w.dispatcherName, rounds, w.roleTracker)
	}
}

func (w *wlReconciler) Generic(_ event.GenericEvent) bool {
	return true
}

func newWlReconciler(c client.Client, helper *admissioncheck.MultiKueueStoreHelper, cRec *clustersReconciler, origin string,
	recorder events.EventRecorder, workerLostTimeout, eventsBatchPeriod time.Duration,
	adapters map[string]jobframework.MultiKueueAdapter, dispatcherName string, roleTracker *roletracker.RoleTracker,
	options ...Option,
) *wlReconciler {
	r := &wlReconciler{
		client:            c,
		helper:            helper,
		clusters:          cRec,
		origin:            origin,
		workerLostTimeout: workerLostTimeout,
		deletedWlCache:    utilmaps.NewSyncMap[string, *kueue.Workload](0),
		eventsBatchPeriod: eventsBatchPeriod,
		adapters:          adapters,
		recorder:          recorder,
		clock:             realClock,
		dispatcherName:    dispatcherName,
		roleTracker:       roleTracker,

		previousClusterNames: utilmaps.NewSyncMap[string, sets.Set[string]](0),
		nominationRounds:     utilmaps.NewSyncMap[workload.Reference, int](0),
	}
	for _, option := range options {
		option(r)
	}
	return r
}

// configHandler queues the workloads of the MultiKueue admission checks that use a
// MultiKueueConfig when its clusters change or it is deleted.
func configHandler(c client.Client) handler.EventHandler {
	enqueue := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		requests, err := workloadRequestsForConfig(ctx, c, obj.GetName())
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "Failed to queue workloads of MultiKueueConfig", "multiKueueConfig", klog.KObj(obj))
		}
		return requests
	})
	return handler.Funcs{
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldConfig, isOldConfig := e.ObjectOld.(*kueue.MultiKueueConfig)
			newConfig, isNewConfig := e.ObjectNew.(*kueue.MultiKueueConfig)
			if !isOldConfig || !isNewConfig || equality.Semantic.DeepEqual(oldConfig.Spec.Clusters, newConfig.Spec.Clusters) {
				return
			}
			enqueue.Update(ctx, e, q)
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if _, isConfig := e.Object.(*kueue.MultiKueueConfig); isConfig {
				enqueue.Delete(ctx, e, q)
			}
		},
	}
}

// admissionCheckHandler queues the workloads that use a MultiKueue admission check when
// the check is created or starts using another MultiKueueConfig.
func admissionCheckHandler(c client.Client) handler.EventHandler {
	enqueue := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		requests, err := workloadRequestsForAdmissionCheck(ctx, c, obj.GetName())
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "Failed to queue workloads of admission check", "admissionCheck", klog.KObj(obj))
		}
		return requests
	})
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if admissionCheck, isAdmissionCheck := e.Object.(*kueue.AdmissionCheck); isAdmissionCheck && admissionCheck.Spec.ControllerName == kueue.MultiKueueControllerName {
				enqueue.Create(ctx, e, q)
			}
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldAdmissionCheck, isOldAdmissionCheck := e.ObjectOld.(*kueue.AdmissionCheck)
			newAdmissionCheck, isNewAdmissionCheck := e.ObjectNew.(*kueue.AdmissionCheck)
			if !isOldAdmissionCheck || !isNewAdmissionCheck {
				return
			}
			if oldAdmissionCheck.Spec.ControllerName != kueue.MultiKueueControllerName || newAdmissionCheck.Spec.ControllerName != kueue.MultiKueueControllerName {
				return
			}
			if multiKueueConfigName(oldAdmissionCheck) == multiKueueConfigName(newAdmissionCheck) {
				return
			}
			enqueue.Update(ctx, e, q)
		},
	}
}

func workloadRequestsForConfig(ctx context.Context, c client.Client, configName string) ([]reconcile.Request, error) {
	admissionChecks := &kueue.AdmissionCheckList{}
	if err := c.List(ctx, admissionChecks, client.MatchingFields{mkindexer.AdmissionCheckUsingConfigKey: configName}); err != nil {
		return nil, err
	}
	var requests []reconcile.Request
	var errs []error
	for _, admissionCheck := range admissionChecks.Items {
		admissionCheckRequests, err := workloadRequestsForAdmissionCheck(ctx, c, admissionCheck.Name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		requests = append(requests, admissionCheckRequests...)
	}
	return requests, errors.Join(errs...)
}

func workloadRequestsForAdmissionCheck(ctx context.Context, c client.Client, admissionCheckName string) ([]reconcile.Request, error) {
	workloads := &kueue.WorkloadList{}
	if err := c.List(ctx, workloads, client.MatchingFields{mkindexer.WorkloadsWithAdmissionCheckKey: admissionCheckName}); err != nil {
		return nil, err
	}
	requests := make([]reconcile.Request, 0, len(workloads.Items))
	for _, workload := range workloads.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&workload)})
	}
	return requests, nil
}

var configGK = kueue.SchemeGroupVersion.WithKind("MultiKueueConfig").GroupKind()

func multiKueueConfigName(ac *kueue.AdmissionCheck) string {
	if ac == nil || ac.Spec.Parameters == nil {
		return ""
	}
	if ac.Spec.Parameters.APIGroup != configGK.Group || ac.Spec.Parameters.Kind != configGK.Kind {
		return ""
	}
	return ac.Spec.Parameters.Name
}

// localJobHandler enqueues one workload per worker cluster among those owned by a
// manager-side job when the job's spec changes.
//
// Normally a job spec edit makes the job controller update the workload, which in
// turn reconciles this admission-check controller. But a spec change that does not
// alter the workload's PodSets (e.g. a RayService serveConfigV2 edit) leaves the
// workload untouched, so that path never fires and this controller would only
// reconcile on the next periodic requeue. This handler bridges that gap by watching
// the job directly, so such a change promptly re-runs SyncJob.
type localJobHandler struct {
	client            client.Client
	gvk               schema.GroupVersionKind
	eventsBatchPeriod time.Duration
}

var _ handler.EventHandler = (*localJobHandler)(nil)

func (h *localJobHandler) Create(context.Context, event.CreateEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *localJobHandler) Update(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	// React to spec changes only; a status-only update (e.g. status synced back
	// from the worker) neither needs nor should re-trigger a sync.
	//
	// TODO: generation bumps only on spec changes, so metadata-only edits (labels,
	// annotations) are filtered out here. Revisit if a future adapter needs to forward
	// such metadata to the worker.
	if e.ObjectOld.GetGeneration() == e.ObjectNew.GetGeneration() {
		return
	}
	h.queue(ctx, e.ObjectNew, q)
}

func (h *localJobHandler) Delete(context.Context, event.DeleteEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *localJobHandler) Generic(context.Context, event.GenericEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *localJobHandler) queue(ctx context.Context, obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	wls := &kueue.WorkloadList{}
	if err := h.client.List(ctx, wls, client.InNamespace(obj.GetNamespace()),
		client.MatchingFields{indexer.OwnerReferenceIndexKey(h.gvk): obj.GetName()}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Failed to list Workloads for manager job", "job", klog.KObj(obj))
		return
	}
	// SyncJob syncs the whole job to the worker that the workload runs on, so one
	// workload per worker is enough. A job with many workloads, such as a
	// LeaderWorkerSet with one per group, would otherwise read the worker once
	// for each of them. Workloads that are not on a worker yet have no remote
	// job to sync. Evicted and deleted workloads do not reach SyncJob, so they
	// must not stand in for the other workloads on their worker.
	clusters := sets.New[string]()
	for i := range wls.Items {
		wl := &wls.Items[i]
		cluster := workload.ClusterName(wl)
		if cluster == "" || clusters.Has(cluster) || workload.IsFinished(wl) ||
			workload.IsEvicted(wl) || !wl.DeletionTimestamp.IsZero() {
			continue
		}
		clusters.Insert(cluster)
		q.AddAfter(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(wl)}, h.eventsBatchPeriod)
	}
}

// workloadEventHandler enqueues a workload with the priority carried by its event.
// The priority queue keeps the highest priority of an item, so a low priority event
// never delays a workload that is already queued at a higher priority.
// It records the previous cluster carried by the event before enqueueing the workload,
// so that the reconcile removes the remote objects there.
func (w *wlReconciler) workloadEventHandler() handler.TypedFuncs[workloadEvent, reconcile.Request] {
	return handler.TypedFuncs[workloadEvent, reconcile.Request]{
		GenericFunc: func(_ context.Context, e event.TypedGenericEvent[workloadEvent], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(e.Object.workload)}
			if e.Object.previousCluster != "" {
				w.addPreviousClusterName(req.String(), e.Object.previousCluster)
			}
			if pq, ok := q.(priorityqueue.PriorityQueue[reconcile.Request]); ok {
				pq.AddWithOpts(priorityqueue.AddOpts{After: w.eventsBatchPeriod, Priority: e.Object.priority}, req)
				return
			}
			q.AddAfter(req, w.eventsBatchPeriod)
		},
	}
}

func (w *wlReconciler) setupWithManager(mgr ctrl.Manager) error {
	builder := ctrl.NewControllerManagedBy(mgr).
		Named("multikueue_workload").
		For(&kueue.Workload{}).
		WatchesRawSource(source.TypedChannel(w.clusters.wlUpdateCh, w.workloadEventHandler())).
		Watches(&kueue.MultiKueueConfig{}, configHandler(w.client)).
		Watches(&kueue.AdmissionCheck{}, admissionCheckHandler(w.client))

	c, err := builder.
		WithEventFilter(w).
		WithOptions(controller.Options{
			LogConstructor: roletracker.NewLogConstructor(w.roleTracker, "multikueue-workload-reconciler"),
		}).
		Build(w)
	if err != nil {
		return err
	}

	// Watch the local (manager) job objects of adapters that forward spec changes
	// after admission. Such an edit (e.g. RayService serveConfigV2) does not alter the
	// workload CR, so it does not reconcile this controller through the usual path;
	// watching the job directly lets it promptly trigger a sync instead of waiting for
	// the next periodic requeue.
	//
	// The watch is added on the built controller (not the builder) and only once the
	// job's CRD is served (jobframework.WaitForAPI). A job CRD may be installed after
	// Kueue starts (e.g. KubeRay), so adding it to the builder would make this
	// controller's cache sync fail and crash-loop the manager; deferring degrades
	// gracefully and picks the watch up when the CRD appears.
	if features.Enabled(features.MultiKueueRemoteSpecSync) {
		for _, adapter := range w.adapters {
			lw, ok := adapter.(jobframework.MultiKueueLocalJobWatcher)
			if !ok {
				continue
			}
			emptyJob := lw.NewEmptyLocalJob()
			if emptyJob == nil {
				continue
			}
			gvk := adapter.GVK()
			h := &localJobHandler{client: w.client, gvk: gvk, eventsBatchPeriod: w.eventsBatchPeriod}
			if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
				log := ctrl.LoggerFrom(ctx).WithName("multikueue-workload-reconciler")
				jobframework.WaitForAPI(ctx, mgr, log, gvk, func() {
					if err := c.Watch(source.Kind(mgr.GetCache(), emptyJob, h)); err != nil {
						log.Error(err, "Unable to watch local job for MultiKueue spec sync", "gvk", gvk)
					}
				})
				return nil
			})); err != nil {
				return err
			}
		}
	}

	return nil
}

func findPodSetAssignment(assignments []kueue.PodSetAssignment, name kueue.PodSetReference) *kueue.PodSetAssignment {
	for i := range assignments {
		if assignments[i].Name == name {
			return &assignments[i]
		}
	}
	return nil
}

func needsDelayedTopologyUpdate(local, remote *kueue.Workload) bool {
	if remote == nil || remote.Status.Admission == nil || local == nil || local.Status.Admission == nil {
		return false
	}

	for _, remotePSA := range remote.Status.Admission.PodSetAssignments {
		if remotePSA.TopologyAssignment == nil {
			continue
		}

		localPSA := findPodSetAssignment(local.Status.Admission.PodSetAssignments, remotePSA.Name)
		if localPSA == nil {
			continue
		}

		if localPSA.TopologyAssignment == nil {
			return true
		}

		if localPSA.DelayedTopologyRequest != nil &&
			*localPSA.DelayedTopologyRequest == kueue.DelayedTopologyRequestStatePending {
			return true
		}
	}
	return false
}

func (w *wlReconciler) syncAdmittingRemoteState(ctx context.Context, group *wlGroup, admittingRemote string, acs *kueue.AdmissionCheckState) error {
	needsTopologyUpdate := needsDelayedTopologyUpdate(group.local, group.remotes[admittingRemote])
	wasReady := acs.State == kueue.CheckStateReady
	needsACUpdate := acs.State == kueue.CheckStatePending ||
		(wasReady && ptr.Deref(group.local.Status.ClusterName, "") != admittingRemote)

	if !needsTopologyUpdate && !needsACUpdate {
		return nil
	}

	if err := workloadpatching.PatchAdmissionStatus(ctx, w.client, group.local, w.clock, func(wl *kueue.Workload) (bool, error) {
		if needsTopologyUpdate {
			updateDelayedTopologyRequest(wl, group.remotes[admittingRemote])
		}

		if needsACUpdate {
			acs.State = kueue.CheckStateReady
			acs.Message = fmt.Sprintf("The workload was admitted on %q", admittingRemote)
			acs.LastTransitionTime = metav1.NewTime(w.clock.Now())

			workloadpatching.SetAdmissionCheckState(&wl.Status.AdmissionChecks, *acs, w.clock)
			// Set the cluster name to the admitting remote and clear the nominated clusters.
			// Only set ClusterName if not already set, as it is immutable once set.
			if wl.Status.ClusterName == nil {
				wl.Status.ClusterName = &admittingRemote
			} else if *wl.Status.ClusterName != admittingRemote {
				return false, fmt.Errorf("attempting to change immutable ClusterName from %q to %q",
					*wl.Status.ClusterName, admittingRemote)
			}
			wl.Status.NominatedClusterNames = nil
		}

		return true, nil
	}); err != nil {
		return fmt.Errorf("patching admission status from admitting worker cluster %q: %w", admittingRemote, err)
	}

	if needsACUpdate {
		if !wasReady {
			w.recorder.Eventf(group.local, nil, corev1.EventTypeNormal, "MultiKueue", "MultiKueue", api.TruncateEventMessage(acs.Message))
		}
		w.enqueueComponentWorkloads(ctx, group.local)
	}

	return nil
}

func updateDelayedTopologyRequest(local, remote *kueue.Workload) {
	if remote == nil || remote.Status.Admission == nil || local == nil || local.Status.Admission == nil {
		return
	}

	for _, remotePSA := range remote.Status.Admission.PodSetAssignments {
		if remotePSA.TopologyAssignment == nil {
			continue
		}

		localPSA := findPodSetAssignment(local.Status.Admission.PodSetAssignments, remotePSA.Name)
		if localPSA == nil {
			continue
		}

		if localPSA.DelayedTopologyRequest != nil &&
			*localPSA.DelayedTopologyRequest == kueue.DelayedTopologyRequestStatePending {
			localPSA.DelayedTopologyRequest = new(kueue.DelayedTopologyRequestStateReady)
		}
	}
}

func (w *wlReconciler) workloadToOpenPreemptionGate(ctx context.Context, group *wlGroup) (*string, time.Duration) {
	log := ctrl.LoggerFrom(ctx).WithValues("op", "workloadToOpenPreemptionGate")

	var previousUngateTime *metav1.Time
	var oldestPreemptionSignalTime *metav1.Time
	var workloadToUngateClusterName *string

	for clusterName, wl := range group.remotes {
		if wl == nil {
			continue
		}
		remoteWlLog := log.WithValues("workerCluster", clusterName, "remoteWorkload", klog.KObj(wl))
		mkGate := workload.FindPreemptionGate(wl, constants.MultiKueuePreemptionGate)
		if mkGate == nil || mkGate.Position != kueue.PreemptionGatePositionOpen {
			remoteWlLog.V(5).Info("Remote workload does not have an open preemption gate")
			preemptionSignalCond := workload.BlockedOnPreemptionGatesCondition(wl)
			if preemptionSignalCond == nil {
				remoteWlLog.V(5).Info("Remote workload does not require preemption")
				continue
			}
			wlHasOlderPreemptionSignal := oldestPreemptionSignalTime == nil || preemptionSignalCond.LastTransitionTime.Before(oldestPreemptionSignalTime)
			if !wlHasOlderPreemptionSignal {
				remoteWlLog.V(5).Info("Remote workload was not the first to require preemption")
				continue
			}

			remoteWlLog.V(5).Info("Remote workload is the new candidate for ungating")
			workloadToUngateClusterName = &clusterName
			oldestPreemptionSignalTime = &preemptionSignalCond.LastTransitionTime
		} else {
			remoteWlLog.V(5).Info("Remote workload has an open preemption gate")
			gateOpenedTime := mkGate.LastTransitionTime
			if previousUngateTime == nil || gateOpenedTime.After(previousUngateTime.Time) {
				remoteWlLog.V(5).Info("Remote workload has the new latest preemption ungating time")
				previousUngateTime = &gateOpenedTime
			}
		}
	}

	var timeSinceUngate time.Duration
	if previousUngateTime == nil {
		timeSinceUngate = 0
	} else {
		timeSinceUngate = w.clock.Now().Sub(previousUngateTime.Time)
	}
	timeLeftInTimeout := singleClusterPreemptionTimeout - timeSinceUngate

	if workloadToUngateClusterName == nil {
		log.V(4).Info("No candidate workload found for ungating preemptions")
		return nil, 0
	}
	if previousUngateTime != nil && timeLeftInTimeout > 0 {
		log.V(4).Info("Single preemption timeout did not expire", "timeLeft", timeLeftInTimeout, "nextRemoteToUngate", workloadToUngateClusterName)
		return nil, timeLeftInTimeout
	}
	log.V(4).Info("Found workload to ungate", "remoteToUngate", workloadToUngateClusterName)
	return workloadToUngateClusterName, singleClusterPreemptionTimeout
}

func cloneForCreate(orig *kueue.Workload, origin, attempt string, preemptionGated bool) *kueue.Workload {
	remoteWl := &kueue.Workload{}
	remoteWl.ObjectMeta = api.CloneObjectMetaForCreation(&orig.ObjectMeta)
	delete(remoteWl.Labels, constants.JobUIDLabel)
	if remoteWl.Labels == nil {
		remoteWl.Labels = make(map[string]string, 1)
	}
	remoteWl.Labels[kueue.MultiKueueOriginLabel] = origin
	if attempt != "" {
		if remoteWl.Annotations == nil {
			remoteWl.Annotations = make(map[string]string, 1)
		}
		remoteWl.Annotations[dispatchAttemptAnnotation] = attempt
	} else {
		delete(remoteWl.Annotations, dispatchAttemptAnnotation)
	}
	orig.Spec.DeepCopyInto(&remoteWl.Spec)

	if features.Enabled(features.MultiKueueOrchestratedPreemption) && preemptionGated {
		// Preemption gates should be treated independently on the remotes and manager,
		// so we avoid copying them over to the remote.
		remoteWl.Spec.PreemptionGates = nil
		workload.EnsurePreemptionGateOnSpec(remoteWl, constants.MultiKueuePreemptionGate)
	}

	return remoteWl
}

func allNonMKAdmissionChecksReady(wl *kueue.Workload, mkACName kueue.AdmissionCheckReference) (bool, []kueue.AdmissionCheckReference) {
	var notReady []kueue.AdmissionCheckReference
	for _, ac := range wl.Status.AdmissionChecks {
		if ac.Name == mkACName {
			continue
		}
		if ac.State != kueue.CheckStateReady {
			notReady = append(notReady, ac.Name)
		}
	}
	return len(notReady) == 0, notReady
}
