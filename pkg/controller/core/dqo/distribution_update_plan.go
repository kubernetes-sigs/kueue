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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utildqo "sigs.k8s.io/kueue/pkg/util/dqo"
	"sigs.k8s.io/kueue/pkg/util/resourcegroups"
)

// updatePlan is the planned update of status.effectiveQuotas of one
// ClusterQueue or Cohort. It compares the distributed quotas with the quotas
// that the scheduler uses now.
type updatePlan struct {
	obj  client.Object
	kind kueuealpha.SubtreeRootRefKind
	// final is the distributed effective quotas.
	final *kueue.EffectiveQuotaStatus

	// hasIncrease is true if at least one nominal quota goes up.
	hasIncrease bool
	// hasDecrease is true if at least one nominal quota goes down. This
	// includes a positive nominal quota that final no longer lists.
	hasDecrease bool
	// removesQuota is true if final no longer lists a flavor or resource that
	// has a positive nominal quota now. DQO does not renew such quotas.
	removesQuota bool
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

// renewableQuotas returns a copy of status.effectiveQuotas of p.obj. After a
// failed update with an increase, DQO only renews its expirationTime.
// renewableQuotas returns nil if DQO must not renew these quotas: the scheduler
// does not use them (they are not set or they are expired), another
// orchestrator wrote them, or they hold a quota that spec.resourceGroups no
// longer lists.
func (p *updatePlan) renewableQuotas() *kueue.EffectiveQuotaStatus {
	var old *kueue.EffectiveQuotaStatus
	var conditions []metav1.Condition
	switch o := p.obj.(type) {
	case *kueue.ClusterQueue:
		old, conditions = o.Status.EffectiveQuotas, o.Status.Conditions
	case *kueue.Cohort:
		old, conditions = o.Status.EffectiveQuotas, o.Status.Conditions
	}
	if old == nil || p.removesQuota || utildqo.IsInactive(conditions) || old.OrchestratorRef != p.final.OrchestratorRef {
		return nil
	}
	return old.DeepCopy()
}

// planEffectiveQuotasUpdates builds the planned status updates for all target
// ClusterQueues and Cohorts.
func planEffectiveQuotasUpdates(
	orchestratorName string,
	targetClusterQueues []kueue.ClusterQueue,
	targetCohorts []kueue.Cohort,
	allocatedQuantities map[quotaKey]map[string]resource.Quantity,
	observation *kueue.LocalCapacityObservation,
) []updatePlan {
	updates := make([]updatePlan, 0, len(targetClusterQueues)+len(targetCohorts))
	add := func(
		obj client.Object,
		kind kueuealpha.SubtreeRootRefKind,
		specResourceGroups []kueue.ResourceGroup,
		currentResourceGroups []kueue.ResourceGroup,
	) {
		participantID := getParticipantID(kind, obj.GetName())
		final := buildEffectiveQuotas(
			orchestratorName,
			kind,
			specResourceGroups,
			allocatedQuantities,
			participantID,
		)
		if cq, ok := obj.(*kueue.ClusterQueue); ok && observation != nil && cq.Spec.CohortName == "" &&
			allQuotasAllocated(specResourceGroups, allocatedQuantities, participantID) {
			final.LocalCapacityObservation = observation
		}
		updates = append(updates, planEffectiveQuotasUpdate(obj, kind, currentResourceGroups, final))
	}
	for i := range targetClusterQueues {
		clusterQueue := &targetClusterQueues[i]
		add(clusterQueue, kueuealpha.ClusterQueueSubtreeRootRefKind, clusterQueue.Spec.ResourceGroups, resourcegroups.EffectiveResourceGroups(clusterQueue))
	}
	for i := range targetCohorts {
		cohort := &targetCohorts[i]
		add(cohort, kueuealpha.CohortSubtreeRootRefKind, cohort.Spec.ResourceGroups, resourcegroups.EffectiveCohortResourceGroups(cohort))
	}
	return updates
}

// planEffectiveQuotasUpdate compares final with the quotas that the scheduler uses
// now: status.effectiveQuotas while it is active, and spec.resourceGroups otherwise.
func planEffectiveQuotasUpdate(
	obj client.Object,
	kind kueuealpha.SubtreeRootRefKind,
	currentResourceGroups []kueue.ResourceGroup,
	final *kueue.EffectiveQuotaStatus,
) updatePlan {
	plan := updatePlan{obj: obj, kind: kind, final: final}
	current := indexResourceQuotas(currentResourceGroups)
	desired := indexResourceQuotas(final.ResourceGroups)
	for key, quota := range desired {
		switch quota.NominalQuota.Cmp(current[key].NominalQuota) {
		case 1:
			plan.hasIncrease = true
		case -1:
			plan.hasDecrease = true
		}
	}
	// A flavor or resource that spec.resourceGroups no longer lists loses its quota.
	for key, quota := range current {
		if _, found := desired[key]; !found && quota.NominalQuota.Sign() > 0 {
			plan.hasDecrease = true
			plan.removesQuota = true
			break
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
