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
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/dra"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
)

func TestWorkloadQueueTakeover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, _ := utiltesting.ContextWithLog(t)
		q := &workloadQueue{PriorityQueue: priorityqueue.New[reconcile.Request](""), started: make(chan struct{})}
		defer q.ShutDown()
		live := utiltestingapi.MakeWorkload("live", "ns").Obj()
		deleted := utiltestingapi.MakeWorkload("deleted", "ns").Obj()
		old := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(deleted)}
		duringList := reconcile.Request{Namespace: "ns", Name: "during-list"}
		cl := utiltesting.NewClientBuilder().WithObjects(live, deleted).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					err := c.List(ctx, list, opts...)
					// This key is absent from the snapshot. Live delivery must
					// already be enabled, including the original priority.
					go q.AddWithOpts(priorityqueue.AddOpts{Priority: new(1)}, duringList)
					return err
				},
			}).Build()
		q.Add(old)
		q.AddAfter(old, time.Second)
		q.AddRateLimited(old)
		q.AddWithOpts(priorityqueue.AddOpts{}, old)
		if err := cl.Delete(ctx, deleted); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() { result <- q.replay(ctx, cl) }()
		synctest.Wait()
		if q.Len() != 0 || q.NumRequeues(old) != 0 {
			t.Fatal("follower retained requests or retry history")
		}
		want := map[reconcile.Request]int{
			duringList: 1,
			{NamespacedName: client.ObjectKeyFromObject(live)}: 0,
		}
		for range 2 {
			got, priority, shutdown := q.GetWithPriority()
			if expected, found := want[got]; shutdown || !found || priority != expected {
				t.Fatalf("unexpected request (%v, %d, %t), remaining %v", got, priority, shutdown, want)
			}
			delete(want, got)
			q.Done(got)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := q.Len(); got != 0 {
			t.Errorf("got %d unexpected requests after takeover", got)
		}
	})
}

func TestWorkloadQueueReplayWindow(t *testing.T) {
	for name, tc := range map[string]struct {
		cancel bool
	}{
		"refill on dequeue even when a reconcile is blocked": {},
		"cancel while waiting for refill":                    {cancel: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, _ := utiltesting.ContextWithLog(t)
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				q := &workloadQueue{PriorityQueue: priorityqueue.New[reconcile.Request](""), started: make(chan struct{})}
				defer q.ShutDown()
				var objects []client.Object
				want := sets.New[reconcile.Request]()
				for i := range 2*workloadReplayWindow + 1 {
					wl := utiltestingapi.MakeWorkload(fmt.Sprintf("wl-%03d", i), "ns").Obj()
					objects = append(objects, wl)
					want.Insert(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(wl)})
				}
				cl := utiltesting.NewClientBuilder().WithObjects(objects...).Build()
				result := make(chan error, 1)
				go func() { result <- q.replay(ctx, cl) }()
				take := func() reconcile.Request {
					t.Helper()
					key, priority, shutdown := q.GetWithPriority()
					if shutdown || priority != 0 || !want.Has(key) {
						t.Fatalf("unexpected replay request (%v, %d, %t)", key, priority, shutdown)
					}
					want.Delete(key)
					return key
				}
				checkDepth := func(depth int) {
					t.Helper()
					synctest.Wait()
					if got := q.Len(); got != depth {
						t.Fatalf("queue depth %d, want %d", got, depth)
					}
				}
				slow := take()
				defer q.Done(slow)
				checkDepth(workloadReplayWindow - 1)
				if tc.cancel {
					cancel()
					if err := <-result; err != nil {
						t.Fatal(err)
					}
					checkDepth(workloadReplayWindow - 1)
					return
				}
				for range workloadReplayWindow/2 - 2 {
					q.Done(take())
				}
				live := reconcile.Request{Namespace: "ns", Name: "other"}
				q.AddWithOpts(priorityqueue.AddOpts{Priority: new(1)}, live)
				if key, shutdown := q.Get(); shutdown || key != live {
					t.Fatalf("got (%v, %t), want live key", key, shutdown)
				}
				q.Done(live)
				checkDepth(workloadReplayWindow/2 + 1)
				q.Done(take())
				checkDepth(workloadReplayWindow)
				for len(want) > 0 {
					q.Done(take())
				}
				if err := <-result; err != nil {
					t.Fatal(err)
				}
				checkDepth(0)
			})
		})
	}
}

