// Copyright The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package preemption provides workload preemption types and simulation adapters
// that bridge the library's PreemptionVictim and PreemptionFilter interfaces to
// the scheduler framework's PreemptionManager and ReprieveFilter interfaces.
package preemption

import (
	"iter"

	v1 "k8s.io/api/core/v1"
)

// PreemptionVictim is an atomic unit of preemption, which can contain 0 or more pods.
type PreemptionVictim interface {
	// Pods can contain 0 or more pods.
	// A victim with 0 pods represents a preemptible unit with no scheduled pods in the
	// cluster snapshot (for example, a pending workload holding external quota tracked
	// by [PreemptionFilter]).
	// The returned pods must not overlap across victims.
	Pods() []*v1.Pod
}

// PreemptionFilter provides a fast pre-check to skip expensive scheduling evaluations
// when the current set of preempted victims is known to be insufficient.
//
// Every victim passed to [PreemptionFilter.PreemptVictim] and [PreemptionFilter.UnpreemptVictim]
// is the exact instance supplied by the caller via [WorkloadPreemptionOptions.PotentialVictims] or
// [WorkloadPreemptionOptions.CommittedVictims] (never an internal adapter or copy).
// Implementations may therefore rely on concrete type assertions and instance identity.
type PreemptionFilter interface {
	// UnpreemptVictim is called whenever a victim has been removed from the current victim set.
	UnpreemptVictim(PreemptionVictim)

	// PreemptVictim is called whenever a victim has been added to the current victim set.
	PreemptVictim(PreemptionVictim)

	// MayFit reports whether the preemptor could potentially fit given the current
	// set of preempted victims (even if empty). It is called before each scheduling
	// evaluation of the workload, including during prefix search and reprieval.
	//
	// If it returns true, the scheduler runs a scheduling evaluation for the preemptor.
	// If it returns false, the current victim set is treated as insufficient and
	// the scheduling evaluation is skipped.
	//
	// Implementations must rely only on internal state updated via
	// [PreemptionFilter.PreemptVictim] and [PreemptionFilter.UnpreemptVictim],
	// and must not read from the cluster snapshot directly.
	//
	// The result must be monotonic with respect to the victim set:
	//   - [PreemptionFilter.PreemptVictim] must never change the result from true to false.
	//   - [PreemptionFilter.UnpreemptVictim] must never change the result from false to true.
	MayFit() bool
}

// WorkloadPreemptionOptions configures victim selection and filtering for workload preemption.
//
// When a workload cannot be scheduled directly, preemption runs in two stages:
//  1. Prefix search: victims from [WorkloadPreemptionOptions.PotentialVictims] are preempted
//     in preemption preference order (most preferred for preemption first) until the workload fits.
//  2. Reprieval: victims in that prefix are tested in reverse preemption preference order
//     (least preferred for preemption first) and restored to the cluster if the workload still
//     fits without preempting them.
type WorkloadPreemptionOptions struct {
	// PotentialVictims yields candidate victims that may be preempted to make room for the
	// workload, in preemption preference order (most preferred for preemption first).
	// It is consumed during stage 1 to find the smallest prefix of victims needed for the
	// workload to fit, after which stage 2 attempts to reprieve victims from that prefix
	// in reverse preemption preference order (least preferred for preemption first).
	// Each victim must be non-nil, and any pods it contains must be non-nil and present in
	// the snapshot with Spec.NodeName set. Victims with 0 pods do not free node capacity and
	// only affect scheduling through [WorkloadPreemptionOptions.PreemptionFilter] (when
	// PreemptionFilter is nil, they are always reprieved during stage 2).
	// If nil or empty, no additional victims are considered during stage 1.
	PotentialVictims iter.Seq[PreemptionVictim]

	// CommittedVictims are victims that have already been preempted by an earlier workload
	// and whose pods (if any) have been removed from the snapshot by the caller before
	// invoking ScheduleWorkload. Each victim must be non-nil, and any pods it contains must
	// be non-nil and have Spec.NodeName set.
	// ScheduleWorkload first attempts to schedule the workload with nodes occupied by
	// CommittedVictims' pods filtered out (and CommittedVictims temporarily unpreempted in
	// PreemptionFilter, if set); if that fails, it retries across all nodes with
	// CommittedVictims active and sets WaitingForPreemption = true if the workload fits.
	// Victims with 0 pods do not occupy any nodes, so they only affect this check through
	// [WorkloadPreemptionOptions.PreemptionFilter].
	// If the caller also uses [WorkloadPreemptionOptions.PreemptionFilter], the filter
	// must initially consider CommittedVictims as preempted and allow them to be
	// temporarily unpreempted via [PreemptionFilter.UnpreemptVictim] and re-preempted via
	// [PreemptionFilter.PreemptVictim].
	CommittedVictims []PreemptionVictim

	// PreemptionFilter is an optional fast pre-check used before each scheduling
	// evaluation of the workload to skip evaluations when the current set of
	// preempted victims is known to be insufficient.
	// When the workload fits (directly or via preemption), PreemptionFilter is left
	// with [WorkloadPreemptionOptions.CommittedVictims] plus any newly selected victims
	// from [WorkloadPreemptionOptions.PotentialVictims] marked as preempted. If
	// evaluating [WorkloadPreemptionOptions.PotentialVictims] fails or an error occurs,
	// its state is indeterminate.
	// If nil, no pre-check filter is applied.
	PreemptionFilter PreemptionFilter
}
