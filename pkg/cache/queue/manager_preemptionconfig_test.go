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

package queue

import (
	"maps"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	kueuetestalpha1 "sigs.k8s.io/kueue/pkg/util/testing/v1alpha1"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

// The Manager keeps the PreemptorHashFields of the PreemptionConfigs it is
// given, so that a requeued workload takes to inadmissible only the workloads
// its rules cannot tell apart from it, also the ones pushed or relabeled after
// the bulk move.
func TestRequeueWorkloadWithPreemptionConfig(t *testing.T) {
	byTeam := kueuetestalpha1.MakePreemptionConfig("config").
		Rules(kueuetestalpha1.MakePreemptionRule("rule", kueuealpha.Always,
			kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).Obj(),
		).PreemptorSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}).Obj()).
		Obj()
	wholeClass := map[kueue.ClusterQueueReference][]workload.Reference{
		"cq": {"default/head", "default/team-a", "default/team-a-later", "default/team-b", "default/team-b-later"},
	}
	byTeamResult := struct {
		active, inadmissible map[kueue.ClusterQueueReference][]workload.Reference
	}{
		active:       map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"default/team-a", "default/team-a-later", "default/team-b"}},
		inadmissible: map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"default/head", "default/team-b-later"}},
	}
	cases := map[string]struct {
		disableConfigurablePreemptions bool
		// configBeforeClusterQueue is given to the Manager before the ClusterQueue is added.
		configBeforeClusterQueue *kueuealpha.PreemptionConfig
		// configWithQueuedWorkloads is given to the Manager once the first workloads are queued.
		configWithQueuedWorkloads *kueuealpha.PreemptionConfig
		deleteConfig              bool
		// wantBulkMoved are the workloads queued before the requeue that it moves to inadmissible.
		wantBulkMoved    []workload.Reference
		wantActive       map[kueue.ClusterQueueReference][]workload.Reference
		wantInadmissible map[kueue.ClusterQueueReference][]workload.Reference
		wantNoFitReason  string
	}{
		"workloads differing in a label read by a rule are not bulk-moved": {
			configBeforeClusterQueue: byTeam,
			wantBulkMoved:            []workload.Reference{"default/team-b"},
			wantActive:               byTeamResult.active,
			wantInadmissible:         byTeamResult.inadmissible,
			wantNoFitReason:          kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
		"a PreemptionConfig added after the workloads are queued rehashes them": {
			configWithQueuedWorkloads: byTeam,
			wantBulkMoved:             []workload.Reference{"default/team-b"},
			wantActive:                byTeamResult.active,
			wantInadmissible:          byTeamResult.inadmissible,
			wantNoFitReason:           kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
		"rules reading nothing of the preemptor bulk-move the whole equivalence class": {
			configBeforeClusterQueue: kueuetestalpha1.MakePreemptionConfig("config").
				Rule("rule", kueuealpha.Always, kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).Obj()).
				Obj(),
			wantBulkMoved:    []workload.Reference{"default/team-a", "default/team-b"},
			wantInadmissible: wholeClass,
			wantNoFitReason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
		// The scheduler skips configurable preemption for a PreemptionConfig it
		// does not have, so the scheduling shape is all it reads.
		"a PreemptionConfig the Manager does not have bulk-moves by the scheduling shape": {
			wantBulkMoved:    []workload.Reference{"default/team-a", "default/team-b"},
			wantInadmissible: wholeClass,
			wantNoFitReason:  kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
		"another PreemptionConfig does not apply to the ClusterQueue": {
			configBeforeClusterQueue: kueuetestalpha1.MakePreemptionConfig("other").Obj(),
			wantBulkMoved:            []workload.Reference{"default/team-a", "default/team-b"},
			wantInadmissible:         wholeClass,
			wantNoFitReason:          kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
		"a deleted PreemptionConfig bulk-moves by the scheduling shape": {
			configBeforeClusterQueue: byTeam,
			deleteConfig:             true,
			wantBulkMoved:            []workload.Reference{"default/team-a", "default/team-b"},
			wantInadmissible:         wholeClass,
			wantNoFitReason:          kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
		"the PreemptionConfig is ignored with ConfigurablePreemptions disabled": {
			disableConfigurablePreemptions: true,
			configBeforeClusterQueue:       byTeam,
			wantBulkMoved:                  []workload.Reference{"default/team-a", "default/team-b"},
			wantInadmissible:               wholeClass,
			wantNoFitReason:                kueue.WorkloadQuotaReservedReasonWaitingForQuota,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulingEquivalenceHashing, true)
			features.SetFeatureGateDuringTest(t, features.ConfigurablePreemptions, !tc.disableConfigurablePreemptions)
			ctx, log := utiltesting.ContextWithLog(t)
			cq := utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.BestEffortFIFO).
				Annotation(kueuealpha.PreemptionConfigNameAnnotation, "config").Obj()
			lq := utiltestingapi.MakeLocalQueue("lq", defaultNamespace).ClusterQueue("cq").Obj()
			// The job UID label, which no rule reads, must not split the equivalence class.
			newInfo := func(name, team string) *workload.Info {
				return workload.NewInfo(log, utiltestingapi.MakeWorkload(name, defaultNamespace).Queue("lq").
					Label("team", team).Label("kueue.x-k8s.io/job-uid", name).
					Request(corev1.ResourceCPU, "1").Obj())
			}
			head := newInfo("head", "b")
			// Set by Heads when the scheduler pops the workload.
			head.ClusterQueue = "cq"
			cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
			manager, watcher := NewManagerForUnitTestsWithRequeuer(cl, nil, WithPreemptionExpectations(preemptexpectations.New()))
			if tc.configBeforeClusterQueue != nil {
				manager.AddOrUpdatePreemptionConfig(log, tc.configBeforeClusterQueue)
			}
			if err := manager.AddClusterQueue(ctx, cq); err != nil {
				t.Fatalf("Failed adding ClusterQueue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, lq); err != nil {
				t.Fatalf("Failed adding LocalQueue: %v", err)
			}
			if tc.deleteConfig {
				manager.DeletePreemptionConfig(log, tc.configBeforeClusterQueue.Name)
			}
			watcher.ProcessRequeues(ctx)
			if err := cl.Create(ctx, head.Obj); err != nil {
				t.Fatalf("Failed adding Workload to the client: %v", err)
			}
			cqImpl := manager.getClusterQueue("cq")
			// Increase the popCycle to ensure that the head will be added as inadmissible.
			cqImpl.popCycle++
			push := func(name, team string) {
				t.Helper()
				if err := manager.AddOrUpdateWorkload(ctx, log, newInfo(name, team).Obj); err != nil {
					t.Fatalf("Failed adding Workload %q: %v", name, err)
				}
			}
			push("team-a", "a")
			push("team-b", "b")
			if tc.configWithQueuedWorkloads != nil {
				// The head, popped before, gets the fields when it is requeued.
				manager.AddOrUpdatePreemptionConfig(log, tc.configWithQueuedWorkloads)
			}
			manager.RequeueWorkload(ctx, head, RequeueReasonPreemptionNoCandidates, kueue.WorkloadQuotaReservedReasonWaitingForQuota)
			var bulkMoved []workload.Reference
			for _, key := range []workload.Reference{"default/team-a", "default/team-b"} {
				if cqImpl.workloads.GetInadmissible(key) != nil {
					bulkMoved = append(bulkMoved, key)
				}
			}
			if diff := gocmp.Diff(tc.wantBulkMoved, bulkMoved); diff != "" {
				t.Errorf("Unexpected workloads bulk-moved with the head (-want,+got):\n%s", diff)
			}
			push("team-a-later", "a")
			push("team-b-later", "b")
			// Relabeled to a team the rule reads differently.
			push("team-b", "a")

			if diff := gocmp.Diff(tc.wantActive, manager.Dump(), cmpDump); diff != "" {
				t.Errorf("Unexpected active workloads (-want,+got):\n%s", diff)
			}
			if diff := gocmp.Diff(tc.wantInadmissible, manager.DumpInadmissible(), cmpDump); diff != "" {
				t.Errorf("Unexpected inadmissible workloads (-want,+got):\n%s", diff)
			}
			if reason, _ := cqImpl.GetNoFitReason("default/team-b-later"); reason != tc.wantNoFitReason {
				t.Errorf("GetNoFitReason() = %q, want %q", reason, tc.wantNoFitReason)
			}
		})
	}
}

// AddOrUpdatePreemptionConfig and DeletePreemptionConfig change the scheduling
// hashes of the queued workloads only in the ClusterQueues that reference the
// PreemptionConfig, and only when the fields its rules read change.
func TestAddOrUpdatePreemptionConfigRehashesReferencingClusterQueues(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.SchedulingEquivalenceHashing, true)
	features.SetFeatureGateDuringTest(t, features.ConfigurablePreemptions, true)
	ctx, log := utiltesting.ContextWithLog(t)
	cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
	manager := NewManagerForUnitTests(cl, nil, WithPreemptionExpectations(preemptexpectations.New()))
	for cqName, configName := range map[string]string{"cq": "config", "cq-other": "other"} {
		if err := manager.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue(cqName).QueueingStrategy(kueue.BestEffortFIFO).
			Annotation(kueuealpha.PreemptionConfigNameAnnotation, configName).Obj()); err != nil {
			t.Fatalf("Failed adding ClusterQueue: %v", err)
		}
		lqName := "lq-" + cqName
		if err := manager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue(lqName, defaultNamespace).ClusterQueue(cqName).Obj()); err != nil {
			t.Fatalf("Failed adding LocalQueue: %v", err)
		}
		for _, team := range []string{"a", "b"} {
			wl := utiltestingapi.MakeWorkload(cqName+"-team-"+team, defaultNamespace).Queue(kueue.LocalQueueName(lqName)).
				Label("team", team).Request(corev1.ResourceCPU, "1").Obj()
			if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
				t.Fatalf("Failed adding Workload: %v", err)
			}
		}
	}
	// Whether the scheduling hashes of the workloads of the ClusterQueue tell the teams apart.
	teamsApart := func(cqName string) bool {
		t.Helper()
		cq := manager.getClusterQueue(kueue.ClusterQueueReference(cqName))
		a := cq.workloads.GetTracked(workload.Reference("default/" + cqName + "-team-a"))
		b := cq.workloads.GetTracked(workload.Reference("default/" + cqName + "-team-b"))
		return a.SchedulingHash != b.SchedulingHash
	}
	byTeam := func(version string) *kueuealpha.PreemptionConfig {
		return kueuetestalpha1.MakePreemptionConfig("config").Label("version", version).
			Rules(kueuetestalpha1.MakePreemptionRule("rule", kueuealpha.Always,
				kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).Obj(),
			).PreemptorSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}).Obj()).
			Obj()
	}
	readingNothing := kueuetestalpha1.MakePreemptionConfig("config").
		Rule("rule", kueuealpha.Always, kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).Obj()).
		Obj()

	manager.AddOrUpdatePreemptionConfig(log, readingNothing)
	if fields := manager.getClusterQueue("cq").PreemptorHashFields(); fields == nil {
		t.Fatal("PreemptorHashFields() = nil after adding the PreemptionConfig, want the fields it reads")
	}
	if teamsApart("cq") {
		t.Error("Scheduling hashes tell the teams apart under rules reading nothing of the preemptor")
	}

	manager.AddOrUpdatePreemptionConfig(log, byTeam("1"))
	if !teamsApart("cq") {
		t.Error("Scheduling hashes do not tell the teams apart after the rules start reading the team label")
	}
	if fields := manager.getClusterQueue("cq-other").PreemptorHashFields(); fields != nil {
		t.Errorf("PreemptorHashFields() = %+v for a ClusterQueue referencing another PreemptionConfig, want nil", fields)
	}
	if teamsApart("cq-other") {
		t.Error("Scheduling hashes changed for a ClusterQueue referencing another PreemptionConfig")
	}

	fields := manager.getClusterQueue("cq").PreemptorHashFields()
	manager.AddOrUpdatePreemptionConfig(log, byTeam("2"))
	if got := manager.getClusterQueue("cq").PreemptorHashFields(); got != fields {
		t.Error("PreemptorHashFields() replaced by an update that reads the same fields, want them kept")
	}

	manager.DeletePreemptionConfig(log, "config")
	if fields := manager.getClusterQueue("cq").PreemptorHashFields(); fields != nil {
		t.Errorf("PreemptorHashFields() = %+v after deleting the PreemptionConfig, want nil", fields)
	}
	if teamsApart("cq") {
		t.Error("Scheduling hashes still tell the teams apart after deleting the PreemptionConfig")
	}
}

