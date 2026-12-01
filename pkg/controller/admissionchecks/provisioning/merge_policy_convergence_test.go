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

package provisioning

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	autoscaling "k8s.io/autoscaler/cluster-autoscaler/apis/provisioningrequest/autoscaling.x-k8s.io/v1"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload/evict"
)

func TestDeleteUnusedProvisioningRequestsRejectsStaleVersion(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	builder, ctx := getClientBuilder(ctx)
	pr := utiltestingapi.MakeProvisioningRequest("old", TestNamespace).Obj()
	cl := builder.WithObjects(pr).Build()
	controller := &Controller{client: cl}

	listed := &autoscaling.ProvisioningRequest{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(pr), listed); err != nil {
		t.Fatalf("Get old request: %v", err)
	}
	// Simulate a status/configuration update after the keep-set was computed.
	current := listed.DeepCopy()
	current.Annotations = map[string]string{"example.com/updated": "true"}
	if err := cl.Update(ctx, current); err != nil {
		t.Fatalf("update request: %v", err)
	}
	if err := controller.deleteUnusedProvisioningRequests(ctx, []autoscaling.ProvisioningRequest{*listed}, nil); !apierrors.IsConflict(err) {
		t.Fatalf("delete with stale preconditions = %v, want conflict", err)
	}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(pr), &autoscaling.ProvisioningRequest{}); err != nil {
		t.Fatalf("request was deleted despite changed resourceVersion: %v", err)
	}
}

func TestPRCHandlerMergePolicyUpdate(t *testing.T) {
	cases := map[string]struct {
		oldPolicy *kueue.ProvisioningRequestConfigPodSetMergePolicy
		newPolicy *kueue.ProvisioningRequestConfigPodSetMergePolicy
		wantQueue bool
	}{
		"add merge policy": {
			newPolicy: new(kueue.IdenticalPodTemplates), wantQueue: true,
		},
		"remove merge policy": {
			oldPolicy: new(kueue.IdenticalPodTemplates), wantQueue: true,
		},
		"change merge policy": {
			oldPolicy: new(kueue.IdenticalPodTemplates),
			newPolicy: new(kueue.IdenticalWorkloadSchedulingRequirements),
			wantQueue: true,
		},
		"same policy": {
			oldPolicy: new(kueue.IdenticalPodTemplates),
			newPolicy: new(kueue.IdenticalPodTemplates),
		},
		"no policy": {},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			builder, ctx := getClientBuilder(ctx)
			ac := utiltestingapi.MakeAdmissionCheck("check").
				ControllerName(kueue.ProvisioningRequestControllerName).
				Parameters(kueue.SchemeGroupVersion.Group, ConfigKind, "config").
				Obj()
			cl := builder.WithObjects(ac).Build()
			handler := &prcHandler{client: cl}
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer queue.ShutDown()

			oldConfig := utiltestingapi.MakeProvisioningRequestConfig("config").Obj()
			newConfig := oldConfig.DeepCopy()
			oldConfig.Spec.PodSetMergePolicy = tc.oldPolicy
			newConfig.Spec.PodSetMergePolicy = tc.newPolicy
			handler.Update(ctx, event.UpdateEvent{ObjectOld: oldConfig, ObjectNew: newConfig}, queue)
			want := 0
			if tc.wantQueue {
				want = 1
			}
			if got := queue.Len(); got != want {
				t.Fatalf("queued AdmissionChecks = %d, want %d", got, want)
			}
			if tc.wantQueue {
				req, shutdown := queue.Get()
				if shutdown {
					t.Fatal("workqueue shut down unexpectedly")
				}
				queue.Done(req)
				if req.Name != ac.Name {
					t.Errorf("queued AdmissionCheck = %q, want %q", req.Name, ac.Name)
				}
			}
		})
	}
}

