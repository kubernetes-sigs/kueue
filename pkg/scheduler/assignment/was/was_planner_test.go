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

package was

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	simulatortesting "sigs.k8s.io/kueue/pkg/cache/scheduler/simulator/testing"
	wascache "sigs.k8s.io/kueue/pkg/cache/scheduler/was"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
)

const (
	testCQ          = "tas-cq"
	testFlavor      = "tas-flavor"
	testNoFitFlavor = "no-fit-flavor"
	testNamespace   = "default"
	testNode1       = "node-1"
	testNode2       = "node-2"
	testNodeCPUs    = "8"

	testBlockLabel = "cloud.com/topology-block"
	testBlock      = "block-1"

	victimName   = "victim"
	incomingName = "incoming"

	// The incoming workload may preempt workloads with a lower priority only.
	lowPriority      = 0
	incomingPriority = 50
)

var errSimulator = errors.New("simulator failure")

type scheduleWorkloadCall struct {
	consumedCandidates []workload.Reference
	simulateEmpty      bool
}

// simulationStep scripts a single ScheduleWorkload call in testSimulator.
type simulationStep struct {
	podPlacements simulator.PodPlacements
	// nodeVictims are the workloads whose pods must be evicted from nodes for
	// podPlacements to succeed. When a PreemptionFilter is passed, testSimulator
	// may also preempt additional candidates to satisfy MayFit() and reprieve
	// non-node victims in reverse order, producing SchedulingResult.PreemptionVictims.
	nodeVictims []workload.Reference
	err         error
}

func (s simulationStep) allPodsPlaced() bool {
	if s.err != nil || len(s.podPlacements) == 0 {
		return false
	}
	for _, p := range s.podPlacements {
		if !p.IsSuccess() {
			return false
		}
	}
	return true
}

func stepFromSchedulingResult(res simulator.SchedulingResult) simulationStep {
	return simulationStep{
		podPlacements: res.PodPlacements,
		nodeVictims:   res.PreemptionVictims,
		err:           res.Error,
	}
}

type testSimulator struct {
	simulator.SchedulerSimulator

	steps                     []simulationStep
	receivedCalls             []scheduleWorkloadCall
	scheduledPods             []*corev1.Pod
	addedPGs                  []*schedulingv1beta1.PodGroup
	removedPGs                []*schedulingv1beta1.PodGroup
	addedCPGs                 []*schedulingv1alpha3.CompositePodGroup
	removedCPGs               []*schedulingv1alpha3.CompositePodGroup
	failAddPGAt, failAddCPGAt int
	addPGCalls, addCPGCalls   int
	removeErr                 error
}

var _ simulator.SchedulerSimulator = (*testSimulator)(nil)

func (s *testSimulator) nextStep() simulationStep {
	idx := len(s.receivedCalls)
	switch {
	case idx < len(s.steps):
		return s.steps[idx]
	case len(s.steps) > 0:
		return s.steps[len(s.steps)-1]
	default:
		return simulationStep{}
	}
}

func (s *testSimulator) ScheduleWorkload(_ context.Context, pods []*corev1.Pod, opts ...simulator.ScheduleOption) simulator.SchedulingResult {
	s.scheduledPods = append(s.scheduledPods, pods...)
	step := s.nextStep()
	scheduleOpts := simulator.BuildScheduleOptions(opts...)

	victims := slices.Clone(step.nodeVictims)
	var consumedCandidates []workload.Reference
	if scheduleOpts.PreemptionCandidates != nil {
		allPlaced := step.allPodsPlaced()
		var nodeVictimsSeen bool
		consumedCandidates, nodeVictimsSeen = consumePreemptionCandidates(
			scheduleOpts.PreemptionCandidates,
			scheduleOpts.PreemptionFilter,
			step.nodeVictims,
			allPlaced,
		)
		if allPlaced && nodeVictimsSeen && scheduleOpts.PreemptionFilter != nil {
			victims = reprievePreemptionCandidates(consumedCandidates, step.nodeVictims, scheduleOpts.PreemptionFilter)
		}
	}

	s.receivedCalls = append(s.receivedCalls, scheduleWorkloadCall{
		consumedCandidates: consumedCandidates,
		simulateEmpty:      scheduleOpts.SimulateEmpty,
	})
	return simulator.SchedulingResult{
		PodPlacements:     step.podPlacements,
		PreemptionVictims: victims,
		Error:             step.err,
	}
}

// consumePreemptionCandidates emulates scheduler-library's lazy prefix search over
// PreemptionCandidates: candidates are pulled one by one (populating PreemptionStrategy's
// internal state and removing each candidate from the quota snapshot via PreemptionFilter)
// until both node-level placement (nodeVictims) and quota (pf.MayFit()) are satisfied.
func consumePreemptionCandidates(
	candidates iter.Seq[workload.Reference],
	pf simulator.PreemptionFilter,
	nodeVictims []workload.Reference,
	allPlaced bool,
) ([]workload.Reference, bool) {
	var consumed []workload.Reference
	seen := sets.New[workload.Reference]()
	for wlKey := range candidates {
		consumed = append(consumed, wlKey)
		seen.Insert(wlKey)
		if pf != nil {
			pf.PreemptWorkload(wlKey)
		}
		if allPlaced && seen.HasAll(nodeVictims...) && (pf == nil || pf.MayFit()) {
			return consumed, true
		}
	}
	return consumed, seen.HasAll(nodeVictims...)
}

// reprievePreemptionCandidates emulates scheduler-library's post-placement reprieval pass:
// iterating backward over consumed candidates, any candidate needed for node placement stays
// preempted, while quota-only candidates are unpreempted and kept reprieved if pf.MayFit()
// still holds without them.
func reprievePreemptionCandidates(
	consumedCandidates []workload.Reference,
	nodeVictims []workload.Reference,
	pf simulator.PreemptionFilter,
) []workload.Reference {
	requiredOnNodes := sets.New(nodeVictims...)
	var finalPreempted []workload.Reference
	for _, wlKey := range slices.Backward(consumedCandidates) {
		if requiredOnNodes.Has(wlKey) {
			finalPreempted = append(finalPreempted, wlKey)
			continue
		}
		pf.UnpreemptWorkload(wlKey)
		if !pf.MayFit() {
			pf.PreemptWorkload(wlKey)
			finalPreempted = append(finalPreempted, wlKey)
		}
	}
	slices.Reverse(finalPreempted)
	return finalPreempted
}

func (s *testSimulator) AddPodGroup(ctx context.Context, pg *schedulingv1beta1.PodGroup) error {
	s.addPGCalls++
	if s.addPGCalls == s.failAddPGAt {
		return errSimulator
	}
	if s.SchedulerSimulator != nil {
		if err := s.SchedulerSimulator.AddPodGroup(ctx, pg); err != nil {
			return err
		}
	}
	s.addedPGs = append(s.addedPGs, pg)
	return nil
}

func (s *testSimulator) RemovePodGroup(ctx context.Context, pg *schedulingv1beta1.PodGroup) error {
	s.removedPGs = append(s.removedPGs, pg)
	if s.removeErr != nil {
		return s.removeErr
	}
	if s.SchedulerSimulator != nil {
		return s.SchedulerSimulator.RemovePodGroup(ctx, pg)
	}
	return nil
}

func (s *testSimulator) AddCompositePodGroup(ctx context.Context, cpg *schedulingv1alpha3.CompositePodGroup) error {
	s.addCPGCalls++
	if s.addCPGCalls == s.failAddCPGAt {
		return errSimulator
	}
	if s.SchedulerSimulator != nil {
		if err := s.SchedulerSimulator.AddCompositePodGroup(ctx, cpg); err != nil {
			return err
		}
	}
	s.addedCPGs = append(s.addedCPGs, cpg)
	return nil
}

func (s *testSimulator) RemoveCompositePodGroup(ctx context.Context, cpg *schedulingv1alpha3.CompositePodGroup) error {
	s.removedCPGs = append(s.removedCPGs, cpg)
	if s.removeErr != nil {
		return s.removeErr
	}
	if s.SchedulerSimulator != nil {
		return s.SchedulerSimulator.RemoveCompositePodGroup(ctx, cpg)
	}
	return nil
}

// podKey returns the key of the virtual Pod which the planner builds for the
// given replica of the incoming workload's PodSet. It uses CandidateVirtualPodsForPodSet
// to ensure the keys of the predefined PodPlacements match the Pods
// passed to ScheduleWorkload.
func podKey(psName kueue.PodSetReference, replicaIdx int) client.ObjectKey {
	wl := &kueue.Workload{Name: incomingName, Namespace: testNamespace}
	ps := &kueue.PodSet{Name: psName}
	pods, err := wascache.CandidateVirtualPodsForPodSet(wl, ps, int32(replicaIdx+1), wascache.CandidatePodOptions{})
	if err != nil {
		panic(fmt.Sprintf("building virtual Pods for PodSet %q: %v", psName, err))
	}
	return client.ObjectKeyFromObject(pods.Pods()[replicaIdx])
}

