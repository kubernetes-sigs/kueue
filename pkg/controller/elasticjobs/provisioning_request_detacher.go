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

package elasticjobs

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core"
	"sigs.k8s.io/kueue/pkg/features"
	utilclient "sigs.k8s.io/kueue/pkg/util/client"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/util/provreq"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadfinish "sigs.k8s.io/kueue/pkg/workload/finish"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	ProvisioningRequestDetacherName = "ElasticJobProvisioningRequestDetacher"

	// ProvisioningRequestDetachedReason is the Pod event reason emitted when the
	// detacher removes the ProvisioningRequest annotations from an unschedulable
	// pod whose request can no longer deliver capacity.
	ProvisioningRequestDetachedReason = "ProvisioningRequestDetached"
)

// provisioningRequestDetacher removes the ProvisioningRequest annotations from
// elastic pods the scheduler reports Unschedulable while bound to a request
// that can no longer deliver capacity (requestExhausted): the autoscaler skips
// bound pods in its regular scale-up and Kueue never re-points them, so they
// would stay Pending for good. Trading the provisioning class for regular
// scale-up is intended; evicting to re-request atomically would restart the
// elastic job as a whole.
//
// It only touches released pods, which the ElasticJobUngater never writes to
// again, so the two controllers never patch the same pod.
type provisioningRequestDetacher struct {
	client      client.Client
	record      events.EventRecorder
	roleTracker *roletracker.RoleTracker
}

var _ reconcile.Reconciler = (*provisioningRequestDetacher)(nil)

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;watch;update;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch
// +kubebuilder:rbac:groups=autoscaling.x-k8s.io,resources=provisioningrequests,verbs=get;list;watch

// SetupProvisioningRequestDetacher registers the detacher when
// ElasticJobsViaWorkloadSlicesForProvisioningRequests is enabled and the
// ProvisioningRequest API is served; otherwise it registers nothing.
func SetupProvisioningRequestDetacher(mgr ctrl.Manager, cfg *configapi.Configuration, roleTracker *roletracker.RoleTracker) (string, error) {
	if !features.Enabled(features.ElasticJobsViaWorkloadSlicesForProvisioningRequests) {
		return ProvisioningRequestDetacherName, nil
	}
	if err := provreq.ServerSupportsProvisioningRequest(mgr); err != nil {
		ctrl.Log.WithName(ProvisioningRequestDetacherName).Info("Skipping setup: ProvisioningRequest API not served", "reason", err.Error())
		return ProvisioningRequestDetacherName, nil
	}
	r := &provisioningRequestDetacher{
		client:      mgr.GetClient(),
		record:      mgr.GetEventRecorder(ProvisioningRequestDetacherName),
		roleTracker: roleTracker,
	}
	return ProvisioningRequestDetacherName, builder.TypedControllerManagedBy[reconcile.Request](mgr).
		Named("elastic_job_provisioning_request_detacher").
		// Either side can change last: the pod turns Unschedulable, or the
		// request is exhausted while nothing changes on its pods.
		WatchesRawSource(source.TypedKind(
			mgr.GetCache(),
			&corev1.Pod{},
			&handler.TypedEnqueueRequestForObject[*corev1.Pod]{},
			podBecameUnschedulableOnRequest(),
		)).
		WatchesRawSource(source.TypedKind(
			mgr.GetCache(),
			&autoscaling.ProvisioningRequest{},
			handler.TypedEnqueueRequestsFromMapFunc(r.podsBoundToRequest),
			requestBecameExhausted(),
		)).
		// A replaced slice's requests are exhausted as soon as the slice is
		// going, but are garbage-collected with it, so their own events never
		// come while a finalizer holds the slice.
		WatchesRawSource(source.TypedKind(
			mgr.GetCache(),
			&kueue.Workload{},
			handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, wl *kueue.Workload) []reconcile.Request {
				return r.boundPods(ctx, wl, "")
			}),
			replacedSliceDeleting(),
		)).
		WithOptions(controller.Options{
			NeedLeaderElection:      new(false),
			MaxConcurrentReconciles: mgr.GetControllerOptions().GroupKindConcurrency[kueue.SchemeGroupVersion.WithKind("Workload").GroupKind().String()],
		}).
		WithLogConstructor(roletracker.NewLogConstructor(r.roleTracker, ProvisioningRequestDetacherName)).
		Complete(core.WithLeadingManager(mgr, r, &corev1.Pod{}, cfg))
}

