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

package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestReconcileNodeFailureRecovery(t *testing.T) {
	const (
		recoveryTimeout = 90 * time.Second
		grace           = 10 * time.Second
	)
	now := time.Now().Truncate(time.Second)
	for name, tc := range map[string]struct {
		elapsed          time.Duration
		gateOff          bool
		staleObservation bool
		noObservation    bool
		noPod            bool
		listError        bool
		listDelay        time.Duration
		getDelay         time.Duration
		wantDiscovery    bool
		wantConfirmation bool
		wantRequeue      time.Duration
		wantEviction     string
	}{
		"confirmed failure triggers early eviction": {
			elapsed: 20 * time.Second, wantDiscovery: true, wantConfirmation: true,
			wantEviction: kueue.WorkloadEvictedDueToNodeFailures,
		},
		"grace period allows ordinary recovery": {
			elapsed: 4 * time.Second, wantRequeue: 6 * time.Second,
		},
		"stale observation waits for quota": {
			elapsed: 20 * time.Second, staleObservation: true, wantDiscovery: true, wantConfirmation: true,
			wantRequeue: 5 * time.Second,
		},
		"no effective quota observation waits": {
			elapsed: 20 * time.Second, noObservation: true, wantRequeue: 5 * time.Second,
		},
		"ordinary timeout remains available": {
			elapsed: recoveryTimeout, staleObservation: true, wantEviction: kueue.WorkloadEvictedByPodsReadyTimeout,
		},
		"disabled gate waits for ordinary timeout": {
			elapsed: 20 * time.Second, gateOff: true, wantRequeue: 70 * time.Second,
		},
		"disabled gate preserves ordinary eviction": {
			elapsed: recoveryTimeout, gateOff: true, wantEviction: kueue.WorkloadEvictedByPodsReadyTimeout,
		},
		"slow failed list cannot extend deadline": {
			elapsed: 89 * time.Second, listError: true, listDelay: 2 * time.Second, wantDiscovery: true,
			wantRequeue: time.Nanosecond,
		},
		"slow empty list recomputes remaining time": {
			elapsed: 88 * time.Second, noPod: true, listDelay: time.Second, wantDiscovery: true,
			wantRequeue: time.Second,
		},
		"slow node get cannot trigger early eviction after deadline": {
			elapsed: 89 * time.Second, getDelay: 2 * time.Second, wantDiscovery: true,
			wantRequeue: time.Nanosecond,
		},
	} {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.DynamicQuotaOrchestration:    true,
				features.DQOLocalCapacityProvider:     true,
				features.NonTASNodeFailureRecovery:    !tc.gateOff,
				features.WorkloadRequestUseMergePatch: true,
			})
			ctx, _ := utiltesting.ContextWithLog(t)
			fakeClock := testingclock.NewFakeClock(now)
			failedSince := metav1.NewTime(now.Add(-tc.elapsed))
			wl := utiltestingapi.MakeWorkload("wl", "ns").
				Queue("lq").
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job", "job-uid").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now.Add(-time.Hour)).
				AdmittedAt(true, now.Add(-time.Hour)).
				Condition(metav1.Condition{
					Type: kueue.WorkloadPodsReady, Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadWaitForRecovery, LastTransitionTime: failedSince,
				}).Obj()
			job := &batchv1.Job{Name: "job", Namespace: "ns", UID: "job-uid"}
			node := &corev1.Node{
				Name: "worker", UID: "worker-uid",
				Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
					Type: corev1.NodeReady, Status: corev1.ConditionUnknown, LastTransitionTime: failedSince,
				}}},
			}
			pod := &corev1.Pod{
				Name: "pod", Namespace: "ns", Labels: map[string]string{batchv1.ControllerUidLabel: "job-uid"},
				OwnerReferences: []metav1.OwnerReference{*metav1.GetControllerOf(wl)},
				Spec:            corev1.PodSpec{NodeName: node.Name},
			}
			cl := utiltesting.NewFakeClient(wl, job, &corev1.Namespace{Name: "ns"})
			cache := schdcache.New(cl)
			queues := qcache.NewManagerForUnitTests(cl, cache, qcache.WithPreemptionExpectations(preemptexpectations.New()))
			cq := utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj()
			if !tc.noObservation {
				cq.Status.EffectiveQuotas = &kueue.EffectiveQuotaStatus{
					OrchestratorRef:          kueue.EffectiveQuotaStatusOrchestratorRef{Name: "dqo"},
					LocalCapacityObservation: &kueue.LocalCapacityObservation{ProviderUID: "provider", NodeListResourceVersion: "100"},
				}
			}
			setupClusterQueue(ctx, t, cl, queues, cache, cq, false)
			setupLocalQueue(ctx, t, cl, queues, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj(), false)

			var discovered, confirmed bool
			var discoveryDeadline time.Time
			reader := utiltesting.NewClientBuilder().WithObjects(node, pod).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					switch list := list.(type) {
					case *corev1.PodList:
						discovered = true
						deadline, ok := ctx.Deadline()
						if !ok || time.Until(deadline) > min(2*time.Second, recoveryTimeout-tc.elapsed) {
							t.Fatalf("Pod discovery deadline = %v, want bounded by recovery window", deadline)
						}
						discoveryDeadline = deadline
						fakeClock.Step(tc.listDelay)
						if tc.listError {
							return errors.New("Pod list unavailable")
						}
						if tc.noPod {
							return nil
						}
						return c.List(ctx, list, opts...)
					case *corev1.NodeList:
						confirmed = true
						options := (&client.ListOptions{}).ApplyOptions(opts).AsListOptions()
						if options.ResourceVersion != "100" || options.ResourceVersionMatch != metav1.ResourceVersionMatchExact {
							t.Fatalf("Node confirmation request = %+v, want exact version 100", options)
						}
						snapshot := node.DeepCopy()
						if tc.staleObservation {
							snapshot.Status.Conditions[0].Status = corev1.ConditionTrue
						}
						list.ResourceVersion = "100"
						list.Items = []corev1.Node{*snapshot}
						return nil
					default:
						return c.List(ctx, list, opts...)
					}
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					deadline, ok := ctx.Deadline()
					if !ok || !deadline.Equal(discoveryDeadline) {
						t.Fatalf("Node discovery deadline = %v, want Pod discovery deadline %v", deadline, discoveryDeadline)
					}
					fakeClock.Step(tc.getDelay)
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{}, WithWaitForPodsReady(&waitForPodsReadyConfig{
				timeout: time.Minute, recoveryTimeout: new(recoveryTimeout),
				nodeFailureRecoveryGracePeriod: grace,
				requeuingBackoffBaseSeconds:    10, requeuingBackoffMaxDuration: time.Hour,
			}))
			r.clock = fakeClock
			r.apiReader = reader
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(wl)}
			result, err := r.Reconcile(ctx, req)
			if err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if result.RequeueAfter != tc.wantRequeue {
				t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, tc.wantRequeue)
			}
			if discovered != tc.wantDiscovery || confirmed != tc.wantConfirmation {
				t.Errorf("discovery = %t, confirmation = %t, want %t, %t", discovered, confirmed, tc.wantDiscovery, tc.wantConfirmation)
			}
			var got kueue.Workload
			if err := cl.Get(ctx, req.NamespacedName, &got); err != nil {
				t.Fatalf("Get workload: %v", err)
			}
			eviction := apimeta.FindStatusCondition(got.Status.Conditions, kueue.WorkloadEvicted)
			if tc.wantEviction == "" {
				if eviction != nil && eviction.Status == metav1.ConditionTrue {
					t.Errorf("Unexpected eviction: %+v", eviction)
				}
			} else if eviction == nil || eviction.Status != metav1.ConditionTrue || eviction.Reason != tc.wantEviction {
				t.Errorf("Eviction = %+v, want reason %q", eviction, tc.wantEviction)
			}
			var wantRecovery *kueue.NodeFailureRecoveryStatus
			if tc.wantEviction == kueue.WorkloadEvictedDueToNodeFailures {
				wantRecovery = &kueue.NodeFailureRecoveryStatus{
					NodeName: node.Name, NodeUID: string(node.UID), FailedSince: failedSince,
					RecoveryDeadline: metav1.NewTime(failedSince.Add(recoveryTimeout)),
				}
			}
			if diff := cmp.Diff(wantRecovery, got.Status.NodeFailureRecovery); diff != "" {
				t.Errorf("NodeFailureRecovery (-want,+got): %s", diff)
			}
		})
	}
}
