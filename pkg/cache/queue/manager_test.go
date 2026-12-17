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
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	gocmp "github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	queueafs "sigs.k8s.io/kueue/pkg/cache/queue/afs"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/queue"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

const headsTimeout = 3 * time.Second

var cmpDump = gocmp.Options{
	cmpopts.SortSlices(func(a, b workload.Reference) bool { return a < b }),
	cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
}

// TestAddLocalQueueOrphans verifies that pods added before adding the queue are
// present when the queue is added.
func TestAddLocalQueueOrphans(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	kClient := utiltesting.NewFakeClient(
		utiltestingapi.MakeWorkload("a", "earth").Queue("foo").Obj(),
		utiltestingapi.MakeWorkload("b", "earth").Queue("bar").Obj(),
		utiltestingapi.MakeWorkload("c", "earth").Queue("foo").Obj(),
		utiltestingapi.MakeWorkload("d", "earth").Queue("foo").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).Obj(),
		utiltestingapi.MakeWorkload("e", "earth").Queue("foo").Active(false).Obj(),
		utiltestingapi.MakeWorkload("f", "earth").Queue("foo").Finished().Obj(),
		utiltestingapi.MakeWorkload("a", "moon").Queue("foo").Obj(),
	)
	manager := NewManagerForUnitTests(kClient, nil)
	q := utiltestingapi.MakeLocalQueue("foo", "earth").Obj()
	ctx, _ := utiltesting.ContextWithLog(t)
	if err := manager.AddLocalQueue(ctx, q); err != nil {
		t.Fatalf("Failed adding queue: %v", err)
	}
	qImpl := manager.localQueues[queue.Key(q)]
	workloadNames := workloadNamesFromLQ(qImpl)
	if diff := gocmp.Diff(sets.New[workload.Reference]("earth/a", "earth/c"), workloadNames); diff != "" {
		t.Errorf("Unexpected items in queue foo (-want,+got):\n%s", diff)
	}
	assignedWorkloads := manager.workloadAssignedQueues
	expectedWorkloads := map[workload.Reference]queue.LocalQueueReference{
		"earth/a": "earth/foo",
		"earth/c": "earth/foo",
		"earth/d": "earth/foo",
		"earth/e": "earth/foo",
		"earth/f": "earth/foo",
	}
	if diff := gocmp.Diff(expectedWorkloads, assignedWorkloads); diff != "" {
		t.Errorf("Unexpected assigned workloads (-want,+got):\n%s", diff)
	}
}

// TestLocalQueuePendingWorkloadsCountsEachParentOnce covers the LocalQueue
// pending count with ConcurrentAdmission through each path that adds or
// removes LocalQueue items.
func TestLocalQueuePendingWorkloadsCountsEachParentOnce(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	parent := utiltestingapi.MakeWorkload("parent", defaultNamespace).UID("parent").Queue("lq").
		ParentVariant().Creation(now.Add(5 * time.Second)).Obj()
	variantBase := utiltestingapi.MakeWorkload("", defaultNamespace).Queue("lq").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent")
	variant0 := variantBase.Clone().Name("variant-0").Creation(now).Obj()
	variant1 := variantBase.Clone().Name("variant-1").Creation(now.Add(time.Second)).Obj()
	variant2 := variantBase.Clone().Name("variant-2").Creation(now.Add(2 * time.Second)).Obj()
	regular := utiltestingapi.MakeWorkload("regular", defaultNamespace).Queue("lq").
		Creation(now.Add(10 * time.Second)).Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", defaultNamespace).ClusterQueue("cq").Obj()

	type step struct {
		name string
		do   func(context.Context, logr.Logger, *Manager)
		// wantPending and wantPendingGateOff are the LocalQueue pending
		// counts after the step with the ConcurrentAdmission gate enabled
		// and disabled.
		wantPending        int32
		wantPendingGateOff int32
	}
	var popped *workload.Info
	steps := []step{
		{
			// After a restart, the LocalQueue is added after its Workloads.
			name:               "LocalQueue added with existing Workloads",
			do:                 func(context.Context, logr.Logger, *Manager) {},
			wantPending:        2,
			wantPendingGateOff: 5,
		},
		{
			// After a restart, a Parent event can arrive before its ClusterQueue
			// is added.
			name: "Parent event before its ClusterQueue is added",
			do: func(ctx context.Context, log logr.Logger, m *Manager) {
				if err := m.AddOrUpdateWorkload(ctx, log, parent); err != nil && !errors.Is(err, ErrClusterQueueDoesNotExist) {
					t.Fatalf("AddOrUpdateWorkload() = %v", err)
				}
			},
			wantPending:        2,
			wantPendingGateOff: 5,
		},
		{
			// The workload controller requeues an evicted Workload with
			// AddOrUpdateWorkloadWithoutLock.
			name: "Parent requeued after eviction",
			do: func(ctx context.Context, log logr.Logger, m *Manager) {
				m.Lock()
				defer m.Unlock()
				if err := m.AddOrUpdateWorkloadWithoutLock(ctx, log, parent); err != nil && !errors.Is(err, ErrClusterQueueDoesNotExist) {
					t.Fatalf("AddOrUpdateWorkloadWithoutLock() = %v", err)
				}
			},
			wantPending:        2,
			wantPendingGateOff: 5,
		},
		{
			name: "Variant updated",
			do: func(ctx context.Context, log logr.Logger, m *Manager) {
				updated := variantBase.Clone().Name("variant-0").Creation(now).Label("updated", "true").Obj()
				if err := m.AddOrUpdateWorkload(ctx, log, updated); err != nil && !errors.Is(err, ErrClusterQueueDoesNotExist) {
					t.Fatalf("AddOrUpdateWorkload() = %v", err)
				}
			},
			wantPending:        2,
			wantPendingGateOff: 5,
		},
		{
			// The oldest Variant is popped and leaves the LocalQueue items.
			name: "ClusterQueue added and a Variant popped",
			do: func(ctx context.Context, _ logr.Logger, m *Manager) {
				cq := utiltestingapi.MakeClusterQueue("cq").ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).Obj()
				if err := m.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("AddClusterQueue() = %v", err)
				}
				ctx, cancel := context.WithTimeout(ctx, headsTimeout)
				defer cancel()
				go m.CleanUpOnContext(ctx)
				heads := m.Heads(ctx)
				if len(heads) != 1 || heads[0].Obj.Name != "variant-0" {
					t.Fatalf("Heads() = %v, want variant-0", heads)
				}
				popped = &heads[0].Info
			},
			wantPending:        2,
			wantPendingGateOff: 4,
		},
		{
			name: "popped Variant requeued",
			do: func(ctx context.Context, _ logr.Logger, m *Manager) {
				if !m.RequeueWorkload(ctx, popped, RequeueReasonGeneric, "") {
					t.Fatal("RequeueWorkload() = false, want true")
				}
			},
			wantPending:        2,
			wantPendingGateOff: 5,
		},
		{
			name: "two Variants deleted",
			do: func(_ context.Context, log logr.Logger, m *Manager) {
				m.DeleteWorkload(log, workload.Key(variant0))
				m.DeleteWorkload(log, workload.Key(variant1))
			},
			wantPending:        2,
			wantPendingGateOff: 3,
		},
	}

	for _, gateOn := range []bool{true, false} {
		t.Run(fmt.Sprintf("ConcurrentAdmission=%t", gateOn), func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, gateOn)
			ctx, log := utiltesting.ContextWithLog(t)
			kClient := utiltesting.NewFakeClient(lq.DeepCopy(), parent.DeepCopy(), variant0.DeepCopy(), variant1.DeepCopy(), variant2.DeepCopy(), regular.DeepCopy())
			manager := NewManagerForUnitTests(kClient, nil)
			if err := manager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Failed adding LocalQueue: %v", err)
			}
			for _, s := range steps {
				s.do(ctx, log, manager)
				want := s.wantPending
				if !gateOn {
					want = s.wantPendingGateOff
				}
				if got, err := manager.PendingWorkloads(lq); err != nil || got != want {
					t.Errorf("After %q: PendingWorkloads() = (%d, %v), want (%d, nil)", s.name, got, err, want)
				}
			}
		})
	}
}

// TestAddLocalQueueSkipsUnlabeledParent covers a Parent that is not labeled
// yet when its LocalQueue is added after its ClusterQueue.
func TestAddLocalQueueSkipsUnlabeledParent(t *testing.T) {
	cases := map[string]struct {
		disableConcurrentAdmission bool
		wantItems                  sets.Set[workload.Reference]
	}{
		"gate enabled": {
			wantItems: sets.New[workload.Reference]("default/variant"),
		},
		"gate disabled": {
			disableConcurrentAdmission: true,
			wantItems:                  sets.New[workload.Reference]("default/parent", "default/variant"),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, !tc.disableConcurrentAdmission)
			ctx, _ := utiltesting.ContextWithLog(t)
			lq := utiltestingapi.MakeLocalQueue("lq", defaultNamespace).ClusterQueue("cq").Obj()
			kClient := utiltesting.NewFakeClient(
				lq.DeepCopy(),
				utiltestingapi.MakeWorkload("parent", defaultNamespace).UID("parent").Queue("lq").Obj(),
				utiltestingapi.MakeWorkload("variant", defaultNamespace).Queue("lq").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent").Obj(),
			)
			manager := NewManagerForUnitTests(kClient, nil)
			cq := utiltestingapi.MakeClusterQueue("cq").ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).Obj()
			if err := manager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Failed adding ClusterQueue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Failed adding LocalQueue: %v", err)
			}
			if diff := gocmp.Diff(tc.wantItems, workloadNamesFromLQ(manager.localQueues[queue.Key(lq)])); diff != "" {
				t.Errorf("Unexpected items in LocalQueue (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestWorkloadMovedToConcurrentAdmissionQueue covers a pending Workload whose
// queue name changes to a LocalQueue with ConcurrentAdmission, which makes it a
// Parent.
func TestWorkloadMovedToConcurrentAdmissionQueue(t *testing.T) {
	cases := map[string]struct {
		disableConcurrentAdmission bool
		// checkedOut pops the Workload before its queue name changes, so it
		// returns through RequeueWorkload instead of AddOrUpdateWorkload.
		checkedOut       bool
		wantNewLQ        sets.Set[workload.Reference]
		wantNewCQPending int
	}{
		"updated": {
			wantNewLQ: sets.New[workload.Reference](),
		},
		"requeued after checkout": {
			checkedOut: true,
			wantNewLQ:  sets.New[workload.Reference](),
		},
		"updated, gate disabled": {
			disableConcurrentAdmission: true,
			wantNewLQ:                  sets.New[workload.Reference]("default/wl"),
			wantNewCQPending:           1,
		},
		"requeued after checkout, gate disabled": {
			disableConcurrentAdmission: true,
			checkedOut:                 true,
			wantNewLQ:                  sets.New[workload.Reference]("default/wl"),
			wantNewCQPending:           1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, !tc.disableConcurrentAdmission)
			ctx, log := utiltesting.ContextWithLog(t)
			oldLQ := utiltestingapi.MakeLocalQueue("lq-plain", defaultNamespace).ClusterQueue("cq-plain").Obj()
			newLQ := utiltestingapi.MakeLocalQueue("lq-ca", defaultNamespace).ClusterQueue("cq-ca").Obj()
			wl := utiltestingapi.MakeWorkload("wl", defaultNamespace).Queue("lq-plain").Obj()
			kClient := utiltesting.NewFakeClient(oldLQ.DeepCopy(), newLQ.DeepCopy(), wl.DeepCopy())
			manager := NewManagerForUnitTests(kClient, nil, WithPreemptionExpectations(preemptexpectations.New()))
			for _, cq := range []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-plain").Obj(),
				utiltestingapi.MakeClusterQueue("cq-ca").ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionTryPreferredFlavors).Obj(),
			} {
				if err := manager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("AddClusterQueue(%q) = %v", cq.Name, err)
				}
			}
			for _, lq := range []*kueue.LocalQueue{oldLQ, newLQ} {
				if err := manager.AddLocalQueue(ctx, lq); err != nil {
					t.Fatalf("AddLocalQueue(%q) = %v", lq.Name, err)
				}
			}

			var popped *workload.Info
			if tc.checkedOut {
				headsCtx, cancel := context.WithTimeout(ctx, headsTimeout)
				defer cancel()
				go manager.CleanUpOnContext(headsCtx)
				heads := manager.Heads(headsCtx)
				if len(heads) != 1 || heads[0].Obj.Name != "wl" {
					t.Fatalf("Heads() = %v, want wl", heads)
				}
				popped = &heads[0].Info
			}

			moved := &kueue.Workload{}
			if err := kClient.Get(ctx, client.ObjectKeyFromObject(wl), moved); err != nil {
				t.Fatalf("Getting the Workload: %v", err)
			}
			moved.Spec.QueueName = "lq-ca"
			if err := kClient.Update(ctx, moved); err != nil {
				t.Fatalf("Updating the Workload: %v", err)
			}
			if tc.checkedOut {
				manager.RequeueWorkload(ctx, popped, RequeueReasonGeneric, "")
			} else if err := manager.AddOrUpdateWorkload(ctx, log, moved); err != nil {
				t.Fatalf("AddOrUpdateWorkload() = %v", err)
			}

			if diff := gocmp.Diff(sets.New[workload.Reference](), workloadNamesFromLQ(manager.localQueues[queue.Key(oldLQ)])); diff != "" {
				t.Errorf("Unexpected items in the old LocalQueue (-want,+got):\n%s", diff)
			}
			if got, err := manager.Pending(utiltestingapi.MakeClusterQueue("cq-plain").Obj()); err != nil || got != 0 {
				t.Errorf("Pending(cq-plain) = (%d, %v), want (0, nil)", got, err)
			}
			if diff := gocmp.Diff(tc.wantNewLQ, workloadNamesFromLQ(manager.localQueues[queue.Key(newLQ)])); diff != "" {
				t.Errorf("Unexpected items in the new LocalQueue (-want,+got):\n%s", diff)
			}
			if got, err := manager.Pending(utiltestingapi.MakeClusterQueue("cq-ca").Obj()); err != nil || got != tc.wantNewCQPending {
				t.Errorf("Pending(cq-ca) = (%d, %v), want (%d, nil)", got, err, tc.wantNewCQPending)
			}
		})
	}
}

func TestAddLocalQueue_DRAReconcileChannelGuaranteedDelivery(t *testing.T) {
	// Create an admissible workload that triggers dra.NeedsDRAReconcile via HasDRA().
	wl := utiltestingapi.MakeWorkload("wl", "earth").Queue("foo").PodSets(
		*utiltestingapi.MakePodSet("ps", 1).PodSpec(corev1.PodSpec{
			ResourceClaims: []corev1.PodResourceClaim{{
				Name:                      "rc",
				ResourceClaimTemplateName: new("claim-tmpl"),
			}},
		}).Obj(),
	).Obj()

	kClient := utiltesting.NewFakeClient(wl)
	manager := NewManagerForUnitTests(kClient, nil)
	ctx, _ := utiltesting.ContextWithLog(t)

	// Pre-fill the channel so the first send blocks until we drain it.
	ch := make(chan event.TypedGenericEvent[*kueue.Workload], 1)
	ch <- event.TypedGenericEvent[*kueue.Workload]{Object: wl}
	manager.SetDRAReconcileChannel(ch)

	done := make(chan error, 1)
	go func() {
		done <- manager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj())
	}()

	// Drain the pre-filled event to unblock AddLocalQueue's blocking send.
	// The send must happen outside the manager lock, so draining here cannot deadlock.
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting to drain draReconcileChannel")
	}

	// AddLocalQueue must complete after the channel is drained.
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("AddLocalQueue returned error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("AddLocalQueue did not complete after draReconcileChannel was drained")
	}

	// The workload event must have been delivered (guaranteed, not dropped).
	if got := len(ch); got != 1 {
		t.Fatalf("unexpected draReconcileChannel length: got %d, want 1", got)
	}
}

// TestRequeueWorkloadDRAStaleCharges verifies that a requeued DRA-backed
// workload is never queued with quota charges preprocessed for an older
// generation. DRA charges live only in the Info, they cannot be rebuilt from
// the spec, so requeue hands such a workload back to the workload controller.
func TestRequeueWorkloadDRAStaleCharges(t *testing.T) {
	const probe = workload.EquivalenceHash("probe-hash")
	claimTmpl := "claim-tmpl"
	gpuCharge := []workload.PodSetResources{{
		Name:           kueue.DefaultPodSetName,
		Requests:       resources.NewRequestsFromMap(map[corev1.ResourceName]int64{"gpu": 1}),
		PerPodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{"gpu": 1}),
		Count:          1,
	}}
	refreshedGPUCharge := []workload.PodSetResources{{
		Name:           kueue.DefaultPodSetName,
		Requests:       resources.NewRequestsFromMap(map[corev1.ResourceName]int64{"gpu": 2}),
		PerPodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{"gpu": 2}),
		Count:          1,
	}}

	cases := map[string]struct {
		draIntegration bool
		// clientGeneration is the newest object, the one requeue fetches.
		clientGeneration  int64
		refreshCharges    bool
		requeueReason     RequeueReason
		wantInadmissible  bool
		wantRequeued      bool
		wantTotalRequests []workload.PodSetResources
		// wantSentGeneration is the generation handed back on the reconcile
		// channel, 0 when nothing is sent.
		wantSentGeneration int64
	}{
		"requeues with the charges it holds while the object has not changed": {
			draIntegration:    true,
			clientGeneration:  1,
			requeueReason:     RequeueReasonGeneric,
			wantRequeued:      true,
			wantTotalRequests: gpuCharge,
		},
		"keeps charges refreshed while the workload is inflight": {
			draIntegration:    true,
			clientGeneration:  1,
			refreshCharges:    true,
			requeueReason:     RequeueReasonNoFit,
			wantRequeued:      true,
			wantTotalRequests: refreshedGPUCharge,
		},
		"namespace mismatch remains inadmissible after charges refresh": {
			draIntegration:    true,
			clientGeneration:  1,
			refreshCharges:    true,
			requeueReason:     RequeueReasonNamespaceMismatch,
			wantInadmissible:  true,
			wantRequeued:      true,
			wantTotalRequests: refreshedGPUCharge,
		},
		"hands the workload to the controller once the object has moved on": {
			draIntegration:     true,
			clientGeneration:   2,
			requeueReason:      RequeueReasonGeneric,
			wantSentGeneration: 2,
		},
		"requeues without a hand-back when KueueDRAIntegration is off": {
			clientGeneration: 2,
			requeueReason:    RequeueReasonGeneric,
			wantRequeued:     true,
			// Preprocessed DRA charges are ignored while the integration is off.
			wantTotalRequests: []workload.PodSetResources{{
				Name:           kueue.DefaultPodSetName,
				Requests:       resources.NewRequestsFromMap(nil),
				PerPodRequests: resources.NewRequestsFromMap(nil),
				Count:          1,
			}},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, tc.draIntegration)
			ctx, log := utiltesting.ContextWithLog(t)

			// The pod spec carries a resourceClaim, so the workload is DRA-backed; the
			// quota key it translates to ("gpu") only ever comes from preprocessing.
			wl := utiltestingapi.MakeWorkload("wl", defaultNamespace).Queue("lq").Generation(1).PodSets(
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).PodSpec(corev1.PodSpec{
					ResourceClaims: []corev1.PodResourceClaim{{Name: "rc", ResourceClaimTemplateName: &claimTmpl}},
				}).Obj(),
			).Obj()
			peer := wl.DeepCopy()
			peer.Name = "peer"
			clientWl := wl.DeepCopy()
			clientWl.Generation = tc.clientGeneration
			clientWl.ResourceVersion = "1"

			lq := utiltestingapi.MakeLocalQueue("lq", defaultNamespace).ClusterQueue("cq").Obj()
			kClient := utiltesting.NewClientBuilder().
				WithObjects(clientWl, lq).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				Build()
			// Keep the queued object at the version the client actually stored.
			// In the refreshed-charge case, this makes the changed TotalRequests
			// the only reason Update should recompute SchedulingHash.
			storedWl := &kueue.Workload{}
			if err := kClient.Get(ctx, client.ObjectKeyFromObject(wl), storedWl); err != nil {
				t.Fatalf("Failed reading workload from client: %v", err)
			}
			wl.ResourceVersion = storedWl.ResourceVersion
			manager := NewManagerForUnitTests(kClient, nil, WithPreemptionExpectations(preemptexpectations.New()))
			draCh := make(chan event.TypedGenericEvent[*kueue.Workload], 1)
			manager.SetDRAReconcileChannel(draCh)
			if err := manager.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.BestEffortFIFO).Obj()); err != nil {
				t.Fatalf("Failed adding ClusterQueue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Failed adding LocalQueue: %v", err)
			}
			// With KueueDRAIntegration on, AddLocalQueue hands pre-existing DRA
			// workloads to the controller, so drain that send.
			select {
			case <-draCh:
			default:
			}

			// The workload controller preprocesses generation 1 and queues it.
			charges := workload.WithPreprocessedDRAResources(
				map[kueue.PodSetReference]corev1.ResourceList{
					kueue.DefaultPodSetName: {"gpu": *resource.NewQuantity(1, resource.DecimalSI)},
				},
				nil,
			)
			if err := manager.AddOrUpdateWorkload(ctx, log, wl, charges); err != nil {
				t.Fatalf("Failed adding workload: %v", err)
			}
			// Check the workload out the way the scheduler does, so the Info
			// remembers which ClusterQueue it was borrowed from.
			head := manager.PopFrom("cq")
			if head == nil {
				t.Fatal("expected to pop workload")
			}
			inflight := &head.Info
			if tc.refreshCharges {
				if tc.requeueReason == RequeueReasonNoFit {
					peerCharges := workload.WithPreprocessedDRAResources(
						map[kueue.PodSetReference]corev1.ResourceList{
							kueue.DefaultPodSetName: {"gpu": *resource.NewQuantity(2, resource.DecimalSI)},
						},
						nil,
					)
					if err := manager.AddOrUpdateWorkload(ctx, log, peer, peerCharges); err != nil {
						t.Fatalf("Failed adding peer workload with refreshed charges: %v", err)
					}
				}
				refreshedCharges := workload.WithPreprocessedDRAResources(
					map[kueue.PodSetReference]corev1.ResourceList{
						kueue.DefaultPodSetName: {"gpu": *resource.NewQuantity(2, resource.DecimalSI)},
					},
					nil,
				)
				if err := manager.AddOrUpdateWorkload(ctx, log, wl, refreshedCharges); err != nil {
					t.Fatalf("Failed refreshing workload charges while inflight: %v", err)
				}
				// Requeue carries these newer requests onto the checked-out Info. The
				// hash must be invalidated because it still describes the old charges.
				inflight.SchedulingHash = probe
			}

			if got := manager.RequeueWorkload(ctx, inflight, tc.requeueReason, ""); got != tc.wantRequeued {
				t.Errorf("RequeueWorkload() = %t, want %t", got, tc.wantRequeued)
			}
			gotInadmissible := manager.hm.ClusterQueue("cq").workloads.GetInadmissible(workload.Key(inflight.Obj)) != nil
			if tc.refreshCharges && gotInadmissible != tc.wantInadmissible {
				t.Errorf("workload inadmissible = %t, want %t", gotInadmissible, tc.wantInadmissible)
			}
			if tc.requeueReason == RequeueReasonNoFit {
				peerInfo := manager.hm.ClusterQueue("cq").trackedInfo(workload.Key(peer))
				if peerInfo == nil {
					t.Fatal("peer workload was not retained in the ClusterQueue")
				}
				if manager.hm.ClusterQueue("cq").workloads.GetActive(workload.Key(peer)) == nil {
					t.Error("peer with refreshed DRA charges was not kept active")
				}
				if diff := gocmp.Diff(refreshedGPUCharge, peerInfo.TotalRequests,
					cmpopts.IgnoreFields(workload.PodSetResources{}, "Flavors"),
					gocmp.Comparer(resources.Equal)); diff != "" {
					t.Errorf("peer TotalRequests (-want,+got):\n%s", diff)
				}
			}
			if tc.refreshCharges && inflight.SchedulingHash == probe {
				t.Errorf("SchedulingHash retained stale probe %q after refreshed DRA charges were copied", probe)
			}

			var gotTotalRequests []workload.PodSetResources
			if tracked := manager.hm.ClusterQueue("cq").trackedInfo(workload.Key(inflight.Obj)); tracked != nil {
				gotTotalRequests = tracked.TotalRequests
			}
			if diff := gocmp.Diff(tc.wantTotalRequests, gotTotalRequests,
				cmpopts.IgnoreFields(workload.PodSetResources{}, "Flavors"),
				gocmp.Comparer(resources.Equal)); diff != "" {
				t.Errorf("queued TotalRequests (-want,+got):\n%s", diff)
			}

			var gotSentGeneration int64
			select {
			case ev := <-draCh:
				gotSentGeneration = ev.Object.Generation
			default:
			}
			if gotSentGeneration != tc.wantSentGeneration {
				t.Errorf("generation sent to the reconcile channel = %d, want %d", gotSentGeneration, tc.wantSentGeneration)
			}
		})
	}
}

