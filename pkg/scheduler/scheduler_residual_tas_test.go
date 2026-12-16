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
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestDeferredFitFlavorScanWithResidualTASPods(t *testing.T) {
	const residualMessage = "Workload will fit after bound Pods from released TAS reservations terminate or are deleted"
	const overlapMessage = "Workload has overlapping preemption targets with another workload, but will fit after these preemptions complete"
	cases := map[string]struct {
		residual       bool
		preemptor      bool
		fungibility    bool
		preserve       bool
		wantScan       bool
		wantNextFlavor kueue.ResourceFlavorReference
		wantNextMode   flavorassigner.FlavorAssignmentMode
		wantMessage    string
		wantRequeue    qcache.RequeueReason
		// wantRetry is whether the entry is retried when the deleting Pod it
		// waits for counts as stuck.
		wantRetry bool
	}{
		"residual wait explores the alternate flavor": {
			residual: true, fungibility: true, preserve: true, wantScan: true,
			wantNextFlavor: "b", wantNextMode: flavorassigner.Fit,
			wantMessage: residualMessage, wantRequeue: qcache.RequeueReasonGeneric, wantRetry: true,
		},
		"residual wait explores the alternate flavor without preserving contention progress": {
			residual: true, fungibility: true, wantScan: true,
			wantNextFlavor: "b", wantNextMode: flavorassigner.Fit,
			wantMessage: residualMessage, wantRequeue: qcache.RequeueReasonGeneric, wantRetry: true,
		},
		"flavor fungibility disabled retries the preferred flavor": {
			residual: true, wantScan: true,
			wantNextFlavor: "a", wantNextMode: flavorassigner.DeferredFit,
			wantMessage: residualMessage, wantRequeue: qcache.RequeueReasonGeneric, wantRetry: true,
		},
		"a preemptor waiting for residual Pods keeps the head": {
			residual: true, preemptor: true, fungibility: true, preserve: true, wantScan: true,
			wantNextFlavor: "b", wantNextMode: flavorassigner.Fit,
			wantMessage: residualMessage, wantRequeue: qcache.RequeueReasonPendingPreemption,
		},
		"overlapping preemptions restart the flavor scan": {
			fungibility: true, preserve: true,
			wantNextFlavor: "a", wantNextMode: flavorassigner.DeferredFit,
			wantMessage: overlapMessage, wantRequeue: qcache.RequeueReasonPendingPreemption,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.FlavorFungibility, tc.fungibility)
			features.SetFeatureGateDuringTest(t, features.FlavorFungibilityPreserveScanProgress, tc.preserve)
			features.SetFeatureGateDuringTest(t, features.TASRecomputeAssignmentWithinSchedulingCycle, false)
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewFakeClient()
			cache := schdcache.New(cl)
			cache.AddOrUpdateTopology(log, utiltestingapi.MakeDefaultOneLevelTopology("topology"))
			for _, flavor := range []string{"a", "b"} {
				cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavor).
					NodeLabel("group", flavor).TopologyName("topology").Obj())
				cache.TASCache().SyncNode(testingnode.MakeNode(flavor).
					Label("group", flavor).Label(corev1.LabelHostname, flavor).
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10")}).Ready().Obj())
			}
			cq := utiltestingapi.MakeClusterQueue("cq").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("a").Resource(corev1.ResourceCPU, "1").Obj(),
				*utiltestingapi.MakeFlavorQuotas("b").Resource(corev1.ResourceCPU, "1").Obj()).Obj()
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("adding ClusterQueue: %v", err)
			}
			pod := testingpod.MakePod("old", "ns").NodeName("a").Request(corev1.ResourceCPU, "1").
				Annotation(kueue.WorkloadAnnotation, "released").Obj()
			now := metav1.Now()
			pod.DeletionTimestamp = &now
			cache.TASCache().UpdateTASPodUsage(pod, log)
			incoming := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "ns").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj()).Obj())
			incoming.ClusterQueue = "cq"
			snap, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			s := New(nil, cache, cl, &utiltesting.EventRecorder{})
			result, err := s.getAssignments(ctx, log, incoming, snap)
			if err != nil {
				t.Fatalf("getAssignments: %v", err)
			}
			asgn, targets := result.assignment, result.targets
			if asgn.RepresentativeMode() != flavorassigner.DeferredFit || !asgn.WaitingForResidualTASPods || len(targets) != 0 {
				t.Fatalf("expected residual DeferredFit without victims, got mode=%v waiting=%t targets=%v", asgn.RepresentativeMode(), asgn.WaitingForResidualTASPods, targets)
			}
			e := entry{Info: *incoming, IsPreemptor: tc.preemptor, clusterQueueSnapshot: snap.ClusterQueue("cq")}
			e.recordAssignment(result)
			// Exercise the overlapping-preemptions DeferredFit branch with the same recorded scan.
			e.assignment.WaitingForResidualTASPods = tc.residual
			e.waitingForOverlappingPreemptions = !tc.residual
			s.processEntry(ctx, &e, snap, preemption.PreemptedWorkloads{}, nil)
			if e.inadmissibleMsg != tc.wantMessage {
				t.Errorf("inadmissible message=%q, want %q", e.inadmissibleMsg, tc.wantMessage)
			}
			if got := e.FlavorScanState != nil; got != tc.wantScan {
				t.Errorf("retained scan state=%t, want %t", got, tc.wantScan)
			}
			if diff := cmp.Diff(tc.wantRequeue, e.requeueReason); diff != "" {
				t.Errorf("Unexpected requeue reason (-want,+got):\n%s", diff)
			}
			var wantRetryAt *time.Time
			if tc.wantRetry {
				wantRetryAt = new(pod.DeletionTimestamp.Add(defaultResidualTASPodDeletionTolerance))
			}
			if diff := cmp.Diff(wantRetryAt, e.retryAt); diff != "" {
				t.Errorf("Unexpected retryAt (-want,+got):\n%s", diff)
			}
			// A new cycle discards speculative booking but still sees the bound Pod.
			s.schedulingCycle++
			nextSnapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("next snapshot: %v", err)
			}
			nextResult, err := s.getAssignments(ctx, log, &e.Info, nextSnapshot)
			if err != nil {
				t.Fatalf("next getAssignments: %v", err)
			}
			next, targets := nextResult.assignment, nextResult.targets
			if got := next.PodSets[0].Flavors[corev1.ResourceCPU].Name; got != tc.wantNextFlavor {
				t.Errorf("next flavor=%s, want %s", got, tc.wantNextFlavor)
			}
			if got := next.RepresentativeMode(); got != tc.wantNextMode || len(targets) != 0 {
				t.Errorf("next mode=%v targets=%v, want %v without victims", got, targets, tc.wantNextMode)
			}
		})
	}
}

