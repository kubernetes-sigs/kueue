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
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/util/workqueue"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	leaderworkersetv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	"sigs.k8s.io/kueue/pkg/controller/jobs/leaderworkerset"
	podconstants "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testinglws "sigs.k8s.io/kueue/pkg/util/testingjobs/leaderworkerset"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	statefulsettesting "sigs.k8s.io/kueue/pkg/util/testingjobs/statefulset"
	workloadpatching "sigs.k8s.io/kueue/pkg/workload/patching"
)

func TestPutWorkloadOnHold(t *testing.T) {
	now := time.Now()

	cases := map[string]struct {
		workload          *kueue.Workload
		wantQuotaReserved *metav1.Condition
		wantAdmissionNil  bool
	}{
		"releases admitted workload": {
			workload: utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
				Queue("lq").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmittedAt(true, now).
				Obj(),
			wantQuotaReserved: &metav1.Condition{
				Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadOnHold,
			},
			wantAdmissionNil: true,
		},
		"puts workload without active reservation on hold": {
			workload: utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
				Queue("lq").
				Obj(),
			wantQuotaReserved: &metav1.Condition{
				Status: metav1.ConditionFalse,
				Reason: kueue.WorkloadOnHold,
			},
			wantAdmissionNil: true,
		},
		"ignores finished workload": {
			workload: utiltestingapi.MakeWorkload(GetWorkloadName("sts-uid", "sts"), "ns").
				Queue("lq").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				AdmittedAt(true, now).
				Condition(metav1.Condition{
					Type:    kueue.WorkloadFinished,
					Status:  metav1.ConditionTrue,
					Reason:  "Succeeded",
					Message: "Job finished successfully",
				}).
				Obj(),
			wantQuotaReserved: &metav1.Condition{
				Status: metav1.ConditionTrue,
				Reason: "AdmittedByTest",
			},
			wantAdmissionNil: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			c := utiltesting.NewFakeClient(tc.workload.DeepCopy())
			r := &Reconciler{client: c}

			if err := r.putWorkloadOnHold(ctx, tc.workload); err != nil {
				t.Fatalf("putWorkloadOnHold() error = %v", err)
			}

			got := &kueue.Workload{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(tc.workload), got); err != nil {
				t.Fatalf("failed to get workload: %v", err)
			}

			cond := apimeta.FindStatusCondition(got.Status.Conditions, kueue.WorkloadQuotaReserved)
			switch {
			case tc.wantQuotaReserved == nil && cond != nil:
				t.Fatalf("expected no QuotaReserved condition, got %+v", cond)
			case tc.wantQuotaReserved != nil && (cond == nil || cond.Status != tc.wantQuotaReserved.Status || cond.Reason != tc.wantQuotaReserved.Reason):
				t.Fatalf("unexpected quota reserved condition: %+v", cond)
			}
			if tc.wantAdmissionNil {
				if got.Status.Admission != nil {
					t.Fatalf("expected admission to be nil, got %+v", got.Status.Admission)
				}
			} else if got.Status.Admission == nil {
				t.Fatalf("expected admission to not be nil, but it was nil")
			}
		})
	}
}

