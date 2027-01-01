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

package native

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

const (
	tasTestCQ       = "tas-cq"
	tasTestFlavor   = "tas-flavor"
	tasTestNode     = "node-1"
	tasTestNodeCPUs = "6"

	blockerName = "blocker"
	victimName  = "victim"

	// The incoming workload may preempt workloads with a lower priority only.
	lowPriority      = 0
	incomingPriority = 50
	highPriority     = 100
)

// newTASTestSnapshot builds a snapshot with a single TAS flavor backed by one
// hostname-level node with 6 CPU, and a ClusterQueue with the given CPU quota
// that allows preempting lower-priority workloads within the ClusterQueue.
// Two admitted workloads, "blocker" and "victim", occupy 2 CPU of the node each,
// leaving 2 CPU free. The victim always has a lower priority than the incoming
// workload. The blocker has a higher priority, unless evictableBlocker is set.
func newTASTestSnapshot(ctx context.Context, t *testing.T, log logr.Logger, quota string, evictableBlocker bool) *schdcache.Snapshot {
	t.Helper()

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(tasTestFlavor).
		NodeLabel("tas", "true").TopologyName("topology").Obj())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
	cache.TASCache().SyncNode(testingnode.MakeNode(tasTestNode).
		Label("tas", "true").
		Label(corev1.LabelHostname, tasTestNode).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse(tasTestNodeCPUs),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())
	if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasTestFlavor).Resource(corev1.ResourceCPU, quota).Obj()).
		Obj()); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	blockerPriority := int32(highPriority)
	if evictableBlocker {
		blockerPriority = lowPriority
	}
	for name, priority := range map[string]int32{blockerName: blockerPriority, victimName: lowPriority} {
		wl := utiltestingapi.MakeWorkload(name, "default").
			Priority(priority).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "2").
				Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, tasTestFlavor, "2").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{tasTestNode}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), time.Now()).
			Obj()
		if !cache.AddOrUpdateWorkload(ctx, log, wl) {
			t.Fatalf("adding workload %q to the cache", name)
		}
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}
	return snapshot
}

func freeCapacity(t *testing.T, snapshot *schdcache.Snapshot) string {
	t.Helper()
	got, err := snapshot.ClusterQueue(tasTestCQ).TASFlavors[tasTestFlavor].SerializeFreeCapacityPerDomain()
	if err != nil {
		t.Fatalf("serializing TAS free capacity: %v", err)
	}
	return got
}

func targetNames(targets []*preemption.Target) []string {
	var names []string
	for _, target := range targets {
		names = append(names, target.WorkloadInfo.Obj.Name)
	}
	slices.Sort(names)
	return names
}

func TestPlanElasticSliceWithResidualTASPods(t *testing.T) {
	cases := map[string]struct {
		residual           bool
		remainingVictim    bool
		removedPredecessor bool
		wantMode           flavorassigner.FlavorAssignmentMode
		wantWaiting        bool
	}{
		"waits for a deleting Pod without counting the predecessor twice": {
			residual: true, wantMode: flavorassigner.DeferredFit, wantWaiting: true,
		},
		"fits after the deleting Pod has disappeared": {wantMode: flavorassigner.Fit},
		"waits for an existing evicted victim without preempting an unrelated workload": {
			residual: true, remainingVictim: true, wantMode: flavorassigner.DeferredFit, wantWaiting: true,
		},
		"does not subtract a predecessor removed before the remaining victim probe": {
			residual: true, remainingVictim: true, removedPredecessor: true,
			wantMode: flavorassigner.DeferredFit, wantWaiting: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithTAS, true)
			ctx, log := utiltesting.ContextWithLog(t)
			cache := schdcache.New(utiltesting.NewFakeClient())
			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(tasTestFlavor).
				NodeLabel("tas", "true").TopologyName("topology").Obj())
			cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
			nodeCPU := "4"
			newCount := 4
			if tc.remainingVictim {
				nodeCPU = "6"
				newCount = 6
			}
			cache.TASCache().SyncNode(testingnode.MakeNode(tasTestNode).
				Label("tas", "true").Label(corev1.LabelHostname, tasTestNode).
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse(nodeCPU), corev1.ResourcePods: resource.MustParse("32"),
				}).Ready().Obj())
			if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue(tasTestCQ).
				Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(tasTestFlavor).Resource(corev1.ResourceCPU, "10").Obj()).Obj()); err != nil {
				t.Fatalf("adding ClusterQueue: %v", err)
			}
			old := utiltestingapi.MakeWorkload("old", "default").UID("old-uid").Priority(incomingPriority).
				Annotation("kueue.x-k8s.io/elastic-job", "true").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).
					Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).PodSets(
					utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(2).
						Assignment(corev1.ResourceCPU, tasTestFlavor, "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{tasTestNode}, 2).Obj()).Obj()).Obj()).Obj(), time.Now()).
				AdmittedAt(true, time.Now()).Obj()
			if !cache.AddOrUpdateWorkload(ctx, log, old) {
				t.Fatal("adding predecessor")
			}
			if tc.remainingVictim {
				cache.TASCache().SyncNode(testingnode.MakeNode("node-2").
					Label("tas", "true").Label(corev1.LabelHostname, "node-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("32"),
					}).Ready().Obj())
				for name, node := range map[string]string{"victim": tasTestNode, "other": "node-2"} {
					count := 1
					cpu := "1"
					if name == "other" {
						cpu = "4"
					}
					victim := utiltestingapi.MakeWorkload(name, "default").Priority(lowPriority).
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, count).
							Request(corev1.ResourceCPU, cpu).UnconstrainedTopologyRequest().Obj()).
						ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).PodSets(
							utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(int32(count)).
								Assignment(corev1.ResourceCPU, tasTestFlavor, cpu).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{node}, int32(count)).Obj()).Obj()).Obj()).Obj(), time.Now())
					if name == "victim" {
						victim.EvictedAt(time.Now())
					}
					if !cache.AddOrUpdateWorkload(ctx, log, victim.Obj()) {
						t.Fatalf("adding %s", name)
					}
				}
			}
			if tc.residual {
				pod := &corev1.Pod{
					Namespace: "default", Name: "residual", UID: "residual-uid",
					Annotations:       map[string]string{kueue.WorkloadAnnotation: "released"},
					DeletionTimestamp: new(metav1.Now()),
					Spec: corev1.PodSpec{NodeName: tasTestNode, Containers: []corev1.Container{{Name: "main",
						Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
					}}},
				}
				cache.TASCache().UpdateTASPodUsage(pod, log)
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			cq := snapshot.ClusterQueue(tasTestCQ)
			predecessor := cq.Workloads[workload.Key(old)]
			if tc.removedPredecessor {
				snapshot.RemoveWorkload(predecessor)
			}
			incoming := workload.NewInfo(log, utiltestingapi.MakeWorkload("new", "default").Priority(incomingPriority).
				Annotation("kueue.x-k8s.io/elastic-job", "true").
				Annotation(workloadslicing.WorkloadSliceReplacementFor, string(workload.Key(old))).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, newCount).
					Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).Obj())
			incoming.ClusterQueue = tasTestCQ
			preemptor := preemption.New(utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
				clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil)
			assigner := flavorassigner.New(incoming, cq, snapshot.ResourceFlavors, false,
				preemption.NewOracle(preemptor, snapshot), predecessor,
				configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0)
			asgn := assigner.AssignFlavors(ctx, log, nil)
			wantQuotaMode := flavorassigner.Fit
			if tc.remainingVictim && !tc.removedPredecessor {
				wantQuotaMode = flavorassigner.Preempt
			}
			if got := asgn.RepresentativeMode(); got != wantQuotaMode {
				t.Fatalf("initial quota mode=%v, want %v", got, wantQuotaMode)
			}
			before := freeCapacity(t, snapshot)
			usageBefore := cq.ResourceNode.Usage.Clone()
			plan := NewPlanner(incoming, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator).Plan(ctx, &asgn)
			if got := plan.Assignment.RepresentativeMode(); got != tc.wantMode {
				t.Errorf("plan mode=%v, want %v", got, tc.wantMode)
			}
			if asgn.WaitingForResidualTASPods != tc.wantWaiting {
				t.Errorf("waiting=%v, want %v", asgn.WaitingForResidualTASPods, tc.wantWaiting)
			}
			if len(plan.PreemptionTargets) != 0 {
				t.Errorf("unexpected preemption targets: %v", targetNames(plan.PreemptionTargets))
			}
			if after := freeCapacity(t, snapshot); before != after {
				t.Errorf("probe changed TAS capacity: before=%s after=%s", before, after)
			}
			if diff := cmp.Diff(usageBefore, cq.ResourceNode.Usage); diff != "" {
				t.Errorf("probe changed quota usage (-want +got):\n%s", diff)
			}
			if got := cq.Workloads[workload.Key(old)] == nil; got != tc.removedPredecessor {
				t.Errorf("probe changed predecessor presence: removed=%v, want %v", got, tc.removedPredecessor)
			}
		})
	}
}

