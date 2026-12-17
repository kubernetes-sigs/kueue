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
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
)

// SubtreeRootRefWrapper wraps a CapacityDistributionSubtreeRootRef.
type SubtreeRootRefWrapper struct {
	kueuealpha.CapacityDistributionSubtreeRootRef
}

// MakeSubtreeRootRef creates a subtree root reference wrapper.
func MakeSubtreeRootRef(kind kueuealpha.SubtreeRootRefKind, name string) *SubtreeRootRefWrapper {
	return &SubtreeRootRefWrapper{
		Kind: kind,
		Name: name,
	}
}

// Obj returns the subtree root reference.
func (w *SubtreeRootRefWrapper) Obj() *kueuealpha.CapacityDistributionSubtreeRootRef {
	return &w.CapacityDistributionSubtreeRootRef
}

// DynamicQuotaOrchestratorWrapper wraps a DynamicQuotaOrchestrator.
type DynamicQuotaOrchestratorWrapper struct {
	kueuealpha.DynamicQuotaOrchestrator
}

// MakeDynamicQuotaOrchestrator creates a DynamicQuotaOrchestrator wrapper.
func MakeDynamicQuotaOrchestrator(name string) *DynamicQuotaOrchestratorWrapper {
	return &DynamicQuotaOrchestratorWrapper{
		APIVersion: kueuealpha.SchemeGroupVersion.String(),
		Kind:       "DynamicQuotaOrchestrator",
		Name:       name,
	}
}

// Obj returns the DynamicQuotaOrchestrator.
func (w *DynamicQuotaOrchestratorWrapper) Obj() *kueuealpha.DynamicQuotaOrchestrator {
	return &w.DynamicQuotaOrchestrator
}

// Clone returns a deep copy of the wrapper.
func (w *DynamicQuotaOrchestratorWrapper) Clone() *DynamicQuotaOrchestratorWrapper {
	return &DynamicQuotaOrchestratorWrapper{DynamicQuotaOrchestrator: *w.DeepCopy()}
}

// UID sets the UID of the DynamicQuotaOrchestrator.
func (w *DynamicQuotaOrchestratorWrapper) UID(uid types.UID) *DynamicQuotaOrchestratorWrapper {
	w.DynamicQuotaOrchestrator.UID = uid
	return w
}

// Generation sets the generation of the DynamicQuotaOrchestrator.
func (w *DynamicQuotaOrchestratorWrapper) Generation(num int64) *DynamicQuotaOrchestratorWrapper {
	w.ObjectMeta.Generation = num
	return w
}

// DeletionTimestamp sets a deletion timestamp on the DynamicQuotaOrchestrator.
func (w *DynamicQuotaOrchestratorWrapper) DeletionTimestamp(t time.Time) *DynamicQuotaOrchestratorWrapper {
	w.DynamicQuotaOrchestrator.DeletionTimestamp = new(metav1.NewTime(t).Rfc3339Copy())
	return w
}

// DiscoveryProvider adds a CapacityDiscoveryProviderContribution to the DynamicQuotaOrchestrator.
func (w *DynamicQuotaOrchestratorWrapper) DiscoveryProvider(name string, multiplier *resource.Quantity) *DynamicQuotaOrchestratorWrapper {
	w.Spec.CapacityDiscovery.Providers = append(w.Spec.CapacityDiscovery.Providers, kueuealpha.CapacityDiscoveryProviderContribution{
		Name:                        kueuealpha.CapacityProviderName(name),
		EffectiveCapacityMultiplier: multiplier,
	})
	return w
}

// SubtreeRoot sets the subtree root of the DynamicQuotaOrchestrator.
func (w *DynamicQuotaOrchestratorWrapper) SubtreeRoot(kind kueuealpha.SubtreeRootRefKind, name string) *DynamicQuotaOrchestratorWrapper {
	w.Spec.CapacityDistribution = &kueuealpha.CapacityDistribution{
		SubtreeRootQuotaRef: kueuealpha.CapacityDistributionSubtreeRootRef{
			Kind: kind,
			Name: name,
		},
	}
	return w
}

