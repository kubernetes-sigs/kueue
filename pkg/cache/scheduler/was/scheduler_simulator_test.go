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

package was

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	zaplog "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/rest"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	schedulerconfig "k8s.io/kubernetes/pkg/scheduler/apis/config"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crzap "sigs.k8s.io/controller-runtime/pkg/log/zap"
	schedLibSimulator "sigs.k8s.io/scheduler-library/pkg/simulator"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	simulatortesting "sigs.k8s.io/kueue/pkg/cache/scheduler/simulator/testing"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

type testCandidate struct {
	node          *corev1.Node
	id            utiltas.TopologyDomainID
	affinityScore int64
}

func (c *testCandidate) GetNode() *corev1.Node                      { return c.node }
func (c *testCandidate) GetID() utiltas.TopologyDomainID            { return c.id }
func (c *testCandidate) GetAffinityScore() int64                    { return c.affinityScore }
func (c *testCandidate) SetAffinityScore(score int64)               { c.affinityScore = score }
func (c *testCandidate) SetDevicePodLimit(simulator.DevicePodLimit) {}

func TestNodePortsFeasibility(t *testing.T) {
	ctx := t.Context()

	node1 := testingnode.MakeNode("node1").
		Label(corev1.LabelHostname, "node1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	node2 := testingnode.MakeNode("node2").
		Label(corev1.LabelHostname, "node2").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	nodes := []*corev1.Node{node1, node2}

	existingPod := testingpod.MakePod("existing-pod", "default").
		UID("uid-1").
		Annotation(kueue.WorkloadAnnotation, "test-workload").
		NodeName("node1").
		StatusPhase(corev1.PodRunning).
		Port(8080, 8080, corev1.ProtocolTCP).
		Obj()

	// No Workload annotation, so nothing can preempt it.
	unmanagedPod := testingpod.MakePod("unmanaged-pod", "default").
		UID("uid-2").
		NodeName("node1").
		StatusPhase(corev1.PodRunning).
		Port(8080, 8080, corev1.ProtocolTCP).
		Obj()

	tests := map[string]struct {
		addExistingPod  bool
		addUnmanagedPod bool
		simulateEmpty   bool
		candidateSpec   corev1.PodSpec
		wantFeasible    map[string]bool
	}{
		// Preemption cannot remove a Pod that no Workload owns, so it still holds
		// its host port even when the caller assumes every Workload is gone.
		"hostPort held by a Pod outside any Workload still excludes the node": {
			addUnmanagedPod: true,
			simulateEmpty:   true,
			candidateSpec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "c",
					Image: "busybox",
					Ports: []corev1.ContainerPort{{
						ContainerPort: 8080,
						HostPort:      8080,
						Protocol:      corev1.ProtocolTCP,
					}},
				}},
			},
			wantFeasible: map[string]bool{"node2": true},
		},
		// TAS asks this while deciding whether preemption could help. The Pod
		// holding the port is one of the Workloads that would be preempted, so
		// it must not count against the candidate.
		"hostPort conflict is ignored when the cluster is assumed empty": {
			addExistingPod: true,
			simulateEmpty:  true,
			candidateSpec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "c",
					Image: "busybox",
					Ports: []corev1.ContainerPort{{
						ContainerPort: 8080,
						HostPort:      8080,
						Protocol:      corev1.ProtocolTCP,
					}},
				}},
			},
			wantFeasible: map[string]bool{"node1": true, "node2": true},
		},
		"hostPort conflict excludes node with occupied port": {
			addExistingPod: true,
			candidateSpec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "c",
					Image: "busybox",
					Ports: []corev1.ContainerPort{{
						ContainerPort: 8080,
						HostPort:      8080,
						Protocol:      corev1.ProtocolTCP,
					}},
				}},
			},

			wantFeasible: map[string]bool{"node2": true},
		},
		// The simulator builds one profile, so a candidate naming a profile it does not
		// build is judged by that profile rather than failing the whole check.
		"another scheduler name does not change hostPort feasibility": {
			addExistingPod: true,
			candidateSpec: corev1.PodSpec{
				SchedulerName: "secondary-scheduler",
				Containers: []corev1.Container{{
					Name:  "c",
					Image: "busybox",
					Ports: []corev1.ContainerPort{{
						ContainerPort: 8080,
						HostPort:      8080,
						Protocol:      corev1.ProtocolTCP,
					}},
				}},
			},
			wantFeasible: map[string]bool{"node2": true},
		},
		"different hostPort has no conflict": {
			addExistingPod: true,
			candidateSpec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "c",
						Image: "busybox",
						Ports: []corev1.ContainerPort{{
							ContainerPort: 9090,
							HostPort:      9090,
							Protocol:      corev1.ProtocolTCP,
						}},
					},
				},
			},
			wantFeasible: map[string]bool{"node1": true, "node2": true},
		},
		"pod without hostPort passes through unaffected": {
			addExistingPod: true,
			candidateSpec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "c",
					Image: "busybox",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
					},
				}},
			},
			wantFeasible: map[string]bool{"node1": true, "node2": true},
		},
		"no existing pods means all nodes feasible": {
			candidateSpec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "c",
					Image: "busybox",
					Ports: []corev1.ContainerPort{{
						ContainerPort: 8080,
						HostPort:      8080,
						Protocol:      corev1.ProtocolTCP,
					}},
				}},
			},
			wantFeasible: map[string]bool{"node1": true, "node2": true},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			simulatorFactory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
			if err != nil {
				t.Fatalf("NewWASSimulatorFactory failed: %v", err)
			}

			candidates := func(yield func(simulator.Candidate) bool) {
				for _, n := range nodes {
					if !yield(&testCandidate{node: n, id: utiltas.TopologyDomainID(n.Name)}) {
						return
					}
				}
			}

			podTracker := &podtracker.Tracker{}
			if tc.addExistingPod {
				podTracker.Track(existingPod)
			}
			if tc.addUnmanagedPod {
				podTracker.Track(unmanagedPod)
			}
			schedulerSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker)

			if err != nil {
				t.Fatalf("CreateSnapshot failed: %v", err)
			}
			schedulerSimulator, _ = simulatortesting.WrapForTest(t, schedulerSimulator)

			stats := &simulator.NodeExclusionStats{}
			podTemplate := &corev1.PodTemplateSpec{Spec: tc.candidateSpec}
			origSpec := *tc.candidateSpec.DeepCopy()
			results, err := schedulerSimulator.FindFeasibleNodes(ctx, candidates, &simulator.PodRequirements{
				PodTemplate:   podTemplate,
				SimulateEmpty: tc.simulateEmpty,
			}, stats)
			if err != nil {
				t.Fatalf("FindFeasibleNodes failed: %v", err)
			}

			if diff := cmp.Diff(origSpec, podTemplate.Spec); diff != "" {
				t.Errorf("PodTemplate.Spec was rewritten (-want,+got):\n%s", diff)
			}

			gotNames := make(map[string]bool)
			for _, r := range results {
				gotNames[r.GetNode().Name] = true
			}

			if diff := cmp.Diff(tc.wantFeasible, gotNames); diff != "" {
				t.Errorf("Unexpected feasible nodes (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestNodeUnschedulableFeasibility(t *testing.T) {
	ctx := t.Context()

	node1 := testingnode.MakeNode("node1").
		Label(corev1.LabelHostname, "node1").
		Obj()
	node2 := testingnode.MakeNode("node2").
		Label(corev1.LabelHostname, "node2").
		Obj()
	unschedulable := testingnode.MakeNode("node-unschedulable").
		Label(corev1.LabelHostname, "node-unschedulable").
		Unschedulable().
		Obj()
	nodes := []*corev1.Node{node1, unschedulable, node2}

	t.Run("return all schedulable notes, skip unschedulable ones", func(t *testing.T) {
		simulatorFactory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
		if err != nil {
			t.Fatalf("NewWASSimulatorFactory failed: %v", err)
		}

		podTracker := &podtracker.Tracker{}
		schedulerSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker)
		if err != nil {
			t.Fatalf("Snapshot failed: %v", err)
		}
		schedulerSimulator, _ = simulatortesting.WrapForTest(t, schedulerSimulator)

		candidates := func(yield func(simulator.Candidate) bool) {
			for _, n := range nodes {
				if !yield(&testCandidate{node: n, id: utiltas.TopologyDomainID(n.Name)}) {
					return
				}
			}
		}

		want := []simulator.MatchedCandidate{
			&testCandidate{node: node1, id: utiltas.TopologyDomainID("node1")},
			&testCandidate{node: node2, id: utiltas.TopologyDomainID("node2")},
		}

		got, err := schedulerSimulator.FindFeasibleNodes(
			ctx,
			candidates,
			&simulator.PodRequirements{
				PodTemplate: &corev1.PodTemplateSpec{},
			},
			&simulator.NodeExclusionStats{},
		)
		if err != nil {
			t.Fatalf("FindFeasibleNodes failed: %v", err)
		}

		slices.SortFunc(got, func(a, b simulator.MatchedCandidate) int {
			return strings.Compare(a.GetNode().Name, b.GetNode().Name)
		})
		if diff := cmp.Diff(want, got, cmp.AllowUnexported(testCandidate{})); diff != "" {
			t.Errorf("Unexpected feasible nodes (-want,+got):\n%s", diff)
		}
	})
}

// TestProfileSelection checks that
// FindFeasibleNodes and ScheduleWorkload each use the correct profile for running the simulation:
//   - FindFeasibleNodes uses feasibilityProfileScheduler
//     (enforcing NodeUnschedulable/NodePorts without NodeResourcesFit),
//   - ScheduleWorkload uses placementProfileScheduler (which enforces NodeResourcesFit).
func TestProfileSelection(t *testing.T) {
	// The library only resolves the workload's PodGroups with this gate on.
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.GenericWorkload, true)
	ctx := klog.NewContext(t.Context(), logr.Discard())

	node1 := testingnode.MakeNode("node1").
		Label(corev1.LabelHostname, "node1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	unschedulableNode := testingnode.MakeNode("node-unschedulable").
		Label(corev1.LabelHostname, "node-unschedulable").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Unschedulable().
		Obj()
	nodes := []*corev1.Node{node1, unschedulableNode}

	simulatorFactory, err := NewWASSimulatorFactory(ctx, nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}
	podTracker := &podtracker.Tracker{}
	schedulerSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker)
	if err != nil {
		t.Fatalf("NewSimulator failed: %v", err)
	}
	schedulerSimulator, _ = simulatortesting.WrapForTest(t, schedulerSimulator)

	candidates := func(yield func(simulator.Candidate) bool) {
		for _, n := range nodes {
			if !yield(&testCandidate{node: n, id: utiltas.TopologyDomainID(n.Name)}) {
				return
			}
		}
	}

	// Request more CPU than node1 has plus a DRA-style extended resource absent
	// from Node.Status.Allocatable: feasibilityProfileScheduler must not run
	// NodeResourcesFit, while still excluding node-unschedulable.
	oversizedPodTemplate := &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "c",
				Image: "busybox",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("16"),
						"example.com/dra":  resource.MustParse("1"),
					},
				},
			}},
		},
	}
	got, err := schedulerSimulator.FindFeasibleNodes(ctx, candidates, &simulator.PodRequirements{
		PodTemplate: oversizedPodTemplate,
	}, &simulator.NodeExclusionStats{})
	if err != nil {
		t.Fatalf("FindFeasibleNodes() unexpected error: %v", err)
	}
	want := []simulator.MatchedCandidate{
		&testCandidate{node: node1, id: utiltas.TopologyDomainID("node1")},
	}
	if diff := cmp.Diff(want, got, cmp.AllowUnexported(testCandidate{})); diff != "" {
		t.Errorf("FindFeasibleNodes() unexpected candidates (-want,+got):\n%s", diff)
	}

	// On the same simulator, ScheduleWorkload must still enforce NodeResourcesFit
	// via placementProfileScheduler.
	pg := utiltesting.MakePodGroup("pg", "default").GangMinCount(1).Obj()
	if err := schedulerSimulator.AddPodGroup(ctx, pg); err != nil {
		t.Fatalf("AddPodGroup failed: %v", err)
	}

	oversizedPod := testingpod.MakePod("oversized", "default").
		Request(corev1.ResourceCPU, "16").
		Obj()
	oversizedPod.Spec.SchedulingGroup = &corev1.PodSchedulingGroup{PodGroupName: new("pg")}
	res := schedulerSimulator.ScheduleWorkload(ctx, []*corev1.Pod{oversizedPod})
	if res.Error != nil {
		t.Fatalf("ScheduleWorkload(oversized) unexpected error: %v", res.Error)
	}
	placement := res.PodPlacements[client.ObjectKeyFromObject(oversizedPod)]
	if placement == nil || placement.Node != "" {
		t.Errorf("ScheduleWorkload(oversized) expected unschedulable placement, got %+v", placement)
	}

	fittingPod := testingpod.MakePod("fitting", "default").
		Request(corev1.ResourceCPU, "2").
		Obj()
	fittingPod.Spec.SchedulingGroup = &corev1.PodSchedulingGroup{PodGroupName: new("pg")}
	res = schedulerSimulator.ScheduleWorkload(ctx, []*corev1.Pod{fittingPod})
	if res.Error != nil {
		t.Fatalf("ScheduleWorkload(fitting) unexpected error: %v", res.Error)
	}
	placement = res.PodPlacements[client.ObjectKeyFromObject(fittingPod)]
	if placement == nil || placement.Node != "node1" {
		t.Errorf("ScheduleWorkload(fitting) expected placement on node1, got %+v", placement)
	}
}