func TestWorkloadQueueReplayFailure(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	want := errors.New("cache unavailable")
	cl := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return want },
	}).Build()
	q := &workloadQueue{started: make(chan struct{})}
	close(q.started)
	if err := q.replay(ctx, cl); !errors.Is(err, want) {
		t.Fatalf("replay error = %v, want %v", err, want)
	}
}

func TestWorkloadQueueLiveEvents(t *testing.T) {
	for name, tc := range map[string]struct {
		trigger func(context.Context, *WorkloadReconciler, *workloadQueue, *kueue.Workload)
		delay   time.Duration
		retries int
	}{
		"template": {
			trigger: func(ctx context.Context, r *WorkloadReconciler, q *workloadQueue, _ *kueue.Workload) {
				h := resourceClaimTemplateHandler{r: r}
				h.Create(ctx, event.CreateEvent{Object: utiltesting.MakeResourceClaimTemplate("template", "ns").Obj()}, q)
			},
			delay: time.Second,
		},
		"device class": {
			trigger: func(ctx context.Context, r *WorkloadReconciler, q *workloadQueue, _ *kueue.Workload) {
				h := deviceClassHandler{r: r}
				h.Create(ctx, event.CreateEvent{Object: testingdra.MakeDeviceClass("dc").Obj()}, q)
			},
			delay: time.Second,
		},
		"ready event supersedes delay": {
			trigger: func(ctx context.Context, _ *WorkloadReconciler, q *workloadQueue, wl *kueue.Workload) {
				q.AddAfter(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(wl)}, time.Second)
				h := draEventHandler{}
				h.Generic(ctx, event.TypedGenericEvent[*kueue.Workload]{Object: wl}, q)
			},
		},
		"rate limited retry": {
			trigger: func(_ context.Context, _ *WorkloadReconciler, q *workloadQueue, wl *kueue.Workload) {
				q.AddRateLimited(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(wl)})
			},
			delay:   5 * time.Millisecond,
			retries: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, _ := utiltesting.ContextWithLog(t)
				wl := utiltestingapi.MakeWorkload("live", "ns").Queue("lq").
					PodSets(*utiltestingapi.MakePodSet("main", 1).ResourceClaimTemplate("gpu", "template").Obj()).Obj()
				cl := utiltesting.NewClientBuilder().WithObjects(wl).
					WithIndex(&kueue.Workload{}, indexer.WorkloadResourceClaimTemplateKey, indexer.IndexWorkloadResourceClaimTemplates).
					WithIndex(&kueue.Workload{}, indexer.WorkloadQuotaReservedKey, indexer.IndexWorkloadQuotaReserved).
					WithIndex(&kueue.Workload{}, indexer.WorkloadExtendedResourceKey, indexer.IndexWorkloadExtendedResources).
					WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
				r := &WorkloadReconciler{client: cl, draBackedResources: dra.NewExtendedResourceCache()}
				q := &workloadQueue{PriorityQueue: priorityqueue.New[reconcile.Request](""), started: make(chan struct{})}
				defer q.ShutDown()
				key := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(wl)}
				tc.trigger(ctx, r, q, wl)
				time.Sleep(time.Second)
				synctest.Wait()
				if q.Len() != 0 || q.NumRequeues(key) != 0 {
					t.Fatal("follower retained requests")
				}
				result := make(chan error, 1)
				go func() { result <- q.replay(ctx, cl) }()
				got, shutdown := q.Get()
				if shutdown || got != key {
					t.Fatalf("expected replay of %v, got %v", key, got)
				}
				q.Done(got)
				if err := <-result; err != nil {
					t.Fatal(err)
				}

				tc.trigger(ctx, r, q, wl)
				synctest.Wait()
				if tc.delay > 0 {
					time.Sleep(tc.delay - time.Nanosecond)
					synctest.Wait()
					if q.Len() != 0 {
						t.Fatal("live request became ready too early")
					}
					time.Sleep(time.Nanosecond)
				}
				synctest.Wait()
				if q.Len() != 1 {
					t.Fatal("live request missing")
				}
				got, shutdown = q.Get()
				if shutdown || got != key || q.NumRequeues(got) != tc.retries {
					t.Fatalf("got key %v with %d retries, want %v with %d retries", got, q.NumRequeues(got), key, tc.retries)
				}

				q.Forget(got)
				q.Done(got)
				time.Sleep(time.Second)
				synctest.Wait()
				if q.Len() != 0 || q.NumRequeues(key) != 0 {
					t.Fatal("unexpected delayed duplicate or retry history")
				}
			})
		})
	}
}

func TestWorkloadQueueConcurrentWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, _ := utiltesting.ContextWithLog(t)
		q := &workloadQueue{PriorityQueue: priorityqueue.New[reconcile.Request](""), started: make(chan struct{})}
		defer q.ShutDown()
		const count = 4*workloadReplayWindow + 1
		objects := make([]client.Object, count)
		want := sets.New[reconcile.Request]()
		for i := range objects {
			objects[i] = utiltestingapi.MakeWorkload(fmt.Sprintf("wl-%d", i), "ns").Obj()
			want.Insert(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(objects[i])})
		}
		cl := utiltesting.NewClientBuilder().WithObjects(objects...).Build()
		result := make(chan error, 1)
		go func() { result <- q.replay(ctx, cl) }()

		// Start the workers together. Every snapshot key should be handed
		// out once, even when several workers cross the threshold together.
		seen := make(chan reconcile.Request, count)
		for range 10 {
			go func() {
				for {
					req, shutdown := q.Get()
					if shutdown {
						return
					}
					seen <- req
					q.Done(req)
				}
			}()
		}
		synctest.Wait()
		if got := len(seen); got != count {
			t.Fatalf("got %d requests, want %d", got, count)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		for range count {
			key := <-seen
			if !want.Has(key) {
				t.Fatalf("duplicate or unexpected request %v", key)
			}
			want.Delete(key)
		}
	})
}

// Pause between the underlying dequeue and the window bookkeeping.
type pausedWorkloadQueue struct {
	priorityqueue.PriorityQueue[reconcile.Request]
	dequeued chan reconcile.Request
	resume   chan struct{}
}

func (p *pausedWorkloadQueue) GetWithPriority() (reconcile.Request, int, bool) {
	key, priority, shutdown := p.PriorityQueue.GetWithPriority()
	if priority == 1 && !shutdown {
		p.dequeued <- key
		<-p.resume
	}
	return key, priority, shutdown
}