// TestPlan runs Plan with the real flavor assigner and preemptor. The
// initial assignment is computed by the flavor assigner, as in the scheduler,
// so that only the combinations of quota, topology and preemption outcomes that
// can happen in practice are covered.
func TestPlan(t *testing.T) {
	onNode := &utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
		Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{tasTestNode}, 1).Obj()).
		TopologyAssignment

	cases := map[string]struct {
		quota            string
		evictableBlocker bool
		// cpu is the CPU requested by the single pod of the incoming workload.
		cpu string
		// initialMode documents the quota-based mode computed by the flavor assigner.
		initialMode flavorassigner.FlavorAssignmentMode

		wantMode               flavorassigner.FlavorAssignmentMode
		wantTargets            []string
		wantFit                bool
		wantNoFitReason        string
		wantTopologyAssignment *tas.TopologyAssignment
	}{
		"quota and topology fit: fits without preemption": {
			quota:                  "20",
			cpu:                    "2",
			initialMode:            flavorassigner.Fit,
			wantMode:               flavorassigner.Fit,
			wantFit:                true,
			wantTopologyAssignment: onNode,
		},
		"quota fits, topology does not: fits by preempting the lower-priority workload": {
			quota:                  "20",
			cpu:                    "3",
			initialMode:            flavorassigner.Fit,
			wantMode:               flavorassigner.Preempt,
			wantTargets:            []string{victimName},
			wantFit:                true,
			wantTopologyAssignment: onNode,
		},
		"quota fits, topology does not and preemption cannot free enough: reserves topology assuming an empty cluster": {
			quota:                  "20",
			cpu:                    "5",
			initialMode:            flavorassigner.Fit,
			wantMode:               flavorassigner.Preempt,
			wantFit:                false,
			wantTopologyAssignment: onNode,
		},
		// The NoFit reason for TAS failures is not resolved by the planner
		// itself; the scheduler resolves it after planning (see getAssignments).
		"quota fits, topology does not fit even in an empty cluster: does not fit": {
			quota:       "20",
			cpu:         "7",
			initialMode: flavorassigner.Fit,
			wantMode:    flavorassigner.NoFit,
			wantFit:     false,
		},
		"quota requires preemption, topology does not fit even in an empty cluster: does not fit": {
			quota:       "8",
			cpu:         "7",
			initialMode: flavorassigner.Preempt,
			wantMode:    flavorassigner.NoFit,
			wantFit:     false,
		},
		"quota requires preemption: fits by preempting the lower-priority workload": {
			quota:                  "4",
			cpu:                    "2",
			initialMode:            flavorassigner.Preempt,
			wantMode:               flavorassigner.Preempt,
			wantTargets:            []string{victimName},
			wantFit:                true,
			wantTopologyAssignment: onNode,
		},
		"quota requires preemption, only a higher-priority workload could free it: reserves topology assuming an empty cluster": {
			quota:                  "4",
			cpu:                    "4",
			initialMode:            flavorassigner.Preempt,
			wantMode:               flavorassigner.Preempt,
			wantFit:                false,
			wantTopologyAssignment: onNode,
		},
		"request exceeds quota: does not fit": {
			quota:           "4",
			cpu:             "5",
			initialMode:     flavorassigner.NoFit,
			wantMode:        flavorassigner.NoFit,
			wantFit:         false,
			wantNoFitReason: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Given
			log := testr.New(t)
			ctx := ctrllog.IntoContext(t.Context(), log)
			snapshot := newTASTestSnapshot(ctx, t, log, tc.quota, tc.evictableBlocker)

			wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
				Priority(incomingPriority).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, tc.cpu).
					Obj()).
				Obj())
			wl.ClusterQueue = tasTestCQ

			preemptor := preemption.New(
				utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
				clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
			)
			assigner := flavorassigner.New(
				wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
				preemption.NewOracle(preemptor, snapshot), nil,
				configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
			)
			initialAssignment := assigner.AssignFlavors(ctx, log, nil)
			if initialMode := initialAssignment.RepresentativeMode(); initialMode != tc.initialMode {
				t.Fatalf("AssignFlavors() misconfigured - incorrect initial mode: want %v, got %v", tc.initialMode, initialMode)
			}
			freeCapacityBefore := freeCapacity(t, snapshot)

			// When
			planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
			gotPlan := planner.Plan(ctx, &initialAssignment)

			// Then
			if gotPlan.Assignment != &initialAssignment {
				t.Errorf("Plan() returned a different assignment object than the initial one")
			}
			if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != tc.wantMode {
				t.Errorf("Plan() assignment mode mismatch: want %v, got %v", tc.wantMode, gotMode)
			}
			if diff := cmp.Diff(tc.wantTargets, targetNames(gotPlan.PreemptionTargets)); diff != "" {
				t.Errorf("Plan() preemption targets mismatch (-want +got):\n%s", diff)
			}
			if tc.wantFit != gotPlan.CanFit() {
				t.Errorf("Plan() returned unexpected verdict - want fit: %v, got: %v", tc.wantFit, gotPlan.CanFit())
			}
			if gotPlan.Assignment.NoFitReason != tc.wantNoFitReason {
				t.Errorf("Plan() assignment NoFitReason mismatch: want %q, got %q", tc.wantNoFitReason, gotPlan.Assignment.NoFitReason)
			}
			if diff := cmp.Diff(tc.wantTopologyAssignment, gotPlan.Assignment.PodSets[0].TopologyAssignment); diff != "" {
				t.Errorf("Plan() topology assignment mismatch (-want +got):\n%s", diff)
			}
			if freeCapacityAfter := freeCapacity(t, snapshot); freeCapacityAfter != freeCapacityBefore {
				t.Errorf("Plan() did not restore the snapshot TAS free capacity: before %s, after %s", freeCapacityBefore, freeCapacityAfter)
			}
		})
	}
}

