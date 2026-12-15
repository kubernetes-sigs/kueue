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

package dqo

import (
	"context"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/localcapacity"
	"sigs.k8s.io/kueue/pkg/features"
	utilresource "sigs.k8s.io/kueue/pkg/util/resource"
)

// maxEffectiveCapacityFlavors must match the MaxItems marker on
// EffectiveCapacity.Flavors in apis/kueue/v1alpha1/dynamicquotaorchestrator_types.go.
const maxEffectiveCapacityFlavors = 128

// maxEffectiveCapacityResourcesPerFlavor must match the CEL size rule on
// EffectiveCapacityFlavor.Resources in apis/kueue/v1alpha1/dynamicquotaorchestrator_types.go.
const maxEffectiveCapacityResourcesPerFlavor = 64

// providerNotReadyMessage returns why the CapacityProvider's capacity cannot be
// trusted, or "" if CapacitySynchronized=True for the current generation.
// A spec update increments Generation without clearing the previous condition
// or reported capacity, so a True condition from an older generation is stale.
func providerNotReadyMessage(cp *kueuealpha.CapacityProvider) string {
	cond := apimeta.FindStatusCondition(cp.Status.Conditions, kueuealpha.CapacityProviderCapacitySynchronized)
	switch {
	case cond == nil || cond.Status != metav1.ConditionTrue:
		return fmt.Sprintf("CapacityProvider %q is not synchronized", cp.Name)
	case cond.ObservedGeneration != cp.Generation:
		return fmt.Sprintf("CapacityProvider %q synchronization is stale (observedGeneration=%d, currentGeneration=%d)",
			cp.Name, cond.ObservedGeneration, cp.Generation)
	}
	return ""
}

// reconcileDiscovery performs Phase 1 reconciliation: aggregates normalized capacities across referenced CapacityProviders.
func (r *Reconciler) reconcileDiscovery(ctx context.Context, orchestrator *kueuealpha.DynamicQuotaOrchestrator) (*kueue.LocalCapacityObservation, error) {
	aggregatedCapacity := make(map[kueuealpha.ResourceFlavorReference]corev1.ResourceList)
	var observation *kueue.LocalCapacityObservation
	observeLocalCapacity := features.Enabled(features.NonTASNodeFailureRecovery) &&
		len(orchestrator.Spec.CapacityDiscovery.Providers) == 1

	for _, providerContribution := range orchestrator.Spec.CapacityDiscovery.Providers {
		var capacityProvider kueuealpha.CapacityProvider
		if err := r.client.Get(ctx, types.NamespacedName{Name: string(providerContribution.Name)}, &capacityProvider); err != nil {
			if apierrors.IsNotFound(err) {
				r.setDiscoveryCondition(
					orchestrator,
					metav1.ConditionFalse,
					kueuealpha.DynamicQuotaOrchestratorReasonMisconfigured,
					fmt.Sprintf("CapacityProvider %q not found", providerContribution.Name),
				)
				orchestrator.Status.EffectiveCapacity = nil
				return nil, nil
			}
			return nil, err
		}

		if message := providerNotReadyMessage(&capacityProvider); message != "" {
			r.setDiscoveryCondition(
				orchestrator,
				metav1.ConditionFalse,
				kueuealpha.DynamicQuotaOrchestratorReasonProviderNotReady,
				message,
			)
			orchestrator.Status.EffectiveCapacity = nil
			return nil, nil
		}

		capacity := capacityProvider.Status.Capacity
		aggregateProviderCapacity(capacity, capacityProvider.Spec.OrchestratedFlavors, providerContribution.EffectiveCapacityMultiplier, aggregatedCapacity)
		if observeLocalCapacity && capacityProvider.Spec.ControllerName == localcapacity.ControllerName &&
			capacityProvider.UID != "" && capacity != nil && capacity.NodeListResourceVersion != nil &&
			*capacity.NodeListResourceVersion != "" {
			observation = &kueue.LocalCapacityObservation{
				ProviderUID:             string(capacityProvider.UID),
				NodeListResourceVersion: *capacity.NodeListResourceVersion,
			}
		}
	}

	if len(aggregatedCapacity) > maxEffectiveCapacityFlavors {
		r.setDiscoveryCondition(
			orchestrator,
			metav1.ConditionFalse,
			kueuealpha.DynamicQuotaOrchestratorReasonAggregationFailed,
			fmt.Sprintf("Aggregated capacity covers %d distinct flavors, which exceeds the supported limit of %d",
				len(aggregatedCapacity), maxEffectiveCapacityFlavors),
		)
		orchestrator.Status.EffectiveCapacity = nil
		return nil, nil
	}

	effectiveCapacityFlavors := make([]kueuealpha.EffectiveCapacityFlavor, 0, len(aggregatedCapacity))
	for _, flavorName := range slices.Sorted(maps.Keys(aggregatedCapacity)) {
		if n := len(aggregatedCapacity[flavorName]); n > maxEffectiveCapacityResourcesPerFlavor {
			r.setDiscoveryCondition(
				orchestrator,
				metav1.ConditionFalse,
				kueuealpha.DynamicQuotaOrchestratorReasonAggregationFailed,
				fmt.Sprintf("Aggregated capacity for flavor %q covers %d distinct resources, which exceeds the supported limit of %d",
					flavorName, n, maxEffectiveCapacityResourcesPerFlavor),
			)
			orchestrator.Status.EffectiveCapacity = nil
			return nil, nil
		}
		effectiveCapacityFlavors = append(effectiveCapacityFlavors, kueuealpha.EffectiveCapacityFlavor{
			Name:      flavorName,
			Resources: aggregatedCapacity[flavorName],
		})
	}

	orchestrator.Status.EffectiveCapacity = &kueuealpha.EffectiveCapacity{
		Flavors: effectiveCapacityFlavors,
	}
	r.setDiscoveryCondition(orchestrator, metav1.ConditionTrue, kueuealpha.DynamicQuotaOrchestratorReasonComputed, "Aggregated capacity successfully computed")
	return observation, nil
}