// TestRepeatedSnapshots guards the informer factory against being shared across
// snapshots: the framework registers a DRA index on the factory it is given.
func TestRepeatedSnapshots(t *testing.T) {
	ctx := klog.NewContext(t.Context(), logr.Discard())

	simulatorFactory, err := NewWASSimulatorFactory(ctx, nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}

	podTracker := &podtracker.Tracker{}
	for i := range 3 {
		if _, err := simulatorFactory.NewSimulator(ctx, nil, podTracker); err != nil {
			t.Fatalf("Snapshot %d failed: %v", i, err)
		}
	}
}

func TestPreemptWorkload(t *testing.T) {
	ctx := t.Context()

	node1 := testingnode.MakeNode("node1").
		Label(corev1.LabelHostname, "node1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	nodes := []*corev1.Node{node1}

	const (
		existingPodNamespace = "default"
		existingPodWlName    = "wl1"
	)
	existingPodWlKey := workload.NewReference(existingPodNamespace, existingPodWlName)
	existingPod := testingpod.MakePod("existing-pod", existingPodNamespace).
		UID("uid-1").
		Annotation(kueue.WorkloadAnnotation, existingPodWlName).
		NodeName("node1").
		StatusPhase(corev1.PodRunning).
		Port(8080, 8080, corev1.ProtocolTCP).
		Obj()

	candidatePod := corev1.PodTemplateSpec{
		Spec: *existingPod.Spec.DeepCopy(),
	}

	candidates := func(yield func(simulator.Candidate) bool) {
		for _, n := range nodes {
			if !yield(&testCandidate{node: n, id: utiltas.TopologyDomainID(n.Name)}) {
				return
			}
		}
	}

	checkFeasible := func(schedulerSimulator simulator.SchedulerSimulator) bool {
		results, err := schedulerSimulator.FindFeasibleNodes(ctx, candidates, &simulator.PodRequirements{
			PodTemplate: &candidatePod,
		}, &simulator.NodeExclusionStats{})
		if err != nil {
			t.Fatalf("FindFeasibleNodes failed: %v", err)
		}
		return len(results) > 0
	}

	admittedVariant := &kueue.Workload{
		Name:      "wl1-h100",
		Namespace: existingPodNamespace,
		UID:       "wl1-h100-uid",
		OwnerReferences: []metav1.OwnerReference{
			{
				APIVersion: kueue.SchemeGroupVersion.String(),
				Kind:       "Workload",
				Name:       existingPodWlName,
				UID:        "wl1-uid",
			},
		},
		Status: kueue.WorkloadStatus{
			Conditions: []metav1.Condition{
				{
					Type:   kueue.WorkloadAdmitted,
					Status: metav1.ConditionTrue,
					Reason: "Admitted",
				},
			},
		},
	}

	nonAdmittedVariant := admittedVariant.DeepCopy()
	nonAdmittedVariant.Name = "wl1-a100"
	nonAdmittedVariant.UID = "wl1-a100-uid"
	nonAdmittedVariant.Status.Conditions = nil

	hostnameLeafVariant := admittedVariant.DeepCopy()
	hostnameLeafVariant.Spec.PodSets = []kueue.PodSet{
		{
			Name:  "main",
			Count: 1,
			Template: corev1.PodTemplateSpec{
				Spec: *existingPod.Spec.DeepCopy(),
			},
		},
	}

	hostnameLeafVariant.Status.Admission = utiltestingapi.MakeAdmission("cq").
		PodSets(kueue.PodSetAssignment{
			Name:  "main",
			Count: new(int32(1)),
			TopologyAssignment: utiltestingapi.MakeTopologyAssignment(
				[]string{corev1.LabelHostname},
			).
				Domain(utiltestingapi.MakeTopologyDomainAssignment(
					[]string{"node1"}, 1,
				).Obj()).
				Obj(),
		}).
		Obj()

	cases := map[string]struct {
		setup            func(*podtracker.Tracker)
		preemptKey       workload.Reference
		wantFeasible     bool
		assumedWorkloads []*kueue.Workload
	}{
		"preempt existing workload": {
			setup: func(podTracker *podtracker.Tracker) {
				podTracker.Track(existingPod)
			},
			preemptKey:   existingPodWlKey,
			wantFeasible: true,
		},
		"preempt non-existent workload": {
			setup: func(podTracker *podtracker.Tracker) {
				podTracker.Track(existingPod)
			},
			preemptKey:   workload.NewReference("default", "non-existent"),
			wantFeasible: false,
		},
		"preempt when unassigned pod exists": {
			setup: func(podTracker *podtracker.Tracker) {
				podTracker.Track(existingPod)
				unassignedPod := testingpod.MakePod("unassigned", "default").Annotation("", "").Obj()
				podTracker.Track(unassignedPod)
			},
			preemptKey:   existingPodWlKey,
			wantFeasible: true,
		},
		"preempt concurrent admission variant": {
			setup: func(podTracker *podtracker.Tracker) {
				podTracker.Track(existingPod)
			},
			preemptKey:   workload.Key(admittedVariant),
			wantFeasible: true,
			assumedWorkloads: []*kueue.Workload{
				admittedVariant,
				nonAdmittedVariant,
			},
		},
		"preempt admitted hostname-leaf variant": {
			setup: func(podTracker *podtracker.Tracker) {
				podTracker.Track(existingPod)
			},
			preemptKey:   workload.Key(hostnameLeafVariant),
			wantFeasible: true,
			assumedWorkloads: []*kueue.Workload{
				hostnameLeafVariant,
			},
		},
		"preempt non-admitted sibling variant": {
			setup: func(podTracker *podtracker.Tracker) {
				podTracker.Track(existingPod)
			},
			preemptKey:   workload.Key(nonAdmittedVariant),
			wantFeasible: false,
			assumedWorkloads: []*kueue.Workload{
				admittedVariant,
				nonAdmittedVariant,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			simulatorFactory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
			if err != nil {
				t.Fatalf("NewWASSimulatorFactory failed: %v", err)
			}
			podTracker := &podtracker.Tracker{}
			tc.setup(podTracker)

			schedulerSimulator, err :=
				simulatorFactory.NewSimulator(
					ctx,
					nodes,
					podTracker,
					simulator.WithAssumedWorkloads(tc.assumedWorkloads),
				)
			if err != nil {
				t.Fatalf("Snapshot failed: %v", err)
			}
			schedulerSimulator, _ = simulatortesting.WrapForTest(t, schedulerSimulator)

			if checkFeasible(schedulerSimulator) {
				t.Errorf("expected non-feasible before preemption")
			}

			revert, err := schedulerSimulator.PreemptWorkload(ctx, tc.preemptKey)
			if err != nil {
				t.Fatalf("PreemptWorkload failed: %v", err)
			}

			if got := checkFeasible(schedulerSimulator); got != tc.wantFeasible {
				t.Errorf("checkFeasible after preemption = %v, want %v", got, tc.wantFeasible)
			}

			if err := revert(); err != nil {
				t.Fatalf("revert failed: %v", err)
			}

			if checkFeasible(schedulerSimulator) {
				t.Errorf("expected non-feasible after preemption reverted")
			}
		})
	}
}

func TestPreemptPodsOnlyRemovesSelectedPod(t *testing.T) {
	ctx := t.Context()
	node := testingnode.MakeNode("node1").Label(corev1.LabelHostname, "node1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourcePods: resource.MustParse("10"),
		}).Ready().Obj()
	first := testingpod.MakePod("first", "default").UID("first-uid").
		Annotation(kueue.WorkloadAnnotation, "shared").NodeName("node1").
		StatusPhase(corev1.PodRunning).Port(8080, 8080, corev1.ProtocolTCP).Obj()
	second := testingpod.MakePod("second", "default").UID("second-uid").
		Annotation(kueue.WorkloadAnnotation, "shared").NodeName("node1").
		StatusPhase(corev1.PodRunning).Port(9090, 9090, corev1.ProtocolTCP).Obj()
	factory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("creating WAS factory: %v", err)
	}
	podTracker := &podtracker.Tracker{}
	podTracker.Track(first)
	podTracker.Track(second)
	sim, err := factory.NewSimulator(ctx, []*corev1.Node{node}, podTracker)
	if err != nil {
		t.Fatalf("creating WAS snapshot: %v", err)
	}
	sim, _ = simulatortesting.WrapForTest(t, sim)
	feasible := func(port int32) bool {
		candidate := corev1.PodTemplateSpec{Spec: *first.Spec.DeepCopy()}
		candidate.Spec.Containers[0].Ports[0].HostPort = port
		candidate.Spec.Containers[0].Ports[0].ContainerPort = port
		results, err := sim.FindFeasibleNodes(ctx, func(yield func(simulator.Candidate) bool) {
			yield(&testCandidate{node: node, id: utiltas.TopologyDomainID(node.Name)})
		}, &simulator.PodRequirements{PodTemplate: &candidate}, &simulator.NodeExclusionStats{})
		if err != nil {
			t.Fatalf("checking node feasibility: %v", err)
		}
		return len(results) != 0
	}
	if feasible(8080) || feasible(9090) {
		t.Fatal("both host ports should initially be occupied")
	}
	// Updating the live tracker must not replace the observation in this cycle.
	replacement := first.DeepCopy()
	replacement.UID = "replaced-uid"
	podTracker.Track(replacement)
	wrongRevert, err := sim.PreemptPods(ctx, []simulator.PodRef{{Key: client.ObjectKeyFromObject(first), UID: "replaced-uid"}})
	if err != nil {
		t.Fatalf("probing a replaced Pod: %v", err)
	}
	if feasible(8080) || feasible(9090) {
		t.Fatal("a same-name Pod with a different UID must not be released")
	}
	if err := wrongRevert(); err != nil {
		t.Fatalf("restoring replaced-Pod probe: %v", err)
	}
	revert, err := sim.PreemptPods(ctx, []simulator.PodRef{{Key: client.ObjectKeyFromObject(first), UID: first.UID}})
	if err != nil {
		t.Fatalf("removing selected Pod: %v", err)
	}
	if !feasible(8080) || feasible(9090) {
		t.Fatal("only the selected Pod's host port should be released")
	}
	if err := revert(); err != nil {
		t.Fatalf("restoring selected Pod: %v", err)
	}
	if feasible(8080) || feasible(9090) {
		t.Fatal("both host ports should be occupied after restoration")
	}
	sim, err = factory.NewSimulator(ctx, []*corev1.Node{node}, podTracker)
	if err != nil {
		t.Fatalf("creating replacement snapshot: %v", err)
	}
	sim, _ = simulatortesting.WrapForTest(t, sim)
	wrongRevert, err = sim.PreemptPods(ctx, []simulator.PodRef{{Key: client.ObjectKeyFromObject(first), UID: first.UID}})
	if err != nil {
		t.Fatalf("probing the old UID in the next snapshot: %v", err)
	}
	if feasible(8080) || feasible(9090) {
		t.Fatal("the next snapshot must not release a replacement Pod for an old UID")
	}
	if err := wrongRevert(); err != nil {
		t.Fatalf("restoring old-UID probe: %v", err)
	}
	revert, err = sim.PreemptPods(ctx, []simulator.PodRef{{Key: client.ObjectKeyFromObject(replacement), UID: replacement.UID}})
	if err != nil {
		t.Fatalf("probing the new UID in the next snapshot: %v", err)
	}
	if !feasible(8080) || feasible(9090) {
		t.Fatal("the next snapshot must release only the selected replacement Pod")
	}
	if err := revert(); err != nil {
		t.Fatalf("restoring replacement-Pod probe: %v", err)
	}
	if feasible(8080) || feasible(9090) {
		t.Fatal("replacement-Pod probe did not restore both host ports")
	}
}

func TestSimulate(t *testing.T) {
	ctx := t.Context()

	node1 := testingnode.MakeNode("node1").
		Label(corev1.LabelHostname, "node1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	nodes := []*corev1.Node{node1}

	existingPod := testingpod.MakePod("existing-pod", "default").
		UID("uid-1").
		Annotation(kueue.WorkloadAnnotation, "wl1").
		NodeName("node1").
		StatusPhase(corev1.PodRunning).
		Port(8080, 8080, corev1.ProtocolTCP).
		Obj()

	candidatePod := corev1.PodTemplateSpec{
		Spec: *existingPod.Spec.DeepCopy(),
	}

	candidateIter := func(yield func(simulator.Candidate) bool) {
		yield(&testCandidate{node: node1, id: utiltas.TopologyDomainID(node1.Name)})
	}

	checkFeasible := func(schedulerSimulator simulator.SchedulerSimulator) bool {
		results, err := schedulerSimulator.FindFeasibleNodes(ctx, candidateIter, &simulator.PodRequirements{
			PodTemplate: &candidatePod,
		}, &simulator.NodeExclusionStats{})
		if err != nil {
			t.Fatalf("FindFeasibleNodes failed: %v", err)
		}
		return len(results) > 0
	}

	simulatorFactory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}
	podTracker := &podtracker.Tracker{}
	podTracker.Track(existingPod)

	schedulerSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker)
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	schedulerSimulator, _ = simulatortesting.WrapForTest(t, schedulerSimulator)

	if checkFeasible(schedulerSimulator) {
		t.Errorf("Expected node1 to be unfeasible before simulation")
	}

	simErr := schedulerSimulator.Simulate(ctx, func() {
		_, err := schedulerSimulator.PreemptWorkload(ctx, workload.NewReference("default", "wl1"))
		if err != nil {
			t.Fatalf("PreemptWorkload inside Simulate failed: %v", err)
		}

		if !checkFeasible(schedulerSimulator) {
			t.Errorf("Expected node1 to be feasible inside simulation after preemption")
		}
	})
	if simErr != nil {
		t.Fatalf("Simulation failed: %v", simErr)
	}

	if checkFeasible(schedulerSimulator) {
		t.Errorf("Expected node1 to be unfeasible after simulation completed (auto-reverted)")
	}
}

