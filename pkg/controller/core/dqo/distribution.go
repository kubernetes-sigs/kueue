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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gopkg.in/inf.v0"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/util/api"
	utildqo "sigs.k8s.io/kueue/pkg/util/dqo"
)

// reconcileDistribution performs Phase 2 reconciliation: validates subtree conflicts, resolves the target hierarchy, and distributes effective quotas.
// After a successful distribution it returns when the earliest expirationTime in the subtree needs renewal.
func (r *Reconciler) reconcileDistribution(ctx context.Context, orchestrator *kueuealpha.DynamicQuotaOrchestrator, effectiveCapacity *kueuealpha.EffectiveCapacity) (time.Time, error) {
	rootRef := orchestrator.Spec.CapacityDistribution.SubtreeRootQuotaRef
	if rootRef.Kind != kueuealpha.CohortSubtreeRootRefKind && rootRef.Kind != kueuealpha.ClusterQueueSubtreeRootRefKind {
		r.setDistributionCondition(orchestrator, metav1.ConditionFalse, kueuealpha.DynamicQuotaOrchestratorReasonMisconfigured, fmt.Sprintf("unsupported subtree root kind %q", rootRef.Kind))
		return time.Time{}, nil
	}

	otherOrchestrators, err := r.listDistributingDQOs(ctx)
	if err != nil {
		return time.Time{}, err
	}

	conflictMsg, err := r.findConflictingDistributingDQO(ctx, orchestrator, otherOrchestrators)
	if err != nil {
		return time.Time{}, err
	}
	if conflictMsg != "" {
		r.setDistributionCondition(orchestrator, metav1.ConditionFalse, kueuealpha.DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator, conflictMsg)
		return time.Time{}, nil
	}

	tree, err := r.resolveSubtree(ctx, rootRef, sets.New(orchestrator.Spec.CapacityDistribution.ExcludedSubtreeRootQuotaRefs...))
	if err != nil {
		if apierrors.IsNotFound(err) {
			r.setDistributionCondition(orchestrator, metav1.ConditionFalse, kueuealpha.DynamicQuotaOrchestratorReasonMisconfigured, fmt.Sprintf("%s %q not found", rootRef.Kind, rootRef.Name))
			return time.Time{}, nil
		}
		return time.Time{}, err
	}

	// Excluded ClusterQueues and Cohorts are skipped because this orchestrator only clears its own effectiveQuotas on them.
	conflictMsg, err = r.findOwnershipConflict(ctx, orchestrator, tree.clusterQueues, tree.cohorts, otherOrchestrators)
	if err != nil {
		return time.Time{}, err
	}
	if conflictMsg != "" {
		r.setDistributionCondition(orchestrator, metav1.ConditionFalse, kueuealpha.DynamicQuotaOrchestratorReasonEffectiveQuotasConflict, conflictMsg)
		return time.Time{}, nil
	}

	allocatedQuantities := calculateAllocations(effectiveCapacity, tree)
	renewAt, err := r.applyEffectiveQuotas(ctx, orchestrator.Name, utildqo.EffectiveQuotasTTL(orchestrator), tree, allocatedQuantities)
	if err != nil {
		// Earlier participants may already have received new quotas.
		r.setDistributionCondition(orchestrator, metav1.ConditionUnknown,
			kueuealpha.DynamicQuotaOrchestratorReasonDistributionIncomplete, err.Error())
		return time.Time{}, err
	}

	r.setDistributionCondition(orchestrator, metav1.ConditionTrue, kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed, "Quotas successfully distributed")
	return renewAt, nil
}

