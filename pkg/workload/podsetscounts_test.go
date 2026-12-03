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

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func testPodSet(name string, count int32) kueue.PodSet {
	return kueue.PodSet{
		Name:  kueue.NewPodSetReference(name),
		Count: count,
	}
}

func TestExtractPodSetCounts(t *testing.T) {
	type args struct {
		podSets []kueue.PodSet
	}

	tests := map[string]struct {
		args args
		want PodSetsCounts
	}{
		"EmptyPodSets": {},
		"SinglePodSet": {
			args: args{
				podSets: []kueue.PodSet{testPodSet("test", 10)},
			},
			want: PodSetsCounts{
				"test": 10,
			},
		},
		"MultiplePodSets": {
			args: args{
				podSets: []kueue.PodSet{testPodSet("test-a", 10), testPodSet("test-b", 11)},
			},
			want: PodSetsCounts{
				"test-a": 10,
				"test-b": 11,
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(ExtractPodSetCounts(tt.args.podSets), tt.want); diff != "" {
				t.Errorf("ExtractPodSetCounts() got(-),want(+): %s", diff)
			}
		})
	}
}

func TestExtractGrantedPodSetCounts(t *testing.T) {
	tests := map[string]struct {
		podSets           []kueue.PodSet
		podSetsAssignment []kueue.PodSetAssignment
		wantGranted       PodSetsCounts
	}{
		"EmptyPodSets": {
			wantGranted: PodSetsCounts{},
		},
		"SinglePodSetAssignment": {
			podSets: []kueue.PodSet{
				{Name: kueue.NewPodSetReference("test"), Count: 20},
			},
			podSetsAssignment: []kueue.PodSetAssignment{
				{
					Name:  kueue.NewPodSetReference("test"),
					Count: new(int32(10)),
				},
			},
			wantGranted: PodSetsCounts{
				"test": 10,
			},
		},
		"MultiplePodSetAssignments": {
			podSets: []kueue.PodSet{
				{Name: kueue.NewPodSetReference("test-a"), Count: 20},
				{Name: kueue.NewPodSetReference("test-b"), Count: 25},
			},
			podSetsAssignment: []kueue.PodSetAssignment{
				{
					Name:  kueue.NewPodSetReference("test-a"),
					Count: new(int32(10)),
				},
				{
					Name:  kueue.NewPodSetReference("test-b"),
					Count: new(int32(11)),
				},
			},
			wantGranted: PodSetsCounts{
				"test-a": 10,
				"test-b": 11,
			},
		},
		"WorkloadAfterScaleDown": {
			podSets: []kueue.PodSet{
				{Name: kueue.NewPodSetReference("test-a"), Count: 10},
				{Name: kueue.NewPodSetReference("test-b"), Count: 11},
			},
			podSetsAssignment: []kueue.PodSetAssignment{
				{Name: kueue.NewPodSetReference("test-a"), Count: new(int32(20))},
				{Name: kueue.NewPodSetReference("test-b"), Count: new(int32(25))},
			},
			wantGranted: PodSetsCounts{
				"test-a": 10,
				"test-b": 11,
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			wl := &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: tt.podSets,
				},
				Status: kueue.WorkloadStatus{
					Admission: &kueue.Admission{
						PodSetAssignments: tt.podSetsAssignment,
					},
				},
			}
			if diff := cmp.Diff(ExtractGrantedPodSetCounts(wl), tt.wantGranted); diff != "" {
				t.Errorf("ExtractPodSetAssignmentsCounts() got(-),want(+): %s", diff)
			}
		})
	}
}

