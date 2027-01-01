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
	"sync"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
	"sigs.k8s.io/kueue/test/performance/scheduler/runner/generator"
	"sigs.k8s.io/kueue/test/performance/scheduler/runner/recorder"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

type reconciler struct {
	client        client.Client
	atLock        sync.RWMutex
	admissionTime map[types.UID]time.Time
	recorder      *recorder.Recorder
	clock         clock.Clock
}

func (r *reconciler) getAdmittedTime(uid types.UID) (time.Time, bool) {
	r.atLock.RLock()
	defer r.atLock.RUnlock()
	t, ok := r.admissionTime[uid]
	return t, ok
}

func (r *reconciler) setAdmittedTime(uid types.UID, admitted bool) {
	_, found := r.getAdmittedTime(uid)
	if found != admitted {
		r.atLock.Lock()
		defer r.atLock.Unlock()
		if admitted {
			r.admissionTime[uid] = time.Now()
		} else {
			delete(r.admissionTime, uid)
		}
	}
}

var _ reconcile.Reconciler = (*reconciler)(nil)
var _ predicate.Predicate = (*reconciler)(nil)

func (r *reconciler) Create(ev event.CreateEvent) bool {
	wl, isWl := (ev.Object).(*kueue.Workload)
	if isWl {
		r.recorder.RecordWorkloadState(wl)
		admitted := apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadAdmitted)
		return admitted && !workload.IsFinished(wl)
	}
	return true
}

func (r *reconciler) Delete(_ event.DeleteEvent) bool {
	// ignore delete
	return false
}

func (r *reconciler) Update(ev event.UpdateEvent) bool {
	wl, isWl := (ev.ObjectNew).(*kueue.Workload)
	if !isWl {
		return true
	}
	admitted := apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadAdmitted)
	r.setAdmittedTime(wl.UID, admitted)

	r.recorder.RecordWorkloadState(wl)

	return admitted && !workload.IsFinished(wl)
}

func (r *reconciler) Generic(_ event.GenericEvent) bool {
	// ignore generic
	return false
}

func (r *reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var wl kueue.Workload
	if err := r.client.Get(ctx, req.NamespacedName, &wl); err != nil {
		// we'll ignore not-found errors, since there is nothing to do.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	log := ctrl.LoggerFrom(ctx)
	// this should only:
	// 1. finish the workloads eviction
	if workload.IsEvicted(&wl) {
		err := workloadpatching.PatchAdmissionStatus(ctx, r.client, &wl, r.clock, func(wl *kueue.Workload) (bool, error) {
			return workload.UnsetQuotaReservationWithCondition(wl, "Pending", "Evicted by the test runner", time.Now()), nil
		})
		if err == nil {
			log.V(5).Info("Finish eviction")
		}
		return reconcile.Result{}, err
	}

	// 2. finish the workload once it's time is up
	if cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadAdmitted); cond != nil && cond.Status == metav1.ConditionTrue {
		admittedTime, ok := r.getAdmittedTime(wl.UID)
		if !ok {
			admittedTime = cond.LastTransitionTime.Time
		}
		runningMsLabel := wl.Labels[generator.RunningTimeLabel]
		runningMs, err := strconv.Atoi(runningMsLabel)
		if err != nil {
			log.V(2).Error(err, "cannot parse running time", "using", runningMs)
		}
		runningDuration := time.Millisecond * time.Duration(runningMs)
		activeFor := time.Since(admittedTime)
		remaining := runningDuration - activeFor
		if remaining > 0 {
			if apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadPartiallyPreempted) {
				return r.reconcilePartialPreemption(ctx, &wl, remaining)
			}
			return reconcile.Result{RequeueAfter: remaining}, nil
		} else {
			err := workload.SetConditionAndUpdate(ctx, r.client, &wl, kueue.WorkloadFinished, metav1.ConditionTrue, "ByTest", "By test runner", constants.JobControllerName, r.clock)
			if err == nil {
				log.V(5).Info("Finish Workload")
			}
			return reconcile.Result{}, err
		}
	}
	return reconcile.Result{}, nil
}

