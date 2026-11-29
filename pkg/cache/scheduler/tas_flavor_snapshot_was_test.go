//go:build !exclude_scheduler_library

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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/was"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	"sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

const wasRackLabel = "cloud.provider.com/topology-rack"

func TestWASMatchingLeavesCacheIsInvisible(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
	ctx, _ := utiltesting.ContextWithLog(t)
	factory, err := was.NewWASSimulatorFactory(ctx, nil)
	if err != nil {
		t.Fatalf("creating simulator factory: %v", err)
	}
	testMatchingLeavesCacheIsInvisible(t, factory)
}

// wasSnapshotWithVictim builds a TAS snapshot over one node whose single host port
// is taken by a victim workload in namespace ns with the given name, using the
// scheduler-library simulator rather than a stand-in.
func wasSnapshotWithVictim(t *testing.T, ns, name string) (*TASFlavorSnapshot, simulator.SchedulerSimulator) {
	t.Helper()
	ctx, log := utiltesting.ContextWithLog(t)

	nodes := []*corev1.Node{
		node.MakeNode("n1").
			Label(corev1.LabelHostname, "n1").
			Label(wasRackLabel, "r1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).Ready().Obj(),
	}
	simulatorFactory, err := was.NewWASSimulatorFactory(ctx, nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory() error = %v", err)
	}
	podTracker := &podtracker.Tracker{}
	podTracker.Track(testingpod.MakePod("victim-pod", ns).
		UID("victim-pod").
		Annotation(kueue.WorkloadAnnotation, name).
		NodeName("n1").
		StatusPhase(corev1.PodRunning).
		Port(8080, 8080, corev1.ProtocolTCP).
		Obj())
	schedulerSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker)
	if err != nil {
		t.Fatalf("NewSimulator() error = %v", err)
	}
	tree := newTopologyTree([]string{wasRackLabel, corev1.LabelHostname}, nodes, 0)
	return newTASFlavorSnapshot(log, flavorInformation{TopologyName: "tas-topology"}, tree), schedulerSimulator
}

// wantsTheSamePort is a PodSet asking for the host port the victim holds.
func wantsTheSamePort() FlavorTASRequests {
	return FlavorTASRequests{{
		PodSet: &kueue.PodSet{
			Name:            "main",
			TopologyRequest: &kueue.PodSetTopologyRequest{Unconstrained: new(true)},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "c",
					Ports: []corev1.ContainerPort{{ContainerPort: 8080, HostPort: 8080, Protocol: corev1.ProtocolTCP}},
				}},
			}},
		},
		SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
		Count:             1,
	}}
}

// The matching-leaves cache must not answer an empty-cluster question with the result
// of a normal one. TAS asks both in the same cycle for the same PodSet.
func TestMatchingLeavesCacheSeparatesSimulateEmpty(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASCacheNodeMatchResults, true)
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
	ctx, log := utiltesting.ContextWithLog(t)
	snapshot, schedulerSimulator := wasSnapshotWithVictim(t, "default", "victim")
	requests := wantsTheSamePort()
	wl := workload.NewInfo(log, &kueue.Workload{Namespace: "default", Name: "wl", UID: "wl-uid"})

	if snapshot.FindTopologyAssignmentsForFlavor(ctx, requests, WithWorkloadInfo(wl), WithNodeFeasibilityEvaluator(schedulerSimulator)).Failure() == nil {
		t.Fatal("FindTopologyAssignmentsForFlavor() found a fit, want none while the victim holds the port")
	}
	if failure := snapshot.FindTopologyAssignmentsForFlavor(ctx, requests, WithWorkloadInfo(wl), WithSimulateEmpty(true), WithNodeFeasibilityEvaluator(schedulerSimulator)).Failure(); failure != nil {
		t.Errorf("FindTopologyAssignmentsForFlavor(simulateEmpty) = %v, want a fit once the port is assumed free", failure)
	}
}

