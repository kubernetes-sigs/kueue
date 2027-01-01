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

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/featuregate"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

var cpuInDefault = resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}

func inFlightSnapshot(t *testing.T, cqs []*kueue.ClusterQueue, flavors []string, wls []kueue.Workload) *Snapshot {
	t.Helper()
	ctx, log := utiltesting.ContextWithLog(t)
	cl := utiltesting.NewClientBuilder().WithLists(&kueue.WorkloadList{Items: wls}).Build()
	cache := New(cl)
	for _, flavor := range flavors {
		cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor(flavor).Obj())
	}
	for _, cq := range cqs {
		if err := cache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatalf("Couldn't add ClusterQueue %q to cache: %v", cq.Name, err)
		}
	}
	snapshot, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Unexpected error while building snapshot: %v", err)
	}
	return snapshot
}

func inFlightClusterQueue() *kueue.ClusterQueue {
	return utiltestingapi.MakeClusterQueue("a").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
		Obj()
}

func configurablePreemptionQueue(name string) *kueue.ClusterQueue {
	return utiltestingapi.MakeClusterQueue(name).
		Annotation(kueuealpha.PreemptionConfigNameAnnotation, "config").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
		Obj()
}

func evictedWorkload(queue kueue.LocalQueueName, now time.Time) kueue.Workload {
	return *utiltestingapi.MakeWorkload("evicted-"+string(queue), "").
		Queue(queue).
		Request(corev1.ResourceCPU, "2").
		SimpleReserveQuota(kueue.ClusterQueueReference(queue), "default", now).
		EvictedAt(now).
		Obj()
}

func shrunkWorkload(now time.Time) kueue.Workload {
	return *utiltestingapi.MakeWorkload("shrunk", "").
		Queue("a").
		Annotation(constants.PartialPreemptionAnnotation, "true").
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
		}).
		Obj()
}

func TestExcludeInFlightPreemptions(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	plain := *utiltestingapi.MakeWorkload("plain", "").
		Queue("a").
		Request(corev1.ResourceCPU, "1").
		SimpleReserveQuota("a", "default", now).
		Obj()
	evicted := evictedWorkload("a", now)
	shrunk := shrunkWorkload(now)

	cases := map[string]struct {
		featureGates       map[featuregate.Feature]bool
		cq                 *kueue.ClusterQueue
		workloads          []kueue.Workload
		wantCandidates     map[string]int32
		wantUsage          int64
		wantPendingRelease int64
		wantChargedUsage   int64
	}{
		"the evicted workload leaves, and the partially preempted one keeps its retained count": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:     true,
				features.InFlightPreemptionFit: true,
			},
			cq:                 inFlightClusterQueue(),
			workloads:          []kueue.Workload{evicted, shrunk, plain},
			wantCandidates:     map[string]int32{"plain": 1, "shrunk": 2},
			wantUsage:          3000,
			wantPendingRelease: 5000,
			wantChargedUsage:   8000,
		},
		"the feature gate is off": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption: true,
			},
			cq:                 inFlightClusterQueue(),
			workloads:          []kueue.Workload{evicted, shrunk, plain},
			wantCandidates:     map[string]int32{"plain": 1, "evicted-a": 1, "shrunk": 5},
			wantUsage:          8000,
			wantPendingRelease: 0,
			wantChargedUsage:   8000,
		},
		"the ClusterQueue does not plan its assignments natively": {
			featureGates: map[featuregate.Feature]bool{
				features.PartialPreemption:           true,
				features.InFlightPreemptionFit:       true,
				features.SchedulerLibraryIntegration: true,
			},
			cq:                 inFlightClusterQueue(),
			workloads:          []kueue.Workload{evicted, shrunk, plain},
			wantCandidates:     map[string]int32{"plain": 1, "evicted-a": 1, "shrunk": 5},
			wantUsage:          8000,
			wantPendingRelease: 0,
			wantChargedUsage:   8000,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, tc.featureGates)
			snapshot := inFlightSnapshot(t, []*kueue.ClusterQueue{tc.cq}, []string{"default"}, tc.workloads)
			cqSnapshot := snapshot.ClusterQueue("a")

			candidates := make(map[string]int32, len(cqSnapshot.Workloads))
			for _, info := range cqSnapshot.Workloads {
				candidates[info.Obj.Name] = info.TotalRequests[0].Count
			}
			if diff := cmp.Diff(tc.wantCandidates, candidates, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected candidates (-want,+got):\n%s", diff)
			}
			if got := cqSnapshot.ResourceNode.Usage[cpuInDefault]; got.CmpInt64(tc.wantUsage) != 0 {
				t.Errorf("Usage is %v, want %dm", got, tc.wantUsage)
			}
			if got := snapshot.pendingRelease[cqSnapshot][cpuInDefault]; got.CmpInt64(tc.wantPendingRelease) != 0 {
				t.Errorf("The pending release is %v, want %dm", got, tc.wantPendingRelease)
			}
			var charged resources.Amount
			snapshot.WithChargedUsage(func() {
				charged = cqSnapshot.ResourceNode.Usage[cpuInDefault]
			})
			if charged.CmpInt64(tc.wantChargedUsage) != 0 {
				t.Errorf("Charged usage is %v, want %dm", charged, tc.wantChargedUsage)
			}
		})
	}
}

func TestWithChargedUsageKeepsWrites(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
		features.PartialPreemption:     true,
		features.InFlightPreemptionFit: true,
	})
	shrunk := shrunkWorkload(now)
	snapshot := inFlightSnapshot(t, []*kueue.ClusterQueue{inFlightClusterQueue()}, []string{"default"},
		[]kueue.Workload{shrunk})
	cqSnapshot := snapshot.ClusterQueue("a")

	snapshot.WithChargedUsage(func() {
		snapshot.AddUsage(cqSnapshot, cqSnapshot.Workloads[workload.Key(&shrunk)].Usage())
	})

	if got := cqSnapshot.ResourceNode.Usage[cpuInDefault]; got.CmpInt64(4000) != 0 {
		t.Errorf("Usage after a write in the charged view is %v, want 4000m", got)
	}
}
