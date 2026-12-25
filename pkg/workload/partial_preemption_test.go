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

package workload

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/component-base/featuregate"
	"k8s.io/klog/v2"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestIsPartialPreemptionJob(t *testing.T) {
	cases := map[string]struct {
		gateEnabled bool
		wl          *kueue.Workload
		want        bool
	}{
		"gate off": {
			wl: utiltestingapi.MakeWorkload("wl", "ns").
				Annotation(constants.PartialPreemptionAnnotation, "true").
				Obj(),
		},
		"gate on, not annotated": {
			gateEnabled: true,
			wl:          utiltestingapi.MakeWorkload("wl", "ns").Obj(),
		},
		"gate on, annotated": {
			gateEnabled: true,
			wl: utiltestingapi.MakeWorkload("wl", "ns").
				Annotation(constants.PartialPreemptionAnnotation, "true").
				Obj(),
			want: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.PartialPreemption, tc.gateEnabled)
			if got := IsPartialPreemptionJob(tc.wl); got != tc.want {
				t.Errorf("IsPartialPreemptionJob() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestPartialPreemptionUsedCount(t *testing.T) {
	base := utiltestingapi.MakeWorkload("wl", "ns").
		Annotation(constants.PartialPreemptionAnnotation, "true").
		PodSets(*utiltestingapi.MakePodSet("main", 15).PartialPreemptionMinRetainedCount(10).Obj())
	assignment := func(count int32) *utiltestingapi.PodSetAssignmentWrapper {
		return utiltestingapi.MakePodSetAssignment("main").Count(count)
	}
	cases := map[string]struct {
		gateOff bool
		wl      *kueue.Workload
		want    int64
	}{
		"not admitted": {wl: base.Clone().Obj()},
		"disabled": {
			gateOff: true,
			wl:      base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(assignment(15).Obj()).Obj()).Obj(),
		},
		"eviction in progress": {
			wl: base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(assignment(15).Obj()).Obj()).EvictedAt(time.Now()).Obj(),
		},
		"partial admission": {
			wl:   base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(assignment(13).Obj()).Obj()).Obj(),
			want: 3,
		},
		"pending release above the floor": {
			wl:   base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(assignment(15).PartialPreemptionRetainedCount(12).Obj()).Obj()).Obj(),
			want: 2,
		},
		"pending release to the floor": {
			wl: base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(assignment(11).PartialPreemptionRetainedCount(10).Obj()).Obj()).Obj(),
		},
		"reclaimable Pods reduce usage below the retained count": {
			wl: base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(assignment(15).PartialPreemptionRetainedCount(12).Obj()).Obj()).
				ReclaimablePods(kueue.ReclaimablePod{Name: "main", Count: 4}).Obj(),
			want: 1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGatesDuringTest(t, map[featuregate.Feature]bool{
				features.PartialPreemption: !tc.gateOff,
				features.ReclaimablePods:   true,
			})
			info := NewInfo(klog.Background(), base.Clone().Admission(utiltestingapi.MakeAdmission("cq").PodSets(assignment(15).Obj()).Obj()).Obj())
			info.Update(klog.Background(), tc.wl)
			if diff := cmp.Diff(tc.want, info.PartialPreemptionUsedCount); diff != "" {
				t.Errorf("Unexpected remaining shrink capacity (-want,+got): %s", diff)
			}
		})
	}
}

func TestPreemptionRetainedCount(t *testing.T) {
	wl := utiltestingapi.MakeWorkload("wl", "ns").
		PodSets(*utiltestingapi.MakePodSet("main", 10).Request(corev1.ResourceCPU, "1").Obj()).
		Admission(utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment("main").
				Assignment(corev1.ResourceCPU, "default", "1").
				Count(10).
				PartialPreemptionRetainedCount(7).
				Obj()).
			Obj()).
		Obj()

	cases := map[string]struct {
		name      kueue.PodSetReference
		wantCount int32
		wantOk    bool
	}{
		"main with target": {
			name:      "main",
			wantCount: 7,
			wantOk:    true,
		},
		"missing podset": {
			name:      "missing",
			wantCount: 0,
			wantOk:    false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotCount, gotOk := PreemptionRetainedCount(wl, tc.name)
			if gotCount != tc.wantCount || gotOk != tc.wantOk {
				t.Errorf("PreemptionRetainedCount(%q) = (%d, %t), want (%d, %t)", tc.name, gotCount, gotOk, tc.wantCount, tc.wantOk)
			}
		})
	}
}

func TestHasPendingPreemptionRetainedCount(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)

	// The active release path lowers spec.Count (synced from job parallelism) and/or reports
	// reclaimable pods; the effective count is spec.Count minus reclaimable pods.
	baseWl := utiltestingapi.MakeWorkload("wl", "ns").
		Annotation(constants.PartialPreemptionAnnotation, "true")
	executor := utiltestingapi.MakePodSet("executor", 5).
		Request(corev1.ResourceCPU, "1").
		SetMinimumCount(1)

	cases := map[string]struct {
		reclaimablePodsGate bool
		workload            *kueue.Workload
		want                bool
	}{
		"no admission": {
			workload: baseWl.Clone().
				PodSets(*executor.Clone().Obj()).
				Obj(),
		},
		"admission without target": {
			workload: baseWl.Clone().
				PodSets(*executor.Clone().Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment("executor").
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(5).
						Obj()).
					Obj()).
				Obj(),
		},
		"target above spec": {
			workload: baseWl.Clone().
				PodSets(*executor.Clone().Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment("executor").
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(5).
						PartialPreemptionRetainedCount(2).
						Obj()).
					Obj()).
				Obj(),
			want: true,
		},
		"spec lowered to target": {
			workload: baseWl.Clone().
				PodSets(*executor.Clone().Count(2).Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment("executor").
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(2).
						PartialPreemptionRetainedCount(2).
						Obj()).
					Obj()).
				Obj(),
		},
		"reclaimable reaches target": {
			reclaimablePodsGate: true,
			workload: baseWl.Clone().
				PodSets(*executor.Clone().Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment("executor").
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(5).
						PartialPreemptionRetainedCount(2).
						Obj()).
					Obj()).
				ReclaimablePods(kueue.ReclaimablePod{Name: "executor", Count: 3}).
				Obj(),
		},
		"reclaimable above target": {
			reclaimablePodsGate: true,
			workload: baseWl.Clone().
				PodSets(*executor.Clone().Obj()).
				Admission(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment("executor").
						Assignment(corev1.ResourceCPU, "default", "1").
						Count(5).
						PartialPreemptionRetainedCount(2).
						Obj()).
					Obj()).
				ReclaimablePods(kueue.ReclaimablePod{Name: "executor", Count: 1}).
				Obj(),
			want: true,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ReclaimablePods, tc.reclaimablePodsGate)
			if got := HasPendingPreemptionRetainedCount(tc.workload); got != tc.want {
				t.Fatalf("HasPendingPreemptionRetainedCount() = %t, want %t", got, tc.want)
			}
		})
	}
}
