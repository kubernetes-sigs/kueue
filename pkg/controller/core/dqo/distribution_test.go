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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingalpha "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestDynamicQuotaOrchestratorDistribution(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.DynamicQuotaOrchestration, true)

	timeNow := time.Now()
	timeEarlier := timeNow.Add(-10 * time.Minute)

	queue := utiltestingapi.MakeClusterQueue("").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "1").Obj())
	quota := utiltestingapi.MakeEffectiveQuotaStatus().Name("previous").ResourceGroups(
		utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "1").Obj()),
	)
	handoffDQO := utiltestingalpha.MakeDynamicQuotaOrchestrator("current").
		DiscoveryProvider("cp", nil).
		SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "target")
	computedHandoffDQO := handoffDQO.Clone().
		EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().Flavors(
			*utiltestingalpha.MakeEffectiveCapacityFlavor("flavor-00").Resource(corev1.ResourceCPU, "1").Obj(),
		).Obj()).
		Condition(metav1.Condition{
			Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
			Status:  metav1.ConditionTrue,
			Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
			Message: "Aggregated capacity successfully computed",
		})
	// The exclusion cases distribute 100 CPUs of flavor-00 under the Cohort "root".
	exclusionProvider := utiltestingalpha.MakeCapacityProvider("cp").
		OrchestratedFlavors("flavor-00").
		Condition(metav1.Condition{
			Type:   kueuealpha.CapacityProviderCapacitySynchronized,
			Status: metav1.ConditionTrue,
			Reason: kueuealpha.CapacityProviderReasonSynchronized,
		}).
		Capacity(utiltestingalpha.MakeNormalizedCapacity().Flavors(
			utiltestingalpha.MakeNormalizedCapacityFlavor("flavor-00").Resource(corev1.ResourceCPU, "100").Obj(),
		).Obj()).
		Obj()
	exclusionDQO := utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo").
		DiscoveryProvider("cp", nil).
		SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root")
	computedExclusionDQO := exclusionDQO.Clone().
		EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().Flavors(
			*utiltestingalpha.MakeEffectiveCapacityFlavor("flavor-00").Resource(corev1.ResourceCPU, "100").Obj(),
		).Obj()).
		Condition(metav1.Condition{
			Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
			Status:  metav1.ConditionTrue,
			Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
			Message: "Aggregated capacity successfully computed",
		})
	distributedExclusionDQO := computedExclusionDQO.Clone().
		Condition(metav1.Condition{
			Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
			Status:  metav1.ConditionTrue,
			Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
			Message: "Quotas successfully distributed",
		})
	removalErr := errors.New("injected status update failure")
	lookupErr := errors.New("injected owner-root lookup failure")
	failOwnerRootLookup := true
	type distributionResult struct {
		wantDQO           *kueuealpha.DynamicQuotaOrchestrator
		wantCohorts       []*kueue.Cohort
		wantClusterQueues []*kueue.ClusterQueue
		wantErr           error
	}

	cases := map[string]struct {
		enableFeatureGate *bool
		dqo               *kueuealpha.DynamicQuotaOrchestrator
		capacityProviders []*kueuealpha.CapacityProvider
		cohorts           []*kueue.Cohort
		clusterQueues     []*kueue.ClusterQueue
		otherDQOs         []*kueuealpha.DynamicQuotaOrchestrator
		wantDQO           *kueuealpha.DynamicQuotaOrchestrator
		wantCohorts       []*kueue.Cohort
		wantClusterQueues []*kueue.ClusterQueue
		wantErr           error
		interceptorFuncs  interceptor.Funcs
		wantAfterRetry    *distributionResult
	}{
		"distribution: discovery not ready sets EffectiveCapacityNotComputed condition": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-dist-not-ready").
				DiscoveryProvider("non-existent-provider", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				Obj(),
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-dist-not-ready").
				DiscoveryProvider("non-existent-provider", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonMisconfigured,
					Message: `CapacityProvider "non-existent-provider" not found`,
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonEffectiveCapacityNotComputed,
					Message: "Capacity discovery not ready",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").Obj(),
			},
		},
		"distribution: to single ClusterQueue": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-cq").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "200").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50", "20").Obj(),
					).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-cq").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "200").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-cq").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "200", "20").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"distribution: unreported resources of orchestrated flavors are distributed as zero": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-zero").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor", "gpu-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "200").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").
							Resource(corev1.ResourceCPU, "50").
							Resource(corev1.ResourceMemory, "10Gi").
							Obj(),
					).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("gpu-flavor").Resource("nvidia.com/gpu", "8").Obj(),
					).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("static-flavor").Resource("example.com/license", "5").Obj(),
					).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-zero").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "200").
							Obj(),
						*utiltestingalpha.MakeEffectiveCapacityFlavor("gpu-flavor").Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").
							Resource(corev1.ResourceCPU, "50").
							Resource(corev1.ResourceMemory, "10Gi").
							Obj(),
					).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("gpu-flavor").Resource("nvidia.com/gpu", "8").Obj(),
					).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("static-flavor").Resource("example.com/license", "5").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-zero").
							ResourceGroups(
								utiltestingapi.ResourceGroup(
									*utiltestingapi.MakeFlavorQuotas("default-flavor").
										Resource(corev1.ResourceCPU, "200").
										Resource(corev1.ResourceMemory, "0").
										Obj(),
								),
								utiltestingapi.ResourceGroup(
									*utiltestingapi.MakeFlavorQuotas("gpu-flavor").Resource("nvidia.com/gpu", "0").Obj(),
								),
								utiltestingapi.ResourceGroup(
									*utiltestingapi.MakeFlavorQuotas("static-flavor").Resource("example.com/license", "5").Obj(),
								),
							).
							Obj(),
					).
					Obj(),
			},
		},
		"distribution: caps lendingLimit on ClusterQueue at effective nominalQuota, but preserves lendingLimit on Cohort": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-lending").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "80").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100", "", "80").Obj(),
					).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					Cohort("root-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100", "", "80").Obj(),
					).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-lending").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "80").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100", "", "80").Obj(),
					).
					EffectiveQuotaStatus(
						// For Cohort, non-null lendingLimit is preserved unchanged (80) even when nominalQuota is 40.
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-lending").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "40", "", "80").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					Cohort("root-cohort").
					EffectiveQuotaStatus(
						// For ClusterQueue, non-null lendingLimit is capped at effective nominalQuota (40).
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-lending").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "40", "", "40").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"distribution: empty spec.resourceGroups sets empty resourceGroups in effectiveQuotas": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-empty").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-empty").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-empty").Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-empty").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-empty").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-empty").
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("dqo-empty").Obj()).
					Obj(),
			},
		},
		"distribution: previously managed CQ removed from cohort retains effective quotas as stale": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-1").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root-cohort").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					Cohort("root-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-removed").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("dqo-1").Obj()).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-1").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-1").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100").Obj(),
							)).
							Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-removed").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("dqo-1").Obj()).
					Obj(),
			},
		},
		"soft validation: child DQO deactivated when ancestor DQO is distributing": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-child").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "child-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root-cohort").Obj(),
				utiltestingapi.MakeCohort("child-cohort").Parent("root-cohort").Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-ancestor").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-child").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "child-cohort").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator,
					Message: `Conflicts with ancestor DynamicQuotaOrchestrator "dqo-ancestor"`,
				}).
				Obj(),
		},
		"soft validation: ancestor DQO takes precedence and overwrites quotas set by descendant DQO": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("parent-dqo").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "parent-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("parent-cohort").Obj(),
				utiltestingapi.MakeCohort("child-cohort").Parent("parent-cohort").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("child-cq").
					Cohort("child-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("child-dqo").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("child-dqo").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "child-cohort").
					Condition(metav1.Condition{
						Type:   kueuealpha.DynamicQuotaOrchestratorDistributed,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					}).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("parent-dqo").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "parent-cohort").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("child-cq").
					Cohort("child-cohort").
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("parent-dqo").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"soft validation: duplicate root DQO deactivated by creation timestamp tie-break": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-newer").
				Creation(timeNow).
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-older").
					Creation(timeEarlier).
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-newer").
				Creation(timeNow).
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator,
					Message: `Conflicts with older DynamicQuotaOrchestrator "dqo-older"`,
				}).
				Obj(),
		},
		"soft validation: older DQO takes over effective quotas on same root from younger DQO": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-older").
				Creation(timeEarlier).
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-younger").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-younger").
					Creation(timeNow).
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-older").
				Creation(timeEarlier).
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-older").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"soft validation: child DQO deactivates and retains previously managed effective quotas when ancestor DQO distributes": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("child-dqo").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "child-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("parent-cohort").Obj(),
				utiltestingapi.MakeCohort("child-cohort").Parent("parent-cohort").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("child-cq").
					Cohort("child-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("child-dqo").Obj()).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("parent-dqo").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "parent-cohort").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("child-dqo").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "child-cohort").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator,
					Message: `Conflicts with ancestor DynamicQuotaOrchestrator "parent-dqo"`,
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("child-cq").
					Cohort("child-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("child-dqo").Obj()).
					Obj(),
			},
		},
		"soft validation: effective quotas conflict when managed by another DynamicQuotaOrchestrator": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-1").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("other-dqo").Obj()).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("other-dqo").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-other").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-1").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonEffectiveQuotasConflict,
					Message: `ClusterQueue "cq-1" already managed by DynamicQuotaOrchestrator/other-dqo`,
				}).
				Obj(),
		},
		"soft validation: takeover when managing DQO is Distributed=False": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-1").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("other-dqo").Obj()).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("other-dqo").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-other").
					Condition(metav1.Condition{
						Type:   kueuealpha.DynamicQuotaOrchestratorDistributed,
						Status: metav1.ConditionFalse,
						Reason: kueuealpha.DynamicQuotaOrchestratorReasonEffectiveCapacityNotComputed,
					}).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-1").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-1").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"transition: switch to discovery-only preserves stale effective quotas and removes Distributed condition": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-discovery-only").
				DiscoveryProvider("cp-1", nil).
				Condition(metav1.Condition{
					Type:   kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status: metav1.ConditionTrue,
					Reason: kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
				}).
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("dqo-discovery-only").Obj()).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-discovery-only").
				DiscoveryProvider("cp-1", nil).
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("dqo-discovery-only").Obj()).
					Obj(),
			},
		},
		"soft validation: grandchild CQ DQO deactivated when ancestor DQO distributes to grandparent cohort": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("child-dqo").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "child-cq").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("grandparent-cohort").Obj(),
				utiltestingapi.MakeCohort("parent-cohort").Parent("grandparent-cohort").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("child-cq").
					Cohort("parent-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("grandparent-dqo").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "grandparent-cohort").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("child-dqo").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "child-cq").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator,
					Message: `Conflicts with ancestor DynamicQuotaOrchestrator "grandparent-dqo"`,
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("child-cq").
					Cohort("parent-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
		},
		"soft validation: ancestor DQO takes over effective quotas on multi-level descendant CQ": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("grandparent-dqo").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "grandparent-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("grandparent-cohort").Obj(),
				utiltestingapi.MakeCohort("parent-cohort").Parent("grandparent-cohort").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("child-cq").
					Cohort("parent-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("child-dqo").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("child-dqo").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "child-cq").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("grandparent-dqo").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "grandparent-cohort").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("child-cq").
					Cohort("parent-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("grandparent-dqo").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"soft validation: sibling cohorts do not conflict and both distribute successfully": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-a").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cohort-a").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root-cohort").Obj(),
				utiltestingapi.MakeCohort("cohort-a").Parent("root-cohort").Obj(),
				utiltestingapi.MakeCohort("cohort-b").Parent("root-cohort").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("cohort-a").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").
					Cohort("cohort-b").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-b").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cohort-b").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-a").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cohort-a").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("cohort-a").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-a").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"soft validation: separate ClusterQueues do not conflict (ClusterQueue cannot be ancestor)": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-1").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-2").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-2").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-2").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-1").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-1").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"soft validation: cyclic cohort hierarchy terminates safely without hanging": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-a").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cycle-a").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cycle-a").Parent("cycle-b").Obj(),
				utiltestingapi.MakeCohort("cycle-b").Parent("cycle-a").Obj(),
				utiltestingapi.MakeCohort("other-cohort").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("cycle-a").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-other").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "other-cohort").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-a").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cycle-a").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("cycle-a").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-a").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"soft validation: managed conflict where other DQO root is non-existent returns conflict error": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-1").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("other-dqo").Obj()).
					Obj(),
			},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("other-dqo").
					DiscoveryProvider("cp-1", nil).
					SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "non-existent-cohort").
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-1").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "cq-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonEffectiveQuotasConflict,
					Message: `ClusterQueue "cq-1" already managed by DynamicQuotaOrchestrator/other-dqo`,
				}).
				Obj(),
		},
		"distribution: root ClusterQueue not found sets Misconfigured condition": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-cq-not-found").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "missing-cq").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-cq-not-found").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "missing-cq").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonMisconfigured,
					Message: `ClusterQueue "missing-cq" not found`,
				}).
				Obj(),
		},
		"distribution: root Cohort not found sets Misconfigured condition": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-cohort-not-found").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "missing-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-cohort-not-found").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "missing-cohort").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonMisconfigured,
					Message: `Cohort "missing-cohort" not found`,
				}).
				Obj(),
		},
		"distribution: unsupported subtree root kind sets Misconfigured condition": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-unsupported-kind").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot("UnknownKind", "foo").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-unsupported-kind").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot("UnknownKind", "foo").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionFalse,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonMisconfigured,
					Message: `unsupported subtree root kind "UnknownKind"`,
				}).
				Obj(),
		},
		"distribution: to standalone Cohort with no child queues or cohorts": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-standalone-cohort").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-standalone-cohort").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-standalone-cohort").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "100").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"distribution: multi-level hierarchy excludes disjoint cohort trees": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-multi-level").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root-cohort").Obj(),
				utiltestingapi.MakeCohort("child-cohort").Parent("root-cohort").Obj(),
				utiltestingapi.MakeCohort("other-root").Obj(),
				utiltestingapi.MakeCohort("disjoint-child").Parent("other-root").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("root-cq").
					Cohort("root-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("child-cq").
					Cohort("child-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("disjoint-cq").
					Cohort("disjoint-child").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-multi-level").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("root-cq").
					Cohort("root-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-multi-level").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
							)).
							Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("child-cq").
					Cohort("child-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-multi-level").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
							)).
							Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("disjoint-cq").
					Cohort("disjoint-child").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
		},
		"distribution: intermediate cohort only distributes to descendants, excludes ancestors and siblings": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-mid").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "mid-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("top-root").Obj(),
				utiltestingapi.MakeCohort("mid-cohort").Parent("top-root").Obj(),
				utiltestingapi.MakeCohort("sibling-cohort").Parent("top-root").Obj(),
				utiltestingapi.MakeCohort("leaf-cohort").Parent("mid-cohort").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("top-cq").
					Cohort("top-root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("mid-cq").
					Cohort("mid-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("sibling-cq").
					Cohort("sibling-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("leaf-cq").
					Cohort("leaf-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-mid").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "mid-cohort").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("top-cq").
					Cohort("top-root").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("mid-cq").
					Cohort("mid-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-mid").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
							)).
							Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("sibling-cq").
					Cohort("sibling-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("leaf-cq").
					Cohort("leaf-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-mid").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"distribution: cyclic cohort hierarchy in subtree resolution terminates safely": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-cycle").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root-cohort").Parent("child-cohort").Obj(),
				utiltestingapi.MakeCohort("child-cohort").Parent("root-cohort").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					Cohort("root-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-2").
					Cohort("child-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-cycle").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					Cohort("root-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-cycle").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
							)).
							Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-2").
					Cohort("child-cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-cycle").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "50").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"proportional distribution: zero sum spec nominal quota allocates zero effective quota": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-zero-sum").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cohort-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "100").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "0").Obj(),
					).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					Cohort("cohort-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "0").Obj(),
					).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-zero-sum").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cohort-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "0").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-zero-sum").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "0").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					Cohort("cohort-1").
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-zero-sum").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "0").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"proportional distribution: remainder tie-breaker uses UUID ordering per KEP-12382": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-tie-breaker").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cohort-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceCPU, "10").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-1").
					UID("uid-b").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					UID("uid-c").
					Cohort("cohort-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-2").
					UID("uid-a").
					Cohort("cohort-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "1").Obj(),
					).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-tie-breaker").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cohort-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceCPU, "10").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-1").
					UID("uid-b").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "1").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-tie-breaker").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "3333m").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					Cohort("cohort-1").
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-tie-breaker").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "3333m").Obj(),
							)).
							Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-2").
					Cohort("cohort-1").
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-tie-breaker").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceCPU, "3334m").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"proportional distribution: scalar resource distribution uses integer unit (scale 0)": {
			dqo: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-scalar-scale").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cohort-1").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{
				utiltestingalpha.MakeCapacityProvider("cp-1").
					OrchestratedFlavors("default-flavor").
					Condition(metav1.Condition{
						Type:   kueuealpha.CapacityProviderCapacitySynchronized,
						Status: metav1.ConditionTrue,
						Reason: kueuealpha.CapacityProviderReasonSynchronized,
					}).
					Capacity(utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("default-flavor").
								Resource(corev1.ResourceMemory, "10").
								Obj(),
						).
						Obj()).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-1").
					UID("uid-b").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceMemory, "1").Obj(),
					).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					UID("uid-c").
					Cohort("cohort-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceMemory, "1").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-2").
					UID("uid-a").
					Cohort("cohort-1").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceMemory, "1").Obj(),
					).
					Obj(),
			},
			wantDQO: utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo-scalar-scale").
				DiscoveryProvider("cp-1", nil).
				SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cohort-1").
				EffectiveCapacity(utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("default-flavor").
							Resource(corev1.ResourceMemory, "10").
							Obj(),
					).
					Obj()).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonComputed,
					Message: "Aggregated capacity successfully computed",
				}).
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "Quotas successfully distributed",
				}).
				Obj(),
			wantCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-1").
					UID("uid-b").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceMemory, "1").Obj(),
					).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-scalar-scale").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceMemory, "3").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-1").
					Cohort("cohort-1").
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-scalar-scale").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceMemory, "3").Obj(),
							)).
							Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-2").
					Cohort("cohort-1").
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("dqo-scalar-scale").
							ResourceGroups(utiltestingapi.ResourceGroup(
								*utiltestingapi.MakeFlavorQuotas("default-flavor").Resource(corev1.ResourceMemory, "4").Obj(),
							)).
							Obj(),
					).
					Obj(),
			},
		},
		"exclusion: an excluded ClusterQueue and an excluded Cohort subtree keep spec.resourceGroups, and the others share the rest of the capacity": {
			dqo: exclusionDQO.Clone().
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "critical").
				ExcludedSubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "static").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "non-existent").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{exclusionProvider},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("static").Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
				utiltestingapi.MakeCohort("static-child").Parent("static").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("critical").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("static-cq").Cohort("static").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "15").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "4").Obj()).
					Obj(),
			},
			// The excluded objects keep 10 + 5 + 10 + 15 = 40 CPUs, and the other 60 CPUs are split 6 : 4.
			wantDQO: distributedExclusionDQO.Clone().
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "critical").
				ExcludedSubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "static").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "non-existent").
				Obj(),
			wantCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Obj()).Obj(),
				utiltestingapi.MakeCohort("static").Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
				utiltestingapi.MakeCohort("static-child").Parent("static").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("critical").Obj(),
				utiltestingapi.MakeClusterQueue("static-cq").Obj(),
				utiltestingapi.MakeClusterQueue("cq-a").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(
						utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "36").Obj()),
					).Obj(),
				).Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(
						utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "24").Obj()),
					).Obj(),
				).Obj(),
			},
		},
		"exclusion: the others get zero when the capacity is below the excluded quota": {
			dqo: exclusionDQO.Clone().
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "critical").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{exclusionProvider},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("critical").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "150").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			wantDQO: distributedExclusionDQO.Clone().
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "critical").
				Obj(),
			wantCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Obj()).Obj(),
			},
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("critical").Obj(),
				utiltestingapi.MakeClusterQueue("cq-a").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(
						utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "0").Obj()),
					).Obj(),
				).Obj(),
			},
		},
		"exclusion: DQO removes its effective quotas from excluded ClusterQueues and Cohorts, and keeps the ones of another controller": {
			dqo: exclusionDQO.Clone().
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "previously-managed").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "previously-managed-empty-group").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "external").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "other-dqo").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "foreign-group-same-name").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "foreign-kind-same-name").
				ExcludedSubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "previously-managed-cohort").
				ExcludedSubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "external-cohort").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{exclusionProvider},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("previously-managed-cohort").Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "5").Obj()).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(
							utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "12").Obj()),
						).Obj(),
					).
					Obj(),
				utiltestingapi.MakeCohort("external-cohort").Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "5").Obj()).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							APIGroup("example.com").
							Kind("ExternalController").
							Name("external").
							ResourceGroups(
								utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "4").Obj()),
							).Obj(),
					).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("previously-managed").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "10").Obj()).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(
							utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "25").Obj()),
						).Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("previously-managed-empty-group").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "5").Obj()).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							APIGroup("").
							ResourceGroups(
								utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "8").Obj()),
							).Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("external").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "10").Obj()).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							APIGroup("example.com").
							Kind("ExternalController").
							Name("external").
							ResourceGroups(
								utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "7").Obj()),
							).Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("other-dqo").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "5").Obj()).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Name("other-dqo").
							ResourceGroups(
								utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "3").Obj()),
							).Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("foreign-group-same-name").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "5").Obj()).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							APIGroup("example.com").
							ResourceGroups(
								utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "2").Obj()),
							).Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("foreign-kind-same-name").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "5").Obj()).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							Kind("ExternalController").
							ResourceGroups(
								utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "6").Obj()),
							).Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			wantDQO: distributedExclusionDQO.Clone().
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "previously-managed").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "previously-managed-empty-group").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "external").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "other-dqo").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "foreign-group-same-name").
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "foreign-kind-same-name").
				ExcludedSubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "previously-managed-cohort").
				ExcludedSubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "external-cohort").
				Obj(),
			wantCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Obj()).Obj(),
				utiltestingapi.MakeCohort("previously-managed-cohort").Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
				utiltestingapi.MakeCohort("external-cohort").Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "5").Obj()).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().
							APIGroup("example.com").
							Kind("ExternalController").
							Name("external").
							ResourceGroups(
								utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "4").Obj()),
							).Obj(),
					).
					Obj(),
			},
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("previously-managed").Obj(),
				utiltestingapi.MakeClusterQueue("previously-managed-empty-group").Obj(),
				utiltestingapi.MakeClusterQueue("external").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().
						APIGroup("example.com").
						Kind("ExternalController").
						Name("external").
						ResourceGroups(
							utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "7").Obj()),
						).Obj(),
				).Obj(),
				utiltestingapi.MakeClusterQueue("other-dqo").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().
						Name("other-dqo").
						ResourceGroups(
							utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "3").Obj()),
						).Obj(),
				).Obj(),
				utiltestingapi.MakeClusterQueue("foreign-group-same-name").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().
						APIGroup("example.com").
						ResourceGroups(
							utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "2").Obj()),
						).Obj(),
				).Obj(),
				utiltestingapi.MakeClusterQueue("foreign-kind-same-name").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().
						Kind("ExternalController").
						ResourceGroups(
							utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "6").Obj()),
						).Obj(),
				).Obj(),
				utiltestingapi.MakeClusterQueue("cq-a").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(
						utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "50").Obj()),
					).Obj(),
				).Obj(),
			},
		},
		"exclusion: an entry for a Cohort does not exclude a ClusterQueue with the same name": {
			dqo: exclusionDQO.Clone().
				ExcludedSubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "team").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{exclusionProvider},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("team").Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "40").Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("team").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			wantDQO: distributedExclusionDQO.Clone().
				ExcludedSubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "team").
				Obj(),
			wantCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Obj()).Obj(),
				utiltestingapi.MakeCohort("team").Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "40").Obj()).
					Obj(),
			},
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("team").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(
						utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "60").Obj()),
					).Obj(),
				).Obj(),
			},
		},
		"exclusion: failed removal of effective quotas from an excluded ClusterQueue reports DistributionIncomplete": {
			dqo: exclusionDQO.Clone().
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "previously-managed").
				Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{exclusionProvider},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("previously-managed").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "10").Obj()).
					EffectiveQuotaStatus(
						utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(
							utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "25").Obj()),
						).Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			interceptorFuncs: interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if obj.GetName() == "previously-managed" {
						return removalErr
					}
					return c.SubResource(subResource).Update(ctx, obj, opts...)
				},
			},
			wantErr: removalErr,
			wantDQO: computedExclusionDQO.Clone().
				ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "previously-managed").
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionUnknown,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonDistributionIncomplete,
					Message: `removing ClusterQueue "previously-managed" effectiveQuotas: injected status update failure`,
				}).
				Obj(),
			wantCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Obj()).Obj(),
			},
			wantClusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("previously-managed").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(
						utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "25").Obj()),
					).Obj(),
				).Obj(),
				utiltestingapi.MakeClusterQueue("cq-a").EffectiveQuotaStatus(
					utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(
						utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("flavor-00").Resource(corev1.ResourceCPU, "90").Obj()),
					).Obj(),
				).Obj(),
			},
		},
		"handoff: foreign API group and kind with the same owner name are protected": {
			dqo:               handoffDQO.Clone().Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{makeSynchronizedProvider("cp", "flavor", 1)},
			clusterQueues: []*kueue.ClusterQueue{
				queue.Clone().Name("target").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().
					APIGroup("example.com").Kind("Other").Name("current").Obj()).Obj(),
			},
			wantDQO: computedHandoffDQO.Clone().Condition(metav1.Condition{
				Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
				Status:  metav1.ConditionFalse,
				Reason:  kueuealpha.DynamicQuotaOrchestratorReasonEffectiveQuotasConflict,
				Message: "ClusterQueue \"target\" already managed by Other/current",
			}).Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				queue.Clone().Name("target").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().
					APIGroup("example.com").Kind("Other").Name("current").Obj()).Obj(),
			},
		},
		"handoff: foreign API group with the same owner name is protected": {
			dqo:               handoffDQO.Clone().Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{makeSynchronizedProvider("cp", "flavor", 1)},
			clusterQueues: []*kueue.ClusterQueue{
				queue.Clone().Name("target").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().
					APIGroup("example.com").Name("current").Obj()).Obj(),
			},
			wantDQO: computedHandoffDQO.Clone().Condition(metav1.Condition{
				Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
				Status:  metav1.ConditionFalse,
				Reason:  kueuealpha.DynamicQuotaOrchestratorReasonEffectiveQuotasConflict,
				Message: "ClusterQueue \"target\" already managed by DynamicQuotaOrchestrator/current",
			}).Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				queue.Clone().Name("target").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().
					APIGroup("example.com").Name("current").Obj()).Obj(),
			},
		},
		"handoff: retargeted queue root allows takeover": {
			dqo:               handoffDQO.Clone().Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{makeSynchronizedProvider("cp", "flavor", 1)},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("previous").DiscoveryProvider("cp", nil).
					SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "other").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				queue.Clone().Name("target").EffectiveQuotaStatus(quota.Clone().Name("previous").Obj()).Obj(),
				queue.Clone().Name("other").EffectiveQuotaStatus(quota.Clone().Name("previous").Obj()).Obj(),
			},
			wantDQO: computedHandoffDQO.Clone().Condition(metav1.Condition{
				Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
				Status:  metav1.ConditionTrue,
				Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
				Message: "Quotas successfully distributed",
			}).Obj(),
			wantClusterQueues: []*kueue.ClusterQueue{
				queue.Clone().Name("target").EffectiveQuotaStatus(quota.Clone().Name("current").Obj()).Obj(),
				queue.Clone().Name("other").EffectiveQuotaStatus(quota.Clone().Name("previous").Obj()).Obj(),
			},
		},
		"handoff: ownership lookup failure preserves distribution and retries": {
			dqo: computedHandoffDQO.Clone().SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "new-root").
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "previously distributed",
				}).Obj(),
			capacityProviders: []*kueuealpha.CapacityProvider{makeSynchronizedProvider("cp", "flavor", 1)},
			otherDQOs: []*kueuealpha.DynamicQuotaOrchestrator{
				utiltestingalpha.MakeDynamicQuotaOrchestrator("previous").DiscoveryProvider("cp", nil).
					SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "old-root").Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("old-root").Obj(), utiltestingapi.MakeCohort("new-root").Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				queue.Clone().Name("target").Cohort("new-root").
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("previous").Obj()).Obj(),
			},
			interceptorFuncs: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*kueue.Cohort); ok && key.Name == "old-root" && failOwnerRootLookup {
						failOwnerRootLookup = false
						return lookupErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			},
			wantErr: lookupErr,
			wantDQO: computedHandoffDQO.Clone().SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "new-root").
				Condition(metav1.Condition{
					Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
					Status:  metav1.ConditionTrue,
					Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
					Message: "previously distributed",
				}).Obj(),
			wantCohorts: []*kueue.Cohort{utiltestingapi.MakeCohort("new-root").Obj()},
			wantClusterQueues: []*kueue.ClusterQueue{
				queue.Clone().Name("target").Cohort("new-root").
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("previous").Obj()).Obj(),
			},
			wantAfterRetry: &distributionResult{
				wantDQO: computedHandoffDQO.Clone().SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "new-root").
					Condition(metav1.Condition{
						Type:    kueuealpha.DynamicQuotaOrchestratorDistributed,
						Status:  metav1.ConditionTrue,
						Reason:  kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
						Message: "Quotas successfully distributed",
					}).Obj(),
				wantCohorts: []*kueue.Cohort{
					utiltestingapi.MakeCohort("new-root").EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Name("current").Obj()).Obj(),
				},
				wantClusterQueues: []*kueue.ClusterQueue{
					queue.Clone().Name("target").Cohort("new-root").EffectiveQuotaStatus(quota.Clone().Name("current").Obj()).Obj(),
				},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.enableFeatureGate != nil {
				features.SetFeatureGateDuringTest(t, features.DynamicQuotaOrchestration, *tc.enableFeatureGate)
			}
			builder := utiltesting.NewClientBuilder()

			objs := []client.Object{tc.dqo}
			for _, cp := range tc.capacityProviders {
				objs = append(objs, cp)
			}
			for _, co := range tc.cohorts {
				objs = append(objs, co)
			}
			for _, cq := range tc.clusterQueues {
				objs = append(objs, cq)
			}
			for _, other := range tc.otherDQOs {
				objs = append(objs, other)
			}

			cl := builder.WithObjects(objs...).WithStatusSubresource(objs...).WithInterceptorFuncs(tc.interceptorFuncs).Build()
			r := NewReconciler(cl)

			ctx, logger := utiltesting.ContextWithLog(t)
			results := []distributionResult{{
				wantDQO: tc.wantDQO, wantCohorts: tc.wantCohorts,
				wantClusterQueues: tc.wantClusterQueues, wantErr: tc.wantErr,
			}}
			if tc.wantAfterRetry != nil {
				results = append(results, *tc.wantAfterRetry)
			}
			for attempt, want := range results {
				logger.Info("Reconciling", "attempt", attempt+1)
				_, err := r.Reconcile(ctx, reconcile.Request{
					Name: tc.dqo.Name,
				})
				if diff := cmp.Diff(want.wantErr, err, cmpopts.EquateErrors()); diff != "" {
					t.Errorf("Unexpected reconcile error (-want +got):\n%s", diff)
				}

				var gotDQO kueuealpha.DynamicQuotaOrchestrator
				if err := cl.Get(ctx, types.NamespacedName{Name: tc.dqo.Name}, &gotDQO); err != nil {
					t.Fatalf("Failed to get DQO: %v", err)
				}

				if diff := cmp.Diff(want.wantDQO, &gotDQO,
					cmpopts.IgnoreTypes(metav1.TypeMeta{}),
					cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion", "CreationTimestamp", "Finalizers"),
					cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
				); diff != "" {
					t.Errorf("Unexpected DQO (-want +got):\n%s", diff)
				}

				for _, wantCQ := range want.wantClusterQueues {
					var gotCQ kueue.ClusterQueue
					if err := cl.Get(ctx, types.NamespacedName{Name: wantCQ.Name}, &gotCQ); err != nil {
						t.Fatalf("Failed to get ClusterQueue %s: %v", wantCQ.Name, err)
					}
					if diff := cmp.Diff(wantCQ.Status.EffectiveQuotas, gotCQ.Status.EffectiveQuotas); diff != "" {
						t.Errorf("Unexpected EffectiveQuotas for ClusterQueue %s (-want +got):\n%s", wantCQ.Name, diff)
					}
				}

				for _, wantCohort := range want.wantCohorts {
					var gotCohort kueue.Cohort
					if err := cl.Get(ctx, types.NamespacedName{Name: wantCohort.Name}, &gotCohort); err != nil {
						t.Fatalf("Failed to get Cohort %s: %v", wantCohort.Name, err)
					}
					if diff := cmp.Diff(wantCohort, &gotCohort,
						cmpopts.IgnoreTypes(metav1.TypeMeta{}),
						cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
					); diff != "" {
						t.Errorf("Unexpected Cohort %s (-want +got):\n%s", wantCohort.Name, diff)
					}
				}
			}
		})
	}
}