// A ClusterQueue gets the PreemptorHashFields of the PreemptionConfig it
// references when it is added or updated, if the Manager has them. The bulk
// moves recorded before are forgotten when the reference changes.
func TestUpdateClusterQueueSetsPreemptorHashFields(t *testing.T) {
	byTeam := func(name string) *kueuealpha.PreemptionConfig {
		return kueuetestalpha1.MakePreemptionConfig(name).
			Rules(kueuetestalpha1.MakePreemptionRule("rule", kueuealpha.Always,
				kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).Obj(),
			).PreemptorSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}).Obj()).
			Obj()
	}
	cases := map[string]struct {
		disableConfigurablePreemptions bool
		configName                     string
		updatedConfigName              string
		wantFields                     bool
		wantUpdatedFields              bool
		wantBulkMovesForgotten         bool
	}{
		"referencing a PreemptionConfig the Manager has": {
			updatedConfigName:      "config",
			wantUpdatedFields:      true,
			wantBulkMovesForgotten: true,
		},
		"referencing a PreemptionConfig the Manager does not have": {
			updatedConfigName:      "missing",
			wantBulkMovesForgotten: true,
		},
		"switching to another PreemptionConfig the Manager has": {
			configName:             "missing",
			updatedConfigName:      "config",
			wantUpdatedFields:      true,
			wantBulkMovesForgotten: true,
		},
		"switching to a PreemptionConfig the Manager does not have": {
			configName:             "config",
			updatedConfigName:      "missing",
			wantFields:             true,
			wantBulkMovesForgotten: true,
		},
		"dropping the reference": {
			configName:             "config",
			wantFields:             true,
			wantBulkMovesForgotten: true,
		},
		"keeping the reference": {
			configName:        "config",
			updatedConfigName: "config",
			wantFields:        true,
			wantUpdatedFields: true,
		},
		"the PreemptionConfig is ignored with ConfigurablePreemptions disabled": {
			disableConfigurablePreemptions: true,
			configName:                     "config",
			updatedConfigName:              "config",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulingEquivalenceHashing, true)
			features.SetFeatureGateDuringTest(t, features.ConfigurablePreemptions, !tc.disableConfigurablePreemptions)
			ctx, log := utiltesting.ContextWithLog(t)
			manager := NewManagerForUnitTests(utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace)), nil)
			manager.AddOrUpdatePreemptionConfig(log, byTeam("config"))
			withConfig := func(configName string) *kueue.ClusterQueue {
				cq := utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.BestEffortFIFO)
				if configName != "" {
					cq.Annotation(kueuealpha.PreemptionConfigNameAnnotation, configName)
				}
				return cq.Obj()
			}
			if err := manager.AddClusterQueue(ctx, withConfig(tc.configName)); err != nil {
				t.Fatalf("Failed adding ClusterQueue: %v", err)
			}
			cq := manager.getClusterQueue("cq")
			if got := cq.PreemptorHashFields() != nil; got != tc.wantFields {
				t.Errorf("Has PreemptorHashFields after AddClusterQueue = %v, want %v", got, tc.wantFields)
			}
			cq.hashToBulkMoveReason["bulk-moved"] = kueue.WorkloadQuotaReservedReasonWaitingForQuota
			if err := manager.UpdateClusterQueue(log, withConfig(tc.updatedConfigName), false); err != nil {
				t.Fatalf("Failed to update ClusterQueue: %v", err)
			}
			if got := cq.PreemptorHashFields() != nil; got != tc.wantUpdatedFields {
				t.Errorf("Has PreemptorHashFields after UpdateClusterQueue = %v, want %v", got, tc.wantUpdatedFields)
			}
			if _, kept := cq.hashToBulkMoveReason["bulk-moved"]; kept == tc.wantBulkMovesForgotten {
				t.Errorf("Bulk move recorded before UpdateClusterQueue kept = %v, want %v", kept, !tc.wantBulkMovesForgotten)
			}

			// An update of the PreemptionConfig reaches the ClusterQueue only if it references it now.
			edited := byTeam("config")
			edited.Spec.Rules[0].PreemptorSelector.MatchLabels = map[string]string{"class": "prod"}
			manager.AddOrUpdatePreemptionConfig(log, edited)
			referencesConfig := tc.updatedConfigName == "config" && !tc.disableConfigurablePreemptions
			if got := cq.PreemptorHashFields() == manager.preemptorHashFields["config"]; got != referencesConfig {
				t.Errorf("ClusterQueue got the fields of the updated PreemptionConfig = %v, want %v", got, referencesConfig)
			}
		})
	}
}

