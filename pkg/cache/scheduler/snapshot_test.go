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
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/hierarchy"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/constants"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/util/resourcegroups"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingalpha "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingdra "sigs.k8s.io/kueue/pkg/util/testingjobs/dra"
	"sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

var snapCmpOpts = cmp.Options{
	cmpopts.EquateEmpty(),
	cmpopts.IgnoreUnexported(hierarchy.Cohort[*ClusterQueueSnapshot, *CohortSnapshot]{}),
	cmpopts.IgnoreUnexported(hierarchy.ClusterQueue[*CohortSnapshot]{}),
	cmpopts.IgnoreUnexported(hierarchy.Manager[*ClusterQueueSnapshot, *CohortSnapshot]{}),
	cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
	cmpopts.IgnoreFields(Snapshot{}, "ShallowSimulator", "DeepSimulator", "NativeNodeEvaluator", "DRAChecker", "hostnameLeafTASFlavors", "nodesSnapshot", "candidateOrderCache", "residualTASPods"),
	cmpopts.IgnoreFields(ClusterQueueSnapshot{}, "released"),
}

func TestSnapshot(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	now := time.Now().Truncate(time.Second)
	testCases := map[string]struct {
		cqs        []*kueue.ClusterQueue
		cohorts    []*kueue.Cohort
		rfs        []*kueue.ResourceFlavor
		topologies []*kueue.Topology
		wls        []*kueue.Workload
		// nodes are synced into the TAS cache before the snapshot.
		nodes []*corev1.Node
		// tasFlavorUsage records raw TAS usage on a flavor before the snapshot.
		tasFlavorUsage map[kueue.ResourceFlavorReference][]workload.TopologyDomainRequests
		// relabeledFlavors are reapplied after tasFlavorUsage, moving a flavor off
		// the nodes its usage was recorded on.
		relabeledFlavors []*kueue.ResourceFlavor
		wantSnapshot     Snapshot
		// wantTASUsage asserts per-flavor domain usage (and that none was skipped).
		wantTASUsage map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests
		// featureGates set per case before the snapshot is taken.
		featureGates map[featuregate.Feature]bool
	}{
		"empty": {},
		"independent clusterQueues": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Obj(),
				utiltestingapi.MakeClusterQueue("b").Obj(),
			},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("alpha", "").
					ReserveQuotaAt(&kueue.Admission{ClusterQueue: "a"}, now).Obj(),
				utiltestingapi.MakeWorkload("beta", "").
					ReserveQuotaAt(&kueue.Admission{ClusterQueue: "b"}, now).Obj(),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
						"a": {
							Name:                          "a",
							NamespaceSelector:             labels.Everything(),
							Status:                        active,
							FlavorFungibility:             defaultFlavorFungibility,
							AllocatableResourceGeneration: 1,
							Workloads: map[workload.Reference]*workload.Info{
								"/alpha": workload.NewInfo(log,
									utiltestingapi.MakeWorkload("alpha", "").
										ReserveQuotaAt(&kueue.Admission{ClusterQueue: "a"}, now).Obj()),
							},
							Preemption: defaultPreemption,
							FairWeight: defaultWeight,
						},
						"b": {
							Name:                          "b",
							NamespaceSelector:             labels.Everything(),
							Status:                        active,
							FlavorFungibility:             defaultFlavorFungibility,
							AllocatableResourceGeneration: 1,
							Workloads: map[workload.Reference]*workload.Info{
								"/beta": workload.NewInfo(log,
									utiltestingapi.MakeWorkload("beta", "").
										ReserveQuotaAt(&kueue.Admission{ClusterQueue: "b"}, now).Obj()),
							},
							Preemption: defaultPreemption,
							FairWeight: defaultWeight,
						},
					},
				),
			},
		},
		"inactive clusterQueues": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("flavor-nonexistent-cq").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("nonexistent-flavor").
						Resource(corev1.ResourceCPU, "100").Obj()).
					Obj(),
			},
			wantSnapshot: Snapshot{
				InactiveClusterQueueSets: sets.New[kueue.ClusterQueueReference]("flavor-nonexistent-cq"),
			},
		},
		"resourceFlavors": {
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("demand").
					NodeLabel("a", "b").
					NodeLabel("instance", "demand").
					Obj(),
				utiltestingapi.MakeResourceFlavor("spot").
					NodeLabel("c", "d").
					NodeLabel("instance", "spot").
					Obj(),
				utiltestingapi.MakeResourceFlavor("default").Obj(),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{},
				),
				ResourceFlavors: map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
					"demand": utiltestingapi.MakeResourceFlavor("demand").
						NodeLabel("a", "b").
						NodeLabel("instance", "demand").
						Obj(),
					"spot": utiltestingapi.MakeResourceFlavor("spot").
						NodeLabel("c", "d").
						NodeLabel("instance", "spot").
						Obj(),
					"default": utiltestingapi.MakeResourceFlavor("default").Obj(),
				},
			},
		},
		"cohort": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("borrowing").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("demand").Resource(corev1.ResourceCPU, "100").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").Resource(corev1.ResourceCPU, "200").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("borrowing").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("spot").Resource(corev1.ResourceCPU, "100").Obj(),
					).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").Resource("example.com/gpu", "50").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("c").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "100").Obj(),
					).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("demand").NodeLabel("instance", "demand").Obj(),
				utiltestingapi.MakeResourceFlavor("spot").NodeLabel("instance", "spot").Obj(),
				utiltestingapi.MakeResourceFlavor("default").Obj(),
			},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("alpha", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
						Request(corev1.ResourceCPU, "2").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "demand", "10000m").Count(5).Obj()).Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload("beta", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
						Request(corev1.ResourceCPU, "1").
						Request("example.com/gpu", "2").
						Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("b").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "5000m").
							Assignment("example.com/gpu", "default", "10").
							Count(5).
							Obj()).
						Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload("gamma", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
						Request(corev1.ResourceCPU, "1").
						Request("example.com/gpu", "1").
						Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("b").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "5000m").
							Assignment("example.com/gpu", "default", "5").
							Count(5).
							Obj()).
						Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload("sigma", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
						Request(corev1.ResourceCPU, "1").
						Obj(),
					).
					Obj(),
			},
			wantSnapshot: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "borrowing",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
							{Flavor: "spot", Resource: corev1.ResourceCPU}:   resources.NewAmount(10_000),
							{Flavor: "default", Resource: "example.com/gpu"}: resources.NewAmount(15),
						},
						SubtreeQuota: resources.FlavorResourceQuantities{
							{Flavor: "demand", Resource: corev1.ResourceCPU}: resources.NewAmount(100_000),
							{Flavor: "spot", Resource: corev1.ResourceCPU}:   resources.NewAmount(300_000),
							{Flavor: "default", Resource: "example.com/gpu"}: resources.NewAmount(50),
						},
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"borrowing": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"a": {
								Name:                          "a",
								AllocatableResourceGeneration: 2,
								ResourceGroups: []resourcegroups.ResourceGroup{
									{
										CoveredResources: sets.New(corev1.ResourceCPU),
										Flavors:          []kueue.ResourceFlavorReference{"demand", "spot"},
									},
								},
								ResourceNode: resourceNode{
									Quotas: map[resources.FlavorResource]ResourceQuota{
										{Flavor: "demand", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(100_000)},
										{Flavor: "spot", Resource: corev1.ResourceCPU}:   {Nominal: resources.NewAmount(200_000)},
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "demand", Resource: "cpu"}: resources.NewAmount(100_000),
										{Flavor: "spot", Resource: "cpu"}:   resources.NewAmount(200_000),
									},
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "demand", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
								FlavorFungibility: defaultFlavorFungibility,
								Workloads: map[workload.Reference]*workload.Info{
									"/alpha": workload.NewInfo(log, utiltestingapi.MakeWorkload("alpha", "").
										PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
											Request(corev1.ResourceCPU, "2").Obj()).
										ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
											PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
												Assignment(corev1.ResourceCPU, "demand", "10000m").
												Count(5).
												Obj()).
											Obj(), now).
										Obj()),
								},
								Preemption:        defaultPreemption,
								FairWeight:        defaultWeight,
								NamespaceSelector: labels.Everything(),
								Status:            active,
							},
							"b": {
								Name:                          "b",
								AllocatableResourceGeneration: 1,
								ResourceGroups: []resourcegroups.ResourceGroup{
									{
										CoveredResources: sets.New(corev1.ResourceCPU),
										Flavors:          []kueue.ResourceFlavorReference{"spot"},
									},
									{
										CoveredResources: sets.New[corev1.ResourceName]("example.com/gpu"),
										Flavors:          []kueue.ResourceFlavorReference{"default"},
									},
								},
								ResourceNode: resourceNode{
									Quotas: map[resources.FlavorResource]ResourceQuota{
										{Flavor: "spot", Resource: corev1.ResourceCPU}:   {Nominal: resources.NewAmount(100_000)},
										{Flavor: "default", Resource: "example.com/gpu"}: {Nominal: resources.NewAmount(50)},
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "spot", Resource: "cpu"}:                resources.NewAmount(100_000),
										{Flavor: "default", Resource: "example.com/gpu"}: resources.NewAmount(50),
									},
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "spot", Resource: corev1.ResourceCPU}:   resources.NewAmount(10_000),
										{Flavor: "default", Resource: "example.com/gpu"}: resources.NewAmount(15),
									},
								},
								FlavorFungibility: defaultFlavorFungibility,
								Workloads: map[workload.Reference]*workload.Info{
									"/beta": workload.NewInfo(log, utiltestingapi.MakeWorkload("beta", "").
										PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
											Request(corev1.ResourceCPU, "1").
											Request("example.com/gpu", "2").
											Obj()).
										ReserveQuotaAt(utiltestingapi.MakeAdmission("b").
											PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
												Assignment(corev1.ResourceCPU, "spot", "5000m").
												Assignment("example.com/gpu", "default", "10").
												Count(5).
												Obj()).
											Obj(), now).
										Obj()),
									"/gamma": workload.NewInfo(log, utiltestingapi.MakeWorkload("gamma", "").
										PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
											Request(corev1.ResourceCPU, "1").
											Request("example.com/gpu", "1").
											Obj(),
										).
										ReserveQuotaAt(utiltestingapi.MakeAdmission("b").
											PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
												Assignment(corev1.ResourceCPU, "spot", "5000m").
												Assignment("example.com/gpu", "default", "5").
												Count(5).
												Obj()).
											Obj(), now).
										Obj()),
								},
								Preemption:        defaultPreemption,
								FairWeight:        defaultWeight,
								NamespaceSelector: labels.Everything(),
								Status:            active,
							},
							"c": {
								Name:                          "c",
								AllocatableResourceGeneration: 1,
								ResourceGroups: []resourcegroups.ResourceGroup{
									{
										CoveredResources: sets.New(corev1.ResourceCPU),
										Flavors:          []kueue.ResourceFlavorReference{"default"},
									},
								},
								ResourceNode: resourceNode{
									Quotas: map[resources.FlavorResource]ResourceQuota{
										{Flavor: "default", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(100_000)},
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: "cpu"}: resources.NewAmount(100_000),
									},
									Usage: resources.FlavorResourceQuantities{},
								},
								FlavorFungibility: defaultFlavorFungibility,
								Preemption:        defaultPreemption,
								FairWeight:        defaultWeight,
								NamespaceSelector: labels.Everything(),
								Status:            active,
							},
						},
					),
					ResourceFlavors: map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
						"demand":  utiltestingapi.MakeResourceFlavor("demand").NodeLabel("instance", "demand").Obj(),
						"spot":    utiltestingapi.MakeResourceFlavor("spot").NodeLabel("instance", "spot").Obj(),
						"default": utiltestingapi.MakeResourceFlavor("default").Obj(),
					},
				}
			}(),
		},
		"clusterQueues with preemption": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("with-preemption").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					}).Obj(),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
						"with-preemption": {
							Name:                          "with-preemption",
							NamespaceSelector:             labels.Everything(),
							AllocatableResourceGeneration: 1,
							Status:                        active,
							Workloads:                     map[workload.Reference]*workload.Info{},
							FlavorFungibility:             defaultFlavorFungibility,
							Preemption: kueue.ClusterQueuePreemption{
								ReclaimWithinCohort: kueue.PreemptionPolicyAny,
								WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
							},
							FairWeight: defaultWeight,
						},
					},
				),
			},
		},
		"clusterQueue with fair sharing weight": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("with-preemption").FairWeight(resource.MustParse("3")).Obj(),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
						"with-preemption": {
							Name:                          "with-preemption",
							NamespaceSelector:             labels.Everything(),
							AllocatableResourceGeneration: 1,
							Status:                        active,
							Workloads:                     map[workload.Reference]*workload.Info{},
							FlavorFungibility:             defaultFlavorFungibility,
							Preemption:                    defaultPreemption,
							FairWeight:                    3.0,
						},
					},
				),
			},
		},
		"clusterQueue with labels": {
			featureGates: map[featuregate.Feature]bool{features.ConfigurablePreemptions: true},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("with-labels").
					Label("env", "prod").
					Label("tier", "batch").
					Obj(),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
						"with-labels": {
							Name:                          "with-labels",
							Labels:                        map[string]string{"env": "prod", "tier": "batch"},
							NamespaceSelector:             labels.Everything(),
							AllocatableResourceGeneration: 1,
							Status:                        active,
							Workloads:                     map[workload.Reference]*workload.Info{},
							FlavorFungibility:             defaultFlavorFungibility,
							Preemption:                    defaultPreemption,
							FairWeight:                    defaultWeight,
						},
					},
				),
			},
		},
		"clusterQueue labels ignored when ConfigurablePreemptions is disabled": {
			featureGates: map[featuregate.Feature]bool{features.ConfigurablePreemptions: false},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("with-labels").
					Label("env", "prod").
					Label("tier", "batch").
					Obj(),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
						"with-labels": {
							Name:                          "with-labels",
							NamespaceSelector:             labels.Everything(),
							AllocatableResourceGeneration: 1,
							Status:                        active,
							Workloads:                     map[workload.Reference]*workload.Info{},
							FlavorFungibility:             defaultFlavorFungibility,
							Preemption:                    defaultPreemption,
							FairWeight:                    defaultWeight,
						},
					},
				),
			},
		},
		"lendingLimit with 2 clusterQueues and 2 flavors(whenCanBorrow: MayStopSearch)": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").
					Cohort("lending").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10", "", "5").Obj(),
						*utiltestingapi.MakeFlavorQuotas("x86").Resource(corev1.ResourceCPU, "20", "", "10").Obj(),
					).
					FlavorFungibility(defaultFlavorFungibility).
					Obj(),
				utiltestingapi.MakeClusterQueue("b").
					Cohort("lending").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10", "", "5").Obj(),
						*utiltestingapi.MakeFlavorQuotas("x86").Resource(corev1.ResourceCPU, "20", "", "10").Obj(),
					).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("arm").NodeLabel("arch", "arm").Obj(),
				utiltestingapi.MakeResourceFlavor("x86").NodeLabel("arch", "x86").Obj(),
			},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("alpha", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
						Request(corev1.ResourceCPU, "2").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "arm", "10000m").
							Count(5).
							Obj()).
						Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload("beta", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
						Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "arm", "5000m").
							Count(5).
							Obj()).
						Obj(), now).
					Obj(),
				utiltestingapi.MakeWorkload("gamma", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
						Request(corev1.ResourceCPU, "2").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "x86", "10000m").
							Count(5).
							Obj()).
						Obj(), now).
					Obj(),
			},
			wantSnapshot: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "lending",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
						},
						SubtreeQuota: resources.FlavorResourceQuantities{
							{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
							{Flavor: "x86", Resource: corev1.ResourceCPU}: resources.NewAmount(20_000),
						},
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"lending": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"a": {
								Name:                          "a",
								AllocatableResourceGeneration: 2,
								ResourceGroups: []resourcegroups.ResourceGroup{
									{
										CoveredResources: sets.New(corev1.ResourceCPU),
										Flavors:          []kueue.ResourceFlavorReference{"arm", "x86"},
									},
								},
								ResourceNode: resourceNode{
									Quotas: map[resources.FlavorResource]ResourceQuota{
										{Flavor: "arm", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(10_000), BorrowingLimit: nil, LendingLimit: new(resources.NewAmount(5_000))},
										{Flavor: "x86", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(20_000), BorrowingLimit: nil, LendingLimit: new(resources.NewAmount(10_000))},
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
										{Flavor: "x86", Resource: corev1.ResourceCPU}: resources.NewAmount(20_000),
									},
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(15_000),
										{Flavor: "x86", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								Workloads: map[workload.Reference]*workload.Info{
									"/alpha": workload.NewInfo(log, utiltestingapi.MakeWorkload("alpha", "").
										PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
											Request(corev1.ResourceCPU, "2").Obj()).
										ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
											PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
												Assignment(corev1.ResourceCPU, "arm", "10000m").
												Count(5).
												Obj()).
											Obj(), now).
										Obj()),
									"/beta": workload.NewInfo(log, utiltestingapi.MakeWorkload("beta", "").
										PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
											Request(corev1.ResourceCPU, "1").Obj()).
										ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
											PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
												Assignment(corev1.ResourceCPU, "arm", "5000m").
												Count(5).
												Obj()).
											Obj(), now).
										Obj()),
									"/gamma": workload.NewInfo(log, utiltestingapi.MakeWorkload("gamma", "").
										PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 5).
											Request(corev1.ResourceCPU, "2").Obj()).
										ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
											PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
												Assignment(corev1.ResourceCPU, "x86", "10000m").
												Count(5).
												Obj()).
											Obj(), now).
										Obj()),
								},
								Preemption:        defaultPreemption,
								NamespaceSelector: labels.Everything(),
								Status:            active,
							},
							"b": {
								Name:                          "b",
								AllocatableResourceGeneration: 1,
								ResourceGroups: []resourcegroups.ResourceGroup{
									{
										CoveredResources: sets.New(corev1.ResourceCPU),
										Flavors:          []kueue.ResourceFlavorReference{"arm", "x86"},
									},
								},
								ResourceNode: resourceNode{
									Quotas: map[resources.FlavorResource]ResourceQuota{
										{Flavor: "arm", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(10_000), BorrowingLimit: nil, LendingLimit: new(resources.NewAmount(5_000))},
										{Flavor: "x86", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(20_000), BorrowingLimit: nil, LendingLimit: new(resources.NewAmount(10_000))},
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
										{Flavor: "x86", Resource: corev1.ResourceCPU}: resources.NewAmount(20_000),
									},
									Usage: resources.FlavorResourceQuantities{},
								},
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								Preemption:        defaultPreemption,
								NamespaceSelector: labels.Everything(),
								Status:            active,
							},
						},
					),
					ResourceFlavors: map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
						"arm": utiltestingapi.MakeResourceFlavor("arm").NodeLabel("arch", "arm").Obj(),
						"x86": utiltestingapi.MakeResourceFlavor("x86").NodeLabel("arch", "x86").Obj(),
					},
				}
			}(),
		},
		"cohort provides resources": {
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("arm").Obj(),
				utiltestingapi.MakeResourceFlavor("x86").Obj(),
				utiltestingapi.MakeResourceFlavor("mips").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").
					Cohort("cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "7", "", "3").Obj(),
						*utiltestingapi.MakeFlavorQuotas("x86").Resource(corev1.ResourceCPU, "5").Obj(),
					).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "10").Obj(),
						*utiltestingapi.MakeFlavorQuotas("x86").Resource(corev1.ResourceCPU, "20").Obj(),
					).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("mips").Resource(corev1.ResourceCPU, "42").Obj(),
					).Obj(),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{
						"cohort": {
							Name: "cohort",
							ResourceNode: resourceNode{
								Quotas: map[resources.FlavorResource]ResourceQuota{
									{Flavor: "arm", Resource: corev1.ResourceCPU}:  {Nominal: resources.NewAmount(10_000), BorrowingLimit: nil, LendingLimit: nil},
									{Flavor: "x86", Resource: corev1.ResourceCPU}:  {Nominal: resources.NewAmount(20_000), BorrowingLimit: nil, LendingLimit: nil},
									{Flavor: "mips", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(42_000), BorrowingLimit: nil, LendingLimit: nil},
								},
								SubtreeQuota: resources.FlavorResourceQuantities{
									{Flavor: "arm", Resource: corev1.ResourceCPU}:  resources.NewAmount(13_000),
									{Flavor: "x86", Resource: corev1.ResourceCPU}:  resources.NewAmount(25_000),
									{Flavor: "mips", Resource: corev1.ResourceCPU}: resources.NewAmount(42_000),
								},
							},
							FairWeight: defaultWeight,
						},
					},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
						"cq": {
							Name:                          "cq",
							AllocatableResourceGeneration: 2,
							ResourceGroups: []resourcegroups.ResourceGroup{
								{
									CoveredResources: sets.New(corev1.ResourceCPU),
									Flavors:          []kueue.ResourceFlavorReference{"arm", "x86"},
								},
							},
							ResourceNode: resourceNode{
								Quotas: map[resources.FlavorResource]ResourceQuota{
									{Flavor: "arm", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(7_000), BorrowingLimit: nil, LendingLimit: new(resources.NewAmount(3_000))},
									{Flavor: "x86", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(5_000), BorrowingLimit: nil, LendingLimit: nil},
								},
								SubtreeQuota: resources.FlavorResourceQuantities{
									{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(7_000),
									{Flavor: "x86", Resource: corev1.ResourceCPU}: resources.NewAmount(5_000),
								},
							},
							FlavorFungibility: defaultFlavorFungibility,
							FairWeight:        defaultWeight,
							Preemption:        defaultPreemption,
							NamespaceSelector: labels.Everything(),
							Status:            active,
						},
					},
				),
				ResourceFlavors: map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
					"arm":  utiltestingapi.MakeResourceFlavor("arm").Obj(),
					"x86":  utiltestingapi.MakeResourceFlavor("x86").Obj(),
					"mips": utiltestingapi.MakeResourceFlavor("mips").Obj(),
				},
			},
		},
		"cohorts with cycles and their cqs excluded from snapshot": {
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("arm").Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("autocycle").Parent("autocycle").Obj(),
				utiltestingapi.MakeCohort("cycle-a").Parent("cycle-b").Obj(),
				utiltestingapi.MakeCohort("cycle-b").Parent("cycle-a").Obj(),
				utiltestingapi.MakeCohort("nocycle").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-autocycle").
					Cohort("autocycle").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "0").Obj(),
					).Obj(),
				utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("cycle-a").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "0").Obj(),
					).Obj(),
				utiltestingapi.MakeClusterQueue("cq-b").
					Cohort("cycle-b").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "0").Obj(),
					).Obj(),
				utiltestingapi.MakeClusterQueue("cq-nocycle").
					Cohort("nocycle").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("arm").Resource(corev1.ResourceCPU, "0").Obj(),
					).Obj(),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{
						"nocycle": {
							Name: "nocycle",
							ResourceNode: resourceNode{
								SubtreeQuota: resources.FlavorResourceQuantities{
									{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
								},
							},
							FairWeight: defaultWeight,
						},
					},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
						"cq-nocycle": {
							Name:                          "cq-nocycle",
							AllocatableResourceGeneration: 2,
							ResourceGroups: []resourcegroups.ResourceGroup{
								{
									CoveredResources: sets.New(corev1.ResourceCPU),
									Flavors:          []kueue.ResourceFlavorReference{"arm"},
								},
							},
							ResourceNode: resourceNode{
								Quotas: map[resources.FlavorResource]ResourceQuota{
									{Flavor: "arm", Resource: corev1.ResourceCPU}: {Nominal: resources.NewAmount(0)},
								},
								SubtreeQuota: resources.FlavorResourceQuantities{
									{Flavor: "arm", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
								},
							},
							FlavorFungibility: defaultFlavorFungibility,
							FairWeight:        defaultWeight,
							Preemption:        defaultPreemption,
							NamespaceSelector: labels.Everything(),
							Status:            active,
						},
					},
				),
				InactiveClusterQueueSets: sets.New[kueue.ClusterQueueReference]("cq-autocycle", "cq-a", "cq-b"),
				ResourceFlavors: map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
					"arm": utiltestingapi.MakeResourceFlavor("arm").Obj(),
				},
			},
		},
		"cohort snapshot has fair sharing weight": {
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort").FairWeight(resource.MustParse("0.5")).Obj(),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{
						"cohort": {
							Name:       "cohort",
							FairWeight: 0.5,
						},
					},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{},
				),
			},
		},
		"clusterQueue with unsynced TAS usage (due to missing topology) is excluded from snapshot": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("tas-cq").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-flavor").
					TopologyName("missing-topology").
					Obj(),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{},
				),
				InactiveClusterQueueSets: sets.New[kueue.ClusterQueueReference]("tas-cq"),
				ResourceFlavors: map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
					"tas-flavor": utiltestingapi.MakeResourceFlavor("tas-flavor").
						TopologyName("missing-topology").
						Obj(),
				},
			},
		},
		"clusterQueue with synced TAS usage is included in snapshot": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("tas-cq").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-flavor").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-flavor").
					TopologyName("topology").
					Obj(),
			},
			topologies: []*kueue.Topology{
				utiltestingapi.MakeDefaultOneLevelTopology("topology"),
			},
			wantSnapshot: Snapshot{
				Manager: hierarchy.NewManagerForTest(
					map[kueue.CohortReference]*CohortSnapshot{},
					map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
						"tas-cq": {
							Name:                          "tas-cq",
							AllocatableResourceGeneration: 2,
							ResourceGroups: []resourcegroups.ResourceGroup{
								{
									CoveredResources: sets.New(corev1.ResourceCPU),
									Flavors:          []kueue.ResourceFlavorReference{"tas-flavor"},
								},
							},
							ResourceNode: resourceNode{
								Quotas: map[resources.FlavorResource]ResourceQuota{
									{Flavor: "tas-flavor", Resource: corev1.ResourceCPU}: {
										Nominal: resources.NewAmount(100_000),
									},
								},
								SubtreeQuota: resources.FlavorResourceQuantities{
									{Flavor: "tas-flavor", Resource: corev1.ResourceCPU}: resources.NewAmount(100_000),
								},
							},
							FlavorFungibility: defaultFlavorFungibility,
							Preemption:        defaultPreemption,
							FairWeight:        defaultWeight,
							NamespaceSelector: labels.Everything(),
							Status:            active,
						},
					},
				),
				ResourceFlavors: map[kueue.ResourceFlavorReference]*kueue.ResourceFlavor{
					"tas-flavor": utiltestingapi.MakeResourceFlavor("tas-flavor").
						TopologyName("topology").
						Obj(),
				},
			},
		},
		// The next three cases exercise how Cache.Snapshot feeds
		// cross-flavor usage into each flavor's snapshot (#10659).
		"overlapping flavors selecting disjoint nodes take only their own usage": {
			topologies: []*kueue.Topology{utiltestingapi.MakeDefaultOneLevelTopology("topology")},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-zone-a").TopologyName("topology").NodeLabel("zone", "a").Obj(),
				utiltestingapi.MakeResourceFlavor("tas-zone-b").TopologyName("topology").NodeLabel("zone", "b").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-zone-a").Resource(corev1.ResourceCPU, "100").Obj(),
					*utiltestingapi.MakeFlavorQuotas("tas-zone-b").Resource(corev1.ResourceCPU, "100").Obj(),
				).Obj(),
			},
			nodes: []*corev1.Node{
				node.MakeNode("x1").Label(corev1.LabelHostname, "x1").Label("zone", "a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).Ready().Obj(),
				node.MakeNode("x2").Label(corev1.LabelHostname, "x2").Label("zone", "b").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).Ready().Obj(),
			},
			tasFlavorUsage: map[kueue.ResourceFlavorReference][]workload.TopologyDomainRequests{
				"tas-zone-a": {{
					Values:            []string{"x1"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
					Count:             1,
				}},
				"tas-zone-b": {{
					Values:            []string{"x2"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
					Count:             1,
				}},
			},
			wantTASUsage: map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests{
				"tas-zone-a": {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1})},
				"tas-zone-b": {"x2": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1})},
			},
		},
		"overlapping flavors differing only in taints share the usage of their node (#10659)": {
			// Both flavors select x1; counting per-flavor would double-count it.
			topologies: []*kueue.Topology{utiltestingapi.MakeDefaultOneLevelTopology("topology")},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-shared").TopologyName("topology").NodeLabel("zone", "a").Obj(),
				utiltestingapi.MakeResourceFlavor("tas-dedicated").TopologyName("topology").NodeLabel("zone", "a").
					Taint(corev1.Taint{Key: "dedicated", Value: "special", Effect: corev1.TaintEffectNoSchedule}).Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-shared").Resource(corev1.ResourceCPU, "100").Obj(),
					*utiltestingapi.MakeFlavorQuotas("tas-dedicated").Resource(corev1.ResourceCPU, "100").Obj(),
				).Obj(),
			},
			nodes: []*corev1.Node{
				node.MakeNode("x1").Label(corev1.LabelHostname, "x1").Label("zone", "a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).Ready().Obj(),
			},
			tasFlavorUsage: map[kueue.ResourceFlavorReference][]workload.TopologyDomainRequests{
				"tas-shared": {{
					Values:            []string{"x1"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
					Count:             1,
				}},
				"tas-dedicated": {{
					Values:            []string{"x1"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
					Count:             1,
				}},
			},
			wantTASUsage: map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests{
				"tas-shared":    {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2})},
				"tas-dedicated": {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2})},
			},
		},
		"overlapping flavor that moved to other nodes still counts on the node holding its usage": {
			// tas-moved is relabelled to zone=b after its usage was recorded on
			// x1; tas-stay still selects x1 and must still count that usage.
			topologies: []*kueue.Topology{utiltestingapi.MakeDefaultOneLevelTopology("topology")},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-stay").TopologyName("topology").NodeLabel("zone", "a").Obj(),
				utiltestingapi.MakeResourceFlavor("tas-moved").TopologyName("topology").NodeLabel("zone", "a").Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("tas-stay").Resource(corev1.ResourceCPU, "100").Obj(),
					*utiltestingapi.MakeFlavorQuotas("tas-moved").Resource(corev1.ResourceCPU, "100").Obj(),
				).Obj(),
			},
			nodes: []*corev1.Node{
				node.MakeNode("x1").Label(corev1.LabelHostname, "x1").Label("zone", "a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).Ready().Obj(),
			},
			tasFlavorUsage: map[kueue.ResourceFlavorReference][]workload.TopologyDomainRequests{
				"tas-stay": {{
					Values:            []string{"x1"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
					Count:             1,
				}},
				"tas-moved": {{
					Values:            []string{"x1"},
					SinglePodRequests: resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000}),
					Count:             1,
				}},
			},
			relabeledFlavors: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-moved").TopologyName("topology").NodeLabel("zone", "b").Obj(),
			},
			wantTASUsage: map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests{
				"tas-stay": {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 2000, corev1.ResourcePods: 2})},
				// tas-moved has no leaf now, so it accounts nothing.
				"tas-moved": {},
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			for _, cq := range tc.cqs {
				// Purposely do not make a copy of clusterQueues. Clones of necessary fields are
				// done in AddClusterQueue.
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Failed adding ClusterQueue: %v", err)
				}
			}
			for _, cohort := range tc.cohorts {
				_ = cache.AddOrUpdateCohort(cohort)
			}
			for _, rf := range tc.rfs {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}
			for _, topology := range tc.topologies {
				cache.AddOrUpdateTopology(log, topology)
			}
			for _, wl := range tc.wls {
				cache.AddOrUpdateWorkload(t.Context(), log, wl)
			}
			for _, n := range tc.nodes {
				cache.TASCache().SyncNode(n)
			}
			for flavor, usage := range tc.tasFlavorUsage {
				flavorCache := cache.TASCache().Get(flavor)
				if flavorCache == nil {
					t.Fatalf("TAS flavor cache for %q was not created", flavor)
				}
				flavorCache.addUsage(log, workload.Reference("default/"+string(flavor)), usage)
			}
			// Reapplying a flavor after its usage was recorded moves it onto
			// other nodes while the usage stays on the node it left.
			for _, rf := range tc.relabeledFlavors {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}

			// A domain of a node a flavor does not select carries no usage it can
			// account, so Cache.Snapshot must skip it without logging a line per
			// such domain.
			var skippedDomains []utiltas.TopologyDomainID
			snapshotCtx := ctx
			if tc.wantTASUsage != nil {
				capturingLog := funcr.NewJSON(func(obj string) {
					entry := make(map[string]any)
					if err := json.Unmarshal([]byte(obj), &entry); err != nil {
						t.Errorf("Failed to parse log entry %q: %v", obj, err)
						return
					}
					if entry["msg"] == "Skip accounting for TAS usage in domain" {
						skippedDomains = append(skippedDomains, utiltas.TopologyDomainID(fmt.Sprint(entry["domainID"])))
					}
				}, funcr.Options{Verbosity: 3})
				snapshotCtx = logr.NewContext(ctx, capturingLog)
			}
			snapshot, err := cache.Snapshot(snapshotCtx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}

			if tc.wantTASUsage != nil {
				if len(skippedDomains) > 0 {
					t.Errorf("Snapshot reported skipped TAS usage for domains %v, want none", skippedDomains)
				}
				cqName := kueue.ClusterQueueReference(tc.cqs[0].Name)
				cqSnapshot := snapshot.ClusterQueue(cqName)
				if cqSnapshot == nil {
					t.Fatalf("ClusterQueue %q is missing from the snapshot", cqName)
				}

				gotTASUsage := make(map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests, len(tc.wantTASUsage))
				for flavor := range tc.wantTASUsage {
					flavorSnapshot := cqSnapshot.TASFlavors[flavor]
					if flavorSnapshot == nil {
						t.Fatalf("flavor %q is missing from the ClusterQueue snapshot", flavor)
					}
					// A leaf's usage is nil until first updated; skip those.
					domainUsage := make(map[utiltas.TopologyDomainID]resources.Requests)
					for domainID, leaf := range flavorSnapshot.leaves {
						if leafCapacity := flavorSnapshot.leafCapacityOf(leaf); leafCapacity.tasUsage != nil {
							domainUsage[domainID] = leafCapacity.tasUsage
						}
					}
					gotTASUsage[flavor] = domainUsage
				}
				usageCmpOpts := cmp.Options{cmp.Comparer(resources.Equal)}
				if diff := cmp.Diff(tc.wantTASUsage, gotTASUsage, usageCmpOpts...); diff != "" {
					t.Errorf("unexpected TAS usage in the flavor snapshots (-want,+got):\n%s", diff)
				}
			} else if diff := cmp.Diff(tc.wantSnapshot, *snapshot, snapCmpOpts...); len(diff) != 0 {
				t.Errorf("Unexpected Snapshot (-want,+got):\n%s", diff)
			}

			for _, cq := range snapshot.ClusterQueues() {
				for i := range cq.ResourceGroups {
					rg := &cq.ResourceGroups[i]
					for rName := range rg.CoveredResources {
						if cq.RGByResource(rName) != rg {
							t.Errorf("RGByResource[%s] does return its resource group", rName)
						}
					}
				}
			}
		})
	}
}

