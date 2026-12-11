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
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"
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
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

// TestScheduleForFairSharingRefillTAS pins that a refilled workload's topology
// placement accounts for the capacity earlier admissions in the same cycle
// took. The fixture is a single-level (hostname) topology with 2-CPU nodes and
// quota above the nodes' capacity, so placement rather than quota is the
// discriminating constraint. Each case runs with
// TASRecomputeAssignmentWithinSchedulingCycle on and off: the recompute would
// heal an outdated nomination, so the off arm pins the refill nomination's own
// freshness.
//
// The workload slice cases are here because only a successor nominated
// mid-cycle reads the topology usage a slice replacement leaves behind.
func TestScheduleForFairSharingRefillTAS(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	singleLevelTopology := utiltestingapi.MakeTopology("tas-single-level").
		Levels(corev1.LabelHostname).
		Obj()
	tasFlavor := utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName("tas-single-level").
		Obj()
	clusterQueue := utiltestingapi.MakeClusterQueue("tas-refill").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "6").Obj()).
		Obj()
	localQueue := utiltestingapi.MakeLocalQueue("tas-refill-lq", "default").
		ClusterQueue("tas-refill").Obj()

	nodeWithCPU := func(name, cpu string) corev1.Node {
		return *testingnode.MakeNode(name).
			Label("tas-node", "true").
			Label(corev1.LabelHostname, name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(cpu),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj()
	}
	node := func(name string) corev1.Node {
		return nodeWithCPU(name, "2")
	}
	// tasWl requires all pods on one hostname, so a workload occupies exactly
	// one node and the per-node remaining capacity decides its placement.
	tasWl := func(name string, pods int, creation time.Time) kueue.Workload {
		return *utiltestingapi.MakeWorkload(name, "default").
			Queue("tas-refill-lq").
			Creation(creation).
			PodSets(*utiltestingapi.MakePodSet("one", pods).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj()).
			Obj()
	}
	tasAdmission := func(hostname string, pods int32, cpu string) kueue.Admission {
		return *utiltestingapi.MakeAdmission("tas-refill").PodSets(
			utiltestingapi.MakePodSetAssignment("one").
				Assignment(corev1.ResourceCPU, "tas-default", cpu).
				Count(pods).
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{hostname}, pods).Obj()).
					Obj()).
				Obj(),
		).Obj()
	}

	cases := map[string]struct {
		refillEnabled        bool
		featureGates         map[featuregate.Feature]bool
		nodes                []corev1.Node
		workloads            []kueue.Workload
		wantAssignments      map[workload.Reference]kueue.Admission
		wantLeft             map[kueue.ClusterQueueReference][]workload.Reference
		wantInadmissibleLeft map[kueue.ClusterQueueReference][]workload.Reference
	}{
		// The head fills node x1 and the successor also needs a whole node,
		// so only x2 is left for it.
		"refilled workload is placed on the node its predecessor left free": {
			refillEnabled: true,
			nodes:         []corev1.Node{node("x1"), node("x2")},
			workloads: []kueue.Workload{
				tasWl("tas-a", 2, now.Add(-2*time.Minute)),
				tasWl("tas-b", 2, now.Add(-time.Minute)),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/tas-a": tasAdmission("x1", 2, "2000m"),
				"default/tas-b": tasAdmission("x2", 2, "2000m"),
			},
		},
		// A refill chain of two: each successor's nomination must see the
		// cumulative usage of every admission earlier in the cycle.
		"a refill chain places each successor on a remaining node": {
			refillEnabled: true,
			nodes:         []corev1.Node{node("x1"), node("x2"), node("x3")},
			workloads: []kueue.Workload{
				tasWl("tas-a", 2, now.Add(-3*time.Minute)),
				tasWl("tas-b", 2, now.Add(-2*time.Minute)),
				tasWl("tas-c", 2, now.Add(-time.Minute)),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/tas-a": tasAdmission("x1", 2, "2000m"),
				"default/tas-b": tasAdmission("x2", 2, "2000m"),
				"default/tas-c": tasAdmission("x3", 2, "2000m"),
			},
		},
		// One node only: the head fills it, and the refilled successor still
		// fits the quota but not the topology, so its flavor attempt degrades
		// to Preempt with no candidates. The Fit-only rule requeues it back
		// to the heap immediately instead of letting it park or reserve
		// capacity mid-cycle.
		"refilled workload fails placement once the only node is full": {
			refillEnabled: true,
			nodes:         []corev1.Node{node("x1")},
			workloads: []kueue.Workload{
				tasWl("tas-a", 2, now.Add(-2*time.Minute)),
				tasWl("tas-b", 1, now.Add(-time.Minute)),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/tas-a": tasAdmission("x1", 2, "2000m"),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-refill": {"default/tas-b"},
			},
		},
		// Gate-off contrast for the two-node fixture: the successor is never popped.
		"gate off: the successor waits for the next cycle": {
			refillEnabled: false,
			nodes:         []corev1.Node{node("x1"), node("x2")},
			workloads: []kueue.Workload{
				tasWl("tas-a", 2, now.Add(-2*time.Minute)),
				tasWl("tas-b", 2, now.Add(-time.Minute)),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/tas-a": tasAdmission("x1", 2, "2000m"),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-refill": {"default/tas-b"},
			},
		},
		// The node fits grow and succ only if old's pods are no longer counted.
		"workload slice replacement: a refilled successor sees the replaced slice's domains released": {
			refillEnabled: true,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
			nodes: []corev1.Node{nodeWithCPU("x1", "4")},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-3*time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(new(tasAdmission("x1", 2, "2")), now.Add(-3*time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-2*time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Obj(),
				*utiltestingapi.MakeWorkload("succ", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/old":  tasAdmission("x1", 2, "2"),
				"default/grow": tasAdmission("x1", 3, "3"),
				"default/succ": tasAdmission("x1", 1, "1"),
			},
		},
		"workload slice scale down: a refilled successor sees the replaced slice's domains released": {
			refillEnabled: true,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
			nodes: []corev1.Node{nodeWithCPU("x1", "3")},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-3*time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(new(tasAdmission("x1", 3, "3")), now.Add(-3*time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-2*time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Obj(),
				*utiltestingapi.MakeWorkload("succ", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/old":  tasAdmission("x1", 3, "3"),
				"default/grow": tasAdmission("x1", 2, "2"),
				"default/succ": tasAdmission("x1", 1, "1"),
			},
		},
		// Without slice-aware placement the replacement is placed on x2 as
		// if it were new, while old's pods keep running on x1.
		"workload slice replacement without slice-aware placement: the replaced slice's domains stay occupied": {
			refillEnabled: true,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: false,
			},
			nodes: []corev1.Node{nodeWithCPU("x1", "2"), nodeWithCPU("x2", "3")},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-3*time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(new(tasAdmission("x1", 2, "2")), now.Add(-3*time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-2*time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Obj(),
				*utiltestingapi.MakeWorkload("succ", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/old":  tasAdmission("x1", 2, "2"),
				"default/grow": tasAdmission("x2", 3, "3"),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-refill": {"default/succ"},
			},
		},
		// Only refill can bring a second replacement of the same slice into
		// the cycle, and it must still conflict with the first one.
		"workload slice replacement: a second replacement of the same slice is not admitted in the same cycle": {
			refillEnabled: true,
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
			nodes: []corev1.Node{nodeWithCPU("x1", "20")},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-3*time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(new(tasAdmission("x1", 2, "2")), now.Add(-3*time.Minute)).
					Obj(),
				*utiltestingapi.MakeWorkload("grow", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-2*time.Minute)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Obj(),
				*utiltestingapi.MakeWorkload("fork", "default").
					Queue("tas-refill-lq").
					Creation(now.Add(-2*time.Minute+time.Second)).
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						UnconstrainedTopologyRequest().
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/old":  tasAdmission("x1", 2, "2"),
				"default/grow": tasAdmission("x1", 3, "3"),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-refill": {"default/fork"},
			},
		},
	}
	for name, tc := range cases {
		for _, recompute := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s recompute:%t", name, recompute), func(t *testing.T) {
				fg := map[featuregate.Feature]bool{
					features.FairSharingRefill:                           tc.refillEnabled,
					features.TASRecomputeAssignmentWithinSchedulingCycle: recompute,
				}
				maps.Copy(fg, tc.featureGates)
				features.SetFeatureGatesDuringTest(t, fg)
				ctx, log := utiltesting.ContextWithLog(t)

				clientBuilder := utiltesting.NewClientBuilder().
					WithLists(
						&kueue.WorkloadList{Items: tc.workloads},
						&corev1.NodeList{Items: tc.nodes},
						&kueue.TopologyList{Items: []kueue.Topology{*singleLevelTopology}},
						&kueue.LocalQueueList{Items: []kueue.LocalQueue{*localQueue}}).
					WithObjects(utiltesting.MakeNamespace("default")).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
					}).
					WithStatusSubresource(&kueue.Workload{}, &kueue.ClusterQueue{}, &kueue.LocalQueue{})
				_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
				cl := clientBuilder.Build()

				recorder := &utiltesting.EventRecorder{}
				cqCache := schdcache.New(cl)
				fakeClock := testingclock.NewFakeClock(now)
				qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
				for i := range tc.nodes {
					cqCache.TASCache().SyncNode(&tc.nodes[i])
				}
				cqCache.AddOrUpdateResourceFlavor(log, tasFlavor.DeepCopy())
				cqCache.AddOrUpdateTopology(log, singleLevelTopology.DeepCopy())
				if err := cqCache.AddClusterQueue(ctx, clusterQueue.DeepCopy()); err != nil {
					t.Fatalf("Inserting clusterQueue %s in cache: %v", clusterQueue.Name, err)
				}
				if err := qManager.AddClusterQueue(ctx, clusterQueue.DeepCopy()); err != nil {
					t.Fatalf("Inserting clusterQueue %s in manager: %v", clusterQueue.Name, err)
				}
				if err := qManager.AddLocalQueue(ctx, localQueue.DeepCopy()); err != nil {
					t.Fatalf("Inserting queue %s/%s in manager: %v", localQueue.Namespace, localQueue.Name, err)
				}

				scheduler := New(qManager, cqCache, cl, recorder,
					WithFairSharing(&config.FairSharing{}),
					WithClock(t, fakeClock),
					WithPreemptionExpectations(preemptexpectations.New()))
				wg := sync.WaitGroup{}
				scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
					func() { wg.Add(1) },
					func() { wg.Done() },
				))

				ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
				go qManager.CleanUpOnContext(ctx)
				defer cancel()

				scheduler.schedule(ctx)
				wg.Wait()

				snapshot, err := cqCache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("unexpected error while building snapshot: %v", err)
				}
				gotAssignments := make(map[workload.Reference]kueue.Admission)
				for _, c := range snapshot.ClusterQueues() {
					for name, w := range c.Workloads {
						if !workload.HasQuotaReservation(w.Obj) {
							t.Errorf("Workload %s is in the cache without a quota reservation", name)
							continue
						}
						gotAssignments[name] = *w.Obj.Status.Admission
					}
				}
				if len(gotAssignments) == 0 {
					gotAssignments = nil
				}
				if diff := cmp.Diff(tc.wantAssignments, gotAssignments); diff != "" {
					t.Errorf("Unexpected assignments (-want,+got):\n%s", diff)
				}
				if diff := cmp.Diff(tc.wantLeft, qManager.Dump(), cmpDump...); diff != "" {
					t.Errorf("Unexpected elements left in the queue (-want,+got):\n%s", diff)
				}
				if diff := cmp.Diff(tc.wantInadmissibleLeft, qManager.DumpInadmissible(), cmpDump...); diff != "" {
					t.Errorf("Unexpected elements left in inadmissible workloads (-want,+got):\n%s", diff)
				}
			})
		}
	}
}