// Reconcile detaches the pod from its ProvisioningRequest if the scheduler
// reports the pod Unschedulable and the request is exhausted.
func (r *provisioningRequestDetacher) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(3).Info("Reconcile ElasticJobProvisioningRequestDetacher")

	pod := &corev1.Pod{}
	if err := r.client.Get(ctx, req.NamespacedName, pod); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !unschedulableOnRequest(pod) {
		return reconcile.Result{}, nil
	}
	name := pod.Annotations[autoscaling.ProvisioningRequestPodAnnotationKey]
	exhausted, err := r.requestExhausted(ctx, pod.Namespace, name)
	if err != nil || !exhausted {
		return reconcile.Result{}, err
	}
	if err := utilclient.Patch(ctx, r.client, pod, func() (bool, error) {
		delete(pod.Annotations, autoscaling.ProvisioningRequestPodAnnotationKey)
		delete(pod.Annotations, autoscaling.ProvisioningClassPodAnnotationKey)
		return true, nil
	}); err != nil {
		return reconcile.Result{}, fmt.Errorf("detaching pod %s from provisioning request %s: %w", klog.KObj(pod), name, err)
	}
	log.V(3).Info("Detached elastic pod from exhausted provisioning request", "pod", klog.KObj(pod), "provisioningRequest", name)
	r.record.Eventf(pod, nil, corev1.EventTypeNormal, ProvisioningRequestDetachedReason, "Detached",
		"ProvisioningRequest %q can no longer deliver capacity for this unschedulable pod; removed its annotations so the cluster autoscaler handles the pod directly", name)
	return reconcile.Result{}, nil
}

// unschedulableOnRequest reports whether p is a released elastic pod bound to
// a ProvisioningRequest that the scheduler reports Unschedulable. A pod not
// yet reported Unschedulable is left alone: it may still land on nodes the
// request provisioned before it was exhausted.
func unschedulableOnRequest(p *corev1.Pod) bool {
	if p.Spec.NodeName != "" || utilpod.IsTerminated(p) || utilpod.HasGate(p, kueue.ElasticJobSchedulingGate) ||
		p.Annotations[kueue.WorkloadSliceNameAnnotation] == "" || p.Annotations[autoscaling.ProvisioningRequestPodAnnotationKey] == "" {
		return false
	}
	for i := range p.Status.Conditions {
		if c := &p.Status.Conditions[i]; c.Type == corev1.PodScheduled {
			return c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable
		}
	}
	return false
}

// requestExhausted reports whether the named request can no longer deliver
// capacity and nothing else acts on it: gone, deleting, orphaned, or terminal
// where the provisioning controller leaves it alone. A terminal request that
// controller retries or rejects deletes the pods anyway, so they stay bound
// rather than trigger a scale-up for nothing.
func (r *provisioningRequestDetacher) requestExhausted(ctx context.Context, namespace, name string) (bool, error) {
	pr := &autoscaling.ProvisioningRequest{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pr); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	if !pr.DeletionTimestamp.IsZero() {
		return true, nil
	}
	owner := metav1.GetControllerOf(pr)
	if owner == nil || owner.Kind != "Workload" {
		return provreq.IsTerminal(pr), nil
	}
	wl := &kueue.Workload{}
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: owner.Name}, wl); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	// A replaced slice's deletion can be held by a finalizer while its
	// requests still look live.
	if !wl.DeletionTimestamp.IsZero() {
		return true, nil
	}
	if !provreq.IsTerminal(pr) {
		return false, nil
	}
	if workloadfinish.IsFinished(wl) {
		return true, nil
	}
	return workload.IsActive(wl) && !provreq.HandlesTerminalRequest(wl, pr), nil
}