// TestSnapshotTreeMembershipOfInactiveClusterQueues checks which ClusterQueues the snapshot keeps in the Cohort tree.
// TestSnapshot ignores the unexported fields of the hierarchy, so it does not check the edges.
func TestSnapshotTreeMembershipOfInactiveClusterQueues(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	testCases := map[string]struct {
		cqs     []*kueue.ClusterQueue
		cohorts []*kueue.Cohort
		rfs     []*kueue.ResourceFlavor
		wls     []*kueue.Workload
		// deletedRFs are deleted from the cache after the ClusterQueues and Workloads are added.
		deletedRFs []kueue.ResourceFlavorReference
		// terminatingCQs are marked as terminating, as the ClusterQueue controller does when the ClusterQueue is being deleted.
		terminatingCQs []kueue.ClusterQueueReference
		topologies     []*kueue.Topology
		// objects are stored in the client of the cache, for example the LocalQueues that admission fair sharing reads.
		objects []client.Object
		// localQueueGetErr is returned by the client of the cache for every LocalQueue it gets.
		localQueueGetErr     error
		admissionFairSharing *config.AdmissionFairSharing
		// wantCohortCycle means the Cohorts close a cycle, which the cache reports as ErrCohortHasCycle.
		wantCohortCycle bool
		featureGates    map[featuregate.Feature]bool
		wantErr         error
		// wantChildCQs lists the ClusterQueues of each Cohort in the snapshot tree.
		wantChildCQs map[kueue.CohortReference][]kueue.ClusterQueueReference
		// wantStandaloneCQs lists the ClusterQueues in the snapshot that have no Cohort.
		wantStandaloneCQs []kueue.ClusterQueueReference
		// wantCQUsage is the usage of each listed ClusterQueue in the snapshot.
		wantCQUsage map[kueue.ClusterQueueReference]resources.FlavorResourceQuantities
		// wantTASFlavors lists the TAS flavors that each listed ClusterQueue in the snapshot can use.
		wantTASFlavors map[kueue.ClusterQueueReference][]kueue.ResourceFlavorReference
		// wantLocalQueueFSUsage is the LocalQueue fair sharing usage of each Workload of each listed ClusterQueue in the snapshot.
		// A nil usage means that the snapshot does not calculate it.
		wantLocalQueueFSUsage map[kueue.ClusterQueueReference]map[workload.Reference]*float64
		wantInactive          sets.Set[kueue.ClusterQueueReference]
		// wantCohortUsage is the usage of each Cohort, and also the sum of the usage of its ClusterQueues in the snapshot tree.
		// The cases set no lending limits, so all of a ClusterQueue's usage counts in its Cohort.
		wantCohortUsage map[kueue.CohortReference]resources.FlavorResourceQuantities
	}{
		"active clusterQueue in a cohort": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("lender").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("borrowing", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "6").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "6").Obj()).
						Obj(), now).
					Obj(),
			},
			wantChildCQs: map[kueue.CohortReference][]kueue.ClusterQueueReference{
				"cohort": {"cq", "lender"},
			},
			wantCohortUsage: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"cohort": {{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000)},
			},
		},
		"clusterQueue with stopPolicy Hold in a cohort": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("held").
					Cohort("cohort").
					StopPolicy(kueue.Hold).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("lender").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("borrowing", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "6").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("held").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "6").Obj()).
						Obj(), now).
					Obj(),
			},
			wantChildCQs: map[kueue.CohortReference][]kueue.ClusterQueueReference{
				"cohort": {"held", "lender"},
			},
			wantInactive: sets.New[kueue.ClusterQueueReference]("held"),
			wantCohortUsage: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"cohort": {{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000)},
			},
		},
		"terminating clusterQueue in a cohort": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("terminating").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("lender").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("borrowing", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "6").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("terminating").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "6").Obj()).
						Obj(), now).
					Obj(),
			},
			terminatingCQs: []kueue.ClusterQueueReference{"terminating"},
			wantChildCQs: map[kueue.CohortReference][]kueue.ClusterQueueReference{
				"cohort": {"lender", "terminating"},
			},
			wantInactive: sets.New[kueue.ClusterQueueReference]("terminating"),
			wantCohortUsage: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"cohort": {{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000)},
			},
		},
		"clusterQueue with a deleted resourceFlavor in a cohort": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("missing-flavor").
					Cohort("cohort").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj(),
						*utiltestingapi.MakeFlavorQuotas("deleted").Resource(corev1.ResourceCPU, "2").Obj(),
					).
					Obj(),
				utiltestingapi.MakeClusterQueue("lender").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("default").Obj(),
				utiltestingapi.MakeResourceFlavor("deleted").Obj(),
			},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("borrowing", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "6").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("missing-flavor").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "6").Obj()).
						Obj(), now).
					Obj(),
			},
			deletedRFs: []kueue.ResourceFlavorReference{"deleted"},
			wantChildCQs: map[kueue.CohortReference][]kueue.ClusterQueueReference{
				"cohort": {"lender", "missing-flavor"},
			},
			wantInactive: sets.New[kueue.ClusterQueueReference]("missing-flavor"),
			wantCohortUsage: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"cohort": {{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000)},
			},
		},
		"clusterQueue in a cohort cycle": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Cohort("cycle-a").Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cycle-a").Parent("cycle-b").Obj(),
				utiltestingapi.MakeCohort("cycle-b").Parent("cycle-a").Obj(),
			},
			wantCohortCycle: true,
			wantInactive:    sets.New[kueue.ClusterQueueReference]("cq"),
		},
		"clusterQueue with unsynced TAS usage in a cohort": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
			},
			// The Topology does not exist, so the TAS cache of the flavor is not initialized.
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-flavor").TopologyName("missing-topology").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: true},
			wantChildCQs: map[kueue.CohortReference][]kueue.ClusterQueueReference{
				"cohort": nil,
			},
			wantInactive: sets.New[kueue.ClusterQueueReference]("cq"),
		},
		"clusterQueue with stopPolicy Hold in a cohort cycle": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("held").Cohort("cycle-a").StopPolicy(kueue.Hold).Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cycle-a").Parent("cycle-b").Obj(),
				utiltestingapi.MakeCohort("cycle-b").Parent("cycle-a").Obj(),
			},
			wantCohortCycle: true,
			wantInactive:    sets.New[kueue.ClusterQueueReference]("held"),
		},
		"clusterQueue with stopPolicy Hold in a cohort while TopologyAwareScheduling is disabled": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("held").
					Cohort("cohort").
					StopPolicy(kueue.Hold).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("lender").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("borrowing", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "6").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("held").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "6").Obj()).
						Obj(), now).
					Obj(),
			},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: false},
			wantChildCQs: map[kueue.CohortReference][]kueue.ClusterQueueReference{
				"cohort": {"held", "lender"},
			},
			wantInactive: sets.New[kueue.ClusterQueueReference]("held"),
			wantCohortUsage: map[kueue.CohortReference]resources.FlavorResourceQuantities{
				"cohort": {{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000)},
			},
		},
		"clusterQueue with stopPolicy Hold without a cohort": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("held").
					StopPolicy(kueue.Hold).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("admitted", "").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "6").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("held").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "6").Obj()).
						Obj(), now).
					Obj(),
			},
			wantStandaloneCQs: []kueue.ClusterQueueReference{"held"},
			wantInactive:      sets.New[kueue.ClusterQueueReference]("held"),
			wantCQUsage: map[kueue.ClusterQueueReference]resources.FlavorResourceQuantities{
				"held": {{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000)},
			},
		},
		"clusterQueue with stopPolicy Hold and synced TAS usage in a cohort": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("held").
					Cohort("cohort").
					StopPolicy(kueue.Hold).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
				utiltestingapi.MakeClusterQueue("lender").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-flavor").TopologyName("topology").Obj(),
			},
			topologies:   []*kueue.Topology{utiltestingapi.MakeDefaultOneLevelTopology("topology")},
			featureGates: map[featuregate.Feature]bool{features.TopologyAwareScheduling: true},
			wantChildCQs: map[kueue.CohortReference][]kueue.ClusterQueueReference{
				"cohort": {"held", "lender"},
			},
			wantInactive: sets.New[kueue.ClusterQueueReference]("held"),
			wantTASFlavors: map[kueue.ClusterQueueReference][]kueue.ResourceFlavorReference{
				"held":   {"tas-flavor"},
				"lender": {"tas-flavor"},
			},
		},
		"clusterQueue with stopPolicy Hold and admission fair sharing in a cohort": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("held").
					Cohort("cohort").
					StopPolicy(kueue.Hold).
					AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("borrowing", "ns").
					Queue("lq").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "6").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("held").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "6").Obj()).
						Obj(), now).
					Obj(),
			},
			objects:              []client.Object{utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("held").Obj()},
			admissionFairSharing: &config.AdmissionFairSharing{},
			featureGates:         map[featuregate.Feature]bool{features.AdmissionFairSharing: true},
			wantChildCQs: map[kueue.CohortReference][]kueue.ClusterQueueReference{
				"cohort": {"held"},
			},
			wantInactive: sets.New[kueue.ClusterQueueReference]("held"),
			wantLocalQueueFSUsage: map[kueue.ClusterQueueReference]map[workload.Reference]*float64{
				"held": {"ns/borrowing": new(0.0)},
			},
		},
		"clusterQueue with stopPolicy Hold and no admission scope while admission fair sharing is configured": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("held").
					Cohort("cohort").
					StopPolicy(kueue.Hold).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("borrowing", "ns").
					Queue("lq").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "6").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("held").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "6").Obj()).
						Obj(), now).
					Obj(),
			},
			objects:              []client.Object{utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("held").Obj()},
			admissionFairSharing: &config.AdmissionFairSharing{},
			featureGates:         map[featuregate.Feature]bool{features.AdmissionFairSharing: true},
			wantChildCQs: map[kueue.CohortReference][]kueue.ClusterQueueReference{
				"cohort": {"held"},
			},
			wantInactive: sets.New[kueue.ClusterQueueReference]("held"),
			wantLocalQueueFSUsage: map[kueue.ClusterQueueReference]map[workload.Reference]*float64{
				"held": {"ns/borrowing": nil},
			},
		},
		// The LocalQueue lookup fails with an error other than NotFound, so the snapshot cannot be built.
		"clusterQueue with stopPolicy Hold and admission fair sharing whose LocalQueue lookup fails": {
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("held").
					Cohort("cohort").
					StopPolicy(kueue.Hold).
					AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
			},
			rfs: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("borrowing", "ns").
					Queue("lq").
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, "6").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("held").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "6").Obj()).
						Obj(), now).
					Obj(),
			},
			localQueueGetErr:     errors.New("get failed"),
			admissionFairSharing: &config.AdmissionFairSharing{},
			featureGates:         map[featuregate.Feature]bool{features.AdmissionFairSharing: true},
			wantErr:              cmpopts.AnyError,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			ctx, log := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder().WithObjects(tc.objects...)
			if tc.localQueueGetErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*kueue.LocalQueue); ok {
							return tc.localQueueGetErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
			}
			var options []Option
			if tc.admissionFairSharing != nil {
				options = append(options, WithAdmissionFairSharing(tc.admissionFairSharing))
			}
			cache := New(builder.Build(), options...)
			for _, rf := range tc.rfs {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}
			for _, topology := range tc.topologies {
				cache.AddOrUpdateTopology(log, topology)
			}
			cycleErrs := 0
			for _, cohort := range tc.cohorts {
				if err := cache.AddOrUpdateCohort(cohort); err != nil {
					if !tc.wantCohortCycle || !errors.Is(err, ErrCohortHasCycle) {
						t.Fatalf("Failed adding Cohort %q: %v", cohort.Name, err)
					}
					cycleErrs++
				}
			}
			if tc.wantCohortCycle && cycleErrs == 0 {
				t.Fatal("Expected the Cohorts to form a cycle, but no Cohort reported ErrCohortHasCycle")
			}
			for _, cq := range tc.cqs {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Failed adding ClusterQueue: %v", err)
				}
			}
			for _, wl := range tc.wls {
				cache.AddOrUpdateWorkload(ctx, log, wl)
			}
			for _, rfName := range tc.deletedRFs {
				cache.DeleteResourceFlavor(log, utiltestingapi.MakeResourceFlavor(string(rfName)).Obj())
			}
			for _, cqName := range tc.terminatingCQs {
				cache.TerminateClusterQueue(cqName)
			}

			snapshot, err := cache.Snapshot(ctx)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("Unexpected error while building snapshot (-want,+got):\n%s", diff)
			}
			if err != nil {
				return
			}

			gotChildCQs := make(map[kueue.CohortReference][]kueue.ClusterQueueReference)
			gotCohortUsage := make(map[kueue.CohortReference]resources.FlavorResourceQuantities)
			gotChildCQsUsage := make(map[kueue.CohortReference]resources.FlavorResourceQuantities)
			for cohortName, cohort := range snapshot.Cohorts() {
				gotChildCQs[cohortName] = nil
				gotCohortUsage[cohortName] = cohort.ResourceNode.Usage
				childCQsUsage := make(resources.FlavorResourceQuantities)
				for _, cq := range cohort.ChildCQs() {
					gotChildCQs[cohortName] = append(gotChildCQs[cohortName], cq.Name)
					for fr, amount := range cq.ResourceNode.Usage {
						childCQsUsage[fr] = childCQsUsage[fr].Add(amount)
					}
				}
				slices.Sort(gotChildCQs[cohortName])
				gotChildCQsUsage[cohortName] = childCQsUsage
			}
			if diff := cmp.Diff(tc.wantChildCQs, gotChildCQs, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected ClusterQueues of Cohorts in the snapshot tree (-want,+got):\n%s", diff)
			}

			for _, cq := range tc.cqs {
				cqName := kueue.ClusterQueueReference(cq.Name)
				var wantParent kueue.CohortReference
				for cohortName, childCQs := range tc.wantChildCQs {
					if slices.Contains(childCQs, cqName) {
						wantParent = cohortName
					}
				}
				cqSnapshot := snapshot.ClusterQueue(cqName)
				wantStandalone := slices.Contains(tc.wantStandaloneCQs, cqName)
				switch {
				case wantStandalone && cqSnapshot == nil:
					t.Errorf("ClusterQueue %q is missing from the snapshot, want it without a Cohort", cqName)
				case wantStandalone && cqSnapshot.HasParent():
					t.Errorf("ClusterQueue %q is a child of Cohort %q in the snapshot, want it without a Cohort", cqName, cqSnapshot.Parent().GetName())
				case wantStandalone:
				case wantParent == "" && cqSnapshot != nil:
					t.Errorf("ClusterQueue %q is in the snapshot, want it left out", cqName)
				case wantParent != "" && cqSnapshot == nil:
					t.Errorf("ClusterQueue %q is missing from the snapshot, want it in Cohort %q", cqName, wantParent)
				case wantParent != "" && (!cqSnapshot.HasParent() || cqSnapshot.Parent().GetName() != wantParent):
					t.Errorf("ClusterQueue %q is not a child of Cohort %q in the snapshot", cqName, wantParent)
				}
			}

			if diff := cmp.Diff(tc.wantInactive, snapshot.InactiveClusterQueueSets, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected InactiveClusterQueueSets (-want,+got):\n%s", diff)
			}

			for cqName, wantUsage := range tc.wantCQUsage {
				if cqSnapshot := snapshot.ClusterQueue(cqName); cqSnapshot != nil {
					if diff := cmp.Diff(wantUsage, cqSnapshot.ResourceNode.Usage, cmpopts.EquateEmpty()); diff != "" {
						t.Errorf("Unexpected usage of ClusterQueue %q in the snapshot (-want,+got):\n%s", cqName, diff)
					}
				}
			}

			for cqName, wantFlavors := range tc.wantTASFlavors {
				if cqSnapshot := snapshot.ClusterQueue(cqName); cqSnapshot != nil {
					gotFlavors := slices.Sorted(maps.Keys(cqSnapshot.TASFlavors))
					if diff := cmp.Diff(wantFlavors, gotFlavors, cmpopts.EquateEmpty()); diff != "" {
						t.Errorf("Unexpected TAS flavors of ClusterQueue %q in the snapshot (-want,+got):\n%s", cqName, diff)
					}
				}
			}

			for cqName, wantFSUsage := range tc.wantLocalQueueFSUsage {
				if cqSnapshot := snapshot.ClusterQueue(cqName); cqSnapshot != nil {
					gotFSUsage := make(map[workload.Reference]*float64, len(cqSnapshot.Workloads))
					for key, wl := range cqSnapshot.Workloads {
						gotFSUsage[key] = wl.LocalQueueFSUsage
					}
					if diff := cmp.Diff(wantFSUsage, gotFSUsage); diff != "" {
						t.Errorf("Unexpected LocalQueue fair sharing usage of the Workloads of ClusterQueue %q in the snapshot (-want,+got):\n%s", cqName, diff)
					}
				}
			}

			if tc.wantCohortUsage != nil {
				if diff := cmp.Diff(tc.wantCohortUsage, gotCohortUsage, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("Unexpected usage of Cohorts in the snapshot (-want,+got):\n%s", diff)
				}
				if diff := cmp.Diff(tc.wantCohortUsage, gotChildCQsUsage, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("Unexpected usage of the ClusterQueues of Cohorts in the snapshot tree (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

func TestSnapshotPreemptionConfig(t *testing.T) {
	type cqPreemptionConfig struct {
		Name   *string
		Config *kueuealpha.PreemptionConfig
	}
	configV1 := utiltestingalpha.MakePreemptionConfig("config").Obj()
	configV2 := utiltestingalpha.MakePreemptionConfig("config").Label("version", "2").Obj()
	testCases := map[string]struct {
		disableGate bool
		// configs are added to the cache in order, so a later one updates an
		// earlier one with the same name.
		configs []*kueuealpha.PreemptionConfig
		// deleted are deleted from the cache after configs are added.
		deleted []string
		want    map[kueue.ClusterQueueReference]cqPreemptionConfig
	}{
		"PreemptionConfig in the cache": {
			configs: []*kueuealpha.PreemptionConfig{configV1},
			want: map[kueue.ClusterQueueReference]cqPreemptionConfig{
				"cq":      {Name: new("config"), Config: configV1},
				"cq-none": {},
			},
		},
		"updated PreemptionConfig": {
			configs: []*kueuealpha.PreemptionConfig{configV1, configV2},
			want: map[kueue.ClusterQueueReference]cqPreemptionConfig{
				"cq":      {Name: new("config"), Config: configV2},
				"cq-none": {},
			},
		},
		"deleted PreemptionConfig": {
			configs: []*kueuealpha.PreemptionConfig{configV1},
			deleted: []string{"config"},
			want: map[kueue.ClusterQueueReference]cqPreemptionConfig{
				"cq":      {Name: new("config")},
				"cq-none": {},
			},
		},
		"PreemptionConfig not in the cache": {
			want: map[kueue.ClusterQueueReference]cqPreemptionConfig{
				"cq":      {Name: new("config")},
				"cq-none": {},
			},
		},
		"ConfigurablePreemptions disabled": {
			disableGate: true,
			configs:     []*kueuealpha.PreemptionConfig{configV1},
			want: map[kueue.ClusterQueueReference]cqPreemptionConfig{
				"cq":      {},
				"cq-none": {},
			},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConfigurablePreemptions, !tc.disableGate)
			ctx, _ := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			for _, cq := range []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").Annotation(kueuealpha.PreemptionConfigNameAnnotation, "config").Obj(),
				utiltestingapi.MakeClusterQueue("cq-none").Obj(),
			} {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Failed adding ClusterQueue: %v", err)
				}
			}
			for _, pc := range tc.configs {
				cache.AddOrUpdatePreemptionConfig(pc)
			}
			for _, name := range tc.deleted {
				cache.DeletePreemptionConfig(name)
			}

			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			got := make(map[kueue.ClusterQueueReference]cqPreemptionConfig, len(tc.want))
			for cqName := range tc.want {
				cq := snapshot.ClusterQueue(cqName)
				got[cqName] = cqPreemptionConfig{Name: cq.PreemptionConfigName, Config: cq.PreemptionConfig}
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected PreemptionConfigs in the snapshot (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestSnapshotKeepsPreemptionConfig checks that each snapshot has its own copy
// of the PreemptionConfig: a change to one snapshot's copy does not reach the
// cache, and a snapshot keeps the version it was taken with when the cache later
// replaces or deletes it, so one scheduling cycle uses one version of the rules.
func TestSnapshotKeepsPreemptionConfig(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConfigurablePreemptions, true)
	ctx, _ := utiltesting.ContextWithLog(t)
	cache := New(utiltesting.NewFakeClient())
	cq := utiltestingapi.MakeClusterQueue("cq").Annotation(kueuealpha.PreemptionConfigNameAnnotation, "config").Obj()
	if err := cache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Failed adding ClusterQueue: %v", err)
	}
	takeSnapshot := func() *Snapshot {
		t.Helper()
		snapshot, err := cache.Snapshot(ctx)
		if err != nil {
			t.Fatalf("unexpected error while building snapshot: %v", err)
		}
		return snapshot
	}

	cache.AddOrUpdatePreemptionConfig(utiltestingalpha.MakePreemptionConfig("config").Label("version", "1").Obj())
	takeSnapshot().ClusterQueue("cq").PreemptionConfig.Labels["version"] = "changed in a snapshot"
	snapshotV1 := takeSnapshot()
	cache.AddOrUpdatePreemptionConfig(utiltestingalpha.MakePreemptionConfig("config").Label("version", "2").Obj())
	snapshotV2 := takeSnapshot()
	cache.DeletePreemptionConfig("config")
	snapshotDeleted := takeSnapshot()

	want := map[string]*kueuealpha.PreemptionConfig{
		"taken with version 1": utiltestingalpha.MakePreemptionConfig("config").Label("version", "1").Obj(),
		"taken with version 2": utiltestingalpha.MakePreemptionConfig("config").Label("version", "2").Obj(),
		"taken after delete":   nil,
	}
	got := map[string]*kueuealpha.PreemptionConfig{
		"taken with version 1": snapshotV1.ClusterQueue("cq").PreemptionConfig,
		"taken with version 2": snapshotV2.ClusterQueue("cq").PreemptionConfig,
		"taken after delete":   snapshotDeleted.ClusterQueue("cq").PreemptionConfig,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Unexpected PreemptionConfigs in the snapshots (-want,+got):\n%s", diff)
	}
}

func TestSnapshotWithOverlappingTASUsage(t *testing.T) {
	fakeClock := testingclock.NewFakeClock(time.Now().Truncate(time.Second))
	testCases := map[string]struct {
		cqs                            []*kueue.ClusterQueue
		rfs                            []*kueue.ResourceFlavor
		topologies                     []*kueue.Topology
		wls                            []*kueue.Workload
		nodes                          []*corev1.Node
		wantTASUsage                   map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests
		removalSimulationWorkload      workload.Reference
		usageRemovalSimulationWorkload workload.Reference
		wantSimulatedTASUsage          map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests
		wantSimulatedWorkloads         []workload.Reference
	}{
		"overlapping flavors: simulated removal of a Workload frees its node on the sibling flavor": {
			topologies: []*kueue.Topology{utiltestingapi.MakeDefaultOneLevelTopology("topology")},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-victim").
					TopologyName("topology").
					NodeLabel("zone", "a").
					Obj(),
				utiltestingapi.MakeResourceFlavor("tas-sibling").
					TopologyName("topology").
					NodeLabel("zone", "a").
					Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-victim").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-sibling").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			},
			nodes: []*corev1.Node{
				node.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					Label("zone", "a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("victim", "").
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment("main").
								Assignment(corev1.ResourceCPU, "tas-victim", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).
										Obj()).
									Obj()).
								Obj()).
							Obj(),
						fakeClock.Now(),
					).
					AdmittedAt(true, fakeClock.Now()).
					Obj(),
			},
			wantTASUsage: map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests{
				"tas-victim":  {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1})},
				"tas-sibling": {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1})},
			},
			removalSimulationWorkload: "/victim",
			wantSimulatedTASUsage: map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests{
				"tas-victim":  {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 0, corev1.ResourcePods: 0})},
				"tas-sibling": {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 0, corev1.ResourcePods: 0})},
			},
			wantSimulatedWorkloads: nil,
		},
		"overlapping flavors: simulated removal of a Workload's usage keeps it on the ClusterQueue": {
			topologies: []*kueue.Topology{utiltestingapi.MakeDefaultOneLevelTopology("topology")},
			rfs: []*kueue.ResourceFlavor{
				utiltestingapi.MakeResourceFlavor("tas-victim").
					TopologyName("topology").
					NodeLabel("zone", "a").
					Obj(),
				utiltestingapi.MakeResourceFlavor("tas-sibling").
					TopologyName("topology").
					NodeLabel("zone", "a").
					Obj(),
			},
			cqs: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-victim").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-sibling").
							Resource(corev1.ResourceCPU, "100").
							Obj(),
					).
					Obj(),
			},
			nodes: []*corev1.Node{
				node.MakeNode("x1").
					Label(corev1.LabelHostname, "x1").
					Label("zone", "a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			wls: []*kueue.Workload{
				utiltestingapi.MakeWorkload("victim", "").
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq").
							PodSets(utiltestingapi.MakePodSetAssignment("main").
								Assignment(corev1.ResourceCPU, "tas-victim", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).
										Obj()).
									Obj()).
								Obj()).
							Obj(),
						fakeClock.Now(),
					).
					AdmittedAt(true, fakeClock.Now()).
					Obj(),
			},
			wantTASUsage: map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests{
				"tas-victim":  {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1})},
				"tas-sibling": {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 1000, corev1.ResourcePods: 1})},
			},
			usageRemovalSimulationWorkload: "/victim",
			wantSimulatedTASUsage: map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests{
				"tas-victim":  {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 0, corev1.ResourcePods: 0})},
				"tas-sibling": {"x1": resources.NewRequestsFromMap(map[corev1.ResourceName]int64{corev1.ResourceCPU: 0, corev1.ResourcePods: 0})},
			},
			wantSimulatedWorkloads: []workload.Reference{"/victim"},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			for _, cq := range tc.cqs {
				if err := cache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Failed adding ClusterQueue: %v", err)
				}
			}
			for _, rf := range tc.rfs {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}
			for _, topology := range tc.topologies {
				cache.AddOrUpdateTopology(log, topology)
			}
			for _, wl := range tc.wls {
				cache.AddOrUpdateWorkload(t.Context(), log, wl)
			}
			for _, n := range tc.nodes {
				cache.TASCache().SyncNode(n)
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			cqName := kueue.ClusterQueueReference(tc.cqs[0].Name)
			cqSnapshot := snapshot.ClusterQueue(cqName)
			if cqSnapshot == nil {
				t.Fatalf("ClusterQueue %q is missing from the snapshot", cqName)
			}

			workloadsAsBuilt := slices.Sorted(maps.Keys(cqSnapshot.Workloads))
			var revert func()
			if tc.removalSimulationWorkload != "" {
				revert = snapshot.SimulateWorkloadRemoval([]WorkloadReplacement{{Full: cqSnapshot.Workloads[tc.removalSimulationWorkload]}})
			} else {
				revert = snapshot.SimulateWorkloadUsageRemoval([]*workload.Info{cqSnapshot.Workloads[tc.usageRemovalSimulationWorkload]})
			}
			gotSimulatedTASUsage := make(map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests, len(tc.wantSimulatedTASUsage))
			for flavor := range tc.wantSimulatedTASUsage {
				flavorSnapshot := cqSnapshot.TASFlavors[flavor]
				if flavorSnapshot == nil {
					t.Fatalf("flavor %q is missing from the ClusterQueue snapshot", flavor)
				}
				domainUsage := make(map[utiltas.TopologyDomainID]resources.Requests)
				for domainID, leaf := range flavorSnapshot.leaves {
					if leafCapacity := flavorSnapshot.leafCapacityOf(leaf); leafCapacity.tasUsage != nil {
						domainUsage[domainID] = leafCapacity.tasUsage
					}
				}
				gotSimulatedTASUsage[flavor] = domainUsage
			}
			if diff := cmp.Diff(tc.wantSimulatedTASUsage, gotSimulatedTASUsage, cmp.Comparer(resources.Equal)); diff != "" {
				t.Errorf("unexpected TAS usage while the simulation is in effect (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantSimulatedWorkloads, slices.Sorted(maps.Keys(cqSnapshot.Workloads))); diff != "" {
				t.Errorf("unexpected Workloads while the simulation is in effect (-want,+got):\n%s", diff)
			}
			revert()
			if diff := cmp.Diff(workloadsAsBuilt, slices.Sorted(maps.Keys(cqSnapshot.Workloads))); diff != "" {
				t.Errorf("unexpected Workloads after the simulation was reverted (-want,+got):\n%s", diff)
			}

			gotTASUsage := make(map[kueue.ResourceFlavorReference]map[utiltas.TopologyDomainID]resources.Requests, len(tc.wantTASUsage))
			for flavor := range tc.wantTASUsage {
				flavorSnapshot := cqSnapshot.TASFlavors[flavor]
				if flavorSnapshot == nil {
					t.Fatalf("flavor %q is missing from the ClusterQueue snapshot", flavor)
				}
				domainUsage := make(map[utiltas.TopologyDomainID]resources.Requests)
				for domainID, leaf := range flavorSnapshot.leaves {
					if leafCapacity := flavorSnapshot.leafCapacityOf(leaf); leafCapacity.tasUsage != nil {
						domainUsage[domainID] = leafCapacity.tasUsage
					}
				}
				gotTASUsage[flavor] = domainUsage
			}
			if diff := cmp.Diff(tc.wantTASUsage, gotTASUsage, cmp.Comparer(resources.Equal)); diff != "" {
				t.Errorf("unexpected TAS usage in the flavor snapshots (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestSnapshotUsesTASNodesOf(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	// Flavors are named after the leaf level of their topology, if any, and the
	// node label they select, and nodes after their zone and pool labels.
	topologies := []*kueue.Topology{
		utiltestingapi.MakeDefaultOneLevelTopology("hostname"),
		utiltestingapi.MakeTopology("rack").Levels("rack").Obj(),
	}
	rfs := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("tas-hostname-zone-a").TopologyName("hostname").NodeLabel("zone", "a").Obj(),
		utiltestingapi.MakeResourceFlavor("tas-hostname-pool-p").TopologyName("hostname").NodeLabel("pool", "p").Obj(),
		utiltestingapi.MakeResourceFlavor("tas-rack-zone-a").TopologyName("rack").NodeLabel("zone", "a").Obj(),
		utiltestingapi.MakeResourceFlavor("non-tas-zone-a").NodeLabel("zone", "a").Obj(),
	}
	readyNode := node.MakeNode("").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("2"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready()
	nodes := []*corev1.Node{
		readyNode.Clone().Name("node-zone-a-pool-p").
			Label(corev1.LabelHostname, "node-zone-a-pool-p").
			Label("zone", "a").Label("pool", "p").Label("rack", "r1").Obj(),
		readyNode.Clone().Name("node-zone-a").
			Label(corev1.LabelHostname, "node-zone-a").
			Label("zone", "a").Label("rack", "r1").Obj(),
	}
	testCases := map[string]struct {
		workload *kueue.Workload
		flavors  []kueue.ResourceFlavorReference
		want     bool
	}{
		"workload on the same flavor as the checked flavor": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "tas-hostname-zone-a", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-zone-a"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(), now).
				Obj(),
			flavors: []kueue.ResourceFlavorReference{"tas-hostname-zone-a"},
			want:    true,
		},
		"workload on another flavor, on a node shared with the checked flavor": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "tas-hostname-pool-p", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-zone-a-pool-p"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(), now).
				Obj(),
			flavors: []kueue.ResourceFlavorReference{"tas-hostname-zone-a"},
			want:    true,
		},
		"workload on another flavor, on a node not shared with the checked flavor": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "tas-hostname-zone-a", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-zone-a"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(), now).
				Obj(),
			flavors: []kueue.ResourceFlavorReference{"tas-hostname-pool-p"},
			want:    false,
		},
		"workload on a node of only one of the checked flavors": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "tas-hostname-zone-a", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-zone-a"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(), now).
				Obj(),
			flavors: []kueue.ResourceFlavorReference{"tas-hostname-pool-p", "tas-hostname-zone-a"},
			want:    true,
		},
		// Only flavors with a hostname leaf level account for the usage of each
		// other on the nodes they share.
		"workload on a node shared with a checked flavor without a hostname leaf level": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "tas-hostname-zone-a", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-zone-a"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(), now).
				Obj(),
			flavors: []kueue.ResourceFlavorReference{"tas-rack-zone-a"},
			want:    false,
		},
		"workload on a flavor without a hostname leaf level, on a rack named like a node of the checked flavor": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest("rack").
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "tas-rack-zone-a", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"rack"}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-zone-a"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(), now).
				Obj(),
			flavors: []kueue.ResourceFlavorReference{"tas-hostname-zone-a"},
			want:    false,
		},
		// Workloads without TAS run pods on nodes too, but Kueue tracks those pods
		// only as non-TAS usage of the nodes, not as TAS usage of the workload, so
		// such workloads never count as using the nodes of the checked flavor.
		"workload on a flavor without TAS, on nodes shared with the checked flavor": {
			workload: utiltestingapi.MakeWorkload("wl", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "non-tas-zone-a", "1").
						Obj()).
					Obj(), now).
				Obj(),
			flavors: []kueue.ResourceFlavorReference{"tas-hostname-zone-a"},
			want:    false,
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient())
			for _, rf := range rfs {
				cache.AddOrUpdateResourceFlavor(log, rf)
			}
			for _, topology := range topologies {
				cache.AddOrUpdateTopology(log, topology)
			}
			for _, n := range nodes {
				cache.TASCache().SyncNode(n)
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}

			got := snapshot.UsesTASNodesOf(workload.NewInfo(log, tc.workload), sets.New(tc.flavors...))
			if got != tc.want {
				t.Errorf("UsesTASNodesOf() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSnapshotLog is a sanity check for logging the snapshot, which the
// scheduler does on every scheduling cycle when running with high verbosity.
func TestSnapshotLog(t *testing.T) {
	testCases := map[string]struct {
		nodes []*corev1.Node
		// wantFreeCapacityPerDomain holds one entry per logged "TAS Snapshot
		// Free Capacity" line, so a case can also assert that nothing is logged.
		wantFreeCapacityPerDomain []any
	}{
		"domain with capacity, but no admitted TAS workloads": {
			nodes: []*corev1.Node{
				node.MakeNode("node-a").
					Label(corev1.LabelHostname, "node-a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			wantFreeCapacityPerDomain: []any{`{"node-a":{"freeCapacity":{"cpu":"2","pods":"10"},"tasUsage":{}}}`},
		},
		"multiple domains are reported in a stable order": {
			nodes: []*corev1.Node{
				node.MakeNode("node-b").
					Label(corev1.LabelHostname, "node-b").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("5"),
					}).
					Ready().
					Obj(),
				node.MakeNode("node-a").
					Label(corev1.LabelHostname, "node-a").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			wantFreeCapacityPerDomain: []any{`{"node-a":{"freeCapacity":{"cpu":"2","pods":"10"},"tasUsage":{}},"node-b":{"freeCapacity":{"cpu":"1","pods":"5"},"tasUsage":{}}}`},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			clientBuilder := utiltesting.NewClientBuilder()
			_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
			cache := New(clientBuilder.Build())

			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("tas-flavor").TopologyName("topology").Obj())
			cache.AddOrUpdateTopology(log, utiltestingapi.MakeDefaultOneLevelTopology("topology"))
			cq := utiltestingapi.MakeClusterQueue("tas-cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(corev1.ResourceCPU, "10").Obj()).
				Obj()
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Failed adding ClusterQueue: %v", err)
			}
			for _, n := range tc.nodes {
				cache.TASCache().SyncNode(n)
			}

			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Failed building snapshot: %v", err)
			}

			var entries []map[string]any
			capturingLog := funcr.NewJSON(func(obj string) {
				entry := make(map[string]any)
				if err := json.Unmarshal([]byte(obj), &entry); err != nil {
					t.Errorf("Failed to parse log entry %q: %v", obj, err)
					return
				}
				entries = append(entries, entry)
			}, funcr.Options{})

			snapshot.Log(capturingLog)

			var gotFreeCapacityPerDomain []any
			for _, entry := range entries {
				if entry["msg"] == "TAS Snapshot Free Capacity" {
					gotFreeCapacityPerDomain = append(gotFreeCapacityPerDomain, entry["freeCapacityPerDomain"])
				}
			}
			if diff := cmp.Diff(tc.wantFreeCapacityPerDomain, gotFreeCapacityPerDomain); diff != "" {
				t.Errorf("Unexpected logged TAS free capacity (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestSnapshotLogCohortRef(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	cache := New(utiltesting.NewFakeClient())

	if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("cohort-a").Obj()); err != nil {
		t.Fatalf("Failed adding Cohort: %v", err)
	}
	if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq-with-cohort").Cohort("cohort-a").Obj()); err != nil {
		t.Fatalf("Failed adding ClusterQueue with cohort: %v", err)
	}
	if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq-without-cohort").Obj()); err != nil {
		t.Fatalf("Failed adding ClusterQueue without cohort: %v", err)
	}

	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Failed building snapshot: %v", err)
	}

	var entries []map[string]any
	capturingLog := funcr.NewJSON(func(obj string) {
		entry := make(map[string]any)
		if err := json.Unmarshal([]byte(obj), &entry); err != nil {
			t.Errorf("Failed to parse log entry %q: %v", obj, err)
			return
		}
		entries = append(entries, entry)
	}, funcr.Options{})

	snapshot.Log(capturingLog)

	wantCohortRef := map[string]any{"name": "cohort-a"}
	var foundCQWithCohort, foundCQWithoutCohort, foundCohort bool
	for _, entry := range entries {
		switch entry["msg"] {
		case "Found ClusterQueue":
			cqRef, ok := entry["clusterQueue"].(map[string]any)
			if !ok {
				t.Fatalf("Expected clusterQueue to be ObjectRef map, got %T (%v)", entry["clusterQueue"], entry["clusterQueue"])
			}
			switch cqRef["name"] {
			case "cq-with-cohort":
				foundCQWithCohort = true
				if diff := cmp.Diff(wantCohortRef, entry["cohort"]); diff != "" {
					t.Errorf("Unexpected cohort field for cq-with-cohort (-want,+got):\n%s", diff)
				}
			case "cq-without-cohort":
				foundCQWithoutCohort = true
				if cohortVal, exists := entry["cohort"]; exists {
					t.Errorf("Expected cohort field to be omitted for cq-without-cohort, got %#v", cohortVal)
				}
			}
		case "Found cohort":
			foundCohort = true
			if diff := cmp.Diff(wantCohortRef, entry["cohort"]); diff != "" {
				t.Errorf("Unexpected cohort field for Found cohort (-want,+got):\n%s", diff)
			}
		}
	}

	if !foundCQWithCohort {
		t.Errorf("Did not find log entry for cq-with-cohort")
	}
	if !foundCQWithoutCohort {
		t.Errorf("Did not find log entry for cq-without-cohort")
	}
	if !foundCohort {
		t.Errorf("Did not find log entry for cohort-a")
	}
}

func TestSnapshotAddRemoveWorkload(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	flavors := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("default").Obj(),
		utiltestingapi.MakeResourceFlavor("alpha").Obj(),
		utiltestingapi.MakeResourceFlavor("beta").Obj(),
	}
	clusterQueues := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("c1").
			Cohort("cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "6").Obj(),
			).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("alpha").Resource(corev1.ResourceMemory, "6Gi").Obj(),
				*utiltestingapi.MakeFlavorQuotas("beta").Resource(corev1.ResourceMemory, "6Gi").Obj(),
			).
			Obj(),
		utiltestingapi.MakeClusterQueue("c2").
			Cohort("cohort").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "6").Obj(),
			).
			Obj(),
	}
	workloads := []kueue.Workload{
		*utiltestingapi.MakeWorkload("c1-cpu", "").
			Request(corev1.ResourceCPU, "1").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("c1").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "1000m").
					Obj()).
				Obj(), now).
			Obj(),
		*utiltestingapi.MakeWorkload("c1-memory-alpha", "").
			Request(corev1.ResourceMemory, "1Gi").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("c1").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceMemory, "alpha", "1Gi").
					Obj()).
				Obj(), now).
			Obj(),
		*utiltestingapi.MakeWorkload("c1-memory-beta", "").
			Request(corev1.ResourceMemory, "1Gi").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("c1").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceMemory, "beta", "1Gi").
					Obj()).
				Obj(), now).
			Obj(),
		*utiltestingapi.MakeWorkload("c2-cpu-1", "").
			Request(corev1.ResourceCPU, "1").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("c2").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "1000m").
					Obj()).
				Obj(), now).
			Obj(),
		*utiltestingapi.MakeWorkload("c2-cpu-2", "").
			Request(corev1.ResourceCPU, "1").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("c2").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "1000m").
					Obj()).
				Obj(), now).
			Obj(),
	}

	ctx, log := utiltesting.ContextWithLog(t)
	cl := utiltesting.NewClientBuilder().WithLists(&kueue.WorkloadList{Items: workloads}).Build()

	cqCache := New(cl)
	for _, flv := range flavors {
		cqCache.AddOrUpdateResourceFlavor(log, flv)
	}
	for _, cq := range clusterQueues {
		if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
		}
	}
	wlInfos := make(map[workload.Reference]*workload.Info, len(workloads))
	for _, cq := range cqCache.hm.ClusterQueues() {
		for _, wl := range cq.Workloads {
			wlInfos[workload.Key(wl.Obj)] = wl
		}
	}
	initialSnapshot, err := cqCache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error while building snapshot: %v", err)
	}
	initialCohortResources := initialSnapshot.ClusterQueue("c1").Parent().ResourceNode.SubtreeQuota
	cases := map[string]struct {
		remove []workload.Reference
		add    []workload.Reference
		want   Snapshot
	}{
		"no-op remove add": {
			remove: []workload.Reference{"/c1-cpu", "/c2-cpu-1"},
			add:    []workload.Reference{"/c1-cpu", "/c2-cpu-1"},
			want:   *initialSnapshot,
		},
		"remove all": {
			remove: []workload.Reference{"/c1-cpu", "/c1-memory-alpha", "/c1-memory-beta", "/c2-cpu-1", "/c2-cpu-2"},
			want: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "cohort",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(0),
							{Flavor: "alpha", Resource: corev1.ResourceMemory}: resources.NewAmount(0),
							{Flavor: "beta", Resource: corev1.ResourceMemory}:  resources.NewAmount(0),
						},
						SubtreeQuota: initialCohortResources,
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"cohort": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"c1": {
								Name:              "c1",
								Workloads:         make(map[workload.Reference]*workload.Info),
								ResourceGroups:    cqCache.hm.ClusterQueue("c1").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(0),
										{Flavor: "alpha", Resource: corev1.ResourceMemory}: resources.NewAmount(0),
										{Flavor: "beta", Resource: corev1.ResourceMemory}:  resources.NewAmount(0),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(6_000),
										{Flavor: "alpha", Resource: corev1.ResourceMemory}: resources.NewAmount(utiltesting.Gi * 6),
										{Flavor: "beta", Resource: corev1.ResourceMemory}:  resources.NewAmount(utiltesting.Gi * 6),
									},
								},
							},
							"c2": {
								Name:                          "c2",
								Workloads:                     make(map[workload.Reference]*workload.Info),
								ResourceGroups:                cqCache.hm.ClusterQueue("c2").ResourceGroups,
								FlavorFungibility:             defaultFlavorFungibility,
								FairWeight:                    defaultWeight,
								AllocatableResourceGeneration: 1,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000),
									},
								},
							},
						},
					),
				}
			}(),
		},
		"remove c1-cpu": {
			remove: []workload.Reference{"/c1-cpu"},
			want: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "cohort",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(2_000),
							{Flavor: "alpha", Resource: corev1.ResourceMemory}: resources.NewAmount(utiltesting.Gi),
							{Flavor: "beta", Resource: corev1.ResourceMemory}:  resources.NewAmount(utiltesting.Gi),
						},
						SubtreeQuota: initialCohortResources,
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"cohort": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"c1": {
								Name: "c1",
								Workloads: map[workload.Reference]*workload.Info{
									"/c1-memory-alpha": nil,
									"/c1-memory-beta":  nil,
								},
								ResourceGroups:    cqCache.hm.ClusterQueue("c1").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(0),
										{Flavor: "alpha", Resource: corev1.ResourceMemory}: resources.NewAmount(utiltesting.Gi),
										{Flavor: "beta", Resource: corev1.ResourceMemory}:  resources.NewAmount(utiltesting.Gi),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(6_000),
										{Flavor: "alpha", Resource: corev1.ResourceMemory}: resources.NewAmount(utiltesting.Gi * 6),
										{Flavor: "beta", Resource: corev1.ResourceMemory}:  resources.NewAmount(utiltesting.Gi * 6),
									},
								},
							},
							"c2": {
								Name: "c2",
								Workloads: map[workload.Reference]*workload.Info{
									"/c2-cpu-1": nil,
									"/c2-cpu-2": nil,
								},
								ResourceGroups:                cqCache.hm.ClusterQueue("c2").ResourceGroups,
								FlavorFungibility:             defaultFlavorFungibility,
								FairWeight:                    defaultWeight,
								AllocatableResourceGeneration: 1,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000),
									},
								},
							},
						},
					),
				}
			}(),
		},
		"remove c1-memory-alpha": {
			remove: []workload.Reference{"/c1-memory-alpha"},
			want: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "cohort",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(3_000),
							{Flavor: "alpha", Resource: corev1.ResourceMemory}: resources.NewAmount(0),
							{Flavor: "beta", Resource: corev1.ResourceMemory}:  resources.NewAmount(utiltesting.Gi),
						},
						SubtreeQuota: initialCohortResources,
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"cohort": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"c1": {
								Name: "c1",
								Workloads: map[workload.Reference]*workload.Info{
									"/c1-memory-alpha": nil,
									"/c1-memory-beta":  nil,
								},
								ResourceGroups:    cqCache.hm.ClusterQueue("c1").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(1_000),
										{Flavor: "alpha", Resource: corev1.ResourceMemory}: resources.NewAmount(0),
										{Flavor: "beta", Resource: corev1.ResourceMemory}:  resources.NewAmount(utiltesting.Gi),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}:  resources.NewAmount(6_000),
										{Flavor: "alpha", Resource: corev1.ResourceMemory}: resources.NewAmount(utiltesting.Gi * 6),
										{Flavor: "beta", Resource: corev1.ResourceMemory}:  resources.NewAmount(utiltesting.Gi * 6),
									},
								},
							},
							"c2": {
								Name: "c2",
								Workloads: map[workload.Reference]*workload.Info{
									"/c2-cpu-1": nil,
									"/c2-cpu-2": nil,
								},
								ResourceGroups:    cqCache.hm.ClusterQueue("c2").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(2_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000),
									},
								},
							},
						},
					),
				}
			}(),
		},
	}
	cmpOpts := append(snapCmpOpts,
		cmpopts.IgnoreFields(ClusterQueueSnapshot{}, "NamespaceSelector", "Preemption", "Status", "AllocatableResourceGeneration"),
		cmpopts.IgnoreFields(resourceNode{}, "Quotas"),
		cmpopts.IgnoreFields(Snapshot{}, "ResourceFlavors", "ShallowSimulator", "DeepSimulator", "NativeNodeEvaluator", "DRAChecker"),
		cmpopts.IgnoreTypes(&workload.Info{}))
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			snap, err := cqCache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			for _, name := range tc.remove {
				snap.RemoveWorkload(wlInfos[name])
			}
			for _, name := range tc.add {
				snap.AddWorkload(wlInfos[name])
			}
			if diff := cmp.Diff(tc.want, *snap, cmpOpts...); diff != "" {
				t.Errorf("Unexpected snapshot state after operations (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestSimulateWorkloadRemovalWithPartialPreemption(t *testing.T) {
	fr := resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}
	cases := map[string]struct {
		reducedCount     int32
		wantUsageAfter   int64
		wantWorkloadKept bool
	}{
		"whole eviction removes the workload and all of its usage": {
			reducedCount:     0,
			wantUsageAfter:   0,
			wantWorkloadKept: false,
		},
		"partial preemption keeps the reduced workload and releases only the shrunk usage": {
			reducedCount:     2,
			wantUsageAfter:   2_000,
			wantWorkloadKept: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			now := time.Now()
			full := workload.NewInfo(log, utiltestingapi.MakeWorkload("victim", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "6").
						Count(6).Obj()).Obj(), now).Obj())
			full.ClusterQueue = "cq"

			replacement := WorkloadReplacement{Full: full}
			if tc.reducedCount > 0 {
				reduced := workload.NewInfo(log, full.Obj.DeepCopy())
				reduced.ClusterQueue = "cq"
				reduced.TotalRequests[0] = *full.TotalRequests[0].ScaledTo(tc.reducedCount)
				replacement.Reduced = reduced
			}

			cohort := &CohortSnapshot{
				Name:         "cohort",
				ResourceNode: resourceNode{Usage: resources.FlavorResourceQuantities{fr: resources.NewAmount(6_000)}},
				Cohort:       hierarchy.NewCohort[*ClusterQueueSnapshot, *CohortSnapshot](),
			}
			cq := &ClusterQueueSnapshot{
				Name:         "cq",
				Workloads:    map[workload.Reference]*workload.Info{workload.Key(full.Obj): full},
				ResourceNode: resourceNode{Usage: resources.FlavorResourceQuantities{fr: resources.NewAmount(6_000)}},
			}
			manager := hierarchy.NewManagerForTest(
				map[kueue.CohortReference]*CohortSnapshot{"cohort": cohort},
				map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{"cq": cq},
			)
			manager.UpdateClusterQueueEdge("cq", "cohort")
			snapshot := &Snapshot{Manager: manager}

			revert := snapshot.SimulateWorkloadRemoval([]WorkloadReplacement{replacement})

			if got := cq.ResourceNode.Usage[fr].CmpInt64(tc.wantUsageAfter); got != 0 {
				t.Errorf("ClusterQueue usage after removal = %v, want %d", cq.ResourceNode.Usage[fr], tc.wantUsageAfter)
			}
			if got := cohort.ResourceNode.Usage[fr].CmpInt64(tc.wantUsageAfter); got != 0 {
				t.Errorf("Cohort usage after removal = %v, want %d", cohort.ResourceNode.Usage[fr], tc.wantUsageAfter)
			}
			gotWl, kept := cq.Workloads[workload.Key(full.Obj)]
			if kept != tc.wantWorkloadKept {
				t.Errorf("workload kept in ClusterQueue = %v, want %v", kept, tc.wantWorkloadKept)
			}
			if tc.wantWorkloadKept && gotWl != replacement.Reduced {
				t.Error("kept workload was not replaced with reduced info")
			}

			revert()
			if got := cq.ResourceNode.Usage[fr].CmpInt64(6_000); got != 0 {
				t.Errorf("ClusterQueue usage after revert = %v, want 6000", cq.ResourceNode.Usage[fr])
			}
			if got := cohort.ResourceNode.Usage[fr].CmpInt64(6_000); got != 0 {
				t.Errorf("Cohort usage after revert = %v, want 6000", cohort.ResourceNode.Usage[fr])
			}
			if got := cq.Workloads[workload.Key(full.Obj)]; got != full {
				t.Error("snapshot workload was not restored to full info")
			}
		})
	}
}

