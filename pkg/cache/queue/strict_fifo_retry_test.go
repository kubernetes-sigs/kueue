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
	"context"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestStrictFIFONoFitRetainsHeadWithoutBusyRetry(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	cl := testingclock.NewFakeClock(now)
	cq := newClusterQueueImpl(ctx, nil, defaultOrdering, cl)
	cq.queueingStrategy = kueue.StrictFIFO
	head := workload.NewInfo(log, utiltestingapi.MakeWorkload("head", "ns").UID("head-uid").Creation(now).Obj())
	tail := workload.NewInfo(log, utiltestingapi.MakeWorkload("tail", "ns").UID("tail-uid").Creation(now.Add(time.Second)).Obj())
	cq.PushOrUpdate(head)
	cq.PushOrUpdate(tail)
	if got := cq.Pop(); got != head {
		t.Fatalf("first Pop() = %v, want head", got)
	}
	cq.RequeueIfNotPresent(ctx, head, RequeueReasonNoFit, "")
	for range 20 {
		cl.Step(10 * time.Millisecond)
		if got := cq.Pop(); got != nil {
			t.Fatalf("unchanged NoFit was retried or bypassed: got %s", got.Obj.Name)
		}
		if got := cq.PopMidCycle(); got != nil {
			t.Fatalf("mid-cycle refill bypassed retry control: %s", got.Obj.Name)
		}
	}
	if cq.PendingTotal() != 2 {
		t.Fatalf("pending = %d, want both head and tail retained", cq.PendingTotal())
	}
	cl.Step(time.Second)
	if got := cq.Pop(); got != head {
		t.Fatalf("fallback Pop() = %v, want original head", got)
	}
}

