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
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/cmd/experimental/kueue-priority-booster/pkg/config"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

const (
	testWorkloadNS       = "ns"
	testWorkloadName     = "wl-1"
	defaultNegativeBoost = int32(100000)
	defaultTimeWindow    = 30 * time.Minute
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := kueue.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return scheme
}

func admittedWorkload(at time.Time) *utiltestingapi.WorkloadWrapper {
	return utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
		Condition(metav1.Condition{
			Type:               string(kueue.WorkloadAdmitted),
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(at),
			Reason:             "Admitted",
		})
}

func defaultReconcilerOpts() []PriorityBoostReconcilerOption {
	return []PriorityBoostReconcilerOption{
		WithTimeSharingInterval(defaultTimeWindow),
		WithNegativeBoostValue(defaultNegativeBoost),
	}
}

func TestComputeBoost(t *testing.T) {
	window := defaultTimeWindow
	neg := defaultNegativeBoost
	baseR := &PriorityBoostReconciler{
		timeSharingInterval: window,
		negativeBoostValue:  neg,
	}

	cases := map[string]struct {
		r                   *PriorityBoostReconciler
		wl                  *kueue.Workload
		wantBoost           int32
		wantRequeueAfter    time.Duration
		wantRequeueAfterTol time.Duration
	}{
		"not admitted": {
			r:                baseR,
			wl:               &kueue.Workload{},
			wantBoost:        0,
			wantRequeueAfter: 0,
		},
		"admitted condition false": {
			r: baseR,
			wl: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
				Condition(metav1.Condition{
					Type:               string(kueue.WorkloadAdmitted),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-5 * time.Minute)),
					Reason:             "Evicted",
				}).
				Obj(),
			wantBoost:        0,
			wantRequeueAfter: 0,
		},
		"within window": {
			r:                   baseR,
			wl:                  admittedWorkload(time.Now().Add(-5 * time.Minute)).Obj(),
			wantBoost:           0,
			wantRequeueAfter:    window - 5*time.Minute,
			wantRequeueAfterTol: 2 * time.Second,
		},
		"window expired negative boost": {
			r:                baseR,
			wl:               admittedWorkload(time.Now().Add(-31 * time.Minute)).Obj(),
			wantBoost:        -neg,
			wantRequeueAfter: 0,
		},
		"disabled zero window": {
			r: &PriorityBoostReconciler{
				timeSharingInterval: 0,
				negativeBoostValue:  neg,
			},
			wl:               admittedWorkload(time.Now().Add(-1 * time.Minute)).Obj(),
			wantBoost:        0,
			wantRequeueAfter: 0,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			boost, requeueAfter := tc.r.computeBoost(tc.wl)
			if boost != tc.wantBoost {
				t.Errorf("boost=%d want %d", boost, tc.wantBoost)
			}
			if tc.wantRequeueAfterTol > 0 {
				lo, hi := tc.wantRequeueAfter-tc.wantRequeueAfterTol, tc.wantRequeueAfter+tc.wantRequeueAfterTol
				if requeueAfter < lo || requeueAfter > hi {
					t.Errorf("requeueAfter=%v want ≈%v (±%v)", requeueAfter, tc.wantRequeueAfter, tc.wantRequeueAfterTol)
				}
			} else if requeueAfter != tc.wantRequeueAfter {
				t.Errorf("requeueAfter=%v want %v", requeueAfter, tc.wantRequeueAfter)
			}
		})
	}
}

