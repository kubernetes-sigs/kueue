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

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/hierarchy"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/queue"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestCacheClusterQueueOperations(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	initialClusterQueues := []kueue.ClusterQueue{
		*utiltestingapi.MakeClusterQueue("a").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "10", "10").Obj()).
			Cohort("one").
			NamespaceSelector(nil).
			Obj(),
		*utiltestingapi.MakeClusterQueue("b").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "15").Obj()).
			Cohort("one").
			NamespaceSelector(nil).
			Obj(),
		*utiltestingapi.MakeClusterQueue("c").
			Cohort("two").
			NamespaceSelector(nil).
			Obj(),
		*utiltestingapi.MakeClusterQueue("d").
			NamespaceSelector(nil).
			Obj(),
		*utiltestingapi.MakeClusterQueue("e").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("nonexistent-flavor").
					Resource(corev1.ResourceCPU, "15").Obj()).
			Cohort("two").
			NamespaceSelector(nil).
			Obj(),
		*utiltestingapi.MakeClusterQueue("f").
			Cohort("two").
			NamespaceSelector(nil).
			FlavorFungibility(kueue.FlavorFungibility{
				WhenCanBorrow: kueue.TryNextFlavor,
			}).
			Obj(),
	}
	setup := func(ctx context.Context, cache *Cache) error {
		log := ctrl.LoggerFrom(ctx)
		cache.AddOrUpdateResourceFlavor(log,
			utiltestingapi.MakeResourceFlavor("default").
				NodeLabel("cpuType", "default").
				Obj())
		for _, c := range initialClusterQueues {
			if err := cache.AddClusterQueue(ctx, &c); err != nil {
				return fmt.Errorf("failed adding ClusterQueue: %w", err)
			}
		}
		return nil
	}
	cases := map[string]struct {
		operation         func(ctx context.Context, cache *Cache) error
		clientObjects     []client.Object
		wantClusterQueues map[kueue.ClusterQueueReference]*clusterQueue
		wantCohorts       map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]
	}{
		"add": {
			operation: func(ctx context.Context, cache *Cache) error {
				return setup(ctx, cache)
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"a": {
					Name:                          "a",
					AllocatableResourceGeneration: 2,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"b": {
					Name:                          "b",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"c": {
					Name:                          "c",
					AllocatableResourceGeneration: 3,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"d": {
					Name:                          "d",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"e": {
					Name:                          "e",
					AllocatableResourceGeneration: 2,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        pending,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"f": {
					Name:                          "f",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Nothing(),
					Status:                        active,
					Preemption:                    defaultPreemption,
					FlavorFungibility: kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.TryNextFlavor,
						WhenCanPreempt: kueue.TryNextFlavor,
					},
					FairWeight: defaultWeight,
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{
				"one": sets.New[kueue.ClusterQueueReference]("a", "b"),
				"two": sets.New[kueue.ClusterQueueReference]("c", "e", "f"),
			},
		},
		"add ClusterQueue with preemption policies": {
			operation: func(ctx context.Context, cache *Cache) error {
				cq := utiltestingapi.MakeClusterQueue("foo").Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).Obj()
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					return fmt.Errorf("failed to add ClusterQueue: %w", err)
				}
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"foo": {
					Name:                          "foo",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Everything(),
					Status:                        active,
					FlavorFungibility:             defaultFlavorFungibility,
					Preemption: kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					},
					FairWeight: defaultWeight,
				},
			},
		},
		"add ClusterQueue with fair sharing weight": {
			operation: func(ctx context.Context, cache *Cache) error {
				cq := utiltestingapi.MakeClusterQueue("foo").FairWeight(resource.MustParse("2")).Obj()
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					return fmt.Errorf("failed to add ClusterQueue: %w", err)
				}
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"foo": {
					Name:                          "foo",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Everything(),
					Status:                        active,
					FlavorFungibility:             defaultFlavorFungibility,
					Preemption:                    defaultPreemption,
					FairWeight:                    2.0,
				},
			},
		},
		"add flavors after queue capacities": {
			operation: func(ctx context.Context, cache *Cache) error {
				log := ctrl.LoggerFrom(ctx)
				for _, c := range initialClusterQueues {
					if err := cache.AddClusterQueue(ctx, &c); err != nil {
						return fmt.Errorf("failed adding ClusterQueue: %w", err)
					}
				}
				cache.AddOrUpdateResourceFlavor(log,
					utiltestingapi.MakeResourceFlavor("default").
						NodeLabel("cpuType", "default").
						Obj())
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"a": {
					Name:                          "a",
					AllocatableResourceGeneration: 2,
					FlavorFungibility:             defaultFlavorFungibility,
					NamespaceSelector:             labels.Nothing(),
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"b": {
					Name:                          "b",
					AllocatableResourceGeneration: 1,
					FlavorFungibility:             defaultFlavorFungibility,
					NamespaceSelector:             labels.Nothing(),
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"c": {
					Name:                          "c",
					AllocatableResourceGeneration: 3,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"d": {
					Name:                          "d",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"e": {
					Name:                          "e",
					AllocatableResourceGeneration: 2,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        pending,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"f": {
					Name:                          "f",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Nothing(),
					Status:                        active,
					Preemption:                    defaultPreemption,
					FlavorFungibility: kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.TryNextFlavor,
						WhenCanPreempt: kueue.TryNextFlavor,
					},
					FairWeight: defaultWeight,
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{
				"one": sets.New[kueue.ClusterQueueReference]("a", "b"),
				"two": sets.New[kueue.ClusterQueueReference]("c", "e", "f"),
			},
		},
		"update": {
			operation: func(ctx context.Context, cache *Cache) error {
				log := ctrl.LoggerFrom(ctx)
				err := setup(ctx, cache)
				if err != nil {
					return err
				}
				clusterQueues := []kueue.ClusterQueue{
					*utiltestingapi.MakeClusterQueue("a").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "5", "5").Obj()).
						Cohort("two").
						NamespaceSelector(nil).
						Obj(),
					*utiltestingapi.MakeClusterQueue("b").Cohort("one").Obj(), // remove the only resource group and set a namespace selector.
					*utiltestingapi.MakeClusterQueue("e").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas("default").
								Resource(corev1.ResourceCPU, "5", "5", "4").
								Obj()).
						Cohort("two").
						NamespaceSelector(nil).
						Obj(),
				}
				for _, c := range clusterQueues {
					if err := cache.UpdateClusterQueue(log, &c); err != nil {
						return fmt.Errorf("failed updating ClusterQueue: %w", err)
					}
				}
				cache.AddOrUpdateResourceFlavor(log,
					utiltestingapi.MakeResourceFlavor("default").
						NodeLabel("cpuType", "default").
						NodeLabel("region", "central").
						Obj())
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"a": {
					Name:                          "a",
					AllocatableResourceGeneration: 4,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"b": {
					Name:                          "b",
					AllocatableResourceGeneration: 3,
					NamespaceSelector:             labels.Everything(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"c": {
					Name:                          "c",
					AllocatableResourceGeneration: 5,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"d": {
					Name:                          "d",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"e": {
					Name:                          "e",
					AllocatableResourceGeneration: 4,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"f": {
					Name:                          "f",
					AllocatableResourceGeneration: 3,
					NamespaceSelector:             labels.Nothing(),
					Status:                        active,
					Preemption:                    defaultPreemption,
					FlavorFungibility: kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.TryNextFlavor,
						WhenCanPreempt: kueue.TryNextFlavor,
					},
					FairWeight: defaultWeight,
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{
				"one": sets.New[kueue.ClusterQueueReference]("b"),
				"two": sets.New[kueue.ClusterQueueReference]("a", "c", "e", "f"),
			},
		},
		"shouldn't delete usage resources on update ClusterQueue": {
			operation: func(ctx context.Context, cache *Cache) error {
				log := ctrl.LoggerFrom(ctx)
				cache.AddOrUpdateResourceFlavor(log,
					utiltestingapi.MakeResourceFlavor("default").
						NodeLabel("cpuType", "default").
						Obj())

				cq := utiltestingapi.MakeClusterQueue("a").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "10", "10").Obj()).
					Cohort("one").
					NamespaceSelector(nil).
					Obj()

				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					return fmt.Errorf("failed adding ClusterQueue: %w", err)
				}

				wl := utiltestingapi.MakeWorkload("one", "").
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "5000m").
							Obj()).Obj(), now).
					Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue}).
					Obj()

				cache.AddOrUpdateWorkload(ctx, log, wl)

				cq = utiltestingapi.MakeClusterQueue("a").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Obj()).
					Cohort("one").
					NamespaceSelector(nil).
					Obj()

				if err := cache.UpdateClusterQueue(log, cq); err != nil {
					return fmt.Errorf("failed updating ClusterQueue: %w", err)
				}

				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"a": {
					Name:                          "a",
					AllocatableResourceGeneration: 2,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					resourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(5000),
						},
					},
					AdmittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(5000),
					},
					Status:     active,
					Preemption: defaultPreemption,
					FairWeight: defaultWeight,
					Workloads: map[workload.Reference]*workload.Info{
						"/one": {
							Obj: utiltestingapi.MakeWorkload("one", "").
								Request(corev1.ResourceCPU, "5").
								ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
									PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
										Assignment(corev1.ResourceCPU, "default", "5000m").
										Obj()).Obj(), now).
								Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue}).
								Obj(),
							TotalRequests: []workload.PodSetResources{
								{
									Name:     kueue.DefaultPodSetName,
									Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 5000}),
									Count:    1,
									Flavors:  map[corev1.ResourceName]kueue.ResourceFlavorReference{corev1.ResourceCPU: "default"},
								},
							},
							ClusterQueue: "a",
						},
					},
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{
				"one": sets.New[kueue.ClusterQueueReference]("a"),
			},
		},
		// Cohort one is deleted, as its members move
		// to another Cohort (or no Cohort). Cohort two
		// is deleted as all of its members are deleted.
		"implicit Cohorts created and deleted": {
			operation: func(ctx context.Context, cache *Cache) error {
				log := ctrl.LoggerFrom(ctx)
				_ = setup(ctx, cache)
				updateCqs := []kueue.ClusterQueue{
					*utiltestingapi.MakeClusterQueue("a").NamespaceSelector(nil).Cohort("three").Obj(),
					*utiltestingapi.MakeClusterQueue("b").NamespaceSelector(nil).Obj(),
					*utiltestingapi.MakeClusterQueue("c").NamespaceSelector(nil).Cohort("three").Obj(),
				}
				for _, c := range updateCqs {
					_ = cache.UpdateClusterQueue(log, &c)
				}
				deleteCqs := []kueue.ClusterQueue{
					*utiltestingapi.MakeClusterQueue("d").Cohort("two").Obj(),
					*utiltestingapi.MakeClusterQueue("e").Cohort("two").Obj(),
					*utiltestingapi.MakeClusterQueue("f").Cohort("two").Obj(),
				}
				for _, c := range deleteCqs {
					cache.DeleteClusterQueue(&c)
				}
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"a": {
					Name:                          "a",
					AllocatableResourceGeneration: 4,
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
					NamespaceSelector:             labels.Nothing(),
				},
				"b": {
					Name:                          "b",
					AllocatableResourceGeneration: 3,
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
					NamespaceSelector:             labels.Nothing(),
				},
				"c": {
					Name:                          "c",
					AllocatableResourceGeneration: 4,
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
					NamespaceSelector:             labels.Nothing(),
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{
				"three": sets.New[kueue.ClusterQueueReference]("a", "c"),
			},
		},
		"delete": {
			operation: func(ctx context.Context, cache *Cache) error {
				err := setup(ctx, cache)
				if err != nil {
					return err
				}
				clusterQueues := []kueue.ClusterQueue{
					{Name: "a"},
					{Name: "d"},
				}
				for _, c := range clusterQueues {
					cache.DeleteClusterQueue(&c)
				}
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"b": {
					Name: "b",
					// AllocatableResourceGeneration is 2 because it was incremented:
					// 1. Once during initial setup when added to cohort "one"
					// 2. Once during deletion when cohort tree resources were recalculated after "a" was deleted
					AllocatableResourceGeneration: 2,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"c": {
					Name:                          "c",
					AllocatableResourceGeneration: 3,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"e": {
					Name:                          "e",
					AllocatableResourceGeneration: 2,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        pending,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"f": {
					Name:                          "f",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Nothing(),
					Status:                        active,
					Preemption:                    defaultPreemption,
					FlavorFungibility: kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.TryNextFlavor,
						WhenCanPreempt: kueue.TryNextFlavor,
					},
					FairWeight: defaultWeight,
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{
				"one": sets.New[kueue.ClusterQueueReference]("b"),
				"two": sets.New[kueue.ClusterQueueReference]("c", "e", "f"),
			},
		},
		"add resource flavors": {
			operation: func(ctx context.Context, cache *Cache) error {
				log := ctrl.LoggerFrom(ctx)
				err := setup(ctx, cache)
				if err != nil {
					return err
				}
				cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("nonexistent-flavor").Obj())
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"a": {
					Name:                          "a",
					AllocatableResourceGeneration: 2,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"b": {
					Name:                          "b",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"c": {
					Name:                          "c",
					AllocatableResourceGeneration: 3,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"d": {
					Name:                          "d",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"e": {
					Name:                          "e",
					AllocatableResourceGeneration: 2,
					NamespaceSelector:             labels.Nothing(),
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        active,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
				"f": {
					Name:                          "f",
					AllocatableResourceGeneration: 1,
					NamespaceSelector:             labels.Nothing(),
					Status:                        active,
					Preemption:                    defaultPreemption,
					FlavorFungibility: kueue.FlavorFungibility{
						WhenCanBorrow:  kueue.TryNextFlavor,
						WhenCanPreempt: kueue.TryNextFlavor,
					},
					FairWeight: defaultWeight,
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{
				"one": sets.New[kueue.ClusterQueueReference]("a", "b"),
				"two": sets.New[kueue.ClusterQueueReference]("c", "e", "f"),
			},
		},
		"Add ClusterQueue with multiple resource groups": {
			operation: func(ctx context.Context, cache *Cache) error {
				err := cache.AddClusterQueue(ctx,
					utiltestingapi.MakeClusterQueue("foo").
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas("foo").
								Resource("cpu").
								Resource("memory").
								Obj(),
							*utiltestingapi.MakeFlavorQuotas("bar").
								Resource("cpu").
								Resource("memory").
								Obj(),
						).
						ResourceGroup(
							*utiltestingapi.MakeFlavorQuotas("theta").Resource("example.com/gpu").Obj(),
							*utiltestingapi.MakeFlavorQuotas("gamma").Resource("example.com/gpu").Obj(),
						).
						Obj())
				if err != nil {
					return fmt.Errorf("adding ClusterQueue: %w", err)
				}
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"foo": {
					Name:                          "foo",
					NamespaceSelector:             labels.Everything(),
					AllocatableResourceGeneration: 1,
					FlavorFungibility:             defaultFlavorFungibility,
					Status:                        pending,
					Preemption:                    defaultPreemption,
					FairWeight:                    defaultWeight,
				},
			},
		},
		"add cluster queue with missing check": {
			operation: func(ctx context.Context, cache *Cache) error {
				err := cache.AddClusterQueue(ctx,
					utiltestingapi.MakeClusterQueue("foo").
						AdmissionChecks("check1", "check2").
						Obj())
				if err != nil {
					return fmt.Errorf("adding ClusterQueue: %w", err)
				}
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"foo": {
					Name:                          "foo",
					NamespaceSelector:             labels.Everything(),
					Status:                        pending,
					Preemption:                    defaultPreemption,
					AllocatableResourceGeneration: 1,
					FlavorFungibility:             defaultFlavorFungibility,
					AdmissionChecks: workload.AdmissionChecks{
						"check1": sets.New[kueue.ResourceFlavorReference](),
						"check2": sets.New[kueue.ResourceFlavorReference](),
					},
					FairWeight: defaultWeight,
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{},
		},
		"add check after queue creation": {
			operation: func(ctx context.Context, cache *Cache) error {
				log := ctrl.LoggerFrom(ctx)
				err := cache.AddClusterQueue(ctx,
					utiltestingapi.MakeClusterQueue("foo").
						AdmissionChecks("check1", "check2").
						Obj())
				if err != nil {
					return fmt.Errorf("adding ClusterQueue: %w", err)
				}

				cache.AddOrUpdateAdmissionCheck(log, utiltestingapi.MakeAdmissionCheck("check1").Active(metav1.ConditionTrue).Obj())
				cache.AddOrUpdateAdmissionCheck(log, utiltestingapi.MakeAdmissionCheck("check2").Active(metav1.ConditionTrue).Obj())
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"foo": {
					Name:                          "foo",
					NamespaceSelector:             labels.Everything(),
					Status:                        active,
					Preemption:                    defaultPreemption,
					AllocatableResourceGeneration: 1,
					FlavorFungibility:             defaultFlavorFungibility,
					AdmissionChecks: workload.AdmissionChecks{
						"check1": sets.New[kueue.ResourceFlavorReference](),
						"check2": sets.New[kueue.ResourceFlavorReference](),
					},
					FairWeight: defaultWeight,
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{},
		},
		"remove check after queue creation": {
			operation: func(ctx context.Context, cache *Cache) error {
				log := ctrl.LoggerFrom(ctx)
				cache.AddOrUpdateAdmissionCheck(log, utiltestingapi.MakeAdmissionCheck("check1").Active(metav1.ConditionTrue).Obj())
				cache.AddOrUpdateAdmissionCheck(log, utiltestingapi.MakeAdmissionCheck("check2").Active(metav1.ConditionTrue).Obj())
				err := cache.AddClusterQueue(ctx,
					utiltestingapi.MakeClusterQueue("foo").
						AdmissionChecks("check1", "check2").
						Obj())
				if err != nil {
					return fmt.Errorf("adding ClusterQueue: %w", err)
				}

				cache.DeleteAdmissionCheck(log, utiltestingapi.MakeAdmissionCheck("check2").Obj())
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"foo": {
					Name:                          "foo",
					NamespaceSelector:             labels.Everything(),
					Status:                        pending,
					Preemption:                    defaultPreemption,
					AllocatableResourceGeneration: 1,
					FlavorFungibility:             defaultFlavorFungibility,
					AdmissionChecks: workload.AdmissionChecks{
						"check1": sets.New[kueue.ResourceFlavorReference](),
						"check2": sets.New[kueue.ResourceFlavorReference](),
					},
					FairWeight: defaultWeight,
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{},
		},
		"inactivate check after queue creation": {
			operation: func(ctx context.Context, cache *Cache) error {
				log := ctrl.LoggerFrom(ctx)
				cache.AddOrUpdateAdmissionCheck(log, utiltestingapi.MakeAdmissionCheck("check1").Active(metav1.ConditionTrue).Obj())
				cache.AddOrUpdateAdmissionCheck(log, utiltestingapi.MakeAdmissionCheck("check2").Active(metav1.ConditionTrue).Obj())
				err := cache.AddClusterQueue(ctx,
					utiltestingapi.MakeClusterQueue("foo").
						AdmissionChecks("check1", "check2").
						Obj())
				if err != nil {
					return fmt.Errorf("adding ClusterQueue: %w", err)
				}

				cache.AddOrUpdateAdmissionCheck(log, utiltestingapi.MakeAdmissionCheck("check2").Active(metav1.ConditionFalse).Obj())
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"foo": {
					Name:                          "foo",
					NamespaceSelector:             labels.Everything(),
					Status:                        pending,
					Preemption:                    defaultPreemption,
					AllocatableResourceGeneration: 1,
					FlavorFungibility:             defaultFlavorFungibility,
					AdmissionChecks: workload.AdmissionChecks{
						"check1": sets.New[kueue.ResourceFlavorReference](),
						"check2": sets.New[kueue.ResourceFlavorReference](),
					},
					FairWeight: defaultWeight,
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{},
		},
		"add cluster queue after finished workloads": {
			clientObjects: []client.Object{
				utiltestingapi.MakeLocalQueue("lq1", "ns").ClusterQueue("cq1").Obj(),
				utiltestingapi.MakeWorkload("pending", "ns").Obj(),
				utiltestingapi.MakeWorkload("reserving", "ns").ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cq1").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "f1", "1").
							Obj()).
						Obj(), now,
				).Obj(),
				utiltestingapi.MakeWorkload("admitted", "ns").ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cq1").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "f1", "1").
							Obj()).
						Obj(), now,
				).AdmittedAt(true, now).Obj(),
				utiltestingapi.MakeWorkload("finished", "ns").ReserveQuotaAt(
					utiltestingapi.MakeAdmission("cq1").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "f1", "1").
							Obj()).
						Obj(), now,
				).AdmittedAt(true, now).Finished().Obj(),
			},
			operation: func(ctx context.Context, cache *Cache) error {
				log := ctrl.LoggerFrom(ctx)
				cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("f1").Obj())
				err := cache.AddClusterQueue(ctx,
					utiltestingapi.MakeClusterQueue("cq1").
						ResourceGroup(kueue.FlavorQuotas{
							Name: "f1",
							Resources: []kueue.ResourceQuota{
								{
									Name:         corev1.ResourceCPU,
									NominalQuota: resource.MustParse("10"),
								},
							},
						}).
						Obj())
				if err != nil {
					return fmt.Errorf("adding ClusterQueue: %w", err)
				}
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"cq1": {
					Name:                          "cq1",
					NamespaceSelector:             labels.Everything(),
					Status:                        active,
					Preemption:                    defaultPreemption,
					AllocatableResourceGeneration: 1,
					FlavorFungibility:             defaultFlavorFungibility,
					AdmittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "f1", Resource: corev1.ResourceCPU}: resources.NewAmount(1000),
					},
					FairWeight: defaultWeight,
					resourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "f1", Resource: corev1.ResourceCPU}: resources.NewAmount(2000),
						},
					},
					Workloads: map[workload.Reference]*workload.Info{
						"ns/reserving": {
							ClusterQueue: "cq1",
							TotalRequests: []workload.PodSetResources{
								{
									Name:     kueue.DefaultPodSetName,
									Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
									Count:    1,
									Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
										corev1.ResourceCPU: "f1",
									},
								},
							},
						},
						"ns/admitted": {
							ClusterQueue: "cq1",
							TotalRequests: []workload.PodSetResources{
								{
									Name:     kueue.DefaultPodSetName,
									Requests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
									Count:    1,
									Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
										corev1.ResourceCPU: "f1",
									},
								},
							},
						},
					},
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{},
		},
		"add CQ with multiple resource groups and flavors": {
			operation: func(ctx context.Context, cache *Cache) error {
				cq := utiltestingapi.MakeClusterQueue("foo").
					ResourceGroup(
						kueue.FlavorQuotas{
							Name: "on-demand",
							Resources: []kueue.ResourceQuota{
								{
									Name:         corev1.ResourceCPU,
									NominalQuota: resource.MustParse("10"),
									LendingLimit: new(resource.MustParse("8")),
								},
								{
									Name:         corev1.ResourceMemory,
									NominalQuota: resource.MustParse("10Gi"),
									LendingLimit: new(resource.MustParse("8Gi")),
								},
							},
						},
						kueue.FlavorQuotas{
							Name: "spot",
							Resources: []kueue.ResourceQuota{
								{
									Name:         corev1.ResourceCPU,
									NominalQuota: resource.MustParse("20"),
									LendingLimit: new(resource.MustParse("20")),
								},
								{
									Name:         corev1.ResourceMemory,
									NominalQuota: resource.MustParse("20Gi"),
									LendingLimit: new(resource.MustParse("20Gi")),
								},
							},
						},
					).
					ResourceGroup(
						kueue.FlavorQuotas{
							Name: "license",
							Resources: []kueue.ResourceQuota{
								{
									Name:         "license",
									NominalQuota: resource.MustParse("8"),
									LendingLimit: new(resource.MustParse("4")),
								},
							},
						},
					).
					Obj()
				return cache.AddClusterQueue(ctx, cq)
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"foo": {
					Name:                          "foo",
					NamespaceSelector:             labels.Everything(),
					Status:                        pending,
					Preemption:                    defaultPreemption,
					AllocatableResourceGeneration: 1,
					FlavorFungibility:             defaultFlavorFungibility,
					FairWeight:                    defaultWeight,
				},
			},
		},
		"create cohort": {
			operation: func(ctx context.Context, cache *Cache) error {
				cohort := utiltestingapi.MakeCohort("cohort").Obj()
				return cache.AddOrUpdateCohort(cohort)
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{
				"cohort": nil,
			},
		},
		"create and delete cohort": {
			operation: func(ctx context.Context, cache *Cache) error {
				cohort := utiltestingapi.MakeCohort("cohort").Obj()
				_ = cache.AddOrUpdateCohort(cohort)
				cache.DeleteCohort(kueue.CohortReference(cohort.Name))
				return nil
			},
			wantCohorts: nil,
		},
		"cohort remains after deletion when child exists": {
			operation: func(ctx context.Context, cache *Cache) error {
				cohort := utiltestingapi.MakeCohort("cohort").Obj()
				_ = cache.AddOrUpdateCohort(cohort)

				_ = cache.AddClusterQueue(ctx,
					utiltestingapi.MakeClusterQueue("cq").Cohort("cohort").Obj())
				cache.DeleteCohort(kueue.CohortReference(cohort.Name))
				return nil
			},
			wantClusterQueues: map[kueue.ClusterQueueReference]*clusterQueue{
				"cq": {
					Name:                          "cq",
					NamespaceSelector:             labels.Everything(),
					Status:                        active,
					Preemption:                    defaultPreemption,
					AllocatableResourceGeneration: 2,
					FlavorFungibility:             defaultFlavorFungibility,
					FairWeight:                    defaultWeight,
				},
			},
			wantCohorts: map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference]{
				"cohort": sets.New[kueue.ClusterQueueReference]("cq"),
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient(tc.clientObjects...))
			if err := tc.operation(ctx, cache); err != nil {
				t.Errorf("Unexpected error during test operation: %s", err)
			}
			for _, cq := range tc.wantClusterQueues {
				if cq.AssignmentPlanner == "" {
					cq.AssignmentPlanner = kueue.KueueNative
				}
			}
			if diff := cmp.Diff(tc.wantClusterQueues, cache.hm.ClusterQueues(),
				cmpopts.IgnoreFields(clusterQueue{}, "ResourceGroups"),
				cmpopts.IgnoreFields(workload.Info{}, "Obj", "FlavorScanState", "SchedulingHash"),
				cmpopts.IgnoreUnexported(clusterQueue{}, hierarchy.ClusterQueue[*cohort]{}),
				cmp.Comparer(resources.Equal),
				cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected clusterQueues (-want,+got):\n%s", diff)
			}

			cohorts := cache.hm.Cohorts()
			gotCohorts := make(map[kueue.CohortReference]sets.Set[kueue.ClusterQueueReference], len(cohorts))
			for name, cohort := range cohorts {
				gotCohort := sets.New[kueue.ClusterQueueReference]()
				for _, cq := range cohort.ChildCQs() {
					gotCohort.Insert(cq.Name)
				}
				gotCohorts[name] = gotCohort
			}
			if diff := cmp.Diff(tc.wantCohorts, gotCohorts, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected cohorts (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestCacheWorkloadOperations(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	clusterQueues := []kueue.ClusterQueue{
		*utiltestingapi.MakeClusterQueue("one").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("cpu").Obj(),
				*utiltestingapi.MakeFlavorQuotas("spot").Resource("cpu").Obj(),
			).
			NamespaceSelector(nil).
			Obj(),
		*utiltestingapi.MakeClusterQueue("two").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("cpu").Obj(),
				*utiltestingapi.MakeFlavorQuotas("spot").Resource("cpu").Obj(),
			).
			NamespaceSelector(nil).
			Obj(),
	}
	podSets := []kueue.PodSet{
		*utiltestingapi.MakePodSet("driver", 1).
			Request(corev1.ResourceCPU, "10m").
			Request(corev1.ResourceMemory, "512Ki").
			Obj(),
		*utiltestingapi.MakePodSet("workers", 3).
			Request(corev1.ResourceCPU, "5m").
			Obj(),
	}
	psAssignments := []kueue.PodSetAssignment{
		{
			Name: "driver",
			Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
				corev1.ResourceCPU: "on-demand",
			},
			ResourceUsage: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("10m"),
			},
		},
		{
			Name: "workers",
			Flavors: map[corev1.ResourceName]kueue.ResourceFlavorReference{
				corev1.ResourceCPU: "spot",
			},
			ResourceUsage: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("15m"),
			},
		},
	}
	cl := utiltesting.NewFakeClient(
		utiltestingapi.MakeWorkload("a", "").PodSets(podSets...).ReserveQuotaAt(&kueue.Admission{
			ClusterQueue:      "one",
			PodSetAssignments: psAssignments,
		}, now).Obj(),
		utiltestingapi.MakeWorkload("b", "").ReserveQuotaAt(&kueue.Admission{
			ClusterQueue: "one",
		}, now).Obj(),
		utiltestingapi.MakeWorkload("c", "").PodSets(podSets...).ReserveQuotaAt(&kueue.Admission{
			ClusterQueue: "two",
		}, now).Obj())

	type result struct {
		Workloads     sets.Set[workload.Reference]
		UsedResources resources.FlavorResourceQuantities
	}

	steps := map[string]struct {
		operation          func(log logr.Logger, cache *Cache) error
		wantResults        map[kueue.ClusterQueueReference]result
		wantError          string
		wantLocalQueue     queue.LocalQueueReference
		wantQueuesAssigned map[workload.Reference]kueue.ClusterQueueReference
	}{
		"add": {
			operation: func(log logr.Logger, cache *Cache) error {
				workloads := []*kueue.Workload{
					utiltestingapi.MakeWorkload("a", "").PodSets(podSets...).ReserveQuotaAt(&kueue.Admission{
						ClusterQueue:      "one",
						PodSetAssignments: psAssignments,
					}, now).Obj(),
					utiltestingapi.MakeWorkload("d", "").ReserveQuotaAt(&kueue.Admission{
						ClusterQueue: "two",
					}, now).Obj(),
					utiltestingapi.MakeWorkload("pending", "").Obj(),
				}
				for i := range workloads {
					cache.AddOrUpdateWorkload(t.Context(), log, workloads[i])
				}
				return nil
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a", "/b"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c", "/d"),
				},
			},
		},
		"add error clusterQueue doesn't exist": {
			operation: func(log logr.Logger, cache *Cache) error {
				w := utiltestingapi.MakeWorkload("d", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "three",
				}, now).Obj()
				if !cache.AddOrUpdateWorkload(t.Context(), log, w) {
					return errors.New("failed to add workload")
				}
				return nil
			},
			wantError: "failed to add workload",
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a", "/b"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
		},
		"add already exists": {
			operation: func(log logr.Logger, cache *Cache) error {
				w := utiltestingapi.MakeWorkload("b", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Obj()
				if !cache.AddOrUpdateWorkload(t.Context(), log, w) {
					return errors.New("failed to add workload")
				}
				return nil
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a", "/b"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
		},
		"AddOrUpdateWorkload; finished workload removed": {
			operation: func(log logr.Logger, cache *Cache) error {
				w := utiltestingapi.MakeWorkload("b", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Finished().Obj()
				if cache.AddOrUpdateWorkload(t.Context(), log, w) {
					return errors.New("declared workload update performed when only a deletion should have been performed")
				}
				return nil
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
		},
		"AddOrUpdateWorkload; quota assigned -> quota unassigned": {
			operation: func(log logr.Logger, cache *Cache) error {
				w := utiltestingapi.MakeWorkload("b", "").Obj()
				if cache.AddOrUpdateWorkload(t.Context(), log, w) {
					return errors.New("declared workload update performed when only a deletion should have been performed")
				}
				return nil
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
		},
		"AddOrUpdateWorkload; quota not assigned -> quota still not assigned": {
			operation: func(log logr.Logger, cache *Cache) error {
				w := utiltestingapi.MakeWorkload("d", "").Obj()
				if cache.AddOrUpdateWorkload(t.Context(), log, w) {
					return errors.New("declared workload update performed when no action should have been taken")
				}
				return nil
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a", "/b"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
		},
		"update cluster queue for a workload": {
			operation: func(log logr.Logger, cache *Cache) error {
				latest := utiltestingapi.MakeWorkload("a", "").PodSets(podSets...).ReserveQuotaAt(&kueue.Admission{
					ClusterQueue:      "two",
					PodSetAssignments: psAssignments,
				}, now).Obj()
				if !cache.AddOrUpdateWorkload(t.Context(), log, latest) {
					return errors.New("failed to update workload")
				}
				return nil
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads:     sets.New[workload.Reference]("/b"),
					UsedResources: resources.FlavorResourceQuantities{},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/a", "/c"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
			},
		},
		"update error new ClusterQueue not found": {
			operation: func(log logr.Logger, cache *Cache) error {
				latest := utiltestingapi.MakeWorkload("d", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "three",
				}, now).Obj()
				if !cache.AddOrUpdateWorkload(t.Context(), log, latest) {
					return errors.New("failed to update workload")
				}
				return nil
			},
			wantError: "failed to update workload",
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a", "/b"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
		},
		"update workload which doesn't exist.": {
			operation: func(log logr.Logger, cache *Cache) error {
				latest := utiltestingapi.MakeWorkload("d", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "two",
				}, now).Obj()
				if !cache.AddOrUpdateWorkload(t.Context(), log, latest) {
					return errors.New("failed to update workload")
				}
				return nil
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a", "/b"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c", "/d"),
				},
			},
		},
		"delete": {
			operation: func(log logr.Logger, cache *Cache) error {
				w := utiltestingapi.MakeWorkload("a", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Obj()
				return cache.DeleteWorkload(log, workload.Key(w))
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads:     sets.New[workload.Reference]("/b"),
					UsedResources: resources.FlavorResourceQuantities{},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
		},
		"delete workload with cancelled admission": {
			operation: func(log logr.Logger, cache *Cache) error {
				w := utiltestingapi.MakeWorkload("a", "").Obj()
				return cache.DeleteWorkload(log, workload.Key(w))
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads:     sets.New[workload.Reference]("/b"),
					UsedResources: resources.FlavorResourceQuantities{},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
		},
		"delete non-existing workload with cancelled admission": {
			operation: func(log logr.Logger, cache *Cache) error {
				w := utiltestingapi.MakeWorkload("d", "").Obj()
				return cache.DeleteWorkload(log, workload.Key(w))
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a", "/b"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
		},
		"delete workload after its clusterQueue is deleted": {
			operation: func(log logr.Logger, cache *Cache) error {
				cq := utiltestingapi.MakeClusterQueue("three").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").Resource("cpu").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").Resource("cpu").Obj(),
					).
					NamespaceSelector(nil).
					Obj()
				w := utiltestingapi.MakeWorkload("d", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "three",
				}, now).Obj()

				if err := cache.AddClusterQueue(logr.NewContext(t.Context(), log), cq); err != nil {
					return err
				}
				if updated, _ := cache.addOrUpdateWorkloadWithoutLock(t.Context(), log, w); !updated {
					return errors.New("failed to add test workload")
				}
				cache.DeleteClusterQueue(cq)

				return cache.DeleteWorkload(log, workload.Key(w))
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a", "/b"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
			wantQueuesAssigned: map[workload.Reference]kueue.ClusterQueueReference{
				"/a": "one",
				"/b": "one",
				"/c": "two",
			},
		},
		"delete workload which doesn't exist": {
			operation: func(log logr.Logger, cache *Cache) error {
				w := utiltestingapi.MakeWorkload("d", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Obj()
				return cache.DeleteWorkload(log, workload.Key(w))
			},
			wantResults: map[kueue.ClusterQueueReference]result{
				"one": {
					Workloads: sets.New[workload.Reference]("/a", "/b"),
					UsedResources: resources.FlavorResourceQuantities{
						{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10),
						{Flavor: "spot", Resource: corev1.ResourceCPU}:      resources.NewAmount(15),
					},
				},
				"two": {
					Workloads: sets.New[workload.Reference]("/c"),
				},
			},
		},
	}
	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			cache := New(cl)
			ctx, log := utiltesting.ContextWithLog(t)

			for _, c := range clusterQueues {
				if err := cache.AddClusterQueue(ctx, &c); err != nil {
					t.Fatalf("Failed adding clusterQueue: %v", err)
				}
			}

			wantQueuesAssigned := step.wantQueuesAssigned
			if wantQueuesAssigned == nil {
				wantQueuesAssigned = map[workload.Reference]kueue.ClusterQueueReference{}
				for cq, res := range step.wantResults {
					for wlKey := range res.Workloads {
						wantQueuesAssigned[wlKey] = cq
					}
				}
			}

			gotError := step.operation(log, cache)
			if diff := cmp.Diff(step.wantError, messageOrEmpty(gotError)); diff != "" {
				t.Errorf("Unexpected error (-want,+got):\n%s", diff)
			}
			gotResult := make(map[kueue.ClusterQueueReference]result)
			for name, cq := range cache.hm.ClusterQueues() {
				gotResult[name] = result{
					Workloads:     sets.KeySet(cq.Workloads),
					UsedResources: cq.resourceNode.Usage,
				}
				// The cache builds its Infos without the scheduling hash.
				for wlKey, wi := range cq.Workloads {
					if wi.SchedulingHash != "" {
						t.Errorf("Workload %s in ClusterQueue %s has scheduling hash %q, want none", wlKey, name, wi.SchedulingHash)
					}
				}
			}
			cmpOpts := []cmp.Option{
				cmpopts.EquateEmpty(),
				cmp.FilterValues(func(a, b resources.FlavorResourceQuantities) bool { return len(a) != 0 || len(b) != 0 }, cmp.Comparer(equalFlavorResourceQuantitiesIgnoringZero)),
			}
			if diff := cmp.Diff(step.wantResults, gotResult, cmpOpts...); diff != "" {
				t.Errorf("Unexpected clusterQueues (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(wantQueuesAssigned, cache.workloadAssignedQueues, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected clusterQueues assignments for workloads (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestClusterQueueUsage(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	cq := utiltestingapi.MakeClusterQueue("foo").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "10", "10").
				Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("model_a").
				Resource("example.com/gpu", "5", "5").
				Obj(),
			*utiltestingapi.MakeFlavorQuotas("model_b").
				Resource("example.com/gpu", "5").
				Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("interconnect_a").
				Resource("example.com/vf-0", "5", "5").
				Resource("example.com/vf-1", "5", "5").
				Resource("example.com/vf-2", "5", "5").
				Obj(),
		).
		Cohort("one").Obj()
	cqWithOutCohort := cq.DeepCopy()
	cqWithOutCohort.Spec.CohortName = ""
	workloads := []kueue.Workload{
		*utiltestingapi.MakeWorkload("one", "").
			Request(corev1.ResourceCPU, "8").
			Request("example.com/gpu", "5").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("foo").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "8000m").
					Assignment("example.com/gpu", "model_a", "5").
					Obj()).
				Obj(), now).
			Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue}).
			Obj(),
		*utiltestingapi.MakeWorkload("two", "").
			Request(corev1.ResourceCPU, "5").
			Request("example.com/gpu", "6").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("foo").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "5000m").
					Assignment("example.com/gpu", "model_b", "6").
					Obj()).
				Obj(), now).
			Obj(),
	}
	cases := map[string]struct {
		clusterQueue           *kueue.ClusterQueue
		workloads              []kueue.Workload
		wantReservedResources  []kueue.FlavorUsage
		wantReservingWorkloads int
		wantUsedResources      []kueue.FlavorUsage
		wantAdmittedWorkloads  int
	}{
		"clusterQueue without cohort; single, admitted no borrowing": {
			clusterQueue: cqWithOutCohort,
			workloads:    workloads[:1],
			wantReservedResources: []kueue.FlavorUsage{
				{
					Name: "default",
					Resources: []kueue.ResourceUsage{{
						Name:  corev1.ResourceCPU,
						Total: resource.MustParse("8"),
					}},
				},
				{
					Name: "model_a",
					Resources: []kueue.ResourceUsage{{
						Name:  "example.com/gpu",
						Total: resource.MustParse("5"),
					}},
				},
				{
					Name: "model_b",
					Resources: []kueue.ResourceUsage{{
						Name: "example.com/gpu",
					}},
				},
				{
					Name: "interconnect_a",
					Resources: []kueue.ResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
			wantReservingWorkloads: 1,
			wantUsedResources: []kueue.FlavorUsage{
				{
					Name: "default",
					Resources: []kueue.ResourceUsage{{
						Name:  corev1.ResourceCPU,
						Total: resource.MustParse("8"),
					}},
				},
				{
					Name: "model_a",
					Resources: []kueue.ResourceUsage{{
						Name:  "example.com/gpu",
						Total: resource.MustParse("5"),
					}},
				},
				{
					Name: "model_b",
					Resources: []kueue.ResourceUsage{{
						Name: "example.com/gpu",
					}},
				},
				{
					Name: "interconnect_a",
					Resources: []kueue.ResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
			wantAdmittedWorkloads: 1,
		},
		"clusterQueue with cohort; multiple borrowing": {
			clusterQueue: cq,
			workloads:    workloads,
			wantReservedResources: []kueue.FlavorUsage{
				{
					Name: "default",
					Resources: []kueue.ResourceUsage{{
						Name:     corev1.ResourceCPU,
						Total:    resource.MustParse("13"),
						Borrowed: resource.MustParse("3"),
					}},
				},
				{
					Name: "model_a",
					Resources: []kueue.ResourceUsage{{
						Name:  "example.com/gpu",
						Total: resource.MustParse("5"),
					}},
				},
				{
					Name: "model_b",
					Resources: []kueue.ResourceUsage{{
						Name:     "example.com/gpu",
						Total:    resource.MustParse("6"),
						Borrowed: resource.MustParse("1"),
					}},
				},
				{
					Name: "interconnect_a",
					Resources: []kueue.ResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
			wantReservingWorkloads: 2,
			wantUsedResources: []kueue.FlavorUsage{
				{
					Name: "default",
					Resources: []kueue.ResourceUsage{{
						Name:  corev1.ResourceCPU,
						Total: resource.MustParse("8"),
					}},
				},
				{
					Name: "model_a",
					Resources: []kueue.ResourceUsage{{
						Name:  "example.com/gpu",
						Total: resource.MustParse("5"),
					}},
				},
				{
					Name: "model_b",
					Resources: []kueue.ResourceUsage{{
						Name: "example.com/gpu",
					}},
				},
				{
					Name: "interconnect_a",
					Resources: []kueue.ResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
			wantAdmittedWorkloads: 1,
		},
		"clusterQueue without cohort; multiple borrowing": {
			clusterQueue: cqWithOutCohort,
			workloads:    workloads,
			wantReservedResources: []kueue.FlavorUsage{
				{
					Name: "default",
					Resources: []kueue.ResourceUsage{{
						Name:     corev1.ResourceCPU,
						Total:    resource.MustParse("13"),
						Borrowed: resource.MustParse("0"),
					}},
				},
				{
					Name: "model_a",
					Resources: []kueue.ResourceUsage{{
						Name:  "example.com/gpu",
						Total: resource.MustParse("5"),
					}},
				},
				{
					Name: "model_b",
					Resources: []kueue.ResourceUsage{{
						Name:     "example.com/gpu",
						Total:    resource.MustParse("6"),
						Borrowed: resource.MustParse("0"),
					}},
				},
				{
					Name: "interconnect_a",
					Resources: []kueue.ResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
			wantReservingWorkloads: 2,
			wantUsedResources: []kueue.FlavorUsage{
				{
					Name: "default",
					Resources: []kueue.ResourceUsage{{
						Name:  corev1.ResourceCPU,
						Total: resource.MustParse("8"),
					}},
				},
				{
					Name: "model_a",
					Resources: []kueue.ResourceUsage{{
						Name:  "example.com/gpu",
						Total: resource.MustParse("5"),
					}},
				},
				{
					Name: "model_b",
					Resources: []kueue.ResourceUsage{{
						Name: "example.com/gpu",
					}},
				},
				{
					Name: "interconnect_a",
					Resources: []kueue.ResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
			wantAdmittedWorkloads: 1,
		},
		"clusterQueue with cohort; partial admission": {
			clusterQueue: cq,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("partial-one", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "2").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("foo").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "4000m").Count(2).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("partial-two", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).Request(corev1.ResourceCPU, "2").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("foo").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "4000m").Count(2).Obj()).Obj(), now).
					Obj(),
			},
			wantReservedResources: []kueue.FlavorUsage{
				{
					Name: "default",
					Resources: []kueue.ResourceUsage{{
						Name:  corev1.ResourceCPU,
						Total: resource.MustParse("8"),
					}},
				},
				{
					Name: "model_a",
					Resources: []kueue.ResourceUsage{{
						Name: "example.com/gpu",
					}},
				},
				{
					Name: "model_b",
					Resources: []kueue.ResourceUsage{{
						Name: "example.com/gpu",
					}},
				},
				{
					Name: "interconnect_a",
					Resources: []kueue.ResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
			wantReservingWorkloads: 2,
			wantUsedResources: []kueue.FlavorUsage{
				{
					Name: "default",
					Resources: []kueue.ResourceUsage{{
						Name:  corev1.ResourceCPU,
						Total: resource.MustParse("4"),
					}},
				},
				{
					Name: "model_a",
					Resources: []kueue.ResourceUsage{{
						Name: "example.com/gpu",
					}},
				},
				{
					Name: "model_b",
					Resources: []kueue.ResourceUsage{{
						Name: "example.com/gpu",
					}},
				},
				{
					Name: "interconnect_a",
					Resources: []kueue.ResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
			wantAdmittedWorkloads: 1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cache := New(utiltesting.NewFakeClient())
			ctx, log := utiltesting.ContextWithLog(t)
			err := cache.AddClusterQueue(ctx, tc.clusterQueue)
			if err != nil {
				t.Fatalf("Adding ClusterQueue: %v", err)
			}
			for i := range tc.workloads {
				w := &tc.workloads[i]
				if added := cache.AddOrUpdateWorkload(t.Context(), log, w); !added {
					t.Fatalf("Workload %s was not added", workload.Key(w))
				}
			}
			stats, err := cache.Usage(tc.clusterQueue)
			if err != nil {
				t.Fatalf("Couldn't get usage: %v", err)
			}

			if diff := cmp.Diff(tc.wantReservedResources, stats.ReservedResources); diff != "" {
				t.Errorf("Unexpected used reserved resources (-want,+got):\n%s", diff)
			}
			if stats.ReservingWorkloads != tc.wantReservingWorkloads {
				t.Errorf("Got %d reserving workloads, want %d", stats.ReservingWorkloads, tc.wantReservingWorkloads)
			}

			if diff := cmp.Diff(tc.wantUsedResources, stats.AdmittedResources); diff != "" {
				t.Errorf("Unexpected used resources (-want,+got):\n%s", diff)
			}
			if stats.AdmittedWorkloads != tc.wantAdmittedWorkloads {
				t.Errorf("Got %d admitted workloads, want %d", stats.AdmittedWorkloads, tc.wantAdmittedWorkloads)
			}
		})
	}
}

func TestLocalQueueUsage(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	cq := *utiltestingapi.MakeClusterQueue("foo").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "10", "10").Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("model-a").
				Resource("example.com/gpu", "5").Obj(),
			*utiltestingapi.MakeFlavorQuotas("model-b").
				Resource("example.com/gpu", "5").Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("interconnect-a").
				Resource("example.com/vf-0", "5", "5").
				Resource("example.com/vf-1", "5", "5").
				Resource("example.com/vf-2", "5", "5").
				Obj(),
		).
		Obj()
	localQueue := *utiltestingapi.MakeLocalQueue("test", "ns1").
		ClusterQueue("foo").Obj()
	cases := map[string]struct {
		cq             *kueue.ClusterQueue
		wls            []kueue.Workload
		wantUsage      []kueue.LocalQueueFlavorUsage
		inAdmissibleWl sets.Set[string]
	}{
		"clusterQueue is missing": {
			wls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("one", "ns1").
					Queue("test").
					Request(corev1.ResourceCPU, "5").Obj(),
			},
			inAdmissibleWl: sets.New("one"),
		},
		"workloads is nothing": {
			cq: &cq,
			wantUsage: []kueue.LocalQueueFlavorUsage{
				{
					Name: "default",
					Resources: []kueue.LocalQueueResourceUsage{
						{
							Name:  corev1.ResourceCPU,
							Total: resource.MustParse("0"),
						},
					},
				},
				{
					Name: "model-a",
					Resources: []kueue.LocalQueueResourceUsage{
						{
							Name:  "example.com/gpu",
							Total: resource.MustParse("0"),
						},
					},
				},
				{
					Name: "model-b",
					Resources: []kueue.LocalQueueResourceUsage{
						{
							Name:  "example.com/gpu",
							Total: resource.MustParse("0"),
						},
					},
				},
				{
					Name: "interconnect-a",
					Resources: []kueue.LocalQueueResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
		},
		"all workloads are admitted": {
			cq: &cq,
			wls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("one", "ns1").
					Queue("test").
					Request(corev1.ResourceCPU, "5").
					Request("example.com/gpu", "5").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("foo").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "5000m").
								Assignment("example.com/gpu", "model-a", "5").Obj()).Obj(), now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("two", "ns1").
					Queue("test").
					Request(corev1.ResourceCPU, "3").
					Request("example.com/gpu", "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("foo").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Assignment("example.com/gpu", "model-b", "3").Obj()).Obj(), now,
					).
					Obj(),
			},
			wantUsage: []kueue.LocalQueueFlavorUsage{
				{
					Name: "default",
					Resources: []kueue.LocalQueueResourceUsage{
						{
							Name:  corev1.ResourceCPU,
							Total: resource.MustParse("8"),
						},
					},
				},
				{
					Name: "model-a",
					Resources: []kueue.LocalQueueResourceUsage{
						{
							Name:  "example.com/gpu",
							Total: resource.MustParse("5"),
						},
					},
				},
				{
					Name: "model-b",
					Resources: []kueue.LocalQueueResourceUsage{
						{
							Name:  "example.com/gpu",
							Total: resource.MustParse("3"),
						},
					},
				},
				{
					Name: "interconnect-a",
					Resources: []kueue.LocalQueueResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
		},
		"some workloads are inadmissible": {
			cq: &cq,
			wls: []kueue.Workload{
				*utiltestingapi.MakeWorkload("one", "ns1").
					Queue("test").
					Request(corev1.ResourceCPU, "5").
					Request("example.com/gpu", "5").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("foo").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "5000m").
								Assignment("example.com/gpu", "model-a", "5").Obj()).Obj(), now,
					).Obj(),
				*utiltestingapi.MakeWorkload("two", "ns1").
					Queue("test").
					Request(corev1.ResourceCPU, "100000").
					Request("example.com/gpu", "3").Obj(),
			},
			inAdmissibleWl: sets.New("two"),
			wantUsage: []kueue.LocalQueueFlavorUsage{
				{
					Name: "default",
					Resources: []kueue.LocalQueueResourceUsage{
						{
							Name:  corev1.ResourceCPU,
							Total: resource.MustParse("5"),
						},
					},
				},
				{
					Name: "model-a",
					Resources: []kueue.LocalQueueResourceUsage{
						{
							Name:  "example.com/gpu",
							Total: resource.MustParse("5"),
						},
					},
				},
				{
					Name: "model-b",
					Resources: []kueue.LocalQueueResourceUsage{
						{
							Name:  "example.com/gpu",
							Total: resource.MustParse("0"),
						},
					},
				},
				{
					Name: "interconnect-a",
					Resources: []kueue.LocalQueueResourceUsage{
						{Name: "example.com/vf-0"},
						{Name: "example.com/vf-1"},
						{Name: "example.com/vf-2"},
					},
				},
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cache := New(utiltesting.NewFakeClient())
			ctx, log := utiltesting.ContextWithLog(t)
			if tc.cq != nil {
				if err := cache.AddClusterQueue(ctx, tc.cq); err != nil {
					t.Fatalf("Adding ClusterQueue: %v", err)
				}
			}
			if err := cache.AddLocalQueue(&localQueue); err != nil {
				t.Fatalf("Adding LocalQueue: %v", err)
			}
			for _, w := range tc.wls {
				if added := cache.AddOrUpdateWorkload(t.Context(), log, &w); !added && !tc.inAdmissibleWl.Has(w.Name) {
					t.Fatalf("Workload %s was not added", workload.Key(&w))
				}
			}
			gotUsage, err := cache.LocalQueueUsage(&localQueue)
			if err != nil {
				t.Fatalf("Couldn't get usage for the queue: %v", err)
			}
			if diff := cmp.Diff(tc.wantUsage, gotUsage.ReservedResources); diff != "" {
				t.Errorf("Unexpected used resources for the queue (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestGetCacheLQ(t *testing.T) {
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("spot").
				Resource("cpu", "10", "10").
				Resource("memory", "64Gi", "64Gi").Obj(),
		).ResourceGroup(
		*utiltestingapi.MakeFlavorQuotas("model-a").
			Resource("example.com/gpu", "10", "10").Obj(),
	).Obj()
	lq := utiltestingapi.MakeLocalQueue("lq-a", "ns").ClusterQueue("cq").Obj()
	cases := map[string]struct {
		getLq          *kueue.LocalQueue
		getCQReference kueue.ClusterQueueReference
		wantErr        error
		wantLq         *LocalQueue
	}{
		"valid LQ": {
			getLq:          lq,
			getCQReference: "cq",
			wantLq: &LocalQueue{
				key: "ns/lq-a",
			}},
		"LQ does not exist": {
			getLq:          utiltestingapi.MakeLocalQueue("non-existing-lq", "ns").ClusterQueue("cq").Obj(),
			getCQReference: "cq",
			wantErr:        errQNotFound,
		},
		"CQ does not exist": {
			getLq:          lq,
			getCQReference: "non-existing-cq",
			wantErr:        ErrCqNotFound,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cl := utiltesting.NewFakeClient()
			cache := New(cl)
			ctx, _ := utiltesting.ContextWithLog(t)
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Adding ClusterQueue: %v", err)
			}
			if err := cache.AddLocalQueue(lq); err != nil {
				t.Fatalf("Adding LocalQueue: %v", err)
			}

			lqKey := queue.Key(tc.getLq)
			gotLq, gotErr := cache.GetCacheLocalQueue(tc.getCQReference, lqKey)
			if diff := cmp.Diff(tc.wantLq, gotLq, cmp.AllowUnexported(LocalQueue{}, resources.ResourceFormatter{}), cmpopts.EquateEmpty(), cmpopts.IgnoreTypes(sync.RWMutex{})); diff != "" {
				t.Errorf("Unexpected localQueues (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("Unexpected error (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestClusterQueueForLocalQueue(t *testing.T) {
	cases := map[string]struct {
		lqKey     queue.LocalQueueReference
		wantCQ    kueue.ClusterQueueReference
		wantFound bool
	}{
		"held LocalQueue": {
			lqKey:     queue.NewLocalQueueReference("ns", "held-lq"),
			wantCQ:    "cq-a",
			wantFound: true,
		},
		"LocalQueue in another ClusterQueue": {
			lqKey:     queue.NewLocalQueueReference("ns", "lq-b"),
			wantCQ:    "cq-b",
			wantFound: true,
		},
		"LocalQueue doesnt exist": {
			lqKey: queue.NewLocalQueueReference("ns", "non-existing-lq"),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			for _, cq := range []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-a").Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").Obj(),
			} {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Adding ClusterQueue: %v", err)
				}
			}
			for _, lq := range []*kueue.LocalQueue{
				utiltestingapi.MakeLocalQueue("held-lq", "ns").ClusterQueue("cq-a").StopPolicy(kueue.Hold).Obj(),
				utiltestingapi.MakeLocalQueue("lq-b", "ns").ClusterQueue("cq-b").Obj(),
			} {
				if err := cache.AddLocalQueue(lq); err != nil {
					t.Fatalf("Adding LocalQueue: %v", err)
				}
			}

			gotCQ, gotFound := cache.ClusterQueueForLocalQueue(tc.lqKey)
			if diff := cmp.Diff(tc.wantCQ, gotCQ); diff != "" {
				t.Errorf("Unexpected ClusterQueue (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantFound, gotFound); diff != "" {
				t.Errorf("Unexpected found (-want,+got):\n%s", diff)
			}

			var recordedCQ kueue.ClusterQueueReference
			cache.RecordClusterQueueMetricsForLocalQueue(tc.lqKey, func(cqName kueue.ClusterQueueReference) {
				recordedCQ = cqName
			})
			if diff := cmp.Diff(tc.wantCQ, recordedCQ); diff != "" {
				t.Errorf("Unexpected recorded ClusterQueue (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestCacheQueueOperations(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	cqs := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("foo").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("spot").
					Resource("cpu", "10", "10").
					Resource("memory", "64Gi", "64Gi").Obj(),
			).ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("model-a").
				Resource("example.com/gpu", "10", "10").Obj(),
		).Obj(),
		utiltestingapi.MakeClusterQueue("bar").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("ondemand").
					Resource("cpu", "5", "5").
					Resource("memory", "32Gi", "32Gi").Obj(),
			).ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("model-b").
				Resource("example.com/gpu", "5", "5").Obj(),
		).Obj(),
	}
	queues := []*kueue.LocalQueue{
		utiltestingapi.MakeLocalQueue("alpha", "ns1").ClusterQueue("foo").Obj(),
		utiltestingapi.MakeLocalQueue("beta", "ns2").ClusterQueue("foo").Obj(),
		utiltestingapi.MakeLocalQueue("gamma", "ns1").ClusterQueue("bar").Obj(),
	}
	workloads := []*kueue.Workload{
		utiltestingapi.MakeWorkload("job1", "ns1").
			Queue("alpha").
			Request("cpu", "2").
			Request("memory", "8Gi").
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("foo").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("cpu", "spot", "2").
						Assignment("memory", "spot", "8Gi").Obj()).Obj(), now,
			).
			Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue}).
			Obj(),
		utiltestingapi.MakeWorkload("job2", "ns2").
			Queue("beta").
			Request("example.com/gpu", "2").
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("foo").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("example.com/gpu", "model-a", "2").Obj()).Obj(), now,
			).
			Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue}).
			Obj(),
		utiltestingapi.MakeWorkload("job3", "ns1").
			Queue("gamma").
			Request("cpu", "5").
			Request("memory", "16Gi").
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("bar").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("cpu", "ondemand", "5").
						Assignment("memory", "ondemand", "16Gi").Obj()).Obj(), now,
			).Obj(),
		utiltestingapi.MakeWorkload("job4", "ns2").
			Queue("beta").
			Request("example.com/gpu", "5").
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("foo").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment("example.com/gpu", "model-a", "5").Obj()).Obj(), now,
			).Obj(),
	}
	insertAllClusterQueues := func(ctx context.Context, cl client.Client, cache *Cache) error {
		for _, cq := range cqs {
			cq := cq.DeepCopy()
			if err := cl.Create(ctx, cq); err != nil {
				return err
			}
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				return err
			}
		}
		return nil
	}
	insertAllQueues := func(ctx context.Context, cl client.Client, cache *Cache) error {
		for _, q := range queues {
			q := q.DeepCopy()
			if err := cl.Create(ctx, q.DeepCopy()); err != nil {
				return err
			}
			if err := cache.AddLocalQueue(q); err != nil {
				return err
			}
		}
		return nil
	}
	insertAllWorkloads := func(ctx context.Context, cl client.Client, cache *Cache) error {
		log := ctrl.LoggerFrom(ctx)
		for _, wl := range workloads {
			wl := wl.DeepCopy()
			if err := cl.Create(ctx, wl); err != nil {
				return err
			}
			cache.AddOrUpdateWorkload(ctx, log, wl)
		}
		return nil
	}
	cases := map[string]struct {
		ops             []func(context.Context, client.Client, *Cache) error
		wantLocalQueues map[queue.LocalQueueReference]*LocalQueue
	}{
		"insert cqs, queues, workloads": {
			ops: []func(ctx context.Context, cl client.Client, cache *Cache) error{
				insertAllClusterQueues,
				insertAllQueues,
				insertAllWorkloads,
			},
			wantLocalQueues: map[queue.LocalQueueReference]*LocalQueue{
				"ns1/alpha": {
					key:                "ns1/alpha",
					reservingWorkloads: 1,
					admittedWorkloads:  1,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("2")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("8Gi")),
					},
					admittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("2")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("8Gi")),
					},
				},
				"ns2/beta": {
					key:                "ns2/beta",
					reservingWorkloads: 2,
					admittedWorkloads:  1,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "model-a", Resource: "example.com/gpu"}: resources.AmountFromQuantity("example.com/gpu", resource.MustParse("7")),
					},
					admittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "model-a", Resource: "example.com/gpu"}: resources.AmountFromQuantity("example.com/gpu", resource.MustParse("2")),
					},
				},
				"ns1/gamma": {
					key:                "ns1/gamma",
					reservingWorkloads: 1,
					admittedWorkloads:  0,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "ondemand", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("5")),
						{Flavor: "ondemand", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("16Gi")),
					},
				},
			},
		},
		"insert cqs, workloads but no queues": {
			ops: []func(context.Context, client.Client, *Cache) error{
				insertAllClusterQueues,
				insertAllWorkloads,
			},
			wantLocalQueues: map[queue.LocalQueueReference]*LocalQueue{},
		},
		"insert queues, workloads but no cqs": {
			ops: []func(context.Context, client.Client, *Cache) error{
				insertAllQueues,
				insertAllWorkloads,
			},
			wantLocalQueues: map[queue.LocalQueueReference]*LocalQueue{},
		},
		"insert queues last": {
			ops: []func(context.Context, client.Client, *Cache) error{
				insertAllClusterQueues,
				insertAllWorkloads,
				insertAllQueues,
			},
			wantLocalQueues: map[queue.LocalQueueReference]*LocalQueue{
				"ns1/alpha": {
					key:                "ns1/alpha",
					reservingWorkloads: 1,
					admittedWorkloads:  1,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("2")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("8Gi")),
						{Flavor: "model-a", Resource: "example.com/gpu"}:  resources.AmountFromQuantity("example.com/gpu", resource.MustParse("0")),
					},
					admittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("2")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("8Gi")),
						{Flavor: "model-a", Resource: "example.com/gpu"}:  resources.AmountFromQuantity("example.com/gpu", resource.MustParse("0")),
					},
				},
				"ns2/beta": {
					key:                "ns2/beta",
					reservingWorkloads: 2,
					admittedWorkloads:  1,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("0")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("0")),
						{Flavor: "model-a", Resource: "example.com/gpu"}:  resources.AmountFromQuantity("example.com/gpu", resource.MustParse("7")),
					},
					admittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("0")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("0")),
						{Flavor: "model-a", Resource: "example.com/gpu"}:  resources.AmountFromQuantity("example.com/gpu", resource.MustParse("2")),
					},
				},
				"ns1/gamma": {
					key:                "ns1/gamma",
					reservingWorkloads: 1,
					admittedWorkloads:  0,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "ondemand", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("5")),
						{Flavor: "ondemand", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("16Gi")),
					},
				},
			},
		},
		"insert cqs last": {
			ops: []func(context.Context, client.Client, *Cache) error{
				insertAllQueues,
				insertAllWorkloads,
				insertAllClusterQueues,
			},
			wantLocalQueues: map[queue.LocalQueueReference]*LocalQueue{
				"ns1/alpha": {
					key:                "ns1/alpha",
					reservingWorkloads: 1,
					admittedWorkloads:  1,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("2")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("8Gi")),
					},
					admittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("2")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("8Gi")),
					},
				},
				"ns2/beta": {
					key:                "ns2/beta",
					reservingWorkloads: 2,
					admittedWorkloads:  1,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "model-a", Resource: "example.com/gpu"}: resources.AmountFromQuantity("example.com/gpu", resource.MustParse("7")),
					},
					admittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "model-a", Resource: "example.com/gpu"}: resources.AmountFromQuantity("example.com/gpu", resource.MustParse("2")),
					},
				},
				"ns1/gamma": {
					key:                "ns1/gamma",
					reservingWorkloads: 1,
					admittedWorkloads:  0,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "ondemand", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("5")),
						{Flavor: "ondemand", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("16Gi")),
					},
				},
			},
		},
		"add workload": {
			ops: []func(context.Context, client.Client, *Cache) error{
				insertAllClusterQueues,
				insertAllQueues,
				func(ctx context.Context, cl client.Client, cache *Cache) error {
					log := ctrl.LoggerFrom(ctx)
					wl := workloads[0].DeepCopy()
					if err := cl.Create(ctx, wl); err != nil {
						return err
					}
					if added := cache.AddOrUpdateWorkload(ctx, log, wl); !added {
						return fmt.Errorf("workload %s/%s could not be added to the cache", wl.Namespace, wl.Name)
					}
					return nil
				},
			},
			wantLocalQueues: map[queue.LocalQueueReference]*LocalQueue{
				"ns1/alpha": {
					key:                "ns1/alpha",
					reservingWorkloads: 1,
					admittedWorkloads:  1,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("2")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("8Gi")),
					},
					admittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("2")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("8Gi")),
					},
				},
				"ns2/beta": {
					key:                "ns2/beta",
					reservingWorkloads: 0,
					admittedWorkloads:  0,
				},
				"ns1/gamma": {
					key:                "ns1/gamma",
					reservingWorkloads: 0,
					admittedWorkloads:  0,
				},
			},
		},
		"delete workload": {
			ops: []func(ctx context.Context, cl client.Client, cache *Cache) error{
				insertAllClusterQueues,
				insertAllQueues,
				insertAllWorkloads,
				func(ctx context.Context, cl client.Client, cache *Cache) error {
					log := ctrl.LoggerFrom(ctx)
					return cache.DeleteWorkload(log, workload.Key(workloads[0]))
				},
			},
			wantLocalQueues: map[queue.LocalQueueReference]*LocalQueue{
				"ns1/alpha": {
					key:                "ns1/alpha",
					reservingWorkloads: 0,
					admittedWorkloads:  0,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("0")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("0")),
					},
					admittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "spot", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("0")),
						{Flavor: "spot", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("0")),
					},
				},
				"ns2/beta": {
					key:                "ns2/beta",
					reservingWorkloads: 2,
					admittedWorkloads:  1,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "model-a", Resource: "example.com/gpu"}: resources.AmountFromQuantity("example.com/gpu", resource.MustParse("7")),
					},
					admittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "model-a", Resource: "example.com/gpu"}: resources.AmountFromQuantity("example.com/gpu", resource.MustParse("2")),
					},
				},
				"ns1/gamma": {
					key:                "ns1/gamma",
					reservingWorkloads: 1,
					admittedWorkloads:  0,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "ondemand", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("5")),
						{Flavor: "ondemand", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("16Gi")),
					},
				},
			},
		},
		"delete cq": {
			ops: []func(ctx context.Context, cl client.Client, cache *Cache) error{
				insertAllClusterQueues,
				insertAllQueues,
				insertAllWorkloads,
				func(ctx context.Context, cl client.Client, cache *Cache) error {
					cache.DeleteClusterQueue(cqs[0])
					return nil
				},
			},
			wantLocalQueues: map[queue.LocalQueueReference]*LocalQueue{
				"ns1/gamma": {
					key:                "ns1/gamma",
					reservingWorkloads: 1,
					admittedWorkloads:  0,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "ondemand", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("5")),
						{Flavor: "ondemand", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("16Gi")),
					},
				},
			},
		},
		"delete queue": {
			ops: []func(ctx context.Context, cl client.Client, cache *Cache) error{
				insertAllClusterQueues,
				insertAllQueues,
				insertAllWorkloads,
				func(ctx context.Context, cl client.Client, cache *Cache) error {
					cache.DeleteLocalQueue(queues[0])
					return nil
				},
			},
			wantLocalQueues: map[queue.LocalQueueReference]*LocalQueue{
				"ns2/beta": {
					key:                "ns2/beta",
					reservingWorkloads: 2,
					admittedWorkloads:  1,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "model-a", Resource: "example.com/gpu"}: resources.AmountFromQuantity("example.com/gpu", resource.MustParse("7")),
					},
					admittedUsage: resources.FlavorResourceQuantities{
						{Flavor: "model-a", Resource: "example.com/gpu"}: resources.AmountFromQuantity("example.com/gpu", resource.MustParse("2")),
					},
				},
				"ns1/gamma": {
					key:                "ns1/gamma",
					reservingWorkloads: 1,
					admittedWorkloads:  0,
					reservedUsage: resources.FlavorResourceQuantities{
						{Flavor: "ondemand", Resource: corev1.ResourceCPU}:    resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse("5")),
						{Flavor: "ondemand", Resource: corev1.ResourceMemory}: resources.AmountFromQuantity(corev1.ResourceMemory, resource.MustParse("16Gi")),
					},
				},
			},
		},
		// Not tested: changing a workload's queue and changing a queue's cluster queue.
		// These operations should not be allowed by the webhook.
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cl := utiltesting.NewFakeClient()
			cache := New(cl)
			ctx, _ := utiltesting.ContextWithLog(t)
			for i, op := range tc.ops {
				if err := op(ctx, cl, cache); err != nil {
					t.Fatalf("Running op %d: %v", i, err)
				}
			}
			cacheQueues := make(map[queue.LocalQueueReference]*LocalQueue)
			for _, cacheCQ := range cache.hm.ClusterQueues() {
				for qKey, cacheQ := range cacheCQ.localQueues {
					if _, ok := cacheQueues[qKey]; ok {
						t.Fatalf("The cache have a duplicated localQueue %q across multiple clusterQueues", qKey)
					}
					cacheQueues[qKey] = cacheQ
				}
			}
			cmpOpts := []cmp.Option{
				cmp.AllowUnexported(LocalQueue{}, resources.ResourceFormatter{}),
				cmpopts.EquateEmpty(),
				cmpopts.IgnoreTypes(sync.RWMutex{}),
				cmp.FilterValues(func(a, b resources.FlavorResourceQuantities) bool { return len(a) != 0 || len(b) != 0 }, cmp.Comparer(equalFlavorResourceQuantitiesIgnoringZero)),
			}
			if diff := cmp.Diff(tc.wantLocalQueues, cacheQueues, cmpOpts...); diff != "" {
				t.Errorf("Unexpected localQueues (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestClusterQueuesUsingFlavor(t *testing.T) {
	x86Rf := utiltestingapi.MakeResourceFlavor("x86").Obj()
	aarch64Rf := utiltestingapi.MakeResourceFlavor("aarch64").Obj()
	fooCq := utiltestingapi.MakeClusterQueue("fooCq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "5").Obj()).
		Obj()
	barCq := utiltestingapi.MakeClusterQueue("barCq").Obj()
	fizzCq := utiltestingapi.MakeClusterQueue("fizzCq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("x86").Resource("cpu", "5").Obj(),
			*utiltestingapi.MakeFlavorQuotas("aarch64").Resource("cpu", "3").Obj(),
		).
		Obj()

	tests := map[string]struct {
		clusterQueues              []*kueue.ClusterQueue
		wantInUseClusterQueueNames []kueue.ClusterQueueReference
	}{
		"single clusterQueue with flavor in use": {
			clusterQueues: []*kueue.ClusterQueue{
				fooCq,
			},
			wantInUseClusterQueueNames: []kueue.ClusterQueueReference{kueue.ClusterQueueReference(fooCq.Name)},
		},
		"single clusterQueue with no flavor": {
			clusterQueues: []*kueue.ClusterQueue{
				barCq,
			},
		},
		"multiple clusterQueues with flavor in use": {
			clusterQueues: []*kueue.ClusterQueue{
				fooCq,
				barCq,
				fizzCq,
			},
			wantInUseClusterQueueNames: []kueue.ClusterQueueReference{
				kueue.ClusterQueueReference(fooCq.Name),
				kueue.ClusterQueueReference(fizzCq.Name),
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			cache.AddOrUpdateResourceFlavor(log, x86Rf)
			cache.AddOrUpdateResourceFlavor(log, aarch64Rf)

			for _, cq := range tc.clusterQueues {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Errorf("failed to add clusterQueue %s", cq.Name)
				}
			}

			cqs := cache.ClusterQueuesUsingFlavor("x86")
			if diff := cmp.Diff(tc.wantInUseClusterQueueNames, cqs, cmpopts.SortSlices(func(a, b kueue.ClusterQueueReference) bool {
				return a < b
			})); len(diff) != 0 {
				t.Errorf("Unexpected flavor is in use by clusterQueues (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestClusterQueuesForResources(t *testing.T) {
	defaultRf := utiltestingapi.MakeResourceFlavor("default").Obj()
	gpuCq := utiltestingapi.MakeClusterQueue("gpu-cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("default").Resource("gpu.nvidia.com/mig-1g.10gb", "10").Obj()).
		Obj()
	cpuCq := utiltestingapi.MakeClusterQueue("cpu-cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("default").Resource("cpu", "100").Obj()).
		Obj()
	multiCq := utiltestingapi.MakeClusterQueue("multi-cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("default").Resource("cpu", "50").Resource("gpu.nvidia.com/mig-1g.10gb", "5").Obj()).
		Obj()
	emptyCq := utiltestingapi.MakeClusterQueue("empty-cq").Obj()

	tests := map[string]struct {
		clusterQueues []*kueue.ClusterQueue
		resourceNames []corev1.ResourceName
		wantCQNames   []kueue.ClusterQueueReference
	}{
		"matches CQ covering the resource": {
			clusterQueues: []*kueue.ClusterQueue{gpuCq, cpuCq},
			resourceNames: []corev1.ResourceName{"gpu.nvidia.com/mig-1g.10gb"},
			wantCQNames:   []kueue.ClusterQueueReference{"gpu-cq"},
		},
		"no match returns empty": {
			clusterQueues: []*kueue.ClusterQueue{cpuCq},
			resourceNames: []corev1.ResourceName{"gpu.nvidia.com/mig-1g.10gb"},
		},
		"matches multiple CQs covering the resource": {
			clusterQueues: []*kueue.ClusterQueue{gpuCq, cpuCq, multiCq},
			resourceNames: []corev1.ResourceName{"gpu.nvidia.com/mig-1g.10gb"},
			wantCQNames:   []kueue.ClusterQueueReference{"gpu-cq", "multi-cq"},
		},
		"matches on any of the requested resources": {
			clusterQueues: []*kueue.ClusterQueue{gpuCq, cpuCq},
			resourceNames: []corev1.ResourceName{"gpu.nvidia.com/mig-1g.10gb", "cpu"},
			wantCQNames:   []kueue.ClusterQueueReference{"gpu-cq", "cpu-cq"},
		},
		"empty resource names returns empty": {
			clusterQueues: []*kueue.ClusterQueue{gpuCq},
			resourceNames: []corev1.ResourceName{},
		},
		"CQ with no resource groups is not matched": {
			clusterQueues: []*kueue.ClusterQueue{emptyCq},
			resourceNames: []corev1.ResourceName{"cpu"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			cache.AddOrUpdateResourceFlavor(log, defaultRf)

			for _, cq := range tc.clusterQueues {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("failed to add clusterQueue %s: %v", cq.Name, err)
				}
			}

			got := cache.ClusterQueuesForResources(sets.New(tc.resourceNames...))
			wantCQs := sets.New(tc.wantCQNames...)
			if diff := cmp.Diff(wantCQs, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("ClusterQueuesForResources mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestMatchingClusterQueues(t *testing.T) {
	clusterQueues := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("matching1").
			NamespaceSelector(&metav1.LabelSelector{}).Obj(),
		utiltestingapi.MakeClusterQueue("not-matching").
			NamespaceSelector(nil).Obj(),
		utiltestingapi.MakeClusterQueue("matching2").
			NamespaceSelector(&metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      "dep",
						Operator: metav1.LabelSelectorOpIn,
						Values:   []string{"eng"},
					},
				},
			}).Obj(),
	}
	wantCQs := sets.New[kueue.ClusterQueueReference]("matching1", "matching2")

	cache := New(utiltesting.NewFakeClient())
	ctx, _ := utiltesting.ContextWithLog(t)
	for _, cq := range clusterQueues {
		if err := cache.AddClusterQueue(ctx, cq); err != nil {
			t.Errorf("failed to add clusterQueue %s", cq.Name)
		}
	}

	gotCQs := cache.MatchingClusterQueues(map[string]string{"dep": "eng"})
	if diff := cmp.Diff(wantCQs, gotCQs); diff != "" {
		t.Errorf("Wrong ClusterQueues (-want,+got):\n%s", diff)
	}
}

// TestMatchingClusterQueuesAfterUpdate covers ClusterQueues that remain in the
// hierarchy manager after an update error or while their Cohort is cyclic.
func TestMatchingClusterQueuesAfterUpdate(t *testing.T) {
	addCohortCycle := func(t *testing.T, cache *Cache) {
		t.Helper()
		if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("cycle-a").Parent("cycle-b").Obj()); err != nil {
			t.Fatal(err)
		}
		if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("cycle-b").Parent("cycle-a").Obj()); err == nil {
			t.Fatal("Expected failure when cycle")
		}
	}

	cases := map[string]struct {
		setup       func(*testing.T, *Cache)
		wantMatch   []map[string]string
		wantNoMatch []map[string]string
	}{
		"add into cyclic cohort applies the configured selector": {
			setup: func(t *testing.T, cache *Cache) {
				ctx, _ := utiltesting.ContextWithLog(t)
				addCohortCycle(t, cache)
				cq := utiltestingapi.MakeClusterQueue("cq").
					Cohort("cycle-a").
					NamespaceSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"team": "eng"}}).
					Obj()
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Adding ClusterQueue to cyclic Cohort: %v", err)
				}
			},
			wantMatch:   []map[string]string{{"team": "eng"}},
			wantNoMatch: []map[string]string{{"team": "ops"}},
		},
		"update into cyclic cohort applies the new selector": {
			setup: func(t *testing.T, cache *Cache) {
				ctx, log := utiltesting.ContextWithLog(t)
				cq := utiltestingapi.MakeClusterQueue("cq").
					NamespaceSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"team": "eng"}}).
					Obj()
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatal(err)
				}
				addCohortCycle(t, cache)
				updated := utiltestingapi.MakeClusterQueue("cq").
					Cohort("cycle-a").
					NamespaceSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"team": "ops"}}).
					Obj()
				if err := cache.UpdateClusterQueue(log, updated); err != nil {
					t.Fatalf("Updating ClusterQueue into cyclic Cohort: %v", err)
				}
			},
			wantMatch:   []map[string]string{{"team": "ops"}},
			wantNoMatch: []map[string]string{{"team": "eng"}},
		},
		"add with an unparsable selector matches no Namespace": {
			setup: func(t *testing.T, cache *Cache) {
				ctx, _ := utiltesting.ContextWithLog(t)
				cq := utiltestingapi.MakeClusterQueue("cq").
					NamespaceSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"team": "not a valid label value"}}).
					Obj()
				if err := cache.AddClusterQueue(ctx, cq); err == nil {
					t.Fatal("Expected failure when adding cq with an unparsable selector")
				}
			},
			wantNoMatch: []map[string]string{nil, {"team": "eng"}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cache := New(utiltesting.NewFakeClient())
			tc.setup(t, cache)

			for _, nsLabels := range tc.wantMatch {
				want := sets.New[kueue.ClusterQueueReference]("cq")
				if diff := cmp.Diff(want, cache.MatchingClusterQueues(nsLabels)); diff != "" {
					t.Errorf("MatchingClusterQueues(%v) returned unexpected ClusterQueues (-want,+got):\n%s", nsLabels, diff)
				}
			}
			for _, nsLabels := range tc.wantNoMatch {
				want := sets.New[kueue.ClusterQueueReference]()
				if diff := cmp.Diff(want, cache.MatchingClusterQueues(nsLabels)); diff != "" {
					t.Errorf("MatchingClusterQueues(%v) returned unexpected ClusterQueues (-want,+got):\n%s", nsLabels, diff)
				}
			}
		})
	}
}