func TestPreviousOwnerSubtreeCoverage(t *testing.T) {
	cohortRoot := *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.CohortSubtreeRootRefKind, "old-root").Obj()
	queueRoot := *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.ClusterQueueSubtreeRootRefKind, "root-cq").Obj()
	lookupErr := errors.New("injected ancestor lookup failure")
	cases := map[string]struct {
		root             kueuealpha.CapacityDistributionSubtreeRootRef
		kind             kueuealpha.SubtreeRootRefKind
		name             string
		objects          []client.Object
		wantCovered      bool
		wantErr          error
		interceptorFuncs interceptor.Funcs
	}{
		"queue under old root": {
			root:        *cohortRoot.DeepCopy(),
			kind:        kueuealpha.ClusterQueueSubtreeRootRefKind,
			name:        "target",
			objects:     []client.Object{utiltestingapi.MakeCohort("old-root").Obj(), utiltestingapi.MakeClusterQueue("target").Cohort("old-root").Obj()},
			wantCovered: true,
		},
		"cohort under old root": {
			root:        *cohortRoot.DeepCopy(),
			kind:        kueuealpha.CohortSubtreeRootRefKind,
			name:        "child",
			objects:     []client.Object{utiltestingapi.MakeCohort("old-root").Obj(), utiltestingapi.MakeCohort("child").Parent("old-root").Obj()},
			wantCovered: true,
		},
		"queue under nested cohort of old root": {
			root: *cohortRoot.DeepCopy(),
			kind: kueuealpha.ClusterQueueSubtreeRootRefKind,
			name: "target",
			objects: []client.Object{
				utiltestingapi.MakeCohort("old-root").Parent("implicit").Obj(),
				utiltestingapi.MakeCohort("child").Parent("old-root").Obj(),
				utiltestingapi.MakeClusterQueue("target").Cohort("child").Obj(),
			},
			wantCovered: true,
		},
		"queue moved outside old root": {
			root: *cohortRoot.DeepCopy(),
			kind: kueuealpha.ClusterQueueSubtreeRootRefKind,
			name: "target",
			objects: []client.Object{
				utiltestingapi.MakeCohort("old-root").Obj(),
				utiltestingapi.MakeCohort("new-root").Obj(),
				utiltestingapi.MakeClusterQueue("target").Cohort("new-root").Obj(),
			},
			wantCovered: false,
		},
		"missing root is inconclusive": {
			root:        *cohortRoot.DeepCopy(),
			kind:        kueuealpha.ClusterQueueSubtreeRootRefKind,
			name:        "target",
			objects:     []client.Object{utiltestingapi.MakeClusterQueue("target").Obj()},
			wantCovered: true,
		},
		"missing target is inconclusive": {
			root:        *cohortRoot.DeepCopy(),
			kind:        kueuealpha.ClusterQueueSubtreeRootRefKind,
			name:        "target",
			objects:     []client.Object{utiltestingapi.MakeCohort("old-root").Obj()},
			wantCovered: true,
		},
		"implicit parent terminates the hierarchy": {
			root:        *cohortRoot.DeepCopy(),
			kind:        kueuealpha.ClusterQueueSubtreeRootRefKind,
			name:        "target",
			objects:     []client.Object{utiltestingapi.MakeCohort("old-root").Obj(), utiltestingapi.MakeClusterQueue("target").Cohort("implicit").Obj()},
			wantCovered: false,
		},
		"cohort under implicit parent is outside old root": {
			root:        *cohortRoot.DeepCopy(),
			kind:        kueuealpha.CohortSubtreeRootRefKind,
			name:        "target",
			objects:     []client.Object{utiltestingapi.MakeCohort("old-root").Obj(), utiltestingapi.MakeCohort("target").Parent("implicit").Obj()},
			wantCovered: false,
		},
		"missing cohort target is inconclusive": {
			root:        *cohortRoot.DeepCopy(),
			kind:        kueuealpha.CohortSubtreeRootRefKind,
			name:        "target",
			objects:     []client.Object{utiltestingapi.MakeCohort("old-root").Obj()},
			wantCovered: true,
		},
		"cycle is inconclusive": {
			root: *cohortRoot.DeepCopy(),
			kind: kueuealpha.CohortSubtreeRootRefKind,
			name: "child",
			objects: []client.Object{
				utiltestingapi.MakeCohort("old-root").Obj(),
				utiltestingapi.MakeCohort("child").Parent("other").Obj(),
				utiltestingapi.MakeCohort("other").Parent("child").Obj(),
			},
			wantCovered: true,
		},
		"queue root covers itself": {
			root:        *queueRoot.DeepCopy(),
			kind:        kueuealpha.ClusterQueueSubtreeRootRefKind,
			name:        "root-cq",
			objects:     []client.Object{utiltestingapi.MakeClusterQueue("root-cq").Obj()},
			wantCovered: true,
		},
		"queue root does not cover another queue": {
			root:        *queueRoot.DeepCopy(),
			kind:        kueuealpha.ClusterQueueSubtreeRootRefKind,
			name:        "target",
			objects:     []client.Object{utiltestingapi.MakeClusterQueue("root-cq").Obj(), utiltestingapi.MakeClusterQueue("target").Obj()},
			wantCovered: false,
		},
		"ancestor read error is propagated": {
			root: *cohortRoot.DeepCopy(),
			kind: kueuealpha.ClusterQueueSubtreeRootRefKind,
			name: "target",
			objects: []client.Object{
				utiltestingapi.MakeCohort("old-root").Obj(),
				utiltestingapi.MakeClusterQueue("target").Cohort("parent").Obj(),
			},
			interceptorFuncs: interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*kueue.Cohort); ok && key.Name == "parent" {
						return lookupErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			},
			wantCovered: true,
			wantErr:     lookupErr,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			r := NewReconciler(utiltesting.NewClientBuilder().WithObjects(tc.objects...).WithInterceptorFuncs(tc.interceptorFuncs).Build())
			got, err := r.subtreeCovers(ctx, tc.root, tc.kind, tc.name)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected subtreeCovers() error (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantCovered, got); diff != "" {
				t.Errorf("Unexpected subtreeCovers() coverage (-want +got):\n%s", diff)
			}
		})
	}
}