// A PreemptionConfig that changes while a workload is evaluated holds rules
// the result may not hold for. The PreemptionConfig controller retries the
// inadmissible workloads after the Manager has the new PreemptorHashFields;
// whether the retry comes before or after the requeue, nothing stays
// inadmissible on the result evaluated under the previous rules.
func TestRequeueWorkloadWithPreemptionConfigChangedWhileInflight(t *testing.T) {
	cases := map[string]struct {
		retryBeforeRequeue bool
	}{
		"retried before the requeue": {retryBeforeRequeue: true},
		"retried after the requeue":  {},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulingEquivalenceHashing, true)
			features.SetFeatureGateDuringTest(t, features.ConfigurablePreemptions, true)
			ctx, log := utiltesting.ContextWithLog(t)
			withSelector := func(selector map[string]string) *kueuealpha.PreemptionConfig {
				return kueuetestalpha1.MakePreemptionConfig("config").
					Rules(kueuetestalpha1.MakePreemptionRule("rule", kueuealpha.Always,
						kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).Obj(),
					).PreemptorSelector(&metav1.LabelSelector{MatchLabels: selector}).Obj()).
					Obj()
			}
			cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
			manager, watcher := NewManagerForUnitTestsWithRequeuer(cl, nil, WithPreemptionExpectations(preemptexpectations.New()))
			manager.AddOrUpdatePreemptionConfig(log, withSelector(map[string]string{"team": "a"}))
			if err := manager.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.BestEffortFIFO).
				Annotation(kueuealpha.PreemptionConfigNameAnnotation, "config").Obj()); err != nil {
				t.Fatalf("Failed adding ClusterQueue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("lq", defaultNamespace).ClusterQueue("cq").Obj()); err != nil {
				t.Fatalf("Failed adding LocalQueue: %v", err)
			}
			watcher.ProcessRequeues(ctx)
			push := func(name, team string) *kueue.Workload {
				t.Helper()
				wl := utiltestingapi.MakeWorkload(name, defaultNamespace).Queue("lq").
					Label("team", team).Request(corev1.ResourceCPU, "1").Obj()
				if err := cl.Create(ctx, wl); err != nil {
					t.Fatalf("Failed adding Workload to the client: %v", err)
				}
				if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Fatalf("Failed adding Workload %q: %v", name, err)
				}
				return wl
			}
			push("head", "b")
			heads := manager.Heads(ctx)
			if len(heads) != 1 || heads[0].Obj.Name != "head" {
				t.Fatalf("Heads() = %v, want only the head", heads)
			}
			head := heads[0].Info
			push("team-a", "a")
			push("team-b", "b")

			// The rules now read another label, so the workloads share a scheduling hash.
			manager.AddOrUpdatePreemptionConfig(log, withSelector(map[string]string{"class": "prod"}))
			retry := func() {
				NotifyRetryInadmissible(manager, sets.New[kueue.ClusterQueueReference]("cq"))
				watcher.ProcessRequeues(ctx)
			}
			if tc.retryBeforeRequeue {
				retry()
			}
			manager.RequeueWorkload(ctx, &head, RequeueReasonPreemptionNoCandidates, kueue.WorkloadQuotaReservedReasonWaitingForQuota)
			if !tc.retryBeforeRequeue {
				// The requeue bulk-moves under the new hash, team-a included, until the retry undoes it.
				want := map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"default/head", "default/team-a", "default/team-b"}}
				if diff := gocmp.Diff(want, manager.DumpInadmissible(), cmpDump); diff != "" {
					t.Errorf("Unexpected inadmissible workloads before the retry (-want,+got):\n%s", diff)
				}
				retry()
			}

			wantActive := map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"default/head", "default/team-a", "default/team-b"}}
			if diff := gocmp.Diff(wantActive, manager.Dump(), cmpDump); diff != "" {
				t.Errorf("Unexpected active workloads (-want,+got):\n%s", diff)
			}
			if diff := gocmp.Diff(map[kueue.ClusterQueueReference][]workload.Reference(nil), manager.DumpInadmissible(), cmpDump); diff != "" {
				t.Errorf("Unexpected inadmissible workloads (-want,+got):\n%s", diff)
			}
		})
	}
}

