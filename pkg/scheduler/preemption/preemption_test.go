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
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/component-base/featuregate"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/hierarchy"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	utilslices "sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingalpha "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

var snapCmpOpts = cmp.Options{
	// ignore zero values during comparison, as we consider
	// zero FlavorResource usage to be same as no map entry.
	cmpopts.IgnoreMapEntries(func(_ resources.FlavorResource, v resources.Amount) bool { return v.CmpInt64(0) == 0 }),
	cmpopts.IgnoreFields(
		schdcache.Snapshot{},
		"ShallowSimulator",
		"DeepSimulator",
		"NativeNodeEvaluator",
		"DRAChecker",
		"hostnameLeafTASFlavors",
		"nodesSnapshot",
		"candidateOrderCache",
		"residualTASPods",
	),
	cmp.AllowUnexported(hierarchy.Manager[*schdcache.ClusterQueueSnapshot, *schdcache.CohortSnapshot]{}),
	cmpopts.IgnoreFields(hierarchy.Manager[*schdcache.ClusterQueueSnapshot, *schdcache.CohortSnapshot]{}, "cohortFactory"),
	cmpopts.IgnoreFields(schdcache.CohortSnapshot{}, "Cohort"),
	cmp.AllowUnexported(schdcache.ClusterQueueSnapshot{}),
	cmpopts.IgnoreFields(schdcache.ClusterQueueSnapshot{}, "ClusterQueue"),
	cmp.Comparer(resources.Equal),
}