// newTestSnapshot builds a snapshot with:
//   - a TAS flavor per given FlavorQuotas, all sharing the same topology,
//   - a two-level topology: one block with two nodes, 8 CPU each,
//     matching only the testFlavor's node labels,
//   - a ClusterQueue with a single ResourceGroup built from the given
//     FlavorQuotas, in order, that allows preempting lower-priority
//     workloads within the ClusterQueue.
//
// An admitted lower-priority workload, "victim", occupies 2 CPU of node-1
// in testFlavor, so the given FlavorQuotas must include testFlavor.
func newTestSnapshot(ctx context.Context, t *testing.T, log logr.Logger, flavorQuotas ...kueue.FlavorQuotas) *schdcache.Snapshot {
	t.Helper()

	simFactory, err := wascache.NewWASSimulatorFactory(ctx, nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}
	cache := schdcache.New(utiltesting.NewFakeClient(), schdcache.WithSimulatorFactory(simulatortesting.WrapFactoryForTest(t, simFactory)))
	for _, fq := range flavorQuotas {
		cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(fq.Name)).
			NodeLabel("tas", string(fq.Name)).TopologyName("topology").Obj())
	}
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(testBlockLabel, corev1.LabelHostname).Obj())
	for _, node := range []string{testNode1, testNode2} {
		cache.TASCache().SyncNode(testingnode.MakeNode(node).
			Label("tas", testFlavor).
			Label(testBlockLabel, testBlock).
			Label(corev1.LabelHostname, node).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(testNodeCPUs),
				corev1.ResourcePods: resource.MustParse("32"),
			}).
			Ready().
			Obj())
	}
	if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue(testCQ).
		Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		ResourceGroup(flavorQuotas...).
		Obj()); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	victim := utiltestingapi.MakeWorkload(victimName, testNamespace).
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "2").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(testCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, testFlavor, "2").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{testNode1}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	if !cache.AddOrUpdateWorkload(ctx, log, victim) {
		t.Fatalf("adding workload %q to the cache", victimName)
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}
	return snapshot
}

// cpuQuota returns the FlavorQuotas of the given flavor with the given CPU quota.
func cpuQuota(flavor kueue.ResourceFlavorReference, quota string) kueue.FlavorQuotas {
	return *utiltestingapi.MakeFlavorQuotas(string(flavor)).Resource(corev1.ResourceCPU, quota).Obj()
}

func freeCapacity(t *testing.T, snapshot *schdcache.Snapshot) string {
	t.Helper()
	got, err := snapshot.ClusterQueue(testCQ).TASFlavors[testFlavor].SerializeFreeCapacityPerDomain()
	if err != nil {
		t.Fatalf("serializing TAS free capacity: %v", err)
	}
	return got
}

// onNodes builds the expected hostname-level topology assignment.
// Domains must be listed in the topology order (i.e. sorted by node name).
func onNodes(domains ...tas.TopologyDomainAssignment) *tas.TopologyAssignment {
	return &utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
		Domains(domains...).
		TopologyAssignment
}

func domain(node string, count int32) tas.TopologyDomainAssignment {
	return utiltestingapi.MakeTopologyDomainAssignment([]string{node}, count).Obj()
}

type testPodSet struct {
	name  kueue.PodSetReference
	count int
	// cpu is the CPU requested by a single pod of the PodSet.
	cpu string
	// requiredLevel is the required topology level of the PodSet.
	// Defaults to hostname.
	requiredLevel string
	podSetGroup   string
}

func podFailure(psName kueue.PodSetReference, replicaIdx int, reason string) string {
	return fmt.Sprintf("pod: %s, failure reason: %s", podKey(psName, replicaIdx), reason)
}

var podSetAssignmentCmpOpts = cmp.Options{
	cmpopts.IgnoreFields(
		flavorassigner.PodSetAssignment{},
		"Flavors",
		"Requests",
		"Count",
	),
	// The per-flavor reasons are verbose quota messages already covered by
	// the flavor assigner tests.
	cmpopts.IgnoreFields(flavorassigner.FlavorAssignmentAttempt{}, "Reasons"),
	cmp.AllowUnexported(flavorassigner.Status{}),
	cmpopts.EquateErrors(),
	cmpopts.SortSlices(func(a, b string) bool { return a < b }),
	cmpopts.EquateEmpty(),
}