func TestExtractGrantedPodSetCountsAfterReclaim(t *testing.T) {
	tests := map[string]struct {
		podSets        []kueue.PodSet
		admission      *kueue.Admission
		reclaimable    []kueue.ReclaimablePod
		reclaimGateOff bool
		want           PodSetsCounts
	}{
		"NoAdmission": {
			podSets: []kueue.PodSet{testPodSet("test", 3)},
			want:    nil,
		},
		"FullGrantNoReclaim": {
			podSets: []kueue.PodSet{testPodSet("test", 3)},
			admission: &kueue.Admission{PodSetAssignments: []kueue.PodSetAssignment{
				{Name: "test", Count: new(int32(3))},
			}},
			want: PodSetsCounts{"test": 3},
		},
		"PartialGrant": {
			podSets: []kueue.PodSet{testPodSet("test", 5)},
			admission: &kueue.Admission{PodSetAssignments: []kueue.PodSetAssignment{
				{Name: "test", Count: new(int32(3))},
			}},
			want: PodSetsCounts{"test": 3},
		},
		"ReclaimedPodsReduceTheGrant": {
			podSets: []kueue.PodSet{testPodSet("test", 3)},
			admission: &kueue.Admission{PodSetAssignments: []kueue.PodSetAssignment{
				{Name: "test", Count: new(int32(3))},
			}},
			reclaimable: []kueue.ReclaimablePod{{Name: "test", Count: 1}},
			want:        PodSetsCounts{"test": 2},
		},
		"PartialGrantAlreadyBelowReclaimedCount": {
			// granted 2 of 5, 1 reclaimed: after-reclaim count is 4, so the
			// smaller grant wins.
			podSets: []kueue.PodSet{testPodSet("test", 5)},
			admission: &kueue.Admission{PodSetAssignments: []kueue.PodSetAssignment{
				{Name: "test", Count: new(int32(2))},
			}},
			reclaimable: []kueue.ReclaimablePod{{Name: "test", Count: 1}},
			want:        PodSetsCounts{"test": 2},
		},
		"InPlaceScaleDown": {
			// admitted for 4, spec scaled down to 2: the stale assignment is
			// capped by the current spec.
			podSets: []kueue.PodSet{testPodSet("test", 2)},
			admission: &kueue.Admission{PodSetAssignments: []kueue.PodSetAssignment{
				{Name: "test", Count: new(int32(4))},
			}},
			want: PodSetsCounts{"test": 2},
		},
		"InPlaceScaleDownWithReclaim": {
			podSets: []kueue.PodSet{testPodSet("test", 2)},
			admission: &kueue.Admission{PodSetAssignments: []kueue.PodSetAssignment{
				{Name: "test", Count: new(int32(4))},
			}},
			reclaimable: []kueue.ReclaimablePod{{Name: "test", Count: 1}},
			want:        PodSetsCounts{"test": 1},
		},
		"ReclaimExceedingCountClampsToZero": {
			podSets: []kueue.PodSet{testPodSet("test", 2)},
			admission: &kueue.Admission{PodSetAssignments: []kueue.PodSetAssignment{
				{Name: "test", Count: new(int32(2))},
			}},
			reclaimable: []kueue.ReclaimablePod{{Name: "test", Count: 5}},
			want:        PodSetsCounts{"test": 0},
		},
		"MultiplePodSetsReclaimOnlyOne": {
			podSets: []kueue.PodSet{testPodSet("head", 1), testPodSet("workers", 4)},
			admission: &kueue.Admission{PodSetAssignments: []kueue.PodSetAssignment{
				{Name: "head", Count: new(int32(1))},
				{Name: "workers", Count: new(int32(4))},
			}},
			reclaimable: []kueue.ReclaimablePod{{Name: "workers", Count: 2}},
			want:        PodSetsCounts{"head": 1, "workers": 2},
		},
		"ReclaimablePodsFeatureDisabledIgnoresReclaim": {
			podSets: []kueue.PodSet{testPodSet("test", 3)},
			admission: &kueue.Admission{PodSetAssignments: []kueue.PodSetAssignment{
				{Name: "test", Count: new(int32(3))},
			}},
			reclaimable:    []kueue.ReclaimablePod{{Name: "test", Count: 1}},
			reclaimGateOff: true,
			want:           PodSetsCounts{"test": 3},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ReclaimablePods, !tt.reclaimGateOff)
			wl := &kueue.Workload{
				Spec: kueue.WorkloadSpec{PodSets: tt.podSets},
				Status: kueue.WorkloadStatus{
					Admission:       tt.admission,
					ReclaimablePods: tt.reclaimable,
				},
			}
			if diff := cmp.Diff(tt.want, ExtractGrantedPodSetCountsAfterReclaim(wl)); diff != "" {
				t.Errorf("ExtractGrantedPodSetCountsAfterReclaim() (-want,+got): %s", diff)
			}
		})
	}
}