func TestSnapshotWithVirtualPods(t *testing.T) {
	ctx := t.Context()

	node1 := testingnode.MakeNode("node1").
		Label(corev1.LabelHostname, "node1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	node2 := testingnode.MakeNode("node2").
		Label(corev1.LabelHostname, "node2").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	nodes := []*corev1.Node{node1, node2}

	wl := utiltestingapi.MakeWorkload("wl1", "default").
		UID("wl1-uid").
		PodSets(kueue.PodSet{
			Name:  "main",
			Count: 1,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "c",
						Ports: []corev1.ContainerPort{{HostPort: 8080, Protocol: corev1.ProtocolTCP}},
					}},
				},
			},
		}).
		Admission(
			utiltestingapi.MakeAdmission("cq").
				PodSets(kueue.PodSetAssignment{
					Name:  "main",
					Count: new(int32(1)),
					TopologyAssignment: utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node1"}, 1).Obj()).
						Obj(),
				}).
				Obj(),
		).
		Obj()

	simulatorFactory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}

	podTracker := &podtracker.Tracker{}
	schedulerSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker, simulator.WithAssumedWorkloads([]*kueue.Workload{wl}))
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	schedulerSimulator, _ = simulatortesting.WrapForTest(t, schedulerSimulator)

	candidateSpec := corev1.PodSpec{
		Containers: []corev1.Container{{
			Name:  "c2",
			Ports: []corev1.ContainerPort{{HostPort: 8080, Protocol: corev1.ProtocolTCP}},
		}},
	}
	candidates := func(yield func(simulator.Candidate) bool) {
		for _, n := range nodes {
			if !yield(&testCandidate{node: n, id: utiltas.TopologyDomainID(n.Name)}) {
				return
			}
		}
	}

	stats := &simulator.NodeExclusionStats{}
	results, err := schedulerSimulator.FindFeasibleNodes(ctx, candidates, &simulator.PodRequirements{
		PodTemplate: &corev1.PodTemplateSpec{Spec: candidateSpec},
	}, stats)
	if err != nil {
		t.Fatalf("FindFeasibleNodes failed: %v", err)
	}

	if len(results) != 1 || results[0].GetNode().Name != "node2" {
		t.Errorf("Expected only node2 to be feasible due to virtual pod on node1, got %v", results)
	}
}

func TestSnapshotVirtualPodsDeduplication(t *testing.T) {
	ctx := t.Context()

	node1 := testingnode.MakeNode("node1").
		Label(corev1.LabelHostname, "node1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	node2 := testingnode.MakeNode("node2").
		Label(corev1.LabelHostname, "node2").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	nodes := []*corev1.Node{node1, node2}

	wl := utiltestingapi.MakeWorkload("wl1", "default").
		UID("wl1-uid").
		PodSets(kueue.PodSet{
			Name:  "main",
			Count: 2,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c"}},
				},
			},
		}).
		Admission(
			utiltestingapi.MakeAdmission("cq").
				PodSets(kueue.PodSetAssignment{
					Name:  "main",
					Count: new(int32(2)),
					TopologyAssignment: utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node1"}, 1).Obj()).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node2"}, 1).Obj()).
						Obj(),
				}).
				Obj(),
		).
		Obj()

	simulatorFactory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}

	// Track 1 real pod on node1 for wl1
	realPod := testingpod.MakePod("real-pod-1", "default").
		UID("real-pod-1-uid").
		Annotation(kueue.WorkloadAnnotation, "wl1").
		NodeName("node1").
		StatusPhase(corev1.PodRunning).
		Obj()
	podTracker := &podtracker.Tracker{}
	podTracker.Track(realPod)

	schedulerSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker, simulator.WithAssumedWorkloads([]*kueue.Workload{wl}))
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	wasSim := schedulerSimulator.(*wasSimulator)

	pods := wasSim.pods.PodsForWorkload(workload.NewReference("default", "wl1"))
	if len(pods) != 2 {
		t.Fatalf("Expected 2 pods in podsByWorkload, got %d", len(pods))
	}

	for _, p := range pods {
		if !strings.HasPrefix(p.Name, "virtual-wl1-main-") {
			t.Errorf("Expected virtual pod, got real pod %q", p.Name)
		}
	}

	// Replacing real Pods in a simulator must leave the factory's physical
	// Pod state available for subsequent scheduling cycles.
	nextSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker)
	if err != nil {
		t.Fatalf("Next snapshot failed: %v", err)
	}
	nextPods := nextSimulator.(*wasSimulator).pods.PodsForWorkload(workload.NewReference("default", "wl1"))
	if diff := cmp.Diff([]*corev1.Pod{realPod}, nextPods); diff != "" {
		t.Errorf("Virtual replacement changed tracked real pods (-want,+got):\n%s", diff)
	}
	if got := podTracker.Untrack(types.NamespacedName{Namespace: "default", Name: realPod.Name}); got != "node1" {
		t.Errorf("Untrack() = %q, want node1", got)
	}
	if got := len(wasSim.pods.Pods()); got != 2 {
		t.Errorf("Factory mutation changed earlier snapshot: got %d pods, want 2", got)
	}
}

func TestSnapshotVirtualPodsDeduplicationConcurrentAdmission(t *testing.T) {
	ctx := t.Context()

	node1 := testingnode.MakeNode("node1").
		Label(corev1.LabelHostname, "node1").
		Label("rack", "rack1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	node2 := testingnode.MakeNode("node2").
		Label(corev1.LabelHostname, "node2").
		Label("rack", "rack1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	nodes := []*corev1.Node{node1, node2}

	wl := utiltestingapi.MakeWorkload("wl1-h100", "default").
		UID("wl1-h100-uid").
		ControllerReference(
			kueue.SchemeGroupVersion.WithKind("Workload"),
			"wl1",
			"wl1-uid",
		).
		PodSets(kueue.PodSet{
			Name:  "main",
			Count: 2,
			Template: corev1.PodTemplateSpec{
				Spec: testingpod.MakePod("template", "default").
					ContainerName("c").
					Obj().Spec,
			},
		}).
		Admission(
			utiltestingapi.MakeAdmission("cq").
				PodSets(kueue.PodSetAssignment{
					Name:  "main",
					Count: new(int32(2)),
					TopologyAssignment: utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node1"}, 1).Obj()).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node2"}, 1).Obj()).
						Obj(),
				}).
				Obj(),
		).
		Obj()
	wl.Status.Conditions = append(
		wl.Status.Conditions,
		metav1.Condition{
			Type:   kueue.WorkloadAdmitted,
			Status: metav1.ConditionTrue,
			Reason: "Admitted",
		},
	)

	if !workload.IsAdmitted(wl) {
		t.Fatal("expected Variant to be admitted")
	}

	wantAdmittedPods := []*corev1.Pod{
		testingpod.MakePod(virtualPodName("wl1-h100", "main", 0), "default").
			UID("virtual-wl1-h100-uid-main-0").
			Label(constants.PodSetLabel, "main").
			Annotation(kueue.WorkloadAnnotation, "wl1-h100").
			NodeName("node1").
			ContainerName("c").
			StatusPhase(corev1.PodRunning).
			Obj(),
		testingpod.MakePod(virtualPodName("wl1-h100", "main", 1), "default").
			UID("virtual-wl1-h100-uid-main-1").
			Label(constants.PodSetLabel, "main").
			Annotation(kueue.WorkloadAnnotation, "wl1-h100").
			NodeName("node2").
			ContainerName("c").
			StatusPhase(corev1.PodRunning).
			Obj(),
	}

	sortPods := cmpopts.SortSlices(func(a, b *corev1.Pod) bool {
		return a.Name < b.Name
	})

	simulatorFactory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}

	// Track 1 real pod on node1 for wl1
	realPod := testingpod.MakePod("real-pod-1", "default").
		UID("real-pod-1-uid").
		Annotation(kueue.WorkloadAnnotation, "wl1").
		NodeName("node1").
		StatusPhase(corev1.PodRunning).
		Obj()
	podTracker := &podtracker.Tracker{}
	podTracker.Track(realPod)

	schedulerSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker, simulator.WithAssumedWorkloads([]*kueue.Workload{wl}))
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	wasSim := schedulerSimulator.(*wasSimulator)

	variantPods := wasSim.pods.PodsForWorkload(workload.Key(wl))
	if diff := cmp.Diff(wantAdmittedPods, variantPods, sortPods); diff != "" {
		t.Errorf("Unexpected Variant Pods (-want,+got):\n%s", diff)
	}

	parentPods := wasSim.pods.PodsForWorkload(
		workload.NewReference("default", "wl1"),
	)
	if len(parentPods) != 0 {
		t.Errorf("Expected 0 parent pods, got %d", len(parentPods))
	}

	if diff := cmp.Diff(wantAdmittedPods, wasSim.pods.Pods(), sortPods); diff != "" {
		t.Errorf("Unexpected simulated Pods (-want,+got):\n%s", diff)
	}

	// Replacing real Pods in a simulator must leave the factory's physical
	// Pod state available for subsequent scheduling cycles.
	nextSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker)
	if err != nil {
		t.Fatalf("Next snapshot failed: %v", err)
	}
	nextPods := nextSimulator.(*wasSimulator).pods.PodsForWorkload(workload.NewReference("default", "wl1"))
	if diff := cmp.Diff([]*corev1.Pod{realPod}, nextPods); diff != "" {
		t.Errorf("Virtual replacement changed tracked real pods (-want,+got):\n%s", diff)
	}
	if got := podTracker.Untrack(types.NamespacedName{Namespace: "default", Name: realPod.Name}); got != "node1" {
		t.Errorf("Untrack() = %q, want node1", got)
	}
	if got := len(wasSim.pods.Pods()); got != 2 {
		t.Errorf("Factory mutation changed earlier snapshot: got %d pods, want 2", got)
	}
	t.Run("non-admitted variant preserves parent pods", func(t *testing.T) {
		// Initialize independent physical Pod state.
		podTracker := &podtracker.Tracker{}
		podTracker.Track(realPod)

		// The admitted sibling uses non-hostname topology,
		// so its real Pods remain tracked under the Parent.
		admittedSibling := wl.DeepCopy()
		admittedSibling.Status.Admission.PodSetAssignments[0].TopologyAssignment =
			utiltestingapi.MakeTopologyAssignment([]string{"rack"}).
				Domain(utiltestingapi.MakeTopologyDomainAssignment(
					[]string{"rack1"}, 2,
				).Obj()).
				Obj()

		// The pending sibling has hostname-level assignments
		// but must not replace the admitted sibling's real Pods.
		pendingVariant := wl.DeepCopy()
		pendingVariant.Name = "wl1-a100"
		pendingVariant.UID = "wl1-a100-uid"
		pendingVariant.Status.Conditions = nil

		wantPendingPods := []*corev1.Pod{
			testingpod.MakePod(virtualPodName("wl1-a100", "main", 0), "default").
				UID("virtual-wl1-a100-uid-main-0").
				Label(constants.PodSetLabel, "main").
				Annotation(kueue.WorkloadAnnotation, "wl1-a100").
				NodeName("node1").
				ContainerName("c").
				StatusPhase(corev1.PodRunning).
				Obj(),
			testingpod.MakePod(virtualPodName("wl1-a100", "main", 1), "default").
				UID("virtual-wl1-a100-uid-main-1").
				Label(constants.PodSetLabel, "main").
				Annotation(kueue.WorkloadAnnotation, "wl1-a100").
				NodeName("node2").
				ContainerName("c").
				StatusPhase(corev1.PodRunning).
				Obj(),
		}

		if !workload.IsAdmitted(admittedSibling) {
			t.Fatal("admitted sibling should be admitted")
		}

		if workload.IsAdmitted(pendingVariant) {
			t.Fatal("pending Variant should not be admitted")
		}

		parentKey := workload.NewReference("default", "wl1")

		if got := len(podTracker.PodsForWorkload(parentKey)); got != 1 {
			t.Fatalf("Original tracker has %d parent pods, want 1", got)
		}

		schedulerSimulator, err := simulatorFactory.NewSimulator(
			ctx,
			nodes,
			podTracker,
			simulator.WithAssumedWorkloads(
				[]*kueue.Workload{
					admittedSibling,
					pendingVariant,
				},
			),
		)
		if err != nil {
			t.Fatalf("Snapshot failed: %v", err)
		}

		wasSim := schedulerSimulator.(*wasSimulator)

		if got := len(wasSim.pods.PodsForWorkload(
			workload.Key(admittedSibling),
		)); got != 0 {
			t.Errorf("Expected 0 admitted sibling virtual pods, got %d", got)
		}

		parentPods := wasSim.pods.PodsForWorkload(parentKey)
		if diff := cmp.Diff([]*corev1.Pod{realPod}, parentPods); diff != "" {
			t.Errorf("Unexpected Parent Pods (-want,+got):\n%s", diff)
		}

		variantPods := wasSim.pods.PodsForWorkload(
			workload.Key(pendingVariant),
		)

		if diff := cmp.Diff(wantPendingPods, variantPods, sortPods); diff != "" {
			t.Errorf("Unexpected pending Variant Pods (-want,+got):\n%s", diff)
		}

		wantPods := append(wantPendingPods, realPod)

		if diff := cmp.Diff(wantPods, wasSim.pods.Pods(), sortPods); diff != "" {
			t.Errorf("Unexpected simulated Pods (-want,+got):\n%s", diff)
		}
	})
}

