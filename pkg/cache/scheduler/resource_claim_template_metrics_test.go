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

package scheduler_test

import (
	"slices"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	kueuemetrics "sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/webhooks"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestClusterQueueDRADeviceMetricsFollowClaimTemplateReferences(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, true)
	const logical corev1.ResourceName = "example.com/gpu"
	mainA := *utiltestingapi.MakePodSet("main", 1).Image("example.com/worker:v1").ResourceClaimTemplate("first", "template-a").
		ResourceClaimTemplate("second", "template-a").Obj()
	mainB := *utiltestingapi.MakePodSet("main", 1).Image("example.com/worker:v1").ResourceClaimTemplate("first", "template-b").
		ResourceClaimTemplate("second", "template-b").Obj()
	spare := *utiltestingapi.MakePodSet("spare", 1).Image("example.com/worker:v1").Obj()
	admission := utiltestingapi.MakeAdmission("dra-cq").
		PodSets(utiltestingapi.MakePodSetAssignment("main").Count(1).Assignment(logical, "default", "2").Obj(),
			utiltestingapi.MakePodSetAssignment("spare").Count(1).Obj()).Obj()
	initialRequests := []workload.DRADeviceRequest{
		{PodSet: "main", DeviceClass: "class-a", LogicalResource: logical, CountPerPod: 1},
		{PodSet: "main", DeviceClass: "class-a", LogicalResource: logical, CountPerPod: 1},
	}
	replacementRequests := []workload.DRADeviceRequest{
		{PodSet: "main", DeviceClass: "class-b", LogicalResource: logical, CountPerPod: 1},
		{PodSet: "main", DeviceClass: "class-b", LogicalResource: logical, CountPerPod: 1},
	}
	oldLabels := map[string]string{"cluster_queue": "dra-cq", "device_class": "class-a", "flavor": "default", "replica_role": roletracker.RoleFollower}
	newLabels := map[string]string{"cluster_queue": "dra-cq", "device_class": "class-b", "flavor": "default", "replica_role": roletracker.RoleFollower}

	cases := map[string]struct {
		newPodSets      []kueue.PodSet
		newAdmission    *kueue.Admission
		fresh           []workload.DRADeviceRequest
		wantOldGauge    float64
		wantMissing     bool
		restore         []workload.DRADeviceRequest
		wantRestoredOld float64
		wantNewGauge    float64
	}{
		"replace template references": {
			newPodSets: []kueue.PodSet{mainB, spare}, wantMissing: true,
			restore: replacementRequests, wantNewGauge: 2,
		},
		"replace template references with fresh requests": {
			newPodSets: []kueue.PodSet{mainB, spare}, fresh: replacementRequests,
			wantNewGauge: 2,
		},
		"reorder podsets and claim references": {
			newPodSets: []kueue.PodSet{spare, *utiltestingapi.MakePodSet("main", 1).Image("example.com/worker:v1").
				ResourceClaimTemplate("second", "template-a").ResourceClaimTemplate("first", "template-a").Obj()},
			wantOldGauge: 2,
		},
		"change unrelated pod spec": {
			newPodSets: []kueue.PodSet{*utiltestingapi.MakePodSet("main", 1).Image("example.com/worker:v2").ResourceClaimTemplate("first", "template-a").
				ResourceClaimTemplate("second", "template-a").Obj(), spare},
			wantOldGauge: 2,
		},
		"change claim association": {
			newPodSets: []kueue.PodSet{*utiltestingapi.MakePodSet("main", 1).Image("example.com/worker:v1").ResourceClaimTemplate("other", "template-a").
				ResourceClaimTemplate("second", "template-a").Obj(), spare},
			wantMissing: true, restore: initialRequests, wantRestoredOld: 2,
		},
		"remove one reference to the same template": {
			newPodSets: []kueue.PodSet{*utiltestingapi.MakePodSet("main", 1).Image("example.com/worker:v1").ResourceClaimTemplate("first", "template-a").Obj(), spare},
			newAdmission: utiltestingapi.MakeAdmission("dra-cq").
				PodSets(utiltestingapi.MakePodSetAssignment("main").Count(1).Assignment(logical, "default", "1").Obj(),
					utiltestingapi.MakePodSetAssignment("spare").Count(1).Obj()).Obj(),
			wantMissing: true, restore: initialRequests[:1], wantRestoredOld: 1,
		},
		"move references to a different podset": {
			newPodSets: []kueue.PodSet{*utiltestingapi.MakePodSet("main", 1).Image("example.com/worker:v1").Obj(),
				*utiltestingapi.MakePodSet("spare", 1).Image("example.com/worker:v1").ResourceClaimTemplate("first", "template-a").ResourceClaimTemplate("second", "template-a").Obj()},
			newAdmission: utiltestingapi.MakeAdmission("dra-cq").
				PodSets(utiltestingapi.MakePodSetAssignment("main").Count(1).Obj(),
					utiltestingapi.MakePodSetAssignment("spare").Count(1).Assignment(logical, "default", "2").Obj()).Obj(),
			wantMissing: true,
			restore: []workload.DRADeviceRequest{
				{PodSet: "spare", DeviceClass: "class-a", LogicalResource: logical, CountPerPod: 1},
				{PodSet: "spare", DeviceClass: "class-a", LogicalResource: logical, CountPerPod: 1},
			},
			wantRestoredOld: 2,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			defer kueuemetrics.InitMetricVectors(nil)
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			cache := scheduler.New(cl, scheduler.WithResourceMetrics(true),
				scheduler.WithRoleTracker(roletracker.NewFakeRoleTracker(roletracker.RoleFollower)))
			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
			cq := utiltestingapi.MakeClusterQueue("dra-cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(logical, "5").Obj()).Obj()
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			original := utiltestingapi.MakeWorkload("wl", "default").Queue("lq").UID("same-uid").Generation(1).ResourceVersion("1").
				PodSets(*mainA.DeepCopy(), *spare.DeepCopy()).ReserveQuotaAt(admission.DeepCopy(), now).AdmittedAt(true, now)

			// The API forbids changing the references of a reserved Workload.
			changedWhileReserved := original.Clone().PodSets(tc.newPodSets...).Obj()
			errs := webhooks.ValidateWorkloadUpdate(changedWhileReserved.DeepCopy(), original.Clone().Obj())
			if !slices.ContainsFunc(errs, func(err *field.Error) bool {
				return err.Type == field.ErrorTypeInvalid && err.Field == "spec.podSets.0"
			}) {
				t.Fatalf("Expected reserved PodSet mutation to be rejected, got %v", errs)
			}
			// Release the quota, edit the pending Workload, and admit it again.
			pending := original.Clone().ResourceVersion("2")
			workload.UnsetQuotaReservationWithCondition(pending.Obj(), "Released", "Quota released", now)
			modified := pending.Clone().Generation(2).ResourceVersion("3").PodSets(tc.newPodSets...)
			nextAdmission := admission
			if tc.newAdmission != nil {
				nextAdmission = tc.newAdmission
			}
			reserved := modified.Clone().ResourceVersion("4").ReserveQuotaAt(nextAdmission.DeepCopy(), now).AdmittedAt(true, now).Obj()
			for _, transition := range [][2]*kueue.Workload{
				{original.Obj(), pending.Obj()}, {pending.Obj(), modified.Obj()}, {modified.Obj(), reserved},
			} {
				if errs := webhooks.ValidateWorkloadUpdate(transition[1].DeepCopy(), transition[0].DeepCopy()); len(errs) != 0 {
					t.Fatalf("Expected valid workload transition %s -> %s, got %v", transition[0].ResourceVersion, transition[1].ResourceVersion, errs)
				}
			}

			if !cache.AddOrUpdateWorkload(ctx, log, original.Obj(), workload.WithDRADeviceRequests(initialRequests)) {
				t.Fatal("expected initial workload to be added to the cache")
			}
			expectReservedGaugeValue(t, oldLabels, 2)

			// A follower's informer can miss both pending versions and see just the new reservation.
			var opts []workload.InfoOption
			if tc.fresh != nil {
				opts = append(opts, workload.WithDRADeviceRequests(tc.fresh))
			}
			if !cache.AddOrUpdateWorkload(ctx, log, reserved, opts...) {
				t.Fatal("expected same-UID update to be added to the cache")
			}
			if got := cache.DRADeviceRequestsMissing(log, reserved); got != tc.wantMissing {
				t.Errorf("DRADeviceRequestsMissing = %t, want %t", got, tc.wantMissing)
			}
			expectReservedGaugeValue(t, oldLabels, tc.wantOldGauge)
			if tc.restore != nil {
				cache.RestoreDRADeviceRequests(log, reserved, tc.restore)
				if cache.DRADeviceRequestsMissing(log, reserved) {
					t.Error("restoring the new reservation left its DRA requests missing")
				}
				expectReservedGaugeValue(t, oldLabels, tc.wantRestoredOld)
			}
			if tc.wantNewGauge > 0 {
				expectReservedGaugeValue(t, newLabels, tc.wantNewGauge)
				cache.RestoreDRADeviceRequests(log, reserved, initialRequests)
				expectReservedGaugeValue(t, newLabels, tc.wantNewGauge)
				expectReservedGaugeValue(t, oldLabels, 0)
			}
		})
	}
}