func TestReconcile(t *testing.T) {
	batchSelector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{
		MatchLabels: map[string]string{"tier": "batch"},
	})
	if err != nil {
		t.Fatal(err)
	}
	maxP := int32(100)

	type checkFn func(t *testing.T, ctx context.Context, cl client.Client, result ctrl.Result, req types.NamespacedName)

	cases := map[string]struct {
		wl        *kueue.Workload
		extraOpts []PriorityBoostReconcilerOption
		check     checkFn
	}{
		"within window no boost": {
			wl: admittedWorkload(time.Now().Add(-2 * time.Minute)).Obj(),
			check: func(t *testing.T, ctx context.Context, cl client.Client, result ctrl.Result, req types.NamespacedName) {
				if result.RequeueAfter <= 0 {
					t.Errorf("RequeueAfter=%v want >0", result.RequeueAfter)
				}
				var updated kueue.Workload
				if err := cl.Get(ctx, req, &updated); err != nil {
					t.Fatalf("Get: %v", err)
				}
				if updated.Spec.PriorityBoost != nil {
					t.Errorf("unexpected boost during window")
				}
			},
		},
		"after window sets negative boost": {
			wl: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
				Condition(metav1.Condition{
					Type:               string(kueue.WorkloadAdmitted),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-60 * time.Minute)),
					Reason:             "Admitted",
				}).
				PriorityBoost(100000).
				Obj(),
			check: func(t *testing.T, ctx context.Context, cl client.Client, result ctrl.Result, req types.NamespacedName) {
				if result.RequeueAfter != 0 {
					t.Errorf("RequeueAfter=%v want 0", result.RequeueAfter)
				}
				var updated kueue.Workload
				if err := cl.Get(ctx, req, &updated); err != nil {
					t.Fatalf("Get: %v", err)
				}
				if got, want := ptr.Deref(updated.Spec.PriorityBoost, 0), int32(-100000); got != want {
					t.Errorf("priorityBoost=%d want %d", got, want)
				}
			},
		},
		"not admitted clears stale boost": {
			wl: utiltestingapi.MakeWorkload("wl-pending", testWorkloadNS).
				PriorityBoost(-100000).
				Obj(),
			check: func(t *testing.T, ctx context.Context, cl client.Client, result ctrl.Result, req types.NamespacedName) {
				var updated kueue.Workload
				if err := cl.Get(ctx, req, &updated); err != nil {
					t.Fatalf("Get: %v", err)
				}
				if updated.Spec.PriorityBoost != nil {
					t.Error("boost should be cleared for pending workload")
				}
			},
		},
		"out of selector clears controller-managed boost": {
			wl: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
				Labels(map[string]string{"tier": "interactive"}).
				Condition(metav1.Condition{
					Type:               string(kueue.WorkloadAdmitted),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-60 * time.Minute)),
					Reason:             "Admitted",
				}).
				PriorityBoost(-100000).
				Obj(),
			extraOpts: []PriorityBoostReconcilerOption{WithWorkloadSelector(batchSelector)},
			check: func(t *testing.T, ctx context.Context, cl client.Client, result ctrl.Result, req types.NamespacedName) {
				var updated kueue.Workload
				if err := cl.Get(ctx, req, &updated); err != nil {
					t.Fatalf("Get: %v", err)
				}
				if updated.Spec.PriorityBoost != nil {
					t.Error("controller-managed boost should be cleared when out of selector")
				}
			},
		},
		"out of selector preserves manually-set boost": {
			wl: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
				Labels(map[string]string{"tier": "interactive"}).
				Condition(metav1.Condition{
					Type:               string(kueue.WorkloadAdmitted),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-60 * time.Minute)),
					Reason:             "Admitted",
				}).
				PriorityBoost(500).
				Obj(),
			extraOpts: []PriorityBoostReconcilerOption{WithWorkloadSelector(batchSelector)},
			check: func(t *testing.T, ctx context.Context, cl client.Client, result ctrl.Result, req types.NamespacedName) {
				var updated kueue.Workload
				if err := cl.Get(ctx, req, &updated); err != nil {
					t.Fatalf("Get: %v", err)
				}
				if got := ptr.Deref(updated.Spec.PriorityBoost, 0); got != 500 {
					t.Errorf("manually-set boost should be preserved, got %d", got)
				}
			},
		},
		"above max workload priority clears controller-managed boost": {
			wl: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
				Condition(metav1.Condition{
					Type:               string(kueue.WorkloadAdmitted),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-60 * time.Minute)),
					Reason:             "Admitted",
				}).
				Priority(500).
				PriorityBoost(-100000).
				Obj(),
			extraOpts: []PriorityBoostReconcilerOption{WithMaxWorkloadPriority(&maxP)},
			check: func(t *testing.T, ctx context.Context, cl client.Client, result ctrl.Result, req types.NamespacedName) {
				var updated kueue.Workload
				if err := cl.Get(ctx, req, &updated); err != nil {
					t.Fatalf("Get: %v", err)
				}
				if updated.Spec.PriorityBoost != nil {
					t.Error("controller-managed boost should be cleared when above maxWorkloadPriority")
				}
			},
		},
		"above max workload priority preserves manually-set boost": {
			wl: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
				Condition(metav1.Condition{
					Type:               string(kueue.WorkloadAdmitted),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-60 * time.Minute)),
					Reason:             "Admitted",
				}).
				Priority(500).
				PriorityBoost(1000).
				Obj(),
			extraOpts: []PriorityBoostReconcilerOption{WithMaxWorkloadPriority(&maxP)},
			check: func(t *testing.T, ctx context.Context, cl client.Client, result ctrl.Result, req types.NamespacedName) {
				var updated kueue.Workload
				if err := cl.Get(ctx, req, &updated); err != nil {
					t.Fatalf("Get: %v", err)
				}
				if got := ptr.Deref(updated.Spec.PriorityBoost, 0); got != 1000 {
					t.Errorf("manually-set boost should be preserved, got %d", got)
				}
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			scheme := newTestScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tc.wl).WithObjects(tc.wl).Build()
			opts := append(append([]PriorityBoostReconcilerOption{}, defaultReconcilerOpts()...), tc.extraOpts...)
			r := NewPriorityBoostReconciler(cl, events.NewFakeRecorder(32), opts...)
			req := types.NamespacedName{Name: tc.wl.Name, Namespace: tc.wl.Namespace}
			result, err := r.Reconcile(ctx, ctrlRequest(req))
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			tc.check(t, ctx, cl, result, req)
		})
	}
}

