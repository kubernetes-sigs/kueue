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
	"maps"
	"slices"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/csv"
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

// GetVariantFlavor returns the allowed flavor for a variant from annotations.
func GetVariantFlavor(wl *kueue.Workload) kueue.ResourceFlavorReference {
	flavors := csv.Parse(wl.GetAnnotations()[controllerconstants.WorkloadAllowedResourceFlavorAnnotation])
	if len(flavors) == 0 {
		return ""
	}
	return kueue.ResourceFlavorReference(flavors[0])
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

// AdmittedVariantForParent returns the admitted Variant that parent copied its
// admission from, or nil when there is none. During a migration two Variants can
// be admitted at the same time, so the Variant is matched by the parent's flavors.
func AdmittedVariantForParent(parent *kueue.Workload, variants []kueue.Workload) *kueue.Workload {
	for i := range variants {
		v := &variants[i]
		if apimeta.IsStatusConditionTrue(v.Status.Conditions, kueue.WorkloadAdmitted) && sameFlavors(parent.Status.Admission, v.Status.Admission) {
			return v
		}
	}
	return nil
}

// sameFlavors reports whether parent and variant have PodSets in common, and all
// of them are assigned the same flavors. A Variant created before the PodSets of
// its parent changed can have different PodSets.
func sameFlavors(parent, variant *kueue.Admission) bool {
	if parent == nil || variant == nil {
		return false
	}
	found := false
	for i := range parent.PodSetAssignments {
		p := &parent.PodSetAssignments[i]
		j := slices.IndexFunc(variant.PodSetAssignments, func(a kueue.PodSetAssignment) bool { return a.Name == p.Name })
		if j < 0 {
			continue
		}
		if !maps.Equal(p.Flavors, variant.PodSetAssignments[j].Flavors) {
			return false
		}
		found = true
	}
	return found
}

// FindSameFlavorsAssignment returns the assignment in admission for the PodSet of
// psa, or nil when the PodSet is missing or is assigned different flavors.
func FindSameFlavorsAssignment(admission *kueue.Admission, psa *kueue.PodSetAssignment) *kueue.PodSetAssignment {
	if admission == nil {
		return nil
	}
	i := slices.IndexFunc(admission.PodSetAssignments, func(a kueue.PodSetAssignment) bool { return a.Name == psa.Name })
	if i < 0 || !maps.Equal(psa.Flavors, admission.PodSetAssignments[i].Flavors) {
		return nil
	}
	return &admission.PodSetAssignments[i]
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