// TestWaitForPodsReadyCancelled ensures that the WaitForPodsReady call does not block when the context is closed.
func TestWaitForPodsReadyCancelled(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ctx, _ := utiltesting.ContextWithLog(t)
	cache := New(utiltesting.NewFakeClient(), WithPodsReadyTracking(true))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	log := ctrl.LoggerFrom(ctx)

	go cache.CleanUpOnContext(ctx)

	cq := kueue.ClusterQueue{
		Name: "one",
	}
	if err := cache.AddClusterQueue(ctx, &cq); err != nil {
		t.Fatalf("Failed adding clusterQueue: %v", err)
	}

	wl := utiltestingapi.MakeWorkload("a", "").ReserveQuotaAt(&kueue.Admission{
		ClusterQueue: "one",
	}, now).Obj()
	if added := cache.AddOrUpdateWorkload(t.Context(), log, wl); !added {
		t.Fatalf("workload %s/%s could not be added to the cache", wl.Namespace, wl.Name)
	}

	if cache.PodsReadyForAllAdmittedWorkloads(log) {
		t.Fatalf("Unexpected that all admitted workloads are in PodsReady condition")
	}

	// cancel the context so that the WaitForPodsReady is returns
	go cancel()

	cache.WaitForPodsReady(ctx)
}