// TestAddClusterQueueOrphans verifies that when a ClusterQueue is recreated,
// it adopts the existing workloads.
func TestAddClusterQueueOrphans(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	queues := []*kueue.LocalQueue{
		utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq").Obj(),
		utiltestingapi.MakeLocalQueue("bar", "").ClusterQueue("cq").Obj(),
	}
	kClient := utiltesting.NewFakeClient(
		utiltestingapi.MakeWorkload("a", "").Queue("foo").Creation(now.Add(time.Second)).Obj(),
		utiltestingapi.MakeWorkload("b", "").Queue("bar").Creation(now).Obj(),
		utiltestingapi.MakeWorkload("c", "").Queue("foo").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).Obj(),
		utiltestingapi.MakeWorkload("d", "").Queue("baz").Obj(),
		queues[0],
		queues[1],
	)
	queueOptions := []Option{WithPreemptionExpectations(preemptexpectations.New())}
	manager := NewManagerForUnitTests(kClient, nil, queueOptions...)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding cluster queue %s: %v", cq.Name, err)
	}
	for _, q := range queues {
		if err := manager.AddLocalQueue(ctx, q); err != nil {
			t.Fatalf("Failed adding queue %s: %v", q.Name, err)
		}
	}

	wantActiveWorkloads := map[kueue.ClusterQueueReference][]workload.Reference{
		"cq": {"/a", "/b"},
	}
	if diff := gocmp.Diff(wantActiveWorkloads, manager.Dump(), cmpDump...); diff != "" {
		t.Errorf("Unexpected active workloads after creating all objects (-want,+got):\n%s", diff)
	}

	// Recreating the ClusterQueue.
	manager.DeleteClusterQueue(log, cq)
	wantActiveWorkloads = nil
	if diff := gocmp.Diff(wantActiveWorkloads, manager.Dump(), cmpDump...); diff != "" {
		t.Errorf("Unexpected active workloads after deleting ClusterQueue (-want,+got):\n%s", diff)
	}

	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Could not re-add ClusterQueue: %v", err)
	}
	workloads := popNamesFromCQ(manager.hm.ClusterQueue("cq"))
	wantWorkloads := []workload.Reference{"/b", "/a"}
	if diff := gocmp.Diff(wantWorkloads, workloads); diff != "" {
		t.Errorf("Workloads popped in the wrong order from clusterQueue:\n%s", diff)
	}
}

// TestAddQueuesRespectRequeueBackoff tests that a workload still waiting for
// its requeue backoff is not made available to the scheduler when its
// LocalQueue or ClusterQueue is added, for example when Kueue starts.
func TestAddQueuesRespectRequeueBackoff(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	lq := utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj()

	cases := map[string]struct {
		localQueueFirst bool
	}{
		"LocalQueue added after the ClusterQueue": {},
		"ClusterQueue added after the LocalQueue": {
			localQueueFirst: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			kClient := utiltesting.NewFakeClient(
				utiltestingapi.MakeWorkload("ready", "earth").Queue("foo").Obj(),
				utiltestingapi.MakeWorkload("backoff", "earth").Queue("foo").
					RequeueState(new(int32(1)), new(metav1.NewTime(now.Add(time.Hour)))).
					Condition(metav1.Condition{
						Type:   kueue.WorkloadRequeued,
						Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadEvictedByPodsReadyTimeout,
					}).
					Obj(),
				lq,
			)
			manager := NewManagerForUnitTests(kClient, nil,
				WithClock(testingclock.NewFakeClock(now)),
				WithPreemptionExpectations(preemptexpectations.New()))
			if tc.localQueueFirst {
				if err := manager.AddLocalQueue(ctx, lq); err != nil {
					t.Fatalf("Failed adding queue: %v", err)
				}
			}
			if err := manager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Failed adding clusterQueue: %v", err)
			}
			if !tc.localQueueFirst {
				if err := manager.AddLocalQueue(ctx, lq); err != nil {
					t.Fatalf("Failed adding queue: %v", err)
				}
			}

			wantActive := map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"earth/ready"}}
			if diff := gocmp.Diff(wantActive, manager.Dump(), cmpDump...); diff != "" {
				t.Errorf("Unexpected active workloads (-want,+got):\n%s", diff)
			}
			wantInadmissible := map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"earth/backoff"}}
			if diff := gocmp.Diff(wantInadmissible, manager.DumpInadmissible(), cmpDump...); diff != "" {
				t.Errorf("Unexpected inadmissible workloads (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestUpdateClusterQueue tests that a ClusterQueue transfers cohorts on update.
// Inadmissible workloads should become active.
func TestUpdateClusterQueue(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	clusterQueues := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("cq1").Cohort("alpha").Obj(),
		utiltestingapi.MakeClusterQueue("cq2").Cohort("beta").Obj(),
	}
	queues := []*kueue.LocalQueue{
		utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj(),
		utiltestingapi.MakeLocalQueue("bar", defaultNamespace).ClusterQueue("cq2").Obj(),
	}
	now := time.Now()
	workloads := []*kueue.Workload{
		utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(now.Add(time.Second)).Obj(),
		utiltestingapi.MakeWorkload("b", defaultNamespace).Queue("bar").Creation(now).Obj(),
	}
	// Setup.
	cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
	manager, watcher := NewManagerForUnitTestsWithRequeuer(cl, nil)

	for _, cq := range clusterQueues {
		if err := manager.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("Failed adding clusterQueue %s: %v", cq.Name, err)
		}
		// Increase the popCycle to ensure that the workload will be added as inadmissible.
		manager.getClusterQueue(kueue.ClusterQueueReference(cq.Name)).popCycle++
	}
	for _, q := range queues {
		if err := manager.AddLocalQueue(ctx, q); err != nil {
			t.Fatalf("Failed adding queue %s: %v", q.Name, err)
		}
	}
	// Add inadmissible workloads.
	for _, w := range workloads {
		if err := cl.Create(ctx, w); err != nil {
			t.Fatalf("Failed adding workload to client: %v", err)
		}
		manager.RequeueWorkload(ctx, workload.NewInfo(log, w), RequeueReasonGeneric, "")
	}

	// Verify that all workloads are marked as inadmissible after creation.
	inadmissibleWorkloads := manager.DumpInadmissible()
	wantInadmissibleWorkloads := map[kueue.ClusterQueueReference][]workload.Reference{
		"cq1": {"default/a"},
		"cq2": {"default/b"},
	}
	if diff := gocmp.Diff(wantInadmissibleWorkloads, inadmissibleWorkloads); diff != "" {
		t.Errorf("Unexpected set of inadmissible workloads (-want +got):\n%s", diff)
	}
	activeWorkloads := manager.Dump()
	if diff := gocmp.Diff(map[kueue.ClusterQueueReference][]workload.Reference(nil), activeWorkloads); diff != "" {
		t.Errorf("Unexpected active workloads (-want +got):\n%s", diff)
	}

	// Put cq2 in the same cohort as cq1.
	clusterQueues[1].Spec.CohortName = clusterQueues[0].Spec.CohortName
	if err := manager.UpdateClusterQueue(clusterQueues[1], true); err != nil {
		t.Fatalf("Failed to update ClusterQueue: %v", err)
	}

	wantCohorts := map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{
		"alpha": sets.New[kueue.ClusterQueueReference]("cq1", "cq2"),
	}
	gotCohorts := make(map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference])
	for name, cohort := range manager.hm.Cohorts() {
		gotCohorts[name] = sets.New[kueue.ClusterQueueReference]()
		for _, cq := range cohort.ChildCQs() {
			gotCohorts[name].Insert(cq.GetName())
		}
	}
	if diff := gocmp.Diff(gotCohorts, wantCohorts); diff != "" {
		t.Errorf("Unexpected ClusterQueues in cohorts (-want,+got):\n%s", diff)
	}

	watcher.ProcessRequeues(ctx)

	// Verify that all workloads are active after the update.
	inadmissibleWorkloads = manager.DumpInadmissible()
	if diff := gocmp.Diff(map[kueue.ClusterQueueReference][]workload.Reference(nil), inadmissibleWorkloads); diff != "" {
		t.Errorf("Unexpected set of inadmissible workloads (-want +got):\n%s", diff)
	}
	activeWorkloads = manager.Dump()
	wantActiveWorkloads := map[kueue.ClusterQueueReference][]workload.Reference{
		"cq1": {"default/a"},
		"cq2": {"default/b"},
	}
	if diff := gocmp.Diff(wantActiveWorkloads, activeWorkloads); diff != "" {
		t.Errorf("Unexpected active workloads (-want +got):\n%s", diff)
	}
}

func TestResyncClusterQueueGaugeMetrics(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	defer metrics.InitMetricVectors(nil)

	customLabels := metrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{{Name: "team"}})
	fakeClient := utiltesting.NewFakeClient(
		utiltesting.MakeNamespace(defaultNamespace),
		utiltestingapi.MakeWorkload("done", defaultNamespace).Queue("foo").Finished().Obj(),
	)
	manager, _ := NewManagerForUnitTestsWithRequeuer(fakeClient, nil, WithCustomLabels(customLabels))

	cq := utiltestingapi.MakeClusterQueue("cq1").Label("team", "alpha").Obj()
	lq := utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj()
	wl := utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(time.Now()).Obj()
	customLabels.CQStore("cq1", cq.GetLabels(), cq.GetAnnotations())

	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding clusterQueue: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Failed adding queue: %v", err)
	}
	if err := fakeClient.Create(ctx, wl); err != nil {
		t.Fatalf("Failed adding workload to client: %v", err)
	}
	manager.RequeueWorkload(ctx, workload.NewInfo(log, wl), RequeueReasonGeneric, "")
	manager.ResyncClusterQueueGaugeMetrics("cq1")

	expectPending := func(team string, count int) {
		t.Helper()
		got := len(testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{
			"cluster_queue": "cq1",
			"custom_team":   team,
		}))
		if got != count {
			t.Fatalf("Unexpected pending workload metric count for team %q: got %d, want %d", team, got, count)
		}
	}
	expectFinished := func(team string, count int) {
		t.Helper()
		got := len(testingmetrics.CollectFilteredGaugeVec(metrics.FinishedWorkloads, map[string]string{
			"cluster_queue": "cq1",
			"custom_team":   team,
		}))
		if got != count {
			t.Fatalf("Unexpected finished workload metric count for team %q: got %d, want %d", team, got, count)
		}
	}

	expectPending("alpha", 2)
	expectFinished("alpha", 1)

	customLabels.CQStore("cq1", map[string]string{"team": "beta"}, nil)
	metrics.ClearClusterQueueMetrics("cq1")
	manager.ResyncClusterQueueGaugeMetrics("cq1")

	expectPending("alpha", 0)
	expectFinished("alpha", 0)
	expectPending("beta", 2)
	expectFinished("beta", 1)
}

func TestResyncLocalQueueGaugeMetrics(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	defer metrics.InitMetricVectors(nil)

	customLabels := metrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{{Name: "team", SourceKind: new(configapi.SourceKindLocalQueue)}})
	fakeClient := utiltesting.NewFakeClient(
		utiltesting.MakeNamespace(defaultNamespace),
		utiltestingapi.MakeWorkload("done", defaultNamespace).Queue("foo").Finished().Obj(),
	)
	manager, _ := NewManagerForUnitTestsWithRequeuer(fakeClient, nil,
		WithCustomLabels(customLabels),
		WithLocalQueueMetrics(&metrics.LocalQueueMetricsConfig{Enabled: true, QueueSelector: labels.Everything()}),
	)

	cq := utiltestingapi.MakeClusterQueue("cq1").Obj()
	lq := utiltestingapi.MakeLocalQueue("foo", defaultNamespace).Label("team", "alpha").ClusterQueue("cq1").Obj()
	wl := utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(time.Now()).Obj()
	customLabels.LQStore(queue.Key(lq), lq.GetLabels(), lq.GetAnnotations())

	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding clusterQueue: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Failed adding queue: %v", err)
	}
	if err := fakeClient.Create(ctx, wl); err != nil {
		t.Fatalf("Failed adding workload to client: %v", err)
	}
	manager.RequeueWorkload(ctx, workload.NewInfo(log, wl), RequeueReasonGeneric, "")
	manager.ResyncLocalQueueGaugeMetrics(queue.Key(lq))

	expectPending := func(team string, count int) {
		t.Helper()
		got := len(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{
			"name":        "foo",
			"namespace":   defaultNamespace,
			"custom_team": team,
		}))
		if got != count {
			t.Fatalf("Unexpected local queue pending metric count for team %q: got %d, want %d", team, got, count)
		}
	}
	expectFinished := func(team string, count int) {
		t.Helper()
		got := len(testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueueFinishedWorkloads, map[string]string{
			"name":        "foo",
			"namespace":   defaultNamespace,
			"custom_team": team,
		}))
		if got != count {
			t.Fatalf("Unexpected local queue finished metric count for team %q: got %d, want %d", team, got, count)
		}
	}

	expectPending("alpha", 2)
	expectFinished("alpha", 1)

	updatedLq := lq.DeepCopy()
	updatedLq.Labels["team"] = "beta"
	customLabels.LQStore(queue.Key(updatedLq), updatedLq.GetLabels(), updatedLq.GetAnnotations())
	if err := manager.UpdateLocalQueue(log, updatedLq); err != nil {
		t.Fatalf("Failed to update local queue: %v", err)
	}
	clearLQMetrics(queue.Key(updatedLq))
	manager.ResyncLocalQueueGaugeMetrics(queue.Key(updatedLq))

	expectPending("alpha", 0)
	expectFinished("alpha", 0)
	expectPending("beta", 2)
	expectFinished("beta", 1)
}

func TestPendingResourceMetrics(t *testing.T) {
	// CQ with cpu configured — this populates configuredResources, which is the
	// anchor set for pending metrics (mirroring resource_reservation's Quotas).
	cq := utiltestingapi.MakeClusterQueue("cq1").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("default-flavor").
				Resource(corev1.ResourceCPU, "10").
				Obj(),
		).Obj()
	lq := utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj()
	wl1 := utiltestingapi.MakeWorkload("wl1", defaultNamespace).Queue("foo").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "2").Obj()).
		Creation(time.Now()).Obj()
	wl2 := utiltestingapi.MakeWorkload("wl2", defaultNamespace).Queue("foo").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "3").Obj()).
		Creation(time.Now()).Obj()

	cases := map[string]struct {
		ops       func(t *testing.T, log logr.Logger, manager *Manager)
		wantValue float64
	}{
		"add single workload": {
			ops: func(t *testing.T, log logr.Logger, manager *Manager) {
				if err := manager.AddOrUpdateWorkload(t.Context(), log, wl1); err != nil {
					t.Fatalf("Failed adding wl1: %v", err)
				}
			},
			wantValue: 2.0,
		},
		"add two workloads accumulates resources": {
			ops: func(t *testing.T, log logr.Logger, manager *Manager) {
				if err := manager.AddOrUpdateWorkload(t.Context(), log, wl1); err != nil {
					t.Fatalf("Failed adding wl1: %v", err)
				}
				if err := manager.AddOrUpdateWorkload(t.Context(), log, wl2); err != nil {
					t.Fatalf("Failed adding wl2: %v", err)
				}
			},
			wantValue: 5.0,
		},
		"delete one of two workloads reduces resources": {
			ops: func(t *testing.T, log logr.Logger, manager *Manager) {
				if err := manager.AddOrUpdateWorkload(t.Context(), log, wl1); err != nil {
					t.Fatalf("Failed adding wl1: %v", err)
				}
				if err := manager.AddOrUpdateWorkload(t.Context(), log, wl2); err != nil {
					t.Fatalf("Failed adding wl2: %v", err)
				}
				manager.DeleteWorkload(log, workload.Key(wl2))
			},
			wantValue: 2.0,
		},
		"delete all workloads keeps configured series at zero": {
			ops: func(t *testing.T, log logr.Logger, manager *Manager) {
				if err := manager.AddOrUpdateWorkload(t.Context(), log, wl1); err != nil {
					t.Fatalf("Failed adding wl1: %v", err)
				}
				manager.DeleteWorkload(log, workload.Key(wl1))
			},
			wantValue: 0.0,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
			manager, _ := NewManagerForUnitTestsWithRequeuer(cl, nil, WithPreemptionExpectations(preemptexpectations.New()), WithResourceMetrics(true))
			if err := manager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Failed adding clusterQueue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Failed adding queue: %v", err)
			}

			metrics.ClusterQueueResourcePending.Reset()
			pendingLabels := map[string]string{"cluster_queue": "cq1", "resource": "cpu"}

			tc.ops(t, log, manager)

			expectGaugeCount(t, metrics.ClusterQueueResourcePending, 1, pendingLabels)
			expectGaugeValue(t, metrics.ClusterQueueResourcePending, pendingLabels, tc.wantValue)
		})
	}
}

func expectGaugeCount(t *testing.T, collector prometheus.Collector, want int, labels map[string]string) {
	t.Helper()
	got := len(testingmetrics.CollectFilteredGaugeVec(collector, labels))
	if got != want {
		t.Fatalf("unexpected metric count for labels %v: got=%d want=%d", labels, got, want)
	}
}

func expectGaugeValue(t *testing.T, collector prometheus.Collector, labels map[string]string, want float64) {
	t.Helper()
	dps := testingmetrics.CollectFilteredGaugeVec(collector, labels)
	if len(dps) != 1 {
		t.Fatalf("expected exactly one metric for labels %v, got=%d", labels, len(dps))
	}
	if dps[0].Value != want {
		t.Fatalf("unexpected metric value for labels %v: got=%v want=%v", labels, dps[0].Value, want)
	}
}

func TestRequeueWorkloadsCohortCycle(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	cohorts := []*kueue.Cohort{
		utiltestingapi.MakeCohort("cohort-a").Parent("cohort-b").Obj(),
		utiltestingapi.MakeCohort("cohort-b").Parent("cohort-c").Obj(),
		utiltestingapi.MakeCohort("cohort-c").Parent("cohort-a").Obj(),
	}
	cq := utiltestingapi.MakeClusterQueue("cq1").Cohort("cohort-a").Obj()
	lq := utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj()
	wl := utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(time.Now()).Obj()
	expectedAssigned := map[workload.Reference]queue.LocalQueueReference{defaultNamespace + "/a": defaultNamespace + "/foo"}
	// Setup.
	cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
	manager, requeuer := NewManagerForUnitTestsWithRequeuer(cl, nil)
	for _, cohort := range cohorts {
		manager.AddOrUpdateCohort(ctx, cohort)
	}
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding clusterQueue %s: %v", cq.Name, err)
	}
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Failed adding queue %s: %v", lq.Name, err)
	}
	if err := cl.Create(ctx, wl); err != nil {
		t.Fatalf("Failed adding workload to client: %v", err)
	}
	if diff := gocmp.Diff(map[workload.Reference]queue.LocalQueueReference{}, manager.workloadAssignedQueues); diff != "" {
		t.Errorf("Expected no workloads to be assigned (-want,+got):\n%s", diff)
	}
	// This test will pass with the removal of this line.
	// Update once we find a solution to #3066.
	manager.RequeueWorkload(ctx, workload.NewInfo(log, wl), RequeueReasonGeneric, "")

	// This method is where we do a cycle check. We call it to ensure
	// it behaves properly when a cycle exists
	NotifyRetryInadmissible(manager, sets.New[kueue.ClusterQueueReference]("cq1"))
	requeuer.ProcessRequeues(ctx)

	if diff := gocmp.Diff(expectedAssigned, manager.workloadAssignedQueues); diff != "" {
		t.Errorf("Unexpected assigned workloads (-want,+got):\n%s", diff)
	}
}

