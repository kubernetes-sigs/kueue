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

package statefulset

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	"sigs.k8s.io/kueue/pkg/constants"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	jobframeworktas "sigs.k8s.io/kueue/pkg/controller/jobframework/tas"
	podcontroller "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
	"sigs.k8s.io/kueue/pkg/util/parallelize"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utilstatefulset "sigs.k8s.io/kueue/pkg/util/statefulset"
	"sigs.k8s.io/kueue/pkg/util/waitforpodsready"
	"sigs.k8s.io/kueue/pkg/workload"
)

const (
	podBatchPeriod = time.Second
)

// +kubebuilder:rbac:groups="apps",resources=statefulsets,verbs=get;list;watch

var (
	_ jobframework.JobReconcilerInterface = (*Reconciler)(nil)
)

type Reconciler struct {
	integrationManager           *jobframework.IntegrationManager
	queues                       *qcache.Manager
	client                       client.Client
	record                       events.EventRecorder
	logName                      string
	manageJobsWithoutQueueName   bool
	managedJobsNamespaceSelector labels.Selector
	labelKeysToCopy              sets.Set[string]
	annotationsToCopy            sets.Set[string]
	roleTracker                  *roletracker.RoleTracker
	customLabels                 *metrics.CustomLabels
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile StatefulSet")

	sts := &appsv1.StatefulSet{}
	if err := r.client.Get(ctx, req.NamespacedName, sts); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		sts = nil
	}

	var wlName string
	var wl *kueue.Workload
	if sts != nil {
		if _, managed := managedByAnotherFramework(sts); managed {
			return ctrl.Result{}, nil
		}
		var err error
		wlName, wl, err = findWorkload(ctx, r.client, sts)
		if err != nil {
			return ctrl.Result{}, err
		}
		if wl == nil {
			shouldManage, err := r.integrationManager.WorkloadShouldBeSuspended(ctx, sts, r.client,
				r.manageJobsWithoutQueueName, r.managedJobsNamespaceSelector)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !shouldManage {
				return ctrl.Result{}, nil
			}
		}
	}

	// The Pod controller finishes a Workload whose count is below the group total
	// count of its Pods as OutOfSync. Raise the count before the Pods join the
	// group, and leave them out until that succeeds.
	if sts != nil && shouldRaisePodSetCount(wl, ptr.Deref(sts.Spec.Replicas, 1)) {
		// A recheck is only requested at zero replicas.
		if _, err := r.reconcileWorkload(ctx, sts, wl); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.ungatePods(ctx, req, sts, wlName)
	}

	// Reconciling pods and reconciling the Workload touch different objects, so
	// one failing is no reason to abandon the other. A derived context would
	// cancel it, and its own lookups would then fail as cancelled rather than
	// for the reason they were about to find. The reconcile context still
	// carries shutdown and any deadline.
	var eg errgroup.Group

	eg.Go(func() error {
		return r.ungatePods(ctx, req, sts, wlName)
	})

	var recheckAfter time.Duration
	if sts != nil {
		eg.Go(func() error {
			var err error
			recheckAfter, err = r.reconcileWorkload(ctx, sts, wl)
			return err
		})
	}

	if err := eg.Wait(); err != nil {
		return ctrl.Result{}, err
	}
	if recheckAfter > 0 {
		return ctrl.Result{RequeueAfter: recheckAfter}, nil
	}
	return ctrl.Result{}, nil
}

func (r *Reconciler) ungatePods(ctx context.Context, req reconcile.Request, sts *appsv1.StatefulSet, wlName string) error {
	pods := &corev1.PodList{}
	if err := r.client.List(ctx, pods, client.InNamespace(req.Namespace), client.MatchingFields{
		coreindexer.OwnerReferenceIndexKey(gvk): req.Name,
	}); err != nil {
		return err
	}

	return parallelize.Until(ctx, len(pods.Items), func(i int) error {
		return r.ungatePod(ctx, sts, wlName, &pods.Items[i])
	})
}

