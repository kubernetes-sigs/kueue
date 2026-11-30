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

	"github.com/go-logr/logr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/classical"
	"sigs.k8s.io/kueue/pkg/util/priority"
	"sigs.k8s.io/kueue/pkg/workload"
	workloadevict "sigs.k8s.io/kueue/pkg/workload/evict"
)

// pdbAwareIterator reorders the candidates of a classical candidate iterator
// so that, within a run of candidates that tie on the preemption reason, on
// being evicted already, on being in the preemptor's ClusterQueue, on
// LocalQueue usage and on priority, those whose PodDisruptionBudgets still
// allow the disruption come first (KEP-5273). The others are set aside and
// returned, in their original order, when the run ends. A candidate never
// moves to another run, so a lower priority is always used up before a higher
// one, as without this iterator.
type pdbAwareIterator struct {
	ctx         context.Context
	log         logr.Logger
	inner       classical.CandidateIterator
	budgets     *pdbBudgets
	preemptorCQ kueue.ClusterQueueReference

	// run is the key of the current run; inRun is false before the first candidate.
	run   candidateRunKey
	inRun bool
	// setAside are the over-budget candidates of the current run.
	setAside []pdbCandidate
	// releasing is true while setAside is being returned, at the end of a run.
	releasing bool
	// next is the first candidate of the next run, read from inner before the
	// current run's set-aside candidates were returned.
	next *pdbCandidate
}

type pdbCandidate struct {
	wl     *workload.Info
	reason string
}

type candidateRunKey struct {
	reason         string
	evicted        bool
	samePreemptor  bool
	hasLQUsage     bool
	lqUsage        float64
	effectivePrior int64
}

var _ candidateIterator = (*pdbAwareIterator)(nil)

func newPDBAwareIterator(ctx context.Context, log logr.Logger, inner classical.CandidateIterator, budgets *pdbBudgets, preemptorCQ kueue.ClusterQueueReference) *pdbAwareIterator {
	return &pdbAwareIterator{ctx: ctx, log: log, inner: inner, budgets: budgets, preemptorCQ: preemptorCQ}
}

func (it *pdbAwareIterator) Reset() {
	it.inner.Reset()
	it.budgets.reset()
	it.inRun = false
	it.setAside = it.setAside[:0]
	it.releasing = false
	it.next = nil
}

func (it *pdbAwareIterator) Next(borrow bool) (*workload.Info, string) {
	for {
		if it.releasing {
			if len(it.setAside) > 0 {
				candidate := it.setAside[0]
				it.setAside = it.setAside[1:]
				if !it.inner.StillEligible(candidate.wl) {
					continue
				}
				it.budgets.consume(it.ctx, candidate.wl)
				return candidate.wl, candidate.reason
			}
			it.releasing = false
		}

		candidate := it.next
		it.next = nil
		if candidate == nil {
			wl, reason := it.inner.Next(borrow)
			if wl == nil {
				if len(it.setAside) > 0 {
					it.releasing = true
					continue
				}
				return nil, ""
			}
			candidate = &pdbCandidate{wl: wl, reason: reason}
		}

		key := it.runKey(candidate)
		if it.inRun && key != it.run && len(it.setAside) > 0 {
			it.next = candidate
			it.releasing = true
			continue
		}
		it.run, it.inRun = key, true

		if workloadevict.IsEvicted(candidate.wl.Obj) || it.budgets.withinBudget(it.ctx, candidate.wl) {
			it.budgets.consume(it.ctx, candidate.wl)
			return candidate.wl, candidate.reason
		}
		it.setAside = append(it.setAside, *candidate)
	}
}

func (it *pdbAwareIterator) runKey(candidate *pdbCandidate) candidateRunKey {
	key := candidateRunKey{
		reason:         candidate.reason,
		evicted:        workloadevict.IsEvicted(candidate.wl.Obj),
		samePreemptor:  candidate.wl.ClusterQueue == it.preemptorCQ,
		effectivePrior: priority.EffectivePriority(it.log, candidate.wl.Obj),
	}
	if usage := candidate.wl.LocalQueueFSUsage; usage != nil {
		key.hasLQUsage, key.lqUsage = true, *usage
	}
	return key
}
