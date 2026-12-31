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
	"maps"
	"slices"
	"sort"

	"k8s.io/apimachinery/pkg/util/sets"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/parallelize"
	"sigs.k8s.io/kueue/pkg/workload"
)

type CandidateOrderComparator func(a, b *workload.Info) int

// CandidateOrderCache memoizes per snapshot cycle for ClusterQueue that queue's
// workloads sorted by the preemption CandidatesOrdering. One entry is reused
// across preemptors: the ordering's preemptor-dependent inputs are equal for any
// two workloads of the same CQ, so they do not affect the intra-CQ order.
type CandidateOrderCache struct {
	entries map[kueue.ClusterQueueReference]*candidateOrderEntry
}

// PhaseCandidates holds the candidates of a preemption phase in the cached
// order, with the length of their evicted prefix.
type PhaseCandidates struct {
	Workloads    []*workload.Info
	EvictedCount int
}

type candidateOrderEntry struct {
	// workloadKeys contains the workload membership used to build the entry.
	workloadKeys sets.Set[workload.Reference]
	// eviction holds the CQ's workloads ordered by the comparator, with the
	// length of their evicted prefix.
	eviction PhaseCandidates
	// inProgress holds the candidates of eviction whose eviction or partial
	// preemption is already in progress.
	inProgress PhaseCandidates
	// shrink holds the candidates of eviction that the shrink pass may take
	// from, which include the in-progress candidates.
	shrink PhaseCandidates
}

func newCandidateOrderCache() *CandidateOrderCache {
	return &CandidateOrderCache{
		entries: make(map[kueue.ClusterQueueReference]*candidateOrderEntry),
	}
}

// Get returns the CQ's cached candidates of the eviction phase and of the
// phases of the shrink pass, in that order. It builds the entry on first use
// and reuses it while the current workloads are covered by the cached ordering.
func (c *CandidateOrderCache) Get(cq *ClusterQueueSnapshot, cmp CandidateOrderComparator) (eviction, inProgress, shrink PhaseCandidates) {
	e, ok := c.entries[cq.Name]
	if !ok || !matches(e, cq) {
		e = buildCandidateOrderEntry(cq, cmp)
		c.entries[cq.Name] = e
	}
	return e.eviction, e.inProgress, e.shrink
}

// Warm builds the entries for the given ClusterQueues concurrently.
func (c *CandidateOrderCache) Warm(ctx context.Context, cqs []*ClusterQueueSnapshot, cmp CandidateOrderComparator) {
	var cqsToBuild []*ClusterQueueSnapshot
	for _, cq := range cqs {
		if e, ok := c.entries[cq.Name]; ok && matches(e, cq) {
			continue
		}
		cqsToBuild = append(cqsToBuild, cq)
	}
	if len(cqsToBuild) == 0 {
		return
	}
	entries := make([]*candidateOrderEntry, len(cqsToBuild))
	_ = parallelize.Until(ctx, len(cqsToBuild), func(j int) error {
		entries[j] = buildCandidateOrderEntry(cqsToBuild[j], cmp)
		return nil
	})
	for j, cq := range cqsToBuild {
		// Cancellation can leave entries unbuilt; Get can populate them on demand.
		if entries[j] != nil {
			c.entries[cq.Name] = entries[j]
		}
	}
}

func buildCandidateOrderEntry(cq *ClusterQueueSnapshot, cmp CandidateOrderComparator) *candidateOrderEntry {
	eviction := PhaseCandidates{
		Workloads: slices.AppendSeq(make([]*workload.Info, 0, len(cq.Workloads)), maps.Values(cq.Workloads)),
	}
	slices.SortFunc(eviction.Workloads, cmp)
	eviction.EvictedCount = evictedPrefixLen(eviction.Workloads)
	entry := &candidateOrderEntry{
		workloadKeys: sets.KeySet(cq.Workloads),
		eviction:     eviction,
	}
	// Without partial preemption no phase is walked, so no phase is built.
	if features.Enabled(features.PartialPreemption) {
		for _, wl := range eviction.Workloads {
			if workload.IsPreemptionInProgress(wl.Obj) {
				entry.inProgress.Workloads = append(entry.inProgress.Workloads, wl)
				entry.shrink.Workloads = append(entry.shrink.Workloads, wl)
			} else if _, ok := workload.PartialPreemptionPodSet(wl.Obj, wl.TotalRequests); ok {
				entry.shrink.Workloads = append(entry.shrink.Workloads, wl)
			}
		}
		entry.inProgress.EvictedCount = evictedPrefixLen(entry.inProgress.Workloads)
		entry.shrink.EvictedCount = evictedPrefixLen(entry.shrink.Workloads)
	}
	return entry
}

func evictedPrefixLen(sortedWorkloads []*workload.Info) int {
	// sortedWorkloads must place evicted workloads before non-evicted workloads,
	// so the evicted workloads form a prefix searched by sort.Search.
	return sort.Search(len(sortedWorkloads), func(i int) bool {
		return !workload.IsEvicted(sortedWorkloads[i].Obj)
	})
}

func matches(e *candidateOrderEntry, cq *ClusterQueueSnapshot) bool {
	// Within one scheduling cycle, scheduler mutations only remove and restore
	// existing Snapshot workloads; they don't replace values or add new keys.
	// A current subset can therefore reuse the ordering of the original set.
	if len(cq.Workloads) > len(e.workloadKeys) {
		return false
	}
	for key := range cq.Workloads {
		if !e.workloadKeys.Has(key) {
			return false
		}
	}
	return true
}