func TestPreemption(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	flavors := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("default").Obj(),
		utiltestingapi.MakeResourceFlavor("alpha").Obj(),
		utiltestingapi.MakeResourceFlavor("beta").Obj(),
	}
	defaultClusterQueues := []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("standalone").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "6").
					Obj(),
			).ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("alpha").
				Resource(corev1.ResourceMemory, "3Gi").
				Obj(),
			*utiltestingapi.MakeFlavorQuotas("beta").
				Resource(corev1.ResourceMemory, "3Gi").
				Obj(),
		).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("c1").
			Cohort("cohort").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "6", "6").
				Resource(corev1.ResourceMemory, "3Gi", "3Gi").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("c2").
			Cohort("cohort").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "6", "6").
				Resource(corev1.ResourceMemory, "3Gi", "3Gi").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyNever,
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("d1").
			Cohort("cohort-no-limits").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "6").
				Resource(corev1.ResourceMemory, "3Gi").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("d2").
			Cohort("cohort-no-limits").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "6").
				Resource(corev1.ResourceMemory, "3Gi").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyNever,
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("l1").
			Cohort("legion").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "6", "12").
				Resource(corev1.ResourceMemory, "3Gi", "6Gi").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("preventStarvation").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "6").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue: kueue.PreemptionPolicyLowerOrNewerEqualPriority,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("a_standard").
			Cohort("with_shared_cq").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "1", "12").
					Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyNever,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
				BorrowWithinCohort: &kueue.BorrowWithinCohort{
					Policy:               kueue.BorrowWithinCohortPolicyLowerPriority,
					MaxPriorityThreshold: new(int32(0)),
				},
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("b_standard").
			Cohort("with_shared_cq").
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "1", "12").
					Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				BorrowWithinCohort: &kueue.BorrowWithinCohort{
					Policy:               kueue.BorrowWithinCohortPolicyLowerPriority,
					MaxPriorityThreshold: new(int32(0)),
				},
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("a_best_effort").
			Cohort("with_shared_cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "1", "12").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyNever,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
				BorrowWithinCohort: &kueue.BorrowWithinCohort{
					Policy:               kueue.BorrowWithinCohortPolicyLowerPriority,
					MaxPriorityThreshold: new(int32(0)),
				},
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("b_best_effort").
			Cohort("with_shared_cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "0", "13").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyNever,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
				BorrowWithinCohort: &kueue.BorrowWithinCohort{
					Policy:               kueue.BorrowWithinCohortPolicyLowerPriority,
					MaxPriorityThreshold: new(int32(0)),
				},
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("shared").
			Cohort("with_shared_cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "10").
				Obj(),
			).
			Obj(),
		utiltestingapi.MakeClusterQueue("lend1").
			Cohort("cohort-lend").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "6", "", "4").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("lend2").
			Cohort("cohort-lend").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "6", "", "2").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("a").
			Cohort("cohort-three").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "2").
				Resource(corev1.ResourceMemory, "2").
				Obj(),
			).
			Preemption(kueue.ClusterQueuePreemption{
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
			}).
			Obj(),
		utiltestingapi.MakeClusterQueue("b").
			Cohort("cohort-three").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "2").
				Resource(corev1.ResourceMemory, "2").
				Obj(),
			).
			Obj(),
		utiltestingapi.MakeClusterQueue("c").
			Cohort("cohort-three").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "2").
				Resource(corev1.ResourceMemory, "2").
				Obj(),
			).
			Obj(),
	}
	baseIncomingWl := utiltestingapi.MakeWorkload("in", "").
		UID("wl-in").
		Label(controllerconstants.JobUIDLabel, "job-in")

	cases := map[string]struct {
		featureGates  map[featuregate.Feature]bool
		clusterQueues []*kueue.ClusterQueue
		cohorts       []*kueue.Cohort
		config        kueuealpha.PreemptionConfig
		admitted      []kueue.Workload
		incoming      *kueue.Workload
		targetCQ      kueue.ClusterQueueReference
		assignment    flavorassigner.Assignment
		wantPreempted int
		wantWorkloads []kueue.Workload
		// deletedAfterSnapshot are names of admitted Workloads deleted from
		// the API server after the snapshot, before preemptions are issued.
		deletedAfterSnapshot []string
	}{
		"preempt lowest priority": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "2").
				Obj(),
			targetCQ: "standalone",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"preempt multiple": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "3").
				Obj(),
			targetCQ: "standalone",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 2,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		// mid is deleted from the API server after the snapshot, so its eviction
		// returns NotFound. It counts as preempted, and low is still evicted.
		"a target deleted after the snapshot counts as preempted": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "3").
				Obj(),
			targetCQ: "standalone",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			deletedAfterSnapshot: []string{"mid"},
			wantPreempted:        2,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"no preemption for low priority": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("in", "").
				Priority(-1).
				Request(corev1.ResourceCPU, "1").
				Obj(),
			targetCQ: "standalone",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"not enough low priority workloads": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("in", "").
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "standalone",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"some free quota, preempt low priority": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "2").
				Obj(),
			targetCQ: "standalone",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"minimal set excludes low priority": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "2").
				Obj(),
			targetCQ: "standalone",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"only preempt workloads using the chosen flavor": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceMemory, "2Gi").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceMemory, "alpha", "2Gi").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceMemory, "1Gi").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceMemory, "beta", "1Gi").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceMemory, "1Gi").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceMemory, "beta", "1Gi").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "1").
				Request(corev1.ResourceMemory, "2Gi").
				Obj(),
			targetCQ: "standalone",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Fit,
				},
				corev1.ResourceMemory: &flavorassigner.FlavorAssignment{
					Name: "beta",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high", "").
					Priority(1).
					Request(corev1.ResourceMemory, "1Gi").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceMemory, "beta", "1Gi").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low", "").
					Priority(-1).
					Request(corev1.ResourceMemory, "2Gi").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceMemory, "alpha", "2Gi").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					Request(corev1.ResourceMemory, "1Gi").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceMemory, "beta", "1Gi").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"reclaim quota from borrower": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-mid", "").
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "6").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "6000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "3").
				Obj(),
			targetCQ: "c1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "6").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "6000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-mid", "").
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort/c1; preemptee path: /cohort/c2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort/c1; preemptee path: /cohort/c2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"reclaim quota if workload requests 0 resources for a resource at nominal quota": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					Request(corev1.ResourceMemory, "3Gi").
					SimpleReserveQuota("c1", "default", now).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-mid", "").
					Request(corev1.ResourceCPU, "3").
					SimpleReserveQuota("c2", "default", now).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "6").
					SimpleReserveQuota("c2", "default", now).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "3").
				Request(corev1.ResourceMemory, "0").
				Obj(),
			targetCQ: "c1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
				corev1.ResourceMemory: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Fit,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					Request(corev1.ResourceMemory, "3Gi").
					SimpleReserveQuota("c1", "default", now).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "6").
					SimpleReserveQuota("c2", "default", now).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-mid", "").
					Request(corev1.ResourceCPU, "3").
					SimpleReserveQuota("c2", "default", now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort/c1; preemptee path: /cohort/c2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort/c1; preemptee path: /cohort/c2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"no workloads borrowing": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "c1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"not enough workloads borrowing": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-2", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "c1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-2", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"preempting locally and borrowing other resources in cohort, without cohort candidates": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-high-2", "").
					Priority(1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "4").
				Request(corev1.ResourceMemory, "5Gi").
				Obj(),
			targetCQ: "c1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
				corev1.ResourceMemory: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort/c1; preemptee path: /cohort/c1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort/c1; preemptee path: /cohort/c1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-high-2", "").
					Priority(1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"preempting locally and borrowing same resource in cohort": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-med", "").
					Priority(0).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "c1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort/c1; preemptee path: /cohort/c1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort/c1; preemptee path: /cohort/c1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("c1-med", "").
					Priority(0).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"preempting locally and borrowing same resource in cohort; no borrowing limit in the cohort": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("d1-med", "").
					Priority(0).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("d1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("d1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("d1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("d2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("d2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "d1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("d1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("d1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-no-limits/d1; preemptee path: /cohort-no-limits/d1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-no-limits/d1; preemptee path: /cohort-no-limits/d1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("d1-med", "").
					Priority(0).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("d1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("d2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("d2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"preempting locally and borrowing other resources in cohort, with cohort candidates": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-med", "").
					Priority(0).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "5000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-2", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-3", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "2").
				Request(corev1.ResourceMemory, "5Gi").
				Obj(),
			targetCQ: "c1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
				corev1.ResourceMemory: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-med", "").
					Priority(0).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort/c1; preemptee path: /cohort/c1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort/c1; preemptee path: /cohort/c1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "5000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-2", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low-3", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"preempting locally and not borrowing same resource in 1-queue cohort": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("l1-med", "").
					Priority(0).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("l1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("l1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("l1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "l1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("l1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("l1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("l1-med", "").
					Priority(0).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("l1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /legion/l1; preemptee path: /legion/l1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /legion/l1; preemptee path: /legion/l1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"do not reclaim borrowed quota from same priority for withinCohort=ReclaimFromLowerPriority": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-1", "").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-2", "").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "c1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-1", "").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-2", "").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"reclaim borrowed quota from same priority for withinCohort=ReclaimFromAny": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-1", "").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c1-2", "").
					Priority(1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "c2",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-1", "").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort/c2; preemptee path: /cohort/c1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort/c2; preemptee path: /cohort/c1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("c1-2", "").
					Priority(1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"preempt from all ClusterQueues in cohort": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c1-mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-mid", "").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "c1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 2,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort/c1; preemptee path: /cohort/c1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort/c1; preemptee path: /cohort/c1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("c1-mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort/c1; preemptee path: /cohort/c2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort/c1; preemptee path: /cohort/c2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("c2-mid", "").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"can't preempt workloads in ClusterQueue for withinClusterQueue=Never": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c2-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "c2",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("c2-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("c2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"each podset preempts a different flavor": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-alpha", "").
					Priority(-1).
					Request(corev1.ResourceMemory, "2Gi").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceMemory, "alpha", "2Gi").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low-beta", "").
					Priority(-1).
					Request(corev1.ResourceMemory, "2Gi").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceMemory, "beta", "2Gi").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				PodSets(
					*utiltestingapi.MakePodSet("launcher", 1).
						Request(corev1.ResourceMemory, "2Gi").Obj(),
					*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceMemory, "1Gi").Obj(),
				).
				Obj(),
			targetCQ: "standalone",
			assignment: flavorassigner.Assignment{
				PodSets: []flavorassigner.PodSetAssignment{
					{
						Name: "launcher",
						Flavors: flavorassigner.ResourceAssignment{
							corev1.ResourceMemory: {
								Name: "alpha",
								Mode: flavorassigner.Preempt,
							},
						},
						Count: 1,
					},
					{
						Name: "workers",
						Flavors: flavorassigner.ResourceAssignment{
							corev1.ResourceMemory: {
								Name: "beta",
								Mode: flavorassigner.Preempt,
							},
						},
						Count: 2,
					},
				},
			},
			wantPreempted: 2,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-alpha", "").
					Priority(-1).
					Request(corev1.ResourceMemory, "2Gi").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceMemory, "alpha", "2Gi").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-beta", "").
					Priority(-1).
					Request(corev1.ResourceMemory, "2Gi").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceMemory, "beta", "2Gi").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"preempt newer workloads with the same priority": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "").
					Priority(2).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("preventStarvation").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl2", "").
					Priority(1).
					Creation(now).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("preventStarvation").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj()).
							Obj(),
						now.Add(time.Second),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl3", "").
					Priority(1).
					Creation(now).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("preventStarvation").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Creation(now.Add(-15 * time.Second)).
				PodSets(
					*utiltestingapi.MakePodSet("launcher", 1).
						Request(corev1.ResourceCPU, "2").Obj(),
				).
				Obj(),
			targetCQ: "preventStarvation",
			assignment: flavorassigner.Assignment{
				PodSets: []flavorassigner.PodSetAssignment{
					{
						Name: "launcher",
						Flavors: flavorassigner.ResourceAssignment{
							corev1.ResourceCPU: {
								Name: "default",
								Mode: flavorassigner.Preempt,
							},
						},
					},
				},
			},
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl1", "").
					Priority(2).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("preventStarvation").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl2", "").
					Priority(1).
					Creation(now).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("preventStarvation").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj()).
							Obj(),
						now.Add(time.Second),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /preventStarvation; preemptee path: /preventStarvation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /preventStarvation; preemptee path: /preventStarvation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl3", "").
					Priority(1).
					Creation(now).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("preventStarvation").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"use BorrowWithinCohort; allow preempting a lower-priority workload from another ClusterQueue while borrowing": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a_best_effort_low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_best_effort").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "10").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b_best_effort_low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_best_effort").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "10").
				Obj(),
			targetCQ: "a_standard",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a_best_effort_low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_best_effort").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "10").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort while borrowing; preemptor path: /with_shared_cq/a_standard; preemptee path: /with_shared_cq/a_best_effort",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclaimWhileBorrowing",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort while borrowing; preemptor path: /with_shared_cq/a_standard; preemptee path: /with_shared_cq/a_best_effort",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("b_best_effort_low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_best_effort").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"use BorrowWithinCohort; don't allow preempting a lower-priority workload with priority above MaxPriorityThreshold, if borrowing is required even after the preemption": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b_standard", "").
					Priority(1).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "10000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(2).
				Request(corev1.ResourceCPU, "10").
				Obj(),
			targetCQ: "a_standard",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b_standard", "").
					Priority(1).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "10000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"use BorrowWithinCohort; allow preempting a lower-priority workload with priority above MaxPriorityThreshold, if borrowing is not required after the preemption": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				// this admitted workload consumes all resources so it needs to be preempted to run a new workload
				*utiltestingapi.MakeWorkload("b_standard", "").
					Priority(1).
					Request(corev1.ResourceCPU, "13").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "13000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				// this is a small workload which can be admitted without borrowing, if the b_standard workload is preempted
				Priority(2).
				Request(corev1.ResourceCPU, "1").
				Obj(),
			targetCQ: "a_standard",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				// this admitted workload consumes all resources so it needs to be preempted to run a new workload
				*utiltestingapi.MakeWorkload("b_standard", "").
					Priority(1).
					Request(corev1.ResourceCPU, "13").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "13000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /with_shared_cq/a_standard; preemptee path: /with_shared_cq/b_standard",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /with_shared_cq/a_standard; preemptee path: /with_shared_cq/b_standard",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"use BorrowWithinCohort; don't allow for preemption of lower-priority workload from the same ClusterQueue": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a_standard", "").
					Priority(1).
					Request(corev1.ResourceCPU, "13").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "13000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(2).
				Request(corev1.ResourceCPU, "1").
				Obj(),
			targetCQ: "a_standard",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a_standard", "").
					Priority(1).
					Request(corev1.ResourceCPU, "13").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "13000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"use BorrowWithinCohort; only preempt from CQ if no workloads below threshold and already above nominal": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a_standard_1", "").
					Priority(1).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "10").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a_standard_2", "").
					Priority(1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b_standard_1", "").
					Priority(1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b_standard_2", "").
					Priority(2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(3).
				Request(corev1.ResourceCPU, "1").
				Obj(),
			targetCQ: "b_standard",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a_standard_1", "").
					Priority(1).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "10").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a_standard_2", "").
					Priority(1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b_standard_1", "").
					Priority(1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /with_shared_cq/b_standard; preemptee path: /with_shared_cq/b_standard",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /with_shared_cq/b_standard; preemptee path: /with_shared_cq/b_standard",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("b_standard_2", "").
					Priority(2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"use BorrowWithinCohort; preempt from CQ and from other CQs with workloads below threshold": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b_standard_high", "").
					Priority(2).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "10").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b_standard_mid", "").
					Priority(1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a_best_effort_low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_best_effort").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a_best_effort_lower", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_best_effort").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(2).
				Request(corev1.ResourceCPU, "2").
				Obj(),
			targetCQ: "b_standard",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 2,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a_best_effort_low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_best_effort").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a_best_effort_lower", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a_best_effort").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort while borrowing; preemptor path: /with_shared_cq/b_standard; preemptee path: /with_shared_cq/a_best_effort",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclaimWhileBorrowing",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort while borrowing; preemptor path: /with_shared_cq/b_standard; preemptee path: /with_shared_cq/a_best_effort",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("b_standard_high", "").
					Priority(2).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "10").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b_standard_mid", "").
					Priority(1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b_standard").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /with_shared_cq/b_standard; preemptee path: /with_shared_cq/b_standard",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /with_shared_cq/b_standard; preemptee path: /with_shared_cq/b_standard",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"reclaim quota from lender": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("lend1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("lend2-mid", "").
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("lend2-high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "3").
				Obj(),
			targetCQ: "lend1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("lend1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("lend2-high", "").
					Priority(1).
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("lend2-mid", "").
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort-lend/lend1; preemptee path: /cohort-lend/lend2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort-lend/lend1; preemptee path: /cohort-lend/lend2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"preempt from all ClusterQueues in cohort-lend": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("lend1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("lend1-mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("lend2-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("lend2-mid", "").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "4").
				Obj(),
			targetCQ: "lend1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 2,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("lend1-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-lend/lend1; preemptee path: /cohort-lend/lend1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-lend/lend1; preemptee path: /cohort-lend/lend1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("lend1-mid", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend1").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("lend2-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "3").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "3000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort-lend/lend1; preemptee path: /cohort-lend/lend2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort-lend/lend1; preemptee path: /cohort-lend/lend2",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("lend2-mid", "").
					Request(corev1.ResourceCPU, "4").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "4000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"cannot preempt from other ClusterQueues if exceeds requestable quota including lending limit": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("lend2-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "10").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "9").
				Obj(),
			targetCQ: "lend1",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("lend2-low", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("lend2").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "10").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"preemptions from cq when target queue is exhausted for the single requested resource": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a3", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b2", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b3", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "2").
				Priority(0).
				Obj(),
			targetCQ: "a",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 2,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a3", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b2", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b3", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"preemptions from cq when target queue is exhausted for two requested resources": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a3", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b2", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b3", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "2").
				Request(corev1.ResourceMemory, "2").
				Priority(0).
				Obj(),
			targetCQ: "a",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
				corev1.ResourceMemory: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 2,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a3", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b2", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b3", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Assignment(corev1.ResourceMemory, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"preemptions from cq when target queue is exhausted for one requested resource, but not the other": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("a3", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b2", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b3", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "2").
				Request(corev1.ResourceMemory, "2").
				Priority(0).
				Obj(),
			targetCQ: "a",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
				corev1.ResourceMemory: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 2,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "").
					Priority(-2).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a3", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b2", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b3", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
		"allow preemption from other cluster queues if target cq is not exhausted for the requested resource": {
			clusterQueues: defaultClusterQueues,
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b2", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b3", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b4", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b5", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "2").
				Obj(),
			targetCQ: "a",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 2,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("a").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /cohort-three/a; preemptee path: /cohort-three/a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b2", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b3", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b4", "").
					Priority(0).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b5", "").
					Priority(-1).
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("b").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "1").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort-three/a; preemptee path: /cohort-three/b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /cohort-three/a; preemptee path: /cohort-three/b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"long range preemption": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("cq-left").
					Cohort("cohort-left").
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").
						Obj(),
					).Obj(),
				utiltestingapi.MakeClusterQueue("cq-right").
					Cohort("cohort-right").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").
						Obj(),
					).
					Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("cohort-left").Parent("root").Obj(),
				utiltestingapi.MakeCohort("cohort-right").Parent("root").Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("to-be-preempted", "").
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq-right").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "5").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().
				Request(corev1.ResourceCPU, "8").
				Obj(),
			targetCQ: "cq-left",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("to-be-preempted", "").
					Request(corev1.ResourceCPU, "5").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq-right").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "5").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /root/cohort-left/cq-left; preemptee path: /root/cohort-right/cq-right",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to reclamation within the cohort; preemptor path: /root/cohort-left/cq-left; preemptee path: /root/cohort-right/cq-right",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
		},
		"configurable preemption": {
			featureGates: map[featuregate.Feature]bool{
				features.ConfigurablePreemptions: true,
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("standalone").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
					).
					Annotation(kueuealpha.PreemptionConfigNameAnnotation, "default-config").
					Obj(),
			},
			config: *utiltestingalpha.MakePreemptionConfig("default-config").
				Rule("test-rule-one", kueuealpha.Always, kueuealpha.PreemptionConfigPreemptionCandidateSelector{
					Scope: kueuealpha.WithinClusterQueue,
				}).Obj(),
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("to-be-preempted", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ: "standalone",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("to-be-preempted", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted by /in because of preemption config default-config rule test-rule-one/0",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.ConfigurablePreemptionReason,
						Message:            "Preempted by /in because of preemption config default-config rule test-rule-one/0",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{
						Reason:          "Preempted",
						UnderlyingCause: "default-config",
						Count:           1}).
					Obj(),
			},
		},
		"configurable preemption, matching multiple rules and selectors": {
			featureGates: map[featuregate.Feature]bool{
				features.ConfigurablePreemptions: true,
			},
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("standalone").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "2").
						Obj(),
					).
					Annotation(kueuealpha.PreemptionConfigNameAnnotation, "default-config").
					Obj(),
			},
			config: *utiltestingalpha.MakePreemptionConfig("default-config").
				Rule("test-rule-one", kueuealpha.Always,
					kueuealpha.PreemptionConfigPreemptionCandidateSelector{
						Scope: kueuealpha.WithinCohortTree,
					},
					kueuealpha.PreemptionConfigPreemptionCandidateSelector{
						Scope: kueuealpha.WithinClusterQueue,
					}).
				Rule("test-rule-two", kueuealpha.Always,
					kueuealpha.PreemptionConfigPreemptionCandidateSelector{
						Scope: kueuealpha.WithinCohortTree,
					},
					kueuealpha.PreemptionConfigPreemptionCandidateSelector{
						Scope: kueuealpha.WithinClusterQueue,
					}).Obj(),
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("to-be-preempted", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: baseIncomingWl.Clone().Request(corev1.ResourceCPU, "2").Obj(),
			targetCQ: "standalone",
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: "default",
					Mode: flavorassigner.Preempt,
				},
			}),
			wantPreempted: 1,
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("to-be-preempted", "").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted by /in because of preemption config default-config rule test-rule-one/0,1; test-rule-two/0,1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.ConfigurablePreemptionReason,
						Message:            "Preempted by /in because of preemption config default-config rule test-rule-one/0,1; test-rule-two/0,1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{
						Reason:          "Preempted",
						UnderlyingCause: "default-config",
						Count:           1}).
					Obj(),
			},
		},
	}
	for name, tc := range cases {
		for _, useMergePatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s when the WorkloadRequestUseMergePatch feature is %t", name, useMergePatch), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
				features.SetFeatureGatesDuringTest(t, tc.featureGates)

				ctx, log := utiltesting.ContextWithLog(t)
				cl := utiltesting.NewClientBuilder().
					WithLists(&kueue.WorkloadList{Items: tc.admitted}).
					WithStatusSubresource(&kueue.Workload{}).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
					}).
					Build()

				cqCache := schdcache.New(cl)
				if tc.config.Name != "" {
					cqCache.AddOrUpdatePreemptionConfig(tc.config.DeepCopy())
				}
				for _, flv := range flavors {
					cqCache.AddOrUpdateResourceFlavor(log, flv)
				}
				for _, cq := range tc.clusterQueues {
					if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
						t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
					}
				}
				for _, cohort := range tc.cohorts {
					if err := cqCache.AddOrUpdateCohort(cohort); err != nil {
						t.Fatalf("Couldn't add Cohort to cache: %v", err)
					}
				}

				recorder := &utiltesting.EventRecorder{}
				preemptor := New(cl, workload.Ordering{}, recorder, nil, false, clocktesting.NewFakeClock(now), nil, preemptexpectations.New(), nil, nil)

				beforeSnapshot, err := cqCache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("unexpected error while building snapshot: %v", err)
				}
				// make a working copy of the snapshotWorkingCopy than preemption can temporarily modify
				snapshotWorkingCopy, err := cqCache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("unexpected error while building snapshot: %v", err)
				}
				wlInfo := workload.NewInfo(log, tc.incoming)
				wlInfo.ClusterQueue = tc.targetCQ
				strategies := preemptor.GetPreemptionStrategyIterator(ctx, *wlInfo, snapshotWorkingCopy, tc.assignment, WithNodeFeasibilityEvaluator(snapshotWorkingCopy.NativeNodeEvaluator))
				targets := preemptor.GetTargetsWithStrategy(ctx, strategies)
				for _, name := range tc.deletedAfterSnapshot {
					if err := cl.Delete(ctx, utiltestingapi.MakeWorkload(name, "").Obj()); err != nil {
						t.Fatalf("Deleting Workload %s: %v", name, err)
					}
				}
				preempted, failed, err := preemptor.IssuePreemptions(ctx, cqCache, wlInfo, targets, snapshotWorkingCopy.ClusterQueue(wlInfo.ClusterQueue))
				if err != nil {
					t.Fatalf("Failed doing preemption: %v", err)
				}
				if preempted != tc.wantPreempted {
					t.Errorf("Reported %d preemptions, want %d", preempted, tc.wantPreempted)
				}
				if failed != 0 {
					t.Errorf("Reported %d failed preemptions, want 0", failed)
				}

				workloads := &kueue.WorkloadList{}
				err = cl.List(ctx, workloads)
				if err != nil {
					t.Fatalf("Failed to List workloads: %v", err)
				}

				defaultCmpOpts := cmp.Options{
					cmpopts.EquateEmpty(),
					cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
					cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
				}

				if diff := cmp.Diff(tc.wantWorkloads, workloads.Items, defaultCmpOpts); diff != "" {
					t.Errorf("Unexpected workloads (-want/+got)\n%s", diff)
				}

				if diff := cmp.Diff(beforeSnapshot, snapshotWorkingCopy, snapCmpOpts); diff != "" {
					t.Errorf("Snapshot was modified (-initial,+end):\n%s", diff)
				}
			})
		}
	}
}