func TestExtractPodSetCountsFromWorkload(t *testing.T) {
	type args struct {
		workload *kueue.Workload
	}
	tests := map[string]struct {
		args args
		want PodSetsCounts
	}{
		"EmptyPodSets": {
			args: args{
				workload: &kueue.Workload{},
			},
			want: nil,
		},
		"SinglePodSet": {
			args: args{
				workload: &kueue.Workload{
					Spec: kueue.WorkloadSpec{PodSets: []kueue.PodSet{testPodSet("test", 10)}},
				},
			},
			want: PodSetsCounts{
				"test": 10,
			},
		},
		"MultiplePodSets": {
			args: args{
				workload: &kueue.Workload{
					Spec: kueue.WorkloadSpec{PodSets: []kueue.PodSet{
						testPodSet("test-a", 10),
						testPodSet("test-b", 11),
					}},
				},
			},
			want: PodSetsCounts{
				"test-a": 10,
				"test-b": 11,
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if diff := cmp.Diff(ExtractPodSetCountsFromWorkload(tt.args.workload), tt.want); diff != "" {
				t.Errorf("ExtractPodSetCountsFromWorkload() got(-),want(+): %s", diff)
			}
		})
	}
}

func TestApplyPodSetCounts(t *testing.T) {
	type args struct {
		wl     *kueue.Workload
		counts PodSetsCounts
	}
	tests := map[string]struct {
		args args
		want *kueue.Workload
	}{
		"EdgeCase_EmptyWorkloadPodsSets": {
			args: args{
				wl: &kueue.Workload{},
				counts: PodSetsCounts{
					"test": 10,
				},
			},
			want: &kueue.Workload{},
		},
		"EdgeCase_EmptyPodsSetsCounts": {
			args: args{
				wl: &kueue.Workload{
					Spec: kueue.WorkloadSpec{
						PodSets: []kueue.PodSet{
							{
								Name:  "test-a",
								Count: 10,
							},
						},
					},
				},
			},
			want: &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						{
							Name:  "test-a",
							Count: 10,
						},
					},
				},
			},
		},
		"ApplyCounts": {
			args: args{
				wl: &kueue.Workload{
					Spec: kueue.WorkloadSpec{
						PodSets: []kueue.PodSet{
							{Name: "test-a", Count: 10},
							{Name: "test-b", Count: 11},
						},
					},
				},
				counts: PodSetsCounts{
					"test-a": 20,
					"test-b": 2,
				},
			},
			want: &kueue.Workload{
				Spec: kueue.WorkloadSpec{
					PodSets: []kueue.PodSet{
						{Name: "test-a", Count: 20},
						{Name: "test-b", Count: 2},
					},
				},
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ApplyPodSetCounts(tc.args.wl, tc.args.counts)
			if diff := cmp.Diff(tc.want, tc.args.wl); diff != "" {
				t.Errorf("ApplyPodSetCounts() (-want,+got): %s", diff)
			}
		})
	}
}