func TestProvisioningRequestPodSetsMatch(t *testing.T) {
	request := utiltestingapi.MakeProvisioningRequest("wl-check-1", TestNamespace).
		PodSet("ppt-wl-check-1-head", 2).
		Obj()
	cases := map[string]struct {
		request *autoscaling.ProvisioningRequest
		desired []MergedPodSet
		want    bool
	}{
		"same layout": {
			request: request, desired: []MergedPodSet{{Name: "head", Count: 2}}, want: true,
		},
		"changed pod count": {
			request: request, desired: []MergedPodSet{{Name: "head", Count: 3}},
		},
		"changed template": {
			request: request, desired: []MergedPodSet{{Name: "worker", Count: 2}},
		},
		"changed grouping": {
			request: request, desired: []MergedPodSet{{Name: "head", Count: 1}, {Name: "worker", Count: 1}},
		},
		"empty layout": {
			request: &autoscaling.ProvisioningRequest{}, want: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := provisioningRequestPodSetsMatch(tc.request, tc.desired); got != tc.want {
				t.Errorf("provisioningRequestPodSetsMatch() = %t, want %t", got, tc.want)
			}
		})
	}
}

// The fake client intentionally exercises both reconciliation stages with an
// existing request: selecting a request to keep and creating the replacement.
func TestMergePolicyChangeReconcilesPendingProvisioningRequest(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	builder, ctx := getClientBuilder(ctx)
	wl := utiltestingapi.MakeWorkload("wl", TestNamespace).
		PodSets(
			*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
			*utiltestingapi.MakePodSet("worker", 1).Request(corev1.ResourceCPU, "1").Obj(),
		).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "flavor", "1").Count(1).Obj(),
			utiltestingapi.MakePodSetAssignment("worker").Assignment(corev1.ResourceCPU, "flavor", "1").Count(1).Obj(),
		).Obj(), time.Now()).
		AdmissionChecks(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStatePending}).
		Obj()
	// The fake client does not assign API-server UIDs. Distinct identities are
	// required for the Workload-to-ProvisioningRequest ownership transfer.
	wl.UID = "workload-uid"
	ac := utiltestingapi.MakeAdmissionCheck("check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Parameters(kueue.SchemeGroupVersion.Group, ConfigKind, "config").
		Obj()
	cfg := utiltestingapi.MakeProvisioningRequestConfig("config").ProvisioningClass("class").
		RetryStrategy(&kueue.ProvisioningRequestRetryStrategy{
			BackoffLimitCount:  new(int32(3)),
			BackoffBaseSeconds: new(int32(60)),
			BackoffMaxSeconds:  new(int32(1800)),
		}).Obj()
	flavor := utiltestingapi.MakeResourceFlavor("flavor").Obj()

	failFlavorLookup := false
	cl := builder.WithObjects(wl, ac, cfg, flavor).WithStatusSubresource(wl, &autoscaling.ProvisioningRequest{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if pr, ok := obj.(*autoscaling.ProvisioningRequest); ok {
					pr.UID = types.UID("provisioning-request-" + pr.Name)
				}
				return cl.Create(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*kueue.ResourceFlavor); ok && failFlavorLookup {
					return errGetResourceFlavor
				}
				return reader.Get(ctx, key, obj, opts...)
			},
		}).Build()
	controller, err := NewController(cl, &utiltesting.EventRecorder{}, nil)
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	key := types.NamespacedName{Namespace: TestNamespace, Name: wl.Name}
	reconcileOnce := func(attempt int32) *autoscaling.ProvisioningRequest {
		t.Helper()
		if _, err := controller.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		pr := &autoscaling.ProvisioningRequest{}
		prKey := types.NamespacedName{Namespace: TestNamespace, Name: ProvisioningRequestName(wl.Name, "check", attempt)}
		if err := cl.Get(ctx, prKey, pr); err != nil {
			t.Fatalf("Get ProvisioningRequest: %v", err)
		}
		for _, ps := range pr.Spec.PodSets {
			pt := &corev1.PodTemplate{}
			if err := cl.Get(ctx, client.ObjectKey{Namespace: pr.Namespace, Name: ps.PodTemplateRef.Name}, pt); err != nil {
				t.Fatalf("Get PodTemplate %q: %v", ps.PodTemplateRef.Name, err)
			}
			owner := metav1.GetControllerOf(pt)
			if owner == nil || owner.UID != pr.UID || owner.Name != pr.Name || owner.Kind != "ProvisioningRequest" {
				t.Fatalf("PodTemplate %q controller = %+v, want ProvisioningRequest %q (UID %q)", pt.Name, owner, pr.Name, pr.UID)
			}
		}
		return pr
	}

	compareRequest := func(want, got *autoscaling.ProvisioningRequest) {
		t.Helper()
		if diff := cmp.Diff(want, got, cmpopts.EquateEmpty(), cmpopts.IgnoreTypes(metav1.TypeMeta{}), cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion")); diff != "" {
			t.Fatalf("ProvisioningRequest mismatch (-want +got):\n%s", diff)
		}
	}
	expectedRequest := func(attempt int32, failureAttempt string, podSets ...autoscaling.PodSet) *autoscaling.ProvisioningRequest {
		t.Helper()
		name := ProvisioningRequestName(wl.Name, "check", attempt)
		want := utiltestingapi.MakeProvisioningRequest(name, TestNamespace).
			Label(constants.ManagedByKueueLabelKey, constants.ManagedByKueueLabelValue).
			ProvisioningClass("class").
			UID(types.UID("provisioning-request-" + name)).
			Obj()
		if err := ctrl.SetControllerReference(wl, want, cl.Scheme()); err != nil {
			t.Fatalf("set expected owner reference: %v", err)
		}
		want.Spec.PodSets = podSets
		if failureAttempt != "" {
			want.Annotations = map[string]string{provisioningFailureAttemptAnnotation: failureAttempt}
		}
		return want
	}
	podSet := func(attempt int32, name kueue.PodSetReference, count int32) autoscaling.PodSet {
		return autoscaling.PodSet{
			PodTemplateRef: autoscaling.Reference{Name: getProvisioningRequestPodTemplateName(ProvisioningRequestName(wl.Name, "check", attempt), name)},
			Count:          count,
		}
	}

	initial := reconcileOnce(1)
	compareRequest(expectedRequest(1, "", podSet(1, "head", 1), podSet(1, "worker", 1)), initial)

	// Policy-only updates must invalidate a previously valid, Pending request.
	policy := kueue.IdenticalPodTemplates
	cfg = &kueue.ProvisioningRequestConfig{}
	if err := cl.Get(ctx, client.ObjectKey{Name: "config"}, cfg); err != nil {
		t.Fatalf("Get config before updating policy: %v", err)
	}
	cfg.Spec.PodSetMergePolicy = &policy
	if err := cl.Update(ctx, cfg); err != nil {
		t.Fatalf("update policy: %v", err)
	}
	// A ResourceFlavor lookup error must leave both the old request and
	// its PodTemplates intact, so reconciliation can retry safely.
	failFlavorLookup = true
	if _, err := controller.Reconcile(ctx, reconcile.Request{NamespacedName: key}); !errors.Is(err, errGetResourceFlavor) {
		t.Fatalf("Reconcile error = %v, want %v", err, errGetResourceFlavor)
	}
	old := &autoscaling.ProvisioningRequest{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(initial), old); err != nil {
		t.Fatalf("pending request was removed after lookup failure: %v", err)
	}
	compareRequest(initial, old)
	for _, ps := range old.Spec.PodSets {
		if err := cl.Get(ctx, client.ObjectKey{Namespace: TestNamespace, Name: ps.PodTemplateRef.Name}, &corev1.PodTemplate{}); err != nil {
			t.Fatalf("PodTemplate %q was removed after lookup failure: %v", ps.PodTemplateRef.Name, err)
		}
	}
	failFlavorLookup = false
	merged := reconcileOnce(2)
	if merged.Name == initial.Name {
		t.Fatal("replacement must use a distinct name and distinct PodTemplates")
	}
	compareRequest(expectedRequest(2, "1", podSet(2, "head", 2)), merged)

	// Reversing the policy must also restore the unmerged PodSets.
	cfg = &kueue.ProvisioningRequestConfig{}
	if err := cl.Get(ctx, client.ObjectKey{Name: "config"}, cfg); err != nil {
		t.Fatalf("Get config before removing policy: %v", err)
	}
	cfg.Spec.PodSetMergePolicy = nil
	if err := cl.Update(ctx, cfg); err != nil {
		t.Fatalf("remove policy: %v", err)
	}
	unmerged := reconcileOnce(3)
	compareRequest(expectedRequest(3, "1", podSet(3, "head", 1), podSet(3, "worker", 1)), unmerged)

	// Three policy-only replacements exceed the configured retry limit in
	// the name sequence, but the first real failure must still be retryable.
	if err := cl.Get(ctx, client.ObjectKey{Name: "config"}, cfg); err != nil {
		t.Fatalf("Get config: %v", err)
	}
	cfg.Spec.PodSetMergePolicy = &policy
	if err := cl.Update(ctx, cfg); err != nil {
		t.Fatalf("update policy: %v", err)
	}
	replacement := reconcileOnce(4)
	compareRequest(expectedRequest(4, "1", podSet(4, "head", 2)), replacement)
	compareRequest(replacement, reconcileOnce(4))
	for _, previous := range []*autoscaling.ProvisioningRequest{initial, merged, unmerged} {
		if err := cl.Get(ctx, client.ObjectKeyFromObject(previous), &autoscaling.ProvisioningRequest{}); !apierrors.IsNotFound(err) {
			t.Fatalf("superseded request %q: expected NotFound, got %v", previous.Name, err)
		}
	}

	failAndCheck := func(pr *autoscaling.ProvisioningRequest, condition string, wantState kueue.CheckState, wantRetries int32) {
		t.Helper()
		failed := requestWithCondition(pr, condition, metav1.ConditionTrue)
		if err := cl.Status().Update(ctx, failed); err != nil {
			t.Fatalf("mark request failed: %v", err)
		}
		// The provisioning controller sets Retry and backoff, but the
		// eviction path owns RetryCount. Repeated reconciles must not increment it.
		for range 2 {
			if _, err := controller.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile failure: %v", err)
			}
			current := &kueue.Workload{}
			if err := cl.Get(ctx, key, current); err != nil {
				t.Fatalf("Get Workload: %v", err)
			}
			state := admissioncheck.FindAdmissionCheck(current.Status.AdmissionChecks, "check")
			if state == nil || state.State != wantState || ptr.Deref(state.RetryCount, 0) != wantRetries {
				t.Fatalf("admission check = %+v, want %s with %d retries", state, wantState, wantRetries)
			}
		}
	}
	// Model the actual eviction reset: it advances RetryCount when transitioning
	// from Retry to Pending. Keep the reservation in this controller-level test
	// so the next reconcile can exercise the request retry path.
	resume := func(wantRetries int32) {
		t.Helper()
		current := &kueue.Workload{}
		if err := cl.Get(ctx, key, current); err != nil {
			t.Fatalf("Get Workload: %v", err)
		}
		evict.ResetChecksOnEviction(current, time.Now())
		state := admissioncheck.FindAdmissionCheck(current.Status.AdmissionChecks, "check")
		if state == nil || state.State != kueue.CheckStatePending || ptr.Deref(state.RetryCount, 0) != wantRetries {
			t.Fatalf("admission check after eviction reset = %+v, want Pending with %d retries", state, wantRetries)
		}
		if err := cl.Status().Update(ctx, current); err != nil {
			t.Fatalf("reset admission check: %v", err)
		}
	}
	failAndCheck(replacement, autoscaling.Failed, kueue.CheckStateRetry, 0)
	resume(1)
	retry := reconcileOnce(5)
	compareRequest(expectedRequest(5, "2", podSet(5, "head", 2)), retry)
	failAndCheck(retry, autoscaling.BookingExpired, kueue.CheckStateRetry, 1)
	resume(2)
	retry = reconcileOnce(6)
	compareRequest(expectedRequest(6, "3", podSet(6, "head", 2)), retry)
	failAndCheck(retry, autoscaling.Failed, kueue.CheckStateRetry, 2)
	resume(3)
	retry = reconcileOnce(7)
	compareRequest(expectedRequest(7, "4", podSet(7, "head", 2)), retry)
	failAndCheck(retry, autoscaling.Failed, kueue.CheckStateRejected, 3)
}

