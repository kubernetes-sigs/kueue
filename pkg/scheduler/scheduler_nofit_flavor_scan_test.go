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

package scheduler

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/routine"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
)

// TestScheduleRetriesFirstFlavorAfterFailedAttempt drives the ClusterQueue from the report: a
// StrictFIFO queue whose first flavor has just enough quota for the Workload and whose second
// flavor has none. The Workload can only be placed on the first flavor, and an attempt can
// fail on it without the quota scan rejecting it: the topology pass finds no room on the
// flavor's node, either because another ClusterQueue in the Cohort fills the node or because
// no node is large enough yet.
//
// Each case first runs the Workload through the failing attempts and then removes what made
// the first flavor unusable. The very next cycle has to try the first flavor again. An attempt
// that keeps the first flavor marked as tried instead skips it, NoFits on the second flavor,
// and leaves the Workload pending with a message that never mentions the flavor it needs.
func TestScheduleRetriesFirstFlavorAfterFailedAttempt(t *testing.T) {
	h := newFirstFlavorHarness(t, "1")
	h.runCycles(3)
	h.expectPending(t)

	// The node is resized, so the first flavor can host the Workload now.
	bigger := *testingnode.MakeNode("node-a").
		Label("tas-flavor", "a").
		Label(corev1.LabelHostname, "node-a").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("2"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	h.cqCache.TASCache().SyncNode(&bigger)

	// One cycle, not "eventually": the attempt after the node grows is the first
	// cycle in which the first flavor is usable again, so the Workload has to be
	// admitted there and not one or more cycles later.
	h.runCycles(1)
	h.expectAdmittedOnFirstFlavor(t)
}

type firstFlavorHarness struct {
	now     time.Time
	ctx     context.Context
	log     logr.Logger
	cl      client.Client
	cqCache *schdcache.Cache
	cycle   func()
}

// newFirstFlavorHarness builds the ClusterQueue from the report. The first flavor has just
// enough quota for the pending Workload and a single node of nodeCPU; the second flavor has
// no quota at all, so the Workload can only ever be placed on the first flavor.
func newFirstFlavorHarness(t *testing.T, nodeCPU string) *firstFlavorHarness {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	topology := *utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")

	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("tas-lq", "default").ClusterQueue("tas-cq").Obj(),
	}
	nodes := []corev1.Node{
		*testingnode.MakeNode("node-a").
			Label("tas-flavor", "a").
			Label(corev1.LabelHostname, "node-a").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(nodeCPU),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}
	resourceFlavors := []kueue.ResourceFlavor{
		*utiltestingapi.MakeResourceFlavor("tas-flavor-a").
			NodeLabel("tas-flavor", "a").
			TopologyName("tas-single-level").
			Obj(),
		*utiltestingapi.MakeResourceFlavor("tas-flavor-b").
			NodeLabel("tas-flavor", "b").
			TopologyName("tas-single-level").
			Obj(),
	}
	clusterQueue := *utiltestingapi.MakeClusterQueue("tas-cq").
		Cohort("tas-cohort").
		QueueingStrategy(kueue.StrictFIFO).
		Preemption(kueue.ClusterQueuePreemption{
			WithinClusterQueue:  kueue.PreemptionPolicyNever,
			ReclaimWithinCohort: kueue.PreemptionPolicyNever,
		}).
		FlavorFungibility(kueue.FlavorFungibility{
			WhenCanBorrow:  kueue.MayStopSearch,
			WhenCanPreempt: kueue.TryNextFlavor,
		}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("tas-flavor-a").Resource(corev1.ResourceCPU, "1020m").Obj(),
			*utiltestingapi.MakeFlavorQuotas("tas-flavor-b").Resource(corev1.ResourceCPU, "0").Obj(),
		).
		Obj()
	pending := utiltestingapi.MakeWorkload("pending", "default").
		Queue("tas-lq").
		Creation(now).
		Priority(equalTestPriority).
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1020m").
			Obj()).
		Obj()

	return buildHarness(t, now, topology, nodes, resourceFlavors, clusterQueue, *pending, queues)
}