func TestPartialAdmissionWithResidualTASPods(t *testing.T) {
	cases := map[string]struct {
		victimCount   int32
		deleting      bool
		partial       bool
		wantMode      flavorassigner.FlavorAssignmentMode
		wantCount     int32
		wantWaiting   bool
		wantPreempted bool
	}{
		"wait rather than preempt another victim": {victimCount: 2, deleting: true, partial: true, wantMode: flavorassigner.DeferredFit, wantCount: 3, wantWaiting: true},
		"allow partial fit without preemption":    {victimCount: 1, deleting: true, partial: true, wantMode: flavorassigner.Fit, wantCount: 1},
		"allow ordinary partial preemption":       {victimCount: 2, partial: true, wantMode: flavorassigner.Preempt, wantCount: 2, wantPreempted: true},
		"partial admission disabled":              {victimCount: 2, deleting: true, wantMode: flavorassigner.DeferredFit, wantCount: 3, wantWaiting: true},
	}
	for _, cacheEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("candidate-cache=%t", cacheEnabled), func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ClassicalPreemptionCandidateOrderCache, cacheEnabled)
			for name, tc := range cases {
				t.Run(name, func(t *testing.T) {
					features.SetFeatureGateDuringTest(t, features.PartialAdmission, tc.partial)
					ctx, log := utiltesting.ContextWithLog(t)
					cl := utiltesting.NewFakeClient()
					cache := schdcache.New(cl)
					cache.AddOrUpdateTopology(log, utiltestingapi.MakeDefaultOneLevelTopology("topology"))
					for _, flavor := range []string{"a", "b"} {
						cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavor).
							NodeLabel("group", flavor).TopologyName("topology").Obj())
						cpu := "2"
						if flavor == "b" {
							cpu = "3"
						}
						cache.TASCache().SyncNode(testingnode.MakeNode(flavor).
							Label("group", flavor).Label(corev1.LabelHostname, flavor).
							StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourcePods: resource.MustParse("32")}).Ready().Obj())
					}
					cq := utiltestingapi.MakeClusterQueue("cq").
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas("a").Resource(corev1.ResourceCPU, "2").Obj(),
							*utiltestingapi.MakeFlavorQuotas("b").Resource(corev1.ResourceCPU, "10").Obj()).
						Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
						FlavorFungibility(kueue.FlavorFungibility{WhenCanPreempt: kueue.MayStopSearch}).Obj()
					if err := cache.AddClusterQueue(ctx, cq); err != nil {
						t.Fatalf("adding ClusterQueue: %v", err)
					}
					victim := utiltestingapi.MakeWorkload("victim", "ns").Priority(0).
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, int(tc.victimCount)).
							Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj()).
						ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Count(tc.victimCount).Assignment(corev1.ResourceCPU, "a", resource.NewQuantity(int64(tc.victimCount), resource.DecimalSI).String()).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"a"}, tc.victimCount).Obj()).Obj()).Obj()).Obj(), time.Now()).Obj()
					if !cache.AddOrUpdateWorkload(ctx, log, victim) {
						t.Fatal("adding victim reservation")
					}
					pod := testingpod.MakePod("old", "ns").NodeName("b").Request(corev1.ResourceCPU, "3").Obj()
					pod.Annotations = map[string]string{kueue.WorkloadAnnotation: "released"}
					if tc.deleting {
						now := metav1.Now()
						pod.DeletionTimestamp = &now
					}
					cache.TASCache().UpdateTASPodUsage(pod, log)
					snap, err := cache.Snapshot(ctx)
					if err != nil {
						t.Fatalf("snapshot: %v", err)
					}
					incoming := workload.NewInfo(log, utiltestingapi.MakeWorkload("incoming", "ns").Priority(10).
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 3).SetMinimumCount(1).
							Request(corev1.ResourceCPU, "1").RequiredTopologyRequest(corev1.LabelHostname).Obj()).Obj())
					incoming.ClusterQueue = "cq"
					beforeUsage := maps.Clone(snap.ClusterQueue("cq").ResourceNode.Usage)
					capacity := func() map[kueue.ResourceFlavorReference]string {
						t.Helper()
						result := make(map[kueue.ResourceFlavorReference]string)
						for flavor, tasFlavor := range snap.ClusterQueue("cq").TASFlavors {
							value, err := tasFlavor.SerializeFreeCapacityPerDomain()
							if err != nil {
								t.Fatalf("serializing TAS capacity: %v", err)
							}
							result[flavor] = value
						}
						return result
					}
					beforeCapacity := capacity()
					s := New(nil, cache, cl, &utiltesting.EventRecorder{})
					for attempt := range 2 {
						t.Run(fmt.Sprintf("attempt=%d", attempt), func(t *testing.T) {
							incoming := workload.NewInfo(log, incoming.Obj)
							incoming.ClusterQueue = "cq"
							result, err := s.getAssignments(ctx, log, incoming, snap)
							if err != nil {
								t.Fatalf("getAssignments() error = %v", err)
							}
							asgn, targets := result.assignment, result.targets
							if got := asgn.RepresentativeMode(); got != tc.wantMode {
								t.Fatalf("mode=%v, want %v", got, tc.wantMode)
							}
							if asgn.PodSets[0].Count != tc.wantCount || asgn.WaitingForResidualTASPods != tc.wantWaiting {
								t.Fatalf("count=%d, waiting=%t; want count=%d, waiting=%t", asgn.PodSets[0].Count, asgn.WaitingForResidualTASPods, tc.wantCount, tc.wantWaiting)
							}
							if tc.wantPreempted {
								if len(targets) != 1 || targets[0].WorkloadInfo.Obj.Name != victim.Name {
									t.Fatalf("expected victim preemption, got %v", targets)
								}
							} else if len(targets) != 0 {
								t.Fatalf("unexpected preemption targets: %v", targets)
							}
							if len(snap.ClusterQueue("cq").Workloads) != 1 {
								t.Fatal("assignment probe removed victim reservation from snapshot")
							}
							if diff := cmp.Diff(beforeUsage, snap.ClusterQueue("cq").ResourceNode.Usage); diff != "" {
								t.Fatalf("assignment probe changed quota usage (-before,+after):\n%s", diff)
							}
							if diff := cmp.Diff(beforeCapacity, capacity()); diff != "" {
								t.Fatalf("assignment probe changed TAS capacity (-before,+after):\n%s", diff)
							}
						})
					}
				})
			}
		})
	}
}