// TestCachePodsReadyForAllAdmittedWorkloads verifies the condition used to determine whether to wait
func TestCachePodsReadyForAllAdmittedWorkloads(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	clusterQueues := []kueue.ClusterQueue{
		{
			Name: "one",
		},
		{
			Name: "two",
		},
	}

	cl := utiltesting.NewFakeClient()

	tests := map[string]struct {
		setup     func(log logr.Logger, cache *Cache) error
		operation func(log logr.Logger, cache *Cache) error
		wantReady bool
	}{
		"empty cache": {
			operation: func(log logr.Logger, cache *Cache) error { return nil },
			wantReady: true,
		},
		"add Workload without PodsReady condition": {
			operation: func(log logr.Logger, cache *Cache) error {
				wl := utiltestingapi.MakeWorkload("a", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Obj()
				cache.AddOrUpdateWorkload(t.Context(), log, wl)
				return nil
			},
			wantReady: false,
		},
		"add Workload with PodsReady=False": {
			operation: func(log logr.Logger, cache *Cache) error {
				wl := utiltestingapi.MakeWorkload("a", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Condition(metav1.Condition{
					Type:   kueue.WorkloadPodsReady,
					Status: metav1.ConditionFalse,
				}).Obj()
				cache.AddOrUpdateWorkload(t.Context(), log, wl)
				return nil
			},
			wantReady: false,
		},
		"add Workload with PodsReady=True": {
			operation: func(log logr.Logger, cache *Cache) error {
				wl := utiltestingapi.MakeWorkload("a", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Condition(metav1.Condition{
					Type:   kueue.WorkloadPodsReady,
					Status: metav1.ConditionTrue,
				}).Obj()
				cache.AddOrUpdateWorkload(t.Context(), log, wl)
				return nil
			},
			wantReady: true,
		},
		"update workload to have PodsReady=True": {
			setup: func(log logr.Logger, cache *Cache) error {
				wl := utiltestingapi.MakeWorkload("a", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Obj()
				cache.AddOrUpdateWorkload(t.Context(), log, wl)
				return nil
			},
			operation: func(log logr.Logger, cache *Cache) error {
				wl := cache.hm.ClusterQueue("one").Workloads["/a"].Obj
				newWl := wl.DeepCopy()
				apimeta.SetStatusCondition(&newWl.Status.Conditions, metav1.Condition{
					Type:   kueue.WorkloadPodsReady,
					Status: metav1.ConditionTrue,
				})
				if !cache.AddOrUpdateWorkload(t.Context(), log, newWl) {
					return errors.New("failed to update workload")
				}
				return nil
			},
			wantReady: true,
		},
		"update workload to have PodsReady=False": {
			setup: func(log logr.Logger, cache *Cache) error {
				wl := utiltestingapi.MakeWorkload("a", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Condition(metav1.Condition{
					Type:   kueue.WorkloadPodsReady,
					Status: metav1.ConditionTrue,
				}).Obj()
				cache.AddOrUpdateWorkload(t.Context(), log, wl)
				return nil
			},
			operation: func(log logr.Logger, cache *Cache) error {
				wl := cache.hm.ClusterQueue("one").Workloads["/a"].Obj
				newWl := wl.DeepCopy()
				apimeta.SetStatusCondition(&newWl.Status.Conditions, metav1.Condition{
					Type:   kueue.WorkloadPodsReady,
					Status: metav1.ConditionFalse,
				})
				if !cache.AddOrUpdateWorkload(t.Context(), log, newWl) {
					return errors.New("failed to update workload")
				}
				return nil
			},
			wantReady: false,
		},
		"update second workload to have PodsReady=True": {
			setup: func(log logr.Logger, cache *Cache) error {
				wl1 := utiltestingapi.MakeWorkload("a", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Condition(metav1.Condition{
					Type:   kueue.WorkloadPodsReady,
					Status: metav1.ConditionTrue,
				}).Obj()
				cache.AddOrUpdateWorkload(t.Context(), log, wl1)
				wl2 := utiltestingapi.MakeWorkload("b", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "two",
				}, now).Obj()
				cache.AddOrUpdateWorkload(t.Context(), log, wl2)
				return nil
			},
			operation: func(log logr.Logger, cache *Cache) error {
				wl2 := cache.hm.ClusterQueue("two").Workloads["/b"].Obj
				newWl2 := wl2.DeepCopy()
				apimeta.SetStatusCondition(&newWl2.Status.Conditions, metav1.Condition{
					Type:   kueue.WorkloadPodsReady,
					Status: metav1.ConditionTrue,
				})
				if !cache.AddOrUpdateWorkload(t.Context(), log, newWl2) {
					return errors.New("failed to update workload")
				}
				return nil
			},
			wantReady: true,
		},
		"delete workload with PodsReady=False": {
			setup: func(log logr.Logger, cache *Cache) error {
				wl := utiltestingapi.MakeWorkload("a", "").ReserveQuotaAt(&kueue.Admission{
					ClusterQueue: "one",
				}, now).Condition(metav1.Condition{
					Type:   kueue.WorkloadPodsReady,
					Status: metav1.ConditionFalse,
				}).Obj()
				cache.AddOrUpdateWorkload(t.Context(), log, wl)
				return nil
			},
			operation: func(log logr.Logger, cache *Cache) error {
				wl := cache.hm.ClusterQueue("one").Workloads["/a"].Obj
				return cache.DeleteWorkload(log, workload.Key(wl))
			},
			wantReady: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cache := New(cl, WithPodsReadyTracking(true))
			ctx, log := utiltesting.ContextWithLog(t)

			for _, c := range clusterQueues {
				if err := cache.AddClusterQueue(ctx, &c); err != nil {
					t.Fatalf("Failed adding clusterQueue: %v", err)
				}
			}
			if tc.setup != nil {
				if err := tc.setup(log, cache); err != nil {
					t.Errorf("Unexpected error during setup: %q", err)
				}
			}
			if err := tc.operation(log, cache); err != nil {
				t.Errorf("Unexpected error during operation: %q", err)
			}
			gotReady := cache.PodsReadyForAllAdmittedWorkloads(log)
			if diff := cmp.Diff(tc.wantReady, gotReady); diff != "" {
				t.Errorf("Unexpected response about workloads without pods ready (-want,+got):\n%s", diff)
			}
			// verify that the WaitForPodsReady is non-blocking when podsReadyForAllAdmittedWorkloads returns true
			if gotReady {
				cache.WaitForPodsReady(ctx)
			}
		})
	}
}

// TestIsAddedCheckWorkload verifies if workload is correctly returned from cache
func TestIsAddedCheckWorkload(t *testing.T) {
	tests := map[string]struct {
		clusterQueues map[string]*clusterQueue
		workload      workload.Info
		expected      bool
	}{
		"Workload is Admitted": {
			clusterQueues: map[string]*clusterQueue{
				"ClusterQueue1": {
					Name: "ClusterQueue1",
					Workloads: map[workload.Reference]*workload.Info{"workload_namespace/workload_name": {
						Obj: &kueue.Workload{
							Name:      "workload_name",
							Namespace: "workload_namespace",
						},
					}},
				}},
			workload: workload.Info{
				ClusterQueue: "ClusterQueue1",
				Obj: &kueue.Workload{
					Name:      "workload_name",
					Namespace: "workload_namespace",
				},
			},
			expected: true,
		},
		"Workload is not Admitted": {
			clusterQueues: map[string]*clusterQueue{
				"ClusterQueue1": {
					Name: "ClusterQueue1",
					Workloads: map[workload.Reference]*workload.Info{"workload_namespace2/workload_name2": {
						Obj: &kueue.Workload{
							Name:      "workload_name2",
							Namespace: "workload_namespace2",
						},
					}},
				}},

			workload: workload.Info{
				ClusterQueue: "ClusterQueue1",
				Obj: &kueue.Workload{
					Name:      "workload_name",
					Namespace: "workload_namespace",
				},
			},
			expected: false,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cache := New(utiltesting.NewFakeClient())
			for _, cq := range tc.clusterQueues {
				cache.hm.AddClusterQueue(cq)
			}
			if cache.IsAdded(tc.workload) != tc.expected {
				t.Error("Unexpected response")
			}
		})
	}
}

func TestUpdateWorkloadIfUnchanged(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "10").Obj(),
			*utiltestingapi.MakeFlavorQuotas("spot").Resource(corev1.ResourceCPU, "10").Obj(),
		).
		Obj()
	baseWl := utiltestingapi.MakeWorkload("wl", "ns").
		PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "1").Obj())
	onDemandWl := baseWl.Clone().
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment("main").
				Assignment(corev1.ResourceCPU, "on-demand", "1").
				Obj()).
			Obj(), now)
	spotWl := baseWl.Clone().
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment("main").
				Assignment(corev1.ResourceCPU, "spot", "1").
				Obj()).
			Obj(), now)

	cases := map[string]struct {
		cached *kueue.Workload
		// deleteClusterQueue removes the ClusterQueue and its workload assignment after seeding.
		deleteClusterQueue bool
		// recreateClusterQueue adds the removed ClusterQueue back, which lists no workloads from the empty client.
		recreateClusterQueue bool
		// staleAssignment seeds an inconsistent mapping to exercise defensive update guards.
		staleAssignment bool
		update          *kueue.Workload
		wantUpdated     bool
		wantRemoved     bool
		wantRV          string
		wantUsage       resources.FlavorResourceQuantities
	}{
		"same resourceVersion replaces the cached workload": {
			cached:      onDemandWl.Clone().ResourceVersion("1").Obj(),
			update:      spotWl.Clone().ResourceVersion("1").Obj(),
			wantUpdated: true,
			wantRV:      "1",
			wantUsage: resources.FlavorResourceQuantities{
				{Flavor: "spot", Resource: corev1.ResourceCPU}: resources.NewAmount(1000),
			},
		},
		"different resourceVersion leaves the cached workload unchanged": {
			cached:      onDemandWl.Clone().ResourceVersion("2").Obj(),
			update:      spotWl.Clone().ResourceVersion("1").Obj(),
			wantUpdated: false,
			wantRV:      "2",
			wantUsage: resources.FlavorResourceQuantities{
				{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(1000),
			},
		},
		"workload not in the cache is not added": {
			update:      spotWl.Clone().ResourceVersion("1").Obj(),
			wantUpdated: false,
		},
		"workload from a removed ClusterQueue is not re-added": {
			cached:             onDemandWl.Clone().ResourceVersion("1").Obj(),
			deleteClusterQueue: true,
			update:             spotWl.Clone().ResourceVersion("1").Obj(),
			wantUpdated:        false,
		},
		"workload from a re-created ClusterQueue that misses it is not added": {
			cached:               onDemandWl.Clone().ResourceVersion("1").Obj(),
			deleteClusterQueue:   true,
			recreateClusterQueue: true,
			update:               spotWl.Clone().ResourceVersion("1").Obj(),
			wantUpdated:          false,
		},
		"stale assignment to a removed ClusterQueue is left unchanged": {
			cached:             onDemandWl.Clone().ResourceVersion("1").Obj(),
			deleteClusterQueue: true,
			staleAssignment:    true,
			update:             spotWl.Clone().ResourceVersion("1").Obj(),
			wantUpdated:        false,
		},
		"stale assignment to a re-created ClusterQueue that misses it is left unchanged": {
			cached:               onDemandWl.Clone().ResourceVersion("1").Obj(),
			deleteClusterQueue:   true,
			recreateClusterQueue: true,
			staleAssignment:      true,
			update:               spotWl.Clone().ResourceVersion("1").Obj(),
			wantUpdated:          false,
		},
		"admission naming a ClusterQueue that is not in the cache leaves the cached workload unchanged": {
			cached: onDemandWl.Clone().ResourceVersion("1").Obj(),
			update: baseWl.Clone().ResourceVersion("1").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("missing").
					PodSets(utiltestingapi.MakePodSetAssignment("main").
						Assignment(corev1.ResourceCPU, "spot", "1").
						Obj()).
					Obj(), now).
				Obj(),
			wantUpdated: false,
			wantRV:      "1",
			wantUsage: resources.FlavorResourceQuantities{
				{Flavor: "on-demand", Resource: corev1.ResourceCPU}: resources.NewAmount(1000),
			},
		},
		"same resourceVersion without a quota reservation removes the workload": {
			cached:      onDemandWl.Clone().ResourceVersion("1").Obj(),
			update:      baseWl.Clone().ResourceVersion("1").Obj(),
			wantUpdated: false,
			wantRemoved: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			if err := cache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
			}
			if tc.cached != nil && !cache.AddOrUpdateWorkload(ctx, log, tc.cached) {
				t.Fatal("Failed to seed the workload in the cache")
			}
			if tc.deleteClusterQueue {
				cache.DeleteClusterQueue(cq)
			}
			if tc.recreateClusterQueue {
				if err := cache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
					t.Fatalf("Re-inserting clusterQueue %s in cache: %v", cq.Name, err)
				}
			}
			if tc.staleAssignment {
				cache.workloadAssignedQueues[workload.Key(tc.update)] = kueue.ClusterQueueReference(cq.Name)
			}

			if got := cache.UpdateWorkloadIfUnchanged(ctx, log, tc.update); got != tc.wantUpdated {
				t.Errorf("UpdateWorkloadIfUnchanged() = %t, want %t", got, tc.wantUpdated)
			}

			if tc.recreateClusterQueue {
				if _, found := cache.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name)).Workloads[workload.Key(tc.update)]; found {
					t.Error("The workload is in the ClusterQueue cache, want it absent")
				}
				if got, assigned := cache.workloadAssignedQueues[workload.Key(tc.update)]; assigned != tc.staleAssignment || assigned && got != kueue.ClusterQueueReference(cq.Name) {
					t.Errorf("The workload assignment is %q (present=%t), want present=%t", got, assigned, tc.staleAssignment)
				}
				return
			}
			if tc.deleteClusterQueue {
				if got, assigned := cache.workloadAssignedQueues[workload.Key(tc.update)]; assigned != tc.staleAssignment || assigned && got != kueue.ClusterQueueReference(cq.Name) {
					t.Errorf("The workload assignment is %q (present=%t), want present=%t", got, assigned, tc.staleAssignment)
				}
				if cache.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name)) != nil {
					t.Error("UpdateWorkloadIfUnchanged added back the removed ClusterQueue")
				}
				return
			}
			cachedCQ := cache.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name))
			cachedWl, found := cachedCQ.Workloads[workload.Key(tc.update)]
			if tc.cached == nil || tc.wantRemoved {
				if found {
					t.Error("The workload is in the ClusterQueue cache, want it absent")
				}
				if _, assigned := cache.workloadAssignedQueues[workload.Key(tc.update)]; assigned {
					t.Error("The workload is assigned to a ClusterQueue, want it unassigned")
				}
				return
			}
			if !found {
				t.Fatal("The workload is missing from the cache")
			}
			if cachedWl.Obj.ResourceVersion != tc.wantRV {
				t.Errorf("Cached workload has resourceVersion %q, want %q", cachedWl.Obj.ResourceVersion, tc.wantRV)
			}
			if diff := cmp.Diff(tc.wantUsage, cachedCQ.resourceNode.Usage, cmp.Comparer(equalFlavorResourceQuantitiesIgnoringZero)); diff != "" {
				t.Errorf("Unexpected ClusterQueue usage (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestDeleteWorkloadIfUnchanged(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "10").Obj()).
		Obj()
	baseWl := utiltestingapi.MakeWorkload("wl", "ns").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("cq", "on-demand", now)

	cases := map[string]struct {
		cached *kueue.Workload
		// deleteClusterQueue removes the ClusterQueue, then seeds a stale workload assignment.
		deleteClusterQueue bool
		delete             *kueue.Workload
		wantDeleted        bool
	}{
		"same resourceVersion removes the cached workload": {
			cached:      baseWl.Clone().ResourceVersion("1").Obj(),
			delete:      baseWl.Clone().ResourceVersion("1").Obj(),
			wantDeleted: true,
		},
		"different resourceVersion leaves the cached workload": {
			cached: baseWl.Clone().ResourceVersion("2").Obj(),
			delete: baseWl.Clone().ResourceVersion("1").Obj(),
		},
		"workload not in the cache is ignored": {
			delete: baseWl.Clone().ResourceVersion("1").Obj(),
		},
		"stale assignment to a removed ClusterQueue is ignored": {
			cached:             baseWl.Clone().ResourceVersion("1").Obj(),
			deleteClusterQueue: true,
			delete:             baseWl.Clone().ResourceVersion("1").Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			if err := cache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
			}
			if tc.cached != nil && !cache.AddOrUpdateWorkload(ctx, log, tc.cached) {
				t.Fatal("Failed to seed the workload in the cache")
			}
			if tc.deleteClusterQueue {
				cache.DeleteClusterQueue(cq)
				// Deletion clears assignments; recreate the stale mapping to exercise the guard.
				cache.workloadAssignedQueues[workload.Key(tc.delete)] = kueue.ClusterQueueReference(cq.Name)
			}

			if got := cache.DeleteWorkloadIfUnchanged(log, tc.delete); got != tc.wantDeleted {
				t.Errorf("DeleteWorkloadIfUnchanged() = %t, want %t", got, tc.wantDeleted)
			}

			wlKey := workload.Key(tc.delete)
			_, assigned := cache.workloadAssignedQueues[wlKey]
			if wantAssigned := tc.cached != nil && !tc.wantDeleted; assigned != wantAssigned {
				t.Errorf("The workload is assigned to a ClusterQueue = %t, want %t", assigned, wantAssigned)
			}
			if tc.deleteClusterQueue {
				return
			}
			_, found := cache.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name)).Workloads[wlKey]
			if wantFound := tc.cached != nil && !tc.wantDeleted; found != wantFound {
				t.Errorf("The workload is in the ClusterQueue cache = %t, want %t", found, wantFound)
			}
		})
	}
}

