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
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/dra"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	"sigs.k8s.io/kueue/pkg/workload"
)

type workloadEventWatcherFunc func(*kueue.Workload, *kueue.Workload)

func (f workloadEventWatcherFunc) NotifyWorkloadUpdate(oldWl, newWl *kueue.Workload) {
	f(oldWl, newWl)
}

func TestWorkloadEventHandlerUpdatesQueuesBeforeReconcile(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, false)
	cases := map[string]struct {
		preload           bool
		wantPending       int
		wantCPU           int64
		wantReconciles    int
		wantNotifications int
	}{
		"create":  {wantPending: 1, wantCPU: 1000, wantReconciles: 1, wantNotifications: 1},
		"update":  {preload: true, wantPending: 1, wantCPU: 2000, wantReconciles: 1, wantNotifications: 1},
		"delete":  {preload: true, wantReconciles: 1, wantNotifications: 1},
		"generic": {preload: true, wantPending: 1, wantCPU: 1000},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			cache := schdcache.New(cl)
			queues := qcache.NewManagerForUnitTests(cl, cache, qcache.WithPreemptionExpectations(preemptexpectations.New()))
			if err := queues.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
				t.Fatal(err)
			}
			if err := queues.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()); err != nil {
				t.Fatal(err)
			}
			wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").Request(corev1.ResourceCPU, "1").Obj()
			if tc.preload {
				if err := queues.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Fatal(err)
				}
			}
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{}, WithPreemptionExpectations(preemptexpectations.New()))
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()
			notifications := 0
			checkPending := func() {
				t.Helper()
				infos := queues.PendingWorkloadsInfo("cq")
				if len(infos) != tc.wantPending {
					t.Fatalf("pending workloads = %d, want %d", len(infos), tc.wantPending)
				}
				if tc.wantPending > 0 {
					got := infos[0].TotalRequests[0].Requests.ResourceValue(corev1.ResourceCPU)
					if got.CmpInt64(tc.wantCPU) != 0 {
						t.Errorf("pending CPU = %s, want %d", got, tc.wantCPU)
					}
				}
			}
			r.watchers = []WorkloadUpdateWatcher{workloadEventWatcherFunc(func(_, _ *kueue.Workload) {
				notifications++
				checkPending()
				if q.Len() != 0 {
					t.Error("reconcile was enqueued before watcher notification")
				}
			})}
			h := &workloadEventHandler{r: r, ctx: ctx}
			switch name {
			case "create":
				h.Create(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: wl}, q)
			case "update":
				updated := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").Request(corev1.ResourceCPU, "2").Obj()
				h.Update(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: wl, ObjectNew: updated}, q)
			case "delete":
				h.Delete(ctx, event.TypedDeleteEvent[*kueue.Workload]{Object: wl}, q)
			case "generic":
				h.Generic(ctx, event.TypedGenericEvent[*kueue.Workload]{Object: wl}, q)
			}
			checkPending()
			if notifications != tc.wantNotifications {
				t.Errorf("notifications = %d, want %d", notifications, tc.wantNotifications)
			}
			if q.Len() != tc.wantReconciles {
				t.Fatalf("reconcile requests = %d, want %d", q.Len(), tc.wantReconciles)
			}
			if tc.wantReconciles > 0 {
				request, _ := q.Get()
				defer q.Done(request)
				if request.NamespacedName != client.ObjectKeyFromObject(wl) {
					t.Errorf("reconcile request = %v, want %v", request.NamespacedName, client.ObjectKeyFromObject(wl))
				}
			}
		})
	}
}

func TestWorkloadEventHandlerResourceLookupsRespectCancellation(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, false)
	for name, tc := range map[string]struct{ create, reserved bool }{
		"create pending":  {create: true},
		"update pending":  {},
		"create reserved": {create: true, reserved: true},
		"update reserved": {reserved: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			var gotRuntimeClass, listedLimitRanges bool
			cl := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(lookupCtx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*nodev1.RuntimeClass); !ok {
						return cl.Get(lookupCtx, key, obj, opts...)
					}
					gotRuntimeClass = true
					// Cancel while the event is being handled, as controller shutdown would.
					cancel()
					if !errors.Is(lookupCtx.Err(), context.Canceled) {
						t.Errorf("RuntimeClass lookup lost event cancellation: %v", lookupCtx.Err())
					}
					return context.Canceled
				},
				List: func(lookupCtx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.LimitRangeList); !ok {
						return cl.List(lookupCtx, list, opts...)
					}
					listedLimitRanges = true
					if !errors.Is(lookupCtx.Err(), context.Canceled) {
						t.Errorf("LimitRange lookup lost event cancellation: %v", lookupCtx.Err())
					}
					return context.Canceled
				},
			}).Build()
			cache := schdcache.New(cl)
			if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
				t.Fatal(err)
			}
			queues := qcache.NewManagerForUnitTests(cl, cache, qcache.WithPreemptionExpectations(preemptexpectations.New()))
			if err := queues.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
				t.Fatal(err)
			}
			if err := queues.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()); err != nil {
				t.Fatal(err)
			}
			wlBuilder := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").PodSets(*utiltestingapi.MakePodSet("main", 1).RuntimeClass("runtime").Obj())
			if tc.reserved {
				wlBuilder.ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), time.Now())
			}
			wl := wlBuilder.Obj()
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{})
			h := &workloadEventHandler{r: r, ctx: ctx}
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()
			if tc.create {
				h.Create(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: wl}, q)
			} else {
				h.Update(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: wl.DeepCopy(), ObjectNew: wl}, q)
			}
			if !gotRuntimeClass || !listedLimitRanges {
				t.Fatalf("Expected both resource lookups: RuntimeClass=%t, LimitRange=%t", gotRuntimeClass, listedLimitRanges)
			}
		})
	}
}