func (r *Reconciler) ungatePod(ctx context.Context, sts *appsv1.StatefulSet, wlName string, pod *corev1.Pod) error {
	var defaulted, ungated, queueSynced bool
	if err := clientutil.Patch(ctx, r.client, pod, func() (bool, error) {
		defaulted = r.setDefault(sts, wlName, pod)
		// Kueue stops managing the Pods of a deleted StatefulSet, so it releases them.
		ungated = sts == nil && utilstatefulset.UngatePod(pod)
		queueSynced = r.syncQueueLabel(sts, pod)
		return defaulted || ungated || queueSynced, nil
	}); err != nil {
		return client.IgnoreNotFound(err)
	}
	if defaulted || ungated || queueSynced {
		if logV := ctrl.LoggerFrom(ctx).V(3); logV.Enabled() {
			logV = logV.WithValues("pod", klog.KObj(pod), "group", utilpod.GetPodGroupName(pod))
			if defaulted {
				logV.Info("Updated pod in group")
			}
			if ungated {
				logV.Info("Ungated pod in group")
			}
			if queueSynced {
				logV.Info("Synced queue label")
			}
		}
	}
	return nil
}

func (r *Reconciler) syncQueueLabel(sts *appsv1.StatefulSet, pod *corev1.Pod) bool {
	if sts == nil || ptr.Deref(sts.Spec.Replicas, 1) == 0 {
		return false
	}
	// Only gated pods qualify: the pod webhook rejects the change on others.
	if !utilpod.HasGate(pod, podconstants.SchedulingGateName) {
		return false
	}
	queueName := string(jobframework.QueueNameForObject(sts))
	if queueName == "" || pod.Labels[controllerconstants.QueueLabel] == queueName {
		return false
	}
	if pod.Labels == nil {
		pod.Labels = make(map[string]string, 1)
	}
	pod.Labels[controllerconstants.QueueLabel] = queueName
	return true
}

func (r *Reconciler) setDefault(sts *appsv1.StatefulSet, wlName string, pod *corev1.Pod) bool {
	if sts == nil {
		return false
	}

	if groupName := utilpod.GetPodGroupName(pod); groupName == wlName {
		return false
	}

	if _, ok := pod.Labels[constants.ManagedByKueueLabelKey]; ok {
		return false
	}

	queueName := jobframework.QueueNameForObject(sts)
	if queueName == "" && !r.manageJobsWithoutQueueName {
		return false
	}

	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}

	pod.Labels[constants.ManagedByKueueLabelKey] = constants.ManagedByKueueLabelValue
	if queueName != "" {
		pod.Labels[controllerconstants.QueueLabel] = string(queueName)
	}

	if priorityClass := jobframework.WorkloadPriorityClassName(sts); priorityClass != "" {
		pod.Labels[controllerconstants.WorkloadPriorityClassLabel] = priorityClass
	}

	jobframework.SetPrebuiltWorkloadName(pod, wlName)
	podcontroller.SetPodGroupName(pod, wlName)
	pod.Annotations[podconstants.GroupTotalCountAnnotation] = fmt.Sprint(ptr.Deref(sts.Spec.Replicas, 1))
	pod.Annotations[podconstants.GroupFastAdmissionAnnotationKey] = podconstants.GroupFastAdmissionAnnotationValue
	pod.Annotations[podconstants.GroupServingAnnotationKey] = podconstants.GroupServingAnnotationValue
	pod.Annotations[kueue.PodGroupPodIndexLabelAnnotation] = appsv1.PodIndexLabel
	pod.Annotations[podconstants.RoleHashAnnotation] = string(kueue.DefaultPodSetName)

	return true
}