func TestStrictFIFONoFitWakeups(t *testing.T) {
	conditionUpdate := func(conditionType string) func(context.Context, *testing.T, *ClusterQueue, *kueue.Workload) {
		return func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
			updated := head.DeepCopy()
			updated.Status.Conditions = []metav1.Condition{{Type: conditionType, Status: metav1.ConditionTrue}}
			cq.PushOrUpdate(workload.NewInfo(ctrl.LoggerFrom(ctx), updated))
		}
	}
	cases := map[string]struct {
		gatePosition   kueue.PreemptionGatePosition
		bestEffort     bool
		pendingFlavors bool
		notifyInFlight bool
		reason         RequeueReason
		update         func(context.Context, *testing.T, *ClusterQueue, *kueue.Workload)
		wantHead       string
	}{
		"quota notification": {
			update: func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
				queueInadmissibleWorkloads(ctx, cq, nil)
			},
			wantHead: "head",
		},
		"notification while inflight": {notifyInFlight: true, wantHead: "head"},
		"higher priority": {
			update: func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
				urgent := utiltestingapi.MakeWorkload("urgent", "ns").UID("urgent-uid").Priority(100).Obj()
				cq.PushOrUpdate(workload.NewInfo(ctrl.LoggerFrom(ctx), urgent))
			},
			wantHead: "urgent",
		},
		"status only": {
			update: func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
				updated := head.DeepCopy()
				updated.ResourceVersion = "new-rv"
				cq.PushOrUpdate(workload.NewInfo(ctrl.LoggerFrom(ctx), updated))
			},
		},
		"spec": {
			update: func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
				updated := head.DeepCopy()
				updated.Spec.Priority = new(int32(1))
				cq.PushOrUpdate(workload.NewInfo(ctrl.LoggerFrom(ctx), updated))
			},
			wantHead: "head",
		},
		"strategy": {
			update: func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
				if err := cq.Update(utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.BestEffortFIFO).Obj()); err != nil {
					t.Fatal(err)
				}
			},
			wantHead: "head",
		},
		"deleted head": {
			update: func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
				cq.Delete(ctrl.LoggerFrom(ctx), workload.Key(head))
			},
			wantHead: "tail",
		},
		"opening a preemption gate wakes the head": {
			gatePosition: kueue.PreemptionGatePositionClosed,
			update: func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
				updated := head.DeepCopy()
				workload.OpenPreemptionGate(updated, "gate", metav1.Now())
				cq.PushOrUpdate(workload.NewInfo(ctrl.LoggerFrom(ctx), updated))
			},
			wantHead: "head",
		},
		"closing a preemption gate keeps the wait": {
			gatePosition: kueue.PreemptionGatePositionOpen,
			update: func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
				updated := head.DeepCopy()
				workload.SetPreemptionGatePosition(updated, "gate", kueue.PreemptionGatePositionClosed, metav1.Now())
				cq.PushOrUpdate(workload.NewInfo(ctrl.LoggerFrom(ctx), updated))
			},
		},
		"requeued": {update: conditionUpdate(kueue.WorkloadRequeued), wantHead: "head"},
		"evicted":  {update: conditionUpdate(kueue.WorkloadEvicted), wantHead: "head"},
		"effective requests": {
			update: func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
				updated := utiltestingapi.MakeWorkload("template", "ns").Request(corev1.ResourceCPU, "1").Obj().Spec.PodSets[0].Template.Spec
				cq.PushOrUpdate(workload.NewInfo(ctrl.LoggerFrom(ctx), head.DeepCopy(), workload.WithEffectivePodSpecs([]corev1.PodSpec{updated})))
			},
			wantHead: "head",
		},
		"recreated UID": {
			update: func(ctx context.Context, t *testing.T, cq *ClusterQueue, head *kueue.Workload) {
				updated := head.DeepCopy()
				updated.UID = "different-uid"
				cq.PushOrUpdate(workload.NewInfo(ctrl.LoggerFrom(ctx), updated))
			},
			wantHead: "head",
		},
		"pending flavors":  {pendingFlavors: true, wantHead: "head"},
		"preemption retry": {reason: RequeueReasonPendingPreemption, wantHead: "head"},
		"best effort":      {bestEffort: true, wantHead: "tail"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			now := time.Now()
			cl := testingclock.NewFakeClock(now)
			cq := newClusterQueueImpl(ctx, nil, defaultOrdering, cl)
			cq.queueingStrategy = kueue.StrictFIFO
			if tc.bestEffort {
				cq.queueingStrategy = kueue.BestEffortFIFO
			}
			head := utiltestingapi.MakeWorkload("head", "ns").UID("head-uid").Creation(now).Request(corev1.ResourceCPU, "2").Obj()
			tail := utiltestingapi.MakeWorkload("tail", "ns").UID("tail-uid").Creation(now.Add(time.Second)).Request(corev1.ResourceCPU, "1").Obj()
			if tc.gatePosition != "" {
				head.Spec.PreemptionGates = []kueue.PreemptionGate{{Name: "gate"}}
				workload.SetPreemptionGatePosition(head, "gate", tc.gatePosition, metav1.NewTime(now))
			}
			cq.PushOrUpdate(workload.NewInfo(log, head))
			cq.PushOrUpdate(workload.NewInfo(log, tail))
			info := cq.Pop()
			if tc.pendingFlavors {
				info.FlavorScanState = &workload.FlavorScanState{
					TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
						{corev1.ResourceCPU: sets.New[kueue.ResourceFlavorReference]("next")},
					},
				}
			}
			if tc.notifyInFlight {
				queueInadmissibleWorkloads(ctx, cq, nil)
			}
			reason := tc.reason
			if reason == "" {
				reason = RequeueReasonNoFit
			}
			cq.RequeueIfNotPresent(ctx, info, reason, "")
			if tc.update != nil {
				tc.update(ctx, t, cq, head)
			}
			got := cq.Pop()
			if tc.wantHead == "" {
				if got != nil {
					t.Fatalf("Pop() = %s, want no eligible head", got.Obj.Name)
				}
			} else if got == nil || got.Obj.Name != tc.wantHead {
				t.Fatalf("Pop() = %v, want %s", got, tc.wantHead)
			}
		})
	}
}

// Advance between Pop's eligibility check and Heads' timer calculation.
type deadlineCrossingClock struct {
	*testingclock.FakeClock
	reads     atomic.Int32
	advanceAt atomic.Int32
}

func (c *deadlineCrossingClock) Now() time.Time {
	if c.reads.Add(1) == c.advanceAt.Load() {
		c.Step(time.Second)
	}
	return c.FakeClock.Now()
}