// TestPlan runs Plan with the real flavor assigner and a test SchedulerLibrary.
// The initial assignment is computed by the flavor assigner, as in the scheduler,
// while each test case defines what ScheduleWorkload returns.
func TestPlan(t *testing.T) {
	errSchedule := errors.New("schedule library failure")
	errPlacement := errors.New("pod placement error")
	reasonInsufficientCPU := "Insufficient cpu"
	reasonNodeAffinity := "node(s) didn't match Pod's node affinity"

	type addedPodGroups struct{ cpgs, pgs int }
	groupedPodSets := []testPodSet{
		{name: "psA1", count: 2, cpu: "1", podSetGroup: "group1"},
		{name: "psA2", count: 2, cpu: "1", podSetGroup: "group1"},
		{name: "psB", count: 1, cpu: "1"},
	}
	groupedPodSetsUnchanged := []flavorassigner.PodSetAssignment{
		{Name: "psA1", FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}}},
		{Name: "psA2", FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}}},
		{Name: "psB", FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}}},
	}

	cases := map[string]struct {
		// flavorQuotas are the ClusterQueue's flavors, in order. See newTestSnapshot.
		flavorQuotas   []kueue.FlavorQuotas
		podSets        []testPodSet
		unhealthyNodes []string
		// initialMode documents the quota-based mode computed by the flavor assigner.
		initialMode flavorassigner.FlavorAssignmentMode
		// When set as Nil, ScheduleWorkload is expected not to be called.
		// PreemptionVictims specifies node-level victims required to place pods;
		// when PreemptionFilter is passed, testSimulator also computes quota victims.
		schedulingResult *simulator.SchedulingResult
		// preemptionResult, when set, scripts the node-level outcome of the preemption
		// ScheduleWorkload call after initial Fit simulation fails.
		preemptionResult *simulator.SchedulingResult
		// emptyClusterResult, when set, is the result returned by the ScheduleWorkload call
		// with WithSimulateEmpty(true) after preemption candidate simulation fails.
		emptyClusterResult *simulator.SchedulingResult
		// failAddCPGAt and failAddPGAt make the N-th Add call fail, counting from 1. 0 means no failure.
		failAddCPGAt, failAddPGAt int
		removeErr                 error

		wantMode        flavorassigner.FlavorAssignmentMode
		wantFit         bool
		wantErrs        []string
		wantNoFitReason string
		// wantCalls, when set, checks the ScheduleWorkload calls made by Plan.
		wantCalls []scheduleWorkloadCall
		// wantPreemptionTargets checks the workload keys of the PreemptionTargets returned in Plan.
		wantPreemptionTargets []workload.Reference
		// wantResolvedNoFitReason configures what should be the NoFitReason
		// the Assignemtn resolves to when the UnadmittedWorkloadsObservability
		// FG ius enabled.
		// When set the UnadmittedWorkloadsObservability feature will be enabled in the test.
		wantResolvedNoFitReason string
		wantPodSets             []flavorassigner.PodSetAssignment
		wantAdded               *addedPodGroups
	}{
		"initial assignment does not fit the quota: returned as is, without scheduling": {
			flavorQuotas:            []kueue.FlavorQuotas{cpuQuota(testFlavor, "3")},
			podSets:                 []testPodSet{{name: kueue.DefaultPodSetName, count: 1, cpu: "4"}},
			initialMode:             flavorassigner.NoFit,
			wantMode:                flavorassigner.NoFit,
			wantNoFitReason:         kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
			wantResolvedNoFitReason: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name: kueue.DefaultPodSetName,
				Status: *flavorassigner.NewStatus(
					"insufficient quota for cpu in flavor tas-flavor, previously considered podsets requests (0) + current podset request (4) > maximum capacity (3)",
				),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{
					{Flavor: testFlavor, Mode: flavorassigner.NoFit, NoFitReason: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota},
				},
			}},
		},
		"initial assignment requires preemption and ScheduleWorkload succeeds: fits": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "3")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 1, cpu: "2"}},
			initialMode:  flavorassigner.Preempt,
			schedulingResult: &simulator.SchedulingResult{
				PodPlacements: simulator.PodPlacements{
					podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
				},
				PreemptionVictims: []workload.Reference{workload.NewReference(testNamespace, victimName)},
			},
			wantMode: flavorassigner.Preempt,
			wantFit:  true,
			wantCalls: []scheduleWorkloadCall{
				{consumedCandidates: []workload.Reference{workload.NewReference(testNamespace, victimName)}},
			},
			wantPreemptionTargets: []workload.Reference{workload.NewReference(testNamespace, victimName)},
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:               kueue.DefaultPodSetName,
				Status:             *flavorassigner.NewStatus("insufficient unused quota for cpu in flavor tas-flavor, 1 more needed"),
				TopologyAssignment: onNodes(domain(testNode1, 1)),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{
					Flavor:                testFlavor,
					Mode:                  flavorassigner.Preempt,
					PreemptionPossibility: new(policy.Preempt),
				}},
			}},
		},
		"initial assignment requires preemption and ScheduleWorkload returns unknown victim: planning error": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "3")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 1, cpu: "2"}},
			initialMode:  flavorassigner.Preempt,
			schedulingResult: &simulator.SchedulingResult{
				PodPlacements: simulator.PodPlacements{
					podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
				},
				PreemptionVictims: []workload.Reference{workload.NewReference(testNamespace, "unknown-victim")},
			},
			wantMode: flavorassigner.Preempt,
			wantErrs: []string{`preempted workload "default/unknown-victim" is not a candidate in this preemption strategy`},
			wantCalls: []scheduleWorkloadCall{
				{consumedCandidates: []workload.Reference{workload.NewReference(testNamespace, victimName)}},
			},
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:   kueue.DefaultPodSetName,
				Status: *flavorassigner.NewStatus("insufficient unused quota for cpu in flavor tas-flavor, 1 more needed"),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{
					Flavor:                testFlavor,
					Mode:                  flavorassigner.Preempt,
					PreemptionPossibility: new(policy.Preempt),
				}},
			}},
		},
		"initial assignment requires preemption and ScheduleWorkload succeeds on free node without node-level victims: fits": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "3")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 1, cpu: "2"}},
			initialMode:  flavorassigner.Preempt,
			schedulingResult: &simulator.SchedulingResult{
				PodPlacements: simulator.PodPlacements{
					podKey(kueue.DefaultPodSetName, 0): {Node: testNode2},
				},
			},
			wantMode: flavorassigner.Preempt,
			wantFit:  true,
			wantCalls: []scheduleWorkloadCall{
				{consumedCandidates: []workload.Reference{workload.NewReference(testNamespace, victimName)}},
			},
			wantPreemptionTargets: []workload.Reference{workload.NewReference(testNamespace, victimName)},
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:               kueue.DefaultPodSetName,
				Status:             *flavorassigner.NewStatus("insufficient unused quota for cpu in flavor tas-flavor, 1 more needed"),
				TopologyAssignment: onNodes(domain(testNode2, 1)),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{
					Flavor:                testFlavor,
					Mode:                  flavorassigner.Preempt,
					PreemptionPossibility: new(policy.Preempt),
				}},
			}},
		},
		"initial assignment requires preemption, ScheduleWorkload fails with candidates but succeeds on empty cluster: keeps Preempt mode and reserves topology": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "3")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 1, cpu: "2"}},
			initialMode:  flavorassigner.Preempt,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Reasons: []string{reasonInsufficientCPU}},
			}},
			emptyClusterResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
			}},
			wantMode: flavorassigner.Preempt,
			wantFit:  false,
			wantCalls: []scheduleWorkloadCall{
				{consumedCandidates: []workload.Reference{workload.NewReference(testNamespace, victimName)}},
				{simulateEmpty: true},
			},
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:               kueue.DefaultPodSetName,
				Status:             *flavorassigner.NewStatus("insufficient unused quota for cpu in flavor tas-flavor, 1 more needed"),
				TopologyAssignment: onNodes(domain(testNode1, 1)),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{
					Flavor:                testFlavor,
					Mode:                  flavorassigner.Preempt,
					PreemptionPossibility: new(policy.Preempt),
				}},
			}},
		},
		"initial assignment requires preemption and ScheduleWorkload fails even on empty cluster: does not fit": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "3")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 1, cpu: "2"}},
			initialMode:  flavorassigner.Preempt,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Reasons: []string{reasonInsufficientCPU}},
			}},
			emptyClusterResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Reasons: []string{reasonInsufficientCPU}},
			}},
			wantMode:                flavorassigner.NoFit,
			wantNoFitReason:         kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantResolvedNoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantCalls: []scheduleWorkloadCall{
				{consumedCandidates: []workload.Reference{workload.NewReference(testNamespace, victimName)}},
				{simulateEmpty: true},
			},
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name: kueue.DefaultPodSetName,
				Status: *flavorassigner.NewStatus(
					podFailure(kueue.DefaultPodSetName, 0, reasonInsufficientCPU),
				).WithNoFitReason(kueue.WorkloadQuotaReservedReasonSimulationFailed),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{
					Flavor:                testFlavor,
					Mode:                  flavorassigner.NoFit,
					PreemptionPossibility: new(policy.Preempt),
					NoFitReason:           kueue.WorkloadQuotaReservedReasonSimulationFailed,
				}},
			}},
		},
		"initial assignment fits quota, ScheduleWorkload fails initially but succeeds with preemption: demotes to Preempt and fits": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 1, cpu: "2"}},
			initialMode:  flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Reasons: []string{reasonInsufficientCPU}},
			}},
			preemptionResult: &simulator.SchedulingResult{
				PodPlacements: simulator.PodPlacements{
					podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
				},
				PreemptionVictims: []workload.Reference{workload.NewReference(testNamespace, victimName)},
			},
			wantMode: flavorassigner.Preempt,
			wantFit:  true,
			wantCalls: []scheduleWorkloadCall{
				{},
				{consumedCandidates: []workload.Reference{workload.NewReference(testNamespace, victimName)}},
			},
			wantPreemptionTargets: []workload.Reference{workload.NewReference(testNamespace, victimName)},
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:               kueue.DefaultPodSetName,
				Status:             *flavorassigner.NewStatus(podFailure(kueue.DefaultPodSetName, 0, reasonInsufficientCPU)),
				TopologyAssignment: onNodes(domain(testNode1, 1)),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{
					Flavor: testFlavor,
					Mode:   flavorassigner.Fit,
				}},
			}},
		},
		"initial assignment fits quota, ScheduleWorkload fails initially and with candidates but succeeds on empty cluster: demotes to Preempt and reserves topology": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 1, cpu: "2"}},
			initialMode:  flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Reasons: []string{reasonInsufficientCPU}},
			}},
			preemptionResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Reasons: []string{reasonInsufficientCPU}},
			}},
			emptyClusterResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
			}},
			wantMode: flavorassigner.Preempt,
			wantFit:  false,
			wantCalls: []scheduleWorkloadCall{
				{},
				{consumedCandidates: []workload.Reference{workload.NewReference(testNamespace, victimName)}},
				{simulateEmpty: true},
			},
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:               kueue.DefaultPodSetName,
				Status:             *flavorassigner.NewStatus(podFailure(kueue.DefaultPodSetName, 0, reasonInsufficientCPU)),
				TopologyAssignment: onNodes(domain(testNode1, 1)),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{
					Flavor: testFlavor,
					Mode:   flavorassigner.Fit,
				}},
			}},
		},
		"initial assignment requires preemption and workload has unhealthy nodes: skips preemption simulation": {
			flavorQuotas:   []kueue.FlavorQuotas{cpuQuota(testFlavor, "3")},
			podSets:        []testPodSet{{name: kueue.DefaultPodSetName, count: 1, cpu: "2"}},
			unhealthyNodes: []string{testNode1},
			initialMode:    flavorassigner.Preempt,
			wantMode:       flavorassigner.Preempt,
			wantFit:        false,
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:   kueue.DefaultPodSetName,
				Status: *flavorassigner.NewStatus("insufficient unused quota for cpu in flavor tas-flavor, 1 more needed"),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{
					Flavor:                testFlavor,
					Mode:                  flavorassigner.Preempt,
					PreemptionPossibility: new(policy.Preempt),
				}},
			}},
		},
		"initial assignment fits quota, ScheduleWorkload fails and workload has unhealthy nodes: skips preemption and does not fit": {
			flavorQuotas:   []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:        []testPodSet{{name: kueue.DefaultPodSetName, count: 1, cpu: "2"}},
			unhealthyNodes: []string{testNode1},
			initialMode:    flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Reasons: []string{reasonInsufficientCPU}},
			}},
			wantMode:                flavorassigner.NoFit,
			wantNoFitReason:         kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantResolvedNoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantCalls:               []scheduleWorkloadCall{{}},
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name: kueue.DefaultPodSetName,
				Status: *flavorassigner.NewStatus(
					podFailure(kueue.DefaultPodSetName, 0, reasonInsufficientCPU),
				).WithNoFitReason(kueue.WorkloadQuotaReservedReasonSimulationFailed),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{
					Flavor:      testFlavor,
					Mode:        flavorassigner.NoFit,
					NoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed,
				}},
			}},
		},
		"ScheduleWorkload fails completely: planning error": {
			flavorQuotas:     []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:          []testPodSet{{name: kueue.DefaultPodSetName, count: 2, cpu: "1"}},
			initialMode:      flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{Error: errSchedule},
			wantMode:         flavorassigner.Fit,
			wantErrs:         []string{"failed to schedule workload: " + errSchedule.Error()},
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:                     kueue.DefaultPodSetName,
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}},
			}},
		},
		"no virtual pods to schedule: initial assignment returned unchanged, without scheduling": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 0, cpu: "1"}},
			initialMode:  flavorassigner.Fit,
			wantMode:     flavorassigner.Fit,
			wantFit:      true,
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:                     kueue.DefaultPodSetName,
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}},
			}},
		},
		"all pods placed on a single node: fits": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 2, cpu: "1"}},
			initialMode:  flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
				podKey(kueue.DefaultPodSetName, 1): {Node: testNode1},
			}},
			wantMode: flavorassigner.Fit,
			wantFit:  true,
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:                     kueue.DefaultPodSetName,
				TopologyAssignment:       onNodes(domain(testNode1, 2)),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}},
			}},
		},
		"pods spread across nodes: fits, with a domain per node": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 3, cpu: "1", requiredLevel: testBlockLabel}},
			initialMode:  flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Node: testNode2},
				podKey(kueue.DefaultPodSetName, 1): {Node: testNode1},
				podKey(kueue.DefaultPodSetName, 2): {Node: testNode2},
			}},
			wantMode: flavorassigner.Fit,
			wantFit:  true,
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name:                     kueue.DefaultPodSetName,
				TopologyAssignment:       onNodes(domain(testNode1, 1), domain(testNode2, 2)),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}},
			}},
		},
		"a pod fails to be scheduled: the whole PodSet does not fit": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 2, cpu: "1"}},
			initialMode:  flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
				podKey(kueue.DefaultPodSetName, 1): {Reasons: []string{reasonInsufficientCPU}},
			}},
			wantMode:                flavorassigner.NoFit,
			wantNoFitReason:         kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantResolvedNoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name: kueue.DefaultPodSetName,
				Status: *flavorassigner.NewStatus(
					podFailure(kueue.DefaultPodSetName, 1, reasonInsufficientCPU),
				).WithNoFitReason(kueue.WorkloadQuotaReservedReasonSimulationFailed),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{
					{Flavor: testFlavor, Mode: flavorassigner.NoFit, NoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed},
				},
			}},
		},
		"a pod placement errors out: the whole PodSet does not fit and reports the error": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 2, cpu: "1"}},
			initialMode:  flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Error: errPlacement},
				podKey(kueue.DefaultPodSetName, 1): {Node: testNode1},
			}},
			wantMode:                flavorassigner.NoFit,
			wantNoFitReason:         kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantResolvedNoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantCalls:               []scheduleWorkloadCall{{}},
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name: kueue.DefaultPodSetName,
				Status: *flavorassigner.NewStatus().
					WithError(errPlacement).
					WithNoFitReason(kueue.WorkloadQuotaReservedReasonSimulationFailed),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{
					{Flavor: testFlavor, Mode: flavorassigner.NoFit, NoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed},
				},
			}},
		},
		"multiple PodSets, all pods placed: fits, with a topology assignment per PodSet": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets: []testPodSet{
				{name: "leader", count: 1, cpu: "1"},
				{name: "workers", count: 2, cpu: "1"},
			},
			initialMode: flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey("leader", 0):  {Node: testNode2},
				podKey("workers", 0): {Node: testNode1},
				podKey("workers", 1): {Node: testNode1},
			}},
			wantMode: flavorassigner.Fit,
			wantFit:  true,
			wantPodSets: []flavorassigner.PodSetAssignment{
				{
					Name:                     "leader",
					TopologyAssignment:       onNodes(domain(testNode2, 1)),
					FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}},
				},
				{
					Name:                     "workers",
					TopologyAssignment:       onNodes(domain(testNode1, 2)),
					FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}},
				},
			},
			wantAdded: &addedPodGroups{cpgs: 1, pgs: 2},
		},
		"multiple PodSets, one fails: the workload does not fit": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets: []testPodSet{
				{name: "leader", count: 1, cpu: "1"},
				{name: "workers", count: 2, cpu: "1"},
			},
			initialMode: flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey("leader", 0):  {Node: testNode2},
				podKey("workers", 0): {Node: testNode1},
				podKey("workers", 1): {Reasons: []string{reasonNodeAffinity}},
			}},
			wantMode:                flavorassigner.NoFit,
			wantNoFitReason:         kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantResolvedNoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed,
			// Like in the native planner, no PodSet gets a topology assignment,
			// including the ones which got placed.
			wantPodSets: []flavorassigner.PodSetAssignment{
				{
					Name: "leader",
					// Only the attempts of the failed PodSet are marked.
					FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}},
				},
				{
					Name: "workers",
					Status: *flavorassigner.NewStatus(
						podFailure("workers", 1, reasonNodeAffinity),
					).WithNoFitReason(kueue.WorkloadQuotaReservedReasonSimulationFailed),
					FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{
						{Flavor: testFlavor, Mode: flavorassigner.NoFit, NoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed},
					},
				},
			},
		},
		"all pods fail to be scheduled: does not fit": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 2, cpu: "1"}},
			initialMode:  flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Reasons: []string{reasonInsufficientCPU}},
				podKey(kueue.DefaultPodSetName, 1): {Reasons: []string{reasonInsufficientCPU}},
			}},
			wantMode:                flavorassigner.NoFit,
			wantNoFitReason:         kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantResolvedNoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name: kueue.DefaultPodSetName,
				Status: *flavorassigner.NewStatus(
					podFailure(kueue.DefaultPodSetName, 0, reasonInsufficientCPU),
					podFailure(kueue.DefaultPodSetName, 1, reasonInsufficientCPU),
				).WithNoFitReason(kueue.WorkloadQuotaReservedReasonSimulationFailed),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{
					{Flavor: testFlavor, Mode: flavorassigner.NoFit, NoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed},
				},
			}},
		},
		"multiple flavors, simulation fails on the selected flavor: resolved as SimulationFailed": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testNoFitFlavor, "1"), cpuQuota(testFlavor, "20")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 2, cpu: "1"}},
			initialMode:  flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
				podKey(kueue.DefaultPodSetName, 1): {Reasons: []string{reasonInsufficientCPU}},
			}},
			wantMode:                flavorassigner.NoFit,
			wantNoFitReason:         kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantResolvedNoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name: kueue.DefaultPodSetName,
				Status: *flavorassigner.NewStatus(
					podFailure(kueue.DefaultPodSetName, 1, reasonInsufficientCPU),
				).WithNoFitReason(kueue.WorkloadQuotaReservedReasonSimulationFailed),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{
					{Flavor: testNoFitFlavor, Mode: flavorassigner.NoFit, NoFitReason: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota},
					{Flavor: testFlavor, Mode: flavorassigner.NoFit, NoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed},
				},
			}},
		},
		"a pod fails to be scheduled: flavor attempts are not marked": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      []testPodSet{{name: kueue.DefaultPodSetName, count: 2, cpu: "1"}},
			initialMode:  flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
				podKey(kueue.DefaultPodSetName, 1): {Reasons: []string{reasonInsufficientCPU}},
			}},
			wantMode:        flavorassigner.NoFit,
			wantNoFitReason: kueue.WorkloadQuotaReservedReasonSimulationFailed,
			wantPodSets: []flavorassigner.PodSetAssignment{{
				Name: kueue.DefaultPodSetName,
				Status: *flavorassigner.NewStatus(
					podFailure(kueue.DefaultPodSetName, 1, reasonInsufficientCPU),
				).WithNoFitReason(kueue.WorkloadQuotaReservedReasonSimulationFailed),
				FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}},
			}},
		},
		"first CompositePodGroup fails to be added: planning error, nothing to clean up": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      groupedPodSets,
			initialMode:  flavorassigner.Fit,
			failAddCPGAt: 1,
			wantMode:     flavorassigner.Fit,
			wantErrs:     []string{"virtualization error: unable to add composite pod group"},
			wantPodSets:  groupedPodSetsUnchanged,
			wantAdded:    &addedPodGroups{},
		},
		"first PodGroup fails to be added: planning error, all CompositePodGroups removed": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      groupedPodSets,
			initialMode:  flavorassigner.Fit,
			failAddPGAt:  1,
			wantMode:     flavorassigner.Fit,
			wantErrs:     []string{"virtualization error: unable to add pod group"},
			wantPodSets:  groupedPodSetsUnchanged,
			wantAdded:    &addedPodGroups{cpgs: 1},
		},
		"last PodGroup fails to be added: planning error, all added groups removed": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      groupedPodSets,
			initialMode:  flavorassigner.Fit,
			failAddPGAt:  2,
			wantMode:     flavorassigner.Fit,
			wantErrs:     []string{"virtualization error: unable to add pod group"},
			wantPodSets:  groupedPodSetsUnchanged,
			wantAdded:    &addedPodGroups{cpgs: 1, pgs: 1},
		},
		"PodGroup fails to be added and the groups fail to be removed: planning error": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets:      groupedPodSets,
			initialMode:  flavorassigner.Fit,
			failAddPGAt:  2,
			removeErr:    errSimulator,
			wantMode:     flavorassigner.Fit,
			wantErrs: []string{
				"virtualization error: unable to add pod group",
				"unable to remove pod group",
				"unable to remove composite pod group",
			},
			wantPodSets: groupedPodSetsUnchanged,
			wantAdded:   &addedPodGroups{cpgs: 1, pgs: 1},
		},
		"groups fail to be removed after scheduling: planning error": {
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "20")},
			podSets: []testPodSet{
				{name: "leader", count: 1, cpu: "1"},
				{name: "workers", count: 2, cpu: "1"},
			},
			initialMode: flavorassigner.Fit,
			schedulingResult: &simulator.SchedulingResult{PodPlacements: simulator.PodPlacements{
				podKey("leader", 0):  {Node: testNode2},
				podKey("workers", 0): {Node: testNode1},
				podKey("workers", 1): {Node: testNode1},
			}},
			removeErr: errSimulator,
			wantMode:  flavorassigner.Fit,
			wantErrs: []string{
				"virtualization error: unable to remove pod group",
				"unable to remove composite pod group",
			},
			wantPodSets: []flavorassigner.PodSetAssignment{
				{
					Name:                     "leader",
					TopologyAssignment:       onNodes(domain(testNode2, 1)),
					FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}},
				},
				{
					Name:                     "workers",
					TopologyAssignment:       onNodes(domain(testNode1, 2)),
					FlavorAssignmentAttempts: []flavorassigner.FlavorAssignmentAttempt{{Flavor: testFlavor, Mode: flavorassigner.Fit}},
				},
			},
			wantAdded: &addedPodGroups{cpgs: 1, pgs: 2},
		},
	}

	for name, tc := range cases {
		observability := tc.wantResolvedNoFitReason != ""
		if !observability {
			name = "UnadmittedWorkloadsObservability disabled, " + name
		}
		t.Run(name, func(t *testing.T) {
			// Given
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.SchedulerLibraryDeepIntegration:  true,
				features.UnadmittedWorkloadsObservability: observability,
			})

			log := testr.New(t)
			ctx := ctrllog.IntoContext(t.Context(), log)
			snapshot := newTestSnapshot(ctx, t, log, tc.flavorQuotas...)
			testSim := &testSimulator{
				SchedulerSimulator: snapshot.DeepSimulator,
				failAddCPGAt:       tc.failAddCPGAt,
				failAddPGAt:        tc.failAddPGAt,
				removeErr:          tc.removeErr,
			}
			if tc.schedulingResult != nil {
				firstStep := stepFromSchedulingResult(*tc.schedulingResult)
				testSim.steps = []simulationStep{firstStep}
				if tc.preemptionResult != nil {
					testSim.steps = append(testSim.steps, stepFromSchedulingResult(*tc.preemptionResult))
				}
				if tc.emptyClusterResult != nil {
					testSim.steps = append(testSim.steps, stepFromSchedulingResult(*tc.emptyClusterResult))
				}
				if len(testSim.steps) == 1 && tc.initialMode == flavorassigner.Fit && tc.wantMode == flavorassigner.NoFit && len(tc.unhealthyNodes) == 0 && tc.wantCalls == nil {
					// When initial Fit placement fails without errors, Plan demotes to Preempt and
					// retries twice (first with preemption candidates, then on an empty cluster).
					// For failure test cases that only specify a single schedulingResult,
					// reuse that same failure result for both fallback calls.
					testSim.steps = append(testSim.steps, firstStep, firstStep)
				}
			}
			snapshot.DeepSimulator = testSim

			var podSets []kueue.PodSet
			for _, ps := range tc.podSets {
				requiredLevel := ps.requiredLevel
				if requiredLevel == "" {
					requiredLevel = corev1.LabelHostname
				}
				psWrapper := utiltestingapi.MakePodSet(ps.name, ps.count).
					RequiredTopologyRequest(requiredLevel).
					Request(corev1.ResourceCPU, ps.cpu)
				if ps.podSetGroup != "" {
					psWrapper.PodSetGroup(ps.podSetGroup)
				}
				podSets = append(podSets, *psWrapper.Obj())
			}
			wl := workload.NewInfo(log, utiltestingapi.MakeWorkload(incomingName, testNamespace).
				Priority(incomingPriority).
				UnhealthyNodes(tc.unhealthyNodes...).
				PodSets(podSets...).
				Obj())
			wl.ClusterQueue = testCQ

			preemptor := preemption.New(
				utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
				clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
			)
			assigner := flavorassigner.New(
				wl, snapshot.ClusterQueue(testCQ), snapshot.ResourceFlavors, false,
				preemption.NewOracle(preemptor, snapshot), nil,
				configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
			)
			initialAssignment := assigner.AssignFlavors(ctx, log, nil)
			if initialMode := initialAssignment.RepresentativeMode(); initialMode != tc.initialMode {
				t.Fatalf("AssignFlavors() misconfigured - incorrect initial mode: want %v, got %v", tc.initialMode, initialMode)
			}
			freeCapacityBefore := freeCapacity(t, snapshot)

			// When
			planner := NewPlanner(wl, snapshot, preemptor)
			gotPlan := planner.Plan(ctx, &initialAssignment)

			// Then
			if gotPlan.Assignment != &initialAssignment {
				t.Errorf("Plan() returned a different assignment object than the initial one")
			}
			wantCallCount := len(testSim.steps)
			if len(testSim.receivedCalls) != wantCallCount {
				t.Errorf("Plan() called ScheduleWorkload unexpected number of times: want %d, got %d", wantCallCount, len(testSim.receivedCalls))
			}
			if tc.wantCalls != nil {
				if diff := cmp.Diff(tc.wantCalls, testSim.receivedCalls, cmp.AllowUnexported(scheduleWorkloadCall{})); diff != "" {
					t.Errorf("Plan() ScheduleWorkload calls mismatch (-want +got):\n%s", diff)
				}
			}
			switch {
			case len(tc.wantErrs) == 0 && gotPlan.Error != nil:
				t.Errorf("Plan() returned unexpected error: %v", gotPlan.Error)
			case len(tc.wantErrs) != 0 && gotPlan.Error == nil:
				t.Errorf("Plan() did not return the expected errors %q", tc.wantErrs)
			default:
				for _, wantErr := range tc.wantErrs {
					if !strings.Contains(gotPlan.Error.Error(), wantErr) {
						t.Errorf("Plan() error mismatch: want it to contain %q, got %q", wantErr, gotPlan.Error.Error())
					}
				}
			}
			if tc.schedulingResult != nil && tc.schedulingResult.Error != nil && !errors.Is(gotPlan.Error, tc.schedulingResult.Error) {
				t.Errorf("Plan() error does not wrap the ScheduleWorkload error: want %v, got %v", tc.schedulingResult.Error, gotPlan.Error)
			}
			if (tc.failAddCPGAt != 0 || tc.failAddPGAt != 0 || tc.removeErr != nil) && !errors.Is(gotPlan.Error, errSimulator) {
				t.Errorf("Plan() error does not wrap the simulator error: want %v, got %v", errSimulator, gotPlan.Error)
			}
			if tc.wantAdded != nil {
				gotAdded := addedPodGroups{cpgs: len(testSim.addedCPGs), pgs: len(testSim.addedPGs)}
				if diff := cmp.Diff(*tc.wantAdded, gotAdded, cmp.AllowUnexported(addedPodGroups{})); diff != "" {
					t.Errorf("Plan() added group mismatch (-want +got):\n%s", diff)
				}
			}
			if diff := cmp.Diff(testSim.addedPGs, testSim.removedPGs); diff != "" {
				t.Errorf("Plan() removed PodGroups mismatch (-added +removed):\n%s", diff)
			}
			if diff := cmp.Diff(testSim.addedCPGs, testSim.removedCPGs); diff != "" {
				t.Errorf("Plan() removed CompositePodGroups mismatch (-added +removed):\n%s", diff)
			}
			if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != tc.wantMode {
				t.Errorf("Plan() assignment mode mismatch: want %v, got %v", tc.wantMode, gotMode)
			}
			if tc.wantFit != gotPlan.CanFit() {
				t.Errorf("Plan() returned unexpected verdict - want fit: %v, got: %v", tc.wantFit, gotPlan.CanFit())
			}
			var gotTargets []workload.Reference
			for _, target := range gotPlan.PreemptionTargets {
				gotTargets = append(gotTargets, workload.Key(target.WorkloadInfo.Obj))
			}
			if diff := cmp.Diff(tc.wantPreemptionTargets, gotTargets); diff != "" {
				t.Errorf("Plan() preemption targets mismatch (-want +got):\n%s", diff)
			}
			if gotPlan.Assignment.NoFitReason != tc.wantNoFitReason {
				t.Errorf("Plan() assignment NoFitReason mismatch: want %q, got %q", tc.wantNoFitReason, gotPlan.Assignment.NoFitReason)
			}

			if diff := cmp.Diff(tc.wantPodSets, gotPlan.Assignment.PodSets, podSetAssignmentCmpOpts); diff != "" {
				t.Errorf("Plan() PodSet assignments mismatch (-want +got):\n%s", diff)
			}

			if freeCapacityAfter := freeCapacity(t, snapshot); freeCapacityAfter != freeCapacityBefore {
				t.Errorf("Plan() modified the snapshot TAS free capacity: before %s, after %s", freeCapacityBefore, freeCapacityAfter)
			}

			if observability {
				gotPlan.Assignment.ResolveNoFitReason(snapshot.ClusterQueue(testCQ))
				if gotPlan.Assignment.NoFitReason != tc.wantResolvedNoFitReason {
					t.Errorf("ResolveNoFitReason() after Plan() NoFitReason mismatch: want %q, got %q", tc.wantResolvedNoFitReason, gotPlan.Assignment.NoFitReason)
				}
			}
		})
	}
}