// findWorkload returns the workload name and object for the given StatefulSet.
// When DisableStatefulSetWorkloadNameFallback is disabled, it falls back to the legacy name (without UID)
// if no workload exists under the new name.
// If no workload exists under either name, it returns the default workload name and a nil workload.
// TODO(#17936): Remove legacy fallback when DisableStatefulSetWorkloadNameFallback is GAed.
func findWorkload(ctx context.Context, c client.Client, sts *appsv1.StatefulSet) (string, *kueue.Workload, error) {
	wlName := GetWorkloadName(GetOwnerUID(sts), sts.Name)
	wl := &kueue.Workload{}
	err := c.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: wlName}, wl)
	if client.IgnoreNotFound(err) != nil {
		return wlName, nil, err
	}
	if err == nil {
		return wlName, wl, nil
	}
	if !features.Enabled(features.DisableStatefulSetWorkloadNameFallback) {
		legacyName := GetWorkloadName("", sts.Name)
		if err := c.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: legacyName}, wl); err == nil {
			ctrl.LoggerFrom(ctx).V(3).Info("Using legacy workload name",
				"legacyWorkload", klog.KRef(sts.Namespace, legacyName),
				"defaultWorkload", klog.KRef(sts.Namespace, wlName))
			return legacyName, wl, nil
		} else if client.IgnoreNotFound(err) != nil {
			return wlName, nil, err
		}
	}
	return wlName, nil, nil
}

// canScaleUpFromZero returns whether a StatefulSet scaled to zero can scale up
// while keeping its Workload. The Workload must hold no quota reservation and must
// not be up for admission, so that its pod set counts can still be updated.
// A deactivated Workload is not put on hold, it qualifies once its quota is released.
func canScaleUpFromZero(wl *kueue.Workload) bool {
	if workload.IsOnHold(wl) {
		return true
	}
	return !workload.IsActive(wl) && !workload.IsFinished(wl) && !workload.HasQuotaReservation(wl)
}

// canSyncPodSetCount returns whether the pod set count of the Workload can follow
// the replicas of its StatefulSet. spec.podSets is mutable only while the Workload
// holds no quota reservation.
func canSyncPodSetCount(wl *kueue.Workload, replicas int32) bool {
	return replicas > 0 && !workload.IsFinished(wl) && !workload.HasQuotaReservation(wl)
}

// shouldRaisePodSetCount returns whether the pod set count of an existing Workload
// has to grow to match the replicas of its StatefulSet.
func shouldRaisePodSetCount(wl *kueue.Workload, replicas int32) bool {
	return wl != nil && canSyncPodSetCount(wl, replicas) &&
		workload.ExtractPodSetCountsFromWorkload(wl)[kueue.DefaultPodSetName] < replicas
}