// EffectiveCapacity sets the effective capacity in status.
func (w *DynamicQuotaOrchestratorWrapper) EffectiveCapacity(capacity *kueuealpha.EffectiveCapacity) *DynamicQuotaOrchestratorWrapper {
	w.Status.EffectiveCapacity = capacity
	return w
}

// Condition adds a condition to the DynamicQuotaOrchestrator.
func (w *DynamicQuotaOrchestratorWrapper) Condition(condition metav1.Condition) *DynamicQuotaOrchestratorWrapper {
	w.Status.Conditions = append(w.Status.Conditions, condition)
	return w
}

// Conditions replaces status conditions on the DynamicQuotaOrchestrator. An empty list clears them.
func (w *DynamicQuotaOrchestratorWrapper) Conditions(conditions ...metav1.Condition) *DynamicQuotaOrchestratorWrapper {
	w.Status.Conditions = conditions
	return w
}

// Creation sets the creation timestamp of the DynamicQuotaOrchestrator.
func (w *DynamicQuotaOrchestratorWrapper) Creation(t time.Time) *DynamicQuotaOrchestratorWrapper {
	w.CreationTimestamp = metav1.NewTime(t)
	return w
}

// CapacityProviderWrapper wraps a CapacityProvider.
type CapacityProviderWrapper struct {
	kueuealpha.CapacityProvider
}

// MakeCapacityProvider creates a CapacityProvider wrapper.
func MakeCapacityProvider(name string) *CapacityProviderWrapper {
	return &CapacityProviderWrapper{
		APIVersion: kueuealpha.SchemeGroupVersion.String(),
		Kind:       "CapacityProvider",
		Name:       name,
	}
}

// MakeCapacityProviderWithGenerateName creates a CapacityProvider wrapper with a generateName prefix.
func MakeCapacityProviderWithGenerateName(prefix string) *CapacityProviderWrapper {
	return MakeCapacityProvider("").GenerateName(prefix)
}

// GenerateName sets the generateName in the CapacityProvider.
func (w *CapacityProviderWrapper) GenerateName(prefix string) *CapacityProviderWrapper {
	w.Name = ""
	w.ObjectMeta.GenerateName = prefix
	return w
}

// Obj returns the CapacityProvider.
func (w *CapacityProviderWrapper) Obj() *kueuealpha.CapacityProvider {
	return &w.CapacityProvider
}

// Generation sets the generation of the CapacityProvider.
func (w *CapacityProviderWrapper) Generation(num int64) *CapacityProviderWrapper {
	w.ObjectMeta.Generation = num
	return w
}

// ControllerName sets the controllerName in the CapacityProvider.
func (w *CapacityProviderWrapper) ControllerName(controllerName kueuealpha.CapacityProviderControllerName) *CapacityProviderWrapper {
	w.Spec.ControllerName = controllerName
	return w
}

// OrchestratedFlavors sets the orchestratedFlavors in the CapacityProvider.
func (w *CapacityProviderWrapper) OrchestratedFlavors(flavors ...string) *CapacityProviderWrapper {
	w.Spec.OrchestratedFlavors = make([]kueuealpha.CapacityProviderOrchestratedFlavor, len(flavors))
	for i, f := range flavors {
		w.Spec.OrchestratedFlavors[i] = kueuealpha.CapacityProviderOrchestratedFlavor{
			Name: kueuealpha.ResourceFlavorReference(f),
		}
	}
	return w
}

// Parameters sets the parameters reference in the CapacityProvider.
func (w *CapacityProviderWrapper) Parameters(apiGroup, kind, name string) *CapacityProviderWrapper {
	w.Spec.Parameters = &kueuealpha.CapacityProviderParametersReference{
		APIGroup: apiGroup,
		Kind:     kind,
		Name:     name,
	}
	return w
}

// Capacity sets the capacity in the CapacityProvider status.
func (w *CapacityProviderWrapper) Capacity(capacity *kueuealpha.CapacityProviderNormalizedCapacity) *CapacityProviderWrapper {
	w.Status.Capacity = capacity
	return w
}

