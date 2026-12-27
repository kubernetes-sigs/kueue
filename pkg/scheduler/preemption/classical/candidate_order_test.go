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

package classical

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func afsCandidate(t *testing.T, name, cq, lq string, priority int32, usage *float64) *candidateElem {
	t.Helper()
	_, log := utiltesting.ContextWithLog(t)
	obj := utiltestingapi.MakeWorkload(name, "ns").
		Queue(kueue.LocalQueueName(lq)).
		Priority(priority).
		Obj()
	obj.UID = types.UID(name)
	info := workload.NewInfo(log, obj)
	info.ClusterQueue = kueue.ClusterQueueReference(cq)
	info.LocalQueueFSUsage = usage
	return &candidateElem{wl: info}
}

func drainQueues(queues []*candidateQueue, comparator func(a, b *candidateElem) int) []string {
	names := []string{}
	allValid := func(*candidateElem) bool { return true }
	for candidate := popFirst(queues, comparator, allValid); candidate != nil; candidate = popFirst(queues, comparator, allValid) {
		names = append(names, candidate.wl.Obj.Name)
	}
	return names
}

func TestCandidateQueuesOrder(t *testing.T) {
	now := time.Now()
	_, log := utiltesting.ContextWithLog(t)

	candidates := []*candidateElem{
		afsCandidate(t, "a", "q1", "lq1", 5, new(10.0)),
		afsCandidate(t, "b", "q1", "lq2", 0, new(1.0)),
		afsCandidate(t, "c", "q2", "lq3", 3, nil),
	}

	permutations := [][]int{
		{0, 1, 2}, {0, 2, 1}, {1, 0, 2},
		{1, 2, 0}, {2, 0, 1}, {2, 1, 0},
	}

	cases := map[string]struct {
		afsEnabled bool
		want       []string
	}{
		"AdmissionFairSharing: LocalQueue usage within q1, priority across ClusterQueues": {
			afsEnabled: true,
			want:       []string{"c", "a", "b"},
		},
		"without AdmissionFairSharing: priority is a global order": {
			afsEnabled: false,
			want:       []string{"b", "c", "a"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			comparator := func(a, b *candidateElem) int {
				return policy.CandidatesOrdering(log, tc.afsEnabled, a.wl, b.wl, "p", now)
			}
			for _, permutation := range permutations {
				input := make([]*candidateElem, 0, len(permutation))
				for _, i := range permutation {
					input = append(input, candidates[i])
				}
				_, queues := buildCandidateQueues(input, tc.afsEnabled, comparator)
				gotNames := drainQueues(queues, comparator)
				if diff := cmp.Diff(tc.want, gotNames); diff != "" {
					t.Errorf("buildCandidateQueues(%v) returned unexpected order (-want,+got):\n%s", permutation, diff)
				}
			}
		})
	}
}

func TestCandidateQueuesSplitEvicted(t *testing.T) {
	now := time.Now()
	_, log := utiltesting.ContextWithLog(t)

	evicted := afsCandidate(t, "evicted", "q2", "lq4", 100, nil)
	evicted.wl.Obj.Status.Conditions = []metav1.Condition{{
		Type:               kueue.WorkloadEvicted,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(now),
	}}
	candidates := []*candidateElem{
		afsCandidate(t, "a", "q1", "lq1", 5, new(10.0)),
		afsCandidate(t, "b", "q1", "lq2", 0, new(1.0)),
		afsCandidate(t, "c", "q2", "lq3", 3, nil),
		evicted,
	}
	comparator := func(a, b *candidateElem) int {
		return policy.CandidatesOrdering(log, true, a.wl, b.wl, "p", now)
	}

	evictedQueues, nonEvictedQueues := buildCandidateQueues(candidates, true, comparator)
	if diff := cmp.Diff([]string{"evicted"}, drainQueues(evictedQueues, comparator)); diff != "" {
		t.Errorf("buildCandidateQueues returned unexpected evicted candidates (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"c", "a", "b"}, drainQueues(nonEvictedQueues, comparator)); diff != "" {
		t.Errorf("buildCandidateQueues returned unexpected non-evicted candidates (-want,+got):\n%s", diff)
	}
}
