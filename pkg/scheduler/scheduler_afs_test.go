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
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/component-base/featuregate"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/features"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	"sigs.k8s.io/kueue/pkg/util/routine"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestScheduleForAFS(t *testing.T) {
	afsConfig := &config.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: 10 * time.Second},
		UsageSamplingInterval: metav1.Duration{Duration: 1 * time.Second},
	}
	now := time.Now().Truncate(time.Second)
	fakeClock := testingclock.NewFakeClock(now)
	resourceFlavors := []*kueue.ResourceFlavor{
		utiltestingapi.MakeResourceFlavor("default").Obj(),
	}
	clusterQueues := []kueue.ClusterQueue{
		*utiltestingapi.MakeClusterQueue("cq1").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceCPU, "8").
				Resource(corev1.ResourceMemory, "8Gi").Obj()).
			AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
			Obj(),
	}
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("lq-a", "default").
			FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
			ClusterQueue("cq1").
			Obj(),
		*utiltestingapi.MakeLocalQueue("lq-b", "default").
			FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
			ClusterQueue("cq1").
			Obj(),
		*utiltestingapi.MakeLocalQueue("lq-c", "default").
			FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("1"))}).
			ClusterQueue("cq1").
			Obj(),
		*utiltestingapi.MakeLocalQueue("lq-zero", "default").
			FairSharing(&kueue.FairSharing{Weight: new(resource.MustParse("0"))}).
			ClusterQueue("cq1").
			Obj(),
	}

	snapshotErr := errors.New("snapshot failed")

	cases := map[string]struct {
		featureGates  map[featuregate.Feature]bool
		initialUsage  map[string]corev1.ResourceList
		workloads     []kueue.Workload
		wantWorkloads []kueue.Workload
		deleteQueue   string
		wantLeft      map[kueue.ClusterQueueReference][]workload.Reference
		// wantErr fails every LocalQueue lookup made to resolve a fair-sharing
		// weight, so the cycles of the case run with a failing snapshot.
		wantErr error

		// clusterQueues and queues replace the default ones when set.
		clusterQueues []kueue.ClusterQueue
		queues        []kueue.LocalQueue
		// classicalPreemption runs the scheduler without fair sharing, so
		// preemption uses the classical strategy.
		classicalPreemption bool
		// singleCycle runs one scheduling cycle instead of one cycle per workload.
		singleCycle bool
	}{
		"admits workload from less active localqueue": {
			initialUsage: map[string]corev1.ResourceList{
				"lq-a": {corev1.ResourceCPU: resource.MustParse("8")},
				"lq-b": {corev1.ResourceCPU: resource.MustParse("2")},
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 8 more needed",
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
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("8"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "8").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
		},
		// A LocalQueue with weight 0 must be the most disadvantaged, so its
		// workload loses admission to a normal-weight queue even though it was
		// submitted first. Both queues start idle on purpose: only 0 usage over
		// 0 weight yields NaN, which sorts ahead of every real value; any
		// non-zero usage already yields +Inf and sorts last.
		"does not prioritize a zero-weight localqueue": {
			initialUsage: map[string]corev1.ResourceList{
				"lq-a":    {corev1.ResourceCPU: resource.MustParse("0")},
				"lq-zero": {corev1.ResourceCPU: resource.MustParse("0")},
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-z1", "default").
					Queue("lq-zero").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "8").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-z1", "default").
					Queue("lq-zero").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 8 more needed",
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
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("8"),
						},
					}).
					Obj(),
			},
		},
		// This test shows the expected behavior - deleting another LQ
		// does not impact scheduling to the existing LQ.
		"admits workload when another LQ is deleted": {
			initialUsage: map[string]corev1.ResourceList{
				"lq-a": {corev1.ResourceCPU: resource.MustParse("0")},
				"lq-b": {corev1.ResourceCPU: resource.MustParse("0")},
			},
			deleteQueue: "lq-b",
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "4").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "4").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
		},
		// NOTE: The aim of this test is to document the current implementation.
		// Rejecting the admission when the LocalQueue is deleted might be desired
		// in the long term, but it should be handled independently of AFS.
		"admits workload even if its localqueue was deleted": {
			initialUsage: map[string]corev1.ResourceList{
				"lq-a": {corev1.ResourceCPU: resource.MustParse("0")},
			},
			deleteQueue: "lq-a",
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "8").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
		},
		"without AFS: classic admission decision ignores queue usage": {
			featureGates: map[featuregate.Feature]bool{features.AdmissionFairSharing: false},
			initialUsage: map[string]corev1.ResourceList{
				"lq-a": {corev1.ResourceCPU: resource.MustParse("8")},
				"lq-b": {corev1.ResourceCPU: resource.MustParse("2")},
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "8").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 8 more needed",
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
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("8"),
						},
					}).
					Obj(),
			},
		},
		"admits one workload from each localqueue when quota is limited": {
			initialUsage: map[string]corev1.ResourceList{
				"lq-a": {corev1.ResourceCPU: resource.MustParse("4")},
				"lq-b": {corev1.ResourceCPU: resource.MustParse("4")},
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-a2", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now.Add(2 * time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b2", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now.Add(3 * time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "4").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-a2", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 4 more needed",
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
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now.Add(2 * time.Second)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "4").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				// wl-b2 has no Pending condition because SchedulingEquivalenceHashing
				// bulk-moves it to inadmissible before individual evaluation.
				*utiltestingapi.MakeWorkload("wl-b2", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now.Add(3 * time.Second)).
					Obj(),
			},
		},
		"schedules normally when queues have equal usage": {
			initialUsage: map[string]corev1.ResourceList{
				"lq-a": {corev1.ResourceCPU: resource.MustParse("2")},
				"lq-b": {corev1.ResourceCPU: resource.MustParse("2")},
				"lq-c": {corev1.ResourceCPU: resource.MustParse("2")},
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-c1", "default").
					Queue("lq-c").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "4").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "3").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-c1", "default").
					Queue("lq-c").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "1").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
		},
		"admits workload from lq-b with uninitialized cache": {
			initialUsage: map[string]corev1.ResourceList{
				"lq-a": {corev1.ResourceCPU: resource.MustParse("8")},
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 8 more needed",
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
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("8"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "8").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
		},
		// Nothing but the scheduler puts a popped head back, so wl-a2 is only
		// still queued at the end if every failed cycle requeued it.
		"snapshot fails; the popped head is requeued": {
			wantErr: snapshotErr,
			workloads: []kueue.Workload{
				// Admitted so that the snapshot resolves a LocalQueue
				// weight, and a second entry so the harness runs two cycles.
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "4").
								Count(1).
								Obj()).
							Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-a2", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "default", "4").
								Count(1).
								Obj()).
							Obj(), now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-a2", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Creation(now).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/wl-a2"},
			},
		},
		// With AFS, workloads in one ClusterQueue are ordered by LocalQueue usage,
		// but workloads in different ClusterQueues are ordered by priority. The
		// classical preemption candidates must still come out in the same order:
		// a-high, a-low, then b. a-blocked has a higher priority than the
		// preemptor, so it can't be preempted.
		"classical preemption skips a candidate that can't be preempted in a usage-ordered ClusterQueue": {
			classicalPreemption: true,
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("cq-p").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "4").Obj()).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
					}).
					Obj(),
				*utiltestingapi.MakeClusterQueue("cq-a").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
					Obj(),
				*utiltestingapi.MakeClusterQueue("cq-b").
					Cohort("cohort").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			queues: []kueue.LocalQueue{
				*utiltestingapi.MakeLocalQueue("lq-p", "default").ClusterQueue("cq-p").Obj(),
				*utiltestingapi.MakeLocalQueue("lq-a-high", "default").ClusterQueue("cq-a").Obj(),
				*utiltestingapi.MakeLocalQueue("lq-a-mid", "default").ClusterQueue("cq-a").Obj(),
				*utiltestingapi.MakeLocalQueue("lq-a-low", "default").ClusterQueue("cq-a").Obj(),
				*utiltestingapi.MakeLocalQueue("lq-b", "default").ClusterQueue("cq-b").Obj(),
			},
			initialUsage: map[string]corev1.ResourceList{
				"lq-a-high": {corev1.ResourceCPU: resource.MustParse("8")},
				"lq-a-mid":  {corev1.ResourceCPU: resource.MustParse("4")},
				"lq-a-low":  {corev1.ResourceCPU: resource.MustParse("1")},
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-high", "default").
					Queue("lq-a-high").
					Priority(10).
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-a", "default", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a-blocked", "default").
					Queue("lq-a-mid").
					Priority(100).
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-a", "default", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a-low", "default").
					Queue("lq-a-low").
					Priority(1).
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-a", "default", now).
					Obj(),
				*utiltestingapi.MakeWorkload("b", "default").
					Queue("lq-b").
					Priority(50).
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-b", "default", now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "default").
					Queue("lq-p").
					Priority(75).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Creation(now).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a-blocked", "default").
					Queue("lq-a-mid").
					Priority(100).
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-a", "default", now).
					Obj(),
				*utiltestingapi.MakeWorkload("a-high", "default").
					Queue("lq-a-high").
					Priority(10).
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-a", "default", now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to reclamation within the cohort; preemptor path: /cohort/cq-p; preemptee path: /cohort/cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to reclamation within the cohort; preemptor path: /cohort/cq-p; preemptee path: /cohort/cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a-low", "default").
					Queue("lq-a-low").
					Priority(1).
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-a", "default", now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to reclamation within the cohort; preemptor path: /cohort/cq-p; preemptee path: /cohort/cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: UNKNOWN, JobUID: UNKNOWN) due to reclamation within the cohort; preemptor path: /cohort/cq-p; preemptee path: /cohort/cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("b", "default").
					Queue("lq-b").
					Priority(50).
					Request(corev1.ResourceCPU, "1").
					SimpleReserveQuota("cq-b", "default", now).
					Obj(),
				*utiltestingapi.MakeWorkload("preemptor", "default").
					Queue("lq-p").
					Priority(75).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor default, 2 more needed. Pending the preemption of 2 workload(s)",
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
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq-p": {"default/preemptor"},
			},
		},
		// lq-a starts below lq-b (0 < 100Mi) and wl-a2 is older than wl-b1, so a
		// regression that skips rebuilding the active heap before a mid-cycle pop
		// would admit wl-a2 instead of wl-b1 after wl-a1's ~274Mi memory (plus ~267m CPU) entry penalty.
		"mid-cycle refill sees entry penalty from earlier admission": {
			featureGates: map[featuregate.Feature]bool{features.FairSharingRefill: true},
			singleCycle:  true,
			initialUsage: map[string]corev1.ResourceList{
				"lq-a": {
					corev1.ResourceCPU:    resource.MustParse("0"),
					corev1.ResourceMemory: resource.MustParse("0"),
				},
				"lq-b": {
					corev1.ResourceCPU:    resource.MustParse("0"),
					corev1.ResourceMemory: resource.MustParse("100Mi"),
				},
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-a2", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now.Add(2 * time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "4").
									Assignment(corev1.ResourceMemory, "default", "4Gi").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-a2", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now.Add(2 * time.Second)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "4").
									Assignment(corev1.ResourceMemory, "default", "4Gi").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/wl-a2"},
			},
		},
		"without refill only the head is admitted in a single cycle": {
			featureGates: map[featuregate.Feature]bool{features.FairSharingRefill: false},
			singleCycle:  true,
			initialUsage: map[string]corev1.ResourceList{
				"lq-a": {
					corev1.ResourceCPU:    resource.MustParse("0"),
					corev1.ResourceMemory: resource.MustParse("0"),
				},
				"lq-b": {
					corev1.ResourceCPU:    resource.MustParse("0"),
					corev1.ResourceMemory: resource.MustParse("100Mi"),
				},
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-a2", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now.Add(2 * time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-a1", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue cq1",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("cq1").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "default", "4").
									Assignment(corev1.ResourceMemory, "default", "4Gi").
									Count(1).
									Obj(),
							).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-a2", "default").
					Queue("lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now.Add(1 * time.Second)).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-b1", "default").
					Queue("lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "4").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Creation(now.Add(2 * time.Second)).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"cq1": {"default/wl-a2", "default/wl-b1"},
			},
		},
	}

	scenarios := []map[featuregate.Feature]bool{
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: true,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: false,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: true,
		},
	}

	for name, tc := range cases {
		for _, scenario := range scenarios {
			t.Run(
				fmt.Sprintf("%s WorkloadRequestUseMergePatch:%t observability:%t", name, scenario[features.WorkloadRequestUseMergePatch], scenario[features.UnadmittedWorkloadsObservability]),
				func(t *testing.T) {
					features.SetFeatureGatesDuringTest(t, scenario)
					if len(tc.featureGates) > 0 {
						features.SetFeatureGatesDuringTest(t, tc.featureGates)
					}
					afsEnabled := features.Enabled(features.AdmissionFairSharing)

					wantWorkloads := make([]kueue.Workload, len(tc.wantWorkloads))
					for i := range tc.wantWorkloads {
						wantWorkloads[i] = *tc.wantWorkloads[i].DeepCopy()
					}
					if !scenario[features.UnadmittedWorkloadsObservability] {
						utiltesting.AdjustWorkloadsForDisabledObservabilityInScheduler(wantWorkloads)
					}

					clusterQueues := clusterQueues
					if tc.clusterQueues != nil {
						clusterQueues = tc.clusterQueues
					}
					queues := queues
					if tc.queues != nil {
						queues = tc.queues
					}

					clientBuilder := newSchedulerClientBuilder().
						WithLists(
							&kueue.WorkloadList{Items: tc.workloads},
							&kueue.ClusterQueueList{Items: clusterQueues},
							&kueue.LocalQueueList{Items: queues}).
						WithObjects(
							utiltesting.MakeNamespace("default"),
						).
						WithStatusSubresource(&kueue.Workload{}).
						WithInterceptorFuncs(interceptor.Funcs{
							SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
							Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
								if _, isLocalQueue := obj.(*kueue.LocalQueue); isLocalQueue && errors.Is(tc.wantErr, snapshotErr) {
									return tc.wantErr
								}
								return c.Get(ctx, key, obj, opts...)
							},
						})
					cl := clientBuilder.Build()

					cqCache := schdcache.New(cl, schdcache.WithFairSharing(afsEnabled), schdcache.WithAdmissionFairSharing(afsConfig))
					qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithAdmissionFairSharing(afsConfig))

					ctx, log := utiltesting.ContextWithLog(t)
					for _, q := range queues {
						if err := qManager.AddLocalQueue(ctx, &q); err != nil {
							t.Fatalf("Inserting queue %s/%s in manager: %v", q.Namespace, q.Name, err)
						}
					}
					for lqName, resources := range tc.initialUsage {
						lqKey := utilqueue.LocalQueueReference(fmt.Sprintf("default/%s", lqName))
						qManager.AfsUsageLedger.SetForTest(lqKey, resources, fakeClock.Now())
					}
					for _, rf := range resourceFlavors {
						cqCache.AddOrUpdateResourceFlavor(log, rf)
					}
					for _, cq := range clusterQueues {
						if err := cqCache.AddClusterQueue(ctx, &cq); err != nil {
							t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
						}
						if err := qManager.AddClusterQueue(ctx, &cq); err != nil {
							t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
						}
					}

					if tc.deleteQueue != "" {
						err := cl.Delete(ctx, &kueue.LocalQueue{Name: tc.deleteQueue, Namespace: "default"})
						if err != nil {
							t.Fatalf("Deleting queue %s: %v", tc.deleteQueue, err)
						}
					}

					recorder := &utiltesting.EventRecorder{}
					var preemptionFairSharing *config.FairSharing
					if afsEnabled && !tc.classicalPreemption {
						preemptionFairSharing = &config.FairSharing{}
					}
					scheduler := New(qManager, cqCache, cl, recorder,
						WithFairSharing(preemptionFairSharing),
						WithAdmissionFairSharing(afsConfig),
						WithClock(t, fakeClock),
						WithPreemptionExpectations(preemptexpectations.New()))
					wg := sync.WaitGroup{}
					scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
						func() { wg.Add(1) },
						func() { wg.Done() },
					))

					ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
					go qManager.CleanUpOnContext(ctx)
					defer cancel()

					cycles := len(tc.workloads)
					if tc.singleCycle {
						cycles = 1
					}
					for range cycles {
						scheduler.scheduleIfReady(ctx)
						wg.Wait()
					}

					gotWorkloads := &kueue.WorkloadList{}
					err := cl.List(ctx, gotWorkloads)
					if err != nil {
						t.Fatalf("Unexpected list workloads error: %v", err)
					}

					defaultWorkloadCmpOpts := cmp.Options{
						cmpopts.EquateEmpty(),
						cmpopts.IgnoreFields(kueue.AdmissionCheckState{}, "LastTransitionTime"),
						cmpopts.IgnoreFields(kueue.Workload{}, "ObjectMeta.ResourceVersion"),
						cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
					}

					if diff := cmp.Diff(wantWorkloads, gotWorkloads.Items, defaultWorkloadCmpOpts); diff != "" {
						t.Errorf("Unexpected workloads (-want,+got):\n%s", diff)
					}

					if diff := cmp.Diff(tc.wantLeft, qManager.Dump(), cmpDump...); diff != "" {
						t.Errorf("Unexpected elements left in the queue (-want,+got):\n%s", diff)
					}
				},
			)
		}
	}
}

