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
	schddra "sigs.k8s.io/kueue/pkg/cache/scheduler/dra"
	"sigs.k8s.io/kueue/pkg/features"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	"sigs.k8s.io/kueue/pkg/workload"
)

// TopologyFitIsEvidentlyMonotonic reports whether the topology fit of the given
// requests is evidently monotonic in free capacity, as defined in
// https://github.com/kubernetes-sigs/kueue/tree/main/keps/13396-configurable-preemptions#skipping-topology-candidates-that-cannot-help
func (c *ClusterQueueSnapshot) TopologyFitIsEvidentlyMonotonic(
	wl *workload.Info,
	tasRequestsByFlavor WorkloadTASRequests,
	draChecker *schddra.Checker,
) bool {
	var request *TASPodSetRequests
	for _, flavorRequests := range tasRequestsByFlavor {
		for i := range flavorRequests {
			if request != nil {
				// Several PodSets.
				return false
			}
			request = &flavorRequests[i]
		}
	}
	if request == nil {
		// Nothing to place.
		return true
	}
	if features.Enabled(features.SchedulerLibraryIntegration) {
		return false
	}
	// Replacement of unhealthy nodes, and topology spreading.
	if wl != nil && (workload.HasUnhealthyNodes(wl.Obj) || len(wl.TopologySpreading) > 0) {
		return false
	}
	// Replacement of a Workload slice, and DRA.
	if request.PreviousAssignment != nil || request.DRADelegation != nil {
		return false
	}
	flavorSnapshot := c.TASFlavors[request.Flavor]
	if flavorSnapshot == nil {
		return false
	}
	// No declared hostname level, and DRA device feasibility.
	if flavorSnapshot.virtualHostname || flavorSnapshot.checksDevices(request.PodSet, draChecker) {
		return false
	}
	return hasEvidentlyMonotonicShape(request)
}

// hasEvidentlyMonotonicShape reports whether the PodSet consists of whole
// slices within a single slice layer, and is not subject to balanced placement.
func hasEvidentlyMonotonicShape(request *TASPodSetRequests) bool {
	topologyRequest := request.PodSet.TopologyRequest
	if len(utiltas.PodSetSliceRequiredTopologyConstraints(topologyRequest)) > 1 {
		return false
	}
	sliceSize, reason := getSliceSizeWithSinglePodAsDefault(topologyRequest)
	if reason != "" {
		return false
	}
	if newSliceShape(topologyRequest, request.Count, sliceSize).hasTail() {
		return false
	}
	usesBalancedPlacement := features.Enabled(features.TASBalancedPlacement) &&
		!isRequired(topologyRequest) && !isUnconstrained(topologyRequest, request)
	return !usesBalancedPlacement
}
