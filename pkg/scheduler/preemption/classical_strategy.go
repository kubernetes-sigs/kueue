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

package preemption

import (
	"context"
	"iter"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/classical"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	"sigs.k8s.io/kueue/pkg/workload"
)

// classicalPreemptionStrategy implements a heuristic to find a minimal set of Workloads
// to preempt.
// The heuristic first removes candidates, in the input order, while their
// ClusterQueues are still borrowing resources and while the incoming Workload
// doesn't fit in the quota.
func classicalPreemptionStrategy(ctx context.Context, preemptor *Preemptor, preemptionCtx *preemptionCtx) iter.Seq[PreemptionStrategy] {
	log := log.FromContext(ctx)
	hierarchicalReclaimCtx := &classical.HierarchicalPreemptionCtx{
		Log:               log,
		Wl:                preemptionCtx.preemptor.Obj,
		Cq:                preemptionCtx.preemptorCQ,
		FrsNeedPreemption: preemptionCtx.frsNeedPreemption,
		Requests:          preemptionCtx.workloadUsage.Quota.Assigned,
		WorkloadOrdering:  preemptor.workloadOrdering,
	}
	candidatesGenerator := classical.NewCandidateIterator(
		ctx,
		hierarchicalReclaimCtx,
		preemptor.enabledAfs,
		preemptionCtx.frsNeedPreemption,
		preemptionCtx.snapshot,
		preemptor.clock,
		policy.CandidatesOrdering,
	)
	var attemptPossibleOpts []preemptionAttemptOpts
	borrowWithinCohortForbidden, _ := classical.IsBorrowingWithinCohortForbidden(preemptionCtx.preemptorCQ)
	// We have three types of candidates:
	// 1. Hierarchy candidates. Candidates over which the incoming workload has a
	//    hierarchical advantage (it is closer to the quota used by the candidate).
	//    We can preempt such candidates regardless of their priority.
	// 2. Priority candidates. Candidates over which there is no hierarchical advantage
	//    but the possibility to preempt is determined based on priorities.
	//    We respect the BorrowWithinCohort configuration only for these candidates.
	// 3. Same queue candidates.
	// We can only preempt a priority candidate with priority > MaxPriorityThreshold
	// if the target CQ is not borrowing (by the definition of the MaxPriorityThreshold).
	// We sometimes need to consider both options allowBorrowing = true and false
	// (because with false we have more candidates but cannot use borrowing).
	// The order in which the options are considered is arbitrary and the condition
	// in which we try allowBorrowing=false before true is to keep compatibility with
	// previous versions.
	switch {
	case candidatesGenerator.NoCandidateFromOtherQueues():
		attemptPossibleOpts = []preemptionAttemptOpts{{true}}
	case borrowWithinCohortForbidden && candidatesGenerator.NoCandidateForHierarchicalReclaim() &&
		queueUnderNominalInResourcesNeedingPreemption(preemptionCtx):
		attemptPossibleOpts = []preemptionAttemptOpts{{false}, {true}}
	default:
		// Even at nominal quota, same-queue preemption can make room to reclaim without borrowing.
		attemptPossibleOpts = []preemptionAttemptOpts{{true}, {false}}
	}

	priorityOrder := features.Enabled(features.PartialPreemption) && features.Enabled(features.PartialPreemptionPriorityOrder)
	return func(yieldStrategy func(PreemptionStrategy) bool) {
		for _, opts := range attemptPossibleOpts {
			allowBorrowing := opts.borrowing
			candidateIter := func(yieldCandidate func(*Target) bool) {
				cont := iterateOverCandidates(ctx, preemptionCtx, candidatesGenerator, allowBorrowing, yieldCandidate)
				if cont && features.Enabled(features.ConfigurablePreemptions) {
					configurableCandidates(preemptionCtx, allowBorrowing)(yieldCandidate)
				}
			}
			var strategyOpts []strategyOption
			if priorityOrder {
				strategyOpts = append(strategyOpts, withBands(classicalBands(preemptionCtx, candidatesGenerator, allowBorrowing)))
			}
			if !yieldStrategy(newPreemptionStrategy(candidateIter, allowBorrowing, preemptionCtx, strategyOpts...)) {
				return
			}
		}
	}
}

func iterateOverCandidates(
	ctx context.Context,
	preemptionCtx *preemptionCtx,
	iterator classical.CandidateIterator,
	allowBorrowing bool,
	yield func(*Target) bool,
) (cont bool) {
	yield = policy.YieldFromSnapshot(preemptionCtx.snapshot, yield)
	iterator.Reset()
	for candidateWl, reason := iterator.Next(allowBorrowing); candidateWl != nil; candidateWl, reason = iterator.Next(allowBorrowing) {
		if !yield(classicalTarget(preemptionCtx, candidateWl, reason)) {
			return
		}
	}
	return true
}

// classicalBands returns the bands of the classical candidates, wrapped as
// targets, and the band of the PreemptionConfig candidates last.
func classicalBands(preemptionCtx *preemptionCtx, iterator classical.CandidateIterator, allowBorrowing bool) iter.Seq[iter.Seq[*Target]] {
	return func(yield func(iter.Seq[*Target]) bool) {
		for band := range iterator.Bands(allowBorrowing) {
			if !yield(classicalTargets(preemptionCtx, band.Candidates)) {
				return
			}
		}
		if features.Enabled(features.ConfigurablePreemptions) && preemptionCtx.configurableEvaluator.HasRules() {
			// Victims selected by PreemptionConfig rules are evicted whole, so
			// they form a trailing band.
			yield(configurableCandidates(preemptionCtx, allowBorrowing))
		}
	}
}

// configurableCandidates yields the victims that the PreemptionConfig rules
// select in the snapshot right now, removing each of them from it. It yields
// them again at each walk, which is safe: the evaluator only returns candidates
// still in the snapshot, and charges its limits afresh at each call.
func configurableCandidates(preemptionCtx *preemptionCtx, allowBorrowing bool) iter.Seq[*Target] {
	return func(yield func(*Target) bool) {
		preemptionCtx.configurableEvaluator.FindCandidates(
			preemptionCtx.snapshot,
			preemptionCtx.frsNeedPreemption,
			func() bool { return workloadQuotaFits(preemptionCtx, allowBorrowing) },
			yield,
		)
	}
}

// classicalTargets maps classical candidates to targets, removing each candidate
// from the snapshot as it is yielded.
func classicalTargets(preemptionCtx *preemptionCtx, candidates iter.Seq2[*workload.Info, string]) iter.Seq[*Target] {
	return func(yield func(*Target) bool) {
		yield = policy.YieldFromSnapshot(preemptionCtx.snapshot, yield)
		for candidateWl, reason := range candidates {
			if !yield(classicalTarget(preemptionCtx, candidateWl, reason)) {
				return
			}
		}
	}
}

func classicalTarget(preemptionCtx *preemptionCtx, candidateWl *workload.Info, reason string) *Target {
	return &Target{
		WorkloadInfo: candidateWl,
		Reason:       reason,
		WorkloadCq:   preemptionCtx.snapshot.ClusterQueue(candidateWl.ClusterQueue),
	}
}