func TestSimulatePartialWorkloadPreemption(t *testing.T) {
	fr := resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}
	cases := map[string]struct {
		partial        bool
		wantUsageAfter int64
	}{
		"partial preemption hides the victim and keeps the quota of the Pods it retains": {
			partial:        true,
			wantUsageAfter: 4_000,
		},
		"an eviction removes the victim and all of its usage": {
			wantUsageAfter: 0,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			now := time.Now()

			victim := workload.NewInfo(log, utiltestingapi.MakeWorkload("victim", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "6").
						Count(6).Obj()).Obj(), now).Obj())
			victim.ClusterQueue = "cq"
			reduced := workload.NewInfo(log, victim.Obj.DeepCopy())
			reduced.ClusterQueue = "cq"
			reduced.TotalRequests[0] = *victim.TotalRequests[0].ScaledTo(4)

			evictedVictim := workload.NewInfo(log, utiltestingapi.MakeWorkload("evicted-victim", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 2).Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "2").
						Count(2).Obj()).Obj(), now).Obj())
			evictedVictim.ClusterQueue = "cq"

			cohort := &CohortSnapshot{
				Name:         "cohort",
				ResourceNode: resourceNode{Usage: resources.FlavorResourceQuantities{fr: resources.NewAmount(8_000)}},
				Cohort:       hierarchy.NewCohort[*ClusterQueueSnapshot, *CohortSnapshot](),
			}
			cq := &ClusterQueueSnapshot{
				Name: "cq",
				Workloads: map[workload.Reference]*workload.Info{
					workload.Key(victim.Obj):        victim,
					workload.Key(evictedVictim.Obj): evictedVictim,
				},
				ResourceNode: resourceNode{Usage: resources.FlavorResourceQuantities{fr: resources.NewAmount(8_000)}},
			}
			manager := hierarchy.NewManagerForTest(
				map[kueue.CohortReference]*CohortSnapshot{"cohort": cohort},
				map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{"cq": cq},
			)
			manager.UpdateClusterQueueEdge("cq", "cohort")
			snapshot := &Snapshot{Manager: manager}

			var partialReverts []func()
			evictions := []*workload.Info{evictedVictim}
			if tc.partial {
				preemptedUsage := workload.Usage{
					Quota: workload.ResourceUsage{
						Assigned: victim.ResourceUsage().Assigned.Sub(reduced.ResourceUsage().Assigned),
					},
				}
				partialReverts = append(partialReverts, snapshot.SimulatePartialWorkloadPreemption(victim, preemptedUsage))
			} else {
				evictions = append(evictions, victim)
			}
			revertEvictions := snapshot.SimulateRemovals(ctx, log, cq, evictions)
			revert := func() {
				revertEvictions()
				for _, revertPartial := range slices.Backward(partialReverts) {
					revertPartial()
				}
			}

			if got := cq.ResourceNode.Usage[fr].CmpInt64(tc.wantUsageAfter); got != 0 {
				t.Errorf("ClusterQueue usage after the simulations = %v, want %d", cq.ResourceNode.Usage[fr], tc.wantUsageAfter)
			}
			if got := cohort.ResourceNode.Usage[fr].CmpInt64(tc.wantUsageAfter); got != 0 {
				t.Errorf("Cohort usage after the simulations = %v, want %d", cohort.ResourceNode.Usage[fr], tc.wantUsageAfter)
			}
			for _, key := range []workload.Reference{workload.Key(victim.Obj), workload.Key(evictedVictim.Obj)} {
				if _, kept := cq.Workloads[key]; kept {
					t.Errorf("workload %q is still in the ClusterQueue", key)
				}
			}

			revert()

			if got := cq.ResourceNode.Usage[fr].CmpInt64(8_000); got != 0 {
				t.Errorf("ClusterQueue usage after revert = %v, want 8000", cq.ResourceNode.Usage[fr])
			}
			if got := cohort.ResourceNode.Usage[fr].CmpInt64(8_000); got != 0 {
				t.Errorf("Cohort usage after revert = %v, want 8000", cohort.ResourceNode.Usage[fr])
			}
			if got := cq.Workloads[workload.Key(victim.Obj)]; got != victim {
				t.Error("the victim was not restored to its full info")
			}
			if got := cq.Workloads[workload.Key(evictedVictim.Obj)]; got != evictedVictim {
				t.Error("the evicted workload was not restored to its full info")
			}
		})
	}
}