func TestPreemptionWhenWorkloadModifiedConcurrently(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	rf := utiltestingapi.MakeResourceFlavor("default").Obj()
	cq := utiltestingapi.MakeClusterQueue("standalone").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "6").
				Obj(),
		).ResourceGroup().
		Preemption(kueue.ClusterQueuePreemption{
			WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
		}).
		Obj()

	cases := map[string]struct {
		workloads     []kueue.Workload
		incoming      *kueue.Workload
		assignment    flavorassigner.Assignment
		wantWorkloads []kueue.Workload
	}{
		"preempt lowest priority": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					ResourceVersion("1").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					ResourceVersion("1").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("high", "").
					ResourceVersion("1").
					Priority(1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("in", "").
				UID("wl-in").
				ResourceVersion("1").
				Label(controllerconstants.JobUIDLabel, "job-in").Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "2").
				Obj(),
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: kueue.ResourceFlavorReference(rf.Name),
					Mode: flavorassigner.Preempt,
				},
			}),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high", "").
					ResourceVersion("2").
					Priority(1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low", "").
					ResourceVersion("3").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-in, JobUID: job-in) due to prioritization in the ClusterQueue; preemptor path: /standalone; preemptee path: /standalone",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("mid", "").
					ResourceVersion("2").
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
		},
	}
	for name, tc := range cases {
		for _, useMergePatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s when the WorkloadRequestUseMergePatch feature is %t", name, useMergePatch), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
				ctx, log := utiltesting.ContextWithLog(t)
				var patched bool
				cl := utiltesting.NewClientBuilder().
					WithLists(&kueue.WorkloadList{Items: tc.workloads}).
					WithStatusSubresource(&kueue.Workload{}).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" && !patched {
								patched = true
								for _, wl := range tc.workloads {
									// Simulate concurrent modification by another controller
									wlCopy := wl.DeepCopy()
									if wlCopy.Labels == nil {
										wlCopy.Labels = make(map[string]string, 1)
									}
									wlCopy.Labels["test.kueue.x-k8s.io/timestamp"] = time.Now().String()
									if err := c.Update(ctx, wlCopy); err != nil {
										return err
									}
								}
							}
							return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
						},
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							if subResourceName == "status" && !patched {
								patched = true
								for _, wl := range tc.workloads {
									// Simulate concurrent modification by another controller
									wlCopy := wl.DeepCopy()
									if wlCopy.Labels == nil {
										wlCopy.Labels = make(map[string]string, 1)
									}
									wlCopy.Labels["test.kueue.x-k8s.io/timestamp"] = time.Now().String()
									if err := c.Update(ctx, wlCopy); err != nil {
										return err
									}
								}
							}
							return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
						},
					}).
					Build()

				cqCache := schdcache.New(cl)
				cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
				if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
					t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
				}

				recorder := &utiltesting.EventRecorder{}
				preemptor := New(cl, workload.Ordering{}, recorder, nil, false, clocktesting.NewFakeClock(now), nil, preemptexpectations.New(), nil, nil)

				beforeSnapshot, err := cqCache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("unexpected error while building snapshot: %v", err)
				}
				// make a working copy of the snapshotWorkingCopy than preemption can temporarily modify
				snapshotWorkingCopy, err := cqCache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("unexpected error while building snapshot: %v", err)
				}
				wlInfo := workload.NewInfo(log, tc.incoming)
				wlInfo.ClusterQueue = kueue.ClusterQueueReference(cq.Name)
				strategies := preemptor.GetPreemptionStrategyIterator(ctx, *wlInfo, snapshotWorkingCopy, tc.assignment, WithNodeFeasibilityEvaluator(snapshotWorkingCopy.NativeNodeEvaluator))
				targets := preemptor.GetTargetsWithStrategy(ctx, strategies)
				_, _, err = preemptor.IssuePreemptions(ctx, cqCache, wlInfo, targets, snapshotWorkingCopy.ClusterQueue(wlInfo.ClusterQueue))
				if err != nil {
					t.Fatalf("Failed doing preemption")
				}

				workloads := &kueue.WorkloadList{}
				err = cl.List(ctx, workloads)
				if err != nil {
					t.Fatalf("Failed to List workloads: %v", err)
				}

				defaultCmpOpts := cmp.Options{
					cmpopts.EquateEmpty(),
					// cmpopts.IgnoreFields(metav1.ObjectMeta{}, "ResourceVersion"),
					cmpopts.IgnoreFields(metav1.ObjectMeta{}, "Labels"),
					cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
				}

				if diff := cmp.Diff(tc.wantWorkloads, workloads.Items, defaultCmpOpts); diff != "" {
					t.Errorf("Unexpected workloads (-want/+got)\n%s", diff)
				}

				if diff := cmp.Diff(beforeSnapshot, snapshotWorkingCopy, snapCmpOpts); diff != "" {
					t.Errorf("Snapshot was modified (-initial,+end):\n%s", diff)
				}
			})
		}
	}
}

