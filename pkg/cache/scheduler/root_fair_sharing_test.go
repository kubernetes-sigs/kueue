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

	"github.com/google/go-cmp/cmp"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestRootCohortFairSharing(t *testing.T) {
	cases := map[string]struct {
		featureGate   bool
		globalDefault bool
		root          *kueue.Cohort
		wantEnabled   bool
	}{
		"unset mode inherits enabled global default": {
			featureGate: true, globalDefault: true,
			root: utiltestingapi.MakeCohort("root").Obj(), wantEnabled: true,
		},
		"unset mode inherits disabled global default": {
			featureGate: true, globalDefault: false,
			root: utiltestingapi.MakeCohort("root").Obj(), wantEnabled: false,
		},
		"Enabled overrides disabled global default": {
			featureGate: true, globalDefault: false,
			root: utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(), wantEnabled: true,
		},
		"Disabled overrides enabled global default": {
			featureGate: true, globalDefault: true,
			root: utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(), wantEnabled: false,
		},
		"gate off ignores Enabled override": {
			featureGate: false, globalDefault: false,
			root: utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(), wantEnabled: false,
		},
		"gate off ignores Disabled override": {
			featureGate: false, globalDefault: true,
			root: utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(), wantEnabled: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.RootCohortFairSharing, tc.featureGate)
			ctx, _ := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient(), WithFairSharing(tc.globalDefault))
			for _, cohort := range []*kueue.Cohort{tc.root, utiltestingapi.MakeCohort("child").Parent("root").Obj(), utiltestingapi.MakeCohort("other").Obj()} {
				if err := cache.AddOrUpdateCohort(cohort); err != nil {
					t.Fatal(err)
				}
			}
			cq := utiltestingapi.MakeClusterQueue("cq").Cohort("child").Obj()
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			stats, err := cache.Usage(cq)
			if err != nil {
				t.Fatal(err)
			}
			otherStats, err := cache.CohortStats(utiltestingapi.MakeCohort("other").Obj())
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{"snapshot": tc.wantEnabled, "usage": tc.wantEnabled, "unrelated root": tc.globalDefault}
			got := map[string]bool{"snapshot": snapshot.ClusterQueue("cq").FairSharingEnabled(tc.globalDefault), "usage": stats.FairSharingEnabled, "unrelated root": otherStats.FairSharingEnabled}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("effective modes (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestRootCohortFairSharingPolicyChanges(t *testing.T) {
	cases := map[string]struct {
		globalDefault     bool
		root              *kueue.Cohort
		updatedRoot       *kueue.Cohort
		wantInitial       bool
		wantUpdated       bool
		wantAfterDeletion bool
	}{
		"Enabled to Disabled with global off": {
			globalDefault: false,
			root:          utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			updatedRoot:   utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(),
			wantInitial:   true, wantUpdated: false, wantAfterDeletion: false,
		},
		"Disabled to Enabled with global on": {
			globalDefault: true,
			root:          utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(),
			updatedRoot:   utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			wantInitial:   false, wantUpdated: true, wantAfterDeletion: true,
		},
		"deleting an Enabled root restores global off": {
			globalDefault: false,
			root:          utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			updatedRoot:   utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			wantInitial:   true, wantUpdated: true, wantAfterDeletion: false,
		},
		"deleting a Disabled root restores global on": {
			globalDefault: true,
			root:          utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(),
			updatedRoot:   utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(),
			wantInitial:   false, wantUpdated: false, wantAfterDeletion: true,
		},
		"removing Enabled restores global off": {
			globalDefault: false,
			root:          utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
			updatedRoot:   utiltestingapi.MakeCohort("root").Obj(),
			wantInitial:   true, wantUpdated: false, wantAfterDeletion: false,
		},
		"removing Disabled restores global on": {
			globalDefault: true,
			root:          utiltestingapi.MakeCohort("root").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(),
			updatedRoot:   utiltestingapi.MakeCohort("root").Obj(),
			wantInitial:   false, wantUpdated: true, wantAfterDeletion: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.RootCohortFairSharing, true)
			ctx, _ := utiltesting.ContextWithLog(t)
			cache := New(utiltesting.NewFakeClient(), WithFairSharing(tc.globalDefault))
			for _, cohort := range []*kueue.Cohort{tc.root, utiltestingapi.MakeCohort("child").Parent("root").Obj()} {
				if err := cache.AddOrUpdateCohort(cohort); err != nil {
					t.Fatal(err)
				}
			}
			cq := utiltestingapi.MakeClusterQueue("cq").Cohort("child").Obj()
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			before, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := cache.AddOrUpdateCohort(tc.updatedRoot); err != nil {
				t.Fatal(err)
			}
			after, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cache.DeleteCohort("root")
			implicit, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := []bool{tc.wantInitial, tc.wantUpdated, tc.wantAfterDeletion}
			got := []bool{
				before.ClusterQueue("cq").FairSharingEnabled(tc.globalDefault),
				after.ClusterQueue("cq").FairSharingEnabled(tc.globalDefault),
				implicit.ClusterQueue("cq").FairSharingEnabled(tc.globalDefault),
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("initial, updated and implicit-root modes (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestRootCohortFairSharingSubtreeMove(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.RootCohortFairSharing, true)
	ctx, _ := utiltesting.ContextWithLog(t)
	cache := New(utiltesting.NewFakeClient(), WithFairSharing(true))
	for _, cohort := range []*kueue.Cohort{
		utiltestingapi.MakeCohort("enabled").FairSharingMode(kueue.CohortFairSharingEnabled).Obj(),
		utiltestingapi.MakeCohort("disabled").FairSharingMode(kueue.CohortFairSharingDisabled).Obj(),
		utiltestingapi.MakeCohort("child").Parent("enabled").Obj(),
	} {
		if err := cache.AddOrUpdateCohort(cohort); err != nil {
			t.Fatal(err)
		}
	}
	for _, cq := range []*kueue.ClusterQueue{
		utiltestingapi.MakeClusterQueue("moving").Cohort("child").Obj(),
		utiltestingapi.MakeClusterQueue("staying").Cohort("enabled").Obj(),
	} {
		if err := cache.AddClusterQueue(ctx, cq); err != nil {
			t.Fatal(err)
		}
	}
	before, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort("child").Parent("disabled").Obj()); err != nil {
		t.Fatal(err)
	}
	after, err := cache.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"old moving": true, "new moving": false, "old staying": true, "new staying": true}
	got := map[string]bool{
		"old moving":  before.ClusterQueue("moving").FairSharingEnabled(true),
		"new moving":  after.ClusterQueue("moving").FairSharingEnabled(true),
		"old staying": before.ClusterQueue("staying").FairSharingEnabled(true),
		"new staying": after.ClusterQueue("staying").FairSharingEnabled(true),
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("subtree move modes (-want,+got):\n%s", diff)
	}
}