// listDistributingDQOs returns all DynamicQuotaOrchestrators currently configured for distribution.
func (r *Reconciler) listDistributingDQOs(ctx context.Context) ([]kueuealpha.DynamicQuotaOrchestrator, error) {
	var list kueuealpha.DynamicQuotaOrchestratorList
	if err := r.client.List(ctx, &list, client.MatchingFields{
		indexer.DynamicQuotaOrchestratorIsDistributingKey: "true",
	}); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// findConflictingDistributingDQO checks if another distributing DQO conflicts by being an ancestor or an older instance on the same root.
// It returns a non-empty conflict message string if a conflict is found, or an empty string if no conflict exists.
func (r *Reconciler) findConflictingDistributingDQO(
	ctx context.Context,
	orchestrator *kueuealpha.DynamicQuotaOrchestrator,
	otherOrchestrators []kueuealpha.DynamicQuotaOrchestrator,
) (string, error) {
	currentRoot := orchestrator.Spec.CapacityDistribution.SubtreeRootQuotaRef
	for _, otherOrchestrator := range otherOrchestrators {
		if otherOrchestrator.Name == orchestrator.Name || !otherOrchestrator.DeletionTimestamp.IsZero() {
			continue
		}

		otherRoot := otherOrchestrator.Spec.CapacityDistribution.SubtreeRootQuotaRef
		isAncestor, err := r.isStrictAncestor(ctx, otherRoot, currentRoot)
		if err != nil {
			return "", err
		}
		if isAncestor {
			return fmt.Sprintf("Conflicts with ancestor DynamicQuotaOrchestrator %q", otherOrchestrator.Name), nil
		}

		if otherRoot == currentRoot && hasPrecedence(&otherOrchestrator, orchestrator) {
			return fmt.Sprintf("Conflicts with older DynamicQuotaOrchestrator %q", otherOrchestrator.Name), nil
		}
	}
	return "", nil
}

// findOwnershipConflict checks whether any target ClusterQueue or Cohort is currently managed by another active distributing orchestrator.
// If the target object is managed by a descendant orchestrator, the current ancestor orchestrator has higher precedence and is allowed to take over.
func (r *Reconciler) findOwnershipConflict(
	ctx context.Context,
	orchestrator *kueuealpha.DynamicQuotaOrchestrator,
	targetClusterQueues []kueue.ClusterQueue,
	targetCohorts []kueue.Cohort,
	otherOrchestrators []kueuealpha.DynamicQuotaOrchestrator,
) (string, error) {
	currentRoot := orchestrator.Spec.CapacityDistribution.SubtreeRootQuotaRef
	for _, clusterQueue := range targetClusterQueues {
		msg, err := r.checkManagedConflict(
			ctx,
			orchestrator,
			currentRoot,
			kueuealpha.ClusterQueueSubtreeRootRefKind,
			clusterQueue.Name,
			clusterQueue.Status.EffectiveQuotas,
			otherOrchestrators,
		)
		if err != nil || msg != "" {
			return msg, err
		}
	}
	for _, cohort := range targetCohorts {
		msg, err := r.checkManagedConflict(ctx, orchestrator, currentRoot, kueuealpha.CohortSubtreeRootRefKind, cohort.Name, cohort.Status.EffectiveQuotas, otherOrchestrators)
		if err != nil || msg != "" {
			return msg, err
		}
	}
	return "", nil
}

// checkManagedConflict verifies whether an individual object's EffectiveQuotas is owned by another active distributing orchestrator.
// It returns a conflict message for a competing owner, and an error for failed hierarchy reads.
func (r *Reconciler) checkManagedConflict(
	ctx context.Context,
	orchestrator *kueuealpha.DynamicQuotaOrchestrator,
	currentRoot kueuealpha.CapacityDistributionSubtreeRootRef,
	kind kueuealpha.SubtreeRootRefKind,
	name string,
	quotas *kueue.EffectiveQuotaStatus,
	otherOrchestrators []kueuealpha.DynamicQuotaOrchestrator,
) (string, error) {
	if quotas == nil {
		return "", nil
	}
	ref := quotas.OrchestratorRef
	if !isDynamicQuotaOrchestratorRef(ref) {
		return fmt.Sprintf("%s %q already managed by %s/%s", kind, name, ref.Kind, ref.Name), nil
	}
	if ref.Name == orchestrator.Name {
		return "", nil
	}
	idx := slices.IndexFunc(otherOrchestrators, func(o kueuealpha.DynamicQuotaOrchestrator) bool {
		return o.Name == ref.Name
	})
	if idx == -1 {
		return "", nil
	}

	other := &otherOrchestrators[idx]
	if !other.DeletionTimestamp.IsZero() || other.Spec.CapacityDistribution == nil {
		return "", nil
	}

	if isDistributedFalse(other) {
		// The other orchestrator is deactivated; its effective quota can be taken over.
		return "", nil
	}
	covered, err := r.subtreeCovers(ctx, other.Spec.CapacityDistribution.SubtreeRootQuotaRef, kind, name)
	if err != nil {
		return "", err
	}
	if !covered {
		// The previous owner no longer reaches this target, so its reference is stale.
		return "", nil
	}
	isAncestor, err := r.isStrictAncestor(ctx, currentRoot, other.Spec.CapacityDistribution.SubtreeRootQuotaRef)
	if err != nil {
		return "", err
	}
	if isAncestor {
		// Current orchestrator is a strict ancestor of the managing orchestrator, so it has precedence.
		return "", nil
	}
	if other.Spec.CapacityDistribution.SubtreeRootQuotaRef == currentRoot && hasPrecedence(orchestrator, other) {
		// Current orchestrator has the same root and has precedence (older or UID tie-break).
		return "", nil
	}
	return fmt.Sprintf("%s %q already managed by %s/%s", kind, name, ref.Kind, ref.Name), nil
}

// subtreeCovers conservatively treats a missing root or target, or a cyclic
// hierarchy, as covered: it cannot prove that the previous owner has stopped
// managing the target.
func (r *Reconciler) subtreeCovers(ctx context.Context, root kueuealpha.CapacityDistributionSubtreeRootRef, kind kueuealpha.SubtreeRootRefKind, name string) (bool, error) {
	var rootObj client.Object
	switch root.Kind {
	case kueuealpha.CohortSubtreeRootRefKind:
		rootObj = &kueue.Cohort{}
	case kueuealpha.ClusterQueueSubtreeRootRefKind:
		rootObj = &kueue.ClusterQueue{}
	default:
		return true, nil
	}
	if err := r.client.Get(ctx, types.NamespacedName{Name: root.Name}, rootObj); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	if root.Kind == kind && root.Name == name {
		return true, nil
	}
	if root.Kind == kueuealpha.ClusterQueueSubtreeRootRefKind {
		return false, nil
	}

	target := kueuealpha.CapacityDistributionSubtreeRootRef{Kind: kind, Name: name}
	result, err := r.ancestry(ctx, root, target)
	return result != ancestorAbsent, err
}

// isDistributedFalse reports whether Distributed is present and False.
func isDistributedFalse(orchestrator *kueuealpha.DynamicQuotaOrchestrator) bool {
	return apimeta.IsStatusConditionFalse(orchestrator.Status.Conditions, kueuealpha.DynamicQuotaOrchestratorDistributed)
}

// isDynamicQuotaOrchestratorRef reports whether ref points to a DynamicQuotaOrchestrator.
func isDynamicQuotaOrchestratorRef(ref kueue.EffectiveQuotaStatusOrchestratorRef) bool {
	return ref.Kind == dynamicQuotaOrchestratorKind && (ref.APIGroup == "" || ref.APIGroup == kueuealpha.SchemeGroupVersion.Group)
}

// ownsEffectiveQuotas reports whether the DynamicQuotaOrchestrator with the given name wrote the effective quotas.
func ownsEffectiveQuotas(orchestratorName string, quotas *kueue.EffectiveQuotaStatus) bool {
	return quotas != nil && isDynamicQuotaOrchestratorRef(quotas.OrchestratorRef) && quotas.OrchestratorRef.Name == orchestratorName
}

// calculateAllocations distributes total capacity across all flavors and resources to participant nodes in the subtree.
// A flavor present in the effective capacity is fully orchestrated: every (flavor, resource) pair declared
// in the subtree that is missing from its resources is distributed as zero instead of falling back to
// spec.resourceGroups.
// The excluded ClusterQueues and Cohorts are not participants. They keep the nominal quotas of
// spec.resourceGroups, so the participants share only the capacity that is left.
func calculateAllocations(
	effectiveCapacity *kueuealpha.EffectiveCapacity,
	tree *subtree,
) map[quotaKey]map[string]resource.Quantity {
	participantsByKey := indexParticipantsByQuotaKey(tree.cohorts, tree.clusterQueues)
	excludedQuotas := sumSpecNominalQuotas(indexParticipantsByQuotaKey(tree.excludedCohorts, tree.excludedClusterQueues))
	allocatedQuantities := make(map[quotaKey]map[string]resource.Quantity)
	orchestratedFlavors := sets.New[kueuealpha.ResourceFlavorReference]()
	for _, flavor := range effectiveCapacity.Flavors {
		orchestratedFlavors.Insert(flavor.Name)
		for resourceName, totalCapacity := range flavor.Resources {
			key := quotaKey{flavor: flavor.Name, resource: resourceName}
			capacity := totalCapacity
			if excludedQuota, found := excludedQuotas[key]; found {
				capacity = capacityWithoutExcludedQuota(totalCapacity, excludedQuota)
			}
			allocatedQuantities[key] = distributeCapacityProportionally(resourceName, capacity, participantsByKey[key])
		}
	}
	for key, participants := range participantsByKey {
		if _, found := allocatedQuantities[key]; found || !orchestratedFlavors.Has(key.flavor) {
			continue
		}
		allocatedQuantities[key] = distributeCapacityProportionally(key.resource, *resource.NewQuantity(0, resource.DecimalSI), participants)
	}
	return allocatedQuantities
}

// sumSpecNominalQuotas returns the sum of the spec.resourceGroups nominal quotas of the participants, by flavor and resource.
func sumSpecNominalQuotas(participantsByKey map[quotaKey][]quotaParticipant) map[quotaKey]resource.Quantity {
	sums := make(map[quotaKey]resource.Quantity, len(participantsByKey))
	for key, participants := range participantsByKey {
		var sum resource.Quantity
		for _, participant := range participants {
			sum.Add(participant.specNominalQuota)
		}
		sums[key] = sum
	}
	return sums
}

// capacityWithoutExcludedQuota returns the capacity that is left for the participants after the excluded
// ClusterQueues and Cohorts keep their nominal quota. It is zero when the excluded quota is not below the capacity.
func capacityWithoutExcludedQuota(capacity, excludedQuota resource.Quantity) resource.Quantity {
	if excludedQuota.Cmp(capacity) >= 0 {
		return *resource.NewQuantity(0, capacity.Format)
	}
	left := capacity.DeepCopy()
	left.Sub(excludedQuota)
	return left
}

// applyEffectiveQuotas updates status.effectiveQuotas on all target ClusterQueues and Cohorts in the subtree,
// removes status.effectiveQuotas written by this orchestrator from excluded ClusterQueues and Cohorts,
// and returns when the earliest expirationTime among them needs renewal. With a ttl of 0 it writes no expirationTime
// and returns the zero time.
func (r *Reconciler) applyEffectiveQuotas(
	ctx context.Context,
	orchestratorName string,
	ttl time.Duration,
	tree *subtree,
	allocatedQuantities map[quotaKey]map[string]resource.Quantity,
) (time.Time, error) {
	var errs []error
	var earliest time.Time
	// The clock is read per target, so a long pass does not write an
	// expirationTime that has already passed.
	setExpirationTime := func(oldEffectiveQuotas, newEffectiveQuotas *kueue.EffectiveQuotaStatus) {
		if ttl == 0 {
			return
		}
		newEffectiveQuotas.ExpirationTime = nextExpirationTime(oldEffectiveQuotas, newEffectiveQuotas, ttl, r.clock.Now())
		if earliest.IsZero() || newEffectiveQuotas.ExpirationTime.Time.Before(earliest) {
			earliest = newEffectiveQuotas.ExpirationTime.Time
		}
	}

	// Step 1: Apply calculated effective quotas to all target ClusterQueues in the subtree.
	for i := range tree.clusterQueues {
		clusterQueue := &tree.clusterQueues[i]
		newEffectiveQuotas := buildEffectiveQuotas(
			orchestratorName,
			kueuealpha.ClusterQueueSubtreeRootRefKind,
			clusterQueue.Spec.ResourceGroups,
			allocatedQuantities,
			getParticipantID(kueuealpha.ClusterQueueSubtreeRootRefKind, clusterQueue.Name),
		)
		setExpirationTime(clusterQueue.Status.EffectiveQuotas, newEffectiveQuotas)
		if !equality.Semantic.DeepEqual(clusterQueue.Status.EffectiveQuotas, newEffectiveQuotas) {
			clusterQueue.Status.EffectiveQuotas = newEffectiveQuotas
			if err := r.client.Status().Update(ctx, clusterQueue); err != nil {
				errs = append(errs, fmt.Errorf("updating ClusterQueue %q effectiveQuotas: %w", clusterQueue.Name, err))
			}
		}
	}

	// Step 2: Apply calculated effective quotas to all target Cohorts in the subtree.
	for i := range tree.cohorts {
		cohort := &tree.cohorts[i]
		newEffectiveQuotas := buildEffectiveQuotas(
			orchestratorName,
			kueuealpha.CohortSubtreeRootRefKind,
			cohort.Spec.ResourceGroups,
			allocatedQuantities,
			getParticipantID(kueuealpha.CohortSubtreeRootRefKind, cohort.Name),
		)
		setExpirationTime(cohort.Status.EffectiveQuotas, newEffectiveQuotas)
		if !equality.Semantic.DeepEqual(cohort.Status.EffectiveQuotas, newEffectiveQuotas) {
			cohort.Status.EffectiveQuotas = newEffectiveQuotas
			if err := r.client.Status().Update(ctx, cohort); err != nil {
				errs = append(errs, fmt.Errorf("updating Cohort %q effectiveQuotas: %w", cohort.Name, err))
			}
		}
	}

	// Step 3: Remove effective quotas written by this orchestrator from excluded ClusterQueues and Cohorts.
	for i := range tree.excludedClusterQueues {
		clusterQueue := &tree.excludedClusterQueues[i]
		if !ownsEffectiveQuotas(orchestratorName, clusterQueue.Status.EffectiveQuotas) {
			continue
		}
		clusterQueue.Status.EffectiveQuotas = nil
		if err := r.client.Status().Update(ctx, clusterQueue); err != nil {
			errs = append(errs, fmt.Errorf("removing ClusterQueue %q effectiveQuotas: %w", clusterQueue.Name, err))
		}
	}
	for i := range tree.excludedCohorts {
		cohort := &tree.excludedCohorts[i]
		if !ownsEffectiveQuotas(orchestratorName, cohort.Status.EffectiveQuotas) {
			continue
		}
		cohort.Status.EffectiveQuotas = nil
		if err := r.client.Status().Update(ctx, cohort); err != nil {
			errs = append(errs, fmt.Errorf("removing Cohort %q effectiveQuotas: %w", cohort.Name, err))
		}
	}

	if len(errs) > 0 || earliest.IsZero() {
		return time.Time{}, errors.Join(errs...)
	}
	return earliest.Add(-ttl / 2), nil
}

// nextExpirationTime keeps the current expirationTime while the quota is unchanged and
// more than half of the TTL, and at most the TTL, is left. Otherwise it returns
// now plus the TTL, in whole seconds as the API server stores it.
func nextExpirationTime(oldEffectiveQuotas, newEffectiveQuotas *kueue.EffectiveQuotaStatus, ttl time.Duration, now time.Time) *metav1.Time {
	if oldEffectiveQuotas != nil && oldEffectiveQuotas.ExpirationTime != nil {
		oldQuotas := *oldEffectiveQuotas
		oldQuotas.ExpirationTime = newEffectiveQuotas.ExpirationTime
		left := oldEffectiveQuotas.ExpirationTime.Sub(now)
		if left > ttl/2 && left <= ttl && equality.Semantic.DeepEqual(&oldQuotas, newEffectiveQuotas) {
			return oldEffectiveQuotas.ExpirationTime
		}
	}
	return &metav1.Time{Time: now.Add(ttl).Truncate(time.Second)}
}

type quotaKey struct {
	flavor   kueuealpha.ResourceFlavorReference
	resource corev1.ResourceName
}

type quotaParticipant struct {
	kind             kueuealpha.SubtreeRootRefKind
	name             string
	uid              types.UID
	specNominalQuota resource.Quantity
}

// getParticipantID returns a canonical identifier string for a participant Cohort or ClusterQueue.
func getParticipantID(kind kueuealpha.SubtreeRootRefKind, name string) string {
	return string(kind) + "/" + name
}

// indexParticipantsByQuotaKey indexes Cohorts and ClusterQueues by the (flavor, resource) pairs they declare in spec.resourceGroups.
func indexParticipantsByQuotaKey(cohorts []kueue.Cohort, clusterQueues []kueue.ClusterQueue) map[quotaKey][]quotaParticipant {
	index := make(map[quotaKey][]quotaParticipant)

	addParticipants := func(kind kueuealpha.SubtreeRootRefKind, name string, uid types.UID, rgs []kueue.ResourceGroup) {
		for _, rg := range rgs {
			for _, f := range rg.Flavors {
				for _, r := range f.Resources {
					key := quotaKey{flavor: kueuealpha.ResourceFlavorReference(f.Name), resource: r.Name}
					index[key] = append(index[key], quotaParticipant{
						kind:             kind,
						name:             name,
						uid:              uid,
						specNominalQuota: r.NominalQuota,
					})
				}
			}
		}
	}

	for _, cohort := range cohorts {
		addParticipants(kueuealpha.CohortSubtreeRootRefKind, cohort.Name, cohort.UID, cohort.Spec.ResourceGroups)
	}
	for _, cq := range clusterQueues {
		addParticipants(kueuealpha.ClusterQueueSubtreeRootRefKind, cq.Name, cq.UID, cq.Spec.ResourceGroups)
	}

	return index
}

type remainderEntry struct {
	participant quotaParticipant
	floor       *inf.Dec
	remainder   *inf.Dec
}

// distributeCapacityProportionally distributes total capacity among participants using the largest-remainder method
// for deterministic proportional allocation per KEP-12382:
//  1. Determines the resource scale and unit: milliCPU (1m, scale 3) for CPU; integer (scale 0) for other resources.
//  2. Calculates each participant's floor_i and exact remainder_i = (capacity * specNominal_i) - (floor_i * sumSpecNominal).
//  3. Calculates the unallocated surplus capacity: diff = capacity - sum(floor_i).
//  4. Sorts participants by remainder descending. Ties are broken deterministically by object UID (lexicographical).
//  5. Assigns final allocations, adding +1 capacity unit to each of the top N participants (where N = diff / unit), and records the result.
func distributeCapacityProportionally(
	resourceName corev1.ResourceName,
	capacity resource.Quantity,
	participants []quotaParticipant,
) map[string]resource.Quantity {
	result := make(map[string]resource.Quantity, len(participants))
	if len(participants) == 0 {
		return result
	}

	sumSpecNominalQuota := new(inf.Dec)
	for _, p := range participants {
		sumSpecNominalQuota.Add(sumSpecNominalQuota, p.specNominalQuota.AsDec())
	}

	if sumSpecNominalQuota.Sign() <= 0 {
		for _, p := range participants {
			result[getParticipantID(p.kind, p.name)] = *resource.NewQuantity(0, capacity.Format)
		}
		return result
	}

	// Step 1: Determine the resource scale and unit.
	// Per KEP-12382, CPU is distributed in milliCPUs (1m, scale 3) because container CPU requests in Kubernetes
	// are fractional down to millicores. Other resources (e.g. memory in bytes, GPUs, or scalar items) use integer units (scale 0).
	var scale inf.Scale
	if resourceName == corev1.ResourceCPU {
		scale = 3
	}
	unitDec := inf.NewDec(1, scale)

	capacityAtScale := new(inf.Dec).Round(capacity.AsDec(), scale, inf.RoundDown)

	// Step 2: Calculate floor_i and exact remainder_i = (capacity * specNominal_i) - (floor_i * sumSpecNominal).
	entries := make([]remainderEntry, len(participants))
	sumFloors := new(inf.Dec)

	for i, p := range participants {
		idealNumerator := new(inf.Dec).Mul(capacityAtScale, p.specNominalQuota.AsDec())
		floor := new(inf.Dec).QuoRound(idealNumerator, sumSpecNominalQuota, scale, inf.RoundDown)

		floorTimesSum := new(inf.Dec).Mul(floor, sumSpecNominalQuota)
		remainder := new(inf.Dec).Sub(idealNumerator, floorTimesSum)

		entries[i] = remainderEntry{participant: p, floor: floor, remainder: remainder}
		sumFloors.Add(sumFloors, floor)
	}

	// Step 3: Calculate unallocated surplus capacity (diff) and number of surplus units (surplusUnits).
	// Mathematically, 0 <= surplusUnits < len(entries) is guaranteed by the largest-remainder method.
	diff := new(inf.Dec).Sub(capacityAtScale, sumFloors)
	surplusUnits := int(diff.UnscaledBig().Int64())

	// Step 4: Sort participants by remainder descending, breaking ties deterministically by object UID per KEP-12382.
	slices.SortFunc(entries, func(a, b remainderEntry) int {
		if cmp := b.remainder.Cmp(a.remainder); cmp != 0 {
			return cmp
		}
		return strings.Compare(string(a.participant.uid), string(b.participant.uid))
	})

	// Step 5: Assign final allocations, adding +1 capacity unit to each of the top N (surplusUnits) participants, and record them in result.
	for i, entry := range entries {
		allocated := entry.floor
		if i < surplusUnits {
			allocated = new(inf.Dec).Add(allocated, unitDec)
		}
		result[getParticipantID(entry.participant.kind, entry.participant.name)] = *resource.NewDecimalQuantity(*allocated, capacity.Format)
	}

	return result
}

// buildEffectiveQuotas creates an EffectiveQuotaStatus for a participant with its allocated nominal quotas.
// For ClusterQueues, any non-null lendingLimit is capped at the effective nominalQuota per KEP-12382.
func buildEffectiveQuotas(
	orchestratorName string,
	kind kueuealpha.SubtreeRootRefKind,
	specResourceGroups []kueue.ResourceGroup,
	allocatedQuantities map[quotaKey]map[string]resource.Quantity,
	participantID string,
) *kueue.EffectiveQuotaStatus {
	if len(specResourceGroups) == 0 {
		return &kueue.EffectiveQuotaStatus{
			OrchestratorRef: kueue.EffectiveQuotaStatusOrchestratorRef{
				APIGroup: kueuealpha.SchemeGroupVersion.Group,
				Kind:     dynamicQuotaOrchestratorKind,
				Name:     orchestratorName,
			},
			ResourceGroups: []kueue.ResourceGroup{},
		}
	}
	effectiveResourceGroups := make([]kueue.ResourceGroup, len(specResourceGroups))
	for i, resourceGroup := range specResourceGroups {
		effectiveResourceGroups[i] = *resourceGroup.DeepCopy()
		for j, flavorQuotas := range effectiveResourceGroups[i].Flavors {
			for k, resourceQuota := range flavorQuotas.Resources {
				key := quotaKey{
					flavor:   kueuealpha.ResourceFlavorReference(flavorQuotas.Name),
					resource: resourceQuota.Name,
				}
				if participantAllocations, found := allocatedQuantities[key]; found {
					if allocated, ok := participantAllocations[participantID]; ok {
						effectiveResourceGroups[i].Flavors[j].Resources[k].NominalQuota = allocated
						if kind == kueuealpha.ClusterQueueSubtreeRootRefKind && resourceQuota.LendingLimit != nil {
							if resourceQuota.LendingLimit.Cmp(allocated) > 0 {
								effectiveResourceGroups[i].Flavors[j].Resources[k].LendingLimit = new(allocated.DeepCopy())
							}
						}
					}
				}
			}
		}
	}

	return &kueue.EffectiveQuotaStatus{
		OrchestratorRef: kueue.EffectiveQuotaStatusOrchestratorRef{
			APIGroup: kueuealpha.SchemeGroupVersion.Group,
			Kind:     dynamicQuotaOrchestratorKind,
			Name:     orchestratorName,
		},
		ResourceGroups: effectiveResourceGroups,
	}
}

// subtree holds the ClusterQueues and Cohorts in the subtree of a DynamicQuotaOrchestrator.
type subtree struct {
	// clusterQueues and cohorts get effective quotas.
	clusterQueues []kueue.ClusterQueue
	cohorts       []kueue.Cohort
	// excludedClusterQueues and excludedCohorts keep the quotas of spec.resourceGroups.
	excludedClusterQueues []kueue.ClusterQueue
	excludedCohorts       []kueue.Cohort
}

// resolveSubtree traverses the quota hierarchy downwards from the specified root reference to find all member ClusterQueues and Cohorts.
// A ClusterQueue or Cohort is excluded if excludedRefs lists it, or lists a Cohort above it in the subtree.
// The root is never excluded.
func (r *Reconciler) resolveSubtree(
	ctx context.Context,
	rootRef kueuealpha.CapacityDistributionSubtreeRootRef,
	excludedRefs sets.Set[kueuealpha.CapacityDistributionSubtreeRootRef],
) (*subtree, error) {
	if rootRef.Kind == kueuealpha.ClusterQueueSubtreeRootRefKind {
		var clusterQueue kueue.ClusterQueue
		if err := r.client.Get(ctx, types.NamespacedName{Name: rootRef.Name}, &clusterQueue); err != nil {
			return nil, err
		}
		return &subtree{clusterQueues: []kueue.ClusterQueue{clusterQueue}}, nil
	}

	if rootRef.Kind == kueuealpha.CohortSubtreeRootRefKind {
		var rootCohort kueue.Cohort
		if err := r.client.Get(ctx, types.NamespacedName{Name: rootRef.Name}, &rootCohort); err != nil {
			return nil, err
		}

		tree := &subtree{cohorts: []kueue.Cohort{rootCohort}}
		cohortQueue := []string{rootCohort.Name}
		visitedCohorts := sets.New(rootCohort.Name)
		excludedCohortNames := sets.New[string]()

		for len(cohortQueue) > 0 {
			currentCohortName := cohortQueue[0]
			cohortQueue = cohortQueue[1:]
			// An excluded Cohort excludes everything below it.
			currentExcluded := excludedCohortNames.Has(currentCohortName)

			// Find direct ClusterQueues under this cohort using indexer
			var cqList kueue.ClusterQueueList
			if err := r.client.List(ctx, &cqList, client.MatchingFields{
				indexer.ClusterQueueCohortKey: currentCohortName,
			}); err != nil {
				return nil, err
			}
			for _, clusterQueue := range cqList.Items {
				ref := kueuealpha.CapacityDistributionSubtreeRootRef{Kind: kueuealpha.ClusterQueueSubtreeRootRefKind, Name: clusterQueue.Name}
				if currentExcluded || excludedRefs.Has(ref) {
					tree.excludedClusterQueues = append(tree.excludedClusterQueues, clusterQueue)
				} else {
					tree.clusterQueues = append(tree.clusterQueues, clusterQueue)
				}
			}

			// Find direct child Cohorts under this cohort using indexer
			var childCohortList kueue.CohortList
			if err := r.client.List(ctx, &childCohortList, client.MatchingFields{
				indexer.CohortParentKey: currentCohortName,
			}); err != nil {
				return nil, err
			}
			for _, child := range childCohortList.Items {
				if visitedCohorts.Has(child.Name) {
					continue
				}
				visitedCohorts.Insert(child.Name)
				cohortQueue = append(cohortQueue, child.Name)
				ref := kueuealpha.CapacityDistributionSubtreeRootRef{Kind: kueuealpha.CohortSubtreeRootRefKind, Name: child.Name}
				if currentExcluded || excludedRefs.Has(ref) {
					excludedCohortNames.Insert(child.Name)
					tree.excludedCohorts = append(tree.excludedCohorts, child)
				} else {
					tree.cohorts = append(tree.cohorts, child)
				}
			}
		}

		return tree, nil
	}

	return nil, fmt.Errorf("unsupported subtree root kind %q", rootRef.Kind)
}

type ancestryResult int

const (
	ancestorAbsent ancestryResult = iota
	ancestorPresent
	ancestorUnknown
)

// isStrictAncestor returns true if candidate is a strict ancestor of target in the cohort hierarchy.
func (r *Reconciler) isStrictAncestor(
	ctx context.Context,
	candidate kueuealpha.CapacityDistributionSubtreeRootRef,
	target kueuealpha.CapacityDistributionSubtreeRootRef,
) (bool, error) {
	result, err := r.ancestry(ctx, candidate, target)
	return result == ancestorPresent, err
}

// ancestry distinguishes an absent ancestor from an unresolved target or cycle.
// A referenced Cohort without an object is an implicit root with no parent.
func (r *Reconciler) ancestry(
	ctx context.Context,
	candidate kueuealpha.CapacityDistributionSubtreeRootRef,
	target kueuealpha.CapacityDistributionSubtreeRootRef,
) (ancestryResult, error) {
	if candidate.Kind != kueuealpha.CohortSubtreeRootRefKind || candidate == target {
		return ancestorAbsent, nil
	}

	currentName := target.Name
	switch target.Kind {
	case kueuealpha.ClusterQueueSubtreeRootRefKind:
		var cq kueue.ClusterQueue
		if err := r.client.Get(ctx, types.NamespacedName{Name: target.Name}, &cq); err != nil {
			if apierrors.IsNotFound(err) {
				return ancestorUnknown, nil
			}
			return ancestorUnknown, err
		}
		currentName = string(cq.Spec.CohortName)
	case kueuealpha.CohortSubtreeRootRefKind:
	default:
		return ancestorUnknown, nil
	}

	visited := sets.New[string]()
	for currentName != "" {
		if currentName == candidate.Name {
			return ancestorPresent, nil
		}
		if visited.Has(currentName) {
			return ancestorUnknown, nil
		}
		visited.Insert(currentName)
		var cohort kueue.Cohort
		if err := r.client.Get(ctx, types.NamespacedName{Name: currentName}, &cohort); err != nil {
			if !apierrors.IsNotFound(err) {
				return ancestorUnknown, err
			}
			if target.Kind == kueuealpha.CohortSubtreeRootRefKind && currentName == target.Name {
				return ancestorUnknown, nil
			}
			return ancestorAbsent, nil
		}
		currentName = string(cohort.Spec.ParentName)
	}
	return ancestorAbsent, nil
}

// hasPrecedence returns true if a has precedence over b (i.e. created earlier, breaking ties with UID).
func hasPrecedence(a, b *kueuealpha.DynamicQuotaOrchestrator) bool {
	if a.CreationTimestamp.Before(&b.CreationTimestamp) {
		return true
	}
	if b.CreationTimestamp.Before(&a.CreationTimestamp) {
		return false
	}
	return a.UID < b.UID
}

// setDistributionCondition sets the Distributed condition on the orchestrator status.
func (r *Reconciler) setDistributionCondition(orchestrator *kueuealpha.DynamicQuotaOrchestrator, status metav1.ConditionStatus, reason, message string) {
	apimeta.SetStatusCondition(&orchestrator.Status.Conditions, metav1.Condition{
		Type:               kueuealpha.DynamicQuotaOrchestratorDistributed,
		Status:             status,
		ObservedGeneration: orchestrator.Generation,
		Reason:             reason,
		Message:            api.TruncateConditionMessage(message),
	})
}
