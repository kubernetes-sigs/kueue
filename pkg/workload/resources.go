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
	"context"
	"errors"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/limitrange"
	"sigs.k8s.io/kueue/pkg/util/resource"
)

var (
	PodSetsPath          = field.NewPath("spec").Child("podSets")
	ErrNamespaceMismatch = errors.New("workload namespace doesn't match ClusterQueue selector")
	ErrInternal          = errors.New("internal lookup failure")
	// ErrOutdatedEffectivePodSpecs reports that the Info was built before a
	// RuntimeClass change, so it has to be rebuilt before it is evaluated.
	ErrOutdatedEffectivePodSpecs = errors.New("effective PodSpecs predate the RuntimeClass scheduling constraints")
)

const (
	RequestsMustNotExceedLimitMessage = "requests must not exceed its limits"

	ErrInvalidWLResources                        = "resources validation failed"
	ErrLimitRangeConstraintsUnsatisfiedResources = "resources didn't satisfy LimitRange constraints"
	ErrRuntimeClassSchedulingConflict            = "podSet nodeSelector conflicts with its RuntimeClass"
)

// UseLimitsAsMissingRequestsInPod adjust the resource requests to the limits value
// for resources that only set limits.
func UseLimitsAsMissingRequestsInPod(pod *corev1.PodSpec) {
	for ci := range pod.InitContainers {
		res := &pod.InitContainers[ci].Resources
		res.Requests = resource.MergeResourceListKeepFirst(res.Requests, res.Limits)
	}
	for ci := range pod.Containers {
		res := &pod.Containers[ci].Resources
		res.Requests = resource.MergeResourceListKeepFirst(res.Requests, res.Limits)
	}
	// Pod-level resources (KEP-2837) are an optional pointer, only set when the
	// PodLevelResources feature is enabled and used.
	if pod.Resources != nil {
		pod.Resources.Requests = resource.MergeResourceListKeepFirst(pod.Resources.Requests, pod.Resources.Limits)
	}
}

// ValidateResources validates that requested resources are less or equal
// to limits.
func ValidateResources(wi *Info) field.ErrorList {
	// requests should be less than limits.
	var allErrors field.ErrorList
	for i := range wi.Obj.Spec.PodSets {
		spec := wi.PodSpec(i)
		podSpecPath := PodSetsPath.Index(i).Child("template").Child("spec")
		for i := range spec.InitContainers {
			c := spec.InitContainers[i]
			if resNames := resources.NewRequestsFromResourceList(c.Resources.Requests).GreaterKeysRL(c.Resources.Limits); len(resNames) > 0 {
				allErrors = append(
					allErrors,
					field.Invalid(podSpecPath.Child("initContainers").Index(i), resNames, RequestsMustNotExceedLimitMessage),
				)
			}
		}

		for i := range spec.Containers {
			c := spec.Containers[i]
			if resNames := resources.NewRequestsFromResourceList(c.Resources.Requests).GreaterKeysRL(c.Resources.Limits); len(resNames) > 0 {
				allErrors = append(
					allErrors,
					field.Invalid(podSpecPath.Child("containers").Index(i), resNames, RequestsMustNotExceedLimitMessage),
				)
			}
		}

		// Pod-level resources (KEP-2837) are an optional pointer, only set when the
		// PodLevelResources feature is enabled and used.
		if podResources := spec.Resources; podResources != nil {
			if resNames := resources.NewRequestsFromResourceList(podResources.Requests).GreaterKeysRL(podResources.Limits); len(resNames) > 0 {
				allErrors = append(
					allErrors,
					field.Invalid(podSpecPath.Child("resources"), resNames, RequestsMustNotExceedLimitMessage),
				)
			}
		}
	}
	return allErrors
}