func TestReconcilePodEventsSkipUnmanagedStatefulSets(t *testing.T) {
	cases := map[string]struct {
		statefulSet *appsv1.StatefulSet
		ancestor    client.Object
		opts        []jobframework.Option
	}{
		"without queue name and management disabled": {
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").UID("sts-uid").Replicas(1).Obj(),
		},
		"another framework": {
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").UID("sts-uid").Replicas(1).
				Queue("lq").PodTemplateAnnotation(podconstants.SuspendedByParentAnnotation, "other-framework").Obj(),
		},
		"namespace selector does not match": {
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").UID("sts-uid").Replicas(1).Obj(),
			opts: []jobframework.Option{
				jobframework.WithManageJobsWithoutQueueName(true),
				jobframework.WithManagedJobsNamespaceSelector(labels.SelectorFromSet(labels.Set{"managed": "true"})),
			},
		},
		"queued child of a managed ancestor": {
			statefulSet: statefulsettesting.MakeStatefulSet("sts", "ns").UID("sts-uid").Replicas(1).
				Queue("lq").OwnerReference("parent", leaderworkersetv1.GroupVersion.WithKind("LeaderWorkerSet")).Obj(),
			ancestor: testinglws.MakeLeaderWorkerSet("parent", "ns").UID("parent").Queue("lq").Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			sts := tc.statefulSet.DeepCopy()
			pod := testingpod.MakePod("pod", "ns").OwnerReferenceWithUID(sts.Name, gvk, string(sts.UID)).Obj()
			ns := utiltesting.MakeNamespaceWrapper("ns").Label("managed", "false").Obj()
			builder := utiltesting.NewClientBuilder(leaderworkersetv1.AddToScheme).WithObjects(sts, pod, ns)
			if tc.ancestor != nil {
				builder.WithObjects(tc.ancestor.DeepCopyObject().(client.Object))
			}
			indexer := utiltesting.AsIndexer(builder)
			if err := SetupIndexes(ctx, indexer); err != nil {
				t.Fatalf("SetupIndexes() error = %v", err)
			}
			cl := builder.Build()
			integrationManager := newTestIntegrationManager(t)
			t.Cleanup(integrationManager.EnableIntegrationsForTest(t, FrameworkName, leaderworkerset.FrameworkName))
			opts := append(slices.Clone(tc.opts), jobframework.WithIntegrationManager(integrationManager))
			r, err := NewReconciler(ctx, cl, indexer, &utiltesting.EventRecorder{}, opts...)
			if err != nil {
				t.Fatalf("NewReconciler() error = %v", err)
			}
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(sts)}); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			gotPod := &corev1.Pod{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(pod), gotPod); err != nil {
				t.Fatalf("Get Pod: %v", err)
			}
			if diff := cmp.Diff(pod, gotPod, baseCmpOpts...); diff != "" {
				t.Errorf("unmanaged Pod changed (-want,+got):\n%s", diff)
			}
			gotWorkload := &kueue.Workload{}
			err = cl.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: GetWorkloadName(sts.UID, sts.Name)}, gotWorkload)
			if !apierrors.IsNotFound(err) {
				t.Errorf("Get Workload error = %v, want NotFound", err)
			}
		})
	}
}