// The source cancels each event context as soon as the handler returns. Delayed
// second-pass lookups must instead remain alive until the controller stops.
func TestWorkloadEventHandlerSecondPassUsesControllerLifetime(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, false)
	for name, stopController := range map[string]bool{"event completed": false, "controller stopped": true} {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			controllerCtx, stop := context.WithCancel(ctx)
			defer stop()
			fakeClock := testingclock.NewFakeClock(time.Now())
			lookups := 0
			workloadReads := 0
			eventFinished := false
			cl := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(lookupCtx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*kueue.Workload); !ok {
						return cl.Get(lookupCtx, key, obj, opts...)
					}
					workloadReads++
					if stopController {
						if !errors.Is(lookupCtx.Err(), context.Canceled) {
							t.Errorf("second-pass read did not observe controller shutdown: %v", lookupCtx.Err())
						}
						return context.Canceled
					}
					if lookupCtx.Err() != nil {
						t.Errorf("event completion cancelled second-pass read: %v", lookupCtx.Err())
					}
					return cl.Get(lookupCtx, key, obj, opts...)
				},
				List: func(lookupCtx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.LimitRangeList); !ok {
						return cl.List(lookupCtx, list, opts...)
					}
					if !eventFinished {
						return lookupCtx.Err()
					}
					lookups++
					if stopController {
						if !errors.Is(lookupCtx.Err(), context.Canceled) {
							t.Errorf("second-pass lookup did not observe controller shutdown: %v", lookupCtx.Err())
						}
					} else if lookupCtx.Err() != nil {
						t.Errorf("event completion cancelled second-pass lookup: %v", lookupCtx.Err())
					}
					return lookupCtx.Err()
				},
			}).Build()
			cache := schdcache.New(cl)
			queues := qcache.NewManagerForUnitTests(cl, cache, qcache.WithClock(fakeClock), qcache.WithPreemptionExpectations(preemptexpectations.New()))
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := queues.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := queues.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()); err != nil {
				t.Fatal(err)
			}
			wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
				PodSets(*utiltestingapi.MakePodSet("main", 1).RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment("main").Assignment(corev1.ResourceCPU, "rf", "1").DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj()).Obj(), fakeClock.Now()).
				AdmissionCheck(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStateReady}).Obj()
			if err := cl.Create(ctx, wl); err != nil {
				t.Fatal(err)
			}
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{})
			h := &workloadEventHandler{r: r, ctx: controllerCtx}
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()
			eventCtx, finishEvent := context.WithCancel(controllerCtx)
			defer finishEvent()
			h.Create(eventCtx, event.TypedCreateEvent[*kueue.Workload]{Object: wl}, q)
			finishEvent()
			eventFinished = true
			if lookups != 0 {
				t.Fatalf("resource lookups before backoff = %d, want 0", lookups)
			}
			if stopController {
				stop()
			}
			fakeClock.Step(time.Second)
			if workloadReads != 1 {
				t.Fatalf("second-pass workload reads = %d, want 1", workloadReads)
			}
			wantLookups := 1
			if stopController {
				wantLookups = 0
			}
			if lookups != wantLookups {
				t.Fatalf("second-pass resource lookups = %d, want %d", lookups, wantLookups)
			}
			if stopController && fakeClock.Waiters() != 0 {
				t.Fatal("controller shutdown scheduled a second-pass retry")
			}
		})
	}
}

