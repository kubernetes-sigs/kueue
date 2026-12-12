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

package controller

import (
	"context"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/cmd/experimental/kueue-priority-booster/pkg/constants"
	clientutil "sigs.k8s.io/kueue/pkg/util/client"
)

// PriorityBoostReconciler watches Workload objects and, once a workload has
// been admitted for at least timeSharingInterval, sets the
// kueue.x-k8s.io/priority-boost annotation to a negative value. The negative
// boost lowers the workload's effective priority so same-base-priority pending
// workloads can preempt it under withinClusterQueue: LowerPriority. No
// annotation is set during the time-sharing interval.
type PriorityBoostReconciler struct {
	client              client.Client
	recorder            events.EventRecorder
	timeSharingInterval time.Duration
	negativeBoostValue  int32
	workloadSelector    labels.Selector
	maxWorkloadPriority *int32
}

var _ reconcile.Reconciler = (*PriorityBoostReconciler)(nil)

type PriorityBoostReconcilerOptions struct {
	TimeSharingInterval time.Duration
	NegativeBoostValue  int32
	WorkloadSelector    labels.Selector
	MaxWorkloadPriority *int32
}

type PriorityBoostReconcilerOption func(*PriorityBoostReconcilerOptions)

func WithTimeSharingInterval(d time.Duration) PriorityBoostReconcilerOption {
	return func(o *PriorityBoostReconcilerOptions) {
		o.TimeSharingInterval = d
	}
}

func WithNegativeBoostValue(v int32) PriorityBoostReconcilerOption {
	return func(o *PriorityBoostReconcilerOptions) {
		o.NegativeBoostValue = v
	}
}

func WithWorkloadSelector(s labels.Selector) PriorityBoostReconcilerOption {
	return func(o *PriorityBoostReconcilerOptions) {
		o.WorkloadSelector = s
	}
}

func WithMaxWorkloadPriority(p *int32) PriorityBoostReconcilerOption {
	return func(o *PriorityBoostReconcilerOptions) {
		o.MaxWorkloadPriority = p
	}
}

var defaultOptions = PriorityBoostReconcilerOptions{
	TimeSharingInterval: 0,
	NegativeBoostValue:  100000,
}

func NewPriorityBoostReconciler(c client.Client, recorder events.EventRecorder, opts ...PriorityBoostReconcilerOption) *PriorityBoostReconciler {
	options := defaultOptions
	for _, opt := range opts {
		opt(&options)
	}
	return &PriorityBoostReconciler{
		client:              c,
		recorder:            recorder,
		timeSharingInterval: options.TimeSharingInterval,
		negativeBoostValue:  options.NegativeBoostValue,
		workloadSelector:    options.WorkloadSelector,
		maxWorkloadPriority: options.MaxWorkloadPriority,
	}
}

// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="events.k8s.io",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;patch