func TestIssuePreemptionsStatusPatch(t *testing.T) {
	errSimulated := errors.New("simulate API server error while preempting workload")
	cases := map[string]struct {
		mergePatch bool
		// failPatch fails every status patch of the target.
		failPatch bool
		// releaseQuota releases the quota reservation of the target before its first
		// status patch fails with a conflict.
		releaseQuota bool
		// staleRetryRead fails the first status patch with a conflict and gives the
		// retry a copy of the target without its quota reservation, as a lagging
		// informer cache can. The next cycle then has to preempt the target.
		staleRetryRead bool
		wantErr        error
		wantPreempted  int
		wantFailed     int
	}{
		"status patch fails": {
			failPatch:  true,
			wantErr:    errSimulated,
			wantFailed: 1,
		},
		"target released its quota before the conflict retry": {
			mergePatch:    true,
			releaseQuota:  true,
			wantPreempted: 1,
		},
		"target read without its quota reservation is preempted in the next cycle": {
			mergePatch:     true,
			staleRetryRead: true,
			wantPreempted:  1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, tc.mergePatch)
			now := time.Now().Truncate(time.Second)
			ctx, log := utiltesting.ContextWithLog(t)
			cqName := kueue.ClusterQueueReference("standalone")
			metrics.ClearClusterQueueMetrics(cqName)
			rf := utiltestingapi.MakeResourceFlavor("default").Obj()
			cq := utiltestingapi.MakeClusterQueue(string(cqName)).
				ResourceGroup(
					*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "6").
						Obj(),
				).
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
				}).
				Obj()
			targetWl := utiltestingapi.MakeWorkload("low", "").
				UID("low-uid").
				ResourceVersion("1").
				Priority(-1).
				Request(corev1.ResourceCPU, "2").
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission(cqName).
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "2000m").
							Obj()).
						Obj(),
					now,
				).
				Obj()
			incomingWl := utiltestingapi.MakeWorkload("in", "").
				UID("wl-in").
				ResourceVersion("1").
				Label(controllerconstants.JobUIDLabel, "job-in").
				Priority(1).
				Request(corev1.ResourceCPU, "2").
				Obj()

			var patchCount int
			var staleServed bool
			cl := utiltesting.NewClientBuilder().
				WithObjects(targetWl).
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if wl, ok := obj.(*kueue.Workload); ok && tc.staleRetryRead && patchCount == 1 && !staleServed {
							staleServed = true
							wl.Status.Admission = nil
							apimeta.RemoveStatusCondition(&wl.Status.Conditions, kueue.WorkloadQuotaReserved)
						}
						return nil
					},
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						patchCount++
						if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" {
							if tc.failPatch {
								return errSimulated
							}
							if tc.staleRetryRead && patchCount == 1 {
								return apierrors.NewConflict(kueue.Resource("workloads"), obj.GetName(), errors.New("the object has been modified"))
							}
							if tc.releaseQuota && patchCount == 1 {
								var stored kueue.Workload
								if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &stored); err != nil {
									return err
								}
								stored.Status.Admission = nil
								apimeta.SetStatusCondition(&stored.Status.Conditions, metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: "Pending"})
								if err := c.Status().Update(ctx, &stored); err != nil {
									return err
								}
								return apierrors.NewConflict(kueue.Resource("workloads"), stored.Name, errors.New("the object has been modified"))
							}
						}
						return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
					SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						patchCount++
						if subResourceName == "status" && tc.failPatch {
							return errSimulated
						}
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
					},
				}).
				Build()

			cqCache := schdcache.New(cl)
			cqCache.AddOrUpdateResourceFlavor(log, rf)
			if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
			}

			recorder := &utiltesting.EventRecorder{}
			store := preemptexpectations.New()
			preemptor := New(cl, workload.Ordering{}, recorder, nil, false, clocktesting.NewFakeClock(now), nil, store, nil, nil)

			snapshot, err := cqCache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}
			wlInfo := workload.NewInfo(log, incomingWl)
			wlInfo.ClusterQueue = cqName
			targetInfo := workload.NewInfo(log, targetWl)
			targetInfo.ClusterQueue = cqName
			targets := []*Target{{
				WorkloadInfo: targetInfo,
				Reason:       kueue.InClusterQueueReason,
				WorkloadCq:   snapshot.ClusterQueue(cqName),
			}}

			preempted, failedPreemptions, err := preemptor.IssuePreemptions(ctx, cqCache, wlInfo, targets, snapshot.ClusterQueue(cqName))
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Fatalf("IssuePreemptions() error (-want,+got):\n%s", diff)
			}
			if preempted != tc.wantPreempted {
				t.Errorf("Reported %d preemptions, want %d", preempted, tc.wantPreempted)
			}
			if failedPreemptions != tc.wantFailed {
				t.Errorf("Reported %d failed preemptions, want %d", failedPreemptions, tc.wantFailed)
			}
			if patchCount != 1 {
				t.Errorf("Observed %d status patches, want 1", patchCount)
			}
			if len(recorder.RecordedEvents) != 0 {
				t.Errorf("Unexpected events: %v", recorder.RecordedEvents)
			}

			var gotTarget kueue.Workload
			if err := cl.Get(ctx, client.ObjectKeyFromObject(targetWl), &gotTarget); err != nil {
				t.Fatalf("Failed getting target workload: %v", err)
			}
			if workload.IsEvicted(&gotTarget) {
				t.Error("Target workload should not be marked evicted")
			}
			if !store.Satisfied(log, client.ObjectKeyFromObject(targetWl)) {
				t.Error("Preemption expectation should be released")
			}
			preemptedLabels := map[string]string{"preempting_cluster_queue": string(cqName)}
			evictedLabels := map[string]string{"cluster_queue": string(cqName)}
			if got := testingmetrics.CollectFilteredGaugeVec(metrics.PreemptedWorkloadsTotal, preemptedLabels); len(got) != 0 {
				t.Errorf("Preempted workloads series = %v, want none", got)
			}
			if got := testingmetrics.CollectFilteredGaugeVec(metrics.EvictedWorkloadsTotal, evictedLabels); len(got) != 0 {
				t.Errorf("Evicted workloads series = %v, want none", got)
			}
			if !tc.staleRetryRead {
				return
			}

			// The target still holds its quota, so the next cycle evicts it.
			preempted, failedPreemptions, err = preemptor.IssuePreemptions(ctx, cqCache, wlInfo, targets, snapshot.ClusterQueue(cqName))
			if err != nil {
				t.Fatalf("IssuePreemptions() in the next cycle error = %v", err)
			}
			if preempted != 1 || failedPreemptions != 0 {
				t.Errorf("IssuePreemptions() in the next cycle = (%d, %d), want (1, 0)", preempted, failedPreemptions)
			}
			if patchCount != 2 {
				t.Errorf("Observed %d status patches after the next cycle, want 2", patchCount)
			}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(targetWl), &gotTarget); err != nil {
				t.Fatalf("Failed getting target workload: %v", err)
			}
			if !workload.IsEvicted(&gotTarget) {
				t.Error("Target workload should be evicted in the next cycle")
			}
			wantEvents := []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("", "low", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("", "low", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("", "in", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
			}
			if diff := cmp.Diff(wantEvents, recorder.RecordedEvents, cmpopts.SortSlices(utiltesting.SortEvents), cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")); diff != "" {
				t.Errorf("Events in the next cycle (-want,+got):\n%s", diff)
			}
			if got := testingmetrics.CollectFilteredGaugeVec(metrics.PreemptedWorkloadsTotal, preemptedLabels); len(got) != 1 || got[0].Value != 1 {
				t.Errorf("Preempted workloads series in the next cycle = %v, want one with value 1", got)
			}
			if got := testingmetrics.CollectFilteredGaugeVec(metrics.EvictedWorkloadsTotal, evictedLabels); len(got) != 1 || got[0].Value != 1 {
				t.Errorf("Evicted workloads series in the next cycle = %v, want one with value 1", got)
			}
		})
	}
}