// The snapshot must not enqueue a second request while a live event for
// that key is being handed to a worker or waiting for its retry deadline.
func TestWorkloadQueueLiveRetryDuringReplay(t *testing.T) {
	for name, pause := range map[string]bool{
		"live request already scheduled a retry":      false,
		"live request still being handed to a worker": true,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, _ := utiltesting.ContextWithLog(t)
				underlying := &pausedWorkloadQueue{
					PriorityQueue: priorityqueue.New[reconcile.Request](""),
					dequeued:      make(chan reconcile.Request),
					resume:        make(chan struct{}),
				}
				q := &workloadQueue{PriorityQueue: underlying, started: make(chan struct{})}
				defer q.ShutDown()
				objects := make([]client.Object, workloadReplayWindow+workloadReplayWindow/2)
				unseen := sets.New[reconcile.Request]()
				for i := range objects {
					objects[i] = utiltestingapi.MakeWorkload(fmt.Sprintf("wl-%03d", i), "ns").Obj()
					unseen.Insert(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(objects[i])})
				}
				cl := utiltesting.NewClientBuilder().WithObjects(objects...).Build()
				result := make(chan error, 1)
				go func() { result <- q.replay(ctx, cl) }()
				first, _ := q.Get()
				q.Done(first)
				unseen.Delete(first)
				synctest.Wait()
				next, ok := unseen.Difference(q.pending).PopAny()
				if !ok {
					t.Fatal("expected a key outside the first window")
				}
				q.AddWithOpts(priorityqueue.AddOpts{Priority: new(1)}, next)
				done := make(chan struct{})
				go func() {
					live, _ := q.Get()
					q.AddAfter(live, time.Hour)
					q.Done(live)
					close(done)
				}()
				if got := <-underlying.dequeued; got != next {
					t.Fatalf("expected the live request %v, got %v", next, got)
				}
				unseen.Delete(next)
				if !pause {
					close(underlying.resume)
					<-done
				}
				for range workloadReplayWindow/2 - 1 {
					key, _ := q.Get()
					q.Done(key)
					unseen.Delete(key)
				}
				if err := <-result; err != nil {
					t.Fatal(err)
				}
				if pause {
					close(underlying.resume)
					<-done
				}
				synctest.Wait()
				if got := q.Len(); got != len(unseen) {
					t.Fatalf("ready depth after refill = %d, want %d, live retry must stay delayed", got, len(unseen))
				}
				for len(unseen) > 0 {
					key, _ := q.Get()
					q.Done(key)
					if !unseen.Has(key) {
						t.Fatalf("unexpected replay request %v", key)
					}
					unseen.Delete(key)
				}
				time.Sleep(time.Hour)
				synctest.Wait()
				if got := q.Len(); got != 1 {
					t.Fatalf("ready depth after retry deadline = %d, want 1", got)
				}
				retry, _ := q.Get()
				q.Done(retry)
				if retry != next {
					t.Fatalf("got retry for %v, want %v", retry, next)
				}
			})
		})
	}
}

type workloadInformerCache struct {
	cache.Cache
	informer cache.Informer
}

func (c *workloadInformerCache) GetInformer(context.Context, client.Object, ...cache.InformerGetOption) (cache.Informer, error) {
	return c.informer, nil
}

func TestCachedWorkloadKeys(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	informer := toolscache.NewSharedIndexInformer(nil, &kueue.Workload{}, 0, toolscache.Indexers{})
	store := informer.GetStore()
	for _, ns := range []string{"first", "second", "deleted"} {
		if err := store.Add(utiltestingapi.MakeWorkload("same", ns).Obj()); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Delete(utiltestingapi.MakeWorkload("same", "deleted").Obj()); err != nil {
		t.Fatal(err)
	}
	// This cache exposes only the shared informer. A full List would panic.
	reader := &workloadInformerCache{informer: informer}
	got, err := cachedWorkloadKeys(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	want := sets.New("first/same", "second/same")
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("unexpected replay snapshot (-want +got):\n%s", diff)
	}
}

func TestWorkloadQueueMergeUnsubmittedRequest(t *testing.T) {
	for name, opts := range map[string]priorityqueue.AddOpts{
		"delayed event":       {After: time.Second},
		"low priority resync": {Priority: new(handler.LowPriority)},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				key := reconcile.Request{Namespace: "ns", Name: "claimed"}
				q := &workloadQueue{
					PriorityQueue: priorityqueue.New[reconcile.Request](""),
					started:       make(chan struct{}),
					remaining:     sets.New(key.String()),
				}
				defer q.ShutDown()
				q.active.Store(true)
				q.AddWithOpts(opts, key)
				synctest.Wait()
				if q.Len() != 1 || q.remaining.Has(key.String()) {
					t.Fatal("the live event should claim the ready snapshot request")
				}
				got, priority, shutdown := q.GetWithPriority()
				q.Done(got)
				if shutdown || got != key || priority != 0 {
					t.Fatalf("got (%v, %d, %t), want (%v, 0, false)", got, priority, shutdown, key)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if q.Len() != 0 {
					t.Fatal("unexpected duplicate after original delay")
				}
			})
		})
	}
}
