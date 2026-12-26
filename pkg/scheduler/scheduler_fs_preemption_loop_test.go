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
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/routine"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestFairSharingLessThanInitialShareConvergence(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	setup1Cohorts := []kueue.Cohort{
		*utiltestingapi.MakeCohort("root").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "10").Obj()).
			Obj(),
		*utiltestingapi.MakeCohort("x").
			Parent("root").
			FairWeight(resource.MustParse("1")).
			Obj(),
	}
	setup1CQs := []kueue.ClusterQueue{
		*utiltestingapi.MakeClusterQueue("x1").
			Cohort("x").
			FairWeight(resource.MustParse("1")).
			Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj(),
		*utiltestingapi.MakeClusterQueue("x2").
			Cohort("x").
			FairWeight(resource.MustParse("2")).
			Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj(),
		*utiltestingapi.MakeClusterQueue("y").
			Cohort("root").
			FairWeight(resource.MustParse("1")).
			Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj(),
	}
	setup1LQs := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("lq-x1", "default").ClusterQueue("x1").Obj(),
		*utiltestingapi.MakeLocalQueue("lq-x2", "default").ClusterQueue("x2").Obj(),
		*utiltestingapi.MakeLocalQueue("lq-y", "default").ClusterQueue("y").Obj(),
	}

	setup2Cohorts := []kueue.Cohort{
		*utiltestingapi.MakeCohort("root").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "10").Obj()).
			Obj(),
	}
	setup2CQs := []kueue.ClusterQueue{
		*utiltestingapi.MakeClusterQueue("a").
			Cohort("root").
			FairWeight(resource.MustParse("1")).
			Preemption(kueue.ClusterQueuePreemption{
				ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
			}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj(),
		*utiltestingapi.MakeClusterQueue("b").
			Cohort("root").
			FairWeight(resource.MustParse("1")).
			Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
			Obj(),
	}
	setup2LQs := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("lq-a", "default").ClusterQueue("a").Obj(),
		*utiltestingapi.MakeLocalQueue("lq-b", "default").ClusterQueue("b").Obj(),
	}

	baseW1 := utiltestingapi.MakeWorkload("w1", "default").
		UID("uid-w1").
		JobUID("job-w1").
		Queue("lq-x1").
		Creation(now).
		Request(corev1.ResourceCPU, "6")
	w1Admission := utiltestingapi.MakeAdmission("x1").
		PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
			Assignment(corev1.ResourceCPU, "default", "6").Obj()).
		Obj()

	baseW2 := utiltestingapi.MakeWorkload("w2", "default").
		UID("uid-w2").
		JobUID("job-w2").
		Queue("lq-x2").
		Creation(now.Add(time.Second)).
		Request(corev1.ResourceCPU, "8")
	w2Admission := utiltestingapi.MakeAdmission("x2").
		PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
			Assignment(corev1.ResourceCPU, "default", "8").Obj()).
		Obj()

	baseWY := utiltestingapi.MakeWorkload("wy", "default").
		UID("uid-wy").
		JobUID("job-wy").
		Queue("lq-y").
		Creation(now.Add(2*time.Second)).
		Request(corev1.ResourceCPU, "7")
	wyAdmission := utiltestingapi.MakeAdmission("y").
		PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
			Assignment(corev1.ResourceCPU, "default", "7").Obj()).
		Obj()

	baseAHigh := utiltestingapi.MakeWorkload("a-high", "default").
		UID("uid-a-high").
		JobUID("job-a-high").
		Queue("lq-a").
		Priority(1).
		Creation(now).
		Request(corev1.ResourceCPU, "8")
	aHighAdmission := utiltestingapi.MakeAdmission("a").
		PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
			Assignment(corev1.ResourceCPU, "default", "8").Obj()).
		Obj()

	baseALow := utiltestingapi.MakeWorkload("a-low", "default").
		UID("uid-a-low").
		JobUID("job-a-low").
		Queue("lq-a").
		Priority(0).
		Creation(now.Add(time.Second)).
		Request(corev1.ResourceCPU, "6")
	aLowAdmission := utiltestingapi.MakeAdmission("a").
		PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
			Assignment(corev1.ResourceCPU, "default", "6").Obj()).
		Obj()

	baseB1 := utiltestingapi.MakeWorkload("b1", "default").
		UID("uid-b1").
		JobUID("job-b1").
		Queue("lq-b").
		Priority(0).
		Creation(now.Add(2*time.Second)).
		Request(corev1.ResourceCPU, "7")
	b1Admission := utiltestingapi.MakeAdmission("b").
		PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
			Assignment(corev1.ResourceCPU, "default", "7").Obj()).
		Obj()

	cases := map[string]struct {
		featureGates       map[featuregate.Feature]bool
		quotaCheckStrategy config.QuotaCheckStrategy
		namespaces         []corev1.Namespace
		cohorts            []kueue.Cohort
		clusterQueues      []kueue.ClusterQueue
		localQueues        []kueue.LocalQueue
		workloads          []kueue.Workload
		wantAssignments    map[workload.Reference]kueue.Admission
		wantMinPreemptions int
		wantMaxPreemptions int
	}{
		"hierarchical cohorts (Setup 1): starting from w1 stays at w1 without preemptions": {
			cohorts:       setup1Cohorts,
			clusterQueues: setup1CQs,
			localQueues:   setup1LQs,
			workloads: []kueue.Workload{
				*baseW1.Clone().ReserveQuotaAt(w1Admission, now).AdmittedAt(true, now).Obj(),
				*baseW2.Clone().Obj(),
				*baseWY.Clone().Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/w1": *w1Admission.DeepCopy(),
			},
			wantMaxPreemptions: 0,
		},
		"hierarchical cohorts (Setup 1): starting from w2 converges to w1": {
			cohorts:       setup1Cohorts,
			clusterQueues: setup1CQs,
			localQueues:   setup1LQs,
			workloads: []kueue.Workload{
				*baseW2.Clone().ReserveQuotaAt(w2Admission, now).AdmittedAt(true, now).Obj(),
				*baseW1.Clone().Obj(),
				*baseWY.Clone().Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/w1": *w1Admission.DeepCopy(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 2,
		},
		"hierarchical cohorts (Setup 1) with PrioritizePreemptorWorkloads: starting from w2 converges to w1": {
			featureGates: map[featuregate.Feature]bool{
				features.PrioritizePreemptorWorkloads: true,
			},
			cohorts:       setup1Cohorts,
			clusterQueues: setup1CQs,
			localQueues:   setup1LQs,
			workloads: []kueue.Workload{
				*baseW2.Clone().ReserveQuotaAt(w2Admission, now).AdmittedAt(true, now).Obj(),
				*baseW1.Clone().Obj(),
				*baseWY.Clone().Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/w1": *w1Admission.DeepCopy(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 2,
		},
		"hierarchical cohorts (Setup 1): starting from wy converges to w1": {
			cohorts:       setup1Cohorts,
			clusterQueues: setup1CQs,
			localQueues:   setup1LQs,
			workloads: []kueue.Workload{
				*baseWY.Clone().ReserveQuotaAt(wyAdmission, now).AdmittedAt(true, now).Obj(),
				*baseW1.Clone().Obj(),
				*baseW2.Clone().Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/w1": *w1Admission.DeepCopy(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 1,
		},
		"hierarchical cohorts (Setup 1): without waiting wy, w2 still preempts w1": {
			cohorts:       setup1Cohorts,
			clusterQueues: setup1CQs,
			localQueues:   setup1LQs,
			workloads: []kueue.Workload{
				*baseW1.Clone().ReserveQuotaAt(w1Admission, now).AdmittedAt(true, now).Obj(),
				*baseW2.Clone().Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/w2": *w2Admission.DeepCopy(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 1,
		},
		"within-CQ priority + fair sharing (Setup 2): starting from b1 converges to a-low": {
			cohorts:       setup2Cohorts,
			clusterQueues: setup2CQs,
			localQueues:   setup2LQs,
			workloads: []kueue.Workload{
				*baseB1.Clone().ReserveQuotaAt(b1Admission, now).AdmittedAt(true, now).Obj(),
				*baseAHigh.Clone().Obj(),
				*baseALow.Clone().Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-low": *aLowAdmission.DeepCopy(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 1,
		},
		"within-CQ priority + fair sharing (Setup 2): starting from a-high converges to a-low": {
			cohorts:       setup2Cohorts,
			clusterQueues: setup2CQs,
			localQueues:   setup2LQs,
			workloads: []kueue.Workload{
				*baseAHigh.Clone().ReserveQuotaAt(aHighAdmission, now).AdmittedAt(true, now).Obj(),
				*baseALow.Clone().Obj(),
				*baseB1.Clone().Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-low": *aLowAdmission.DeepCopy(),
			},
			wantMinPreemptions: 2,
			wantMaxPreemptions: 2,
		},
		"within-CQ priority + fair sharing (Setup 2): starting from a-low stays at a-low without preemptions": {
			cohorts:       setup2Cohorts,
			clusterQueues: setup2CQs,
			localQueues:   setup2LQs,
			workloads: []kueue.Workload{
				*baseALow.Clone().ReserveQuotaAt(aLowAdmission, now).AdmittedAt(true, now).Obj(),
				*baseAHigh.Clone().Obj(),
				*baseB1.Clone().Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-low": *aLowAdmission.DeepCopy(),
			},
			wantMaxPreemptions: 0,
		},
		"within-CQ priority + fair sharing: unrunnable oversized waiting peer does not block a-high": {
			cohorts:       setup2Cohorts,
			clusterQueues: setup2CQs,
			localQueues:   setup2LQs,
			workloads: []kueue.Workload{
				*baseALow.Clone().ReserveQuotaAt(aLowAdmission, now).AdmittedAt(true, now).Obj(),
				*baseAHigh.Clone().Obj(),
				*utiltestingapi.MakeWorkload("b-oversized", "default").
					UID("uid-b-oversized").
					JobUID("job-b-oversized").
					Queue("lq-b").
					Creation(now.Add(2*time.Second)).
					Request(corev1.ResourceCPU, "12").
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-high": *aHighAdmission.DeepCopy(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 1,
		},
		"within-CQ priority + fair sharing: inadmissible waiting peer (namespace mismatch) does not block a-high": {
			namespaces: []corev1.Namespace{
				*utiltesting.MakeNamespaceWrapper("default").Label("dep", "allowed").Obj(),
				*utiltesting.MakeNamespaceWrapper("excluded").Label("dep", "blocked").Obj(),
			},
			cohorts: setup2Cohorts,
			clusterQueues: []kueue.ClusterQueue{
				setup2CQs[0],
				*utiltestingapi.MakeClusterQueue("b").
					Cohort("root").
					FairWeight(resource.MustParse("1")).
					NamespaceSelector(&metav1.LabelSelector{
						MatchLabels: map[string]string{"dep": "allowed"},
					}).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			localQueues: []kueue.LocalQueue{
				setup2LQs[0],
				*utiltestingapi.MakeLocalQueue("lq-b-excluded", "excluded").ClusterQueue("b").Obj(),
			},
			workloads: []kueue.Workload{
				*baseALow.Clone().ReserveQuotaAt(aLowAdmission, now).AdmittedAt(true, now).Obj(),
				*baseAHigh.Clone().Obj(),
				*utiltestingapi.MakeWorkload("b-excluded", "excluded").
					UID("uid-b-excluded").
					JobUID("job-b-excluded").
					Queue("lq-b-excluded").
					Creation(now.Add(2*time.Second)).
					Request(corev1.ResourceCPU, "7").
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-high": *aHighAdmission.DeepCopy(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 1,
		},
		"within-CQ priority + fair sharing with QuotaCheckIgnoreUndeclared: waiting peer with undeclared memory still prevents loop": {
			featureGates: map[featuregate.Feature]bool{
				features.QuotaCheckStrategy: true,
			},
			quotaCheckStrategy: config.QuotaCheckIgnoreUndeclared,
			cohorts:            setup2Cohorts,
			clusterQueues:      setup2CQs,
			localQueues:        setup2LQs,
			workloads: []kueue.Workload{
				*baseALow.Clone().ReserveQuotaAt(aLowAdmission, now).AdmittedAt(true, now).Obj(),
				*baseAHigh.Clone().Obj(),
				*baseB1.Clone().Request(corev1.ResourceMemory, "1Gi").Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-low": *aLowAdmission.DeepCopy(),
			},
			wantMaxPreemptions: 0,
		},
		"within-CQ priority + fair sharing with pod quota: waiting peer still prevents loop when pods is the limiting resource": {
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "100").
						Resource(corev1.ResourcePods, "10").Obj()).
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("a").
					Cohort("root").
					FairWeight(resource.MustParse("1")).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").
						Resource(corev1.ResourcePods, "0").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("b").
					Cohort("root").
					FairWeight(resource.MustParse("1")).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").
						Resource(corev1.ResourcePods, "0").Obj()).
					Obj(),
			},
			localQueues: setup2LQs,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-low-pods", "default").
					UID("uid-a-low-pods").
					JobUID("job-a-low-pods").
					Queue("lq-a").
					Priority(0).
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Count(6).
							Assignment(corev1.ResourceCPU, "default", "6").
							Assignment(corev1.ResourcePods, "default", "6").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("a-high-pods", "default").
					UID("uid-a-high-pods").
					JobUID("job-a-high-pods").
					Queue("lq-a").
					Priority(1).
					Creation(now.Add(time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 8).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1-pods", "default").
					UID("uid-b1-pods").
					JobUID("job-b1-pods").
					Queue("lq-b").
					Priority(0).
					Creation(now.Add(2 * time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 7).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-low-pods": *utiltestingapi.MakeAdmission("a").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Count(6).
						Assignment(corev1.ResourceCPU, "default", "6").
						Assignment(corev1.ResourcePods, "default", "6").Obj()).
					Obj(),
			},
			wantMaxPreemptions: 0,
		},
		"multi-queue victims across subtrees: peer evicting high and other blocks high from preempting low": {
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "20").Obj()).
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("a").
					Cohort("root").
					FairWeight(resource.MustParse("1")).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("b").
					Cohort("root").
					FairWeight(resource.MustParse("2")).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("c").
					Cohort("root").
					FairWeight(resource.MustParse("1")).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			localQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq-a", "default").ClusterQueue("a").Obj(),
				*utiltestingapi.MakeLocalQueue("lq-b", "default").ClusterQueue("b").Obj(),
				*utiltestingapi.MakeLocalQueue("lq-c", "default").ClusterQueue("c").Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low", "default").
					UID("uid-low").
					JobUID("job-low").
					Queue("lq-a").
					Priority(0).
					Creation(now).
					Request(corev1.ResourceCPU, "6").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "6").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("other", "default").
					UID("uid-other").
					JobUID("job-other").
					Queue("lq-c").
					Priority(0).
					Creation(now).
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("c").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "10").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("high", "default").
					UID("uid-high").
					JobUID("job-high").
					Queue("lq-a").
					Priority(1).
					Creation(now.Add(time.Second)).
					Request(corev1.ResourceCPU, "10").
					Obj(),
				*utiltestingapi.MakeWorkload("peer", "default").
					UID("uid-peer").
					JobUID("job-peer").
					Queue("lq-b").
					Priority(0).
					Creation(now.Add(2*time.Second)).
					Request(corev1.ResourceCPU, "15").
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/low": *utiltestingapi.MakeAdmission("a").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "6").Obj()).Obj(),
				"default/other": *utiltestingapi.MakeAdmission("c").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "10").Obj()).Obj(),
			},
			wantMaxPreemptions: 0,
		},
		"partial admission waiting peer: reduced pod count counter-preemption prevents loop": {
			cohorts:       setup2Cohorts,
			clusterQueues: setup2CQs,
			localQueues:   setup2LQs,
			workloads: []kueue.Workload{
				*baseALow.Clone().ReserveQuotaAt(aLowAdmission, now).AdmittedAt(true, now).Obj(),
				*baseAHigh.Clone().Obj(),
				*utiltestingapi.MakeWorkload("b-partial", "default").
					UID("uid-b-partial").
					JobUID("job-b-partial").
					Queue("lq-b").
					Priority(0).
					Creation(now.Add(2 * time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 12).
						SetMinimumCount(7).
						Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-low": *aLowAdmission.DeepCopy(),
			},
			wantMaxPreemptions: 0,
		},
		"equal dominant shares on non-dominant resource: deterministic tie-breaker prevents reciprocal preemption": {
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").
						Resource(corev1.ResourceMemory, "10Gi").
						Resource(corev1.ResourceEphemeralStorage, "10Gi").Obj()).
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("a").
					Cohort("root").
					FairWeight(resource.MustParse("1")).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").
						Resource(corev1.ResourceMemory, "0").
						Resource(corev1.ResourceEphemeralStorage, "0").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("b").
					Cohort("root").
					FairWeight(resource.MustParse("1")).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").
						Resource(corev1.ResourceMemory, "0").
						Resource(corev1.ResourceEphemeralStorage, "0").Obj()).
					Obj(),
			},
			localQueues: setup2LQs,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-dom", "default").
					UID("uid-a-dom").
					JobUID("job-a-dom").
					Queue("lq-a").
					Priority(10).
					Creation(now).
					Request(corev1.ResourceCPU, "8").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "8").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("b-dom", "default").
					UID("uid-b-dom").
					JobUID("job-b-dom").
					Queue("lq-b").
					Priority(10).
					Creation(now).
					Request(corev1.ResourceMemory, "8Gi").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("b").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceMemory, "default", "8Gi").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("b-storage", "default").
					UID("uid-b-storage").
					JobUID("job-b-storage").
					Queue("lq-b").
					Priority(0).
					Creation(now.Add(2*time.Second)).
					Request(corev1.ResourceEphemeralStorage, "6Gi").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("b").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceEphemeralStorage, "default", "6Gi").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("a-storage", "default").
					UID("uid-a-storage").
					JobUID("job-a-storage").
					Queue("lq-a").
					Priority(0).
					Creation(now.Add(time.Second)).
					Request(corev1.ResourceEphemeralStorage, "6Gi").
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-dom": *utiltestingapi.MakeAdmission("a").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "8").Obj()).Obj(),
				"default/b-dom": *utiltestingapi.MakeAdmission("b").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceMemory, "default", "8Gi").Obj()).Obj(),
				"default/a-storage": *utiltestingapi.MakeAdmission("a").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceEphemeralStorage, "default", "6Gi").Obj()).Obj(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 1,
		},
		"partial admission two-workload cycle: peer (12 pods, min 7) preempting high (8) converges to peer (7)": {
			cohorts:       setup2Cohorts,
			clusterQueues: setup2CQs,
			localQueues:   setup2LQs,
			workloads: []kueue.Workload{
				*baseAHigh.Clone().ReserveQuotaAt(aHighAdmission, now).AdmittedAt(true, now).Obj(),
				*utiltestingapi.MakeWorkload("b-partial", "default").
					UID("uid-b-partial").
					JobUID("job-b-partial").
					Queue("lq-b").
					Priority(0).
					Creation(now.Add(time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 12).
						SetMinimumCount(7).
						Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/b-partial": *utiltestingapi.MakeAdmission("b").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Count(7).
						Assignment(corev1.ResourceCPU, "default", "7").Obj()).
					Obj(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 1,
		},
		"partial admission with high admitted first: converges to a-low without looping": {
			cohorts:       setup2Cohorts,
			clusterQueues: setup2CQs,
			localQueues:   setup2LQs,
			workloads: []kueue.Workload{
				*baseAHigh.Clone().ReserveQuotaAt(aHighAdmission, now).AdmittedAt(true, now).Obj(),
				*baseALow.Clone().Obj(),
				*utiltestingapi.MakeWorkload("b-partial", "default").
					UID("uid-b-partial").
					JobUID("job-b-partial").
					Queue("lq-b").
					Priority(0).
					Creation(now.Add(2 * time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 12).
						SetMinimumCount(7).
						Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-low": *aLowAdmission.DeepCopy(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 2,
		},
		"equal dominant shares with PrioritySortingWithinCohort disabled: within-CQ priority does not cycle against FIFO": {
			featureGates: map[featuregate.Feature]bool{
				features.PrioritySortingWithinCohort: false,
			},
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "10").
						Resource(corev1.ResourceMemory, "10Gi").
						Resource(corev1.ResourceEphemeralStorage, "10Gi").Obj()).
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("a").
					Cohort("root").
					FairWeight(resource.MustParse("1")).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").
						Resource(corev1.ResourceMemory, "0").
						Resource(corev1.ResourceEphemeralStorage, "0").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("b").
					Cohort("root").
					FairWeight(resource.MustParse("1")).
					Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").
						Resource(corev1.ResourceMemory, "0").
						Resource(corev1.ResourceEphemeralStorage, "0").Obj()).
					Obj(),
			},
			localQueues: setup2LQs,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-dom", "default").
					UID("uid-a-dom").
					JobUID("job-a-dom").
					Queue("lq-a").
					Priority(10).
					Creation(now).
					Request(corev1.ResourceCPU, "8").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "default", "8").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("b-dom", "default").
					UID("uid-b-dom").
					JobUID("job-b-dom").
					Queue("lq-b").
					Priority(10).
					Creation(now).
					Request(corev1.ResourceMemory, "8Gi").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("b").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceMemory, "default", "8Gi").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("low", "default").
					UID("uid-low").
					JobUID("job-low").
					Queue("lq-a").
					Priority(0).
					Creation(now.Add(time.Second)).
					Request(corev1.ResourceEphemeralStorage, "6Gi").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceEphemeralStorage, "default", "6Gi").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("peer", "default").
					UID("uid-peer").
					JobUID("job-peer").
					Queue("lq-b").
					Priority(0).
					Creation(now.Add(2*time.Second)).
					Request(corev1.ResourceEphemeralStorage, "6Gi").
					Obj(),
				*utiltestingapi.MakeWorkload("top", "default").
					UID("uid-top").
					JobUID("job-top").
					Queue("lq-a").
					Priority(1).
					Creation(now.Add(3*time.Second)).
					Request(corev1.ResourceEphemeralStorage, "6Gi").
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/a-dom": *utiltestingapi.MakeAdmission("a").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "default", "8").Obj()).Obj(),
				"default/b-dom": *utiltestingapi.MakeAdmission("b").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceMemory, "default", "8Gi").Obj()).Obj(),
				"default/low": *utiltestingapi.MakeAdmission("a").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceEphemeralStorage, "default", "6Gi").Obj()).Obj(),
			},
			wantMaxPreemptions: 0,
		},
		"both workloads support partial admission (8-12 vs 7-12): converges to peer (7)": {
			cohorts:       setup2Cohorts,
			clusterQueues: setup2CQs,
			localQueues:   setup2LQs,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-high-partial", "default").
					UID("uid-a-high-partial").
					JobUID("job-a-high-partial").
					Queue("lq-a").
					Priority(1).
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 12).
						SetMinimumCount(8).
						Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Count(8).
							Assignment(corev1.ResourceCPU, "default", "8").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("b-peer-partial", "default").
					UID("uid-b-peer-partial").
					JobUID("job-b-peer-partial").
					Queue("lq-b").
					Priority(0).
					Creation(now.Add(time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 12).
						SetMinimumCount(7).
						Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/b-peer-partial": *utiltestingapi.MakeAdmission("b").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Count(7).
						Assignment(corev1.ResourceCPU, "default", "7").Obj()).
					Obj(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 1,
		},
		"both workloads support partial admission (8-10 vs 7-10): converges to peer (7)": {
			cohorts:       setup2Cohorts,
			clusterQueues: setup2CQs,
			localQueues:   setup2LQs,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-high-partial", "default").
					UID("uid-a-high-partial").
					JobUID("job-a-high-partial").
					Queue("lq-a").
					Priority(1).
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 10).
						SetMinimumCount(8).
						Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Count(8).
							Assignment(corev1.ResourceCPU, "default", "8").Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("b-peer-partial", "default").
					UID("uid-b-peer-partial").
					JobUID("job-b-peer-partial").
					Queue("lq-b").
					Priority(0).
					Creation(now.Add(time.Second)).
					PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 10).
						SetMinimumCount(7).
						Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/b-peer-partial": *utiltestingapi.MakeAdmission("b").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Count(7).
						Assignment(corev1.ResourceCPU, "default", "7").Obj()).
					Obj(),
			},
			wantMinPreemptions: 1,
			wantMaxPreemptions: 1,
		},
		"FairSharingVerifyFinalTargets disabled: starting from w1, legacy cycle continues across all rounds": {
			featureGates: map[featuregate.Feature]bool{
				features.FairSharingVerifyFinalTargets: false,
			},
			cohorts:       setup1Cohorts,
			clusterQueues: setup1CQs,
			localQueues:   setup1LQs,
			workloads: []kueue.Workload{
				*baseW1.Clone().ReserveQuotaAt(w1Admission, now).AdmittedAt(true, now).Obj(),
				*baseW2.Clone().Obj(),
				*baseWY.Clone().Obj(),
			},
			wantMinPreemptions: 12,
			wantMaxPreemptions: 12,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if len(tc.featureGates) > 0 {
				features.SetFeatureGatesDuringTest(t, tc.featureGates)
			}
			ctx, log := utiltesting.ContextWithLog(t)
			fakeClock := testingclock.NewFakeClock(now)

			wls := make([]kueue.Workload, len(tc.workloads))
			for i := range tc.workloads {
				wls[i] = *tc.workloads[i].DeepCopy()
			}
			lqs := make([]kueue.LocalQueue, len(tc.localQueues))
			copy(lqs, tc.localQueues)

			nsObjs := make([]client.Object, 0, len(tc.namespaces)+1)
			if len(tc.namespaces) == 0 {
				nsObjs = append(nsObjs, utiltesting.MakeNamespaceWrapper("default").Obj())
			} else {
				for i := range tc.namespaces {
					nsObjs = append(nsObjs, tc.namespaces[i].DeepCopy())
				}
			}
			cl := newSchedulerClientBuilder().
				WithLists(&kueue.WorkloadList{Items: wls}, &kueue.LocalQueueList{Items: lqs}).
				WithObjects(nsObjs...).
				WithStatusSubresource(&kueue.Workload{}).
				Build()

			expectations := preemptexpectations.New()
			recorder := &utiltesting.EventRecorder{}
			cqCache := schdcache.New(cl)
			qManager, requeuer := qcache.NewManagerForUnitTestsWithRequeuer(cl, cqCache, qcache.WithPreemptionExpectations(expectations))
			cqCache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())

			for i := range lqs {
				if err := qManager.AddLocalQueue(ctx, &lqs[i]); err != nil {
					t.Fatalf("AddLocalQueue: %v", err)
				}
			}
			for i := range tc.clusterQueues {
				cq := tc.clusterQueues[i].DeepCopy()
				if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("cqCache.AddClusterQueue: %v", err)
				}
				if err := qManager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("qManager.AddClusterQueue: %v", err)
				}
				if err := cl.Create(ctx, cq); err != nil {
					t.Fatalf("cl.Create ClusterQueue: %v", err)
				}
			}
			for i := range tc.cohorts {
				cohort := tc.cohorts[i].DeepCopy()
				if err := cqCache.AddOrUpdateCohort(cohort); err != nil {
					t.Fatalf("AddOrUpdateCohort: %v", err)
				}
				qManager.AddOrUpdateCohort(ctx, cohort)
			}

			schedulerOpts := []Option{
				WithFairSharing(&config.FairSharing{
					PreemptionStrategies: []config.PreemptionStrategy{
						config.LessThanOrEqualToFinalShare,
						config.LessThanInitialShare,
					},
				}),
				WithClock(t, fakeClock),
				WithPreemptionExpectations(expectations),
			}
			if tc.quotaCheckStrategy != "" {
				schedulerOpts = append(schedulerOpts, WithQuotaCheckStrategy(tc.quotaCheckStrategy))
			}
			scheduler := New(
				qManager,
				cqCache,
				cl,
				recorder,
				schedulerOpts...,
			)
			var wg sync.WaitGroup
			scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
				func() { wg.Add(1) },
				func() { wg.Done() },
			))

			schedCtx, cancel := context.WithTimeout(ctx, queueingTimeout)
			defer cancel()
			go qManager.CleanUpOnContext(schedCtx)

			syncedAdmitted := make(map[workload.Reference]bool)
			for i := range wls {
				if workload.HasQuotaReservation(&wls[i]) {
					syncedAdmitted[workload.Key(&wls[i])] = true
				}
			}

			const maxRounds = 12
			preemptions := 0
			for range maxRounds {
				evictedAny := false
				for range 10 {
					if !qManager.HasReadyHeadsForTest() {
						break
					}
					scheduler.scheduleIfReady(schedCtx)
					wg.Wait()

					wlList := &kueue.WorkloadList{}
					if err := cl.List(ctx, wlList); err != nil {
						t.Fatalf("List workloads: %v", err)
					}
					for i := range wlList.Items {
						wl := &wlList.Items[i]
						if !apimeta.IsStatusConditionTrue(wl.Status.Conditions, kueue.WorkloadEvicted) {
							continue
						}
						evictedAny = true
						preemptions++
						delete(syncedAdmitted, workload.Key(wl))
						expectations.ObservedUID(log, client.ObjectKeyFromObject(wl), wl.UID)
						wl.Status.Admission = nil
						apimeta.RemoveStatusCondition(&wl.Status.Conditions, kueue.WorkloadEvicted)
						apimeta.RemoveStatusCondition(&wl.Status.Conditions, kueue.WorkloadPreempted)
						apimeta.RemoveStatusCondition(&wl.Status.Conditions, kueue.WorkloadQuotaReserved)
						apimeta.RemoveStatusCondition(&wl.Status.Conditions, kueue.WorkloadAdmitted)
						if err := cl.Status().Update(ctx, wl); err != nil {
							t.Fatalf("Update evicted workload status: %v", err)
						}
						qManager.QueueAssociatedInadmissibleWorkloadsAfter(ctx, workload.Key(wl), func() {
							_ = cqCache.DeleteWorkload(log, workload.Key(wl))
						})
						if err := qManager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
							t.Fatalf("qManager.AddOrUpdateWorkload: %v", err)
						}
						requeuer.ProcessRequeues(ctx)
					}
					if evictedAny {
						break
					}
				}
				if !evictedAny {
					break
				}
				scheduler.scheduleIfReady(schedCtx)
				wg.Wait()
				admittedList := &kueue.WorkloadList{}
				if err := cl.List(ctx, admittedList); err != nil {
					t.Fatalf("List workloads after admission: %v", err)
				}
				for i := range admittedList.Items {
					w := &admittedList.Items[i]
					wKey := workload.Key(w)
					if workload.HasQuotaReservation(w) && !syncedAdmitted[wKey] {
						syncedAdmitted[wKey] = true
						if !workload.IsAdmitted(w) {
							apimeta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{
								Type:   kueue.WorkloadAdmitted,
								Status: metav1.ConditionTrue,
								Reason: "Admitted",
							})
							if err := cl.Status().Update(ctx, w); err != nil {
								t.Fatalf("Update admitted workload status: %v", err)
							}
						}
						qManager.QueueAssociatedInadmissibleWorkloadsAfter(ctx, wKey, func() {
							_ = cqCache.AddOrUpdateWorkload(ctx, log, w)
						})
						qManager.DeleteWorkload(log, wKey)
						requeuer.ProcessRequeues(ctx)
					}
				}
			}

			if preemptions < tc.wantMinPreemptions || preemptions > tc.wantMaxPreemptions {
				t.Errorf("got %d preemptions, want in [%d, %d]", preemptions, tc.wantMinPreemptions, tc.wantMaxPreemptions)
			}

			if tc.wantAssignments != nil {
				snapshot, err := cqCache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("Snapshot: %v", err)
				}
				gotAssignments := make(map[workload.Reference]kueue.Admission)
				for _, c := range snapshot.ClusterQueues() {
					for key, w := range c.Workloads {
						if w.Obj.Status.Admission != nil {
							gotAssignments[key] = *w.Obj.Status.Admission
						}
					}
				}
				if diff := cmp.Diff(tc.wantAssignments, gotAssignments, cmpEquateEmpty); diff != "" {
					t.Errorf("unexpected final admitted assignments (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

func TestComputeAssignmentPlanWorkloadSliceMustGrow(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	cases := map[string]struct {
		cohortCPU    string
		replPods     int
		replPriority int32
		peerPriority int32
		peerReclaim  kueue.PreemptionPolicy
		wantCanFit   bool
		wantCount    int32
	}{
		"no capacity above predecessor baseline: replacement cannot fit without growing": {
			cohortCPU:   "6",
			replPods:    12,
			peerReclaim: kueue.PreemptionPolicyAny,
			wantCanFit:  false,
		},
		"capacity above predecessor baseline with competing peer: replacement grows above 6 pods": {
			cohortCPU:   "10",
			replPods:    12,
			peerReclaim: kueue.PreemptionPolicyAny,
			wantCanFit:  true,
			wantCount:   7,
		},
		"binary-search skipped growing count (totalDelta=5, capacity=7): plain fallback finds 7 pods": {
			cohortCPU:   "7",
			replPods:    11,
			peerReclaim: kueue.PreemptionPolicyAny,
			wantCanFit:  true,
			wantCount:   7,
		},
		"higher-priority replacement excludes predecessor from simulated victims: gets full 10 pods": {
			cohortCPU:    "10",
			replPods:     10,
			replPriority: 10,
			peerPriority: 5,
			peerReclaim:  kueue.PreemptionPolicyLowerPriority,
			wantCanFit:   true,
			wantCount:    10,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlices: true,
			})
			ctx, log := utiltesting.ContextWithLog(t)
			fakeClock := testingclock.NewFakeClock(now)

			rf := *utiltestingapi.MakeResourceFlavor("default").Obj()
			cohort := *utiltestingapi.MakeCohort("root").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, tc.cohortCPU).Obj()).
				Obj()
			cqA := *utiltestingapi.MakeClusterQueue("a").
				Cohort("root").
				FairWeight(resource.MustParse("1")).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "0").Obj()).
				Obj()
			cqB := *utiltestingapi.MakeClusterQueue("b").
				Cohort("root").
				FairWeight(resource.MustParse("1")).
				Preemption(kueue.ClusterQueuePreemption{
					ReclaimWithinCohort: tc.peerReclaim,
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
					Resource(corev1.ResourceCPU, "0").Obj()).
				Obj()
			lqA := *utiltestingapi.MakeLocalQueue("lq-a", "default").ClusterQueue("a").Obj()
			lqB := *utiltestingapi.MakeLocalQueue("lq-b", "default").ClusterQueue("b").Obj()

			oldSlice := *utiltestingapi.MakeWorkload("old-slice", "default").
				UID("uid-old-slice").
				JobUID("elastic-job").
				Queue("lq-a").
				Priority(0).
				Creation(now).
				Annotation(constants.ElasticJobAnnotation, "true").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 6).
					SetMinimumCount(1).
					Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Count(6).
						Assignment(corev1.ResourceCPU, "default", "6").Obj()).
					Obj(), now).
				AdmittedAt(true, now).
				Obj()
			replSlice := *utiltestingapi.MakeWorkload("repl-slice", "default").
				UID("uid-repl-slice").
				JobUID("elastic-job").
				Queue("lq-a").
				Priority(tc.replPriority).
				Creation(now.Add(time.Second)).
				Annotation(constants.ElasticJobAnnotation, "true").
				Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old-slice").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, tc.replPods).
					SetMinimumCount(1).
					Request(corev1.ResourceCPU, "1").Obj()).
				Obj()
			peer := *utiltestingapi.MakeWorkload("b-peer", "default").
				UID("uid-b-peer").
				JobUID("job-b-peer").
				Queue("lq-b").
				Priority(tc.peerPriority).
				Creation(now.Add(2*time.Second)).
				Request(corev1.ResourceCPU, "5").
				Obj()

			cl := utiltesting.NewClientBuilder().
				WithObjects(
					utiltesting.MakeNamespace("default"),
					&rf, &cohort, &cqA, &cqB, &lqA, &lqB,
					&oldSlice, &replSlice, &peer,
				).
				WithStatusSubresource(&oldSlice, &replSlice, &peer).
				Build()

			fsConfig := &config.FairSharing{
				PreemptionStrategies: []config.PreemptionStrategy{
					config.LessThanOrEqualToFinalShare,
					config.LessThanInitialShare,
				},
			}
			expectations := preemptexpectations.New()
			cqCache := schdcache.New(cl, schdcache.WithFairSharing(true))
			qManager, _ := qcache.NewManagerForUnitTestsWithRequeuer(cl, cqCache, qcache.WithPreemptionExpectations(expectations))
			cqCache.AddOrUpdateResourceFlavor(log, &rf)
			if err := cqCache.AddOrUpdateCohort(&cohort); err != nil {
				t.Fatalf("AddOrUpdateCohort root: %v", err)
			}
			if err := cqCache.AddClusterQueue(ctx, &cqA); err != nil {
				t.Fatalf("AddClusterQueue a: %v", err)
			}
			if err := qManager.AddClusterQueue(ctx, &cqA); err != nil {
				t.Fatalf("qManager.AddClusterQueue a: %v", err)
			}
			if err := cqCache.AddClusterQueue(ctx, &cqB); err != nil {
				t.Fatalf("AddClusterQueue b: %v", err)
			}
			if err := qManager.AddClusterQueue(ctx, &cqB); err != nil {
				t.Fatalf("qManager.AddClusterQueue b: %v", err)
			}
			if err := qManager.AddLocalQueue(ctx, &lqA); err != nil {
				t.Fatalf("AddLocalQueue lq-a: %v", err)
			}
			if err := qManager.AddLocalQueue(ctx, &lqB); err != nil {
				t.Fatalf("AddLocalQueue lq-b: %v", err)
			}
			if !cqCache.AddOrUpdateWorkload(ctx, log, &oldSlice) {
				t.Fatalf("AddOrUpdateWorkload old-slice failed")
			}
			if err := qManager.AddOrUpdateWorkload(ctx, log, &replSlice); err != nil {
				t.Fatalf("AddOrUpdateWorkload repl-slice: %v", err)
			}
			if err := qManager.AddOrUpdateWorkload(ctx, log, &peer); err != nil {
				t.Fatalf("AddOrUpdateWorkload b-peer: %v", err)
			}

			s := New(qManager, cqCache, cl, &utiltesting.EventRecorder{},
				WithFairSharing(fsConfig),
				WithClock(t, fakeClock),
				WithPreemptionExpectations(preemptexpectations.New()),
			)
			snap, err := cqCache.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}

			replInfo := workload.NewInfo(log, &replSlice)
			replInfo.ClusterQueue = "a"
			plan, err := s.computeAssignmentPlan(ctx, log, replInfo, snap)
			if err != nil {
				t.Fatalf("computeAssignmentPlan: %v", err)
			}
			if plan.CanFit() != tc.wantCanFit {
				t.Fatalf("plan.CanFit() = %v, want %v", plan.CanFit(), tc.wantCanFit)
			}
			if tc.wantCanFit {
				if len(plan.Assignment.PodSets) != 1 {
					t.Fatalf("got %d PodSet assignments, want 1", len(plan.Assignment.PodSets))
				}
				if got := plan.Assignment.PodSets[0].Count; got != tc.wantCount {
					t.Errorf("granted count = %d, want %d", got, tc.wantCount)
				}
			}
		})
	}
}