func equalFlavorResourceQuantitiesIgnoringZero(a, b resources.FlavorResourceQuantities) bool {
	if len(b) > len(a) {
		a, b = b, a
	}
	for k, av := range a {
		if av.Cmp(b[k]) != 0 {
			return false
		}
	}
	return true
}

func messageOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestClusterQueuesUsingAdmissionChecks(t *testing.T) {
	checks := []*kueue.AdmissionCheck{
		utiltestingapi.MakeAdmissionCheck("ac1").Obj(),
		utiltestingapi.MakeAdmissionCheck("ac2").Obj(),
		utiltestingapi.MakeAdmissionCheck("ac3").Obj(),
	}

	fooCq := utiltestingapi.MakeClusterQueue("fooCq").
		AdmissionChecks("ac1").
		Obj()
	barCq := utiltestingapi.MakeClusterQueue("barCq").Obj()
	fizzCq := utiltestingapi.MakeClusterQueue("fizzCq").
		AdmissionChecks("ac1", "ac2").
		Obj()
	strategyCq := utiltestingapi.MakeClusterQueue("strategyCq").
		AdmissionCheckStrategy(
			*utiltestingapi.MakeAdmissionCheckStrategyRule("ac1").Obj(),
			*utiltestingapi.MakeAdmissionCheckStrategyRule("ac3").Obj()).
		Obj()

	cases := map[string]struct {
		clusterQueues              []*kueue.ClusterQueue
		wantInUseClusterQueueNames []kueue.ClusterQueueReference
		check                      kueue.AdmissionCheckReference
	}{
		"single clusterQueue with check in use": {
			clusterQueues:              []*kueue.ClusterQueue{fooCq},
			wantInUseClusterQueueNames: []kueue.ClusterQueueReference{kueue.ClusterQueueReference(fooCq.Name)},
			check:                      "ac1",
		},
		"single clusterQueue with AdmissionCheckStrategy in use": {
			clusterQueues:              []*kueue.ClusterQueue{strategyCq},
			wantInUseClusterQueueNames: []kueue.ClusterQueueReference{kueue.ClusterQueueReference(strategyCq.Name)},
			check:                      "ac3",
		},
		"single clusterQueue with no checks": {
			clusterQueues: []*kueue.ClusterQueue{barCq},
			check:         "ac1",
		},
		"multiple clusterQueues with checks in use": {
			clusterQueues: []*kueue.ClusterQueue{
				fooCq,
				barCq,
				fizzCq,
				strategyCq,
			},
			wantInUseClusterQueueNames: []kueue.ClusterQueueReference{
				kueue.ClusterQueueReference(fooCq.Name),
				kueue.ClusterQueueReference(fizzCq.Name),
				kueue.ClusterQueueReference(strategyCq.Name),
			},
			check: "ac1",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			for _, check := range checks {
				cache.AddOrUpdateAdmissionCheck(log, check)
			}
			for _, cq := range tc.clusterQueues {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Errorf("failed to add clusterQueue %s", cq.Name)
				}
			}

			cqs := cache.ClusterQueuesUsingAdmissionCheck(tc.check)
			if diff := cmp.Diff(tc.wantInUseClusterQueueNames, cqs, cmpopts.SortSlices(func(a, b kueue.ClusterQueueReference) bool {
				return a < b
			})); len(diff) != 0 {
				t.Errorf("Unexpected AdmissionCheck is in use by clusterQueues (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestClusterQueueReadiness(t *testing.T) {
	baseFlavor := utiltestingapi.MakeResourceFlavor("flavor1").Obj()
	baseCheck := utiltestingapi.MakeAdmissionCheck("check1").Active(metav1.ConditionTrue).Obj()
	baseQueue := utiltestingapi.MakeClusterQueue("queue1").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(baseFlavor.Name).
				Resource(corev1.ResourceCPU, "10", "10").Obj()).
		AdmissionChecks(kueue.AdmissionCheckReference(baseCheck.Name)).
		Obj()

	cases := map[string]struct {
		clusterQueues    []*kueue.ClusterQueue
		resourceFlavors  []*kueue.ResourceFlavor
		admissionChecks  []*kueue.AdmissionCheck
		clusterQueueName kueue.ClusterQueueReference
		terminate        bool
		wantStatus       metav1.ConditionStatus
		wantReason       string
		wantMessage      string
		wantActive       bool
		wantTerminating  bool
	}{
		"queue not found": {
			clusterQueueName: "queue1",
			wantStatus:       metav1.ConditionFalse,
			wantReason:       "NotFound",
			wantMessage:      "ClusterQueue not found",
		},
		"flavor not found": {
			clusterQueues:    []*kueue.ClusterQueue{baseQueue},
			admissionChecks:  []*kueue.AdmissionCheck{baseCheck},
			clusterQueueName: "queue1",
			wantStatus:       metav1.ConditionFalse,
			wantReason:       "FlavorNotFound",
			wantMessage:      "Can't admit new workloads: references missing ResourceFlavor(s): flavor1.",
		},
		"check not found": {
			clusterQueues:    []*kueue.ClusterQueue{baseQueue},
			resourceFlavors:  []*kueue.ResourceFlavor{baseFlavor},
			clusterQueueName: "queue1",
			wantStatus:       metav1.ConditionFalse,
			wantReason:       "AdmissionCheckNotFound",
			wantMessage:      "Can't admit new workloads: references missing AdmissionCheck(s): check1.",
		},
		"check inactive": {
			clusterQueues:    []*kueue.ClusterQueue{baseQueue},
			resourceFlavors:  []*kueue.ResourceFlavor{baseFlavor},
			admissionChecks:  []*kueue.AdmissionCheck{utiltestingapi.MakeAdmissionCheck("check1").Obj()},
			clusterQueueName: "queue1",
			wantStatus:       metav1.ConditionFalse,
			wantReason:       "AdmissionCheckInactive",
			wantMessage:      "Can't admit new workloads: references inactive AdmissionCheck(s): check1.",
		},
		"flavor and check not found": {
			clusterQueues:    []*kueue.ClusterQueue{baseQueue},
			clusterQueueName: "queue1",
			wantStatus:       metav1.ConditionFalse,
			wantReason:       "FlavorNotFound",
			wantMessage:      "Can't admit new workloads: references missing ResourceFlavor(s): flavor1, references missing AdmissionCheck(s): check1.",
		},
		"terminating": {
			clusterQueues:    []*kueue.ClusterQueue{baseQueue},
			admissionChecks:  []*kueue.AdmissionCheck{baseCheck},
			resourceFlavors:  []*kueue.ResourceFlavor{baseFlavor},
			clusterQueueName: "queue1",
			terminate:        true,
			wantStatus:       metav1.ConditionFalse,
			wantReason:       "Terminating",
			wantMessage:      "Can't admit new workloads; clusterQueue is terminating",
			wantTerminating:  true,
		},
		"ready": {
			clusterQueues:    []*kueue.ClusterQueue{baseQueue},
			admissionChecks:  []*kueue.AdmissionCheck{baseCheck},
			resourceFlavors:  []*kueue.ResourceFlavor{baseFlavor},
			clusterQueueName: "queue1",
			wantStatus:       metav1.ConditionTrue,
			wantReason:       "Ready",
			wantMessage:      "Can admit new workloads",
			wantActive:       true,
		},
		"stopped": {
			clusterQueues:    []*kueue.ClusterQueue{utiltestingapi.MakeClusterQueue("queue1").StopPolicy(kueue.HoldAndDrain).Obj()},
			clusterQueueName: "queue1",
			wantStatus:       metav1.ConditionFalse,
			wantReason:       "Stopped",
			wantMessage:      "Can't admit new workloads: is stopped.",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			for _, rf := range tc.resourceFlavors {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}
			for _, ac := range tc.admissionChecks {
				cache.AddOrUpdateAdmissionCheck(log, ac)
			}
			for _, cq := range tc.clusterQueues {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Errorf("failed to add clusterQueue %q: %v", cq.Name, err)
				}
			}

			if tc.terminate {
				cache.TerminateClusterQueue(tc.clusterQueueName)
			}

			gotStatus, gotReason, gotMessage := cache.ClusterQueueReadiness(tc.clusterQueueName)

			if diff := cmp.Diff(tc.wantStatus, gotStatus); len(diff) != 0 {
				t.Errorf("Unexpected status (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantReason, gotReason); len(diff) != 0 {
				t.Errorf("Unexpected reason (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantMessage, gotMessage); len(diff) != 0 {
				t.Errorf("Unexpected message (-want,+got):\n%s", diff)
			}

			if gotActive := cache.ClusterQueueActive(tc.clusterQueueName); gotActive != tc.wantActive {
				t.Errorf("Unexpected active state %v", gotActive)
			}

			if gotTerminating := cache.ClusterQueueTerminating(tc.clusterQueueName); gotTerminating != tc.wantTerminating {
				t.Errorf("Unexpected terminating state %v", gotTerminating)
			}
		})
	}
}

// Lendable is derived from SubtreeQuota. These subtests assert how SubtreeQuota
// propagates, and Lendable is asserted directly in TestCohortLendable,
// TestSnapshotCarriesLendable and TestDeleteCohortUpdatesAncestorSubtreeQuota.
var ignoreLendable = cmpopts.IgnoreFields(resourceNode{}, "Lendable")

func TestCohortCycles(t *testing.T) {
	testCases := map[string]struct {
		initialCohorts      []*kueue.Cohort
		cyclicCohorts       []*kueue.Cohort
		cohort              *kueue.Cohort
		wantErr             error
		wantBeforeResources map[kueue.CohortReference]resourceNode
		wantAfterResources  map[kueue.CohortReference]resourceNode
	}{
		"self cycle": {
			cohort:  utiltestingapi.MakeCohort("cohort").Parent("cohort").Obj(),
			wantErr: ErrCohortHasCycle,
		},
		"simple cycle A->B->C->A": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-a").Parent("cohort-b").Obj(),
				utiltestingapi.MakeCohort("cohort-b").Parent("cohort-c").Obj(),
			},
			cohort:  utiltestingapi.MakeCohort("cohort-c").Parent("cohort-a").Obj(),
			wantErr: ErrCohortHasCycle,
		},
		"no cycle - linear hierarchy": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-a").Parent("cohort-b").Obj(),
				utiltestingapi.MakeCohort("cohort-b").Parent("cohort-c").Obj(),
			},
			cohort: utiltestingapi.MakeCohort("cohort-d").Parent("cohort-a").Obj(),
		},
		"no cycle - independent trees": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root1").Obj(),
				utiltestingapi.MakeCohort("root2").Obj(),
			},
			cohort: utiltestingapi.MakeCohort("cohort").Parent("root1").Obj(),
		},
		"update cohort to create cycle fails": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-a").Parent("cohort-b").Obj(),
				utiltestingapi.MakeCohort("cohort-b").Obj(),
			},
			cohort:  utiltestingapi.MakeCohort("cohort-b").Parent("cohort-a").Obj(),
			wantErr: ErrCohortHasCycle,
		},
		"cohort switching cohorts updates both cohort trees": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root1").Obj(),
				utiltestingapi.MakeCohort("root2").Obj(),
				utiltestingapi.MakeCohort("cohort").Parent("root1").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10").Obj()).Obj(),
			},
			wantBeforeResources: map[kueue.CohortReference]resourceNode{
				"root1": {
					Quotas: map[resources.FlavorResource]ResourceQuota{},
					SubtreeQuota: resources.FlavorResourceQuantities{
						{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
					},
					Usage: resources.FlavorResourceQuantities{},
				},
				"root2": {
					Quotas:       map[resources.FlavorResource]ResourceQuota{},
					SubtreeQuota: resources.FlavorResourceQuantities{},
					Usage:        resources.FlavorResourceQuantities{},
				},
			},
			cohort: utiltestingapi.MakeCohort("cohort").Parent("root2").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10").Obj()).Obj(),
			wantAfterResources: map[kueue.CohortReference]resourceNode{
				"root1": {
					Quotas:       map[resources.FlavorResource]ResourceQuota{},
					SubtreeQuota: resources.FlavorResourceQuantities{},
					Usage:        resources.FlavorResourceQuantities{},
				},
				"root2": {
					Quotas: map[resources.FlavorResource]ResourceQuota{},
					SubtreeQuota: resources.FlavorResourceQuantities{
						{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
					},
					Usage: resources.FlavorResourceQuantities{},
				},
			},
		},
		"cohort leaving cohort with cycle successfully updates new cohort": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			cyclicCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cycle-root").Parent("cycle-root").Obj(),
				utiltestingapi.MakeCohort("cohort").Parent("cycle-root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10").Obj()).Obj(),
			},
			cohort: utiltestingapi.MakeCohort("cohort").Parent("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10").Obj()).Obj(),
			wantAfterResources: map[kueue.CohortReference]resourceNode{
				"root": {
					Quotas: map[resources.FlavorResource]ResourceQuota{},
					SubtreeQuota: resources.FlavorResourceQuantities{
						{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
					},
					Usage: resources.FlavorResourceQuantities{},
				},
			},
		},
		"cohort joining cohort with cycle successfully updates old cohort": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("cohort").Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10").Obj()).Obj(),
			},
			cyclicCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cycle-root").Parent("cycle-root").Obj(),
			},
			wantBeforeResources: map[kueue.CohortReference]resourceNode{
				"root": {
					Quotas: map[resources.FlavorResource]ResourceQuota{},
					SubtreeQuota: resources.FlavorResourceQuantities{
						{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
					},
					Usage: resources.FlavorResourceQuantities{},
				},
			},
			cohort: utiltestingapi.MakeCohort("cohort").Parent("cycle-root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10").Obj()).Obj(),
			wantErr: ErrCohortHasCycle,
			wantAfterResources: map[kueue.CohortReference]resourceNode{
				"root": {
					Quotas:       map[resources.FlavorResource]ResourceQuota{},
					SubtreeQuota: resources.FlavorResourceQuantities{},
					Usage:        resources.FlavorResourceQuantities{},
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cache := New(utiltesting.NewFakeClient())

			assertResources := func(when string, wantMap map[kueue.CohortReference]resourceNode) {
				t.Helper()
				for cohortName, wantResource := range wantMap {
					cohort := cache.hm.Cohort(cohortName)
					if cohort == nil {
						t.Fatalf("%s: cohort %q not found", when, cohortName)
					}
					if diff := cmp.Diff(wantResource, cohort.getResourceNode(), ignoreLendable); diff != "" {
						t.Errorf("%s: unexpected resource for cohort %q (-want,+got):\n%s", when, cohortName, diff)
					}
				}
			}

			for _, cohort := range tc.initialCohorts {
				if err := cache.AddOrUpdateCohort(cohort); err != nil {
					t.Fatalf("setup failed to add initial cohort %q: %v", cohort.Name, err)
				}
			}
			for _, cohort := range tc.cyclicCohorts {
				if err := cache.AddOrUpdateCohort(cohort); !errors.Is(err, ErrCohortHasCycle) {
					t.Fatalf("setup expected ErrCohortHasCycle for cohort %q, got: %v", cohort.Name, err)
				}
			}

			assertResources("before update", tc.wantBeforeResources)

			err := cache.AddOrUpdateCohort(tc.cohort)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Unexpected error (-want/+got)\n%s", diff)
			}

			assertResources("after update", tc.wantAfterResources)
		})
	}
}