func TestDeleteCohortRequeuesInadmissibleWorkloads(t *testing.T) {
	cases := map[string]struct {
		cohorts       []*kueue.Cohort
		clusterQueues []*kueue.ClusterQueue
		deleteCohort  kueue.CohortReference
		wantRoots     sets.Set[kueue.CohortReference]
	}{
		"deleting a child with descendants requeues both trees": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("parent").Parent("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("parent").Obj(),
				utiltestingapi.MakeCohort("grandchild").Parent("child").Obj(),
			},
			deleteCohort: "child",
			wantRoots:    sets.New[kueue.CohortReference]("root", "child"),
		},
		"deleting a leaf requeues the surviving root": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("leaf").Parent("root").Obj(),
			},
			deleteCohort: "leaf",
			wantRoots:    sets.New[kueue.CohortReference]("root"),
		},
		"deleting a leaf also removes its empty implicit root": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("leaf").Parent("implicit-root").Obj(),
			},
			deleteCohort: "leaf",
			wantRoots:    sets.New[kueue.CohortReference](),
		},
		"deleting a leaf requeues its surviving implicit root": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("leaf").Parent("implicit-root").Obj(),
				utiltestingapi.MakeCohort("sibling").Parent("implicit-root").Obj(),
			},
			deleteCohort: "leaf",
			wantRoots:    sets.New[kueue.CohortReference]("implicit-root"),
		},
		"deleting an explicit root requeues its implicit replacement": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Cohort("root").Obj(),
			},
			deleteCohort: "root",
			wantRoots:    sets.New[kueue.CohortReference]("root"),
		},
		"deleting a member of a cycle requeues the resulting root": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("a").Parent("b").Obj(),
				utiltestingapi.MakeCohort("b").Parent("a").Obj(),
			},
			deleteCohort: "a",
			wantRoots:    sets.New[kueue.CohortReference]("a"),
		},
		"deleting a child of a cycle only requeues its implicit replacement": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("a").Parent("b").Obj(),
				utiltestingapi.MakeCohort("b").Parent("a").Obj(),
				utiltestingapi.MakeCohort("child").Parent("a").Obj(),
				utiltestingapi.MakeCohort("grandchild").Parent("child").Obj(),
			},
			deleteCohort: "child",
			wantRoots:    sets.New[kueue.CohortReference]("child"),
		},
		"deleting a missing cohort does not requeue any tree": {
			deleteCohort: "missing",
			wantRoots:    sets.New[kueue.CohortReference](),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			manager, requeuer := NewManagerForUnitTestsWithRequeuer(utiltesting.NewFakeClient(), nil)
			for _, cohort := range tc.cohorts {
				manager.AddOrUpdateCohort(ctx, cohort)
			}
			for _, cq := range tc.clusterQueues {
				if err := manager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Failed adding ClusterQueue %q: %v", cq.Name, err)
				}
			}
			requeuer.ProcessRequeues(ctx)

			manager.DeleteCohort(tc.deleteCohort)
			if diff := gocmp.Diff(tc.wantRoots, requeuer.cohorts); diff != "" {
				t.Errorf("Unexpected Cohort requeues after deletion (-want,+got):\n%s", diff)
			}

			requeuer.ProcessRequeues(ctx)
			manager.DeleteCohort(tc.deleteCohort)
			if diff := gocmp.Diff(sets.New[kueue.CohortReference](), requeuer.cohorts); diff != "" {
				t.Errorf("Unexpected Cohort requeues after repeated deletion (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestQueueInadmissibleWorkloads(t *testing.T) {
	now := time.Now()
	cases := map[string]struct {
		cohorts       []*kueue.Cohort
		clusterQueues []*kueue.ClusterQueue
		localQueues   []*kueue.LocalQueue
		workloads     []*kueue.Workload
		cqNames       sets.Set[kueue.ClusterQueueReference]
		// Queue and Cohort changes are applied after the
		// workloads become inadmissible and the setup requeues are processed.
		updatedClusterQueues      []*kueue.ClusterQueue
		updatedCohorts            []*kueue.Cohort
		deletedCohorts            []kueue.CohortReference
		wantInadmissible          map[kueue.ClusterQueueReference][]workload.Reference
		wantActive                map[kueue.ClusterQueueReference][]workload.Reference
		wantMoveWorkloadsLogCount int
		wantMovedCount            int
	}{
		"moving a ClusterQueue to another cohort requeues the cohort it left": {
			// cq2 moves from alpha to beta, so the quota it borrowed in alpha
			// is free again for cq1.
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("alpha").Obj(),
				utiltestingapi.MakeCohort("beta").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq1").Cohort("alpha").Obj(),
				utiltestingapi.MakeClusterQueue("cq2").Cohort("alpha").Obj(),
			},
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(now).Obj(),
			},
			updatedClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq2").Cohort("beta").Obj(),
			},
			wantActive: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/a"},
			},
			wantMovedCount:            1,
			wantMoveWorkloadsLogCount: 2,
		},
		"a ClusterQueue leaving its cohort requeues the cohort it left": {
			// alpha is implicit: it exists only through its ClusterQueues.
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq1").Cohort("alpha").Obj(),
				utiltestingapi.MakeClusterQueue("cq2").Cohort("alpha").Obj(),
			},
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(now).Obj(),
			},
			updatedClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq2").Obj(),
			},
			wantActive: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/a"},
			},
			wantMovedCount:            1,
			wantMoveWorkloadsLogCount: 1,
		},
		"moving a Cohort to another parent requeues the tree it left": {
			// Tree structure before the move:
			//   root1
			//   ├── cq1
			//   └── child
			//       └── cq2
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root1").Obj(),
				utiltestingapi.MakeCohort("root2").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root1").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq1").Cohort("root1").Obj(),
				utiltestingapi.MakeClusterQueue("cq2").Cohort("child").Obj(),
			},
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(now).Obj(),
			},
			updatedCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("child").Parent("root2").Obj(),
			},
			wantActive: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/a"},
			},
			wantMovedCount:            1,
			wantMoveWorkloadsLogCount: 2,
		},
		"moving a ClusterQueue into a cohort cycle requeues the cohort it left": {
			// cq2 moves from alpha into the cycle x <-> y.
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("alpha").Obj(),
				utiltestingapi.MakeCohort("x").Parent("y").Obj(),
				utiltestingapi.MakeCohort("y").Parent("x").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq1").Cohort("alpha").Obj(),
				utiltestingapi.MakeClusterQueue("cq2").Cohort("alpha").Obj(),
			},
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(now).Obj(),
			},
			updatedClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq2").Cohort("x").Obj(),
			},
			wantActive: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/a"},
			},
			wantMovedCount:            1,
			wantMoveWorkloadsLogCount: 1,
		},
		"deleting a child Cohort with a ClusterQueue requeues both trees": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq1").Cohort("root").Obj(),
				utiltestingapi.MakeClusterQueue("cq2").Cohort("child").Obj(),
			},
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj(),
				utiltestingapi.MakeLocalQueue("bar", defaultNamespace).ClusterQueue("cq2").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(now).Obj(),
				utiltestingapi.MakeWorkload("b", defaultNamespace).Queue("bar").Creation(now.Add(time.Second)).Obj(),
			},
			deletedCohorts: []kueue.CohortReference{"child"},
			wantActive: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/a"},
				"cq2": {"default/b"},
			},
			wantMovedCount:            2,
			wantMoveWorkloadsLogCount: 2,
		},
		"moving a Cohort into a cycle requeues the tree it left": {
			// child, with cq2, moves under its own child loop, which makes a
			// cycle and leaves cq1 alone in root1.
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root1").Obj(),
				utiltestingapi.MakeCohort("child").Parent("root1").Obj(),
				utiltestingapi.MakeCohort("loop").Parent("child").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq1").Cohort("root1").Obj(),
				utiltestingapi.MakeClusterQueue("cq2").Cohort("child").Obj(),
			},
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(now).Obj(),
			},
			updatedCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("child").Parent("loop").Obj(),
			},
			wantActive: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/a"},
			},
			wantMovedCount:            1,
			wantMoveWorkloadsLogCount: 1,
		},
		"deduplication with shared root": {
			// Tree structure:
			//   root
			//   ├── child1
			//   │   └── cq1
			//   └── child2
			//       └── cq2
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child1").Parent("root").Obj(),
				utiltestingapi.MakeCohort("child2").Parent("root").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq1").Cohort("child1").Obj(),
				utiltestingapi.MakeClusterQueue("cq2").Cohort("child2").Obj(),
			},
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj(),
				utiltestingapi.MakeLocalQueue("bar", defaultNamespace).ClusterQueue("cq2").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(now).Obj(),
				utiltestingapi.MakeWorkload("b", defaultNamespace).Queue("bar").Creation(now.Add(time.Second)).Obj(),
			},
			cqNames:          sets.New[kueue.ClusterQueueReference]("cq1", "cq2"),
			wantInadmissible: nil,
			wantActive: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/a"},
				"cq2": {"default/b"},
			},
			// Verify deduplication: although cq1 and cq2 share the same root, the
			// "Attempting to move workloads" log should appear only once.
			wantMoveWorkloadsLogCount: 1,
			wantMovedCount:            2,
		},
		"cohort subtree aggregates count across multiple cluster queues": {
			// Tree structure:
			//   root
			//   ├── child1
			//   │   ├── cq1 (1 workload)
			//   │   └── cq2 (1 workload)
			//   └── child2
			//       └── cq3 (2 workload)
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("child1").Parent("root").Obj(),
				utiltestingapi.MakeCohort("child2").Parent("root").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq1").Cohort("child1").Obj(),
				utiltestingapi.MakeClusterQueue("cq2").Cohort("child1").Obj(),
				utiltestingapi.MakeClusterQueue("cq3").Cohort("child2").Obj(),
			},
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("q1", defaultNamespace).ClusterQueue("cq1").Obj(),
				utiltestingapi.MakeLocalQueue("q2", defaultNamespace).ClusterQueue("cq2").Obj(),
				utiltestingapi.MakeLocalQueue("q3", defaultNamespace).ClusterQueue("cq3").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("q1").Creation(now).Obj(),
				utiltestingapi.MakeWorkload("b", defaultNamespace).Queue("q2").Creation(now.Add(time.Second)).Obj(),
				utiltestingapi.MakeWorkload("c", defaultNamespace).Queue("q3").Creation(now.Add(2 * time.Second)).Obj(),
				utiltestingapi.MakeWorkload("d", defaultNamespace).Queue("q3").Creation(now.Add(3 * time.Second)).Obj(),
			},
			cqNames: sets.New[kueue.ClusterQueueReference]("cq1", "cq2", "cq3"),
			wantActive: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/a"},
				"cq2": {"default/b"},
				"cq3": {"default/c", "default/d"},
			},
			wantMoveWorkloadsLogCount: 1,
			wantMovedCount:            4,
		},
		"cohort cycle": {
			// cohort-a -> cohort-b -> cohort-c -> cohort-a
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-a").Parent("cohort-b").Obj(),
				utiltestingapi.MakeCohort("cohort-b").Parent("cohort-c").Obj(),
				utiltestingapi.MakeCohort("cohort-c").Parent("cohort-a").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq1").Cohort("cohort-a").Obj(),
			},
			localQueues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", defaultNamespace).ClusterQueue("cq1").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", defaultNamespace).Queue("foo").Creation(now).Obj(),
			},
			cqNames: sets.New[kueue.ClusterQueueReference]("cq1"),
			wantInadmissible: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/a"},
			},
			wantActive: nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			var moveWorkloadsLogCount int
			logger := funcr.New(func(prefix, args string) {
				if strings.Contains(args, "Attempting to move workloads") {
					moveWorkloadsLogCount++
				}
			}, funcr.Options{Verbosity: 4})
			ctx := logr.NewContext(t.Context(), logger)

			cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
			manager, watcher := NewManagerForUnitTestsWithRequeuer(cl, nil)

			for _, cohort := range tc.cohorts {
				manager.AddOrUpdateCohort(ctx, cohort)
			}
			for _, cq := range tc.clusterQueues {
				if err := manager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Failed adding clusterQueue %s: %v", cq.Name, err)
				}
				manager.getClusterQueue(kueue.ClusterQueueReference(cq.Name)).popCycle++
			}
			for _, lq := range tc.localQueues {
				if err := manager.AddLocalQueue(ctx, lq); err != nil {
					t.Fatalf("Failed adding queue %s: %v", lq.Name, err)
				}
			}
			if len(tc.updatedClusterQueues) > 0 || len(tc.updatedCohorts) > 0 || len(tc.deletedCohorts) > 0 {
				// Process the setup requeues first, so that only the changes
				// below can move the workloads, then start a new scheduling
				// cycle so that the workloads become inadmissible.
				watcher.ProcessRequeues(ctx)
				for _, cq := range tc.clusterQueues {
					manager.getClusterQueue(kueue.ClusterQueueReference(cq.Name)).popCycle++
				}
			}
			for _, wl := range tc.workloads {
				if err := cl.Create(ctx, wl); err != nil {
					t.Fatalf("Failed adding workload to client: %v", err)
				}
				manager.RequeueWorkload(ctx, workload.NewInfo(log, wl), RequeueReasonGeneric, "")
			}
			for _, cq := range tc.updatedClusterQueues {
				if err := manager.UpdateClusterQueue(cq, true); err != nil {
					t.Fatalf("Failed updating clusterQueue %s: %v", cq.Name, err)
				}
			}
			for _, cohort := range tc.updatedCohorts {
				manager.AddOrUpdateCohort(ctx, cohort)
			}
			for _, cohortName := range tc.deletedCohorts {
				manager.DeleteCohort(cohortName)
			}
			// The moves must take effect, otherwise the requeue of the node's
			// current tree could pass for the requeue of the tree it left.
			for _, cq := range tc.updatedClusterQueues {
				var gotParent kueue.CohortReference
				if parent := manager.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name)).Parent(); parent != nil {
					gotParent = parent.GetName()
				}
				if gotParent != cq.Spec.CohortName {
					t.Fatalf("ClusterQueue %s has parent %q after the update, want %q", cq.Name, gotParent, cq.Spec.CohortName)
				}
			}
			for _, cohort := range tc.updatedCohorts {
				var gotParent kueue.CohortReference
				if parent := manager.hm.Cohort(kueue.CohortReference(cohort.Name)).Parent(); parent != nil {
					gotParent = parent.GetName()
				}
				if gotParent != cohort.Spec.ParentName {
					t.Fatalf("Cohort %s has parent %q after the update, want %q", cohort.Name, gotParent, cohort.Spec.ParentName)
				}
			}
			for _, cohortName := range tc.deletedCohorts {
				if cohort := manager.hm.Cohort(cohortName); cohort != nil && (cohort.IsExplicit() || cohort.Parent() != nil) {
					t.Fatalf("Cohort %q is still explicit or has a parent after deletion", cohortName)
				}
			}

			// Reset the counter before testing. Setup operations also trigger the log.
			moveWorkloadsLogCount = 0

			gotMoved := watcher.ProcessRequeues(ctx)
			if gotMoved != tc.wantMovedCount {
				t.Errorf("Expected %d moved workloads, got %d", tc.wantMovedCount, gotMoved)
			}
			if diff := gocmp.Diff(tc.wantInadmissible, manager.DumpInadmissible()); diff != "" {
				t.Errorf("Unexpected inadmissible workloads (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(tc.wantActive, manager.Dump(), cmpDump...); diff != "" {
				t.Errorf("Unexpected active workloads (-want +got):\n%s", diff)
			}
			if moveWorkloadsLogCount != tc.wantMoveWorkloadsLogCount {
				t.Errorf("Expected %d 'Attempting to move workloads' log call(s), got %d", tc.wantMoveWorkloadsLogCount, moveWorkloadsLogCount)
			}
		})
	}
}

// TestClusterQueueToActive tests that managers cond gets a broadcast when
// a cluster queue becomes active.
func TestClusterQueueToActive(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	stoppedCq := utiltestingapi.MakeClusterQueue("cq1").Cohort("alpha").Condition(kueue.ClusterQueueActive, metav1.ConditionFalse, "ByTest", "by test").Obj()
	runningCq := utiltestingapi.MakeClusterQueue("cq1").Cohort("alpha").Condition(kueue.ClusterQueueActive, metav1.ConditionTrue, "ByTest", "by test").Obj()
	cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
	manager := NewManagerForUnitTests(cl, nil)

	wgCounterStart := sync.WaitGroup{}
	wgCounterStart.Add(1)
	wgCounterEnd := sync.WaitGroup{}
	wgCounterEnd.Add(1)
	condRec := make(chan struct{})
	counterCtx, counterCancel := context.WithCancel(ctx)
	defer counterCancel()
	go func() {
		manager.cond.L.Lock()
		defer manager.cond.L.Unlock()
		wgCounterStart.Done()
		defer wgCounterEnd.Done()
		manager.cond.Wait()
		select {
		case <-counterCtx.Done():
			// the context was canceled before cond.Wait()
		default:
			condRec <- struct{}{}
		}
	}()
	wgCounterStart.Wait()
	go manager.CleanUpOnContext(counterCtx)

	if err := manager.AddClusterQueue(ctx, stoppedCq); err != nil {
		t.Fatalf("Failed adding clusterQueue %v", err)
	}

	if err := manager.UpdateClusterQueue(runningCq, false); err != nil {
		t.Fatalf("Failed to update ClusterQueue: %v", err)
	}

	gotCondBeforeCleanup := false
	select {
	case <-condRec:
		gotCondBeforeCleanup = true
	case <-time.After(100 * time.Millisecond):
		// nothing
	}

	counterCancel()
	wgCounterEnd.Wait()

	if !gotCondBeforeCleanup {
		t.Fatalf("m.Broadcast was not called before cleanup")
	}
}

// TestUpdateLocalQueue tests that workloads are transferred between clusterQueues
// when the queue points to a different clusterQueue.
func TestUpdateLocalQueue(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	clusterQueues := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("cq1").Obj(),
		utiltestingapi.MakeClusterQueue("cq2").Obj(),
	}
	queues := []*kueue.LocalQueue{
		utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq1").Obj(),
		utiltestingapi.MakeLocalQueue("bar", "").ClusterQueue("cq2").Obj(),
	}
	now := time.Now()
	workloads := []*kueue.Workload{
		utiltestingapi.MakeWorkload("a", "").Queue("foo").Creation(now.Add(time.Second)).Obj(),
		utiltestingapi.MakeWorkload("b", "").Queue("bar").Creation(now).Obj(),
	}
	queueOptions := []Option{WithPreemptionExpectations(preemptexpectations.New())}
	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil, queueOptions...)
	for _, cq := range clusterQueues {
		if err := manager.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("Failed adding clusterQueue %s: %v", cq.Name, err)
		}
	}
	for _, q := range queues {
		if err := manager.AddLocalQueue(ctx, q); err != nil {
			t.Fatalf("Failed adding queue %s: %v", q.Name, err)
		}
	}
	for _, w := range workloads {
		if err := manager.AddOrUpdateWorkload(ctx, log, w); err != nil {
			t.Errorf("Failed to add or update workload: %v", err)
		}
	}

	// Update cluster queue of first queue.
	queues[0].Spec.ClusterQueue = "cq2"
	if err := manager.UpdateLocalQueue(log, queues[0]); err != nil {
		t.Fatalf("Failed updating queue: %v", err)
	}

	// Verification.
	workloadOrders := make(map[kueue.ClusterQueueReference][]workload.Reference)
	for name, cq := range manager.hm.ClusterQueues() {
		workloadOrders[name] = popNamesFromCQ(cq)
	}
	wantWorkloadOrders := map[kueue.ClusterQueueReference][]workload.Reference{
		"cq1": nil,
		"cq2": {"/b", "/a"},
	}
	if diff := gocmp.Diff(wantWorkloadOrders, workloadOrders); diff != "" {
		t.Errorf("workloads popped in the wrong order from clusterQueues:\n%s", diff)
	}
}

// TestDeleteLocalQueue tests that when a LocalQueue is deleted, all its
// workloads are not listed in the ClusterQueue.
func TestDeleteLocalQueue(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	q := utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq").Obj()
	wl := utiltestingapi.MakeWorkload("a", "").Queue("foo").Obj()

	cl := utiltesting.NewFakeClient(wl)
	manager := NewManagerForUnitTests(cl, nil)

	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Could not create ClusterQueue: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, q); err != nil {
		t.Fatalf("Could not create LocalQueue: %v", err)
	}

	wantActiveWorkloads := map[kueue.ClusterQueueReference][]workload.Reference{
		"cq": {"/a"},
	}
	if diff := gocmp.Diff(wantActiveWorkloads, manager.Dump(), cmpDump...); diff != "" {
		t.Errorf("Unexpected workloads after setup (-want,+got):\n%s", diff)
	}

	manager.DeleteLocalQueue(log, q)
	wantActiveWorkloads = nil
	if diff := gocmp.Diff(wantActiveWorkloads, manager.Dump(), cmpDump...); diff != "" {
		t.Errorf("Unexpected workloads after deleting LocalQueue (-want,+got):\n%s", diff)
	}
}

func TestClusterQueueForWorkload(t *testing.T) {
	now := time.Now()
	cases := map[string]struct {
		wl         *kueue.Workload
		wantCQName kueue.ClusterQueueReference
		wantOK     bool
	}{
		"pending workload in an existing LocalQueue": {
			wl:         utiltestingapi.MakeWorkload("a", "").Queue("foo").Obj(),
			wantCQName: "cq",
			wantOK:     true,
		},
		"pending workload in a missing LocalQueue": {
			wl: utiltestingapi.MakeWorkload("a", "").Queue("missing").Obj(),
		},
		"workload with quota reserved in a missing LocalQueue": {
			wl: utiltestingapi.MakeWorkload("a", "").Queue("missing").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).Obj(),
			wantCQName: "cq",
			wantOK:     true,
		},
		"workload with quota reserved in a missing ClusterQueue": {
			wl: utiltestingapi.MakeWorkload("a", "").Queue("foo").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("missing-cq").Obj(), now).Obj(),
			wantCQName: "missing-cq",
		},
		"workload with the QuotaReserved condition but no admission": {
			wl: utiltestingapi.MakeWorkload("a", "").Queue("foo").
				Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue}).Obj(),
			wantCQName: "cq",
			wantOK:     true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil)
			if err := manager.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
				t.Fatalf("Could not create ClusterQueue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq").Obj()); err != nil {
				t.Fatalf("Could not create LocalQueue: %v", err)
			}

			gotCQName, gotOK := manager.ClusterQueueForWorkload(tc.wl)
			if gotCQName != tc.wantCQName || gotOK != tc.wantOK {
				t.Errorf("Unexpected result: got (%q, %t), want (%q, %t)", gotCQName, gotOK, tc.wantCQName, tc.wantOK)
			}
		})
	}
}

func TestAddWorkload(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ctx, log := utiltesting.ContextWithLog(t)
	queueOptions := []Option{WithPreemptionExpectations(preemptexpectations.New())}
	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil, queueOptions...)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding clusterQueue %s: %v", cq.Name, err)
	}
	queues := []*kueue.LocalQueue{
		utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj(),
		utiltestingapi.MakeLocalQueue("bar", "mars").Obj(),
	}
	for _, q := range queues {
		if err := manager.AddLocalQueue(ctx, q); err != nil {
			t.Fatalf("Failed adding queue %s: %v", q.Name, err)
		}
	}
	cases := map[string]struct {
		workload     *kueue.Workload
		wantErr      error
		wantAssigned map[workload.Reference]queue.LocalQueueReference
	}{
		"finished workload is inadmissible": {
			workload: utiltestingapi.MakeWorkload("finished", "earth").
				Queue("foo").
				Finished().
				Obj(),
			wantErr:      errWorkloadIsInadmissible,
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{},
		},
		"inactive workload is inadmissible": {
			workload: utiltestingapi.MakeWorkload("inactive", "earth").
				Queue("foo").
				Active(false).
				Obj(),
			wantErr:      errWorkloadIsInadmissible,
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{},
		},
		"workload with reserved quota is inadmissible": {
			workload: utiltestingapi.MakeWorkload("quota_already_reserved", "earth").
				Queue("foo").
				ReserveQuotaAt(&kueue.Admission{
					ClusterQueue:      kueue.ClusterQueueReference(cq.Name),
					PodSetAssignments: nil,
				}, now).
				Obj(),
			wantErr:      errWorkloadIsInadmissible,
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{},
		},
		"workload in an existing LocalQueue is assigned": {
			workload: utiltestingapi.MakeWorkload("existing_queue", "earth").
				Queue("foo").Obj(),
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{"earth/existing_queue": "earth/foo"},
		},
		"workload in a missing LocalQueue is rejected": {
			workload: utiltestingapi.MakeWorkload("non_existing_queue", "earth").
				Queue("baz").
				Obj(),
			wantErr:      ErrLocalQueueDoesNotExistOrInactive,
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{},
		},
		"workload whose LocalQueue points to a missing ClusterQueue is assigned but rejected": {
			workload: utiltestingapi.MakeWorkload("non_existing_cluster_queue", "mars").
				Queue("bar").
				Obj(),
			wantErr:      ErrClusterQueueDoesNotExist,
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{"mars/non_existing_cluster_queue": "mars/bar"},
		},
		"workload referencing a LocalQueue from another namespace is rejected": {
			workload: utiltestingapi.MakeWorkload("wrong_namespace", "mars").
				Queue("foo").
				Obj(),
			wantErr:      ErrLocalQueueDoesNotExistOrInactive,
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil, queueOptions...)
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			if err := manager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Failed adding clusterQueue %s: %v", cq.Name, err)
			}
			queues := []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj(),
				utiltestingapi.MakeLocalQueue("bar", "mars").Obj(),
			}
			for _, q := range queues {
				if err := manager.AddLocalQueue(ctx, q); err != nil {
					t.Fatalf("Failed adding queue %s: %v", q.Name, err)
				}
			}
			err := manager.AddOrUpdateWorkload(ctx, log, tc.workload)
			if diff := gocmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); len(diff) != 0 {
				t.Errorf("Unexpected AddWorkload returned error (-want,+got):\n%s", diff)
			}
			if diff := gocmp.Diff(tc.wantAssigned, manager.workloadAssignedQueues); diff != "" {
				t.Errorf("Unexpected assigned workloads (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestAddOrUpdateWorkloadResourceLookupsRespectCancellation verifies that
// cancelling the caller's context reaches both resource-default lookups.
func TestAddOrUpdateWorkloadResourceLookupsRespectCancellation(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var gotRuntimeClass, listedLimitRanges bool
	cl := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(lookupCtx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*nodev1.RuntimeClass); !ok {
				return cl.Get(lookupCtx, key, obj, opts...)
			}
			gotRuntimeClass = true
			// Cancel after the lookup starts to exercise propagation to the
			// in-flight request, rather than only an already-cancelled context.
			cancel()
			if !errors.Is(lookupCtx.Err(), context.Canceled) {
				t.Errorf("RuntimeClass lookup did not observe cancellation: %v", lookupCtx.Err())
			}
			return context.Canceled
		},
		List: func(lookupCtx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.LimitRangeList); !ok {
				return cl.List(lookupCtx, list, opts...)
			}
			listedLimitRanges = true
			if !errors.Is(lookupCtx.Err(), context.Canceled) {
				t.Errorf("LimitRange lookup did not observe cancellation: %v", lookupCtx.Err())
			}
			return context.Canceled
		},
	}).Build()
	manager := NewManagerForUnitTests(cl, nil, WithPreemptionExpectations(preemptexpectations.New()))
	if err := manager.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
		t.Fatal(err)
	}
	if err := manager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()); err != nil {
		t.Fatal(err)
	}
	wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
		PodSets(*utiltestingapi.MakePodSet("main", 1).RuntimeClass("runtime").Obj()).Obj()
	if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
		t.Fatal(err)
	}
	if !gotRuntimeClass || !listedLimitRanges {
		t.Fatalf("Expected both resource lookups: RuntimeClass=%t, LimitRange=%t", gotRuntimeClass, listedLimitRanges)
	}
}

