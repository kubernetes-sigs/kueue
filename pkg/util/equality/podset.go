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

package equality

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	corev1defaults "k8s.io/kubernetes/pkg/apis/core/v1"
	"k8s.io/utils/ptr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
)

type ComparePodSetsOptions struct {
	ignoreTolerations         bool
	ignoreTopologyRequest     bool
	ignoreTopologyIndexLabels bool
	ignoreContainerImages     bool
	ignoreInitContainers      bool
	ignoreRuntimeClassName    bool
	compareVolumes            bool
	legacyTemplates           func() []corev1.PodTemplateSpec
}

type ComparePodSetsOption func(*ComparePodSetsOptions)

func WithIgnoreTolerations() ComparePodSetsOption {
	return func(options *ComparePodSetsOptions) {
		options.ignoreTolerations = true
	}
}

func WithIgnoreTopologyRequest() ComparePodSetsOption {
	return func(options *ComparePodSetsOptions) {
		options.ignoreTopologyRequest = true
	}
}

func WithIgnoreTopologyIndexLabels() ComparePodSetsOption {
	return func(options *ComparePodSetsOptions) {
		options.ignoreTopologyIndexLabels = true
	}
}

func WithIgnoreContainerImages() ComparePodSetsOption {
	return func(options *ComparePodSetsOptions) {
		options.ignoreContainerImages = true
	}
}

func WithIgnoreInitContainers() ComparePodSetsOption {
	return func(options *ComparePodSetsOptions) {
		options.ignoreInitContainers = true
	}
}

func WithCompareVolumes() ComparePodSetsOption {
	return func(options *ComparePodSetsOptions) { options.compareVolumes = true }
}

// WithLegacyPodSetTemplates allows an integration to reconstruct the templates
// it used at admission. All PodSets must match the same version.
func WithLegacyPodSetTemplates(build func() []corev1.PodTemplateSpec) ComparePodSetsOption {
	return func(options *ComparePodSetsOptions) { options.legacyTemplates = build }
}

func WithIgnoreRuntimeClassName() ComparePodSetsOption {
	return func(options *ComparePodSetsOptions) {
		options.ignoreRuntimeClassName = true
	}
}

// CompareProvisioningPodTemplates compares an existing PodTemplate
// with the desired one, accounting for API defaulting.
func CompareProvisioningPodTemplates(existing, desired *corev1.PodTemplate) bool {
	if existing == nil || desired == nil {
		return existing == desired
	}
	a, b := &existing.Template.Spec, &desired.Template.Spec

	if !equality.Semantic.DeepEqual(a.NodeSelector, b.NodeSelector) ||
		!equality.Semantic.DeepEqual(a.Affinity, b.Affinity) {
		return false
	}

	if ComparePodTemplate(a, b, WithCompareVolumes()) {
		return true
	}

	defaulted := desired.DeepCopy()
	corev1defaults.SetObjectDefaults_PodTemplate(defaulted)

	return ComparePodTemplate(a, &defaulted.Template.Spec, WithCompareVolumes())
}

// TODO: Revisit this, maybe we should extend the check to everything that could potentially impact
// the workload scheduling (priority, nodeSelectors(when suspended), tolerations and maybe more)
func ComparePodTemplate(a, b *corev1.PodSpec, options ...ComparePodSetsOption) bool {
	opts := &ComparePodSetsOptions{}
	for _, opt := range options {
		opt(opts)
	}
	if opts.compareVolumes && !compareVolumes(a.Volumes, b.Volumes) {
		return false
	}
	// The class decides the overhead the Pods will carry.
	if !opts.ignoreRuntimeClassName && ptr.Deref(a.RuntimeClassName, "") != ptr.Deref(b.RuntimeClassName, "") {
		return false
	}
	if !opts.ignoreTolerations && !equality.Semantic.DeepEqual(a.Tolerations, b.Tolerations) {
		return false
	}
	if !opts.ignoreInitContainers && !compareContainers(a.InitContainers, b.InitContainers, opts) {
		return false
	}
	if !compareContainers(a.Containers, b.Containers, opts) {
		return false
	}
	if !equality.Semantic.DeepEqual(a.Resources, b.Resources) {
		return false
	}
	return compareResourceClaims(a.ResourceClaims, b.ResourceClaims)
}