func TestShouldApplyEntryPenalty(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	afsConfig := &config.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: 10 * time.Second},
		UsageSamplingInterval: metav1.Duration{Duration: 1 * time.Second},
	}

	pendingWl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Request(corev1.ResourceCPU, "4").
		Obj()
	reservedWl := utiltestingapi.MakeWorkload("wl", "ns").
		Queue("lq").
		Request(corev1.ResourceCPU, "4").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
		Obj()

	cases := map[string]struct {
		afsConfig     *config.AdmissionFairSharing
		admissionMode kueue.AdmissionMode
		wl            *kueue.Workload
		want          bool
	}{
		"pushes for a first-pass workload on a usage-based ClusterQueue": {
			afsConfig:     afsConfig,
			admissionMode: kueue.UsageBasedAdmissionFairSharing,
			wl:            pendingWl,
			want:          true,
		},
		"skips when no AdmissionFairSharing config is set": {
			admissionMode: kueue.UsageBasedAdmissionFairSharing,
			wl:            pendingWl,
			want:          false,
		},
		"skips for a ClusterQueue without usage-based admission mode": {
			afsConfig: afsConfig,
			wl:        pendingWl,
			want:      false,
		},
		"skips a second-pass workload that already holds a quota reservation": {
			afsConfig:     afsConfig,
			admissionMode: kueue.UsageBasedAdmissionFairSharing,
			wl:            reservedWl,
			want:          false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, log := utiltesting.ContextWithLog(t)
			s := &Scheduler{admissionFairSharing: tc.afsConfig}
			e := &entry{
				Info: *workload.NewInfo(log, tc.wl),
				clusterQueueSnapshot: &schdcache.ClusterQueueSnapshot{
					AdmissionScope: kueue.AdmissionScope{AdmissionMode: tc.admissionMode},
				},
			}

			if got := s.shouldApplyEntryPenalty(e); got != tc.want {
				t.Errorf("shouldApplyEntryPenalty() = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestFailedAdmissionWriteRemovesEntryPenalty checks that a failed admission write takes back the entry penalty pushed by the assume.
func TestFailedAdmissionWriteRemovesEntryPenalty(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, false)
	afsConfig := &config.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: 10 * time.Second},
		UsageSamplingInterval: metav1.Duration{Duration: 1 * time.Second},
	}
	now := time.Now().Truncate(time.Second)
	ctx, log := utiltesting.ContextWithLog(t)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	rf := utiltestingapi.MakeResourceFlavor("default").Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas(rf.Name).
			Resource(corev1.ResourceCPU, "1").Obj()).
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", metav1.NamespaceDefault).ClusterQueue(cq.Name).Obj()
	wl := utiltestingapi.MakeWorkload("wl", metav1.NamespaceDefault).
		Queue(kueue.LocalQueueName(lq.Name)).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		Creation(now).
		Obj()

	lqKey := utilqueue.NewLocalQueueReference(lq.Namespace, kueue.LocalQueueName(lq.Name))
	var qManager *qcache.Manager
	var statusWrites int
	var penaltyDuringWrite bool
	cl := utiltesting.NewClientBuilder().
		WithObjects(ns, rf, cq, lq, wl).
		WithStatusSubresource(&kueue.Workload{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				if subResourceName == "status" {
					statusWrites++
					// The assume must have pushed the penalty before the write, or there is nothing to take back.
					penaltyDuringWrite = qManager.AfsUsageLedger.HasPendingPenalty(lqKey)
					return apierrors.NewInternalError(errors.New("injected admission write failure"))
				}
				return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
			},
		}).
		Build()

	fakeClock := testingclock.NewFakeClock(now)
	cqCache := schdcache.New(cl, schdcache.WithFairSharing(true), schdcache.WithAdmissionFairSharing(afsConfig))
	qManager = qcache.NewManagerForUnitTests(cl, cqCache,
		qcache.WithClock(fakeClock), qcache.WithAdmissionFairSharing(afsConfig))

	cqCache.AddOrUpdateResourceFlavor(log, rf)
	if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
	}
	if err := qManager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
	}
	if err := qManager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
	}

	scheduler := New(qManager, cqCache, cl, &utiltesting.EventRecorder{},
		WithAdmissionFairSharing(afsConfig),
		WithClock(t, fakeClock),
		WithPreemptionExpectations(preemptexpectations.New()))
	wg := sync.WaitGroup{}
	scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
		func() { wg.Add(1) },
		func() { wg.Done() },
	))

	ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
	defer cancel()
	go qManager.CleanUpOnContext(ctx)

	scheduler.schedule(ctx)
	wg.Wait()

	if statusWrites != 1 {
		t.Errorf("got %d workload status writes, want 1", statusWrites)
	}
	if !penaltyDuringWrite {
		t.Error("no entry penalty was pending while the admission write ran")
	}
	if qManager.AfsUsageLedger.HasPendingPenalty(lqKey) {
		t.Errorf("entry penalty left after the failed admission write: %v", qManager.AfsUsageLedger.PeekPenalty(lqKey))
	}
	if !cqCache.ClusterQueueEmpty(kueue.ClusterQueueReference(cq.Name)) {
		t.Error("the workload is still in the ClusterQueue cache")
	}
}