func expectReservedGaugeValue(t *testing.T, labels map[string]string, want float64) {
	t.Helper()
	points := utiltestingmetrics.CollectFilteredGaugeVec(kueuemetrics.ClusterQueueDRADevicesReserved, labels)
	if len(points) != 1 || points[0].Value != want {
		t.Fatalf("Reserved DRA gauge %v = %v, want %g", labels, points, want)
	}
}

func TestCoveredSliceRetainsDRADeviceRequests(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, true)
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
	const logical corev1.ResourceName = "example.com/gpu"
	for name, tc := range map[string]struct {
		uid       string
		template  string
		fresh     string
		wantClass string
	}{
		"same workload":       {"old", "template", "", "class-a"},
		"different UID":       {"recreated", "template", "", ""},
		"different reference": {"old", "new-template", "", ""},
		"fresh requests":      {"old", "template", "class-b", "class-b"},
	} {
		t.Run(name, func(t *testing.T) {
			defer kueuemetrics.InitMetricVectors(nil)
			ctx, log := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			cache := scheduler.New(cl, scheduler.WithResourceMetrics(true), scheduler.WithRoleTracker(roletracker.NewFakeRoleTracker(roletracker.RoleFollower)))
			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
			cq := utiltestingapi.MakeClusterQueue("cq").ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(logical, "10").Obj()).Obj()
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			now := time.Now().Truncate(time.Second)
			makeSlice := func(name, uid, template string, count int32) *kueue.Workload {
				return utiltestingapi.MakeWorkload(name, "ns").UID(types.UID(uid)).
					Annotation(kueue.WorkloadSliceNameAnnotation, "old").
					ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job", "job-uid").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet("main", int(count)).ResourceClaimTemplate("gpu", template).Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment("main").Count(count).
						Assignment(logical, "default", "2").Obj()).Obj(), now).Obj()
			}
			reqs := func(class string) []workload.DRADeviceRequest {
				return []workload.DRADeviceRequest{{PodSet: "main", DeviceClass: class, LogicalResource: logical, CountPerPod: 1}}
			}
			old := makeSlice("old", "old", "template", 2)
			replacement := makeSlice("new", "new", "template", 3)
			replacement.Status.Admission.PodSetAssignments[0].ResourceUsage[logical] = resource.MustParse("3")
			cache.AddOrUpdateWorkload(ctx, log, old, workload.WithDRADeviceRequests(reqs("class-a")))
			cache.AddOrUpdateWorkload(ctx, log, replacement, workload.WithDRADeviceRequests(reqs("class-a")))
			labels := map[string]string{"cluster_queue": "cq", "device_class": "class-a", "flavor": "default", "replica_role": roletracker.RoleFollower}
			expectReservedGaugeValue(t, labels, 3)
			updated := makeSlice("old", tc.uid, tc.template, 2)
			if tc.fresh != "" {
				cache.AddOrUpdateWorkload(ctx, log, updated, workload.WithDRADeviceRequests(reqs(tc.fresh)))
			} else {
				cache.AddOrUpdateWorkload(ctx, log, updated)
			}
			expectReservedGaugeValue(t, labels, 3)
			if err := cache.DeleteWorkload(log, workload.Key(replacement)); err != nil {
				t.Fatal(err)
			}
			want := float64(0)
			if tc.wantClass == "class-a" {
				want = 2
			}
			expectReservedGaugeValue(t, labels, want)
			if tc.wantClass == "class-b" {
				labels["device_class"] = "class-b"
				expectReservedGaugeValue(t, labels, 2)
			}
		})
	}
}

