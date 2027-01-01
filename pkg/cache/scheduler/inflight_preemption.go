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
	"maps"
	"slices"

	apimeta "k8s.io/apimachinery/pkg/api/meta"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/workload"
)

// InFlightPreemptionsExcluded tells whether the snapshot leaves the evictions
// and the partial preemptions that are already requested out of its Workloads
// and their usage. The snapshot decides it once, when it is built.
func (s *Snapshot) InFlightPreemptionsExcluded() bool {
	return s.inFlightPreemptionsExcluded
}

// excludeInFlightPreemptions takes what the evictions and the partial
// preemptions that are already requested will release out of the candidates and
// out of the usage of every quota tree, which is excluded as a whole because
// its nodes share one charged view. It leaves the snapshot as it is unless the
// feature gate is on and every ClusterQueue plans its assignments natively.
func (s *Snapshot) excludeInFlightPreemptions() {
	if !features.Enabled(features.InFlightPreemptionFit) {
		return
	}
	for _, cq := range s.ClusterQueues() {
		if cq != nil && cq.AssignmentPlanner != kueue.KueueNative {
			return
		}
	}
	s.inFlightPreemptionsExcluded = true

	trees := make(map[*CohortSnapshot][]*ClusterQueueSnapshot)
	for _, cq := range s.ClusterQueues() {
		if cq == nil {
			continue
		}
		if !cq.HasParent() {
			s.excludeInFlightPreemptionsInTree([]*ClusterQueueSnapshot{cq})
			continue
		}
		root := cq.Parent().Root()
		trees[root] = append(trees[root], cq)
	}
	for _, cqs := range trees {
		s.excludeInFlightPreemptionsInTree(cqs)
	}
}

func (s *Snapshot) excludeInFlightPreemptionsInTree(cqs []*ClusterQueueSnapshot) {
	replacements := make(map[*ClusterQueueSnapshot][]WorkloadReplacement)
	for _, cq := range cqs {
		if victims := inFlightReplacements(cq); len(victims) > 0 {
			replacements[cq] = victims
		}
	}
	if len(replacements) == 0 {
		return
	}

	nodes := treeNodes(cqs)
	before := make(map[flatResourceNode]resources.FlavorResourceQuantities, len(nodes))
	for _, node := range nodes {
		before[node] = maps.Clone(node.getResourceNode().Usage)
	}
	for _, cqReplacements := range replacements {
		for _, replacement := range cqReplacements {
			s.RemoveWorkload(replacement.Full)
			if replacement.Reduced != nil {
				s.AddWorkload(replacement.Reduced)
			}
		}
	}
	for _, node := range nodes {
		usage := node.getResourceNode().Usage
		var pending resources.FlavorResourceQuantities
		for fr, charged := range before[node] {
			if released := charged.Sub(usage[fr]); released.CmpInt64(0) > 0 {
				if pending == nil {
					pending = make(resources.FlavorResourceQuantities)
				}
				pending[fr] = released
			}
		}
		if pending == nil {
			continue
		}
		if s.pendingRelease == nil {
			s.pendingRelease = make(map[flatResourceNode]resources.FlavorResourceQuantities)
		}
		s.pendingRelease[node] = pending
	}
}

// treeNodes lists the ClusterQueues of a tree and their ancestors, each once.
func treeNodes(cqs []*ClusterQueueSnapshot) []flatResourceNode {
	var nodes []flatResourceNode
	seen := make(map[flatResourceNode]bool)
	for _, cq := range cqs {
		if !seen[cq] {
			seen[cq] = true
			nodes = append(nodes, cq)
		}
		for parent := range cq.PathParentToRoot() {
			if !seen[parent] {
				seen[parent] = true
				nodes = append(nodes, parent)
			}
		}
	}
	return nodes
}

// inFlightReplacements returns the victims of this ClusterQueue whose release
// is already requested but not reflected in the snapshot's usage.
func inFlightReplacements(cq *ClusterQueueSnapshot) []WorkloadReplacement {
	var replacements []WorkloadReplacement
	for _, info := range cq.Workloads {
		if !cq.WorkloadUsageIsAccounted(info) {
			continue
		}
		if workload.IsEvicted(info.Obj) {
			replacements = append(replacements, WorkloadReplacement{Full: info})
			continue
		}
		if reduced := reducedInfoAfterInFlightPartialPreemption(info); reduced != nil {
			replacements = append(replacements, WorkloadReplacement{Full: info, Reduced: reduced})
		}
	}
	return replacements
}

// reducedInfoAfterInFlightPartialPreemption returns the victim as it will be
// once the partial preemption it already asked for completes, or nil when it
// has no such request pending.
func reducedInfoAfterInFlightPartialPreemption(info *workload.Info) *workload.Info {
	if !workload.IsPartialPreemptionJob(info.Obj) || info.Obj.Status.Admission == nil ||
		!apimeta.IsStatusConditionTrue(info.Obj.Status.Conditions, kueue.WorkloadPartiallyPreempted) {
		return nil
	}
	var reduced *workload.Info
	for i, ps := range info.TotalRequests {
		retained, found := workload.PreemptionRetainedCount(info.Obj, ps.Name)
		if !found || retained < 0 || retained >= ps.Count {
			continue
		}
		if floor, ok := workload.PreemptionMinRetainedCount(info.Obj, ps.Name); !ok || retained < floor {
			continue
		}
		if reduced == nil {
			// The Infos in a snapshot are shared with the live cache.
			copied := *info
			copied.TotalRequests = slices.Clone(info.TotalRequests)
			reduced = &copied
		}
		reduced.TotalRequests[i] = *ps.ScaledTo(retained)
	}
	return reduced
}

func (s *Snapshot) WithChargedUsage(f func()) {
	s.shiftPendingRelease(true)
	defer s.shiftPendingRelease(false)
	f()
}

func (s *Snapshot) shiftPendingRelease(add bool) {
	for node, pending := range s.pendingRelease {
		usage := node.getResourceNode().Usage
		for fr, released := range pending {
			if add {
				usage[fr] = usage[fr].Add(released)
			} else {
				usage[fr] = usage[fr].Sub(released)
			}
		}
	}
}
