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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func TestDynamicQuotaOrchestratorEffectiveQuotaUpdateOrder(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.DynamicQuotaOrchestration, true)
	now := time.Now().Truncate(time.Second)

	// The provider reports 100 CPUs, 100 units of memory, and 100 GPUs.
	provider := utiltestingalpha.MakeCapacityProvider("cp").
		OrchestratedFlavors("default").
		Condition(metav1.Condition{
			Type:   kueuealpha.CapacityProviderCapacitySynchronized,
			Status: metav1.ConditionTrue,
			Reason: kueuealpha.CapacityProviderReasonSynchronized,
		}).
		Capacity(utiltestingalpha.MakeNormalizedCapacity().Flavors(
			utiltestingalpha.MakeNormalizedCapacityFlavor("default").
				Resource(corev1.ResourceCPU, "100").
				Resource(corev1.ResourceMemory, "100").
				Resource("example.com/gpu", "100").
				Obj(),
		).Obj()).
		Obj()
	dqo := utiltestingalpha.MakeDynamicQuotaOrchestrator("dqo").
		DiscoveryProvider("cp", nil).
		SubtreeRoot(kueuealpha.CohortSubtreeRootRefKind, "root")
	// The root Cohort has no quota, so the DQO does not update its status.
	root := utiltestingapi.MakeCohort("root").
		EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().Obj())

	// A ClusterQueue with one share gets 25 CPUs, and one with three shares gets 75.
	oneShare := utiltestingapi.MakeClusterQueue("").Cohort("root").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj())
	threeShares := utiltestingapi.MakeClusterQueue("").Cohort("root").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj())
	// cpuHeavy gets 75 CPUs and 25 units of memory, and memoryHeavy gets the rest.
	cpuHeavy := utiltestingapi.MakeClusterQueue("").Cohort("root").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
			Resource(corev1.ResourceCPU, "300").
			Resource(corev1.ResourceMemory, "100").
			Obj())
	memoryHeavy := utiltestingapi.MakeClusterQueue("").Cohort("root").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
			Resource(corev1.ResourceCPU, "100").
			Resource(corev1.ResourceMemory, "300").
			Obj())

	cpu25 := utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "25").Obj()))
	cpu75 := utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "75").Obj()))
	cpu100 := utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "100").Obj()))
	memory100 := utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "100").Obj()))
	memory150 := utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "150").Obj()))
	cpu25Memory75 := utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
		Resource(corev1.ResourceCPU, "25").
		Resource(corev1.ResourceMemory, "75").Obj()))
	cpu75Memory25 := utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
		Resource(corev1.ResourceCPU, "75").
		Resource(corev1.ResourceMemory, "25").Obj()))
	cpu75Memory75 := utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
		Resource(corev1.ResourceCPU, "75").
		Resource(corev1.ResourceMemory, "75").Obj()))
	cpu50Memory50 := utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
		Resource(corev1.ResourceCPU, "50").
		Resource(corev1.ResourceMemory, "50").Obj()))

	type statusUpdate struct {
		Kind            string
		Name            string
		EffectiveQuotas *kueue.EffectiveQuotaStatus
	}

	cases := map[string]struct {
		cohorts       []*kueue.Cohort
		clusterQueues []*kueue.ClusterQueue
		// statusUpdateErrs maps an object name to the error returned when updating its status.
		statusUpdateErrs map[string]error
		wantErr          error
		// wantStatusUpdates lists the ClusterQueue and Cohort status updates that
		// the DQO attempts, in order. It includes the updates that fail.
		wantStatusUpdates []statusUpdate
	}{
		"unchanged quotas are not updated": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				oneShare.Clone().Name("cq-a").EffectiveQuotaStatus(cpu25.Clone().Obj()).Obj(),
				threeShares.Clone().Name("cq-b").EffectiveQuotaStatus(cpu75.Clone().Obj()).Obj(),
			},
		},
		"a ClusterQueue that gains quota is updated before the ClusterQueue that gives it up": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				oneShare.Clone().Name("cq-a").EffectiveQuotaStatus(cpu75.Clone().Obj()).Obj(),
				threeShares.Clone().Name("cq-b").EffectiveQuotaStatus(cpu25.Clone().Obj()).Obj(),
			},
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: cpu75.Clone().Obj()},
				{Kind: "ClusterQueue", Name: "cq-a", EffectiveQuotas: cpu25.Clone().Obj()},
			},
		},
		"a Cohort that gains quota is updated before the ClusterQueue that gives it up": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj()).
					EffectiveQuotaStatus(cpu25.Clone().Obj()).
					Obj(),
			},
			clusterQueues: []*kueue.ClusterQueue{
				oneShare.Clone().Name("cq-a").EffectiveQuotaStatus(cpu75.Clone().Obj()).Obj(),
			},
			wantStatusUpdates: []statusUpdate{
				{Kind: "Cohort", Name: "root", EffectiveQuotas: cpu75.Clone().Obj()},
				{Kind: "ClusterQueue", Name: "cq-a", EffectiveQuotas: cpu25.Clone().Obj()},
			},
		},
		"increases-only runs before mixed, which runs before decreases-only": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource("example.com/gpu", "1").Obj()).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource("example.com/gpu", "75").Obj())).Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").
						Resource("example.com/gpu", "3").
						Obj()).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "75").
						Resource("example.com/gpu", "25").Obj())).Obj()).
					Obj(),
				threeShares.Clone().Name("cq-c").EffectiveQuotaStatus(cpu25.Clone().Obj()).Obj(),
			},
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-c", EffectiveQuotas: cpu75.Clone().Obj()},
				{
					Kind: "ClusterQueue",
					Name: "cq-b",
					EffectiveQuotas: utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "25").
						Resource("example.com/gpu", "75").Obj())).Obj(),
				},
				{
					Kind: "ClusterQueue",
					Name: "cq-a",
					EffectiveQuotas: utiltestingapi.MakeEffectiveQuotaStatus().
						ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource("example.com/gpu", "25").Obj())).
						Obj(),
				},
			},
		},
		"a cyclic exchange updates each mixed ClusterQueue once to its final quota": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "300").
						Resource(corev1.ResourceMemory, "100", "", "50").
						Obj()).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "25").
						Resource(corev1.ResourceMemory, "75", "", "50").Obj())).Obj()).
					Obj(),
				memoryHeavy.Clone().Name("cq-b").EffectiveQuotaStatus(cpu75Memory25.Clone().Obj()).Obj(),
			},
			wantStatusUpdates: []statusUpdate{
				{
					Kind: "ClusterQueue",
					Name: "cq-a",
					EffectiveQuotas: utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "75").
						Resource(corev1.ResourceMemory, "25", "", "25").Obj())).Obj(),
				},
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: cpu25Memory75.Clone().Obj()},
			},
		},
		"a decrease that no target compensates for is written together with the increase": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").
						Resource(corev1.ResourceMemory, "1").
						Obj()).
					EffectiveQuotaStatus(cpu25Memory75.Clone().Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").
						Resource(corev1.ResourceMemory, "1").
						Obj()).
					EffectiveQuotaStatus(cpu25Memory75.Clone().Obj()).
					Obj(),
			},
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-a", EffectiveQuotas: cpu50Memory50.Clone().Obj()},
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: cpu50Memory50.Clone().Obj()},
			},
		},
		"a failed increase defers the decreases of the same flavor and resource": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				oneShare.Clone().Name("cq-a").EffectiveQuotaStatus(cpu75.Clone().Obj()).Obj(),
				threeShares.Clone().Name("cq-b").EffectiveQuotaStatus(cpu25.Clone().Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("cq-c").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "1").Obj()).
					EffectiveQuotaStatus(memory150.Clone().Obj()).
					Obj(),
			},
			statusUpdateErrs: map[string]error{"cq-b": errInjectedStatusUpdate},
			wantErr:          errInjectedStatusUpdate,
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: cpu75.Clone().Obj()},
				{Kind: "ClusterQueue", Name: "cq-c", EffectiveQuotas: memory100.Clone().Obj()},
			},
		},
		"a failed increase keeps only the failed flavor and resource on a donor": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1").
						Resource(corev1.ResourceMemory, "1").
						Obj()).
					EffectiveQuotaStatus(cpu75Memory75.Clone().Obj()).
					Obj(),
				threeShares.Clone().Name("cq-b").EffectiveQuotaStatus(cpu25.Clone().Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("cq-c").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "3").Obj()).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "25").Obj())).Obj()).
					Obj(),
			},
			statusUpdateErrs: map[string]error{"cq-b": errInjectedStatusUpdate},
			wantErr:          errInjectedStatusUpdate,
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: cpu75.Clone().Obj()},
				{
					Kind: "ClusterQueue",
					Name: "cq-c",
					EffectiveQuotas: utiltestingapi.MakeEffectiveQuotaStatus().
						ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "75").Obj())).
						Obj(),
				},
				{Kind: "ClusterQueue", Name: "cq-a", EffectiveQuotas: cpu75Memory25.Clone().Obj()},
			},
		},
		"a failed increase defers removing a resource no longer in spec.resourceGroups": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					EffectiveQuotaStatus(cpu75.Clone().Obj()).
					Obj(),
				threeShares.Clone().Name("cq-b").EffectiveQuotaStatus(cpu25.Clone().Obj()).Obj(),
			},
			statusUpdateErrs: map[string]error{"cq-b": errInjectedStatusUpdate},
			wantErr:          errInjectedStatusUpdate,
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: cpu100.Clone().Obj()},
			},
		},
		"a ClusterQueue that removes a resource while gaining another runs after pure increases": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				oneShare.Clone().Name("cq-a").EffectiveQuotaStatus(cpu25Memory75.Clone().Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "1").Obj()).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "25").Obj())).Obj()).
					Obj(),
			},
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: memory100.Clone().Obj()},
				{Kind: "ClusterQueue", Name: "cq-a", EffectiveQuotas: cpu100.Clone().Obj()},
			},
		},
		"a failed increase keeps only the failed quota and lendingLimit on a mixed ClusterQueue": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "1", "", "50").
						Resource(corev1.ResourceMemory, "3").
						Obj()).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "75", "", "50").
						Resource(corev1.ResourceMemory, "25").Obj())).Obj()).
					Obj(),
				threeShares.Clone().Name("cq-b").EffectiveQuotaStatus(cpu25.Clone().Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("cq-c").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "1").Obj()).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "75").Obj())).Obj()).
					Obj(),
			},
			statusUpdateErrs: map[string]error{"cq-b": errInjectedStatusUpdate},
			wantErr:          errInjectedStatusUpdate,
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: cpu75.Clone().Obj()},
				{
					Kind: "ClusterQueue",
					Name: "cq-a",
					EffectiveQuotas: utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "75", "", "50").
						Resource(corev1.ResourceMemory, "75").Obj())).Obj(),
				},
				{
					Kind: "ClusterQueue",
					Name: "cq-c",
					EffectiveQuotas: utiltestingapi.MakeEffectiveQuotaStatus().
						ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "25").Obj())).
						Obj(),
				},
			},
		},
		"a failed increase skips a mixed ClusterQueue that removed the failed resource and propagates its increases": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "3").Obj()).
					EffectiveQuotaStatus(cpu75Memory25.Clone().Obj()).
					Obj(),
				oneShare.Clone().Name("cq-b").EffectiveQuotaStatus(cpu25.Clone().Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("cq-c").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "1").Obj()).
					EffectiveQuotaStatus(utiltestingapi.MakeEffectiveQuotaStatus().ResourceGroups(utiltestingapi.ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "75").Obj())).Obj()).
					Obj(),
			},
			statusUpdateErrs: map[string]error{"cq-b": errInjectedStatusUpdate},
			wantErr:          errInjectedStatusUpdate,
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: cpu100.Clone().Obj()},
			},
		},
		"a failed mixed ClusterQueue keeps its failed increase on a later mixed ClusterQueue": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				cpuHeavy.Clone().Name("cq-a").EffectiveQuotaStatus(cpu25Memory75.Clone().Obj()).Obj(),
				memoryHeavy.Clone().Name("cq-b").EffectiveQuotaStatus(cpu75Memory25.Clone().Obj()).Obj(),
			},
			statusUpdateErrs: map[string]error{"cq-a": errInjectedStatusUpdate},
			wantErr:          errInjectedStatusUpdate,
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-a", EffectiveQuotas: cpu75Memory25.Clone().Obj()},
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: cpu75Memory75.Clone().Obj()},
			},
		},
		"expired effective quotas are compared through spec.resourceGroups": {
			cohorts: []*kueue.Cohort{root.Clone().Obj()},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "150").Obj()).
					EffectiveQuotaStatus(cpu75.Clone().ExpirationTime(now.Add(-time.Minute)).Obj()).
					Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "status.effectiveQuotas.expirationTime has passed").
					Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").Cohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceMemory, "50").Obj()).
					EffectiveQuotaStatus(memory150.Clone().ExpirationTime(now.Add(-time.Minute)).Obj()).
					Condition(kueue.EffectiveQuotaActive, metav1.ConditionFalse, kueue.EffectiveQuotaActiveReasonExpired, "status.effectiveQuotas.expirationTime has passed").
					Obj(),
			},
			// The scheduler uses 150 CPUs for cq-a and 50 units of memory for cq-b,
			// so cq-b gains quota and cq-a gives it up.
			wantStatusUpdates: []statusUpdate{
				{Kind: "ClusterQueue", Name: "cq-b", EffectiveQuotas: memory100.Clone().Obj()},
				{Kind: "ClusterQueue", Name: "cq-a", EffectiveQuotas: cpu100.Clone().Obj()},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			objs := []client.Object{dqo.Clone().Obj(), provider}
			for _, cohort := range tc.cohorts {
				objs = append(objs, cohort)
			}
			for _, clusterQueue := range tc.clusterQueues {
				objs = append(objs, clusterQueue)
			}
			var gotStatusUpdates []statusUpdate
			cl := utiltesting.NewClientBuilder().
				WithObjects(objs...).
				WithStatusSubresource(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						switch o := obj.(type) {
						case *kueue.ClusterQueue:
							gotStatusUpdates = append(gotStatusUpdates, statusUpdate{Kind: "ClusterQueue", Name: o.Name, EffectiveQuotas: o.Status.EffectiveQuotas.DeepCopy()})
						case *kueue.Cohort:
							gotStatusUpdates = append(gotStatusUpdates, statusUpdate{Kind: "Cohort", Name: o.Name, EffectiveQuotas: o.Status.EffectiveQuotas.DeepCopy()})
						}
						if err, ok := tc.statusUpdateErrs[obj.GetName()]; ok {
							return err
						}
						return c.SubResource(subResource).Update(ctx, obj, opts...)
					},
				}).
				Build()
			r := NewReconciler(cl)
			ctx, _ := utiltesting.ContextWithLog(t)

			_, err := r.Reconcile(ctx, reconcile.Request{Name: dqo.Name})
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected reconcile error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantStatusUpdates, gotStatusUpdates, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected status updates (-want,+got):\n%s", diff)
			}
		})
	}
}
