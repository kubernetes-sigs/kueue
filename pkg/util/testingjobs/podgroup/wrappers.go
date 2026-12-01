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

package podgroup

import (
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
)

// PodGroupWrapper wraps a PodGroup.
type PodGroupWrapper struct {
	schedulingv1beta1.PodGroup
}

// MakePodGroup creates a wrapper for a PodGroup.
func MakePodGroup(name, namespace string) *PodGroupWrapper {
	return &PodGroupWrapper{PodGroup: schedulingv1beta1.PodGroup{
		Name:      name,
		Namespace: namespace,
	}}
}

// GangMinCount sets a gang scheduling policy with the given minimum member count.
func (p *PodGroupWrapper) GangMinCount(count int32) *PodGroupWrapper {
	p.Spec.SchedulingPolicy.Gang = &schedulingv1beta1.GangSchedulingPolicy{MinCount: count}
	return p
}

// Obj returns the inner PodGroup.
func (p *PodGroupWrapper) Obj() *schedulingv1beta1.PodGroup {
	return &p.PodGroup
}