func TestStrictAncestorWithImplicitParentsAndCycles(t *testing.T) {
	cases := map[string]struct {
		candidate kueuealpha.CapacityDistributionSubtreeRootRef
		target    kueuealpha.CapacityDistributionSubtreeRootRef
		objects   []client.Object
		want      bool
	}{
		"implicit parent is an ancestor of a queue": {
			candidate: *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.CohortSubtreeRootRefKind, "implicit").Obj(),
			target:    *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.ClusterQueueSubtreeRootRefKind, "target").Obj(),
			objects:   []client.Object{utiltestingapi.MakeClusterQueue("target").Cohort("implicit").Obj()},
			want:      true,
		},
		"implicit parent is an ancestor of a cohort": {
			candidate: *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.CohortSubtreeRootRefKind, "implicit").Obj(),
			target:    *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.CohortSubtreeRootRefKind, "child").Obj(),
			objects:   []client.Object{utiltestingapi.MakeCohort("child").Parent("implicit").Obj()},
			want:      true,
		},
		"separate implicit parent is not an ancestor": {
			candidate: *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.CohortSubtreeRootRefKind, "other").Obj(),
			target:    *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.CohortSubtreeRootRefKind, "child").Obj(),
			objects:   []client.Object{utiltestingapi.MakeCohort("child").Parent("implicit").Obj()},
		},
		"missing target is not established as a descendant": {
			candidate: *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.CohortSubtreeRootRefKind, "other").Obj(),
			target:    *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.CohortSubtreeRootRefKind, "missing").Obj(),
		},
		"cycle does not establish an unrelated ancestor": {
			candidate: *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.CohortSubtreeRootRefKind, "other").Obj(),
			target:    *utiltestingalpha.MakeSubtreeRootRef(kueuealpha.CohortSubtreeRootRefKind, "child").Obj(),
			objects:   []client.Object{utiltestingapi.MakeCohort("child").Parent("parent").Obj(), utiltestingapi.MakeCohort("parent").Parent("child").Obj()},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			r := NewReconciler(utiltesting.NewClientBuilder().WithObjects(tc.objects...).Build())
			got, err := r.isStrictAncestor(ctx, tc.candidate, tc.target)
			if err != nil || got != tc.want {
				t.Fatalf("isStrictAncestor() = %t, %v; want %t, nil", got, err, tc.want)
			}
		})
	}
}