func TestDeleteWorkload(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	queueOptions := []Option{WithPreemptionExpectations(preemptexpectations.New())}
	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil, queueOptions...)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding clusterQueue %s: %v", cq.Name, err)
	}
	queues := []*kueue.LocalQueue{
		utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj(),
		utiltestingapi.MakeLocalQueue("bar", "mars").Obj(),
	}
	for _, q := range queues {
		if err := manager.AddLocalQueue(ctx, q); err != nil {
			t.Fatalf("Failed adding queue %s: %v", q.Name, err)
		}
	}
	t.Run("workload deleted but not forgotten", func(t *testing.T) {
		wl1 := utiltestingapi.MakeWorkload("wl1", "earth").
			Queue("foo").Obj()
		wl2 := utiltestingapi.MakeWorkload("wl2", "earth").
			Queue("foo").Obj()

		for _, wl := range []*kueue.Workload{wl1, wl2} {
			if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				t.Fatalf("Failed adding workload %s: %v", wl.Name, err)
			}
		}

		manager.DeleteWorkload(log, workload.Key(wl1))

		q := manager.localQueues[queue.Key(queues[0])]
		if diff := gocmp.Diff(map[workload.Reference]*workload.Info{
			workload.Key(wl2): workload.NewInfo(log, wl2),
		}, q.items, ignoreSchedulingHash); diff != "" {
			t.Errorf("Unexpected workloads found in local queue (-want,+got):\n%s", diff)
		}

		cq := manager.hm.ClusterQueue(q.ClusterQueue)
		if diff := gocmp.Diff(1, cq.PendingTotal()); diff != "" {
			t.Errorf("Unexpected number of pending workloads in cluster queue (-want,+got):\n%s", diff)
		}

		if diff := gocmp.Diff(map[workload.Reference]queue.LocalQueueReference{
			"earth/wl1": "earth/foo",
			"earth/wl2": "earth/foo",
		}, manager.workloadAssignedQueues); diff != "" {
			t.Errorf("Unexpected assigned workloads (-want,+got):\n%s", diff)
		}
	})
}

func TestDeleteAndForgetWorkload(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	queueOptions := []Option{WithPreemptionExpectations(preemptexpectations.New())}
	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil, queueOptions...)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding clusterQueue %s: %v", cq.Name, err)
	}
	queues := []*kueue.LocalQueue{
		utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj(),
		utiltestingapi.MakeLocalQueue("bar", "mars").Obj(),
	}
	for _, q := range queues {
		if err := manager.AddLocalQueue(ctx, q); err != nil {
			t.Fatalf("Failed adding queue %s: %v", q.Name, err)
		}
	}
	t.Run("workload fully deleted and forgotten", func(t *testing.T) {
		wl1 := utiltestingapi.MakeWorkload("wl1", "earth").
			Queue("foo").Obj()
		wl2 := utiltestingapi.MakeWorkload("wl2", "earth").
			Queue("foo").Obj()

		for _, wl := range []*kueue.Workload{wl1, wl2} {
			if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				t.Fatalf("Failed adding workload %s: %v", wl.Name, err)
			}
		}

		manager.DeleteAndForgetWorkload(log, workload.Key(wl1))

		q := manager.localQueues[queue.Key(queues[0])]
		if diff := gocmp.Diff(map[workload.Reference]*workload.Info{
			workload.Key(wl2): workload.NewInfo(log, wl2),
		}, q.items, ignoreSchedulingHash); diff != "" {
			t.Errorf("Unexpected workloads found in local queue (-want,+got):\n%s", diff)
		}

		cq := manager.hm.ClusterQueue(q.ClusterQueue)
		if diff := gocmp.Diff(1, cq.PendingTotal()); diff != "" {
			t.Errorf("Unexpected number of pending workloads in cluster queue (-want,+got):\n%s", diff)
		}

		if diff := gocmp.Diff(map[workload.Reference]queue.LocalQueueReference{
			"earth/wl2": "earth/foo",
		}, manager.workloadAssignedQueues); diff != "" {
			t.Errorf("Unexpected assigned workloads (-want,+got):\n%s", diff)
		}
	})
}

func TestStatus(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now().Truncate(time.Second)

	queues := []kueue.LocalQueue{
		{
			Name: "foo",
			Spec: kueue.LocalQueueSpec{
				ClusterQueue: "fooCq",
			},
		},
		{
			Name: "bar",
			Spec: kueue.LocalQueueSpec{
				ClusterQueue: "barCq",
			},
		},
	}
	workloads := []kueue.Workload{
		{
			Name:              "a",
			CreationTimestamp: metav1.NewTime(now.Add(time.Hour)),
			Spec:              kueue.WorkloadSpec{QueueName: "foo"},
		},
		{
			Name:              "b",
			CreationTimestamp: metav1.NewTime(now),
			Spec:              kueue.WorkloadSpec{QueueName: "bar"},
		},
		{
			Name:              "c",
			CreationTimestamp: metav1.NewTime(now),
			Spec:              kueue.WorkloadSpec{QueueName: "foo"},
		},
		{
			Name:              "d",
			CreationTimestamp: metav1.NewTime(now),
			Spec:              kueue.WorkloadSpec{QueueName: "foo"},
		},
	}

	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil)
	for _, q := range queues {
		if err := manager.AddLocalQueue(ctx, &q); err != nil {
			t.Errorf("Failed adding queue: %s", err)
		}
	}
	for _, wl := range workloads {
		// We ignore the ErrClusterQueueDoesNotExist since we never set up ClusterQueue in this test,
		// and the error should be occurred.
		if err := manager.AddOrUpdateWorkload(ctx, log, &wl); err != nil && !errors.Is(err, ErrClusterQueueDoesNotExist) {
			t.Fatalf("Failed to add or update workloads: %v", err)
		}
	}

	cases := map[string]struct {
		queue      *kueue.LocalQueue
		wantStatus int32
		wantErr    error
	}{
		"foo": {
			queue:      &queues[0],
			wantStatus: 3,
			wantErr:    nil,
		},
		"bar": {
			queue:      &queues[1],
			wantStatus: 1,
			wantErr:    nil,
		},
		"fake": {
			queue:      &kueue.LocalQueue{Name: "fake"},
			wantStatus: 0,
			wantErr:    ErrLocalQueueDoesNotExistOrInactive,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			status, err := manager.PendingWorkloads(tc.queue)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("Should have failed with: %s", err)
			}
			if diff := gocmp.Diff(tc.wantStatus, status); diff != "" {
				t.Errorf("Status func returned wrong queue status: %s", diff)
			}
		})
	}
}

// TestRequeueWorkloadSchedulingHash covers the hash over the real requeue path.
// The Info's hash is replaced with a probe value first, so that carrying it over
// is distinguishable from recomputing the same value.
func TestRequeueWorkloadSchedulingHash(t *testing.T) {
	const probe = workload.EquivalenceHash("probe-hash")

	baseWl := utiltestingapi.MakeWorkload("wl", "ns").Queue("foo").Request(corev1.ResourceCPU, "1")
	cases := map[string]struct {
		// updated stands in for an update the scheduler did not see.
		updated *kueue.Workload
		// seed isolates the requests half of the guard: it moves the effective
		// requests while the Workload comes back at the same version.
		seed      client.Object
		wantReuse bool
	}{
		"an unchanged re-read keeps the hash": {
			wantReuse: true,
		},
		"a re-read at a new version recomputes the hash": {
			updated: baseWl.Clone().Priority(1).Obj(),
		},
		"a LimitRange default that moves the effective requests recomputes the hash": {
			seed: utiltesting.MakeLimitRange("lr", "ns").WithType(corev1.LimitTypeContainer).
				WithValue("DefaultRequest", corev1.ResourceMemory, "1Gi").Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			wl := baseWl.Clone().Obj()
			cl := utiltesting.NewClientBuilder().
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				Build()
			ctx, log := utiltesting.ContextWithLog(t)
			ctx, cancel := context.WithTimeout(ctx, headsTimeout)
			defer cancel()

			manager := NewManagerForUnitTests(cl, nil, WithPreemptionExpectations(preemptexpectations.New()))
			if err := manager.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
				t.Fatalf("Failed adding cluster queue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("foo", "ns").ClusterQueue("cq").Obj()); err != nil {
				t.Fatalf("Failed adding queue: %v", err)
			}
			if err := cl.Create(ctx, wl); err != nil {
				t.Fatalf("Failed adding workload to client: %v", err)
			}
			if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				t.Fatalf("Failed adding workload to queue: %v", err)
			}

			go manager.CleanUpOnContext(ctx)
			heads := manager.Heads(ctx)
			if len(heads) != 1 {
				t.Fatalf("Heads returned %d workloads, want 1", len(heads))
			}
			info := &heads[0].Info

			if tc.updated != nil {
				updated := tc.updated.DeepCopy()
				updated.SetResourceVersion(wl.GetResourceVersion())
				if err := cl.Update(ctx, updated); err != nil {
					t.Fatalf("Failed updating workload: %v", err)
				}
			}

			if tc.seed != nil {
				if err := cl.Create(ctx, tc.seed); err != nil {
					t.Fatalf("Failed adding %T to client: %v", tc.seed, err)
				}
			}

			info.SchedulingHash = probe
			if !manager.RequeueWorkload(ctx, info, RequeueReasonGeneric, "") {
				t.Fatal("RequeueWorkload did not requeue the workload")
			}

			if gotReuse := info.SchedulingHash == probe; gotReuse != tc.wantReuse {
				t.Errorf("hash reused = %v, want %v (hash %q)", gotReuse, tc.wantReuse, info.SchedulingHash)
			}
			// A recomputed hash must describe the Info the queue now holds. The
			// reuse cases cannot be checked this way: what they keep is the probe.
			if !tc.wantReuse {
				if want := workload.NewInfoFromClient(ctx, cl, info.Obj).SchedulingHash; info.SchedulingHash != want {
					t.Errorf("SchedulingHash = %q, want %q", info.SchedulingHash, want)
				}
			}
		})
	}
}

func TestRequeueWorkload(t *testing.T) {
	now := time.Now()
	clusterQueues := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("cq").Obj(),
		utiltestingapi.MakeClusterQueue("other-cq").Obj(),
	}
	queues := []*kueue.LocalQueue{
		utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq").Obj(),
		utiltestingapi.MakeLocalQueue("bar", "").Obj(),
		utiltestingapi.MakeLocalQueue("moved", "").ClusterQueue("other-cq").Obj(),
	}
	cases := map[string]struct {
		workload *kueue.Workload
		inClient bool
		inQueue  bool
		popped   bool
		// requeueWorkload is what the cluster holds by the time of the requeue,
		// when it changed after the pop. Defaults to workload.
		requeueWorkload *kueue.Workload
		wantRequeued    bool
		// wantTrackedClusterQueue is where the workload ends up right after the
		// requeue.
		wantTrackedClusterQueue kueue.ClusterQueueReference
		// wantRecoveredClusterQueue is where the original workload must land when
		// it is added back: the ClusterQueue it was popped from must have let go
		// of it by then.
		wantRecoveredClusterQueue kueue.ClusterQueueReference
	}{
		"existing queue and obj": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Obj(),
			inClient:     true,
			wantRequeued: true,
		},
		"non existing queue": {
			workload:     utiltestingapi.MakeWorkload("wl", "").Queue("baz").Obj(),
			inClient:     true,
			inQueue:      false,
			wantRequeued: false,
		},
		"non existing cluster queue": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("bar").
				Obj(),
			inClient:     true,
			inQueue:      false,
			wantRequeued: false,
		},
		"not in client": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Obj(),
			inClient:     false,
			inQueue:      false,
			wantRequeued: false,
		},
		"has no quota reservation": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				ReserveQuotaAt(&kueue.Admission{ClusterQueue: "cq"}, now).
				Obj(),
			inClient:     true,
			inQueue:      true,
			wantRequeued: false,
		},
		"finished": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Finished().
				Obj(),
			inClient:     true,
			inQueue:      true,
			wantRequeued: false,
		},
		"deactivated": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Active(false).
				Obj(),
			inClient:     true,
			inQueue:      true,
			wantRequeued: false,
		},
		"already in queue": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Obj(),
			inClient:     true,
			inQueue:      true,
			wantRequeued: false,
		},
		"already admitted": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Admission(&kueue.Admission{}).
				Obj(),
			inClient:     true,
			inQueue:      true,
			wantRequeued: false,
		},
		"workload deleted between the pop and the requeue": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Obj(),
			inClient:                  false,
			inQueue:                   true,
			popped:                    true,
			wantRequeued:              false,
			wantRecoveredClusterQueue: "cq",
		},
		"workload deactivated between the pop and the requeue": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Obj(),
			inClient: true,
			inQueue:  true,
			popped:   true,
			requeueWorkload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Active(false).
				Obj(),
			wantRequeued:              false,
			wantRecoveredClusterQueue: "cq",
		},
		"queue name points at a missing LocalQueue": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Obj(),
			inClient: true,
			inQueue:  true,
			popped:   true,
			requeueWorkload: utiltestingapi.MakeWorkload("wl", "").
				Queue("baz").
				Obj(),
			wantRequeued:              false,
			wantRecoveredClusterQueue: "cq",
		},
		"queue name points at a LocalQueue without a ClusterQueue": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Obj(),
			inClient: true,
			inQueue:  true,
			popped:   true,
			requeueWorkload: utiltestingapi.MakeWorkload("wl", "").
				Queue("bar").
				Obj(),
			wantRequeued:              false,
			wantRecoveredClusterQueue: "cq",
		},
		"queue name points at another ClusterQueue": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				Queue("foo").
				Obj(),
			inClient: true,
			inQueue:  true,
			popped:   true,
			requeueWorkload: utiltestingapi.MakeWorkload("wl", "").
				Queue("moved").
				Obj(),
			wantRequeued:            true,
			wantTrackedClusterQueue: "other-cq",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cl := utiltesting.NewFakeClient()
			ctx, log := utiltesting.ContextWithLog(t)
			ctx, cancel := context.WithTimeout(ctx, headsTimeout)
			defer cancel()
			queueOptions := []Option{WithPreemptionExpectations(preemptexpectations.New())}
			manager := NewManagerForUnitTests(cl, nil, queueOptions...)
			for _, cq := range clusterQueues {
				if err := manager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Failed adding cluster queue %s: %v", cq.Name, err)
				}
			}
			for _, q := range queues {
				if err := manager.AddLocalQueue(ctx, q); err != nil {
					t.Fatalf("Failed adding queue %s: %v", q.Name, err)
				}
			}
			// Adding workload to client after the queues are created, otherwise it
			// will be in the queue.
			if tc.inClient {
				cliWl := cmp.Or(tc.requeueWorkload, tc.workload)
				if err := cl.Create(ctx, cliWl); err != nil {
					t.Fatalf("Failed adding workload to client: %v", err)
				}
			}
			if tc.inQueue {
				_ = manager.AddOrUpdateWorkload(ctx, log, tc.workload)
			}
			info := workload.NewInfo(log, tc.workload)
			if tc.popped {
				go manager.CleanUpOnContext(ctx)
				heads := manager.Heads(ctx)
				if len(heads) != 1 {
					t.Fatalf("Heads returned %d workloads, want 1", len(heads))
				}
				info = &heads[0].Info
				if !manager.hm.ClusterQueue("cq").workloads.HasInflight(workload.Key(tc.workload)) {
					t.Fatalf("ClusterQueue %q does not claim %q after the pop", "cq", workload.Key(tc.workload))
				}
			}
			if requeued := manager.RequeueWorkload(ctx, info, RequeueReasonGeneric, ""); requeued != tc.wantRequeued {
				t.Errorf("RequeueWorkload returned %t, want %t", requeued, tc.wantRequeued)
			}
			if tc.popped && manager.hm.ClusterQueue("cq").workloads.HasInflight(workload.Key(tc.workload)) {
				t.Errorf("ClusterQueue %q still claims %q", "cq", workload.Key(tc.workload))
			}
			if tc.wantTrackedClusterQueue != "" && manager.hm.ClusterQueue(tc.wantTrackedClusterQueue).workloads.GetTracked(workload.Key(tc.workload)) == nil {
				t.Errorf("ClusterQueue %q does not track %q", tc.wantTrackedClusterQueue, workload.Key(tc.workload))
			}
			if tc.wantRecoveredClusterQueue != "" {
				if err := manager.AddOrUpdateWorkload(ctx, log, tc.workload); err != nil {
					t.Fatalf("Failed re-adding workload: %v", err)
				}
				if manager.hm.ClusterQueue(tc.wantRecoveredClusterQueue).workloads.GetActive(workload.Key(tc.workload)) == nil {
					t.Errorf("ClusterQueue %q does not hold %q on the heap once the workload is added back", tc.wantRecoveredClusterQueue, workload.Key(tc.workload))
				}
			}
		})
	}
}

// TestRequeueWorkloadTracksUnadmittedAfterRetarget covers a workload whose
// spec.queueName is repointed at another LocalQueue while the scheduler holds
// it. The requeue drops the records the workload left under the old queue, and
// the unadmitted-workloads registry must count it again under the new one:
// nothing else on this path re-adds it.
func TestRequeueWorkloadTracksUnadmittedAfterRetarget(t *testing.T) {
	cases := map[string]struct {
		observability bool
	}{
		"counted under the new queue":       {observability: true},
		"counted nowhere with the gate off": {observability: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.UnadmittedWorkloadsObservability, tc.observability)
			ctx, log := utiltesting.ContextWithLog(t)
			ctx, cancel := context.WithTimeout(ctx, headsTimeout)
			defer cancel()

			clusterQueues := []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Obj(),
				utiltestingapi.MakeClusterQueue("other-cq").Obj(),
			}
			localQueues := []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", "ns").ClusterQueue("cq").Obj(),
				utiltestingapi.MakeLocalQueue("moved", "ns").ClusterQueue("other-cq").Obj(),
			}
			wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("foo").Obj()

			cl := utiltesting.NewClientBuilder().WithObjects(wl).Build()
			manager := NewManagerForUnitTests(cl, nil, WithPreemptionExpectations(preemptexpectations.New()))
			for _, cq := range clusterQueues {
				if err := manager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Failed adding cluster queue %s: %v", cq.Name, err)
				}
			}
			for _, q := range localQueues {
				if err := manager.AddLocalQueue(ctx, q); err != nil {
					t.Fatalf("Failed adding local queue %s: %v", q.Name, err)
				}
			}
			if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				t.Fatalf("Failed adding workload: %v", err)
			}

			_, tracked := manager.unadmittedWorkloads.statuses[workload.Key(wl)]
			if tracked != tc.observability {
				t.Fatalf("The workload is tracked as unadmitted before the pop: %t, want %t", tracked, tc.observability)
			}
			go manager.CleanUpOnContext(ctx)
			heads := manager.Heads(ctx)
			if len(heads) != 1 {
				t.Fatalf("Heads returned %d workloads, want 1", len(heads))
			}
			if _, tracked := manager.unadmittedWorkloads.statuses[workload.Key(wl)]; tracked != tc.observability {
				t.Fatalf("The workload is tracked as unadmitted after the pop: %t, want %t", tracked, tc.observability)
			}

			var retargeted kueue.Workload
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), &retargeted); err != nil {
				t.Fatalf("Failed obtaining the workload: %v", err)
			}
			retargeted.Spec.QueueName = "moved"
			if err := cl.Update(ctx, &retargeted); err != nil {
				t.Fatalf("Failed repointing the workload: %v", err)
			}

			if requeued := manager.RequeueWorkload(ctx, &heads[0].Info, RequeueReasonGeneric, ""); !requeued {
				t.Fatalf("RequeueWorkload returned false, want true against the new ClusterQueue")
			}

			if !tc.observability {
				if n := len(manager.unadmittedWorkloads.statuses); n != 0 {
					t.Errorf("The registry tracks %d workloads with the gate off, want 0", n)
				}
				return
			}

			wantStatus := unadmittedWorkloadStatus{
				ClusterQueue:        "other-cq",
				LocalQueueName:      "moved",
				LocalQueueNamespace: "ns",
				Reason:              kueue.WorkloadAdmittedReasonNoReservation,
				UnderlyingCause:     kueue.WorkloadQuotaReservedReasonPendingEvaluation,
			}
			gotStatus, ok := manager.unadmittedWorkloads.statuses[workload.Key(wl)]
			if !ok {
				t.Fatalf("The workload is no longer tracked as unadmitted after the requeue")
			}
			if diff := gocmp.Diff(wantStatus, gotStatus); diff != "" {
				t.Errorf("Unexpected unadmitted status (-want,+got):\n%s", diff)
			}
			if count := manager.unadmittedWorkloads.perCQ[wantStatus.ClusterQueueStatus()]; count != 1 {
				t.Errorf("ClusterQueue unadmitted count is %d, want 1", count)
			}
			if count := manager.unadmittedWorkloads.perLQ[wantStatus]; count != 1 {
				t.Errorf("LocalQueue unadmitted count is %d, want 1", count)
			}
		})
	}
}

