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

package queue

import (
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/util/wait"
	"sigs.k8s.io/kueue/pkg/workload"
)

const (
	initialBackoff = time.Second
	backoffFactor  = 2
	maxBackoff     = 30 * time.Second
)

// Each pending pass has its own identity, even when the same Workload
// loses and regains its reservation within one backoff window.
type secondPassRequest struct {
	key       client.ObjectKey
	iteration int
}

type secondPassQueue struct {
	sync.RWMutex

	prequeued map[workload.Reference]*secondPassRequest
	queued    map[workload.Reference]*workload.Info

	backoff wait.Backoff
}

func newSecondPassQueue() *secondPassQueue {
	return &secondPassQueue{
		prequeued: make(map[workload.Reference]*secondPassRequest),
		queued:    make(map[workload.Reference]*workload.Info),
		backoff:   wait.NewBackoff(initialBackoff, maxBackoff, backoffFactor, 0),
	}
}

// hasReady checks for ready workloads without consuming them or including backoff timers.
func (q *secondPassQueue) hasReady() bool {
	q.RLock()
	defer q.RUnlock()
	return len(q.queued) != 0
}

// takeAllReady removes and returns all workloads currently queued for the second pass.
func (q *secondPassQueue) takeAllReady() []workload.Info {
	q.Lock()
	defer q.Unlock()
	result := make([]workload.Info, 0, len(q.queued))

	for _, v := range q.queued {
		result = append(result, *v)
	}

	q.queued = make(map[workload.Reference]*workload.Info)
	return result
}

func (q *secondPassQueue) prequeueIfAbsent(obj *kueue.Workload, iteration int) *secondPassRequest {
	q.Lock()
	defer q.Unlock()

	key := workload.Key(obj)
	if q.prequeued[key] != nil {
		return nil
	}
	request := &secondPassRequest{key: client.ObjectKeyFromObject(obj), iteration: iteration}
	q.prequeued[key] = request
	return request
}

func (q *secondPassQueue) queueLocked(w *workload.Info) bool {
	key := workload.Key(w.Obj)
	delete(q.prequeued, key)
	if !workload.NeedsSecondPass(w.Obj) {
		return false
	}
	q.queued[key] = w
	return true
}

func (q *secondPassQueue) deleteByKey(key workload.Reference) {
	q.Lock()
	defer q.Unlock()
	q.deleteByKeyLocked(key)
}

func (q *secondPassQueue) deleteByKeyLocked(key workload.Reference) {
	delete(q.queued, key)
	delete(q.prequeued, key)
}

func (q *secondPassQueue) nextDelay(iteration int) time.Duration {
	return q.backoff.WaitTime(iteration)
}