func TestCohortCyclesWithClusterQueue(t *testing.T) {
	type cqReadiness struct {
		Status metav1.ConditionStatus
		Reason string
	}

	testCases := map[string]struct {
		initialCohorts      []*kueue.Cohort
		cyclicCohorts       []*kueue.Cohort
		initialCQ           *kueue.ClusterQueue
		wantBeforeReadiness *cqReadiness
		wantBeforeResources map[kueue.CohortReference]resourceNode
		updateCQ            *kueue.ClusterQueue
		deleteCohort        kueue.CohortReference
		wantAfterReadiness  *cqReadiness
		wantAfterResources  map[kueue.CohortReference]resourceNode
	}{
		"add clusterqueue succeeds when cohort has no cycle": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort").Obj(),
			},
			initialCQ: utiltestingapi.MakeClusterQueue("cq").Cohort("cohort").Obj(),
			wantBeforeReadiness: &cqReadiness{
				Status: metav1.ConditionTrue,
				Reason: kueue.ClusterQueueActiveReasonReady,
			},
		},
		"clusterqueue becomes inactive until cohort cycle is resolved": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-a").Parent("cohort-b").Obj(),
				utiltestingapi.MakeCohort("cohort-b").Parent("cohort-c").Obj(),
			},
			cyclicCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-c").Parent("cohort-a").Obj(),
			},
			initialCQ: utiltestingapi.MakeClusterQueue("cq").Cohort("cohort-a").Obj(),
			wantBeforeReadiness: &cqReadiness{
				Status: metav1.ConditionFalse,
				Reason: kueue.ClusterQueueActiveReasonCohortCycleDetected,
			},
			deleteCohort: "cohort-c",
			wantAfterReadiness: &cqReadiness{
				Status: metav1.ConditionTrue,
				Reason: kueue.ClusterQueueActiveReasonReady,
			},
		},
		"clusterqueue leaving cohort with cycle successfully updates new cohort": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10").Obj(),
					).Obj(),
			},
			cyclicCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cycle").Parent("cycle").Obj(),
			},
			initialCQ: utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "5").Obj(),
				).Cohort("cycle").Obj(),
			updateCQ: utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "5").Obj(),
				).Cohort("cohort").Obj(),
			wantAfterResources: map[kueue.CohortReference]resourceNode{
				"cohort": {
					Quotas: map[resources.FlavorResource]ResourceQuota{
						{Flavor: "arm", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(10_000)},
					},
					SubtreeQuota: resources.FlavorResourceQuantities{
						{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(15_000),
					},
					Usage: resources.FlavorResourceQuantities{},
				},
			},
		},
		"clusterqueue joining cohort with cycle successfully updates old cohort": {
			initialCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10").Obj(),
					).Obj(),
			},
			cyclicCohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cycle").Parent("cycle").Obj(),
			},
			initialCQ: utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "5").Obj(),
				).Cohort("cohort").Obj(),
			wantBeforeResources: map[kueue.CohortReference]resourceNode{
				"cohort": {
					Quotas: map[resources.FlavorResource]ResourceQuota{
						{Flavor: "arm", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(10_000)},
					},
					SubtreeQuota: resources.FlavorResourceQuantities{
						{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(15_000),
					},
					Usage: resources.FlavorResourceQuantities{},
				},
			},
			updateCQ: utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "5").Obj(),
				).Cohort("cycle").Obj(),
			wantAfterResources: map[kueue.CohortReference]resourceNode{
				"cohort": {
					Quotas: map[resources.FlavorResource]ResourceQuota{
						{Flavor: "arm", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(10_000)},
					},
					SubtreeQuota: resources.FlavorResourceQuantities{
						{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
					},
					Usage: resources.FlavorResourceQuantities{},
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cache := New(utiltesting.NewFakeClient())
			ctx, log := utiltesting.ContextWithLog(t)

			assertReadiness := func(when string, cqName kueue.ClusterQueueReference, want *cqReadiness) {
				t.Helper()
				if want == nil {
					return
				}
				gotStatus, gotReason, _ := cache.ClusterQueueReadiness(cqName)
				if diff := cmp.Diff(*want, cqReadiness{Status: gotStatus, Reason: gotReason}); diff != "" {
					t.Errorf("Unexpected readiness %s (-want,+got):\n%s", when, diff)
				}
			}

			assertResources := func(when string, wantMap map[kueue.CohortReference]resourceNode) {
				t.Helper()
				for cohortName, wantResource := range wantMap {
					cohort := cache.hm.Cohort(cohortName)
					if cohort == nil {
						t.Fatalf("%s: cohort %q not found", when, cohortName)
					}
					if diff := cmp.Diff(wantResource, cohort.getResourceNode(), ignoreLendable); diff != "" {
						t.Errorf("%s: unexpected resource for cohort %q (-want,+got):\n%s", when, cohortName, diff)
					}
				}
			}

			for _, cohort := range tc.initialCohorts {
				if err := cache.AddOrUpdateCohort(cohort); err != nil {
					t.Fatalf("setup failed to add initial cohort %q: %v", cohort.Name, err)
				}
			}
			for _, cohort := range tc.cyclicCohorts {
				if err := cache.AddOrUpdateCohort(cohort); !errors.Is(err, ErrCohortHasCycle) {
					t.Fatalf("setup expected ErrCohortHasCycle for cohort %q, got: %v", cohort.Name, err)
				}
			}

			if err := cache.AddClusterQueue(ctx, tc.initialCQ); err != nil {
				t.Fatalf("Adding ClusterQueue %q: %v", tc.initialCQ.Name, err)
			}

			cqName := kueue.ClusterQueueReference(tc.initialCQ.Name)
			assertReadiness("before operation", cqName, tc.wantBeforeReadiness)
			assertResources("before operation", tc.wantBeforeResources)

			if tc.updateCQ != nil {
				if err := cache.UpdateClusterQueue(log, tc.updateCQ); err != nil {
					t.Fatalf("Updating ClusterQueue %q: %v", tc.updateCQ.Name, err)
				}
			}
			if tc.deleteCohort != "" {
				cache.DeleteCohort(tc.deleteCohort)
			}

			assertReadiness("after operation", cqName, tc.wantAfterReadiness)
			assertResources("after operation", tc.wantAfterResources)
		})
	}
}

