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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
)

type testCandidate struct {
	id            utiltas.TopologyDomainID
	node          *corev1.Node
	affinityScore int64
}

var _ simulator.MatchedCandidate = (*testCandidate)(nil)

func (c *testCandidate) GetID() utiltas.TopologyDomainID              { return c.id }
func (c *testCandidate) GetNode() *corev1.Node                        { return c.node }
func (c *testCandidate) SetAffinityScore(score int64)                 { c.affinityScore = score }
func (c *testCandidate) GetAffinityScore() int64                      { return c.affinityScore }
func (c *testCandidate) SetDevicePodLimit(_ simulator.DevicePodLimit) {}

func TestNativeNodeEvaluatorReadyNodes(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)

	nReady := testingnode.MakeNode("n-ready").Ready().Obj()
	nUnschedulable := testingnode.MakeNode("n-unschedulable").Ready().Unschedulable().Obj()
	nNotReady := testingnode.MakeNode("n-not-ready").NotReady().Obj()

	cases := map[string]struct {
		readyNodes     sets.Set[string]
		candidates     []simulator.Candidate
		wantIDs        []utiltas.TopologyDomainID
		wantTotalNodes int
	}{
		"excludes nodes not in readyNodes without counting them in TotalNodes": {
			readyNodes: sets.New("n-ready"),
			candidates: []simulator.Candidate{
				&testCandidate{id: "n-ready", node: nReady},
				&testCandidate{id: "n-unschedulable", node: nUnschedulable},
				&testCandidate{id: "n-not-ready", node: nNotReady},
			},
			wantIDs:        []utiltas.TopologyDomainID{"n-ready"},
			wantTotalNodes: 1,
		},
		"keeps non-leaf nil-node candidates regardless of readyNodes": {
			readyNodes: sets.New("n-ready"),
			candidates: []simulator.Candidate{
				&testCandidate{id: "rack-1", node: nil},
				&testCandidate{id: "n-ready", node: nReady},
				&testCandidate{id: "n-not-ready", node: nNotReady},
			},
			wantIDs:        []utiltas.TopologyDomainID{"rack-1", "n-ready"},
			wantTotalNodes: 2,
		},
		"empty readyNodes excludes all node candidates": {
			readyNodes: sets.New[string](),
			candidates: []simulator.Candidate{
				&testCandidate{id: "n-ready", node: nReady},
				&testCandidate{id: "n-unschedulable", node: nUnschedulable},
			},
			wantIDs:        nil,
			wantTotalNodes: 0,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			evaluator := newNativeNodeEvaluator(tc.readyNodes)
			stats := &simulator.NodeExclusionStats{}
			matched, err := evaluator.FindFeasibleNodes(ctx, slices.Values(tc.candidates), &simulator.PodRequirements{}, stats)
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