func TestPlanWithResidualTASPod(t *testing.T) {
	cases := map[string]struct {
		podWorkload, podOwnerUID, wlOwnerUID string
		deleting                             bool
		disableResidual                      bool
		undeclaredAuxPodSet                  bool
		wantMode                             flavorassigner.FlavorAssignmentMode
		wantWaiting                          bool
	}{
		"own bound Pod": {podWorkload: "incoming", podOwnerUID: "job-uid", wlOwnerUID: "job-uid", wantMode: flavorassigner.DeferredFit, wantWaiting: true},
		"disabled accounting keeps reservation-only placement": {podWorkload: "incoming", podOwnerUID: "job-uid", wlOwnerUID: "job-uid", disableResidual: true, wantMode: flavorassigner.Fit},
		"deleting unrelated Pod":                               {podWorkload: "old", deleting: true, wantMode: flavorassigner.DeferredFit, wantWaiting: true},
		"deleting unrelated Pod with undeclared-only PodSet":   {podWorkload: "old", deleting: true, undeclaredAuxPodSet: true, wantMode: flavorassigner.DeferredFit, wantWaiting: true},
		"same name different owner":                            {podWorkload: "incoming", podOwnerUID: "old-job", wlOwnerUID: "new-job", wantMode: flavorassigner.Preempt},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.disableResidual {
				features.SetFeatureGateDuringTest(t, features.TASResidualPodAccounting, false)
			}
			log := testr.New(t)
			ctx := ctrllog.IntoContext(t.Context(), log)
			cache := schdcache.New(utiltesting.NewFakeClient())
			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(tasTestFlavor).
				NodeLabel("tas", "true").TopologyName("topology").Obj())
			cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
			cache.TASCache().SyncNode(testingnode.MakeNode(tasTestNode).
				Label("tas", "true").Label(corev1.LabelHostname, tasTestNode).
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("6"), corev1.ResourcePods: resource.MustParse("32"),
				}).Ready().Obj())
			flavors := []kueue.FlavorQuotas{
				*utiltestingapi.MakeFlavorQuotas(tasTestFlavor).Resource(corev1.ResourceCPU, "20").Obj(),
			}
			if tc.undeclaredAuxPodSet {
				cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("non-tas").Obj())
				flavors = append(flavors, *utiltestingapi.MakeFlavorQuotas("non-tas").Resource(corev1.ResourceCPU, "20").Obj())
			}
			if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue(tasTestCQ).
				Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
				ResourceGroup(flavors...).Obj()); err != nil {
				t.Fatalf("adding ClusterQueue: %v", err)
			}
			mid := utiltestingapi.MakeWorkload("mid", "default").Priority(lowPriority).
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "2").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, tasTestFlavor, "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{tasTestNode}, 1).Obj()).Obj()).Obj()).Obj(), time.Now()).Obj()
			if !cache.AddOrUpdateWorkload(ctx, log, mid) {
				t.Fatal("adding mid workload")
			}
			pod := &corev1.Pod{
				Namespace: "default", Name: "bound-pod", UID: types.UID("bound-pod-uid"),
				Annotations: map[string]string{kueue.WorkloadAnnotation: tc.podWorkload}, Spec: corev1.PodSpec{NodeName: tasTestNode, Containers: []corev1.Container{{
					Name: "main", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")}},
				}}}}
			if tc.podOwnerUID != "" {
				pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", UID: types.UID(tc.podOwnerUID), Controller: new(true)}}
			}
			if tc.deleting {
				now := metav1.Now()
				pod.DeletionTimestamp = &now
			}
			cache.TASCache().UpdateTASPodUsage(pod, log)
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			podSets := []kueue.PodSet{
				*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "3").Obj(),
			}
			quotaCheckStrategy := configapi.QuotaCheckBlockUndeclared
			if tc.undeclaredAuxPodSet {
				podSets = append(podSets, *utiltestingapi.MakePodSet("aux", 1).
					Request(corev1.ResourceName("example.com/undeclared"), "1").Obj())
				quotaCheckStrategy = configapi.QuotaCheckIgnoreUndeclared
			}
			incomingObj := utiltestingapi.MakeWorkload("incoming", "default").Priority(incomingPriority).
				PodSets(podSets...).Obj()
			if tc.wlOwnerUID != "" {
				incomingObj.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", UID: types.UID(tc.wlOwnerUID)}}
			}
			incoming := workload.NewInfo(log, incomingObj)
			incoming.ClusterQueue = tasTestCQ
			preemptor := preemption.New(utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
				clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil)
			assigner := flavorassigner.New(incoming, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
				preemption.NewOracle(preemptor, snapshot), nil, quotaCheckStrategy, resources.NewResourceFormatter(), 0)
			asgn := assigner.AssignFlavors(ctx, log, nil)
			if got := asgn.RepresentativeMode(); got != flavorassigner.Fit {
				t.Fatalf("initial quota mode=%v, want Fit", got)
			}
			before := freeCapacity(t, snapshot)
			plan := NewPlanner(incoming, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator).Plan(ctx, &asgn)
			if got := plan.Assignment.RepresentativeMode(); got != tc.wantMode {
				t.Fatalf("plan mode=%v, want %v", got, tc.wantMode)
			}
			if asgn.WaitingForResidualTASPods != tc.wantWaiting {
				t.Fatalf("waiting for residual Pods=%v, want %v", asgn.WaitingForResidualTASPods, tc.wantWaiting)
			}
			if tc.wantWaiting && len(plan.PreemptionTargets) != 0 {
				t.Fatalf("deferred fit preempted another workload: %v", targetNames(plan.PreemptionTargets))
			}
			if after := freeCapacity(t, snapshot); after != before {
				t.Fatalf("probe changed TAS free capacity: before %s, after %s", before, after)
			}
		})
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor verifies issue #17396:
// When a ClusterQueue has multiple TAS flavors and flavorFungibility.whenCanPreempt: TryNextFlavor,
// if the first flavor fits by quota but requires preemption in TAS, Plan must evaluate the next flavor
// and admit on it without preemption instead of immediately preempting lower-priority workloads.
func TestPlan_TASWhenCanPreemptTryNextFlavor(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorA = "tas-flavor-a"
		flavorB = "tas-flavor-b"
		nodeA   = "node-a"
		nodeB   = "node-b"
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())

	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	cache.TASCache().SyncNode(testingnode.MakeNode(nodeA).
		Label("flavor", flavorA).
		Label(corev1.LabelHostname, nodeA).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("6"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	cache.TASCache().SyncNode(testingnode.MakeNode(nodeB).
		Label("flavor", flavorB).
		Label(corev1.LabelHostname, nodeB).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("6"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	// ClusterQueue has TryNextFlavor for preemption, with both flavors in the resource group.
	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()

	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	// Admitted lower-priority victim occupies 4 CPU on nodeA (flavorA), leaving 2 CPU free.
	victimWL := utiltestingapi.MakeWorkload("victim", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavorA, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeA}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()

	if !cache.AddOrUpdateWorkload(ctx, log, victimWL) {
		t.Fatalf("adding victim workload to cache")
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	// Incoming workload requests 4 CPU with hostname topology requirement.
	// Quota fits on flavorA (10 total - 4 used = 6 free >= 4), but topology only has 2 CPU free on nodeA.
	// FlavorB has 10 quota and nodeB has 6 CPU completely free, so it fits without preemption.
	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	// Quota-only check initially chooses flavorA because it fits quota.
	if gotFlavor := initialAssignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorA {
		t.Fatalf("Initial AssignFlavors() chose flavor %s, want %s", gotFlavor, flavorA)
	}

	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if !gotPlan.CanFit() {
		t.Errorf("Plan() CanFit() = false, want true")
	}
	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Fit {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Fit)
	}
	if len(gotPlan.PreemptionTargets) != 0 {
		t.Errorf("Plan() unexpectedly preempted targets %v, want none", targetNames(gotPlan.PreemptionTargets))
	}
	if gotFlavor := gotPlan.Assignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorB {
		t.Errorf("Plan() assigned flavor %s, want %s (fell back without preemption)", gotFlavor, flavorB)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_SimulatedEmptyFallback tests that when flavor-a
// fails TAS even with simulated empty (NoFit), TryNextFlavor falls back to flavor-b.
func TestPlan_TASWhenCanPreemptTryNextFlavor_SimulatedEmptyFallback(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorA = "tas-flavor-a"
		flavorB = "tas-flavor-b"
		nodeA   = "node-a"
		nodeB   = "node-b"
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())

	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	// nodeA has only 2 CPU allocatable (cannot fit 4 CPU even if empty)
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeA).
		Label("flavor", flavorA).
		Label(corev1.LabelHostname, nodeA).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("2"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	// nodeB has 6 CPU allocatable and free
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeB).
		Label("flavor", flavorB).
		Label(corev1.LabelHostname, nodeB).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("6"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()

	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if !gotPlan.CanFit() {
		t.Errorf("Plan() CanFit() = false, want true")
	}
	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Fit {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Fit)
	}
	if gotFlavor := gotPlan.Assignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorB {
		t.Errorf("Plan() assigned flavor %s, want %s", gotFlavor, flavorB)
	}
}

// TestPlan_TASWhenCanPreemptMayStopSearch_NoRetry tests that when WhenCanPreempt is MayStopSearch,
// Plan does not retry alternate flavors even when TASFlavorRetryOnPreemption is enabled: a 4-CPU
// workload fails with NoFit on flavor-a's 2-CPU node rather than retrying feasible flavor-b.
func TestPlan_TASWhenCanPreemptMayStopSearch_NoRetry(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorA = "tas-flavor-a"
		flavorB = "tas-flavor-b"
		nodeA   = "node-a"
		nodeB   = "node-b"
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())

	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	// flavor-a's node is too small (2 CPU) for the 4-CPU incoming workload even
	// when empty, while flavor-b has a feasible 6-CPU node. With MayStopSearch,
	// Plan must preserve main's behavior (NoFit on flavor-a) and not retry flavor-b.
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeA).
		Label("flavor", flavorA).
		Label(corev1.LabelHostname, nodeA).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("2"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	cache.TASCache().SyncNode(testingnode.MakeNode(nodeB).
		Label("flavor", flavorB).
		Label(corev1.LabelHostname, nodeB).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("6"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	// CQ has WhenCanPreempt: MayStopSearch
	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.MayStopSearch}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()

	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.NoFit {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.NoFit)
	}
	if gotFlavor := gotPlan.Assignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorA {
		t.Errorf("Plan() assigned flavor %s, want %s (did not try flavorB under MayStopSearch)", gotFlavor, flavorA)
	}
	if len(gotPlan.PreemptionTargets) != 0 {
		t.Errorf("Plan() PreemptionTargets = %v, want empty", targetNames(gotPlan.PreemptionTargets))
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_AlternativeFlavorFails_RetainsTargets tests that
// when the alternative flavor also fails, Plan falls back to the original flavor and retains preemption targets.
func TestPlan_TASWhenCanPreemptTryNextFlavor_AlternativeFlavorFails_RetainsTargets(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorA = "tas-flavor-a"
		flavorB = "tas-flavor-b"
		nodeA   = "node-a"
		nodeB   = "node-b"
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())

	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	cache.TASCache().SyncNode(testingnode.MakeNode(nodeA).
		Label("flavor", flavorA).
		Label(corev1.LabelHostname, nodeA).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("6"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	// nodeB has only 2 CPU, so 4 CPU cannot fit on flavorB even with simulated empty
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeB).
		Label("flavor", flavorB).
		Label(corev1.LabelHostname, nodeB).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("2"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()

	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	victimWL := utiltestingapi.MakeWorkload("victim", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavorA, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeA}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()

	if !cache.AddOrUpdateWorkload(ctx, log, victimWL) {
		t.Fatalf("adding victim workload to cache")
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotFlavor := gotPlan.Assignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorA {
		t.Errorf("Plan() assigned flavor %s, want %s (retained original flavorA)", gotFlavor, flavorA)
	}
	if diff := cmp.Diff([]string{"victim"}, targetNames(gotPlan.PreemptionTargets)); diff != "" {
		t.Errorf("Plan() preemption targets mismatch (-want +got):\n%s", diff)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_MultiplePodSetsFitWithoutRetry verifies that
// multiple independent PodSets fitting on the first pass retain non-nil TopologyAssignments.
func TestPlan_TASWhenCanPreemptTryNextFlavor_MultiplePodSetsFitWithoutRetry(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorA = "tas-flavor-a"
		flavorB = "tas-flavor-b"
		nodeA1  = "node-a1"
		nodeB1  = "node-b1"
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())

	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	// nodeA1 has 4 CPU free
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeA1).
		Label("flavor", flavorA).
		Label(corev1.LabelHostname, nodeA1).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	// nodeB1 has 4 CPU free
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeB1).
		Label("flavor", flavorB).
		Label(corev1.LabelHostname, nodeB1).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()

	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	// Two separate PodSets requesting 2 CPU each.
	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(
			*utiltestingapi.MakePodSet("ps0", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "2").
				Obj(),
			*utiltestingapi.MakePodSet("ps1", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "2").
				Obj(),
		).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if !gotPlan.CanFit() {
		t.Errorf("Plan() CanFit() = false, want true")
	}
	for i, ps := range gotPlan.Assignment.PodSets {
		if ps.TopologyAssignment == nil {
			t.Errorf("Plan() PodSet[%d] TopologyAssignment is nil, expected non-nil assignment", i)
		}
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_SimulatedEmptyDowngradeToAlternativePreempt verifies
// that when flavorA fits quota but cannot fit TAS even when empty, and flavorB requires quota
// preemption (tying with flavorA after its initial Fit->Preempt cap), the retry loop completes
// the preempt->noFit downgrade for flavorA before declaring convergence and falls back to
// preempting on flavorB.
func TestPlan_TASWhenCanPreemptTryNextFlavor_SimulatedEmptyDowngradeToAlternativePreempt(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorA          = "tas-flavor-a"
		flavorB          = "tas-flavor-b"
		nodeA            = "node-a"
		nodeB            = "node-b"
		lowPriority      = int32(10)
		incomingPriority = int32(100)
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())

	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	// node-a only has 2 CPU capacity, so a 4 CPU workload can never fit TAS on flavorA even when empty.
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeA).
		Label("flavor", flavorA).
		Label(corev1.LabelHostname, nodeA).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("2"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	// node-b has 6 CPU capacity, enough for the 4 CPU workload once low-b is preempted.
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeB).
		Label("flavor", flavorB).
		Label(corev1.LabelHostname, nodeB).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("6"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{
			WhenCanBorrow:  kueue.TryNextFlavor,
			WhenCanPreempt: kueue.TryNextFlavor,
		}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "4").Obj(),
		).
		Obj()

	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	// low-b occupies all 4 CPU quota of flavorB.
	lowB := utiltestingapi.MakeWorkload("low-b", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavorB, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeB}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	if !cache.AddOrUpdateWorkload(ctx, log, lowB) {
		t.Fatalf("adding low-b workload to cache")
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	if gotFlavor := initialAssignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorA {
		t.Fatalf("Initial AssignFlavors() chose flavor %s, want %s", gotFlavor, flavorA)
	}

	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Preempt {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Preempt)
	}
	if gotFlavor := gotPlan.Assignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorB {
		t.Errorf("Plan() assigned flavor %s, want %s", gotFlavor, flavorB)
	}
	if got := targetNames(gotPlan.PreemptionTargets); len(got) != 1 || got[0] != "low-b" {
		t.Errorf("Plan() PreemptionTargets = %v, want [low-b]", got)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_FourPodSetGroups verifies that the
// retry budget scales with the number of PodSet groups so that 4 independent
// PodSets can each transition from flavorA to flavorB in a single Plan call.
func TestPlan_TASWhenCanPreemptTryNextFlavor_FourPodSetGroups(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorA = "tas-flavor-a"
		flavorB = "tas-flavor-b"
		nodeA   = "node-a"
		nodeB   = "node-b"
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())

	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	// node-a has 2 CPU capacity so 4-CPU PodSets cannot fit TAS on flavorA.
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeA).
		Label("flavor", flavorA).
		Label(corev1.LabelHostname, nodeA).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("2"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	// node-b has 16 CPU capacity, enough for all four 4-CPU PodSets.
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeB).
		Label("flavor", flavorB).
		Label(corev1.LabelHostname, nodeB).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("16"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "20").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "20").Obj(),
		).
		Obj()

	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming-4ps", "default").
		PodSets(
			*utiltestingapi.MakePodSet("ps1", 1).RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "4").Obj(),
			*utiltestingapi.MakePodSet("ps2", 1).RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "4").Obj(),
			*utiltestingapi.MakePodSet("ps3", 1).RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "4").Obj(),
			*utiltestingapi.MakePodSet("ps4", 1).RequiredTopologyRequest(corev1.LabelHostname).Request(corev1.ResourceCPU, "4").Obj(),
		).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if !gotPlan.CanFit() {
		t.Fatalf("Plan() CanFit() = false, want true")
	}
	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Fit {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Fit)
	}
	for i, ps := range gotPlan.Assignment.PodSets {
		if gotFlavor := ps.Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorB {
			t.Errorf("PodSet[%d] flavor = %s, want %s", i, gotFlavor, flavorB)
		}
		if ps.TopologyAssignment == nil {
			t.Errorf("PodSet[%d] TopologyAssignment is nil, want non-nil", i)
		}
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_PreservesOriginalPreemptionWhenMixedRetryFails
// verifies that when a multi-PodSet retry produces a mixed assignment that ends in NoFit,
// Plan restores and completes the original assignment through the normal preemption path.
func TestPlan_TASWhenCanPreemptTryNextFlavor_PreservesOriginalPreemptionWhenMixedRetryFails(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorNarrow     = "a-narrow"
		flavorWide       = "z-wide"
		nodeShared       = "node-shared"
		nodeOther        = "node-other"
		lowPriority      = int32(10)
		incomingPriority = int32(100)
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())

	// z-wide covers both nodes; a-narrow covers only node-shared and has a taint
	// tolerated only by ps2 so ps1 cannot switch to a-narrow.
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorWide).
		NodeLabel("wide", "true").TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorNarrow).
		NodeLabel("narrow", "true").
		Taint(corev1.Taint{Key: "flavor", Value: "narrow", Effect: corev1.TaintEffectNoSchedule}).
		TopologyName("topology").Obj())

	cache.TASCache().SyncNode(testingnode.MakeNode(nodeShared).
		Label("wide", "true").
		Label("narrow", "true").
		Label(corev1.LabelHostname, nodeShared).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeOther).
		Label("wide", "true").
		Label(corev1.LabelHostname, nodeOther).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	// z-wide is listed first so initial quota selection picks z-wide for both PodSets.
	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorWide).Resource(corev1.ResourceCPU, "20").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorNarrow).Resource(corev1.ResourceCPU, "20").Obj(),
		).
		Obj()
	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	// Lower-priority victim occupies node-other on z-wide.
	victim := utiltestingapi.MakeWorkload("victim", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavorWide, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeOther}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	if !cache.AddOrUpdateWorkload(ctx, log, victim) {
		t.Fatalf("adding victim workload")
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	// ps1 is pinned to node-shared and does not tolerate a-narrow's taint;
	// ps2 tolerates a-narrow and can use either node.
	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming-mixed", "default").
		Priority(incomingPriority).
		PodSets(
			*utiltestingapi.MakePodSet("ps1", 1).
				NodeSelector(map[string]string{corev1.LabelHostname: nodeShared}).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "4").
				Obj(),
			*utiltestingapi.MakePodSet("ps2", 1).
				Toleration(corev1.Toleration{
					Key:      "flavor",
					Operator: corev1.TolerationOpEqual,
					Value:    "narrow",
					Effect:   corev1.TaintEffectNoSchedule,
				}).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "4").
				Obj(),
		).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Preempt {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Preempt)
	}
	if got := targetNames(gotPlan.PreemptionTargets); len(got) != 1 || got[0] != "victim" {
		t.Errorf("Plan() PreemptionTargets = %v, want [victim]", got)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_RetainsEarlierCandidateWithTargetsWhenFallbackHasNoVictims
// verifies that when flavorA has an eligible preemption target and flavorB requires preemption
// but has no eligible targets, Plan retains flavorA's preemption targets.
func TestPlan_TASWhenCanPreemptTryNextFlavor_RetainsEarlierCandidateWithTargetsWhenFallbackHasNoVictims(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorA          = "tas-flavor-a"
		flavorB          = "tas-flavor-b"
		nodeA            = "node-a"
		nodeB            = "node-b"
		lowPriority      = int32(10)
		incomingPriority = int32(100)
		highPriority     = int32(200)
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	cache.TASCache().SyncNode(testingnode.MakeNode(nodeA).
		Label("flavor", flavorA).
		Label(corev1.LabelHostname, nodeA).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("6"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeB).
		Label("flavor", flavorB).
		Label(corev1.LabelHostname, nodeB).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("6"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	// flavorA fits quota only by borrowing from the cohort lender, while flavorB
	// fits within its own nominal quota without borrowing. With WhenCanBorrow:
	// MayStopSearch, initial quota selection picks flavorA; after flavorA is
	// capped to Preempt, the retry prefers flavorB (no borrowing), where highB
	// cannot be preempted. Plan must then fall back to flavorA's eligible victim.
	lenderCQ := utiltestingapi.MakeClusterQueue("lender-cq").
		Cohort("tas-cohort").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()
	if err := cache.AddClusterQueue(ctx, lenderCQ); err != nil {
		t.Fatalf("adding lender ClusterQueue: %v", err)
	}

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Cohort("tas-cohort").
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{
			WhenCanBorrow:  kueue.MayStopSearch,
			WhenCanPreempt: kueue.TryNextFlavor,
		}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "4").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()
	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	// Low-priority victim on flavorA (eligible for preemption).
	lowA := utiltestingapi.MakeWorkload("low-a", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavorA, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeA}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	// Higher-priority workload on flavorB (cannot be preempted by incoming).
	highB := utiltestingapi.MakeWorkload("high-b", "default").
		Priority(highPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavorB, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeB}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	for _, w := range []*kueue.Workload{lowA, highB} {
		if !cache.AddOrUpdateWorkload(ctx, log, w) {
			t.Fatalf("adding workload %s", w.Name)
		}
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Preempt {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Preempt)
	}
	if gotFlavor := gotPlan.Assignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorA {
		t.Errorf("Plan() flavor = %s, want %s", gotFlavor, flavorA)
	}
	if got := targetNames(gotPlan.PreemptionTargets); len(got) != 1 || got[0] != "low-a" {
		t.Errorf("Plan() PreemptionTargets = %v, want [low-a]", got)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_MixedPodSetsFallback verifies that when
// one PodSet forces the overall assignment mode to Preempt (quota preemption), a
// second PodSet whose flavor fit quota but needs TAS preemption still falls back
// to an idle alternative flavor under TryNextFlavor.
func TestPlan_TASWhenCanPreemptTryNextFlavor_MixedPodSetsFallback(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorQ          = "flavor-q"
		flavorA          = "flavor-a"
		flavorB          = "flavor-b"
		nodeQ            = "node-q"
		nodeA            = "node-a"
		nodeB            = "node-b"
		lowPriority      = int32(10)
		incomingPriority = int32(100)
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
	for _, f := range []string{flavorQ, flavorA, flavorB} {
		cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(f).
			NodeLabel("flavor", f).TopologyName("topology").Obj())
	}

	for _, n := range []struct{ name, flavor string }{{nodeQ, flavorQ}, {nodeA, flavorA}, {nodeB, flavorB}} {
		cache.TASCache().SyncNode(testingnode.MakeNode(n.name).
			Label("flavor", n.flavor).
			Label(corev1.LabelHostname, n.name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("6"),
				corev1.ResourcePods: resource.MustParse("32"),
			}).
			Ready().
			Obj())
	}

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorQ).Resource(corev1.ResourceCPU, "4").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()
	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	// victim-q occupies all 4 CPU quota on flavorQ (forcing ps1 into quota preemption).
	victimQ := utiltestingapi.MakeWorkload("victim-q", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavorQ, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeQ}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	// victim-a occupies nodeA on flavorA (so ps2 fits quota on flavorA but needs TAS preemption).
	victimA := utiltestingapi.MakeWorkload("victim-a", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavorA, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeA}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	for _, w := range []*kueue.Workload{victimQ, victimA} {
		if !cache.AddOrUpdateWorkload(ctx, log, w) {
			t.Fatalf("adding workload %s", w.Name)
		}
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming-mixed-ps", "default").
		Priority(incomingPriority).
		PodSets(
			*utiltestingapi.MakePodSet("ps1", 1).
				NodeSelector(map[string]string{"flavor": flavorQ}).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "4").
				Obj(),
			*utiltestingapi.MakePodSet("ps2", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "4").
				Obj(),
		).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotFlavor := gotPlan.Assignment.PodSets[1].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorB {
		t.Errorf("Plan() ps2 flavor = %s, want %s (fell back without preempting victim-a)", gotFlavor, flavorB)
	}
	if got := targetNames(gotPlan.PreemptionTargets); len(got) != 1 || got[0] != "victim-q" {
		t.Errorf("Plan() PreemptionTargets = %v, want [victim-q]", got)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_ResidualDeferralAfterQuotaPreemptFallback
// verifies that when a TAS flavor retry switches from a quota-fitting flavor (flavorA)
// to a flavor that requires quota preemption (flavorB) while a deleting residual TAS
// Pod exists, deferForResidualTASPods observes flavorB's genuine Preempt quota mode
// rather than flavorA's stale Fit mode, initiating preemption of low-b instead of
// returning DeferredFit with no targets.
func TestPlan_TASWhenCanPreemptTryNextFlavor_ResidualDeferralAfterQuotaPreemptFallback(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)
	features.SetFeatureGateDuringTest(t, features.TASResidualPodAccounting, true)

	const (
		flavorA          = "tas-flavor-a"
		flavorB          = "tas-flavor-b"
		nodeA            = "node-a"
		nodeB            = "node-b"
		lowPriority      = int32(10)
		incomingPriority = int32(100)
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	// node-a only has 2 CPU capacity so 4-CPU incoming cannot fit TAS on flavorA even when empty.
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeA).
		Label("flavor", flavorA).
		Label(corev1.LabelHostname, nodeA).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("2"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())
	// node-b has 10 CPU capacity, so physical placement fits once the residual pod leaves.
	cache.TASCache().SyncNode(testingnode.MakeNode(nodeB).
		Label("flavor", flavorB).
		Label(corev1.LabelHostname, nodeB).
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("10"),
			corev1.ResourcePods: resource.MustParse("32"),
		}).
		Ready().
		Obj())

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "4").Obj(),
		).
		Obj()
	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	// low-b occupies all 4 CPU quota on flavorB (not evicted, must be preempted).
	lowB := utiltestingapi.MakeWorkload("low-b", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavorB, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeB}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	if !cache.AddOrUpdateWorkload(ctx, log, lowB) {
		t.Fatalf("adding low-b workload")
	}

	// Deleting residual bound pod on nodeB from an old workload.
	now := metav1.Now()
	residualPod := &corev1.Pod{
		Namespace:         "default",
		Name:              "residual-pod",
		UID:               types.UID("residual-pod-uid"),
		DeletionTimestamp: &now,
		Annotations:       map[string]string{kueue.WorkloadAnnotation: "old-wl"},
		Spec: corev1.PodSpec{
			NodeName: nodeB,
			Containers: []corev1.Container{{
				Name: "main",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")},
				},
			}},
		},
	}
	cache.TASCache().UpdateTASPodUsage(residualPod, log)

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	if gotFlavor := initialAssignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorA {
		t.Fatalf("Initial AssignFlavors() chose flavor %s, want %s", gotFlavor, flavorA)
	}

	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Preempt {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Preempt)
	}
	if gotFlavor := gotPlan.Assignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorB {
		t.Errorf("Plan() flavor = %s, want %s", gotFlavor, flavorB)
	}
	if got := targetNames(gotPlan.PreemptionTargets); len(got) != 1 || got[0] != "low-b" {
		t.Errorf("Plan() PreemptionTargets = %v, want [low-b]", got)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_FeatureGateDisabled verifies that disabling
// TASFlavorRetryOnPreemption restores the previous behavior of immediately preempting
// on the quota-selected flavor without retrying alternative flavors.
func TestPlan_TASWhenCanPreemptTryNextFlavor_FeatureGateDisabled(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, false)

	const (
		flavorA          = "tas-flavor-a"
		flavorB          = "tas-flavor-b"
		nodeA            = "node-a"
		nodeB            = "node-b"
		lowPriority      = int32(10)
		incomingPriority = int32(100)
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	for _, n := range []struct{ name, flavor string }{{nodeA, flavorA}, {nodeB, flavorB}} {
		cache.TASCache().SyncNode(testingnode.MakeNode(n.name).
			Label("flavor", n.flavor).
			Label(corev1.LabelHostname, n.name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("6"),
				corev1.ResourcePods: resource.MustParse("32"),
			}).
			Ready().
			Obj())
	}

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()
	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	victim := utiltestingapi.MakeWorkload("victim", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavorA, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{nodeA}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	if !cache.AddOrUpdateWorkload(ctx, log, victim) {
		t.Fatalf("adding victim workload")
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Preempt {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Preempt)
	}
	if gotFlavor := gotPlan.Assignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorA {
		t.Errorf("Plan() flavor = %s, want %s", gotFlavor, flavorA)
	}
	if got := targetNames(gotPlan.PreemptionTargets); len(got) != 1 || got[0] != "victim" {
		t.Errorf("Plan() PreemptionTargets = %v, want [victim]", got)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_PreservesTopologyPreemptionReason tests that
// when all candidate TAS flavors fit quota but fail non-empty TAS placement and have no
// eligible preemption victims, the retry returns to the original flavor while preserving
// TopologyPlacementFailed as the blocked preemption reason rather than falling back to
// WaitingForQuota.
func TestPlan_TASWhenCanPreemptTryNextFlavor_PreservesTopologyPreemptionReason(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavorA      = "tas-flavor-a"
		flavorB      = "tas-flavor-b"
		nodeA        = "node-a"
		nodeB        = "node-b"
		highPriority = int32(100)
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorA).
		NodeLabel("flavor", flavorA).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavorB).
		NodeLabel("flavor", flavorB).TopologyName("topology").Obj())

	for _, n := range []struct{ name, flavor string }{{nodeA, flavorA}, {nodeB, flavorB}} {
		cache.TASCache().SyncNode(testingnode.MakeNode(n.name).
			Label("flavor", n.flavor).
			Label(corev1.LabelHostname, n.name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("6"),
				corev1.ResourcePods: resource.MustParse("32"),
			}).
			Ready().
			Obj())
	}

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavorA).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavorB).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()
	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	for _, b := range []struct{ name, flavor, node string }{
		{"high-a", flavorA, nodeA},
		{"high-b", flavorB, nodeB},
	} {
		blocker := utiltestingapi.MakeWorkload(b.name, "default").
			Priority(highPriority).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "4").
				Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(b.flavor), "4").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{b.node}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), time.Now()).
			Obj()
		if !cache.AddOrUpdateWorkload(ctx, log, blocker) {
			t.Fatalf("adding blocker workload %s", b.name)
		}
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Preempt {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Preempt)
	}
	if gotFlavor := gotPlan.Assignment.PodSets[0].Flavors[corev1.ResourceCPU].Name; gotFlavor != flavorA {
		t.Errorf("Plan() flavor = %s, want %s", gotFlavor, flavorA)
	}
	if len(gotPlan.PreemptionTargets) != 0 {
		t.Errorf("Plan() PreemptionTargets = %v, want empty", targetNames(gotPlan.PreemptionTargets))
	}
	if gotReason := gotPlan.Assignment.BlockedPreemptionReason(snapshot.ClusterQueue(tasTestCQ), wl.Obj); gotReason != kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed {
		t.Errorf("BlockedPreemptionReason() = %q, want %q", gotReason, kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_TwoUngroupedPodSetsFallsBackToTriedCandidate
// verifies that with two ungrouped PodSets, when the retry loop ends on a mixed
// assignment (p0->f1, p1->f0) with no eligible preemption victims, Plan checks
// previously tried flavor assignments and finds the candidate (p0->f1, p1->f1)
// that can preempt on f1 instead of getting stuck.
func TestPlan_TASWhenCanPreemptTryNextFlavor_TwoUngroupedPodSetsFallsBackToTriedCandidate(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavor0      = "tas-flavor-0"
		flavor1      = "tas-flavor-1"
		node0        = "node-0"
		node1        = "node-1"
		highPriority = int32(200)
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavor0).
		NodeLabel("flavor", flavor0).TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavor1).
		NodeLabel("flavor", flavor1).TopologyName("topology").Obj())

	for _, n := range []struct{ name, flavor string }{{node0, flavor0}, {node1, flavor1}} {
		cache.TASCache().SyncNode(testingnode.MakeNode(n.name).
			Label("flavor", n.flavor).
			Label(corev1.LabelHostname, n.name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("32"),
			}).
			Ready().
			Obj())
	}

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavor0).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavor1).Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()
	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	// f0's 4-CPU node is full with a higher-priority workload (cannot be preempted).
	highBlocker := utiltestingapi.MakeWorkload("high-f0", "default").
		Priority(highPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavor0, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{node0}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	if !cache.AddOrUpdateWorkload(ctx, log, highBlocker) {
		t.Fatalf("adding high-priority blocker workload")
	}

	// f1's 4-CPU node has 2 CPU used by a lower-priority workload (eligible victim).
	lowVictim := utiltestingapi.MakeWorkload("low-f1", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "2").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavor1, "2").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{node1}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	if !cache.AddOrUpdateWorkload(ctx, log, lowVictim) {
		t.Fatalf("adding lower-priority victim workload")
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	// Incoming workload has two ungrouped PodSets (2 CPU each) at middle priority.
	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(
			*utiltestingapi.MakePodSet("p0", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "2").
				Obj(),
			*utiltestingapi.MakePodSet("p1", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "2").
				Obj(),
		).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Preempt {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Preempt)
	}
	for _, ps := range gotPlan.Assignment.PodSets {
		if gotFlavor := ps.Flavors[corev1.ResourceCPU].Name; gotFlavor != flavor1 {
			t.Errorf("Plan() podSet %s flavor = %s, want %s", ps.Name, gotFlavor, flavor1)
		}
	}
	if diff := cmp.Diff([]string{"low-f1"}, targetNames(gotPlan.PreemptionTargets)); diff != "" {
		t.Errorf("Plan() preemption targets mismatch (-want +got):\n%s", diff)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_TwoCyclesPreservesFlavorScanState
// verifies that when a same-cycle TAS retry fails to admit or find preemption
// victims for a multi-PodSet workload, Plan preserves the initial assignment's
// FlavorScanState so the next scheduling cycle resumes from the same position
// as with the gate off instead of looping across desynchronized combinations.
func TestPlan_TASWhenCanPreemptTryNextFlavor_TwoCyclesPreservesFlavorScanState(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavor0      = "tas-flavor-0"
		flavor1      = "tas-flavor-1"
		flavor2      = "tas-flavor-2"
		node0        = "node-0"
		node1        = "node-1"
		node2        = "node-2"
		highPriority = int32(200)
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
	for _, flv := range []string{flavor0, flavor1, flavor2} {
		cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flv).
			NodeLabel("flavor", flv).TopologyName("topology").Obj())
	}

	for _, n := range []struct {
		name   string
		flavor string
		cpu    string
	}{
		{node0, flavor0, "4"},
		{node1, flavor1, "6"},
		{node2, flavor2, "2"},
	} {
		cache.TASCache().SyncNode(testingnode.MakeNode(n.name).
			Label("flavor", n.flavor).
			Label(corev1.LabelHostname, n.name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(n.cpu),
				corev1.ResourcePods: resource.MustParse("32"),
			}).
			Ready().
			Obj())
	}

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavor0).Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavor1).Resource(corev1.ResourceCPU, "6").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavor2).Resource(corev1.ResourceCPU, "4").Obj(),
		).
		Obj()
	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	// f0's 4-CPU node is full with a higher-priority workload (cannot be preempted).
	highBlocker := utiltestingapi.MakeWorkload("high-f0", "default").
		Priority(highPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavor0, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{node0}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	if !cache.AddOrUpdateWorkload(ctx, log, highBlocker) {
		t.Fatalf("adding high-priority blocker workload")
	}

	// f1's 6-CPU node is full with a lower-priority workload (eligible victim).
	lowVictim := utiltestingapi.MakeWorkload("low-f1", "default").
		Priority(lowPriority).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "6").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, flavor1, "6").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{node1}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), time.Now()).
		Obj()
	if !cache.AddOrUpdateWorkload(ctx, log, lowVictim) {
		t.Fatalf("adding lower-priority victim workload")
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	// Incoming workload has two ungrouped PodSets: p0 (2 CPU), p1 (4 CPU).
	// Only p0->f2, p1->f1 works (via preempting low-f1).
	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(
			*utiltestingapi.MakePodSet("p0", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "2").
				Obj(),
			*utiltestingapi.MakePodSet("p1", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "4").
				Obj(),
		).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)

	// Cycle 1: nothing works yet, so FlavorScanState must be preserved from the first assignment.
	assigner1 := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)
	initialAsgn1 := assigner1.AssignFlavors(ctx, log, nil)
	plan1 := NewPlanner(wl, snapshot, preemptor, assigner1, snapshot.NativeNodeEvaluator).Plan(ctx, &initialAsgn1)
	if plan1.Assignment.RepresentativeMode() == flavorassigner.Fit || len(plan1.PreemptionTargets) > 0 {
		t.Fatalf("cycle 1 unexpectedly succeeded: mode=%v, targets=%v", plan1.Assignment.RepresentativeMode(), targetNames(plan1.PreemptionTargets))
	}

	// Cycle 2: carry FlavorScanState forward as the scheduler does.
	wl.FlavorScanState = &plan1.Assignment.FlavorScanState
	assigner2 := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 1,
	)
	initialAsgn2 := assigner2.AssignFlavors(ctx, log, nil)
	plan2 := NewPlanner(wl, snapshot, preemptor, assigner2, snapshot.NativeNodeEvaluator).Plan(ctx, &initialAsgn2)

	if gotMode := plan2.Assignment.RepresentativeMode(); gotMode != flavorassigner.Preempt {
		t.Errorf("cycle 2 Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Preempt)
	}
	wantFlavors := map[kueue.PodSetReference]kueue.ResourceFlavorReference{
		"p0": flavor2,
		"p1": flavor1,
	}
	for _, ps := range plan2.Assignment.PodSets {
		if gotFlavor := ps.Flavors[corev1.ResourceCPU].Name; gotFlavor != wantFlavors[ps.Name] {
			t.Errorf("cycle 2 Plan() podSet %s flavor = %s, want %s", ps.Name, gotFlavor, wantFlavors[ps.Name])
		}
	}
	if diff := cmp.Diff([]string{"low-f1"}, targetNames(plan2.PreemptionTargets)); diff != "" {
		t.Errorf("cycle 2 Plan() preemption targets mismatch (-want +got):\n%s", diff)
	}
}