func TestApplyWorkloadSliceCounts(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
	now := time.Now()
	elasticWorkload := utiltestingapi.MakeWorkload("elastic", "test").
		Annotation(constants.ElasticJobAnnotation, "true").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").Obj(), now).
		AdmittedAt(true, now)
	pendingElasticWorkload := utiltestingapi.MakeWorkload("elastic", "test").
		Annotation(constants.ElasticJobAnnotation, "true")
	reservedElasticWorkload := pendingElasticWorkload.Clone().
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").PodSets(
			utiltestingapi.MakePodSetAssignment("shrink-above-minimum").Count(4).Obj(),
			utiltestingapi.MakePodSetAssignment("shrink-below-minimum").Count(4).Obj(),
			utiltestingapi.MakePodSetAssignment("unchanged").Count(4).Obj(),
		).Obj(), now)

	type args struct {
		wl     *kueue.Workload
		counts PodSetsCounts
	}
	tests := map[string]struct {
		args        args
		gateEnabled bool
		strategy    string
		want        *kueue.Workload
	}{
		"cap floors only when necessary": {
			args: args{
				wl: elasticWorkload.Clone().PodSets(
					kueue.PodSet{Name: "shrink-below-floor", Count: 4, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(4))}},
					kueue.PodSet{Name: "shrink-above-floor", Count: 4, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(2))}},
					kueue.PodSet{Name: "shrink-to-zero", Count: 4, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(4))}},
				).Obj(),
				counts: PodSetsCounts{
					"shrink-below-floor": 1,
					"shrink-above-floor": 3,
					"shrink-to-zero":     0,
				},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want: elasticWorkload.Clone().PodSets(
				kueue.PodSet{Name: "shrink-below-floor", Count: 1, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(1))}},
				kueue.PodSet{Name: "shrink-above-floor", Count: 3, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(2))}},
				kueue.PodSet{Name: "shrink-to-zero", Count: 0, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(0))}},
			).Obj(),
		},
		"keep a reserved admitted workload floorless on scale-down": {
			args: args{
				wl: elasticWorkload.Clone().PodSets(
					kueue.PodSet{Name: "workers", Count: 4},
					kueue.PodSet{Name: "head", Count: 1},
				).Obj(),
				counts: PodSetsCounts{"workers": 1, "head": 1},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want: elasticWorkload.Clone().PodSets(
				kueue.PodSet{Name: "workers", Count: 1},
				kueue.PodSet{Name: "head", Count: 1},
			).Obj(),
		},
		"cap reserved legacy minimums while waiting for admission checks": {
			args: args{
				wl: reservedElasticWorkload.Clone().
					PodSets(
						kueue.PodSet{Name: "shrink-above-minimum", Count: 4, MinCount: new(int32(1))},
						kueue.PodSet{Name: "shrink-below-minimum", Count: 4, MinCount: new(int32(3))},
						kueue.PodSet{Name: "unchanged", Count: 4, MinCount: new(int32(1))},
					).
					Obj(),
				counts: PodSetsCounts{"shrink-above-minimum": 3, "shrink-below-minimum": 2, "unchanged": 4},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want: reservedElasticWorkload.Clone().
				PodSets(
					kueue.PodSet{Name: "shrink-above-minimum", Count: 3, MinCount: new(int32(1))},
					kueue.PodSet{Name: "shrink-below-minimum", Count: 2, MinCount: new(int32(2))},
					kueue.PodSet{Name: "unchanged", Count: 4, MinCount: new(int32(1))},
				).
				Obj(),
		},
		"no floor with partial scale-up disabled": {
			args: args{
				wl: elasticWorkload.Clone().PodSets(
					kueue.PodSet{Name: "workers", Count: 4},
				).Obj(),
				counts: PodSetsCounts{"workers": 1},
			},
			want: elasticWorkload.Clone().PodSets(
				kueue.PodSet{Name: "workers", Count: 1},
			).Obj(),
		},
		"cap the floor of a pending scale-up slice": {
			args: args{
				wl: pendingElasticWorkload.Clone().
					Annotation(constants.WorkloadSliceReplacementForAnnotation, "test/old-slice").
					PodSets(kueue.PodSet{Name: "workers", Count: 10, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(5))}}).
					Obj(),
				counts: PodSetsCounts{"workers": 2},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want: pendingElasticWorkload.Clone().
				Annotation(constants.WorkloadSliceReplacementForAnnotation, "test/old-slice").
				PodSets(kueue.PodSet{Name: "workers", Count: 2, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(2))}}).
				Obj(),
		},
		"cap the floor of a reserved scale-up slice waiting for admission checks": {
			args: args{
				wl: pendingElasticWorkload.Clone().
					Annotation(constants.WorkloadSliceReplacementForAnnotation, "test/old-slice").
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").Obj(), now).
					PodSets(kueue.PodSet{Name: "workers", Count: 8, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(2))}}).
					Obj(),
				counts: PodSetsCounts{"workers": 1},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want: pendingElasticWorkload.Clone().
				Annotation(constants.WorkloadSliceReplacementForAnnotation, "test/old-slice").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cluster-queue").Obj(), now).
				PodSets(kueue.PodSet{Name: "workers", Count: 1, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(1))}}).
				Obj(),
		},
		"growth after a zero-second admission keeps the prior target": {
			args: args{
				wl:     pendingElasticWorkload.Clone().PastAdmittedTime(0).PodSets(kueue.PodSet{Name: "workers", Count: 1}).Obj(),
				counts: PodSetsCounts{"workers": 4},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want:        pendingElasticWorkload.Clone().PastAdmittedTime(0).PodSets(kueue.PodSet{Name: "workers", Count: 4, MinCount: new(int32(1))}).Obj(),
		},
		"subsequent growth after eviction keeps the stored floor": {
			args: args{
				wl:     pendingElasticWorkload.Clone().PastAdmittedTime(0).PodSets(kueue.PodSet{Name: "workers", Count: 4, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(1))}}).Obj(),
				counts: PodSetsCounts{"workers": 6},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want: pendingElasticWorkload.Clone().
				PastAdmittedTime(0).
				PodSets(kueue.PodSet{Name: "workers", Count: 6, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(1))}}).
				Obj(),
		},
		"shrink below past admission lowers the floor": {
			args: args{
				wl:     pendingElasticWorkload.Clone().PastAdmittedTime(3).PodSets(kueue.PodSet{Name: "workers", Count: 4}).Obj(),
				counts: PodSetsCounts{"workers": 2},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want:        pendingElasticWorkload.Clone().PastAdmittedTime(3).PodSets(kueue.PodSet{Name: "workers", Count: 2, MinCount: new(int32(2))}).Obj(),
		},
		"eviction before checks pass keeps initial admission atomic": {
			args: args{
				wl:     pendingElasticWorkload.Clone().EvictedAt(now).PodSets(kueue.PodSet{Name: "workers", Count: 1}).Obj(),
				counts: PodSetsCounts{"workers": 4},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want:        pendingElasticWorkload.Clone().EvictedAt(now).PodSets(kueue.PodSet{Name: "workers", Count: 4}).Obj(),
		},
		"pending initial legacy minimum tracks growth": {
			args: args{
				wl:     pendingElasticWorkload.Clone().PodSets(kueue.PodSet{Name: "workers", Count: 1, MinCount: new(int32(1))}).Obj(),
				counts: PodSetsCounts{"workers": 4},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want:        pendingElasticWorkload.Clone().PodSets(kueue.PodSet{Name: "workers", Count: 4, MinCount: new(int32(4))}).Obj(),
		},
		"resize preserves previous admission's lowered legacy minimum": {
			args: args{
				wl:     pendingElasticWorkload.Clone().PastAdmittedTime(0).PodSets(kueue.PodSet{Name: "workers", Count: 4, MinCount: new(int32(1))}).Obj(),
				counts: PodSetsCounts{"workers": 6},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want:        pendingElasticWorkload.Clone().PastAdmittedTime(0).PodSets(kueue.PodSet{Name: "workers", Count: 6, MinCount: new(int32(1))}).Obj(),
		},
		"no floor for a pending initial workload": {
			args: args{
				wl: pendingElasticWorkload.Clone().
					PodSets(kueue.PodSet{Name: "workers", Count: 4}).
					Obj(),
				counts: PodSetsCounts{"workers": 1},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want: pendingElasticWorkload.Clone().
				PodSets(kueue.PodSet{Name: "workers", Count: 1}).
				Obj(),
		},
		"no floor on scale-up before first admission": {
			args: args{
				wl: pendingElasticWorkload.Clone().
					PodSets(kueue.PodSet{Name: "workers", Count: 1}).
					Obj(),
				counts: PodSetsCounts{"workers": 4},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyPartial,
			want: pendingElasticWorkload.Clone().
				PodSets(kueue.PodSet{Name: "workers", Count: 4}).
				Obj(),
		},
		"removing the partial strategy still caps existing floors on shrink": {
			args: args{
				wl: elasticWorkload.Clone().PodSets(
					kueue.PodSet{Name: "legacy", Count: 4, MinCount: new(int32(4))},
					kueue.PodSet{Name: "typed", Count: 4, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(4))}},
					kueue.PodSet{Name: "no-floor", Count: 4},
				).Obj(),
				counts: PodSetsCounts{"legacy": 2, "typed": 2, "no-floor": 2},
			},
			gateEnabled: true,
			want: elasticWorkload.Clone().PodSets(
				kueue.PodSet{Name: "legacy", Count: 2, MinCount: new(int32(2))},
				kueue.PodSet{Name: "typed", Count: 2, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(2))}},
				kueue.PodSet{Name: "no-floor", Count: 2},
			).Obj(),
		},
		"atomic strategy keeps an admitted slice without a floor": {
			args: args{
				wl:     elasticWorkload.Clone().PodSets(kueue.PodSet{Name: "workers", Count: 4}).Obj(),
				counts: PodSetsCounts{"workers": 1},
			},
			gateEnabled: true,
			strategy:    constants.ElasticJobScaleUpStrategyAtomic,
			want:        elasticWorkload.Clone().PodSets(kueue.PodSet{Name: "workers", Count: 1}).Obj(),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, tt.gateEnabled)
			ApplyWorkloadSliceCounts(tt.args.wl, tt.args.counts, tt.strategy)
			if diff := cmp.Diff(tt.want, tt.args.wl); diff != "" {
				t.Errorf("ApplyWorkloadSliceCounts() (-want,+got): %s", diff)
			}
		})
	}
}

