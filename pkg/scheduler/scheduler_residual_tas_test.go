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
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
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
		fungibility    bool
		preserve       bool
		wantScan       bool
		wantNextFlavor kueue.ResourceFlavorReference
		wantNextMode   flavorassigner.FlavorAssignmentMode
		wantMessage    string
	}{
		"residual wait explores the alternate flavor": {
			residual: true, fungibility: true, preserve: true, wantScan: true,
			wantNextFlavor: "b", wantNextMode: flavorassigner.Fit,
			wantMessage: residualMessage,
		},
		"residual wait explores the alternate flavor without preserving contention progress": {
			residual: true, fungibility: true, wantScan: true,
			wantNextFlavor: "b", wantNextMode: flavorassigner.Fit,
			wantMessage: residualMessage,
		},
		"flavor fungibility disabled retries the preferred flavor": {
			residual: true, wantScan: true,
			wantNextFlavor: "a", wantNextMode: flavorassigner.DeferredFit,
			wantMessage: residualMessage,
		},
		"overlapping preemptions restart the flavor scan": {
			fungibility: true, preserve: true,
			wantNextFlavor: "a", wantNextMode: flavorassigner.DeferredFit,
			wantMessage: overlapMessage,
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
			e := entry{Info: *incoming, clusterQueueSnapshot: snap.ClusterQueue("cq")}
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
			if e.requeueReason != qcache.RequeueReasonPendingPreemption {
				t.Errorf("requeue reason=%s, want PendingPreemption", e.requeueReason)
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

func unmanagedPodPreemptionCases() map[string]tasScheduleForTASCase {
	gpu := corev1.ResourceName("nvidia.com/gpu")
	const rack = "example.com/rack"
	type testCase struct {
		priority                  int32
		workloadName              string
		policy                    *corev1.PreemptionPolicy
		count                     int
		quota                     string
		wantFit                   bool
		otherPodSet               *kueue.PodSet
		resolvedPriority          *int32
		priorityClass             *schedulingv1.PriorityClass
		disableResidualAccounting bool
		otherAssignment           *utiltestingapi.PodSetAssignmentWrapper
		wantPendingReason         string
	}
	namedClass := utiltesting.MakePriorityClass("training").PriorityValue(100).Obj()
	nonPreemptingClass := namedClass.DeepCopy()
	nonPreemptingClass.PreemptionPolicy = new(corev1.PreemptNever)
	cases := map[string]testCase{
		"lower priority unmanaged pod":            {priority: -50, count: 2, quota: "8", wantFit: true},
		"same priority unmanaged pod":             {count: 2, quota: "8"},
		"pod with a workload reference":           {priority: -50, workloadName: "old", count: 2, quota: "8"},
		"preemption disabled":                     {priority: -50, policy: new(corev1.PreemptNever), count: 2, quota: "8"},
		"cannot place entire job":                 {priority: -50, count: 3, quota: "12"},
		"insufficient quota":                      {priority: -50, count: 2, quota: "4", wantPendingReason: kueue.WorkloadQuotaReservedReasonExceedsMaxQuota},
		"named priority class allows preemption":  {count: 2, quota: "8", priorityClass: namedClass, wantFit: true},
		"named priority class forbids preemption": {count: 2, quota: "8", priorityClass: nonPreemptingClass},
	}
	cases["same priority unmanaged pod with residual accounting disabled"] = testCase{
		count: 2, quota: "8", wantFit: true, disableResidualAccounting: true,
	}
	zeroCount := utiltestingapi.MakePodSet("empty", 0).Request(gpu, "4").RequiredTopologyRequest(rack).Obj()
	zeroCount.Template.Spec.PreemptionPolicy = new(corev1.PreemptNever)
	cases["zero-count PodSet cannot veto preemption"] = testCase{priority: -50, count: 2, quota: "8", wantFit: true, otherPodSet: zeroCount,
		otherAssignment: utiltestingapi.MakePodSetAssignment("empty").Count(0).Assignment(gpu, "unmanaged-preemption-gpu", "0"),
	}
	reducible := utiltestingapi.MakePodSet("reducible", 1).SetMinimumCount(0).Request(corev1.ResourceCPU, "2").Obj()
	reducible.Template.Spec.PreemptionPolicy = new(corev1.PreemptNever)
	cases["PodSet reduced to zero cannot veto preemption"] = testCase{priority: -50, count: 2, quota: "8", wantFit: true, otherPodSet: reducible,
		otherAssignment: utiltestingapi.MakePodSetAssignment("reducible").Count(0).Assignment(corev1.ResourceCPU, "cpu", "0"),
	}
	cases["non-TAS launcher needs no topology assignment"] = testCase{
		priority: -50, count: 2, quota: "8", wantFit: true,
		otherPodSet:     utiltestingapi.MakePodSet("launcher", 1).Request(corev1.ResourceCPU, "1").Obj(),
		otherAssignment: utiltestingapi.MakePodSetAssignment("launcher").Assignment(corev1.ResourceCPU, "cpu", "1"),
	}
	cases["resolved Pod priority takes precedence over the current default"] = testCase{
		priority: 0, count: 2, quota: "8", resolvedPriority: new(int32(0)),
	}
	nodes := []corev1.Node{
		*testingnode.MakeNode("a").Label(rack, "rack-1").Label(corev1.LabelHostname, "a").
			StatusAllocatable(corev1.ResourceList{gpu: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).Ready().Obj(),
		*testingnode.MakeNode("b").Label(rack, "rack-1").Label(corev1.LabelHostname, "b").
			StatusAllocatable(corev1.ResourceList{gpu: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")}).Ready().Obj(),
	}
	levels := []string{rack, corev1.LabelHostname}
	topology := utiltestingapi.MakeTopology("unmanaged-preemption").Levels(levels...).Obj()
	gpuFlavor := utiltestingapi.MakeResourceFlavor("unmanaged-preemption-gpu").TopologyName(topology.Name).Obj()
	cpuFlavor := utiltestingapi.MakeResourceFlavor("cpu").Obj()
	result := make(map[string]tasScheduleForTASCase, len(cases))
	for name, tc := range cases {
		pod := testingpod.MakePod("verify", "default").UID("verify").
			NodeName("a").Request(gpu, "4").StatusPhase(corev1.PodRunning).
			Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").Obj()
		pod.Spec.Priority = &tc.priority
		if tc.workloadName != "" {
			pod.Annotations[kueue.WorkloadAnnotation] = tc.workloadName
		}
		podSet := utiltestingapi.MakePodSet(kueue.DefaultPodSetName, tc.count).
			Request(gpu, "4").RequiredTopologyRequest(rack).Obj()
		podSet.Template.Spec.PreemptionPolicy = tc.policy
		podSet.Template.Spec.Priority = tc.resolvedPriority
		var objects []client.Object
		switch {
		case tc.priorityClass != nil:
			podSet.Template.Spec.PriorityClassName = tc.priorityClass.Name
			objects = append(objects, tc.priorityClass)
		case tc.resolvedPriority != nil:
			pc := utiltesting.MakePriorityClass("default").PriorityValue(100).Obj()
			pc.GlobalDefault = true
			objects = append(objects, pc)
		}
		podSets := []kueue.PodSet{*podSet}
		if tc.otherPodSet != nil {
			podSets = append(podSets, *tc.otherPodSet)
		}
		test := tasScheduleForTASCase{
			nodes:           nodes,
			tasPods:         []corev1.Pod{*pod},
			topologies:      []kueue.Topology{*topology},
			resourceFlavors: []kueue.ResourceFlavor{*gpuFlavor, *cpuFlavor},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-main").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(gpuFlavor.Name).Resource(gpu, tc.quota).Obj()).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas(cpuFlavor.Name).Resource(corev1.ResourceCPU, "1").Obj()).Obj()},
			workloads: []kueue.Workload{*utiltestingapi.MakeWorkload("train", "default").Queue("tas-main").PodSets(podSets...).Obj()},
			objects:   objects,
			featureGates: map[featuregate.Feature]bool{
				features.PartialAdmission:         true,
				features.TASResidualPodAccounting: !tc.disableResidualAccounting,
			},
			eventCmpOpts: cmp.Options{cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")},
		}
		if tc.wantFit {
			assignments := []kueue.PodSetAssignment{utiltestingapi.MakePodSetAssignment(podSet.Name).
				Count(2).Assignment(gpu, kueue.ResourceFlavorReference(gpuFlavor.Name), "8").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"a"}, 1).Obj()).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b"}, 1).Obj()).Obj()).Obj()}
			if tc.otherAssignment != nil {
				assignments = append(assignments, tc.otherAssignment.Obj())
			}
			test.wantNewAssignments = map[workload.Reference]kueue.Admission{
				"default/train": *utiltestingapi.MakeAdmission("tas-main").PodSets(assignments...).Obj(),
			}
			test.wantEvents = []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "train", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "train", "Admitted", corev1.EventTypeNormal).Obj(),
			}
			if tc.otherAssignment != nil && *tc.otherAssignment.Obj().Count == 0 {
				test.wantEvents = append(test.wantEvents,
					utiltesting.MakeEventRecord("default", "train", "ZeroCountFlavorFallback", corev1.EventTypeWarning).Obj())
			}
		} else {
			reason := tc.wantPendingReason
			if reason == "" {
				reason = kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed
			}
			test.wantInadmissibleLeft = map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/train"}}
			test.wantEvents = []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "train", reason, corev1.EventTypeWarning).Obj(),
			}
		}
		result["unmanaged Pod preemption: "+name] = test
	}
	maps.Copy(result, unmanagedPodRestorationCases())
	return result
}

func unmanagedPodRestorationCases() map[string]tasScheduleForTASCase {
	const (
		gpu           = corev1.ResourceName("nvidia.com/gpu")
		flavor        = "unmanaged-preemption-gpu"
		trainNodes    = "example.com/train"
		followUpNodes = "example.com/follow-up"
		topology      = "unmanaged-preemption"
	)
	levels := []string{corev1.LabelHostname}
	node := testingnode.MakeNode("a").Ready().
		StatusAllocatable(corev1.ResourceList{gpu: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10")})
	unmanaged := testingpod.MakePod("outside-a", "default").UID("outside-a").NodeName("a").
		Request(gpu, "4").StatusPhase(corev1.PodRunning).
		Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true")
	train := utiltestingapi.MakeWorkload("train", "default").Queue("tas-main").Priority(100).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(gpu, "4").
			UnconstrainedTopologyRequest().NodeSelector(map[string]string{trainNodes: "true"}).Obj()).Obj()
	train.Spec.PodSets[0].Template.Spec.Priority = new(int32(100))
	followUp := utiltestingapi.MakeWorkload("follow-up", "default").Queue("tas-other").Priority(0).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(gpu, "4").
			UnconstrainedTopologyRequest().NodeSelector(map[string]string{followUpNodes: "true"}).Obj()).Obj()
	followUp.Spec.PodSets[0].Template.Spec.PreemptionPolicy = new(corev1.PreemptNever)

	test := tasScheduleForTASCase{
		nodes: []corev1.Node{
			*node.Clone().Label(corev1.LabelHostname, "a").Label(trainNodes, "true").Obj(),
			*node.Clone().Name("b").Label(corev1.LabelHostname, "b").Label(followUpNodes, "true").Obj(),
			*node.Clone().Name("c").Label(corev1.LabelHostname, "c").Label(trainNodes, "true").Label(followUpNodes, "true").Obj(),
		},
		tasPods: []corev1.Pod{
			*unmanaged.Obj(),
			*unmanaged.Clone().Name("outside-b").UID("outside-b").NodeName("b").Obj(),
		},
		topologies:      []kueue.Topology{*utiltestingapi.MakeTopology(topology).Levels(levels...).Obj()},
		resourceFlavors: []kueue.ResourceFlavor{*utiltestingapi.MakeResourceFlavor(flavor).TopologyName(topology).Obj()},
		clusterQueues: []kueue.ClusterQueue{
			*utiltestingapi.MakeClusterQueue("tas-main").ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor).Resource(gpu, "8").Obj()).Obj(),
			*utiltestingapi.MakeClusterQueue("tas-other").ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor).Resource(gpu, "4").Obj()).Obj(),
		},
		workloads: []kueue.Workload{*train, *followUp},
		eventCmpOpts: cmp.Options{
			cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message"),
			cmpopts.SortSlices(utiltesting.SortEvents),
		},
	}
	trainAdmission := *utiltestingapi.MakeAdmission("tas-main").PodSets(
		utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Count(2).Assignment(gpu, flavor, "8").
			TopologyAssignment(utiltestingapi.MakeTopologyAssignment(levels).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"a"}, 1).Obj()).
				Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"c"}, 1).Obj()).Obj()).Obj(),
	).Obj()
	trainEvents := []utiltesting.EventRecord{
		utiltesting.MakeEventRecord("default", "train", "QuotaReserved", corev1.EventTypeNormal).Obj(),
		utiltesting.MakeEventRecord("default", "train", "Admitted", corev1.EventTypeNormal).Obj(),
	}

	// The follow-up initially fits on c. Once train takes c, it must
	// recompute against the restored usage on b in the same cycle.
	enabled := test
	enabled.featureGates = map[featuregate.Feature]bool{
		features.TASResidualPodAccounting:                    true,
		features.TASRecomputeAssignmentWithinSchedulingCycle: true,
	}
	enabled.wantNewAssignments = map[workload.Reference]kueue.Admission{"default/train": trainAdmission}
	enabled.wantInadmissibleLeft = map[kueue.ClusterQueueReference][]workload.Reference{"tas-other": {"default/follow-up"}}
	enabled.wantEvents = append(slices.Clone(trainEvents),
		utiltesting.MakeEventRecord("default", "follow-up", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).Obj())

	disabled := test
	disabled.featureGates = map[featuregate.Feature]bool{
		features.TASResidualPodAccounting:                    false,
		features.TASRecomputeAssignmentWithinSchedulingCycle: true,
	}
	disabled.wantNewAssignments = map[workload.Reference]kueue.Admission{
		"default/train": trainAdmission,
		"default/follow-up": *utiltestingapi.MakeAdmission("tas-other").PodSets(
			utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(gpu, flavor, "4").
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment(levels).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b"}, 1).Obj()).Obj()).Obj(),
		).Obj(),
	}
	disabled.wantEvents = append(slices.Clone(trainEvents),
		utiltesting.MakeEventRecord("default", "follow-up", "QuotaReserved", corev1.EventTypeNormal).Obj(),
		utiltesting.MakeEventRecord("default", "follow-up", "Admitted", corev1.EventTypeNormal).Obj(),
	)
	return map[string]tasScheduleForTASCase{
		"unmanaged Pod preemption: restores usage before the next workload":       enabled,
		"unmanaged Pod preemption: ignores usage when residual accounting is off": disabled,
	}
}