func TestPlanVirtualPodGroupsHierarchy(t *testing.T) {
	features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
		features.SchedulerLibraryDeepIntegration: true,
	})

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)
	snapshot := newTestSnapshot(ctx, t, log, cpuQuota(testFlavor, "20"))
	testSim := &testSimulator{SchedulerSimulator: snapshot.DeepSimulator}
	snapshot.DeepSimulator = testSim

	podSetGroup := "group1"
	wlObj := utiltestingapi.MakeWorkload(incomingName, testNamespace).
		PodSets(
			*utiltestingapi.MakePodSet("ps1", 2).
				PodSetGroup(podSetGroup).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj(),
			*utiltestingapi.MakePodSet("ps2", 2).
				PodSetGroup(podSetGroup).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj(),
		).
		Obj()
	wl := workload.NewInfo(log, wlObj)
	wl.ClusterQueue = testCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(testCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)
	assignment := assigner.AssignFlavors(ctx, log, nil)

	planner := NewPlanner(wl, snapshot, preemptor)
	plan := planner.Plan(ctx, &assignment)
	if plan.Error != nil {
		t.Fatalf("Plan() unexpected error: %v", plan.Error)
	}

	// The PodSets of the group share a required topology, so they share one leaf PodGroup
	// and no CompositePodGroup is needed.
	if len(testSim.addedCPGs) != 0 {
		t.Errorf("expected 0 CompositePodGroups added, got %d", len(testSim.addedCPGs))
	}
	if len(testSim.removedCPGs) != 0 {
		t.Errorf("expected 0 CompositePodGroups removed, got %d", len(testSim.removedCPGs))
	}

	// Verify PodGroup was added and cleaned up
	if len(testSim.addedPGs) != 1 {
		t.Errorf("expected 1 PodGroup added, got %d", len(testSim.addedPGs))
	}
	if len(testSim.removedPGs) != 1 {
		t.Errorf("expected 1 PodGroup removed, got %d", len(testSim.removedPGs))
	}

	// Verify virtual pods were scheduled with references to the shared leaf PodGroup
	if len(testSim.scheduledPods) != 4 {
		t.Fatalf("expected 4 scheduled pods, got %d", len(testSim.scheduledPods))
	}
	podGroupNames := sets.New[string]()
	for _, pod := range testSim.scheduledPods {
		if pod.Spec.SchedulingGroup == nil || pod.Spec.SchedulingGroup.PodGroupName == nil {
			t.Errorf("pod %s has no SchedulingGroup.PodGroupName", pod.Name)
			continue
		}
		podGroupNames.Insert(*pod.Spec.SchedulingGroup.PodGroupName)
	}
	if podGroupNames.Len() != 1 {
		t.Errorf("expected all pods to reference one PodGroup, got %v", sets.List(podGroupNames))
	}
}