func TestPreemptVirtualPods(t *testing.T) {
	ctx := t.Context()

	node1 := testingnode.MakeNode("node1").
		Label(corev1.LabelHostname, "node1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("4"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()
	nodes := []*corev1.Node{node1}

	wl := utiltestingapi.MakeWorkload("wl1", "default").
		UID("wl1-uid").
		PodSets(kueue.PodSet{
			Name:  "main",
			Count: 1,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "c",
						Ports: []corev1.ContainerPort{{HostPort: 8080, Protocol: corev1.ProtocolTCP}},
					}},
				},
			},
		}).
		Admission(
			utiltestingapi.MakeAdmission("cq").
				PodSets(kueue.PodSetAssignment{
					Name:  "main",
					Count: new(int32(1)),
					TopologyAssignment: utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node1"}, 1).Obj()).
						Obj(),
				}).
				Obj(),
		).
		Obj()

	simulatorFactory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}

	podTracker := &podtracker.Tracker{}
	schedulerSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker, simulator.WithAssumedWorkloads([]*kueue.Workload{wl}))
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	schedulerSimulator, _ = simulatortesting.WrapForTest(t, schedulerSimulator)

	candidateSpec := corev1.PodSpec{
		Containers: []corev1.Container{{
			Name:  "c2",
			Ports: []corev1.ContainerPort{{HostPort: 8080, Protocol: corev1.ProtocolTCP}},
		}},
	}
	candidates := func(yield func(simulator.Candidate) bool) {
		yield(&testCandidate{node: node1, id: utiltas.TopologyDomainID(node1.Name)})
	}

	checkFeasible := func() bool {
		results, err := schedulerSimulator.FindFeasibleNodes(ctx, candidates, &simulator.PodRequirements{
			PodTemplate: &corev1.PodTemplateSpec{Spec: candidateSpec},
		}, &simulator.NodeExclusionStats{})
		if err != nil {
			t.Fatalf("FindFeasibleNodes failed: %v", err)
		}
		return len(results) > 0
	}

	if checkFeasible() {
		t.Errorf("Expected node1 to be unfeasible due to virtual pod port conflict")
	}

	revert, err := schedulerSimulator.PreemptWorkload(ctx, workload.NewReference("default", "wl1"))
	if err != nil {
		t.Fatalf("PreemptWorkload failed: %v", err)
	}

	if !checkFeasible() {
		t.Errorf("Expected node1 to become feasible after preempting virtual workload")
	}

	if err := revert(); err != nil {
		t.Fatalf("revert failed: %v", err)
	}

	if checkFeasible() {
		t.Errorf("Expected node1 to be unfeasible after preemption was reverted")
	}
}

// TestPreemptWorkloadReleasesPodsOnEveryNode checks that PreemptWorkload releases
// every Pod of the victim, not just the first, and that the revert puts all of them
// back. TestPreemptWorkload covers one Pod on one node; a real victim spans many.
func TestPreemptWorkloadReleasesPodsOnEveryNode(t *testing.T) {
	ctx := t.Context()
	for _, nNodes := range []int{2, 3, 5} {
		t.Run(fmt.Sprintf("%d-nodes", nNodes), func(t *testing.T) {
			var nodes []*corev1.Node
			var cands []simulator.Candidate
			for i := range nNodes {
				name := fmt.Sprintf("n%d", i)
				n := testingnode.MakeNode(name).
					Label(corev1.LabelHostname, name).
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).Ready().Obj()
				nodes = append(nodes, n)
				cands = append(cands, &testCandidate{node: n, id: utiltas.TopologyDomainID(name)})
			}
			simulatorFactory, err := NewWASSimulatorFactory(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			const (
				ns         = "default"
				victimName = "victim"
			)
			podTracker := &podtracker.Tracker{}
			victim := workload.NewReference(ns, victimName)
			// One Pod per node, each holding the same host port, so every node is
			// blocked until the whole victim is released.
			for i := range nodes {
				podTracker.Track(testingpod.MakePod(fmt.Sprintf("victim-%d", i), ns).
					UID(fmt.Sprintf("uid-%d", i)).
					Annotation(kueue.WorkloadAnnotation, victimName).
					NodeName(nodes[i].Name).
					StatusPhase(corev1.PodRunning).
					Port(8080, 8080, corev1.ProtocolTCP).
					Obj())
			}
			schedulerSimulator, err := simulatorFactory.NewSimulator(ctx, nodes, podTracker)
			if err != nil {
				t.Fatal(err)
			}
			schedulerSimulator, _ = simulatortesting.WrapForTest(t, schedulerSimulator)
			probe := testingpod.MakePod("probe", ns).Obj()
			probe.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 8080, HostPort: 8080, Protocol: corev1.ProtocolTCP}}
			feasible := func() []string {
				var stats simulator.NodeExclusionStats
				got, err := schedulerSimulator.FindFeasibleNodes(ctx, slices.Values(cands),
					&simulator.PodRequirements{PodTemplate: &corev1.PodTemplateSpec{ObjectMeta: probe.ObjectMeta, Spec: probe.Spec}}, &stats)
				if err != nil {
					t.Fatal(err)
				}
				names := make([]string, 0, len(got))
				for _, c := range got {
					names = append(names, c.GetNode().Name)
				}
				slices.Sort(names)
				return names
			}
			if got := feasible(); len(got) != 0 {
				t.Fatalf("before preemption: want no feasible node, got %v", got)
			}
			revert, err := schedulerSimulator.PreemptWorkload(ctx, victim)
			if err != nil {
				t.Fatal(err)
			}
			if got := feasible(); len(got) != nNodes {
				t.Errorf("after preempting the victim: want all %d nodes free, got %v", nNodes, got)
			}
			if err := revert(); err != nil {
				t.Fatal(err)
			}
			if got := feasible(); len(got) != 0 {
				t.Errorf("after revert: want no feasible node, got %v", got)
			}
		})
	}
}

// preFilterErrorPluginName names preFilterErrorPlugin in the profile.
const preFilterErrorPluginName = "TestPreFilterError"

// preFilterErrorPodLabel marks the Pods preFilterErrorPlugin fails.
const preFilterErrorPodLabel = "test.kueue.x-k8s.io/prefilter-error"

// preFilterErrorPlugin fails PreFilter with an error status for Pods carrying
// preFilterErrorPodLabel.
// This is used to simulate a Pod-specific error being returned in scheduler-library result.
type preFilterErrorPlugin struct{}

var _ fwk.PreFilterPlugin = preFilterErrorPlugin{}

func (preFilterErrorPlugin) Name() string { return preFilterErrorPluginName }

func (preFilterErrorPlugin) PreFilter(_ context.Context, _ fwk.CycleState, pod *corev1.Pod, _ []fwk.NodeInfo) (*fwk.PreFilterResult, *fwk.Status) {
	if _, ok := pod.Labels[preFilterErrorPodLabel]; ok {
		return nil, fwk.AsStatus(fmt.Errorf("injected PreFilter error for pod %s", pod.Name))
	}
	return nil, nil
}

func (preFilterErrorPlugin) PreFilterExtensions() fwk.PreFilterExtensions { return nil }

// testSimulatorOption adjusts the profile and the out-of-tree plugin registry
// newTestSimulatorWithPodGroups builds the simulator with.
type testSimulatorOption func(profile *schedulerconfig.KubeSchedulerProfile, registry frameworkruntime.Registry)

// withPreFilterErrorPlugin adds preFilterErrorPlugin to the profile.
func withPreFilterErrorPlugin(profile *schedulerconfig.KubeSchedulerProfile, registry frameworkruntime.Registry) {
	registry[preFilterErrorPluginName] = func(context.Context, runtime.Object, fwk.Handle) (fwk.Plugin, error) {
		return preFilterErrorPlugin{}, nil
	}
	profile.Plugins.PreFilter.Enabled = append(profile.Plugins.PreFilter.Enabled, schedulerconfig.Plugin{Name: preFilterErrorPluginName})
}

// newTestSimulatorWithPodGroups builds a wasSimulator the same way the factory
// does, but seeds the snapshot with PodGroups, which ScheduleWorkload resolves the
// workload's Pods against and the factory has no way to provide yet.
// The returned simulator checks the SchedulerSimulator contract on every call.
func newTestSimulatorWithPodGroups(
	ctx context.Context,
	t *testing.T,
	nodes []*corev1.Node,
	existingPods []*corev1.Pod,
	podGroups []*schedulingv1beta1.PodGroup,
	opts ...testSimulatorOption,
) simulator.SchedulerSimulator {
	t.Helper()
	cfg := newWASSchedulerConfig()
	registry := frameworkruntime.Registry{}
	for _, opt := range opts {
		for i := range cfg.Profiles {
			opt(&cfg.Profiles[i], registry)
		}
	}
	factory, err := newWASSimulatorFactory(ctx, nil, cfg, schedLibSimulator.WithOutOfTreeRegistry(registry))
	if err != nil {
		t.Fatalf("newWASSimulatorFactory failed: %v", err)
	}
	clusterSnap, err := factory.newSnapshot(ctx, existingPods, nodes, podGroups)
	if err != nil {
		t.Fatalf("newSnapshot failed: %v", err)
	}

	tracker := &podtracker.Tracker{}
	for _, pod := range existingPods {
		tracker.Track(pod)
	}
	sim := &wasSimulator{
		wasSnapshot:        clusterSnap,
		pods:               tracker,
		podGroups:          make(map[client.ObjectKey]*schedulingv1beta1.PodGroup),
		compositePodGroups: make(map[client.ObjectKey]*schedulingv1alpha3.CompositePodGroup),
	}
	sim.emptyCluster.build = func(ctx context.Context) (schedLibSimulator.Simulator, error) {
		return factory.newSnapshot(ctx, podsNotManagedByKueue(existingPods), nodes, podGroups)
	}
	wrapped, _ := simulatortesting.WrapForTest(t, sim)
	return wrapped
}

// cmpErrorMessage compares errors by message, as the scheduler-library returns
// plain fmt.Errorf errors that cannot be matched with errors.Is.
var cmpErrorMessage = cmp.Comparer(func(a, b error) bool {
	if a == nil || b == nil {
		// At least one is nil, so they are equal only when both are nil.
		// errorlint rejects a == b on errors.
		return a == nil && b == nil
	}
	return a.Error() == b.Error()
})

type fakePreemptionFilter struct {
	fitFunc        func(preempted sets.Set[workload.Reference]) bool
	preempted      sets.Set[workload.Reference]
	preemptCalls   map[workload.Reference]int
	unpreemptCalls map[workload.Reference]int
}

func newFakePreemptionFilter(fitFunc func(preempted sets.Set[workload.Reference]) bool) *fakePreemptionFilter {
	return &fakePreemptionFilter{
		fitFunc:        fitFunc,
		preempted:      sets.New[workload.Reference](),
		preemptCalls:   make(map[workload.Reference]int),
		unpreemptCalls: make(map[workload.Reference]int),
	}
}

func (f *fakePreemptionFilter) reset(committed []workload.Reference) {
	f.preempted = sets.New(committed...)
	clear(f.preemptCalls)
	clear(f.unpreemptCalls)
}

func (f *fakePreemptionFilter) PreemptWorkload(wlKey workload.Reference) {
	f.preemptCalls[wlKey]++
	f.preempted.Insert(wlKey)
}

func (f *fakePreemptionFilter) UnpreemptWorkload(wlKey workload.Reference) {
	f.unpreemptCalls[wlKey]++
	f.preempted.Delete(wlKey)
}

func (f *fakePreemptionFilter) MayFit() bool {
	return f.fitFunc(f.preempted)
}