// The rules evaluated a requeued workload with the values it had when it was
// popped. If a field they read changed since, the result says nothing about the
// workloads sharing its new scheduling hash, so the workload is retried and
// nothing is bulk-moved. A change of a field they do not read keeps the bulk move.
func TestRequeueWorkloadWithPreemptorHashFieldsChangedWhileInflight(t *testing.T) {
	cases := map[string]struct {
		relabel          map[string]string
		wantActive       map[kueue.ClusterQueueReference][]workload.Reference
		wantInadmissible map[kueue.ClusterQueueReference][]workload.Reference
	}{
		"a label read by the rules changed": {
			relabel:    map[string]string{"team": "a"},
			wantActive: map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"default/head", "default/team-a", "default/team-a-later", "default/team-b", "default/team-b-later"}},
		},
		"a label not read by the rules changed": {
			relabel:          map[string]string{"example.com/unrelated": "true"},
			wantActive:       map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"default/team-a", "default/team-a-later"}},
			wantInadmissible: map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"default/head", "default/team-b", "default/team-b-later"}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulingEquivalenceHashing, true)
			features.SetFeatureGateDuringTest(t, features.ConfigurablePreemptions, true)
			ctx, log := utiltesting.ContextWithLog(t)
			config := kueuetestalpha1.MakePreemptionConfig("config").
				Rules(kueuetestalpha1.MakePreemptionRule("rule", kueuealpha.Always,
					kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).Obj(),
				).PreemptorSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}).Obj()).
				Obj()
			newWorkload := func(name, team string) *kueue.Workload {
				return utiltestingapi.MakeWorkload(name, defaultNamespace).Queue("lq").
					Label("team", team).Request(corev1.ResourceCPU, "1").Obj()
			}
			cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
			manager, watcher := NewManagerForUnitTestsWithRequeuer(cl, nil, WithPreemptionExpectations(preemptexpectations.New()))
			manager.AddOrUpdatePreemptionConfig(log, config)
			if err := manager.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.BestEffortFIFO).
				Annotation(kueuealpha.PreemptionConfigNameAnnotation, "config").Obj()); err != nil {
				t.Fatalf("Failed adding ClusterQueue: %v", err)
			}
			if err := manager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("lq", defaultNamespace).ClusterQueue("cq").Obj()); err != nil {
				t.Fatalf("Failed adding LocalQueue: %v", err)
			}
			watcher.ProcessRequeues(ctx)
			push := func(wl *kueue.Workload) {
				t.Helper()
				if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
					t.Fatalf("Failed adding Workload %q: %v", wl.Name, err)
				}
			}
			headWl := newWorkload("head", "b")
			if err := cl.Create(ctx, headWl); err != nil {
				t.Fatalf("Failed adding Workload to the client: %v", err)
			}
			push(headWl)
			heads := manager.Heads(ctx)
			if len(heads) != 1 || heads[0].Obj.Name != "head" {
				t.Fatalf("Heads() = %v, want only the head", heads)
			}
			head := heads[0].Info
			push(newWorkload("team-a", "a"))
			push(newWorkload("team-b", "b"))
			// Relabeled while the scheduler evaluates it.
			relabeled := headWl.DeepCopy()
			maps.Copy(relabeled.Labels, tc.relabel)
			if err := cl.Update(ctx, relabeled); err != nil {
				t.Fatalf("Failed to relabel the Workload: %v", err)
			}
			push(relabeled)

			manager.RequeueWorkload(ctx, &head, RequeueReasonPreemptionNoCandidates, kueue.WorkloadQuotaReservedReasonWaitingForQuota)
			push(newWorkload("team-a-later", "a"))
			push(newWorkload("team-b-later", "b"))

			if diff := gocmp.Diff(tc.wantActive, manager.Dump(), cmpDump); diff != "" {
				t.Errorf("Unexpected active workloads (-want,+got):\n%s", diff)
			}
			if diff := gocmp.Diff(tc.wantInadmissible, manager.DumpInadmissible(), cmpDump); diff != "" {
				t.Errorf("Unexpected inadmissible workloads (-want,+got):\n%s", diff)
			}
		})
	}
}

