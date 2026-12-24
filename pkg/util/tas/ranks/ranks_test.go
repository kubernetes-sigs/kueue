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

package ranks

import (
	"errors"
	"maps"
	"testing"

	"github.com/google/go-cmp/cmp"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utilpod "sigs.k8s.io/kueue/pkg/util/pod"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

func TestResolveOffset(t *testing.T) {
	basePod := testingpod.MakePod("pod", "ns")
	cases := map[string]struct {
		pods        []*corev1.Pod
		groupOffset int32
		want        int32
		wantErr     error
	}{
		"empty pods returns group offset": {
			groupOffset: 2,
			want:        2,
		},
		"pod without offset annotation returns group offset": {
			pods:        []*corev1.Pod{basePod.Clone().Obj()},
			groupOffset: 2,
			want:        2,
		},
		"pod with offset annotation overrides group offset": {
			pods: []*corev1.Pod{
				basePod.Clone().Annotation(kueue.PodIndexOffsetAnnotation, "0").Obj(),
			},
			groupOffset: 2,
			want:        0,
		},
		"pod with invalid offset annotation returns parse error": {
			pods: []*corev1.Pod{
				basePod.Clone().Annotation(kueue.PodIndexOffsetAnnotation, "not-an-int").Obj(),
			},
			groupOffset: 2,
			wantErr:     ErrParseOffsetAnnotation,
		},
		"pod with out-of-range offset annotation returns parse error": {
			pods: []*corev1.Pod{
				basePod.Clone().Annotation(kueue.PodIndexOffsetAnnotation, "2147483648").Obj(),
			},
			groupOffset: 2,
			wantErr:     ErrParseOffsetAnnotation,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := resolveOffset(tc.pods, tc.groupOffset)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("resolveOffset() error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("resolveOffset() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestReadRanksForLabels(t *testing.T) {
	basePod := testingpod.MakePod("pod", "ns")
	psReq := &kueue.PodSetTopologyRequest{
		PodIndexLabel: new(batchv1.JobCompletionIndexAnnotation),
	}

	cases := map[string]struct {
		psa         kueue.PodSetAssignment
		pods        []*corev1.Pod
		groupOffset int32
		wantRanks   map[int]string
		wantErr     error
	}{
		"applies PodIndexOffsetAnnotation override": {
			psa: kueue.PodSetAssignment{Name: "workers", Count: new(int32(2))},
			pods: []*corev1.Pod{
				basePod.Clone().Name("p0").Annotation(kueue.PodIndexOffsetAnnotation, "0").
					Label(batchv1.JobCompletionIndexAnnotation, "0").Obj(),
			},
			groupOffset: 1,
			wantRanks:   map[int]string{0: "p0"},
		},
		"invalid PodIndexOffsetAnnotation returns ErrParseOffsetAnnotation": {
			psa: kueue.PodSetAssignment{Name: "workers", Count: new(int32(2))},
			pods: []*corev1.Pod{
				basePod.Clone().Name("p0").Annotation(kueue.PodIndexOffsetAnnotation, "bad").
					Label(batchv1.JobCompletionIndexAnnotation, "0").Obj(),
			},
			wantErr: ErrParseOffsetAnnotation,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ReadRanksForLabels(&tc.psa, tc.pods, psReq, tc.groupOffset)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ReadRanksForLabels() error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			gotNames := make(map[int]string, len(got))
			for rank, pod := range got {
				gotNames[rank] = pod.Name
			}
			if !maps.Equal(gotNames, tc.wantRanks) {
				t.Errorf("ReadRanksForLabels() = %v, want %v", gotNames, tc.wantRanks)
			}
		})
	}
}

func TestIndexesForPod(t *testing.T) {
	const subGroupLabel = "subgroup-index"
	basePod := testingpod.MakePod("pod", "ns")
	indexOnly := &kueue.PodSetTopologyRequest{
		PodIndexLabel: new(batchv1.JobCompletionIndexAnnotation),
	}
	withSubGroup := &kueue.PodSetTopologyRequest{
		PodIndexLabel:      new(batchv1.JobCompletionIndexAnnotation),
		SubGroupIndexLabel: new(subGroupLabel),
		SubGroupCount:      new(int32(2)),
	}

	cases := map[string]struct {
		pod               *corev1.Pod
		psReq             *kueue.PodSetTopologyRequest
		wantPodIndex      int
		wantSubGroupIndex *int
		wantErr           error
	}{
		"reads the pod index": {
			pod:          basePod.Clone().Label(batchv1.JobCompletionIndexAnnotation, "3").Obj(),
			psReq:        indexOnly,
			wantPodIndex: 3,
		},
		"reads the pod index and the sub-group index": {
			pod: basePod.Clone().Label(batchv1.JobCompletionIndexAnnotation, "3").
				Label(subGroupLabel, "1").Obj(),
			psReq:             withSubGroup,
			wantPodIndex:      3,
			wantSubGroupIndex: new(1),
		},
		"missing pod index label": {
			pod:     basePod.Clone().Obj(),
			psReq:   indexOnly,
			wantErr: utilpod.ErrLabelNotFound,
		},
		"missing sub-group index label": {
			pod:     basePod.Clone().Label(batchv1.JobCompletionIndexAnnotation, "3").Obj(),
			psReq:   withSubGroup,
			wantErr: utilpod.ErrLabelNotFound,
		},
		"sub-group index not below SubGroupCount": {
			pod: basePod.Clone().Label(batchv1.JobCompletionIndexAnnotation, "3").
				Label(subGroupLabel, "2").Obj(),
			psReq:   withSubGroup,
			wantErr: utilpod.ErrValidation,
		},
		"SubGroupCount unset": {
			pod: basePod.Clone().Label(batchv1.JobCompletionIndexAnnotation, "3").
				Label(subGroupLabel, "0").Obj(),
			psReq: &kueue.PodSetTopologyRequest{
				PodIndexLabel:      new(batchv1.JobCompletionIndexAnnotation),
				SubGroupIndexLabel: new(subGroupLabel),
			},
			wantErr: ErrInvalidSubGroupCount,
		},
		"SubGroupCount is zero": {
			pod: basePod.Clone().Label(batchv1.JobCompletionIndexAnnotation, "3").
				Label(subGroupLabel, "0").Obj(),
			psReq: &kueue.PodSetTopologyRequest{
				PodIndexLabel:      new(batchv1.JobCompletionIndexAnnotation),
				SubGroupIndexLabel: new(subGroupLabel),
				SubGroupCount:      new(int32(0)),
			},
			wantErr: ErrInvalidSubGroupCount,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gotPodIndex, gotSubGroupIndex, err := IndexesForPod(tc.pod, tc.psReq)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("IndexesForPod() error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if diff := cmp.Diff(tc.wantPodIndex, gotPodIndex); diff != "" {
				t.Errorf("Unexpected pod index (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantSubGroupIndex, gotSubGroupIndex); diff != "" {
				t.Errorf("Unexpected sub-group index (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestPodSetRankOffsets(t *testing.T) {
	cases := map[string]struct {
		psas                    []kueue.PodSetAssignment
		psNameToTopologyRequest map[kueue.PodSetReference]*kueue.PodSetTopologyRequest
		want                    map[kueue.PodSetReference]int32
	}{
		"single PodSet without a group": {
			psas: []kueue.PodSetAssignment{utiltestingapi.MakePodSetAssignment("main").Count(4).Obj()},
			want: map[kueue.PodSetReference]int32{"main": 0},
		},
		"independent members keep local ranks even when one has a single replica": {
			psas: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("first").Count(1).Obj(),
				utiltestingapi.MakePodSetAssignment("second").Count(4).Obj(),
			},
			psNameToTopologyRequest: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				"first":  {PodSetGroupName: new("group"), PodSetGroupRequiredTopology: new("example.org/zone")},
				"second": {PodSetGroupName: new("group"), PodSetGroupRequiredTopology: new("example.org/zone")},
			},
			want: map[kueue.PodSetReference]int32{"first": 0, "second": 0},
		},
		"independent sixteen and four members keep local ranks": {
			psas: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("first").Count(16).Obj(),
				utiltestingapi.MakePodSetAssignment("second").Count(4).Obj(),
			},
			psNameToTopologyRequest: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				"first":  {PodSetGroupName: new("group"), PodSetGroupRequiredTopology: new("example.org/zone")},
				"second": {PodSetGroupName: new("group"), PodSetGroupRequiredTopology: new("example.org/zone")},
			},
			want: map[kueue.PodSetReference]int32{"first": 0, "second": 0},
		},
		"multiple PodSets without groups get independent zero offsets": {
			psas: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("driver").Count(1).Obj(),
				utiltestingapi.MakePodSetAssignment("executor").Count(4).Obj(),
			},
			psNameToTopologyRequest: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				"driver":   {},
				"executor": {},
			},
			want: map[kueue.PodSetReference]int32{"driver": 0, "executor": 0},
		},
		"grouped leader and workers: workers offset by leader count": {
			psas: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("leader").Count(1).Obj(),
				utiltestingapi.MakePodSetAssignment("workers").Count(4).Obj(),
			},
			psNameToTopologyRequest: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				"leader":  {PodSetGroupName: new("lws-group")},
				"workers": {PodSetGroupName: new("lws-group")},
			},
			want: map[kueue.PodSetReference]int32{"leader": 0, "workers": 1},
		},
		"grouped PodSets listed larger-first: smaller still gets offset 0": {
			psas: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("workers").Count(4).Obj(),
				utiltestingapi.MakePodSetAssignment("leader").Count(1).Obj(),
			},
			psNameToTopologyRequest: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				"leader":  {PodSetGroupName: new("lws-group")},
				"workers": {PodSetGroupName: new("lws-group")},
			},
			want: map[kueue.PodSetReference]int32{"leader": 0, "workers": 1},
		},
		"grouped pair next to an independent PodSet": {
			psas: []kueue.PodSetAssignment{
				utiltestingapi.MakePodSetAssignment("leader").Count(1).Obj(),
				utiltestingapi.MakePodSetAssignment("workers").Count(4).Obj(),
				utiltestingapi.MakePodSetAssignment("main").Count(2).Obj(),
			},
			psNameToTopologyRequest: map[kueue.PodSetReference]*kueue.PodSetTopologyRequest{
				"leader":  {PodSetGroupName: new("lws-group")},
				"workers": {PodSetGroupName: new("lws-group")},
				"main":    {},
			},
			want: map[kueue.PodSetReference]int32{"leader": 0, "workers": 1, "main": 0},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := PodSetRankOffsets(tc.psas, tc.psNameToTopologyRequest); !maps.Equal(got, tc.want) {
				t.Errorf("PodSetRankOffsets() = %v, want %v", got, tc.want)
			}
		})
	}
}
