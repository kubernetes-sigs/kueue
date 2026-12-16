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
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

// modelOpKind is an operation of TestPendingWorkloadsMetricsMatchWalkAfterRandomOperations.
type modelOpKind string

const (
	opUpsertWorkload     modelOpKind = "upsert workload"
	opDeleteWorkload     modelOpKind = "delete workload"
	opTakeHeads          modelOpKind = "take heads"
	opEvictWorkload      modelOpKind = "evict workload"
	opUpsertParent       modelOpKind = "upsert parent"
	opDeleteParent       modelOpKind = "delete parent"
	opDeleteLocalQueue   modelOpKind = "delete local queue"
	opAddLocalQueue      modelOpKind = "add local queue"
	opRepointLocalQueue  modelOpKind = "repoint local queue"
	opDeleteClusterQueue modelOpKind = "delete cluster queue"
	opAddClusterQueue    modelOpKind = "add cluster queue"
	opQueueInadmissible  modelOpKind = "queue inadmissible workloads"
)

// modelOp is one operation, with the arguments its kind uses.
type modelOp struct {
	kind modelOpKind
	// name is the Workload, Parent, LocalQueue or ClusterQueue the operation acts on.
	name string
	// owner is the Parent of an upserted Workload, and "" for a regular Workload.
	owner string
	// queue is the LocalQueue of an upserted Workload or Parent.
	queue string
	team  string
	// created orders the upserted Workloads.
	created time.Duration
	// heads says, for each taken head in name order, 0 to requeue it, 1 to admit it and 2 to leave it checked out.
	heads []int
}

func (op modelOp) String() string {
	switch op.kind {
	case opUpsertWorkload:
		return fmt.Sprintf("{kind: %s, name: %q, owner: %q, queue: %q, team: %q, created: %s}", op.kind, op.name, op.owner, op.queue, op.team, op.created)
	case opUpsertParent:
		return fmt.Sprintf("{kind: %s, name: %q, queue: %q, team: %q}", op.kind, op.name, op.queue, op.team)
	case opTakeHeads:
		return fmt.Sprintf("{kind: %s, heads: %v}", op.kind, op.heads)
	default:
		return fmt.Sprintf("{kind: %s, name: %q}", op.kind, op.name)
	}
}

var (
	modelTeams          = []string{"a", "b", "c"}
	modelParents        = []string{"p0", "p1"}
	modelWorkloads      = []string{"w0", "w1", "w2", "w3", "w4"}
	modelClusterQueues  = []string{"cq0", "cq1"}
	modelLocalQueues    = []string{"lq0", "lq1", "lq2"}
	modelInitialQueueCQ = map[string]string{"lq0": "cq0", "lq1": "cq0", "lq2": "cq1"}
)

// generateModelOps returns n random operations.
func generateModelOps(rng *rand.Rand, n int) []modelOp {
	pick := func(names []string) string { return names[rng.IntN(len(names))] }
	ops := make([]modelOp, 0, n)
	for i := range n {
		var op modelOp
		switch r := rng.IntN(100); {
		case r < 30:
			op = modelOp{kind: opUpsertWorkload, name: pick(modelWorkloads), queue: pick(modelLocalQueues), team: pick(modelTeams), created: time.Duration(i) * time.Second}
			// One in ten is a regular Workload, so a Workload can also gain or lose its owner.
			if rng.IntN(10) != 0 {
				op.owner = pick(modelParents)
			}
		case r < 38:
			op = modelOp{kind: opDeleteWorkload, name: pick(modelWorkloads)}
		case r < 50:
			op = modelOp{kind: opTakeHeads}
			for range modelClusterQueues {
				op.heads = append(op.heads, rng.IntN(3))
			}
		case r < 55:
			op = modelOp{kind: opEvictWorkload, name: pick(modelWorkloads)}
		case r < 70:
			op = modelOp{kind: opUpsertParent, name: pick(modelParents), queue: pick(modelLocalQueues), team: pick(modelTeams)}
		case r < 76:
			op = modelOp{kind: opDeleteParent, name: pick(modelParents)}
		case r < 81:
			op = modelOp{kind: opDeleteLocalQueue, name: pick(modelLocalQueues)}
		case r < 87:
			op = modelOp{kind: opAddLocalQueue, name: pick(modelLocalQueues)}
		case r < 91:
			op = modelOp{kind: opRepointLocalQueue, name: pick(modelLocalQueues)}
		case r < 94:
			op = modelOp{kind: opDeleteClusterQueue, name: pick(modelClusterQueues)}
		case r < 98:
			op = modelOp{kind: opAddClusterQueue, name: pick(modelClusterQueues)}
		default:
			op = modelOp{kind: opQueueInadmissible, name: pick(modelClusterQueues)}
		}
		ops = append(ops, op)
	}
	return ops
}

