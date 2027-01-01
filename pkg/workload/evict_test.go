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

package workload

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestIsEvictedByDeactivation(t *testing.T) {
	cases := map[string]struct {
		workload *kueue.Workload
		want     bool
	}{
		"evicted condition doesn't exist": {
			workload: utiltestingapi.MakeWorkload("test", "test").Obj(),
		},
		"evicted condition with false status": {
			workload: utiltestingapi.MakeWorkload("test", "test").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Reason: kueue.WorkloadDeactivated,
					Status: metav1.ConditionFalse,
				}).
				Obj(),
		},
		"evicted condition with PodsReadyTimeout reason": {
			workload: utiltestingapi.MakeWorkload("test", "test").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Reason: kueue.WorkloadEvictedByPodsReadyTimeout,
					Status: metav1.ConditionTrue,
				}).
				Obj(),
		},
		"evicted condition with Deactivated reason": {
			workload: utiltestingapi.MakeWorkload("test", "test").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Reason: kueue.WorkloadDeactivated,
					Status: metav1.ConditionTrue,
				}).
				Obj(),
			want: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := IsEvictedByDeactivation(tc.workload)
			if tc.want != got {
				t.Errorf("Unexpected result from IsEvictedByDeactivation\nwant:%v\ngot:%v\n", tc.want, got)
			}
		})
	}
}

func TestIsEvictedByPodsReadyTimeout(t *testing.T) {
	cases := map[string]struct {
		workload             *kueue.Workload
		wantEvictedByTimeout bool
		wantCondition        *metav1.Condition
	}{
		"evicted condition doesn't exist": {
			workload: utiltestingapi.MakeWorkload("test", "test").Obj(),
		},
		"evicted condition with false status": {
			workload: utiltestingapi.MakeWorkload("test", "test").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Reason: kueue.WorkloadEvictedByPodsReadyTimeout,
					Status: metav1.ConditionFalse,
				}).
				Obj(),
		},
		"evicted condition with Preempted reason": {
			workload: utiltestingapi.MakeWorkload("test", "test").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Reason: kueue.WorkloadEvictedByPreemption,
					Status: metav1.ConditionTrue,
				}).
				Obj(),
		},
		"evicted condition with PodsReadyTimeout reason": {
			workload: utiltestingapi.MakeWorkload("test", "test").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadEvicted,
					Reason: kueue.WorkloadEvictedByPodsReadyTimeout,
					Status: metav1.ConditionTrue,
				}).
				Obj(),
			wantEvictedByTimeout: true,
			wantCondition: &metav1.Condition{
				Type:   kueue.WorkloadEvicted,
				Reason: kueue.WorkloadEvictedByPodsReadyTimeout,
				Status: metav1.ConditionTrue,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotCondition, gotEvictedByTimeout := IsEvictedByPodsReadyTimeout(tc.workload)
			if tc.wantEvictedByTimeout != gotEvictedByTimeout {
				t.Errorf("Unexpected evictedByTimeout from IsEvictedByPodsReadyTimeout\nwant:%v\ngot:%v\n",
					tc.wantEvictedByTimeout, gotEvictedByTimeout)
			}
			if diff := cmp.Diff(tc.wantCondition, gotCondition,
				cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime")); len(diff) != 0 {
				t.Errorf("Unexpected condition from IsEvictedByPodsReadyTimeout: (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestEvict(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	cases := map[string]struct {
		// releaseQuota releases the quota reservation, instead of changing another
		// condition, before the first status patch fails with a conflict.
		releaseQuota bool
		wantEvicted  bool
	}{
		"conflict retry while the quota is reserved": {
			wantEvicted: true,
		},
		"conflict retry after the quota was released": {
			releaseQuota: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, true)
			ctx, _ := utiltesting.ContextWithLog(t)
			metrics.ClearClusterQueueMetrics("cq")
			wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).Obj()
			var patches int
			cl := utiltesting.NewClientBuilder().
				WithObjects(wl).
				WithStatusSubresource(wl).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						patches++
						if patches > 1 {
							return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
						}
						var stored kueue.Workload
						if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &stored); err != nil {
							return err
						}
						if tc.releaseQuota {
							stored.Status.Admission = nil
							apimeta.SetStatusCondition(&stored.Status.Conditions, metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: "Pending"})
						} else {
							apimeta.SetStatusCondition(&stored.Status.Conditions, metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse, Reason: "PodsReady"})
						}
						if err := c.Status().Update(ctx, &stored); err != nil {
							return err
						}
						return apierrors.NewConflict(kueue.Resource("workloads"), stored.Name, errors.New("the object has been modified"))
					},
				}).
				Build()

			recorder := &utiltesting.EventRecorder{}
			if err := Evict(ctx, cl, recorder, wl, kueue.WorkloadEvictedByPreemption, "Preempted", "", testingclock.NewFakeClock(now), nil, nil, nil, WithEvictRetryOnConflict()); err != nil {
				t.Fatalf("Evict() error = %v", err)
			}
			var stored kueue.Workload
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), &stored); err != nil {
				t.Fatalf("Failed to get the Workload: %v", err)
			}
			if got := IsEvicted(&stored); got != tc.wantEvicted {
				t.Errorf("Workload evicted = %v, want %v", got, tc.wantEvicted)
			}
			wantReports := 0
			if tc.wantEvicted {
				wantReports = 1
			}
			got := testingmetrics.CollectFilteredGaugeVec(metrics.EvictedWorkloadsTotal, map[string]string{"cluster_queue": "cq"})
			if len(got) != wantReports {
				t.Errorf("ClusterQueue evicted workloads series = %v, want %d", got, wantReports)
			} else if wantReports == 1 && got[0].Value != 1 {
				t.Errorf("ClusterQueue evicted workloads value = %v, want 1", got[0].Value)
			}
			if got := len(recorder.RecordedEvents); got != wantReports {
				t.Errorf("Recorded %d events, want %d: %v", got, wantReports, recorder.RecordedEvents)
			}
		})
	}
}