func TestWorkloadQueueHandlerClusterQueueUpdate(t *testing.T) {
	now := time.Now()
	cases := map[string]struct {
		objs []client.Object
		want []types.NamespacedName
	}{
		"workload reserved in the cluster queue after its local queue was deleted": {
			objs: []client.Object{
				utiltestingapi.MakeWorkload("reserved", "ns1").Queue("deleted-lq").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).Obj(),
				utiltestingapi.MakeWorkload("reserved-elsewhere", "ns2").Queue("other-lq").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other-cq").Obj(), now).Obj(),
			},
			want: []types.NamespacedName{{Namespace: "ns1", Name: "reserved"}},
		},
		"pending workload of a local queue in the cluster queue": {
			objs: []client.Object{
				utiltestingapi.MakeLocalQueue("lq", "ns1").ClusterQueue("cq").Obj(),
				utiltestingapi.MakeWorkload("pending", "ns1").Queue("lq").Obj(),
			},
			want: []types.NamespacedName{{Namespace: "ns1", Name: "pending"}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().WithObjects(tc.objs...).Build()
			cache := schdcache.New(cl)
			r := NewWorkloadReconciler(cl, qcache.NewManagerForUnitTests(cl, cache), cache, &utiltesting.EventRecorder{})
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()

			h := &workloadQueueHandler{r: r}
			h.Update(ctx, event.UpdateEvent{
				ObjectOld: utiltestingapi.MakeClusterQueue("cq").Obj(),
				ObjectNew: utiltestingapi.MakeClusterQueue("cq").StopPolicy(kueue.HoldAndDrain).Obj(),
			}, q)

			var got []types.NamespacedName
			for q.Len() > 0 {
				req, _ := q.Get()
				got = append(got, req.NamespacedName)
				q.Done(req)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.SortSlices(func(a, b types.NamespacedName) bool { return a.String() < b.String() })); diff != "" {
				t.Errorf("Unexpected reconcile requests (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestWorkloadEventHandlerInitialSyncDRAAdmittedWorkload(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, true)
	ctx, log := utiltesting.ContextWithLog(t)

	claimTemplate := utiltesting.MakeResourceClaimTemplate("gpu-template", "ns").
		DeviceRequest("", "gpu.example.com", 2).
		Obj()
	claimTemplate.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))

	deviceClass := testingdra.MakeDeviceClass("gpu.example.com").Obj()

	var templateUnavailable bool
	var missingTemplateLookups int
	var missingTemplateErr error
	cl := utiltesting.NewClientBuilder().
		WithObjects(claimTemplate, deviceClass, utiltestingapi.MakeClusterQueue("cq").Obj()).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isTemplate := obj.(*resourcev1.ResourceClaimTemplate); isTemplate && key == (client.ObjectKey{Namespace: "ns", Name: "missing-template"}) {
					missingTemplateLookups++
					missingTemplateErr = c.Get(ctx, key, obj, opts...)
					return missingTemplateErr
				}
				if key == client.ObjectKeyFromObject(claimTemplate) && templateUnavailable {
					return apierrors.NewServiceUnavailable("template cache not ready")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

	cache := schdcache.New(cl, schdcache.WithResourceMetrics(true))
	if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
		t.Fatal(err)
	}

	queues := qcache.NewManagerForUnitTests(cl, cache)
	if err := queues.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
		t.Fatal(err)
	}
	if err := queues.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()); err != nil {
		t.Fatal(err)
	}

	mapper := dra.NewResourceMapper()
	if err := mapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{
		{Name: "example.com/gpu", DeviceClassNames: []corev1.ResourceName{"gpu.example.com"}},
	}); err != nil {
		t.Fatal(err)
	}

	r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{}, WithDRAMapper(mapper))
	h := &workloadEventHandler{r: r, ctx: ctx}
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()

	// Pending DRA workload should be skipped in Create event and enqueued for reconciliation.
	pendingWL := utiltestingapi.MakeWorkload("pending-wl", "ns").
		Queue("lq").
		PodSets(*utiltestingapi.MakePodSet("main", 1).
			ResourceClaimTemplate("gpu", "gpu-template").
			Obj()).
		Obj()
	h.Create(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: pendingWL}, q)
	if len(queues.PendingWorkloadsInfo("cq")) != 0 {
		t.Errorf("Pending DRA workload was added to queue, expected skip")
	}

	// Admitted DRA workload should be reconstructed and inserted into cache directly on Create event.
	admittedWL := utiltestingapi.MakeWorkload("admitted-wl", "ns").
		Queue("lq").
		PodSets(*utiltestingapi.MakePodSet("main", 1).
			ResourceClaimTemplate("gpu", "gpu-template").
			Obj()).
		ReserveQuotaAt(&kueue.Admission{
			ClusterQueue: "cq",
			PodSetAssignments: []kueue.PodSetAssignment{
				{
					Name: "main",
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"example.com/gpu": "default-flavor",
					},
					ResourceUsage: corev1.ResourceList{"example.com/gpu": resource.MustParse("2")},
					Count:         new(int32(1)),
				},
			},
		}, time.Now()).
		Obj()

	admittedWL.CreationTimestamp = metav1.Now()
	h.Create(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: admittedWL}, q)

	cqSnapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cq := cqSnapshot.ClusterQueue("cq")
	if cq == nil {
		t.Fatal("ClusterQueue snapshot not found")
	}
	cachedWI := cq.Workloads[workload.Key(admittedWL)]
	if cachedWI == nil {
		t.Fatal("Admitted DRA workload was not added to cache during initial sync")
	}
	wantReqs := []workload.DRADeviceRequest{
		{
			PodSet:          "main",
			DeviceClass:     "gpu.example.com",
			LogicalResource: "example.com/gpu",
			CountPerPod:     2,
		},
	}
	if diff := cmp.Diff(wantReqs, cachedWI.DRADeviceRequests()); diff != "" {
		t.Errorf("Unexpected DRA device requests (-want, +got):\n%s", diff)
	}

	// A template can be created after a pending Workload was submitted. Even if
	// admission eventually succeeded, we cannot prove that a later same-name
	// template is its original source after restart.
	earlyWorkload := admittedWL.DeepCopy()
	earlyWorkload.CreationTimestamp = metav1.NewTime(claimTemplate.CreationTimestamp.Add(-time.Second))
	if reqs, err := r.getDRADeviceRequests(ctx, earlyWorkload); err != nil || len(reqs) != 0 {
		t.Fatalf("Expected no recovery from a template newer than its workload, got %v, %v", reqs, err)
	}

	t.Run("same creation second is reported as ambiguous", func(t *testing.T) {
		var logs []string
		logger := funcr.New(func(prefix, args string) { logs = append(logs, args) }, funcr.Options{Verbosity: 3})
		sameSecond := admittedWL.DeepCopy()
		sameSecond.CreationTimestamp = claimTemplate.CreationTimestamp
		if reqs, err := r.getDRADeviceRequests(ctrl.LoggerInto(ctx, logger), sameSecond); err != nil || len(reqs) != 0 {
			t.Fatalf("Expected ambiguous template recovery to be skipped, got %v, %v", reqs, err)
		}
		if !strings.Contains(strings.Join(logs, "\n"), "same creation timestamp") {
			t.Fatalf("Expected ambiguous recovery to be logged, got %v", logs)
		}
	})

	for name, modify := range map[string]func(*kueue.PodSetAssignment){
		"estimate exceeds reservation": func(a *kueue.PodSetAssignment) {
			a.ResourceUsage["example.com/gpu"] = resource.MustParse("1")
		},
		"resource missing": func(a *kueue.PodSetAssignment) {
			delete(a.ResourceUsage, "example.com/gpu")
		},
		"flavor missing": func(a *kueue.PodSetAssignment) {
			delete(a.Flavors, "example.com/gpu")
		},
	} {
		t.Run(name, func(t *testing.T) {
			wl := admittedWL.DeepCopy()
			modify(&wl.Status.Admission.PodSetAssignments[0])
			if reqs, err := r.getDRADeviceRequests(ctx, wl); err != nil || len(reqs) != 0 {
				t.Fatalf("Expected incompatible historical estimate to be skipped, got %v, %v", reqs, err)
			}
		})
	}

	retryingWL := admittedWL.DeepCopy()
	retryingWL.Name = "retrying-wl"
	templateUnavailable = true
	h.Create(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: retryingWL}, q)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(retryingWL)}
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()
	result, err := r.reconcileQuotaReserved(ctx, req, retryingWL, true, lq, "cq")
	if err != nil || result.RequeueAfter != 10*time.Second || !cache.DRADeviceRequestsMissing(log, retryingWL) {
		t.Fatalf("expected missing metrics with bounded retry, got %v, %v", result, err)
	}
	templateUnavailable = false
	result, err = r.reconcileQuotaReserved(ctx, req, retryingWL, true, lq, "cq")
	if err != nil || result.RequeueAfter != 0 || cache.DRADeviceRequestsMissing(log, retryingWL) {
		t.Fatalf("expected metrics recovered without additional retry, got %v, %v", result, err)
	}

	// Admitted DRA workload with missing claim template should still be added to cache (without DRA device requests).
	// DRA requests only feed metrics, not quota — so we must not block cache insertion on DRA extraction failure.
	admittedMissingTemplateWL := utiltestingapi.MakeWorkload("admitted-missing-template-wl", "ns").
		Queue("lq").
		PodSets(*utiltestingapi.MakePodSet("main", 1).
			ResourceClaimTemplate("gpu", "missing-template").
			Obj()).
		ReserveQuotaAt(&kueue.Admission{
			ClusterQueue: "cq",
			PodSetAssignments: []kueue.PodSetAssignment{
				{
					Name: "main",
					Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
						"example.com/gpu": "default-flavor",
					},
					ResourceUsage: corev1.ResourceList{"example.com/gpu": resource.MustParse("2")},
					Count:         new(int32(1)),
				},
			},
		}, time.Now()).
		Obj()

	admittedMissingTemplateWL.CreationTimestamp = metav1.Now()
	h.Create(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: admittedMissingTemplateWL}, q)
	if missingTemplateLookups == 0 {
		t.Fatal("missing ResourceClaimTemplate was not looked up")
	}
	if !apierrors.IsNotFound(missingTemplateErr) {
		t.Fatalf("Expected ResourceClaimTemplate lookup to return NotFound, got %v", missingTemplateErr)
	}

	cqSnapshot, err = cache.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cq = cqSnapshot.ClusterQueue("cq")
	cachedMissingWI := cq.Workloads[workload.Key(admittedMissingTemplateWL)]
	if cachedMissingWI == nil {
		t.Fatal("Admitted DRA workload with missing claim template was not added to cache")
	}
	if len(cachedMissingWI.DRADeviceRequests()) != 0 {
		t.Errorf("Expected no DRA device requests for workload with missing template, got %v", cachedMissingWI.DRADeviceRequests())
	}
	// Preserve startup behavior: a missing template without an observed reference
	// change is unknown, not a new periodic retry source.
	previousLookups := missingTemplateLookups
	missingReq := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(admittedMissingTemplateWL)}
	result, err = r.reconcileQuotaReserved(ctx, missingReq, admittedMissingTemplateWL, true, lq, "cq")
	if err != nil || result.RequeueAfter != 0 || missingTemplateLookups != previousLookups+1 || !cache.DRADeviceRequestsMissing(log, admittedMissingTemplateWL) {
		t.Fatalf("Expected startup NotFound to remain unknown without requeue, got %v, %v, lookups %d", result, err, missingTemplateLookups)
	}
}