func TestSnapshotAddRemoveWorkloadWithLendingLimit(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	flavors := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("default").Obj(),
	}
	clusterQueues := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("lend-a").
			Cohort("lend").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10", "", "4").Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("lend-b").
			Cohort("lend").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10", "", "6").Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyNever,
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
			}).
			Obj(),
	}
	workloads := []kueue.Workload{
		*utiltestingapi.MakeWorkload("lend-a-1", "").
			Request(corev1.ResourceCPU, "1").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("lend-a").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "1").
					Obj()).
				Obj(), now).
			Obj(),
		*utiltestingapi.MakeWorkload("lend-a-2", "").
			Request(corev1.ResourceCPU, "9").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("lend-a").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "9").
					Obj()).
				Obj(), now).
			Obj(),
		*utiltestingapi.MakeWorkload("lend-a-3", "").
			Request(corev1.ResourceCPU, "6").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("lend-a").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "6").
					Obj()).
				Obj(), now).
			Obj(),
		*utiltestingapi.MakeWorkload("lend-b-1", "").
			Request(corev1.ResourceCPU, "4").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("lend-b").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "4").
					Obj()).
				Obj(), now).
			Obj(),
	}

	ctx, log := utiltesting.ContextWithLog(t)
	cl := utiltesting.NewClientBuilder().WithLists(&kueue.WorkloadList{Items: workloads}).Build()

	cqCache := New(cl)
	for _, flv := range flavors {
		cqCache.AddOrUpdateResourceFlavor(log, flv)
	}
	for _, cq := range clusterQueues {
		if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
		}
	}
	wlInfos := make(map[workload.Reference]*workload.Info, len(workloads))
	for _, cq := range cqCache.hm.ClusterQueues() {
		for _, wl := range cq.Workloads {
			wlInfos[workload.Key(wl.Obj)] = wl
		}
	}
	initialSnapshot, err := cqCache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("unexpected error while building snapshot: %v", err)
	}
	initialCohortResources := initialSnapshot.ClusterQueue("lend-a").Parent().ResourceNode.SubtreeQuota
	cases := map[string]struct {
		remove []workload.Reference
		add    []workload.Reference
		want   Snapshot
	}{
		"remove all then add all": {
			remove: []workload.Reference{"/lend-a-1", "/lend-a-2", "/lend-a-3", "/lend-b-1"},
			add:    []workload.Reference{"/lend-a-1", "/lend-a-2", "/lend-a-3", "/lend-b-1"},
			want:   *initialSnapshot,
		},
		"remove all": {
			remove: []workload.Reference{"/lend-a-1", "/lend-a-2", "/lend-a-3", "/lend-b-1"},
			want: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "lend",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
						},
						SubtreeQuota: initialCohortResources,
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"lend": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"lend-a": {
								Name:              "lend-a",
								Workloads:         make(map[workload.Reference]*workload.Info),
								ResourceGroups:    cqCache.hm.ClusterQueue("lend-a").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
							"lend-b": {
								Name:              "lend-b",
								Workloads:         make(map[workload.Reference]*workload.Info),
								ResourceGroups:    cqCache.hm.ClusterQueue("lend-b").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
						},
					),
				}
			}(),
		},
		"remove workload, but still using quota over GuaranteedQuota": {
			remove: []workload.Reference{"/lend-a-2"},
			want: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "lend",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
						},
						SubtreeQuota: initialCohortResources,
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"lend": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"lend-a": {
								Name:              "lend-a",
								Workloads:         make(map[workload.Reference]*workload.Info),
								ResourceGroups:    cqCache.hm.ClusterQueue("lend-a").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(7_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
							"lend-b": {
								Name:                          "lend-b",
								Workloads:                     make(map[workload.Reference]*workload.Info),
								ResourceGroups:                cqCache.hm.ClusterQueue("lend-b").ResourceGroups,
								FlavorFungibility:             defaultFlavorFungibility,
								FairWeight:                    defaultWeight,
								AllocatableResourceGeneration: 1,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
						},
					),
				}
			}(),
		},
		"remove wokload, using same quota as GuaranteedQuota": {
			remove: []workload.Reference{"/lend-a-1", "/lend-a-2"},
			want: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "lend",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
						},
						SubtreeQuota: initialCohortResources,
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"lend": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"lend-a": {
								Name:              "lend-a",
								Workloads:         make(map[workload.Reference]*workload.Info),
								ResourceGroups:    cqCache.hm.ClusterQueue("lend-a").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
							"lend-b": {
								Name:                          "lend-b",
								Workloads:                     make(map[workload.Reference]*workload.Info),
								ResourceGroups:                cqCache.hm.ClusterQueue("lend-b").ResourceGroups,
								FlavorFungibility:             defaultFlavorFungibility,
								FairWeight:                    defaultWeight,
								AllocatableResourceGeneration: 1,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
						},
					),
				}
			}(),
		},
		"remove workload, using less quota than GuaranteedQuota": {
			remove: []workload.Reference{"/lend-a-2", "/lend-a-3"},
			want: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "lend",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
						},
						SubtreeQuota: initialCohortResources,
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"lend": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"lend-a": {
								Name:              "lend-a",
								Workloads:         make(map[workload.Reference]*workload.Info),
								ResourceGroups:    cqCache.hm.ClusterQueue("lend-a").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
							"lend-b": {
								Name:                          "lend-b",
								Workloads:                     make(map[workload.Reference]*workload.Info),
								ResourceGroups:                cqCache.hm.ClusterQueue("lend-b").ResourceGroups,
								FlavorFungibility:             defaultFlavorFungibility,
								FairWeight:                    defaultWeight,
								AllocatableResourceGeneration: 1,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(4_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
						},
					),
				}
			}(),
		},
		"remove all then add workload, using less quota than GuaranteedQuota": {
			remove: []workload.Reference{"/lend-a-1", "/lend-a-2", "/lend-a-3", "/lend-b-1"},
			add:    []workload.Reference{"/lend-a-1"},
			want: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "lend",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
						},
						SubtreeQuota: initialCohortResources,
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"lend": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"lend-a": {
								Name:              "lend-a",
								Workloads:         make(map[workload.Reference]*workload.Info),
								ResourceGroups:    cqCache.hm.ClusterQueue("lend-a").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(1_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
							"lend-b": {
								Name:                          "lend-b",
								Workloads:                     make(map[workload.Reference]*workload.Info),
								ResourceGroups:                cqCache.hm.ClusterQueue("lend-b").ResourceGroups,
								FlavorFungibility:             defaultFlavorFungibility,
								FairWeight:                    defaultWeight,
								AllocatableResourceGeneration: 1,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
						},
					),
				}
			}(),
		},
		"remove all then add workload, using same quota as GuaranteedQuota": {
			remove: []workload.Reference{"/lend-a-1", "/lend-a-2", "/lend-a-3", "/lend-b-1"},
			add:    []workload.Reference{"/lend-a-3"},
			want: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "lend",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
						},
						SubtreeQuota: initialCohortResources,
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"lend": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"lend-a": {
								Name:              "lend-a",
								Workloads:         make(map[workload.Reference]*workload.Info),
								ResourceGroups:    cqCache.hm.ClusterQueue("lend-a").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(6_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
							"lend-b": {
								Name:              "lend-b",
								Workloads:         make(map[workload.Reference]*workload.Info),
								ResourceGroups:    cqCache.hm.ClusterQueue("lend-b").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
						},
					),
				}
			}(),
		},
		"remove all then add workload, using quota over GuaranteedQuota": {
			remove: []workload.Reference{"/lend-a-1", "/lend-a-2", "/lend-a-3", "/lend-b-1"},
			add:    []workload.Reference{"/lend-a-2"},
			want: func() Snapshot {
				cohort := &CohortSnapshot{
					Name: "lend",
					ResourceNode: resourceNode{
						Usage: resources.FlavorResourceQuantities{
							{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(3_000),
						},
						SubtreeQuota: initialCohortResources,
					},
				}
				return Snapshot{
					Manager: hierarchy.NewManagerForTest(
						map[kueue.CohortReference]*CohortSnapshot{
							"lend": cohort,
						},
						map[kueue.ClusterQueueReference]*ClusterQueueSnapshot{
							"lend-a": {
								Name:              "lend-a",
								Workloads:         make(map[workload.Reference]*workload.Info),
								ResourceGroups:    cqCache.hm.ClusterQueue("lend-a").ResourceGroups,
								FlavorFungibility: defaultFlavorFungibility,
								FairWeight:        defaultWeight,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(9_000),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
							"lend-b": {
								Name:                          "lend-b",
								Workloads:                     make(map[workload.Reference]*workload.Info),
								ResourceGroups:                cqCache.hm.ClusterQueue("lend-b").ResourceGroups,
								FlavorFungibility:             defaultFlavorFungibility,
								FairWeight:                    defaultWeight,
								AllocatableResourceGeneration: 1,
								ResourceNode: resourceNode{
									Usage: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(0),
									},
									SubtreeQuota: resources.FlavorResourceQuantities{
										{Flavor: "default", Resource: corev1.ResourceCPU}: resources.NewAmount(10_000),
									},
								},
							},
						},
					),
				}
			}(),
		},
	}
	cmpOpts := append(snapCmpOpts,
		cmpopts.IgnoreFields(ClusterQueueSnapshot{}, "NamespaceSelector", "Preemption", "Status", "AllocatableResourceGeneration"),
		cmpopts.IgnoreFields(resourceNode{}, "Quotas"),
		cmpopts.IgnoreFields(Snapshot{}, "ResourceFlavors", "ShallowSimulator", "DeepSimulator", "NativeNodeEvaluator", "DRAChecker"),
		cmpopts.IgnoreTypes(&workload.Info{}))
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			snap, err := cqCache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			for _, name := range tc.remove {
				snap.RemoveWorkload(wlInfos[name])
			}
			for _, name := range tc.add {
				snap.AddWorkload(wlInfos[name])
			}
			if diff := cmp.Diff(tc.want, *snap, cmpOpts...); diff != "" {
				t.Errorf("Unexpected snapshot state after operations (-want,+got):\n%s", diff)
			}
		})
	}
}

