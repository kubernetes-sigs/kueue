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
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	kueuemetrics "sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func totalCPURequest(wInfo *workload.Info) resources.Amount {
	var result resources.Amount
	for _, ps := range wInfo.TotalRequests {
		result = result.Add(ps.Requests.ResourceValue(corev1.ResourceCPU))
	}
	return result
}

func TestSchedulingHashCounts(t *testing.T) {
	now := time.Now()
	tests := map[string]struct {
		activeHashes       []workload.EquivalenceHash
		inadmissibleHashes []workload.EquivalenceHash
		inflightHash       workload.EquivalenceHash
		hasInflight        bool
		wantActive         int
		wantInadmissible   int
		wantUnion          int
	}{
		"reference counts and bucket overlap": {
			activeHashes:       []workload.EquivalenceHash{"hash-a", "hash-a"},
			inadmissibleHashes: []workload.EquivalenceHash{"hash-a", "hash-b"},
			wantActive:         1,
			wantInadmissible:   2,
			wantUnion:          2,
		},
		"invalid hashes are ignored": {
			activeHashes:       []workload.EquivalenceHash{"", workload.SchedulingHashUnknown},
			inadmissibleHashes: []workload.EquivalenceHash{"", workload.SchedulingHashUnknown},
			hasInflight:        true,
			inflightHash:       workload.SchedulingHashUnknown,
		},
		"unique inflight hash": {
			hasInflight:  true,
			inflightHash: "hash-a",
			wantActive:   1,
			wantUnion:    1,
		},
		"inflight hash shared with active": {
			activeHashes: []workload.EquivalenceHash{"hash-a"},
			hasInflight:  true,
			inflightHash: "hash-a",
			wantActive:   1,
			wantUnion:    1,
		},
		"inflight hash shared with inadmissible": {
			inadmissibleHashes: []workload.EquivalenceHash{"hash-a"},
			hasInflight:        true,
			inflightHash:       "hash-a",
			wantActive:         1,
			wantInadmissible:   1,
			wantUnion:          1,
		},
		"inflight hash distinct from both buckets": {
			activeHashes:       []workload.EquivalenceHash{"hash-a"},
			inadmissibleHashes: []workload.EquivalenceHash{"hash-b"},
			hasInflight:        true,
			inflightHash:       "hash-c",
			wantActive:         2,
			wantInadmissible:   1,
			wantUnion:          3,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			counts := newSchedulingHashCounts()
			activeInfos := make([]*workload.Info, 0, len(tc.activeHashes))
			for i, hash := range tc.activeHashes {
				info := workload.NewInfo(log, utiltestingapi.MakeWorkload(fmt.Sprintf("active-%d", i), defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				info.SchedulingHash = hash
				activeInfos = append(activeInfos, info)
				counts.addActive(info)
			}
			inadmissibleInfos := make([]*workload.Info, 0, len(tc.inadmissibleHashes))
			for i, hash := range tc.inadmissibleHashes {
				info := workload.NewInfo(log, utiltestingapi.MakeWorkload(fmt.Sprintf("inadmissible-%d", i), defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				info.SchedulingHash = hash
				inadmissibleInfos = append(inadmissibleInfos, info)
				counts.addInadmissible(info)
			}

			if tc.hasInflight {
				// Mirror the Pop flow: the inflight workload leaves the
				// active bucket and its hash is recorded as inflight.
				inflight := workload.NewInfo(log, utiltestingapi.MakeWorkload("inflight", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				inflight.SchedulingHash = tc.inflightHash
				counts.addActive(inflight)
				counts.moveActiveToInflight(inflight)
			}

			gotActive, gotInadmissible := counts.pendingLens()
			if gotActive != tc.wantActive {
				t.Errorf("pendingLens() active = %d, want %d", gotActive, tc.wantActive)
			}
			if gotInadmissible != tc.wantInadmissible {
				t.Errorf("pendingLens() inadmissible = %d, want %d", gotInadmissible, tc.wantInadmissible)
			}
			if got := counts.pendingUnionLen(); got != tc.wantUnion {
				t.Errorf("pendingUnionLen() = %d, want %d", got, tc.wantUnion)
			}

			for _, info := range activeInfos {
				counts.removeActive(info)
			}
			for _, info := range inadmissibleInfos {
				counts.removeInadmissible(info)
			}
			if len(counts.active) != 0 || len(counts.inadmissible) != 0 {
				t.Errorf("counts after removals = active:%v inadmissible:%v, want empty", counts.active, counts.inadmissible)
			}
		})
	}
}

func TestPendingSchedulingHashes(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	cq := newClusterQueueImpl(ctx, nil, defaultOrdering, testingclock.NewFakeClock(now))

	activeA := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-a", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	activeA.SchedulingHash = "hash-a"
	cq.PushOrUpdate(activeA)
	activeB := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-b", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	activeB.SchedulingHash = "hash-b"
	cq.PushOrUpdate(activeB)
	activeUnknown := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-unknown", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	activeUnknown.SchedulingHash = workload.SchedulingHashUnknown
	cq.PushOrUpdate(activeUnknown)
	activeEmpty := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-empty", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	activeEmpty.SchedulingHash = ""
	cq.PushOrUpdate(activeEmpty)

	if popped := cq.Pop(); popped == nil {
		t.Fatal("expected one workload to be inflight")
	}

	inadmissibleDuplicate := workload.NewInfo(log, utiltestingapi.MakeWorkload("inadmissible-b", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	inadmissibleDuplicate.SchedulingHash = "hash-b"
	cq.workloads.InsertInadmissible(workloadKey(inadmissibleDuplicate), inadmissibleDuplicate)
	inadmissibleC := workload.NewInfo(log, utiltestingapi.MakeWorkload("inadmissible-c", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	inadmissibleC.SchedulingHash = "hash-c"
	cq.workloads.InsertInadmissible(workloadKey(inadmissibleC), inadmissibleC)
	inadmissibleUnknown := workload.NewInfo(log, utiltestingapi.MakeWorkload("inadmissible-unknown", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	inadmissibleUnknown.SchedulingHash = workload.SchedulingHashUnknown
	cq.workloads.InsertInadmissible(workloadKey(inadmissibleUnknown), inadmissibleUnknown)

	active, inadmissible := cq.PendingSchedulingHashes()
	if active != 2 || inadmissible != 2 {
		t.Errorf("PendingSchedulingHashes() active=%d inadmissible=%d, want active=2 inadmissible=2", active, inadmissible)
	}
}

func TestPendingSchedulingHashesFeatureGateDisabled(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.SchedulingEquivalenceHashing, false)

	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	cq := newClusterQueueImpl(ctx, nil, defaultOrdering, testingclock.NewFakeClock(now))
	// With the gate disabled, NewInfo computes SchedulingHashUnknown, so the
	// hash is never recorded and the counts stay empty without any explicit
	// gate check in the read path.
	cq.PushOrUpdate(workload.NewInfo(log, utiltestingapi.MakeWorkload("active", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj()))

	active, inadmissible := cq.PendingSchedulingHashes()
	if active != 0 || inadmissible != 0 {
		t.Errorf("PendingSchedulingHashes() active=%d inadmissible=%d, want active=0 inadmissible=0", active, inadmissible)
	}
	active, inadmissible = cq.pendingSchedulingHashesForInactiveClusterQueue()
	if active != 0 || inadmissible != 0 {
		t.Errorf("pendingSchedulingHashesForInactiveClusterQueue() active=%d inadmissible=%d, want active=0 inadmissible=0", active, inadmissible)
	}
}

func TestPendingSchedulingHashesTracksMutations(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	tests := map[string]struct {
		mutate                 func(t *testing.T, log logr.Logger, cq *ClusterQueue)
		wantActiveCounts       map[workload.EquivalenceHash]int
		wantInadmissibleCounts map[workload.EquivalenceHash]int
		wantActive             int
		wantInadmissible       int
		wantUnion              int
	}{
		"updates active hash counts when heap workload hash changes": {
			mutate: func(t *testing.T, log logr.Logger, cq *ClusterQueue) {
				activeOldHash := workload.NewInfo(log, utiltestingapi.MakeWorkload("active", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				activeOldHash.SchedulingHash = "old-hash"
				cq.PushOrUpdate(activeOldHash)
				activeNewHash := workload.NewInfo(log, utiltestingapi.MakeWorkload("active", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				activeNewHash.SchedulingHash = "new-hash"
				cq.PushOrUpdate(activeNewHash)
			},
			wantActiveCounts: map[workload.EquivalenceHash]int{"new-hash": 1},
			wantActive:       1,
			wantUnion:        1,
		},
		"updates inadmissible hash counts when workload hash changes in place": {
			mutate: func(t *testing.T, log logr.Logger, cq *ClusterQueue) {
				oldInfo := workload.NewInfo(log, utiltestingapi.MakeWorkload("inadmissible", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				oldInfo.SchedulingHash = "old-hash"
				cq.workloads.InsertInadmissible(workloadKey(oldInfo), oldInfo)
				inadmissibleNewHash := workload.NewInfo(log, utiltestingapi.MakeWorkload("inadmissible", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				inadmissibleNewHash.SchedulingHash = "new-hash"
				cq.PushOrUpdate(inadmissibleNewHash)
			},
			wantInadmissibleCounts: map[workload.EquivalenceHash]int{"new-hash": 1},
			wantInadmissible:       1,
			wantUnion:              1,
		},
		"deletes hashes after the last workload leaves": {
			mutate: func(t *testing.T, log logr.Logger, cq *ClusterQueue) {
				activeA := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-a", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				activeA.SchedulingHash = "shared-hash"
				cq.PushOrUpdate(activeA)
				activeB := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-b", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				activeB.SchedulingHash = "shared-hash"
				cq.PushOrUpdate(activeB)
				activeC := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-c", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				activeC.SchedulingHash = "other-hash"
				cq.PushOrUpdate(activeC)
				cq.Delete(log, "default/active-a")
				if got := cq.workloads.schedulingHashes.active["shared-hash"]; got != 1 {
					t.Fatalf("shared-hash count after first delete = %d, want 1", got)
				}
				cq.Delete(log, "default/active-b")
			},
			wantActiveCounts: map[workload.EquivalenceHash]int{"other-hash": 1},
			wantActive:       1,
			wantUnion:        1,
		},
		"moves hash counts when equivalent workloads bulk move to inadmissible": {
			mutate: func(t *testing.T, log logr.Logger, cq *ClusterQueue) {
				cq.queueingStrategy = kueue.BestEffortFIFO
				activeA := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-a", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				activeA.SchedulingHash = "blocked-hash"
				cq.PushOrUpdate(activeA)
				activeB := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-b", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				activeB.SchedulingHash = "blocked-hash"
				cq.PushOrUpdate(activeB)
				activeC := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-c", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				activeC.SchedulingHash = "other-hash"
				cq.PushOrUpdate(activeC)
				if moved := cq.handleInadmissibleHash("blocked-hash", "dummy-reason"); moved != 2 {
					t.Fatalf("handleInadmissibleHash() moved = %d, want 2", moved)
				}
			},
			wantActiveCounts:       map[workload.EquivalenceHash]int{"other-hash": 1},
			wantInadmissibleCounts: map[workload.EquivalenceHash]int{"blocked-hash": 2},
			wantActive:             1,
			wantInadmissible:       1,
			wantUnion:              2,
		},
		"counts inflight hash shared with an inadmissible workload once in the union": {
			mutate: func(t *testing.T, log logr.Logger, cq *ClusterQueue) {
				poppedWorkload := workload.NewInfo(log, utiltestingapi.MakeWorkload("popped", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				poppedWorkload.SchedulingHash = "shared-hash"
				cq.PushOrUpdate(poppedWorkload)
				if popped := cq.Pop(); popped == nil {
					t.Fatal("expected one workload to be inflight")
				}
				inadmissibleWl := workload.NewInfo(log, utiltestingapi.MakeWorkload("inadmissible", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				inadmissibleWl.SchedulingHash = "shared-hash"
				cq.workloads.InsertInadmissible(workloadKey(inadmissibleWl), inadmissibleWl)
			},
			wantInadmissibleCounts: map[workload.EquivalenceHash]int{"shared-hash": 1},
			wantActive:             1,
			wantInadmissible:       1,
			wantUnion:              1,
		},
		"clears inflight hash when admitted workload is deleted": {
			mutate: func(t *testing.T, log logr.Logger, cq *ClusterQueue) {
				onlyWorkload := workload.NewInfo(log, utiltestingapi.MakeWorkload("only", defaultNamespace).
					Creation(now).
					Request(corev1.ResourceCPU, "1").
					Obj())
				onlyWorkload.SchedulingHash = "hash-a"
				cq.PushOrUpdate(onlyWorkload)
				popped := cq.Pop()
				if popped == nil {
					t.Fatal("expected one workload to be inflight")
				}
				cq.Delete(log, workloadKey(popped))
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cq := newClusterQueueImpl(ctx, nil, defaultOrdering, testingclock.NewFakeClock(now))
			tc.mutate(t, log, cq)

			if diff := cmp.Diff(tc.wantActiveCounts, cq.workloads.schedulingHashes.active, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("active hash counts (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantInadmissibleCounts, cq.workloads.schedulingHashes.inadmissible, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("inadmissible hash counts (-want,+got):\n%s", diff)
			}
			active, inadmissible := cq.PendingSchedulingHashes()
			if active != tc.wantActive || inadmissible != tc.wantInadmissible {
				t.Errorf("PendingSchedulingHashes() active=%d inadmissible=%d, want active=%d inadmissible=%d", active, inadmissible, tc.wantActive, tc.wantInadmissible)
			}
			active, inadmissible = cq.pendingSchedulingHashesForInactiveClusterQueue()
			if active != 0 || inadmissible != tc.wantUnion {
				t.Errorf("pendingSchedulingHashesForInactiveClusterQueue() active=%d inadmissible=%d, want active=0 inadmissible=%d", active, inadmissible, tc.wantUnion)
			}
		})
	}
}

func TestReportCQPendingSchedulingHashesInactiveClusterQueue(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	cq := newClusterQueueImpl(ctx, nil, defaultOrdering, testingclock.NewFakeClock(now))
	cq.name = "stopped-cq"

	activeShared := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-shared", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	activeShared.SchedulingHash = "shared-hash"
	cq.PushOrUpdate(activeShared)
	if popped := cq.Pop(); popped == nil {
		t.Fatal("expected one workload to be inflight")
	}
	activeOnly := workload.NewInfo(log, utiltestingapi.MakeWorkload("active-only", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	activeOnly.SchedulingHash = "active-hash"
	cq.PushOrUpdate(activeOnly)
	inadmissibleShared := workload.NewInfo(log, utiltestingapi.MakeWorkload("inadmissible-shared", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	inadmissibleShared.SchedulingHash = "shared-hash"
	cq.workloads.InsertInadmissible(workloadKey(inadmissibleShared), inadmissibleShared)
	inadmissibleOnly := workload.NewInfo(log, utiltestingapi.MakeWorkload("inadmissible-only", defaultNamespace).
		Creation(now).
		Request(corev1.ResourceCPU, "1").
		Obj())
	inadmissibleOnly.SchedulingHash = "inadmissible-hash"
	cq.workloads.InsertInadmissible(workloadKey(inadmissibleOnly), inadmissibleOnly)

	m := NewManagerForUnitTests(nil, &fakeStatusChecker{}, WithCustomLabels(kueuemetrics.NewCustomLabels(nil)))
	kueuemetrics.ClearClusterQueueMetrics(cq.name)
	t.Cleanup(func() {
		kueuemetrics.ClearClusterQueueMetrics(cq.name)
	})

	reportCQPendingWorkloads(m, cq)

	gotActive := promtestutil.ToFloat64(kueuemetrics.PendingSchedulingHashes.WithLabelValues(string(cq.name), kueuemetrics.PendingStatusActive, roletracker.RoleStandalone))
	if gotActive != 0 {
		t.Fatalf("PendingSchedulingHashes active = %v, want 0", gotActive)
	}
	gotInadmissible := promtestutil.ToFloat64(kueuemetrics.PendingSchedulingHashes.WithLabelValues(string(cq.name), kueuemetrics.PendingStatusInadmissible, roletracker.RoleStandalone))
	if gotInadmissible != 3 {
		t.Fatalf("PendingSchedulingHashes inadmissible = %v, want 3", gotInadmissible)
	}
}

// TestSchedulingHashCountsInadmissibleTransitions verifies that hash counts
// follow the single-bucket invariant: an AddFromLocalQueue resync must not
// double-track a workload already stored as inadmissible, and later
// transitions operate on the stored inadmissible copy.
func TestSchedulingHashCountsInadmissibleTransitions(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	tests := map[string]struct {
		transition             func(t *testing.T, cq *ClusterQueue, storedInfo, resyncInfo *workload.Info)
		wantActive             int
		wantInadmissible       int
		wantActiveCounts       map[workload.EquivalenceHash]int
		wantInadmissibleCounts map[workload.EquivalenceHash]int
		wantCPU                bool
	}{
		"queue inadmissible workloads": {
			transition: func(t *testing.T, cq *ClusterQueue, _, _ *workload.Info) {
				cq.namespaceSelector = labels.Everything()
				if moved := queueInadmissibleWorkloads(ctx, cq, utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))); moved != 1 {
					t.Fatalf("queueInadmissibleWorkloads() = %d, want 1", moved)
				}
			},
			wantActive:       1,
			wantActiveCounts: map[workload.EquivalenceHash]int{"stored-hash": 1},
			wantCPU:          true,
		},
		"delete": {
			transition: func(t *testing.T, cq *ClusterQueue, storedInfo, _ *workload.Info) {
				cq.Delete(log, workloadKey(storedInfo))
			},
		},
		"immediate requeue": {
			transition: func(t *testing.T, cq *ClusterQueue, _, resyncInfo *workload.Info) {
				// The stored inadmissible copy moves to the heap, not the requeued one.
				if pushed := cq.requeueIfNotPresent(log, resyncInfo, true, RequeueReasonGeneric, ""); !pushed {
					t.Fatal("requeueIfNotPresent() = false, want true")
				}
			},
			wantActive:       1,
			wantActiveCounts: map[workload.EquivalenceHash]int{"stored-hash": 1},
			wantCPU:          true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			cq := newClusterQueueImpl(ctx, nil, defaultOrdering, testingclock.NewFakeClock(now))
			storedInfo := workload.NewInfo(log, utiltestingapi.MakeWorkload("workload", defaultNamespace).
				Creation(now).
				Request(corev1.ResourceCPU, "1").
				Obj())
			storedInfo.SchedulingHash = "stored-hash"
			resyncInfo := workload.NewInfo(log, utiltestingapi.MakeWorkload("workload", defaultNamespace).
				Creation(now).
				Request(corev1.ResourceCPU, "2").
				Obj())
			resyncInfo.SchedulingHash = "resync-hash"
			cq.workloads.InsertInadmissible(workloadKey(storedInfo), storedInfo)
			lq := &LocalQueue{items: map[workload.Reference]*workload.Info{
				workloadKey(resyncInfo): resyncInfo,
			}}
			if added := cq.AddFromLocalQueue(lq, nil, kueuemetrics.NewCustomLabels(nil)); added {
				t.Fatal("AddFromLocalQueue() = true, want false for a workload already tracked as inadmissible")
			}
			if diff := cmp.Diff(map[workload.EquivalenceHash]int{"stored-hash": 1}, cq.workloads.schedulingHashes.inadmissible); diff != "" {
				t.Fatalf("inadmissible hash counts after resync (-want,+got):\n%s", diff)
			}

			tc.transition(t, cq, storedInfo, resyncInfo)

			active, inadmissible := cq.Pending()
			if active != tc.wantActive || inadmissible != tc.wantInadmissible {
				t.Errorf("Pending() active=%d inadmissible=%d, want active=%d inadmissible=%d", active, inadmissible, tc.wantActive, tc.wantInadmissible)
			}
			if diff := cmp.Diff(tc.wantActiveCounts, cq.workloads.schedulingHashes.active, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("active hash counts (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantInadmissibleCounts, cq.workloads.schedulingHashes.inadmissible, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("inadmissible hash counts (-want,+got):\n%s", diff)
			}
			active, inadmissible = cq.PendingSchedulingHashes()
			if active != tc.wantActive || inadmissible != tc.wantInadmissible {
				t.Errorf("PendingSchedulingHashes() active=%d inadmissible=%d, want active=%d inadmissible=%d", active, inadmissible, tc.wantActive, tc.wantInadmissible)
			}
			wantCPU := resources.Amount{}
			if tc.wantCPU {
				wantCPU = totalCPURequest(storedInfo)
			}
			if gotCPU := cq.pendingResources()[corev1.ResourceCPU]; !gotCPU.Equal(wantCPU) {
				t.Errorf("pending CPU = %s, want %s", gotCPU, wantCPU)
			}
		})
	}
}

// TestSchedulingHashCountsMultiInflight covers a ClusterQueue with several
// workloads checked out at once, as during fair sharing refill: a shared hash
// stays pending until its last holder comes back, and is not counted twice when
// it is also on the heap.
func TestSchedulingHashCountsMultiInflight(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	popped := func(counts *schedulingHashCounts, name string, hash workload.EquivalenceHash) *workload.Info {
		info := workload.NewInfo(log, utiltestingapi.MakeWorkload(name, defaultNamespace).
			Creation(now).
			Request(corev1.ResourceCPU, "1").
			Obj())
		info.SchedulingHash = hash
		counts.addActive(info)
		counts.moveActiveToInflight(info)
		return info
	}
	assertActive := func(t *testing.T, counts *schedulingHashCounts, step string, want int) {
		t.Helper()
		if got, _ := counts.pendingLens(); got != want {
			t.Errorf("%s: pendingLens() active = %d, want %d", step, got, want)
		}
		if got := counts.pendingUnionLen(); got != want {
			t.Errorf("%s: pendingUnionLen() = %d, want %d", step, got, want)
		}
	}

	t.Run("a shared hash is released one holder at a time", func(t *testing.T) {
		counts := newSchedulingHashCounts()
		first := popped(counts, "first", "hash-a")
		second := popped(counts, "second", "hash-a")
		third := popped(counts, "third", "hash-b")

		assertActive(t, counts, "all inflight", 2)

		// hash-a is still held by the second workload.
		counts.removeInflight(first)
		assertActive(t, counts, "one hash-a holder released", 2)

		counts.removeInflight(second)
		assertActive(t, counts, "hash-a fully released", 1)

		counts.removeInflight(third)
		assertActive(t, counts, "all released", 0)
		if len(counts.inflight) != 0 {
			t.Errorf("inflight counts after all removals = %v, want empty", counts.inflight)
		}
	})

	t.Run("the fold dedups against active and ignores invalid hashes", func(t *testing.T) {
		counts := newSchedulingHashCounts()
		// hash-a is pending in the heap and held inflight at the same time;
		// hash-b is inflight only; the unknown hash must not be recorded.
		active := workload.NewInfo(log, utiltestingapi.MakeWorkload("active", defaultNamespace).
			Creation(now).
			Request(corev1.ResourceCPU, "1").
			Obj())
		active.SchedulingHash = "hash-a"
		counts.addActive(active)
		popped(counts, "first", "hash-a")
		popped(counts, "second", "hash-b")
		popped(counts, "unknown", workload.SchedulingHashUnknown)

		// hash-a counted once via the active bucket, hash-b folded in.
		assertActive(t, counts, "mixed buckets", 2)
	})
}