func (r *Reconciler) reconcileWorkload(ctx context.Context, sts *appsv1.StatefulSet, wl *kueue.Workload) (time.Duration, error) {
	replicas := ptr.Deref(sts.Spec.Replicas, 1)
	queueName := jobframework.QueueNameForObject(sts)
	_, isMultiKueueRemote := sts.Labels[kueue.MultiKueueOriginLabel]

	if wl == nil {
		if replicas > 0 && (queueName != "" || r.manageJobsWithoutQueueName) && !isMultiKueueRemote {
			return 0, r.createPrebuiltWorkload(ctx, sts)
		}
		return 0, nil
	}

	hasOwnerReference, err := controllerutil.HasOwnerReference(wl.OwnerReferences, sts, r.client.Scheme())
	if err != nil {
		return 0, err
	}

	var shouldUpdate bool
	// Initialize retry-idempotent flags early so that a partial failure in a
	// previous reconcile (e.g. owner-ref update succeeded but status patch
	// failed) does not leave the workload stuck.
	isActiveUnfinished := !workload.IsFinished(wl) && workload.IsActive(wl)
	shouldPutOnHold := replicas == 0 && isActiveUnfinished && !workload.IsOnHold(wl)
	shouldClearOnHold := replicas > 0 && workload.IsOnHold(wl)

	switch {
	case hasOwnerReference && replicas == 0:
		// Keep the owner reference when scaling to zero so that the workload
		// is not considered orphaned by the workload controller. The workload
		// will be put on hold instead.
	case !hasOwnerReference && (replicas > 0 || isActiveUnfinished):
		// Restore ownership for active legacy Workloads, including at zero replicas,
		// so Workload status transitions requeue this StatefulSet.
		shouldUpdate = true
		err = controllerutil.SetOwnerReference(sts, wl, r.client.Scheme())
		if wl.Annotations == nil {
			wl.Annotations = make(map[string]string, 2)
		}
		wl.Annotations[controllerconstants.JobOwnerGVKAnnotation] = gvk.String()
		wl.Annotations[controllerconstants.JobOwnerNameAnnotation] = sts.Name
	}
	if err != nil {
		return 0, err
	}

	if replicas > 0 && wl.Spec.QueueName != queueName {
		wl.Spec.QueueName = queueName
		shouldUpdate = true
	}

	// Resync the pod set counts before the hold is released, otherwise a scale-up to a
	// different size is re-admitted with the count captured at creation. The same applies
	// to a deactivated workload, even if it is activated again before this reconcile.
	// A Workload on hold always gets the new count, because it can be admitted once the
	// hold is released. Otherwise do not lower the count while a Pod has a larger group
	// total count. The deletion of that Pod triggers a reconcile.
	if canSyncPodSetCount(wl, replicas) {
		desiredCounts := workload.PodSetsCounts{kueue.DefaultPodSetName: replicas}
		currentCounts := workload.ExtractPodSetCountsFromWorkload(wl)
		if !desiredCounts.EqualTo(currentCounts) {
			keepCount := false
			if !shouldClearOnHold && replicas < currentCounts[kueue.DefaultPodSetName] {
				keepCount, err = r.hasPodWithLargerGroupTotal(ctx, sts, wl.Name, replicas)
				if err != nil {
					return 0, err
				}
			}
			if !keepCount {
				workload.ApplyPodSetCounts(wl, desiredCounts)
				shouldUpdate = true
			}
		}
	}

	// Use the current topology request while the Workload is waiting for quota.
	if replicas > 0 && !workload.HasQuotaReservation(wl) && features.Enabled(features.TopologyAwareScheduling) {
		topologyRequest, err := podSetTopologyRequest(sts)
		if err != nil {
			return 0, err
		}
		if !apiequality.Semantic.DeepEqual(wl.Spec.PodSets[0].TopologyRequest, topologyRequest) {
			wl.Spec.PodSets[0].TopologyRequest = topologyRequest
			shouldUpdate = true
		}
	}

	var admissionGatedByUpdated bool
	if features.Enabled(features.AdmissionGatedBy) {
		admissionGatedByUpdated = jobframework.PropagateAdmissionGatedByAnnotation(sts, wl)
		shouldUpdate = admissionGatedByUpdated || shouldUpdate
	}

	var waitForPodsReadyUpdated bool
	var waitForPodsReadyEvent jobframework.WaitForPodsReadyEvent
	var waitForPodsReadyErr error
	if waitforpodsready.WorkloadLevelWaitForPodsReadyEnabled() {
		waitForPodsReadyUpdated, waitForPodsReadyEvent, waitForPodsReadyErr = jobframework.SyncWaitForPodsReady(ctx, sts, wl)
		shouldUpdate = waitForPodsReadyUpdated || shouldUpdate
	}

	if shouldUpdate {
		if err := r.client.Update(ctx, wl); err != nil {
			return 0, err
		}
	}
	if admissionGatedByUpdated {
		jobframework.RecordAdmissionGatedByUpdateEvent(r.record, sts)
	}

	if waitForPodsReadyEvent != jobframework.WaitForPodsReadyEventNone {
		jobframework.RecordWaitForPodsReadyUpdateEvent(r.record, sts, wl, waitForPodsReadyEvent, waitForPodsReadyErr)
	}

	var priorityErr error
	if !isMultiKueueRemote {
		priorityErr = jobframework.UpdateWorkloadPriority(ctx, r.client, r.record, sts, nil, wl)
	}

	// Putting the workload on hold at scale-down is independent of the priority
	// result: the workload is leaving admission either way.
	if shouldPutOnHold {
		hasActivePods, recheckAfter, err := r.hasActiveOwnedPods(ctx, sts, time.Now())
		if err != nil {
			return 0, errors.Join(priorityErr, err)
		}
		if hasActivePods {
			ctrl.LoggerFrom(ctx).V(4).Info("Waiting for active StatefulSet Pods before putting Workload on hold",
				"statefulSet", klog.KObj(sts), "workload", klog.KObj(wl))
			// Do not return priorityErr here: Reconcile drops RequeueAfter on error,
			// and the recheck runs the priority sync again.
			return recheckAfter, nil
		}
		return 0, errors.Join(priorityErr, r.putWorkloadOnHold(ctx, wl))
	}

	// Scale-up must wait: clearing OnHold after a failed priority sync would
	// send the workload back into admission carrying the old priority, and the
	// retry cannot repair it because the hold is already gone.
	if priorityErr != nil {
		return 0, priorityErr
	}

	if shouldClearOnHold {
		return 0, r.clearOnHold(ctx, wl)
	}

	return 0, nil
}