func compareContainers(a, b []corev1.Container, opts *ComparePodSetsOptions) bool {
	if !opts.ignoreContainerImages {
		return equality.Semantic.DeepEqual(a, b)
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		// Shallow copies are enough, since only the Image field is changed.
		aContainer, bContainer := a[i], b[i]
		aContainer.Image, bContainer.Image = "", ""
		if !equality.Semantic.DeepEqual(aContainer, bContainer) {
			return false
		}
	}
	return true
}

// Volume order is immaterial: containers refer to volumes by name.
func compareVolumes(a, b []corev1.Volume) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	byName := utilslices.ToMap(b, func(i int) (string, *corev1.Volume) { return b[i].Name, &b[i] })
	for i := range a {
		if !equality.Semantic.DeepEqual(&a[i], byName[a[i].Name]) {
			return false
		}
	}
	return true
}

// compareResourceClaims compares PodSpec.ResourceClaims order-independently, keyed
// by Name, since the field is a +listType=map (+listMapKey=name) and its order is
// not semantically significant.
func compareResourceClaims(a, b []corev1.PodResourceClaim) bool {
	if len(a) != len(b) {
		return false
	}
	bByName := utilslices.ToMap(b, func(i int) (string, corev1.PodResourceClaim) {
		return b[i].Name, b[i]
	})
	for i := range a {
		bClaim, found := bByName[a[i].Name]
		if !found || !equality.Semantic.DeepEqual(a[i], bClaim) {
			return false
		}
	}
	return true
}

func normalizedTopologyRequest(r *kueue.PodSetTopologyRequest) *kueue.PodSetTopologyRequest {
	if r == nil {
		return nil
	}
	result := r.DeepCopy()
	if constraints := utiltas.PodSetSliceRequiredTopologyConstraints(result); len(constraints) > 0 {
		result.PodsetSliceRequiredTopologyConstraints = constraints
		result.PodSetSliceRequiredTopology = nil
		result.PodSetSliceSize = nil
	}
	return result
}

func compareTopologyRequest(a, b *kueue.PodSetTopologyRequest, opts *ComparePodSetsOptions) bool {
	normA := normalizedTopologyRequest(a)
	normB := normalizedTopologyRequest(b)
	if equality.Semantic.DeepEqual(normA, normB) {
		return true
	}
	if opts.ignoreTopologyIndexLabels && normA != nil && normB != nil {
		normACopy := normA.DeepCopy()
		normBCopy := normB.DeepCopy()
		normACopy.PodIndexLabel = nil
		normBCopy.PodIndexLabel = nil
		normACopy.SubGroupIndexLabel = nil
		normBCopy.SubGroupIndexLabel = nil
		normACopy.SubGroupCount = nil
		normBCopy.SubGroupCount = nil
		return equality.Semantic.DeepEqual(normACopy, normBCopy)
	}
	return false
}

func ComparePodSets(a, b *kueue.PodSet, options ...ComparePodSetsOption) bool {
	opts := &ComparePodSetsOptions{}
	for _, opt := range options {
		opt(opts)
	}
	if a.Count != b.Count {
		return false
	}
	if ptr.Deref(a.MinCount, -1) != ptr.Deref(b.MinCount, -1) {
		return false
	}
	if !opts.ignoreTopologyRequest &&
		(utiltas.HasTopologyConstraint(a.TopologyRequest) || utiltas.HasTopologyConstraint(b.TopologyRequest)) &&
		!compareTopologyRequest(a.TopologyRequest, b.TopologyRequest, opts) {
		return false
	}

	return ComparePodTemplate(&a.Template.Spec, &b.Template.Spec, options...)
}

func ComparePodSetSlices(desired, stored []kueue.PodSet, options ...ComparePodSetsOption) bool {
	if len(desired) != len(stored) {
		return false
	}
	matches := func(templates []corev1.PodTemplateSpec) bool {
		for i, ps := range desired {
			if templates != nil {
				ps.Template = templates[i]
			}
			if !ComparePodSets(&ps, &stored[i], options...) {
				return false
			}
		}
		return true
	}
	if matches(nil) {
		return true
	}
	opts := &ComparePodSetsOptions{}
	for _, opt := range options {
		opt(opts)
	}
	if opts.legacyTemplates == nil {
		return false
	}
	templates := opts.legacyTemplates()
	return len(templates) == len(desired) && matches(templates)
}
