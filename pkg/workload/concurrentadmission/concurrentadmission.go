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

package concurrentadmission

import (
	"slices"

	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/csv"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
)

// SetParentVariantLabel sets the label indicating the workload is a parent variant.
func SetParentVariantLabel(workload *kueue.Workload) {
	if workload.Labels == nil {
		workload.Labels = make(map[string]string, 1)
	}
	workload.Labels[controllerconstants.ConcurrentAdmissionParentLabelKey] = "true"
}

// IsParent returns true if the workload is a parent variant.
func IsParent(wl *kueue.Workload) bool {
	return wl != nil && wl.Labels[controllerconstants.ConcurrentAdmissionParentLabelKey] == "true"
}

// IsVariant returns true if the workload is a variant.
func IsVariant(wl *kueue.Workload) bool {
	if wl == nil {
		return false
	}
	return GetParentWorkloadName(wl) != ""
}

// GetVariantFlavor returns the first allowed flavor of a variant from annotations.
// The first allowed flavor identifies the variant.
func GetVariantFlavor(wl *kueue.Workload) kueue.ResourceFlavorReference {
	flavors := csv.Parse(wl.GetAnnotations()[controllerconstants.WorkloadAllowedResourceFlavorAnnotation])
	if len(flavors) == 0 {
		return ""
	}
	return kueue.ResourceFlavorReference(flavors[0])
}

// HasExplicitVariants reports whether the policy sets explicitVariants.
func HasExplicitVariants(policy *kueue.ConcurrentAdmissionPolicy) bool {
	return policy != nil && len(policy.ExplicitVariants) > 0
}

// Variants returns the Variants that Kueue creates for each Parent in a ClusterQueue,
// from the most to the least preferred. flavors are the flavors of the first
// ResourceGroup of the ClusterQueue. Without explicitVariants, each flavor makes
// one Variant, named after the flavor, that can use only this flavor.
func Variants(policy *kueue.ConcurrentAdmissionPolicy, flavors []kueue.ResourceFlavorReference) []kueue.ConcurrentAdmissionExplicitVariant {
	if HasExplicitVariants(policy) {
		return policy.ExplicitVariants
	}
	variants := make([]kueue.ConcurrentAdmissionExplicitVariant, len(flavors))
	for i, flavor := range flavors {
		variants[i] = kueue.ConcurrentAdmissionExplicitVariant{
			Name:                   string(flavor),
			AllowedResourceFlavors: []kueue.ResourceFlavorReference{flavor},
		}
	}
	return variants
}

// VariantFlavors returns the flavor that identifies each Variant of Variants, from
// the most to the least preferred (see GetVariantFlavor).
func VariantFlavors(policy *kueue.ConcurrentAdmissionPolicy, flavors []kueue.ResourceFlavorReference) []kueue.ResourceFlavorReference {
	if !HasExplicitVariants(policy) {
		return flavors
	}
	return utilslices.Map(policy.ExplicitVariants, func(v *kueue.ConcurrentAdmissionExplicitVariant) kueue.ResourceFlavorReference {
		return v.AllowedResourceFlavors[0]
	})
}

// GetParentWorkloadName returns the name of the parent workload from owner references.
func GetParentWorkloadName(wl *kueue.Workload) string {
	if wl == nil {
		return ""
	}
	for _, owner := range wl.OwnerReferences {
		if owner.Kind == "Workload" && owner.APIVersion == kueue.SchemeGroupVersion.String() {
			return owner.Name
		}
	}
	return ""
}

// GetParentWorkloadUID returns the UID of the parent workload from owner references.
func GetParentWorkloadUID(wl *kueue.Workload) types.UID {
	if wl == nil {
		return ""
	}
	for _, ref := range wl.OwnerReferences {
		if ref.Kind == "Workload" && ref.APIVersion == kueue.SchemeGroupVersion.String() {
			return ref.UID
		}
	}
	return ""
}

func IsFlavorAllowedForVariant(wl *kueue.Workload, flavor kueue.ResourceFlavorReference) bool {
	if !features.Enabled(features.ConcurrentAdmission) {
		return true
	}
	val, ok := wl.GetAnnotations()[controllerconstants.WorkloadAllowedResourceFlavorAnnotation]
	if !ok {
		return true
	}
	allowedFlavors := csv.Parse(val)
	return slices.Contains(allowedFlavors, string(flavor))
}