// aggregateProviderCapacity scales and adds flavor resource quantities from a single CapacityProvider into the running aggregated total,
// filtering exclusively by the flavors declared in the CapacityProvider's spec.orchestratedFlavors.
// Every orchestrated flavor is added to the aggregate, with no resources if the provider reports none,
// because a provider orchestrates all resources of its flavors: an unreported resource has zero capacity.
func aggregateProviderCapacity(
	capacity *kueuealpha.CapacityProviderNormalizedCapacity,
	orchestratedFlavors []kueuealpha.CapacityProviderOrchestratedFlavor,
	multiplier *resource.Quantity,
	aggregatedCapacity map[kueuealpha.ResourceFlavorReference]corev1.ResourceList,
) {
	allowedFlavors := sets.New[kueuealpha.ResourceFlavorReference]()
	for _, f := range orchestratedFlavors {
		allowedFlavors.Insert(f.Name)
		if _, found := aggregatedCapacity[f.Name]; !found {
			aggregatedCapacity[f.Name] = corev1.ResourceList{}
		}
	}
	if capacity == nil {
		return
	}
	for _, flavor := range capacity.Flavors {
		if !allowedFlavors.Has(flavor.Name) {
			continue
		}
		res := flavor.Resources
		if len(res) == 0 {
			continue
		}
		if multiplier != nil {
			res = make(corev1.ResourceList, len(flavor.Resources))
			for k, v := range flavor.Resources {
				res[k] = utilresource.MultiplyQuantity(v, *multiplier)
			}
		}
		aggregatedCapacity[flavor.Name] = utilresource.MergeResourceListKeepSum(aggregatedCapacity[flavor.Name], res)
	}
}

// setDiscoveryCondition sets the EffectiveCapacityComputed condition on the orchestrator status.
func (r *Reconciler) setDiscoveryCondition(orchestrator *kueuealpha.DynamicQuotaOrchestrator, status metav1.ConditionStatus, reason, message string) {
	apimeta.SetStatusCondition(&orchestrator.Status.Conditions, metav1.Condition{
		Type:               kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
		Status:             status,
		ObservedGeneration: orchestrator.Generation,
		Reason:             reason,
		Message:            message,
	})
}