// scaleAssignmentToCount scales the assignment's resource usage in proportion
// to its admitted count, so that count and usage stay consistent once a partial
// preemption removed Pods. Callers must pass a newCount below the admitted
// count: dividing by a zero admitted count is not handled here.
//
// This mirrors what the elastic job ungater does in production. It is kept
// local on purpose so the runner does not depend on controller internals; keep
// the two in sync if the ungater's arithmetic changes.
func scaleAssignmentToCount(psa *kueue.PodSetAssignment, newCount int32) {
	admitCount := ptr.Deref(psa.Count, newCount)
	req := resources.NewRequestsFromResourceList(psa.ResourceUsage)
	req.Divide(int64(admitCount))
	req.Mul(int64(newCount))
	psa.ResourceUsage = req.ToResourceList(resources.NewResourceFormatter())
	psa.Count = ptr.To(newCount)
}

// canShrink reports whether a partial preemption may still ask an assignment of
// this Workload to give Pods back. It is deliberately permissive: it only lets
// the caller skip the deep copy PatchAdmissionStatus makes for a Workload that
// has nothing left to do, while the update closure stays authoritative.
func canShrink(wl *kueue.Workload) bool {
	if wl.Status.Admission == nil {
		return false
	}
	for i := range wl.Status.Admission.PodSetAssignments {
		psa := &wl.Status.Admission.PodSetAssignments[i]
		if target, requested := workload.PreemptionRetainedCount(wl, psa.Name); requested && psa.Count != nil && *psa.Count > target {
			return true
		}
	}
	return false
}

// reconcilePartialPreemption gives the quota of the Pods a partial preemption
// asked to remove back in one update.
//
// The runner simulates the elastic job ungater with every Pod the scheduler
// asked to remove already terminated, so each assignment drops straight to its
// retained count instead of draining Pod by Pod.
func (r *reconciler) reconcilePartialPreemption(ctx context.Context, wl *kueue.Workload, remaining time.Duration) (reconcile.Result, error) {
	result := reconcile.Result{RequeueAfter: remaining}
	if !canShrink(wl) {
		return result, nil
	}
	log := ctrl.LoggerFrom(ctx)

	var shrunk bool
	err := workloadpatching.PatchAdmissionStatus(ctx, r.client, wl, r.clock, func(w *kueue.Workload) (bool, error) {
		// Recompute from scratch: the closure may run again on a patch
		// conflict, and the scheduler may have moved on in the meantime.
		shrunk = false
		for i := range w.Status.Admission.PodSetAssignments {
			psa := &w.Status.Admission.PodSetAssignments[i]
			target, requested := workload.PreemptionRetainedCount(w, psa.Name)
			if !requested || psa.Count == nil || *psa.Count <= target {
				continue
			}
			floor, configured := workload.PreemptionMinRetainedCount(w, psa.Name)
			if !configured || target < floor {
				log.V(5).Info("Skipping partial preemption below the configured floor", "podSet", psa.Name, "target", target, "floor", floor)
				continue
			}
			log.V(2).Info("Simulated Pod termination", "workload", klog.KObj(w),
				"podSet", psa.Name, "previousCount", *psa.Count)
			scaleAssignmentToCount(psa, target)
			shrunk = true
		}
		return shrunk, nil
	})
	if err != nil {
		return reconcile.Result{}, err
	}
	if !shrunk {
		log.V(5).Info("Nothing to shrink", "workload", klog.KObj(wl))
	}
	return result, nil
}

func NewReconciler(c client.Client, r *recorder.Recorder) *reconciler {
	return &reconciler{
		client:        c,
		admissionTime: map[types.UID]time.Time{},
		recorder:      r,
		clock:         behavioral.RealClock,
	}
}

func (r *reconciler) SetupWithManager(mgr ctrl.Manager) error {
	cqHandler := handler.Funcs{
		CreateFunc: func(_ context.Context, ev event.CreateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if cq, isCq := ev.Object.(*kueue.ClusterQueue); isCq {
				r.recorder.RecordCQState(cq)
			}
		},
		UpdateFunc: func(_ context.Context, ev event.UpdateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if cq, isCq := ev.ObjectNew.(*kueue.ClusterQueue); isCq {
				r.recorder.RecordCQState(cq)
			}
		},
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&kueue.Workload{}).
		WithOptions(controller.Options{NeedLeaderElection: new(false)}).
		Watches(&kueue.ClusterQueue{}, cqHandler).
		WithEventFilter(r).
		Complete(r)
}