func TestScaleDownWaitsForActiveOwnedPods(t *testing.T) {
	cases := map[string]struct {
		hasPod             bool
		phase              corev1.PodPhase
		ownerUID           string
		deletionAge        time.Duration
		graceSeconds       int64
		fastQuotaRelease   bool
		unannotated        bool
		unreservedWorkload bool
		// missingPriorityClass points the StatefulSet at a priority class that
		// does not exist, so the priority sync fails during scale-down.
		missingPriorityClass bool
		wantWaitingForPods   bool
	}{
		"no pods": {},
		"running pod retains quota": {
			hasPod: true, phase: corev1.PodRunning, ownerUID: "sts-uid", wantWaitingForPods: true,
		},
		"succeeded pod releases quota": {
			hasPod: true, phase: corev1.PodSucceeded, ownerUID: "sts-uid",
		},
		"replacement owner UID does not retain quota": {
			hasPod: true, phase: corev1.PodRunning, ownerUID: "old-sts-uid",
		},
		"terminating pod retains quota during grace period": {
			hasPod: true, phase: corev1.PodRunning, ownerUID: "sts-uid",
			deletionAge: time.Second, graceSeconds: 120, wantWaitingForPods: true,
		},
		"unannotated terminating pod uses deadline recheck": {
			hasPod: true, phase: corev1.PodRunning, ownerUID: "sts-uid",
			deletionAge: time.Second, graceSeconds: 120, unannotated: true, wantWaitingForPods: true,
		},
		"fast quota release ignores terminating pod": {
			hasPod: true, phase: corev1.PodRunning, ownerUID: "sts-uid",
			deletionAge: time.Second, graceSeconds: 120, fastQuotaRelease: true,
		},
		"expired grace period releases quota": {
			hasPod: true, phase: corev1.PodRunning, ownerUID: "sts-uid",
			deletionAge: 3 * time.Minute, graceSeconds: 30,
		},
		"unreserved workload converges to OnHold": {
			unreservedWorkload: true,
		},
		"missing priority class does not drop the recheck for a terminating pod": {
			hasPod: true, phase: corev1.PodRunning, ownerUID: "sts-uid",
			deletionAge: time.Second, graceSeconds: 120, missingPriorityClass: true, wantWaitingForPods: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			features.SetFeatureGateDuringTest(t, features.FastQuotaReleaseInPodIntegration, tc.fastQuotaRelease)
			ctx := t.Context()
			stsBuilder := statefulsettesting.MakeStatefulSet("sts", "ns").UID("sts-uid").Replicas(0)
			if tc.missingPriorityClass {
				stsBuilder.WorkloadPriorityClass("missing")
			}
			sts := stsBuilder.Obj()
			wlBuilder := utiltestingapi.MakeWorkload(GetWorkloadName(sts.UID, sts.Name), sts.Namespace).
				Queue("lq").OwnerReference(gvk, sts.Name, string(sts.UID))
			if tc.missingPriorityClass {
				wlBuilder.WorkloadPriorityClassRef("low").Priority(10)
			}
			if !tc.unreservedWorkload {
				wlBuilder.ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).AdmittedAt(true, now)
			} else {
				wlBuilder.Condition(metav1.Condition{
					Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadQuotaReservedReasonPendingEvaluation,
				})
			}
			wl := wlBuilder.Obj()
			objects := []client.Object{sts, wl}
			if tc.hasPod {
				pod := testingpod.MakePod("pod", sts.Namespace).
					OwnerReferenceWithUID(sts.Name, gvk, tc.ownerUID).
					StatusPhase(tc.phase).Obj()
				if !tc.unannotated {
					pod.Annotations = map[string]string{podconstants.SuspendedByParentAnnotation: FrameworkName}
				}
				if tc.deletionAge > 0 {
					deletionTimestamp := metav1.NewTime(now.Add(time.Duration(tc.graceSeconds)*time.Second - tc.deletionAge))
					pod.DeletionTimestamp = &deletionTimestamp
					pod.DeletionGracePeriodSeconds = &tc.graceSeconds
					pod.Finalizers = []string{"test-finalizer"}
				}
				objects = append(objects, pod)
			}
			builder := utiltesting.NewClientBuilder().WithObjects(objects...).WithStatusSubresource(wl)
			if err := SetupIndexes(ctx, utiltesting.AsIndexer(builder)); err != nil {
				t.Fatalf("SetupIndexes() error = %v", err)
			}
			r := &Reconciler{client: builder.Build(), record: &utiltesting.EventRecorder{}, clock: testingclock.NewFakeClock(now)}
			recheckAfter, err := r.reconcileWorkload(ctx, sts, wl)
			if err != nil {
				t.Fatalf("reconcileWorkload() error = %v", err)
			}
			wantRecheck := tc.wantWaitingForPods && tc.deletionAge > 0
			if (recheckAfter > 0) != wantRecheck {
				t.Errorf("recheckAfter = %v, want recheck = %v", recheckAfter, wantRecheck)
			}
			got := &kueue.Workload{}
			if err := r.client.Get(ctx, client.ObjectKeyFromObject(wl), got); err != nil {
				t.Fatalf("Get Workload: %v", err)
			}
			if tc.wantWaitingForPods {
				if got.Status.Admission == nil {
					t.Error("active Pod lost its quota reservation")
				}
				beforeReconcile := time.Now()
				result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(sts)})
				afterReconcile := time.Now()
				if err != nil {
					t.Fatalf("Reconcile() error = %v", err)
				}
				if (result.RequeueAfter > 0) != wantRecheck {
					t.Errorf("RequeueAfter = %v, want recheck = %v", result.RequeueAfter, wantRecheck)
				}
				if wantRecheck {
					deadline := now.Add(time.Duration(tc.graceSeconds)*time.Second - tc.deletionAge)
					// Fake clients may round metav1 timestamps to whole seconds.
					if result.RequeueAfter < deadline.Sub(afterReconcile)-time.Second || result.RequeueAfter > deadline.Sub(beforeReconcile)+time.Nanosecond {
						t.Errorf("RequeueAfter = %v, want within [%v, %v]", result.RequeueAfter,
							deadline.Sub(afterReconcile)-time.Second, deadline.Sub(beforeReconcile)+time.Nanosecond)
					}
				}
				return
			}
			if got.Status.Admission != nil {
				t.Error("inactive or absent Pods did not release quota")
			}
			cond := apimeta.FindStatusCondition(got.Status.Conditions, kueue.WorkloadQuotaReserved)
			if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != kueue.WorkloadOnHold {
				t.Errorf("QuotaReserved condition = %+v, want False/OnHold", cond)
			}
		})
	}
}