// hasPodWithLargerGroupTotal returns whether a Pod in the group of the Workload has
// a group total count above the replicas. Terminating Pods count too, because the Pod
// controller can still compare their group total count with the Workload.
func (r *Reconciler) hasPodWithLargerGroupTotal(ctx context.Context, sts *appsv1.StatefulSet, wlName string, replicas int32) (bool, error) {
	pods := &corev1.PodList{}
	if err := r.client.List(ctx, pods, client.InNamespace(sts.Namespace), client.MatchingFields{
		coreindexer.OwnerReferenceIndexKey(gvk): sts.Name,
	}); err != nil {
		return false, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		// The index matches the owner name only, so it can return the Pods of a previous
		// StatefulSet with the same name. They matter only if they share the Workload,
		// which happens with the legacy Workload name.
		if utilpod.GetPodGroupName(pod) != wlName {
			continue
		}
		total, err := strconv.Atoi(pod.Annotations[podconstants.GroupTotalCountAnnotation])
		if err == nil && total > int(replicas) {
			return true, nil
		}
	}
	return false, nil
}

func (r *Reconciler) hasActiveOwnedPods(ctx context.Context, sts *appsv1.StatefulSet, now time.Time) (bool, time.Duration, error) {
	pods := &corev1.PodList{}
	if err := r.client.List(ctx, pods, client.InNamespace(sts.Namespace), client.MatchingFields{
		coreindexer.OwnerReferenceIndexKey(gvk): sts.Name,
	}); err != nil {
		return false, 0, err
	}
	var recheckAfter time.Duration
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.UID != sts.UID || owner.Kind != gvk.Kind ||
			owner.APIVersion != gvk.GroupVersion().String() {
			continue
		}
		active, after := podcontroller.PodActivity(pod, now)
		if !active {
			continue
		}
		if after == 0 {
			return true, 0, nil
		}
		recheckAfter = max(recheckAfter, after)
	}
	return recheckAfter > 0, recheckAfter, nil
}

func (r *Reconciler) clearOnHold(ctx context.Context, wl *kueue.Workload) error {
	if !workload.IsOnHold(wl) {
		return nil
	}
	return clientutil.PatchStatus(ctx, r.client, wl, func() (bool, error) {
		// Change the QuotaReserved reason from "OnHold" to "PendingEvaluation" / "Pending"
		// so the workload becomes admissible again and can be requeued.
		reason := workload.UnadmittedWorkloadReasonWithFallback(
			kueue.WorkloadQuotaReservedReasonPendingEvaluation,
			//nolint:staticcheck // SA1019: fallback for the disabled feature gate.
			kueue.WorkloadPending,
		)
		changed := workload.UnsetQuotaReservationWithCondition(
			wl,
			reason,
			"Workload no longer on hold; waiting for quota reservation",
			metav1.Now().Time,
		)
		return changed, nil
	}, clientutil.WithRetryOnConflict())
}