// TestPlan_TASWhenCanPreemptTryNextFlavor_TwoUngroupedPodSetsContinuesAfterSameFlavors
// verifies that when a TAS downgrade leaves the selected flavors unchanged (because the
// alternative flavor also requires quota preemption), the retry loop continues rather
// than stopping after a single extra downgrade, allowing simulated-empty downgrades to
// split two ungrouped PodSets across flavors (p0->f0, p1->f1) and preempt in cycle 1.
func TestPlan_TASWhenCanPreemptTryNextFlavor_TwoUngroupedPodSetsContinuesAfterSameFlavors(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TopologyAwareScheduling, true)
	features.SetFeatureGateDuringTest(t, features.FlavorFungibility, true)
	features.SetFeatureGateDuringTest(t, features.TASFlavorRetryOnPreemption, true)

	const (
		flavor0      = "tas-flavor-0"
		flavor1      = "tas-flavor-1"
		node0        = "node-0"
		node1Small   = "node-1-small"
		node1Large   = "node-1-large"
		highPriority = int32(200)
	)

	log := testr.New(t)
	ctx := ctrllog.IntoContext(t.Context(), log)

	cache := schdcache.New(utiltesting.NewFakeClient())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeTopology("topology").Levels(corev1.LabelHostname).Obj())
	for _, flv := range []string{flavor0, flavor1} {
		cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flv).
			NodeLabel("flavor", flv).TopologyName("topology").Obj())
	}

	for _, n := range []struct {
		name   string
		flavor string
		cpu    string
	}{
		{node0, flavor0, "2"},
		{node1Small, flavor1, "2"},
		{node1Large, flavor1, "4"},
	} {
		cache.TASCache().SyncNode(testingnode.MakeNode(n.name).
			Label("flavor", n.flavor).
			Label(corev1.LabelHostname, n.name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(n.cpu),
				corev1.ResourcePods: resource.MustParse("32"),
			}).
			Ready().
			Obj())
	}

	cqObj := utiltestingapi.MakeClusterQueue(tasTestCQ).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.TryNextFlavor}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(flavor0).Resource(corev1.ResourceCPU, "6").Obj(),
			*utiltestingapi.MakeFlavorQuotas(flavor1).Resource(corev1.ResourceCPU, "4").Obj(),
		).
		Obj()
	if err := cache.AddClusterQueue(ctx, cqObj); err != nil {
		t.Fatalf("adding ClusterQueue: %v", err)
	}

	// f0: one 2-CPU node, full with a lower-priority workload.
	// f1: 2-CPU node full with a higher-priority workload, and 4-CPU node with 2 CPU used by a lower-priority workload.
	for _, w := range []struct {
		name     string
		priority int32
		flavor   kueue.ResourceFlavorReference
		node     string
		cpu      string
	}{
		{"low-f0", lowPriority, flavor0, node0, "2"},
		{"high-f1", highPriority, flavor1, node1Small, "2"},
		{"low-f1", lowPriority, flavor1, node1Large, "2"},
	} {
		existing := utiltestingapi.MakeWorkload(w.name, "default").
			Priority(w.priority).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, w.cpu).
				Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission(tasTestCQ).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, w.flavor, w.cpu).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{w.node}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), time.Now()).
			Obj()
		if !cache.AddOrUpdateWorkload(ctx, log, existing) {
			t.Fatalf("adding existing workload %s", w.name)
		}
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	// Incoming workload has two ungrouped PodSets, 2 CPU each.
	// Splitting across flavors (one on f0, one on f1) succeeds with preemption of low-f0 and low-f1.
	wl := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "default").
		Priority(incomingPriority).
		PodSets(
			*utiltestingapi.MakePodSet("p0", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "2").
				Obj(),
			*utiltestingapi.MakePodSet("p1", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "2").
				Obj(),
		).
		Obj())
	wl.ClusterQueue = tasTestCQ

	preemptor := preemption.New(
		utiltesting.NewFakeClient(), workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false,
		clocktesting.NewFakeClock(time.Now()), nil, preemptexpectations.New(), nil, nil,
	)
	assigner := flavorassigner.New(
		wl, snapshot.ClusterQueue(tasTestCQ), snapshot.ResourceFlavors, false,
		preemption.NewOracle(preemptor, snapshot), nil,
		configapi.QuotaCheckBlockUndeclared, resources.NewResourceFormatter(), 0,
	)

	initialAssignment := assigner.AssignFlavors(ctx, log, nil)
	planner := NewPlanner(wl, snapshot, preemptor, assigner, snapshot.NativeNodeEvaluator)
	gotPlan := planner.Plan(ctx, &initialAssignment)

	if gotMode := gotPlan.Assignment.RepresentativeMode(); gotMode != flavorassigner.Preempt {
		t.Errorf("Plan() RepresentativeMode() = %v, want %v", gotMode, flavorassigner.Preempt)
	}
	gotFlavors := map[kueue.PodSetReference]kueue.ResourceFlavorReference{}
	for _, ps := range gotPlan.Assignment.PodSets {
		gotFlavors[ps.Name] = ps.Flavors[corev1.ResourceCPU].Name
	}
	splitAcrossFlavors := (gotFlavors["p0"] == flavor0 && gotFlavors["p1"] == flavor1) ||
		(gotFlavors["p0"] == flavor1 && gotFlavors["p1"] == flavor0)
	if !splitAcrossFlavors {
		t.Errorf("Plan() assigned flavors = %v, want one PodSet on %s and one on %s", gotFlavors, flavor0, flavor1)
	}
	if diff := cmp.Diff([]string{"low-f0", "low-f1"}, targetNames(gotPlan.PreemptionTargets)); diff != "" {
		t.Errorf("Plan() preemption targets mismatch (-want +got):\n%s", diff)
	}
}