func TestPlan_PreemptionStrategies(t *testing.T) {
	errInsufficientCPU := errors.New("Insufficient cpu")

	makeAdmittedWorkload := func(name string, cq kueue.ClusterQueueReference, prio int32, cpu string, node string, admitTime time.Time) *kueue.Workload {
		return utiltestingapi.MakeWorkload(name, testNamespace).
			Priority(prio).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, cpu).
				Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission(cq).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, testFlavor, cpu).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{node}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), admitTime).
			Obj()
	}

	now := time.Now()
	cases := map[string]struct {
		enableFairSharing bool
		// featureGates overrides the gates this test sets for the case.
		featureGates          map[featuregate.Feature]bool
		cqs                   []*kueue.ClusterQueue
		admittedWorkloads     []*kueue.Workload
		incomingCPU           string
		simulationSteps       []simulationStep
		wantCalls             []scheduleWorkloadCall
		wantPreemptionTargets []workload.Reference
		wantMode              flavorassigner.FlavorAssignmentMode
	}{
		"classical preemption with BorrowWithinCohort: tries borrowing strategy first, falls back to non-borrowing strategy": {
			enableFairSharing: false,
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue(testCQ).
					Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
					Cohort("cohort").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy:               kueue.BorrowWithinCohortPolicyLowerPriority,
							MaxPriorityThreshold: new(int32(30)),
						},
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(testFlavor).
						Resource(corev1.ResourceCPU, "4", "4").
						Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("borrower-cq").
					Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(testFlavor).
						Resource(corev1.ResourceCPU, "0", "4").
						Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("lender-cq").
					Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(testFlavor).
						Resource(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
			},
			admittedWorkloads: []*kueue.Workload{
				makeAdmittedWorkload("victim-low", testCQ, 10, "2", testNode1, now),
				makeAdmittedWorkload("victim-cohort", "borrower-cq", 40, "2", testNode2, now),
			},
			incomingCPU: "4",
			simulationSteps: []simulationStep{
				{
					podPlacements: simulator.PodPlacements{
						podKey(kueue.DefaultPodSetName, 0): {Error: errInsufficientCPU, Reasons: []string{errInsufficientCPU.Error()}},
					},
				},
				{
					podPlacements: simulator.PodPlacements{
						podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
					},
					nodeVictims: []workload.Reference{
						workload.NewReference(testNamespace, "victim-cohort"),
						workload.NewReference(testNamespace, "victim-low"),
					},
				},
			},
			wantCalls: []scheduleWorkloadCall{
				{
					consumedCandidates: []workload.Reference{
						workload.NewReference(testNamespace, "victim-low"),
					},
				},
				{
					consumedCandidates: []workload.Reference{
						workload.NewReference(testNamespace, "victim-cohort"),
						workload.NewReference(testNamespace, "victim-low"),
					},
				},
			},
			wantPreemptionTargets: []workload.Reference{
				workload.NewReference(testNamespace, "victim-cohort"),
				workload.NewReference(testNamespace, "victim-low"),
			},
			wantMode: flavorassigner.Preempt,
		},
		"fair sharing preemption: lazily evaluates cohort candidates and stops once workload fits": {
			enableFairSharing: true,
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue(testCQ).
					Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
					Cohort("cohort").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(testFlavor).
						Resource(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("borrower-cq").
					Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(testFlavor).
						Resource(corev1.ResourceCPU, "0", "4").
						Obj()).
					Obj(),
			},
			admittedWorkloads: []*kueue.Workload{
				makeAdmittedWorkload("borrower-low", "borrower-cq", 10, "2", testNode1, now),
				makeAdmittedWorkload("borrower-mid", "borrower-cq", 20, "2", testNode2, now),
			},
			incomingCPU: "2",
			simulationSteps: []simulationStep{
				{
					podPlacements: simulator.PodPlacements{
						podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
					},
					nodeVictims: []workload.Reference{
						workload.NewReference(testNamespace, "borrower-low"),
					},
				},
			},
			wantCalls: []scheduleWorkloadCall{
				{
					consumedCandidates: []workload.Reference{
						workload.NewReference(testNamespace, "borrower-low"),
					},
				},
			},
			wantPreemptionTargets: []workload.Reference{
				workload.NewReference(testNamespace, "borrower-low"),
			},
			wantMode: flavorassigner.Preempt,
		},
		"node-level victims do not free enough quota: selects additional strategy candidates to satisfy quota": {
			enableFairSharing: true,
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue(testCQ).
					Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
					Cohort("cohort").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(testFlavor).
						Resource(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("borrower-cq").
					Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(testFlavor).
						Resource(corev1.ResourceCPU, "0", "4").
						Obj()).
					Obj(),
			},
			admittedWorkloads: []*kueue.Workload{
				makeAdmittedWorkload("borrower-low", "borrower-cq", 10, "2", testNode1, now),
				makeAdmittedWorkload("borrower-mid", "borrower-cq", 20, "2", testNode2, now),
			},
			incomingCPU: "4",
			simulationSteps: []simulationStep{
				{
					podPlacements: simulator.PodPlacements{
						podKey(kueue.DefaultPodSetName, 0): {Node: testNode1},
					},
					nodeVictims: []workload.Reference{
						workload.NewReference(testNamespace, "borrower-low"),
					},
				},
			},
			wantCalls: []scheduleWorkloadCall{
				{
					consumedCandidates: []workload.Reference{
						workload.NewReference(testNamespace, "borrower-low"),
						workload.NewReference(testNamespace, "borrower-mid"),
					},
				},
			},
			wantPreemptionTargets: []workload.Reference{
				workload.NewReference(testNamespace, "borrower-low"),
				workload.NewReference(testNamespace, "borrower-mid"),
			},
			wantMode: flavorassigner.Preempt,
		},
		"fair sharing preemption: keeps Preempt mode without targets when reprieval causes strategy verification to fail": {
			// The within-ClusterQueue fallback is off, so this case asserts the final check on its own.
			featureGates: map[featuregate.Feature]bool{
				features.FairSharingPreemptWithinClusterQueueFallback: false,
			},
			enableFairSharing: true,
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue(testCQ).
					Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
					Cohort("cohort").
					FairWeight(resource.MustParse("2")).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(testFlavor).
						Resource(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").
					Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
					Cohort("cohort").
					FairWeight(resource.MustParse("1")).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas(testFlavor).
						Resource(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
			},
			admittedWorkloads: []*kueue.Workload{
				makeAdmittedWorkload("a-small", testCQ, 10, "2", testNode1, now),
				makeAdmittedWorkload("b-hero", "cq-b", 10, "4", testNode2, now),
			},
			incomingCPU: "4",
			simulationSteps: []simulationStep{
				{
					podPlacements: simulator.PodPlacements{
						podKey(kueue.DefaultPodSetName, 0): {Node: testNode2},
					},
					// node-2 (8 CPUs) already has 4 free CPUs alongside b-hero (4 CPUs), so
					// no node-level victims are needed; PreemptionFilter pulls [a-small, b-hero]
					// for quota and reprieves a-small (2 + 4 <= 6 cohort quota), leaving [b-hero].
					nodeVictims: nil,
				},
			},
			wantCalls: []scheduleWorkloadCall{
				{
					consumedCandidates: []workload.Reference{
						workload.NewReference(testNamespace, "a-small"),
						workload.NewReference(testNamespace, "b-hero"),
					},
				},
				{simulateEmpty: true},
			},
			wantPreemptionTargets: nil,
			wantMode:              flavorassigner.Preempt,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			setFeatureGates := map[featuregate.Feature]bool{
				features.SchedulerLibraryDeepIntegration: true,
			}
			maps.Copy(setFeatureGates, tc.featureGates)
			features.SetFeatureGatesDuringTest(t, setFeatureGates)

			log := testr.New(t)
			ctx := ctrllog.IntoContext(t.Context(), log)

			simFactory, err := wascache.NewWASSimulatorFactory(ctx, nil)
			if err != nil {
				t.Fatalf("NewWASSimulatorFactory failed: %v", err)
			}
			cache := schdcache.New(utiltesting.NewFakeClient(), schdcache.WithSimulatorFactory(simulatortesting.WrapFactoryForTest(t, simFactory)))
			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(testFlavor).
				NodeLabel("tas", testFlavor).TopologyName("topology").Obj())
			cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(testBlockLabel, corev1.LabelHostname).Obj())
			for _, node := range []string{testNode1, testNode2} {
				cache.TASCache().SyncNode(testingnode.MakeNode(node).
					Label("tas", testFlavor).
					Label(testBlockLabel, testBlock).
					Label(corev1.LabelHostname, node).
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse(testNodeCPUs),
						corev1.ResourcePods: resource.MustParse("32"),
					}).
					Ready().
					Obj())
			}
			for _, cq := range tc.cqs {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("adding ClusterQueue %q: %v", cq.Name, err)
				}
			}
			for _, w := range tc.admittedWorkloads {
				if !cache.AddOrUpdateWorkload(ctx, log, w) {
					t.Fatalf("adding workload %q to cache", w.Name)
				}
			}

			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("building snapshot: %v", err)
			}

			testSim := &testSimulator{
				SchedulerSimulator: snapshot.DeepSimulator,
				steps:              tc.simulationSteps,
			}
			snapshot.DeepSimulator = testSim

			wl := workload.NewInfo(log, utiltestingapi.MakeWorkload(incomingName, testNamespace).
				Priority(incomingPriority).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, tc.incomingCPU).
					Obj()).
				Obj())
			wl.ClusterQueue = testCQ

			var fsConfig *configapi.FairSharing
			if tc.enableFairSharing {
				fsConfig = &configapi.FairSharing{}
			}
			preemptor := preemption.New(
				utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, fsConfig, false,
				clocktesting.NewFakeClock(now), nil, preemptexpectations.New(), nil, nil,
			)
			assigner := flavorassigner.New(
				wl, snapshot.ClusterQueue(testCQ), snapshot.ResourceFlavors, tc.enableFairSharing,
				preemption.NewOracle(preemptor, snapshot), nil,
				configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
			)
			initialAssignment := assigner.AssignFlavors(ctx, log, nil)
			if gotMode := initialAssignment.RepresentativeMode(); gotMode != flavorassigner.Preempt {
				t.Fatalf("AssignFlavors() mode = %v, want %v", gotMode, flavorassigner.Preempt)
			}
			freeCapacityBefore := freeCapacity(t, snapshot)

			planner := NewPlanner(wl, snapshot, preemptor)
			gotPlan := planner.Plan(ctx, &initialAssignment)

			if gotPlan.Error != nil {
				t.Fatalf("Plan() unexpected error: %v", gotPlan.Error)
			}
			if diff := cmp.Diff(tc.wantCalls, testSim.receivedCalls, cmp.AllowUnexported(scheduleWorkloadCall{})); diff != "" {
				t.Errorf("Plan() ScheduleWorkload calls mismatch (-want +got):\n%s", diff)
			}
			var gotTargets []workload.Reference
			for _, target := range gotPlan.PreemptionTargets {
				gotTargets = append(gotTargets, workload.Key(target.WorkloadInfo.Obj))
			}
			if diff := cmp.Diff(tc.wantPreemptionTargets, gotTargets); diff != "" {
				t.Errorf("Plan() preemption targets mismatch (-want +got):\n%s", diff)
			}
			if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != tc.wantMode {
				t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, tc.wantMode)
			}
			if freeCapacityAfter := freeCapacity(t, snapshot); freeCapacityAfter != freeCapacityBefore {
				t.Errorf("Plan() modified snapshot TAS free capacity: before %s, after %s", freeCapacityBefore, freeCapacityAfter)
			}
		})
	}
}