func TestDRAReservationRecoveryAfterLeadershipAcquisition(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, true)
	const logical corev1.ResourceName = "example.com/gpu"
	const class = "gpu.example.com"
	cases := map[string]struct {
		failAtElection bool
		expire         bool
		newerTemplate  bool
	}{
		"recover follower reservation":            {},
		"retry transient failure after promotion": {failAtElection: true},
		"recovery window remains bounded":         {failAtElection: true, expire: true},
		"never attribute a newer template":        {newerTemplate: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { metrics.ClearClusterQueueDRADevicesReservedMetrics("dra-election-cq") })
			ctx, log := utiltesting.ContextWithLog(t)
			now := time.Now().Truncate(time.Second)
			fakeClock := testingclock.NewFakeClock(now)
			elected := make(chan struct{})
			role := roletracker.NewRoleTracker(elected)
			template := utiltesting.MakeResourceClaimTemplate("gpu-template", "ns").DeviceRequest("gpu", class, 2).Obj()
			template.CreationTimestamp = metav1.NewTime(now.Add(-time.Hour))
			if tc.newerTemplate {
				template.CreationTimestamp = metav1.NewTime(now.Add(time.Minute))
			}
			cq := utiltestingapi.MakeClusterQueue("dra-election-cq").ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(logical, "5").Obj()).Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			flavor := utiltestingapi.MakeResourceFlavor("default").Obj()
			pending := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").UID("uid").ResourceVersion("1").Generation(1).
				PodSets(*utiltestingapi.MakePodSet("main", 1).ResourceClaimTemplate("gpu", "gpu-template").Obj()).Obj()
			pending.CreationTimestamp = metav1.NewTime(now)
			reservation := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment("main").Count(1).Assignment(logical, "default", "2").Obj()).Obj()
			reserved := pending.DeepCopy()
			reserved.ResourceVersion = "2"
			reserved.Status.Admission = reservation
			workload.SetQuotaReservation(reserved, reservation, testingclock.NewFakeClock(now.Add(3*time.Minute)))
			// The follower sees an already-admitted reservation but never runs the delegate.
			reserved.Status.Conditions = append(reserved.Status.Conditions, metav1.Condition{
				Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue, Reason: "Admitted", Message: "Admitted",
				LastTransitionTime: metav1.NewTime(now.Add(3 * time.Minute)),
			})
			reads := 0
			fail := tc.failAtElection
			cl := utiltesting.NewClientBuilder().WithObjects(template, testingdra.MakeDeviceClass(class).Obj(), cq, lq, flavor, reserved).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*resourcev1.ResourceClaimTemplate); ok {
						reads++
						if fail {
							return apierrors.NewServiceUnavailable("template cache not ready")
						}
					}
					return c.Get(ctx, key, obj, opts...)
				}}).Build()
			cache := schdcache.New(cl, schdcache.WithResourceMetrics(true), schdcache.WithRoleTracker(role))
			cache.AddOrUpdateResourceFlavor(log, flavor)
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			queues := qcache.NewManagerForUnitTests(cl, cache, qcache.WithPreemptionExpectations(preemptexpectations.New()))
			if err := queues.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := queues.AddLocalQueue(ctx, lq); err != nil {
				t.Fatal(err)
			}
			mapper := dra.NewResourceMapper()
			if err := mapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{Name: logical, DeviceClassNames: []corev1.ResourceName{class}}}); err != nil {
				t.Fatal(err)
			}
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{}, WithDRAMapper(mapper), WithWorkloadRoleTracker(role), func(r *WorkloadReconciler) { r.clock = fakeClock })
			h := &workloadEventHandler{r: r, ctx: ctx}
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()
			h.Create(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: pending}, q)
			fakeClock.Step(3 * time.Minute)
			h.Update(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: pending, ObjectNew: reserved}, q)
			if !cache.DRADeviceRequestsMissing(log, reserved) {
				t.Fatal("expected follower cache reservation with missing requests")
			}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(reserved)}
			leaderAware := &leaderAwareReconciler{elected: elected, client: cl, delegate: r, objectPrototype: &kueue.Workload{}, requeueDuration: 15 * time.Second}
			if result, err := leaderAware.Reconcile(ctx, req); err != nil || result.RequeueAfter != 15*time.Second || reads != 0 {
				t.Fatalf("follower reconciliation = %v, %v, reads %d", result, err, reads)
			}
			fakeClock.Step(5 * time.Minute)
			close(elected)
			role.Start(ctx, log)
			if got := role.GetRole(); got != roletracker.RoleLeader {
				t.Fatalf("role = %s", got)
			}
			result, err := leaderAware.Reconcile(ctx, req)
			wantRetry := time.Duration(0)
			if tc.failAtElection {
				wantRetry = 10 * time.Second
			}
			if err != nil || result.RequeueAfter != wantRetry || reads != 1 {
				t.Fatalf("first leader reconciliation = %v, %v, reads %d; want retry %v and one read", result, err, reads, wantRetry)
			}
			if tc.failAtElection {
				fail = false
				if tc.expire {
					fakeClock.Step(3 * time.Minute)
				} else {
					fakeClock.Step(10 * time.Second)
				}
				if result, err = leaderAware.Reconcile(ctx, req); err != nil || result.RequeueAfter != 0 {
					t.Fatalf("second leader reconciliation = %v, %v", result, err)
				}
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			wi := snapshot.ClusterQueue(kueue.ClusterQueueReference(cq.Name)).Workloads[workload.Key(reserved)]
			if wi == nil {
				t.Fatal("quota reservation disappeared")
			}
			if diff := cmp.Diff(reservation, wi.Obj.Status.Admission); diff != "" {
				t.Errorf("quota reservation changed: %s", diff)
			}
			var want []workload.DRADeviceRequest
			if !tc.expire && !tc.newerTemplate {
				want = []workload.DRADeviceRequest{{PodSet: "main", DeviceClass: class, LogicalResource: logical, CountPerPod: 2}}
			}
			if diff := cmp.Diff(want, wi.DRADeviceRequests()); diff != "" {
				t.Errorf("DRA requests (-want,+got): %s", diff)
			}
			labels := map[string]string{"cluster_queue": cq.Name, "device_class": class, "flavor": "default", "replica_role": roletracker.RoleLeader}
			points := testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueDRADevicesReserved, labels)
			if len(want) == 0 {
				if len(points) != 0 {
					t.Errorf("unexpected leader gauge: %v", points)
				}
			} else if len(points) != 1 || points[0].Value != 2 {
				t.Errorf("expected leader gauge 2, got %v", points)
			}
		})
	}
}