func TestEvictEventFormatting(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	cases := map[string]struct {
		message string
	}{
		"message with a format verb": {
			message: "At least one admission check is false: failure: %s",
		},
		"message with a trailing percent sign": {
			message: "At least one admission check is false: usage: 100%",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).Obj()
			cl := utiltesting.NewClientBuilder().WithObjects(wl).WithStatusSubresource(wl).Build()
			recorder := &utiltesting.EventRecorder{}
			if err := Evict(ctx, cl, recorder, wl, kueue.WorkloadEvictedByAdmissionCheck, tc.message, "", testingclock.NewFakeClock(now), nil, nil, nil); err != nil {
				t.Fatalf("Evict() error = %v", err)
			}
			want := []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("ns", "wl", "EvictedDueToAdmissionCheck", corev1.EventTypeNormal).Message(tc.message).Obj(),
			}
			if diff := cmp.Diff(want, recorder.RecordedEvents); diff != "" {
				t.Errorf("events (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestIsRequeuedOnEviction(t *testing.T) {
	cases := map[string]struct {
		reason string
		want   bool
	}{
		"preemption": {
			reason: kueue.WorkloadEvictedByPreemption,
			want:   true,
		},
		"node failures": {
			reason: kueue.WorkloadEvictedDueToNodeFailures,
			want:   true,
		},
		"admission check": {
			reason: kueue.WorkloadEvictedByAdmissionCheck,
			want:   false,
		},
		"deactivated": {
			reason: kueue.WorkloadDeactivated,
			want:   false,
		},
		"pods ready timeout": {
			reason: kueue.WorkloadEvictedByPodsReadyTimeout,
			want:   false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := IsRequeuedOnEviction(tc.reason); got != tc.want {
				t.Errorf("IsRequeuedOnEviction(%q) = %t, want %t", tc.reason, got, tc.want)
			}
		})
	}
}

func TestReleaseQuotaAfterEviction(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	cases := map[string]struct {
		featureGates            map[featuregate.Feature]bool
		evCond                  metav1.Condition
		requeued                bool
		wantRequeued            metav1.ConditionStatus
		wantQuotaReservedReason string
	}{
		"requeued true on preemption": {
			evCond: metav1.Condition{
				Type:    kueue.WorkloadEvicted,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadEvictedByPreemption,
				Message: "Preempted",
			},
			requeued:                true,
			wantRequeued:            metav1.ConditionTrue,
			wantQuotaReservedReason: kueue.WorkloadQuotaReservedReasonPendingEvaluation,
		},
		"requeued false on admission check retry": {
			evCond: metav1.Condition{
				Type:    kueue.WorkloadEvicted,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadEvictedByAdmissionCheck,
				Message: "Retrying check",
			},
			requeued:                false,
			wantRequeued:            metav1.ConditionFalse,
			wantQuotaReservedReason: kueue.WorkloadQuotaReservedReasonPendingEvaluation,
		},
		"observability disabled falls back to Pending reason": {
			featureGates: map[featuregate.Feature]bool{
				features.UnadmittedWorkloadsObservability: false,
			},
			evCond: metav1.Condition{
				Type:    kueue.WorkloadEvicted,
				Status:  metav1.ConditionTrue,
				Reason:  kueue.WorkloadEvictedByAdmissionCheck,
				Message: "Retrying check",
			},
			requeued:                false,
			wantRequeued:            metav1.ConditionFalse,
			wantQuotaReservedReason: kueue.WorkloadPending, //nolint:staticcheck // SA1019: fallback when gate is disabled
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			wl := utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Condition(tc.evCond).
				Obj()

			changed := ReleaseQuotaAfterEviction(wl, &tc.evCond, tc.requeued, now)
			if !changed {
				t.Fatal("expected ReleaseQuotaAfterEviction to report a change")
			}
			if wl.Status.Admission != nil {
				t.Errorf("expected Status.Admission to be nil, got %+v", wl.Status.Admission)
			}
			if HasQuotaReservation(wl) {
				t.Errorf("expected QuotaReserved to be False")
			}
			qrCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
			if qrCond == nil {
				t.Fatal("expected WorkloadQuotaReserved condition to be set")
			}
			if qrCond.Reason != tc.wantQuotaReservedReason || qrCond.Message != tc.evCond.Message {
				t.Errorf("unexpected QuotaReserved condition: got %+v, want reason=%q message=%q",
					qrCond, tc.wantQuotaReservedReason, tc.evCond.Message)
			}
			if IsAdmitted(wl) {
				t.Errorf("expected Admitted to be False")
			}
			reqCond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadRequeued)
			if reqCond == nil {
				t.Fatal("expected WorkloadRequeued condition to be set")
			}
			if reqCond.Status != tc.wantRequeued || reqCond.Reason != tc.evCond.Reason || reqCond.Message != tc.evCond.Message {
				t.Errorf("unexpected Requeued condition: got %+v, want status=%s reason=%q message=%q",
					reqCond, tc.wantRequeued, tc.evCond.Reason, tc.evCond.Message)
			}
		})
	}
}