// runModelOps applies ops to a new manager, and after every operation compares the Variant index and the pending workload series with a walk over what the manager holds.
// The walk takes the Parent label values from the operations, not from the manager.
// It returns an error for the first difference.
func runModelOps(ops []modelOp) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Heads waits for a head unless its context is done.
	doneCtx, cancelDone := context.WithCancel(ctx)
	cancelDone()
	log := logr.Discard()
	customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues(modelTeams...).Obj(),
	})
	cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns")).
		WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
	m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))

	queueCQ := make(map[string]string)
	localQueue := func(name string) *kueue.LocalQueue {
		return utiltestingapi.MakeLocalQueue(name, "ns").ClusterQueue(queueCQ[name]).Obj()
	}
	cqExists := make(map[string]bool)
	lqExists := make(map[string]bool)
	for _, name := range modelClusterQueues {
		if err := m.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue(name).Obj()); err != nil {
			return err
		}
		cqExists[name] = true
	}
	for _, name := range modelLocalQueues {
		queueCQ[name] = modelInitialQueueCQ[name]
		if err := m.AddLocalQueue(ctx, localQueue(name)); err != nil {
			return err
		}
		lqExists[name] = true
	}
	// workloads are the Workloads in the API, and parents the label values of the Parents the controller has seen.
	workloads := make(map[string]*kueue.Workload)
	parents := newParentLabels()
	save := func(wl *kueue.Workload) error {
		var stored kueue.Workload
		err := cl.Get(ctx, client.ObjectKeyFromObject(wl), &stored)
		if apierrors.IsNotFound(err) {
			return cl.Create(ctx, wl)
		}
		if err != nil {
			return err
		}
		// Workloads have no status subresource in this client, so Update also writes the status.
		wl.ResourceVersion = stored.ResourceVersion
		return cl.Update(ctx, wl)
	}
	addOrUpdate := func(wl *kueue.Workload) error {
		err := m.AddOrUpdateWorkload(ctx, log, wl)
		if errors.Is(err, ErrLocalQueueDoesNotExistOrInactive) || errors.Is(err, ErrClusterQueueDoesNotExist) {
			return nil
		}
		return err
	}

	for step, op := range ops {
		switch op.kind {
		case opUpsertWorkload:
			// The controller does not requeue an admitted Workload on an update.
			if old := workloads[op.name]; old != nil && workload.HasQuotaReservation(old) {
				continue
			}
			w := utiltestingapi.MakeWorkload(op.name, "ns").
				Queue(kueue.LocalQueueName(op.queue)).
				Label("team", op.team).
				Creation(time.Unix(0, 0).Add(op.created)).
				Request(corev1.ResourceCPU, "1")
			if op.owner != "" {
				w.ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), op.owner, op.owner+"-uid")
			}
			wl := w.Obj()
			if err := save(wl); err != nil {
				return err
			}
			workloads[op.name] = wl
			if err := addOrUpdate(wl.DeepCopy()); err != nil {
				return err
			}
		case opDeleteWorkload:
			wl := workloads[op.name]
			if wl == nil {
				continue
			}
			if err := cl.Delete(ctx, wl); err != nil {
				return err
			}
			delete(workloads, op.name)
			m.DeleteAndForgetWorkload(log, workload.Key(wl))
		case opTakeHeads:
			heads := m.Heads(doneCtx)
			slices.SortFunc(heads, func(a, b Head) int { return strings.Compare(a.Obj.Name, b.Obj.Name) })
			for i, head := range heads {
				switch op.heads[i%len(op.heads)] {
				case 0:
					m.RequeueWorkload(ctx, &head.Info, RequeueReasonGeneric, "")
				case 1:
					// The admission reserves quota, and the controller then removes the Workload from the queues but keeps its LocalQueue.
					wl := workloads[head.Obj.Name]
					apimeta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue, Reason: "QuotaReserved"})
					if err := save(wl); err != nil {
						return err
					}
					m.DeleteWorkload(log, workload.Key(wl))
				}
			}
		case opEvictWorkload:
			wl := workloads[op.name]
			if wl == nil || !workload.HasQuotaReservation(wl) {
				continue
			}
			apimeta.RemoveStatusCondition(&wl.Status.Conditions, kueue.WorkloadQuotaReserved)
			if err := save(wl); err != nil {
				return err
			}
			if err := addOrUpdate(wl.DeepCopy()); err != nil {
				return err
			}
		case opUpsertParent:
			wl := utiltestingapi.MakeWorkload(op.name, "ns").
				Queue(kueue.LocalQueueName(op.queue)).
				Label("team", op.team).
				Label(constants.ConcurrentAdmissionParentLabelKey, "true").
				Obj()
			parents.store(customLabels, wl)
			m.UpdateConcurrentAdmissionParentLabels(wl)
		case opDeleteParent:
			parents.delete(workload.NewReference("ns", op.name))
			m.DeleteAndForgetWorkload(log, workload.NewReference("ns", op.name))
		case opDeleteLocalQueue:
			if !lqExists[op.name] {
				continue
			}
			m.DeleteLocalQueue(log, localQueue(op.name))
			lqExists[op.name] = false
		case opAddLocalQueue:
			if lqExists[op.name] {
				continue
			}
			if err := m.AddLocalQueue(ctx, localQueue(op.name)); err != nil {
				return err
			}
			lqExists[op.name] = true
		case opRepointLocalQueue:
			if !lqExists[op.name] {
				continue
			}
			queueCQ[op.name] = modelClusterQueues[(slices.Index(modelClusterQueues, queueCQ[op.name])+1)%len(modelClusterQueues)]
			if err := m.UpdateLocalQueue(log, localQueue(op.name)); err != nil {
				return err
			}
		case opDeleteClusterQueue:
			if !cqExists[op.name] {
				continue
			}
			m.DeleteClusterQueue(log, utiltestingapi.MakeClusterQueue(op.name).Obj())
			cqExists[op.name] = false
		case opAddClusterQueue:
			if cqExists[op.name] {
				continue
			}
			if err := m.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue(op.name).Obj()); err != nil {
				return err
			}
			cqExists[op.name] = true
		case opQueueInadmissible:
			if !cqExists[op.name] {
				continue
			}
			m.Lock()
			cq := m.hm.ClusterQueue(kueue.ClusterQueueReference(op.name))
			queueInadmissibleWorkloads(ctx, cq, cl)
			reportPendingWorkloads(m, cq.name)
			m.Unlock()
		}
		if err := checkModel(m, customLabels, parents, workloads, cqExists, lqExists); err != nil {
			return fmt.Errorf("after step %d %s: %w", step, op, err)
		}
	}
	return nil
}