func TestUpdateWorkload(t *testing.T) {
	now := time.Now()
	cases := map[string]struct {
		clusterQueues    []*kueue.ClusterQueue
		queues           []*kueue.LocalQueue
		workloads        []*kueue.Workload
		assigned         map[workload.Reference]queue.LocalQueueReference
		updated          *kueue.Workload
		wantUpdated      bool
		wantQueueOrder   map[kueue.ClusterQueueReference][]workload.Reference
		wantQueueMembers map[queue.LocalQueueReference]sets.Set[workload.Reference]
		wantErr          error
		wantAssigned     map[workload.Reference]queue.LocalQueueReference
	}{
		"in queue": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Obj(),
			},
			queues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", "").Queue("foo").Creation(now).Obj(),
				utiltestingapi.MakeWorkload("b", "").Queue("foo").Creation(now.Add(time.Second)).Obj(),
			},
			assigned: map[workload.Reference]queue.LocalQueueReference{
				"/a": "/foo",
				"/b": "/foo",
			},
			updated:     utiltestingapi.MakeWorkload("a", "").Queue("foo").Creation(now.Add(time.Minute)).Obj(),
			wantUpdated: true,
			wantQueueOrder: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": {"/b", "/a"},
			},
			wantQueueMembers: map[queue.LocalQueueReference]sets.Set[workload.Reference]{
				"/foo": sets.New[workload.Reference]("/a", "/b"),
			},
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{
				"/a": "/foo",
				"/b": "/foo",
			},
		},
		"between queues": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Obj(),
			},
			queues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq").Obj(),
				utiltestingapi.MakeLocalQueue("bar", "").ClusterQueue("cq").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", "").Queue("foo").Obj(),
			},
			assigned: map[workload.Reference]queue.LocalQueueReference{
				"/a": "/foo",
			},
			updated:     utiltestingapi.MakeWorkload("a", "").Queue("bar").Obj(),
			wantUpdated: true,
			wantQueueOrder: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": {"/a"},
			},
			wantQueueMembers: map[queue.LocalQueueReference]sets.Set[workload.Reference]{
				"/foo": nil,
				"/bar": sets.New[workload.Reference]("/a"),
			},
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{
				"/a": "/bar",
			},
		},
		"between cluster queues": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq1").Obj(),
				utiltestingapi.MakeClusterQueue("cq2").Obj(),
			},
			queues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq1").Obj(),
				utiltestingapi.MakeLocalQueue("bar", "").ClusterQueue("cq2").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", "").Queue("foo").Obj(),
			},
			assigned: map[workload.Reference]queue.LocalQueueReference{
				"/a": "/foo",
			},
			updated:     utiltestingapi.MakeWorkload("a", "").Queue("bar").Obj(),
			wantUpdated: true,
			wantQueueOrder: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": nil,
				"cq2": {"/a"},
			},
			wantQueueMembers: map[queue.LocalQueueReference]sets.Set[workload.Reference]{
				"/foo": nil,
				"/bar": sets.New[workload.Reference]("/a"),
			},
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{
				"/a": "/bar",
			},
		},
		"to non existent queue": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Obj(),
			},
			queues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", "").Queue("foo").Obj(),
			},
			assigned: map[workload.Reference]queue.LocalQueueReference{
				"/a": "/foo",
			},
			updated: utiltestingapi.MakeWorkload("a", "").Queue("bar").Obj(),
			wantQueueOrder: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": nil,
			},
			wantQueueMembers: map[queue.LocalQueueReference]sets.Set[workload.Reference]{
				"/foo": nil,
			},
			wantErr:      ErrLocalQueueDoesNotExistOrInactive,
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{},
		},
		"from non existing queue": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Obj(),
			},
			queues: []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq").Obj(),
			},
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", "").Queue("bar").Obj(),
			},
			assigned:    map[workload.Reference]queue.LocalQueueReference{},
			updated:     utiltestingapi.MakeWorkload("a", "").Queue("foo").Obj(),
			wantUpdated: true,
			wantQueueOrder: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq": {"/a"},
			},
			wantQueueMembers: map[queue.LocalQueueReference]sets.Set[workload.Reference]{
				"/foo": sets.New[workload.Reference]("/a"),
			},
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{
				"/a": "/foo",
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			queueOptions := []Option{WithPreemptionExpectations(preemptexpectations.New())}
			manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil, queueOptions...)
			for _, cq := range tc.clusterQueues {
				if err := manager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Adding cluster queue %s: %v", cq.Name, err)
				}
			}
			for _, q := range tc.queues {
				if err := manager.AddLocalQueue(ctx, q); err != nil {
					t.Fatalf("Adding queue %q: %v", q.Name, err)
				}
			}
			for _, w := range tc.workloads {
				_ = manager.AddOrUpdateWorkload(ctx, log, w)
			}
			if diff := gocmp.Diff(tc.assigned, manager.workloadAssignedQueues); diff != "" {
				t.Errorf("Unexpected initial state of assigned workloads (-want,+got):\n%s", diff)
			}
			wl := tc.updated
			err := manager.AddOrUpdateWorkload(ctx, log, wl)
			if diff := gocmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); len(diff) != 0 {
				t.Errorf("Unexpected UpdatedWorkload returned error (-want,+got):\n%s", diff)
			}
			q := manager.localQueues[queue.KeyFromWorkload(wl)]
			if q != nil {
				key := workload.Key(wl)
				item := q.items[key]
				if item == nil {
					t.Errorf("Object not stored in queue")
				} else if diff := gocmp.Diff(wl, item.Obj); diff != "" {
					t.Errorf("Object stored in queue differs (-want,+got):\n%s", diff)
				}
				cq := manager.hm.ClusterQueue(q.ClusterQueue)
				if cq != nil {
					item := cq.Info(key)
					if item == nil {
						t.Errorf("Object not stored in clusterQueue")
					} else if diff := gocmp.Diff(wl, item.Obj); diff != "" {
						t.Errorf("Object stored in clusterQueue differs (-want,+got):\n%s", diff)
					}
				}
			}
			queueOrder := make(map[kueue.ClusterQueueReference][]workload.Reference)
			for name, cq := range manager.hm.ClusterQueues() {
				queueOrder[name] = popNamesFromCQ(cq)
			}
			if diff := gocmp.Diff(tc.wantQueueOrder, queueOrder); diff != "" {
				t.Errorf("Elements popped in the wrong order from clusterQueues (-want,+got):\n%s", diff)
			}
			queueMembers := make(map[queue.LocalQueueReference]sets.Set[workload.Reference])
			for name, q := range manager.localQueues {
				queueMembers[name] = workloadNamesFromLQ(q)
			}
			if diff := gocmp.Diff(tc.wantQueueMembers, queueMembers); diff != "" {
				t.Errorf("Elements present in wrong queues (-want,+got):\n%s", diff)
			}
			if diff := gocmp.Diff(tc.wantAssigned, manager.workloadAssignedQueues); diff != "" {
				t.Errorf("Unexpected assigned workloads (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestHeads(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	clusterQueues := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("active-fooCq").Obj(),
		utiltestingapi.MakeClusterQueue("active-barCq").Obj(),
		utiltestingapi.MakeClusterQueue("pending-bazCq").Obj(),
	}
	queues := []*kueue.LocalQueue{
		utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("active-fooCq").Obj(),
		utiltestingapi.MakeLocalQueue("bar", "").ClusterQueue("active-barCq").Obj(),
		utiltestingapi.MakeLocalQueue("baz", "").ClusterQueue("pending-bazCq").Obj(),
	}
	tests := map[string]struct {
		workloads     []*kueue.Workload
		wantAssigned  map[workload.Reference]queue.LocalQueueReference
		wantWorkloads sets.Set[string]
	}{
		"empty clusterQueues": {
			workloads:     []*kueue.Workload{},
			wantAssigned:  map[workload.Reference]queue.LocalQueueReference{},
			wantWorkloads: sets.Set[string]{},
		},
		"active clusterQueues": {
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", "").Creation(now).Queue("foo").Obj(),
				utiltestingapi.MakeWorkload("b", "").Creation(now).Queue("bar").Obj(),
			},
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{
				"/a": "/foo",
				"/b": "/bar",
			},
			wantWorkloads: sets.New("a", "b"),
		},
		"active clusterQueues with multiple workloads": {
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a1", "").Creation(now).Queue("foo").Obj(),
				utiltestingapi.MakeWorkload("a2", "").Creation(now.Add(time.Hour)).Queue("foo").Obj(),
				utiltestingapi.MakeWorkload("b", "").Creation(now).Queue("bar").Obj(),
			},
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{
				"/a1": "/foo",
				"/a2": "/foo",
				"/b":  "/bar",
			},
			wantWorkloads: sets.New("a1", "b"),
		},
		"inactive clusterQueues": {
			workloads: []*kueue.Workload{
				utiltestingapi.MakeWorkload("a", "").Creation(now).Queue("foo").Obj(),
				utiltestingapi.MakeWorkload("b", "").Creation(now).Queue("bar").Obj(),
				utiltestingapi.MakeWorkload("c", "").Creation(now.Add(time.Hour)).Queue("baz").Obj(),
			},
			wantAssigned: map[workload.Reference]queue.LocalQueueReference{
				"/a": "/foo",
				"/b": "/bar",
				"/c": "/baz",
			},
			wantWorkloads: sets.New("a", "b"),
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			ctx, cancel := context.WithTimeout(ctx, headsTimeout)
			defer cancel()
			fakeC := &fakeStatusChecker{}
			queueOptions := []Option{WithPreemptionExpectations(preemptexpectations.New())}
			manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), fakeC, queueOptions...)
			for _, cq := range clusterQueues {
				if err := manager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Failed adding clusterQueue %s to manager: %v", cq.Name, err)
				}
			}
			for _, q := range queues {
				if err := manager.AddLocalQueue(ctx, q); err != nil {
					t.Fatalf("Failed adding queue %s: %s", q.Name, err)
				}
			}

			go manager.CleanUpOnContext(ctx)
			for _, wl := range tc.workloads {
				if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Errorf("Failed to add or update workload: %v", err)
				}
			}

			if diff := gocmp.Diff(tc.wantAssigned, manager.workloadAssignedQueues); diff != "" {
				t.Errorf("Unexpected assigned workloads before heads retrieved (-want,+got):\n%s", diff)
			}

			if got, want := manager.HasReadyHeadsForTest(), len(tc.wantWorkloads) != 0; got != want {
				t.Errorf("Unexpected readiness before retrieving heads: got %v, want %v", got, want)
			}
			wlNames := sets.New[string]()
			heads := manager.Heads(ctx)
			for _, h := range heads {
				wlNames.Insert(h.Obj.Name)
			}
			if diff := gocmp.Diff(tc.wantWorkloads, wlNames); diff != "" {
				t.Errorf("GetHeads returned wrong heads (-want,+got):\n%s", diff)
			}

			if diff := gocmp.Diff(tc.wantAssigned, manager.workloadAssignedQueues); diff != "" {
				t.Errorf("Unexpected assigned workloads after heads retrieved (-want,+got):\n%s", diff)
			}
		})
	}
}

var (
	ignoreTypeMeta = cmpopts.IgnoreTypes(metav1.TypeMeta{})
	// ignoreSchedulingHash is used in tests that compare workload.Info structs
	// but don't care about the scheduling hash value (computed dynamically in NewInfo).
	ignoreSchedulingHash = cmpopts.IgnoreFields(workload.Info{}, "SchedulingHash")
)

// TestHeadAsync ensures that Heads call is blocked until the queues are filled
// asynchronously.
func TestHeadsAsync(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	now := time.Now().Truncate(time.Second)
	clusterQueues := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("fooCq").Obj(),
		utiltestingapi.MakeClusterQueue("barCq").Obj(),
	}
	wl := kueue.Workload{
		Name:              "a",
		CreationTimestamp: metav1.NewTime(now),
		Spec:              kueue.WorkloadSpec{QueueName: "foo"},
	}
	var newWl kueue.Workload
	queues := []kueue.LocalQueue{
		{
			Name: "foo",
			Spec: kueue.LocalQueueSpec{
				ClusterQueue: "fooCq",
			},
		},
		{
			Name: "bar",
			Spec: kueue.LocalQueueSpec{
				ClusterQueue: "barCq",
			},
		},
	}
	cases := map[string]struct {
		initialObjs []client.Object
		op          func(context.Context, *Manager, *sync.WaitGroup)
		wantHeads   []Head
	}{
		"AddClusterQueue": {
			initialObjs: []client.Object{&wl, &queues[0]},
			op: func(ctx context.Context, mgr *Manager, wg *sync.WaitGroup) {
				if err := mgr.AddClusterQueue(ctx, clusterQueues[0]); err != nil {
					t.Errorf("Failed adding clusterQueue: %v", err)
				}
				if err := mgr.AddLocalQueue(ctx, &queues[0]); err != nil {
					t.Errorf("Failed adding queue: %s", err)
				}
				wg.Go(func() {
					if err := mgr.AddOrUpdateWorkload(ctx, logr.FromContextOrDiscard(ctx), &wl); err != nil {
						t.Errorf("Failed to add or update workload: %v", err)
					}
				})
			},
			wantHeads: []Head{
				{
					Obj:          &wl,
					ClusterQueue: "fooCq",
				},
			},
		},
		"AddLocalQueue": {
			initialObjs: []client.Object{&wl},
			op: func(ctx context.Context, mgr *Manager, wg *sync.WaitGroup) {
				if err := mgr.AddClusterQueue(ctx, clusterQueues[0]); err != nil {
					t.Errorf("Failed adding clusterQueue: %v", err)
				}
				wg.Go(func() {
					if err := mgr.AddLocalQueue(ctx, &queues[0]); err != nil {
						t.Errorf("Failed adding queue: %s", err)
					}
				})
			},
			wantHeads: []Head{
				{
					Obj:          &wl,
					ClusterQueue: "fooCq",
				},
			},
		},
		"AddWorkload": {
			op: func(ctx context.Context, mgr *Manager, wg *sync.WaitGroup) {
				if err := mgr.AddClusterQueue(ctx, clusterQueues[0]); err != nil {
					t.Errorf("Failed adding clusterQueue: %v", err)
				}
				if err := mgr.AddLocalQueue(ctx, &queues[0]); err != nil {
					t.Errorf("Failed adding queue: %s", err)
				}
				wg.Go(func() {
					if err := mgr.AddOrUpdateWorkload(ctx, logr.FromContextOrDiscard(ctx), &wl); err != nil {
						t.Errorf("Failed to add or update workload: %v", err)
					}
				})
			},
			wantHeads: []Head{
				{
					Obj:          &wl,
					ClusterQueue: "fooCq",
				},
			},
		},
		"UpdateWorkload": {
			op: func(ctx context.Context, mgr *Manager, wg *sync.WaitGroup) {
				if err := mgr.AddClusterQueue(ctx, clusterQueues[0]); err != nil {
					t.Errorf("Failed adding clusterQueue: %v", err)
				}
				if err := mgr.AddLocalQueue(ctx, &queues[0]); err != nil {
					t.Errorf("Failed adding queue: %s", err)
				}
				wg.Go(func() {
					log := logr.FromContextOrDiscard(ctx)
					if err := mgr.AddOrUpdateWorkload(ctx, log, &wl); err != nil {
						t.Errorf("Failed to add or update workload: %v", err)
					}
				})
			},
			wantHeads: []Head{
				{
					Obj:          &wl,
					ClusterQueue: "fooCq",
				},
			},
		},
		"RequeueWorkload": {
			initialObjs: []client.Object{&wl},
			op: func(ctx context.Context, mgr *Manager, wg *sync.WaitGroup) {
				if err := mgr.AddClusterQueue(ctx, clusterQueues[0]); err != nil {
					t.Errorf("Failed adding clusterQueue: %v", err)
				}
				if err := mgr.AddLocalQueue(ctx, &queues[0]); err != nil {
					t.Errorf("Failed adding queue: %s", err)
				}
				// Remove the initial workload from the manager.
				mgr.Heads(ctx)
				wg.Go(func() {
					mgr.RequeueWorkload(ctx, workload.NewInfo(log, &wl), RequeueReasonFailedAfterNomination, "")
				})
			},
			wantHeads: []Head{
				{
					Obj:          &wl,
					ClusterQueue: "fooCq",
				},
			},
		},
		"RequeueWithOutOfDateWorkload": {
			initialObjs: []client.Object{&wl},
			op: func(ctx context.Context, mgr *Manager, wg *sync.WaitGroup) {
				if err := mgr.AddClusterQueue(ctx, clusterQueues[0]); err != nil {
					t.Errorf("Failed adding clusterQueue: %v", err)
				}
				if err := mgr.AddLocalQueue(ctx, &queues[0]); err != nil {
					t.Errorf("Failed adding queue: %s", err)
				}

				newWl = wl
				newWl.Annotations = map[string]string{"foo": "bar"}
				if err := mgr.client.Update(ctx, &newWl, &client.UpdateOptions{}); err != nil {
					t.Errorf("Failed to update the workload; %s", err)
				}
				// Remove the initial workload from the manager.
				mgr.Heads(ctx)
				wg.Go(func() {
					mgr.RequeueWorkload(ctx, workload.NewInfo(log, &wl), RequeueReasonFailedAfterNomination, "")
				})
			},
			wantHeads: []Head{
				{
					Obj:          &newWl,
					ClusterQueue: "fooCq",
				},
			},
		},
		"RequeueWithQueueChangedWorkload": {
			initialObjs: []client.Object{&wl},
			op: func(ctx context.Context, mgr *Manager, wg *sync.WaitGroup) {
				for _, cq := range clusterQueues {
					if err := mgr.AddClusterQueue(ctx, cq); err != nil {
						t.Errorf("Failed adding clusterQueue: %v", err)
					}
				}
				for _, q := range queues {
					if err := mgr.AddLocalQueue(ctx, &q); err != nil {
						t.Errorf("Failed adding queue: %s", err)
					}
				}

				newWl = wl
				newWl.Spec.QueueName = "bar"
				if err := mgr.client.Update(ctx, &newWl, &client.UpdateOptions{}); err != nil {
					t.Errorf("Failed to update the workload; %s", err)
				}
				// Remove the initial workload from the manager.
				mgr.Heads(ctx)
				wg.Go(func() {
					mgr.RequeueWorkload(ctx, workload.NewInfo(log, &wl), RequeueReasonFailedAfterNomination, "")
				})
			},
			wantHeads: []Head{
				{
					Obj:          &newWl,
					ClusterQueue: "barCq",
				},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			ctx, cancel := context.WithTimeout(ctx, headsTimeout)
			var wg sync.WaitGroup
			t.Cleanup(func() {
				cancel()
				wg.Wait()
			})
			client := utiltesting.NewFakeClient(tc.initialObjs...)
			queueOptions := []Option{WithPreemptionExpectations(preemptexpectations.New())}
			manager := NewManagerForUnitTests(client, nil, queueOptions...)

			go manager.CleanUpOnContext(ctx)
			tc.op(ctx, manager, &wg)
			heads := manager.Heads(ctx)
			if diff := gocmp.Diff(tc.wantHeads, heads, ignoreTypeMeta, ignoreSchedulingHash); diff != "" {
				t.Errorf("GetHeads returned wrong heads (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestHeadsCancelled ensures that the Heads call returns when the context is closed.
func TestHeadsCancelled(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil)
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		cancel()
	}()
	manager.CleanUpOnContext(ctx)
	heads := manager.Heads(ctx)
	if len(heads) != 0 {
		t.Errorf("GetHeads returned elements, expected none")
	}
}

// TestHeadsCancelledNoLostWakeup verifies that cancellation does not leave Heads
// stuck in cond.Wait due to a missed broadcast from CleanUpOnContext.
func TestHeadsCancelledNoLostWakeup(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil)

	const iterations = 50
	for i := range iterations {
		headsCtx, cancel := context.WithCancel(ctx)
		headsDone := make(chan []Head, 1)

		go manager.CleanUpOnContext(headsCtx)
		go func() {
			headsDone <- manager.Heads(headsCtx)
		}()

		// Wait until the Heads goroutine is actually parked in cond.Wait
		// before cancelling, so we deterministically exercise the broadcast
		// wakeup path rather than relying on scheduling jitter.
		waitForGoroutine(t, "sync.(*Cond).Wait", time.Second)
		cancel()

		select {
		case heads := <-headsDone:
			if len(heads) != 0 {
				t.Fatalf("iteration %d: Heads returned elements, expected none", i)
			}
		case <-time.After(time.Second):
			t.Fatalf("iteration %d: Heads got stuck after context cancellation", i)
		}
	}
}

// waitForGoroutine polls runtime.Stack until a goroutine whose stack contains
// the given substring is found, or the timeout expires.
func waitForGoroutine(t *testing.T, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		buf := make([]byte, 128*1024)
		n := runtime.Stack(buf, true)
		if strings.Contains(string(buf[:n]), substr) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for goroutine with %q in stack", substr)
		}
		runtime.Gosched()
	}
}

// popNamesFromCQ pops all the workloads from the clusterQueue and returns
// the keyed names in the order they are popped.
func popNamesFromCQ(cq *ClusterQueue) []workload.Reference {
	var names []workload.Reference
	for w := cq.Pop(); w != nil; w = cq.Pop() {
		names = append(names, workload.Key(w.Obj))
	}
	return names
}

// workloadNamesFromLQ returns all the names of the workloads in a localQueue.
func workloadNamesFromLQ(q *LocalQueue) sets.Set[workload.Reference] {
	names := sets.New[workload.Reference]()
	for k := range q.items {
		names.Insert(k)
	}
	return names
}

type fakeStatusChecker struct{}

func (c *fakeStatusChecker) ClusterQueueActive(name kueue.ClusterQueueReference) bool {
	return strings.Contains(string(name), "active-")
}

func TestGetPendingWorkloadsInfo(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now().Truncate(time.Second)

	clusterQueues := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("cq").Obj(),
	}
	queues := []*kueue.LocalQueue{
		utiltestingapi.MakeLocalQueue("foo", "").ClusterQueue("cq").Obj(),
	}
	workloads := []*kueue.Workload{
		utiltestingapi.MakeWorkload("a", "").Queue("foo").Creation(now).Obj(),
		utiltestingapi.MakeWorkload("b", "").Queue("foo").Creation(now.Add(time.Second)).Obj(),
	}

	queueOptions := []Option{WithPreemptionExpectations(preemptexpectations.New())}
	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil, queueOptions...)
	for _, cq := range clusterQueues {
		if err := manager.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("Failed adding clusterQueue %s: %v", cq.Name, err)
		}
	}
	for _, q := range queues {
		if err := manager.AddLocalQueue(ctx, q); err != nil {
			t.Fatalf("Failed adding queue %s: %v", q.Name, err)
		}
	}
	for _, w := range workloads {
		if err := manager.AddOrUpdateWorkload(ctx, log, w); err != nil {
			t.Errorf("Failed to add or update workload: %v", err)
		}
	}

	cases := map[string]struct {
		cqName                   kueue.ClusterQueueReference
		wantPendingWorkloadsInfo []*workload.Info
	}{
		"Invalid ClusterQueue name": {
			cqName:                   "invalid",
			wantPendingWorkloadsInfo: nil,
		},
		"ClusterQueue with 2 pending workloads": {
			cqName: "cq",
			wantPendingWorkloadsInfo: []*workload.Info{
				{
					Obj: &kueue.Workload{
						Name:      "a",
						Namespace: "",
						Spec: kueue.WorkloadSpec{
							QueueName: "foo",
						},
					},
				},
				{
					Obj: &kueue.Workload{
						Name:      "b",
						Namespace: "",
						Spec: kueue.WorkloadSpec{
							QueueName: "foo",
						},
					},
				},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pendingWorkloadsInfo := manager.PendingWorkloadsInfo(tc.cqName)
			if diff := gocmp.Diff(tc.wantPendingWorkloadsInfo, pendingWorkloadsInfo,
				ignoreTypeMeta,
				ignoreSchedulingHash,
				cmpopts.IgnoreFields(metav1.ObjectMeta{}, "CreationTimestamp"),
				cmpopts.IgnoreFields(kueue.WorkloadSpec{}, "PodSets"),
				cmpopts.IgnoreFields(workload.Info{}, "TotalRequests"),
			); diff != "" {
				t.Errorf("GetPendingWorkloadsInfo returned wrong heads (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestQueueSecondPassIfNeeded(t *testing.T) {
	now := time.Now()

	baseWorkloadBuilder := utiltestingapi.MakeWorkload("foo", "default").
		Queue("tas-main").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj())

	baseWorkloadNeedingSecondPass := baseWorkloadBuilder.Clone().
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(
					utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
						Obj(),
				).
				Obj(),
			now,
		).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		})

	baseWorkloadNotNeedingSecondPass := baseWorkloadBuilder.Clone()

	cases := map[string]struct {
		workloads        []*kueue.Workload
		clientWorkloads  []*kueue.Workload
		updateWorkload   *kueue.Workload
		wantUpdateQueued *bool
		passTime         time.Duration
		wantReady        sets.Set[workload.Reference]
		wantNoTimers     bool
	}{
		"single queued workload checked immediately": {
			workloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.Obj(),
			},
			clientWorkloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.Obj(),
			},
		},
		"single queued workload checked after 1s": {
			workloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.DeepCopy(),
				baseWorkloadNotNeedingSecondPass.DeepCopy(),
			},
			clientWorkloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.DeepCopy(),
			},
			passTime:  time.Second,
			wantReady: sets.New(workload.Key(baseWorkloadNeedingSecondPass.Obj())),
		},
		"workload is evicted after being queued": {
			workloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.DeepCopy(),
			},
			clientWorkloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.DeepCopy(),
			},
			updateWorkload: baseWorkloadNeedingSecondPass.Clone().
				EvictedAt(now).
				Obj(),
			wantUpdateQueued: new(false),
			passTime:         time.Second,
			wantReady:        nil,
		},
		"deleting workload is not queued for second pass": {
			workloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.Clone().
					Finalizers("example.com/finalizer").
					DeletionTimestamp(now).
					Obj(),
			},
			clientWorkloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.Clone().
					Finalizers("example.com/finalizer").
					DeletionTimestamp(now).
					Obj(),
			},
			passTime:     time.Second,
			wantReady:    nil,
			wantNoTimers: true,
		},
		"workload marked for deletion before the pass fires is skipped": {
			workloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.DeepCopy(),
			},
			clientWorkloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.Clone().
					Finalizers("example.com/finalizer").
					DeletionTimestamp(now).
					Obj(),
			},
			passTime:  time.Second,
			wantReady: nil,
		},
		"workload no longer needing the pass when the delay elapses is skipped": {
			// The fire-time re-read must skip a workload healed since the request.
			workloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.DeepCopy(),
			},
			clientWorkloads: []*kueue.Workload{
				baseWorkloadNotNeedingSecondPass.DeepCopy(),
			},
			passTime:  time.Second,
			wantReady: nil,
		},
		"workload deleted before the pass fires is dropped": {
			workloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.DeepCopy(),
			},
			clientWorkloads: nil,
			passTime:        time.Second,
			wantReady:       nil,
		},
		"two queued workloads, one evicted before second pass": {
			workloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.Clone().Name("first").Obj(),
				baseWorkloadNeedingSecondPass.Clone().Name("second").Obj(),
			},
			clientWorkloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.Clone().Name("first").Obj(),
				baseWorkloadNeedingSecondPass.Clone().Name("second").Obj(),
			},
			updateWorkload: baseWorkloadNeedingSecondPass.Clone().
				Name("first").
				EvictedAt(now).
				Obj(),
			wantUpdateQueued: new(false),
			passTime:         time.Second,
			wantReady:        sets.New(workload.NewReference("default", "second")),
		},
		"workload already prequeued is reported as queued without a second timer": {
			workloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.Clone().Obj(),
			},
			clientWorkloads: []*kueue.Workload{
				baseWorkloadNeedingSecondPass.Clone().Obj(),
			},
			updateWorkload:   baseWorkloadNeedingSecondPass.Clone().Obj(),
			wantUpdateQueued: new(true),
			passTime:         time.Second,
			wantReady:        sets.New(workload.Key(baseWorkloadNeedingSecondPass.Obj())),
			wantNoTimers:     true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			opts := make([]client.Object, 0, len(tc.clientWorkloads))
			for _, wl := range tc.clientWorkloads {
				opts = append(opts, wl)
			}
			fakeClock := testingclock.NewFakeClock(now)
			manager := NewManagerForUnitTests(
				utiltesting.NewFakeClient(opts...),
				nil,
				WithClock(fakeClock),
			)

			for _, wl := range tc.workloads {
				manager.QueueSecondPassIfNeeded(ctx, wl, 0)
			}

			if tc.updateWorkload != nil {
				got := manager.QueueSecondPassIfNeeded(ctx, tc.updateWorkload, 1)
				if tc.wantUpdateQueued != nil && got != *tc.wantUpdateQueued {
					t.Errorf("Unexpected return from QueueSecondPassIfNeeded for updateWorkload: want %v, got %v", *tc.wantUpdateQueued, got)
				}
			}

			fakeClock.Step(tc.passTime)
			if tc.wantNoTimers && fakeClock.HasWaiters() {
				t.Error("Unexpected pending second-pass timer")
			}

			if got, want := manager.HasReadyHeadsForTest(), len(tc.wantReady) != 0; got != want {
				t.Errorf("Unexpected second-pass readiness: got %v, want %v", got, want)
			}
			gotReady := sets.New[workload.Reference]()
			for _, head := range manager.secondPassQueue.takeAllReady() {
				gotReady.Insert(workload.Key(head.Obj))
			}
			if manager.HasReadyHeadsForTest() {
				t.Error("Unexpected ready heads after consuming second-pass workloads")
			}

			if diff := gocmp.Diff(tc.wantReady, gotReady); diff != "" {
				t.Errorf("Unexpected ready workloads returned (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestQueueSecondPassRefreshesMultipleNodeReplacementWorkload(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASReplaceMultipleFailedNodes, true)

	now := time.Now()
	queuedWl := utiltestingapi.MakeWorkload("foo", "default").
		Queue("tas-main").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(
					utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltas.TopologyDomainAssignment{Count: 1, Values: []string{"x3"}}).
							Obj()).
						Obj(),
				).
				Obj(),
			now,
		).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		}).
		AdmittedAt(true, now).
		UnhealthyNodes("x3").
		Obj()
	latestWl := queuedWl.DeepCopy()
	latestWl.Status.UnhealthyNodes = append(latestWl.Status.UnhealthyNodes, kueue.UnhealthyNode{Name: "x1"})
	if !workload.HasTopologyAssignmentWithUnhealthyNode(queuedWl) {
		t.Fatal("queued workload should have a topology assignment containing an unhealthy node")
	}
	if !workload.NeedsSecondPass(latestWl) {
		t.Fatal("latest workload should need a second scheduling pass")
	}

	ctx, _ := utiltesting.ContextWithLog(t)
	fakeClock := testingclock.NewFakeClock(now)
	manager := NewManagerForUnitTests(
		utiltesting.NewFakeClient(latestWl),
		nil,
		WithClock(fakeClock),
	)

	manager.QueueSecondPassIfNeeded(ctx, queuedWl, 0)
	fakeClock.Step(time.Second)

	ready := manager.secondPassQueue.takeAllReady()
	if len(ready) != 1 {
		t.Fatalf("expected one ready workload, got %d", len(ready))
	}
	if diff := gocmp.Diff(latestWl.Status.UnhealthyNodes, ready[0].Obj.Status.UnhealthyNodes); diff != "" {
		t.Errorf("unexpected unhealthy nodes (-want,+got):\n%s", diff)
	}
}