func (r *Reconciler) putWorkloadOnHold(ctx context.Context, wl *kueue.Workload) error {
	if wl == nil || workload.IsFinished(wl) || !workload.IsActive(wl) || workload.IsOnHold(wl) {
		return nil
	}

	return clientutil.PatchStatus(ctx, r.client, wl, func() (bool, error) {
		// Set QuotaReserved=False with reason "OnHold" to both release the
		// quota reservation and prevent the workload from being requeued.
		changed := workload.UnsetQuotaReservationWithCondition(
			wl,
			kueue.WorkloadOnHold,
			"StatefulSet scaled to zero; workload on hold",
			metav1.Now().Time,
		)
		return changed, nil
	}, clientutil.WithRetryOnConflict())
}

func (r *Reconciler) createPrebuiltWorkload(ctx context.Context, sts *appsv1.StatefulSet) error {
	createdWorkload, err := r.constructWorkload(sts)
	if err != nil {
		return err
	}

	if err := jobframework.PrepareWorkloadPriority(ctx, r.client, r.record, sts, createdWorkload, nil); err != nil {
		return err
	}

	_, err = workload.Create(ctx, r.client, r.record, sts, sts.GroupVersionKind().Kind, createdWorkload, jobframework.RecordLocalQueueMetrics(r.queues, createdWorkload), r.customLabels, r.roleTracker)
	return err
}

func (r *Reconciler) constructWorkload(sts *appsv1.StatefulSet) (*kueue.Workload, error) {
	replicas := ptr.Deref(sts.Spec.Replicas, 1)
	podSet := kueue.PodSet{
		Name:  kueue.DefaultPodSetName,
		Count: replicas,
		Template: corev1.PodTemplateSpec{
			Spec: *sts.Spec.Template.Spec.DeepCopy(),
		},
	}
	jobframework.SanitizePodSet(&podSet)

	if features.Enabled(features.TopologyAwareScheduling) {
		topologyRequest, err := podSetTopologyRequest(sts)
		if err != nil {
			return nil, err
		}
		podSet.TopologyRequest = topologyRequest
	}

	wl := podcontroller.NewGroupWorkload(GetWorkloadName(GetOwnerUID(sts), sts.Name), sts, []kueue.PodSet{podSet}, r.labelKeysToCopy, r.annotationsToCopy)

	if wl.Labels == nil {
		wl.Labels = make(map[string]string, 1)
	}
	wl.Labels[controllerconstants.JobUIDLabel] = string(sts.UID)

	if wl.Annotations == nil {
		wl.Annotations = make(map[string]string)
	}
	wl.Annotations[controllerconstants.JobOwnerGVKAnnotation] = gvk.String()
	wl.Annotations[controllerconstants.JobOwnerNameAnnotation] = sts.Name

	if features.Enabled(features.AdmissionGatedBy) {
		jobframework.PropagateAdmissionGatedByAnnotation(sts, wl)
	}

	if err := controllerutil.SetOwnerReference(sts, wl, r.client.Scheme()); err != nil {
		return nil, err
	}
	return wl, nil
}

func podSetTopologyRequest(sts *appsv1.StatefulSet) (*kueue.PodSetTopologyRequest, error) {
	return jobframeworktas.NewPodSetTopologyRequest(sts.Spec.Template.ObjectMeta.DeepCopy()).
		PodIndexLabel(new(appsv1.PodIndexLabel)).
		Build()
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	mgr.GetLogger().WithName(r.logName).V(1).Info("Setting up StatefulSet reconciler")
	b := ctrl.NewControllerManagedBy(mgr).
		For(&appsv1.StatefulSet{}).
		WithEventFilter(r).
		Watches(&corev1.Pod{}, &podHandler{}).
		Watches(&kueue.Workload{}, handler.EnqueueRequestForOwner(
			mgr.GetScheme(), mgr.GetRESTMapper(), &appsv1.StatefulSet{},
		)).
		WithOptions(controller.Options{
			LogConstructor: roletracker.NewLogConstructor(r.roleTracker, "statefulset-reconciler"),
		})
	return jobframework.WatchWorkloadPriorityClasses(b, mgr.GetClient(), gvk, nil).Complete(r)
}