// podsBoundToRequest maps a ProvisioningRequest to the pods of its controlling
// Workload's chain that are bound to it. A request whose Workload is already
// gone is covered by the Workload watch instead.
func (r *provisioningRequestDetacher) podsBoundToRequest(ctx context.Context, pr *autoscaling.ProvisioningRequest) []reconcile.Request {
	owner := metav1.GetControllerOf(pr)
	wl := &kueue.Workload{}
	if owner == nil || owner.Kind != "Workload" || owner.APIVersion != kueue.SchemeGroupVersion.String() ||
		r.client.Get(ctx, types.NamespacedName{Namespace: pr.Namespace, Name: owner.Name}, wl) != nil {
		return nil
	}
	return r.boundPods(ctx, wl, pr.Name)
}

// boundPods lists the chain pods of wl bound to the named request, or to any
// request when name is empty.
func (r *provisioningRequestDetacher) boundPods(ctx context.Context, wl *kueue.Workload, name string) []reconcile.Request {
	pods, err := workloadslicing.ListPodsForWorkloadSlice(ctx, r.client, wl.Namespace, workloadslicing.SliceName(wl))
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Listing pods for workload slice", "workload", klog.KObj(wl))
		return nil
	}
	var reqs []reconcile.Request
	for _, p := range pods {
		if bound, found := p.Annotations[autoscaling.ProvisioningRequestPodAnnotationKey]; found && (name == "" || bound == name) {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(p)})
		}
	}
	return reqs
}

// podBecameUnschedulableOnRequest passes a pod through when it is, or turns,
// Unschedulable while bound to a request; the later Unschedulable
// re-reports and unrelated updates are dropped.
func podBecameUnschedulableOnRequest() predicate.TypedPredicate[*corev1.Pod] {
	return predicate.TypedFuncs[*corev1.Pod]{
		CreateFunc:  func(e event.TypedCreateEvent[*corev1.Pod]) bool { return unschedulableOnRequest(e.Object) },
		DeleteFunc:  func(event.TypedDeleteEvent[*corev1.Pod]) bool { return false },
		GenericFunc: func(event.TypedGenericEvent[*corev1.Pod]) bool { return false },
		UpdateFunc: func(e event.TypedUpdateEvent[*corev1.Pod]) bool {
			return unschedulableOnRequest(e.ObjectNew) && !unschedulableOnRequest(e.ObjectOld)
		},
	}
}

// requestBecameExhausted passes a ProvisioningRequest through only when it is
// deleted, starts being deleted (a finalizer holding it), or has just turned
// terminal; the Accepted/Provisioned status churn is dropped.
func requestBecameExhausted() predicate.TypedPredicate[*autoscaling.ProvisioningRequest] {
	return predicate.TypedFuncs[*autoscaling.ProvisioningRequest]{
		CreateFunc:  func(event.TypedCreateEvent[*autoscaling.ProvisioningRequest]) bool { return false },
		GenericFunc: func(event.TypedGenericEvent[*autoscaling.ProvisioningRequest]) bool { return false },
		UpdateFunc: func(e event.TypedUpdateEvent[*autoscaling.ProvisioningRequest]) bool {
			return (provreq.IsTerminal(e.ObjectNew) && !provreq.IsTerminal(e.ObjectOld)) ||
				(!e.ObjectNew.DeletionTimestamp.IsZero() && e.ObjectOld.DeletionTimestamp.IsZero())
		},
	}
}

// replacedSliceDeleting passes a replaced Workload slice through when it
// starts being deleted or is deleted; its requests are exhausted from then on.
func replacedSliceDeleting() predicate.TypedPredicate[*kueue.Workload] {
	return predicate.TypedFuncs[*kueue.Workload]{
		CreateFunc:  func(event.TypedCreateEvent[*kueue.Workload]) bool { return false },
		GenericFunc: func(event.TypedGenericEvent[*kueue.Workload]) bool { return false },
		UpdateFunc: func(e event.TypedUpdateEvent[*kueue.Workload]) bool {
			return workloadslicing.IsReplaced(e.ObjectNew.Status) &&
				e.ObjectOld.DeletionTimestamp.IsZero() && !e.ObjectNew.DeletionTimestamp.IsZero()
		},
		DeleteFunc: func(e event.TypedDeleteEvent[*kueue.Workload]) bool {
			return workloadslicing.IsReplaced(e.Object.Status)
		},
	}
}
