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
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	simmocks "sigs.k8s.io/kueue/internal/mocks/cache/scheduler/simulator"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
)

func TestNativeNodeEvaluatorReadyNodes(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	nReady := testingnode.MakeNode("n-ready").Ready().Obj()
	nUnschedulable := testingnode.MakeNode("n-unschedulable").Ready().Unschedulable().Obj()
	nNotReady := testingnode.MakeNode("n-not-ready").NotReady().Obj()

	type candidateSpec struct {
		id           utiltas.TopologyDomainID
		node         *corev1.Node
		expectScored bool
	}

	cases := map[string]struct {
		nodesSnapshot  *nodesSnapshot
		candidates     []candidateSpec
		wantIDs        []utiltas.TopologyDomainID
		wantTotalNodes int
	}{
		"excludes unschedulable and not-ready nodes without counting them in TotalNodes": {
			nodesSnapshot: &nodesSnapshot{unschedulableOrNotReadyNodes: sets.New("n-unschedulable", "n-not-ready")},
			candidates: []candidateSpec{
				{id: "n-ready", node: nReady, expectScored: true},
				{id: "n-unschedulable", node: nUnschedulable},
				{id: "n-not-ready", node: nNotReady},
			},
			wantIDs:        []utiltas.TopologyDomainID{"n-ready"},
			wantTotalNodes: 1,
		},
		"keeps non-leaf nil-node candidates regardless of unschedulableOrNotReadyNodes": {
			nodesSnapshot: &nodesSnapshot{unschedulableOrNotReadyNodes: sets.New("n-not-ready")},
			candidates: []candidateSpec{
				{id: "rack-1", node: nil},
				{id: "n-ready", node: nReady, expectScored: true},
				{id: "n-not-ready", node: nNotReady},
			},
			wantIDs:        []utiltas.TopologyDomainID{"rack-1", "n-ready"},
			wantTotalNodes: 2,
		},
		"all nodes unschedulable or not-ready excludes all node candidates": {
			nodesSnapshot: &nodesSnapshot{unschedulableOrNotReadyNodes: sets.New("n-ready", "n-unschedulable")},
			candidates: []candidateSpec{
				{id: "n-ready", node: nReady},
				{id: "n-unschedulable", node: nUnschedulable},
			},
			wantIDs:        nil,
			wantTotalNodes: 0,
		},
		"nil nodesSnapshot excludes all node candidates": {
			candidates: []candidateSpec{
				{id: "n-ready", node: nReady},
				{id: "n-unschedulable", node: nUnschedulable},
			},
			wantIDs:        nil,
			wantTotalNodes: 0,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			candidates := make([]simulator.Candidate, 0, len(tc.candidates))
			for _, spec := range tc.candidates {
				mc := simmocks.NewMockMatchedCandidate(ctrl)
				mc.EXPECT().GetID().Return(spec.id).AnyTimes()
				mc.EXPECT().GetNode().Return(spec.node).AnyTimes()
				if spec.expectScored {
					mc.EXPECT().SetAffinityScore(int64(0)).Times(1)
				} else {
					mc.EXPECT().SetAffinityScore(gomock.Any()).Times(0)
				}
				candidates = append(candidates, mc)
			}

			evaluator := newNativeNodeEvaluator(tc.nodesSnapshot)
			stats := &simulator.NodeExclusionStats{}
			matched, err := evaluator.FindFeasibleNodes(ctx, slices.Values(candidates), &simulator.PodRequirements{}, stats)
			if err != nil {
				t.Fatalf("FindFeasibleNodes unexpected error: %v", err)
			}
			var gotIDs []utiltas.TopologyDomainID
			for _, m := range matched {
				gotIDs = append(gotIDs, m.GetID())
			}
			if diff := cmp.Diff(tc.wantIDs, gotIDs); diff != "" {
				t.Errorf("Unexpected feasible candidates (-want,+got):\n%s", diff)
			}
			if stats.TotalNodes != tc.wantTotalNodes {
				t.Errorf("TotalNodes = %d, want %d", stats.TotalNodes, tc.wantTotalNodes)
			}
		})
	}
}