func TestReconcileDeletesOwnerAfterDeactivationRetention(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)
	ctx := t.Context()
	sts := statefulsettesting.MakeStatefulSet("sts", "ns").UID("sts-uid").Replicas(1).Queue("lq").Obj()
	wl := utiltestingapi.MakeWorkload(GetWorkloadName(sts.UID, sts.Name), sts.Namespace).
		Queue("lq").
		OwnerReference(gvk, sts.Name, string(sts.UID)).
		Active(false).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadEvicted,
			Status:             metav1.ConditionTrue,
			Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
			LastTransitionTime: metav1.NewTime(now),
		}).
		Obj()
	clientBuilder := utiltesting.NewClientBuilder().WithObjects(sts, wl)
	if err := SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder)); err != nil {
		t.Fatalf("SetupIndexes() error = %v", err)
	}
	kClient := clientBuilder.Build()
	r, err := NewReconciler(ctx, kClient, utiltesting.AsIndexer(clientBuilder), &utiltesting.EventRecorder{},
		jobframework.WithClock(fakeClock),
		jobframework.WithObjectRetentionPolicies(&configapi.ObjectRetentionPolicies{
			Workloads: &configapi.WorkloadRetentionPolicy{
				AfterDeactivatedByKueue: &metav1.Duration{Duration: time.Minute},
			},
		}),
	)
	if err != nil {
		t.Fatalf("NewReconciler() error = %v", err)
	}
	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(sts)}

	result, err := r.Reconcile(ctx, request)
	if err != nil {
		t.Fatalf("First Reconcile() error = %v", err)
	}
	if result.RequeueAfter != time.Minute {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, time.Minute)
	}
	if err := kClient.Get(ctx, client.ObjectKeyFromObject(sts), &appsv1.StatefulSet{}); err != nil {
		t.Fatalf("StatefulSet was deleted before its deactivation retention period expired: %v", err)
	}

	fakeClock.Step(time.Minute)
	if _, err := r.Reconcile(ctx, request); err != nil {
		t.Fatalf("Second Reconcile() error = %v", err)
	}
	if err := kClient.Get(ctx, client.ObjectKeyFromObject(sts), &appsv1.StatefulSet{}); !apierrors.IsNotFound(err) {
		t.Errorf("StatefulSet still exists after its deactivation retention period expired: %v", err)
	}
}

