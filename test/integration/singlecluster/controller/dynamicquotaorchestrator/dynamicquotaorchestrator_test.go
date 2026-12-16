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

package dynamicquotaorchestrator

import (
	"context"
	"fmt"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingalpha "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

var _ = ginkgo.Describe("DynamicQuotaOrchestrator controller", ginkgo.Label("controller:dynamicquotaorchestrator", "area:dynamicquotaorchestration"), func() {
	var (
		cps              []*kueuealpha.CapacityProvider
		dqo              *kueuealpha.DynamicQuotaOrchestrator
		ancestorDQO      *kueuealpha.DynamicQuotaOrchestrator
		childDQO         *kueuealpha.DynamicQuotaOrchestrator
		cq               *kueue.ClusterQueue
		cq1              *kueue.ClusterQueue
		cq2              *kueue.ClusterQueue
		cq3              *kueue.ClusterQueue
		rootCohort       *kueue.Cohort
		childCohort      *kueue.Cohort
		grandchildCohort *kueue.Cohort
	)

	ginkgo.BeforeEach(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.DynamicQuotaOrchestration, true)
	})

	ginkgo.AfterEach(func() {
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, childDQO, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ancestorDQO, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, dqo, true)
		for _, cp := range cps {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cp, true)
		}
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq1, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq2, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, cq3, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, grandchildCohort, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, childCohort, true)
		behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, rootCohort, true)
		childDQO, ancestorDQO, dqo = nil, nil, nil
		cq, cq1, cq2, cq3 = nil, nil, nil, nil
		childCohort, grandchildCohort, rootCohort = nil, nil, nil
		cps = nil
	})

	ginkgo.It("Should discover capacity from CapacityProvider and dynamically update", func() {
		cp := utiltestingalpha.MakeCapacityProvider("discovery-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:               kueuealpha.CapacityProviderCapacitySynchronized,
				Status:             metav1.ConditionTrue,
				Reason:             kueuealpha.CapacityProviderReasonSynchronized,
				Message:            "Capacity synchronized successfully",
				LastTransitionTime: metav1.Now(),
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("discovery-dqo").
			DiscoveryProvider(cp.Name, nil).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		dqoKey := types.NamespacedName{Name: dqo.Name}
		latestDQO := &kueuealpha.DynamicQuotaOrchestrator{}

		ginkgo.By("Verifying initial discovery aggregation", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				g.Expect(latestDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					kueuealpha.DynamicQuotaOrchestratorReasonComputed,
				))

				wantCapacity := utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()
				g.Expect(cmp.Diff(wantCapacity, latestDQO.Status.EffectiveCapacity, cmpopts.EquateEmpty())).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Updating capacity in CapacityProvider and verifying dynamic DQO update", func() {
			updatedCapacity := utiltestingalpha.MakeNormalizedCapacity().
				Flavors(
					utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
						Resource(corev1.ResourceCPU, "250").
						Obj()).
				Obj()
			setCapacityProviderCapacity(ctx, k8sClient, cp, updatedCapacity)

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				wantUpdatedCapacity := utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "250").
							Obj(),
					).
					Obj()
				g.Expect(cmp.Diff(wantUpdatedCapacity, latestDQO.Status.EffectiveCapacity, cmpopts.EquateEmpty())).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should wait for the current CapacityProvider spec generation before discovering capacity", func() {
		cp := utiltestingalpha.MakeCapacityProvider("generation-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(utiltestingalpha.MakeNormalizedCapacity().
				Flavors(utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
					Resource(corev1.ResourceCPU, "16").Obj()).Obj()).
			Condition(metav1.Condition{
				Type:   kueuealpha.CapacityProviderCapacitySynchronized,
				Status: metav1.ConditionTrue,
				Reason: kueuealpha.CapacityProviderReasonSynchronized,
			}).Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("generation-dqo").
			DiscoveryProvider(cp.Name, nil).Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		key := types.NamespacedName{Name: dqo.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			var got kueuealpha.DynamicQuotaOrchestrator
			g.Expect(k8sClient.Get(ctx, key, &got)).To(gomega.Succeed())
			g.Expect(got.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(
				kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
				kueuealpha.DynamicQuotaOrchestratorReasonComputed))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Changing the provider spec without updating its reported capacity")
		var latestCP kueuealpha.CapacityProvider
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cp), &latestCP)).To(gomega.Succeed())
		previousGeneration := latestCP.Generation
		latestCP.Spec.OrchestratedFlavors = append(latestCP.Spec.OrchestratedFlavors,
			kueuealpha.CapacityProviderOrchestratedFlavor{Name: "f2"})
		gomega.Expect(k8sClient.Update(ctx, &latestCP)).To(gomega.Succeed())
		gomega.Expect(latestCP.Generation).To(gomega.BeNumerically(">", previousGeneration))

		gomega.Eventually(func(g gomega.Gomega) {
			var got kueuealpha.DynamicQuotaOrchestrator
			g.Expect(k8sClient.Get(ctx, key, &got)).To(gomega.Succeed())
			g.Expect(got.Status.Conditions).To(utiltesting.HaveConditionStatusFalseAndReason(
				kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
				kueuealpha.DynamicQuotaOrchestratorReasonProviderNotReady))
			g.Expect(got.Status.EffectiveCapacity).To(gomega.BeNil())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Publishing capacity synchronized for the updated generation")
		setCapacityProviderCapacity(ctx, k8sClient, cp,
			utiltestingalpha.MakeNormalizedCapacity().Flavors(
				utiltestingalpha.MakeNormalizedCapacityFlavor("f1").Resource(corev1.ResourceCPU, "16").Obj(),
				utiltestingalpha.MakeNormalizedCapacityFlavor("f2").Resource(corev1.ResourceCPU, "8").Obj(),
			).Obj())
		gomega.Eventually(func(g gomega.Gomega) {
			var got kueuealpha.DynamicQuotaOrchestrator
			g.Expect(k8sClient.Get(ctx, key, &got)).To(gomega.Succeed())
			g.Expect(got.Status.Conditions).To(utiltesting.HaveConditionStatusTrueAndReason(
				kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
				kueuealpha.DynamicQuotaOrchestratorReasonComputed))
			g.Expect(got.Status.EffectiveCapacity).ToNot(gomega.BeNil())
			g.Expect(got.Status.EffectiveCapacity.Flavors).To(gomega.HaveLen(2))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("Should transition condition between Computed and ProviderNotReady when CapacityProvider synchronization changes", func() {
		cp := utiltestingalpha.MakeCapacityProvider("transition-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:               kueuealpha.CapacityProviderCapacitySynchronized,
				Status:             metav1.ConditionTrue,
				Reason:             kueuealpha.CapacityProviderReasonSynchronized,
				Message:            "Capacity synchronized successfully",
				LastTransitionTime: metav1.Now(),
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("transition-dqo").
			DiscoveryProvider(cp.Name, nil).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		dqoKey := types.NamespacedName{Name: dqo.Name}
		latestDQO := &kueuealpha.DynamicQuotaOrchestrator{}

		ginkgo.By("Verifying initial discovery aggregation", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				g.Expect(latestDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					kueuealpha.DynamicQuotaOrchestratorReasonComputed,
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Marking CapacityProvider as unsynchronized and verifying DQO transitions to ProviderNotReady", func() {
			setCapacityProviderSyncCondition(ctx, k8sClient, cp, metav1.ConditionFalse, kueuealpha.CapacityProviderReasonSourceUnavailable, "Backend source is unreachable")

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				g.Expect(latestDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(
					kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					kueuealpha.DynamicQuotaOrchestratorReasonProviderNotReady,
				))
				cond := apimeta.FindStatusCondition(latestDQO.Status.Conditions, kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed)
				g.Expect(cond.Message).Should(gomega.ContainSubstring(`"transition-cp" is not synchronized`))
				g.Expect(latestDQO.Status.EffectiveCapacity).Should(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Re-synchronizing CapacityProvider and verifying DQO recovers to Computed", func() {
			setCapacityProviderSyncCondition(ctx, k8sClient, cp, metav1.ConditionTrue, kueuealpha.CapacityProviderReasonSynchronized, "Capacity synchronized successfully")

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				g.Expect(latestDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					kueuealpha.DynamicQuotaOrchestratorReasonComputed,
				))

				wantCapacity := utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj()
				g.Expect(cmp.Diff(wantCapacity, latestDQO.Status.EffectiveCapacity, cmpopts.EquateEmpty())).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should aggregate capacity from multiple CapacityProviders and update when either provider changes", func() {
		cp1 := utiltestingalpha.MakeCapacityProvider("multi-cp-1").
			ControllerName("example.com/p1").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:               kueuealpha.CapacityProviderCapacitySynchronized,
				Status:             metav1.ConditionTrue,
				Reason:             kueuealpha.CapacityProviderReasonSynchronized,
				Message:            "Capacity synchronized successfully",
				LastTransitionTime: metav1.Now(),
			}).
			Obj()
		cps = append(cps, cp1)
		createCapacityProvider(ctx, k8sClient, cp1)

		cp2 := utiltestingalpha.MakeCapacityProvider("multi-cp-2").
			ControllerName("example.com/p2").
			OrchestratedFlavors("f1", "f2").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "50").
							Obj(),
						utiltestingalpha.MakeNormalizedCapacityFlavor("f2").
							Resource(corev1.ResourceMemory, "20Gi").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:               kueuealpha.CapacityProviderCapacitySynchronized,
				Status:             metav1.ConditionTrue,
				Reason:             kueuealpha.CapacityProviderReasonSynchronized,
				Message:            "Capacity synchronized successfully",
				LastTransitionTime: metav1.Now(),
			}).
			Obj()
		cps = append(cps, cp2)
		createCapacityProvider(ctx, k8sClient, cp2)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("multi-dqo").
			DiscoveryProvider("multi-cp-1", nil).
			DiscoveryProvider("multi-cp-2", nil).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		dqoKey := types.NamespacedName{Name: dqo.Name}
		latestDQO := &kueuealpha.DynamicQuotaOrchestrator{}

		ginkgo.By("Verifying combined effective capacity aggregation", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				g.Expect(latestDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					kueuealpha.DynamicQuotaOrchestratorReasonComputed,
				))

				wantCapacity := utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "150").
							Obj(),
						*utiltestingalpha.MakeEffectiveCapacityFlavor("f2").
							Resource(corev1.ResourceMemory, "20Gi").
							Obj(),
					).
					Obj()
				g.Expect(cmp.Diff(wantCapacity, latestDQO.Status.EffectiveCapacity, cmpopts.EquateEmpty())).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Updating capacity in one provider and verifying dynamic re-aggregation", func() {
			updatedFlavor := utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
				Resource(corev1.ResourceCPU, "200").
				Obj()
			updatedCapacity := utiltestingalpha.MakeNormalizedCapacity().
				Flavors(updatedFlavor).
				Obj()
			setCapacityProviderCapacity(ctx, k8sClient, cp1, updatedCapacity)

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				wantUpdatedCapacity := utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "250").
							Obj(),
						*utiltestingalpha.MakeEffectiveCapacityFlavor("f2").
							Resource(corev1.ResourceMemory, "20Gi").
							Obj(),
					).
					Obj()
				g.Expect(cmp.Diff(wantUpdatedCapacity, latestDQO.Status.EffectiveCapacity, cmpopts.EquateEmpty())).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should fail aggregation when a flavor exceeds the resource limit across providers", func() {
		cp1Flavor := utiltestingalpha.MakeNormalizedCapacityFlavor("f1")
		for i := range 64 {
			cp1Flavor.Resource(corev1.ResourceName(fmt.Sprintf("example.com/r-%02d", i)), "1")
		}
		cp1 := utiltestingalpha.MakeCapacityProvider("res-limit-cp-1").
			ControllerName("example.com/p1").
			OrchestratedFlavors("f1").
			Capacity(utiltestingalpha.MakeNormalizedCapacity().Flavors(cp1Flavor.Obj()).Obj()).
			Condition(metav1.Condition{
				Type:   kueuealpha.CapacityProviderCapacitySynchronized,
				Status: metav1.ConditionTrue,
				Reason: kueuealpha.CapacityProviderReasonSynchronized,
			}).
			Obj()
		cps = append(cps, cp1)
		createCapacityProvider(ctx, k8sClient, cp1)

		cp2 := utiltestingalpha.MakeCapacityProvider("res-limit-cp-2").
			ControllerName("example.com/p2").
			OrchestratedFlavors("f1").
			Capacity(utiltestingalpha.MakeNormalizedCapacity().
				Flavors(utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
					Resource("example.com/r-00", "1").
					Obj()).
				Obj()).
			Condition(metav1.Condition{
				Type:   kueuealpha.CapacityProviderCapacitySynchronized,
				Status: metav1.ConditionTrue,
				Reason: kueuealpha.CapacityProviderReasonSynchronized,
			}).
			Obj()
		cps = append(cps, cp2)
		createCapacityProvider(ctx, k8sClient, cp2)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("res-limit-dqo").
			DiscoveryProvider("res-limit-cp-1", nil).
			DiscoveryProvider("res-limit-cp-2", nil).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		dqoKey := types.NamespacedName{Name: dqo.Name}
		latestDQO := &kueuealpha.DynamicQuotaOrchestrator{}

		ginkgo.By("Verifying 64 distinct resources in one flavor are aggregated", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				g.Expect(latestDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					kueuealpha.DynamicQuotaOrchestratorReasonComputed,
				))
				g.Expect(latestDQO.Status.EffectiveCapacity).ShouldNot(gomega.BeNil())
				g.Expect(latestDQO.Status.EffectiveCapacity.Flavors).Should(gomega.HaveLen(1))
				g.Expect(latestDQO.Status.EffectiveCapacity.Flavors[0].Resources).Should(gomega.HaveLen(64))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Reporting a 65th distinct resource for the same flavor from the second provider", func() {
			setCapacityProviderCapacity(ctx, k8sClient, cp2, utiltestingalpha.MakeNormalizedCapacity().
				Flavors(utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
					Resource("example.com/extra", "1").
					Obj()).
				Obj())

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				g.Expect(latestDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(
					kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					kueuealpha.DynamicQuotaOrchestratorReasonAggregationFailed,
				))
				g.Expect(latestDQO.Status.EffectiveCapacity).Should(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should report Misconfigured when referenced CapacityProvider is missing, and recover when it is created", func() {
		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("missing-provider-dqo").
			DiscoveryProvider("late-cp", nil).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		dqoKey := types.NamespacedName{Name: dqo.Name}
		latestDQO := &kueuealpha.DynamicQuotaOrchestrator{}

		ginkgo.By("Verifying DQO reports Misconfigured when provider does not exist", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				g.Expect(latestDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(
					kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					kueuealpha.DynamicQuotaOrchestratorReasonMisconfigured,
				))
				cond := apimeta.FindStatusCondition(latestDQO.Status.Conditions, kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed)
				g.Expect(cond.Message).Should(gomega.ContainSubstring(`CapacityProvider "late-cp" not found`))
				g.Expect(latestDQO.Status.EffectiveCapacity).Should(gomega.BeNil())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Creating late-arriving CapacityProvider and verifying recovery", func() {
			cp := utiltestingalpha.MakeCapacityProvider("late-cp").
				ControllerName("example.com/late-provider").
				OrchestratedFlavors("f1").
				Capacity(
					utiltestingalpha.MakeNormalizedCapacity().
						Flavors(
							utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
								Resource(corev1.ResourceCPU, "75").
								Obj(),
						).
						Obj(),
				).
				Condition(metav1.Condition{
					Type:               kueuealpha.CapacityProviderCapacitySynchronized,
					Status:             metav1.ConditionTrue,
					Reason:             kueuealpha.CapacityProviderReasonSynchronized,
					Message:            "Capacity synchronized successfully",
					LastTransitionTime: metav1.Now(),
				}).
				Obj()
			cps = append(cps, cp)
			createCapacityProvider(ctx, k8sClient, cp)

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				g.Expect(latestDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					kueuealpha.DynamicQuotaOrchestratorReasonComputed,
				))

				wantCapacity := utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "75").
							Obj(),
					).
					Obj()
				g.Expect(cmp.Diff(wantCapacity, latestDQO.Status.EffectiveCapacity, cmpopts.EquateEmpty())).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should filter unmanaged flavors and scale quantities using effectiveCapacityMultiplier", func() {
		cp := utiltestingalpha.MakeCapacityProvider("filter-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("allowed-flavor").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("allowed-flavor").
							Resource(corev1.ResourceCPU, "100").
							Resource(corev1.ResourceMemory, "50Gi").
							Obj(),
						utiltestingalpha.MakeNormalizedCapacityFlavor("unmanaged-flavor").
							Resource(corev1.ResourceCPU, "500").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:               kueuealpha.CapacityProviderCapacitySynchronized,
				Status:             metav1.ConditionTrue,
				Reason:             kueuealpha.CapacityProviderReasonSynchronized,
				Message:            "Capacity synchronized successfully",
				LastTransitionTime: metav1.Now(),
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("filter-dqo").
			DiscoveryProvider("filter-cp", new(resource.MustParse("0.5"))).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		dqoKey := types.NamespacedName{Name: dqo.Name}
		latestDQO := &kueuealpha.DynamicQuotaOrchestrator{}

		ginkgo.By("Verifying unmanaged flavor is ignored and multiplier scales resources", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, dqoKey, latestDQO)).Should(gomega.Succeed())
				g.Expect(latestDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorEffectiveCapacityComputed,
					kueuealpha.DynamicQuotaOrchestratorReasonComputed,
				))

				wantCapacity := utiltestingalpha.MakeEffectiveCapacity().
					Flavors(
						*utiltestingalpha.MakeEffectiveCapacityFlavor("allowed-flavor").
							Resource(corev1.ResourceCPU, "50").
							Resource(corev1.ResourceMemory, "25Gi").
							Obj(),
					).
					Obj()
				g.Expect(cmp.Diff(wantCapacity, latestDQO.Status.EffectiveCapacity, cmpopts.EquateEmpty())).Should(gomega.BeEmpty())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should distribute capacity to a single ClusterQueue and update dynamically", func() {
		cp := utiltestingalpha.MakeCapacityProvider("dist-cq-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Resource(corev1.ResourceMemory, "50Gi").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:    kueuealpha.CapacityProviderCapacitySynchronized,
				Status:  metav1.ConditionTrue,
				Reason:  kueuealpha.CapacityProviderReasonSynchronized,
				Message: "Capacity synchronized successfully",
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		cq = utiltestingapi.MakeClusterQueue("dist-cq").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").
					Resource(corev1.ResourceCPU, "10").
					Resource(corev1.ResourceMemory, "20Gi").
					Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("dist-dqo").
			DiscoveryProvider("dist-cq-cp", nil).
			SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "dist-cq").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		cqKey := types.NamespacedName{Name: cq.Name}
		latestCQ := &kueue.ClusterQueue{}

		ginkgo.By("Verifying initial effective quota distribution", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, cqKey, latestCQ)).Should(gomega.Succeed())
				g.Expect(latestCQ.Status.EffectiveQuotas).ShouldNot(gomega.BeNil())
				g.Expect(latestCQ.Status.EffectiveQuotas.OrchestratorRef).Should(gomega.Equal(kueue.EffectiveQuotaStatusOrchestratorRef{
					APIGroup: "kueue.x-k8s.io",
					Kind:     "DynamicQuotaOrchestrator",
					Name:     "dist-dqo",
				}))

				expectClusterQueueEffectiveResourceGroups(g, cqKey,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "100").
							Resource(corev1.ResourceMemory, "50Gi").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Updating capacity and verifying ClusterQueue effective quota updates", func() {
			updatedCapacity := utiltestingalpha.MakeNormalizedCapacity().
				Flavors(
					utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
						Resource(corev1.ResourceCPU, "200").
						Resource(corev1.ResourceMemory, "80Gi").
						Obj(),
				).
				Obj()
			setCapacityProviderCapacity(ctx, k8sClient, cp, updatedCapacity)

			gomega.Eventually(func(g gomega.Gomega) {
				expectClusterQueueEffectiveResourceGroups(g, cqKey,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "200").
							Resource(corev1.ResourceMemory, "80Gi").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should distribute zero for resources of orchestrated flavors that the provider stops reporting", func() {
		const gpu corev1.ResourceName = "example.com/gpu"
		const license corev1.ResourceName = "example.com/license"

		cp := utiltestingalpha.MakeCapacityProvider("zero-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1", "f2").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Resource(corev1.ResourceMemory, "50Gi").
							Obj(),
						utiltestingalpha.MakeNormalizedCapacityFlavor("f2").
							Resource(gpu, "8").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:    kueuealpha.CapacityProviderCapacitySynchronized,
				Status:  metav1.ConditionTrue,
				Reason:  kueuealpha.CapacityProviderReasonSynchronized,
				Message: "Capacity synchronized successfully",
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		cq = utiltestingapi.MakeClusterQueue("zero-cq").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").
					Resource(corev1.ResourceCPU, "10").
					Resource(corev1.ResourceMemory, "20Gi").
					Obj(),
			).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f2").Resource(gpu, "4").Obj()).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f3").Resource(license, "5").Obj()).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("zero-dqo").
			DiscoveryProvider(cp.Name, nil).
			SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, cq.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		cqKey := types.NamespacedName{Name: cq.Name}

		ginkgo.By("Verifying that reported resources are distributed", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				expectClusterQueueEffectiveResourceGroups(g, cqKey,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "100").
							Resource(corev1.ResourceMemory, "50Gi").
							Obj(),
					),
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f2").Resource(gpu, "8").Obj()),
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f3").Resource(license, "5").Obj()),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Dropping a resource and a whole flavor from the provider report", func() {
			setCapacityProviderCapacity(ctx, k8sClient, cp, utiltestingalpha.MakeNormalizedCapacity().
				Flavors(
					utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
						Resource(corev1.ResourceCPU, "100").
						Obj(),
				).
				Obj())

			gomega.Eventually(func(g gomega.Gomega) {
				var latestDQO kueuealpha.DynamicQuotaOrchestrator
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dqo), &latestDQO)).Should(gomega.Succeed())
				g.Expect(cmp.Diff(
					utiltestingalpha.MakeEffectiveCapacity().
						Flavors(
							*utiltestingalpha.MakeEffectiveCapacityFlavor("f1").Resource(corev1.ResourceCPU, "100").Obj(),
							*utiltestingalpha.MakeEffectiveCapacityFlavor("f2").Obj(),
						).
						Obj(),
					latestDQO.Status.EffectiveCapacity,
					cmpopts.EquateEmpty(),
				)).Should(gomega.BeEmpty())

				expectClusterQueueEffectiveResourceGroups(g, cqKey,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "100").
							Resource(corev1.ResourceMemory, "0").
							Obj(),
					),
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f2").Resource(gpu, "0").Obj()),
					utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("f3").Resource(license, "5").Obj()),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should aggregate capacity from multiple CapacityProviders and dynamically distribute proportionally when one provider changes", func() {
		cp1 := utiltestingalpha.MakeCapacityProvider("multi-dist-cp-1").
			ControllerName("example.com/p1").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "30").
							Resource(corev1.ResourceMemory, "20Gi").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:               kueuealpha.CapacityProviderCapacitySynchronized,
				Status:             metav1.ConditionTrue,
				Reason:             kueuealpha.CapacityProviderReasonSynchronized,
				Message:            "Capacity synchronized successfully",
				LastTransitionTime: metav1.Now(),
			}).
			Obj()
		cps = append(cps, cp1)
		createCapacityProvider(ctx, k8sClient, cp1)

		cp2 := utiltestingalpha.MakeCapacityProvider("multi-dist-cp-2").
			ControllerName("example.com/p2").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "70").
							Resource(corev1.ResourceMemory, "80Gi").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:               kueuealpha.CapacityProviderCapacitySynchronized,
				Status:             metav1.ConditionTrue,
				Reason:             kueuealpha.CapacityProviderReasonSynchronized,
				Message:            "Capacity synchronized successfully",
				LastTransitionTime: metav1.Now(),
			}).
			Obj()
		cps = append(cps, cp2)
		createCapacityProvider(ctx, k8sClient, cp2)

		rootCohort = utiltestingapi.MakeCohort("multi-dist-cohort").Obj()
		behavioral.MustCreate(ctx, k8sClient, rootCohort)

		cq1 = utiltestingapi.MakeClusterQueue("multi-dist-cq-1").
			Cohort("multi-dist-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").
					Resource(corev1.ResourceCPU, "40").
					Resource(corev1.ResourceMemory, "40Gi").
					Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq1)

		cq2 = utiltestingapi.MakeClusterQueue("multi-dist-cq-2").
			Cohort("multi-dist-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").
					Resource(corev1.ResourceCPU, "60").
					Resource(corev1.ResourceMemory, "60Gi").
					Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq2)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("multi-dist-dqo").
			DiscoveryProvider("multi-dist-cp-1", nil).
			DiscoveryProvider("multi-dist-cp-2", nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "multi-dist-cohort").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		cq1Key := types.NamespacedName{Name: cq1.Name}
		cq2Key := types.NamespacedName{Name: cq2.Name}

		ginkgo.By("Verifying initial multi-provider aggregation and proportional distribution", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				expectClusterQueueEffectiveResourceGroups(g, cq1Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "40").
							Resource(corev1.ResourceMemory, "40Gi").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq2Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "60").
							Resource(corev1.ResourceMemory, "60Gi").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Updating capacity in one provider and verifying dynamic re-aggregation and proportional re-distribution", func() {
			updatedCapacity := utiltestingalpha.MakeNormalizedCapacity().
				Flavors(
					utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
						Resource(corev1.ResourceCPU, "130").
						Resource(corev1.ResourceMemory, "20Gi").
						Obj(),
				).
				Obj()
			setCapacityProviderCapacity(ctx, k8sClient, cp1, updatedCapacity)

			gomega.Eventually(func(g gomega.Gomega) {
				expectClusterQueueEffectiveResourceGroups(g, cq1Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "80").
							Resource(corev1.ResourceMemory, "40Gi").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq2Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "120").
							Resource(corev1.ResourceMemory, "60Gi").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should dynamically rebalance quota distribution when ClusterQueue nominal quota changes or a new ClusterQueue is added", func() {
		cp := utiltestingalpha.MakeCapacityProvider("cq-watch-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "240").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:               kueuealpha.CapacityProviderCapacitySynchronized,
				Status:             metav1.ConditionTrue,
				Reason:             kueuealpha.CapacityProviderReasonSynchronized,
				Message:            "Capacity synchronized successfully",
				LastTransitionTime: metav1.Now(),
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		rootCohort = utiltestingapi.MakeCohort("cq-watch-cohort").Obj()
		behavioral.MustCreate(ctx, k8sClient, rootCohort)

		cq1 = utiltestingapi.MakeClusterQueue("cq-watch-1").
			Cohort("cq-watch-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").
					Resource(corev1.ResourceCPU, "60").
					Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq1)

		cq2 = utiltestingapi.MakeClusterQueue("cq-watch-2").
			Cohort("cq-watch-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").
					Resource(corev1.ResourceCPU, "60").
					Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq2)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("cq-watch-dqo").
			DiscoveryProvider("cq-watch-cp", nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "cq-watch-cohort").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		cq1Key := types.NamespacedName{Name: cq1.Name}
		cq2Key := types.NamespacedName{Name: cq2.Name}

		ginkgo.By("Verifying initial 50/50 proportional distribution", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				expectClusterQueueEffectiveResourceGroups(g, cq1Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "120").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq2Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "120").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Updating nominal quota on one ClusterQueue and verifying dynamic rebalance via ClusterQueue watch", func() {
			var latestCQ1 kueue.ClusterQueue
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, cq1Key, &latestCQ1)).Should(gomega.Succeed())
				latestCQ1.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = resource.MustParse("180")
				g.Expect(k8sClient.Update(ctx, &latestCQ1)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				// 180 : 60 => 75% : 25% of 240 => 180 CPU : 60 CPU
				expectClusterQueueEffectiveResourceGroups(g, cq1Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "180").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq2Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "60").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Adding a third ClusterQueue to the Cohort and verifying dynamic redistribution via ClusterQueue watch", func() {
			cq3 = utiltestingapi.MakeClusterQueue("cq-watch-3").
				Cohort("cq-watch-cohort").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("f1").
						Resource(corev1.ResourceCPU, "240").
						Obj(),
				).
				Obj()
			behavioral.MustCreate(ctx, k8sClient, cq3)
			cq3Key := types.NamespacedName{Name: cq3.Name}

			gomega.Eventually(func(g gomega.Gomega) {
				// Nominal quotas: 180 : 60 : 240 (total 480).
				// Proportions: 37.5% : 12.5% : 50% of 240 => 90 CPU : 30 CPU : 120 CPU.
				expectClusterQueueEffectiveResourceGroups(g, cq1Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "90").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq2Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "30").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq3Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "120").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should keep the spec quotas of an excluded ClusterQueue and distribute the rest of the capacity", func() {
		cp := utiltestingalpha.MakeCapacityProvider("excluded-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "300").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:               kueuealpha.CapacityProviderCapacitySynchronized,
				Status:             metav1.ConditionTrue,
				Reason:             kueuealpha.CapacityProviderReasonSynchronized,
				Message:            "Capacity synchronized successfully",
				LastTransitionTime: metav1.Now(),
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		rootCohort = utiltestingapi.MakeCohort("excluded-cohort").Obj()
		behavioral.MustCreate(ctx, k8sClient, rootCohort)

		cq1 = utiltestingapi.MakeClusterQueue("excluded-critical").
			Cohort("excluded-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").
					Resource(corev1.ResourceCPU, "100").
					Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq1)

		cq2 = utiltestingapi.MakeClusterQueue("excluded-team-a").
			Cohort("excluded-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").
					Resource(corev1.ResourceCPU, "60").
					Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq2)

		cq3 = utiltestingapi.MakeClusterQueue("excluded-team-b").
			Cohort("excluded-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").
					Resource(corev1.ResourceCPU, "40").
					Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq3)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("excluded-dqo").
			DiscoveryProvider("excluded-cp", nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "excluded-cohort").
			ExcludedSubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, "excluded-critical").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		dqoKey := client.ObjectKeyFromObject(dqo)
		cq1Key := types.NamespacedName{Name: cq1.Name}
		cq2Key := types.NamespacedName{Name: cq2.Name}
		cq3Key := types.NamespacedName{Name: cq3.Name}

		ginkgo.By("Verifying that the other ClusterQueues share the capacity without the excluded quota", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				// 300 CPUs - 100 CPUs of the excluded ClusterQueue = 200 CPUs, split 60 : 40.
				expectClusterQueueEffectiveResourceGroups(g, cq2Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "120").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq3Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "80").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ExpectDynamicQuotaOrchestratorDistributed(ctx, k8sClient, dqoKey)
			behavioral.ConsistentlyClusterQueueEffectiveQuotas(ctx, k8sClient, cq1, nil, behavioral.ConsistentDuration)
		})

		ginkgo.By("Reducing the capacity and verifying that only the other ClusterQueues give up quota", func() {
			setCapacityProviderCapacity(
				ctx,
				k8sClient,
				cp,
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "150").
							Obj(),
					).
					Obj(),
			)

			gomega.Eventually(func(g gomega.Gomega) {
				expectClusterQueueEffectiveResourceGroups(g, cq2Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "30").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq3Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "20").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			behavioral.ConsistentlyClusterQueueEffectiveQuotas(ctx, k8sClient, cq1, nil, behavioral.ConsistentDuration)
		})

		ginkgo.By("Removing the entry and verifying that the ClusterQueue gets effective quotas", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var latest kueuealpha.DynamicQuotaOrchestrator
				g.Expect(k8sClient.Get(ctx, dqoKey, &latest)).Should(gomega.Succeed())
				latest.Spec.CapacityDistribution.ExcludedSubtreeRootQuotaRefs = nil
				g.Expect(k8sClient.Update(ctx, &latest)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			gomega.Eventually(func(g gomega.Gomega) {
				// 150 CPUs split 100 : 60 : 40.
				expectClusterQueueEffectiveResourceGroups(g, cq1Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "75").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq2Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "45").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq3Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "30").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Adding the entry again and verifying that DQO removes the effective quotas", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var latest kueuealpha.DynamicQuotaOrchestrator
				g.Expect(k8sClient.Get(ctx, dqoKey, &latest)).Should(gomega.Succeed())
				latest.Spec.CapacityDistribution.ExcludedSubtreeRootQuotaRefs = []kueuealpha.CapacityDistributionSubtreeRootRef{
					*utiltestingalpha.MakeSubtreeRootRef(kueuealpha.ClusterQueueSubtreeRootRefKind, cq1.Name).Obj(),
				}
				g.Expect(k8sClient.Update(ctx, &latest)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

			behavioral.ExpectClusterQueueEffectiveQuotas(ctx, k8sClient, cq1, nil)
			gomega.Eventually(func(g gomega.Gomega) {
				expectClusterQueueEffectiveResourceGroups(g, cq2Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "30").
							Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq3Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").
							Resource(corev1.ResourceCPU, "20").
							Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	// Cohort tree hierarchy (3 levels):
	//
	//              root-cohort (Level 1)
	//             /           \
	//           cq-1       child-cohort (Level 2, 20 CPU)
	//          (10 CPU)   /            \
	//                   cq-2     grandchild-cohort (Level 3)
	//                  (10 CPU)         |
	//                                  cq-3
	//                                 (30 CPU)
	ginkgo.It("Should distribute capacity proportionally across 3-level Cohort tree with Cohort and CQ participants", func() {
		cp := utiltestingalpha.MakeCapacityProvider("cohort-tree-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "70").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:    kueuealpha.CapacityProviderCapacitySynchronized,
				Status:  metav1.ConditionTrue,
				Reason:  kueuealpha.CapacityProviderReasonSynchronized,
				Message: "Capacity synchronized successfully",
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		rootCohort = utiltestingapi.MakeCohort("root-cohort").Obj()
		behavioral.MustCreate(ctx, k8sClient, rootCohort)

		childCohort = utiltestingapi.MakeCohort("child-cohort").
			Parent("root-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "20").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, childCohort)

		grandchildCohort = utiltestingapi.MakeCohort("grandchild-cohort").Parent("child-cohort").Obj()
		behavioral.MustCreate(ctx, k8sClient, grandchildCohort)

		cq1 = utiltestingapi.MakeClusterQueue("cq-1").
			Cohort("root-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq1)

		cq2 = utiltestingapi.MakeClusterQueue("cq-2").
			Cohort("child-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq2)

		cq3 = utiltestingapi.MakeClusterQueue("cq-3").
			Cohort("grandchild-cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "30").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq3)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("cohort-dqo").
			DiscoveryProvider("cohort-tree-cp", nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root-cohort").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		childCohortKey := types.NamespacedName{Name: childCohort.Name}
		cq1Key := types.NamespacedName{Name: cq1.Name}
		cq2Key := types.NamespacedName{Name: cq2.Name}
		cq3Key := types.NamespacedName{Name: cq3.Name}

		ginkgo.By("Verifying proportional distribution to Cohorts and CQs across all 3 levels of the cohort tree", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				expectCohortEffectiveResourceGroups(g, childCohortKey,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "20").Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq1Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq2Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj(),
					),
				)
				expectClusterQueueEffectiveResourceGroups(g, cq3Key,
					utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "30").Obj(),
					),
				)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should soft-validate overlapping DQOs and activate once conflict is removed", func() {
		cp := utiltestingalpha.MakeCapacityProvider("overlap-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:    kueuealpha.CapacityProviderCapacitySynchronized,
				Status:  metav1.ConditionTrue,
				Reason:  kueuealpha.CapacityProviderReasonSynchronized,
				Message: "Capacity synchronized successfully",
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		rootCohort = utiltestingapi.MakeCohort("overlap-root").Obj()
		behavioral.MustCreate(ctx, k8sClient, rootCohort)

		childCohort = utiltestingapi.MakeCohort("overlap-child").Parent("overlap-root").Obj()
		behavioral.MustCreate(ctx, k8sClient, childCohort)

		cq = utiltestingapi.MakeClusterQueue("overlap-cq").
			Cohort("overlap-child").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "50").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		ancestorDQO = utiltestingalpha.MakeDynamicQuotaOrchestrator("ancestor-dqo").
			DiscoveryProvider("overlap-cp", nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "overlap-root").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, ancestorDQO)

		childDQO = utiltestingalpha.MakeDynamicQuotaOrchestrator("child-dqo").
			DiscoveryProvider("overlap-cp", nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "overlap-child").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, childDQO)

		childDQOKey := types.NamespacedName{Name: childDQO.Name}
		latestChildDQO := &kueuealpha.DynamicQuotaOrchestrator{}

		ginkgo.By("Verifying child DQO is deactivated due to ancestor conflict", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, childDQOKey, latestChildDQO)).Should(gomega.Succeed())
				g.Expect(latestChildDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(
					kueuealpha.DynamicQuotaOrchestratorDistributed,
					kueuealpha.DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator,
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Deleting ancestor DQO and verifying child DQO becomes active", func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ancestorDQO, true)
			ancestorDQO = nil

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, childDQOKey, latestChildDQO)).Should(gomega.Succeed())
				g.Expect(latestChildDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorDistributed,
					kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should soft-validate DQOs targeting the same subtree root and assign deterministic owner", func() {
		cp := utiltestingalpha.MakeCapacityProvider("identical-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:    kueuealpha.CapacityProviderCapacitySynchronized,
				Status:  metav1.ConditionTrue,
				Reason:  kueuealpha.CapacityProviderReasonSynchronized,
				Message: "Capacity synchronized successfully",
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		rootCohort = utiltestingapi.MakeCohort("identical-root").Obj()
		behavioral.MustCreate(ctx, k8sClient, rootCohort)

		cq = utiltestingapi.MakeClusterQueue("identical-cq").
			Cohort("identical-root").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "50").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)

		ancestorDQO = utiltestingalpha.MakeDynamicQuotaOrchestrator("older-dqo").
			DiscoveryProvider("identical-cp", nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "identical-root").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, ancestorDQO)

		olderDQOKey := types.NamespacedName{Name: ancestorDQO.Name}
		latestOlderDQO := &kueuealpha.DynamicQuotaOrchestrator{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(k8sClient.Get(ctx, olderDQOKey, latestOlderDQO)).Should(gomega.Succeed())
			g.Expect(latestOlderDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
				kueuealpha.DynamicQuotaOrchestratorDistributed,
				kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// Ensure newer-dqo gets a strictly later CreationTimestamp.
		time.Sleep(1 * time.Second)

		childDQO = utiltestingalpha.MakeDynamicQuotaOrchestrator("newer-dqo").
			DiscoveryProvider("identical-cp", nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "identical-root").
			Obj()
		behavioral.MustCreate(ctx, k8sClient, childDQO)

		newerDQOKey := types.NamespacedName{Name: childDQO.Name}
		latestNewerDQO := &kueuealpha.DynamicQuotaOrchestrator{}

		ginkgo.By("Verifying newer DQO is deactivated due to identical root conflict", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, newerDQOKey, latestNewerDQO)).Should(gomega.Succeed())
				g.Expect(latestNewerDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(
					kueuealpha.DynamicQuotaOrchestratorDistributed,
					kueuealpha.DynamicQuotaOrchestratorReasonConflictingDynamicQuotaOrchestrator,
				))

				g.Expect(k8sClient.Get(ctx, olderDQOKey, latestOlderDQO)).Should(gomega.Succeed())
				g.Expect(latestOlderDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorDistributed,
					kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Deleting older DQO and verifying newer DQO becomes active", func() {
			behavioral.ExpectObjectToBeDeleted(ctx, k8sClient, ancestorDQO, true)
			ancestorDQO = nil

			gomega.Eventually(func(g gomega.Gomega) {
				g.Expect(k8sClient.Get(ctx, newerDQOKey, latestNewerDQO)).Should(gomega.Succeed())
				g.Expect(latestNewerDQO.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorDistributed,
					kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should take over leftover ClusterQueue ownership when the managing DQO becomes inactive", func() {
		cpA := utiltestingalpha.MakeCapacityProvider("leftover-cp-a").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:    kueuealpha.CapacityProviderCapacitySynchronized,
				Status:  metav1.ConditionTrue,
				Reason:  kueuealpha.CapacityProviderReasonSynchronized,
				Message: "Capacity synchronized successfully",
			}).
			Obj()
		cpB := utiltestingalpha.MakeCapacityProvider("leftover-cp-b").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "200").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:    kueuealpha.CapacityProviderCapacitySynchronized,
				Status:  metav1.ConditionTrue,
				Reason:  kueuealpha.CapacityProviderReasonSynchronized,
				Message: "Capacity synchronized successfully",
			}).
			Obj()
		cps = append(cps, cpA, cpB)
		createCapacityProvider(ctx, k8sClient, cpA)
		createCapacityProvider(ctx, k8sClient, cpB)

		rootCohort = utiltestingapi.MakeCohort("leftover-root").Obj()
		behavioral.MustCreate(ctx, k8sClient, rootCohort)
		cq1 = utiltestingapi.MakeClusterQueue("leftover-cq-x").
			Cohort(kueue.CohortReference(rootCohort.Name)).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq1)
		cq2 = utiltestingapi.MakeClusterQueue("leftover-cq-y").
			Cohort(kueue.CohortReference(rootCohort.Name)).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq2)

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("leftover-a").
			DiscoveryProvider(cpA.Name, nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, rootCohort.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)

		cqXKey := types.NamespacedName{Name: cq1.Name}
		cqYKey := types.NamespacedName{Name: cq2.Name}
		dqoAKey := types.NamespacedName{Name: dqo.Name}
		wantQuotaA := utiltestingapi.ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "100").Obj(),
		)
		wantInitialQuota := utiltestingapi.ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "50").Obj(),
		)
		wantQuotaB := utiltestingapi.ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "200").Obj(),
		)

		gomega.Eventually(func(g gomega.Gomega) {
			expectClusterQueueOwnedBy(g, cqXKey, dqo.Name, wantInitialQuota)
			expectClusterQueueOwnedBy(g, cqYKey, dqo.Name, wantInitialQuota)
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		// A cycle keeps the previous owner's coverage inconclusive until A becomes inactive.
		childCohort = utiltestingapi.MakeCohort("leftover-cycle-a").Parent("leftover-cycle-b").Obj()
		grandchildCohort = utiltestingapi.MakeCohort("leftover-cycle-b").Parent("leftover-cycle-a").Obj()
		behavioral.MustCreate(ctx, k8sClient, childCohort)
		behavioral.MustCreate(ctx, k8sClient, grandchildCohort)
		ginkgo.By("Moving X to a cyclic Cohort hierarchy and leaving its orchestratorRef", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var latest kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, cqXKey, &latest)).Should(gomega.Succeed())
				latest.Spec.CohortName = kueue.CohortReference(childCohort.Name)
				g.Expect(k8sClient.Update(ctx, &latest)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				expectClusterQueueOwnedBy(g, cqYKey, dqo.Name, wantQuotaA)
				expectClusterQueueOwnedBy(g, cqXKey, dqo.Name, wantInitialQuota)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		childDQO = utiltestingalpha.MakeDynamicQuotaOrchestrator("leftover-b").
			DiscoveryProvider(cpB.Name, nil).
			SubtreeRoot(kueuealpha.ClusterQueueSubtreeRootRefKind, cq1.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, childDQO)
		dqoBKey := types.NamespacedName{Name: childDQO.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			latestB := &kueuealpha.DynamicQuotaOrchestrator{}
			g.Expect(k8sClient.Get(ctx, dqoBKey, latestB)).Should(gomega.Succeed())
			g.Expect(latestB.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(
				kueuealpha.DynamicQuotaOrchestratorDistributed,
				kueuealpha.DynamicQuotaOrchestratorReasonEffectiveQuotasConflict,
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Marking A's provider unsynchronized so B can take X", func() {
			setCapacityProviderSyncCondition(ctx, k8sClient, cpA, metav1.ConditionFalse, kueuealpha.CapacityProviderReasonSourceUnavailable, "Backend source is unreachable")
			gomega.Eventually(func(g gomega.Gomega) {
				latestA := &kueuealpha.DynamicQuotaOrchestrator{}
				g.Expect(k8sClient.Get(ctx, dqoAKey, latestA)).Should(gomega.Succeed())
				g.Expect(latestA.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(
					kueuealpha.DynamicQuotaOrchestratorDistributed,
					kueuealpha.DynamicQuotaOrchestratorReasonEffectiveCapacityNotComputed,
				))
				latestB := &kueuealpha.DynamicQuotaOrchestrator{}
				g.Expect(k8sClient.Get(ctx, dqoBKey, latestB)).Should(gomega.Succeed())
				g.Expect(latestB.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorDistributed,
					kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
				))
				expectClusterQueueOwnedBy(g, cqXKey, childDQO.Name, wantQuotaB)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("Restoring A's provider; A keeps Y and B keeps X", func() {
			setCapacityProviderSyncCondition(ctx, k8sClient, cpA, metav1.ConditionTrue, kueuealpha.CapacityProviderReasonSynchronized, "Capacity synchronized successfully")
			gomega.Eventually(func(g gomega.Gomega) {
				latestA := &kueuealpha.DynamicQuotaOrchestrator{}
				g.Expect(k8sClient.Get(ctx, dqoAKey, latestA)).Should(gomega.Succeed())
				g.Expect(latestA.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorDistributed,
					kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
				))
				expectClusterQueueOwnedBy(g, cqYKey, dqo.Name, wantQuotaA)
				expectClusterQueueOwnedBy(g, cqXKey, childDQO.Name, wantQuotaB)
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})

	ginkgo.It("Should distribute to a ClusterQueue once an external controller releases its effective quota", func() {
		cp := utiltestingalpha.MakeCapacityProvider("external-release-cp").
			ControllerName("example.com/test-provider").
			OrchestratedFlavors("f1").
			Capacity(
				utiltestingalpha.MakeNormalizedCapacity().
					Flavors(
						utiltestingalpha.MakeNormalizedCapacityFlavor("f1").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			).
			Condition(metav1.Condition{
				Type:    kueuealpha.CapacityProviderCapacitySynchronized,
				Status:  metav1.ConditionTrue,
				Reason:  kueuealpha.CapacityProviderReasonSynchronized,
				Message: "Capacity synchronized successfully",
			}).
			Obj()
		cps = append(cps, cp)
		createCapacityProvider(ctx, k8sClient, cp)

		rootCohort = utiltestingapi.MakeCohort("external-release-root").Obj()
		behavioral.MustCreate(ctx, k8sClient, rootCohort)
		cq = utiltestingapi.MakeClusterQueue("external-release-cq").
			Cohort(kueue.CohortReference(rootCohort.Name)).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj(),
			).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, cq)
		cqKey := types.NamespacedName{Name: cq.Name}

		ginkgo.By("Setting an effective quota owned by an external controller", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var latest kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, cqKey, &latest)).Should(gomega.Succeed())
				latest.Status.EffectiveQuotas = utiltestingapi.MakeEffectiveQuotaStatus().
					APIGroup("example.com").
					Kind("QuotaSyncer").
					Name("external").
					ResourceGroups(utiltestingapi.ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "10").Obj(),
					)).
					ExpirationTime(time.Now().Add(time.Hour)).
					Obj()
				g.Expect(k8sClient.Status().Update(ctx, &latest)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				var latest kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, cqKey, &latest)).Should(gomega.Succeed())
				g.Expect(latest.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueue.EffectiveQuotaActive,
					kueue.EffectiveQuotaActiveReasonIssued,
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		dqo = utiltestingalpha.MakeDynamicQuotaOrchestrator("external-release-dqo").
			DiscoveryProvider(cp.Name, nil).
			SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, rootCohort.Name).
			Obj()
		behavioral.MustCreate(ctx, k8sClient, dqo)
		dqoKey := types.NamespacedName{Name: dqo.Name}
		gomega.Eventually(func(g gomega.Gomega) {
			latest := &kueuealpha.DynamicQuotaOrchestrator{}
			g.Expect(k8sClient.Get(ctx, dqoKey, latest)).Should(gomega.Succeed())
			g.Expect(latest.Status.Conditions).Should(utiltesting.HaveConditionStatusFalseAndReason(
				kueuealpha.DynamicQuotaOrchestratorDistributed,
				kueuealpha.DynamicQuotaOrchestratorReasonEffectiveQuotasConflict,
			))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())

		ginkgo.By("Clearing the external effective quota", func() {
			gomega.Eventually(func(g gomega.Gomega) {
				var latest kueue.ClusterQueue
				g.Expect(k8sClient.Get(ctx, cqKey, &latest)).Should(gomega.Succeed())
				latest.Status.EffectiveQuotas = nil
				g.Expect(k8sClient.Status().Update(ctx, &latest)).Should(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Eventually(func(g gomega.Gomega) {
				latest := &kueuealpha.DynamicQuotaOrchestrator{}
				g.Expect(k8sClient.Get(ctx, dqoKey, latest)).Should(gomega.Succeed())
				g.Expect(latest.Status.Conditions).Should(utiltesting.HaveConditionStatusTrueAndReason(
					kueuealpha.DynamicQuotaOrchestratorDistributed,
					kueuealpha.DynamicQuotaOrchestratorReasonQuotasDistributed,
				))
				expectClusterQueueOwnedBy(g, cqKey, dqo.Name, utiltestingapi.ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("f1").Resource(corev1.ResourceCPU, "100").Obj(),
				))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})
	})
})

func createCapacityProvider(
	ctx context.Context,
	k8sClient client.Client,
	cp *kueuealpha.CapacityProvider,
) {
	ginkgo.GinkgoHelper()
	status := cp.Status.DeepCopy()
	behavioral.MustCreate(ctx, k8sClient, cp)
	if status.Capacity != nil || len(status.Conditions) > 0 {
		for i := range status.Conditions {
			if status.Conditions[i].LastTransitionTime.IsZero() {
				status.Conditions[i].LastTransitionTime = metav1.Now()
			}
			// The initial condition was constructed before the API server
			// assigned the first generation to the provider.
			if status.Conditions[i].ObservedGeneration == 0 {
				status.Conditions[i].ObservedGeneration = cp.Generation
			}
		}
		cp.Status = *status
		gomega.Expect(k8sClient.Status().Update(ctx, cp)).Should(gomega.Succeed())
	}
}

func setCapacityProviderCapacity(
	ctx context.Context,
	k8sClient client.Client,
	cp *kueuealpha.CapacityProvider,
	capacity *kueuealpha.CapacityProviderNormalizedCapacity,
) {
	ginkgo.GinkgoHelper()
	var latestCp kueuealpha.CapacityProvider
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cp), &latestCp)).Should(gomega.Succeed())
		latestCp.Status.Capacity = capacity
		apimeta.SetStatusCondition(&latestCp.Status.Conditions, metav1.Condition{
			Type:               kueuealpha.CapacityProviderCapacitySynchronized,
			Status:             metav1.ConditionTrue,
			Reason:             kueuealpha.CapacityProviderReasonSynchronized,
			Message:            "Capacity synchronized successfully",
			ObservedGeneration: latestCp.Generation,
		})
		g.Expect(k8sClient.Status().Update(ctx, &latestCp)).Should(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("Failed to update CapacityProvider status", &latestCp))
}

func setCapacityProviderSyncCondition(
	ctx context.Context,
	k8sClient client.Client,
	cp *kueuealpha.CapacityProvider,
	status metav1.ConditionStatus,
	reason, message string,
) {
	ginkgo.GinkgoHelper()
	var latestCp kueuealpha.CapacityProvider
	gomega.Eventually(func(g gomega.Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cp), &latestCp)).Should(gomega.Succeed())
		apimeta.SetStatusCondition(&latestCp.Status.Conditions, metav1.Condition{
			Type:               kueuealpha.CapacityProviderCapacitySynchronized,
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: latestCp.Generation,
		})
		g.Expect(k8sClient.Status().Update(ctx, &latestCp)).Should(gomega.Succeed())
	}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed(), behavioral.AssertMsg("Failed to update CapacityProvider condition", &latestCp))
}