func TestIssuePreemptionsSkipsDuplicate(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	rf := utiltestingapi.MakeResourceFlavor("default").Obj()
	cq := utiltestingapi.MakeClusterQueue("standalone").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "6").
				Obj(),
		).ResourceGroup().
		Preemption(kueue.ClusterQueuePreemption{
			WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
		}).
		Obj()

	cases := map[string]struct {
		workloads  []kueue.Workload
		incoming   *kueue.Workload
		assignment flavorassigner.Assignment
	}{
		"skip duplicate preemption across calls": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "").
					UID("low-uid").
					ResourceVersion("1").
					Priority(-1).
					Request(corev1.ResourceCPU, "2").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("standalone").
							PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
								Assignment(corev1.ResourceCPU, "default", "2000m").
								Obj()).
							Obj(),
						now,
					).
					Obj(),
			},
			incoming: utiltestingapi.MakeWorkload("in", "").
				UID("wl-in").
				ResourceVersion("1").
				Label(controllerconstants.JobUIDLabel, "job-in").Clone().
				Priority(1).
				Request(corev1.ResourceCPU, "2").
				Obj(),
			assignment: singlePodSetAssignment(flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: &flavorassigner.FlavorAssignment{
					Name: kueue.ResourceFlavorReference(rf.Name),
					Mode: flavorassigner.Preempt,
				},
			}),
		},
	}
	for name, tc := range cases {
		for _, useMergePatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s when the WorkloadRequestUseMergePatch feature is %t", name, useMergePatch), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
				ctx, log := utiltesting.ContextWithLog(t)
				var patchCount int64
				store := preemptexpectations.New()
				cl := utiltesting.NewClientBuilder().
					WithLists(&kueue.WorkloadList{Items: tc.workloads}).
					WithStatusSubresource(&kueue.Workload{}).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							patchCount++
							return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
						},
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							patchCount++
							return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
						},
					}).
					Build()

				cqCache := schdcache.New(cl)
				cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
				if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
					t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
				}

				recorder := &utiltesting.EventRecorder{}
				preemptor := New(cl, workload.Ordering{}, recorder, nil, false, clocktesting.NewFakeClock(now), nil, store, nil, nil)

				snapshot, err := cqCache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("unexpected error while building snapshot: %v", err)
				}
				wlInfo := workload.NewInfo(log, tc.incoming)
				wlInfo.ClusterQueue = kueue.ClusterQueueReference(cq.Name)
				strategies := preemptor.GetPreemptionStrategyIterator(ctx, *wlInfo, snapshot, tc.assignment, WithNodeFeasibilityEvaluator(snapshot.NativeNodeEvaluator))
				targets := preemptor.GetTargetsWithStrategy(ctx, strategies)

				if len(targets) == 0 {
					t.Fatal("Expected preemption targets")
				}

				// First call should issue the preemption.
				preempted, _, err := preemptor.IssuePreemptions(ctx, cqCache, wlInfo, targets, snapshot.ClusterQueue(wlInfo.ClusterQueue))
				if err != nil {
					t.Fatalf("First IssuePreemptions failed: %v", err)
				}
				if preempted != 1 {
					t.Fatalf("Expected 1 preempted, got %d", preempted)
				}
				patchAfterFirst := patchCount

				// Second call with same stale targets should skip (expectation unsatisfied).
				preempted2, _, err := preemptor.IssuePreemptions(ctx, cqCache, wlInfo, targets, snapshot.ClusterQueue(wlInfo.ClusterQueue))
				if err != nil {
					t.Fatalf("Second IssuePreemptions failed: %v", err)
				}
				if preempted2 != 1 {
					t.Fatalf("Expected 1 (skipped) on second call, got %d", preempted2)
				}
				if patchCount != patchAfterFirst {
					t.Errorf("Expected no additional API patches on second call, got %d more", patchCount-patchAfterFirst)
				}
			})
		}
	}
}

func targetKeyReason(key workload.Reference, reason string) string {
	return fmt.Sprintf("%s:%s", key, reason)
}
func TestCandidatesOrdering(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	now := time.Now()

	preemptorCq := "preemptor"

	wlLowUsageLq := workload.NewInfo(log, utiltestingapi.MakeWorkload("low_lq_usage", "").
		Queue("low_usage_lq").
		ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
		Priority(1).
		Obj())
	wlLowUsageLq.LocalQueueFSUsage = new(0.1)

	wlMidUsageLq := workload.NewInfo(log, utiltestingapi.MakeWorkload("mid_lq_usage", "").
		Queue("mid_usage_lq").
		ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
		Priority(10).
		Obj())
	wlMidUsageLq.LocalQueueFSUsage = new(0.5)

	wlMidUsageOtherLq := workload.NewInfo(log, utiltestingapi.MakeWorkload("mid_other_lq_usage", "").
		Queue("mid_other_usage_lq").
		ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
		Priority(5).
		Obj())
	wlMidUsageOtherLq.LocalQueueFSUsage = new(0.5)

	wlHighUsageLqDifCQ := workload.NewInfo(log, utiltestingapi.MakeWorkload("high_lq_usage_different_cq", "").
		Queue("high_usage_lq_different_cq").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("different_cq").Obj(), now).
		Priority(1).
		Obj())
	wlHighUsageLqDifCQ.LocalQueueFSUsage = new(1.0)

	wlLowUsageSameNameLq := workload.NewInfo(log, utiltestingapi.MakeWorkload("low_same_name_lq_usage", "team-a").
		Queue("default").
		ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
		Priority(-10).
		Obj())
	wlLowUsageSameNameLq.LocalQueueFSUsage = new(0.1)

	wlHighUsageSameNameLq := workload.NewInfo(log, utiltestingapi.MakeWorkload("high_same_name_lq_usage", "team-b").
		Queue("default").
		ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
		Priority(10).
		Obj())
	wlHighUsageSameNameLq.LocalQueueFSUsage = new(1.0)

	cases := map[string]struct {
		candidates     []workload.Info
		wantCandidates []workload.Reference
		featureGates   map[featuregate.Feature]bool
		wantLQUsageLog bool
	}{
		"workloads sorted by priority": {
			candidates: []workload.Info{
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("high", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
					Priority(10).
					Obj()),
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("low", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
					Priority(-10).
					Obj()),
			},
			wantCandidates: []workload.Reference{"low", "high"},
		},
		"workloads sorted by effective priority with boost": {
			candidates: []workload.Info{
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("high-boost", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
					Priority(10).
					PriorityBoost(100).
					Obj()),
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("low-boost", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
					Priority(10).
					PriorityBoost(5).
					Obj()),
			},
			wantCandidates: []workload.Reference{"low-boost", "high-boost"},
			featureGates:   map[featuregate.Feature]bool{features.PriorityBoost: true},
		},
		"workload missing priority boost defaults to zero": {
			candidates: []workload.Info{
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("missing-boost", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
					Priority(10).
					Obj()),
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("has-boost", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
					Priority(10).
					PriorityBoost(5).
					Obj()),
			},
			wantCandidates: []workload.Reference{"missing-boost", "has-boost"},
			featureGates:   map[featuregate.Feature]bool{features.PriorityBoost: true},
		},
		"evicted workload first": {
			candidates: []workload.Info{
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("other", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
					Priority(10).
					Obj()),
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("evicted", "").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Obj()),
			},
			wantCandidates: []workload.Reference{"evicted", "other"},
		},
		"workload from different CQ first": {
			candidates: []workload.Info{
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("preemptorCq", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
					Priority(10).
					Obj()),
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("other", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("other").Obj(), now).
					Priority(10).
					Obj()),
			},
			wantCandidates: []workload.Reference{"other", "preemptorCq"},
		},
		"old workloads last": {
			candidates: []workload.Info{
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("older", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now.Add(-time.Second)).
					Obj()),
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("younger", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now.Add(time.Second)).
					Obj()),
				*workload.NewInfo(log, utiltestingapi.MakeWorkload("current", "").
					ReserveQuotaAt(utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(preemptorCq)).Obj(), now).
					Obj()),
			},
			wantCandidates: []workload.Reference{"younger", "current", "older"},
		},
		"workloads with higher LQ usage first": {
			candidates: []workload.Info{
				*wlLowUsageLq,
				*wlMidUsageLq,
			},
			wantCandidates: []workload.Reference{"mid_lq_usage", "low_lq_usage"},
			wantLQUsageLog: true,
		},
		"workloads from same-named LQs in different namespaces are sorted by LQ usage": {
			candidates: []workload.Info{
				*wlLowUsageSameNameLq,
				*wlHighUsageSameNameLq,
			},
			wantCandidates: []workload.Reference{"high_same_name_lq_usage", "low_same_name_lq_usage"},
			wantLQUsageLog: true,
		},
		"workloads from different LQs with equal LQ usage fall back to priority": {
			candidates: []workload.Info{
				*wlMidUsageLq,
				*wlMidUsageOtherLq,
			},
			wantCandidates: []workload.Reference{"mid_other_lq_usage", "mid_lq_usage"},
			wantLQUsageLog: false,
		},
		"workloads from different CQ are sorted based on priority and timestamp": {
			candidates: []workload.Info{
				*wlMidUsageLq,
				*wlHighUsageLqDifCQ,
			},
			wantCandidates: []workload.Reference{"high_lq_usage_different_cq", "mid_lq_usage"},
		}}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			var gotLQUsageLog bool
			orderingLog := funcr.New(func(_, args string) {
				if strings.Contains(args, "Comparing workloads by LocalQueue fair sharing usage") {
					gotLQUsageLog = true
				}
			}, funcr.Options{Verbosity: 5})
			slices.SortFunc(tc.candidates, func(a, b workload.Info) int {
				return policy.CandidatesOrdering(orderingLog, features.Enabled(features.AdmissionFairSharing), &a, &b, kueue.ClusterQueueReference(preemptorCq), now)
			})
			got := utilslices.Map(tc.candidates, func(c *workload.Info) workload.Reference {
				return workload.Reference(c.Obj.Name)
			})
			if diff := cmp.Diff(tc.wantCandidates, got); diff != "" {
				t.Errorf("Sorted with wrong order (-want,+got):\n%s", diff)
			}
			if gotLQUsageLog != tc.wantLQUsageLog {
				t.Errorf("Logged LQ fair sharing usage comparison = %v, want %v", gotLQUsageLog, tc.wantLQUsageLog)
			}
		})
	}
}

