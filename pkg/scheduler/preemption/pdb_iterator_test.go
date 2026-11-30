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

package preemption

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	"sigs.k8s.io/kueue/pkg/workload"
)

// fakeCandidateIterator returns its candidates in order, all with the same reason.
type fakeCandidateIterator struct {
	candidates []*workload.Info
	idx        int
	// ineligible are the candidates that StillEligible rejects.
	ineligible map[string]bool
}

func (f *fakeCandidateIterator) NoCandidateFromOtherQueues() bool        { return false }
func (f *fakeCandidateIterator) NoCandidateForHierarchicalReclaim() bool { return false }
func (f *fakeCandidateIterator) Reset()                                  { f.idx = 0 }
func (f *fakeCandidateIterator) StillEligible(wl *workload.Info) bool {
	return !f.ineligible[wl.Obj.Name]
}

func (f *fakeCandidateIterator) Next(bool) (*workload.Info, string) {
	if f.idx >= len(f.candidates) {
		return nil, ""
	}
	wl := f.candidates[f.idx]
	f.idx++
	return wl, "InCohortReclamation"
}

func drain(it *pdbAwareIterator) []string {
	var names []string
	for wl, _ := it.Next(false); wl != nil; wl, _ = it.Next(false) {
		names = append(names, wl.Obj.Name)
	}
	return names
}

func TestPDBAwareIterator(t *testing.T) {
	// Three Deployments of three Pods each, each with a PDB allowing one
	// disruption. Without the feature, the newest Deployment (web) goes first.
	objs := []client.Object{makePDB("web", 1), makePDB("api", 1), makePDB("db", 1)}
	for _, app := range []string{"web", "api", "db"} {
		for _, i := range []string{"1", "2", "3"} {
			objs = append(objs, makeAppPod(app+"-"+i, app))
		}
	}
	story := func(priorities map[string]int32) []*workload.Info {
		var wls []*workload.Info
		for _, name := range []string{"web-3", "web-2", "web-1", "api-3", "api-2", "db-3"} {
			wls = append(wls, makePodWorkload(name, priorities[name], name))
		}
		return wls
	}
	evicted := makePodWorkload("web-2", 0, "web-2")
	evicted.Obj.Status.Conditions = []metav1.Condition{evictedCondition()}

	cases := map[string]struct {
		candidates []*workload.Info
		ineligible map[string]bool
		want       []string
	}{
		"within-budget candidates of the same priority come first": {
			candidates: story(nil),
			want:       []string{"web-3", "api-3", "db-3", "web-2", "web-1", "api-2"},
		},
		"over-budget candidates are used up before a higher priority": {
			// web-2 and web-1 are over budget and of priority 0; the others are
			// of priority 1, so web-2 and web-1 still come before them.
			candidates: story(map[string]int32{"api-3": 1, "api-2": 1, "db-3": 1}),
			want:       []string{"web-3", "web-2", "web-1", "api-3", "db-3", "api-2"},
		},
		"an evicted candidate is never set aside": {
			candidates: []*workload.Info{makePodWorkload("web-3", 0, "web-3"), evicted, makePodWorkload("api-3", 0, "api-3")},
			want:       []string{"web-3", "web-2", "api-3"},
		},
		"a set-aside candidate that is no longer eligible is skipped": {
			candidates: story(nil),
			ineligible: map[string]bool{"web-2": true},
			want:       []string{"web-3", "api-3", "db-3", "web-1", "api-2"},
		},
		"candidates without PDBs keep their order": {
			candidates: []*workload.Info{
				makePodWorkload("a", 0), makePodWorkload("b", 0), makePodWorkload("c", 0),
			},
			want: []string{"a", "b", "c"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cl := utiltesting.NewClientBuilder().WithObjects(objs...).Build()
			log := utiltesting.NewLogger(t)
			inner := &fakeCandidateIterator{candidates: tc.candidates, ineligible: tc.ineligible}
			it := newPDBAwareIterator(t.Context(), log, inner, newPDBBudgets(log, cl), "preemptor")

			it.Reset()
			if diff := cmp.Diff(tc.want, drain(it)); diff != "" {
				t.Errorf("candidates (-want +got):\n%s", diff)
			}
			// A second run, as for the other borrowing option, starts over with
			// the full budgets.
			it.Reset()
			if diff := cmp.Diff(tc.want, drain(it)); diff != "" {
				t.Errorf("candidates after Reset (-want +got):\n%s", diff)
			}
		})
	}
}

func evictedCondition() metav1.Condition {
	return metav1.Condition{
		Type:               kueue.WorkloadEvicted,
		Status:             metav1.ConditionTrue,
		Reason:             kueue.WorkloadEvictedByPreemption,
		LastTransitionTime: metav1.Time{Time: time.Now()},
	}
}