func TestScheduleWorkload(t *testing.T) {
	const ns = "default"

	baseNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{corev1.ResourcePods: resource.MustParse("10")}).
		Ready()
	nodes := []*corev1.Node{
		baseNode.Clone().Name("node1").Label(corev1.LabelHostname, "node1").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}).
			Obj(),
		baseNode.Clone().Name("node2").Label(corev1.LabelHostname, "node2").
			StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}).
			Obj(),
	}

	// node1Blocker holds host port 8080 on node1, so a Pod asking for that port can
	// only go to node2.
	node1Blocker := testingpod.MakePod("blocker", ns).
		UID("blocker-uid").
		NodeName("node1").
		StatusPhase(corev1.PodRunning).
		Port(8080, 8080, corev1.ProtocolTCP).
		Obj()

	// portPod is a workload Pod asking for host port 8080. Clone it before setting
	// the name, UID, and PodGroup.
	portPod := testingpod.MakePod("", ns).Port(8080, 8080, corev1.ProtocolTCP)
	key := func(name string) client.ObjectKey {
		return client.ObjectKey{Namespace: ns, Name: name}
	}
	wlRef := func(name string) workload.Reference {
		return workload.NewReference(ns, name)
	}

	// otherSchedulerPod is a workload Pod naming a scheduler the simulator does not build.
	otherSchedulerPod := portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("pg").Obj()
	otherSchedulerPod.Spec.SchedulerName = "secondary-scheduler"

	cases := map[string]struct {
		// nodes overrides the default two 4-CPU nodes when set.
		nodes              []*corev1.Node
		existingPods       []*corev1.Pod
		podGroups          []*schedulingv1beta1.PodGroup
		pods               []*corev1.Pod
		simulatorOpts      []testSimulatorOption
		scheduleOpts       []simulator.ScheduleOption
		wantPlacements     simulator.PodPlacements
		wantPreempted      []workload.Reference
		wantPreemptCalls   map[workload.Reference]int
		wantUnpreemptCalls map[workload.Reference]int
		wantError          error
	}{
		"no pods: no placements": {
			wantPlacements: simulator.PodPlacements{},
		},
		"pod outside any PodGroup: the result reports the error": {
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			pods: []*corev1.Pod{
				portPod.Clone().Name("in-group").UID("in-group-uid").SchedulingGroup("pg").Obj(),
				portPod.Clone().Name("no-group").UID("no-group-uid").Obj(),
			},
			wantError: errors.New(`failed to build pod group hierarchy: validation failed: pod "no-group" does not belong to any PodGroup`),
		},
		"PodGroup missing from the snapshot: the result reports the error": {
			pods:      []*corev1.Pod{portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("missing").Obj()},
			wantError: errors.New("failed to build pod group hierarchy: failed to get pod group default/missing from snapshot: pod group state not found for pod group podgroup/default/missing"),
		},
		"pod is placed on the only feasible node": {
			existingPods: []*corev1.Pod{node1Blocker},
			podGroups:    []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			pods:         []*corev1.Pod{portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("pg").Obj()},
			wantPlacements: simulator.PodPlacements{
				key("p"): {Node: "node2"},
			},
		},
		// The simulator builds one profile, so a workload naming a profile it does
		// not build is judged by that profile rather than failing to schedule.
		"pod naming another scheduler is placed on the only feasible node": {
			existingPods: []*corev1.Pod{node1Blocker},
			podGroups:    []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			pods:         []*corev1.Pod{otherSchedulerPod},
			wantPlacements: simulator.PodPlacements{
				key("p"): {Node: "node2"},
			},
		},
		"pod with no feasible node fails": {
			existingPods: []*corev1.Pod{node1Blocker},
			podGroups:    []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			pods:         []*corev1.Pod{portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node1").Obj()},
			wantPlacements: simulator.PodPlacements{
				key("p"): &simulator.PodPlacement{
					Reasons: []string{"0/2 nodes are available: 1 node(s) didn't have free ports for the requested pod ports, 1 node(s) didn't match Pod's node affinity/selector."},
				},
			},
		},
		"pods of the workload are each placed on their feasible node": {
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				portPod.Clone().Name("p1").UID("p1-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node1").Obj(),
				portPod.Clone().Name("p2").UID("p2-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node2").Obj(),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): {Node: "node1"},
				key("p2"): {Node: "node2"},
			},
		},
		// Both Pods want host port 8080 on node1, so only one of them could go
		// there. The library fails the whole workload when any of its Pods does
		// not fit, so none of them is placed, not even the one that would fit.
		"one pod of the workload cannot be placed: none of its pods is placed": {
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				portPod.Clone().Name("p1").UID("p1-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node1").Obj(),
				portPod.Clone().Name("p2").UID("p2-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node1").Obj(),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): &simulator.PodPlacement{Reasons: []string{"minCount (2) cannot be satisfied: 1 scheduled, 0 remaining"}},
				key("p2"): &simulator.PodPlacement{
					Reasons: []string{"0/2 nodes are available: 1 node(s) didn't have free ports for the requested pod ports, 1 node(s) didn't match Pod's node affinity/selector."},
				},
			},
		},
		// The library tries the Pods in order and stops as soon as gang quorum
		// (minCount=4) can no longer be satisfied:
		//   - "fits" fits tentatively, then gets the PodGroup's unschedulable status;
		//   - "rejected" fails with its own node-affinity status;
		//   - "skipped1" and "skipped2" are not tried and also get the PodGroup's status.
		"pods placed, rejected and skipped by the library": {
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(4).Obj()},
			pods: []*corev1.Pod{
				portPod.Clone().Name("fits").UID("fits-uid").SchedulingGroup("pg").Obj(),
				portPod.Clone().Name("rejected").UID("rejected-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "missing").Obj(),
				portPod.Clone().Name("skipped1").UID("skipped1-uid").SchedulingGroup("pg").Obj(),
				portPod.Clone().Name("skipped2").UID("skipped2-uid").SchedulingGroup("pg").Obj(),
			},
			wantPlacements: simulator.PodPlacements{
				key("fits"):     &simulator.PodPlacement{Reasons: []string{"minCount (4) cannot be satisfied: 1 scheduled, 2 remaining"}},
				key("rejected"): &simulator.PodPlacement{Reasons: []string{"0/2 nodes are available: 2 node(s) didn't match Pod's node affinity/selector."}},
				key("skipped1"): &simulator.PodPlacement{Reasons: []string{"minCount (4) cannot be satisfied: 1 scheduled, 2 remaining"}},
				key("skipped2"): &simulator.PodPlacement{Reasons: []string{"minCount (4) cannot be satisfied: 1 scheduled, 2 remaining"}},
			},
		},
		// A plugin error fails the whole call rather than a single Pod.
		"PreFilter plugin error surfaces as SchedulingResult.Error": {
			podGroups:     []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(4).Obj()},
			simulatorOpts: []testSimulatorOption{withPreFilterErrorPlugin},
			pods: []*corev1.Pod{
				portPod.Clone().Name("fits").UID("fits-uid").SchedulingGroup("pg").Obj(),
				portPod.Clone().Name("errors").UID("errors-uid").SchedulingGroup("pg").Label(preFilterErrorPodLabel, "true").Obj(),
				portPod.Clone().Name("skipped1").UID("skipped1-uid").SchedulingGroup("pg").Obj(),
				portPod.Clone().Name("skipped2").UID("skipped2-uid").SchedulingGroup("pg").Obj(),
			},
			wantError: errors.New(`failed to schedule other pod from a pod group: running PreFilter plugin "TestPreFilterError": injected PreFilter error for pod errors`),
		},
		"node resources: only one of two pods fits: the workload fails": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("node1").Label(corev1.LabelHostname, "node1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}).
					Obj(),
				baseNode.Clone().Name("node2").Label(corev1.LabelHostname, "node2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}).
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				testingpod.MakePod("p1", ns).
					UID("p1-uid").
					Request(corev1.ResourceCPU, "6").
					SchedulingGroup("pg").
					Obj(),
				testingpod.MakePod("p2", ns).
					UID("p2-uid").
					Request(corev1.ResourceCPU, "6").
					SchedulingGroup("pg").
					Obj(),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): &simulator.PodPlacement{Reasons: []string{"minCount (2) cannot be satisfied: 1 scheduled, 0 remaining"}},
				key("p2"): &simulator.PodPlacement{Reasons: []string{"0/2 nodes are available: 2 Insufficient cpu."}},
			},
		},
		// Ensure 6cpu pod ends up on the 8cpu node, and 3cpu pod on the 4cpu node.
		"node resources: pods are assigned to nodes that can fit them": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("node1").Label(corev1.LabelHostname, "node1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}).
					Obj(),
				baseNode.Clone().Name("node2").Label(corev1.LabelHostname, "node2").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}).
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				testingpod.MakePod("p1", ns).
					UID("p1-uid").
					Request(corev1.ResourceCPU, "6").
					SchedulingGroup("pg").
					Obj(),
				testingpod.MakePod("p2", ns).
					UID("p2-uid").
					Request(corev1.ResourceCPU, "3").
					SchedulingGroup("pg").
					Obj(),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): {Node: "node2"},
				key("p2"): {Node: "node1"},
			},
		},
		"node resources: pods filling a node each are placed on different nodes": {
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				testingpod.MakePod("p1", ns).
					UID("p1-uid").
					Request(corev1.ResourceCPU, "4").
					SchedulingGroup("pg").
					NodeSelector(corev1.LabelHostname, "node1").
					Obj(),
				testingpod.MakePod("p2", ns).
					UID("p2-uid").
					Request(corev1.ResourceCPU, "4").
					SchedulingGroup("pg").
					Obj(),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): {Node: "node1"},
				key("p2"): {Node: "node2"},
			},
		},
		"pods blocked by committed preemption targets are placed correctly": {
			existingPods: []*corev1.Pod{
				testingpod.MakePod("victim1-pod", ns).
					UID("victim1-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "victim1").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Port(8080, 8080, corev1.ProtocolTCP).
					Obj(),
				testingpod.MakePod("victim2-pod", ns).
					UID("victim2-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "victim2").
					NodeName("node2").
					StatusPhase(corev1.PodRunning).
					Port(8080, 8080, corev1.ProtocolTCP).
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				portPod.Clone().Name("p1").UID("p1-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node1").Obj(),
				portPod.Clone().Name("p2").UID("p2-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node2").Obj(),
			},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithCommittedPreemptionVictims([]workload.Reference{wlRef("victim1"), wlRef("victim2"), wlRef("no-pod-workload")}),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): {Node: "node1"},
				key("p2"): {Node: "node2"},
			},
		},
		"duplicate names are de-duplicated": {
			existingPods: []*corev1.Pod{
				testingpod.MakePod("victim1-pod", ns).
					UID("victim1-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "victim1").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Port(8080, 8080, corev1.ProtocolTCP).
					Obj(),
				testingpod.MakePod("victim2-pod", ns).
					UID("victim2-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "victim2").
					NodeName("node2").
					StatusPhase(corev1.PodRunning).
					Port(8080, 8080, corev1.ProtocolTCP).
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				portPod.Clone().Name("p1").UID("p1-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node1").Obj(),
				portPod.Clone().Name("p2").UID("p2-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node2").Obj(),
			},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithCommittedPreemptionVictims([]workload.Reference{wlRef("victim1"), wlRef("victim2"), wlRef("victim2"), wlRef("victim1"), wlRef("no-pod-workload")}),
				simulator.WithPreemptionFilter(newFakePreemptionFilter(func(sets.Set[workload.Reference]) bool { return true })),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): {Node: "node1"},
				key("p2"): {Node: "node2"},
			},
			wantPreemptCalls: map[workload.Reference]int{
				wlRef("victim1"):         1,
				wlRef("victim2"):         1,
				wlRef("no-pod-workload"): 1,
			},
			wantUnpreemptCalls: map[workload.Reference]int{
				wlRef("victim1"):         1,
				wlRef("victim2"):         1,
				wlRef("no-pod-workload"): 1,
			},
		},
		"committed victims are used before potential victims": {
			existingPods: []*corev1.Pod{
				testingpod.MakePod("victim1-pod", ns).
					UID("victim1-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "victim1").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "1").
					Obj(),
				testingpod.MakePod("victim2-pod", ns).
					UID("victim2-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "victim2").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "1").
					Obj(),
				testingpod.MakePod("candidate1-pod", ns).
					UID("candidate1-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "candidate1").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "1").
					Obj(),
				testingpod.MakePod("candidate2-pod", ns).
					UID("candidate2-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "candidate2").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "1").
					Obj(),
				testingpod.MakePod("blocker-pod", ns).
					UID("blocker-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "blocker").
					NodeName("node2").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "3").
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			pods: []*corev1.Pod{
				testingpod.MakePod("p1", ns).
					UID("p1-uid").
					Request(corev1.ResourceCPU, "3").
					SchedulingGroup("pg").
					NodeSelector(corev1.LabelHostname, "node1").
					Obj(),
			},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithCommittedPreemptionVictims([]workload.Reference{wlRef("victim1"), wlRef("victim2"), wlRef("no-pod-workload")}),
				simulator.WithPreemptionCandidates(slices.Values([]workload.Reference{wlRef("candidate1"), wlRef("candidate2")})),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): {Node: "node1"},
			},
			wantPreempted: []workload.Reference{wlRef("candidate1")},
		},
		"pods blocked by committed preemption targets: pods blocked by other workloads are not placed": {
			existingPods: []*corev1.Pod{
				testingpod.MakePod("blocker", ns).
					UID("blocker-uid").
					Annotation(kueue.WorkloadAnnotation, "blocker").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "2").
					Obj(),
				testingpod.MakePod("victim1-pod", ns).
					UID("victim1-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "victim1").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "2").
					Obj(),
				testingpod.MakePod("victim2-pod", ns).
					UID("victim2-pod-uid").
					Annotation(kueue.WorkloadAnnotation, "victim2").
					NodeName("node2").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "3").
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				testingpod.MakePod("p1", ns).
					UID("p1-uid").
					Request(corev1.ResourceCPU, "3").
					SchedulingGroup("pg").
					NodeSelector(corev1.LabelHostname, "node1").
					Obj(),
				testingpod.MakePod("p2", ns).
					UID("p2-uid").
					Request(corev1.ResourceCPU, "3").
					SchedulingGroup("pg").
					NodeSelector(corev1.LabelHostname, "node2").
					Obj(),
			},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithCommittedPreemptionVictims([]workload.Reference{wlRef("victim1"), wlRef("victim2"), wlRef("no-pod-workload")}),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): &simulator.PodPlacement{Reasons: []string{"0/2 nodes are available: 1 Insufficient cpu, 1 node(s) didn't match Pod's node affinity/selector."}},
				key("p2"): &simulator.PodPlacement{Reasons: []string{"minCount (2) cannot be satisfied: 0 scheduled, 1 remaining"}},
			},
		},
		"preemption: pod fits on node after preempting candidate workload": {
			existingPods: []*corev1.Pod{
				testingpod.MakePod("victim-pod", ns).
					UID("victim-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-wl").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Port(8080, 8080, corev1.ProtocolTCP).
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			pods:      []*corev1.Pod{portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node1").Obj()},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithPreemptionCandidates(slices.Values([]workload.Reference{wlRef("victim-wl")})),
			},
			wantPlacements: simulator.PodPlacements{
				key("p"): {Node: "node1"},
			},
			wantPreempted: []workload.Reference{wlRef("victim-wl")},
		},
		"preemption: reprieves candidate workload without pods when there is no filter": {
			existingPods: []*corev1.Pod{
				testingpod.MakePod("victim-pod", ns).
					UID("victim-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-wl").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Port(8080, 8080, corev1.ProtocolTCP).
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			pods:      []*corev1.Pod{portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node1").Obj()},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithPreemptionCandidates(slices.Values([]workload.Reference{wlRef("podless-victim"), wlRef("victim-wl")})),
			},
			wantPlacements: simulator.PodPlacements{
				key("p"): {Node: "node1"},
			},
			wantPreempted: []workload.Reference{wlRef("victim-wl")},
		},
		"preemption: workload fits after preempting ordered candidate workloads": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("node1").Label(corev1.LabelHostname, "node1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10")}).
					Obj(),
			},
			existingPods: []*corev1.Pod{
				testingpod.MakePod("victim-1-pod", ns).
					UID("victim-1-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-1").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "2").
					Obj(),
				testingpod.MakePod("victim-2-pod", ns).
					UID("victim-2-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-2").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "4").
					Obj(),
				testingpod.MakePod("victim-3-pod", ns).
					UID("victim-3-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-3").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "4").
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				testingpod.MakePod("p1", ns).
					UID("p1-uid").
					Request(corev1.ResourceCPU, "2").
					SchedulingGroup("pg").
					Obj(),
				testingpod.MakePod("p2", ns).
					UID("p2-uid").
					Request(corev1.ResourceCPU, "2").
					SchedulingGroup("pg").
					Obj(),
			},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithPreemptionCandidates(slices.Values([]workload.Reference{wlRef("victim-1"), wlRef("victim-2"), wlRef("victim-3")})),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): {Node: "node1"},
				key("p2"): {Node: "node1"},
			},
			wantPreempted: []workload.Reference{wlRef("victim-2")},
		},
		"preemption: fails when candidate workloads do not free enough resources": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("node1").Label(corev1.LabelHostname, "node1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("6")}).
					Obj(),
			},
			existingPods: []*corev1.Pod{
				testingpod.MakePod("victim-1-pod", ns).
					UID("victim-1-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-1").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "1").
					Obj(),
				testingpod.MakePod("other-pod", ns).
					UID("other-uid").
					Annotation(kueue.WorkloadAnnotation, "other-wl").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "4").
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				testingpod.MakePod("p1", ns).
					UID("p1-uid").
					Request(corev1.ResourceCPU, "2").
					SchedulingGroup("pg").
					Obj(),
				testingpod.MakePod("p2", ns).
					UID("p2-uid").
					Request(corev1.ResourceCPU, "2").
					SchedulingGroup("pg").
					Obj(),
			},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithPreemptionCandidates(slices.Values([]workload.Reference{wlRef("victim-1")})),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): &simulator.PodPlacement{Reasons: []string{"0/1 nodes are available: 1 Insufficient cpu."}},
				key("p2"): &simulator.PodPlacement{Reasons: []string{"minCount (2) cannot be satisfied: 0 scheduled, 1 remaining"}},
			},
		},
		"preemption with filter: pod fits on free node, filter selects minimal initial segment of victims and reprieves unneeded ones": {
			existingPods: []*corev1.Pod{
				node1Blocker,
				testingpod.MakePod("victim-1-pod", ns).
					UID("victim-1-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-1").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "1").
					Obj(),
				testingpod.MakePod("victim-2-pod", ns).
					UID("victim-2-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-2").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "1").
					Obj(),
				testingpod.MakePod("victim-3-pod", ns).
					UID("victim-3-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-3").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			pods:      []*corev1.Pod{portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("pg").Obj()},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithPreemptionCandidates(slices.Values([]workload.Reference{wlRef("victim-1"), wlRef("victim-2"), wlRef("victim-3")})),
				simulator.WithPreemptionFilter(newFakePreemptionFilter(func(preempted sets.Set[workload.Reference]) bool {
					return preempted.Has(wlRef("victim-2")) || preempted.Has(wlRef("victim-3"))
				})),
			},
			wantPlacements: simulator.PodPlacements{
				key("p"): {Node: "node2"},
			},
			wantPreempted: []workload.Reference{wlRef("victim-2")},
		},
		"preemption with filter: node-level fit needs one victim, filter requires both victims": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("node1").Label(corev1.LabelHostname, "node1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("6")}).
					Obj(),
			},
			existingPods: []*corev1.Pod{
				testingpod.MakePod("victim-1-pod", ns).
					UID("victim-1-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-1").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "2").
					Obj(),
				testingpod.MakePod("victim-2-pod", ns).
					UID("victim-2-uid").
					Annotation(kueue.WorkloadAnnotation, "victim-2").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "4").
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(2).Obj()},
			pods: []*corev1.Pod{
				testingpod.MakePod("p1", ns).
					UID("p1-uid").
					Request(corev1.ResourceCPU, "2").
					SchedulingGroup("pg").
					Obj(),
				testingpod.MakePod("p2", ns).
					UID("p2-uid").
					Request(corev1.ResourceCPU, "2").
					SchedulingGroup("pg").
					Obj(),
			},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithPreemptionCandidates(slices.Values([]workload.Reference{wlRef("victim-1"), wlRef("victim-2")})),
				simulator.WithPreemptionFilter(newFakePreemptionFilter(func(preempted sets.Set[workload.Reference]) bool {
					return preempted.HasAll(wlRef("victim-1"), wlRef("victim-2"))
				})),
			},
			wantPlacements: simulator.PodPlacements{
				key("p1"): {Node: "node1"},
				key("p2"): {Node: "node1"},
			},
			wantPreempted: []workload.Reference{wlRef("victim-1"), wlRef("victim-2")},
		},
		"preemption with filter: preempts candidate workload without pods to free quota": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("node1").Label(corev1.LabelHostname, "node1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("6")}).
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			pods:      []*corev1.Pod{portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("pg").Obj()},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithPreemptionCandidates(slices.Values([]workload.Reference{wlRef("podless-victim")})),
				simulator.WithPreemptionFilter(newFakePreemptionFilter(func(preempted sets.Set[workload.Reference]) bool {
					return preempted.Has(wlRef("podless-victim"))
				})),
			},
			wantPlacements: simulator.PodPlacements{
				key("p"): {Node: "node1"},
			},
			wantPreempted: []workload.Reference{wlRef("podless-victim")},
		},
		"preemption with filter: fails when preempting candidate workload without pods does not satisfy filter": {
			nodes: []*corev1.Node{
				baseNode.Clone().Name("node1").Label(corev1.LabelHostname, "node1").
					StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("6")}).
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			pods:      []*corev1.Pod{portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("pg").Obj()},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithPreemptionCandidates(slices.Values([]workload.Reference{wlRef("podless-victim")})),
				simulator.WithPreemptionFilter(newFakePreemptionFilter(func(sets.Set[workload.Reference]) bool {
					return false
				})),
			},
			wantPlacements: simulator.PodPlacements{
				key("p"): &simulator.PodPlacement{Reasons: []string{FailedReasonSkipped}},
			},
			wantPreemptCalls: map[workload.Reference]int{
				wlRef("podless-victim"): 1,
			},
			wantUnpreemptCalls: map[workload.Reference]int{},
		},
		"simulate empty: ignores pods managed by Kueue": {
			existingPods: []*corev1.Pod{
				testingpod.MakePod("managed-pod", ns).
					UID("managed-uid").
					Annotation(kueue.WorkloadAnnotation, "other-wl").
					NodeName("node1").
					StatusPhase(corev1.PodRunning).
					Port(8080, 8080, corev1.ProtocolTCP).
					Obj(),
			},
			podGroups: []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			// portPod also requests port 8080.
			pods: []*corev1.Pod{portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node1").Obj()},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithSimulateEmpty(true),
			},
			wantPlacements: simulator.PodPlacements{
				key("p"): {Node: "node1"},
			},
		},
		"simulate empty: keeps pods not managed by Kueue": {
			existingPods: []*corev1.Pod{node1Blocker},
			podGroups:    []*schedulingv1beta1.PodGroup{utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()},
			// portPod also requests port 8080.
			pods: []*corev1.Pod{portPod.Clone().Name("p").UID("p-uid").SchedulingGroup("pg").NodeSelector(corev1.LabelHostname, "node1").Obj()},
			scheduleOpts: []simulator.ScheduleOption{
				simulator.WithSimulateEmpty(true),
			},
			wantPlacements: simulator.PodPlacements{
				key("p"): &simulator.PodPlacement{
					Reasons: []string{"0/2 nodes are available: 1 node(s) didn't have free ports for the requested pod ports, 1 node(s) didn't match Pod's node affinity/selector."},
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// The library only resolves the workload's PodGroups with this gate on.
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.GenericWorkload, true)
			// ScheduleWorkload is only allowed with this gate on, which also
			// makes the simulator check node resources.
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)
			ctx := klog.NewContext(t.Context(), logr.Discard())
			caseNodes := nodes
			if tc.nodes != nil {
				caseNodes = tc.nodes
			}
			schedulerSimulator := newTestSimulatorWithPodGroups(ctx, t, caseNodes, tc.existingPods, tc.podGroups, tc.simulatorOpts...)

			// The caller is responsible for keeping the Pods of committed victims
			// out of the simulator's snapshot.
			for wlKey := range sets.New(simulator.BuildScheduleOptions(tc.scheduleOpts...).CommittedPreemptionVictims...) {
				if _, err := schedulerSimulator.PreemptWorkload(ctx, wlKey); err != nil {
					t.Fatalf("PreemptWorkload(%s) failed: %v", wlKey, err)
				}
			}

			// ScheduleWorkload runs dry, so asking twice must give the same answer:
			// the first call must not leave its Pods on the nodes.
			for attempt := range 2 {
				var filter *fakePreemptionFilter
				if opts := simulator.BuildScheduleOptions(tc.scheduleOpts...); opts != nil && opts.PreemptionFilter != nil {
					// The filter starts with the committed victims preempted.
					filter = opts.PreemptionFilter.(*fakePreemptionFilter)
					filter.reset(opts.CommittedPreemptionVictims)
				}
				got := schedulerSimulator.ScheduleWorkload(ctx, tc.pods, tc.scheduleOpts...)
				if diff := cmp.Diff(&tc.wantError, &got.Error, cmpErrorMessage); diff != "" {
					t.Errorf("attempt %d: unexpected error (-want,+got):\n%s", attempt, diff)
				}
				if diff := cmp.Diff(tc.wantPlacements, got.PodPlacements, cmpErrorMessage); diff != "" {
					t.Errorf("attempt %d: unexpected placements (-want,+got):\n%s", attempt, diff)
				}
				if diff := cmp.Diff(tc.wantPreempted, got.PreemptionVictims); diff != "" {
					t.Errorf("attempt %d: unexpected preemption victims (-want,+got):\n%s", attempt, diff)
				}
				if tc.wantPreemptCalls != nil {
					if diff := cmp.Diff(tc.wantPreemptCalls, filter.preemptCalls); diff != "" {
						t.Errorf("attempt %d: unexpected PreemptWorkload call counts (-want,+got):\n%s", attempt, diff)
					}
				}
				if tc.wantUnpreemptCalls != nil {
					if diff := cmp.Diff(tc.wantUnpreemptCalls, filter.unpreemptCalls); diff != "" {
						t.Errorf("attempt %d: unexpected UnpreemptWorkload call counts (-want,+got):\n%s", attempt, diff)
					}
				}
			}
		})
	}
}