func TestEvictionPendingLatency(t *testing.T) {
	evictTime := time.Date(2024, 3, 15, 12, 0, 0, 0, time.UTC)
	metricNow := evictTime.Add(30 * time.Second)

	evictedByPreemption := metav1.Condition{
		Type:               kueue.WorkloadEvicted,
		Status:             metav1.ConditionTrue,
		Reason:             kueue.WorkloadEvictedByPreemption,
		LastTransitionTime: metav1.NewTime(evictTime),
	}
	otherEvicted := metav1.Condition{
		Type:               kueue.WorkloadEvicted,
		Status:             metav1.ConditionTrue,
		Reason:             kueue.WorkloadEvictedByPodsReadyTimeout,
		LastTransitionTime: metav1.NewTime(evictTime),
	}
	evictedByAdmissionCheck := metav1.Condition{
		Type:               kueue.WorkloadEvicted,
		Status:             metav1.ConditionTrue,
		Reason:             kueue.WorkloadEvictedByAdmissionCheck,
		LastTransitionTime: metav1.NewTime(evictTime),
	}
	admittedTrue := metav1.Condition{
		Type:               kueue.WorkloadAdmitted,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(evictTime),
	}
	quotaReservedTrue := metav1.Condition{
		Type:               kueue.WorkloadQuotaReserved,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(evictTime),
	}

	cases := map[string]struct {
		oldWl       *kueue.Workload
		newWl       *kueue.Workload
		now         time.Time
		wantOK      bool
		wantCQ      kueue.ClusterQueueReference
		wantReason  string
		wantLatency time.Duration
	}{
		"nil old workload": {
			oldWl:  nil,
			newWl:  &kueue.Workload{Status: kueue.WorkloadStatus{Conditions: []metav1.Condition{evictedByPreemption}}},
			now:    metricNow,
			wantOK: false,
		},
		"admitted to pending due to preemption eviction (cq from old admission)": {
			oldWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission:  &kueue.Admission{ClusterQueue: "cq-a"},
					Conditions: []metav1.Condition{admittedTrue},
				},
			},
			newWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{evictedByPreemption},
				},
			},
			now:         metricNow,
			wantOK:      true,
			wantCQ:      "cq-a",
			wantReason:  kueue.WorkloadEvictedByPreemption,
			wantLatency: 30 * time.Second,
		},
		"quota reserved to pending due to preemption eviction": {
			oldWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission:  &kueue.Admission{ClusterQueue: "cq-b"},
					Conditions: []metav1.Condition{quotaReservedTrue},
				},
			},
			newWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{evictedByPreemption},
				},
			},
			now:         metricNow,
			wantOK:      true,
			wantCQ:      "cq-b",
			wantReason:  kueue.WorkloadEvictedByPreemption,
			wantLatency: 30 * time.Second,
		},
		"admitted to pending due to PodsReadyTimeout eviction": {
			oldWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission:  &kueue.Admission{ClusterQueue: "cq-a"},
					Conditions: []metav1.Condition{admittedTrue},
				},
			},
			newWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{otherEvicted},
				},
			},
			now:         metricNow,
			wantOK:      true,
			wantCQ:      "cq-a",
			wantReason:  kueue.WorkloadEvictedByPodsReadyTimeout,
			wantLatency: 30 * time.Second,
		},
		"admitted to pending due to AdmissionCheck eviction": {
			oldWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission:  &kueue.Admission{ClusterQueue: "cq-a"},
					Conditions: []metav1.Condition{admittedTrue},
				},
			},
			newWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{evictedByAdmissionCheck},
				},
			},
			now:         metricNow,
			wantOK:      true,
			wantCQ:      "cq-a",
			wantReason:  kueue.WorkloadEvictedByAdmissionCheck,
			wantLatency: 30 * time.Second,
		},
		"skip when old admission missing (no cluster queue for metric)": {
			oldWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{},
			},
			newWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{evictedByPreemption},
				},
			},
			now:    metricNow,
			wantOK: false,
		},
		"skip when cluster queue empty string": {
			oldWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission:  &kueue.Admission{ClusterQueue: ""},
					Conditions: []metav1.Condition{admittedTrue},
				},
			},
			newWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{evictedByPreemption},
				},
			},
			now:    metricNow,
			wantOK: false,
		},
		"skip when new status not pending (still admitted)": {
			oldWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission:  &kueue.Admission{ClusterQueue: "cq-a"},
					Conditions: []metav1.Condition{admittedTrue},
				},
			},
			newWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission:  &kueue.Admission{ClusterQueue: "cq-a"},
					Conditions: []metav1.Condition{admittedTrue, evictedByPreemption},
				},
			},
			now:    metricNow,
			wantOK: false,
		},
		"skip when previous status already pending": {
			oldWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{evictedByPreemption},
				},
			},
			newWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{evictedByPreemption},
				},
			},
			now:    metricNow,
			wantOK: false,
		},
		"skip missing eviction condition": {
			oldWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission:  &kueue.Admission{ClusterQueue: "cq-a"},
					Conditions: []metav1.Condition{admittedTrue},
				},
			},
			newWl:  &kueue.Workload{Status: kueue.WorkloadStatus{}},
			now:    metricNow,
			wantOK: false,
		},
		"skip eviction condition not true": {
			oldWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Admission:  &kueue.Admission{ClusterQueue: "cq-a"},
					Conditions: []metav1.Condition{admittedTrue},
				},
			},
			newWl: &kueue.Workload{
				Status: kueue.WorkloadStatus{
					Conditions: []metav1.Condition{
						{
							Type:               kueue.WorkloadEvicted,
							Status:             metav1.ConditionFalse,
							Reason:             kueue.WorkloadEvictedByPreemption,
							LastTransitionTime: metav1.NewTime(evictTime),
						},
					},
				},
			},
			now:    metricNow,
			wantOK: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotCQ, gotReason, gotLatency, gotOK := EvictionPendingLatency(tc.oldWl, tc.newWl, tc.now)
			if gotOK != tc.wantOK {
				t.Fatalf("ok: got %v want %v (cq=%q reason=%q latency=%v)", gotOK, tc.wantOK, gotCQ, gotReason, gotLatency)
			}
			if !tc.wantOK {
				return
			}
			if gotCQ != tc.wantCQ {
				t.Errorf("cluster queue: got %q want %q", gotCQ, tc.wantCQ)
			}
			if gotReason != tc.wantReason {
				t.Errorf("reason: got %q want %q", gotReason, tc.wantReason)
			}
			if gotLatency != tc.wantLatency {
				t.Errorf("latency: got %v want %v", gotLatency, tc.wantLatency)
			}
		})
	}
}