func buildHarness(
	t *testing.T,
	now time.Time,
	topology kueue.Topology,
	nodes []corev1.Node,
	resourceFlavors []kueue.ResourceFlavor,
	clusterQueue kueue.ClusterQueue,
	pending kueue.Workload,
	queues []kueue.LocalQueue,
) *firstFlavorHarness {
	t.Helper()
	ctx, log := utiltesting.ContextWithLog(t)
	clientBuilder := utiltesting.NewClientBuilder().
		WithLists(
			&kueue.WorkloadList{Items: []kueue.Workload{pending}},
			&kueue.TopologyList{Items: []kueue.Topology{topology}},
			&corev1.NodeList{Items: nodes},
			&kueue.LocalQueueList{Items: queues}).
		WithObjects(utiltesting.MakeNamespace("default")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		}).
		WithStatusSubresource(&kueue.Workload{})
	_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
	cl := clientBuilder.Build()
	recorder := &utiltesting.EventRecorder{}
	cqCache := schdcache.New(cl, schdcache.WithFairSharing(true))
	qManager, requeuer := qcache.NewManagerForUnitTestsWithRequeuer(cl, cqCache)

	for i := range nodes {
		cqCache.TASCache().SyncNode(&nodes[i])
	}
	for i := range resourceFlavors {
		cqCache.AddOrUpdateResourceFlavor(log, &resourceFlavors[i])
		cqCache.AddOrUpdateTopology(log, &topology)
	}
	for _, cq := range []*kueue.ClusterQueue{&clusterQueue} {
		if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("Inserting ClusterQueue %q in cache: %v", cq.Name, err)
		}
		if err := qManager.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("Inserting ClusterQueue %q in manager: %v", cq.Name, err)
		}
		cqCopy := cq.DeepCopy()
		cqCopy.ResourceVersion = ""
		if err := cl.Create(ctx, cqCopy); err != nil {
			t.Fatalf("Creating ClusterQueue %q: %v", cq.Name, err)
		}
	}
	for i := range queues {
		if err := qManager.AddLocalQueue(ctx, &queues[i]); err != nil {
			t.Fatalf("Inserting localQueue in manager: %v", err)
		}
	}

	scheduler := New(qManager, cqCache, cl, recorder,
		WithClock(t, testingclock.NewFakeClock(now)),
		WithFairSharing(&config.FairSharing{}),
		WithPreemptionExpectations(preemptexpectations.New()))
	wg := sync.WaitGroup{}
	scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
		func() { wg.Add(1) },
		func() { wg.Done() },
	))

	schedCtx, cancel := context.WithTimeout(ctx, queueingTimeout)
	t.Cleanup(cancel)
	go qManager.CleanUpOnContext(schedCtx)

	return &firstFlavorHarness{
		now:     now,
		ctx:     schedCtx,
		log:     log,
		cl:      cl,
		cqCache: cqCache,
		cycle: func() {
			scheduler.schedule(schedCtx)
			wg.Wait()
			requeuer.ProcessRequeues(schedCtx)
		},
	}
}

func (h *firstFlavorHarness) runCycles(n int) {
	for range n {
		h.cycle()
	}
}

func (h *firstFlavorHarness) expectPending(t *testing.T) {
	t.Helper()
	if got := admittedFlavorForPodSet(h.ctx, t, h.cl, "pending"); got != "" {
		t.Fatalf("pending admitted on flavor %q while the first flavor is unusable, want no admission", got)
	}
}

func (h *firstFlavorHarness) expectAdmittedOnFirstFlavor(t *testing.T) {
	t.Helper()
	if got := admittedFlavorForPodSet(h.ctx, t, h.cl, "pending"); got != "tas-flavor-a" {
		var wl kueue.Workload
		_ = h.cl.Get(h.ctx, client.ObjectKey{Namespace: "default", Name: "pending"}, &wl)
		t.Errorf("pending admitted on flavor %q after the first flavor became usable, want tas-flavor-a; conditions: %v",
			got, wl.Status.Conditions)
	}
}

// TestScheduleAdmitsOnSecondFlavorWhenFirstCannotBePlaced is the regression the
// flavor scan progress record has to survive: both flavors have quota, so the
// quota scan stops on the first one (MayStopSearch) before it ever evaluates the
// second, and only the second has a node large enough for the PodSet. The
// topology pass then rejects the first flavor. The attempt has to move past that
// flavor and reach the second one, rather than resuming on the first flavor
// again and starving the Workload.
func TestScheduleAdmitsOnSecondFlavorWhenFirstCannotBePlaced(t *testing.T) {
	for _, observability := range []bool{false, true} {
		t.Run(fmt.Sprintf("unadmittedWorkloadsObservability=%v", observability), func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate,
				features.UnadmittedWorkloadsObservability, observability)
			h := newTwoFlavorHarness(t)
			h.runCycles(1)
			h.expectAdmittedOnSecondFlavor(t)
		})
	}
}