// TestRefillNotTriggeredBySecondPassAdmission covers the second-pass exemption:
// an admission that frees no head slot must not pop a successor. The successor
// can only enter this cycle through a refill pop, as it sits behind a head that
// is inadmissible at nomination; pods-ready tracking stays off so that guard
// cannot mask the reservation guard.
//
// The second pass requires a TAS shape (a delayed topology assignment), which
// neither schedule-test harness supports in combination with fair sharing.
func TestRefillNotTriggeredBySecondPassAdmission(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{features.FairSharingRefill: true})

	now := time.Now().Truncate(time.Second)
	singleLevelTopology := utiltestingapi.MakeTopology("tas-single-level").
		Levels(corev1.LabelHostname).
		Obj()
	tasFlavor := utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName("tas-single-level").
		Obj()
	provCheck := utiltestingapi.MakeAdmissionCheck("prov-check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Active(metav1.ConditionTrue).
		Obj()
	clusterQueue := utiltestingapi.MakeClusterQueue("tas-refill").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "6").Obj()).
		AdmissionChecks("prov-check").
		Obj()
	localQueue := utiltestingapi.MakeLocalQueue("tas-refill-lq", "default").
		ClusterQueue("tas-refill").Obj()
	nodes := []corev1.Node{
		*testingnode.MakeNode("x1").
			Label("tas-node", "true").
			Label(corev1.LabelHostname, "x1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("2"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("x2").
			Label("tas-node", "true").
			Label(corev1.LabelHostname, "x2").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("2"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}
	pendingTASWl := func(name string, pods int, creation time.Time) *utiltestingapi.WorkloadWrapper {
		return utiltestingapi.MakeWorkload(name, "default").
			Queue("tas-refill-lq").
			Creation(creation).
			PodSets(*utiltestingapi.MakePodSet("one", pods).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj())
	}
	// secondPass holds a 2-CPU reservation with its topology assignment still
	// pending, and all checks ready: the second-pass shape.
	secondPass := pendingTASWl("second-pass", 2, now.Add(-4*time.Minute)).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-refill").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "2000m").
					Count(2).
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
					Obj()).
				Obj(),
			now,
		).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		}).
		Obj()
	// blocker is inadmissible at nomination (a retrying admission check), so
	// it occupies the head slot without entering the cycle, where it would
	// collide with the second-pass entry: the iterator holds one entry per CQ.
	blocker := pendingTASWl("blocker", 1, now.Add(-3*time.Minute)).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateRetry,
		}).
		Obj()
	// next fits a free node, so a wrongly triggered refill pop would admit it.
	next := pendingTASWl("next", 2, now.Add(-2*time.Minute)).Obj()

	clientBuilder := utiltesting.NewClientBuilder().
		WithLists(
			&kueue.WorkloadList{Items: []kueue.Workload{*secondPass, *blocker, *next}},
			&corev1.NodeList{Items: nodes},
			&kueue.TopologyList{Items: []kueue.Topology{*singleLevelTopology}},
			&kueue.LocalQueueList{Items: []kueue.LocalQueue{*localQueue}}).
		WithObjects(utiltesting.MakeNamespace("default")).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
		}).
		WithStatusSubresource(&kueue.Workload{}, &kueue.ClusterQueue{}, &kueue.LocalQueue{})
	_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
	cl := clientBuilder.Build()

	recorder := &utiltesting.EventRecorder{}
	cqCache := schdcache.New(cl)
	fakeClock := testingclock.NewFakeClock(now)
	qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
	for i := range nodes {
		cqCache.TASCache().SyncNode(&nodes[i])
	}
	cqCache.AddOrUpdateAdmissionCheck(log, provCheck.DeepCopy())
	cqCache.AddOrUpdateResourceFlavor(log, tasFlavor.DeepCopy())
	cqCache.AddOrUpdateTopology(log, singleLevelTopology.DeepCopy())
	if err := cqCache.AddClusterQueue(ctx, clusterQueue.DeepCopy()); err != nil {
		t.Fatalf("Inserting clusterQueue %s in cache: %v", clusterQueue.Name, err)
	}
	if err := qManager.AddClusterQueue(ctx, clusterQueue.DeepCopy()); err != nil {
		t.Fatalf("Inserting clusterQueue %s in manager: %v", clusterQueue.Name, err)
	}
	if err := qManager.AddLocalQueue(ctx, localQueue.DeepCopy()); err != nil {
		t.Fatalf("Inserting queue %s/%s in manager: %v", localQueue.Namespace, localQueue.Name, err)
	}
	// Seed the cache with the stored object so its resourceVersion matches, as the informer does.
	storedSecondPass := &kueue.Workload{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(secondPass), storedSecondPass); err != nil {
		t.Fatalf("Getting the second-pass workload: %v", err)
	}
	cqCache.AddOrUpdateWorkload(ctx, log, storedSecondPass)
	if !qManager.QueueSecondPassIfNeeded(ctx, secondPass, 0) {
		t.Fatal("expected the workload to be queued for a second pass")
	}
	fakeClock.Step(time.Second)

	scheduler := New(qManager, cqCache, cl, recorder,
		WithFairSharing(&config.FairSharing{}),
		WithClock(t, fakeClock),
		WithPreemptionExpectations(preemptexpectations.New()))
	wg := sync.WaitGroup{}
	scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
		func() { wg.Add(1) },
		func() { wg.Done() },
	))

	ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
	defer cancel()
	go cqCache.CleanUpOnContext(ctx)
	go qManager.CleanUpOnContext(ctx)

	scheduler.schedule(ctx)
	wg.Wait()

	var gotSecondPass kueue.Workload
	if err := cl.Get(ctx, client.ObjectKeyFromObject(secondPass), &gotSecondPass); err != nil {
		t.Fatalf("Getting the second-pass workload: %v", err)
	}
	if !workload.HasQuotaReservation(&gotSecondPass) {
		t.Fatal("The second-pass workload lost its quota reservation")
	}
	psa := gotSecondPass.Status.Admission.PodSetAssignments[0]
	if psa.TopologyAssignment == nil || psa.DelayedTopologyRequest == nil ||
		*psa.DelayedTopologyRequest != kueue.DelayedTopologyRequestStateReady {
		t.Errorf("The second pass did not complete the delayed topology assignment, got assignment %v, delayed state %v",
			psa.TopologyAssignment, psa.DelayedTopologyRequest)
	}

	wantLeft := map[kueue.ClusterQueueReference][]workload.Reference{
		"tas-refill": {"default/next"},
	}
	if diff := cmp.Diff(wantLeft, qManager.Dump(), cmpDump...); diff != "" {
		t.Errorf("The successor did not stay in the heap (-want,+got):\n%s", diff)
	}
	wantInadmissible := map[kueue.ClusterQueueReference][]workload.Reference{
		"tas-refill": {"default/blocker"},
	}
	if diff := cmp.Diff(wantInadmissible, qManager.DumpInadmissible(), cmpDump...); diff != "" {
		t.Errorf("Unexpected inadmissible workloads (-want,+got):\n%s", diff)
	}
}

