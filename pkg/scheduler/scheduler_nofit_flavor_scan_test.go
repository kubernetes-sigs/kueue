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
	"sigs.k8s.io/kueue/pkg/workload"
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

	return buildHarness(t, now, topology, nodes, resourceFlavors, []kueue.ClusterQueue{clusterQueue}, []kueue.Workload{*pending}, queues)
}

// harnessOption adjusts the scheduler a harness builds.
type harnessOption func(*harnessConfig)

type harnessConfig struct {
	fairSharing *config.FairSharing
}

// withoutFairSharing builds the scheduler with fair sharing off, so the entries are ordered by
// the classical iterator instead of the cohort tournament.
func withoutFairSharing() harnessOption {
	return func(c *harnessConfig) {
		c.fairSharing = nil
	}
}

func buildHarness(
	t *testing.T,
	now time.Time,
	topology kueue.Topology,
	nodes []corev1.Node,
	resourceFlavors []kueue.ResourceFlavor,
	clusterQueues []kueue.ClusterQueue,
	workloads []kueue.Workload,
	queues []kueue.LocalQueue,
	opts ...harnessOption,
) *firstFlavorHarness {
	t.Helper()
	ctx, log := utiltesting.ContextWithLog(t)
	clientBuilder := utiltesting.NewClientBuilder().
		WithLists(
			&kueue.WorkloadList{Items: workloads},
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
	for i := range clusterQueues {
		cq := &clusterQueues[i]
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

	cfg := harnessConfig{fairSharing: &config.FairSharing{}}
	for _, opt := range opts {
		opt(&cfg)
	}
	schedulerOpts := []Option{
		WithClock(t, testingclock.NewFakeClock(now)),
		WithPreemptionExpectations(preemptexpectations.New()),
	}
	if cfg.fairSharing != nil {
		schedulerOpts = append(schedulerOpts, WithFairSharing(cfg.fairSharing))
	}
	scheduler := New(qManager, cqCache, cl, recorder, schedulerOpts...)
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
}

func (h *firstFlavorHarness) expectAdmittedOnFirstFlavor(t *testing.T) {
	t.Helper()
	h.expectPodSetAssignment(t, "tas-flavor-a",
		"the first flavor has quota and a node large enough once the node is resized")
}

// expectPodSetAssignment compares the PodSet assignment the admission records, not only the
// flavor name: the count and the topology assignment are what prove the Workload was placed
// on a real topology domain and not merely given a flavor.
func (h *firstFlavorHarness) expectPodSetAssignment(t *testing.T, wantFlavor kueue.ResourceFlavorReference, why string) {
	t.Helper()
	var wl kueue.Workload
	if err := h.cl.Get(h.ctx, client.ObjectKey{Namespace: "default", Name: "pending"}, &wl); err != nil {
		t.Fatalf("Getting the pending Workload: %v", err)
	}
	if !workload.HasQuotaReservation(&wl) {
		t.Fatalf("pending has no quota reservation, want an admission on %q: %s; conditions: %v",
			wantFlavor, why, wl.Status.Conditions)
	}
	got := wl.Status.Admission.PodSetAssignments
	if len(got) != 1 {
		t.Fatalf("got %d PodSet assignments, want 1: %v", len(got), got)
	}
	if flavor := got[0].Flavors[corev1.ResourceCPU]; flavor != wantFlavor {
		t.Errorf("PodSet assigned to flavor %q, want %q: %s", flavor, wantFlavor, why)
	}
	if got[0].Count == nil || *got[0].Count != 1 {
		t.Errorf("PodSet assignment count = %v, want 1", got[0].Count)
	}
	if got[0].TopologyAssignment == nil {
		t.Error("PodSet assignment has no topology assignment, want one on the hostname domain")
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
	return &twoFlavorHarness{buildHarness(t, now, topology, nodes, resourceFlavors, []kueue.ClusterQueue{clusterQueue}, []kueue.Workload{*pending}, queues)}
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

// TestScheduleRetriesPastTwoRejectedFlavors covers a scan that has to advance twice: the first
// and the second flavor both have quota but no node large enough, and only the third can host
// the PodSet. The two-flavor case needs a single recompute, so it cannot tell whether the
// rejection history survives one retry into the next.
//
// The third flavor has to be reached with FlavorFungibility on and off: the retry that moves
// past a rejected placement is not the quota scan's fallback, so the rejection record has to
// survive each recompute in both configurations. Without that, the recompute starts from a
// fresh scan state, returns to the first rejected flavor, and the retry budget runs out before
// the usable flavor is ever considered.
func TestScheduleRetriesPastTwoRejectedFlavors(t *testing.T) {
	for _, fungibility := range []bool{true, false} {
		t.Run(fmt.Sprintf("flavorFungibility=%v", fungibility), func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate,
				features.FlavorFungibility, fungibility)
			h := newThreeFlavorHarness(t)
			h.runCycles(1)
			h.expectAdmittedOnThirdFlavor(t)
		})
	}
}

type threeFlavorHarness struct {
	*firstFlavorHarness
}

// newThreeFlavorHarness builds three flavors that all have quota for the Workload. The nodes
// under the first two are too small to place it, and the node under the third one is not.
func newThreeFlavorHarness(t *testing.T) *threeFlavorHarness {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	topology := *utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("tas-lq", "default").ClusterQueue("tas-cq").Obj(),
	}
	var nodes []corev1.Node
	var flavors []kueue.ResourceFlavor
	var quotas []kueue.FlavorQuotas
	for _, name := range []string{"a", "b", "c"} {
		cpu := "1"
		if name == "c" {
			cpu = "2"
		}
		nodes = append(nodes, *testingnode.MakeNode("node-"+name).
			Label("tas-flavor", name).
			Label(corev1.LabelHostname, "node-"+name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(cpu),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj())
		flavors = append(flavors, *utiltestingapi.MakeResourceFlavor("tas-flavor-"+name).
			NodeLabel("tas-flavor", name).
			TopologyName("tas-single-level").
			Obj())
		quotas = append(quotas, *utiltestingapi.MakeFlavorQuotas("tas-flavor-"+name).
			Resource(corev1.ResourceCPU, "1020m").Obj())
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
		ResourceGroup(quotas...).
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
	return &threeFlavorHarness{buildHarness(t, now, topology, nodes, flavors, []kueue.ClusterQueue{clusterQueue}, []kueue.Workload{*pending}, queues)}
}

func (h *threeFlavorHarness) expectAdmittedOnThirdFlavor(t *testing.T) {
	t.Helper()
	if got := admittedFlavorForPodSet(h.ctx, t, h.cl, "pending"); got != "tas-flavor-c" {
		var wl kueue.Workload
		_ = h.cl.Get(h.ctx, client.ObjectKey{Namespace: "default", Name: "pending"}, &wl)
		t.Errorf("pending admitted on flavor %q, want tas-flavor-c: the first two flavors have quota but no node large enough; conditions: %v",
			got, wl.Status.Conditions)
	}
}

// TestScheduleRetriesTwoPodSetsRejectedOnOneFlavor covers a retry that has to move each PodSet
// past the same flavor: both PodSets fail placement on the first flavor, and only the second
// flavor has a node large enough for them. The retry counts (PodSet, flavor) pairs, not flavors,
// so it reaches the second flavor with FlavorFungibility on and off; a budget of one recompute
// per flavor stops after the first PodSet and leaves the Workload NoFit with a usable flavor
// behind it.
func TestScheduleRetriesTwoPodSetsRejectedOnOneFlavor(t *testing.T) {
	for _, fungibility := range []bool{true, false} {
		t.Run(fmt.Sprintf("flavorFungibility=%v", fungibility), func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate,
				features.FlavorFungibility, fungibility)
			h := newTwoPodSetHarness(t)
			h.runCycles(1)

			var wl kueue.Workload
			if err := h.cl.Get(h.ctx, client.ObjectKey{Namespace: "default", Name: "pending"}, &wl); err != nil {
				t.Fatalf("Getting the pending Workload: %v", err)
			}
			if !workload.HasQuotaReservation(&wl) {
				t.Fatalf("pending has no quota reservation, want an admission on tas-flavor-b; conditions: %v", wl.Status.Conditions)
			}
			got := wl.Status.Admission.PodSetAssignments
			if len(got) != 2 {
				t.Fatalf("got %d PodSet assignments, want 2: %v", len(got), got)
			}
			for _, psa := range got {
				if flavor := psa.Flavors[corev1.ResourceCPU]; flavor != "tas-flavor-b" {
					t.Errorf("PodSet %q assigned to flavor %q, want tas-flavor-b: the first flavor has no node large enough for either PodSet",
						psa.Name, flavor)
				}
			}
		})
	}
}

// newTwoPodSetHarness builds two flavors that both have quota for a two-PodSet Workload. The
// node under the first flavor is too small for a single PodSet, the node under the second is
// large enough for both.
func newTwoPodSetHarness(t *testing.T) *firstFlavorHarness {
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
			WhenCanPreempt: kueue.TryNextFlavor,
		}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("tas-flavor-a").Resource(corev1.ResourceCPU, "2040m").Obj(),
			*utiltestingapi.MakeFlavorQuotas("tas-flavor-b").Resource(corev1.ResourceCPU, "2040m").Obj(),
		).
		Obj()
	pending := utiltestingapi.MakeWorkload("pending", "default").
		Queue("tas-lq").
		Creation(now).
		Priority(equalTestPriority).
		PodSets(
			*utiltestingapi.MakePodSet("one", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1020m").
				Obj(),
			*utiltestingapi.MakePodSet("two", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1020m").
				Obj(),
		).
		Obj()
	return buildHarness(t, now, topology, nodes, resourceFlavors, []kueue.ClusterQueue{clusterQueue}, []kueue.Workload{*pending}, queues)
}

// TestScheduleReportsPlacementFailureWhenEveryFlavorIsRejected covers the group whose only
// flavor cannot place the PodSets. The retry rejects that flavor and recomputes, and the
// recompute would then skip every flavor of the group: the scan has nothing left to evaluate,
// so the group ends with no flavor and no status. AssignFlavors stops at that group, leaving
// the later PodSets out of the assignment, and the TAS pass dereferences the missing
// assignment.
//
// The ClusterQueue has a single flavor, but the cluster has two, so the retry budget
// (len(snapshot.ResourceFlavors)-1) still allows one recompute: the retry bound is counted
// over the cluster's flavors while the rejection is recorded per resource group.
func TestScheduleReportsPlacementFailureWhenEveryFlavorIsRejected(t *testing.T) {
	for _, fungibility := range []bool{true, false} {
		t.Run(fmt.Sprintf("flavorFungibility=%v", fungibility), func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate,
				features.FlavorFungibility, fungibility)
			h := newSingleFlavorGroupHarness(t)
			h.runCycles(1)
			h.expectPending(t)

			var wl kueue.Workload
			if err := h.cl.Get(h.ctx, client.ObjectKey{Namespace: "default", Name: "pending"}, &wl); err != nil {
				t.Fatalf("Getting the pending Workload: %v", err)
			}
			cond := apimeta.FindStatusCondition(wl.Status.Conditions, kueue.WorkloadQuotaReserved)
			if !strings.Contains(cond.Message, "doesn't allow to fit") {
				t.Errorf("QuotaReserved message = %q, want it to explain the topology placement failure",
					cond.Message)
			}
		})
	}
}