func TestReconcile_NoPatchWhenAlreadyDesired(t *testing.T) {
	batchSelector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{
		MatchLabels: map[string]string{"tier": "batch"},
	})
	if err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		wl        *kueue.Workload
		extraOpts []PriorityBoostReconcilerOption
	}{
		"within window idempotent": {
			wl: admittedWorkload(time.Now().Add(-2 * time.Minute)).Obj(),
		},
		"post window boost already correct": {
			wl: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
				Condition(metav1.Condition{
					Type:               string(kueue.WorkloadAdmitted),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-60 * time.Minute)),
					Reason:             "Admitted",
				}).
				PriorityBoost(-100000).
				Obj(),
		},
		"out of selector no boost no patch": {
			wl: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
				Labels(map[string]string{"tier": "interactive"}).
				Condition(metav1.Condition{
					Type:               string(kueue.WorkloadAdmitted),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-60 * time.Minute)),
					Reason:             "Admitted",
				}).
				Obj(),
			extraOpts: []PriorityBoostReconcilerOption{WithWorkloadSelector(batchSelector)},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			scheme := newTestScheme(t)
			base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tc.wl).WithObjects(tc.wl).Build()
			patchCalled := false
			cl := interceptor.NewClient(base, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patchCalled = true
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			opts := append(append([]PriorityBoostReconcilerOption{}, defaultReconcilerOpts()...), tc.extraOpts...)
			r := NewPriorityBoostReconciler(cl, events.NewFakeRecorder(32), opts...)
			req := types.NamespacedName{Name: tc.wl.Name, Namespace: tc.wl.Namespace}
			if _, err := r.Reconcile(ctx, ctrlRequest(req)); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if patchCalled {
				t.Error("unexpected Patch call")
			}
		})
	}
}

func TestReconcile_ConflictThenSuccess(t *testing.T) {
	const manualBoost int32 = 500
	now := time.Now()
	batch := map[string]string{"tier": "batch"}
	expired := now.Add(-2 * defaultTimeWindow)
	cases := map[string]struct {
		wl           *kueue.Workload
		manualUpdate bool
		wantBoost    int32
	}{
		"transient conflict": {
			wl:        admittedWorkload(expired).Labels(batch).Obj(),
			wantBoost: -defaultNegativeBoost,
		},
		"manual update while setting a boost": {
			wl:           admittedWorkload(expired).Labels(batch).Obj(),
			manualUpdate: true,
			wantBoost:    manualBoost,
		},
		"manual update while clearing a boost inside the time-sharing window": {
			wl:           admittedWorkload(now.Add(-defaultTimeWindow / 2)).Labels(batch).PriorityBoost(-defaultNegativeBoost).Obj(),
			manualUpdate: true,
			wantBoost:    manualBoost,
		},
		"manual update while clearing a boost outside the selector": {
			wl:           admittedWorkload(now).Label("tier", "interactive").PriorityBoost(-defaultNegativeBoost).Obj(),
			manualUpdate: true,
			wantBoost:    manualBoost,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			key := client.ObjectKeyFromObject(tc.wl)
			base := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithStatusSubresource(tc.wl).WithObjects(tc.wl).Build()
			firstPatch := true
			cl := interceptor.NewClient(base, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if firstPatch {
						firstPatch = false
						if !tc.manualUpdate {
							return apierrors.NewConflict(schema.GroupResource{Group: "kueue.x-k8s.io", Resource: "workloads"}, obj.GetName(), nil)
						}
						var current kueue.Workload
						if err := c.Get(ctx, key, &current); err != nil {
							return err
						}
						current.Labels["tier"] = "interactive"
						current.Spec.PriorityBoost = new(manualBoost)
						if err := c.Update(ctx, &current); err != nil {
							return err
						}
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			recorder := events.NewFakeRecorder(4)
			opts := append(defaultReconcilerOpts(), WithWorkloadSelector(labels.SelectorFromSet(batch)))
			r := NewPriorityBoostReconciler(cl, recorder, opts...)
			req := ctrlRequest(key)
			if _, err := r.Reconcile(ctx, req); !apierrors.IsConflict(err) {
				t.Fatalf("first reconcile returned %v, want conflict", err)
			}
			select {
			case event := <-recorder.Events:
				t.Errorf("unexpected event after conflict: %s", event)
			default:
			}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("second reconcile: %v", err)
			}
			var updated kueue.Workload
			if err := base.Get(ctx, key, &updated); err != nil {
				t.Fatal(err)
			}
			if got := ptr.Deref(updated.Spec.PriorityBoost, 0); got != tc.wantBoost {
				t.Errorf("priorityBoost = %d, want %d", got, tc.wantBoost)
			}
			if tc.manualUpdate {
				select {
				case event := <-recorder.Events:
					t.Errorf("unexpected event for preserved manual boost: %s", event)
				default:
				}
			}
		})
	}
}