func TestWorkloadEventHandlerDRAReservationRefreshAfterStartup(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, true)
	const logical corev1.ResourceName = "example.com/gpu"
	const (
		classA = "class-a.example.com"
		classB = "class-b.example.com"
	)
	oldRequests := []workload.DRADeviceRequest{{PodSet: "main", DeviceClass: classA, LogicalResource: logical, CountPerPod: 2}}
	newRequests := []workload.DRADeviceRequest{{PodSet: "main", DeviceClass: classB, LogicalResource: logical, CountPerPod: 2}}
	freshRequests := []workload.DRADeviceRequest{{PodSet: "main", DeviceClass: classB, LogicalResource: logical, CountPerPod: 1}}
	cases := map[string]struct {
		newerTemplate       bool
		readFailure         bool
		notFound            bool
		preloaded           bool
		advanceDuringLookup int
		freshDuringLookup   int
		transition          string
		wantBReads          int
		wantRequests        []workload.DRADeviceRequest
		wantFinalRequests   []workload.DRADeviceRequest
		wantFinalBReads     int
		wantFinalAReads     int
		wantFinalAGauge     float64
		wantFinalBGauge     float64
	}{
		"recover new reservation": {wantBReads: 1, wantRequests: newRequests, wantFinalRequests: newRequests,
			wantFinalBReads: 1, wantFinalAReads: 1, wantFinalBGauge: 2},
		"leave newer template unknown": {newerTemplate: true, wantBReads: 1, wantFinalBReads: 1, wantFinalAReads: 1},
		"retry failed lookup without another event": {readFailure: true, transition: "scheduled retry", wantBReads: 1, wantFinalRequests: newRequests,
			wantFinalBReads: 3, wantFinalAReads: 1, wantFinalBGauge: 2},
		"retry informer NotFound without another event": {readFailure: true, notFound: true, transition: "scheduled retry", wantBReads: 1, wantFinalRequests: newRequests,
			wantFinalBReads: 3, wantFinalAReads: 1, wantFinalBGauge: 2},
		"NotFound remains bounded even if the template later appears": {readFailure: true, notFound: true, transition: "expire",
			wantBReads: 1, wantFinalBReads: 2, wantFinalAReads: 1},
		"NotFound followed by a newer template remains unknown": {readFailure: true, notFound: true, newerTemplate: true, transition: "scheduled retry",
			wantBReads: 1, wantFinalBReads: 3, wantFinalAReads: 1},
		"retry survives metadata updates": {readFailure: true, wantBReads: 1, wantFinalRequests: newRequests,
			wantFinalBReads: 3, wantFinalAReads: 1, wantFinalBGauge: 2},
		"preserve already supplied requests": {preloaded: true, wantRequests: newRequests, wantFinalRequests: newRequests,
			wantFinalAReads: 1, wantFinalBGauge: 2},
		"another cache version arrives during event lookup": {advanceDuringLookup: 1, wantBReads: 1,
			wantFinalRequests: newRequests, wantFinalBReads: 2, wantFinalAReads: 1, wantFinalBGauge: 2},
		"another cache version arrives during retry": {readFailure: true, advanceDuringLookup: 2, wantBReads: 1,
			wantFinalRequests: newRequests, wantFinalBReads: 3, wantFinalAReads: 1, wantFinalBGauge: 2},
		"metadata updates do not extend the recovery window": {readFailure: true, transition: "expire",
			wantBReads: 1, wantFinalBReads: 2, wantFinalAReads: 1},
		"replacement UID does not inherit the recovery window": {readFailure: true, transition: "replace UID",
			wantBReads: 1, wantFinalBReads: 2, wantFinalAReads: 1},
		"quota release ends recovery": {readFailure: true, transition: "release and readmit",
			wantBReads: 1, wantFinalBReads: 2, wantFinalAReads: 1},
		"new references get their own recovery window": {readFailure: true, transition: "new references",
			wantBReads: 1, wantFinalRequests: oldRequests, wantFinalBReads: 2, wantFinalAReads: 4, wantFinalAGauge: 2},
		"fresh requests end scheduled recovery": {readFailure: true, transition: "fresh requests",
			wantBReads: 1, wantFinalRequests: newRequests, wantFinalBReads: 2, wantFinalAReads: 1, wantFinalBGauge: 2},
		"fresh requests arriving during retry win": {readFailure: true, freshDuringLookup: 2, wantBReads: 1,
			wantFinalRequests: freshRequests, wantFinalBReads: 2, wantFinalAReads: 1, wantFinalBGauge: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { metrics.ClearClusterQueueDRADevicesReservedMetrics("dra-reconnect-cq") })
			ctx, log := utiltesting.ContextWithLog(t)
			now := time.Now().Truncate(time.Second)
			fakeClock := testingclock.NewFakeClock(now)
			templateA := utiltesting.MakeResourceClaimTemplate("template-a", "ns").DeviceRequest("gpu", classA, 2).Obj()
			templateA.CreationTimestamp = metav1.NewTime(now.Add(-2 * time.Hour))
			templateB := utiltesting.MakeResourceClaimTemplate("template-b", "ns").DeviceRequest("gpu", classB, 2).Obj()
			templateB.CreationTimestamp = templateA.CreationTimestamp
			if tc.newerTemplate {
				templateB.CreationTimestamp = metav1.NewTime(now.Add(-30 * time.Minute))
			}
			cq := utiltestingapi.MakeClusterQueue("dra-reconnect-cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(logical, "5").Obj()).Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			flavor := utiltestingapi.MakeResourceFlavor("default").Obj()
			aReads, bReads := 0, 0
			failAReads, failReads := false, tc.readFailure
			var cache *schdcache.Cache
			var lookupWorkload, apiWorkload *kueue.Workload
			oldLabels := map[string]string{"cluster_queue": cq.Name, "device_class": classA, "flavor": "default", "replica_role": roletracker.RoleFollower}
			newLabels := map[string]string{"cluster_queue": cq.Name, "device_class": classB, "flavor": "default", "replica_role": roletracker.RoleFollower}
			cl := utiltesting.NewClientBuilder().
				WithObjects(templateA, templateB, testingdra.MakeDeviceClass(classA).Obj(), testingdra.MakeDeviceClass(classB).Obj(), cq, lq, flavor).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if w, isWorkload := obj.(*kueue.Workload); isWorkload && apiWorkload != nil && key == client.ObjectKeyFromObject(apiWorkload) {
							apiWorkload.DeepCopyInto(w)
							return nil
						}
						if _, isTemplate := obj.(*resourcev1.ResourceClaimTemplate); isTemplate && key == client.ObjectKeyFromObject(templateA) {
							aReads++
							if failAReads {
								return apierrors.NewServiceUnavailable("template A cache not ready")
							}
						}
						if _, isTemplate := obj.(*resourcev1.ResourceClaimTemplate); isTemplate && key == client.ObjectKeyFromObject(templateB) {
							bReads++
							if points := testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueDRADevicesReserved, oldLabels); len(points) != 1 || points[0].Value != 0 {
								t.Errorf("Stale old-class gauge must be cleared before lookup, got %v", points)
							}
							if bReads == tc.advanceDuringLookup {
								if !cache.AddOrUpdateWorkload(ctx, log, lookupWorkload) {
									t.Fatal("expected a newer version to be cached during the template lookup")
								}
							}
							if bReads == tc.freshDuringLookup {
								if !cache.AddOrUpdateWorkload(ctx, log, lookupWorkload, workload.WithDRADeviceRequests(freshRequests)) {
									t.Fatal("expected fresh requests to be cached during the retry lookup")
								}
							}
							if failReads {
								if tc.notFound {
									return apierrors.NewNotFound(resourcev1.Resource("resourceclaimtemplates"), key.Name)
								}
								return apierrors.NewServiceUnavailable("template cache not ready")
							}
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			role := roletracker.NewFakeRoleTracker(roletracker.RoleFollower)
			cache = schdcache.New(cl, schdcache.WithResourceMetrics(true), schdcache.WithRoleTracker(role))
			cache.AddOrUpdateResourceFlavor(log, flavor)
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			queues := qcache.NewManagerForUnitTests(cl, cache, qcache.WithPreemptionExpectations(preemptexpectations.New()))
			if err := queues.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := queues.AddLocalQueue(ctx, lq); err != nil {
				t.Fatal(err)
			}
			mapper := dra.NewResourceMapper()
			if err := mapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{Name: logical, DeviceClassNames: []corev1.ResourceName{classA, classB}}}); err != nil {
				t.Fatal(err)
			}
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{}, WithDRAMapper(mapper),
				WithWorkloadRoleTracker(role), func(r *WorkloadReconciler) { r.clock = fakeClock })
			h := &workloadEventHandler{r: r, ctx: ctx}
			q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer q.ShutDown()
			reservation := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment("main").Count(1).Assignment(logical, "default", "2").Obj()).Obj()
			old := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").UID("uid").ResourceVersion("1").Generation(1).
				PodSets(*utiltestingapi.MakePodSet("main", 1).ResourceClaimTemplate("gpu", "template-a").Obj()).
				ReserveQuotaAt(reservation.DeepCopy(), now).AdmittedAt(true, now)
			old.CreationTimestamp = metav1.NewTime(now.Add(-time.Hour))
			checkRequests := func(wl *kueue.Workload, want []workload.DRADeviceRequest) {
				t.Helper()
				snapshot, err := cache.Snapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				wi := snapshot.ClusterQueue(kueue.ClusterQueueReference(cq.Name)).Workloads[workload.Key(wl)]
				if wi == nil {
					t.Fatal("expected cached quota reservation")
				}
				if wi.Obj.UID != wl.UID {
					t.Errorf("Cached UID = %q, want %q", wi.Obj.UID, wl.UID)
				}
				if wi.Obj.ResourceVersion != wl.ResourceVersion {
					t.Errorf("Cached resourceVersion = %q, want %q", wi.Obj.ResourceVersion, wl.ResourceVersion)
				}
				if diff := cmp.Diff(want, wi.DRADeviceRequests()); diff != "" {
					t.Errorf("Unexpected DRA requests (-want,+got):\n%s", diff)
				}
				if diff := cmp.Diff(wl.Status.Admission, wi.Obj.Status.Admission); diff != "" {
					t.Errorf("Changed quota reservation (-want,+got):\n%s", diff)
				}
			}
			h.Create(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: old.Obj()}, q)
			if q.Len() != 1 {
				t.Fatalf("Expected one initial reconciliation, got %d", q.Len())
			}
			initial, shutdown := q.Get()
			if shutdown || initial.NamespacedName != client.ObjectKeyFromObject(old.Obj()) {
				t.Fatalf("Expected initial reconciliation for the Workload, got %v", initial)
			}
			q.Done(initial)
			q.Forget(initial)
			// This test models an already-active controller, so start the original
			// recovery window with its initial reconciliation before advancing time.
			apiWorkload = old.Obj()
			if result, err := r.Reconcile(ctx, initial); err != nil || result.RequeueAfter != 0 {
				t.Fatalf("initial reconciliation = %v, %v", result, err)
			}
			checkRequests(old.Obj(), oldRequests)
			if points := testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueDRADevicesReserved, oldLabels); len(points) != 1 || points[0].Value != 2 {
				t.Fatalf("Expected initial old-class gauge of 2, got %v", points)
			}

			fakeClock.Step(3 * time.Minute)
			if !fakeClock.Now().After(r.draMetricRestoreDeadline()) {
				t.Fatal("expected startup restoration window to be over")
			}
			next := old.Clone().ResourceVersion("4").Generation(2).
				PodSets(*utiltestingapi.MakePodSet("main", 1).ResourceClaimTemplate("gpu", "template-b").Obj()).
				ReserveQuotaAt(reservation.DeepCopy(), fakeClock.Now()).AdmittedAt(true, fakeClock.Now()).Obj()
			if tc.preloaded && !cache.AddOrUpdateWorkload(ctx, log, next, workload.WithDRADeviceRequests(newRequests)) {
				t.Fatal("expected fresh requests to be in cache before event")
			}
			current := next
			if tc.advanceDuringLookup != 0 {
				lookupWorkload = next.DeepCopy()
				lookupWorkload.ResourceVersion = "5"
				if tc.advanceDuringLookup == 1 {
					current = lookupWorkload
				}
			}
			if tc.freshDuringLookup != 0 {
				lookupWorkload = next.DeepCopy()
			}
			// A relist can skip the released quota and pending generations of this Workload.
			h.Update(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: old.Obj(), ObjectNew: next}, q)
			if q.Len() != 1 {
				t.Fatalf("Expected workload reconciliation to be enqueued, got %d requests", q.Len())
			}
			checkRequests(current, tc.wantRequests)
			if points := testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueDRADevicesReserved, oldLabels); len(points) != 1 || points[0].Value != 0 {
				t.Errorf("Expected stale old-class gauge to be zero, got %v", points)
			}
			points := testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueDRADevicesReserved, newLabels)
			if len(tc.wantRequests) == 0 {
				if len(points) != 0 || !cache.DRADeviceRequestsMissing(log, current) {
					t.Errorf("Unknown template must remain missing, got %v", points)
				}
			} else if len(points) != 1 || points[0].Value != 2 || cache.DRADeviceRequestsMissing(log, current) {
				t.Errorf("Expected recovered new-class gauge of 2, got %v", points)
			}
			if bReads != tc.wantBReads {
				t.Errorf("Template B lookups = %d, want %d", bReads, tc.wantBReads)
			}

			reconcileReservation := func(wl *kueue.Workload, wantRetry time.Duration) {
				t.Helper()
				req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(wl)}
				apiWorkload = wl
				result, err := r.Reconcile(ctx, req)
				if err != nil || result.RequeueAfter != wantRetry {
					t.Errorf("Quota reconciliation = %v, %v; want requeue after %v", result, err, wantRetry)
				}
			}
			if tc.readFailure {
				// A retryable read error, or a successful read rejected because its
				// exact resourceVersion became stale, schedules another attempt.
				if tc.advanceDuringLookup == 2 || tc.freshDuringLookup == 2 {
					failReads = false
				}
				wantRetry := 10 * time.Second
				var wantAfterRetry []workload.DRADeviceRequest
				if tc.freshDuringLookup == 2 {
					wantRetry = 0
					wantAfterRetry = freshRequests
				}
				reconcileReservation(current, wantRetry)
				if tc.advanceDuringLookup == 2 {
					current = lookupWorkload
				}
				checkRequests(current, wantAfterRetry)
				if bReads != 2 {
					t.Errorf("Expected two B reads before the next attempt, got %d", bReads)
				}
			}
			failReads = false
			meta := current.DeepCopy()
			meta.ResourceVersion = "6"
			meta.Labels = map[string]string{"changed": "metadata"}
			switch tc.transition {
			case "expire":
				fakeClock.Step(90 * time.Second)
			case "replace UID":
				meta.UID = "replacement-uid"
			case "release and readmit":
				workload.UnsetQuotaReservationWithCondition(meta, "Released", "Quota released", fakeClock.Now())
				h.Update(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: current, ObjectNew: meta}, q)
				pending := meta
				meta = current.DeepCopy()
				meta.ResourceVersion = "7"
				current = pending
			case "new references":
				fakeClock.Step(110 * time.Second)
				failAReads = true
				meta.Generation++
				meta.Spec.PodSets = []kueue.PodSet{*utiltestingapi.MakePodSet("main", 1).ResourceClaimTemplate("gpu", "template-a").Obj()}
			case "fresh requests":
				if !cache.AddOrUpdateWorkload(ctx, log, meta, workload.WithDRADeviceRequests(newRequests)) {
					t.Fatal("expected newly supplied requests to be cached")
				}
			}
			if tc.transition == "scheduled retry" {
				// A delayed reconcile must recover without relying on another informer event.
				meta = current
			} else {
				beforeUpdateBReads := bReads
				h.Update(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: current, ObjectNew: meta}, q)
				if bReads != beforeUpdateBReads {
					t.Errorf("Unchanged B references caused another lookup on the event: got %d, want %d", bReads, beforeUpdateBReads)
				}
			}
			switch tc.transition {
			case "expire":
				fakeClock.Step(31 * time.Second)
			case "new references":
				checkRequests(meta, nil)
				reconcileReservation(meta, 10*time.Second)
				// A has a new window, not the almost-expired B deadline.
				fakeClock.Step(11 * time.Second)
				failAReads = false
			default:
				fakeClock.Step(10 * time.Second)
			}
			reconcileReservation(meta, 0)
			if tc.notFound && tc.newerTemplate {
				// The now-visible newer template cannot prove historical usage,
				// and subsequent reconciliation must not start another lookup.
				fakeClock.Step(10 * time.Second)
				reconcileReservation(meta, 0)
			}
			checkRequests(meta, tc.wantFinalRequests)
			if bReads != tc.wantFinalBReads || aReads != tc.wantFinalAReads {
				t.Errorf("Final template lookups A=%d B=%d, want A=%d B=%d", aReads, bReads, tc.wantFinalAReads, tc.wantFinalBReads)
			}
			if points := testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueDRADevicesReserved, oldLabels); len(points) != 1 || points[0].Value != tc.wantFinalAGauge {
				t.Errorf("Final A gauge = %v, want %g", points, tc.wantFinalAGauge)
			}
			points = testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueDRADevicesReserved, newLabels)
			if tc.wantFinalBGauge == 0 {
				if len(points) != 0 {
					t.Errorf("Unexpected B gauge: %v", points)
				}
			} else if len(points) != 1 || points[0].Value != tc.wantFinalBGauge {
				t.Errorf("Final B gauge = %v, want %g", points, tc.wantFinalBGauge)
			}
		})
	}
}