func (r *PriorityBoostReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	var wl kueue.Workload
	if err := r.client.Get(ctx, req.NamespacedName, &wl); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// When the Workload is out of scope, leave newBoost at zero to clear a controller-managed negative boost.
	var newBoost int32
	var requeueAfter time.Duration
	if r.workloadInScope(&wl) {
		newBoost, requeueAfter = r.computeBoost(&wl)
	} else if !hasNegativeBoostAnnotation(&wl) {
		// Preserve manual boosts and skip Workloads that have no boost.
		return ctrl.Result{}, nil
	}

	// Skip Patch only when the annotation already matches computeBoost's target. Do not use
	// requeueAfter != 0 alone: while admitted inside timeSharingInterval, newBoost is 0 and
	// requeueAfter is positive, but a stale non-empty annotation must still be cleared.
	needAnnotationPatch := !r.hasDesiredNegativeBoostValue(&wl, newBoost)
	if !needAnnotationPatch {
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	// clientutil.Patch includes the observed resourceVersion by default. Return conflicts
	// so the next reconcile recomputes the boost. WithRetryOnConflict would apply
	// the stale newBoost to the re-fetched Workload.
	if err := clientutil.Patch(ctx, r.client, &wl, func() (bool, error) {
		if newBoost != 0 {
			if wl.Annotations == nil {
				wl.Annotations = make(map[string]string)
			}
			wl.Annotations[constants.PriorityBoostAnnotationKey] = strconv.FormatInt(int64(newBoost), 10)
		} else {
			delete(wl.Annotations, constants.PriorityBoostAnnotationKey)
		}
		return true, nil
	}); err != nil {
		return ctrl.Result{}, err
	}
	if newBoost != 0 {
		r.recorder.Eventf(&wl, nil, corev1.EventTypeNormal, "PriorityBoostSet", "PriorityBoostSet",
			"Set %s=%s after time-sharing window", constants.PriorityBoostAnnotationKey, strconv.FormatInt(int64(newBoost), 10))
		log.V(3).Info("Set priority-boost annotation after time-sharing window",
			"workload", klog.KObj(&wl),
			"annotationKey", constants.PriorityBoostAnnotationKey,
			"annotationValue", strconv.FormatInt(int64(newBoost), 10),
			"requeueAfter", requeueAfter)
	} else {
		r.recorder.Eventf(&wl, nil, corev1.EventTypeNormal, "PriorityBoostCleared", "PriorityBoostCleared",
			"Cleared %s (workload not in scope, not admitted, or feature disabled)", constants.PriorityBoostAnnotationKey)
		log.V(3).Info("Removed priority-boost annotation",
			"workload", klog.KObj(&wl),
			"annotationKey", constants.PriorityBoostAnnotationKey)
	}

	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// hasNegativeBoostAnnotation reports whether the annotation holds a valid negative boost.
func hasNegativeBoostAnnotation(wl *kueue.Workload) bool {
	n, err := strconv.ParseInt(wl.Annotations[constants.PriorityBoostAnnotationKey], 10, 64)
	return err == nil && n < 0
}

// hasDesiredNegativeBoostValue reports whether the workload's current annotation already
// matches the boost value the controller would set (empty string when newBoost
// is 0).
func (r *PriorityBoostReconciler) hasDesiredNegativeBoostValue(wl *kueue.Workload, newBoost int32) bool {
	var desired string
	if newBoost != 0 {
		desired = strconv.FormatInt(int64(newBoost), 10)
	}
	return wl.Annotations[constants.PriorityBoostAnnotationKey] == desired
}

func (r *PriorityBoostReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return builder.TypedControllerManagedBy[reconcile.Request](mgr).
		For(&kueue.Workload{}).
		WithEventFilter(predicate.Funcs{
			CreateFunc: func(e event.CreateEvent) bool {
				return r.shouldEnqueueWorkload(e.Object)
			},
			UpdateFunc: func(e event.UpdateEvent) bool {
				return r.shouldEnqueueWorkload(e.ObjectOld) || r.shouldEnqueueWorkload(e.ObjectNew)
			},
			DeleteFunc: func(e event.DeleteEvent) bool {
				return false
			},
			GenericFunc: func(e event.GenericEvent) bool {
				return false
			},
		}).
		Complete(r)
}

// shouldEnqueueWorkload limits the Workload informer to objects this controller
// may change: in-scope workloads, or out-of-scope workloads that still carry
// our annotation (so it can be cleared).
func (r *PriorityBoostReconciler) shouldEnqueueWorkload(o client.Object) bool {
	wl, ok := o.(*kueue.Workload)
	if !ok || wl == nil {
		return false
	}
	if !wl.DeletionTimestamp.IsZero() {
		return false
	}
	if r.workloadInScope(wl) {
		return true
	}
	return wl.Annotations[constants.PriorityBoostAnnotationKey] != ""
}

func (r *PriorityBoostReconciler) workloadInScope(wl *kueue.Workload) bool {
	if r.workloadSelector != nil && !r.workloadSelector.Matches(labels.Set(wl.Labels)) {
		return false
	}
	if r.maxWorkloadPriority != nil {
		var p int32
		if wl.Spec.Priority != nil {
			p = *wl.Spec.Priority
		}
		if p > *r.maxWorkloadPriority {
			return false
		}
	}
	return true
}

// computeBoost returns the signed boost to apply and how long until the
// controller should re-evaluate.
//
// With timeSharingInterval > 0: while admitted and elapsed < timeSharingInterval,
// returns (0, remaining). While admitted after the interval, returns
// (-negativeBoostValue, 0). Otherwise returns (0, 0).
func (r *PriorityBoostReconciler) computeBoost(wl *kueue.Workload) (boost int32, requeueAfter time.Duration) {
	if r.timeSharingInterval <= 0 {
		return 0, 0
	}

	admittedCond := apimeta.FindStatusCondition(wl.Status.Conditions, string(kueue.WorkloadAdmitted))
	if admittedCond == nil || admittedCond.Status != metav1.ConditionTrue {
		return 0, 0
	}

	elapsed := time.Since(admittedCond.LastTransitionTime.Time)
	if elapsed < r.timeSharingInterval {
		remaining := r.timeSharingInterval - elapsed
		return 0, remaining
	}

	return -r.negativeBoostValue, 0
}
