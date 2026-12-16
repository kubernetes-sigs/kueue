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

// MakeDynamicQuotaOrchestratorWithGenerateName creates a DynamicQuotaOrchestrator wrapper with a generateName prefix.
func MakeDynamicQuotaOrchestratorWithGenerateName(prefix string) *DynamicQuotaOrchestratorWrapper {
	return MakeDynamicQuotaOrchestrator("").GenerateName(prefix)
}

// GenerateName sets the generateName in the DynamicQuotaOrchestrator.
func (w *DynamicQuotaOrchestratorWrapper) GenerateName(prefix string) *DynamicQuotaOrchestratorWrapper {
	w.Name = ""
	w.ObjectMeta.GenerateName = prefix
	return w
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

// Finalizers sets the finalizers of the DynamicQuotaOrchestrator.
func (w *DynamicQuotaOrchestratorWrapper) Finalizers(finalizers ...string) *DynamicQuotaOrchestratorWrapper {
	w.ObjectMeta.Finalizers = finalizers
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
	if w.Spec.CapacityDistribution == nil {
		w.Spec.CapacityDistribution = &kueuealpha.CapacityDistribution{}
	}
	w.Spec.CapacityDistribution.SubtreeRootQuotaRef = kueuealpha.CapacityDistributionSubtreeRootRef{
		Kind: kind,
		Name: name,
	}
	return w
}

// ExcludedSubtreeRoot adds a ClusterQueue or Cohort to spec.capacityDistribution.excludedSubtreeRootQuotaRefs.
func (w *DynamicQuotaOrchestratorWrapper) ExcludedSubtreeRoot(kind kueuealpha.SubtreeRootRefKind, name string) *DynamicQuotaOrchestratorWrapper {
	if w.Spec.CapacityDistribution == nil {
		w.Spec.CapacityDistribution = &kueuealpha.CapacityDistribution{}
	}
	w.Spec.CapacityDistribution.ExcludedSubtreeRootQuotaRefs = append(w.Spec.CapacityDistribution.ExcludedSubtreeRootQuotaRefs, kueuealpha.CapacityDistributionSubtreeRootRef{
		Kind: kind,
		Name: name,
	})
	return w
}

// EffectiveQuotasTTL sets spec.capacityDistribution.effectiveQuotasTTLSeconds.
func (w *DynamicQuotaOrchestratorWrapper) EffectiveQuotasTTL(ttl time.Duration) *DynamicQuotaOrchestratorWrapper {
	if w.Spec.CapacityDistribution == nil {
		w.Spec.CapacityDistribution = &kueuealpha.CapacityDistribution{}
	}
	w.Spec.CapacityDistribution.EffectiveQuotasTTLSeconds = new(int32(ttl / time.Second))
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

// DeletionTimestamp sets a deletion timestamp on the CapacityProvider.
func (w *CapacityProviderWrapper) DeletionTimestamp(t time.Time) *CapacityProviderWrapper {
	w.CapacityProvider.DeletionTimestamp = new(metav1.NewTime(t).Rfc3339Copy())
	return w
}

// Finalizers sets the finalizers on the CapacityProvider.
func (w *CapacityProviderWrapper) Finalizers(fin ...string) *CapacityProviderWrapper {
	w.ObjectMeta.Finalizers = fin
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
	pc.Spec.Rules = append(pc.Spec.Rules, MakePreemptionRule(name, trigger, selectors...).Obj())
	return pc
}

// Rules sets the rules of the PreemptionConfig.
func (pc *PreemptionConfigWrapper) Rules(rules ...kueuealpha.PreemptionConfigPreemptionRule) *PreemptionConfigWrapper {
	pc.Spec.Rules = rules
	return pc
}

// Label sets a label of the PreemptionConfig.
func (pc *PreemptionConfigWrapper) Label(k, v string) *PreemptionConfigWrapper {
	if pc.Labels == nil {
		pc.Labels = make(map[string]string)
	}
	pc.Labels[k] = v
	return pc
}

// Annotation sets an annotation of the PreemptionConfig.
func (pc *PreemptionConfigWrapper) Annotation(k, v string) *PreemptionConfigWrapper {
	if pc.Annotations == nil {
		pc.Annotations = make(map[string]string)
	}
	pc.Annotations[k] = v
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

// PreemptionRuleWrapper wraps a PreemptionConfigPreemptionRule.
type PreemptionRuleWrapper struct {
	kueuealpha.PreemptionConfigPreemptionRule
}

// MakePreemptionRule creates a PreemptionRuleWrapper with the given name, trigger, and candidate selectors.
func MakePreemptionRule(
	name string,
	trigger kueuealpha.PreemptionConfigActivationTrigger,
	selectors ...kueuealpha.PreemptionConfigPreemptionCandidateSelector,
) *PreemptionRuleWrapper {
	return &PreemptionRuleWrapper{
		Name:               name,
		ActivationPolicy:   kueuealpha.PreemptionConfigActivationPolicy{Trigger: trigger},
		CandidateSelectors: selectors,
	}
}

// PreemptorSelector sets the PreemptorSelector on the rule.
func (r *PreemptionRuleWrapper) PreemptorSelector(ls *metav1.LabelSelector) *PreemptionRuleWrapper {
	r.PreemptionConfigPreemptionRule.PreemptorSelector = ls
	return r
}

// PreemptorPriorityClassSourceRef sets SourceRef on the rule's PreemptorPriorityClassSelector.
func (r *PreemptionRuleWrapper) PreemptorPriorityClassSourceRef(group kueuealpha.PriorityClassGroup, kind kueuealpha.PriorityClassKind) *PreemptionRuleWrapper {
	setPriorityClassSourceRef(&r.PreemptorPriorityClassSelector, group, kind)
	return r
}

// PreemptorPriorityClassIn appends an In requirement to the rule's PreemptorPriorityClassSelector.
func (r *PreemptionRuleWrapper) PreemptorPriorityClassIn(names ...string) *PreemptionRuleWrapper {
	appendPriorityClassRequirement(&r.PreemptorPriorityClassSelector, kueuealpha.PriorityClassSelectorOpIn, names...)
	return r
}

// PreemptorPriorityClassNotIn appends a NotIn requirement to the rule's PreemptorPriorityClassSelector.
func (r *PreemptionRuleWrapper) PreemptorPriorityClassNotIn(names ...string) *PreemptionRuleWrapper {
	appendPriorityClassRequirement(&r.PreemptorPriorityClassSelector, kueuealpha.PriorityClassSelectorOpNotIn, names...)
	return r
}

// Obj returns the inner PreemptionConfigPreemptionRule.
func (r *PreemptionRuleWrapper) Obj() kueuealpha.PreemptionConfigPreemptionRule {
	return r.PreemptionConfigPreemptionRule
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

// PriorityClassSourceRef sets SourceRef on the candidate's PriorityClassSelector.
func (w *CandidateSelectorWrapper) PriorityClassSourceRef(group kueuealpha.PriorityClassGroup, kind kueuealpha.PriorityClassKind) *CandidateSelectorWrapper {
	setPriorityClassSourceRef(&w.PriorityClassSelector, group, kind)
	return w
}

// PriorityClassIn appends an In requirement to the candidate's PriorityClassSelector.
func (w *CandidateSelectorWrapper) PriorityClassIn(names ...string) *CandidateSelectorWrapper {
	appendPriorityClassRequirement(&w.PriorityClassSelector, kueuealpha.PriorityClassSelectorOpIn, names...)
	return w
}

// PriorityClassNotIn appends a NotIn requirement to the candidate's PriorityClassSelector.
func (w *CandidateSelectorWrapper) PriorityClassNotIn(names ...string) *CandidateSelectorWrapper {
	appendPriorityClassRequirement(&w.PriorityClassSelector, kueuealpha.PriorityClassSelectorOpNotIn, names...)
	return w
}

// NumericLabels sets the numeric label constraints for preemption candidates.
func (w *CandidateSelectorWrapper) NumericLabels(constraints ...kueuealpha.PreemptionConfigNumericLabelConstraint) *CandidateSelectorWrapper {
	w.PreemptionConfigPreemptionCandidateSelector.NumericLabels = constraints
	return w
}

func (w *CandidateSelectorWrapper) Execution(constraint *kueuealpha.PreemptionConfigDurationConstraint) *CandidateSelectorWrapper {
	if w.TimeConstraints == nil {
		w.TimeConstraints = &kueuealpha.PreemptionConfigTimeConstraints{}
	}
	w.TimeConstraints.Execution = constraint
	return w
}

func (w *CandidateSelectorWrapper) SinceCreation(constraint *kueuealpha.PreemptionConfigDurationConstraint) *CandidateSelectorWrapper {
	if w.TimeConstraints == nil {
		w.TimeConstraints = &kueuealpha.PreemptionConfigTimeConstraints{}
	}
	w.TimeConstraints.SinceCreation = constraint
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

func setPriorityClassSourceRef(
	selector **kueuealpha.PreemptionConfigPriorityClassSelector,
	group kueuealpha.PriorityClassGroup,
	kind kueuealpha.PriorityClassKind,
) {
	if *selector == nil {
		*selector = &kueuealpha.PreemptionConfigPriorityClassSelector{}
	}
	(*selector).SourceRef = &kueuealpha.PriorityClassSourceRef{
		Group: group,
		Kind:  kind,
	}
}

func appendPriorityClassRequirement(
	selector **kueuealpha.PreemptionConfigPriorityClassSelector,
	operator kueuealpha.PriorityClassSelectorOperator,
	names ...string,
) {
	if *selector == nil {
		*selector = &kueuealpha.PreemptionConfigPriorityClassSelector{}
	}
	(*selector).NameExpressions = append((*selector).NameExpressions, kueuealpha.PriorityClassSelectorRequirement{
		Operator: operator,
		Values:   names,
	})
}

type PreemptionConfigTimeConstraintsWrapper struct {
	kueuealpha.PreemptionConfigTimeConstraints
}

func MakeTimeConstraints() *PreemptionConfigTimeConstraintsWrapper {
	return &PreemptionConfigTimeConstraintsWrapper{}
}

func (w *PreemptionConfigTimeConstraintsWrapper) Execution(constraint *kueuealpha.PreemptionConfigDurationConstraint) *PreemptionConfigTimeConstraintsWrapper {
	w.PreemptionConfigTimeConstraints.Execution = constraint
	return w
}

func (w *PreemptionConfigTimeConstraintsWrapper) SinceCreation(constraint *kueuealpha.PreemptionConfigDurationConstraint) *PreemptionConfigTimeConstraintsWrapper {
	w.PreemptionConfigTimeConstraints.SinceCreation = constraint
	return w
}

func (w *PreemptionConfigTimeConstraintsWrapper) Clone() *PreemptionConfigTimeConstraintsWrapper {
	return &PreemptionConfigTimeConstraintsWrapper{PreemptionConfigTimeConstraints: *w.DeepCopy()}
}

func (w *PreemptionConfigTimeConstraintsWrapper) Obj() *kueuealpha.PreemptionConfigTimeConstraints {
	return &w.PreemptionConfigTimeConstraints
}

type PreemptionConfigDurationConstraintWrapper struct {
	kueuealpha.PreemptionConfigDurationConstraint
}

func MakeDurationConstraint() *PreemptionConfigDurationConstraintWrapper {
	return &PreemptionConfigDurationConstraintWrapper{}
}

func (w *PreemptionConfigDurationConstraintWrapper) MinSeconds(value int32) *PreemptionConfigDurationConstraintWrapper {
	w.PreemptionConfigDurationConstraint.MinSeconds = &value
	return w
}

func (w *PreemptionConfigDurationConstraintWrapper) MaxSeconds(value int32) *PreemptionConfigDurationConstraintWrapper {
	w.PreemptionConfigDurationConstraint.MaxSeconds = &value
	return w
}

func (w *PreemptionConfigDurationConstraintWrapper) Comparison(value kueuealpha.NumericComparison) *PreemptionConfigDurationConstraintWrapper {
	w.PreemptionConfigDurationConstraint.Comparison = &value
	return w
}

func (w *PreemptionConfigDurationConstraintWrapper) Clone() *PreemptionConfigDurationConstraintWrapper {
	return &PreemptionConfigDurationConstraintWrapper{PreemptionConfigDurationConstraint: *w.DeepCopy()}
}

func (w *PreemptionConfigDurationConstraintWrapper) Obj() *kueuealpha.PreemptionConfigDurationConstraint {
	return &w.PreemptionConfigDurationConstraint
}

// MultiKueueCapacityProviderConfigWrapper wraps a MultiKueueCapacityProviderConfig.
type MultiKueueCapacityProviderConfigWrapper struct {
	kueuealpha.MultiKueueCapacityProviderConfig
}

// MakeMultiKueueCapacityProviderConfig creates a MultiKueueCapacityProviderConfig wrapper.
func MakeMultiKueueCapacityProviderConfig(name string) *MultiKueueCapacityProviderConfigWrapper {
	return &MultiKueueCapacityProviderConfigWrapper{
		APIVersion: kueuealpha.SchemeGroupVersion.String(),
		Kind:       "MultiKueueCapacityProviderConfig",
		Name:       name,
	}
}

// MakeMultiKueueCapacityProviderConfigWithGenerateName creates a MultiKueueCapacityProviderConfig wrapper with a generateName prefix.
func MakeMultiKueueCapacityProviderConfigWithGenerateName(prefix string) *MultiKueueCapacityProviderConfigWrapper {
	return MakeMultiKueueCapacityProviderConfig("").GenerateName(prefix)
}

// GenerateName sets the generateName in the MultiKueueCapacityProviderConfig.
func (w *MultiKueueCapacityProviderConfigWrapper) GenerateName(prefix string) *MultiKueueCapacityProviderConfigWrapper {
	w.Name = ""
	w.ObjectMeta.GenerateName = prefix
	return w
}

// Obj returns the inner MultiKueueCapacityProviderConfig.
func (w *MultiKueueCapacityProviderConfigWrapper) Obj() *kueuealpha.MultiKueueCapacityProviderConfig {
	return &w.MultiKueueCapacityProviderConfig
}

// Clone returns a deep copy of the wrapper.
func (w *MultiKueueCapacityProviderConfigWrapper) Clone() *MultiKueueCapacityProviderConfigWrapper {
	return &MultiKueueCapacityProviderConfigWrapper{MultiKueueCapacityProviderConfig: *w.DeepCopy()}
}

// ManagerSubtreeRootRef sets the managerSubtreeRootRef of the MultiKueueCapacityProviderConfig.
func (w *MultiKueueCapacityProviderConfigWrapper) ManagerSubtreeRootRef(kind kueuealpha.SubtreeRootRefKind, name string) *MultiKueueCapacityProviderConfigWrapper {
	w.Spec.ManagerSubtreeRootRef = kueuealpha.CapacityDistributionSubtreeRootRef{
		Kind: kind,
		Name: name,
	}
	return w
}

// PreemptionLimitWrapper wraps a PreemptionLimit.
type PreemptionLimitWrapper struct {
	kueuealpha.PreemptionLimit
}

// MakePreemptionLimit creates a PreemptionLimit wrapper with the given aggregation.
func MakePreemptionLimit(name string, aggregation kueuealpha.PreemptionLimitAggregation) *PreemptionLimitWrapper {
	return &PreemptionLimitWrapper{
		Name: name,
		Spec: kueuealpha.PreemptionLimitSpec{
			Aggregation: aggregation,
		},
	}
}

// Clone returns a deep copy of the PreemptionLimitWrapper.
func (pl *PreemptionLimitWrapper) Clone() *PreemptionLimitWrapper {
	return &PreemptionLimitWrapper{PreemptionLimit: *pl.DeepCopy()}
}

// Obj returns the inner PreemptionLimit.
func (pl *PreemptionLimitWrapper) Obj() *kueuealpha.PreemptionLimit {
	return &pl.PreemptionLimit
}

// Aggregation sets the aggregation of the PreemptionLimit.
func (pl *PreemptionLimitWrapper) Aggregation(aggregation kueuealpha.PreemptionLimitAggregation) *PreemptionLimitWrapper {
	pl.Spec.Aggregation = aggregation
	return pl
}

// UID sets the UID of the PreemptionLimit.
func (pl *PreemptionLimitWrapper) UID(uid types.UID) *PreemptionLimitWrapper {
	pl.PreemptionLimit.UID = uid
	return pl
}

// Limit sets the number of preemptions allowed within the window.
func (pl *PreemptionLimitWrapper) Limit(limit int32) *PreemptionLimitWrapper {
	pl.Spec.Limit = limit
	return pl
}

// WindowSeconds sets the sliding window duration, in seconds.
func (pl *PreemptionLimitWrapper) WindowSeconds(seconds int32) *PreemptionLimitWrapper {
	pl.Spec.WindowSeconds = seconds
	return pl
}

// ConfigSelector sets the selector of the PreemptionConfigs the limit applies to.
func (pl *PreemptionLimitWrapper) ConfigSelector(selector metav1.LabelSelector) *PreemptionLimitWrapper {
	pl.Spec.ConfigSelector = selector
	return pl
}

// PreemptorClusterQueueSelector sets the selector of the preempting ClusterQueues the limit applies to.
func (pl *PreemptionLimitWrapper) PreemptorClusterQueueSelector(selector *metav1.LabelSelector) *PreemptionLimitWrapper {
	pl.Spec.PreemptorClusterQueueSelector = selector
	return pl
}

// PreempteeClusterQueueSelector sets the selector of the preemptee ClusterQueues the limit applies to.
func (pl *PreemptionLimitWrapper) PreempteeClusterQueueSelector(selector *metav1.LabelSelector) *PreemptionLimitWrapper {
	pl.Spec.PreempteeClusterQueueSelector = selector
	return pl
}

// Generation sets the generation of the PreemptionLimit.
func (pl *PreemptionLimitWrapper) Generation(generation int64) *PreemptionLimitWrapper {
	pl.ObjectMeta.Generation = generation
	return pl
}
