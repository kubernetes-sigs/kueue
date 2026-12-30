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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestScheduleForRootCohortFairSharing(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	queueA := utiltestingapi.MakeClusterQueue("a").Cohort("root").QueueingStrategy(kueue.StrictFIFO)
	queueB := utiltestingapi.MakeClusterQueue("b").Cohort("root").QueueingStrategy(kueue.StrictFIFO)
	// Both ordering candidates borrow from the root's shared quota. Only one fits;
	// fairness favors the newer candidate in the queue with less existing usage.
	running := utiltestingapi.MakeWorkload("running", "default").Queue("a").Request(corev1.ResourceCPU, "1").SimpleReserveQuota("a", "default", now)
	older := utiltestingapi.MakeWorkload("older", "default").Queue("a").Priority(0).Creation(now.Add(-time.Minute)).Request(corev1.ResourceCPU, "2")
	newer := utiltestingapi.MakeWorkload("newer", "default").Queue("b").Priority(0).Creation(now).Request(corev1.ResourceCPU, "2")
	admissionA := utiltestingapi.MakeAdmission("a").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "2").Obj()).Obj()
	admissionB := utiltestingapi.MakeAdmission("b").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "2").Obj()).Obj()
	runningAdmission := utiltestingapi.MakeAdmission("a").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "1").Obj()).Obj()
	noReservation := metav1.Condition{
		Type:               kueue.WorkloadAdmitted,
		Status:             metav1.ConditionFalse,
		Reason:             kueue.WorkloadAdmittedReasonNoReservation,
		Message:            "The workload has no reservation",
		LastTransitionTime: metav1.NewTime(now),
	}
	waitingTwoCPU := metav1.Condition{
		Type:               kueue.WorkloadQuotaReserved,
		Status:             metav1.ConditionFalse,
		Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		Message:            "Workload no longer fits after processing another workload",
		LastTransitionTime: metav1.NewTime(now),
	}
	twoCPURequest := kueue.PodSetRequest{Name: kueue.DefaultPodSetName, Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}}

	// A holds three CPUs on one CPU of nominal quota; B has two nominal CPUs.
	// Fair Sharing permits B to preempt the larger borrower while itself borrowing.
	// Classical preemption cannot do so without a BorrowWithinCohort policy.
	victim := utiltestingapi.MakeWorkload("victim", "default").UID("victim-uid").Queue("a").Priority(0).Request(corev1.ResourceCPU, "3").SimpleReserveQuota("a", "default", now)
	preemptor := utiltestingapi.MakeWorkload("preemptor", "default").UID("preemptor-uid").JobUID("job-uid").Queue("b").Priority(10).Request(corev1.ResourceCPU, "3")
	victimAdmission := utiltestingapi.MakeAdmission("a").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "default", "3").Obj()).Obj()
	threeCPURequest := kueue.PodSetRequest{Name: kueue.DefaultPodSetName, Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")}}
	waitingThreeCPU := metav1.Condition{
		Type:               kueue.WorkloadQuotaReserved,
		Status:             metav1.ConditionFalse,
		Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor default, 3 more needed",
		LastTransitionTime: metav1.NewTime(now),
	}
	waitingVictim := metav1.Condition{
		Type:               kueue.WorkloadQuotaReserved,
		Status:             metav1.ConditionFalse,
		Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
		Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor default, 3 more needed. Pending the preemption of 1 workload(s)",
		LastTransitionTime: metav1.NewTime(now),
	}
	evicted := metav1.Condition{
		Type:               kueue.WorkloadEvicted,
		Status:             metav1.ConditionTrue,
		Reason:             "Preempted",
		Message:            "Preempted to accommodate a workload (UID: preemptor-uid, JobUID: job-uid) due to Fair Sharing within the cohort; preemptor path: /root/b; preemptee path: /root/a",
		LastTransitionTime: metav1.NewTime(now),
	}
	preempted := metav1.Condition{
		Type:               kueue.WorkloadPreempted,
		Status:             metav1.ConditionTrue,
		Reason:             kueue.InCohortFairSharingReason,
		Message:            "Preempted to accommodate a workload (UID: preemptor-uid, JobUID: job-uid) due to Fair Sharing within the cohort; preemptor path: /root/b; preemptee path: /root/a",
		LastTransitionTime: metav1.NewTime(now),
	}
	classicalEvicted := metav1.Condition{
		Type:               kueue.WorkloadEvicted,
		Status:             metav1.ConditionTrue,
		Reason:             "Preempted",
		Message:            "Preempted to accommodate a workload (UID: preemptor-uid, JobUID: job-uid) due to reclamation within the cohort; preemptor path: /root/b; preemptee path: /root/a",
		LastTransitionTime: metav1.NewTime(now),
	}
	classicalPreempted := metav1.Condition{
		Type:               kueue.WorkloadPreempted,
		Status:             metav1.ConditionTrue,
		Reason:             kueue.InCohortReclamationReason,
		Message:            "Preempted to accommodate a workload (UID: preemptor-uid, JobUID: job-uid) due to reclamation within the cohort; preemptor path: /root/b; preemptee path: /root/a",
		LastTransitionTime: metav1.NewTime(now),
	}
	waitingClassicalVictim := metav1.Condition{
		Type:               kueue.WorkloadQuotaReserved,
		Status:             metav1.ConditionFalse,
		Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
		Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor default, 2 more needed. Pending the preemption of 1 workload(s)",
		LastTransitionTime: metav1.NewTime(now),
	}
	cases := map[string]scheduleTestCase{
		"local opt in uses fair ordering with global disabled": {
			featureGates:      map[featuregate.Feature]bool{features.RootCohortFairSharing: true},
			enableFairSharing: false,
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").FairSharingEnabled(true).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj()).Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*queueA.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyNever, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				*queueB.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyNever, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			workloads: []kueue.Workload{*running.Clone().Obj(), *older.Clone().Obj(), *newer.Clone().Obj()},
			wantWorkloads: []kueue.Workload{
				*running.Clone().Obj(),
				*newer.Clone().ReserveQuotaAt(admissionB, now).
					Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue, Reason: "QuotaReserved", Message: "Quota reserved in ClusterQueue b", LastTransitionTime: metav1.NewTime(now)}).
					Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue, Reason: "Admitted", Message: "The workload is admitted", LastTransitionTime: metav1.NewTime(now)}).Obj(),
				*older.Clone().Conditions(waitingTwoCPU, noReservation).ResourceRequests(twoCPURequest).Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{"default/running": *runningAdmission, "default/newer": *admissionB},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"a": {"default/older"}},
		},
		"local opt out uses FIFO ordering with global enabled": {
			featureGates:      map[featuregate.Feature]bool{features.RootCohortFairSharing: true},
			enableFairSharing: true,
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").FairSharingEnabled(false).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj()).Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*queueA.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyNever, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				*queueB.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyNever, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			workloads: []kueue.Workload{*running.Clone().Obj(), *older.Clone().Obj(), *newer.Clone().Obj()},
			wantWorkloads: []kueue.Workload{
				*running.Clone().Obj(),
				*older.Clone().ReserveQuotaAt(admissionA, now).
					Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue, Reason: "QuotaReserved", Message: "Quota reserved in ClusterQueue a", LastTransitionTime: metav1.NewTime(now)}).
					Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue, Reason: "Admitted", Message: "The workload is admitted", LastTransitionTime: metav1.NewTime(now)}).Obj(),
				*newer.Clone().Conditions(waitingTwoCPU, noReservation).ResourceRequests(twoCPURequest).Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{"default/running": *runningAdmission, "default/older": *admissionA},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"b": {"default/newer"}},
		},
		"gate off ignores local opt in and retains FIFO ordering": {
			featureGates:      map[featuregate.Feature]bool{features.RootCohortFairSharing: false},
			enableFairSharing: false,
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").FairSharingEnabled(true).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj()).Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*queueA.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyNever, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				*queueB.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyNever, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			workloads: []kueue.Workload{*running.Clone().Obj(), *older.Clone().Obj(), *newer.Clone().Obj()},
			wantWorkloads: []kueue.Workload{
				*running.Clone().Obj(),
				*older.Clone().ReserveQuotaAt(admissionA, now).
					Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue, Reason: "QuotaReserved", Message: "Quota reserved in ClusterQueue a", LastTransitionTime: metav1.NewTime(now)}).
					Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue, Reason: "Admitted", Message: "The workload is admitted", LastTransitionTime: metav1.NewTime(now)}).Obj(),
				*newer.Clone().Conditions(waitingTwoCPU, noReservation).ResourceRequests(twoCPURequest).Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{"default/running": *runningAdmission, "default/older": *admissionA},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"b": {"default/newer"}},
		},
		"gate off ignores local opt out and retains fair ordering": {
			featureGates:      map[featuregate.Feature]bool{features.RootCohortFairSharing: false},
			enableFairSharing: true,
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("root").FairSharingEnabled(false).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "3").Obj()).Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*queueA.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyNever, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
				*queueB.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyNever, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).Obj(),
			},
			workloads: []kueue.Workload{*running.Clone().Obj(), *older.Clone().Obj(), *newer.Clone().Obj()},
			wantWorkloads: []kueue.Workload{
				*running.Clone().Obj(),
				*newer.Clone().ReserveQuotaAt(admissionB, now).
					Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionTrue, Reason: "QuotaReserved", Message: "Quota reserved in ClusterQueue b", LastTransitionTime: metav1.NewTime(now)}).
					Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionTrue, Reason: "Admitted", Message: "The workload is admitted", LastTransitionTime: metav1.NewTime(now)}).Obj(),
				*older.Clone().Conditions(waitingTwoCPU, noReservation).ResourceRequests(twoCPURequest).Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{"default/running": *runningAdmission, "default/newer": *admissionB},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"a": {"default/older"}},
		},
		"local opt in permits fair preemption while borrowing with global disabled": {
			featureGates:      map[featuregate.Feature]bool{features.RootCohortFairSharing: true},
			enableFairSharing: false,
			cohorts:           []kueue.Cohort{*utiltestingapi.MakeCohort("root").FairSharingEnabled(true).Obj()},
			additionalClusterQueues: []kueue.ClusterQueue{
				*queueA.Clone().ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj()).Obj(),
				*queueB.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).Obj(),
			},
			workloads: []kueue.Workload{*victim.Clone().Obj(), *preemptor.Clone().Obj()},
			wantWorkloads: []kueue.Workload{
				*victim.Clone().Condition(evicted).Condition(preempted).SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).Obj(),
				*preemptor.Clone().Conditions(waitingVictim, noReservation).ResourceRequests(threeCPURequest).Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{"default/victim": *victimAdmission},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"b": {"default/preemptor"}},
		},
		"local opt out uses classical reclamation with global enabled": {
			featureGates:      map[featuregate.Feature]bool{features.RootCohortFairSharing: true},
			enableFairSharing: true,
			cohorts:           []kueue.Cohort{*utiltestingapi.MakeCohort("root").FairSharingEnabled(false).Obj()},
			additionalClusterQueues: []kueue.ClusterQueue{
				*queueA.Clone().ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj()).Obj(),
				*queueB.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).Obj(),
			},
			workloads: []kueue.Workload{*victim.Clone().Obj(), *preemptor.Clone().Request(corev1.ResourceCPU, "2").Obj()},
			wantWorkloads: []kueue.Workload{
				*victim.Clone().Condition(classicalEvicted).Condition(classicalPreempted).SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).Obj(),
				*preemptor.Clone().Request(corev1.ResourceCPU, "2").Conditions(waitingClassicalVictim, noReservation).ResourceRequests(twoCPURequest).Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{"default/victim": *victimAdmission},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"b": {"default/preemptor"}},
		},
		"gate off ignores local opt in and retains classical preemption": {
			featureGates:      map[featuregate.Feature]bool{features.RootCohortFairSharing: false},
			enableFairSharing: false,
			cohorts:           []kueue.Cohort{*utiltestingapi.MakeCohort("root").FairSharingEnabled(true).Obj()},
			additionalClusterQueues: []kueue.ClusterQueue{
				*queueA.Clone().ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj()).Obj(),
				*queueB.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).Obj(),
			},
			workloads: []kueue.Workload{*victim.Clone().Obj(), *preemptor.Clone().Obj()},
			wantWorkloads: []kueue.Workload{
				*victim.Clone().Obj(),
				*preemptor.Clone().Conditions(waitingThreeCPU, noReservation).ResourceRequests(threeCPURequest).Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{"default/victim": *victimAdmission},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"b": {"default/preemptor"}},
		},
		"gate off ignores local opt out and retains fair preemption": {
			featureGates:      map[featuregate.Feature]bool{features.RootCohortFairSharing: false},
			enableFairSharing: true,
			cohorts:           []kueue.Cohort{*utiltestingapi.MakeCohort("root").FairSharingEnabled(false).Obj()},
			additionalClusterQueues: []kueue.ClusterQueue{
				*queueA.Clone().ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj()).Obj(),
				*queueB.Clone().Preemption(kueue.ClusterQueuePreemption{ReclaimWithinCohort: kueue.PreemptionPolicyAny, WithinClusterQueue: kueue.PreemptionPolicyNever}).ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "2").Obj()).Obj(),
			},
			workloads: []kueue.Workload{*victim.Clone().Obj(), *preemptor.Clone().Obj()},
			wantWorkloads: []kueue.Workload{
				*victim.Clone().Condition(evicted).Condition(preempted).SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).Obj(),
				*preemptor.Clone().Conditions(waitingVictim, noReservation).ResourceRequests(threeCPURequest).Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{"default/victim": *victimAdmission},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"b": {"default/preemptor"}},
		},
	}
	runScheduleTestCases(t, scheduleTestConfig{
		resourceFlavors:    []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
		queues:             []kueue.LocalQueue{*utiltestingapi.MakeLocalQueue("a", "default").ClusterQueue("a").Obj(), *utiltestingapi.MakeLocalQueue("b", "default").ClusterQueue("b").Obj()},
		fakeClock:          testingclock.NewFakeClock(now),
		unorderedWorkloads: true,
	}, cases)
}