// Condition adds a condition to the CapacityProvider.
func (w *CapacityProviderWrapper) Condition(condition metav1.Condition) *CapacityProviderWrapper {
	w.Status.Conditions = append(w.Status.Conditions, condition)
	return w
}

// CapacityProviderNormalizedCapacityWrapper wraps a CapacityProviderNormalizedCapacity.
type CapacityProviderNormalizedCapacityWrapper struct {
	kueuealpha.CapacityProviderNormalizedCapacity
}

// MakeNormalizedCapacity creates a CapacityProviderNormalizedCapacity wrapper.
func MakeNormalizedCapacity() *CapacityProviderNormalizedCapacityWrapper {
	return &CapacityProviderNormalizedCapacityWrapper{}
}

// Flavors appends flavors to the normalized capacity.
func (w *CapacityProviderNormalizedCapacityWrapper) Flavors(flavors ...kueuealpha.CapacityProviderNormalizedCapacityFlavor) *CapacityProviderNormalizedCapacityWrapper {
	w.CapacityProviderNormalizedCapacity.Flavors = append(w.CapacityProviderNormalizedCapacity.Flavors, flavors...)
	return w
}

// Obj returns the CapacityProviderNormalizedCapacity.
func (w *CapacityProviderNormalizedCapacityWrapper) Obj() *kueuealpha.CapacityProviderNormalizedCapacity {
	return &w.CapacityProviderNormalizedCapacity
}

// CapacityProviderNormalizedCapacityFlavorWrapper wraps a CapacityProviderNormalizedCapacityFlavor.
type CapacityProviderNormalizedCapacityFlavorWrapper struct {
	kueuealpha.CapacityProviderNormalizedCapacityFlavor
}

// MakeNormalizedCapacityFlavor creates a CapacityProviderNormalizedCapacityFlavor wrapper.
func MakeNormalizedCapacityFlavor(name string) *CapacityProviderNormalizedCapacityFlavorWrapper {
	return &CapacityProviderNormalizedCapacityFlavorWrapper{
		Name:      kueuealpha.ResourceFlavorReference(name),
		Resources: corev1.ResourceList{},
	}
}

// Resource adds a resource quantity to the flavor.
func (f *CapacityProviderNormalizedCapacityFlavorWrapper) Resource(name corev1.ResourceName, qty string) *CapacityProviderNormalizedCapacityFlavorWrapper {
	if f.Resources == nil {
		f.Resources = corev1.ResourceList{}
	}
	f.Resources[name] = resource.MustParse(qty)
	return f
}

// Obj returns the inner CapacityProviderNormalizedCapacityFlavor.
func (f *CapacityProviderNormalizedCapacityFlavorWrapper) Obj() kueuealpha.CapacityProviderNormalizedCapacityFlavor {
	return f.CapacityProviderNormalizedCapacityFlavor
}

// EffectiveCapacityWrapper wraps an EffectiveCapacity.
type EffectiveCapacityWrapper struct {
	kueuealpha.EffectiveCapacity
}

// MakeEffectiveCapacity creates an EffectiveCapacity wrapper.
func MakeEffectiveCapacity() *EffectiveCapacityWrapper {
	return &EffectiveCapacityWrapper{}
}

// Flavors appends flavors to the effective capacity.
func (w *EffectiveCapacityWrapper) Flavors(flavors ...kueuealpha.EffectiveCapacityFlavor) *EffectiveCapacityWrapper {
	w.EffectiveCapacity.Flavors = append(w.EffectiveCapacity.Flavors, flavors...)
	return w
}

// Obj returns the EffectiveCapacity.
func (w *EffectiveCapacityWrapper) Obj() *kueuealpha.EffectiveCapacity {
	return &w.EffectiveCapacity
}

// EffectiveCapacityFlavorWrapper wraps an EffectiveCapacityFlavor.
type EffectiveCapacityFlavorWrapper struct {
	kueuealpha.EffectiveCapacityFlavor
}