// TestAdmissionWriteFailureRebuildsActiveHeap covers rolling back the last pending
// entry penalty on a failed admission write: once the penalty is subtracted and
// HasPendingPenalty flips to false, the ClusterQueue active heap must be rebuilt
// so higher-priority workloads from that LocalQueue are popped first.
func TestAdmissionWriteFailureRebuildsActiveHeap(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, false)
	afsConfig := &config.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: 5 * time.Minute},
		UsageSamplingInterval: metav1.Duration{Duration: 5 * time.Minute},
	}
	now := time.Now().Truncate(time.Second)
	ctx, log := utiltesting.ContextWithLog(t)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	rf := utiltestingapi.MakeResourceFlavor("rf").Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(rf.Name).
				Resource(corev1.ResourceCPU, "4").
				Obj(),
		).
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
		Obj()
	lqA := utiltestingapi.MakeLocalQueue("lq-a", metav1.NamespaceDefault).ClusterQueue(cq.Name).Obj()
	lqB := utiltestingapi.MakeLocalQueue("lq-b", metav1.NamespaceDefault).ClusterQueue(cq.Name).Obj()
	wlAssumed := utiltestingapi.MakeWorkload("wl-a-assumed", metav1.NamespaceDefault).
		Queue(kueue.LocalQueueName(lqA.Name)).
		Priority(200).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Creation(now).
		Obj()
	wlAPending := utiltestingapi.MakeWorkload("wl-a-pending", metav1.NamespaceDefault).
		Queue(kueue.LocalQueueName(lqA.Name)).
		Priority(100).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Creation(now.Add(time.Second)).
		UID("uid-a-pending").
		Obj()
	wlBPending := utiltestingapi.MakeWorkload("wl-b-pending", metav1.NamespaceDefault).
		Queue(kueue.LocalQueueName(lqB.Name)).
		Priority(0).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "4").
			Obj()).
		Creation(now.Add(2 * time.Second)).
		UID("uid-b-pending").
		Obj()
	lqAKey := utilqueue.Key(lqA)

	writeStarted := make(chan struct{})
	releaseWrite := make(chan struct{})
	cl := utiltesting.NewClientBuilder().
		WithObjects(ns, rf, cq, lqA, lqB, wlAssumed).
		WithStatusSubresource(&kueue.Workload{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				if subResourceName == "status" {
					close(writeStarted)
					<-releaseWrite
					return apierrors.NewNotFound(kueue.Resource("workloads"), wlAssumed.Name)
				}
				return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
			},
		}).
		Build()

	fakeClock := testingclock.NewFakeClock(now)
	cqCache := schdcache.New(cl, schdcache.WithFairSharing(true), schdcache.WithAdmissionFairSharing(afsConfig))
	preemptExpectations := preemptexpectations.New()
	qManager := qcache.NewManagerForUnitTests(cl, cqCache,
		qcache.WithClock(fakeClock),
		qcache.WithAdmissionFairSharing(afsConfig),
		qcache.WithPreemptionExpectations(preemptExpectations))

	cqCache.AddOrUpdateResourceFlavor(log, rf)
	if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
	}
	if err := qManager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
	}
	if err := qManager.AddLocalQueue(ctx, lqA); err != nil {
		t.Fatalf("Inserting queue %s/%s in manager: %v", lqA.Namespace, lqA.Name, err)
	}
	if err := qManager.AddLocalQueue(ctx, lqB); err != nil {
		t.Fatalf("Inserting queue %s/%s in manager: %v", lqB.Namespace, lqB.Name, err)
	}

	scheduler := New(qManager, cqCache, cl, &utiltesting.EventRecorder{},
		WithAdmissionFairSharing(afsConfig),
		WithClock(t, fakeClock),
		WithPreemptionExpectations(preemptexpectations.New()))
	wg := sync.WaitGroup{}
	scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
		func() { wg.Add(1) },
		func() { wg.Done() },
	))

	ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
	defer cancel()
	go qManager.CleanUpOnContext(ctx)

	// Schedule wl-a-assumed so it pushes an entry penalty on lq-a and blocks in the
	// admission status write.
	scheduler.schedule(ctx)
	<-writeStarted
	if !qManager.AfsUsageLedger.HasPendingPenalty(lqAKey) {
		close(releaseWrite)
		wg.Wait()
		t.Fatal("expected pending entry penalty while admission write is in flight")
	}

	// Enqueue wl-a-pending and wl-b-pending while lq-a carries the pending penalty,
	// putting wl-b-pending at the root of the active heap.
	if err := qManager.AddOrUpdateWorkload(ctx, log, wlBPending); err != nil {
		close(releaseWrite)
		wg.Wait()
		t.Fatalf("Adding wl-b-pending: %v", err)
	}
	if err := qManager.AddOrUpdateWorkload(ctx, log, wlAPending); err != nil {
		close(releaseWrite)
		wg.Wait()
		t.Fatalf("Adding wl-a-pending: %v", err)
	}

	// Fail the admission write with NotFound so the penalty is rolled back and
	// wl-a-assumed is not requeued.
	close(releaseWrite)
	wg.Wait()

	if qManager.AfsUsageLedger.HasPendingPenalty(lqAKey) {
		t.Fatalf("entry penalty still pending after failed admission write: %v", qManager.AfsUsageLedger.PeekPenalty(lqAKey))
	}

	heads := qManager.Heads(ctx)
	if len(heads) != 1 {
		t.Fatalf("got %d heads, want 1", len(heads))
	}
	if got, want := workload.Key(heads[0].Obj), workload.Key(wlAPending); got != want {
		t.Errorf("Heads() popped %q after rolled-back admission, want %q (higher priority lq-a)", got, want)
	}
}