// checkModel compares the Variant index and the pending workload series of m with a walk over the Workloads that m holds.
func checkModel(m *Manager, cl *metrics.CustomLabels, parents *parentLabels, workloads map[string]*kueue.Workload,
	cqExists, lqExists map[string]bool) error {
	m.RLock()
	defer m.RUnlock()
	// The two index maps hold the same pairs, and only for Workloads assigned to a LocalQueue.
	fromVariants := sets.New[[2]workload.Reference]()
	for variant, parents := range m.parentsOfVariant {
		if _, assigned := m.workloadAssignedQueues[variant]; !assigned {
			return fmt.Errorf("workload %s is indexed but not assigned to a LocalQueue", variant)
		}
		for _, parent := range parents {
			fromVariants.Insert([2]workload.Reference{parent, variant})
		}
	}
	fromParents := sets.New[[2]workload.Reference]()
	for parent, variants := range m.variantsOfParent {
		for variant := range variants {
			fromParents.Insert([2]workload.Reference{parent, variant})
		}
	}
	if !fromVariants.Equal(fromParents) {
		return fmt.Errorf("the index maps differ: only by Variant %v, only by Parent %v", fromVariants.Difference(fromParents).UnsortedList(), fromParents.Difference(fromVariants).UnsortedList())
	}
	// A Workload in an existing LocalQueue is indexed under the Parent it has in the API, and can also be under earlier ones.
	for key, lqRef := range m.workloadAssignedQueues {
		if m.localQueues[lqRef] == nil {
			continue
		}
		wl := workloads[strings.TrimPrefix(string(key), "ns/")]
		if wl == nil {
			return fmt.Errorf("workload %s is assigned to a LocalQueue but is not in the API", key)
		}
		if parent := parentKeyOfVariant(wl); parent != "" && !fromVariants.Has([2]workload.Reference{parent, key}) {
			return fmt.Errorf("workload %s in %s is not indexed under its Parent %s", key, lqRef, parent)
		}
	}

	for _, name := range modelClusterQueues {
		want := map[string]float64{}
		if cqExists[name] {
			cq := m.hm.ClusterQueue(kueue.ClusterQueueReference(name))
			cq.rwm.RLock()
			active, inadmissible := walkPendingBreakdown(cl, parents, cq, "")
			cq.rwm.RUnlock()
			want = seriesOf(active, inadmissible)
		}
		if diff := cmp.Diff(want, pendingSeries(metrics.PendingWorkloads, map[string]string{"cluster_queue": name})); diff != "" {
			return fmt.Errorf("ClusterQueue %s series (-walk,+got):\n%s", name, diff)
		}
	}
	for _, name := range modelLocalQueues {
		want := map[string]float64{}
		if lqExists[name] {
			lqRef := utilqueue.NewLocalQueueReference("ns", kueue.LocalQueueName(name))
			q := m.localQueues[lqRef]
			if cq := m.hm.ClusterQueue(q.ClusterQueue); cq != nil {
				cq.rwm.RLock()
				active, inadmissible := walkPendingBreakdown(cl, parents, cq, lqRef)
				cq.rwm.RUnlock()
				want = seriesOf(active, inadmissible)
			} else {
				want = seriesOf(metrics.NewLabelValsTracker(), walkLocalQueueItems(cl, parents, q))
			}
		}
		if diff := cmp.Diff(want, pendingSeries(metrics.LocalQueuePendingWorkloads, map[string]string{"name": name, "namespace": "ns"})); diff != "" {
			return fmt.Errorf("LocalQueue %s series (-walk,+got):\n%s", name, diff)
		}
	}
	return nil
}

