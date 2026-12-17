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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type DynamicQuotaOrchestratorSpec struct {
	// capacityDiscovery specifies capacity aggregation.
	//
	// +required
	CapacityDiscovery CapacityDiscovery `json:"capacityDiscovery,omitzero"`

	// capacityDistribution specifies how aggregated capacity is distributed.
	// When omitted, the DQO is discovery-only: it reports aggregated capacity
	// but does not write effectiveQuotas status.
	//
	// +optional
	CapacityDistribution *CapacityDistribution `json:"capacityDistribution,omitempty"`
}

type CapacityDiscovery struct {
	// providers lists CapacityProvider objects consumed by this DQO.
	//
	// +required
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Providers []CapacityDiscoveryProviderContribution `json:"providers,omitempty"`
}

type CapacityDiscoveryProviderContribution struct {
	// name identifies a CapacityProvider.
	//
	// +required
	Name CapacityProviderName `json:"name"`

	// effectiveCapacityMultiplier specifies the multiplier applied to the
	// discovered capacity from this provider. It defaults to 1.
	//
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:XValidation:rule="type(self) == int ? self >= 0 : sign(quantity(self)) >= 0",message="effectiveCapacityMultiplier must be non-negative"
	EffectiveCapacityMultiplier *resource.Quantity `json:"effectiveCapacityMultiplier,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.excludedSubtreeRootQuotaRefs) || !self.excludedSubtreeRootQuotaRefs.exists(e, e.kind == self.subtreeRootQuotaRef.kind && e.name == self.subtreeRootQuotaRef.name)",message="excludedSubtreeRootQuotaRefs must not contain subtreeRootQuotaRef"
type CapacityDistribution struct {
	// subtreeRootQuotaRef identifies the root of the quota subtree.
	//
	// +required
	SubtreeRootQuotaRef CapacityDistributionSubtreeRootRef `json:"subtreeRootQuotaRef,omitzero"`

	// excludedSubtreeRootQuotaRefs lists the ClusterQueues and Cohorts in the
	// subtree that keep the quota from spec.resourceGroups. An entry for a
	// Cohort also excludes all ClusterQueues and Cohorts below that Cohort.
	// DQO does not write status.effectiveQuotas of an excluded object, and
	// removes the status.effectiveQuotas that it wrote before. For each flavor
	// and resource, DQO subtracts the nominal quota of the excluded objects
	// from the effective capacity, and distributes the rest to the other
	// objects in the subtree. The other objects get zero when the excluded
	// quota is higher than the effective capacity.
	// An entry that matches no ClusterQueue or Cohort in the subtree has no
	// effect. The list must not contain subtreeRootQuotaRef.
	//
	// +optional
	// +listType=map
	// +listMapKey=kind
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	ExcludedSubtreeRootQuotaRefs []CapacityDistributionSubtreeRootRef `json:"excludedSubtreeRootQuotaRefs,omitempty"`

	// effectiveQuotasTTLSeconds is how long, in seconds, the effective quota
	// written by this DQO stays valid without renewal. When set, DQO sets
	// status.effectiveQuotas.expirationTime to the time it writes the effective
	// quota plus this value, and renews it while distribution keeps succeeding.
	// When not set, DQO writes the effective quota without expirationTime, so it
	// does not expire. A change applies the next time DQO writes the effective
	// quota, so during an outage an existing expirationTime stays as it is.
	//
	// Must be between 60 (1 minute) and 604800 (7 days).
	// +optional
	// +kubebuilder:validation:Minimum=60
	// +kubebuilder:validation:Maximum=604800
	EffectiveQuotasTTLSeconds *int32 `json:"effectiveQuotasTTLSeconds,omitempty"`
}

type SubtreeRootRefKind string

const (
	ClusterQueueSubtreeRootRefKind SubtreeRootRefKind = "ClusterQueue"
	CohortSubtreeRootRefKind       SubtreeRootRefKind = "Cohort"
)

type CapacityDistributionSubtreeRootRef struct {
	// kind indicates the kind of the quota node, i.e. ClusterQueue or Cohort.
	//
	// +required
	// +kubebuilder:validation:Enum=ClusterQueue;Cohort
	Kind SubtreeRootRefKind `json:"kind,omitempty"`

	// name indicates the name of the quota node, i.e. ClusterQueue or Cohort.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	Name string `json:"name"`
}

// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
type CapacityProviderName string

// TODO: once we graduate this API to beta, we should leverage beta API's ResourceFlavorReference type instead of Alpha one.
// ResourceFlavorReference is the name of the ResourceFlavor.
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
type ResourceFlavorReference string

// DynamicQuotaOrchestratorReference is the name of the DynamicQuotaOrchestrator.
// +kubebuilder:validation:MaxLength=253
// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
type DynamicQuotaOrchestratorReference string

type DynamicQuotaOrchestratorStatus struct {
	// conditions represents the current state of the DQO.
	//
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// +kubebuilder:validation:MaxItems=16
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// effectiveCapacity is the combined capacity from the referenced providers.
	// Each provider's capacity is multiplied by its effectiveCapacityMultiplier.
	// DQO clears this field if any referenced provider is missing or does not
	// report CapacitySynchronized=True for its current generation.
	//
	// +optional
	EffectiveCapacity *EffectiveCapacity `json:"effectiveCapacity,omitempty"`
}

type EffectiveCapacity struct {
	// flavors contains the total capacity for each flavor and resource.
	// It includes all flavors listed in spec.orchestratedFlavors of the
	// referenced providers, up to 128 distinct flavors. If the referenced
	// providers together orchestrate more distinct flavors, the DQO sets
	// EffectiveCapacityComputed=False with reason AggregationFailed and
	// clears status.effectiveCapacity.
	// An empty resources map means zero capacity for all resources of the flavor.
	//
	// +required
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=128
	Flavors []EffectiveCapacityFlavor `json:"flavors,omitempty"`
}

type EffectiveCapacityFlavor struct {
	// name identifies the ResourceFlavor whose capacity is reported.
	//
	// +required
	Name ResourceFlavorReference `json:"name"`

	// resources contains total capacity by resource name, up to 64 distinct
	// resources. If the referenced providers together report more distinct
	// resources for the flavor, the DQO sets EffectiveCapacityComputed=False
	// with reason AggregationFailed and clears status.effectiveCapacity.
	// A resource that is not listed, including when the map is empty, has zero
	// capacity for the flavor.
	//
	// +required
	// +kubebuilder:validation:XValidation:rule="size(self) <= 64",message="resource capacity must have at most 64 entries"
	Resources corev1.ResourceList `json:"resources"`
}

// DynamicQuotaOrchestrator condition types and reasons
const (
	// DynamicQuotaOrchestratorEffectiveCapacityComputed indicates whether status.effectiveCapacity
	// is successfully aggregated from all referenced CapacityProviders.
	DynamicQuotaOrchestratorEffectiveCapacityComputed string = "EffectiveCapacityComputed"

	// DynamicQuotaOrchestratorReasonComputed indicates that effective capacity was aggregated successfully.
	DynamicQuotaOrchestratorReasonComputed string = "Computed"

	// DynamicQuotaOrchestratorReasonProviderNotReady indicates a referenced CapacityProvider is not synchronized
	// or its CapacitySynchronized condition does not observe the current CapacityProvider generation.
	DynamicQuotaOrchestratorReasonProviderNotReady string = "ProviderNotReady"

	// DynamicQuotaOrchestratorReasonAggregationFailed indicates aggregation failed (e.g. multiplier application error, math overflow, or capacity limits exceeded).
	DynamicQuotaOrchestratorReasonAggregationFailed string = "AggregationFailed"

	// DynamicQuotaOrchestratorDistributed indicates whether status.effectiveQuotas has been
	// successfully computed and distributed across the referenced subtree.
	// This condition is only present when spec.capacityDistribution is configured.
	DynamicQuotaOrchestratorDistributed string = "Distributed"

	// DynamicQuotaOrchestratorReasonQuotasDistributed indicates all effective quotas were successfully applied.
	DynamicQuotaOrchestratorReasonQuotasDistributed string = "QuotasDistributed"

	// DynamicQuotaOrchestratorReasonDistributionIncomplete indicates a transient error prevented
	// one or more quota status updates. Distributed=Unknown preserves ownership semantics
	// while making it clear that the current allocation may be only partially applied.
	DynamicQuotaOrchestratorReasonDistributionIncomplete string = "DistributionIncomplete"

	// DynamicQuotaOrchestratorReasonEffectiveCapacityNotComputed indicates distribution was skipped because Phase 1 discovery is not ready.
	DynamicQuotaOrchestratorReasonEffectiveCapacityNotComputed string = "EffectiveCapacityNotComputed"

	// DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator indicates this DQO was deactivated by soft validation.
	DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator string = "ConflictingDynamicQuotaOrchestrator"

	// DynamicQuotaOrchestratorReasonEffectiveQuotasConflict indicates another controller owns status.effectiveQuotas on a target queue.
	DynamicQuotaOrchestratorReasonEffectiveQuotasConflict string = "EffectiveQuotasConflict"

	// DynamicQuotaOrchestratorReasonMisconfigured indicates a configuration or reference error in spec.
	DynamicQuotaOrchestratorReasonMisconfigured string = "Misconfigured"
)

// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName={dqo}

// DynamicQuotaOrchestrator is the Schema for the dynamicquotaorchestrators API
type DynamicQuotaOrchestrator struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of the DynamicQuotaOrchestrator.
	// +optional
	Spec DynamicQuotaOrchestratorSpec `json:"spec"`

	// status defines the observed state of the DynamicQuotaOrchestrator.
	// +optional
	Status DynamicQuotaOrchestratorStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// DynamicQuotaOrchestratorList contains a list of DynamicQuotaOrchestrator
type DynamicQuotaOrchestratorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DynamicQuotaOrchestrator `json:"items"`
}
