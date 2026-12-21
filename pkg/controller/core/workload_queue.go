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
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

const workloadReplayWindow = 64

func enableWorkloadWarmup(mgr manager.Manager, opts *controller.Options) error {
	q := &workloadQueue{started: make(chan struct{})}
	opts.NeedLeaderElection = new(true)
	opts.EnableWarmup = new(true)
	opts.NewQueue = func(name string, limiter workqueue.TypedRateLimiter[reconcile.Request]) workqueue.TypedRateLimitingInterface[reconcile.Request] {
		q.PriorityQueue = priorityqueue.New(name, func(o *priorityqueue.Opts[reconcile.Request]) {
			o.Log = mgr.GetLogger().WithValues("controller", name)
			o.RateLimiter = limiter
		})
		return q
	}
	return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		return q.replay(ctx, mgr.GetCache())
	}))
}

// workloadQueue lets the event handlers maintain the scheduler and visibility
// caches on followers without retaining a request for every deleted Workload.
// Only the leader runs workers. Its first worker enables live events before
// taking a snapshot, so an update racing the list is covered by either path.
type workloadQueue struct {
	priorityqueue.PriorityQueue[reconcile.Request]
	start    sync.Once
	active   atomic.Bool
	finished atomic.Bool
	started  chan struct{}

	mu        sync.Mutex
	remaining sets.Set[string]
	pending   sets.Set[reconcile.Request]
	refill    chan struct{}
}

func (q *workloadQueue) Add(req reconcile.Request) {
	q.AddWithOpts(priorityqueue.AddOpts{}, req)
}

func (q *workloadQueue) AddAfter(req reconcile.Request, after time.Duration) {
	q.AddWithOpts(priorityqueue.AddOpts{After: after}, req)
}

func (q *workloadQueue) AddRateLimited(req reconcile.Request) {
	q.AddWithOpts(priorityqueue.AddOpts{RateLimited: true}, req)
}

func (q *workloadQueue) AddWithOpts(opts priorityqueue.AddOpts, requests ...reconcile.Request) {
	if !q.active.Load() {
		return
	}
	if !q.finished.Load() {
		q.mu.Lock()
		defer q.mu.Unlock()
		// A live event takes the place of an unsubmitted snapshot request.
		// Claim it before enqueueing, so even a concurrent dequeue cannot
		// release credit for a later replay or interrupt a subsequent retry.
		for _, req := range requests {
			merged := opts
			if key := req.String(); q.remaining.Has(key) {
				q.remaining.Delete(key)
				// Merge with the ordinary, ready snapshot request just as
				// the priority queue would if it had already been submitted.
				merged.After = 0
				merged.RateLimited = false
				if merged.Priority != nil && *merged.Priority < 0 {
					merged.Priority = nil
				}
			}
			q.PriorityQueue.AddWithOpts(merged, req)
		}
		return
	}
	q.PriorityQueue.AddWithOpts(opts, requests...)
}

func (q *workloadQueue) Get() (reconcile.Request, bool) {
	req, _, shutdown := q.GetWithPriority()
	return req, shutdown
}

func (q *workloadQueue) GetWithPriority() (reconcile.Request, int, bool) {
	q.start.Do(func() { close(q.started) })
	req, priority, shutdown := q.PriorityQueue.GetWithPriority()
	if !shutdown && !q.finished.Load() {
		// Count dequeues, not completions. One slow reconcile must not
		// prevent other workers from making progress through the snapshot.
		q.mu.Lock()
		if q.pending.Has(req) {
			q.pending.Delete(req)
			if len(q.pending) <= workloadReplayWindow/2 && q.refill != nil {
				close(q.refill)
				q.refill = nil
			}
		}
		q.mu.Unlock()
	}
	return req, priority, shutdown
}

func (q *workloadQueue) replay(ctx context.Context, cache client.Reader) error {
	select {
	case <-ctx.Done():
		return nil
	case <-q.started:
	}

	// Start accepting live events before reading the synchronized cache.
	// Serialize their admission with the snapshot and each refill, never
	// with a worker waiting for an item or a reconcile in progress.
	q.mu.Lock()
	defer func() {
		q.remaining = nil
		q.pending = nil
		q.refill = nil
		q.finished.Store(true)
		q.mu.Unlock()
	}()
	q.active.Store(true)
	keys, err := cachedWorkloadKeys(ctx, cache)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("listing cached Workloads for leader takeover: %w", err)
	}

	q.remaining = keys
	q.pending = sets.New[reconcile.Request]()
	for len(keys) > 0 && ctx.Err() == nil {
		n := min(workloadReplayWindow-len(q.pending), len(keys))
		batch := make([]reconcile.Request, 0, n)
		// Each batch needs its own slice. The priority queue buffers it
		// asynchronously, and live events may claim keys between refills.
		for key := range keys {
			ns, name, ok := strings.Cut(key, "/")
			if !ok {
				return fmt.Errorf("invalid namespaced Workload key %q", key)
			}
			batch = append(batch, reconcile.Request{Namespace: ns, Name: name})
			delete(keys, key)
			if len(batch) == n {
				break
			}
		}
		q.pending.Insert(batch...)
		q.PriorityQueue.AddWithOpts(priorityqueue.AddOpts{}, batch...)
		if len(keys) == 0 {
			break
		}
		refill := make(chan struct{})
		q.refill = refill
		q.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-refill:
		}
		q.mu.Lock()
	}
	return nil
}

func cachedWorkloadKeys(ctx context.Context, reader client.Reader) (sets.Set[string], error) {
	// UnsafeDisableDeepCopy still allocates a full []Workload. Prefer the
	// existing shared informer's namespace/name keys, without retaining objects.
	if informers, ok := reader.(cache.Informers); ok {
		informer, err := informers.GetInformer(ctx, &kueue.Workload{})
		if err != nil {
			return nil, err
		}
		if shared, ok := informer.(toolscache.SharedIndexInformer); ok {
			return sets.New(shared.GetStore().ListKeys()...), nil
		}
	}

	// Multi-namespace caches may not expose a single underlying store.
	var list kueue.WorkloadList
	if err := reader.List(ctx, &list, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	keys := make(sets.Set[string], len(list.Items))
	for i := range list.Items {
		keys.Insert(client.ObjectKeyFromObject(&list.Items[i]).String())
	}
	return keys, nil
}