func TestEarliestDRAWorkloadRecheck(t *testing.T) {
	if got := earliestWorkloadRecheck(250*time.Millisecond, 3*time.Second, 10*time.Second); got != 250*time.Millisecond {
		t.Fatalf("DRA retry delayed the workload deadline: %v", got)
	}
	if got := earliestWorkloadRecheck(0, 0, 10*time.Second); got != 10*time.Second {
		t.Fatalf("DRA retry should run without a workload deadline: %v", got)
	}
}

func TestDRAReservationRecoveryForCoveredSlice(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, true)
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
	const logical corev1.ResourceName = "example.com/gpu"
	const class = "gpu.example.com"
	for _, failInitialRecovery := range []bool{false, true} {
		name := "recover during ClusterQueue startup"
		if failInitialRecovery {
			name = "retry after template reader recovers"
		}
		t.Run(name, func(t *testing.T) {
			t.Cleanup(func() { metrics.ClearClusterQueueDRADevicesReservedMetrics("cq-slices") })
			ctx, log := utiltesting.ContextWithLog(t)
			now := time.Now().Truncate(time.Second)
			fakeClock := testingclock.NewFakeClock(now)
			template := utiltesting.MakeResourceClaimTemplate("gpu-template", "ns").DeviceRequest("gpu", class, 1).Obj()
			template.CreationTimestamp = metav1.NewTime(now.Add(-time.Hour))
			cq := utiltestingapi.MakeClusterQueue("cq-slices").ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(logical, "10").Obj()).Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			flavor := utiltestingapi.MakeResourceFlavor("default").Obj()
			base := utiltestingapi.MakeWorkload("", "ns").Queue("lq").
				Annotation(kueue.WorkloadSliceNameAnnotation, "old").
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job", "job-uid").
				Creation(now)
			makeSlice := func(name string, count int, usage string) *utiltestingapi.WorkloadWrapper {
				return base.Clone().Name(name).ResourceVersion("1").
					PodSets(*utiltestingapi.MakePodSet("main", count).ResourceClaimTemplate("gpu", "gpu-template").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment("main").Count(int32(count)).Assignment(logical, "default", usage).Obj()).Obj(), now).AdmittedAt(true, now)
			}
			old := makeSlice("old", 2, "2").UID("old-uid").Obj()
			replacement := makeSlice("new", 3, "3").UID("new-uid").Annotation(constants.WorkloadSliceReplacementForAnnotation, "ns/old").Obj()
			fail := failInitialRecovery
			cl := utiltesting.NewClientBuilder().WithObjects(template, testingdra.MakeDeviceClass(class).Obj(), cq, lq, flavor, old, replacement).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*resourcev1.ResourceClaimTemplate); ok && fail {
						return apierrors.NewServiceUnavailable("template cache not ready")
					}
					return c.Get(ctx, key, obj, opts...)
				}}).Build()
			role := roletracker.NewFakeRoleTracker(roletracker.RoleFollower)
			cache := schdcache.New(cl, schdcache.WithResourceMetrics(true), schdcache.WithRoleTracker(role))
			cache.AddOrUpdateResourceFlavor(log, flavor)
			queues := qcache.NewManagerForUnitTests(cl, cache)
			mapper := dra.NewResourceMapper()
			if err := mapper.PopulateFromConfiguration([]configapi.DeviceClassMapping{{Name: logical, DeviceClassNames: []corev1.ResourceName{class}}}); err != nil {
				t.Fatal(err)
			}
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{}, WithDRAMapper(mapper), WithWorkloadRoleTracker(role), func(r *WorkloadReconciler) { r.clock = fakeClock })
			cache.SetDRADeviceRequestLoader(r.getDRADeviceRequests)
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := queues.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := queues.AddLocalQueue(ctx, lq); err != nil {
				t.Fatal(err)
			}
			if failInitialRecovery {
				fail = false
				for _, wl := range []*kueue.Workload{old, replacement} {
					if result, err := r.reconcileQuotaReserved(
						ctx,
						reconcile.Request{NamespacedName: client.ObjectKeyFromObject(wl)},
						wl, true, lq, kueue.ClusterQueueReference(cq.Name),
					); err != nil || result.RequeueAfter != 0 {
						t.Fatalf("reconcile %s: %v, %v", wl.Name, result, err)
					}
				}
			}
			labels := map[string]string{"cluster_queue": cq.Name, "device_class": class, "flavor": "default", "replica_role": roletracker.RoleFollower}
			check := func(want float64, wantWL *kueue.Workload) {
				t.Helper()
				if points := testingmetrics.CollectFilteredGaugeVec(metrics.ClusterQueueDRADevicesReserved, labels); len(points) != 1 || points[0].Value != want {
					t.Errorf("reserved DRA gauge = %v, want %g", points, want)
				}
				snapshot, err := cache.Snapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				workloads := snapshot.ClusterQueue(kueue.ClusterQueueReference(cq.Name)).Workloads
				if len(workloads) != 1 || workloads[workload.Key(wantWL)] == nil {
					t.Fatalf("expected only %s to hold quota, got %v", wantWL.Name, workloads)
				}
				if diff := cmp.Diff(wantWL.Status.Admission, workloads[workload.Key(wantWL)].Obj.Status.Admission); diff != "" {
					t.Errorf("quota reservation changed: %s", diff)
				}
			}
			check(3, replacement)
			if err := cache.DeleteWorkload(log, workload.Key(replacement)); err != nil {
				t.Fatal(err)
			}
			check(2, old)
		})
	}
}