func TestCoveredSliceMetricRecoveryWindow(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.KueueDRAIntegration, true)
	features.SetFeatureGateDuringTest(t, features.ElasticJobsViaWorkloadSlices, true)
	const logical corev1.ResourceName = "example.com/gpu"
	for _, openBeforeCover := range []bool{true, false} {
		name := "open while covered"
		if openBeforeCover {
			name = "open while charged"
		}
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			t.Cleanup(func() { kueuemetrics.ClearClusterQueueDRADevicesReservedMetrics("cq") })
			cl := utiltesting.NewClientBuilder().WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).Build()
			cache := scheduler.New(cl, scheduler.WithResourceMetrics(true), scheduler.WithRoleTracker(roletracker.NewFakeRoleTracker(roletracker.RoleFollower)))
			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
			cq := utiltestingapi.MakeClusterQueue("cq").ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(logical, "10").Obj()).Obj()
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				t.Fatal(err)
			}
			now := time.Now().Truncate(time.Second)
			base := utiltestingapi.MakeWorkload("", "ns").Annotation(kueue.WorkloadSliceNameAnnotation, "old").
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job", "job-uid").Creation(now).ResourceVersion("1")
			old := base.Clone().Name("old").UID("old").PodSets(*utiltestingapi.MakePodSet("main", 2).ResourceClaimTemplate("gpu", "template").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment("main").Count(2).Assignment(logical, "default", "2").Obj()).Obj(), now).Obj()
			replacement := base.Clone().Name("new").UID("new").PodSets(*utiltestingapi.MakePodSet("main", 3).ResourceClaimTemplate("gpu", "template").Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(utiltestingapi.MakePodSetAssignment("main").Count(3).Assignment(logical, "default", "3").Obj()).Obj(), now).Obj()
			cache.AddOrUpdateWorkload(ctx, log, old)
			deadline := now.Add(2 * time.Minute)
			open := func() {
				if !cache.StartDRADeviceRequestsRestore(old, deadline) {
					t.Error("could not start metric recovery")
				}
			}
			check := func(wl *kueue.Workload, wantMissing bool, wantDeadline time.Time) {
				t.Helper()
				missing, gotDeadline := cache.DRADeviceRequestsRestoreState(wl)
				if missing != wantMissing || !gotDeadline.Equal(wantDeadline) {
					t.Errorf("missing %t, deadline %v; want %t, %v", missing, gotDeadline, wantMissing, wantDeadline)
				}
			}
			if openBeforeCover {
				open()
			}
			cache.AddOrUpdateWorkload(ctx, log, replacement)
			if !openBeforeCover {
				open()
			}
			check(old, true, deadline)
			updated := old.DeepCopy()
			updated.ResourceVersion = "2"
			cache.AddOrUpdateWorkload(ctx, log, updated)
			check(updated, true, deadline)
			if cache.RestoreDRADeviceRequests(log, old, []workload.DRADeviceRequest{{PodSet: "main", DeviceClass: "class", LogicalResource: logical, CountPerPod: 1}}) {
				t.Error("accepted stale resourceVersion")
			}
			check(updated, true, deadline)
			if err := cache.DeleteWorkload(log, workload.Key(replacement)); err != nil {
				t.Fatal(err)
			}
			check(updated, true, deadline)
			if !cache.RestoreDRADeviceRequests(log, updated, []workload.DRADeviceRequest{{PodSet: "main", DeviceClass: "class", LogicalResource: logical, CountPerPod: 1}}) {
				t.Fatal("could not restore uncovered slice")
			}
			check(updated, false, time.Time{})
			expectReservedGaugeValue(t, map[string]string{"cluster_queue": "cq", "device_class": "class", "flavor": "default", "replica_role": roletracker.RoleFollower}, 2)
		})
	}
}