// ValidateLimitRange validates that the requested resources fit into the namespace defined
// limitRanges.
func ValidateLimitRange(ctx context.Context, c client.Client, wi *Info) field.ErrorList {
	var allErrs field.ErrorList
	limitRanges := corev1.LimitRangeList{}
	if err := c.List(ctx, &limitRanges, &client.ListOptions{Namespace: wi.Obj.Namespace}); err != nil {
		allErrs = append(allErrs, field.InternalError(field.NewPath(""), err))
		return allErrs
	}
	if len(limitRanges.Items) == 0 {
		return nil
	}
	summary := limitrange.Summarize(limitRanges.Items...)

	// verify
	for i := range wi.Obj.Spec.PodSets {
		spec := wi.PodSpec(i)
		allErrs = append(allErrs, summary.ValidatePodSpec(spec, PodSetsPath.Index(i).Child("template").Child("spec"))...)
	}
	return allErrs
}

// HasInternalError reports whether the field error list contains an internal error.
func HasInternalError(errs field.ErrorList) bool {
	for _, e := range errs {
		if e.Type == field.ErrorTypeInternal {
			return true
		}
	}
	return false
}

// ValidateAdmissibility checks if the workload's namespace matches the ClusterQueue's
// namespace selector, and if its resource requests are valid and satisfy LimitRanges.
// Returns the admissibility error if any.
func ValidateAdmissibility(
	ctx context.Context,
	c client.Client,
	wi *Info,
	cqNamespaceSelector labels.Selector,
) error {
	var ns corev1.Namespace
	if err := c.Get(ctx, types.NamespacedName{Name: wi.Obj.Namespace}, &ns); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("workload namespace %q does not exist: %w", wi.Obj.Namespace, err)
		}
		return fmt.Errorf("%w: %w", ErrInternal, err)
	}
	if cqNamespaceSelector != nil && !cqNamespaceSelector.Matches(labels.Set(ns.Labels)) {
		return ErrNamespaceMismatch
	}

	if errs := ValidateResources(wi); len(errs) > 0 {
		return fmt.Errorf("%s: %w", ErrInvalidWLResources, errs.ToAggregate())
	}

	if errs, outdated := ValidateRuntimeClassScheduling(ctx, c, wi); len(errs) > 0 {
		return fmt.Errorf("%s: %w", ErrRuntimeClassSchedulingConflict, errs.ToAggregate())
	} else if outdated {
		return ErrOutdatedEffectivePodSpecs
	}

	if errs := ValidateLimitRange(ctx, c, wi); len(errs) > 0 {
		if HasInternalError(errs) {
			return fmt.Errorf("%w: %w", ErrInternal, errs.ToAggregate())
		}
		return fmt.Errorf("%s: %w", ErrLimitRangeConstraintsUnsatisfiedResources, errs.ToAggregate())
	}

	return nil
}

// EffectiveRequestsChanges returns the resources whose effective request per
// pod differs between the two PodSpecs, with the adjustments in `in`, as
// "<resource>: <old> -> <new>", sorted by resource name. A missing request is 0.
func EffectiveRequestsChanges(newPodSpec, oldPodSpec *corev1.PodSpec, in AdjustmentInputs) []string {
	oldRequests, newRequests := effectiveRequests(oldPodSpec, in), effectiveRequests(newPodSpec, in)
	var changes []string
	for _, resName := range sets.List(sets.KeySet(oldRequests).Union(sets.KeySet(newRequests))) {
		oldQuantity, newQuantity := oldRequests[resName], newRequests[resName]
		if !oldQuantity.Equal(newQuantity) {
			changes = append(changes, fmt.Sprintf("%s: %s -> %s", resName, oldQuantity.String(), newQuantity.String()))
		}
	}
	return changes
}

// effectiveRequests returns the effective requests of the pods without the zero
// requests, which use no quota, so that adding one, for example `memory: 0`, is
// not a change.
func effectiveRequests(podSpec *corev1.PodSpec, in AdjustmentInputs) corev1.ResourceList {
	requests := resources.PodRequests(new(EffectivePodSpec(podSpec, in)))
	maps.DeleteFunc(requests, func(_ corev1.ResourceName, q apiresource.Quantity) bool {
		return q.IsZero()
	})
	return requests
}