type stubSimulatorFactory struct{}

type stubSchedulerSimulator struct {
	simulator.SchedulerSimulator
}

func (s *stubSimulatorFactory) NewSimulator(_ context.Context, _ []*corev1.Node, _ *podtracker.Tracker, _ ...simulator.Option) (simulator.SchedulerSimulator, error) {
	return &stubSchedulerSimulator{}, nil
}

// The device check wraps whichever simulator the cache holds, so it is available to a
// cluster that does not run the scheduler library. Its gate no longer names that one.
func TestSnapshotWrapsTheDeviceCheckOnEitherSimulator(t *testing.T) {
	cases := map[string]struct {
		simulatorFactory     simulator.Factory
		planner              kueue.AssignmentPlannerName
		draEnabled           bool
		wantNativeChecker    bool
		wantSimulatorChecker bool
	}{
		"native evaluator only, gate on": {
			draEnabled:        true,
			wantNativeChecker: true,
		},
		"native evaluator only, gate off": {},
		"with simulator factory, gate on": {
			simulatorFactory:     &stubSimulatorFactory{},
			planner:              kueue.KubeSchedulerShallowIntegration,
			draEnabled:           true,
			wantNativeChecker:    true,
			wantSimulatorChecker: true,
		},
		"with simulator factory, gate off": {
			simulatorFactory: &stubSimulatorFactory{},
			planner:          kueue.KubeSchedulerShallowIntegration,
		},
		"with simulator factory and the WAS planner, gate on": {
			simulatorFactory:     &stubSimulatorFactory{},
			planner:              kueue.KubeSchedulerDeepIntegration,
			draEnabled:           true,
			wantNativeChecker:    true,
			wantSimulatorChecker: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sliEnabled := tc.simulatorFactory != nil
			deep := tc.planner == kueue.KubeSchedulerDeepIntegration
			features.SetFeatureGateDuringTest(t, features.KueueDRADeviceFeasibility, tc.draEnabled)
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, sliEnabled)
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, deep)
			ctx, log := utiltesting.ContextWithLog(t)

			opts := []Option{}
			if tc.simulatorFactory != nil {
				opts = append(opts, WithSimulatorFactory(tc.simulatorFactory))
			}
			cache := New(utiltesting.NewFakeClient(), opts...)
			if tc.planner != "" {
				addSimulatorTestClusterQueues(ctx, t, log, cache, simulatorTestClusterQueue{name: "cq", tas: true, planner: tc.planner})
			}
			snap, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Snapshot() returned error: %v", err)
			}
			if (snap.DRAChecker != nil) != tc.draEnabled {
				t.Errorf("snapshot DRAChecker set = %v, want %v", snap.DRAChecker != nil, tc.draEnabled)
			}
			if snap.NativeNodeEvaluator == nil {
				t.Errorf("snapshot NativeNodeEvaluator is nil, want non-nil")
			}
			sim := snap.ShallowSimulator
			if deep {
				sim = snap.DeepSimulator
			}
			if got := sim != nil; got != sliEnabled {
				t.Errorf("snapshot simulator set = %v, want %v", got, sliEnabled)
			}
			isDRAWrapped := func(v any) bool {
				return v != nil && reflect.TypeOf(v).Elem().PkgPath() == "sigs.k8s.io/kueue/pkg/cache/scheduler/dra"
			}
			if got := isDRAWrapped(snap.NativeNodeEvaluator); got != tc.wantNativeChecker {
				t.Errorf("snapshot NativeNodeEvaluator wrapped by DRA checker = %v, want %v", got, tc.wantNativeChecker)
			}
			if got := isDRAWrapped(sim); got != tc.wantSimulatorChecker {
				t.Errorf("snapshot simulator wrapped by DRA checker = %v, want %v", got, tc.wantSimulatorChecker)
			}
		})
	}
}

