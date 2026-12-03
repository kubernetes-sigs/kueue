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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestFinish(t *testing.T) {
	const (
		baseReason  = "TestReason"
		baseMessage = "Test Message"
	)

	now := time.Now().Truncate(time.Second)

	baseWl := utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).ResourceVersion("1").
		Request(corev1.ResourceCPU, "1").
		Condition(metav1.Condition{Type: kueue.WorkloadPodsScheduled, Status: metav1.ConditionTrue, Reason: kueue.WorkloadAllRequiredPodsScheduled, LastTransitionTime: metav1.NewTime(now.Add(-time.Minute))}).
		Condition(metav1.Condition{Type: kueue.WorkloadPodsReady, Status: metav1.ConditionTrue, Reason: kueue.WorkloadStarted, LastTransitionTime: metav1.NewTime(now.Add(-time.Minute))})

	type args struct {
		wl       *kueue.Workload
		reason   string
		message  string
		patchErr error
	}

	type want struct {
		wl  *kueue.Workload
		err error
	}

	tests := map[string]struct {
		args args
		want want
	}{
		"finish workload": {
			args: args{
				wl:      baseWl.DeepCopy(),
				reason:  baseReason,
				message: baseMessage,
			},
			want: want{
				wl: baseWl.Clone().
					ResourceVersion("2").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadFinished,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
						Reason:             baseReason,
						Message:            baseMessage,
					}).
					Obj(),
			},
		},
		"already finished workload": {
			args: args{
				wl:      baseWl.Clone().FinishedAt(now).Obj(),
				reason:  "OtherReason",
				message: "Other Message",
			},
			want: want{
				wl: baseWl.Clone().FinishedAt(now).Obj(),
			},
		},
		"error on finish": {
			args: args{
				wl:       baseWl.DeepCopy(),
				reason:   baseReason,
				message:  baseMessage,
				patchErr: errTest,
			},
			want: want{
				wl:  baseWl.DeepCopy(),
				err: errTest,
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			cl := utiltesting.NewClientBuilder().
				WithObjects(tc.args.wl).
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						if tc.args.patchErr != nil {
							return tc.args.patchErr
						}
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
					},
				}).
				Build()

			fakeClock := testingclock.NewFakeClock(now)

			gotErr := Finish(ctx, cl, tc.args.wl, tc.args.reason, tc.args.message, fakeClock)
			if diff := cmp.Diff(tc.want.err, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}

			updatedWl := &kueue.Workload{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(tc.args.wl), updatedWl); err != nil {
				t.Fatalf("Failed obtaining updated object: %v", err)
			}

			if diff := cmp.Diff(tc.want.wl, updatedWl, cmpopts.SortSlices(func(a, b metav1.Condition) bool {
				return a.Type < b.Type
			})); diff != "" {
				t.Errorf("Unexpected workload (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestTotalExecutionTime(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()

	cases := map[string]struct {
		wl   *kueue.Workload
		want *time.Duration
	}{
		"admitted and finished": {
			wl: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(admission, now).
				AdmittedAt(true, now).
				FinishedAt(now.Add(10 * time.Second)).
				Obj(),
			want: new(10 * time.Second),
		},
		"not admitted": {
			wl: utiltestingapi.MakeWorkload("wl", "ns").Obj(),
		},
		"admitted but not finished": {
			wl: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(admission, now).
				AdmittedAt(true, now).
				Obj(),
		},
		"admitted false": {
			wl: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(admission, now).
				AdmittedAt(false, now).
				FinishedAt(now.Add(10 * time.Second)).
				Obj(),
		},
		"finished condition false": {
			wl: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(admission, now).
				AdmittedAt(true, now).
				Condition(metav1.Condition{
					Type:               kueue.WorkloadFinished,
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.NewTime(now.Add(10 * time.Second)),
					Reason:             "ByTest",
				}).
				Obj(),
		},
		"with accumulated past execution time": {
			wl: utiltestingapi.MakeWorkload("wl", "ns").
				ReserveQuotaAt(admission, now).
				AdmittedAt(true, now).
				FinishedAt(now.Add(5 * time.Second)).
				PastAdmittedTime(30).
				Obj(),
			want: new(35 * time.Second),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := TotalExecutionTime(tc.wl)
			if tc.want == nil {
				if got != nil {
					t.Errorf("TotalExecutionTime() = %v, want nil", *got)
				}
			} else {
				if got == nil {
					t.Fatalf("TotalExecutionTime() = nil, want %v", *tc.want)
				}
				if *got != *tc.want {
					t.Errorf("TotalExecutionTime() = %v, want %v", *got, *tc.want)
				}
			}
		})
	}
}