// A transient re-read error keeps the second-pass request and retries it after backoff.
func TestQueueSecondPassReadErrorRetried(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	now := time.Now()

	baseWorkloadBuilder := utiltestingapi.MakeWorkload("foo", "default").
		Queue("tas-main").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj())

	wl := baseWorkloadBuilder.Clone().
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(
					utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
						Obj(),
				).
				Obj(),
			now,
		).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		}).Obj()

	failRead := true
	c := utiltesting.NewClientBuilder().WithObjects(wl).WithStatusSubresource(wl).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if failRead {
				return errors.New("injected read error")
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}).Build()

	fakeClock := testingclock.NewFakeClock(now)
	manager := NewManagerForUnitTests(c, nil, WithClock(fakeClock))

	manager.QueueSecondPassIfNeeded(ctx, wl, 0)
	fakeClock.Step(time.Second)
	failRead = false
	for range 200 {
		if fakeClock.Waiters() > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	fakeClock.Step(2 * time.Second)

	gotReady := sets.New[workload.Reference]()
	for _, head := range manager.secondPassQueue.takeAllReady() {
		gotReady.Insert(workload.Key(head.Obj))
	}
	if wantReady := sets.New(workload.Key(wl)); !gotReady.Equal(wantReady) {
		t.Errorf("Unexpected ready workloads: want %v, got %v", wantReady, gotReady)
	}
}

// A node failure recorded while the pending pass re-reads an older version still gets a pass.
func TestQueueSecondPassRequestDuringReReadNotLost(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	now := time.Now()
	wl := utiltestingapi.MakeWorkload("foo", "default").
		Queue("tas-main").
		PodSets(*utiltestingapi.MakePodSet("one", 2).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "2").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(),
			now,
		).
		AdmittedAt(true, now).
		UnhealthyNodes("x1").
		Obj()

	healed := wl.DeepCopy()
	healed.Status.UnhealthyNodes = nil
	readDone := make(chan struct{})
	releaseRead := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseRead) })
	defer release()
	var firstRead atomic.Bool
	c := utiltesting.NewClientBuilder().WithObjects(healed).WithStatusSubresource(healed).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := cl.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*kueue.Workload); ok && firstRead.CompareAndSwap(false, true) {
				close(readDone)
				<-releaseRead
			}
			return nil
		},
	}).Build()

	fakeClock := testingclock.NewFakeClock(now)
	manager := NewManagerForUnitTests(c, nil, WithClock(fakeClock))

	manager.QueueSecondPassIfNeeded(ctx, wl, 0)
	// The fake clock runs the pass inside Step.
	stepDone := make(chan struct{})
	go func() {
		fakeClock.Step(time.Second)
		close(stepDone)
	}()
	<-readDone

	// The informer stores the new failure before its handler requests a pass.
	var latest kueue.Workload
	if err := c.Get(ctx, client.ObjectKeyFromObject(wl), &latest); err != nil {
		t.Fatal(err)
	}
	latest.Status.UnhealthyNodes = []kueue.UnhealthyNode{{Name: "x2"}}
	if err := c.Status().Update(ctx, &latest); err != nil {
		t.Fatal(err)
	}
	handlerDone := make(chan struct{})
	go func() {
		manager.QueueSecondPassIfNeeded(ctx, &latest, 0)
		close(handlerDone)
	}()
	// A request that only arrives after the release arms a fresh pass and can't
	// be lost; give it time to reach the pending pass first.
	select {
	case <-handlerDone:
	case <-time.After(200 * time.Millisecond):
	}
	release()
	<-stepDone
	<-handlerDone

	fakeClock.Step(maxBackoff)
	if ready := manager.secondPassQueue.takeAllReady(); len(ready) != 1 {
		t.Errorf("Unexpected number of ready workloads: want 1, got %d", len(ready))
	}
}

// An update for a workload with a pending pass must not shorten the scheduler's retry backoff.
func TestQueueSecondPassUpdateKeepsPendingRetry(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	now := time.Now()
	wl := utiltestingapi.MakeWorkload("foo", "default").
		Queue("tas-main").
		PodSets(*utiltestingapi.MakePodSet("one", 2).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "2").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(),
			now,
		).
		AdmittedAt(true, now).
		UnhealthyNodes("x1").
		Obj()

	fakeClock := testingclock.NewFakeClock(now)
	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(wl.DeepCopy()), nil, WithClock(fakeClock))
	retryDelay := manager.secondPassQueue.nextDelay(5)

	manager.QueueSecondPassIfNeeded(ctx, wl, 4)
	manager.QueueSecondPassIfNeeded(ctx, wl, 0)

	fakeClock.Step(time.Second)
	if early := manager.secondPassQueue.takeAllReady(); len(early) != 0 {
		t.Fatalf("Unexpected ready workloads before the retry delay: %d", len(early))
	}
	fakeClock.Step(retryDelay - time.Second)
	ready := manager.secondPassQueue.takeAllReady()
	if len(ready) != 1 {
		t.Fatalf("Unexpected number of ready workloads: want 1, got %d", len(ready))
	}
	if ready[0].SecondPassIteration != 5 {
		t.Errorf("Unexpected second pass iteration: want 5, got %d", ready[0].SecondPassIteration)
	}
}

// TestSecondPassQueueIsPreemptor verifies that workloads queued in the second-pass queue retain their preemptor status.
func TestSecondPassQueueIsPreemptor(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	cq := utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.BestEffortFIFO).Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()

	baseWorkloadBuilder := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj())

	wl := baseWorkloadBuilder.Clone().
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("cq").
				PodSets(
					utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
						Obj(),
				).
				Obj(),
			time.Now(),
		).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		}).Obj()

	fakeClock := testingclock.NewFakeClock(time.Now())
	kClient := utiltesting.NewFakeClient(lq, cq, wl)
	manager := NewManagerForUnitTests(kClient, nil, WithClock(fakeClock), WithPreemptionExpectations(preemptexpectations.New()))
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding clusterQeueu: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Failed adding localQueue: %v", err)
	}
	wInfo := workload.NewInfo(log, wl)
	manager.getClusterQueue(kueue.ClusterQueueReference("cq")).RequeueIfNotPresent(ctx, wInfo, RequeueReasonPendingPreemption, "")

	_ = manager.Heads(ctx)
	got := manager.QueueSecondPassIfNeeded(ctx, wl, 0)
	if !got {
		t.Errorf("Expected workload to be queued")
	}
	fakeClock.Step(time.Second)

	heads := manager.Heads(ctx)
	if len(heads) != 1 {
		t.Errorf("Expected 1 head, got %d", len(heads))
	}
	if !heads[0].IsPreemptor {
		t.Errorf("Expected second pass workload to be IsPreemptor = true, got false")
	}
}

func TestUpdateUnadmittedWorkload(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()

	cases := map[string]struct {
		workload       *kueue.Workload
		expectedStatus unadmittedWorkloadStatus
	}{
		"workload with empty status conditions (fresh / disabled explicit status FG)": {
			workload: utiltestingapi.MakeWorkload("wl-1", "ns").Queue("lq").Obj(),
			expectedStatus: unadmittedWorkloadStatus{
				ClusterQueue:        "cq",
				LocalQueueName:      "lq",
				LocalQueueNamespace: "ns",
				Reason:              kueue.WorkloadAdmittedReasonNoReservation,
				UnderlyingCause:     kueue.WorkloadQuotaReservedReasonPendingEvaluation,
			},
		},
		"workload pending with QuotaReserved=False/WaitingForQuota and missing Admitted condition": {
			workload: utiltestingapi.MakeWorkload("wl-2", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadQuotaReserved,
					Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadQuotaReservedReasonWaitingForQuota,
				}).
				Obj(),
			expectedStatus: unadmittedWorkloadStatus{
				ClusterQueue:        "cq",
				LocalQueueName:      "lq",
				LocalQueueNamespace: "ns",
				Reason:              kueue.WorkloadAdmittedReasonNoReservation,
				UnderlyingCause:     kueue.WorkloadQuotaReservedReasonWaitingForQuota,
			},
		},
		"workload unadmitted due to unsatisfied checks": {
			workload: utiltestingapi.MakeWorkload("wl-3", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadQuotaReserved,
					Status: metav1.ConditionTrue,
				}).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadAdmitted,
					Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadAdmittedReasonUnsatisfiedAdmissionChecks,
				}).
				Obj(),
			expectedStatus: unadmittedWorkloadStatus{
				ClusterQueue:        "cq",
				LocalQueueName:      "lq",
				LocalQueueNamespace: "ns",
				Reason:              kueue.WorkloadAdmittedReasonUnsatisfiedAdmissionChecks,
				UnderlyingCause:     "",
			},
		},
		"workload unadmitted due to pending delayed topology requests": {
			workload: utiltestingapi.MakeWorkload("wl-4", "ns").
				Queue("lq").
				Condition(metav1.Condition{
					Type:   kueue.WorkloadQuotaReserved,
					Status: metav1.ConditionTrue,
				}).
				Condition(metav1.Condition{
					Type:   kueue.WorkloadAdmitted,
					Status: metav1.ConditionFalse,
					Reason: kueue.WorkloadAdmittedReasonPendingDelayedTopologyRequests,
				}).
				Obj(),
			expectedStatus: unadmittedWorkloadStatus{
				ClusterQueue:        "cq",
				LocalQueueName:      "lq",
				LocalQueueNamespace: "ns",
				Reason:              kueue.WorkloadAdmittedReasonPendingDelayedTopologyRequests,
				UnderlyingCause:     "",
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			kClient := utiltesting.NewFakeClient(tc.workload)
			manager := NewManagerForUnitTests(kClient, nil)

			if err := manager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("failed to add ClusterQueue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("failed to add LocalQueue: %v", err)
			}

			manager.UpdateUnadmittedWorkload(log, tc.workload)

			wlKey := workload.Key(tc.workload)
			status, ok := manager.unadmittedWorkloads.statuses[wlKey]
			if !ok {
				t.Fatalf("expected workload to be tracked in unadmitted registry")
			}

			if diff := gocmp.Diff(tc.expectedStatus, status); diff != "" {
				t.Errorf("unexpected tracked status (-want,+got):\n%s", diff)
			}

			cqKey := tc.expectedStatus.ClusterQueueStatus()
			if count, ok := manager.unadmittedWorkloads.perCQ[cqKey]; !ok || count != 1 {
				t.Errorf("expected CQ status count to be 1, got count=%d, ok=%t", count, ok)
			}

			lqKey := tc.expectedStatus
			if count, ok := manager.unadmittedWorkloads.perLQ[lqKey]; !ok || count != 1 {
				t.Errorf("expected LQ status count to be 1, got count=%d, ok=%t", count, ok)
			}

			tc.workload.Status.Conditions = []metav1.Condition{
				{
					Type:   kueue.WorkloadAdmitted,
					Status: metav1.ConditionTrue,
				},
			}
			manager.UpdateUnadmittedWorkload(log, tc.workload)

			if _, ok := manager.unadmittedWorkloads.statuses[wlKey]; ok {
				t.Errorf("expected workload to be removed from unadmitted registry")
			}
			if count, ok := manager.unadmittedWorkloads.perCQ[cqKey]; ok && count != 0 {
				t.Errorf("expected CQ status count to be decremented to 0, got count=%d", count)
			}
			if count, ok := manager.unadmittedWorkloads.perLQ[lqKey]; ok && count != 0 {
				t.Errorf("expected LQ status count to be decremented to 0, got count=%d", count)
			}
		})
	}
}

func TestUpdateUnadmittedWorkload_IgnoreVariantWorkload(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()

	wl := utiltestingapi.MakeWorkload("wl-variant", "ns").
		Queue("lq").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-wl", "").
		Obj()

	kClient := utiltesting.NewFakeClient(wl)
	manager := NewManagerForUnitTests(kClient, nil)

	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("failed to add ClusterQueue: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("failed to add LocalQueue: %v", err)
	}

	manager.UpdateUnadmittedWorkload(log, wl)

	wlKey := workload.Key(wl)
	if _, ok := manager.unadmittedWorkloads.statuses[wlKey]; ok {
		t.Errorf("expected variant workload to be ignored by unadmitted tracking")
	}
}

func TestUpdateUnadmittedWorkload_LQMetricsDisabled(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, false)

	ctx, log := utiltesting.ContextWithLog(t)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()
	wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").Obj()

	kClient := utiltesting.NewFakeClient(wl)
	manager := NewManagerForUnitTests(kClient, nil)

	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("failed to add ClusterQueue: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("failed to add LocalQueue: %v", err)
	}

	manager.UpdateUnadmittedWorkload(log, wl)

	if len(manager.unadmittedWorkloads.perCQ) == 0 {
		t.Errorf("expected CQ counts to be updated")
	}

	if len(manager.unadmittedWorkloads.perLQ) != 0 {
		t.Errorf("expected LQ counts to be empty when LQ metrics are disabled, got %v", manager.unadmittedWorkloads.perLQ)
	}
}

func TestDeleteLocalQueue_UnadmittedWorkloads(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()
	wl := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").Obj()

	kClient := utiltesting.NewFakeClient(wl)
	manager := NewManagerForUnitTests(kClient, nil)

	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("failed to add ClusterQueue: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("failed to add LocalQueue: %v", err)
	}

	manager.UpdateUnadmittedWorkload(log, wl)

	// Verify it is tracked
	wlKey := workload.Key(wl)
	if _, ok := manager.unadmittedWorkloads.statuses[wlKey]; !ok {
		t.Fatalf("expected workload to be tracked")
	}

	// Delete LQ
	manager.DeleteLocalQueue(log, lq)

	// Verify internal maps are cleared
	if len(manager.unadmittedWorkloads.perCQ) != 0 {
		t.Errorf("expected CQ status counts to be empty, got %v", manager.unadmittedWorkloads.perCQ)
	}
	if len(manager.unadmittedWorkloads.perLQ) != 0 {
		t.Errorf("expected LQ status counts to be empty, got %v", manager.unadmittedWorkloads.perLQ)
	}
	if len(manager.unadmittedWorkloads.statuses) != 0 {
		t.Errorf("expected tracked unadmitted workloads to be empty, got %v", manager.unadmittedWorkloads.statuses)
	}
}

// TestAddOrUpdateWorkloadCarriesFlavorScanState covers the flavor scan progress surviving a
// Workload update. Updating a Workload rebuilds its Info, and rebuilding it used to drop
// FlavorScanState, so a cluster where Workloads are updated frequently sent the scan back to
// the first flavor no matter what an earlier cycle had recorded.
//
// Both places a pending Workload can be tracked are covered. A Workload with flavors still
// to try is pushed back onto the heap, while one whose scan has been exhausted is held in
// inadmissibleWorkloads, which ClusterQueue.Info deliberately does not consult.
func TestAddOrUpdateWorkloadCarriesFlavorScanState(t *testing.T) {
	// pendingFlavors has a flavor left to try, so requeueing puts the Workload back on the
	// heap. exhaustedScan has none, so requeueing holds it as inadmissible.
	pendingFlavors := func() *workload.FlavorScanState {
		return &workload.FlavorScanState{
			TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
				{corev1.ResourceCPU: sets.New[kueue.ResourceFlavorReference]("flavor-0", "flavor-1")},
			},
			AllocatableResourceGeneration: 3,
			SchedulingCycle:               7,
		}
	}
	exhaustedScan := func() *workload.FlavorScanState {
		return &workload.FlavorScanState{
			TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
				{corev1.ResourceCPU: nil},
			},
			AllocatableResourceGeneration: 3,
			SchedulingCycle:               7,
		}
	}

	cases := map[string]struct {
		preserveProgress bool
		// inadmissible pops the Workload and requeues it, as a cycle that failed to admit
		// it would, which moves it into inadmissibleWorkloads.
		inadmissible bool
		// inflight pops the Workload and leaves it there, as it is while the scheduler
		// processes it.
		inflight bool
		// changeShape alters the Workload's requests in the update, so its scheduling
		// equivalence hash no longer matches the one the assignment was recorded for.
		changeShape bool
		recorded    *workload.FlavorScanState
		wantCarried bool
	}{
		"tracked in the heap": {
			preserveProgress: true,
			recorded:         pendingFlavors(),
			wantCarried:      true,
		},
		"tracked in inadmissibleWorkloads": {
			preserveProgress: true,
			inadmissible:     true,
			recorded:         exhaustedScan(),
			wantCarried:      true,
		},
		"without the gate the progress is dropped": {
			preserveProgress: false,
			recorded:         pendingFlavors(),
			wantCarried:      false,
		},
		"without the gate the progress is dropped for an inadmissible workload": {
			preserveProgress: false,
			inadmissible:     true,
			recorded:         exhaustedScan(),
			wantCarried:      false,
		},
		"tracked as inflight": {
			preserveProgress: true,
			inflight:         true,
			recorded:         pendingFlavors(),
			wantCarried:      true,
		},
		"without the gate the progress is dropped for an inflight workload": {
			preserveProgress: false,
			inflight:         true,
			recorded:         pendingFlavors(),
			wantCarried:      false,
		},
		// The recorded flavors were chosen for the old requests, so resuming from
		// them could skip a flavor the changed Workload now fits.
		"a changed scheduling shape is not carried": {
			preserveProgress: true,
			changeShape:      true,
			recorded:         pendingFlavors(),
			wantCarried:      false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.FlavorFungibilityPreserveScanProgress, tc.preserveProgress)
			ctx, log := utiltesting.ContextWithLog(t)

			manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil,
				WithPreemptionExpectations(preemptexpectations.New()))
			if err := manager.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
				t.Fatalf("Adding ClusterQueue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("lq", "").ClusterQueue("cq").Obj()); err != nil {
				t.Fatalf("Adding LocalQueue: %v", err)
			}

			wl := utiltestingapi.MakeWorkload("wl", "").Queue("lq").Obj()
			if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				t.Fatalf("Adding Workload: %v", err)
			}

			// Stand in for a scheduling cycle that recorded flavor scan progress on the
			// Workload and then could not admit it.
			cqImpl := manager.hm.ClusterQueue("cq")
			key := workload.Key(wl)
			tracked := cqImpl.trackedInfo(key)
			if tracked == nil {
				t.Fatal("Workload is not tracked by the ClusterQueue after being added")
			}
			tc.recorded.SchedulingHash = tracked.SchedulingHash
			tracked.FlavorScanState = tc.recorded
			if tc.inadmissible || tc.inflight {
				if popped := cqImpl.Pop(); popped == nil {
					t.Fatal("Popping the Workload returned nothing")
				}
			}
			if tc.inadmissible {
				if !cqImpl.requeueIfNotPresent(log, tracked, false, RequeueReasonNoFit, "") {
					t.Fatal("Requeueing the Workload failed")
				}
				if cqImpl.workloads.GetInadmissible(key) == nil {
					t.Fatal("Workload is not held in inadmissibleWorkloads")
				}
			}

			updated := wl.DeepCopy()
			updated.Labels = map[string]string{"updated": "true"}
			if tc.changeShape {
				updated.Spec.PodSets[0].Count = wl.Spec.PodSets[0].Count + 3
			}
			if err := manager.AddOrUpdateWorkload(ctx, log, updated); err != nil {
				t.Fatalf("Updating Workload: %v", err)
			}

			// PushOrUpdate drops an update to the inflight Workload, so the rebuilt Info
			// reaches the LocalQueue only. That copy is what AddFromLocalQueue would replay.
			var got *workload.Info
			if tc.inflight {
				got = manager.localQueues[queue.KeyFromWorkload(updated)].items[key]
			} else {
				got = cqImpl.trackedInfo(key)
			}
			if got == nil {
				t.Fatal("Workload is not tracked after the update")
			}
			var want *workload.FlavorScanState
			if tc.wantCarried {
				want = tc.recorded
			}
			if diff := gocmp.Diff(want, got.FlavorScanState); diff != "" {
				t.Errorf("FlavorScanState after the update (-want,+got):\n%s", diff)
			}
			if tc.wantCarried && got.FlavorScanState == tc.recorded {
				t.Error("FlavorScanState was carried by reference; it must be cloned so the two Infos do not alias")
			}
		})
	}
}