func expectClusterQueueEffectiveResourceGroups(
	g gomega.Gomega,
	key types.NamespacedName,
	want ...kueue.ResourceGroup,
) {
	ginkgo.GinkgoHelper()
	var cq kueue.ClusterQueue
	g.Expect(k8sClient.Get(ctx, key, &cq)).Should(gomega.Succeed())
	g.Expect(cq.Status.EffectiveQuotas).ShouldNot(gomega.BeNil())
	g.Expect(cmp.Diff(want, cq.Status.EffectiveQuotas.ResourceGroups, cmpopts.EquateEmpty())).Should(gomega.BeEmpty())
}

func expectCohortEffectiveResourceGroups(
	g gomega.Gomega,
	key types.NamespacedName,
	want ...kueue.ResourceGroup,
) {
	ginkgo.GinkgoHelper()
	var cohort kueue.Cohort
	g.Expect(k8sClient.Get(ctx, key, &cohort)).Should(gomega.Succeed())
	g.Expect(cohort.Status.EffectiveQuotas).ShouldNot(gomega.BeNil())
	g.Expect(cmp.Diff(want, cohort.Status.EffectiveQuotas.ResourceGroups, cmpopts.EquateEmpty())).Should(gomega.BeEmpty())
}

func expectClusterQueueOwnedBy(
	g gomega.Gomega,
	key types.NamespacedName,
	owner string,
	want ...kueue.ResourceGroup,
) {
	ginkgo.GinkgoHelper()
	var cq kueue.ClusterQueue
	g.Expect(k8sClient.Get(ctx, key, &cq)).Should(gomega.Succeed())
	g.Expect(cq.Status.EffectiveQuotas).ShouldNot(gomega.BeNil())
	g.Expect(cq.Status.EffectiveQuotas.OrchestratorRef).Should(gomega.Equal(kueue.EffectiveQuotaStatusOrchestratorRef{
		APIGroup: "kueue.x-k8s.io",
		Kind:     "DynamicQuotaOrchestrator",
		Name:     owner,
	}))
	g.Expect(cmp.Diff(want, cq.Status.EffectiveQuotas.ResourceGroups, cmpopts.EquateEmpty())).Should(gomega.BeEmpty())
}