func TestShouldEnqueueWorkload(t *testing.T) {
	sel, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{
		MatchLabels: map[string]string{"tier": "batch"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &PriorityBoostReconciler{workloadSelector: sel}

	cases := map[string]struct {
		wl   *kueue.Workload
		want bool
	}{
		"out of selector no boost": {
			wl: utiltestingapi.MakeWorkload("b", testWorkloadNS).
				Label("tier", "interactive").
				Obj(),
			want: false,
		},
		"out of selector with boost": {
			wl: utiltestingapi.MakeWorkload("b", testWorkloadNS).
				Label("tier", "interactive").
				PriorityBoost(-100000).
				Obj(),
			want: true,
		},
		"in selector": {
			wl: utiltestingapi.MakeWorkload("c", testWorkloadNS).
				Label("tier", "batch").
				Obj(),
			want: true,
		},
		"deleting": {
			wl: utiltestingapi.MakeWorkload("c", testWorkloadNS).
				Label("tier", "batch").
				DeletionTimestamp(time.Now()).
				Obj(),
			want: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := r.shouldEnqueueWorkload(tc.wl); got != tc.want {
				t.Errorf("shouldEnqueueWorkload()=%v want %v", got, tc.want)
			}
		})
	}
}

func ctrlRequest(name types.NamespacedName) ctrl.Request {
	return ctrl.Request{NamespacedName: name}
}

func TestReconcileYieldTime(t *testing.T) {
	requeuedAt := time.Now().Add(-time.Minute).Truncate(time.Second)
	previousYieldTime := requeuedAt.Add(-time.Hour)
	errTest := errors.New("test error")
	boostClearedEvent := "Normal PriorityBoostCleared Cleared spec.priorityBoost (workload not in scope, not admitted, or feature disabled)"
	yieldTimeSetEvent := "Normal YieldTimeSet Set spec.yieldTime=" + requeuedAt.UTC().Format(time.RFC3339) + " after the workload yielded its turn"
	batchSelector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{
		MatchLabels: map[string]string{"tier": "batch"},
	})
	if err != nil {
		t.Fatal(err)
	}

	preemptedWorkload := utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadQuotaReserved,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.NewTime(requeuedAt),
			Reason:             "Pending",
		}).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadAdmitted,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.NewTime(requeuedAt),
			Reason:             "NoReservation",
		}).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadEvicted,
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(requeuedAt),
			Reason:             kueue.WorkloadEvictedByPreemption,
		})

	cases := map[string]struct {
		ordering   config.TimeSharingOrdering
		extraOpts  []PriorityBoostReconcilerOption
		wl         *kueue.Workload
		patchErr   error
		wantSpec   kueue.WorkloadSpec
		wantEvents []string
		wantErr    error
	}{
		"RoundRobin uses the time when QuotaReserved became False, not the eviction time": {
			ordering: config.RoundRobin,
			wl: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
				PriorityBoost(-defaultNegativeBoost).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadEvicted,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(requeuedAt.Add(-30 * time.Second)),
					Reason:             kueue.WorkloadEvictedByPreemption,
				}).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadAdmitted,
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.NewTime(requeuedAt.Add(-20 * time.Second)),
					Reason:             "NoReservation",
				}).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadQuotaReserved,
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.NewTime(requeuedAt),
					Reason:             "Pending",
				}).
				Obj(),
			wantSpec:   utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).YieldTime(requeuedAt).Obj().Spec,
			wantEvents: []string{boostClearedEvent, yieldTimeSetEvent},
		},
		"RoundRobin does not record the YieldTimeSet event when the patch fails": {
			ordering: config.RoundRobin,
			wl:       preemptedWorkload.Clone().PriorityBoost(-defaultNegativeBoost).YieldTime(previousYieldTime).Obj(),
			patchErr: errTest,
			wantSpec: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).PriorityBoost(-defaultNegativeBoost).YieldTime(previousYieldTime).Obj().Spec,
			wantErr:  errTest,
		},
		"DefaultOrder does not set the yield time": {
			ordering:   config.DefaultOrder,
			wl:         preemptedWorkload.Clone().PriorityBoost(-defaultNegativeBoost).Obj(),
			wantSpec:   utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).Obj().Spec,
			wantEvents: []string{boostClearedEvent},
		},
		"RoundRobin keeps the yield time of a workload preempted during its interval": {
			ordering: config.RoundRobin,
			wl:       preemptedWorkload.Clone().YieldTime(previousYieldTime).Obj(),
			wantSpec: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).YieldTime(previousYieldTime).Obj().Spec,
		},
		"RoundRobin keeps the yield time when Kueue reserved quota again first": {
			ordering: config.RoundRobin,
			wl: utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).
				PriorityBoost(-defaultNegativeBoost).
				YieldTime(previousYieldTime).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadQuotaReserved,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(requeuedAt),
					Reason:             "QuotaReserved",
				}).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadEvicted,
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.NewTime(requeuedAt),
					Reason:             "QuotaReserved",
				}).
				Obj(),
			wantSpec:   utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).YieldTime(previousYieldTime).Obj().Spec,
			wantEvents: []string{boostClearedEvent},
		},
		"RoundRobin does not set the yield time for an eviction other than preemption": {
			ordering: config.RoundRobin,
			wl: preemptedWorkload.Clone().
				PriorityBoost(-defaultNegativeBoost).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadEvicted,
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.NewTime(requeuedAt),
					Reason:             kueue.WorkloadEvictedByPodsReadyTimeout,
				}).
				Obj(),
			wantSpec:   utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).Obj().Spec,
			wantEvents: []string{boostClearedEvent},
		},
		"RoundRobin does not set the yield time when removing a positive boost": {
			ordering:   config.RoundRobin,
			wl:         preemptedWorkload.Clone().PriorityBoost(500).Obj(),
			wantSpec:   utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).Obj().Spec,
			wantEvents: []string{boostClearedEvent},
		},
		"RoundRobin keeps the yield time when clearing the negative boost of an out-of-selector workload": {
			ordering:  config.RoundRobin,
			extraOpts: []PriorityBoostReconcilerOption{WithWorkloadSelector(batchSelector)},
			wl: preemptedWorkload.Clone().
				Labels(map[string]string{"tier": "interactive"}).
				PriorityBoost(-defaultNegativeBoost).
				YieldTime(previousYieldTime).
				Obj(),
			wantSpec:   utiltestingapi.MakeWorkload(testWorkloadName, testWorkloadNS).YieldTime(previousYieldTime).Obj().Spec,
			wantEvents: []string{boostClearedEvent},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			scheme := newTestScheme(t)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tc.wl).WithObjects(tc.wl).Build()
			if tc.patchErr != nil {
				cl = interceptor.NewClient(cl, interceptor.Funcs{
					Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
						return tc.patchErr
					},
				})
			}
			recorder := events.NewFakeRecorder(32)
			opts := append(append(defaultReconcilerOpts(), WithOrdering(tc.ordering)), tc.extraOpts...)
			r := NewPriorityBoostReconciler(cl, recorder, opts...)
			req := types.NamespacedName{Name: tc.wl.Name, Namespace: tc.wl.Namespace}
			_, gotErr := r.Reconcile(ctx, ctrlRequest(req))
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}

			var updated kueue.Workload
			if err := cl.Get(ctx, req, &updated); err != nil {
				t.Fatalf("Get: %v", err)
			}
			if diff := cmp.Diff(tc.wantSpec, updated.Spec, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected spec (-want,+got):\n%s", diff)
			}

			var gotEvents []string
			for len(recorder.Events) > 0 {
				gotEvents = append(gotEvents, <-recorder.Events)
			}
			if diff := cmp.Diff(tc.wantEvents, gotEvents); diff != "" {
				t.Errorf("Unexpected events (-want,+got):\n%s", diff)
			}
		})
	}
}