func TestCohortCyclesResyncGaugeMetrics(t *testing.T) {
	// AddOrUpdateCohort returns an error when a cycle is formed, but the cycle edge
	// is already stored in the hierarchy manager before the error is returned.
	// ResyncGaugeMetrics must not call getRootUnsafe() on cohorts that are part of
	// a cycle, as that would cause infinite recursion and a stack overflow panic.
	_, log := utiltesting.ContextWithLog(t)
	cache := New(utiltesting.NewFakeClient())

	cohortA := utiltestingapi.MakeCohort("cohort-a").Parent("cohort-b").Obj()
	if err := cache.AddOrUpdateCohort(cohortA); err != nil {
		t.Fatalf("Adding Cohort %q: %v", cohortA.Name, err)
	}
	cohortB := utiltestingapi.MakeCohort("cohort-b").Parent("cohort-a").Obj()
	if err := cache.AddOrUpdateCohort(cohortB); !errors.Is(err, ErrCohortHasCycle) {
		t.Fatalf("Creating Cohort cycle: got error %v, want %v", err, ErrCohortHasCycle)
	}

	// Must not panic with a goroutine stack overflow.
	cache.ResyncGaugeMetrics(log)
}

func TestCohortCycleRequiredGuards(t *testing.T) {
	ctx, log := utiltesting.ContextWithLog(t)
	cache := New(utiltesting.NewFakeClient(), WithFairSharing(true), WithResourceMetrics(true))
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())

	for _, cohort := range []*kueue.Cohort{
		utiltestingapi.MakeCohort("root").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
			Obj(),
		utiltestingapi.MakeCohort("parent").Parent("root").Obj(),
		utiltestingapi.MakeCohort("child").Parent("parent").Obj(),
	} {
		if err := cache.AddOrUpdateCohort(cohort); err != nil {
			t.Fatalf("Adding Cohort %q: %v", cohort.Name, err)
		}
	}

	cq := utiltestingapi.MakeClusterQueue("cq").
		Cohort("parent").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
		Obj()
	if err := cache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Adding ClusterQueue: %v", err)
	}

	now := time.Now().Truncate(time.Second)
	wl := utiltestingapi.MakeWorkload("wl", "default").
		Request(corev1.ResourceCPU, "1").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
				Assignment(corev1.ResourceCPU, "default", "1").
				Obj()).
			Obj(), now).
		Obj()
	if added := cache.AddOrUpdateWorkload(t.Context(), log, wl); !added {
		t.Fatal("Workload was not added")
	}

	if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("parent").Parent("child").Obj()); !errors.Is(err, ErrCohortHasCycle) {
		t.Fatalf("Creating Cohort cycle: got error %v, want %v", err, ErrCohortHasCycle)
	}

	if updated := cache.AddOrUpdateWorkload(t.Context(), log, wl.DeepCopy()); !updated {
		t.Fatal("Workload was not updated during cycle")
	}
	if _, err := cache.Usage(cq); err != nil {
		t.Fatalf("Getting ClusterQueue usage during cycle: %v", err)
	}
	cache.ResyncClusterQueueGaugeMetrics("cq")
}

