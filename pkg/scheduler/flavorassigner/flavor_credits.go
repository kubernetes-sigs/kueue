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

package flavorassigner

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/resources"
)

func (a *FlavorAssigner) isFlavorCredit(name corev1.ResourceName) bool {
	for _, rules := range a.wl.FlavorTransformations {
		for _, rule := range rules {
			if _, found := rule.Outputs[name]; found {
				return true
			}
		}
	}
	return false
}

// flavorCredits computes credits from the input resources in the candidate's
// resource group. Only the winning candidate is written into the assignment.
func (a *FlavorAssigner) flavorCredits(flavor kueue.ResourceFlavorReference, requests resources.Requests) resources.MapRequests {
	if requests == nil {
		return nil
	}
	var credits resources.MapRequests
	for _, rule := range a.wl.FlavorTransformations[flavor] {
		amount := requests.ResourceValue(rule.Input)
		if amount.Sign() <= 0 {
			continue
		}
		if credits == nil {
			credits = make(resources.MapRequests)
		}
		for name, factor := range rule.Outputs {
			rate, _ := factor.AsInt64() // Configuration validation requires positive whole units.
			credits[name] = credits[name].Add(amount.MulInt64(rate))
		}
	}
	return credits
}

func (a *FlavorAssigner) evaluateFlavorCredits(
	ctx context.Context,
	candidate kueue.ResourceFlavorReference,
	podSetIndexes []int,
	candidateRequests, groupRequests resources.Requests,
	assigned resources.FlavorResourceQuantities,
	result *flavorEvaluation,
) {
	for name, amount := range a.flavorCredits(candidate, candidateRequests) {
		creditFlavor, found := a.creditFlavor(name)
		if !found || groupRequests.ResourceValue(name).Sign() != 0 {
			result.rejectCredit(fmt.Sprintf("credit resource %s must have a dedicated quota-only flavor and must not be requested directly", name))
			return
		}
		if a.replaceWorkloadSlice != nil {
			for _, idx := range podSetIndexes {
				old := podSetResourcesByName(a.replaceWorkloadSlice.TotalRequests, a.wl.Obj.Spec.PodSets[idx].Name)
				if old == nil || old.Requests == nil {
					continue
				}
				oldAmount := old.Requests.ResourceValue(name)
				if oldAmount.Sign() > 0 && old.Flavors[name] != creditFlavor {
					result.rejectCredit(fmt.Sprintf("credit resource %s is reserved under a different flavor in the replaced slice", name))
					return
				}
				amount = amount.Sub(oldAmount)
			}
		}
		fr := resources.FlavorResource{Flavor: creditFlavor, Resource: name}
		mode, borrow, status := a.fitsResourceQuota(ctx, fr, assigned[fr], amount, a.cq.QuotaFor(fr))
		if status != nil {
			result.quotaReasons = append(result.quotaReasons, status.reasons...)
			result.noFitReason = mostSevereReason(result.noFitReason, status.noFitReason)
		}
		result.maxBorrow = max(result.maxBorrow, borrow)
		result.mode = granularMode{
			preemptionMode: min(result.mode.preemptionMode, mode),
			borrowingLevel: max(result.mode.borrowingLevel, borrowingLevel(borrow)),
		}
		if mode == noFit {
			return
		}
		result.assignments[name] = &FlavorAssignment{
			Name:   creditFlavor,
			Mode:   mode.flavorAssignmentMode(),
			borrow: borrow,
		}
	}
}

func (a *FlavorAssigner) creditFlavor(name corev1.ResourceName) (kueue.ResourceFlavorReference, bool) {
	group := a.cq.RGByResource(name)
	if group == nil || len(group.CoveredResources) != 1 || len(group.Flavors) != 1 {
		return "", false
	}
	nameOfFlavor := group.Flavors[0]
	flavor := a.resourceFlavors[nameOfFlavor]
	if flavor == nil || flavor.Spec.TopologyName != nil || len(flavor.Spec.NodeLabels) != 0 ||
		len(flavor.Spec.NodeTaints) != 0 || len(flavor.Spec.Tolerations) != 0 {
		return "", false
	}
	return nameOfFlavor, true
}

func (r *flavorEvaluation) rejectCredit(message string) {
	r.mode = worstGranularMode()
	r.noFitReason = kueue.WorkloadQuotaReservedReasonNoMatchingFlavor
	r.quotaReasons = append(r.quotaReasons, message)
}

func (a *FlavorAssigner) recordFlavorCredits(podSets []indexedPodSet, assignments ResourceAssignment) {
	if len(a.wl.FlavorTransformations) == 0 || len(assignments) == 0 {
		return
	}
	for _, indexed := range podSets {
		requests := indexed.podSet.Requests
		if requests == nil {
			continue
		}
		for name, assignment := range assignments {
			if indexed.podSet.Flavors[name] != "" {
				// This PodSet already carries recorded credit usage from admission.
				continue
			}
			for _, rule := range a.wl.FlavorTransformations[assignment.Name] {
				if rule.Input != name {
					continue
				}
				amount := requests.ResourceValue(name)
				if amount.Sign() <= 0 {
					continue
				}
				for output, factor := range rule.Outputs {
					if assignments[output] != nil {
						rate, _ := factor.AsInt64()
						requests.Set(output, amount.MulInt64(rate))
					}
				}
			}
		}
		indexed.podSetAssignment.Requests = requests.ToResourceList(a.resourceFormatter)
	}
}
