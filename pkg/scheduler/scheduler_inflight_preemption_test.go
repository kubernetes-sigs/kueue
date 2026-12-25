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
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

// TestScheduleForInFlightPreemption checks a cycle in which the incoming
// workload fits only once the partial preemption that a victim already asked
// for completes: it must wait instead of searching for new targets.
func TestScheduleForInFlightPreemption(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	// v holds 5 CPUs and was already asked to shrink to 2 Pods, which it has
	// not released yet.
	victim := utiltestingapi.MakeWorkload("v", "default").
		Queue("a").
		Annotation(constants.PartialPreemptionAnnotation, "true").
		Priority(0).
		PodSets(*utiltestingapi.MakePodSet("main", 5).
			Request(corev1.ResourceCPU, "1").
			PartialPreemptionMinRetainedCount(1).
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("a").
			PodSets(utiltestingapi.MakePodSetAssignment("main").
				Assignment(corev1.ResourceCPU, "default", "5").
				Count(5).
				PartialPreemptionRetainedCount(2).
				Obj()).
			Obj(), now).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadPartiallyPreempted,
			Status:             metav1.ConditionTrue,
			Reason:             kueue.InClusterQueueReason,
			LastTransitionTime: metav1.NewTime(now),
		})
	incoming := utiltestingapi.MakeWorkload("in", "default").
		UID("wl-in").
		Queue("a").
		Priority(1).
		Request(corev1.ResourceCPU, "4")

	waiting := incoming.Clone().
		Condition(metav1.Condition{
			Type:               kueue.WorkloadQuotaReserved,
			Status:             metav1.ConditionFalse,
			Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
			Message:            "Workload will fit after in-flight preemptions complete",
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
				corev1.ResourceCPU: resource.MustParse("4"),
			},
		})

	cases := map[string]scheduleTestCase{
		"the preemptor waits for the in-flight partial preemption": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:     true,
				features.InFlightPreemptionFit: true,
			},
			additionalClusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("a").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "6").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					Obj(),
			},
			workloads: []kueue.Workload{*victim.Obj(), *incoming.Obj()},
			wantWorkloads: []kueue.Workload{
				*victim.Obj(),
				*waiting.Obj(),
			},
			wantAssignments: map[workload.Reference]kueue.Admission{
				"default/v": *victim.Obj().Status.Admission,
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"a": {"default/in"},
			},
		},
	}

	runScheduleTestCases(t, scheduleTestConfig{
		queues: []kueue.LocalQueue{
			*utiltestingapi.MakeLocalQueue("a", "default").ClusterQueue("a").Obj(),
		},
		resourceFlavors:    []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
		fakeClock:          testingclock.NewFakeClock(now),
		unorderedWorkloads: true,
	}, cases)
}