// A rule comparing the time since creation of the candidates with the
// preemptor's tells apart workloads created at different times, and only those,
// so a requeued workload bulk-moves only the ones created at the same time.
func TestRequeueWorkloadWithCreationTimeComparison(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.SchedulingEquivalenceHashing, true)
	features.SetFeatureGateDuringTest(t, features.ConfigurablePreemptions, true)
	ctx, log := utiltesting.ContextWithLog(t)
	cl := utiltesting.NewFakeClient(utiltesting.MakeNamespace(defaultNamespace))
	manager := NewManagerForUnitTests(cl, nil, WithPreemptionExpectations(preemptexpectations.New()))
	manager.AddOrUpdatePreemptionConfig(log, kueuetestalpha1.MakePreemptionConfig("config").
		Rule("older-than-preemptor", kueuealpha.Always,
			kueuetestalpha1.MakeCandidateSelector(kueuealpha.WithinClusterQueue).
				SinceCreation(&kueuealpha.PreemptionConfigDurationConstraint{Comparison: new(kueuealpha.GreaterThan)}).
				Obj()).
		Obj())
	if err := manager.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("cq").QueueingStrategy(kueue.BestEffortFIFO).
		Annotation(kueuealpha.PreemptionConfigNameAnnotation, "config").Obj()); err != nil {
		t.Fatalf("Failed adding ClusterQueue: %v", err)
	}
	if err := manager.AddLocalQueue(ctx, utiltestingapi.MakeLocalQueue("lq", defaultNamespace).ClusterQueue("cq").Obj()); err != nil {
		t.Fatalf("Failed adding LocalQueue: %v", err)
	}
	created := time.Now().Truncate(time.Second)
	newWorkload := func(name string, creation time.Time) *kueue.Workload {
		return utiltestingapi.MakeWorkload(name, defaultNamespace).Queue("lq").Creation(creation).
			Request(corev1.ResourceCPU, "1").Obj()
	}
	head := newWorkload("head", created)
	if err := cl.Create(ctx, head); err != nil {
		t.Fatalf("Failed adding Workload to the client: %v", err)
	}
	cq := manager.getClusterQueue("cq")
	// Increase the popCycle to ensure that the head will be added as inadmissible.
	cq.popCycle++
	for _, wl := range []*kueue.Workload{newWorkload("same-time", created), newWorkload("later", created.Add(time.Second))} {
		if err := manager.AddOrUpdateWorkload(ctx, log, wl); err != nil {
			t.Fatalf("Failed adding Workload %q: %v", wl.Name, err)
		}
	}
	info := workload.NewInfo(log, head)
	// Set by Heads when the scheduler pops the workload.
	info.ClusterQueue = "cq"
	manager.RequeueWorkload(ctx, info, RequeueReasonPreemptionNoCandidates, kueue.WorkloadQuotaReservedReasonWaitingForQuota)

	if diff := gocmp.Diff(map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"default/later"}}, manager.Dump(), cmpDump); diff != "" {
		t.Errorf("Unexpected active workloads (-want,+got):\n%s", diff)
	}
	if diff := gocmp.Diff(map[kueue.ClusterQueueReference][]workload.Reference{"cq": {"default/head", "default/same-time"}}, manager.DumpInadmissible(), cmpDump); diff != "" {
		t.Errorf("Unexpected inadmissible workloads (-want,+got):\n%s", diff)
	}
}
