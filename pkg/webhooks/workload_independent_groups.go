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

package webhooks

import (
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	"sigs.k8s.io/kueue/pkg/util/podset"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func hasIndependentPodSetGroups(wl *kueue.Workload) bool {
	if wl == nil {
		return false
	}
	for i := range wl.Spec.PodSets {
		tr := wl.Spec.PodSets[i].TopologyRequest
		if tr != nil && tr.PodSetGroupRequiredTopology != nil {
			return true
		}
	}
	return false
}

func validateIndependentPodSetGroups(wl, old *kueue.Workload) field.ErrorList {
	if !hasIndependentPodSetGroups(wl) {
		return nil
	}
	var allErrs field.ErrorList
	members := sets.New[kueue.PodSetReference]()
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		if ps.TopologyRequest != nil && ps.TopologyRequest.PodSetGroupRequiredTopology != nil {
			members.Insert(ps.Name)
		}
	}
	// Revalidate the opt-in only when its immutable inputs change. Disabling a
	// gate must not prevent existing Workloads from draining or being deleted.
	if old == nil || !equality.Semantic.DeepEqual(wl.Spec.PodSets, old.Spec.PodSets) {
		allErrs = append(allErrs, validateIndependentPodSetGroupSpec(wl)...)
	}
	if wl.Annotations[workloadslicing.EnabledAnnotationKey] == workloadslicing.EnabledAnnotationValue &&
		(old == nil || old.Annotations[workloadslicing.EnabledAnnotationKey] != workloadslicing.EnabledAnnotationValue) {
		allErrs = append(allErrs, field.Forbidden(field.NewPath("metadata", "annotations").Key(workloadslicing.EnabledAnnotationKey), "independent PodSet groups do not support elastic Workloads"))
	}
	for _, annotation := range []string{kueue.WorkloadSliceNameAnnotation, workloadslicing.WorkloadSliceReplacementFor} {
		value, found := wl.Annotations[annotation]
		if !found {
			continue
		}
		if old != nil {
			if oldValue, oldFound := old.Annotations[annotation]; oldFound && oldValue == value {
				continue
			}
		}
		allErrs = append(allErrs, field.Forbidden(field.NewPath("metadata", "annotations").Key(annotation), "independent PodSet groups do not support Workload slices"))
	}
	for i, rp := range wl.Status.ReclaimablePods {
		if !members.Has(rp.Name) {
			continue
		}
		if old != nil && slices.Contains(old.Status.ReclaimablePods, rp) {
			continue
		}
		allErrs = append(allErrs, field.Forbidden(field.NewPath("status", "reclaimablePods").Index(i), "independent PodSet group members do not support reclaimable Pods"))
	}
	for i := range wl.Status.AdmissionChecks {
		ac := &wl.Status.AdmissionChecks[i]
		if len(ac.PodSetUpdates) == 0 {
			continue
		}
		if old != nil {
			oldAC := admissioncheck.FindAdmissionCheck(old.Status.AdmissionChecks, ac.Name)
			if oldAC != nil && equality.Semantic.DeepEqual(ac.PodSetUpdates, oldAC.PodSetUpdates) {
				continue
			}
		}
		allErrs = append(allErrs, field.Forbidden(
			field.NewPath("status", "admissionChecks").Index(i).Child("podSetUpdates"),
			"independent PodSet groups do not support admission check PodSet updates",
		))
	}
	return allErrs
}