func TestMergePolicyChangePreservesProvisionedRequest(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	builder, ctx := getClientBuilder(ctx)
	wl := utiltestingapi.MakeWorkload("wl", TestNamespace).
		PodSets(
			*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
			*utiltestingapi.MakePodSet("worker", 1).Request(corev1.ResourceCPU, "1").Obj(),
		).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
			utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "flavor", "1").Count(1).Obj(),
			utiltestingapi.MakePodSetAssignment("worker").Assignment(corev1.ResourceCPU, "flavor", "1").Count(1).Obj(),
		).Obj(), time.Now()).
		AdmissionChecks(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStatePending}).
		Obj()
	ac := utiltestingapi.MakeAdmissionCheck("check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Parameters(kueue.SchemeGroupVersion.Group, ConfigKind, "config").
		Obj()
	cfg := utiltestingapi.MakeProvisioningRequestConfig("config").ProvisioningClass("class").
		RetryStrategy(&kueue.ProvisioningRequestRetryStrategy{
			BackoffLimitCount:  new(int32(3)),
			BackoffBaseSeconds: new(int32(60)),
			BackoffMaxSeconds:  new(int32(1800)),
		}).Obj()
	flavor := utiltestingapi.MakeResourceFlavor("flavor").Obj()
	pr := utiltestingapi.MakeProvisioningRequest(ProvisioningRequestName("wl", "check", 1), TestNamespace).
		OwnerReference(kueue.SchemeGroupVersion.WithKind("Workload"), wl.Name, "").
		ProvisioningClass("class").
		PodSet(getProvisioningRequestPodTemplateName(ProvisioningRequestName("wl", "check", 1), "head"), 1).
		PodSet(getProvisioningRequestPodTemplateName(ProvisioningRequestName("wl", "check", 1), "worker"), 1).
		Obj()
	pr.UID = "provisioned-request-uid"
	pr.Status.Conditions = []metav1.Condition{{Type: autoscaling.Provisioned, Status: metav1.ConditionTrue, Reason: "Provisioned"}}

	cl := builder.WithObjects(wl, ac, cfg, flavor, pr).WithStatusSubresource(wl, pr).Build()
	controller, err := NewController(cl, &utiltesting.EventRecorder{}, nil)
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	original := &autoscaling.ProvisioningRequest{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(pr), original); err != nil {
		t.Fatalf("Get provisioned request: %v", err)
	}
	policy := kueue.IdenticalPodTemplates
	cfg = &kueue.ProvisioningRequestConfig{}
	if err := cl.Get(ctx, client.ObjectKey{Name: "config"}, cfg); err != nil {
		t.Fatalf("Get config before updating policy: %v", err)
	}
	cfg.Spec.PodSetMergePolicy = &policy
	if err := cl.Update(ctx, cfg); err != nil {
		t.Fatalf("update policy: %v", err)
	}
	if _, err := controller.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(wl)}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	kept := &autoscaling.ProvisioningRequest{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(pr), kept); err != nil {
		t.Fatalf("provisioned request was removed: %v", err)
	}
	if diff := cmp.Diff(original, kept, cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion")); diff != "" {
		t.Errorf("provisioned request changed (-want +got):\n%s", diff)
	}
}

func TestProvisioningFailureAttempt(t *testing.T) {
	cases := map[string]struct {
		annotation string
		want       int32
	}{
		"legacy request":     {want: 4},
		"layout replacement": {annotation: "1", want: 1},
		"ordinary retry":     {annotation: "2", want: 2},
		"invalid annotation": {annotation: "invalid", want: 4},
		"zero":               {annotation: "0", want: 4},
		"negative":           {annotation: "-1", want: 4},
		"above name attempt": {annotation: "5", want: 4},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			req := utiltestingapi.MakeProvisioningRequest(ProvisioningRequestName("wl", "check", 4), TestNamespace).Obj()
			if tc.annotation != "" {
				req.Annotations = map[string]string{provisioningFailureAttemptAnnotation: tc.annotation}
			}
			if got := provisioningFailureAttempt(klog.Background(), req, "wl", "check"); got != tc.want {
				t.Errorf("failure attempt = %d, want %d", got, tc.want)
			}
		})
	}
}
