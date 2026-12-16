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
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/util/resourcegroups"
)

// updatePlan is the planned update of status.effectiveQuotas of one
// ClusterQueue or Cohort.
type updatePlan struct {
	obj  client.Object
	kind kueuealpha.SubtreeRootRefKind
	// final is the distributed effective quotas.
	final *kueue.EffectiveQuotaStatus
	// current holds the quotas that the scheduler uses now, by flavor and resource.
	current map[quotaKey]kueue.ResourceQuota
	// increased and decreased list the flavor and resource pairs present in final
	// whose nominal quota is higher or lower than in current. removed lists pairs
	// with positive nominal quota in current that final no longer lists.
	increased, decreased, removed []quotaKey
}

// withKeptDecreases returns a copy of p.final in which every flavor and resource
// pair in keys whose nominalQuota is lower than in p.current keeps its current
// quota, including its borrowingLimit and lendingLimit. It returns p.final
// unchanged and false when no pair in p.decreased is in keys.
func (p *updatePlan) withKeptDecreases(keys sets.Set[quotaKey]) (*kueue.EffectiveQuotaStatus, bool) {
	if !slices.ContainsFunc(p.decreased, keys.Has) {
		return p.final, false
	}
	kept := p.final.DeepCopy()
	for _, rg := range kept.ResourceGroups {
		for _, flavor := range rg.Flavors {
			for i, res := range flavor.Resources {
				key := quotaKey{flavor: kueuealpha.ResourceFlavorReference(flavor.Name), resource: res.Name}
				if !keys.Has(key) {
					continue
				}
				if currentQuota, found := p.current[key]; found && currentQuota.NominalQuota.Cmp(res.NominalQuota) > 0 {
					flavor.Resources[i] = *currentQuota.DeepCopy()
				}
			}
		}
	}
	return kept, true
}

func (p *updatePlan) effectiveQuotas() *kueue.EffectiveQuotaStatus {
	switch o := p.obj.(type) {
	case *kueue.ClusterQueue:
		return o.Status.EffectiveQuotas
	case *kueue.Cohort:
		return o.Status.EffectiveQuotas
	default:
		return nil
	}
}

func (p *updatePlan) setEffectiveQuotas(quotas *kueue.EffectiveQuotaStatus) {
	switch o := p.obj.(type) {
	case *kueue.ClusterQueue:
		o.Status.EffectiveQuotas = quotas
	case *kueue.Cohort:
		o.Status.EffectiveQuotas = quotas
	}
}

// planEffectiveQuotasUpdates builds the planned status updates for all target
// ClusterQueues and Cohorts, and returns the flavor and resource pairs whose
// nominal quota at least one target increases.
func planEffectiveQuotasUpdates(
	orchestratorName string,
	targetClusterQueues []kueue.ClusterQueue,
	targetCohorts []kueue.Cohort,
	allocatedQuantities map[quotaKey]map[string]resource.Quantity,
) ([]updatePlan, sets.Set[quotaKey]) {
	updates := make([]updatePlan, 0, len(targetClusterQueues)+len(targetCohorts))
	increasedKeys := sets.New[quotaKey]()
	add := func(
		obj client.Object,
		kind kueuealpha.SubtreeRootRefKind,
		specResourceGroups []kueue.ResourceGroup,
		currentResourceGroups []kueue.ResourceGroup,
	) {
		final := buildEffectiveQuotas(
			orchestratorName,
			kind,
			specResourceGroups,
			allocatedQuantities,
			getParticipantID(kind, obj.GetName()),
		)
		update := planEffectiveQuotasUpdate(obj, kind, currentResourceGroups, final)
		increasedKeys.Insert(update.increased...)
		updates = append(updates, update)
	}
	for i := range targetClusterQueues {
		clusterQueue := &targetClusterQueues[i]
		add(clusterQueue, kueuealpha.ClusterQueueSubtreeRootRefKind, clusterQueue.Spec.ResourceGroups, resourcegroups.EffectiveResourceGroups(clusterQueue))
	}
	for i := range targetCohorts {
		cohort := &targetCohorts[i]
		add(cohort, kueuealpha.CohortSubtreeRootRefKind, cohort.Spec.ResourceGroups, resourcegroups.EffectiveCohortResourceGroups(cohort))
	}
	return updates, increasedKeys
}

// planEffectiveQuotasUpdate compares final with the quotas that the scheduler uses
// now: status.effectiveQuotas while it is active, and spec.resourceGroups otherwise.
func planEffectiveQuotasUpdate(
	obj client.Object,
	kind kueuealpha.SubtreeRootRefKind,
	currentResourceGroups []kueue.ResourceGroup,
	final *kueue.EffectiveQuotaStatus,
) updatePlan {
	plan := updatePlan{
		obj:     obj,
		kind:    kind,
		final:   final,
		current: indexResourceQuotas(currentResourceGroups),
	}
	finalQuotas := indexResourceQuotas(final.ResourceGroups)
	for key, quota := range finalQuotas {
		switch quota.NominalQuota.Cmp(plan.current[key].NominalQuota) {
		case 1:
			plan.increased = append(plan.increased, key)
		case -1:
			plan.decreased = append(plan.decreased, key)
		}
	}
	// A flavor or resource that spec.resourceGroups no longer lists loses its quota.
	for key, quota := range plan.current {
		if _, found := finalQuotas[key]; !found && quota.NominalQuota.Sign() > 0 {
			plan.removed = append(plan.removed, key)
		}
	}
	return plan
}

// indexResourceQuotas indexes the quotas of the resource groups by flavor and resource.
func indexResourceQuotas(resourceGroups []kueue.ResourceGroup) map[quotaKey]kueue.ResourceQuota {
	quotas := make(map[quotaKey]kueue.ResourceQuota)
	for _, rg := range resourceGroups {
		for _, flavor := range rg.Flavors {
			for _, quota := range flavor.Resources {
				quotas[quotaKey{flavor: kueuealpha.ResourceFlavorReference(flavor.Name), resource: quota.Name}] = quota
			}
		}
	}
	return quotas
}