// twoFlavorHarness is the ClusterQueue from TestScheduleAdmitsOnSecondFlavorWhenFirstCannotBePlaced:
// two flavors, each with quota for the Workload, and a node only under the second one
// that is large enough.
type twoFlavorHarness struct {
	*firstFlavorHarness
}

func newTwoFlavorHarness(t *testing.T) *twoFlavorHarness {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	topology := *utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("tas-lq", "default").ClusterQueue("tas-cq").Obj(),
	}
	nodes := []corev1.Node{
		*testingnode.MakeNode("node-a").
			Label("tas-flavor", "a").
			Label(corev1.LabelHostname, "node-a").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("node-b").
			Label("tas-flavor", "b").
			Label(corev1.LabelHostname, "node-b").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}
	resourceFlavors := []kueue.ResourceFlavor{
		*utiltestingapi.MakeResourceFlavor("tas-flavor-a").
			NodeLabel("tas-flavor", "a").
			TopologyName("tas-single-level").
			Obj(),
		*utiltestingapi.MakeResourceFlavor("tas-flavor-b").
			NodeLabel("tas-flavor", "b").
			TopologyName("tas-single-level").
			Obj(),
	}
	clusterQueue := *utiltestingapi.MakeClusterQueue("tas-cq").
		Cohort("tas-cohort").
		QueueingStrategy(kueue.StrictFIFO).
		Preemption(kueue.ClusterQueuePreemption{
			WithinClusterQueue:  kueue.PreemptionPolicyNever,
			ReclaimWithinCohort: kueue.PreemptionPolicyNever,
		}).
		FlavorFungibility(kueue.FlavorFungibility{
			WhenCanBorrow:  kueue.MayStopSearch,
			WhenCanPreempt: kueue.MayStopSearch,
		}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("tas-flavor-a").Resource(corev1.ResourceCPU, "1020m").Obj(),
			*utiltestingapi.MakeFlavorQuotas("tas-flavor-b").Resource(corev1.ResourceCPU, "1020m").Obj(),
		).
		Obj()
	pending := utiltestingapi.MakeWorkload("pending", "default").
		Queue("tas-lq").
		Creation(now).
		Priority(equalTestPriority).
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1020m").
			Obj()).
		Obj()
	return &twoFlavorHarness{buildHarness(t, now, topology, nodes, resourceFlavors, clusterQueue, *pending, queues)}
}

func (h *twoFlavorHarness) expectAdmittedOnSecondFlavor(t *testing.T) {
	t.Helper()
	if got := admittedFlavorForPodSet(h.ctx, t, h.cl, "pending"); got != "tas-flavor-b" {
		var wl kueue.Workload
		_ = h.cl.Get(h.ctx, client.ObjectKey{Namespace: "default", Name: "pending"}, &wl)
		t.Errorf("pending admitted on flavor %q, want tas-flavor-b: the first flavor has quota but no node large enough; conditions: %v",
			got, wl.Status.Conditions)
	}
}

// TestScheduleKeepsTopologyFailureWhenNoAlternativeFits pins the reported reason when the
// retry finds nothing: the first flavor has quota but cannot place the PodSet, and the second
// flavor has no quota at all. The retry records the first flavor as rejected, lands on the
// second flavor's NoFit, and without the original rejection the Workload condition and the
// warning event would say the second flavor is out of quota, which is not why the Workload
// cannot run.
func TestScheduleKeepsTopologyFailureWhenNoAlternativeFits(t *testing.T) {
	h := newFirstFlavorHarness(t, "1")
	h.runCycles(1)

	var wl kueue.Workload
	if err := h.cl.Get(h.ctx, client.ObjectKey{Namespace: "default", Name: "pending"}, &wl); err != nil {
		t.Fatalf("Getting the pending Workload: %v", err)
	}
	cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
	if cond == nil {
		t.Fatalf("the pending Workload has no %s condition: %v", kueue.WorkloadQuotaReserved, wl.Status.Conditions)
	}
	if cond.Reason != kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed {
		t.Errorf("QuotaReserved reason = %q, want %q: the flavor with quota could not place the PodSet",
			cond.Reason, kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed)
	}
	if !strings.Contains(cond.Message, "doesn't allow to fit") {
		t.Errorf("QuotaReserved message = %q, want it to explain the topology placement failure",
			cond.Message)
	}
	if strings.Contains(cond.Message, "insufficient quota") {
		t.Errorf("QuotaReserved message = %q, want the placement failure, not the next flavor's quota",
			cond.Message)
	}
}