// TestHeadsRespectLocalQueueWeightForPreexistingWorkloads guards the cached-weight
// seeding order (Kueue#13476): LocalQueues (with their weights) are registered before
// the ClusterQueue that adopts their pre-existing workloads, matching how the scheduler
// wires things up. A zero-weight LocalQueue must be the most disadvantaged (+Inf usage),
// so its workload pops last even though it was created first. If the weight were cached
// after the workloads are pushed onto the heap, the zero-weight queue would default to
// weight 1.0 and wrongly pop first.
func TestHeadsRespectLocalQueueWeightForPreexistingWorkloads(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	afsConfig := &configapi.AdmissionFairSharing{
		ResourceWeights: map[corev1.ResourceName]float64{corev1.ResourceCPU: 1},
	}
	cq := utiltestingapi.MakeClusterQueue("cq").
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).Obj()
	lqNormal := utiltestingapi.MakeLocalQueue("lq-normal", "default").
		ClusterQueue("cq").
		FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).Obj()
	lqZero := utiltestingapi.MakeLocalQueue("lq-zero", "default").
		ClusterQueue("cq").
		FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("0"))}).Obj()

	// wl-zero is created first, so under equal usage it would pop first by
	// timestamp; the zero weight must override that.
	wlZero := utiltestingapi.MakeWorkload("wl-zero", "default").
		Queue("lq-zero").Creation(now).Obj()
	wlNormal := utiltestingapi.MakeWorkload("wl-normal", "default").
		Queue("lq-normal").Creation(now.Add(time.Second)).Obj()

	cl := utiltesting.NewFakeClient(wlZero, wlNormal, lqNormal, lqZero, cq)
	ctx, _ := utiltesting.ContextWithLog(t)
	manager := NewManagerForUnitTests(cl, nil, WithAdmissionFairSharing(afsConfig))

	// Register the LocalQueues (and seed usage) before the ClusterQueue, so the
	// CQ adopts the pre-existing workloads and must seed the weights before push.
	for _, lq := range []*kueue.LocalQueue{lqNormal, lqZero} {
		if err := manager.AddLocalQueue(ctx, lq); err != nil {
			t.Fatalf("Failed adding LocalQueue %s: %v", lq.Name, err)
		}
	}
	for _, lqName := range []string{"lq-normal", "lq-zero"} {
		manager.AfsUsageLedger.SetForTest(
			queue.LocalQueueReference("default/"+lqName),
			corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")}, now)
	}
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding ClusterQueue: %v", err)
	}

	got := popNamesFromCQ(manager.hm.ClusterQueue("cq"))
	want := []workload.Reference{"default/wl-normal", "default/wl-zero"}
	if diff := gocmp.Diff(want, got); diff != "" {
		t.Errorf("zero-weight LocalQueue was not disadvantaged (-want,+got):\n%s", diff)
	}
}

// TestUpdateLocalQueueWeightReheapifies guards the reheapify on a weight change
// (Kueue#13476): two LocalQueues start with equal, non-zero consumed usage and
// weight 1, so their workloads order by creation time. Raising one LocalQueue's
// weight through Manager.UpdateLocalQueue lowers its fair-sharing usage
// (usage/weight), so its workload must move to the head on the next pop. Entry
// penalties are left at zero so Pop's penalty-driven rebuildAll cannot mask a
// missing reheapify in UpdateLocalQueueWeight.
func TestUpdateLocalQueueWeightReheapifies(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	afsConfig := &configapi.AdmissionFairSharing{
		ResourceWeights: map[corev1.ResourceName]float64{corev1.ResourceCPU: 1},
	}
	cq := utiltestingapi.MakeClusterQueue("cq").
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).Obj()
	lqA := utiltestingapi.MakeLocalQueue("lq-a", "default").
		ClusterQueue("cq").
		FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).Obj()
	lqB := utiltestingapi.MakeLocalQueue("lq-b", "default").
		ClusterQueue("cq").
		FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).Obj()

	// wl-a is created first, so with equal usage and weight it pops first.
	wlA := utiltestingapi.MakeWorkload("wl-a", "default").
		Queue("lq-a").Creation(now).Obj()
	wlB := utiltestingapi.MakeWorkload("wl-b", "default").
		Queue("lq-b").Creation(now.Add(time.Second)).Obj()

	cl := utiltesting.NewFakeClient(wlA, wlB, lqA, lqB, cq)
	ctx, log := utiltesting.ContextWithLog(t)
	manager := NewManagerForUnitTests(cl, nil,
		WithPreemptionExpectations(preemptexpectations.New()),
		WithAdmissionFairSharing(afsConfig))

	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding ClusterQueue: %v", err)
	}
	for _, lq := range []*kueue.LocalQueue{lqA, lqB} {
		if err := manager.AddLocalQueue(ctx, lq); err != nil {
			t.Fatalf("Failed adding LocalQueue %s: %v", lq.Name, err)
		}
	}
	// Equal, non-zero usage; zero penalties so Pop does not rebuild the heap.
	for _, lqName := range []string{"lq-a", "lq-b"} {
		manager.AfsUsageLedger.SetForTest(
			queue.LocalQueueReference("default/"+lqName),
			corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}, now)
	}
	for _, wl := range []*kueue.Workload{wlA, wlB} {
		if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
			t.Fatalf("Failed adding workload %s: %v", wl.Name, err)
		}
	}

	// Raise lq-b's weight so its usage (4/2) drops below lq-a's (4/1); wl-b
	// must now pop first even though it was created later.
	lqB.Spec.FairSharing.Weight = new(resource.MustParse("2"))
	if err := manager.UpdateLocalQueue(log, lqB); err != nil {
		t.Fatalf("Failed updating LocalQueue lq-b: %v", err)
	}

	got := popNamesFromCQ(manager.hm.ClusterQueue("cq"))
	want := []workload.Reference{"default/wl-b", "default/wl-a"}
	if diff := gocmp.Diff(want, got); diff != "" {
		t.Errorf("weight change did not reheapify the LocalQueue (-want,+got):\n%s", diff)
	}
}

// TestUpdateLocalQueueWeightReheapifiesMultipleWorkloads guards that a weight
// change reorders every affected workload at once (Kueue#13476). Two LocalQueues
// hold two workloads each with equal, non-zero consumed usage and weight 1, so
// they order by creation time (a1, b1, a2, b2). Raising lq-b's weight halves its
// fair-sharing usage, so both lq-b workloads must move ahead of both lq-a ones.
// lq-b's first workload was not the heap root, so the head must move and losing
// the reheapify is observable on the very first pop. Fixing the moved entries one
// by one can leave the heap invariant broken and pop the wrong workload; a single
// whole-heap rebuild keeps every pop correct. Entry penalties are left at zero so
// Pop's penalty-driven rebuildAll cannot mask a missing reheapify in
// UpdateLocalQueueWeight.
func TestUpdateLocalQueueWeightReheapifiesMultipleWorkloads(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	afsConfig := &configapi.AdmissionFairSharing{
		ResourceWeights: map[corev1.ResourceName]float64{corev1.ResourceCPU: 1},
	}
	cq := utiltestingapi.MakeClusterQueue("cq").
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).Obj()
	lqA := utiltestingapi.MakeLocalQueue("lq-a", "default").
		ClusterQueue("cq").
		FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).Obj()
	lqB := utiltestingapi.MakeLocalQueue("lq-b", "default").
		ClusterQueue("cq").
		FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).Obj()

	// Interleave creation times so with equal usage and weight the heap orders
	// them a1, b1, a2, b2, forcing the reheapify to move several entries at once.
	wlA1 := utiltestingapi.MakeWorkload("wl-a1", "default").
		Queue("lq-a").Creation(now).Obj()
	wlB1 := utiltestingapi.MakeWorkload("wl-b1", "default").
		Queue("lq-b").Creation(now.Add(time.Second)).Obj()
	wlA2 := utiltestingapi.MakeWorkload("wl-a2", "default").
		Queue("lq-a").Creation(now.Add(2 * time.Second)).Obj()
	wlB2 := utiltestingapi.MakeWorkload("wl-b2", "default").
		Queue("lq-b").Creation(now.Add(3 * time.Second)).Obj()

	cl := utiltesting.NewFakeClient(wlA1, wlB1, wlA2, wlB2, lqA, lqB, cq)
	ctx, log := utiltesting.ContextWithLog(t)
	manager := NewManagerForUnitTests(cl, nil,
		WithPreemptionExpectations(preemptexpectations.New()),
		WithAdmissionFairSharing(afsConfig))

	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding ClusterQueue: %v", err)
	}
	for _, lq := range []*kueue.LocalQueue{lqA, lqB} {
		if err := manager.AddLocalQueue(ctx, lq); err != nil {
			t.Fatalf("Failed adding LocalQueue %s: %v", lq.Name, err)
		}
	}
	// Equal, non-zero usage; zero penalties so Pop does not rebuild the heap.
	for _, lqName := range []string{"lq-a", "lq-b"} {
		manager.AfsUsageLedger.SetForTest(
			queue.LocalQueueReference("default/"+lqName),
			corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}, now)
	}
	for _, wl := range []*kueue.Workload{wlA1, wlB1, wlA2, wlB2} {
		if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
			t.Fatalf("Failed adding workload %s: %v", wl.Name, err)
		}
	}

	// Raise lq-b's weight so its usage (4/2) drops below lq-a's (4/1); both
	// lq-b workloads must now pop before both lq-a workloads.
	lqB.Spec.FairSharing.Weight = new(resource.MustParse("2"))
	if err := manager.UpdateLocalQueue(log, lqB); err != nil {
		t.Fatalf("Failed updating LocalQueue lq-b: %v", err)
	}

	got := popNamesFromCQ(manager.hm.ClusterQueue("cq"))
	want := []workload.Reference{"default/wl-b1", "default/wl-b2", "default/wl-a1", "default/wl-a2"}
	if diff := gocmp.Diff(want, got); diff != "" {
		t.Errorf("weight change did not reheapify all affected workloads (-want,+got):\n%s", diff)
	}
}

// TestUpdateLocalQueueWeightZeroReheapifies covers dropping a LocalQueue weight
// to 0 through the runtime Manager.UpdateLocalQueue path (Kueue#13476). A weight
// of 0 makes fair-sharing usage +Inf (CalculateUsage's non-positive-weight
// fallback), so the affected LocalQueue becomes the most disadvantaged and its
// workload must pop last. Both LocalQueues start with equal, non-zero usage and
// weight 1, so wl-a (created first) would otherwise pop first; the zero weight
// must override that. Entry penalties are left at zero so Pop's penalty-driven
// rebuildAll cannot mask a missing reheapify in UpdateLocalQueueWeight.
func TestUpdateLocalQueueWeightZeroReheapifies(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	afsConfig := &configapi.AdmissionFairSharing{
		ResourceWeights: map[corev1.ResourceName]float64{corev1.ResourceCPU: 1},
	}
	cq := utiltestingapi.MakeClusterQueue("cq").
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).Obj()
	lqA := utiltestingapi.MakeLocalQueue("lq-a", "default").
		ClusterQueue("cq").
		FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).Obj()
	lqB := utiltestingapi.MakeLocalQueue("lq-b", "default").
		ClusterQueue("cq").
		FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).Obj()

	// wl-a is created first, so with equal usage and weight it pops first.
	wlA := utiltestingapi.MakeWorkload("wl-a", "default").
		Queue("lq-a").Creation(now).Obj()
	wlB := utiltestingapi.MakeWorkload("wl-b", "default").
		Queue("lq-b").Creation(now.Add(time.Second)).Obj()

	cl := utiltesting.NewFakeClient(wlA, wlB, lqA, lqB, cq)
	ctx, log := utiltesting.ContextWithLog(t)
	manager := NewManagerForUnitTests(cl, nil,
		WithPreemptionExpectations(preemptexpectations.New()),
		WithAdmissionFairSharing(afsConfig))

	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding ClusterQueue: %v", err)
	}
	for _, lq := range []*kueue.LocalQueue{lqA, lqB} {
		if err := manager.AddLocalQueue(ctx, lq); err != nil {
			t.Fatalf("Failed adding LocalQueue %s: %v", lq.Name, err)
		}
	}
	// Equal, non-zero usage; zero penalties so Pop does not rebuild the heap.
	for _, lqName := range []string{"lq-a", "lq-b"} {
		manager.AfsUsageLedger.SetForTest(
			queue.LocalQueueReference("default/"+lqName),
			corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}, now)
	}
	for _, wl := range []*kueue.Workload{wlA, wlB} {
		if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
			t.Fatalf("Failed adding workload %s: %v", wl.Name, err)
		}
	}

	// Drop lq-a's weight to 0 so its usage becomes +Inf; wl-a must now pop last
	// even though it was created first.
	lqA.Spec.FairSharing.Weight = new(resource.MustParse("0"))
	if err := manager.UpdateLocalQueue(log, lqA); err != nil {
		t.Fatalf("Failed updating LocalQueue lq-a: %v", err)
	}

	got := popNamesFromCQ(manager.hm.ClusterQueue("cq"))
	want := []workload.Reference{"default/wl-b", "default/wl-a"}
	if diff := gocmp.Diff(want, got); diff != "" {
		t.Errorf("zero weight did not disadvantage the LocalQueue (-want,+got):\n%s", diff)
	}
}

func TestLQPendingWorkloads_WorkloadCustomLabels(t *testing.T) {
	// Verify that local_queue_pending_workloads breaks down by workload custom
	// labels when SourceKindWorkload is configured alongside LocalQueueMetrics.
	ctx, log := utiltesting.ContextWithLog(t)
	defer metrics.InitMetricVectors(nil)

	customLabels := metrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{
		{Name: "tier", SourceKind: new(configapi.SourceKindWorkload)},
	})
	fakeClient := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
	manager, _ := NewManagerForUnitTestsWithRequeuer(fakeClient, nil,
		WithPreemptionExpectations(preemptexpectations.New()),
		WithCustomLabels(customLabels),
		WithLocalQueueMetrics(&metrics.LocalQueueMetricsConfig{Enabled: true, QueueSelector: labels.Everything()}),
	)

	cq := utiltestingapi.MakeClusterQueue("cq1").Obj()
	lq := utiltestingapi.MakeLocalQueue("lq1", defaultNamespace).ClusterQueue("cq1").Obj()
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding cq1: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Failed adding lq1: %v", err)
	}

	wlGold := utiltestingapi.MakeWorkload("wl-gold", defaultNamespace).Label("tier", "gold").Queue("lq1").Creation(time.Now()).Obj()
	wlSilver := utiltestingapi.MakeWorkload("wl-silver", defaultNamespace).Label("tier", "silver").Queue("lq1").Creation(time.Now()).Obj()
	if err := manager.AddOrUpdateWorkload(ctx, log, wlGold); err != nil {
		t.Fatalf("Failed adding wl-gold: %v", err)
	}
	if err := manager.AddOrUpdateWorkload(ctx, log, wlSilver); err != nil {
		t.Fatalf("Failed adding wl-silver: %v", err)
	}

	pendingVal := func(tier, status string) float64 {
		t.Helper()
		got := testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{
			"name":        "lq1",
			"namespace":   defaultNamespace,
			"status":      status,
			"custom_tier": tier,
		})
		if len(got) == 0 {
			return 0
		}
		return got[0].Value
	}

	// Each workload has its own tier label, so each gets its own metric series.
	if got := pendingVal("gold", metrics.PendingStatusActive); got != 1 {
		t.Errorf("gold/active = %v, want 1", got)
	}
	if got := pendingVal("silver", metrics.PendingStatusActive); got != 1 {
		t.Errorf("silver/active = %v, want 1", got)
	}

	// Updating a workload's label must move its count to the new label series.
	wlGoldUpdated := wlGold.DeepCopy()
	wlGoldUpdated.Labels["tier"] = "platinum"
	if err := manager.AddOrUpdateWorkload(ctx, log, wlGoldUpdated); err != nil {
		t.Fatalf("Failed updating wl-gold: %v", err)
	}
	if got := pendingVal("gold", metrics.PendingStatusActive); got != 0 {
		t.Errorf("after label change: gold/active = %v, want 0", got)
	}
	if got := pendingVal("platinum", metrics.PendingStatusActive); got != 1 {
		t.Errorf("after label change: platinum/active = %v, want 1", got)
	}
	if got := pendingVal("silver", metrics.PendingStatusActive); got != 1 {
		t.Errorf("after label change: silver/active still = %v, want 1", got)
	}
}

// TestLQPendingWorkloads_InadmissibleAndDelete verifies that inadmissible workloads
// are counted per workload-label value, and that deleting a workload removes its series.
func TestLQPendingWorkloads_InadmissibleAndDelete(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	defer metrics.InitMetricVectors(nil)

	customLabels := metrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{
		{Name: "tier", SourceKind: new(configapi.SourceKindWorkload)},
	})
	fakeClient := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
	manager, _ := NewManagerForUnitTestsWithRequeuer(fakeClient, nil,
		WithPreemptionExpectations(preemptexpectations.New()),
		WithCustomLabels(customLabels),
		WithLocalQueueMetrics(&metrics.LocalQueueMetricsConfig{Enabled: true, QueueSelector: labels.Everything()}),
	)

	cq := utiltestingapi.MakeClusterQueue("cq2").Obj()
	lq := utiltestingapi.MakeLocalQueue("lq2", defaultNamespace).ClusterQueue("cq2").Obj()
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("AddClusterQueue: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("AddLocalQueue: %v", err)
	}

	// Bump popCycle so that RequeueWorkload sends workloads to inadmissible
	// rather than back into the active heap (same technique as TestUpdateClusterQueue).
	manager.getClusterQueue("cq2").popCycle++

	wlGold := utiltestingapi.MakeWorkload("wl2-gold", defaultNamespace).Label("tier", "gold").Queue("lq2").Creation(time.Now()).Obj()
	wlSilver := utiltestingapi.MakeWorkload("wl2-silver", defaultNamespace).Label("tier", "silver").Queue("lq2").Creation(time.Now()).Obj()
	for _, wl := range []*kueue.Workload{wlGold, wlSilver} {
		if err := fakeClient.Create(ctx, wl); err != nil {
			t.Fatalf("Create %s: %v", wl.Name, err)
		}
		manager.RequeueWorkload(ctx, workload.NewInfo(log, wl), RequeueReasonGeneric, "")
	}

	pendingVal := func(tier, status string) float64 {
		t.Helper()
		got := testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{
			"name":        "lq2",
			"namespace":   defaultNamespace,
			"status":      status,
			"custom_tier": tier,
		})
		if len(got) == 0 {
			return 0
		}
		return got[0].Value
	}

	// Both workloads land in inadmissible, each with their own tier series.
	if got := pendingVal("gold", metrics.PendingStatusActive); got != 0 {
		t.Errorf("initial gold/active = %v, want 0", got)
	}
	if got := pendingVal("gold", metrics.PendingStatusInadmissible); got != 1 {
		t.Errorf("initial gold/inadmissible = %v, want 1", got)
	}
	if got := pendingVal("silver", metrics.PendingStatusInadmissible); got != 1 {
		t.Errorf("initial silver/inadmissible = %v, want 1", got)
	}

	// Deleting silver must zero out its series immediately.
	manager.DeleteWorkload(log, workload.Key(wlSilver))
	if got := pendingVal("silver", metrics.PendingStatusInadmissible); got != 0 {
		t.Errorf("after delete silver: inadmissible = %v, want 0", got)
	}
	if got := pendingVal("gold", metrics.PendingStatusInadmissible); got != 1 {
		t.Errorf("after delete silver: gold/inadmissible = %v, want 1", got)
	}
}

// popOneHead checks out the head of the named ClusterQueue the way a scheduling
// cycle does, and returns it.
func popOneHead(t *testing.T, m *Manager, cqName kueue.ClusterQueueReference) *Head {
	t.Helper()
	for _, h := range m.heads() {
		if h.ClusterQueue == cqName {
			return &h
		}
	}
	return nil
}

// lqPendingActive reads the active pending gauge of the named LocalQueue.
func lqPendingActive(t *testing.T, namespace, name string) float64 {
	t.Helper()
	got := testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{
		"name":      name,
		"namespace": namespace,
		"status":    metrics.PendingStatusActive,
	})
	if len(got) == 0 {
		return 0
	}
	return got[0].Value
}

// TestForgetInflight verifies that abandoning a checkout lets the ClusterQueue
// take the workload back. A checkout left open would keep the workload out of
// scheduling until it is deleted.
func TestForgetInflight(t *testing.T) {
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	lq := utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj()
	wl := utiltestingapi.MakeWorkload("a", "earth").Queue("foo").Obj()
	kClient := utiltesting.NewFakeClient(wl, lq, cq)
	manager := NewManagerForUnitTests(kClient, nil)
	ctx, log := utiltesting.ContextWithLog(t)
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Failed adding queue: %v", err)
	}
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding clusterQueue: %v", err)
	}

	popped := popOneHead(t, manager, "cq")
	if popped == nil || workload.Key(popped.Obj) != "earth/a" {
		t.Fatalf("checked out %v, want earth/a", popped)
	}

	cqImpl := manager.getClusterQueue("cq")
	cqImpl.PushOrUpdate(workload.NewInfo(log, wl))
	if cqImpl.workloads.active.GetByKey("earth/a") != nil {
		t.Fatal("PushOrUpdate added the workload back while it is inflight")
	}

	// Unknown ClusterQueue must be a no-op.
	manager.ForgetInflight("nonexistent-cq", "earth/a")

	manager.ForgetInflight("cq", "earth/a")
	cqImpl.PushOrUpdate(workload.NewInfo(log, wl))
	if cqImpl.workloads.active.GetByKey("earth/a") == nil {
		t.Fatal("PushOrUpdate did not add the workload back after ForgetInflight")
	}
}