// walkLocalQueueItems counts the items of a LocalQueue without its ClusterQueue, which are all inadmissible, with each Parent once.
func walkLocalQueueItems(cl *metrics.CustomLabels, parents *parentLabels, q *LocalQueue) *metrics.LabelValsTracker {
	tracker := metrics.NewLabelValsTracker()
	seen := sets.New[workload.Reference]()
	for _, wInfo := range q.items {
		key := variantParentKey(wInfo)
		if key == "" {
			metrics.TrackWorkload(cl, tracker, wInfo.Obj)
			continue
		}
		if seen.Has(key) {
			continue
		}
		seen.Insert(key)
		vals, known := parents.get(key)
		if !known {
			noLabels := cl.MakeValsSet(config.SourceKindWorkload, nil, nil)
			vals = noLabels.OrderedList()
		}
		tracker.Add(metrics.ValsSetFrom(vals), 1)
	}
	return tracker
}

// seriesOf returns the non-zero counts of active and inadmissible keyed like pendingSeries.
func seriesOf(active, inadmissible *metrics.LabelValsTracker) map[string]float64 {
	series := make(map[string]float64)
	for team, n := range nonZeroCounts(active) {
		series[metrics.PendingStatusActive+"/"+team] = float64(n)
	}
	for team, n := range nonZeroCounts(inadmissible) {
		series[metrics.PendingStatusInadmissible+"/"+team] = float64(n)
	}
	return series
}

// shrinkModelOps removes operations from ops while runModelOps still fails, and returns what is left.
func shrinkModelOps(ops []modelOp) []modelOp {
	for changed := true; changed; {
		changed = false
		// Removing the operation at i leaves the earlier ones where they are.
		for i := range slices.Backward(ops) {
			candidate := slices.Delete(slices.Clone(ops), i, i+1)
			if runModelOps(candidate) != nil {
				ops = candidate
				changed = true
			}
		}
	}
	return ops
}

// Random sequences of Workload, Parent and queue operations keep the Variant index and the pending workload series equal to a walk over what the manager holds.
// The sequences include owner reference changes, admissions and evictions, and LocalQueues added again while their Workloads exist, so the manager lists them.
// A failing sequence is shrunk to the operations it needs, and printed so it can be replayed.
func TestPendingWorkloadsMetricsMatchWalkAfterRandomOperations(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.CustomMetricLabels, true)
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	for seed := range uint64(2000) {
		ops := generateModelOps(rand.New(rand.NewPCG(seed, 0)), 40)
		if err := runModelOps(ops); err != nil {
			minimal := shrinkModelOps(ops)
			replay := make([]string, 0, len(minimal))
			for _, op := range minimal {
				replay = append(replay, op.String())
			}
			t.Fatalf("seed %d: %v\nminimal replay (%d operations):\n%s\nwhich fails with: %v", seed, err, len(minimal), strings.Join(replay, "\n"), runModelOps(minimal))
		}
	}
}