func TestDeleteCohortUpdatesAncestorSubtreeQuota(t *testing.T) {
	mustAddCohort := func(t *testing.T, cache *Cache, cohort *kueue.Cohort) {
		t.Helper()
		if err := cache.AddOrUpdateCohort(cohort); err != nil {
			t.Fatal(err)
		}
	}

	testCases := map[string]struct {
		setup      func(*testing.T, *Cache)
		deleteName kueue.CohortReference
		wantBefore map[kueue.CohortReference]resources.FlavorResourceQuantities
		wantAfter  map[kueue.CohortReference]resources.FlavorResourceQuantities
	}{
		"deleting child cohort updates parent SubtreeQuota": {
			setup: func(t *testing.T, cache *Cache) {
				mustAddCohort(t, cache, utiltestingapi.MakeCohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj())
				mustAddCohort(t, cache, utiltestingapi.MakeCohort("child").
					Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj()).
					Obj())
			},
			deleteName: "child",
			wantBefore: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"root": {
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(15_000),
				},
			},
			wantAfter: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"root": {
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
				},
			},
		},
		"deleting grandchild cohort updates all ancestors SubtreeQuota": {
			setup: func(t *testing.T, cache *Cache) {
				mustAddCohort(t, cache, utiltestingapi.MakeCohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj())
				mustAddCohort(t, cache, utiltestingapi.MakeCohort("mid").
					Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj()).
					Obj())
				mustAddCohort(t, cache, utiltestingapi.MakeCohort("leaf").
					Parent("mid").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj()).
					Obj())
			},
			deleteName: "leaf",
			wantBefore: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"mid": {
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(8_000),
				},
				"root": {
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(18_000),
				},
			},
			wantAfter: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"mid": {
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(5_000),
				},
				"root": {
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(15_000),
				},
			},
		},
		"deleting cohort with children updates parent SubtreeQuota": {
			setup: func(t *testing.T, cache *Cache) {
				ctx, _ := utiltesting.ContextWithLog(t)
				mustAddCohort(t, cache, utiltestingapi.MakeCohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj())
				mustAddCohort(t, cache, utiltestingapi.MakeCohort("mid").
					Parent("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "5").Obj()).
					Obj())

				if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").
					Cohort("mid").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "7").Obj()).
					Obj()); err != nil {
					t.Fatal(err)
				}
			},
			deleteName: "mid",
			wantBefore: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"root": {
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(22_000),
				},
			},
			wantAfter: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"root": {
					{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
				},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			cache := New(utiltesting.NewFakeClient())
			tc.setup(t, cache)

			// Fair sharing reads Lendable without recomputing it, so it has to track
			// SubtreeQuota through every mutation. DeleteCohort is the interesting
			// one, because the deleted cohort can survive when a child still
			// references it.
			assertLendableInSync := func(when string) {
				t.Helper()
				for cohortName, cohort := range cache.hm.Cohorts() {
					if diff := cmp.Diff(computeLendable(cohort), cohort.resourceNode.Lendable, cmp.Comparer(resources.Equal)); diff != "" {
						t.Errorf("%s deletion, %s lendable is stale (-fresh,+stored):\n%s", when, cohortName, diff)
					}
				}
			}

			for cohortName, wantSubtreeQuota := range tc.wantBefore {
				if diff := cmp.Diff(wantSubtreeQuota, cache.hm.Cohort(cohortName).getResourceNode().SubtreeQuota); diff != "" {
					t.Errorf("before deletion, %s unexpected SubtreeQuota (-want,+got):\n%s", cohortName, diff)
				}
			}
			assertLendableInSync("before")

			cache.DeleteCohort(tc.deleteName)

			for cohortName, wantSubtreeQuota := range tc.wantAfter {
				if diff := cmp.Diff(wantSubtreeQuota, cache.hm.Cohort(cohortName).getResourceNode().SubtreeQuota); diff != "" {
					t.Errorf("after deletion, %s unexpected SubtreeQuota (-want,+got):\n%s", cohortName, diff)
				}
			}
			assertLendableInSync("after")
		})
	}
}