func NewReconciler(_ context.Context, client client.Client, _ client.FieldIndexer, eventRecorder events.EventRecorder, opts ...jobframework.Option) (jobframework.JobReconcilerInterface, error) {
	options := jobframework.ProcessOptions(opts...)
	if options.IntegrationManager == nil {
		options.IntegrationManager = jobframework.NewIntegrationManager()
	}

	return &Reconciler{
		integrationManager:           options.IntegrationManager,
		queues:                       options.Queues,
		client:                       client,
		record:                       eventRecorder,
		logName:                      "statefulset-reconciler",
		manageJobsWithoutQueueName:   options.ManageJobsWithoutQueueName,
		managedJobsNamespaceSelector: options.ManagedJobsNamespaceSelector,
		labelKeysToCopy:              options.LabelKeysToCopy,
		annotationsToCopy:            options.AnnotationsToCopy,
		roleTracker:                  options.RoleTracker,
		customLabels:                 options.CustomLabels,
	}, nil
}

func (r *Reconciler) logger() logr.Logger {
	return roletracker.WithReplicaRole(ctrl.Log.WithName(r.logName), r.roleTracker)
}

var _ predicate.Predicate = (*Reconciler)(nil)

func (r *Reconciler) Generic(event.GenericEvent) bool {
	return false
}

func (r *Reconciler) Create(e event.CreateEvent) bool {
	return r.handle(e.Object)
}

func (r *Reconciler) Update(e event.UpdateEvent) bool {
	return r.handle(e.ObjectNew)
}

func (r *Reconciler) Delete(e event.DeleteEvent) bool {
	return r.handle(e.Object)
}

func (r *Reconciler) handle(obj client.Object) bool {
	sts, isSts := obj.(*appsv1.StatefulSet)
	if !isSts {
		return true
	}

	log := r.logger().WithValues("statefulSet", klog.KObj(sts))
	ctx := ctrl.LoggerInto(context.Background(), log)

	if frameworkName, managed := managedByAnotherFramework(sts); managed {
		log.V(3).Info("Skipping reconciliation because the object is managed by another framework", "framework", frameworkName)
		return false
	}

	// Handle only statefulset managed by kueue.
	suspend, err := r.integrationManager.WorkloadShouldBeSuspended(ctx, sts, r.client, r.manageJobsWithoutQueueName, r.managedJobsNamespaceSelector)
	if err != nil {
		log.Error(err, "Failed to determine if the StatefulSet should be managed by Kueue")
	}

	return suspend
}

var _ handler.EventHandler = (*podHandler)(nil)

type podHandler struct{}

func (h *podHandler) Generic(context.Context, event.GenericEvent, workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func (h *podHandler) Create(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	// To watch for pod ADDED events.
	h.handle(e.Object, q)
}

func (h *podHandler) Update(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.handle(e.ObjectNew, q)
	h.handle(e.ObjectOld, q)
}

func (h *podHandler) Delete(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.handle(e.Object, q)
}

func (h *podHandler) handle(obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	pod, isPod := obj.(*corev1.Pod)
	if !isPod {
		return
	}
	if controllerRef := metav1.GetControllerOf(pod); controllerRef != nil {
		if controllerRef.Kind != gvk.Kind || controllerRef.APIVersion != gvk.GroupVersion().String() {
			// The pod is controlled by an owner that is not an apps/v1 StatefulSet.
			return
		}
		q.AddAfter(reconcile.Request{
			Namespace: pod.Namespace,
			Name:      controllerRef.Name,
		}, podBatchPeriod)
	}
}