func TestPartialScaleUpFloorAcrossGateToggle(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
	cases := map[string]kueue.PodSet{
		"legacy minimum": {Name: "workers", Count: 4, MinCount: new(int32(4))},
		"typed floor":    {Name: "workers", Count: 4, PartialScaleUp: &kueue.PodSetPartialScaleUp{MinCount: new(int32(4))}},
	}
	for name, ps := range cases {
		t.Run(name, func(t *testing.T) {
			wl := utiltestingapi.MakeWorkload("elastic", "ns").Annotation(constants.ElasticJobAnnotation, "true").
				PastAdmittedTime(0).PodSets(ps).Obj()
			t.Run("shrink then grow while disabled", func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, false)
				ApplyWorkloadSliceCounts(wl, PodSetsCounts{"workers": 1}, constants.ElasticJobScaleUpStrategyPartial)
				ApplyWorkloadSliceCounts(wl, PodSetsCounts{"workers": 4}, constants.ElasticJobScaleUpStrategyPartial)
				stored := wl.Spec.PodSets[0]
				if (stored.MinCount != nil) != (ps.MinCount != nil) || (stored.PartialScaleUp != nil) != (ps.PartialScaleUp != nil) {
					t.Errorf("resize changed the stored floor encoding")
				}
				if floor := PartialScaleUpFloor(wl, &wl.Spec.PodSets[0]); floor != nil {
					t.Errorf("disabled floor = %v, want nil", *floor)
				}
				if floor := PartialScaleUpFloorAfterResize(wl, &wl.Spec.PodSets[0], 2); floor != nil {
					t.Errorf("disabled floor after resize = %v, want nil", *floor)
				}
			})
			features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp, true)
			if diff := cmp.Diff(new(int32(1)), PartialScaleUpFloor(wl, &wl.Spec.PodSets[0])); diff != "" {
				t.Errorf("re-enabled floor (-want,+got): %s", diff)
			}
		})
	}
}

func TestPodSetsCounts_HasFewerReplicasThan(t *testing.T) {
	type args struct {
		in PodSetsCounts
	}
	tests := map[string]struct {
		c    PodSetsCounts
		args args
		want bool
	}{
		"HasFewer": {
			c: PodSetsCounts{
				"test-a": 11,
				"test-b": 2,
			},
			args: args{
				in: PodSetsCounts{
					"test-a": 10,
					"test-b": 20,
				},
			},
			want: true,
		},
		"DoesNotHaveFewer": {
			c: PodSetsCounts{
				"test-a": 11,
				"test-b": 2,
			},
			args: args{
				in: PodSetsCounts{
					"test-a": 10,
					"test-b": 2,
				},
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := tt.c.HasFewerReplicasThan(tt.args.in); got != tt.want {
				t.Errorf("HasFewerReplicasThan() = %v, want %v", got, tt.want)
			}
		})
	}
}