type simulatorTestClusterQueue struct {
	name    string
	tas     bool
	planner kueue.AssignmentPlannerName
	// inactive makes the ClusterQueue use a missing flavor besides the TAS one.
	inactive bool
}

func addSimulatorTestClusterQueues(ctx context.Context, t *testing.T, log logr.Logger, cache *Cache, cqs ...simulatorTestClusterQueue) {
	t.Helper()
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("tas").TopologyName("topology").Obj())
	cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("plain").Obj())
	cache.AddOrUpdateTopology(log, utiltestingapi.MakeDefaultOneLevelTopology("topology"))
	for _, cq := range cqs {
		flavors := []string{"plain"}
		switch {
		case cq.inactive:
			flavors = []string{"tas", "missing"}
		case cq.tas:
			flavors = []string{"tas"}
		}
		var quotas []kueue.FlavorQuotas
		for _, flavor := range flavors {
			quotas = append(quotas, *utiltestingapi.MakeFlavorQuotas(flavor).Resource(corev1.ResourceCPU, "1").Obj())
		}
		wrapper := utiltestingapi.MakeClusterQueue(cq.name).ResourceGroup(quotas...)
		if cq.planner != "" {
			wrapper.Annotation(kueue.PreferredAssignmentPlannerAnnotation, string(cq.planner))
		}
		if err := cache.AddClusterQueue(ctx, wrapper.Obj()); err != nil {
			t.Fatalf("Adding ClusterQueue %q: %v", cq.name, err)
		}
	}
}