func TestClusterQueuesInCohortTree(t *testing.T) {
	cohorts := []*kueue.Cohort{
		utiltestingapi.MakeCohort("root").Obj(),
		utiltestingapi.MakeCohort("left").Parent("root").Obj(),
		utiltestingapi.MakeCohort("right").Parent("root").Obj(),
		utiltestingapi.MakeCohort("other").Obj(),
		utiltestingapi.MakeCohort("cycle-a").Parent("cycle-b").Obj(),
		utiltestingapi.MakeCohort("cycle-b").Parent("cycle-a").Obj(),
	}
	cqs := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("cq-left").Cohort("left").Obj(),
		utiltestingapi.MakeClusterQueue("cq-right").Cohort("right").Obj(),
		utiltestingapi.MakeClusterQueue("cq-root").Cohort("root").Obj(),
		utiltestingapi.MakeClusterQueue("cq-other").Cohort("other").Obj(),
		utiltestingapi.MakeClusterQueue("cq-cycle").Cohort("cycle-a").Obj(),
	}
	ctx, _ := utiltesting.ContextWithLog(t)
	cache := New(utiltesting.NewClientBuilder().Build())
	for _, cohort := range cohorts {
		_ = cache.AddOrUpdateCohort(cohort)
	}
	for _, cq := range cqs {
		if err := cache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("adding ClusterQueue %s: %v", cq.Name, err)
		}
	}
	testCases := map[kueue.CohortReference][]kueue.ClusterQueueReference{
		"left":    {"cq-left", "cq-right", "cq-root"},
		"root":    {"cq-left", "cq-right", "cq-root"},
		"other":   {"cq-other"},
		"cycle-a": {"cq-cycle"},
		"missing": nil,
	}
	for cohort, want := range testCases {
		t.Run(string(cohort), func(t *testing.T) {
			got := cache.ClusterQueuesInCohortTree(cohort)
			if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b kueue.ClusterQueueReference) bool { return a < b })); diff != "" {
				t.Fatalf("Unexpected ClusterQueues (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestClusterQueueAncestors(t *testing.T) {
	testCases := map[string]struct {
		cohorts       []*kueue.Cohort
		cq            *kueue.ClusterQueue
		wantAncestors []kueue.CohortReference
		wantErr       error
	}{
		"without cohort": {
			cq: utiltestingapi.MakeClusterQueue("cq").Obj(),
		},
		"cohort not found": {
			cq: utiltestingapi.MakeClusterQueue("cq").Cohort("root").Obj(),
		},
		"one level": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			cq:            utiltestingapi.MakeClusterQueue("cq").Cohort("root").Obj(),
			wantAncestors: []kueue.CohortReference{},
		},
		"two level": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("right").Parent("root").Obj(),
			},
			cq:            utiltestingapi.MakeClusterQueue("cq").Cohort("left").Obj(),
			wantAncestors: []kueue.CohortReference{"left"},
		},
		"three levels": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("first-left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("first-right").Parent("root").Obj(),
				utiltestingapi.MakeCohort("second-left").Parent("first-left").Obj(),
				utiltestingapi.MakeCohort("second-right").Parent("first-left").Obj(),
			},
			cq:            utiltestingapi.MakeClusterQueue("cq").Cohort("second-left").Obj(),
			wantAncestors: []kueue.CohortReference{"second-left", "first-left"},
		},
		"with cycle": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Parent("second-right").Obj(),
				utiltestingapi.MakeCohort("first-left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("first-right").Parent("root").Obj(),
				utiltestingapi.MakeCohort("second-left").Parent("first-left").Obj(),
				utiltestingapi.MakeCohort("second-right").Parent("first-left").Obj(),
			},
			cq:      utiltestingapi.MakeClusterQueue("cq").Cohort("second-left").Obj(),
			wantErr: ErrCohortHasCycle,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			client := utiltesting.NewClientBuilder().Build()
			cache := New(client)
			for _, cohort := range tc.cohorts {
				_ = cache.AddOrUpdateCohort(cohort)
			}

			gotAncestors, gotErr := cache.ClusterQueueAncestors(tc.cq)

			if diff := cmp.Diff(tc.wantAncestors, gotAncestors); diff != "" {
				t.Fatalf("Unexpected ancestors (-want/+got)\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("Unexpected error (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestWorkloadAncestors(t *testing.T) {
	testCases := map[string]struct {
		cohorts       []*kueue.Cohort
		cqs           []*kueue.ClusterQueue
		wl            *kueue.Workload
		wantAncestors []kueue.CohortReference
		wantErr       error
	}{
		"workload is nil": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Cohort("root").Obj(),
			},
			wl:            nil,
			wantAncestors: nil,
			wantErr:       nil,
		},
		"not admitted workload": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Cohort("root").Obj(),
			},
			wl:            utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).Obj(),
			wantAncestors: nil,
			wantErr:       nil,
		},
		"clusterqueue not found": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Cohort("root").Obj(),
			},
			wl: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				Admission(utiltestingapi.MakeAdmission("invalid").Obj()).
				Obj(),
			wantAncestors: nil,
			wantErr:       nil,
		},
		"clusterqueue doesn't have parent": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Obj(),
			},
			wl: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				Admission(utiltestingapi.MakeAdmission("cq").Obj()).
				Obj(),
			wantAncestors: nil,
			wantErr:       nil,
		},
		"one level": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Cohort("root").Obj(),
			},
			wl: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				Admission(utiltestingapi.MakeAdmission("cq").Obj()).
				Obj(),
			wantAncestors: []kueue.CohortReference{"root"},
			wantErr:       nil,
		},
		"two level": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("right").Parent("root").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Cohort("left").Obj(),
			},
			wl: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				Admission(utiltestingapi.MakeAdmission("cq").Obj()).
				Obj(),
			wantAncestors: []kueue.CohortReference{"left", "root"},
			wantErr:       nil,
		},
		"three levels": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("first-left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("first-right").Parent("root").Obj(),
				utiltestingapi.MakeCohort("second-left").Parent("first-left").Obj(),
				utiltestingapi.MakeCohort("second-right").Parent("first-left").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Cohort("second-left").Obj(),
			},
			wl: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				Admission(utiltestingapi.MakeAdmission("cq").Obj()).
				Obj(),
			wantAncestors: []kueue.CohortReference{"second-left", "first-left", "root"},
			wantErr:       nil,
		},
		"with cycle": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Parent("second-right").Obj(),
				utiltestingapi.MakeCohort("first-left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("first-right").Parent("root").Obj(),
				utiltestingapi.MakeCohort("second-left").Parent("first-left").Obj(),
				utiltestingapi.MakeCohort("second-right").Parent("first-left").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Cohort("second-left").Obj(),
			},
			wl: utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
				Admission(utiltestingapi.MakeAdmission("cq").Obj()).
				Obj(),
			wantAncestors: nil,
			wantErr:       ErrCohortHasCycle,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, _ := utiltesting.ContextWithLog(t)

			client := utiltesting.NewClientBuilder().Build()
			cache := New(client)
			for _, cohort := range tc.cohorts {
				_ = cache.AddOrUpdateCohort(cohort)
			}
			for _, cq := range tc.cqs {
				_ = cache.AddClusterQueue(ctx, cq)
			}

			gotAncestors, gotErr := cache.workloadAncestors(tc.wl)

			if diff := cmp.Diff(tc.wantAncestors, gotAncestors); diff != "" {
				t.Fatalf("Unexpected ancestors (-want/+got)\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("Unexpected error (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestAncestors(t *testing.T) {
	testCases := map[string]struct {
		cohorts       []*kueue.Cohort
		cohortName    kueue.CohortReference
		wantAncestors []kueue.CohortReference
		wantErr       error
	}{
		"without cohort": {
			cohortName: "",
		},
		"cohort not found": {
			cohortName: "root",
		},
		"one level": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
			},
			cohortName:    "root",
			wantAncestors: []kueue.CohortReference{"root"},
		},
		"two level": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("right").Parent("root").Obj(),
			},
			cohortName:    "left",
			wantAncestors: []kueue.CohortReference{"left", "root"},
		},
		"three levels": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Obj(),
				utiltestingapi.MakeCohort("first-left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("first-right").Parent("root").Obj(),
				utiltestingapi.MakeCohort("second-left").Parent("first-left").Obj(),
				utiltestingapi.MakeCohort("second-right").Parent("first-left").Obj(),
			},
			cohortName:    "second-left",
			wantAncestors: []kueue.CohortReference{"second-left", "first-left", "root"},
		},
		"with cycle": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("root").Parent("second-right").Obj(),
				utiltestingapi.MakeCohort("first-left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("first-right").Parent("root").Obj(),
				utiltestingapi.MakeCohort("second-left").Parent("first-left").Obj(),
				utiltestingapi.MakeCohort("second-right").Parent("first-left").Obj(),
			},
			cohortName: "second-left",
			wantErr:    ErrCohortHasCycle,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			client := utiltesting.NewClientBuilder().Build()
			cache := New(client)
			for _, cohort := range tc.cohorts {
				_ = cache.AddOrUpdateCohort(cohort)
			}

			gotAncestors, gotErr := cache.ancestors(tc.cohortName)

			if diff := cmp.Diff(tc.wantAncestors, gotAncestors); diff != "" {
				t.Fatalf("Unexpected ancestors (-want/+got)\n%s", diff)
			}

			if diff := cmp.Diff(tc.wantErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("Unexpected error (-want/+got)\n%s", diff)
			}
		})
	}
}

func TestLocalQueueCustomMetricLabelsRace(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	defer metrics.InitMetricVectors(nil)

	customLabels := metrics.NewCustomLabels([]configapi.ControllerMetricsCustomLabel{{Name: "team"}})
	cache := New(
		utiltesting.NewFakeClient(),
		WithCustomLabels(customLabels),
		WithLocalQueueMetrics(&metrics.LocalQueueMetricsConfig{
			Enabled:       true,
			QueueSelector: labels.Everything(),
		}),
	)

	if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
		t.Fatalf("Failed to add cluster queue: %v", err)
	}

	oldLQ := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Label("team", "alpha").Obj()
	if err := cache.AddLocalQueue(oldLQ); err != nil {
		t.Fatalf("Failed to add local queue: %v", err)
	}

	lqRef := queue.NewLocalQueueReference("ns", kueue.LocalQueueName("lq"))
	start := make(chan struct{})
	var wg sync.WaitGroup

	wg.Go(func() {
		<-start
		prev := oldLQ
		for i := range 10000 {
			next := prev.DeepCopy()
			next.Labels = map[string]string{"team": "alpha"}
			if i%2 == 0 {
				next.Labels["team"] = "beta"
			}
			if err := cache.UpdateLocalQueue(prev, next); err != nil {
				t.Errorf("Failed to update local queue: %v", err)
				return
			}
			prev = next
		}
	})

	wg.Go(func() {
		<-start
		for range 10000 {
			cache.ResyncLocalQueueGaugeMetrics(kueue.ClusterQueueReference("cq"), lqRef)
		}
	})

	close(start)
	wg.Wait()
}

func TestLogWorkloadUpdateErr(t *testing.T) {
	cases := map[string]struct {
		err        error
		wantLines  int
		wantError  bool
		wantReason string
	}{
		"no error logs nothing": {},
		"missing ClusterQueue is not an error": {
			err:        ErrCqNotFound,
			wantLines:  1,
			wantReason: ErrCqNotFound.Error(),
		},
		"other errors are errors": {
			err:       errors.New("boom"),
			wantLines: 1,
			wantError: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var entries []map[string]any
			log := funcr.NewJSON(func(obj string) {
				entry := make(map[string]any)
				if err := json.Unmarshal([]byte(obj), &entry); err != nil {
					t.Errorf("Failed to parse log entry %q: %v", obj, err)
					return
				}
				entries = append(entries, entry)
			}, funcr.Options{Verbosity: 2})
			logWorkloadUpdateErr(log, tc.err)
			if len(entries) != tc.wantLines {
				t.Fatalf("Unexpected log lines (-want,+got): %d, %d: %v", tc.wantLines, len(entries), entries)
			}
			for _, e := range entries {
				_, isError := e["error"]
				if isError != tc.wantError {
					t.Errorf("Logged at error level = %v, want %v: %v", isError, tc.wantError, e)
				}
				if tc.wantReason != "" && e["reason"] != tc.wantReason {
					t.Errorf("Unexpected reason: got %v, want %q", e["reason"], tc.wantReason)
				}
			}
		})
	}
}

func TestWorkloadUpdatesLogMissingClusterQueueAtInfo(t *testing.T) {
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "10").Obj()).
		Obj()
	makeWorkload := func(clusterQueue kueue.ClusterQueueReference) *kueue.Workload {
		return utiltestingapi.MakeWorkload("wl", "ns").
			ResourceVersion("1").
			PodSets(*utiltestingapi.MakePodSet("main", 1).Request(corev1.ResourceCPU, "1").Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission(clusterQueue).
				PodSets(utiltestingapi.MakePodSetAssignment("main").
					Assignment(corev1.ResourceCPU, "on-demand", "1").
					Obj()).
				Obj(), time.Now()).
			Obj()
	}
	cases := map[string]struct {
		seed   bool
		update func(ctx context.Context, cache *Cache, log logr.Logger) bool
	}{
		"AddOrUpdateWorkload": {
			update: func(ctx context.Context, cache *Cache, log logr.Logger) bool {
				return cache.AddOrUpdateWorkload(ctx, log, makeWorkload("missing"))
			},
		},
		"UpdateWorkloadIfUnchanged": {
			seed: true,
			update: func(ctx context.Context, cache *Cache, log logr.Logger) bool {
				return cache.UpdateWorkloadIfUnchanged(ctx, log, makeWorkload("missing"))
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, seedLog := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			if err := cache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
			}
			if tc.seed && !cache.AddOrUpdateWorkload(ctx, seedLog, makeWorkload("cq")) {
				t.Fatal("Failed to seed the workload in the cache")
			}
			var entries []map[string]any
			log := funcr.NewJSON(func(obj string) {
				entry := make(map[string]any)
				if err := json.Unmarshal([]byte(obj), &entry); err != nil {
					t.Errorf("Failed to parse log entry %q: %v", obj, err)
					return
				}
				if entry["reason"] == ErrCqNotFound.Error() || entry["msg"] == "Updating workload in cache" {
					entries = append(entries, entry)
				}
			}, funcr.Options{Verbosity: 2})
			if tc.update(ctx, cache, log) {
				t.Error("The update stored a workload whose ClusterQueue is missing")
			}
			if len(entries) != 1 {
				t.Fatalf("Got %d missing-ClusterQueue or error entries, want 1: %v", len(entries), entries)
			}
			if _, isError := entries[0]["error"]; isError {
				t.Errorf("Missing ClusterQueue logged at error level: %v", entries[0])
			}
			if v, _ := entries[0]["level"].(float64); v != 2 {
				t.Errorf("Missing ClusterQueue logged at V(%v), want V(2): %v", entries[0]["level"], entries[0])
			}
		})
	}
}