func singlePodSetAssignment(assignments flavorassigner.ResourceAssignment) flavorassigner.Assignment {
	return flavorassigner.Assignment{
		PodSets: []flavorassigner.PodSetAssignment{{
			Name:    kueue.DefaultPodSetName,
			Flavors: assignments,
			Count:   1,
		}},
	}
}

func TestPreemptionMessage(t *testing.T) {
	cases := map[string]struct {
		preemptor     *kueue.Workload
		reason        string
		preemptorPath string
		preempteePath string
		want          string
	}{
		"unknown UIDs, reason and paths": {
			preemptor: &kueue.Workload{},
			want:      "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to UNKNOWN; preemptor path: UNKNOWN; preemptee path: UNKNOWN",
		},
		"workload UID without a job UID": {
			preemptor: &kueue.Workload{UID: "uid"},
			want:      "Preempted to accommodate a workload (UID: uid, JobUID: UNKNOWN) due to UNKNOWN; preemptor path: UNKNOWN; preemptee path: UNKNOWN",
		},
		"workload UID and job UID": {
			preemptor: &kueue.Workload{UID: "uid", Labels: map[string]string{controllerconstants.JobUIDLabel: "juid"}},
			want:      "Preempted to accommodate a workload (UID: uid, JobUID: juid) due to UNKNOWN; preemptor path: UNKNOWN; preemptee path: UNKNOWN",
		},
		"UIDs, reason and paths": {
			preemptor:     &kueue.Workload{UID: "uid", Labels: map[string]string{controllerconstants.JobUIDLabel: "juid"}},
			reason:        kueue.InClusterQueueReason,
			preemptorPath: "/a",
			preempteePath: "/b",
			want:          "Preempted to accommodate a workload (UID: uid, JobUID: juid) due to prioritization in the ClusterQueue; preemptor path: /a; preemptee path: /b",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := preemptionMessage(tc.preemptor, tc.reason, tc.preemptorPath, tc.preempteePath)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected preemption message (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestPriorityInfo(t *testing.T) {
	cases := map[string]struct {
		wl            *kueue.Workload
		wantEffective int64
		wantBase      int32
		wantBoost     int32
		featureGates  map[featuregate.Feature]bool
	}{
		"empty workload": {
			wl:            &kueue.Workload{},
			wantEffective: 0,
			wantBase:      0,
			wantBoost:     0,
			featureGates:  map[featuregate.Feature]bool{features.PriorityBoost: true},
		},
		"workload with priority only": {
			wl:            &kueue.Workload{Spec: kueue.WorkloadSpec{Priority: new(int32(100))}},
			wantEffective: 100,
			wantBase:      100,
			wantBoost:     0,
			featureGates:  map[featuregate.Feature]bool{features.PriorityBoost: true},
		},
		"workload with priority and positive boost": {
			wl: &kueue.Workload{
				Spec: kueue.WorkloadSpec{Priority: new(int32(200)), PriorityBoost: new(int32(50))},
			},
			wantEffective: 250,
			wantBase:      200,
			wantBoost:     50,
			featureGates:  map[featuregate.Feature]bool{features.PriorityBoost: true},
		},
		"workload with priority and negative boost": {
			wl: &kueue.Workload{
				Spec: kueue.WorkloadSpec{Priority: new(int32(100)), PriorityBoost: new(int32(-30))},
			},
			wantEffective: 70,
			wantBase:      100,
			wantBoost:     -30,
			featureGates:  map[featuregate.Feature]bool{features.PriorityBoost: true},
		},
		"workload with effective priority above int32 max": {
			wl: &kueue.Workload{
				Spec: kueue.WorkloadSpec{Priority: new(int32(math.MaxInt32)), PriorityBoost: new(int32(1))},
			},
			wantEffective: int64(math.MaxInt32) + 1,
			wantBase:      math.MaxInt32,
			wantBoost:     1,
			featureGates:  map[featuregate.Feature]bool{features.PriorityBoost: true},
		},
		"feature disabled: boost ignored": {
			wl: &kueue.Workload{
				Spec: kueue.WorkloadSpec{Priority: new(int32(100)), PriorityBoost: new(int32(50))},
			},
			wantEffective: 100,
			wantBase:      100,
			wantBoost:     0,
			featureGates:  map[featuregate.Feature]bool{features.PriorityBoost: false},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			_, log := utiltesting.ContextWithLog(t)
			gotEff, gotBase, gotBoost := priorityInfo(log, tc.wl)
			if gotEff != tc.wantEffective || gotBase != tc.wantBase || gotBoost != tc.wantBoost {
				t.Errorf("priorityInfo() = (%d, %d, %d), want (%d, %d, %d)",
					gotEff, gotBase, gotBoost, tc.wantEffective, tc.wantBase, tc.wantBoost)
			}
		})
	}
}

func TestClassicalReclaimAfterQuotaShrink(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	// Both queues now have 4 CPUs, but B still holds its previous quota of 8.
	quota := utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()
	cases := map[string]struct {
		incomingCPU string
		b1CPU       string
		b2CPU       string
		wantTargets []string
	}{
		"preempt in A and reclaim from B": {
			incomingCPU: "4", b1CPU: "4", b2CPU: "4",
			wantTargets: []string{"a-old", "b-1"},
		},
		"reclaim would leave A borrowing": {
			// Removing a-old and b-1 would leave 5 CPUs available in the cohort, but A owns only 4.
			incomingCPU: "5", b1CPU: "5", b2CPU: "3",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			fixture := newStrategyFixture(ctx, t, log, strategyFixtureCfg{
				now:     now,
				flavors: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
				clusterQueues: []*kueue.ClusterQueue{
					utiltestingapi.MakeClusterQueue("a").Cohort("cohort").ResourceGroup(*quota).
						Preemption(kueue.ClusterQueuePreemption{
							WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
							ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						}).Obj(),
					utiltestingapi.MakeClusterQueue("b").Cohort("cohort").ResourceGroup(*quota).Obj(),
				},
				admitted: []kueue.Workload{
					*utiltestingapi.MakeWorkload("a-old", "").Priority(0).Request(corev1.ResourceCPU, "4").
						SimpleReserveQuota("a", "default", now).Obj(),
					*utiltestingapi.MakeWorkload("b-1", "").Priority(100).Request(corev1.ResourceCPU, tc.b1CPU).
						SimpleReserveQuota("b", "default", now).Obj(),
					*utiltestingapi.MakeWorkload("b-2", "").Priority(100).Request(corev1.ResourceCPU, tc.b2CPU).
						SimpleReserveQuota("b", "default", now).Obj(),
				},
				incoming: utiltestingapi.MakeWorkload("a-new", "").Priority(10).Request(corev1.ResourceCPU, tc.incomingCPU).Obj(),
				targetCQ: "a",
			})
			strategies := classicalPreemptionStrategy(ctx, fixture.preemptor, fixture.pCtx)
			var got []string
			for _, target := range fixture.preemptor.GetTargetsWithStrategy(ctx, strategies) {
				got = append(got, target.WorkloadInfo.Obj.Name)
			}
			slices.Sort(got)
			if diff := cmp.Diff(tc.wantTargets, got); diff != "" {
				t.Errorf("Unexpected targets (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestClassicalReclaimRequiresBorrowedResource pins that a workload of another
// ClusterQueue is a target only for a resource which it uses and its ClusterQueue borrows.
func TestClassicalReclaimRequiresBorrowedResource(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	const gpu = corev1.ResourceName("example.com/gpu")
	cases := map[string]struct {
		clusterQueues []*kueue.ClusterQueue
		cohorts       []*kueue.Cohort
		admitted      []kueue.Workload
		incoming      *kueue.Workload
		wantTargets   []string
	}{
		"the GPU workload of B is the newest candidate": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("c").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("b", "default", now.Add(-1*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-cpu", "").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-2*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("c-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("c", "default", now.Add(-3*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Request(gpu, "1").Request(corev1.ResourceCPU, "1").Obj(),
			wantTargets: []string{"b-cpu", "c-gpu"},
		},
		"the GPU workload of B is the oldest candidate": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("c").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("b", "default", now.Add(-3*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-cpu", "").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-1*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("c-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("c", "default", now.Add(-2*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Request(gpu, "1").Request(corev1.ResourceCPU, "1").Obj(),
			wantTargets: []string{"b-cpu", "c-gpu"},
		},
		// b-mixed still has a CPU flavor assigned but no longer uses CPU, and GPU is within the nominal quota of B.
		"a workload whose CPU pods are all reclaimable is not reclaimed when B borrows only CPU": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("c").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-mixed", "").
					PodSets(
						*utiltestingapi.MakePodSet("cpu", 1).Request(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakePodSet("gpu", 1).Request(gpu, "1").Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("b").
						PodSets(
							utiltestingapi.MakePodSetAssignment("cpu").Assignment(corev1.ResourceCPU, "default", "1").Obj(),
							utiltestingapi.MakePodSetAssignment("gpu").Assignment(gpu, "default", "1").Obj(),
						).Obj(), now.Add(-1*time.Minute)).
					ReclaimablePods(kueue.ReclaimablePod{Name: "cpu", Count: 1}).Obj(),
				*utiltestingapi.MakeWorkload("b-cpu", "").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-2*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("c-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("c", "default", now.Add(-3*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Request(gpu, "1").Request(corev1.ResourceCPU, "1").Obj(),
			wantTargets: []string{"b-cpu", "c-gpu"},
		},
		"a workload with CPU and GPU is reclaimed when B borrows only CPU": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("c").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-both", "").Request(gpu, "1").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-1*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("c-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("c", "default", now.Add(-2*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Request(gpu, "1").Request(corev1.ResourceCPU, "1").Obj(),
			wantTargets: []string{"b-both"},
		},
		"a GPU workload is reclaimed when B borrows GPU": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("b", "default", now.Add(-1*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-cpu", "").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-2*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Request(gpu, "1").Request(corev1.ResourceCPU, "1").Obj(),
			wantTargets: []string{"b-cpu", "b-gpu"},
		},
		// b-both borrows CPU in its ClusterQueue and GPU in its Cohort, so no single resource is above nominal at both levels.
		"a workload is reclaimed when its ClusterQueue and its Cohort borrow different resources": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("b2").Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "1").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("c").Cohort("all").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("all").Obj(),
				utiltestingapi.MakeCohort("team").Parent("all").Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-both", "").Request(gpu, "1").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-1*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b2-gpu", "").Priority(10).Request(gpu, "1").
					SimpleReserveQuota("b2", "default", now.Add(-2*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("c-cpu", "").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("c", "default", now.Add(-3*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Priority(5).Request(gpu, "1").Request(corev1.ResourceCPU, "1").Obj(),
			wantTargets: []string{"b-both"},
		},
		"GPU workloads of B with the lowest priority do not hide its CPU workload": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "2").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("c").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-gpu-1", "").Priority(-1).Request(gpu, "1").
					SimpleReserveQuota("b", "default", now.Add(-1*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-gpu-2", "").Priority(-1).Request(gpu, "1").
					SimpleReserveQuota("b", "default", now.Add(-2*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-cpu", "").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-3*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("c-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("c", "default", now.Add(-4*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Request(gpu, "1").Request(corev1.ResourceCPU, "1").Obj(),
			wantTargets: []string{"b-cpu", "c-gpu"},
		},
		"B is back within its GPU quota after its first GPU workload is removed": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "2").Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("c").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-gpu-new", "").Request(gpu, "1").
					SimpleReserveQuota("b", "default", now.Add(-1*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-gpu-old", "").Request(gpu, "1").
					SimpleReserveQuota("b", "default", now.Add(-2*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-cpu", "").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-3*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("c-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("c", "default", now.Add(-4*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Request(gpu, "2").Request(corev1.ResourceCPU, "1").Obj(),
			wantTargets: []string{"b-cpu", "b-gpu-new", "c-gpu"},
		},
		"the parent cohort of B is within its GPU quota": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("b-lender").Cohort("team").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("c").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			cohorts: []*kueue.Cohort{
				utiltestingapi.MakeCohort("team").Parent("cohort").Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("b", "default", now.Add(-1*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-cpu", "").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-2*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("c-gpu", "").Request(gpu, "1").
					SimpleReserveQuota("c", "default", now.Add(-3*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Request(gpu, "1").Request(corev1.ResourceCPU, "1").Obj(),
			wantTargets: []string{"b-cpu", "c-gpu"},
		},
		"a lower priority workload of A is preempted within the nominal quota of A": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "1").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "0").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-low", "").Priority(0).Request(gpu, "1").
					SimpleReserveQuota("a", "default", now.Add(-1*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-cpu", "").Priority(0).Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-2*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Priority(1).Request(gpu, "1").Request(corev1.ResourceCPU, "1").Obj(),
			wantTargets: []string{"a-low", "b-cpu"},
		},
		// The policy excludes b-cpu, so only workloads of A are candidates and A may borrow.
		// Without borrowing, both workloads of A would have to be preempted.
		"A preempts with borrowing when no workload of B is reclaimable": {
			clusterQueues: []*kueue.ClusterQueue{
				utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "3").Resource(corev1.ResourceCPU, "3").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					}).Obj(),
				utiltestingapi.MakeClusterQueue("b").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				utiltestingapi.MakeClusterQueue("lender").Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(gpu, "1").Resource(corev1.ResourceCPU, "2").Obj()).Obj(),
			},
			admitted: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-old", "").Priority(0).Request(gpu, "1").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("a", "default", now.Add(-2*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("a-new", "").Priority(0).Request(gpu, "1").Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("a", "default", now.Add(-1*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-gpu", "").Priority(0).Request(gpu, "1").
					SimpleReserveQuota("b", "default", now.Add(-3*time.Minute)).Obj(),
				*utiltestingapi.MakeWorkload("b-cpu", "").Priority(2).Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("b", "default", now.Add(-3*time.Minute)).Obj(),
			},
			incoming:    utiltestingapi.MakeWorkload("incoming", "").Priority(1).Request(gpu, "3").Request(corev1.ResourceCPU, "3").Obj(),
			wantTargets: []string{"a-new"},
		},
	}
	for name, tc := range cases {
		for _, cacheEnabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s when ClassicalPreemptionCandidateOrderCache is %t", name, cacheEnabled), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.ClassicalPreemptionCandidateOrderCache, cacheEnabled)
				ctx, log := utiltesting.ContextWithLog(t)
				fixture := newStrategyFixture(ctx, t, log, strategyFixtureCfg{
					now:           now,
					flavors:       []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
					clusterQueues: tc.clusterQueues,
					cohorts:       tc.cohorts,
					admitted:      tc.admitted,
					incoming:      tc.incoming,
					targetCQ:      "a",
					assignment: flavorassigner.ResourceAssignment{
						gpu:                &flavorassigner.FlavorAssignment{Name: "default", Mode: flavorassigner.Preempt},
						corev1.ResourceCPU: &flavorassigner.FlavorAssignment{Name: "default", Mode: flavorassigner.Preempt},
					},
				})
				strategies := classicalPreemptionStrategy(ctx, fixture.preemptor, fixture.pCtx)
				var got []string
				for _, target := range fixture.preemptor.GetTargetsWithStrategy(ctx, strategies) {
					got = append(got, target.WorkloadInfo.Obj.Name)
				}
				slices.Sort(got)
				if diff := cmp.Diff(tc.wantTargets, got); diff != "" {
					t.Errorf("Unexpected targets (-want,+got):\n%s", diff)
				}
			})
		}
	}
}

// TestPreemptionWithPodsQuota pins that target selection counts Pods when the
// ClusterQueue has quota for them: a 7-Pod workload needs both lower-priority
// workloads, and one victim alone is not enough.
func TestPreemptionWithPodsQuota(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	cases := map[string]struct {
		quota     corev1.ResourceName
		resources map[corev1.ResourceName]string
	}{
		"pods is the binding quota": {
			quota: corev1.ResourcePods,
			resources: map[corev1.ResourceName]string{
				corev1.ResourcePods: "7",
				corev1.ResourceCPU:  "100",
			},
		},
		"control: cpu is the binding quota": {
			quota: corev1.ResourceCPU,
			resources: map[corev1.ResourceName]string{
				corev1.ResourceCPU: "7",
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			flavorQuotas := utiltestingapi.MakeFlavorQuotas("default")
			for res, q := range tc.resources {
				flavorQuotas.Resource(res, q)
			}
			cq := utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(*flavorQuotas.Obj()).
				Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
				Obj()
			admitted := func(name string, pods int32) kueue.Workload {
				assignment := utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "default", fmt.Sprint(pods)).
					Count(pods)
				if _, ok := tc.resources[corev1.ResourcePods]; ok {
					assignment = assignment.Assignment(corev1.ResourcePods, "default", fmt.Sprint(pods))
				}
				return *utiltestingapi.MakeWorkload(name, "").
					Priority(-1).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, int(pods)).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(assignment.Obj()).Obj(), now).
					Obj()
			}
			cl := utiltesting.NewClientBuilder().
				WithLists(&kueue.WorkloadList{Items: []kueue.Workload{admitted("va", 4), admitted("vb", 3)}}).
				Build()
			cqCache := schdcache.New(cl)
			cqCache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
			if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Couldn't add ClusterQueue to cache: %v", err)
			}
			snapshot, err := cqCache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("unexpected error while building snapshot: %v", err)
			}

			incoming := utiltestingapi.MakeWorkload("in", "").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 7).Request(corev1.ResourceCPU, "1").Obj()).
				Obj()
			wlInfo := workload.NewInfo(log, incoming)
			wlInfo.ClusterQueue = "cq"
			flavors := flavorassigner.ResourceAssignment{
				corev1.ResourceCPU: {Name: "default", Mode: flavorassigner.Fit},
			}
			if _, ok := tc.resources[corev1.ResourcePods]; ok {
				flavors[corev1.ResourcePods] = &flavorassigner.FlavorAssignment{Name: "default", Mode: flavorassigner.Fit}
			}
			flavors[tc.quota].Mode = flavorassigner.Preempt
			assignment := flavorassigner.Assignment{
				PodSets: []flavorassigner.PodSetAssignment{{
					Name:    kueue.DefaultPodSetName,
					Flavors: flavors,
					Count:   7,
				}},
			}

			preemptor := New(cl, workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false, clocktesting.NewFakeClock(now), nil, preemptexpectations.New(), nil, nil)
			strategies := preemptor.GetPreemptionStrategyIterator(ctx, *wlInfo, snapshot, assignment, WithNodeFeasibilityEvaluator(snapshot.NativeNodeEvaluator))
			var got []string
			for _, target := range preemptor.GetTargetsWithStrategy(ctx, strategies) {
				got = append(got, target.WorkloadInfo.Obj.Name)
			}
			slices.Sort(got)
			if diff := cmp.Diff([]string{"va", "vb"}, got); diff != "" {
				t.Errorf("Unexpected targets (-want,+got):\n%s", diff)
			}
		})
	}
}

func setupPreemptionStrategy(t *testing.T, incomingCPU string) (PreemptionStrategy, *schdcache.Snapshot) {
	t.Helper()
	now := time.Now()
	ctx, log := utiltesting.ContextWithLog(t)

	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		Obj()

	admitted := func(name string, prio int32, cpu string) kueue.Workload {
		return *utiltestingapi.MakeWorkload(name, "default").
			Priority(prio).
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, cpu).Obj()).
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", cpu).
						Obj()).
					Obj(),
				now,
			).
			Obj()
	}

	cl := utiltesting.NewClientBuilder().
		WithLists(&kueue.WorkloadList{Items: []kueue.Workload{
			admitted("v-low", 10, "2"),
			admitted("v-mid", 20, "2"),
		}}).
		Build()
	cqCache := schdcache.New(cl)
	cqCache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
	if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("adding ClusterQueue to cache: %v", err)
	}
	snapshot, err := cqCache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("building snapshot: %v", err)
	}

	incoming := utiltestingapi.MakeWorkload("incoming", "default").
		Priority(50).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).Request(corev1.ResourceCPU, incomingCPU).Obj()).
		Obj()
	wlInfo := workload.NewInfo(log, incoming)
	wlInfo.ClusterQueue = "cq"
	assignment := singlePodSetAssignment(flavorassigner.ResourceAssignment{
		corev1.ResourceCPU: {Name: "default", Mode: flavorassigner.Preempt},
	})

	preemptor := New(cl, workload.Ordering{}, &utiltesting.EventRecorder{}, nil, false, clocktesting.NewFakeClock(now), nil, preemptexpectations.New(), nil, nil)
	for s := range preemptor.GetPreemptionStrategyIterator(ctx, *wlInfo, snapshot, assignment, WithNodeFeasibilityEvaluator(snapshot.NativeNodeEvaluator)) {
		return s, snapshot
	}
	t.Fatal("expected at least one PreemptionStrategy")
	return PreemptionStrategy{}, nil
}

func workloadInSnapshot(snapshot *schdcache.Snapshot, wlKey workload.Reference) bool {
	_, ok := snapshot.ClusterQueue("cq").Workloads[wlKey]
	return ok
}

func TestPreemptionStrategy(t *testing.T) {
	vLowKey := workload.NewReference("default", "v-low")
	vMidKey := workload.NewReference("default", "v-mid")

	setupStrategy := func(t *testing.T) (PreemptionStrategy, *schdcache.Snapshot) {
		return setupPreemptionStrategy(t, "2")
	}

	t.Run("Candidates", func(t *testing.T) {
		t.Run("yields lazily and removes only yielded candidates from snapshot", func(t *testing.T) {
			strategy, snapshot := setupStrategy(t)
			var yielded []workload.Reference
			for wlKey := range strategy.Candidates() {
				yielded = append(yielded, wlKey)
				break
			}
			if diff := cmp.Diff([]workload.Reference{vLowKey}, yielded); diff != "" {
				t.Errorf("Candidates() first yield mismatch (-want +got):\n%s", diff)
			}
			if workloadInSnapshot(snapshot, vLowKey) {
				t.Errorf("expected yielded candidate %v to be removed from snapshot", vLowKey)
			}
			if !workloadInSnapshot(snapshot, vMidKey) {
				t.Errorf("expected unyielded candidate %v to remain in snapshot", vMidKey)
			}
		})

		t.Run("yields all candidates in priority order", func(t *testing.T) {
			strategy, snapshot := setupStrategy(t)
			var yielded []workload.Reference
			for wlKey := range strategy.Candidates() {
				yielded = append(yielded, wlKey)
			}
			if diff := cmp.Diff([]workload.Reference{vLowKey, vMidKey}, yielded); diff != "" {
				t.Errorf("Candidates() full sequence mismatch (-want +got):\n%s", diff)
			}
			if workloadInSnapshot(snapshot, vLowKey) || workloadInSnapshot(snapshot, vMidKey) {
				t.Errorf("expected all yielded candidates to be removed from snapshot")
			}
		})
	})

	t.Run("Reset", func(t *testing.T) {
		strategy, snapshot := setupStrategy(t)
		cpuRes := resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}
		usageBefore := snapshot.ClusterQueue("cq").ResourceNode.Usage[cpuRes]
		for range strategy.Candidates() {
			break
		}
		if workloadInSnapshot(snapshot, vLowKey) {
			t.Fatalf("expected %v to be removed from snapshot before Reset", vLowKey)
		}
		strategy.Reset()
		strategy.Reset()
		if !workloadInSnapshot(snapshot, vLowKey) {
			t.Errorf("Reset() did not restore %v to snapshot", vLowKey)
		}
		if gotUsage := snapshot.ClusterQueue("cq").ResourceNode.Usage[cpuRes]; gotUsage.Cmp(usageBefore) != 0 {
			t.Errorf("Reset() left unexpected CPU usage: got %v, want %v", gotUsage, usageBefore)
		}
	})

	t.Run("GetTargets", func(t *testing.T) {
		cases := map[string]struct {
			incomingCPU        string
			verify             func([]*Target) (bool, string)
			preemptedWorkloads []workload.Reference
			wantTargets        []workload.Reference
			wantErr            bool
		}{
			"empty preemptedWorkloads": {
				preemptedWorkloads: nil,
			},
			"unyielded candidate key": {
				preemptedWorkloads: []workload.Reference{vMidKey},
				wantErr:            true,
			},
			"yielded candidate key": {
				preemptedWorkloads: []workload.Reference{vLowKey},
				wantTargets:        []workload.Reference{vLowKey},
			},
			"preempted workloads do not free enough quota": {
				incomingCPU:        "4",
				preemptedWorkloads: []workload.Reference{vLowKey},
			},
			"strategy verification fails": {
				verify:             func([]*Target) (bool, string) { return false, "DRS violated" },
				preemptedWorkloads: []workload.Reference{vLowKey},
			},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				cpu := tc.incomingCPU
				if cpu == "" {
					cpu = "2"
				}
				strategy, snapshot := setupPreemptionStrategy(t, cpu)
				if tc.verify != nil {
					strategy.verify = tc.verify
				}
				for range strategy.Candidates() {
					break
				}
				targets, err := strategy.GetTargets(tc.preemptedWorkloads)
				if (err != nil) != tc.wantErr {
					t.Fatalf("GetTargets(%v) error = %v, wantErr %v", tc.preemptedWorkloads, err, tc.wantErr)
				}
				var gotTargets []workload.Reference
				for _, target := range targets {
					gotTargets = append(gotTargets, workload.Key(target.WorkloadInfo.Obj))
				}
				if diff := cmp.Diff(tc.wantTargets, gotTargets); diff != "" {
					t.Errorf("GetTargets(%v) targets mismatch (-want +got):\n%s", tc.preemptedWorkloads, diff)
				}
				if !workloadInSnapshot(snapshot, vLowKey) {
					t.Errorf("GetTargets(%v) did not restore %v to snapshot", tc.preemptedWorkloads, vLowKey)
				}
			})
		}
	})
}

func TestPreemptionStrategy_PreemptionFilter(t *testing.T) {
	vLowKey := workload.NewReference("default", "v-low")
	vMidKey := workload.NewReference("default", "v-mid")
	unknownKey := workload.NewReference("default", "unknown")

	cases := map[string]struct {
		incomingCPU     string
		yieldCandidates int
		unpreempt       []workload.Reference
		preempt         []workload.Reference
		reset           bool
		wantMayFit      bool
		wantPreempted   []workload.Reference
	}{
		"quota full before yielding candidates": {
			incomingCPU: "2",
			wantMayFit:  false,
		},
		"yielding one candidate frees enough quota": {
			incomingCPU:     "2",
			yieldCandidates: 1,
			wantMayFit:      true,
			wantPreempted:   []workload.Reference{vLowKey},
		},
		"yielding one candidate is insufficient for larger workload": {
			incomingCPU:     "4",
			yieldCandidates: 1,
			wantMayFit:      false,
			wantPreempted:   []workload.Reference{vLowKey},
		},
		"yielding both candidates frees enough quota for larger workload": {
			incomingCPU:     "4",
			yieldCandidates: 2,
			wantMayFit:      true,
			wantPreempted:   []workload.Reference{vLowKey, vMidKey},
		},
		"unpreempting yielded candidate restores usage so workload no longer fits": {
			incomingCPU:     "2",
			yieldCandidates: 1,
			unpreempt:       []workload.Reference{vLowKey},
			wantMayFit:      false,
		},
		"reprieving unneeded second candidate keeps quota satisfied": {
			incomingCPU:     "2",
			yieldCandidates: 2,
			unpreempt:       []workload.Reference{vMidKey},
			wantMayFit:      true,
			wantPreempted:   []workload.Reference{vLowKey},
		},
		"re-preempting after unpreempt removes candidate again": {
			incomingCPU:     "2",
			yieldCandidates: 1,
			unpreempt:       []workload.Reference{vLowKey},
			preempt:         []workload.Reference{vLowKey},
			wantMayFit:      true,
			wantPreempted:   []workload.Reference{vLowKey},
		},
		"preempting unyielded or unknown workload is a no-op": {
			incomingCPU: "2",
			preempt:     []workload.Reference{vLowKey, unknownKey},
			wantMayFit:  false,
		},
		"reset restores all preempted candidates": {
			incomingCPU:     "4",
			yieldCandidates: 2,
			reset:           true,
			wantMayFit:      false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			strategy, snapshot := setupPreemptionStrategy(t, tc.incomingCPU)
			if tc.yieldCandidates > 0 {
				yielded := 0
				for range strategy.Candidates() {
					yielded++
					if yielded == tc.yieldCandidates {
						break
					}
				}
			}
			for _, wlKey := range tc.unpreempt {
				strategy.UnpreemptWorkload(wlKey)
			}
			for _, wlKey := range tc.preempt {
				strategy.PreemptWorkload(wlKey)
			}
			if tc.reset {
				strategy.Reset()
			}
			if got := strategy.MayFit(); got != tc.wantMayFit {
				t.Errorf("MayFit() = %v, want %v", got, tc.wantMayFit)
			}
			var gotPreempted []workload.Reference
			for _, wlKey := range []workload.Reference{vLowKey, vMidKey} {
				if !workloadInSnapshot(snapshot, wlKey) {
					gotPreempted = append(gotPreempted, wlKey)
				}
			}
			if diff := cmp.Diff(tc.wantPreempted, gotPreempted); diff != "" {
				t.Errorf("workloads preempted from snapshot mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