func TestReconcileKeepsOwnerForWorkloadFromPreviousUID(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.DisableStatefulSetWorkloadNameFallback, false)
	now := time.Now().Truncate(time.Second)
	ctx := t.Context()
	sts := statefulsettesting.MakeStatefulSet("sts", "ns").UID("new-uid").Replicas(1).Queue("lq").Obj()
	wl := utiltestingapi.MakeWorkload(GetWorkloadName("", sts.Name), sts.Namespace).
		Queue("lq").
		OwnerReference(gvk, sts.Name, "old-uid").
		Active(false).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadEvicted,
			Status:             metav1.ConditionTrue,
			Reason:             workloadpatching.ReasonWithCause(kueue.WorkloadDeactivated, kueue.WorkloadRequeuingLimitExceeded),
			LastTransitionTime: metav1.NewTime(now),
		}).
		Obj()
	clientBuilder := utiltesting.NewClientBuilder().WithObjects(sts, wl)
	if err := SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder)); err != nil {
		t.Fatalf("SetupIndexes() error = %v", err)
	}
	kClient := clientBuilder.Build()
	r, err := NewReconciler(ctx, kClient, utiltesting.AsIndexer(clientBuilder), &utiltesting.EventRecorder{},
		jobframework.WithObjectRetentionPolicies(&configapi.ObjectRetentionPolicies{
			Workloads: &configapi.WorkloadRetentionPolicy{
				AfterDeactivatedByKueue: &metav1.Duration{},
			},
		}),
	)
	if err != nil {
		t.Fatalf("NewReconciler() error = %v", err)
	}

	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(sts)}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if err := kClient.Get(ctx, client.ObjectKeyFromObject(sts), &appsv1.StatefulSet{}); err != nil {
		t.Errorf("StatefulSet was deleted using a Workload from its previous UID: %v", err)
	}
}

