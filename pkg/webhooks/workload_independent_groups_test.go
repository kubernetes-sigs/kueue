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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/component-base/featuregate"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestValidateWorkloadIndependentPodSetGroups(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASIndependentPodSetGroups, true)
	first := utiltestingapi.MakePodSet("first", 2).PodSetGroup("group").
		RequiredTopologyRequest("example.com/rack").GroupRequiredTopologyRequest("example.com/block")
	second := utiltestingapi.MakePodSet("second", 3).PodSetGroup("group").
		RequiredTopologyRequest(corev1.LabelHostname).GroupRequiredTopologyRequest("example.com/block")
	base := utiltestingapi.MakeWorkload("wl", "ns").PodSets(*first.Clone().Obj(), *second.Clone().Obj())
	firstPath := field.NewPath("spec", "podSets").Index(0)
	firstTRPath := firstPath.Child("topologyRequest")
	secondTRPath := field.NewPath("spec", "podSets").Index(1).Child("topologyRequest")
	cases := map[string]struct {
		workload     *kueue.Workload
		featureGates map[featuregate.Feature]bool
		wantErrs     field.ErrorList
	}{
		"two fixed members may require different member levels": {
			workload: base.Clone().Obj(),
		},
		"legacy grouping remains accepted with the gate disabled": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").PodSets(
				*utiltestingapi.MakePodSet("first", 1).PodSetGroup("group").RequiredTopologyRequest("rack").Obj(),
				*utiltestingapi.MakePodSet("second", 3).PodSetGroup("group").PreferredTopologyRequest("rack").Obj(),
			).Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASIndependentPodSetGroups: false},
		},
		"new opt-in requires the gate": {
			workload:     base.Clone().Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASIndependentPodSetGroups: false},
			wantErrs: field.ErrorList{
				field.Forbidden(firstTRPath.Child("podSetGroupRequiredTopology"), ""),
				field.Forbidden(secondTRPath.Child("podSetGroupRequiredTopology"), ""),
			},
		},
		"mixed legacy and independent group members are rejected": {
			workload: base.Clone().PodSets(*first.Clone().Obj(),
				*utiltestingapi.MakePodSet("second", 3).PodSetGroup("group").RequiredTopologyRequest("rack").Obj()).Obj(),
			wantErrs: field.ErrorList{field.Invalid(secondTRPath.Child("podSetGroupRequiredTopology"), nil, "")},
		},
		"an empty opt-in member cannot join a nonempty independent group": {
			workload: base.Clone().PodSets(*first.Clone().Obj(), *second.Clone().GroupRequiredTopologyRequest("").Obj()).Obj(),
			wantErrs: field.ErrorList{
				field.Invalid(secondTRPath.Child("podSetGroupRequiredTopology"), nil, ""),
				field.Required(secondTRPath.Child("podSetGroupRequiredTopology"), ""),
				field.Invalid(firstTRPath.Child("podSetGroupRequiredTopology"), nil, ""),
			},
		},
		"group levels must match": {
			workload: base.Clone().PodSets(*first.Clone().Obj(), *second.Clone().GroupRequiredTopologyRequest("other").Obj()).Obj(),
			wantErrs: field.ErrorList{
				field.Invalid(secondTRPath.Child("podSetGroupRequiredTopology"), nil, ""),
				field.Invalid(firstTRPath.Child("podSetGroupRequiredTopology"), nil, ""),
			},
		},
		"group level cannot be empty": {
			workload: base.Clone().PodSets(*first.Clone().GroupRequiredTopologyRequest("").Obj(), *second.Clone().GroupRequiredTopologyRequest("").Obj()).Obj(),
			wantErrs: field.ErrorList{
				field.Required(firstTRPath.Child("podSetGroupRequiredTopology"), ""),
				field.Required(secondTRPath.Child("podSetGroupRequiredTopology"), ""),
			},
		},
		"group level must be a label name": {
			workload: base.Clone().PodSets(*first.Clone().GroupRequiredTopologyRequest("bad label").Obj(), *second.Clone().GroupRequiredTopologyRequest("bad label").Obj()).Obj(),
			wantErrs: field.ErrorList{
				field.Invalid(firstTRPath.Child("podSetGroupRequiredTopology"), nil, "").WithOrigin("format=k8s-label-key"),
				field.Invalid(secondTRPath.Child("podSetGroupRequiredTopology"), nil, "").WithOrigin("format=k8s-label-key"),
			},
		},
		"a singleton group is accepted": {
			workload: base.Clone().PodSets(*first.Clone().Obj()).Obj(),
		},
		"three members are accepted": {
			workload: base.Clone().PodSets(*first.Clone().Obj(), *second.Clone().Obj(),
				*utiltestingapi.MakePodSet("third", 1).PodSetGroup("group").RequiredTopologyRequest("rack").GroupRequiredTopologyRequest("example.com/block").Obj()).Obj(),
		},
		"five members are accepted": {
			workload: base.Clone().PodSets(*first.Clone().Obj(), *second.Clone().Obj(),
				*first.Clone().Name("third").Obj(), *first.Clone().Name("fourth").Obj(), *first.Clone().Name("fifth").Obj()).Obj(),
		},
		"six members are rejected": {
			workload: base.Clone().PodSets(*first.Clone().Obj(), *second.Clone().Obj(),
				*first.Clone().Name("third").Obj(), *first.Clone().Name("fourth").Obj(),
				*first.Clone().Name("fifth").Obj(), *first.Clone().Name("sixth").Obj()).Obj(),
			wantErrs: field.ErrorList{
				field.TooMany(firstTRPath.Child("podSetGroupName"), 6, 5),
				field.TooMany(secondTRPath.Child("podSetGroupName"), 6, 5),
				field.TooMany(field.NewPath("spec", "podSets").Index(2).Child("topologyRequest", "podSetGroupName"), 6, 5),
				field.TooMany(field.NewPath("spec", "podSets").Index(3).Child("topologyRequest", "podSetGroupName"), 6, 5),
				field.TooMany(field.NewPath("spec", "podSets").Index(4).Child("topologyRequest", "podSetGroupName"), 6, 5),
				field.TooMany(field.NewPath("spec", "podSets").Index(5).Child("topologyRequest", "podSetGroupName"), 6, 5),
			},
		},
		"group name cannot be empty": {
			workload: base.Clone().PodSets(*first.Clone().PodSetGroup("").Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{
				field.Required(firstTRPath.Child("podSetGroupName"), ""),
			},
		},
		"two empty group names do not form an independent group": {
			workload: base.Clone().PodSets(*first.Clone().PodSetGroup("").Obj(), *second.Clone().PodSetGroup("").Obj()).Obj(),
			wantErrs: field.ErrorList{
				field.Required(firstTRPath.Child("podSetGroupName"), ""),
				field.Required(secondTRPath.Child("podSetGroupName"), ""),
			},
		},
		"zero count is rejected": {
			workload: base.Clone().PodSets(*utiltestingapi.MakePodSet("first", 0).PodSetGroup("group").
				RequiredTopologyRequest("rack").GroupRequiredTopologyRequest("example.com/block").Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Invalid(firstPath.Child("count"), nil, "")},
		},
		"negative count is rejected": {
			workload: base.Clone().PodSets(*utiltestingapi.MakePodSet("first", -1).PodSetGroup("group").
				RequiredTopologyRequest("rack").GroupRequiredTopologyRequest("example.com/block").Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Invalid(firstPath.Child("count"), nil, "")},
		},
		"member required level cannot be empty": {
			workload: base.Clone().PodSets(*first.Clone().RequiredTopologyRequest("").Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Required(firstTRPath.Child("required"), "")},
		},
		"member required level cannot be omitted": {
			workload: base.Clone().PodSets(
				*utiltestingapi.MakePodSet("first", 2).PodSetGroup("group").GroupRequiredTopologyRequest("example.com/block").Obj(),
				*second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Required(firstTRPath.Child("required"), "")},
		},
		"member required level must be a label name": {
			workload: base.Clone().PodSets(*first.Clone().RequiredTopologyRequest("bad label").Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Invalid(firstTRPath.Child("required"), nil, "").WithOrigin("format=k8s-label-key")},
		},
		"matching group levels do not allow both required and preferred": {
			workload: base.Clone().PodSets(*first.Clone().PreferredTopologyRequest("rack").Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(firstTRPath.Child("preferred"), "")},
		},
		"partial admission is rejected even on an unrelated PodSet": {
			workload: base.Clone().PodSets(*first.Clone().Obj(), *second.Clone().Obj(),
				*utiltestingapi.MakePodSet("other", 2).SetMinimumCount(1).Obj()).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(field.NewPath("spec", "podSets").Index(2).Child("minCount"), "")},
		},
		"partial preemption is rejected": {
			workload: base.Clone().PodSets(*first.Clone().PartialPreemptionMinRetainedCount(1).Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(firstPath.Child("partialPreemption"), "")},
		},
		"partial preemption is rejected even on an unrelated PodSet": {
			workload: base.Clone().PodSets(*first.Clone().Obj(), *second.Clone().Obj(),
				*utiltestingapi.MakePodSet("other", 4).PartialPreemptionMinRetainedCount(1).Obj()).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(field.NewPath("spec", "podSets").Index(2).Child("partialPreemption"), "")},
		},
		"an unrelated PodSet without partial preemption is allowed": {
			workload: base.Clone().PodSets(*first.Clone().Obj(), *second.Clone().Obj(),
				*utiltestingapi.MakePodSet("other", 4).Obj()).Obj(),
		},
		"other topology modes and subgroups are rejected": {
			workload: base.Clone().PodSets(*first.Clone().
				PreferredTopologyRequest("rack").UnconstrainedTopologyRequest().
				SubGroupIndexLabel(new("index")).SubGroupCount(new(int32(2))).
				SliceRequiredTopologyRequest("rack").SliceSizeTopologyRequest(1).
				SliceRequiredTopologyConstraints(kueue.PodsetSliceRequiredTopologyConstraint{Topology: "rack", Size: 1}).Obj(),
				*second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{
				field.Forbidden(firstTRPath.Child("preferred"), ""),
				field.Forbidden(firstTRPath.Child("unconstrained"), ""),
				field.Forbidden(firstTRPath.Child("subGroupIndexLabel"), ""),
				field.Forbidden(firstTRPath.Child("subGroupCount"), ""),
				field.Forbidden(firstTRPath.Child("podSetSliceRequiredTopology"), ""),
				field.Forbidden(firstTRPath.Child("podSetSliceSize"), ""),
				field.Forbidden(firstTRPath.Child("podsetSliceRequiredTopologyConstraints"), ""),
			},
		},
		"topology spreading annotation is rejected even when its gate is disabled": {
			workload:     base.Clone().PodSets(*first.Clone().Annotations(map[string]string{kueue.PodSetTopologySpreadingAnnotation: "rack"}).Obj(), *second.Clone().Obj()).Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASTopologySpreading: false},
			wantErrs:     field.ErrorList{field.Forbidden(firstPath.Child("template", "metadata", "annotations").Key(kueue.PodSetTopologySpreadingAnnotation), "")},
		},
		"resource claims are rejected": {
			workload: base.Clone().PodSets(*first.Clone().ResourceClaim("claim", "resource-claim").Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(firstPath.Child("template", "spec", "resourceClaims"), "")},
		},
		"resource claim templates are rejected": {
			workload: base.Clone().PodSets(*first.Clone().ResourceClaimTemplate("claim", "template").Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(firstPath.Child("template", "spec", "resourceClaims"), "")},
		},
		"scheduler library integration is unsupported": {
			workload:     base.Clone().Obj(),
			featureGates: map[featuregate.Feature]bool{features.SchedulerLibraryIntegration: true},
			wantErrs: field.ErrorList{
				field.Forbidden(firstTRPath.Child("podSetGroupRequiredTopology"), ""),
				field.Forbidden(secondTRPath.Child("podSetGroupRequiredTopology"), ""),
			},
		},
		"elastic Workloads are rejected independent of the elastic gate": {
			workload:     base.Clone().Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj(),
			featureGates: map[featuregate.Feature]bool{features.ElasticJobsViaWorkloadSlices: false},
			wantErrs:     field.ErrorList{field.Forbidden(field.NewPath("metadata", "annotations").Key(workloadslicing.EnabledAnnotationKey), "")},
		},
		"Workload slices are rejected": {
			workload: base.Clone().Annotation(kueue.WorkloadSliceNameAnnotation, "slice").Obj(),
			wantErrs: field.ErrorList{field.Forbidden(field.NewPath("metadata", "annotations").Key(kueue.WorkloadSliceNameAnnotation), "")},
		},
		"reclaimable group members are rejected": {
			workload: base.Clone().ReclaimablePods(kueue.ReclaimablePod{Name: "first", Count: 1}).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(field.NewPath("status", "reclaimablePods").Index(0), "")},
		},
		"admission checks cannot mutate templates": {
			workload: base.Clone().AdmissionCheck(kueue.AdmissionCheckState{
				Name: "check", PodSetUpdates: []kueue.PodSetUpdate{{Name: "first", NodeSelector: map[string]string{"node": "changed"}}},
			}).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(field.NewPath("status", "admissionChecks").Index(0).Child("podSetUpdates"), "")},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			got := ValidateWorkload(tc.workload, nil)
			if diff := cmp.Diff(tc.wantErrs, got, cmpopts.EquateEmpty(), cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("ValidateWorkload() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateWorkloadUpdateIndependentPodSetGroups(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.TASIndependentPodSetGroups, true)
	first := utiltestingapi.MakePodSet("first", 2).PodSetGroup("group").
		RequiredTopologyRequest("rack").GroupRequiredTopologyRequest("block")
	second := utiltestingapi.MakePodSet("second", 3).PodSetGroup("group").
		RequiredTopologyRequest("rack").GroupRequiredTopologyRequest("block")
	base := utiltestingapi.MakeWorkload("wl", "ns").PodSets(*first.Clone().Obj(), *second.Clone().Obj())
	placed := base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("first").Count(2).TopologyAssignment(
			utiltestingapi.MakeTopologyAssignment([]string{"rack"}).Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"r1"}, 2).Obj()).Obj()).Obj(),
		utiltestingapi.MakePodSetAssignment("second").Count(3).TopologyAssignment(
			utiltestingapi.MakeTopologyAssignment([]string{"rack"}).Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"r2"}, 3).Obj()).Obj()).Obj(),
	).Obj())
	replaced := base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("first").Count(2).TopologyAssignment(
			utiltestingapi.MakeTopologyAssignment([]string{"rack"}).Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"r2"}, 2).Obj()).Obj()).Obj(),
		utiltestingapi.MakePodSetAssignment("second").Count(3).TopologyAssignment(
			utiltestingapi.MakeTopologyAssignment([]string{"rack"}).Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"r2"}, 3).Obj()).Obj()).Obj(),
	).Obj())
	delayed := base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(
		utiltestingapi.MakePodSetAssignment("first").Count(2).DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
		utiltestingapi.MakePodSetAssignment("second").Count(3).DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).Obj(),
	).Obj())
	cases := map[string]struct {
		before, after *kueue.Workload
		featureGates  map[featuregate.Feature]bool
		wantErrs      field.ErrorList
	}{
		"no-op update remains allowed": {before: base.Clone().Obj(), after: base.Clone().Obj()},
		"gate-off finalizer removal is allowed": {
			before: base.Clone().Finalizers(kueue.ResourceInUseFinalizerName).Obj(), after: base.Clone().Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASIndependentPodSetGroups: false},
		},
		"gate-off deactivation is allowed": {
			before: base.Clone().Obj(), after: base.Clone().Active(false).Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASIndependentPodSetGroups: false},
		},
		"unchanged legacy invalid required levels do not prevent gate-off draining": {
			before: base.Clone().PodSets(*first.Clone().RequiredTopologyRequest("bad label").Obj(), *second.Clone().Obj()).Obj(),
			after: base.Clone().PodSets(*first.Clone().RequiredTopologyRequest("bad label").Obj(), *second.Clone().Obj()).
				Active(false).Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASIndependentPodSetGroups: false},
		},
		"enabling an incompatible gate does not block lifecycle updates": {
			before: base.Clone().Obj(), after: base.Clone().Active(false).Obj(),
			featureGates: map[featuregate.Feature]bool{features.SchedulerLibraryIntegration: true, features.KueueDRAIntegrationExtendedResource: true},
		},
		"all member templates are immutable before admission": {
			before:   base.Clone().Obj(),
			after:    base.Clone().PodSets(*first.Clone().NodeSelector(map[string]string{"node": "changed"}).Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Invalid(field.NewPath("spec", "podSets"), nil, "")},
		},
		"counts are immutable before admission": {
			before: base.Clone().Obj(),
			after: base.Clone().PodSets(*utiltestingapi.MakePodSet("first", 4).PodSetGroup("group").
				RequiredTopologyRequest("rack").GroupRequiredTopologyRequest("block").Obj(), *second.Clone().Obj()).Obj(),
			wantErrs: field.ErrorList{field.Invalid(field.NewPath("spec", "podSets"), nil, "")},
		},
		"membership cannot be replaced": {
			before: base.Clone().Obj(),
			after: base.Clone().PodSets(*first.Clone().Obj(), *utiltestingapi.MakePodSet("third", 3).PodSetGroup("group").
				RequiredTopologyRequest("rack").GroupRequiredTopologyRequest("block").Obj()).Obj(),
			wantErrs: field.ErrorList{field.Invalid(field.NewPath("spec", "podSets"), nil, "")},
		},
		"group required level is immutable": {
			before: base.Clone().Obj(),
			after: base.Clone().PodSets(*first.Clone().GroupRequiredTopologyRequest("other").Obj(),
				*second.Clone().GroupRequiredTopologyRequest("other").Obj()).Obj(),
			wantErrs: field.ErrorList{field.Invalid(field.NewPath("spec", "podSets"), nil, "")},
		},
		"removing opt-in is rejected even before admission with the gate off": {
			before: base.Clone().Obj(),
			after: base.Clone().PodSets(*utiltestingapi.MakePodSet("first", 2).PodSetGroup("group").RequiredTopologyRequest("rack").Obj(),
				*utiltestingapi.MakePodSet("second", 3).PodSetGroup("group").RequiredTopologyRequest("rack").Obj()).Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASIndependentPodSetGroups: false},
			wantErrs:     field.ErrorList{field.Invalid(field.NewPath("spec", "podSets"), nil, "")},
		},
		"adding opt-in to an existing Workload is rejected": {
			before: utiltestingapi.MakeWorkload("wl", "ns").Obj(), after: base.Clone().Obj(),
			wantErrs: field.ErrorList{field.Invalid(field.NewPath("spec", "podSets"), nil, "")},
		},
		"unrelated PodSets also become immutable": {
			before:   base.Clone().PodSets(*first.Clone().Obj(), *second.Clone().Obj(), *utiltestingapi.MakePodSet("other", 1).Obj()).Obj(),
			after:    base.Clone().PodSets(*first.Clone().Obj(), *second.Clone().Obj(), *utiltestingapi.MakePodSet("other", 2).Obj()).Obj(),
			wantErrs: field.ErrorList{field.Invalid(field.NewPath("spec", "podSets"), nil, "")},
		},
		"existing topology assignment cannot be replaced": {
			before: placed.Clone().Obj(), after: replaced.Clone().Obj(),
			wantErrs: field.ErrorList{field.Invalid(field.NewPath("status", "admission", "podSetAssignments").Index(0).Child("topologyAssignment"), nil, "")},
		},
		"existing topology assignment remains immutable with the gate disabled": {
			before: placed.Clone().Obj(), after: replaced.Clone().Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASIndependentPodSetGroups: false},
			wantErrs:     field.ErrorList{field.Invalid(field.NewPath("status", "admission", "podSetAssignments").Index(0).Child("topologyAssignment"), nil, "")},
		},
		"assignment identity is its name rather than list position": {
			before: placed.Clone().Obj(),
			after: base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(
				placed.Status.Admission.PodSetAssignments[1],
				placed.Status.Admission.PodSetAssignments[0],
			).Obj()).Obj(),
			wantErrs: field.ErrorList{field.Invalid(field.NewPath("status", "admission"), nil, "")},
		},
		"replacement is checked by name before admission mutation": {
			before: placed.Clone().Obj(),
			after: base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(
				placed.Status.Admission.PodSetAssignments[1],
				replaced.Status.Admission.PodSetAssignments[0],
			).Obj()).Obj(),
			wantErrs: field.ErrorList{
				field.Invalid(field.NewPath("status", "admission", "podSetAssignments").Index(1).Child("topologyAssignment"), nil, ""),
				field.Invalid(field.NewPath("status", "admission"), nil, ""),
			},
		},
		"existing topology assignment cannot be cleared while admission remains": {
			before: placed.Clone().Obj(), after: delayed.Clone().Obj(),
			wantErrs: field.ErrorList{
				field.Invalid(field.NewPath("status", "admission", "podSetAssignments").Index(0).Child("topologyAssignment"), nil, ""),
				field.Invalid(field.NewPath("status", "admission", "podSetAssignments").Index(1).Child("topologyAssignment"), nil, ""),
			},
		},
		"delayed first placement is allowed": {before: delayed.Clone().Obj(), after: placed.Clone().Obj()},
		"initial admission is allowed":       {before: base.Clone().Obj(), after: placed.Clone().Obj()},
		"clearing admission is allowed even with the gate off": {
			before: placed.Clone().ReserveQuotaAt(placed.Status.Admission, time.Unix(1, 0)).Obj(), after: base.Clone().Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASIndependentPodSetGroups: false},
		},
		"new admission check template updates are rejected": {
			before: base.Clone().Obj(),
			after: base.Clone().AdmissionCheck(kueue.AdmissionCheckState{Name: "check",
				PodSetUpdates: []kueue.PodSetUpdate{{Name: "first", NodeSelector: map[string]string{"node": "changed"}}}}).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(field.NewPath("status", "admissionChecks").Index(0).Child("podSetUpdates"), "")},
		},
		"unchanged legacy admission check updates do not prevent draining": {
			before: base.Clone().AdmissionCheck(kueue.AdmissionCheckState{Name: "check",
				PodSetUpdates: []kueue.PodSetUpdate{{Name: "first", NodeSelector: map[string]string{"node": "changed"}}}}).Obj(),
			after: base.Clone().Active(false).AdmissionCheck(kueue.AdmissionCheckState{Name: "check",
				PodSetUpdates: []kueue.PodSetUpdate{{Name: "first", NodeSelector: map[string]string{"node": "changed"}}}}).Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASIndependentPodSetGroups: false},
		},
		"unchanged reclaimable Pods do not block lifecycle updates": {
			before:       base.Clone().ReclaimablePods(kueue.ReclaimablePod{Name: "first", Count: 1}).Obj(),
			after:        base.Clone().Active(false).ReclaimablePods(kueue.ReclaimablePod{Name: "first", Count: 1}).Obj(),
			featureGates: map[featuregate.Feature]bool{features.TASIndependentPodSetGroups: false},
		},
		"new reclaimable Pods are rejected": {
			before: base.Clone().Obj(), after: base.Clone().ReclaimablePods(kueue.ReclaimablePod{Name: "first", Count: 1}).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(field.NewPath("status", "reclaimablePods").Index(0), "")},
		},
		"elastic mode cannot be added after creation": {
			before: base.Clone().Obj(), after: base.Clone().Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).Obj(),
			wantErrs: field.ErrorList{field.Forbidden(field.NewPath("metadata", "annotations").Key(workloadslicing.EnabledAnnotationKey), "")},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			got := ValidateWorkloadUpdate(tc.after, tc.before)
			if diff := cmp.Diff(tc.wantErrs, got, cmpopts.EquateEmpty(), cmpopts.IgnoreFields(field.Error{}, "Detail", "BadValue")); diff != "" {
				t.Errorf("ValidateWorkloadUpdate() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