// newSingleFlavorGroupHarness builds a ClusterQueue with one flavor in its resource group and
// a node too small for the Workload's PodSets, in a cluster that also has a second flavor
// belonging to another ClusterQueue. The Workload has two PodSets in separate topology groups,
// so the assignment has a group behind the one whose only flavor is rejected.
func newSingleFlavorGroupHarness(t *testing.T) *firstFlavorHarness {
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
	}
	resourceFlavors := []kueue.ResourceFlavor{
		*utiltestingapi.MakeResourceFlavor("tas-flavor-a").
			NodeLabel("tas-flavor", "a").
			TopologyName("tas-single-level").
			Obj(),
		// The second flavor belongs to another ClusterQueue; it is in the cluster, not in
		// this ClusterQueue's resource group.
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
			*utiltestingapi.MakeFlavorQuotas("tas-flavor-a").Resource(corev1.ResourceCPU, "2040m").Obj(),
		).
		Obj()
	pending := utiltestingapi.MakeWorkload("pending", "default").
		Queue("tas-lq").
		Creation(now).
		Priority(equalTestPriority).
		PodSets(
			*utiltestingapi.MakePodSet("one", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1020m").
				Obj(),
			*utiltestingapi.MakePodSet("two", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1020m").
				Obj(),
		).
		Obj()
	return buildHarness(t, now, topology, nodes, resourceFlavors, []kueue.ClusterQueue{clusterQueue}, []kueue.Workload{*pending}, queues)
}

// TestScheduleOrdersRetriedAssignmentBeforePriority covers the ordering consequence of the
// retry. Entries are ranked by the flavors they borrow on before priority, so a Workload that
// the retry moves from a nominal flavor to a borrowing one has to be ranked on the borrowing
// assignment: otherwise it is picked first, takes the lendable quota from the Cohort, and a
// higher-priority Workload that borrows is left out.
//
// cq-low's only nominal flavor cannot place its PodSet and its second flavor has no quota of
// its own, so its Workload is nominated on the nominal flavor and the retry moves it onto the
// borrowing one. cq-high has no quota at all and borrows from cq-lender. Both PodSets are
// 1020m on a 2-CPU node, so only one of them can be placed.
func TestScheduleOrdersRetriedAssignmentBeforePriority(t *testing.T) {
	for _, fairSharing := range []bool{true, false} {
		t.Run(fmt.Sprintf("fairSharing=%v", fairSharing), func(t *testing.T) {
			var opts []harnessOption
			if !fairSharing {
				opts = append(opts, withoutFairSharing())
			}
			h := newPriorityOrderingHarness(t, opts...)
			h.runCycles(1)

			if got := admittedFlavorForPodSet(h.ctx, t, h.cl, "high"); got != "tas-flavor-b" {
				t.Errorf("the higher-priority Workload was admitted on %q, want tas-flavor-b: it borrows the same quota as the lower-priority Workload and has to be ordered first", got)
			}
			if got := admittedFlavorForPodSet(h.ctx, t, h.cl, "low"); got != "" {
				t.Errorf("the lower-priority Workload was admitted on %q, want no admission: the retry moved it onto a borrowing flavor, so it is ranked behind the higher-priority Workload", got)
			}
		})
	}
}

// newPriorityOrderingHarness builds the three ClusterQueues from the ordering report: one that
// only lends, one whose nominal flavor cannot place the PodSet and which borrows to place it,
// and one that has no quota of its own.
func newPriorityOrderingHarness(t *testing.T, opts ...harnessOption) *firstFlavorHarness {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	topology := *utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("lq-lender", "default").ClusterQueue("cq-lender").Obj(),
		*utiltestingapi.MakeLocalQueue("lq-low", "default").ClusterQueue("cq-low").Obj(),
		*utiltestingapi.MakeLocalQueue("lq-high", "default").ClusterQueue("cq-high").Obj(),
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
				corev1.ResourceCPU:  resource.MustParse("2"),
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
	newCQ := func(name string, quotas ...kueue.FlavorQuotas) kueue.ClusterQueue {
		return *utiltestingapi.MakeClusterQueue(name).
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
			ResourceGroup(quotas...).
			Obj()
	}
	clusterQueues := []kueue.ClusterQueue{
		newCQ("cq-lender", *utiltestingapi.MakeFlavorQuotas("tas-flavor-b").Resource(corev1.ResourceCPU, "2").Obj()),
		newCQ("cq-low",
			*utiltestingapi.MakeFlavorQuotas("tas-flavor-a").Resource(corev1.ResourceCPU, "1020m").Obj(),
			*utiltestingapi.MakeFlavorQuotas("tas-flavor-b").Resource(corev1.ResourceCPU, "0").Obj(),
		),
		newCQ("cq-high", *utiltestingapi.MakeFlavorQuotas("tas-flavor-b").Resource(corev1.ResourceCPU, "0").Obj()),
	}
	workloads := []kueue.Workload{
		*utiltestingapi.MakeWorkload("low", "default").
			Queue("lq-low").
			Creation(now).
			Priority(10).
			PodSets(*utiltestingapi.MakePodSet("main", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1020m").
				Obj()).
			Obj(),
		*utiltestingapi.MakeWorkload("high", "default").
			Queue("lq-high").
			Creation(now).
			Priority(100).
			PodSets(*utiltestingapi.MakePodSet("main", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1020m").
				Obj()).
			Obj(),
	}
	return buildHarness(t, now, topology, nodes, resourceFlavors, clusterQueues, workloads, queues, opts...)
}