// MakeEffectiveCapacityFlavor creates an EffectiveCapacityFlavor wrapper.
func MakeEffectiveCapacityFlavor(name string) *EffectiveCapacityFlavorWrapper {
	return &EffectiveCapacityFlavorWrapper{
		Name:      kueuealpha.ResourceFlavorReference(name),
		Resources: corev1.ResourceList{},
	}
}

// Resource adds a resource quantity to the flavor.
func (f *EffectiveCapacityFlavorWrapper) Resource(name corev1.ResourceName, qty string) *EffectiveCapacityFlavorWrapper {
	if f.Resources == nil {
		f.Resources = corev1.ResourceList{}
	}
	f.Resources[name] = resource.MustParse(qty)
	return f
}

// Obj returns the inner EffectiveCapacityFlavor.
func (f *EffectiveCapacityFlavorWrapper) Obj() *kueuealpha.EffectiveCapacityFlavor {
	return &f.EffectiveCapacityFlavor
}

// PreemptionConfigWrapper wraps a PreemptionConfig.
type PreemptionConfigWrapper struct {
	kueuealpha.PreemptionConfig
}

// MakePreemptionConfig creates a PreemptionConfig wrapper.
func MakePreemptionConfig(name string) *PreemptionConfigWrapper {
	return &PreemptionConfigWrapper{
		Name: name,
	}
}

// Rule appends a rule to the PreemptionConfig.
func (pc *PreemptionConfigWrapper) Rule(
	name string,
	trigger kueuealpha.PreemptionConfigActivationTrigger,
	selectors ...kueuealpha.PreemptionConfigPreemptionCandidateSelector,
) *PreemptionConfigWrapper {
	return pc.RuleWithPreemptorSelector(name, trigger, nil, selectors...)
}

// RuleWithPreemptorSelector appends a rule with a custom PreemptorSelector to the PreemptionConfig.
func (pc *PreemptionConfigWrapper) RuleWithPreemptorSelector(
	name string,
	trigger kueuealpha.PreemptionConfigActivationTrigger,
	preemptorSelector *metav1.LabelSelector,
	selectors ...kueuealpha.PreemptionConfigPreemptionCandidateSelector,
) *PreemptionConfigWrapper {
	pc.Spec.Rules = append(pc.Spec.Rules, kueuealpha.PreemptionConfigPreemptionRule{
		Name:               name,
		ActivationPolicy:   kueuealpha.PreemptionConfigActivationPolicy{Trigger: trigger},
		PreemptorSelector:  preemptorSelector,
		CandidateSelectors: selectors,
	})
	return pc
}

// Rules sets the rules of the PreemptionConfig.
func (pc *PreemptionConfigWrapper) Rules(rules ...kueuealpha.PreemptionConfigPreemptionRule) *PreemptionConfigWrapper {
	pc.Spec.Rules = rules
	return pc
}

func (pc *PreemptionConfigWrapper) Label(k, v string) *PreemptionConfigWrapper {
	if pc.Labels == nil {
		pc.Labels = make(map[string]string)
	}
	pc.Labels[k] = v
	return pc
}

// Clone returns a deep copy of the PreemptionConfigWrapper.
func (pc *PreemptionConfigWrapper) Clone() *PreemptionConfigWrapper {
	return &PreemptionConfigWrapper{PreemptionConfig: *pc.DeepCopy()}
}

// Obj returns the inner PreemptionConfig.
func (pc *PreemptionConfigWrapper) Obj() *kueuealpha.PreemptionConfig {
	return &pc.PreemptionConfig
}

// CandidateSelectorWrapper wraps a PreemptionConfigPreemptionCandidateSelector.
type CandidateSelectorWrapper struct {
	kueuealpha.PreemptionConfigPreemptionCandidateSelector
}

// MakeCandidateSelector creates a CandidateSelectorWrapper with the given scope.
func MakeCandidateSelector(scope kueuealpha.PreemptionConfigPreemptionQueueScope) *CandidateSelectorWrapper {
	return &CandidateSelectorWrapper{
		Scope: scope,
	}
}