func TestSnapshotSetsUpOnlyTheNeededSimulators(t *testing.T) {
	cases := map[string]struct {
		deepIntegration bool
		cqs             []simulatorTestClusterQueue
		wantShallow     bool
		wantDeep        bool
	}{
		"no ClusterQueue": {
			deepIntegration: true,
		},
		"KueueNative with a TAS flavor": {
			deepIntegration: true,
			cqs:             []simulatorTestClusterQueue{{name: "native", tas: true}},
		},
		"shallow integration with a TAS flavor": {
			deepIntegration: true,
			cqs:             []simulatorTestClusterQueue{{name: "shallow", tas: true, planner: kueue.KubeSchedulerShallowIntegration}},
			wantShallow:     true,
		},
		"WAS planner with a TAS flavor": {
			deepIntegration: true,
			cqs:             []simulatorTestClusterQueue{{name: "deep", tas: true, planner: kueue.KubeSchedulerDeepIntegration}},
			wantDeep:        true,
		},
		"both planners with a TAS flavor": {
			deepIntegration: true,
			cqs: []simulatorTestClusterQueue{
				{name: "shallow", tas: true, planner: kueue.KubeSchedulerShallowIntegration},
				{name: "deep", tas: true, planner: kueue.KubeSchedulerDeepIntegration},
			},
			wantShallow: true,
			wantDeep:    true,
		},
		"no TAS flavor": {
			deepIntegration: true,
			cqs: []simulatorTestClusterQueue{
				{name: "shallow", planner: kueue.KubeSchedulerShallowIntegration},
				{name: "deep", planner: kueue.KubeSchedulerDeepIntegration},
			},
		},
		"inactive ClusterQueues": {
			deepIntegration: true,
			cqs: []simulatorTestClusterQueue{
				{name: "shallow", inactive: true, planner: kueue.KubeSchedulerShallowIntegration},
				{name: "deep", inactive: true, planner: kueue.KubeSchedulerDeepIntegration},
			},
		},
		"WAS planner annotation without SchedulerLibraryDeepIntegration": {
			cqs:         []simulatorTestClusterQueue{{name: "deep", tas: true, planner: kueue.KubeSchedulerDeepIntegration}},
			wantShallow: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, tc.deepIntegration)
			ctx, log := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient(), WithSimulatorFactory(&stubSimulatorFactory{}))
			addSimulatorTestClusterQueues(ctx, t, log, cache, tc.cqs...)
			snap, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Snapshot() returned error: %v", err)
			}
			if got := snap.ShallowSimulator != nil; got != tc.wantShallow {
				t.Errorf("snapshot ShallowSimulator set = %v, want %v", got, tc.wantShallow)
			}
			if got := snap.DeepSimulator != nil; got != tc.wantDeep {
				t.Errorf("snapshot DeepSimulator set = %v, want %v", got, tc.wantDeep)
			}
		})
	}
}