func validateIndependentPodSetGroupSpec(wl *kueue.Workload) field.ErrorList {
	var allErrs field.ErrorList
	podSetsPath := field.NewPath("spec", "podSets")
	for i := range wl.Spec.PodSets {
		ps := &wl.Spec.PodSets[i]
		psPath := podSetsPath.Index(i)
		if ps.MinCount != nil {
			allErrs = append(allErrs, field.Forbidden(psPath.Child("minCount"), "partial admission is not supported with independent PodSet groups"))
		}
		if ps.PartialPreemption != nil {
			allErrs = append(allErrs, field.Forbidden(psPath.Child("partialPreemption"), "partial preemption is not supported with independent PodSet groups"))
		}
		tr := ps.TopologyRequest
		if tr == nil || tr.PodSetGroupRequiredTopology == nil {
			continue
		}
		trPath := psPath.Child("topologyRequest")
		groupLevelPath := trPath.Child("podSetGroupRequiredTopology")
		if !features.Enabled(features.TASIndependentPodSetGroups) {
			allErrs = append(allErrs, field.Forbidden(groupLevelPath, "requires TASIndependentPodSetGroups"))
		}
		if features.Enabled(features.SchedulerLibraryIntegration) {
			allErrs = append(allErrs, field.Forbidden(groupLevelPath, "independent PodSet groups do not support SchedulerLibraryIntegration"))
		}
		if *tr.PodSetGroupRequiredTopology == "" {
			allErrs = append(allErrs, field.Required(groupLevelPath, "must specify a group topology level"))
		} else {
			allErrs = append(allErrs, metav1validation.ValidateLabelName(*tr.PodSetGroupRequiredTopology, groupLevelPath)...)
		}
		groupName := ptr.Deref(tr.PodSetGroupName, "")
		if groupName == "" {
			allErrs = append(allErrs, field.Required(trPath.Child("podSetGroupName"), "must name an independent PodSet group"))
		} else {
			groupSize := 0
			for j := range wl.Spec.PodSets {
				member := wl.Spec.PodSets[j].TopologyRequest
				if member == nil || ptr.Deref(member.PodSetGroupName, "") != groupName {
					continue
				}
				groupSize++
				if ptr.Deref(member.PodSetGroupRequiredTopology, "") != *tr.PodSetGroupRequiredTopology || member.PodSetGroupRequiredTopology == nil {
					allErrs = append(
						allErrs,
						field.Invalid(
							podSetsPath.Index(j).Child("topologyRequest", "podSetGroupRequiredTopology"),
							member.PodSetGroupRequiredTopology,
							"all group members must specify the same group required topology",
						),
					)
				}
			}
			if groupSize > kueue.MaxIndependentPodSetGroupSize {
				allErrs = append(allErrs, field.TooMany(trPath.Child("podSetGroupName"), groupSize, kueue.MaxIndependentPodSetGroupSize))
			}
		}
		if ps.Count <= 0 {
			allErrs = append(allErrs, field.Invalid(psPath.Child("count"), ps.Count, "independent PodSet group members require a positive count"))
		}
		if ptr.Deref(tr.Required, "") == "" {
			allErrs = append(allErrs, field.Required(trPath.Child("required"), "independent PodSet group members require a topology level"))
		} else {
			allErrs = append(allErrs, metav1validation.ValidateLabelName(*tr.Required, trPath.Child("required"))...)
		}
		for _, unsupported := range []struct {
			name    string
			present bool
		}{
			{"preferred", tr.Preferred != nil},
			{"unconstrained", tr.Unconstrained != nil},
			{"subGroupIndexLabel", tr.SubGroupIndexLabel != nil},
			{"subGroupCount", tr.SubGroupCount != nil},
			{"podSetSliceRequiredTopology", tr.PodSetSliceRequiredTopology != nil},
			{"podSetSliceSize", tr.PodSetSliceSize != nil},
			{"podsetSliceRequiredTopologyConstraints", len(tr.PodsetSliceRequiredTopologyConstraints) != 0},
		} {
			if unsupported.present {
				allErrs = append(allErrs, field.Forbidden(trPath.Child(unsupported.name), "not supported for independent PodSet groups"))
			}
		}
		if _, found := ps.Template.Annotations[kueue.PodSetTopologySpreadingAnnotation]; found {
			allErrs = append(
				allErrs,
				field.Forbidden(psPath.Child("template", "metadata", "annotations").Key(kueue.PodSetTopologySpreadingAnnotation), "independent PodSet groups do not support topology spreading"),
			)
		}
		if len(ps.Template.Spec.ResourceClaims) != 0 {
			allErrs = append(allErrs, field.Forbidden(psPath.Child("template", "spec", "resourceClaims"), "independent PodSet groups do not support resource claims"))
		}
	}
	return allErrs
}

func validateIndependentTopologyAssignmentUpdate(newWL, oldWL *kueue.Workload, path *field.Path) field.ErrorList {
	if !hasIndependentPodSetGroups(oldWL) || newWL.Status.Admission == nil || oldWL.Status.Admission == nil {
		return nil
	}
	var allErrs field.ErrorList
	for i := range newWL.Status.Admission.PodSetAssignments {
		assignment := &newWL.Status.Admission.PodSetAssignments[i]
		ps := podset.FindPodSetByName(oldWL.Spec.PodSets, assignment.Name)
		if ps == nil || ps.TopologyRequest == nil || ps.TopologyRequest.PodSetGroupRequiredTopology == nil {
			continue
		}
		for j := range oldWL.Status.Admission.PodSetAssignments {
			oldAssignment := &oldWL.Status.Admission.PodSetAssignments[j]
			if oldAssignment.Name == assignment.Name && oldAssignment.TopologyAssignment != nil {
				allErrs = append(
					allErrs,
					apivalidation.ValidateImmutableField(assignment.TopologyAssignment, oldAssignment.TopologyAssignment, path.Child("podSetAssignments").Index(i).Child("topologyAssignment"))...)
			}
		}
	}
	return allErrs
}
