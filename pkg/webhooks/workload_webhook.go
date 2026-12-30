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
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/admissioncheck"
	"sigs.k8s.io/kueue/pkg/util/podset"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	utiltolerations "sigs.k8s.io/kueue/pkg/util/tolerations"
	"sigs.k8s.io/kueue/pkg/util/webhook"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

type WorkloadWebhook struct{}

func setupWebhookForWorkload(mgr ctrl.Manager, roleTracker *roletracker.RoleTracker) error {
	wh := &WorkloadWebhook{}
	return ctrl.NewWebhookManagedBy(mgr, &kueue.Workload{}).
		WithDefaulter(wh).
		WithValidator(wh).
		WithLogConstructor(roletracker.WebhookLogConstructor(roleTracker)).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-kueue-x-k8s-io-v1beta2-workload,mutating=true,failurePolicy=fail,sideEffects=None,groups=kueue.x-k8s.io,resources=workloads,verbs=create,versions=v1beta2,name=mworkload.kb.io,admissionReviewVersions=v1

var _ admission.Defaulter[*kueue.Workload] = &WorkloadWebhook{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the type
func (w *WorkloadWebhook) Default(ctx context.Context, wl *kueue.Workload) error {
	log := ctrl.LoggerFrom(ctx).WithName("workload-webhook")
	log.V(5).Info("Applying defaults")

	// Drop minCounts unless a feature that honors them is enabled for this Workload: classic
	// PartialAdmission, or elastic partial scale-up (KEP-12100) for elastic jobs. minCounts of a
	// disabled feature must not reach the scheduler.
	if !workload.MinCountsUsable(wl) {
		for i := range wl.Spec.PodSets {
			wl.Spec.PodSets[i].MinCount = nil
		}
	}

	return nil
}

// +kubebuilder:webhook:path=/validate-kueue-x-k8s-io-v1beta2-workload,mutating=false,failurePolicy=fail,sideEffects=None,groups=kueue.x-k8s.io,resources=workloads;workloads/status,verbs=create;update,versions=v1beta2,name=vworkload.kb.io,admissionReviewVersions=v1

var _ admission.Validator[*kueue.Workload] = &WorkloadWebhook{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *WorkloadWebhook) ValidateCreate(ctx context.Context, wl *kueue.Workload) (admission.Warnings, error) {
	log := ctrl.LoggerFrom(ctx).WithName("workload-webhook")
	log.V(5).Info("Validating create")
	return nil, ValidateWorkload(wl, nil).ToAggregate()
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type
func (w *WorkloadWebhook) ValidateUpdate(ctx context.Context, oldWL, newWL *kueue.Workload) (admission.Warnings, error) {
	log := ctrl.LoggerFrom(ctx).WithName("workload-webhook")
	log.V(5).Info("Validating update")
	if reservesQuotaWithoutAdmission(oldWL) && reservesQuotaWithoutAdmission(newWL) {
		// An update that introduces this is refused and says so, so the one
		// worth a trace is the one that was already like this and goes through.
		log.V(3).Info("Workload already reserves quota with no admission recorded, letting the update through so it can converge")
	}
	return nil, ValidateWorkloadUpdate(newWL, oldWL).ToAggregate()
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type
func (w *WorkloadWebhook) ValidateDelete(_ context.Context, _ *kueue.Workload) (admission.Warnings, error) {
	return nil, nil
}

// ValidateWorkload validates obj. On update, oldObj is the workload's previous
// state; it is nil on create. Several checks compare against it so that an
// unchanged legacy value does not block the update that would let the object
// converge, for example a stale reclaimable count (kueue#12670), a negative
// quantity (kueue#14373) or invalid PodSet template metadata.
func ValidateWorkload(obj, oldObj *kueue.Workload) field.ErrorList {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")

	variableCountPodSets := 0
	for i := range obj.Spec.PodSets {
		ps := &obj.Spec.PodSets[i]
		psPath := specPath.Child("podSets").Index(i)
		var oldPS *kueue.PodSet
		if oldObj != nil {
			oldPS = podset.FindPodSetByName(oldObj.Spec.PodSets, ps.Name)
		}
		allErrs = append(allErrs, validatePodSet(ps, oldPS, psPath)...)
		allErrs = append(allErrs, validatePodSetOverhead(ps, oldPS, psPath.Child("template", "spec", "overhead"))...)
		if ps.MinCount != nil {
			variableCountPodSets++
		}
	}

	allErrs = append(allErrs, validateTopologySpreading(obj, oldObj)...)
	allErrs = append(allErrs, validateTASSlicedGroupMembership(obj, oldObj)...)

	// KEP-12100: elastic partial scale-up allows elastic Workloads to use minCount podSets,
	// so both checks below are skipped for them.
	elasticPartialScaleUp := features.Enabled(features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp) &&
		workloadslicing.Enabled(obj)

	if variableCountPodSets > 1 && !elasticPartialScaleUp {
		allErrs = append(allErrs, field.Invalid(specPath.Child("podSets"), variableCountPodSets, "at most one podSet can use minCount"))
	}

	if variableCountPodSets > 0 && !elasticPartialScaleUp && workloadslicing.Enabled(obj) {
		allErrs = append(allErrs, field.Invalid(specPath.Child("podSets"), variableCountPodSets, "partial admission and elastic job cannot be used together"))
	}

	statusPath := field.NewPath("status")
	if workload.HasQuotaReservation(obj) {
		allErrs = append(allErrs, validateAdmission(obj, oldObj, statusPath.Child("admission"))...)
	}

	allErrs = append(allErrs, metav1validation.ValidateConditions(obj.Status.Conditions, statusPath.Child("conditions"))...)
	allErrs = append(allErrs, validateReclaimablePods(obj, oldObj, statusPath.Child("reclaimablePods"))...)
	allErrs = append(allErrs, validateAdmissionChecks(obj, oldObj, statusPath.Child("admissionChecks"))...)

	if features.Enabled(features.AdmissionGatedBy) {
		allErrs = append(allErrs, webhook.ValidateAdmissionGatedByAnnotationOnCreate(obj)...)
	}

	return allErrs
}

func validatePodSet(ps, oldPs *kueue.PodSet, path *field.Path) field.ErrorList {
	var allErrs field.ErrorList

	// validate metadata labels and annotations
	if features.Enabled(features.WorkloadValidationForPodSetMetadata) {
		// On update, validate a labels or annotations map only when it differs
		// from the one in the old PodSet of the same name (see ValidateWorkload).
		// Compare whole maps, not entries, because ValidateAnnotations also limits
		// the total size of the map: a changed map must be valid as a whole.
		if oldPs == nil || !maps.Equal(ps.Template.Labels, oldPs.Template.Labels) {
			allErrs = append(allErrs, metav1validation.ValidateLabels(ps.Template.Labels, path.Child("template", "metadata", "labels"))...)
		}
		if oldPs == nil || !maps.Equal(ps.Template.Annotations, oldPs.Template.Annotations) {
			allErrs = append(allErrs, apivalidation.ValidateAnnotations(ps.Template.Annotations, path.Child("template", "metadata", "annotations"))...)
		}
	}

	var oldInitContainers, oldContainers []corev1.Container
	var oldPodResources *corev1.ResourceRequirements
	if oldPs != nil {
		oldInitContainers = oldPs.Template.Spec.InitContainers
		oldContainers = oldPs.Template.Spec.Containers
		oldPodResources = oldPs.Template.Spec.Resources
	}

	// validate initContainers
	icPath := path.Child("template", "spec", "initContainers")
	for ci := range ps.Template.Spec.InitContainers {
		c := &ps.Template.Spec.InitContainers[ci]
		allErrs = append(allErrs, validateContainer(c, containerByName(oldInitContainers, c.Name), icPath.Index(ci))...)
	}
	// validate containers
	cPath := path.Child("template", "spec", "containers")
	for ci := range ps.Template.Spec.Containers {
		c := &ps.Template.Spec.Containers[ci]
		allErrs = append(allErrs, validateContainer(c, containerByName(oldContainers, c.Name), cPath.Index(ci))...)
	}
	// validate pod-level resources
	if ps.Template.Spec.Resources != nil {
		resPath := path.Child("template", "spec", "resources")
		var oldRequests, oldLimits corev1.ResourceList
		if oldPodResources != nil {
			oldRequests = oldPodResources.Requests
			oldLimits = oldPodResources.Limits
		}
		allErrs = append(allErrs, validateResourceList(ps.Template.Spec.Resources.Requests, oldRequests, resPath.Child("requests"))...)
		allErrs = append(allErrs, validateResourceList(ps.Template.Spec.Resources.Limits, oldLimits, resPath.Child("limits"))...)
	}
	allErrs = append(allErrs, validateTASSliceSize(ps.TopologyRequest, path.Child("topologyRequest"))...)
	var oldTR *kueue.PodSetTopologyRequest
	if oldPs != nil {
		oldTR = oldPs.TopologyRequest
	}
	allErrs = append(allErrs, validateTASGroupedPodSetSlicing(ps.TopologyRequest, oldTR, path.Child("topologyRequest"))...)

	if features.Enabled(features.TASRejectFalseUnconstrainedTopology) &&
		ps.TopologyRequest != nil && ps.TopologyRequest.Unconstrained != nil && !*ps.TopologyRequest.Unconstrained {
		allErrs = append(allErrs, field.Invalid(path.Child("topologyRequest", "unconstrained"), false, "must be true"))
	}

	return allErrs
}

// validatePodSetOverhead rejects negative pod overhead, which is added to the
// PodSet requests that quota is charged for. On update, an entry unchanged from
// the old PodSet with the same name is allowed, so Workloads that already carry
// a negative overhead can still be updated, e.g. to remove Kueue's finalizer.
func validatePodSetOverhead(ps, oldPS *kueue.PodSet, path *field.Path) field.ErrorList {
	if !features.Enabled(features.WorkloadValidateResourcesAreNonNegative) {
		return nil
	}
	var allErrs field.ErrorList
	for name, quantity := range ps.Template.Spec.Overhead {
		if oldPS != nil {
			if oldQuantity, found := oldPS.Template.Spec.Overhead[name]; found && oldQuantity.Equal(quantity) {
				continue
			}
		}
		allErrs = append(allErrs, validateResourceQuantity(quantity, path.Key(string(name)))...)
	}
	return allErrs
}

func validateContainer(c, old *corev1.Container, path *field.Path) field.ErrorList {
	var oldRequests, oldLimits corev1.ResourceList
	if old != nil {
		oldRequests = old.Resources.Requests
		oldLimits = old.Resources.Limits
	}
	requestErrors := validateResourceList(c.Resources.Requests, oldRequests, path.Child("resources", "requests"))
	limitErrors := validateResourceList(c.Resources.Limits, oldLimits, path.Child("resources", "limits"))
	return append(requestErrors, limitErrors...)
}

// containerByName returns the previous container with the same name, if any.
// Identity is the name, not the slice position: reordering would otherwise
// refuse an unchanged leftover, and a replacement at the same index would
// inherit the exemption (kueue#14373). An empty name matches an empty name:
// the CRD allows it, and names are unique within the list.
func containerByName(containers []corev1.Container, name string) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}

// validateResourceList rejects the reserved pods key and, when enabled, negative quantities.
// Entries that are already on the object unchanged are left alone: refusing them
// again would block the updates that write a condition, deactivate, or drop the
// finalizer (kueue#14373).
func validateResourceList(resources, old corev1.ResourceList, path *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	for name, quantity := range resources {
		// Unchanged quantities, including a reserved pods key already on the object,
		// are skipped so lifecycle updates can proceed (same grandfathering intent as
		// leftover negative requests).
		if before, carried := old[name]; carried && before.Equal(quantity) {
			continue
		}
		if name == corev1.ResourcePods {
			allErrs = append(allErrs, field.Invalid(path.Key(string(name)), corev1.ResourcePods, "the key is reserved for internal kueue use"))
		}
		if features.Enabled(features.WorkloadValidateResourcesAreNonNegative) {
			allErrs = append(allErrs, validateResourceQuantity(quantity, path.Key(string(name)))...)
		}
	}
	return allErrs
}

func validateAdmissionChecks(obj, oldObj *kueue.Workload, basePath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	for i := range obj.Status.AdmissionChecks {
		acs := &obj.Status.AdmissionChecks[i]
		psuPath := basePath.Index(i).Child("podSetUpdates")
		allErrs = append(allErrs, validatePodSetUpdates(acs, obj, psuPath)...)
		allErrs = append(allErrs, validateUniquePodSetUpdates(acs, oldObj, psuPath)...)
	}
	return allErrs
}

// validateUniquePodSetUpdates rejects a second podSetUpdates entry for the same
// PodSet, because some consumers apply only the first entry for a PodSet and
// others apply all of them. On update, a list unchanged from the old admission
// check with the same name is allowed, so Workloads that already carry repeats
// can still be updated, e.g. to remove Kueue's finalizer.
func validateUniquePodSetUpdates(acs *kueue.AdmissionCheckState, oldObj *kueue.Workload, path *field.Path) field.ErrorList {
	if !features.Enabled(features.WorkloadValidateUniquePodSetUpdates) {
		return nil
	}
	if oldObj != nil {
		if oldAcs := admissioncheck.FindAdmissionCheck(oldObj.Status.AdmissionChecks, acs.Name); oldAcs != nil && equality.Semantic.DeepEqual(oldAcs.PodSetUpdates, acs.PodSetUpdates) {
			return nil
		}
	}
	var allErrs field.ErrorList
	seen := sets.New[kueue.PodSetReference]()
	for i := range acs.PodSetUpdates {
		name := acs.PodSetUpdates[i].Name
		if seen.Has(name) {
			allErrs = append(allErrs, field.Duplicate(path.Index(i).Child("name"), name))
		}
		seen.Insert(name)
	}
	return allErrs
}

func validatePodSetUpdates(acs *kueue.AdmissionCheckState, obj *kueue.Workload, basePath *field.Path) field.ErrorList {
	var allErrs field.ErrorList

	knowPodSets := sets.New(utilslices.Map(obj.Spec.PodSets, func(ps *kueue.PodSet) kueue.PodSetReference {
		return ps.Name
	})...)

	for i := range acs.PodSetUpdates {
		psu := &acs.PodSetUpdates[i]
		psuPath := basePath.Index(i)
		if !knowPodSets.Has(psu.Name) {
			allErrs = append(allErrs, field.NotSupported(psuPath.Child("name"), psu.Name, sets.List(knowPodSets)))
		}
		allErrs = append(allErrs, validateTolerations(psu.Tolerations, psuPath.Child("tolerations"))...)
		allErrs = append(allErrs, apivalidation.ValidateAnnotations(psu.Annotations, psuPath.Child("annotations"))...)
		allErrs = append(allErrs, metav1validation.ValidateLabels(psu.NodeSelector, psuPath.Child("nodeSelector"))...)
		allErrs = append(allErrs, metav1validation.ValidateLabels(psu.Labels, psuPath.Child("labels"))...)
	}
	return allErrs
}

func validateImmutablePodSetUpdates(newObj, oldObj *kueue.Workload, basePath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	newAcs := utilslices.ToRefMap(newObj.Status.AdmissionChecks, func(f *kueue.AdmissionCheckState) kueue.AdmissionCheckReference { return f.Name })
	for i := range oldObj.Status.AdmissionChecks {
		oldAc := &oldObj.Status.AdmissionChecks[i]
		newAc, found := newAcs[oldAc.Name]
		if !found {
			continue
		}
		if oldAc.State == kueue.CheckStateReady && newAc.State == kueue.CheckStateReady {
			allErrs = append(allErrs, apivalidation.ValidateImmutableField(newAc.PodSetUpdates, oldAc.PodSetUpdates, basePath.Index(i).Child("podSetUpdates"))...)
		}
	}
	return allErrs
}

// validateTolerations is extracted from git.k8s.io/kubernetes/pkg/apis/core/validation/validation.go
// we do not import it as dependency, see the comment:
// https://github.com/kubernetes/kubernetes/issues/79384#issuecomment-505627280
func validateTolerations(tolerations []corev1.Toleration, fldPath *field.Path) field.ErrorList {
	var allErrors field.ErrorList
	for i, toleration := range tolerations {
		idxPath := fldPath.Index(i)
		// validate the toleration key
		if len(toleration.Key) > 0 {
			allErrors = append(allErrors, metav1validation.ValidateLabelName(toleration.Key, idxPath.Child("key"))...)
		}
	}
	return allErrors
}

// reservesQuotaWithoutAdmission reports a Workload carrying the QuotaReserved
// condition with no status.admission.
func reservesQuotaWithoutAdmission(wl *kueue.Workload) bool {
	return wl != nil && workload.HasQuotaReservation(wl) && wl.Status.Admission == nil
}

// validateAdmission is reached on the QuotaReserved condition rather than on the
// field, so it has to answer for a Workload that carries one without the other.
func validateAdmission(obj, oldObj *kueue.Workload, path *field.Path) field.ErrorList {
	admission := obj.Status.Admission
	if admission == nil {
		// One that was already like this goes through, so it can converge and be
		// removed, the way validateReclaimablePods lets a stale count through.
		if reservesQuotaWithoutAdmission(oldObj) {
			return nil
		}
		return field.ErrorList{field.Required(path, "must be set while the QuotaReserved condition is true")}
	}
	var allErrs field.ErrorList

	names := sets.New[kueue.PodSetReference]()
	for _, ps := range obj.Spec.PodSets {
		names.Insert(ps.Name)
	}
	assignmentsPath := path.Child("podSetAssignments")
	for i, ps := range admission.PodSetAssignments {
		psaPath := assignmentsPath.Index(i)
		if !names.Has(ps.Name) {
			allErrs = append(allErrs, field.NotFound(psaPath.Child("name"), ps.Name))
		}
		if count := ptr.Deref(ps.Count, 0); count > 0 {
			for k, v := range ps.ResourceUsage {
				if resources.AmountFromQuantity(k, v).RemInt64(int64(count)).Sign() != 0 {
					allErrs = append(allErrs, field.Invalid(psaPath.Child("resourceUsage").Key(string(k)), v, fmt.Sprintf("is not a multiple of %d", count)))
				}
			}
		}
	}

	return allErrs
}

// validateReclaimablePods checks that each reclaimable count refers to a real
// podSet and doesn't exceed that podSet's size. For elastic workloads it allows
// a count that is temporarily over the limit after a scale down, so the job can
// converge instead of getting stuck (see kueue#12670).
func validateReclaimablePods(obj, oldObj *kueue.Workload, basePath *field.Path) field.ErrorList {
	if len(obj.Status.ReclaimablePods) == 0 {
		return nil
	}
	knowPodSets := make(map[kueue.PodSetReference]*kueue.PodSet, len(obj.Spec.PodSets))
	knowPodSetNames := make([]kueue.PodSetReference, len(obj.Spec.PodSets))
	for i := range obj.Spec.PodSets {
		name := obj.Spec.PodSets[i].Name
		knowPodSets[name] = &obj.Spec.PodSets[i]
		knowPodSetNames[i] = name
	}

	// isPreexistingStaleCount reports whether this reclaimable entry is unchanged
	// from the previous state. A count that exceeds its podSet's size but hasn't
	// changed is a stale value left by an elastic scale down, so we let it converge
	// instead of rejecting it (kueue#12670). A new or changed count is still checked.
	isPreexistingStaleCount := func(rp *kueue.ReclaimablePod) bool {
		if oldObj == nil || !workloadslicing.Enabled(obj) {
			return false
		}
		return slices.ContainsFunc(oldObj.Status.ReclaimablePods, func(old kueue.ReclaimablePod) bool {
			return old.Name == rp.Name && old.Count == rp.Count
		})
	}

	var ret field.ErrorList
	for i := range obj.Status.ReclaimablePods {
		rps := &obj.Status.ReclaimablePods[i]
		ps, found := knowPodSets[rps.Name]
		rpsPath := basePath.Key(string(rps.Name))
		if !found {
			ret = append(ret, field.NotSupported(rpsPath.Child("name"), rps.Name, knowPodSetNames))
		} else if rps.Count > ps.Count && !isPreexistingStaleCount(rps) {
			ret = append(ret, field.Invalid(rpsPath.Child("count"), rps.Count, fmt.Sprintf("should be less or equal to %d", ps.Count)))
		}
	}
	return ret
}

func ValidateWorkloadUpdate(newObj, oldObj *kueue.Workload) field.ErrorList {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")
	statusPath := field.NewPath("status")
	allErrs = append(allErrs, ValidateWorkload(newObj, oldObj)...)

	if workload.HasQuotaReservation(oldObj) {
		allowMinCountReduction := workload.CanReduceMinCountOnScaleDown(oldObj) && workload.IsElasticWorkload(newObj)
		allErrs = append(allErrs, validateImmutablePodSets(newObj.Spec.PodSets, oldObj.Spec.PodSets, specPath.Child("podSets"), allowMinCountReduction)...)
	}
	if workload.HasQuotaReservation(newObj) && workload.HasQuotaReservation(oldObj) {
		allErrs = append(allErrs, validateReclaimablePodsUpdate(newObj, oldObj, field.NewPath("status", "reclaimablePods"))...)
	}
	allErrs = append(allErrs, validateAdmissionUpdate(newObj, oldObj, field.NewPath("status", "admission"))...)
	allErrs = append(allErrs, validateImmutablePodSetUpdates(newObj, oldObj, statusPath.Child("admissionChecks"))...)
	allErrs = append(allErrs, validateClusterNameUpdate(newObj, oldObj, statusPath)...)

	if features.Enabled(features.AdmissionGatedBy) {
		allErrs = append(allErrs, webhook.ValidateAdmissionGatedByAnnotationOnUpdate(oldObj, newObj)...)
	}

	return allErrs
}

// validateAdmissionUpdate validates that admission can be set or unset, but the
// fields within can't change. The Workloads are needed for the PodSet floors.
func validateAdmissionUpdate(newObj, oldObj *kueue.Workload, path *field.Path) field.ErrorList {
	new, old := newObj.Status.Admission, oldObj.Status.Admission
	if old == nil || new == nil {
		return nil
	}
	var allErrs field.ErrorList
	if features.Enabled(features.TopologyAwareScheduling) {
		if len(new.PodSetAssignments) != len(old.PodSetAssignments) {
			return apivalidation.ValidateImmutableField(new, old, path)
		}
		// Allow to update (set) TopologyAssignments
		for i := range new.PodSetAssignments {
			old.PodSetAssignments[i].TopologyAssignment = new.PodSetAssignments[i].TopologyAssignment
			old.PodSetAssignments[i].DelayedTopologyRequest = new.PodSetAssignments[i].DelayedTopologyRequest
		}
	}
	if len(new.PodSetAssignments) == len(old.PodSetAssignments) {
		partialPreemptionEnabled := features.Enabled(features.PartialPreemption)
		for i := range new.PodSetAssignments {
			np := &new.PodSetAssignments[i]
			op := &old.PodSetAssignments[i]
			if !partialPreemptionEnabled {
				op.PartialPreemption = np.PartialPreemption
				continue
			}

			// The partial-preemption status is owned by Kueue and only meaningful for a
			// Workload that opted in. For any other Workload nothing here is excused from
			// the immutability check below, so a forged target cannot unlock the release
			// exception.
			if !workload.IsPartialPreemptionJob(newObj) {
				continue
			}
			oldCount := ptr.Deref(op.Count, 0)
			var oldRetained int32
			oldHasTarget := op.PartialPreemption != nil && op.PartialPreemption.RetainedCount != nil
			hasPendingPartialPreemption := false
			if oldHasTarget {
				oldRetained = *op.PartialPreemption.RetainedCount
				hasPendingPartialPreemption = oldRetained < oldCount
			}
			if np.PartialPreemption != nil && np.PartialPreemption.RetainedCount != nil {
				newRetained := *np.PartialPreemption.RetainedCount
				if newRetained > ptr.Deref(np.Count, 0) {
					allErrs = append(allErrs, field.Invalid(
						path.Child("podSetAssignments").Index(i).Child("partialPreemption", "retainedCount"),
						newRetained,
						fmt.Sprintf("should be less than or equal to count (%d)", ptr.Deref(np.Count, 0))))
					continue
				}
				// The target may not shrink the PodSet below its configured floor.
				if floor, ok := workload.PreemptionMinRetainedCount(newObj, np.Name); ok && newRetained < floor {
					allErrs = append(allErrs, field.Invalid(
						path.Child("podSetAssignments").Index(i).Child("partialPreemption", "retainedCount"),
						newRetained,
						fmt.Sprintf("should be greater than or equal to minRetainedCount (%d)", floor)))
					continue
				}
				// Kueue only ever lowers a target to request further scale-down; raising it
				// back could restore a stale value over a newer one.
				if oldHasTarget && newRetained > oldRetained {
					allErrs = append(allErrs, field.Invalid(
						path.Child("podSetAssignments").Index(i).Child("partialPreemption", "retainedCount"),
						newRetained,
						fmt.Sprintf("should not be greater than the current retainedCount (%d)", oldRetained)))
					continue
				}
			} else if oldHasTarget {
				// The retainedCount field is not cleared after release; it stays set and is
				// ignored once count equals it.
				allErrs = append(allErrs, field.Forbidden(
					path.Child("podSetAssignments").Index(i).Child("partialPreemption"),
					"retainedCount cannot be cleared once set"))
				continue
			}
			// Kueue owns the target and may lower it to request further scale-down.
			op.PartialPreemption = np.PartialPreemption
			// On release, count and resourceUsage may decrease only for a pending
			// request, only down to the retained count, and in proportion to each
			// other: the expected usage is the per-Pod usage times the new count, the
			// same scaling releaseReclaimedQuota applies. An unchanged count may not
			// rewrite resourceUsage; anything else is rejected as immutable below.
			newCount := ptr.Deref(np.Count, 0)
			if hasPendingPartialPreemption && newCount < oldCount && newCount >= oldRetained {
				expectedUsage := resources.NewRequestsFromResourceList(op.ResourceUsage)
				expectedUsage.Divide(int64(oldCount))
				expectedUsage.Mul(int64(newCount))
				if resources.Equal(resources.NewRequestsFromResourceList(np.ResourceUsage), expectedUsage) {
					op.Count = np.Count
					op.ResourceUsage = np.ResourceUsage
				}
			}
		}
	}
	return append(allErrs, apivalidation.ValidateImmutableField(new, old, path)...)
}

// validateReclaimablePodsUpdate validates that the reclaimable counts do not decrease, this should be checked
// while the workload is admitted.
func validateReclaimablePodsUpdate(newObj, oldObj *kueue.Workload, basePath *field.Path) field.ErrorList {
	if workload.ReclaimablePodsAreEqual(newObj.Status.ReclaimablePods, oldObj.Status.ReclaimablePods) {
		return nil
	}

	if len(oldObj.Status.ReclaimablePods) == 0 {
		return nil
	}

	knowPodSets := make(map[kueue.PodSetReference]*kueue.ReclaimablePod, len(oldObj.Status.ReclaimablePods))
	for i := range oldObj.Status.ReclaimablePods {
		name := oldObj.Status.ReclaimablePods[i].Name
		knowPodSets[name] = &oldObj.Status.ReclaimablePods[i]
	}

	// A reclaimable count may legitimately decrease or be removed for a podSet
	// that was scaled down, since its count is re-derived for the smaller
	// podSet (see kueue#12670 and kueue#12958).
	scaledDownPodSets := scaledDownPodSetNames(newObj)

	var ret field.ErrorList
	newNames := sets.New[kueue.PodSetReference]()
	for i := range newObj.Status.ReclaimablePods {
		newCount := &newObj.Status.ReclaimablePods[i]
		newNames.Insert(newCount.Name)
		if !workload.HasQuotaReservation(newObj) && newCount.Count == 0 {
			continue
		}
		oldCount, found := knowPodSets[newCount.Name]
		if found && newCount.Count < oldCount.Count && !scaledDownPodSets.Has(newCount.Name) {
			ret = append(ret, field.Invalid(basePath.Key(string(newCount.Name)).Child("count"), newCount.Count, fmt.Sprintf("cannot be less than %d", oldCount.Count)))
		}
	}

	for name := range knowPodSets {
		if workload.HasQuotaReservation(newObj) && !newNames.Has(name) && !scaledDownPodSets.Has(name) {
			ret = append(ret, field.Required(basePath.Key(string(name)), "cannot be removed"))
		}
	}
	return ret
}

// scaledDownPodSetNames returns the set of podSet names whose current count is
// below the count granted at admission, i.e. those that have been scaled down.
// Only meaningful for elastic workloads; returns empty otherwise.
func scaledDownPodSetNames(wl *kueue.Workload) sets.Set[kueue.PodSetReference] {
	scaledDown := sets.New[kueue.PodSetReference]()
	if !workloadslicing.Enabled(wl) || wl.Status.Admission == nil {
		return scaledDown
	}
	currentSizes := workload.ExtractPodSetCountsFromWorkload(wl)
	for i := range wl.Status.Admission.PodSetAssignments {
		psa := &wl.Status.Admission.PodSetAssignments[i]
		if psa.Count != nil && *psa.Count > currentSizes[psa.Name] {
			scaledDown.Insert(psa.Name)
		}
	}
	return scaledDown
}

// validateImmutablePodSet allows scale-down count changes, accompanying minimum
// reductions when allowed, and added tolerations.
func validateImmutablePodSet(new, old kueue.PodSet, path *field.Path, allowMinCountReduction bool) field.ErrorList {
	if features.Enabled(features.ElasticJobsViaWorkloadSlices) && new.Count < old.Count {
		// Allow scale-down for elastic jobs.
		if allowMinCountReduction && old.MinCount != nil && *old.MinCount > new.Count &&
			new.MinCount != nil && *new.MinCount == new.Count {
			new.MinCount = old.MinCount
		}
		new.Count = old.Count
	}
	if features.Enabled(features.AllowAddingPodTemplateTolerations) && utiltolerations.ContainsAll(new.Template.Spec.Tolerations, old.Template.Spec.Tolerations) {
		// Allow adding tolerations: the pods still tolerate the taints of the
		// assigned nodes, so the admission stays valid.
		new.Template.Spec.Tolerations = old.Template.Spec.Tolerations
	}
	return apivalidation.ValidateImmutableField(new, old, path)
}

// validateImmutablePodSets validates each PodSet's immutability, allowing scale-down adjustments
// and added tolerations.
func validateImmutablePodSets(new, old []kueue.PodSet, path *field.Path, allowMinCountReduction bool) field.ErrorList {
	if len(new) != len(old) {
		return field.ErrorList{field.Invalid(path, new, apivalidation.FieldImmutableErrorMsg)}
	}
	allErrs := make(field.ErrorList, 0, len(new))
	for i := range new {
		if errs := validateImmutablePodSet(new[i], old[i], path.Child(strconv.Itoa(i)), allowMinCountReduction); len(errs) > 0 {
			allErrs = append(allErrs, errs...)
		}
	}
	return allErrs
}

func validateClusterNameUpdate(newObj, oldObj *kueue.Workload, statusPath *field.Path) field.ErrorList {
	var allErrs field.ErrorList
	if features.Enabled(features.ElasticJobsViaWorkloadSlices) && workloadslicing.ReplacementForKey(newObj) != nil {
		// Allow setting clusterName when the workload is a valid elastic job replacement.
		return allErrs
	}
	if oldObj.Status.ClusterName == nil && newObj.Status.ClusterName != nil {
		found := slices.Contains(oldObj.Status.NominatedClusterNames, *newObj.Status.ClusterName)
		if !found {
			allErrs = append(allErrs, field.Invalid(statusPath.Child("clusterName"), newObj.Status.ClusterName, "when setting clusterName it must be one of the nominatedClusterNames"))
		}
	}

	return allErrs
}

// validateTASSliceSize enforces basic topology-slice invariants:
// - legacy fields must appear together (required-topology <-> slice-size)
// - slice sizes must be strictly positive (legacy and multi-layer constraints)
// Kept in the Workload webhook as defense-in-depth for direct Workload writes,
// including cases where CRDs or producer-side validators are older or bypassed.
func validateTASSliceSize(tr *kueue.PodSetTopologyRequest, path *field.Path) field.ErrorList {
	if tr == nil {
		return nil
	}

	var allErrs field.ErrorList
	if tr.PodSetSliceRequiredTopology != nil {
		switch {
		case tr.PodSetSliceSize == nil:
			allErrs = append(allErrs, field.Required(path.Child("podSetSliceSize"), "must be set when podSetSliceRequiredTopology is specified"))
		case *tr.PodSetSliceSize <= 0:
			allErrs = append(allErrs, field.Invalid(path.Child("podSetSliceSize"), *tr.PodSetSliceSize, "must be greater than 0"))
		}
	}

	if tr.PodSetSliceRequiredTopology == nil && tr.PodSetSliceSize != nil {
		allErrs = append(allErrs, field.Forbidden(path.Child("podSetSliceSize"), "may not be set when podSetSliceRequiredTopology is not specified"))
	}

	for i := range tr.PodsetSliceRequiredTopologyConstraints {
		if tr.PodsetSliceRequiredTopologyConstraints[i].Size <= 0 {
			allErrs = append(allErrs,
				field.Invalid(path.Child("podsetSliceRequiredTopologyConstraints").Index(i).Child("size"), tr.PodsetSliceRequiredTopologyConstraints[i].Size, "must be greater than 0"))
		}
	}
	return allErrs
}

// validateTASGroupedPodSetSlicing enforces the gate for direct Workload writes.
// Preserve unchanged grouping and slicing fields on update so disabling the gate
// does not prevent existing Workloads from updating status or removing finalizers.
func validateTASGroupedPodSetSlicing(tr, oldTR *kueue.PodSetTopologyRequest, path *field.Path) field.ErrorList {
	if !features.Enabled(features.TopologyAwareScheduling) || features.Enabled(features.TASGroupedPodSetSlicing) ||
		tr == nil || tr.PodSetGroupName == nil {
		return nil
	}
	if !podSetRequestsSlicing(tr) {
		return nil
	}
	if oldTR != nil && ptr.Equal(tr.PodSetGroupName, oldTR.PodSetGroupName) &&
		ptr.Equal(tr.PodSetSliceRequiredTopology, oldTR.PodSetSliceRequiredTopology) &&
		ptr.Equal(tr.PodSetSliceSize, oldTR.PodSetSliceSize) &&
		slices.Equal(tr.PodsetSliceRequiredTopologyConstraints, oldTR.PodsetSliceRequiredTopologyConstraints) {
		return nil
	}
	return field.ErrorList{field.Forbidden(path.Child("podSetGroupName"),
		fmt.Sprintf("may not be set with PodSet slicing unless the %s feature gate is enabled", features.TASGroupedPodSetSlicing))}
}

func podSetRequestsSlicing(tr *kueue.PodSetTopologyRequest) bool {
	return tr.PodSetSliceRequiredTopology != nil || tr.PodSetSliceSize != nil || len(tr.PodsetSliceRequiredTopologyConstraints) > 0
}

// Unsliced members inherit the slicing of their group. On update, they must not
// join a sliced group while the gate is disabled, even if its sliced members are
// unchanged. Compare membership by name so reordering and cleanup remain allowed.
func validateTASSlicedGroupMembership(obj, oldObj *kueue.Workload) field.ErrorList {
	if oldObj == nil || !features.Enabled(features.TopologyAwareScheduling) || features.Enabled(features.TASGroupedPodSetSlicing) {
		return nil
	}
	slicedGroups := sets.New[string]()
	for i := range obj.Spec.PodSets {
		tr := obj.Spec.PodSets[i].TopologyRequest
		if tr != nil && tr.PodSetGroupName != nil && podSetRequestsSlicing(tr) {
			slicedGroups.Insert(*tr.PodSetGroupName)
		}
	}
	var allErrs field.ErrorList
	for i := range obj.Spec.PodSets {
		ps := &obj.Spec.PodSets[i]
		tr := ps.TopologyRequest
		// Members requesting slicing are already checked by validateTASGroupedPodSetSlicing.
		if tr == nil || tr.PodSetGroupName == nil || podSetRequestsSlicing(tr) || !slicedGroups.Has(*tr.PodSetGroupName) {
			continue
		}
		oldPS := podset.FindPodSetByName(oldObj.Spec.PodSets, ps.Name)
		if oldPS != nil && oldPS.TopologyRequest != nil && ptr.Equal(tr.PodSetGroupName, oldPS.TopologyRequest.PodSetGroupName) {
			continue
		}
		allErrs = append(allErrs, field.Forbidden(field.NewPath("spec", "podSets").Index(i).Child("topologyRequest", "podSetGroupName"),
			fmt.Sprintf("may not join a sliced PodSet group unless the %s feature gate is enabled", features.TASGroupedPodSetSlicing)))
	}
	return allErrs
}