func TestHasActiveOwnedPods(t *testing.T) {
	now := time.Date(2026, time.September, 23, 12, 0, 0, 0, time.UTC)
	runningPod := func(name, ownerUID string) corev1.Pod {
		return *testingpod.MakePod(name, "ns").
			OwnerReferenceWithUID("sts", gvk, ownerUID).
			Annotation(podconstants.SuspendedByParentAnnotation, FrameworkName).
			StatusPhase(corev1.PodRunning).Obj()
	}
	deletingPod := func(name string, deletionTimestamp time.Time, graceSeconds int64) corev1.Pod {
		pod := runningPod(name, "sts-uid")
		pod.DeletionTimestamp = new(metav1.NewTime(deletionTimestamp))
		pod.DeletionGracePeriodSeconds = &graceSeconds
		pod.Finalizers = []string{"test-finalizer"}
		return pod
	}
	withoutGrace := deletingPod("without-grace", now.Add(time.Minute), 30)
	withoutGrace.DeletionGracePeriodSeconds = nil
	unannotated := deletingPod("unannotated", now.Add(time.Minute), 50)
	delete(unannotated.Annotations, podconstants.SuspendedByParentAnnotation)
	annotatedForAnotherIntegration := deletingPod("other-integration", now.Add(time.Minute), 50)
	annotatedForAnotherIntegration.Annotations[podconstants.SuspendedByParentAnnotation] = "other-integration"
	finishedPod := runningPod("finished", "sts-uid")
	finishedPod.Status.Phase = corev1.PodSucceeded

	cases := map[string]struct {
		pods             []corev1.Pod
		fastQuotaRelease bool
		wantActive       bool
		wantRecheckAfter time.Duration
	}{
		"no pods are inactive": {},
		"running pod without deletion timestamp is active": {
			pods:       []corev1.Pod{runningPod("running", "sts-uid")},
			wantActive: true,
		},
		"terminating pod is active before its activity deadline": {
			pods:             []corev1.Pod{deletingPod("deleting", now.Add(30*time.Second), 50)},
			wantActive:       true,
			wantRecheckAfter: 30*time.Second + time.Nanosecond,
		},
		"unannotated terminating pod is still active": {
			pods:             []corev1.Pod{unannotated},
			wantActive:       true,
			wantRecheckAfter: time.Minute + time.Nanosecond,
		},
		"pod annotated for another integration is still active": {
			pods:             []corev1.Pod{annotatedForAnotherIntegration},
			wantActive:       true,
			wantRecheckAfter: time.Minute + time.Nanosecond,
		},
		"unannotated pod retains quota alongside an earlier deadline": {
			pods: []corev1.Pod{
				deletingPod("annotated", now.Add(-time.Second), 50),
				unannotated,
			},
			wantActive:       true,
			wantRecheckAfter: time.Minute + time.Nanosecond,
		},
		"multiple terminating pods recheck after the last deadline": {
			pods: []corev1.Pod{
				deletingPod("first", now.Add(-time.Second), 50),
				deletingPod("last", now.Add(30*time.Second), 80),
			},
			wantActive:       true,
			wantRecheckAfter: 30*time.Second + time.Nanosecond,
		},
		"running pod without deadline remains active": {
			pods: []corev1.Pod{
				deletingPod("deleting", now.Add(-time.Second), 50),
				runningPod("running", "sts-uid"),
			},
			wantActive: true,
		},
		"missing grace period remains active": {
			pods:       []corev1.Pod{withoutGrace},
			wantActive: true,
		},
		"activity deadline is inclusive": {
			pods:             []corev1.Pod{deletingPod("at-deadline", now, 30)},
			wantActive:       true,
			wantRecheckAfter: time.Nanosecond,
		},
		"past deletion timestamp is inactive despite a recorded grace period": {
			pods: []corev1.Pod{deletingPod("past-timestamp", now.Add(-10*time.Second), 90)},
		},
		"expired deletion deadline is inactive": {
			pods: []corev1.Pod{deletingPod("expired", now.Add(-time.Minute), 30)},
		},
		"finished pod is inactive": {
			pods: []corev1.Pod{finishedPod},
		},
		"different StatefulSet UID is ignored": {
			pods: []corev1.Pod{runningPod("old-owner", "old-sts-uid")},
		},
		"fast quota release ignores terminating pod": {
			pods:             []corev1.Pod{deletingPod("deleting", now.Add(30*time.Second), 50)},
			fastQuotaRelease: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.FastQuotaReleaseInPodIntegration, tc.fastQuotaRelease)
			ctx := t.Context()
			sts := statefulsettesting.MakeStatefulSet("sts", "ns").UID("sts-uid").Replicas(0).Obj()
			objects := []client.Object{sts}
			for i := range tc.pods {
				objects = append(objects, &tc.pods[i])
			}
			builder := utiltesting.NewClientBuilder().WithObjects(objects...)
			if err := SetupIndexes(ctx, utiltesting.AsIndexer(builder)); err != nil {
				t.Fatalf("SetupIndexes() error = %v", err)
			}
			r := &Reconciler{client: builder.Build()}
			got, recheckAfter, err := r.hasActiveOwnedPods(ctx, sts, now)
			if err != nil {
				t.Fatalf("hasActiveOwnedPods() error = %v", err)
			}
			if got != tc.wantActive {
				t.Errorf("hasActiveOwnedPods() = %v, want %v", got, tc.wantActive)
			}
			if recheckAfter != tc.wantRecheckAfter {
				t.Errorf("recheckAfter = %v, want %v", recheckAfter, tc.wantRecheckAfter)
			}
		})
	}
}