func TestStrictFIFONoFitManagerWakeup(t *testing.T) {
	type wakeupContext struct {
		ctx       context.Context
		cancel    context.CancelFunc
		clock     *deadlineCrossingClock
		manager   *Manager
		releasing workload.Reference
	}
	cases := map[string]struct {
		deadlineCrossing bool
		fromPeerQueue    bool
		wake             func(*testing.T, wakeupContext)
		wantHead         string
	}{
		"fallback": {
			wake:     func(t *testing.T, w wakeupContext) { w.clock.Step(time.Second) },
			wantHead: "head",
		},
		"fallback while manager is locked": {
			wake: func(t *testing.T, w wakeupContext) {
				w.manager.Lock()
				stepped := make(chan struct{})
				go func() {
					w.clock.Step(time.Second)
					close(stepped)
				}()
				var clockBlocked bool
				select {
				case <-stepped:
				case <-time.After(time.Second):
					clockBlocked = true
				}
				w.manager.Unlock()
				select {
				case <-stepped:
				case <-w.ctx.Done():
					t.Fatal("clock step did not finish after releasing the manager lock")
				}
				if clockBlocked {
					t.Error("timer callback blocked the clock while the manager lock was held")
				}
			},
			wantHead: "head",
		},
		"quota release from the same ClusterQueue": {
			wake: func(t *testing.T, w wakeupContext) {
				w.manager.QueueAssociatedInadmissibleWorkloadsAfter(w.ctx, w.releasing, nil)
			},
			wantHead: "head",
		},
		"quota release from another ClusterQueue in the cohort": {
			fromPeerQueue: true,
			wake: func(t *testing.T, w wakeupContext) {
				// Neither fake time nor the batched requeuer moves forward.
				w.manager.QueueAssociatedInadmissibleWorkloadsAfter(w.ctx, w.releasing, nil)
			},
			wantHead: "head",
		},
		"cancel": {wake: func(t *testing.T, w wakeupContext) { w.cancel() }},
		"deadline crossing": {
			deadlineCrossing: true,
			wake:             func(t *testing.T, w wakeupContext) { w.clock.Step(time.Nanosecond) },
			wantHead:         "head",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			cl := &deadlineCrossingClock{FakeClock: testingclock.NewFakeClock(time.Now())}
			cq := utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.StrictFIFO).Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			head := utiltestingapi.MakeWorkload("head", "ns").Queue("lq").UID("head-uid").Obj()
			releasing := head
			builder := utiltesting.NewClientBuilder().WithObjects(head, lq).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType)
			peerCQ := utiltestingapi.MakeClusterQueue("other").Cohort("cohort").Obj()
			peerLQ := utiltestingapi.MakeLocalQueue("other", "ns").ClusterQueue(peerCQ.Name).Obj()
			if tc.fromPeerQueue {
				cq.Spec.CohortName = peerCQ.Spec.CohortName
				releasing = utiltestingapi.MakeWorkload("finished", "ns").Queue("other").UID("finished-uid").Obj()
				builder = builder.WithObjects(releasing, peerLQ)
			}
			m, requeuer := NewManagerForUnitTestsWithRequeuer(builder.Build(), nil, WithClock(cl), WithPreemptionExpectations(preemptexpectations.New()))
			if err := m.AddLocalQueue(ctx, lq); err != nil {
				t.Fatal(err)
			}
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			if err := m.AddOrUpdateWorkload(ctx, log, head); err != nil {
				t.Fatal(err)
			}
			if tc.fromPeerQueue {
				if err := m.AddLocalQueue(ctx, peerLQ); err != nil {
					t.Fatal(err)
				}
				if err := m.AddClusterQueue(ctx, peerCQ); err != nil {
					t.Fatal(err)
				}
				if err := m.AddOrUpdateWorkload(ctx, log, releasing); err != nil {
					t.Fatal(err)
				}
				m.DeleteWorkload(log, workload.Key(releasing))
			}
			requeuer.ProcessRequeues(ctx)
			go m.CleanUpOnContext(ctx)
			first := m.Heads(ctx)
			if len(first) != 1 || first[0].Obj.Name != head.Name {
				t.Fatalf("first Heads() = %v, want only head", first)
			}
			m.RequeueWorkload(ctx, &first[0].Info, RequeueReasonNoFit, "")
			if tc.deadlineCrossing {
				cl.advanceAt.Store(cl.reads.Load() + 2)
			}
			done := make(chan []Head, 1)
			go func() { done <- m.Heads(ctx) }()
			if err := wait.PollUntilContextTimeout(ctx, time.Millisecond, time.Second, true, func(context.Context) (bool, error) { return cl.HasWaiters(), nil }); err != nil {
				t.Fatal("Heads did not install its fallback timer: ", err)
			}
			tc.wake(t, wakeupContext{ctx: ctx, cancel: cancel, clock: cl, manager: m, releasing: workload.Key(releasing)})
			select {
			case got := <-done:
				if tc.wantHead == "" {
					if len(got) != 0 {
						t.Errorf("canceled Heads returned %v", got)
					}
				} else if len(got) != 1 || got[0].Obj.Name != tc.wantHead {
					t.Errorf("woken Heads() = %v, want %s", got, tc.wantHead)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Heads was not woken")
			}
		})
	}
}