// TestRequeueHeadsAfterSnapshotError covers the heads popped by a cycle whose
// snapshot failed: nothing else puts them back, so they are lost unless the
// scheduler requeues them. Regular heads return to the ClusterQueue right away,
// second-pass heads after a backoff step.
func TestRequeueHeadsAfterSnapshotError(t *testing.T) {
	// The LocalQueue weight lookup is the only client call a snapshot makes, so
	// admission fair sharing is what a test has to enable to fail one.
	afsConfig := &config.AdmissionFairSharing{
		UsageHalfLifeTime:     metav1.Duration{Duration: 10 * time.Second},
		UsageSamplingInterval: metav1.Duration{Duration: 1 * time.Second},
	}
	now := time.Now().Truncate(time.Second)
	ctx, log := utiltesting.ContextWithLog(t)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	rf := utiltestingapi.MakeResourceFlavor("rf").Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(rf.Name).
				Resource(corev1.ResourceCPU, "1").
				Obj(),
		).
		AdmissionMode(kueue.UsageBasedAdmissionFairSharing).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", metav1.NamespaceDefault).ClusterQueue(cq.Name).Obj()
	pending := utiltestingapi.MakeWorkload("pending", metav1.NamespaceDefault).
		Queue(kueue.LocalQueueName(lq.Name)).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		Creation(now).
		Obj()
	// A workload whose topology assignment is still delayed is what the queue
	// manager hands over as a second-pass head.
	secondPass := utiltestingapi.MakeWorkload("second-pass", metav1.NamespaceDefault).
		Queue(kueue.LocalQueueName(lq.Name)).
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
					Obj()).
				Obj(), now).
		AdmissionCheck(kueue.AdmissionCheckState{Name: "check", State: kueue.CheckStateReady}).
		Obj()

	var snapshotToFail atomic.Bool
	cl := utiltesting.NewClientBuilder().
		WithObjects(ns, rf, cq, lq, pending, secondPass).
		WithStatusSubresource(&kueue.Workload{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isLocalQueue := obj.(*kueue.LocalQueue); isLocalQueue && snapshotToFail.CompareAndSwap(true, false) {
					return errors.New("injected LocalQueue get failure")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	fakeClock := testingclock.NewFakeClock(now)
	cqCache := schdcache.New(cl, schdcache.WithFairSharing(true), schdcache.WithAdmissionFairSharing(afsConfig))
	qManager := qcache.NewManagerForUnitTests(cl, cqCache,
		qcache.WithClock(fakeClock), qcache.WithAdmissionFairSharing(afsConfig))

	cqCache.AddOrUpdateResourceFlavor(log, rf)
	if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
	}
	if err := qManager.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
	}
	if err := qManager.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
	}

	scheduler := New(qManager, cqCache, cl, &utiltesting.EventRecorder{},
		WithClock(t, fakeClock), WithPreemptionExpectations(preemptexpectations.New()))

	ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
	// Heads blocks on a condition variable, which CleanUpOnContext wakes up so
	// the assertions below fail on a timeout instead of hanging.
	go qManager.CleanUpOnContext(ctx)
	defer cancel()

	if !qManager.QueueSecondPassIfNeeded(ctx, secondPass, 0) {
		t.Fatalf("Failed queueing %q for the second pass", secondPass.Name)
	}
	fakeClock.Step(time.Second)
	if fakeClock.HasWaiters() {
		t.Fatalf("The second pass pre-queue left a timer behind")
	}

	// Armed here rather than at build time so that only a scheduling cycle can
	// consume it.
	snapshotToFail.Store(true)
	scheduler.schedule(ctx)
	if snapshotToFail.Load() {
		t.Fatal("No snapshot read a LocalQueue, so none of them failed")
	}

	// One iteration in, the second pass backoff is two seconds.
	fakeClock.Step(2*time.Second - time.Nanosecond)
	if !fakeClock.HasWaiters() {
		t.Fatalf("The second pass head didn't come back with a two second backoff")
	}
	fakeClock.Step(time.Nanosecond)
	gotHeads := qManager.Heads(ctx)
	gotHeadKeys := slices.Map(gotHeads, func(h *qcache.Head) workload.Reference { return workload.Key(h.Obj) })
	wantHeadKeys := []workload.Reference{workload.Key(pending), workload.Key(secondPass)}
	sortRefs := cmpopts.SortSlices(func(a, b workload.Reference) bool { return a < b })
	if diff := cmp.Diff(wantHeadKeys, gotHeadKeys, sortRefs); diff != "" {
		t.Fatalf("Unexpected heads after the second pass backoff (-want,+got):\n%s", diff)
	}
	for _, head := range gotHeads {
		if workload.Key(head.Obj) == workload.Key(secondPass) && head.SecondPassIteration != 2 {
			t.Errorf("Unexpected second pass iteration: want 2, got %d", head.SecondPassIteration)
		}
	}
}