// Releasing a Workload changes what the simulator reports, and so does putting it
// back, so the cached leaf sets cannot outlive either.
func TestMatchingLeavesCacheFollowsPreemption(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASCacheNodeMatchResults, true)
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
	ctx, log := utiltesting.ContextWithLog(t)
	const (
		ns         = "default"
		victimName = "victim"
	)
	victim := workload.NewReference(ns, victimName)
	snapshot, schedulerSimulator := wasSnapshotWithVictim(t, ns, victimName)
	requests := wantsTheSamePort()
	wl := workload.NewInfo(log, &kueue.Workload{Namespace: "default", Name: "wl", UID: "wl-uid"})
	fits := func() bool {
		return snapshot.FindTopologyAssignmentsForFlavor(ctx, requests, WithWorkloadInfo(wl), WithNodeFeasibilityEvaluator(schedulerSimulator)).Failure() == nil
	}

	// The flavor assigner asks first, while the victim still holds the port.
	if fits() {
		t.Fatal("FindTopologyAssignmentsForFlavor() found a fit, want none while the victim holds the port")
	}
	revert, err := schedulerSimulator.PreemptWorkload(ctx, victim)
	if err != nil {
		t.Fatalf("PreemptWorkload() error = %v", err)
	}
	snapshot.forgetMatchingLeaves()
	// The scheduler asks again once the victim is released.
	if !fits() {
		t.Error("FindTopologyAssignmentsForFlavor() found no fit after the victim was released, want a fit")
	}
	if err := revert(); err != nil {
		t.Fatalf("revert() error = %v", err)
	}
	snapshot.forgetMatchingLeaves()
	// And the answer given while it was released must not outlive it.
	if fits() {
		t.Error("FindTopologyAssignmentsForFlavor() found a fit after the victim was restored, want none")
	}
}

// The leader is checked against the same cluster as the workers, so asking what would
// fit if every Workload were preempted must not leave the leader judged against the
// Pods that are still running.
func TestLeaderFeasibilityFollowsSimulateEmpty(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
	features.SetFeatureGateDuringTest(t, features.TASLeaderPodSetFeasibility, true)
	ctx, log := utiltesting.ContextWithLog(t)
	snapshot, schedulerSimulator := wasSnapshotWithVictim(t, "default", "victim")

	unconstrained := true
	groupName := "group"
	oneCPU := resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000})
	podSet := func(name string, count int32) TASPodSetRequests {
		return TASPodSetRequests{
			PodSet: &kueue.PodSet{
				Name: kueue.PodSetReference(name),
				TopologyRequest: &kueue.PodSetTopologyRequest{
					Unconstrained:   &unconstrained,
					PodSetGroupName: &groupName,
				},
				// Both PodSets want the host port the victim is holding.
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "c",
						Ports: []corev1.ContainerPort{{ContainerPort: 8080, HostPort: 8080, Protocol: corev1.ProtocolTCP}},
					}},
				}},
			},
			SinglePodRequests: oneCPU,
			Count:             count,
			PodSetGroupName:   &groupName,
		}
	}
	requests := FlavorTASRequests{podSet("workers", 1), podSet("leader", 1)}

	// A Workload is what keys matchingLeavesCache, so without one the leader's answers
	// are never cached and this would not notice an entry serving the wrong question.
	wl := workload.NewInfo(log, &kueue.Workload{Namespace: "default", Name: "wl", UID: "wl-uid"})
	// Asked twice each way, because the cache only answers from the second cycle.
	for _, cycle := range []string{"first", "second"} {
		if snapshot.FindTopologyAssignmentsForFlavor(ctx, requests, WithWorkloadInfo(wl), WithNodeFeasibilityEvaluator(schedulerSimulator)).Failure() == nil {
			t.Fatalf("%s cycle: FindTopologyAssignmentsForFlavor() found a fit, want none while the victim holds the port", cycle)
		}
		if failure := snapshot.FindTopologyAssignmentsForFlavor(
			ctx,
			requests,
			WithWorkloadInfo(wl),
			WithSimulateEmpty(true),
			WithNodeFeasibilityEvaluator(schedulerSimulator),
		).Failure(); failure != nil {
			t.Errorf("%s cycle: FindTopologyAssignmentsForFlavor(simulateEmpty) = %v, want a fit once the port is assumed free", cycle, failure)
		}
	}
}