func TestSnapshotErrorsWhenSimulatorNotConfigured(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
	ctx, log := utiltesting.ContextWithLog(t)

	cache := New(utiltesting.NewFakeClient())
	if _, err := cache.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot() without a ClusterQueue which needs a simulator returned error: %v", err)
	}
	addSimulatorTestClusterQueues(ctx, t, log, cache, simulatorTestClusterQueue{name: "cq", tas: true})
	snap, err := cache.Snapshot(ctx)
	if err == nil {
		t.Fatalf("Snapshot() returned nil error, want error; snap = %v", snap)
	}
	if want := "scheduler-library simulator not configured"; err.Error() != want {
		t.Errorf("Snapshot() error = %q, want %q", err.Error(), want)
	}
}

// DevicesFit checks a Workload's devices against those the admitted Workloads hold.
func TestSnapshotDevicesFit(t *testing.T) {
	jobGVK := schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}
	gpuSpec := corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "c", Image: "busybox"}},
		ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimTemplateName: new("gpu-template")}},
	}
	gpuNode := node.MakeNode("gpu-node").Label(corev1.LabelHostname, "gpu-node").Ready().Obj()
	cases := map[string]struct {
		listFails bool
		objects   []client.Object
		nodes     []*corev1.Node
		pods      []*corev1.Pod
		admitted  []*kueue.Workload
		podSpec   corev1.PodSpec
		wantFits  bool
	}{
		"a Workload without devices is not checked": {
			listFails: true,
			podSpec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
			wantFits:  true,
		},
		// A check that fails reports no fit, so the Workload is not admitted without its devices.
		"a check that cannot list the devices reports no fit": {
			listFails: true,
			podSpec:   gpuSpec,
		},
		// The Pod carries the admitted Workload's name, but an earlier Job owns it, so it is
		// not one of the Workload's Pods and the Workload still holds the other GPU.
		"a Pod of an earlier Job with the same Workload name does not count as bound": {
			objects: []client.Object{
				testingdra.MakeDeviceClass("gpu.example.com").Obj(),
				utiltesting.MakeResourceClaimTemplate("gpu-template", "default").
					DeviceRequest("gpu", "gpu.example.com", 1).
					Obj(),
				testingdra.MakeResourceSlice("gpu-node-slice", "gpu.example.com").
					NodeName("gpu-node").
					Pool("gpu-pool", 1, 1).
					Device("gpu-0").
					Device("gpu-1").
					Obj(),
				utiltesting.MakeResourceClaim("earlier-0-gpu", "default").
					DeviceRequest("gpu", "gpu.example.com", 1).
					Allocated("gpu", "gpu.example.com", "gpu-pool", "gpu-0").
					Obj(),
			},
			nodes: []*corev1.Node{gpuNode},
			pods: []*corev1.Pod{
				testingpod.MakePod("earlier-0", "default").
					Annotation(kueue.WorkloadAnnotation, "wl").
					Label(constants.PodSetLabel, "main").
					OwnerReferenceWithUID("wl", jobGVK, "earlier-uid").
					ResourceClaimTemplate("gpu", "gpu-template").
					NodeName("gpu-node").
					Obj(),
			},
			admitted: []*kueue.Workload{
				utiltestingapi.MakeWorkload("wl", "default").
					ControllerReference(jobGVK, "wl", "job-uid").
					PodSets(*utiltestingapi.MakePodSet("main", 1).PodSpec(gpuSpec).Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(
						utiltestingapi.MakePodSetAssignment("main").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"gpu-node"}, 1).Obj()).
								Obj()).
							Obj(),
					).Obj(), time.Now()).
					Obj(),
			},
			podSpec: gpuSpec,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.KueueDRADeviceFeasibility, true)
			ctx, log := utiltesting.ContextWithLog(t)
			builder := utiltesting.NewClientBuilder().WithObjects(tc.objects...)
			if tc.listFails {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						return errors.New("list failed")
					},
				})
			}
			cache := New(builder.Build())
			for _, n := range tc.nodes {
				cache.TASCache().SyncNode(n)
			}
			for _, pod := range tc.pods {
				cache.TrackPod(ctx, pod)
			}
			if len(tc.admitted) > 0 {
				if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").Obj()); err != nil {
					t.Fatalf("AddClusterQueue() returned error: %v", err)
				}
			}
			for _, wl := range tc.admitted {
				cache.AddOrUpdateWorkload(ctx, log, wl)
			}
			snap, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Snapshot() returned error: %v", err)
			}
			wl := utiltestingapi.MakeWorkload("other", "default").
				PodSets(*utiltestingapi.MakePodSet("main", 1).PodSpec(tc.podSpec).Obj()).
				Obj()
			psas := []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("main").Count(1).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"gpu-node"}, 1).Obj()).
						Obj()).
					Obj(),
			}
			if got := snap.DevicesFit(ctx, wl, psas); got != tc.wantFits {
				t.Errorf("DevicesFit() = %v, want %v", got, tc.wantFits)
			}
		})
	}
}

func TestPodOwnership(t *testing.T) {
	jobGVK := schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}
	jobSetGVK := schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"}
	cases := map[string]struct {
		wl         *kueue.Workload
		pod        *corev1.Pod
		wantCovers bool
		wantOwns   bool
	}{
		"a Job's Pod, whose controller owns the Workload": {
			wl:         utiltestingapi.MakeWorkload("job", "default").ControllerReference(jobGVK, "job", "job-uid").Obj(),
			pod:        testingpod.MakePod("job-0", "default").OwnerReferenceWithUID("job", jobGVK, "job-uid").Obj(),
			wantCovers: true,
			wantOwns:   true,
		},
		"a JobSet's Pod, whose controller is a child Job": {
			wl:         utiltestingapi.MakeWorkload("jobset", "default").ControllerReference(jobSetGVK, "jobset", "jobset-uid").Obj(),
			pod:        testingpod.MakePod("jobset-0", "default").OwnerReferenceWithUID("jobset-job", jobGVK, "jobset-job-uid").Obj(),
			wantCovers: true,
		},
		"a Pod of another Job": {
			wl:  utiltestingapi.MakeWorkload("job", "default").ControllerReference(jobGVK, "job", "job-uid").Obj(),
			pod: testingpod.MakePod("other-0", "default").OwnerReferenceWithUID("other", jobGVK, "other-uid").Obj(),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			covers, owns := podOwnership(tc.wl)(tc.pod)
			if covers != tc.wantCovers || owns != tc.wantOwns {
				t.Errorf("podOwnership = (covers %v, owns %v), want (covers %v, owns %v)", covers, owns, tc.wantCovers, tc.wantOwns)
			}
		})
	}
}

func TestSnapshotReleaseWorkloadUsage(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	workloads := []kueue.Workload{
		*utiltestingapi.MakeWorkload("kept", "").
			Request(corev1.ResourceCPU, "1").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("c1").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "1").
					Obj()).
				Obj(), now).
			Obj(),
		*utiltestingapi.MakeWorkload("released", "").
			Request(corev1.ResourceCPU, "2").
			ReserveQuotaAt(utiltestingapi.MakeAdmission("c1").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", "2").
					Obj()).
				Obj(), now).
			Obj(),
	}

	ctx, log := utiltesting.ContextWithLog(t)
	cl := utiltesting.NewClientBuilder().WithLists(&kueue.WorkloadList{Items: workloads}).Build()
	cqCache := New(cl)
	cqCache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
	if err := cqCache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("c1").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "6").Obj()).
		Obj()); err != nil {
		t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
	}
	cpu := resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}

	// Each case starts from a snapshot where "released" was released and
	// only "kept" (1 CPU) is left in the ClusterQueue's usage.
	cases := map[string]struct {
		operate          func(s *Snapshot, kept, released *workload.Info) func()
		wantUsage        int64
		wantReleasedHeld bool
	}{
		"released workload stays in its ClusterQueue": {
			operate:          func(*Snapshot, *workload.Info, *workload.Info) func() { return nil },
			wantUsage:        1_000,
			wantReleasedHeld: true,
		},
		"releasing again is a no-op": {
			operate: func(s *Snapshot, _, released *workload.Info) func() {
				s.ReleaseWorkloadUsage(released)
				return nil
			},
			wantUsage:        1_000,
			wantReleasedHeld: true,
		},
		"usage removal simulation skips the released workload": {
			operate: func(s *Snapshot, kept, released *workload.Info) func() {
				return s.SimulateWorkloadUsageRemoval([]*workload.Info{kept, released})
			},
			wantUsage:        0,
			wantReleasedHeld: true,
		},
		"removal simulation leaves the released workload's usage": {
			operate: func(s *Snapshot, _, released *workload.Info) func() {
				return s.SimulateWorkloadRemoval([]WorkloadReplacement{{Full: released}})
			},
			wantUsage:        1_000,
			wantReleasedHeld: false,
		},
		"partial preemption hides a released workload without releasing quota twice": {
			operate: func(s *Snapshot, _, released *workload.Info) func() {
				return s.SimulatePartialWorkloadPreemption(released, workload.Usage{Quota: workload.ResourceUsage{
					Assigned: resources.FlavorResourceQuantities{cpu: resources.NewAmount(1_000)},
				}})
			},
			wantUsage:        1_000,
			wantReleasedHeld: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			snap, err := cqCache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			cq := snap.ClusterQueue("c1")
			kept, released := cq.Workloads["/kept"], cq.Workloads["/released"]
			if !cq.WorkloadUsageIsAccounted(kept) || !cq.WorkloadUsageIsAccounted(released) {
				t.Fatal("new snapshot should account for both workloads")
			}
			if cq.WorkloadUsageIsAccounted(nil) || cq.WorkloadUsageIsAccounted(&workload.Info{}) {
				t.Fatal("nil workloads should not have accounted usage")
			}
			recreated := kept.Obj.DeepCopy()
			recreated.UID = "recreated-uid"
			if cq.WorkloadUsageIsAccounted(workload.NewInfo(log, recreated)) {
				t.Fatal("same-name workload with a different UID should not have accounted usage")
			}
			snap.ReleaseWorkloadUsage(released)
			if cq.WorkloadUsageIsAccounted(released) {
				t.Fatal("released workload should no longer have accounted usage")
			}

			revert := tc.operate(snap, kept, released)
			if got := cq.ResourceNode.Usage[cpu]; got.CmpInt64(tc.wantUsage) != 0 {
				t.Errorf("Unexpected usage after the operation: got %v, want %v", got, tc.wantUsage)
			}
			if _, got := cq.Workloads["/released"]; got != tc.wantReleasedHeld {
				t.Errorf("Unexpected presence of the released workload after the operation: got %t, want %t", got, tc.wantReleasedHeld)
			}
			if cq.WorkloadUsageIsAccounted(released) {
				t.Error("operation made released workload usage accounted again")
			}
			if revert == nil {
				return
			}
			revert()
			if got := cq.ResourceNode.Usage[cpu]; got.CmpInt64(1_000) != 0 {
				t.Errorf("Unexpected usage after the revert: got %v, want 1000", got)
			}
			if _, found := cq.Workloads["/released"]; !found {
				t.Error("The released workload is missing from its ClusterQueue after the revert")
			}
			if cq.WorkloadUsageIsAccounted(released) {
				t.Error("revert made released workload usage accounted again")
			}
			if !cq.WorkloadUsageIsAccounted(kept) {
				t.Error("revert lost the kept workload's accounted usage")
			}
		})
	}
}

type removalRecordingSimulator struct {
	simulator.SchedulerSimulator
	removed []workload.Reference
}

func (s *removalRecordingSimulator) PreemptWorkload(_ context.Context, wlKey workload.Reference) (func() error, error) {
	s.removed = append(s.removed, wlKey)
	return func() error { return nil }, nil
}

func TestSimulatePodRemovalUsesTheSimulatorOfThePlanner(t *testing.T) {
	cases := map[string]struct {
		planner     kueue.AssignmentPlannerName
		wantShallow []workload.Reference
		wantDeep    []workload.Reference
	}{
		"KueueNative": {
			planner: kueue.KueueNative,
		},
		"shallow integration": {
			planner:     kueue.KubeSchedulerShallowIntegration,
			wantShallow: []workload.Reference{"default/victim"},
		},
		"WAS planner": {
			planner:  kueue.KubeSchedulerDeepIntegration,
			wantDeep: []workload.Reference{"default/victim"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
			ctx, log := utiltesting.ContextWithLog(t)
			victim := workload.NewInfo(log, utiltestingapi.MakeWorkload("victim", "default").Obj())
			shallow, deep := &removalRecordingSimulator{}, &removalRecordingSimulator{}
			snap := &Snapshot{
				Manager:          hierarchy.NewManager(newCohortSnapshot),
				ShallowSimulator: shallow,
				DeepSimulator:    deep,
			}
			cq := &ClusterQueueSnapshot{AssignmentPlanner: tc.planner}
			snap.SimulatePodRemoval(ctx, log, cq, []*workload.Info{victim})()
			if diff := cmp.Diff(tc.wantShallow, shallow.removed); diff != "" {
				t.Errorf("Unexpected Workloads removed from the shallow simulator (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantDeep, deep.removed); diff != "" {
				t.Errorf("Unexpected Workloads removed from the deep simulator (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestSimulatorForNilClusterQueue(t *testing.T) {
	snap := &Snapshot{
		ShallowSimulator: &removalRecordingSimulator{},
		DeepSimulator:    &removalRecordingSimulator{},
	}
	if got := snap.SimulatorFor(nil); got != nil {
		t.Errorf("SimulatorFor(nil) = %v, want nil", got)
	}
}