func TestPodHandlerUpdateWakesOwnedStatefulSets(t *testing.T) {
	makePod := func(annotation, ownerName string) *corev1.Pod {
		if ownerName == "" {
			ownerName = "sts"
		}
		pod := testingpod.MakePod("pod", "ns").
			OwnerReferenceWithUID(ownerName, gvk, "sts-uid").Obj()
		if annotation != "" {
			pod.Annotations = map[string]string{podconstants.SuspendedByParentAnnotation: annotation}
		}
		return pod
	}
	cases := map[string]struct {
		oldAnnotation string
		newAnnotation string
		newOwnerName  string
		wantNames     []string
	}{
		"removed annotation still enqueues": {
			oldAnnotation: FrameworkName, wantNames: []string{"sts"},
		},
		"changed annotation still enqueues": {
			oldAnnotation: FrameworkName, newAnnotation: "other-integration", wantNames: []string{"sts"},
		},
		"unchanged annotation enqueues once": {
			oldAnnotation: FrameworkName, newAnnotation: FrameworkName, wantNames: []string{"sts"},
		},
		"added annotation enqueues once": {
			newAnnotation: FrameworkName, wantNames: []string{"sts"},
		},
		"changed controller enqueues both StatefulSets": {
			oldAnnotation: FrameworkName, newAnnotation: FrameworkName,
			newOwnerName: "replacement-sts", wantNames: []string{"replacement-sts", "sts"},
		},
		"unannotated update enqueues its owner": {
			wantNames: []string{"sts"},
		},
		"other integration annotation enqueues its owner": {
			oldAnnotation: "other-integration", newAnnotation: "other-integration", wantNames: []string{"sts"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clock := testingclock.NewFakeClock(time.Now())
				q := workqueue.NewTypedRateLimitingQueueWithConfig(
					workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
					workqueue.TypedRateLimitingQueueConfig[reconcile.Request]{Clock: clock})
				defer q.ShutDown()
				(&podHandler{}).Update(t.Context(), event.UpdateEvent{
					ObjectOld: makePod(tc.oldAnnotation, ""),
					ObjectNew: makePod(tc.newAnnotation, tc.newOwnerName),
				}, q)
				synctest.Wait()
				if q.Len() != 0 {
					t.Fatal("Pod events were not batched")
				}
				clock.Step(podBatchPeriod)
				synctest.Wait()
				if q.Len() != len(tc.wantNames) {
					t.Fatalf("queued %d requests, want %d", q.Len(), len(tc.wantNames))
				}
				names := make([]string, 0, q.Len())
				for q.Len() > 0 {
					req, _ := q.Get()
					if req.Namespace != "ns" {
						t.Errorf("queued namespace = %q, want ns", req.Namespace)
					}
					names = append(names, req.Name)
					q.Done(req)
				}
				slices.Sort(names)
				if !slices.Equal(names, tc.wantNames) {
					t.Errorf("queued names = %v, want %v", names, tc.wantNames)
				}
			})
		})
	}
}

func TestPodHandlerCreateAndDeleteWakeUnannotatedOwner(t *testing.T) {
	pod := testingpod.MakePod("pod", "ns").OwnerReferenceWithUID("sts", gvk, "sts-uid").Obj()
	for name, handle := range map[string]func(*podHandler, workqueue.TypedRateLimitingInterface[reconcile.Request]){
		"create": func(h *podHandler, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			h.Create(t.Context(), event.CreateEvent{Object: pod}, q)
		},
		"delete": func(h *podHandler, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			h.Delete(t.Context(), event.DeleteEvent{Object: pod}, q)
		},
	} {
		t.Run(name, func(t *testing.T) {
			q := &recordingPodQueue{TypedRateLimitingInterface: workqueue.NewTypedRateLimitingQueue(
				workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())}
			defer q.ShutDown()
			handle(&podHandler{}, q)
			if len(q.added) != 1 || q.added[0].Namespace != "ns" || q.added[0].Name != "sts" {
				t.Errorf("queued requests = %+v, want ns/sts", q.added)
			}
		})
	}
}

type recordingPodQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	added []reconcile.Request
}

func (q *recordingPodQueue) AddAfter(req reconcile.Request, _ time.Duration) {
	q.added = append(q.added, req)
}