func TestAddPodGroup(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.GenericWorkload, true)
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)
	ctx := t.Context()
	nodes := []*corev1.Node{
		testingnode.MakeNode("node1").
			Label(corev1.LabelHostname, "node1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	factory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}
	podTracker := &podtracker.Tracker{}
	sim, err := factory.NewSimulator(ctx, nodes, podTracker)
	if err != nil {
		t.Fatalf("NewSimulator failed: %v", err)
	}
	sim, _ = simulatortesting.WrapForTest(t, sim)

	pg := utiltesting.MakePodGroup("pg", "default").GangMinCount(1).Obj()
	if err := sim.AddPodGroup(ctx, pg); err != nil {
		t.Fatalf("AddPodGroup failed: %v", err)
	}

	pod := testingpod.MakePod("p1", "default").UID("p1-uid").Obj()
	pod.Spec.SchedulingGroup = &corev1.PodSchedulingGroup{PodGroupName: new("pg")}

	got := sim.ScheduleWorkload(ctx, []*corev1.Pod{pod})
	want := simulator.PodPlacements{client.ObjectKeyFromObject(pod): {Node: "node1"}}
	if diff := cmp.Diff(want, got.PodPlacements); diff != "" {
		t.Errorf("unexpected placements (-want +got):\n%s", diff)
	}
}

func TestRemovePodGroup(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.GenericWorkload, true)
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)
	ctx := t.Context()
	nodes := []*corev1.Node{
		testingnode.MakeNode("node1").
			Label(corev1.LabelHostname, "node1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	factory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}
	podTracker := &podtracker.Tracker{}
	sim, err := factory.NewSimulator(ctx, nodes, podTracker)
	if err != nil {
		t.Fatalf("NewSimulator failed: %v", err)
	}
	sim, _ = simulatortesting.WrapForTest(t, sim)

	pg := utiltesting.MakePodGroup("pg", "default").GangMinCount(1).Obj()
	if err := sim.AddPodGroup(ctx, pg); err != nil {
		t.Fatalf("AddPodGroup failed: %v", err)
	}

	pod := testingpod.MakePod("p1", "default").UID("p1-uid").Obj()
	pod.Spec.SchedulingGroup = &corev1.PodSchedulingGroup{PodGroupName: new("pg")}

	got := sim.ScheduleWorkload(ctx, []*corev1.Pod{pod})
	want := simulator.PodPlacements{client.ObjectKeyFromObject(pod): {Node: "node1"}}
	if diff := cmp.Diff(want, got.PodPlacements); diff != "" {
		t.Fatalf("unexpected placements (-want +got):\n%s", diff)
	}

	if err := sim.RemovePodGroup(ctx, pg); err != nil {
		t.Fatalf("RemovePodGroup failed: %v", err)
	}

	got = sim.ScheduleWorkload(ctx, []*corev1.Pod{pod})
	wantErr := errors.New("failed to build pod group hierarchy: failed to get pod group default/pg from snapshot: pod group state not found for pod group podgroup/default/pg")
	if diff := cmp.Diff(&wantErr, &got.Error, cmpErrorMessage); diff != "" {
		t.Errorf("ScheduleWorkload() after RemovePodGroup unexpected error (-want,+got):\n%s", diff)
	}

	err = sim.RemovePodGroup(ctx, pg)
	wantErr = errors.New("pod group podgroup/default/pg not found in snapshot")
	if diff := cmp.Diff(&wantErr, &err, cmpErrorMessage); diff != "" {
		t.Errorf("second RemovePodGroup() unexpected error (-want,+got):\n%s", diff)
	}
}

func TestAddCompositePodGroup(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		kubefeatures.GenericWorkload:                 true,
		kubefeatures.TopologyAwareWorkloadScheduling: true,
		kubefeatures.CompositePodGroup:               true,
	})
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)
	ctx := t.Context()
	nodes := []*corev1.Node{
		testingnode.MakeNode("node1").
			Label(corev1.LabelHostname, "node1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	factory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}
	podTracker := &podtracker.Tracker{}
	sim, err := factory.NewSimulator(ctx, nodes, podTracker)
	if err != nil {
		t.Fatalf("NewSimulator failed: %v", err)
	}
	sim, _ = simulatortesting.WrapForTest(t, sim)

	cpg := utiltesting.MakeCompositePodGroup("cpg", "default").GangMinGroupCount(1).Obj()
	if err := sim.AddCompositePodGroup(ctx, cpg); err != nil {
		t.Fatalf("AddCompositePodGroup failed: %v", err)
	}

	pg := utiltesting.MakePodGroup("pg", "default").
		GangMinCount(1).
		ParentCompositePodGroupName("cpg").
		Obj()
	if err := sim.AddPodGroup(ctx, pg); err != nil {
		t.Fatalf("AddPodGroup failed: %v", err)
	}

	pod := testingpod.MakePod("p1", "default").UID("p1-uid").Obj()
	pod.Spec.SchedulingGroup = &corev1.PodSchedulingGroup{PodGroupName: new("pg")}

	got := sim.ScheduleWorkload(ctx, []*corev1.Pod{pod})
	want := simulator.PodPlacements{client.ObjectKeyFromObject(pod): {Node: "node1"}}
	if diff := cmp.Diff(want, got.PodPlacements); diff != "" {
		t.Errorf("unexpected placements (-want +got):\n%s", diff)
	}
}

func TestRemoveCompositePodGroup(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		kubefeatures.GenericWorkload:                 true,
		kubefeatures.TopologyAwareWorkloadScheduling: true,
		kubefeatures.CompositePodGroup:               true,
	})
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)
	ctx := t.Context()
	nodes := []*corev1.Node{
		testingnode.MakeNode("node1").
			Label(corev1.LabelHostname, "node1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	factory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}
	podTracker := &podtracker.Tracker{}
	sim, err := factory.NewSimulator(ctx, nodes, podTracker)
	if err != nil {
		t.Fatalf("NewSimulator failed: %v", err)
	}
	sim, _ = simulatortesting.WrapForTest(t, sim)

	cpg := utiltesting.MakeCompositePodGroup("cpg", "default").GangMinGroupCount(1).Obj()
	if err := sim.AddCompositePodGroup(ctx, cpg); err != nil {
		t.Fatalf("AddCompositePodGroup failed: %v", err)
	}

	pg := utiltesting.MakePodGroup("pg", "default").
		GangMinCount(1).
		ParentCompositePodGroupName("cpg").
		Obj()
	if err := sim.AddPodGroup(ctx, pg); err != nil {
		t.Fatalf("AddPodGroup failed: %v", err)
	}

	pod := testingpod.MakePod("p1", "default").UID("p1-uid").Obj()
	pod.Spec.SchedulingGroup = &corev1.PodSchedulingGroup{PodGroupName: new("pg")}

	got := sim.ScheduleWorkload(ctx, []*corev1.Pod{pod})
	want := simulator.PodPlacements{client.ObjectKeyFromObject(pod): {Node: "node1"}}
	if diff := cmp.Diff(want, got.PodPlacements); diff != "" {
		t.Fatalf("unexpected placements (-want +got):\n%s", diff)
	}

	if err := sim.RemoveCompositePodGroup(ctx, cpg); err != nil {
		t.Fatalf("RemoveCompositePodGroup failed: %v", err)
	}

	got = sim.ScheduleWorkload(ctx, []*corev1.Pod{pod})
	wantErr := errors.New("failed to build pod group hierarchy: failed to get composite pod group default/cpg from snapshot: " +
		`composite pod group object not found for pod group "compositepodgroup/default/cpg"`)
	if diff := cmp.Diff(&wantErr, &got.Error, cmpErrorMessage); diff != "" {
		t.Errorf("ScheduleWorkload() after RemoveCompositePodGroup unexpected error (-want,+got):\n%s", diff)
	}

	err = sim.RemoveCompositePodGroup(ctx, cpg)
	wantErr = errors.New("composite pod group compositepodgroup/default/cpg not found in snapshot")
	if diff := cmp.Diff(&wantErr, &err, cmpErrorMessage); diff != "" {
		t.Errorf("second RemoveCompositePodGroup() unexpected error (-want,+got):\n%s", diff)
	}
}

func TestScheduleWorkload_GangScheduling(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.GenericWorkload, true)
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)

	testCases := map[string]struct {
		pods           []*corev1.Pod
		wantPlacements simulator.PodPlacements
	}{
		"fewer pods than minCount": {
			pods: []*corev1.Pod{
				testingpod.MakePod("p1", "default").UID("p1-uid").SchedulingGroup("pg").Obj(),
			},
			wantPlacements: simulator.PodPlacements{
				{Namespace: "default", Name: "p1"}: {Reasons: []string{"minCount (2) cannot be satisfied: 0 scheduled, 1 remaining"}},
			},
		},
		"pods satisfy minCount": {
			pods: []*corev1.Pod{
				testingpod.MakePod("p1", "default").UID("p1-uid").SchedulingGroup("pg").Obj(),
				testingpod.MakePod("p2", "default").UID("p2-uid").SchedulingGroup("pg").Obj(),
			},
			wantPlacements: simulator.PodPlacements{
				{Namespace: "default", Name: "p1"}: {Node: "node1"},
				{Namespace: "default", Name: "p2"}: {Node: "node1"},
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			nodes := []*corev1.Node{
				testingnode.MakeNode("node1").
					Label(corev1.LabelHostname, "node1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			}
			factory, err := NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
			if err != nil {
				t.Fatalf("NewWASSimulatorFactory failed: %v", err)
			}
			sim, err := factory.NewSimulator(ctx, nodes, &podtracker.Tracker{})
			if err != nil {
				t.Fatalf("NewSimulator failed: %v", err)
			}
			sim, _ = simulatortesting.WrapForTest(t, sim)
			pg := utiltesting.MakePodGroup("pg", "default").GangMinCount(2).Obj()
			if err := sim.AddPodGroup(ctx, pg); err != nil {
				t.Fatalf("AddPodGroup failed: %v", err)
			}

			got := sim.ScheduleWorkload(ctx, tc.pods)
			if diff := cmp.Diff(tc.wantPlacements, got.PodPlacements, cmpErrorMessage); diff != "" {
				t.Errorf("ScheduleWorkload() unexpected placements (-want,+got):\n%s", diff)
			}
			var wantErr error
			if diff := cmp.Diff(&wantErr, &got.Error, cmpErrorMessage); diff != "" {
				t.Errorf("ScheduleWorkload() unexpected error (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestScheduleWorkload_PreemptionCandidateOrdering(t *testing.T) {
	const ns = "default"

	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.GenericWorkload, true)
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)

	ctx := klog.NewContext(t.Context(), logr.Discard())
	node := testingnode.MakeNode("node1").
		Label(corev1.LabelHostname, "node1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("10"),
			corev1.ResourcePods: resource.MustParse("20"),
		}).
		Ready().
		Obj()

	existingPods := make([]*corev1.Pod, 10)
	for i := range 10 {
		existingPods[i] = testingpod.MakePod(fmt.Sprintf("victim-%d-pod", i), ns).
			UID(fmt.Sprintf("victim-%d-uid", i)).
			Annotation(kueue.WorkloadAnnotation, fmt.Sprintf("victim-%d", i)).
			NodeName("node1").
			StatusPhase(corev1.PodRunning).
			Request(corev1.ResourceCPU, "1").
			Obj()
	}

	scrambledIndices := []int{5, 6, 7, 8, 9, 0, 1, 2, 3, 4}
	candidates := make([]workload.Reference, len(scrambledIndices))
	for i, idx := range scrambledIndices {
		candidates[i] = workload.NewReference(ns, fmt.Sprintf("victim-%d", idx))
	}

	pg := utiltesting.MakePodGroup("pg", ns).GangMinCount(1).Obj()

	for k := 1; k <= 9; k++ {
		t.Run(fmt.Sprintf("K=%d", k), func(t *testing.T) {
			sim := newTestSimulatorWithPodGroups(ctx, t, []*corev1.Node{node}, existingPods, []*schedulingv1beta1.PodGroup{pg})

			incomingPod := testingpod.MakePod("p", ns).
				UID("p-uid").
				SchedulingGroup("pg").
				Request(corev1.ResourceCPU, strconv.Itoa(k)).
				Obj()

			got := sim.ScheduleWorkload(ctx, []*corev1.Pod{incomingPod},
				simulator.WithPreemptionCandidates(slices.Values(candidates)),
			)

			wantPlacements := simulator.PodPlacements{
				client.ObjectKey{Namespace: ns, Name: "p"}: {Node: "node1"},
			}
			wantPreempted := candidates[:k]

			if diff := cmp.Diff(wantPlacements, got.PodPlacements, cmpErrorMessage); diff != "" {
				t.Errorf("unexpected placements (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(wantPreempted, got.PreemptionVictims); diff != "" {
				t.Errorf("unexpected preemption victims (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestWASLoggerName(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.GenericWorkload, true)
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)

	nodes := []*corev1.Node{
		testingnode.MakeNode("node1").
			Label(corev1.LabelHostname, "node1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("4"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	newObservedContext := func(t *testing.T, parent context.Context, baseName string) (context.Context, *observer.ObservedLogs) {
		t.Helper()
		level := zapcore.Level(-5)
		logsObserver, observedLogs := observer.New(level)
		logger := crzap.New(
			crzap.WriteTo(io.Discard),
			crzap.Level(level),
			func(o *crzap.Options) {
				o.ZapOpts = append(o.ZapOpts, zaplog.WrapCore(func(zapcore.Core) zapcore.Core {
					return logsObserver
				}))
			},
		)
		if baseName != "" {
			logger = logger.WithName(baseName)
		}
		return ctrl.LoggerInto(parent, logger), observedLogs
	}

	assertWASLogger := func(t *testing.T, observed *observer.ObservedLogs, wantPrefix string) {
		t.Helper()
		entries := observed.All()
		if len(entries) == 0 {
			t.Fatal("expected captured logs from sched-lib, got none")
		}
		for _, entry := range entries {
			if entry.LoggerName != wantPrefix && !strings.HasPrefix(entry.LoggerName, wantPrefix+".") {
				t.Errorf("expected logger name with prefix %q, got %q (msg: %s)", wantPrefix, entry.LoggerName, entry.Message)
			}
			if entry.LoggerName == wantPrefix+".was" || strings.HasPrefix(entry.LoggerName, wantPrefix+".was.") {
				t.Errorf("unexpected double-nested was logger %q (msg: %s)", entry.LoggerName, entry.Message)
			}
		}
	}

	discardCtx := klog.NewContext(t.Context(), logr.Discard())
	factory, err := NewWASSimulatorFactory(discardCtx, nil)
	if err != nil {
		t.Fatalf("NewWASSimulatorFactory failed: %v", err)
	}

	t.Run("NewSimulator wraps NewFrameworkMap", func(t *testing.T) {
		ctx, observed := newObservedContext(t, t.Context(), "scheduler")
		if _, err := factory.NewSimulator(ctx, nodes, &podtracker.Tracker{}); err != nil {
			t.Fatalf("NewSimulator failed: %v", err)
		}
		assertWASLogger(t, observed, "scheduler.was")
	})

	t.Run("ScheduleWorkload wraps sched-lib call", func(t *testing.T) {
		sim, err := factory.NewSimulator(discardCtx, nodes, &podtracker.Tracker{})
		if err != nil {
			t.Fatalf("NewSimulator failed: %v", err)
		}
		sim, _ = simulatortesting.WrapForTest(t, sim)
		pg := utiltesting.MakePodGroup("pg", "default").GangMinCount(1).Obj()
		if err := sim.AddPodGroup(discardCtx, pg); err != nil {
			t.Fatalf("AddPodGroup failed: %v", err)
		}
		pod := testingpod.MakePod("p1", "default").UID("p1-uid").Request(corev1.ResourceCPU, "1").Obj()
		pod.Spec.SchedulingGroup = &corev1.PodSchedulingGroup{PodGroupName: new("pg")}

		ctx, observed := newObservedContext(t, discardCtx, "scheduler")
		res := sim.ScheduleWorkload(ctx, []*corev1.Pod{pod})
		if res.Error != nil {
			t.Fatalf("ScheduleWorkload failed: %v", res.Error)
		}
		want := simulator.PodPlacements{client.ObjectKeyFromObject(pod): {Node: "node1"}}
		if diff := cmp.Diff(want, res.PodPlacements); diff != "" {
			t.Fatalf("unexpected placements (-want +got):\n%s", diff)
		}
		assertWASLogger(t, observed, "scheduler.was")
	})
}

func TestNewWASSimulatorFactory_NilFactoryOnError(t *testing.T) {
	ctx := klog.NewContext(t.Context(), logr.Discard())
	factory, err := NewWASSimulatorFactory(ctx, &rest.Config{Host: "["})
	if _, ok := errors.AsType[*url.Error](err); !ok {
		t.Fatalf("NewWASSimulatorFactory() error = %v, want *url.Error", err)
	}
	if factory != nil {
		t.Fatalf("NewWASSimulatorFactory returned a non-nil factory on error: %v", factory)
	}
}

func TestWASSimulatorFactory_VirtualPodsCaching(t *testing.T) {
	ctx := klog.NewContext(t.Context(), logr.Discard())
	factory, err := newWASSimulatorFactory(ctx, nil, newWASSchedulerConfig())
	if err != nil {
		t.Fatalf("newWASSimulatorFactory failed: %v", err)
	}

	podTracker := &podtracker.Tracker{}
	node := testingnode.MakeNode("node1").Label(corev1.LabelHostname, "node1").Obj()

	wl := utiltestingapi.MakeWorkload("wl1", "default").
		UID("wl1-uid").
		PodSets(kueue.PodSet{
			Name:  "main",
			Count: 1,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "c",
					}},
				},
			},
		}).
		Admission(
			utiltestingapi.MakeAdmission("cq").
				PodSets(kueue.PodSetAssignment{
					Name:  "main",
					Count: new(int32(1)),
					TopologyAssignment: utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node1"}, 1).Obj()).
						Obj(),
				}).
				Obj(),
		).
		Obj()
	wl.Generation = 1
	wl.ResourceVersion = "100"

	// Stores virtual pods
	if _, err := factory.NewSimulator(ctx, []*corev1.Node{node}, podTracker, simulator.WithAssumedWorkloads([]*kueue.Workload{wl})); err != nil {
		t.Fatalf("First NewSimulator failed: %v", err)
	}

	cached1, ok1 := factory.virtualPods.get(wl.UID)
	if !ok1 || len(cached1.pods) != 1 {
		t.Fatalf("expected workload to be cached with 1 pod, got ok=%v, pods=%d", ok1, len(cached1.pods))
	}
	podPtr1 := cached1.Pods()[0]

	// Reuses virtual pods
	if _, err := factory.NewSimulator(ctx, []*corev1.Node{node}, podTracker, simulator.WithAssumedWorkloads([]*kueue.Workload{wl})); err != nil {
		t.Fatalf("Second NewSimulator failed: %v", err)
	}

	cached2, _ := factory.virtualPods.get(wl.UID)
	if len(cached2.Pods()) != 1 || cached2.Pods()[0] != podPtr1 {
		t.Errorf("expected cached virtual pod pointer to be reused across cycles")
	}

	// Regenerates pods on update
	wlUpdated := wl.DeepCopy()
	wlUpdated.ResourceVersion = "101"
	if _, err := factory.NewSimulator(ctx, []*corev1.Node{node}, podTracker, simulator.WithAssumedWorkloads([]*kueue.Workload{wlUpdated})); err != nil {
		t.Fatalf("Third NewSimulator failed: %v", err)
	}

	cached3, _ := factory.virtualPods.get(wl.UID)
	if len(cached3.Pods()) != 1 || cached3.Pods()[0] == podPtr1 {
		t.Errorf("expected virtual pods to be regenerated after resourceVersion change")
	}

	// Regenerates pods when admission changes with new ResourceVersion
	wlNode2 := wl.DeepCopy()
	wlNode2.ResourceVersion = "102"
	wlNode2.Status.Admission.PodSetAssignments[0].TopologyAssignment = utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
		Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node2"}, 1).Obj()).
		Obj()
	if _, err := factory.NewSimulator(ctx, []*corev1.Node{node}, podTracker, simulator.WithAssumedWorkloads([]*kueue.Workload{wlNode2})); err != nil {
		t.Fatalf("NewSimulator failed on admission change: %v", err)
	}
	cachedNode2, _ := factory.virtualPods.get(wl.UID)
	if len(cachedNode2.Pods()) != 1 || cachedNode2.Pods()[0].Spec.NodeName != "node2" {
		t.Errorf("expected virtual pods to update node assignment on admission change")
	}

	// Does not cache nil pods for non-TAS workloads
	wlNoTAS := utiltestingapi.MakeWorkload("wl-notas", "default").UID("wl-notas-uid").Obj()
	wlNoTAS.Generation = 1
	wlNoTAS.ResourceVersion = "200"
	if _, err := factory.NewSimulator(ctx, []*corev1.Node{node}, podTracker, simulator.WithAssumedWorkloads([]*kueue.Workload{wl, wlNoTAS})); err != nil {
		t.Fatalf("NewSimulator with non-TAS workload failed: %v", err)
	}
	_, okNil := factory.virtualPods.get(wlNoTAS.UID)
	if okNil {
		t.Fatalf("expected nil pods not to be cached")
	}

	// Invalidates cached virtual pods when workload rolls back to nil TopologyAssignment
	wl.ResourceVersion = "3"
	wl.Status.Admission.PodSetAssignments[0].TopologyAssignment = nil
	if _, err := factory.NewSimulator(ctx, []*corev1.Node{node}, podTracker, simulator.WithAssumedWorkloads([]*kueue.Workload{wl})); err != nil {
		t.Fatalf("NewSimulator after rollback failed: %v", err)
	}
	_, okRollback := factory.virtualPods.get(wl.UID)
	if okRollback {
		t.Fatalf("expected cached virtual pods to be deleted when VirtualPodsForWorkload returns nil")
	}

	// Removes unassumed workloads
	if _, err := factory.NewSimulator(ctx, []*corev1.Node{node}, podTracker); err != nil {
		t.Fatalf("Fourth NewSimulator failed: %v", err)
	}

	cacheLen := factory.virtualPods.len()
	if cacheLen != 0 {
		t.Errorf("expected virtualPods to be pruned to 0, got %d", cacheLen)
	}
}

func TestScheduleWorkload_SharedPodSetGroupPodGroup(t *testing.T) {
	featuregatetesting.SetFeatureGatesDuringTest(t, utilfeature.DefaultFeatureGate, featuregatetesting.FeatureOverrides{
		kubefeatures.GenericWorkload:                 true,
		kubefeatures.TopologyAwareWorkloadScheduling: true,
	})
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)

	const (
		ns            = "default"
		blockLabel    = "cloud.com/block"
		podIndexLabel = "batch.kubernetes.io/job-completion-index"
	)

	ctx := klog.NewContext(t.Context(), logr.Discard())
	baseNode := testingnode.MakeNode("").
		StatusAllocatable(corev1.ResourceList{corev1.ResourcePods: resource.MustParse("10")}).
		Ready()
	blockA := baseNode.Clone().
		Label(blockLabel, "block-a").
		StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")})
	blockB := baseNode.Clone().
		Label(blockLabel, "block-b").
		StatusAllocatable(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")})
	// block-a only has 2 nodes with 2 CPU each (cannot fit 3 pods), while block-b has 3 nodes with 4 CPU each
	nodes := []*corev1.Node{
		blockA.Clone().Name("a-0").Label(corev1.LabelHostname, "a-0").Obj(),
		blockA.Clone().Name("a-1").Label(corev1.LabelHostname, "a-1").Obj(),
		blockB.Clone().Name("b-0").Label(corev1.LabelHostname, "b-0").Obj(),
		blockB.Clone().Name("b-1").Label(corev1.LabelHostname, "b-1").Obj(),
		blockB.Clone().Name("b-2").Label(corev1.LabelHostname, "b-2").Obj(),
	}

	sim := newTestSimulatorWithPodGroups(ctx, t, nodes, nil, nil)

	wl := utiltestingapi.MakeWorkload("wl-group", ns).
		UID("wl-group-uid").
		PodSets(
			*utiltestingapi.MakePodSet("leader", 1).
				Request(corev1.ResourceCPU, "2").
				RequiredTopologyRequest(blockLabel).
				PodIndexLabel(new(podIndexLabel)).
				PodSetGroup("group-a").
				Obj(),
			*utiltestingapi.MakePodSet("worker", 2).
				Request(corev1.ResourceCPU, "2").
				RequiredTopologyRequest(blockLabel).
				PodIndexLabel(new(podIndexLabel)).
				PodSetGroup("group-a").
				Obj(),
		).
		Obj()

	vpgs, err := BuildVirtualPodGroups(wl)
	if err != nil {
		t.Fatalf("BuildVirtualPodGroups failed: %v", err)
	}
	if len(vpgs.CompositePodGroups) != 0 {
		t.Fatalf("expected 0 CompositePodGroups, got %d", len(vpgs.CompositePodGroups))
	}
	if len(vpgs.PodGroups) != 1 {
		t.Fatalf("expected 1 shared PodGroup, got %d", len(vpgs.PodGroups))
	}
	if err := sim.AddPodGroup(ctx, vpgs.PodGroups[0]); err != nil {
		t.Fatalf("AddPodGroup failed: %v", err)
	}

	var pods []*corev1.Pod
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		psPods, err := CandidateVirtualPodsForPodSet(wl, ps, ps.Count, CandidatePodOptions{
			LeafPGForPod: func(replicaIdx int) string {
				return vpgs.LeafPGForPod(ps.Name, replicaIdx)
			},
			PodIndexOffset: vpgs.PodIndexOffset(ps.Name),
		})
		if err != nil {
			t.Fatalf("CandidateVirtualPodsForPodSet(%s) failed: %v", ps.Name, err)
		}
		pods = append(pods, psPods.Pods()...)
	}

	wantIndexes := []string{"0", "1", "2"}
	for i, pod := range pods {
		if got := pod.Labels[podIndexLabel]; got != wantIndexes[i] {
			t.Errorf("pod[%d].Labels[%q] = %q, want %q", i, podIndexLabel, got, wantIndexes[i])
		}
	}

	res := sim.ScheduleWorkload(ctx, pods)
	if res.Error != nil {
		t.Fatalf("ScheduleWorkload failed: %v", res.Error)
	}
	for _, pod := range pods {
		pl := res.PodPlacements[client.ObjectKeyFromObject(pod)]
		if pl == nil || !pl.IsSuccess() {
			t.Fatalf("pod %s was not placed: %+v", pod.Name, pl)
		}
		if !strings.HasPrefix(string(pl.Node), "b-") {
			t.Errorf("expected pod %s in block-b, got node %q", pod.Name, pl.Node)
		}
	}
}
