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

package preemption

import (
	"context"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/kueue/pkg/workload"
)

// pdbUsage is the number of a Workload's Pods that each PodDisruptionBudget selects.
type pdbUsage map[types.NamespacedName]int32

// pdbBudgets tracks, for one preemption attempt, how many more disruptions each
// PodDisruptionBudget allows (KEP-5273). It reads Pods and PodDisruptionBudgets
// from the manager's cache and memoizes the lookups for the attempt.
//
// A lookup never fails the attempt: a Pod that is not found is not counted, and
// when listing PodDisruptionBudgets fails, the namespace is treated as having
// none, so its candidates are ordered as without this feature.
type pdbBudgets struct {
	log    logr.Logger
	reader client.Reader

	// initial is each PodDisruptionBudget's budget when the attempt started:
	// status.disruptionsAllowed, or zero while its status is stale.
	initial map[types.NamespacedName]int32
	// pdbsByNamespace memoizes the PodDisruptionBudgets listed per namespace.
	pdbsByNamespace map[string][]policyv1.PodDisruptionBudget
	// usageByWorkload memoizes the result of usage per Workload.
	usageByWorkload map[workload.Reference]pdbUsage
	// remaining is the budget left after the candidates chosen so far in the
	// current run over the candidates. A missing entry means initial.
	remaining map[types.NamespacedName]int32
}

func newPDBBudgets(log logr.Logger, reader client.Reader) *pdbBudgets {
	return &pdbBudgets{
		log:             log,
		reader:          reader,
		initial:         make(map[types.NamespacedName]int32),
		pdbsByNamespace: make(map[string][]policyv1.PodDisruptionBudget),
		usageByWorkload: make(map[workload.Reference]pdbUsage),
		remaining:       make(map[types.NamespacedName]int32),
	}
}

// reset restores every budget to its initial value, for a new run over the
// candidates. The memoized lookups are kept.
func (b *pdbBudgets) reset() {
	clear(b.remaining)
}

// withinBudget reports whether every PodDisruptionBudget that selects one of
// wl's Pods has budget left for all the Pods it selects. A Workload with no
// PodDisruptionBudget is within budget.
func (b *pdbBudgets) withinBudget(ctx context.Context, wl *workload.Info) bool {
	for pdb, pods := range b.usage(ctx, wl) {
		if b.remainingFor(pdb) < pods {
			return false
		}
	}
	return true
}

// consume reduces the budget of every PodDisruptionBudget that selects wl's
// Pods by the number of Pods it selects. A budget can go below zero.
func (b *pdbBudgets) consume(ctx context.Context, wl *workload.Info) {
	for pdb, pods := range b.usage(ctx, wl) {
		b.remaining[pdb] = b.remainingFor(pdb) - pods
	}
}

func (b *pdbBudgets) remainingFor(pdb types.NamespacedName) int32 {
	if left, ok := b.remaining[pdb]; ok {
		return left
	}
	return b.initial[pdb]
}

// usage returns, for each PodDisruptionBudget, how many of wl's Pods it
// selects. Only Pods that own the Workload (the Pod integration) and are not
// terminating are counted.
func (b *pdbBudgets) usage(ctx context.Context, wl *workload.Info) pdbUsage {
	key := workload.Key(wl.Obj)
	if usage, ok := b.usageByWorkload[key]; ok {
		return usage
	}
	usage := b.lookUp(ctx, wl)
	b.usageByWorkload[key] = usage
	return usage
}

func (b *pdbBudgets) lookUp(ctx context.Context, wl *workload.Info) pdbUsage {
	namespace := wl.Obj.Namespace
	var usage pdbUsage
	for _, owner := range wl.Obj.OwnerReferences {
		if owner.APIVersion != "v1" || owner.Kind != "Pod" {
			continue
		}
		pdbs := b.pdbsIn(ctx, namespace)
		if len(pdbs) == 0 {
			return nil
		}
		var pod corev1.Pod
		if err := b.reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: owner.Name}, &pod); err != nil {
			// Deleted, or not in the cache yet: the Pod does not count.
			continue
		}
		if pod.UID != owner.UID || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		for i := range pdbs {
			if selectsPod(&pdbs[i], &pod) {
				if usage == nil {
					usage = make(pdbUsage)
				}
				usage[client.ObjectKeyFromObject(&pdbs[i])]++
			}
		}
	}
	return usage
}

// pdbsIn lists the PodDisruptionBudgets in namespace once per attempt, and
// records their initial budgets.
func (b *pdbBudgets) pdbsIn(ctx context.Context, namespace string) []policyv1.PodDisruptionBudget {
	if pdbs, ok := b.pdbsByNamespace[namespace]; ok {
		return pdbs
	}
	var list policyv1.PodDisruptionBudgetList
	if err := b.reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		b.log.V(2).Info("Listing PodDisruptionBudgets failed, ordering candidates without them", "namespace", namespace, "err", err)
		b.pdbsByNamespace[namespace] = nil
		return nil
	}
	for i := range list.Items {
		b.initial[client.ObjectKeyFromObject(&list.Items[i])] = initialBudget(&list.Items[i])
	}
	b.pdbsByNamespace[namespace] = list.Items
	return list.Items
}

// initialBudget is status.disruptionsAllowed, or zero while the disruption
// controller has not yet processed the PodDisruptionBudget's latest spec. The
// eviction API refuses evictions in that state as well.
func initialBudget(pdb *policyv1.PodDisruptionBudget) int32 {
	if pdb.Status.ObservedGeneration < pdb.Generation {
		return 0
	}
	return pdb.Status.DisruptionsAllowed
}

// selectsPod reports whether pdb selects pod. A nil selector selects no Pods
// and an empty one selects every Pod in the namespace, as in policy/v1.
func selectsPod(pdb *policyv1.PodDisruptionBudget, pod *corev1.Pod) bool {
	if pdb.Spec.Selector == nil {
		return false
	}
	selector, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector)
	if err != nil {
		return false
	}
	return selector.Matches(labels.Set(pod.Labels))
}