// Parent label changes and deletions that race with Variant changes, scheduler checkouts and a LocalQueue deleted and added again leave the series equal to a walk once they stop.
// A Parent label change stores the values before it takes the manager lock, so a recount in between may publish the old values, and the recount under the lock that follows replaces them.
func TestPendingWorkloadsMetricsAfterParentChangesRaceWithQueueOperations(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	features.SetFeatureGateDuringTest(t, features.CustomMetricLabels, true)
	features.SetFeatureGateDuringTest(t, features.LocalQueueMetrics, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	// The scheduler log lines of thousands of checkouts would bury a failure.
	ctx, log := t.Context(), logr.Discard()
	doneCtx, cancelDone := context.WithCancel(ctx)
	cancelDone()
	customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues(modelTeams...).Obj(),
	})
	cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns")).
		WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
	m := NewManagerForUnitTests(cl, nil, WithCustomLabels(customLabels), WithPreemptionExpectations(preemptexpectations.New()))
	for _, name := range modelClusterQueues {
		if err := m.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue(name).Obj()); err != nil {
			t.Fatal(err)
		}
	}
	localQueues := make(map[string]*kueue.LocalQueue)
	for _, name := range modelLocalQueues {
		localQueues[name] = utiltestingapi.MakeLocalQueue(name, "ns").ClusterQueue(modelInitialQueueCQ[name]).Obj()
		if err := m.AddLocalQueue(ctx, localQueues[name]); err != nil {
			t.Fatal(err)
		}
	}
	parent := utiltestingapi.MakeWorkload("p0", "ns").
		Queue("lq0").
		Label(constants.ConcurrentAdmissionParentLabelKey, "true")

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 300 {
			if i%7 == 6 {
				m.DeleteAndForgetWorkload(log, workload.NewReference("ns", "p0"))
				continue
			}
			m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Label("team", modelTeams[i%len(modelTeams)]).Obj())
		}
	})
	wg.Go(func() {
		rng := rand.New(rand.NewPCG(1, 0))
		for i := range 300 {
			name := modelWorkloads[rng.IntN(len(modelWorkloads))]
			key := workload.NewReference("ns", name)
			if i%5 == 4 {
				wl := utiltestingapi.MakeWorkload(name, "ns").Obj()
				if err := cl.Delete(ctx, wl); err != nil && !apierrors.IsNotFound(err) {
					t.Error(err)
				}
				m.DeleteAndForgetWorkload(log, key)
				continue
			}
			wl := utiltestingapi.MakeWorkload(name, "ns").
				Queue(kueue.LocalQueueName(modelLocalQueues[rng.IntN(2)])).
				Label("team", modelTeams[rng.IntN(len(modelTeams))]).
				ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), modelParents[rng.IntN(len(modelParents))], "uid").
				Request(corev1.ResourceCPU, "1").
				Obj()
			var stored kueue.Workload
			switch err := cl.Get(ctx, client.ObjectKeyFromObject(wl), &stored); {
			case apierrors.IsNotFound(err):
				err = cl.Create(ctx, wl)
				if err != nil {
					t.Error(err)
				}
			case err != nil:
				t.Error(err)
			default:
				wl.ResourceVersion = stored.ResourceVersion
				if err := cl.Update(ctx, wl); err != nil {
					t.Error(err)
				}
			}
			if err := m.AddOrUpdateWorkload(ctx, log, wl.DeepCopy()); err != nil && !errors.Is(err, ErrLocalQueueDoesNotExistOrInactive) {
				t.Error(err)
			}
		}
	})
	wg.Go(func() {
		for range 100 {
			m.DeleteLocalQueue(log, localQueues["lq1"])
			if err := m.AddLocalQueue(ctx, localQueues["lq1"]); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Go(func() {
		for range 300 {
			for _, head := range m.Heads(doneCtx) {
				m.RequeueWorkload(ctx, &head.Info, RequeueReasonGeneric, "")
			}
		}
	})
	wg.Wait()

	// The last change of the Parent runs alone, and the walk takes the same label values.
	final := parent.Clone().Label("team", "c").Obj()
	parents := newParentLabels()
	parents.store(customLabels, final)
	m.UpdateConcurrentAdmissionParentLabels(parent.Clone().Label("team", "b").Obj())
	m.UpdateConcurrentAdmissionParentLabels(final)
	var list kueue.WorkloadList
	if err := cl.List(ctx, &list); err != nil {
		t.Fatal(err)
	}
	workloads := make(map[string]*kueue.Workload)
	for i := range list.Items {
		workloads[list.Items[i].Name] = &list.Items[i]
	}
	all := map[string]bool{"cq0": true, "cq1": true, "lq0": true, "lq1": true, "lq2": true}
	if err := checkModel(m, customLabels, parents, workloads, all, all); err != nil {
		t.Error(err)
	}
}