// TestScheduleForFairSharingRefillTASSpreading checks that a refilled workload
// respects a Required spreading rule. With the default nodes each block fits
// every spread workload, so only the rule keeps them apart.
func TestScheduleForFairSharingRefillTASSpreading(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	eventIgnoreMessage := cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")
	const spread = `{"workloadLabelSelectors":[{"key":"spread-group","operator":"In","values":["refill"]}],` +
		`"rules":[{"topologyKey":"cloud.com/topology-block","maxShareAllowingPlacement":"0.5","enforcementMode":"Required"}]}`

	node := testingnode.MakeNode("x1").
		Label("tas-node", "true").
		Label("cloud.com/topology-block", "b1").
		Label(corev1.LabelHostname, "x1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready()
	nodes := []corev1.Node{
		*node.Clone().Obj(),
		*node.Clone().Name("x2").Label(corev1.LabelHostname, "x2").Obj(),
		*node.Clone().Name("x3").Label("cloud.com/topology-block", "b2").Label(corev1.LabelHostname, "x3").Obj(),
		*node.Clone().Name("x4").Label("cloud.com/topology-block", "b2").Label(corev1.LabelHostname, "x4").Obj(),
	}
	topologies := []kueue.Topology{*utiltestingapi.MakeTopology("tas-two-level").
		Levels("cloud.com/topology-block", corev1.LabelHostname).Obj()}
	resourceFlavors := []kueue.ResourceFlavor{*utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").TopologyName("tas-two-level").Obj()}
	clusterQueues := []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-refill").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "6").Obj()).Obj()}
	base := utiltestingapi.MakeWorkload("spread-a", "default").
		Queue("tas-refill-lq").
		Label("spread-group", "refill").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest("cloud.com/topology-block").
			Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: spread}).
			Request(corev1.ResourceCPU, "1").
			Obj())
	admissionOnX1 := utiltestingapi.MakeAdmission("tas-refill").PodSets(
		utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "1").Count(1).
			TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).Obj()).Obj(),
	).Obj()
	admissionOnX3 := utiltestingapi.MakeAdmission("tas-refill").PodSets(
		utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "1").Count(1).
			TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).Obj()).Obj(),
	).Obj()

	for _, recompute := range []bool{true, false} {
		t.Run(fmt.Sprintf("recompute:%t", recompute), func(t *testing.T) {
			runScheduleForTASCases(t,
				[]kueue.LocalQueue{*utiltestingapi.MakeLocalQueue("tas-refill-lq", "default").ClusterQueue("tas-refill").Obj()}, now,
				map[string]tasScheduleForTASCase{
					"the refilled successor is spread away from its predecessor's block": {
						featureGates: map[featuregate.Feature]bool{
							features.FairSharingRefill:                           true,
							features.TASTopologySpreading:                        true,
							features.TASRecomputeAssignmentWithinSchedulingCycle: recompute,
						},
						fairSharing:     &config.FairSharing{},
						nodes:           nodes,
						topologies:      topologies,
						resourceFlavors: resourceFlavors,
						clusterQueues:   clusterQueues,
						workloads: []kueue.Workload{
							*base.Clone().Creation(now.Add(-2 * time.Minute)).Obj(),
							*base.Clone().Name("spread-b").Creation(now.Add(-time.Minute)).Obj(),
						},
						wantNewAssignments: map[workload.Reference]kueue.Admission{
							"default/spread-a": *admissionOnX1.DeepCopy(),
							"default/spread-b": *admissionOnX3.DeepCopy(),
						},
						wantEvents: []utiltesting.EventRecord{
							utiltesting.MakeEventRecord("default", "spread-a", "QuotaReserved", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-a", "Admitted", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-b", "QuotaReserved", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-b", "Admitted", corev1.EventTypeNormal).Obj(),
						},
						eventCmpOpts: cmp.Options{eventIgnoreMessage, cmpopts.SortSlices(utiltesting.SortEvents)},
					},
					// The third may share a block: each block then holds half the group.
					"a refill chain of three fills both blocks without exceeding the share": {
						featureGates: map[featuregate.Feature]bool{
							features.FairSharingRefill:                           true,
							features.TASTopologySpreading:                        true,
							features.TASRecomputeAssignmentWithinSchedulingCycle: recompute,
						},
						fairSharing:     &config.FairSharing{},
						nodes:           nodes,
						topologies:      topologies,
						resourceFlavors: resourceFlavors,
						clusterQueues:   clusterQueues,
						workloads: []kueue.Workload{
							*base.Clone().Creation(now.Add(-3 * time.Minute)).Obj(),
							*base.Clone().Name("spread-b").Creation(now.Add(-2 * time.Minute)).Obj(),
							*base.Clone().Name("spread-c").Creation(now.Add(-time.Minute)).Obj(),
						},
						wantNewAssignments: map[workload.Reference]kueue.Admission{
							"default/spread-a": *admissionOnX1.DeepCopy(),
							"default/spread-b": *admissionOnX3.DeepCopy(),
							"default/spread-c": *admissionOnX1.DeepCopy(),
						},
						wantEvents: []utiltesting.EventRecord{
							utiltesting.MakeEventRecord("default", "spread-a", "QuotaReserved", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-a", "Admitted", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-b", "QuotaReserved", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-b", "Admitted", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-c", "QuotaReserved", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-c", "Admitted", corev1.EventTypeNormal).Obj(),
						},
						eventCmpOpts: cmp.Options{eventIgnoreMessage, cmpopts.SortSlices(utiltesting.SortEvents)},
					},
					// grow is counted and the slice it replaces is not, so b1 holds
					// half the group and spread-b fits there; b2 has no room left.
					"a workload slice replacement is counted once": {
						featureGates: map[featuregate.Feature]bool{
							features.FairSharingRefill:                           true,
							features.TASTopologySpreading:                        true,
							features.TASRecomputeAssignmentWithinSchedulingCycle: recompute,
							features.ElasticJobsViaWorkloadSlicesWithTAS:         true,
						},
						fairSharing: &config.FairSharing{},
						nodes: []corev1.Node{
							*node.Clone().Obj(),
							*node.Clone().Name("x3").Label("cloud.com/topology-block", "b2").Label(corev1.LabelHostname, "x3").
								StatusAllocatable(corev1.ResourceList{
									corev1.ResourceCPU:  resource.MustParse("1"),
									corev1.ResourcePods: resource.MustParse("10"),
								}).Obj(),
						},
						topologies:      topologies,
						resourceFlavors: resourceFlavors,
						clusterQueues:   clusterQueues,
						workloads: []kueue.Workload{
							*base.Clone().Name("other").Creation(now.Add(-4*time.Minute)).
								ReserveQuotaAt(admissionOnX3.DeepCopy(), now.Add(-4*time.Minute)).Obj(),
							*base.Clone().Name("old").Creation(now.Add(-3*time.Minute)).
								Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
								PodSets(*utiltestingapi.MakePodSet("one", 1).
									UnconstrainedTopologyRequest().
									Request(corev1.ResourceCPU, "1").
									Obj()).
								ReserveQuotaAt(admissionOnX1.DeepCopy(), now.Add(-3*time.Minute)).Obj(),
							*base.Clone().Name("grow").Creation(now.Add(-2*time.Minute)).
								Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
								Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
								PodSets(*utiltestingapi.MakePodSet("one", 2).
									UnconstrainedTopologyRequest().
									Request(corev1.ResourceCPU, "1").
									Obj()).
								Obj(),
							*base.Clone().Name("spread-b").Creation(now.Add(-time.Minute)).Obj(),
						},
						wantNewAssignments: map[workload.Reference]kueue.Admission{
							"default/other": *admissionOnX3.DeepCopy(),
							"default/old":   *admissionOnX1.DeepCopy(),
							"default/grow": *utiltestingapi.MakeAdmission("tas-refill").PodSets(
								utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "2").Count(2).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj(),
							).Obj(),
							"default/spread-b": *admissionOnX1.DeepCopy(),
						},
						wantEvents: []utiltesting.EventRecord{
							utiltesting.MakeEventRecord("default", "grow", "QuotaReserved", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "grow", "Admitted", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "old", "WorkloadSliceReplaced", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-b", "QuotaReserved", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-b", "Admitted", corev1.EventTypeNormal).Obj(),
						},
						eventCmpOpts: cmp.Options{eventIgnoreMessage, cmpopts.SortSlices(utiltesting.SortEvents)},
					},
					"gate off: the successor waits for the next cycle": {
						featureGates: map[featuregate.Feature]bool{
							features.FairSharingRefill:                           false,
							features.TASTopologySpreading:                        true,
							features.TASRecomputeAssignmentWithinSchedulingCycle: recompute,
						},
						fairSharing:     &config.FairSharing{},
						nodes:           nodes,
						topologies:      topologies,
						resourceFlavors: resourceFlavors,
						clusterQueues:   clusterQueues,
						workloads: []kueue.Workload{
							*base.Clone().Creation(now.Add(-2 * time.Minute)).Obj(),
							*base.Clone().Name("spread-b").Creation(now.Add(-time.Minute)).Obj(),
						},
						wantNewAssignments: map[workload.Reference]kueue.Admission{
							"default/spread-a": *admissionOnX1.DeepCopy(),
						},
						wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
							"tas-refill": {"default/spread-b"},
						},
						wantEvents: []utiltesting.EventRecord{
							utiltesting.MakeEventRecord("default", "spread-a", "QuotaReserved", corev1.EventTypeNormal).Obj(),
							utiltesting.MakeEventRecord("default", "spread-a", "Admitted", corev1.EventTypeNormal).Obj(),
						},
						eventCmpOpts: cmp.Options{eventIgnoreMessage, cmpopts.SortSlices(utiltesting.SortEvents)},
					},
				})
		})
	}
}