func TestMultiVictimPreemptionWithResidualTASPods(t *testing.T) {
	cases := map[string]struct {
		released    []string
		midEvicted  bool
		count       int
		quota       string
		wantWaiting bool
		wantNoFit   bool
	}{
		"first victim releases quota":                        {released: []string{"low"}, midEvicted: true, count: 2, wantWaiting: true},
		"second victim releases quota first":                 {released: []string{"mid"}, midEvicted: true, count: 2, wantWaiting: true},
		"both victims release quota":                         {released: []string{"low", "mid"}, midEvicted: true, count: 2, wantWaiting: true},
		"quota fits but another victim still holds topology": {released: []string{"low"}, midEvicted: true, count: 2, quota: "20", wantWaiting: true},
		"a new victim is still needed for quota":             {released: []string{"low"}, count: 2},
		"existing victims cannot free enough capacity":       {released: []string{"low"}, midEvicted: true, count: 3, wantNoFit: true},
	}
	for _, cacheEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("candidate-cache=%t", cacheEnabled), func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ClassicalPreemptionCandidateOrderCache, cacheEnabled)
			for name, tc := range cases {
				t.Run(name, func(t *testing.T) {
					ctx, log := utiltesting.ContextWithLog(t)
					cl := utiltesting.NewFakeClient()
					cache := schdcache.New(cl)
					cache.AddOrUpdateTopology(log, utiltestingapi.MakeDefaultOneLevelTopology("topology"))
					cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("tas").
						NodeLabel("group", "tas").TopologyName("topology").Obj())
					quota := tc.quota
					if quota == "" {
						quota = "15"
					}
					cq := utiltestingapi.MakeClusterQueue("cq").
						ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas").Resource(corev1.ResourceCPU, quota).Obj()).
						Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).Obj()
					if err := cache.AddClusterQueue(ctx, cq); err != nil {
						t.Fatalf("adding ClusterQueue: %v", err)
					}
					victims := make(map[string]*kueue.Workload)
					for i, name := range []string{"low", "mid", "other"} {
						cache.TASCache().SyncNode(testingnode.MakeNode(name).
							Label("group", "tas").Label(corev1.LabelHostname, name).
							StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourcePods: resource.MustParse("32")}).Ready().Obj())
						wl := utiltestingapi.MakeWorkload(name, "ns").UID(types.UID(name)).Priority(int32(i+1)).
							PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
								Request(corev1.ResourceCPU, "5").UnconstrainedTopologyRequest().Obj()).
							ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "tas", "5").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{name}, 1).Obj()).Obj()).Obj()).Obj(), time.Now())
						if name == "low" || (name == "mid" && tc.midEvicted) {
							wl.EvictedAt(time.Now())
						}
						victims[name] = wl.Obj()
						if !cache.AddOrUpdateWorkload(ctx, log, wl.Obj()) {
							t.Fatalf("adding %s reservation", name)
						}
						pod := testingpod.MakePod(name, "ns").UID(name+"-pod").
							NodeName(name).Request(corev1.ResourceCPU, "5").
							Annotation(kueue.WorkloadAnnotation, name).Obj()
						cache.TASCache().UpdateTASPodUsage(pod, log)
					}
					for _, name := range tc.released {
						wl := victims[name].DeepCopy()
						workload.UnsetQuotaReservationWithCondition(wl, "Pending", "Eviction complete", time.Now())
						cache.AddOrUpdateWorkload(ctx, log, wl)
					}
					snap, err := cache.Snapshot(ctx)
					if err != nil {
						t.Fatalf("snapshot: %v", err)
					}
					incoming := workload.NewInfo(log, utiltestingapi.MakeWorkload("high", "ns").Priority(4).
						PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, tc.count).
							Request(corev1.ResourceCPU, "5").UnconstrainedTopologyRequest().Obj()).Obj())
					incoming.ClusterQueue = "cq"
					cqSnapshot := snap.ClusterQueue("cq")
					beforeUsage := maps.Clone(cqSnapshot.ResourceNode.Usage)
					beforeWorkloads := maps.Clone(cqSnapshot.Workloads)
					capacity := func() string {
						t.Helper()
						value, err := cqSnapshot.TASFlavors["tas"].SerializeFreeCapacityPerDomain()
						if err != nil {
							t.Fatalf("serializing TAS capacity: %v", err)
						}
						return value
					}
					beforeCapacity := capacity()
					s := New(nil, cache, cl, &utiltesting.EventRecorder{})
					for attempt := range 2 {
						t.Run(fmt.Sprintf("attempt=%d", attempt), func(t *testing.T) {
							incoming := workload.NewInfo(log, incoming.Obj)
							incoming.ClusterQueue = "cq"
							result, err := s.getAssignments(ctx, log, incoming, snap)
							if err != nil {
								t.Fatalf("getAssignments() error = %v", err)
							}
							asgn, targets := result.assignment, result.targets
							if asgn.WaitingForResidualTASPods != tc.wantWaiting {
								t.Errorf("waiting for residual Pods=%t, want %t", asgn.WaitingForResidualTASPods, tc.wantWaiting)
							}
							switch {
							case tc.wantWaiting:
								if asgn.RepresentativeMode() != flavorassigner.DeferredFit || len(targets) != 0 {
									t.Errorf("expected deferred admission without new victims, got mode=%v targets=%v", asgn.RepresentativeMode(), targets)
								}
							case tc.wantNoFit:
								if asgn.RepresentativeMode() != flavorassigner.NoFit {
									t.Errorf("expected topology rejection, got mode=%v", asgn.RepresentativeMode())
								}
							default:
								if asgn.RepresentativeMode() != flavorassigner.Preempt || len(targets) == 0 {
									t.Errorf("expected legitimate preemption, got mode=%v targets=%v", asgn.RepresentativeMode(), targets)
								}
							}
							if diff := cmp.Diff(beforeUsage, cqSnapshot.ResourceNode.Usage); diff != "" {
								t.Errorf("probe changed quota usage (-before,+after):\n%s", diff)
							}
							if !maps.Equal(beforeWorkloads, cqSnapshot.Workloads) {
								t.Error("probe changed reservations")
							}
							if after := capacity(); beforeCapacity != after {
								t.Errorf("probe changed TAS capacity: before %s, after %s", beforeCapacity, after)
							}
						})
					}
				})
			}
		})
	}
}

