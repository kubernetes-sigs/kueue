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

package workload

import (
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/resources"
)

type TASFlavorUsage []TopologyDomainRequests
type TASUsage map[kueue.ResourceFlavorReference]TASFlavorUsage

// ResourceUsage contains both the assigned resources and the overall requests.
type ResourceUsage struct {
	Assigned   resources.FlavorResourceQuantities
	Unassigned resources.MapRequests
}

type Usage struct {
	Quota ResourceUsage
	TAS   TASUsage
	// TASLevels optionally records the published TopologyAssignment.Levels per
	// ResourceFlavor (populated by Info.Usage and Info.TASUsageWithLevels). When
	// nil or absent for a flavor, snapshot-level updates skip level filtering.
	TASLevels map[kueue.ResourceFlavorReference][]string
}