func TestPlanDelayedTAS(t *testing.T) {
	const (
		provFlavor = "prov-flavor"
		provACName = "prov-check"
		mkACName   = "mk-check"
	)

	now := time.Now().Truncate(time.Second)

	makeNode := func(name, flavor string, extraLabels map[string]string) *corev1.Node {
		n := testingnode.MakeNode(name).
			Label("tas", flavor).
			Label(testBlockLabel, testBlock).
			Label(corev1.LabelHostname, name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(testNodeCPUs),
				corev1.ResourcePods: resource.MustParse("32"),
			}).
			Ready()
		for k, v := range extraLabels {
			n.Label(k, v)
		}
		return n.Obj()
	}

	provAC := utiltestingapi.MakeAdmissionCheck(provACName).
		ControllerName(kueue.ProvisioningRequestControllerName).
		Active(metav1.ConditionTrue).
		Obj()
	mkAC := utiltestingapi.MakeAdmissionCheck(mkACName).
		ControllerName(kueue.MultiKueueControllerName).
		Active(metav1.ConditionTrue).
		Obj()

	victim := utiltestingapi.MakeWorkload(victimName, testNamespace).
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(testCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, testFlavor, "4").
				DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
				Obj()).
			Obj(), now).
		Obj()

	cases := map[string]struct {
		ac                  *kueue.AdmissionCheck
		flavorQuotas        []kueue.FlavorQuotas
		acFlavors           []kueue.ResourceFlavorReference
		nodes               []*corev1.Node
		admittedWorkloads   []*kueue.Workload
		incoming            *kueue.Workload
		simulationSteps     []simulationStep
		wantMode            flavorassigner.FlavorAssignmentMode
		wantPreemptTargets  []workload.Reference
		wantScheduledPodSet []kueue.PodSetReference
		wantNodeSelector    map[string]string
		wantAddedPGs        int
		wantDelayed         map[kueue.PodSetReference]*kueue.DelayedTopologyRequestState
		wantTopology        map[kueue.PodSetReference]*tas.TopologyAssignment
	}{
		"ProvReq pass 1 fit with zero nodes": {
			ac:           provAC,
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "8")},
			incoming: utiltestingapi.MakeWorkload(incomingName, testNamespace).
				Priority(incomingPriority).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				Obj(),
			wantMode: flavorassigner.Fit,
			wantDelayed: map[kueue.PodSetReference]*kueue.DelayedTopologyRequestState{
				kueue.DefaultPodSetName: new(kueue.DelayedTopologyRequestStatePending),
			},
		},
		"ProvReq pass 1 quota preemption with zero nodes": {
			ac:                provAC,
			flavorQuotas:      []kueue.FlavorQuotas{cpuQuota(testFlavor, "4")},
			admittedWorkloads: []*kueue.Workload{victim},
			incoming: utiltestingapi.MakeWorkload(incomingName, testNamespace).
				Priority(incomingPriority).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "4").
					Obj()).
				Obj(),
			wantMode:           flavorassigner.Preempt,
			wantPreemptTargets: []workload.Reference{workload.Key(victim)},
			wantDelayed: map[kueue.PodSetReference]*kueue.DelayedTopologyRequestState{
				kueue.DefaultPodSetName: new(kueue.DelayedTopologyRequestStatePending),
			},
		},
		"MultiKueue pass 1 fit with zero nodes": {
			ac:           mkAC,
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "8")},
			incoming: utiltestingapi.MakeWorkload(incomingName, testNamespace).
				Priority(incomingPriority).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				Obj(),
			wantMode: flavorassigner.Fit,
			wantDelayed: map[kueue.PodSetReference]*kueue.DelayedTopologyRequestState{
				kueue.DefaultPodSetName: new(kueue.DelayedTopologyRequestStatePending),
			},
		},
		"ProvReq pass 2 schedules with PodSetUpdates": {
			ac:           provAC,
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "8")},
			nodes:        []*corev1.Node{makeNode(testNode1, testFlavor, map[string]string{"dedicated": "prov-node"})},
			incoming: utiltestingapi.MakeWorkload(incomingName, testNamespace).
				Priority(incomingPriority).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "2").
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission(testCQ).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, testFlavor, "2").
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
						Obj()).
					Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  provACName,
					State: kueue.CheckStateReady,
					PodSetUpdates: []kueue.PodSetUpdate{{
						Name:         kueue.DefaultPodSetName,
						NodeSelector: map[string]string{"dedicated": "prov-node"},
					}},
				}).
				Obj(),
			simulationSteps: []simulationStep{{
				podPlacements: simulator.PodPlacements{podKey(kueue.DefaultPodSetName, 0): {Node: testNode1}},
			}},
			wantMode:            flavorassigner.Fit,
			wantScheduledPodSet: []kueue.PodSetReference{kueue.DefaultPodSetName},
			wantNodeSelector:    map[string]string{"tas": testFlavor, "dedicated": "prov-node"},
			wantAddedPGs:        1,
			wantDelayed: map[kueue.PodSetReference]*kueue.DelayedTopologyRequestState{
				kueue.DefaultPodSetName: new(kueue.DelayedTopologyRequestStateReady),
			},
			wantTopology: map[kueue.PodSetReference]*tas.TopologyAssignment{
				kueue.DefaultPodSetName: onNodes(domain(testNode1, 1)),
			},
		},
		"mixed per-flavor ProvReq pass 1 simulates only immediate podset": {
			ac:           provAC,
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "8"), cpuQuota(provFlavor, "8")},
			acFlavors:    []kueue.ResourceFlavorReference{provFlavor},
			nodes:        []*corev1.Node{makeNode(testNode1, testFlavor, nil)},
			incoming: utiltestingapi.MakeWorkload(incomingName, testNamespace).
				Priority(incomingPriority).
				PodSets(
					*utiltestingapi.MakePodSet("immediate", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						NodeSelector(map[string]string{"tas": testFlavor}).
						Request(corev1.ResourceCPU, "2").
						Obj(),
					*utiltestingapi.MakePodSet("delayed", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						NodeSelector(map[string]string{"tas": provFlavor}).
						Request(corev1.ResourceCPU, "2").
						Obj(),
				).
				Obj(),
			simulationSteps: []simulationStep{{
				podPlacements: simulator.PodPlacements{podKey("immediate", 0): {Node: testNode1}},
			}},
			wantMode:            flavorassigner.Fit,
			wantScheduledPodSet: []kueue.PodSetReference{"immediate"},
			wantAddedPGs:        1,
			wantDelayed: map[kueue.PodSetReference]*kueue.DelayedTopologyRequestState{
				"immediate": nil,
				"delayed":   new(kueue.DelayedTopologyRequestStatePending),
			},
			wantTopology: map[kueue.PodSetReference]*tas.TopologyAssignment{
				"immediate": onNodes(domain(testNode1, 1)),
				"delayed":   nil,
			},
		},
		"mixed per-flavor ProvReq pass 2 simulates only delayed podset": {
			ac:           provAC,
			flavorQuotas: []kueue.FlavorQuotas{cpuQuota(testFlavor, "8"), cpuQuota(provFlavor, "8")},
			acFlavors:    []kueue.ResourceFlavorReference{provFlavor},
			nodes:        []*corev1.Node{makeNode(testNode1, testFlavor, nil), makeNode(testNode2, provFlavor, nil)},
			incoming: utiltestingapi.MakeWorkload(incomingName, testNamespace).
				Priority(incomingPriority).
				PodSets(
					*utiltestingapi.MakePodSet("immediate", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						NodeSelector(map[string]string{"tas": testFlavor}).
						Request(corev1.ResourceCPU, "2").
						Obj(),
					*utiltestingapi.MakePodSet("delayed", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						NodeSelector(map[string]string{"tas": provFlavor}).
						Request(corev1.ResourceCPU, "2").
						Obj(),
				).
				ReserveQuotaAt(utiltestingapi.MakeAdmission(testCQ).
					PodSets(
						utiltestingapi.MakePodSetAssignment("immediate").
							Assignment(corev1.ResourceCPU, testFlavor, "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(domain(testNode1, 1)).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("delayed").
							Assignment(corev1.ResourceCPU, provFlavor, "2").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
							Obj(),
					).
					Obj(), now).
				AdmissionCheck(kueue.AdmissionCheckState{Name: provACName, State: kueue.CheckStateReady}).
				Obj(),
			simulationSteps: []simulationStep{{
				podPlacements: simulator.PodPlacements{podKey("delayed", 0): {Node: testNode2}},
			}},
			wantMode:            flavorassigner.Fit,
			wantScheduledPodSet: []kueue.PodSetReference{"delayed"},
			wantAddedPGs:        1,
			wantDelayed: map[kueue.PodSetReference]*kueue.DelayedTopologyRequestState{
				"immediate": nil,
				"delayed":   new(kueue.DelayedTopologyRequestStateReady),
			},
			wantTopology: map[kueue.PodSetReference]*tas.TopologyAssignment{
				"immediate": onNodes(domain(testNode1, 1)),
				"delayed":   onNodes(domain(testNode2, 1)),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)

			log := testr.New(t)
			ctx := ctrllog.IntoContext(t.Context(), log)

			simFactory, err := wascache.NewWASSimulatorFactory(ctx, nil)
			if err != nil {
				t.Fatalf("NewWASSimulatorFactory failed: %v", err)
			}
			cache := schdcache.New(utiltesting.NewFakeClient(), schdcache.WithSimulatorFactory(simulatortesting.WrapFactoryForTest(t, simFactory)))
			for _, fq := range tc.flavorQuotas {
				cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(fq.Name)).
					NodeLabel("tas", string(fq.Name)).TopologyName("topology").Obj())
			}
			cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(testBlockLabel, corev1.LabelHostname).Obj())
			for _, node := range tc.nodes {
				cache.TASCache().SyncNode(node)
			}
			cache.AddOrUpdateAdmissionCheck(log, tc.ac)
			cqObj := utiltestingapi.MakeClusterQueue(testCQ).
				Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(kueue.KubeSchedulerDeepIntegration)).
				Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
				ResourceGroup(tc.flavorQuotas...).
				AdmissionCheckStrategy(*utiltestingapi.MakeAdmissionCheckStrategyRule(kueue.AdmissionCheckReference(tc.ac.Name), tc.acFlavors...).Obj()).
				Obj()
			if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
				t.Fatalf("adding ClusterQueue: %v", err)
			}
			for _, w := range tc.admittedWorkloads {
				if !cache.AddOrUpdateWorkload(ctx, log, w) {
					t.Fatalf("adding workload %q to cache", w.Name)
				}
			}

			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("building snapshot: %v", err)
			}

			testSim := &testSimulator{
				SchedulerSimulator: snapshot.DeepSimulator,
				steps:              tc.simulationSteps,
			}
			snapshot.DeepSimulator = testSim

			wl := workload.NewInfo(log, tc.incoming)
			wl.ClusterQueue = testCQ

			preemptor := preemption.New(
				utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
				clocktesting.NewFakeClock(now), nil, preemptexpectations.New(), nil, nil,
			)
			assigner := flavorassigner.New(
				wl, snapshot.ClusterQueue(testCQ), snapshot.ResourceFlavors, false,
				preemption.NewOracle(preemptor, snapshot), nil,
				configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
			)
			initialAssignment := assigner.AssignFlavors(ctx, log, nil)
			gotPlan := NewPlanner(wl, snapshot, preemptor).Plan(ctx, &initialAssignment)

			if gotPlan.Error != nil {
				t.Fatalf("Plan() unexpected error: %v", gotPlan.Error)
			}
			if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != tc.wantMode {
				t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, tc.wantMode)
			}
			if !gotPlan.CanFit() {
				t.Errorf("Plan() CanFit() = false, want true")
			}

			var gotTargets []workload.Reference
			for _, target := range gotPlan.PreemptionTargets {
				gotTargets = append(gotTargets, workload.Key(target.WorkloadInfo.Obj))
			}
			if diff := cmp.Diff(tc.wantPreemptTargets, gotTargets); diff != "" {
				t.Errorf("Plan() preemption targets mismatch (-want +got):\n%s", diff)
			}

			var gotScheduledPodSets []kueue.PodSetReference
			for _, pod := range testSim.scheduledPods {
				gotScheduledPodSets = append(gotScheduledPodSets, utilpod.PodSetName(pod))
				if tc.wantNodeSelector != nil {
					if diff := cmp.Diff(tc.wantNodeSelector, pod.Spec.NodeSelector); diff != "" {
						t.Errorf("scheduled pod %q NodeSelector mismatch (-want +got):\n%s", pod.Name, diff)
					}
				}
			}
			if diff := cmp.Diff(tc.wantScheduledPodSet, gotScheduledPodSets); diff != "" {
				t.Errorf("Plan() scheduled PodSets mismatch (-want +got):\n%s", diff)
			}
			if len(testSim.addedPGs) != tc.wantAddedPGs {
				t.Errorf("Plan() added %d PodGroups, want %d", len(testSim.addedPGs), tc.wantAddedPGs)
			}

			for psName, wantDelayed := range tc.wantDelayed {
				psa := gotPlan.Assignment.PodSetAssignmentByName(psName)
				if diff := cmp.Diff(wantDelayed, psa.DelayedTopologyRequest); diff != "" {
					t.Errorf("PodSet %q DelayedTopologyRequest mismatch (-want +got):\n%s", psName, diff)
				}
			}
			for psName, wantTopo := range tc.wantTopology {
				psa := gotPlan.Assignment.PodSetAssignmentByName(psName)
				if diff := cmp.Diff(wantTopo, psa.TopologyAssignment); diff != "" {
					t.Errorf("PodSet %q TopologyAssignment mismatch (-want +got):\n%s", psName, diff)
				}
			}
		})
	}
}
