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

	corev1 "k8s.io/api/core/v1"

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

// TestPartialPreemptionPodSetMultiKueue covers a Workload whose Pods run on a MultiKueue worker
// cluster. The worker's own copy carries the MultiKueue origin label, but the manager's copy does
// not: it names the worker cluster in status.clusterName instead. Shrinking the manager's copy
// releases quota that no Pod gives back, because the worker keeps every Pod it was admitted for,
// so a Workload that runs on a worker cluster is evicted whole.
func TestPartialPreemptionPodSetMultiKueue(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.PartialPreemption, true)
	cases := map[string]struct {
		mutate func(*kueue.Workload)
		want   kueue.PodSetReference
	}{
		"not dispatched by MultiKueue": {
			mutate: func(*kueue.Workload) {},
			want:   "main",
		},
		"worker's copy of a dispatched Workload": {
			mutate: func(wl *kueue.Workload) {
				if wl.Labels == nil {
					wl.Labels = make(map[string]string, 1)
				}
				wl.Labels[kueue.MultiKueueOriginLabel] = "manager"
			},
		},
		"manager's copy of a dispatched Workload": {
			mutate: func(wl *kueue.Workload) {
				worker := "worker-1"
				wl.Status.ClusterName = &worker
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			wl := utiltestingapi.MakeWorkload("wl", "ns").
				Annotation(constants.PartialPreemptionAnnotation, "true").
				PodSets(*utiltestingapi.MakePodSet("main", 10).
					Request(corev1.ResourceCPU, "1").
					PartialPreemptionMinRetainedCount(4).
					Obj()).
				Obj()
			tc.mutate(wl)
			requests := []PodSetResources{{Name: "main", Count: 10}}

			got, ok := PartialPreemptionPodSet(wl, requests)
			if wantOk := tc.want != ""; got != tc.want || ok != wantOk {
				t.Errorf("PartialPreemptionPodSet() = (%q, %t), want (%q, %t)", got, ok, tc.want, wantOk)
			}
		})
	}
}