// LabelSelector sets the candidate workload label selector.
func (w *CandidateSelectorWrapper) LabelSelector(ls *metav1.LabelSelector) *CandidateSelectorWrapper {
	w.PreemptionConfigPreemptionCandidateSelector.LabelSelector = ls
	return w
}

// ClusterQueueSelector sets the candidate ClusterQueue label selector.
func (w *CandidateSelectorWrapper) ClusterQueueSelector(cqs *metav1.LabelSelector) *CandidateSelectorWrapper {
	w.PreemptionConfigPreemptionCandidateSelector.ClusterQueueSelector = cqs
	return w
}

// Priority sets the priority constraint for preemption candidates.
func (w *CandidateSelectorWrapper) Priority(mode kueuealpha.PreemptionConfigPriorityMode, cmp kueuealpha.NumericComparison) *CandidateSelectorWrapper {
	w.PreemptionConfigPreemptionCandidateSelector.Priority = &kueuealpha.PreemptionConfigPriorityConstraint{
		Mode:       mode,
		Comparison: cmp,
	}
	return w
}

// NumericLabels sets the numeric label constraints for preemption candidates.
func (w *CandidateSelectorWrapper) NumericLabels(constraints ...kueuealpha.PreemptionConfigNumericLabelConstraint) *CandidateSelectorWrapper {
	w.PreemptionConfigPreemptionCandidateSelector.NumericLabels = constraints
	return w
}

// Clone returns a deep copy of the CandidateSelectorWrapper.
func (w *CandidateSelectorWrapper) Clone() *CandidateSelectorWrapper {
	return &CandidateSelectorWrapper{PreemptionConfigPreemptionCandidateSelector: *w.DeepCopy()}
}

// Obj returns the inner PreemptionConfigPreemptionCandidateSelector.
func (w *CandidateSelectorWrapper) Obj() kueuealpha.PreemptionConfigPreemptionCandidateSelector {
	return w.PreemptionConfigPreemptionCandidateSelector
}

// NumericLabelConstraintWrapper wraps a PreemptionConfigNumericLabelConstraint.
type NumericLabelConstraintWrapper struct {
	kueuealpha.PreemptionConfigNumericLabelConstraint
}

// MakeNumericLabelConstraint creates a NumericLabelConstraintWrapper with the given label key.
func MakeNumericLabelConstraint(key string) *NumericLabelConstraintWrapper {
	return &NumericLabelConstraintWrapper{
		Key: key,
	}
}

// FallbackValue sets the fallback value used when the label is missing or not a valid integer.
func (w *NumericLabelConstraintWrapper) FallbackValue(value int32) *NumericLabelConstraintWrapper {
	w.PreemptionConfigNumericLabelConstraint.FallbackValue = &value
	return w
}

// Comparison sets how the candidate's label value compares to the preemptor's.
func (w *NumericLabelConstraintWrapper) Comparison(value kueuealpha.NumericComparison) *NumericLabelConstraintWrapper {
	w.PreemptionConfigNumericLabelConstraint.Comparison = &value
	return w
}

// MinValue sets the minimum label value a candidate workload can have.
func (w *NumericLabelConstraintWrapper) MinValue(value int32) *NumericLabelConstraintWrapper {
	w.PreemptionConfigNumericLabelConstraint.MinValue = &value
	return w
}

// MaxValue sets the maximum label value a candidate workload can have.
func (w *NumericLabelConstraintWrapper) MaxValue(value int32) *NumericLabelConstraintWrapper {
	w.PreemptionConfigNumericLabelConstraint.MaxValue = &value
	return w
}

// Clone returns a deep copy of the NumericLabelConstraintWrapper.
func (w *NumericLabelConstraintWrapper) Clone() *NumericLabelConstraintWrapper {
	return &NumericLabelConstraintWrapper{PreemptionConfigNumericLabelConstraint: *w.DeepCopy()}
}

// Obj returns the inner PreemptionConfigNumericLabelConstraint.
func (w *NumericLabelConstraintWrapper) Obj() kueuealpha.PreemptionConfigNumericLabelConstraint {
	return w.PreemptionConfigNumericLabelConstraint
}
