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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestScheduleConcurrentAdmission(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)

	resourceFlavors := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("reservation").Obj(),
		utiltestingapi.MakeResourceFlavor("on-demand").Obj(),
		utiltestingapi.MakeResourceFlavor("spot").Obj(),
		utiltestingapi.MakeResourceFlavor("cpu-flavor").Obj(),
	}
	clusterQueues := []kueue.ClusterQueue{
		*utiltestingapi.MakeClusterQueue("concurrent-cq").
			NamespaceSelector(&metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "dep",
					Operator: metav1.LabelSelectorOpIn,
					Values:   []string{"eng"},
				}},
			}).
			ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("on-demand").
					Resource(corev1.ResourceCPU, "10").Obj(),
				*utiltestingapi.MakeFlavorQuotas("spot").
					Resource(corev1.ResourceCPU, "10").Obj(),
			).
			Obj(),
	}
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("concurrent-queue", "eng-alpha").ClusterQueue("concurrent-cq").Obj(),
	}

	// Only cpu-flavor has CPU quota, and it has quota for one head. Only cpu-flavor
	// can take the head, so the explicit Variants share it.
	// A Variant can preempt workloads with a lower priority.
	explicitVariantsCQ := *utiltestingapi.MakeClusterQueue("concurrent-cq-explicit-variants").
		NamespaceSelector(&metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key:      "dep",
				Operator: metav1.LabelSelectorOpIn,
				Values:   []string{"eng"},
			}},
		}).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("cpu-flavor").Resource(corev1.ResourceCPU, "1").Resource("example.com/gpu", "0").Obj(),
			*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "0").Resource("example.com/gpu", "2").Obj(),
			*utiltestingapi.MakeFlavorQuotas("spot").Resource(corev1.ResourceCPU, "0").Resource("example.com/gpu", "2").Obj(),
		).
		ExplicitVariant("on-demand", "on-demand", "cpu-flavor").
		ExplicitVariant("spot", "spot", "cpu-flavor").
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		Obj()
	explicitVariantsLQ := *utiltestingapi.MakeLocalQueue("concurrent-queue-explicit-variants", "eng-alpha").ClusterQueue("concurrent-cq-explicit-variants").Obj()
	explicitVariant := func(name string, uid types.UID, flavors ...kueue.ResourceFlavorReference) *utiltestingapi.WorkloadWrapper {
		return utiltestingapi.MakeWorkload(name, "eng-alpha").
			UID(uid).
			Queue("concurrent-queue-explicit-variants").
			ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
			AllowedFlavors(flavors...)
	}
	headWorkersPodSets := []kueue.PodSet{
		*utiltestingapi.MakePodSet("head", 1).Request(corev1.ResourceCPU, "1").Obj(),
		*utiltestingapi.MakePodSet("workers", 2).Request("example.com/gpu", "1").Obj(),
	}
	headWorkersRequests := []kueue.PodSetRequest{
		{Name: "head", Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
		{Name: "workers", Resources: corev1.ResourceList{"example.com/gpu": resource.MustParse("2")}},
	}
	headWorkersOnSpot := utiltestingapi.MakeAdmission("concurrent-cq-explicit-variants").
		PodSets(
			utiltestingapi.MakePodSetAssignment("head").Assignment(corev1.ResourceCPU, "cpu-flavor", "1").Obj(),
			utiltestingapi.MakePodSetAssignment("workers").Assignment("example.com/gpu", "spot", "2").Count(2).Obj(),
		).
		Obj()
	cpuOnlyOnCPUFlavor := utiltestingapi.MakeAdmission("concurrent-cq-explicit-variants").
		PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "cpu-flavor", "1").Obj()).
		Obj()
	headWorkersSibling := explicitVariant("sibling-less-favorable", "sibling-uid", "spot", "cpu-flavor").
		PodSets(headWorkersPodSets...).
		ReserveQuotaAt(headWorkersOnSpot, now).
		AdmittedAt(true, now)
	headWorkersCandidate := explicitVariant("candidate-more-favorable", "candidate-uid", "on-demand", "cpu-flavor").
		PodSets(headWorkersPodSets...)
	openGateCandidate := headWorkersCandidate.Clone().
		Priority(100).
		PreemptionGates(kueue.PreemptionGate{Name: controllerconstants.ConcurrentAdmissionPreemptionGate}).
		PreemptionGateStates(kueue.PreemptionGateState{Name: controllerconstants.ConcurrentAdmissionPreemptionGate, Position: kueue.PreemptionGatePositionOpen})
	// unrelatedLowPriority is a Variant of another Parent that uses the GPUs of on-demand.
	unrelatedLowPriority := utiltestingapi.MakeWorkload("unrelated-low-priority", "eng-alpha").
		UID("unrelated-uid").
		Queue("concurrent-queue-explicit-variants").
		Priority(0).
		Request("example.com/gpu", "2").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq-explicit-variants").
			PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment("example.com/gpu", "on-demand", "2").Obj()).
			Obj(), now).
		AdmittedAt(true, now).
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "other-parent-workload", "other-parent-uid").
		AllowedFlavors("on-demand", "cpu-flavor")
	noReservationCondition := metav1.Condition{
		Type:               kueue.WorkloadAdmitted,
		Status:             metav1.ConditionFalse,
		Reason:             kueue.WorkloadAdmittedReasonNoReservation,
		Message:            "The workload has no reservation",
		LastTransitionTime: metav1.NewTime(now),
	}

	cases := map[string]scheduleTestCase{
		"concurrent admission: more favorable variant evicts less favorable sibling": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("sibling-less-favorable", "eng-alpha").
					UID("sibling-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("spot").
					Obj(),
				*utiltestingapi.MakeWorkload("candidate-more-favorable", "eng-alpha").
					UID("candidate-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("on-demand").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("candidate-more-favorable", "eng-alpha").
					UID("candidate-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("on-demand").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            ". Pending the migration of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("10"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("sibling-less-favorable", "eng-alpha").
					UID("sibling-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("spot").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "FlavorMigration",
						Message:            "Evicted to accommodate a workload (UID: candidate-uid) due to migration to more favorable resource flavor",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "FlavorMigration", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"concurrent-cq": {"eng-alpha/candidate-more-favorable"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/sibling-less-favorable": *utiltestingapi.MakeAdmission("concurrent-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "10").
						Obj()).
					Obj(),
			},
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
		},
		"concurrent admission: migration is stopped in RetainFirstAdmission mode": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("sibling-less-favorable", "eng-alpha").
					UID("sibling-uid").
					Queue("concurrent-queue-retain-first").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq-retain-first").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("spot").
					Obj(),
				*utiltestingapi.MakeWorkload("candidate-more-favorable", "eng-alpha").
					UID("candidate-uid").
					Queue("concurrent-queue-retain-first").
					Request(corev1.ResourceCPU, "10").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("on-demand").
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("concurrent-queue-retain-first", "eng-alpha").ClusterQueue("concurrent-cq-retain-first").Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("concurrent-cq-retain-first").
					NamespaceSelector(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{{
							Key:      "dep",
							Operator: metav1.LabelSelectorOpIn,
							Values:   []string{"eng"},
						}},
					}).
					ConcurrentAdmissionPolicy(kueue.ConcurrentAdmissionRetainFirstAdmission).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "10").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "10").Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("sibling-less-favorable", "eng-alpha").
					UID("sibling-uid").
					Queue("concurrent-queue-retain-first").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq-retain-first").
																																																																																																																																												PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
																																																																																																																																													Assignment(corev1.ResourceCPU, "spot", "10").
																																																																																																																																													Obj()).
																																																																																																																																												Obj(), now).
					AdmittedAt(true, now).ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").AllowedFlavors("spot").Obj(), *utiltestingapi.MakeWorkload("candidate-more-favorable", "eng-alpha").UID("candidate-uid").Queue("concurrent-queue-retain-first").Request(corev1.ResourceCPU, "10").ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").AllowedFlavors("on-demand").Condition(metav1.Condition{Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: kueue.WorkloadQuotaReservedReasonPendingEvaluation, Message: "Migration is disabled by RetainFirstAdmission mode", LastTransitionTime: metav1.NewTime(now)}).Condition(metav1.Condition{Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse, Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation", LastTransitionTime: metav1.NewTime(now)}).ResourceRequests(kueue.PodSetRequest{Name: "main", Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10")}}).Obj()}, wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{"concurrent-cq-retain-first": {"eng-alpha/candidate-more-favorable"}}, wantAssignments: map[workload.Reference]kueue.Admission{"eng-alpha/sibling-less-favorable": *utiltestingapi.MakeAdmission("concurrent-cq-retain-first").PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Assignment(corev1.ResourceCPU, "spot", "10").
				Obj()).
				Obj(),
			},
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
		},
		"concurrent admission: less favorable sibling already evicted for migration is not evicted again": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("sibling-less-favorable", "eng-alpha").
					UID("sibling-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("spot").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "FlavorMigration",
						Message:            "Evicted to accommodate a workload (UID: candidate-uid) due to migration to more favorable resource flavor",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "FlavorMigration", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("candidate-more-favorable", "eng-alpha").
					UID("candidate-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("on-demand").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("candidate-more-favorable", "eng-alpha").
					UID("candidate-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("on-demand").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            ". Pending the migration of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("10"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("sibling-less-favorable", "eng-alpha").
					UID("sibling-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("spot").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "FlavorMigration",
						Message:            "Evicted to accommodate a workload (UID: candidate-uid) due to migration to more favorable resource flavor",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "FlavorMigration", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"concurrent-cq": {"eng-alpha/candidate-more-favorable"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/sibling-less-favorable": *utiltestingapi.MakeAdmission("concurrent-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "10").
						Obj()).
					Obj(),
			},
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
		},
		"concurrent admission: less favorable variant is skipped when more favorable sibling is admitted": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("sibling-more-favorable", "eng-alpha").
					UID("sibling-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("on-demand").
					Obj(),
				*utiltestingapi.MakeWorkload("candidate-less-favorable", "eng-alpha").
					UID("candidate-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("spot").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("sibling-more-favorable", "eng-alpha").
					UID("sibling-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "on-demand", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("on-demand").
					Obj(),
				*utiltestingapi.MakeWorkload("candidate-less-favorable", "eng-alpha").
					UID("candidate-uid").
					Queue("concurrent-queue").
					Request(corev1.ResourceCPU, "10").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("spot").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonPendingEvaluation,
						Message:            "A more favorable variant is already admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("10"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"concurrent-cq": {"eng-alpha/candidate-less-favorable"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/sibling-more-favorable": *utiltestingapi.MakeAdmission("concurrent-cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "on-demand", "10").
						Obj()).
					Obj(),
			},
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
		},
		"concurrent admission: migration is stopped when target flavor is below LastAcceptableFlavorName": {
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("sibling-less-favorable", "eng-alpha").
					UID("sibling-uid").
					Queue("concurrent-queue-new").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq-with-min-pref").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("spot").
					Obj(),
				*utiltestingapi.MakeWorkload("candidate-more-favorable", "eng-alpha").
					UID("candidate-uid").
					Queue("concurrent-queue-new").
					Request(corev1.ResourceCPU, "10").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("on-demand").
					Obj(),
			},
			additionalLocalQueues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("concurrent-queue-new", "eng-alpha").ClusterQueue("concurrent-cq-with-min-pref").Obj(),
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("concurrent-cq-with-min-pref").
					NamespaceSelector(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{{
							Key:      "dep",
							Operator: metav1.LabelSelectorOpIn,
							Values:   []string{"eng"},
						}},
					}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("reservation").
							Resource(corev1.ResourceCPU, "10").Obj(),
						*utiltestingapi.MakeFlavorQuotas("on-demand").
							Resource(corev1.ResourceCPU, "10").Obj(),
						*utiltestingapi.MakeFlavorQuotas("spot").
							Resource(corev1.ResourceCPU, "10").Obj(),
					).
					LastAcceptableFlavorName("reservation").
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("sibling-less-favorable", "eng-alpha").
					UID("sibling-uid").
					Queue("concurrent-queue-new").
					Request(corev1.ResourceCPU, "10").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("concurrent-cq-with-min-pref").
						PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
							Assignment(corev1.ResourceCPU, "spot", "10").
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("spot").
					Obj(),
				*utiltestingapi.MakeWorkload("candidate-more-favorable", "eng-alpha").
					UID("candidate-uid").
					Queue("concurrent-queue-new").
					Request(corev1.ResourceCPU, "10").
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent-workload", "parent-uid").
					AllowedFlavors("on-demand").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonPendingEvaluation,
						Message:            "Target flavor is below LastAcceptableFlavorName",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("10"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"concurrent-cq-with-min-pref": {"eng-alpha/candidate-more-favorable"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/sibling-less-favorable": *utiltestingapi.MakeAdmission("concurrent-cq-with-min-pref").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "spot", "10").
						Obj()).
					Obj(),
			},
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
		},
		// The candidate fits only because the migration frees the CPU of the sibling.
		"concurrent admission: more favorable explicit Variant counts the quota of the sibling on a shared flavor as free": {
			workloads: []kueue.Workload{
				*headWorkersSibling.Clone().Obj(),
				*headWorkersCandidate.Clone().Obj(),
			},
			additionalLocalQueues:   []kueue.LocalQueue{explicitVariantsLQ},
			additionalClusterQueues: []kueue.ClusterQueue{explicitVariantsCQ},
			wantWorkloads: []kueue.Workload{
				*headWorkersCandidate.Clone().
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            ". Pending the migration of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(noReservationCondition).
					ResourceRequests(headWorkersRequests...).
					Obj(),
				*headWorkersSibling.Clone().
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadEvictedByFlavorMigration,
						Message:            "Evicted to accommodate a workload (UID: candidate-uid) due to migration to more favorable resource flavor",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: kueue.WorkloadEvictedByFlavorMigration, Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"concurrent-cq-explicit-variants": {"eng-alpha/candidate-more-favorable"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/sibling-less-favorable": *headWorkersOnSpot,
			},
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
		},
		"concurrent admission: explicit Variant does not migrate when it gets the same flavors as the sibling": {
			workloads: []kueue.Workload{
				*explicitVariant("sibling-less-favorable", "sibling-uid", "spot", "cpu-flavor").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(cpuOnlyOnCPUFlavor, now).
					AdmittedAt(true, now).
					Obj(),
				*explicitVariant("candidate-more-favorable", "candidate-uid", "on-demand", "cpu-flavor").
					Request(corev1.ResourceCPU, "1").
					Obj(),
			},
			additionalLocalQueues:   []kueue.LocalQueue{explicitVariantsLQ},
			additionalClusterQueues: []kueue.ClusterQueue{explicitVariantsCQ},
			wantWorkloads: []kueue.Workload{
				*explicitVariant("candidate-more-favorable", "candidate-uid", "on-demand", "cpu-flavor").
					Request(corev1.ResourceCPU, "1").
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "The admitted Variant already uses the same flavors",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(noReservationCondition).
					ResourceRequests(kueue.PodSetRequest{
						Name:      kueue.DefaultPodSetName,
						Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					}).
					Obj(),
				*explicitVariant("sibling-less-favorable", "sibling-uid", "spot", "cpu-flavor").
					Request(corev1.ResourceCPU, "1").
					ReserveQuotaAt(cpuOnlyOnCPUFlavor, now).
					AdmittedAt(true, now).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"concurrent-cq-explicit-variants": {"eng-alpha/candidate-more-favorable"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/sibling-less-favorable": *cpuOnlyOnCPUFlavor,
			},
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
		},
		// The candidate needs the GPUs of the unrelated workload on its own flavor, and the
		// CPU of the sibling on the shared flavor. The migration frees the CPU later.
		"concurrent admission: more favorable explicit Variant preempts an unrelated workload but not the sibling": {
			workloads: []kueue.Workload{
				*headWorkersSibling.Clone().Priority(100).Obj(),
				*unrelatedLowPriority.Clone().Obj(),
				*openGateCandidate.Clone().Obj(),
			},
			additionalLocalQueues:   []kueue.LocalQueue{explicitVariantsLQ},
			additionalClusterQueues: []kueue.ClusterQueue{explicitVariantsCQ},
			wantWorkloads: []kueue.Workload{
				*openGateCandidate.Clone().
					Condition(metav1.Condition{
						Type:   kueue.WorkloadQuotaReserved,
						Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message: "couldn't assign flavors to pod set workers: insufficient quota for example.com/gpu in flavor cpu-flavor, " +
							"previously considered podsets requests (0) + current podset request (2) > maximum capacity (0), " +
							"insufficient unused quota for example.com/gpu in flavor on-demand, 2 more needed, " +
							"skipping flavor spot due to WorkloadAllowedResourceFlavorAnnotation annotation. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(noReservationCondition).
					ResourceRequests(headWorkersRequests...).
					Obj(),
				// The sibling is not preempted.
				*headWorkersSibling.Clone().Priority(100).Obj(),
				*unrelatedLowPriority.Clone().
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.WorkloadEvictedByPreemption,
						Message:            "Preempted to accommodate a workload (UID: candidate-uid, JobUID: UNKNOWN) due to prioritization in the ClusterQueue; preemptor path: /concurrent-cq-explicit-variants; preemptee path: /concurrent-cq-explicit-variants",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             kueue.InClusterQueueReason,
						Message:            "Preempted to accommodate a workload (UID: candidate-uid, JobUID: UNKNOWN) due to prioritization in the ClusterQueue; preemptor path: /concurrent-cq-explicit-variants; preemptee path: /concurrent-cq-explicit-variants",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: kueue.WorkloadEvictedByPreemption, Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"concurrent-cq-explicit-variants": {"eng-alpha/candidate-more-favorable"},
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"eng-alpha/sibling-less-favorable": *headWorkersOnSpot,
				"eng-alpha/unrelated-low-priority": *unrelatedLowPriority.Status.Admission,
			},
			featureGates: map[featuregate.Feature]bool{features.ConcurrentAdmission: true},
		},
	}

	runScheduleTestCases(t, scheduleTestConfig{
		queues:             queues,
		clusterQueues:      clusterQueues,
		resourceFlavors:    resourceFlavors,
		fakeClock:          fakeClock,
		schedulingTimeout:  10 * time.Second,
		unorderedWorkloads: true,
	}, cases)
}
