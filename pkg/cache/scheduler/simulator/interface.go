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

package simulator

import (
	"context"
	"iter"

	corev1 "k8s.io/api/core/v1"
	schedulingv1alpha3 "k8s.io/api/scheduling/v1alpha3"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/workload"
)

// SimulatorOptions holds configuration options for simulator construction.
type SimulatorOptions struct {
	// AssumedWorkloads specifies assumed Workloads for virtual Pod generation and deduplication.
	AssumedWorkloads []*kueue.Workload
	// ConfigureShallow requests a shallow-integration SchedulerSimulator from ClusterState.NewSimulators.
	ConfigureShallow bool
	// ConfigureDeep requests a deep-integration SchedulerSimulator from ClusterState.NewSimulators.
	ConfigureDeep bool
}

// Option configures SimulatorOptions.
type Option func(*SimulatorOptions)

// WithAssumedWorkloads configures the assumed Workloads for virtual Pod generation and deduplication.
func WithAssumedWorkloads(wls []*kueue.Workload) Option {
	return func(o *SimulatorOptions) {
		o.AssumedWorkloads = wls
	}
}

// WithShallow requests a shallow-integration SchedulerSimulator from ClusterState.NewSimulators.
func WithShallow() Option {
	return func(o *SimulatorOptions) {
		o.ConfigureShallow = true
	}
}

// WithDeep requests a deep-integration SchedulerSimulator from ClusterState.NewSimulators.
func WithDeep() Option {
	return func(o *SimulatorOptions) {
		o.ConfigureDeep = true
	}
}

// BuildOptions applies the given options and returns the resulting SimulatorOptions.
func BuildOptions(options ...Option) *SimulatorOptions {
	opts := &SimulatorOptions{}
	for _, opt := range options {
		if opt != nil {
			opt(opts)
		}
	}
	return opts
}

// Factory allows building instances of SchedulerSimulator
// based on a snapshot of its internal state.
// This interface is purposed to control Kueue-WAS integration.
type Factory interface {
	NewSimulator(ctx context.Context, nodes []*corev1.Node, pods *podtracker.Tracker, options ...Option) (SchedulerSimulator, error)
}

// Simulators holds the per-cycle SchedulerSimulator instances built from a
// single consistent snapshot of ClusterState. Either field is nil if that
// integration mode was not requested or is disabled.
// Shallow and Deep may be used sequentially within the same scheduling cycle,
// but are not safe for concurrent use across goroutines.
type Simulators struct {
	Shallow SchedulerSimulator
	Deep    SchedulerSimulator
}

// ClusterState allows tracking the state of the cluster and
// creating SchedulerSimulator instances based on said state,
// snapshotted at the time of calling NewSimulators.
type ClusterState interface {
	// NewSimulators builds Shallow and/or Deep SchedulerSimulator instances
	// from a single consistent snapshot of the currently recorded cluster state.
	// Subsequent calls sync the snapshots to the latest state; simulators returned
	// reuse updated instances of snaphots.
	NewSimulators(ctx context.Context, options ...Option) (Simulators, error)

	// SyncPods updates the state of the provided Pods.
	// New Pods are added to the state cache,
	// while Pods that match an existing Pod reference are updated.
	// Callers must pass non-nil Pods with unique UIDs and must not mutate them after syncing.
	// Unbound (empty Spec.NodeName) and terminated Pods are skipped; callers must use
	// DeletePods to remove previously tracked Pods.
	SyncPods(ctx context.Context, pods ...*corev1.Pod) error
	// DeletePods removes all matching Pods from the state cache.
	DeletePods(ctx context.Context, podKeys ...client.ObjectKey) error

	// SyncNodes updates the state of the provided Nodes.
	// New Nodes are added to the state cache,
	// while Nodes that match an existing Node reference are updated.
	// Callers must pass non-nil Nodes with non-empty Names and must not mutate them after syncing.
	SyncNodes(ctx context.Context, nodes ...*corev1.Node) error
	// DeleteNodes removes all matching Nodes from the state cache.
	DeleteNodes(ctx context.Context, nodeNames ...string) error
}

// SchedulerSimulator allows running simulations on a snapshotted cluster state.
// This interface is purposed to control Kueue-WAS integration.
type SchedulerSimulator interface {
	NodeFeasibilityEvaluator

	// Simulate executes the provided function.
	// After the simulation ends, any changes made to the snapshot state
	// via its built-in methods will be reverted.
	Simulate(ctx context.Context, fn func()) error
	// PreemptWorkload preempts the given workload, returning a function that reverts the preemption.
	// When run inside Simulate, any changes made by the method or the returned revert function
	// will be reverted regardless of their outcome (error vs success).
	PreemptWorkload(ctx context.Context, wlKey workload.Reference) (revert func() error, err error)
	// PreemptPods temporarily removes individual bound Pods, returning a function that reverts
	// the removal. It is used by residual-TAS capacity probes; removing an entire Workload
	// could release unrelated Pods and produce a false fit. A nil revert means that nothing
	// changed.
	PreemptPods(ctx context.Context, pods []PodRef) (revert func() error, err error)
	// ScheduleWorkload simulates how the given workload,
	// represented by the list of its pods, would be scheduled.
	// Returns:
	// - the mapping of input pods to their placements
	//   (including failed placements), OR
	// - an error and an empty placements mapping, if the call fails completely.
	ScheduleWorkload(ctx context.Context, workloadPods []*corev1.Pod, opts ...ScheduleOption) SchedulingResult
	// AddPodGroup adds a PodGroup to the snapshot
	AddPodGroup(ctx context.Context, pg *schedulingv1beta1.PodGroup) error
	// RemovePodGroup removes a PodGroup from the snapshot
	RemovePodGroup(ctx context.Context, pg *schedulingv1beta1.PodGroup) error
	// AddCompositePodGroup adds a CompositePodGroup to the snapshot
	AddCompositePodGroup(ctx context.Context, cpg *schedulingv1alpha3.CompositePodGroup) error
	// RemoveCompositePodGroup removes a CompositePodGroup from the snapshot
	RemoveCompositePodGroup(ctx context.Context, cpg *schedulingv1alpha3.CompositePodGroup) error
}

// NodeFeasibilityEvaluator implements the FindFeasibleNodes method,
// allowing the evaluation of scheduling candidates based on Pod requirements.
type NodeFeasibilityEvaluator interface {
	// FindFeasibleNodes returns all candidates that can be scheduled
	// with the given requirements, based on the current state of the snapshot.
	FindFeasibleNodes(ctx context.Context, candidates iter.Seq[Candidate], requirements *PodRequirements, stats *NodeExclusionStats) ([]MatchedCandidate, error)
}

// PodRef includes the UID so a same-name Pod replacement cannot be mistaken
// for the residual Pod whose capacity is being probed.
type PodRef struct {
	Key client.ObjectKey
	UID types.UID
}

func AsCandidates[C Candidate](seq iter.Seq[C]) iter.Seq[Candidate] {
	return func(yield func(Candidate) bool) {
		for candidate := range seq {
			if !yield(candidate) {
				return
			}
		}
	}
}