func TestScheduleWithResidualTASPods(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	const residualMessage = "Workload will fit after bound Pods from released TAS reservations terminate or are deleted"
	topology := *utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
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
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}
	flavor := *utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName("tas-single-level").
		Obj()
	cq := *utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "10").Obj()).
		Obj()
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("tas-main", "default").ClusterQueue("tas-main").Obj(),
	}
	// waiting fits only on x1.
	waiting := utiltestingapi.MakeWorkload("waiting", "default").
		Queue("tas-main").
		Priority(10).
		PodSets(*utiltestingapi.MakePodSet("main", 2).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		Obj()
	bystander := utiltestingapi.MakeWorkload("bystander", "default").
		Queue("tas-main").
		PodSets(*utiltestingapi.MakePodSet("main", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		Obj()
	cases := map[string]tasScheduleForTASCase{
		"a Workload waiting for residual Pods does not block a Workload that fits elsewhere": {
			nodes:           nodes,
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{flavor},
			clusterQueues:   []kueue.ClusterQueue{cq},
			// The Pod of a released reservation still holds x1.
			tasPods: []corev1.Pod{*testingpod.MakePod("residual", "default").
				Annotation(kueue.WorkloadAnnotation, "released").
				Request(corev1.ResourceCPU, "2").
				NodeName("x1").
				DeletionTimestamp(now).
				Finalizer("kueue.x-k8s.io/test").
				Obj()},
			workloads:      []kueue.Workload{*waiting.DeepCopy(), *bystander.DeepCopy()},
			scheduleCycles: 2,
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/bystander": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Assignment(corev1.ResourceCPU, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&topology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/waiting"},
			},
			eventCmpOpts: cmp.Options{cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "waiting", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "bystander", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "bystander", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"a Workload waiting for residual Pods in one flavor is admitted in a free flavor in the next cycle": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("a1").
					Label("group", "a").
					Label(corev1.LabelHostname, "a1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1").
					Label("group", "b").
					Label(corev1.LabelHostname, "b1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies: []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("a").NodeLabel("group", "a").TopologyName("tas-single-level").Obj(),
				*utiltestingapi.MakeResourceFlavor("b").NodeLabel("group", "b").TopologyName("tas-single-level").Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-main").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("a").Resource(corev1.ResourceCPU, "1").Obj(),
					*utiltestingapi.MakeFlavorQuotas("b").Resource(corev1.ResourceCPU, "1").Obj()).
				Obj()},
			// The Pod of a released reservation still holds a1.
			tasPods: []corev1.Pod{*testingpod.MakePod("residual", "default").
				Annotation(kueue.WorkloadAnnotation, "released").
				Request(corev1.ResourceCPU, "1").
				NodeName("a1").
				DeletionTimestamp(now).
				Finalizer("kueue.x-k8s.io/test").
				Obj()},
			workloads: []kueue.Workload{*utiltestingapi.MakeWorkload("waiting", "default").
				Queue("tas-main").
				PodSets(*utiltestingapi.MakePodSet("main", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				Obj()},
			scheduleCycles: 2,
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/waiting": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Assignment(corev1.ResourceCPU, "b", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&topology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "waiting", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "waiting", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "waiting", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"a residual Pod within the tolerance after its deletion deadline is waited for": {
			nodes:           nodes,
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{flavor},
			clusterQueues:   []kueue.ClusterQueue{cq},
			tasPods: []corev1.Pod{*testingpod.MakePod("residual", "default").
				Annotation(kueue.WorkloadAnnotation, "released").
				Request(corev1.ResourceCPU, "2").
				NodeName("x1").
				DeletionTimestamp(now.Add(-time.Minute)).
				Finalizer("kueue.x-k8s.io/test").
				Obj()},
			workloads: []kueue.Workload{*waiting.DeepCopy()},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/waiting"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "waiting", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).
					Message(residualMessage).
					Obj(),
			},
		},
		"a residual Pod past the tolerance after its deletion deadline is not waited for": {
			nodes:           nodes,
			topologies:      []kueue.Topology{topology},
			resourceFlavors: []kueue.ResourceFlavor{flavor},
			clusterQueues:   []kueue.ClusterQueue{cq},
			tasPods: []corev1.Pod{*testingpod.MakePod("residual", "default").
				Annotation(kueue.WorkloadAnnotation, "released").
				Request(corev1.ResourceCPU, "2").
				NodeName("x1").
				DeletionTimestamp(now.Add(-3 * time.Minute)).
				Finalizer("kueue.x-k8s.io/test").
				Obj()},
			workloads: []kueue.Workload{*waiting.DeepCopy()},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/waiting"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "waiting", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).
					// The stuck Pod still holds x1.
					Message(`couldn't assign flavors to pod set main: topology "tas-single-level" allows to fit only 1 out of 2 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 2; excluded: resource "cpu": 1`).
					Obj(),
			},
		},
	}
	runScheduleForTASCases(t, queues, now, cases)
}