func TestEvictLocalQueueMetrics(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	lq := metrics.LocalQueueReference{Name: "lq", Namespace: "ns"}
	lqB := metrics.LocalQueueReference{Name: "lq-b", Namespace: "ns"}
	cases := map[string]struct {
		recordLocalQueueMetrics  bool
		deleteDuringStatusUpdate bool
		// storedQueue, when set, is where the stored Workload is pending, after it lost
		// its quota and moved since the caller read it.
		storedQueue   kueue.LocalQueueName
		evictOptions  []EvictOption
		wantLQSeries  int
		wantLQBSeries int
	}{
		"without LocalQueue metrics": {},
		"with LocalQueue metrics": {
			recordLocalQueueMetrics: true,
			wantLQSeries:            1,
		},
		"LocalQueue deleted during the status update": {
			recordLocalQueueMetrics:  true,
			deleteDuringStatusUpdate: true,
		},
		"Workload moved to another LocalQueue before a loose status write": {
			recordLocalQueueMetrics: true,
			storedQueue:             "lq-b",
			evictOptions:            []EvictOption{WithEvictLooseOnApply()},
			wantLQBSeries:           1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			clearMetrics := func() {
				metrics.ClearClusterQueueMetrics("cq")
				metrics.ClearLocalQueueMetrics(lq)
				metrics.ClearLocalQueueMetrics(lqB)
			}
			clearMetrics()
			t.Cleanup(clearMetrics)
			var lqDeleted bool
			var recordLocalQueueMetrics func(logr.Logger, *kueue.Workload, func())
			if tc.recordLocalQueueMetrics {
				// Like the scheduler cache, which records nothing for a deleted LocalQueue.
				recordLocalQueueMetrics = func(_ logr.Logger, _ *kueue.Workload, record func()) {
					if !lqDeleted {
						record()
					}
				}
			}
			wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).Obj()
			stored := wl
			if tc.storedQueue != "" {
				stored = utiltestingapi.MakeWorkload("wl", "ns").Queue(tc.storedQueue).Obj()
			}
			cl := utiltesting.NewClientBuilder().
				WithObjects(stored).
				WithStatusSubresource(stored).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						if got := testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueEvictedWorkloadsTotal, map[string]string{"namespace": "ns"}); len(got) != 0 {
							t.Errorf("LocalQueue evicted workloads series before the status update = %v, want none", got)
						}
						lqDeleted = tc.deleteDuringStatusUpdate
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
					},
				}).
				Build()

			if err := Evict(
				ctx, cl, &utiltesting.EventRecorder{}, wl, kueue.WorkloadEvictedByPreemption, "Preempted", "",
				testingclock.NewFakeClock(now), recordLocalQueueMetrics, nil, nil, tc.evictOptions...,
			); err != nil {
				t.Fatalf("Evict() error = %v", err)
			}
			if got := testingmetrics.CollectFilteredGaugeVec(metrics.EvictedWorkloadsTotal, map[string]string{"cluster_queue": "cq"}); len(got) != 1 {
				t.Errorf("ClusterQueue evicted workloads series = %v, want 1", got)
			}
			if got := testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueEvictedWorkloadsTotal, map[string]string{"name": "lq", "namespace": "ns"}); len(got) != tc.wantLQSeries {
				t.Errorf("LocalQueue lq evicted workloads series = %v, want %d", got, tc.wantLQSeries)
			}
			if got := testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueEvictedWorkloadsTotal, map[string]string{"name": "lq-b", "namespace": "ns"}); len(got) != tc.wantLQBSeries {
				t.Errorf("LocalQueue lq-b evicted workloads series = %v, want %d", got, tc.wantLQBSeries)
			}
		})
	}
}