// TestRequeueWorkloadWhileInflight covers RequeueWorkload's exits for a
// workload that changed while it was checked out.
func TestRequeueWorkloadWhileInflight(t *testing.T) {
	setup := func(t *testing.T) (context.Context, client.Client, *Manager, *Head) {
		t.Helper()
		wl := utiltestingapi.MakeWorkload("a", "earth").Queue("foo").Obj()
		cq := utiltestingapi.MakeClusterQueue("cq").Obj()
		lq := utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj()
		cq2 := utiltestingapi.MakeClusterQueue("cq2").Obj()
		lq2 := utiltestingapi.MakeLocalQueue("bar", "earth").ClusterQueue("cq2").Obj()
		cl := utiltesting.NewFakeClient(wl, lq, cq, lq2, cq2)
		manager := NewManagerForUnitTests(cl, nil, WithClock(testingclock.NewFakeClock(time.Now())))
		ctx, _ := utiltesting.ContextWithLog(t)
		for _, q := range []*kueue.LocalQueue{lq, lq2} {
			if err := manager.AddLocalQueue(ctx, q); err != nil {
				t.Fatalf("Failed adding queue: %v", err)
			}
		}
		for _, c := range []*kueue.ClusterQueue{cq, cq2} {
			if err := manager.AddClusterQueue(ctx, c); err != nil {
				t.Fatalf("Failed adding clusterQueue: %v", err)
			}
		}
		popped := popOneHead(t, manager, "cq")
		if popped == nil || workload.Key(popped.Obj) != "earth/a" {
			t.Fatalf("checked out %v, want earth/a", popped)
		}
		return ctx, cl, manager, popped
	}

	t.Run("deleted while inflight", func(t *testing.T) {
		ctx, cl, manager, popped := setup(t)
		if err := cl.Delete(ctx, popped.Obj); err != nil {
			t.Fatalf("Failed deleting workload: %v", err)
		}
		if manager.RequeueWorkload(ctx, &popped.Info, RequeueReasonGeneric, "") {
			t.Error("RequeueWorkload requeued a deleted workload")
		}
		if got := len(manager.getClusterQueue("cq").workloads.inflight); got != 0 {
			t.Errorf("inflight entries left after requeue of deleted workload: %d", got)
		}
	})

	t.Run("finished while inflight", func(t *testing.T) {
		ctx, cl, manager, popped := setup(t)
		if got := lqPendingActive(t, "earth", "foo"); got != 1 {
			t.Fatalf("LocalQueue active pending gauge after the pop = %v, want 1", got)
		}
		var w kueue.Workload
		if err := cl.Get(ctx, client.ObjectKeyFromObject(popped.Obj), &w); err != nil {
			t.Fatalf("Failed getting workload: %v", err)
		}
		w.Status.Conditions = append(w.Status.Conditions, metav1.Condition{
			Type:               kueue.WorkloadFinished,
			Status:             metav1.ConditionTrue,
			Reason:             "JobFinished",
			Message:            "by test",
			LastTransitionTime: metav1.NewTime(time.Now()),
		})
		if err := cl.Status().Update(ctx, &w); err != nil {
			t.Fatalf("Failed updating workload status: %v", err)
		}
		if manager.RequeueWorkload(ctx, &popped.Info, RequeueReasonGeneric, "") {
			t.Error("RequeueWorkload requeued a finished workload")
		}
		if got := len(manager.getClusterQueue("cq").workloads.inflight); got != 0 {
			t.Errorf("inflight entries left after requeue of finished workload: %d", got)
		}
		if _, ok := manager.workloadAssignedQueues["earth/a"]; !ok {
			t.Error("queue assignment dropped for a workload that still exists")
		}
		if got := lqPendingActive(t, "earth", "foo"); got != 0 {
			t.Errorf("LocalQueue active pending gauge = %v, want 0", got)
		}
	})

	t.Run("second pass queued while inflight", func(t *testing.T) {
		ctx, cl, manager, popped := setup(t)
		var w kueue.Workload
		if err := cl.Get(ctx, client.ObjectKeyFromObject(popped.Obj), &w); err != nil {
			t.Fatalf("Failed getting workload: %v", err)
		}
		// Ready checks with a pending topology request is what the second pass runs
		// on, and the quota reservation makes the workload inadmissible.
		w.Status.Admission = utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
				Obj()).
			Obj()
		w.Status.AdmissionChecks = []kueue.AdmissionCheckState{{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		}}
		apimeta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{
			Type:               kueue.WorkloadQuotaReserved,
			Status:             metav1.ConditionTrue,
			Reason:             "Reserved",
			Message:            "by test",
			LastTransitionTime: metav1.NewTime(time.Now()),
		})
		if err := cl.Status().Update(ctx, &w); err != nil {
			t.Fatalf("Failed updating workload status: %v", err)
		}
		if !manager.QueueSecondPassIfNeeded(ctx, &w, 0) {
			t.Fatalf("Workload was not queued for the second pass")
		}
		if manager.RequeueWorkload(ctx, &popped.Info, RequeueReasonGeneric, "") {
			t.Error("RequeueWorkload requeued a workload holding a quota reservation")
		}
		if got := len(manager.getClusterQueue("cq").workloads.inflight); got != 0 {
			t.Errorf("inflight entries left after requeue of an inadmissible workload: %d", got)
		}
		if !manager.secondPassQueue.prequeued.Has("earth/a") {
			t.Error("second pass request dropped by the requeue")
		}
	})

	t.Run("queue moved while inflight", func(t *testing.T) {
		ctx, cl, manager, popped := setup(t)
		var w kueue.Workload
		if err := cl.Get(ctx, client.ObjectKeyFromObject(popped.Obj), &w); err != nil {
			t.Fatalf("Failed getting workload: %v", err)
		}
		w.Spec.QueueName = "bar"
		if err := cl.Update(ctx, &w); err != nil {
			t.Fatalf("Failed updating workload: %v", err)
		}
		if !manager.RequeueWorkload(ctx, &popped.Info, RequeueReasonGeneric, "") {
			t.Error("RequeueWorkload did not requeue the workload into its new queue")
		}
		if got := len(manager.getClusterQueue("cq").workloads.inflight); got != 0 {
			t.Errorf("inflight entries left in the old ClusterQueue: %d", got)
		}
		// A generic requeue is non-immediate, so the workload lands in the new
		// ClusterQueue's inadmissible set until a cluster event revives it.
		if !manager.getClusterQueue("cq2").workloads.inadmissible.hasKey("earth/a") {
			t.Error("workload not present in the new ClusterQueue")
		}
		if got := manager.workloadAssignedQueues["earth/a"]; got != "earth/bar" {
			t.Errorf("queue assignment = %q, want %q", got, "earth/bar")
		}
	})

	statusUpdateCases := map[string]struct {
		initialOpenGate     bool
		mutateStatus        func(w *kueue.Workload, now time.Time)
		requeueReason       RequeueReason
		quotaReservedReason QuotaReservedReason
		wantActive          bool
	}{
		"preemption gate opened while inflight": {
			mutateStatus: func(w *kueue.Workload, now time.Time) {
				workload.OpenPreemptionGate(w, "gate", metav1.NewTime(now))
			},
			requeueReason:       RequeueReasonPreemptionGated,
			quotaReservedReason: QuotaReservedReason(kueue.PreemptionGated),
			wantActive:          true,
		},
		"preemption gate closed while inflight stays inadmissible": {
			initialOpenGate: true,
			mutateStatus: func(w *kueue.Workload, now time.Time) {
				workload.SetPreemptionGatePosition(w, "gate", kueue.PreemptionGatePositionClosed, metav1.NewTime(now))
			},
			requeueReason:       RequeueReasonNoFit,
			quotaReservedReason: QuotaReservedReason(kueue.WorkloadQuotaReservedReasonWaitingForQuota),
			wantActive:          false,
		},
		"reclaimable pods changed while inflight": {
			mutateStatus: func(w *kueue.Workload, _ time.Time) {
				w.Status.ReclaimablePods = []kueue.ReclaimablePod{{Name: kueue.DefaultPodSetName, Count: 1}}
			},
			requeueReason:       RequeueReasonNoFit,
			quotaReservedReason: QuotaReservedReason(kueue.WorkloadQuotaReservedReasonWaitingForQuota),
			wantActive:          true,
		},
		"requeue state changed while inflight": {
			mutateStatus: func(w *kueue.Workload, _ time.Time) {
				count := int32(1)
				w.Status.RequeueState = &kueue.RequeueState{Count: &count}
			},
			requeueReason:       RequeueReasonNoFit,
			quotaReservedReason: QuotaReservedReason(kueue.WorkloadQuotaReservedReasonWaitingForQuota),
			wantActive:          true,
		},
		"evicted condition changed while inflight": {
			mutateStatus: func(w *kueue.Workload, now time.Time) {
				apimeta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{
					Type:               kueue.WorkloadEvicted,
					Status:             metav1.ConditionFalse,
					Reason:             "Test",
					LastTransitionTime: metav1.NewTime(now),
				})
			},
			requeueReason:       RequeueReasonNoFit,
			quotaReservedReason: QuotaReservedReason(kueue.WorkloadQuotaReservedReasonWaitingForQuota),
			wantActive:          true,
		},
		"requeued condition changed while inflight": {
			mutateStatus: func(w *kueue.Workload, now time.Time) {
				apimeta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{
					Type:               kueue.WorkloadRequeued,
					Status:             metav1.ConditionTrue,
					Reason:             "Test",
					LastTransitionTime: metav1.NewTime(now),
				})
			},
			requeueReason:       RequeueReasonNoFit,
			quotaReservedReason: QuotaReservedReason(kueue.WorkloadQuotaReservedReasonWaitingForQuota),
			wantActive:          true,
		},
		"unchanged gated workload stays inadmissible": {
			requeueReason:       RequeueReasonPreemptionGated,
			quotaReservedReason: QuotaReservedReason(kueue.PreemptionGated),
			wantActive:          false,
		},
		"namespace mismatch stays inadmissible after preemption gate opens while inflight": {
			mutateStatus: func(w *kueue.Workload, now time.Time) {
				workload.OpenPreemptionGate(w, "gate", metav1.NewTime(now))
			},
			requeueReason:       RequeueReasonNamespaceMismatch,
			quotaReservedReason: QuotaReservedReason(kueue.WorkloadQuotaReservedReasonMisconfigured),
			wantActive:          false,
		},
	}
	for name, tc := range statusUpdateCases {
		t.Run(name, func(t *testing.T) {
			clk := testingclock.NewFakeClock(time.Now())
			wl := utiltestingapi.MakeWorkload("a", "earth").
				Queue("foo").
				PreemptionGates(kueue.PreemptionGate{Name: "gate"}).
				Obj()
			if tc.initialOpenGate {
				workload.OpenPreemptionGate(wl, "gate", metav1.NewTime(clk.Now()))
			}
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			lq := utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj()
			cl := utiltesting.NewFakeClient(wl, lq, cq)
			manager := NewManagerForUnitTests(cl, nil, WithClock(clk), WithPreemptionExpectations(preemptexpectations.New()))
			ctx, log := utiltesting.ContextWithLog(t)
			if err := manager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Failed adding queue: %v", err)
			}
			if err := manager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Failed adding clusterQueue: %v", err)
			}

			popped := popOneHead(t, manager, "cq")
			if popped == nil || workload.Key(popped.Obj) != "earth/a" {
				t.Fatalf("checked out %v, want earth/a", popped)
			}

			cqImpl := manager.getClusterQueue("cq")
			wantWl := wl
			if tc.mutateStatus != nil {
				// Simulate an admissibility-affecting status update while the
				// scheduler is evaluating the popped workload. PushOrUpdate skips
				// updates while inflight and relies on RequeueWorkload to re-activate it.
				var w kueue.Workload
				if err := cl.Get(ctx, client.ObjectKeyFromObject(popped.Obj), &w); err != nil {
					t.Fatalf("Failed getting workload: %v", err)
				}
				tc.mutateStatus(&w, clk.Now())
				if err := cl.Status().Update(ctx, &w); err != nil {
					t.Fatalf("Failed updating workload status: %v", err)
				}
				if err := manager.AddOrUpdateWorkload(ctx, log, &w); err != nil {
					t.Fatalf("Failed updating workload in queue manager: %v", err)
				}
				wantWl = &w
			}

			if !manager.RequeueWorkload(ctx, &popped.Info, tc.requeueReason, tc.quotaReservedReason) {
				t.Fatal("RequeueWorkload did not requeue the workload")
			}
			if tc.wantActive {
				if got := cqImpl.workloads.GetActive("earth/a"); got == nil {
					t.Error("workload with admissibility status change was not placed in active heap")
				} else if diff := gocmp.Diff(wantWl, got.Obj); diff != "" {
					t.Errorf("active workload mismatch (-want,+got):\n%s", diff)
				}
				if cqImpl.workloads.inadmissible.hasKey("earth/a") {
					t.Error("workload with admissibility status change was placed in inadmissible")
				}
			} else {
				if cqImpl.workloads.GetActive("earth/a") != nil {
					t.Error("workload was unexpectedly placed in active heap")
				}
				if got := cqImpl.workloads.GetInadmissible("earth/a"); got == nil {
					t.Error("workload was not placed in inadmissible")
				} else if diff := gocmp.Diff(wantWl, got.Obj, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("inadmissible workload mismatch (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

// TestDeleteLocalQueueReleasesInflight covers deleting a LocalQueue while one of
// its workloads is checked out. The checkout already took the workload out of
// the LocalQueue, so only the deletion itself can end it; otherwise the
// ClusterQueue would refuse the workload once it is added back.
func TestDeleteLocalQueueReleasesInflight(t *testing.T) {
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	lq := utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj()
	wl := utiltestingapi.MakeWorkload("a", "earth").Queue("foo").Obj()
	kClient := utiltesting.NewFakeClient(wl, lq, cq)
	manager := NewManagerForUnitTests(kClient, nil)
	ctx, log := utiltesting.ContextWithLog(t)
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Failed adding queue: %v", err)
	}
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding clusterQueue: %v", err)
	}

	popped := popOneHead(t, manager, "cq")
	if popped == nil || workload.Key(popped.Obj) != "earth/a" {
		t.Fatalf("checked out %v, want earth/a", popped)
	}

	manager.DeleteLocalQueue(log, lq)

	// The LocalQueue is recreated and the still-existing workload re-added.
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Failed re-adding queue: %v", err)
	}
	if manager.getClusterQueue("cq").workloads.active.GetByKey("earth/a") == nil {
		t.Fatal("Workload was not re-added to the heap; the LocalQueue deletion left a stale inflight claim")
	}
}

// TestPopFromSkipsInactiveClusterQueue verifies that a mid-cycle pop and its
// HasQueuedWorkloads probe honor the ClusterQueue status. The snapshot's set of
// inactive ClusterQueues is frozen at the start of the cycle, so without this
// check the scheduler could admit into a ClusterQueue that became inactive while
// the cycle was running.
func TestPopFromSkipsInactiveClusterQueue(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	// fakeStatusChecker reports only names containing "active-" as active.
	for _, cqName := range []kueue.ClusterQueueReference{"stopped-cq", "active-cq"} {
		t.Run(string(cqName), func(t *testing.T) {
			cq := utiltestingapi.MakeClusterQueue(string(cqName)).Obj()
			lq := utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue(string(cqName)).Obj()
			wl := utiltestingapi.MakeWorkload("a", "earth").Queue("foo").Obj()
			manager := NewManagerForUnitTests(utiltesting.NewFakeClient(wl, lq, cq), &fakeStatusChecker{})
			if err := manager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Failed adding clusterQueue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Failed adding queue: %v", err)
			}

			wantPopped := cqName == "active-cq"
			if got := manager.HasQueuedWorkloads(cqName); got != wantPopped {
				t.Errorf("HasQueuedWorkloads returned %t, want %t", got, wantPopped)
			}
			popped := manager.PopFrom(cqName)
			if (popped != nil) != wantPopped {
				t.Errorf("PopFrom returned %v, want popped=%v", popped, wantPopped)
			}
		})
	}
}

// TestPopFromDoesNotAdvancePopCycle verifies that PopFrom takes the mid-cycle
// pop path. Popping through the regular path would declare the running attempt
// over and consume its pending "requeue the inadmissible workloads" signal.
func TestPopFromDoesNotAdvancePopCycle(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	cq := utiltestingapi.MakeClusterQueue("cq").Obj()
	lq := utiltestingapi.MakeLocalQueue("foo", "earth").ClusterQueue("cq").Obj()
	wl := utiltestingapi.MakeWorkload("a", "earth").Queue("foo").Obj()
	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(wl, lq, cq), nil)
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding clusterQueue: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Failed adding queue: %v", err)
	}

	if popped := manager.PopFrom("cq"); popped == nil || workload.Key(popped.Obj) != "earth/a" {
		t.Fatalf("PopFrom returned %v, want earth/a", popped)
	}
	if got := manager.getClusterQueue("cq").popCycle; got != 0 {
		t.Errorf("PopFrom advanced popCycle to %d, want 0", got)
	}
}

// TestAddOrUpdateWorkloadCarriesFlavorScanStateMultiInflight covers the
// FlavorScanState carry-over with several inflight workloads, as during a
// refill cycle: the carry must come from the updated workload's own record.
func TestAddOrUpdateWorkloadCarriesFlavorScanStateMultiInflight(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)

	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil,
		WithPreemptionExpectations(preemptexpectations.New()))
	if err := manager.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
		t.Fatalf("Adding ClusterQueue: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("lq", "").ClusterQueue("cq").Obj()); err != nil {
		t.Fatalf("Adding LocalQueue: %v", err)
	}

	wlA := utiltestingapi.MakeWorkload("wl-a", "").Queue("lq").Obj()
	wlB := utiltestingapi.MakeWorkload("wl-b", "").Queue("lq").Creation(time.Now().Add(time.Second)).Obj()
	cqImpl := manager.hm.ClusterQueue("cq")
	recorded := make(map[workload.Reference]*workload.FlavorScanState)
	for i, wl := range []*kueue.Workload{wlA, wlB} {
		if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
			t.Fatalf("Adding Workload: %v", err)
		}
		tracked := cqImpl.trackedInfo(workload.Key(wl))
		if tracked == nil {
			t.Fatalf("Workload %s is not tracked after being added", wl.Name)
		}
		// Distinct cycles tell the two records apart in the assertion.
		tracked.FlavorScanState = &workload.FlavorScanState{
			TriedFlavors: []map[corev1.ResourceName]sets.Set[kueue.ResourceFlavorReference]{
				{corev1.ResourceCPU: sets.New[kueue.ResourceFlavorReference]("flavor-0", "flavor-1")},
			},
			AllocatableResourceGeneration: 3,
			SchedulingCycle:               int64(7 + i),
			SchedulingHash:                tracked.SchedulingHash,
		}
		recorded[workload.Key(wl)] = tracked.FlavorScanState
	}
	for range 2 {
		if cqImpl.Pop() == nil {
			t.Fatal("Popping a Workload returned nothing")
		}
	}

	updated := wlB.DeepCopy()
	updated.Labels = map[string]string{"updated": "true"}
	if err := manager.AddOrUpdateWorkload(ctx, log, updated); err != nil {
		t.Fatalf("Updating Workload: %v", err)
	}

	// The inflight update reaches the LocalQueue copy only.
	got := manager.localQueues[queue.KeyFromWorkload(updated)].items[workload.Key(updated)]
	if got == nil {
		t.Fatal("Workload is not tracked after the update")
	}
	if diff := gocmp.Diff(recorded[workload.Key(wlB)], got.FlavorScanState); diff != "" {
		t.Errorf("FlavorScanState after the update (-want,+got):\n%s", diff)
	}
}

func TestSubLocalQueueAfsPenaltyRebuildsHeap(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ctx, log := utiltesting.ContextWithLog(t)
	afsConfig := &configapi.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
		UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
	}

	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(), nil,
		WithAdmissionFairSharing(afsConfig),
		WithPreemptionExpectations(preemptexpectations.New()))
	cq := utiltestingapi.MakeClusterQueue("cq").
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
		Obj()
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Adding ClusterQueue: %v", err)
	}
	lqA := utiltestingapi.MakeLocalQueue("lq-a", "ns").ClusterQueue("cq").Obj()
	lqB := utiltestingapi.MakeLocalQueue("lq-b", "ns").ClusterQueue("cq").Obj()
	if err := manager.AddLocalQueue(ctx, lqA); err != nil {
		t.Fatalf("Adding lq-a: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lqB); err != nil {
		t.Fatalf("Adding lq-b: %v", err)
	}

	lqAKey := queue.Key(lqA)
	const wlKey queueafs.WorkloadReference = "ns/wl-assumed"

	// Fast-path no-op when no penalty record exists.
	if removed := manager.SubLocalQueueAfsPenalty(log, lqAKey, wlKey); removed != nil {
		t.Fatalf("SubLocalQueueAfsPenalty() on missing record = %v, want nil", removed)
	}

	// Push a non-zero penalty on lq-a before adding pending workloads so wl-b sits at
	// the root of the active heap.
	penalty := queueafs.UsageFromResourceList(corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("4"),
	})
	manager.AfsUsageLedger.PushPenalty(lqAKey, wlKey, penalty, now)

	wlA := utiltestingapi.MakeWorkload("wl-a", "ns").Queue("lq-a").Priority(100).Creation(now).UID("uid-a").Obj()
	wlB := utiltestingapi.MakeWorkload("wl-b", "ns").Queue("lq-b").Priority(0).Creation(now.Add(time.Second)).UID("uid-b").Obj()
	if err := manager.AddOrUpdateWorkload(ctx, log, wlB); err != nil {
		t.Fatalf("Adding wl-b: %v", err)
	}
	if err := manager.AddOrUpdateWorkload(ctx, log, wlA); err != nil {
		t.Fatalf("Adding wl-a: %v", err)
	}

	// Dropping the penalty must rebuild the active heap so higher-priority wl-a
	// becomes the head even though HasPendingPenalty is now false.
	removed := manager.SubLocalQueueAfsPenalty(log, lqAKey, wlKey)
	if removed.IsZero() {
		t.Fatalf("SubLocalQueueAfsPenalty() removed zero usage, want non-zero")
	}
	if manager.AfsUsageLedger.HasPendingPenalty(lqAKey) {
		t.Fatalf("expected no pending penalty after SubLocalQueueAfsPenalty")
	}

	heads := manager.Heads(ctx)
	if len(heads) != 1 {
		t.Fatalf("got %d heads, want 1", len(heads))
	}
	if got, want := workload.Key(heads[0].Obj), workload.Key(wlA); got != want {
		t.Errorf("Heads() popped %q after SubLocalQueueAfsPenalty, want %q", got, want)
	}
}

func TestAfsBurstPendingPenaltiesMaintainPopOrder(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ctx, log := utiltesting.ContextWithLog(t)
	afsConfig := &configapi.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
		UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
	}

	wlA := utiltestingapi.MakeWorkload("wl-a", "ns").Queue("lq-a").Priority(100).Creation(now).UID("uid-a").Obj()
	wlB := utiltestingapi.MakeWorkload("wl-b", "ns").Queue("lq-b").Priority(0).Creation(now.Add(time.Second)).UID("uid-b").Obj()

	manager := NewManagerForUnitTests(utiltesting.NewFakeClient(wlA, wlB), nil,
		WithAdmissionFairSharing(afsConfig),
		WithPreemptionExpectations(preemptexpectations.New()))
	cq := utiltestingapi.MakeClusterQueue("cq").
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
		Obj()
	if err := manager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Adding ClusterQueue: %v", err)
	}
	lqA := utiltestingapi.MakeLocalQueue("lq-a", "ns").ClusterQueue("cq").Obj()
	lqB := utiltestingapi.MakeLocalQueue("lq-b", "ns").ClusterQueue("cq").Obj()
	if err := manager.AddLocalQueue(ctx, lqA); err != nil {
		t.Fatalf("Adding lq-a: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, lqB); err != nil {
		t.Fatalf("Adding lq-b: %v", err)
	}

	lqAKey := queue.Key(lqA)
	const (
		wl1Key queueafs.WorkloadReference = "ns/wl-assumed-1"
		wl2Key queueafs.WorkloadReference = "ns/wl-assumed-2"
	)
	twoCPU := queueafs.UsageFromResourceList(corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("2"),
	})
	manager.AfsUsageLedger.PushPenalty(lqAKey, wl1Key, twoCPU, now)
	manager.AfsUsageLedger.PushPenalty(lqAKey, wl2Key, twoCPU, now)

	// Enqueue pending workloads while lq-a has 4 CPU pending penalty so wl-b sits
	// at the active heap root.
	if err := manager.AddOrUpdateWorkload(ctx, log, wlB); err != nil {
		t.Fatalf("Adding wl-b: %v", err)
	}
	if err := manager.AddOrUpdateWorkload(ctx, log, wlA); err != nil {
		t.Fatalf("Adding wl-a: %v", err)
	}

	// Drop only wl1Key: wl2Key is still pending so lq-a still has non-zero usage
	// (2 CPU > 0 CPU) and Heads() must still pop wl-b via hasPendingPenalties().
	if removed := manager.SubLocalQueueAfsPenalty(log, lqAKey, wl1Key); removed.IsZero() {
		t.Fatalf("SubLocalQueueAfsPenalty(wl1) removed zero usage, want non-zero")
	}
	if !manager.AfsUsageLedger.HasPendingPenalty(lqAKey) {
		t.Fatalf("expected wl2 penalty to remain pending")
	}
	// Re-enqueue wlB into the active heap (clearing inflight) so both candidates
	// remain active while wl2Key is still pending, putting wlB back at the root.
	heads := manager.Heads(ctx)
	if len(heads) != 1 || workload.Key(heads[0].Obj) != workload.Key(wlB) {
		t.Fatalf("Heads() with remaining penalty = %v, want %q", heads, workload.Key(wlB))
	}
	if !manager.RequeueWorkload(ctx, &heads[0].Info, RequeueReasonFailedAfterNomination, "") {
		t.Fatalf("RequeueWorkload(wl-b) returned false, want true")
	}
	wantActive := map[kueue.ClusterQueueReference][]workload.Reference{
		"cq": {workload.Key(wlA), workload.Key(wlB)},
	}
	if diff := gocmp.Diff(wantActive, manager.Dump(), cmpDump...); diff != "" {
		t.Fatalf("Unexpected active workloads before dropping last penalty (-want,+got):\n%s", diff)
	}

	// Dropping the last penalty (wl2Key) clears HasPendingPenalty and must rebuild
	// the active heap so higher-priority wl-a is popped next.
	if removed := manager.SubLocalQueueAfsPenalty(log, lqAKey, wl2Key); removed.IsZero() {
		t.Fatalf("SubLocalQueueAfsPenalty(wl2) removed zero usage, want non-zero")
	}
	if manager.AfsUsageLedger.HasPendingPenalty(lqAKey) {
		t.Fatalf("expected no pending penalty after dropping wl2")
	}
	heads = manager.Heads(ctx)
	if len(heads) != 1 || workload.Key(heads[0].Obj) != workload.Key(wlA) {
		t.Fatalf("Heads() after dropping last penalty = %v, want %q", heads, workload.Key(wlA))
	}
}
