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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-base/featuregate"
	"k8s.io/component-base/metrics/testutil"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/ktesting"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueuealpha "sigs.k8s.io/kueue/apis/kueue/v1alpha1"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/simulator"
	simulatortesting "sigs.k8s.io/kueue/pkg/cache/scheduler/simulator/testing"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/was"
	"sigs.k8s.io/kueue/pkg/constants"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/scheduler/flavorassigner"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/util/routine"
	"sigs.k8s.io/kueue/pkg/util/slices"
	utiltas "sigs.k8s.io/kueue/pkg/util/tas"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workloadslicing"
)

func TestShouldFailFastTASReplacement(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	wl := utiltestingapi.MakeWorkload("wl", "default").
		UnhealthyNodes("x1", "x2").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
			PodSets(utiltestingapi.MakePodSetAssignment("main").
				Count(2).
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
					Obj()).
				Obj()).
			Obj(), now).
		AdmittedAt(true, now).
		Obj()
	cases := map[string]struct {
		multipleNodes bool
		failFast      bool
		mode          flavorassigner.FlavorAssignmentMode
		wantFailFast  bool
	}{
		"both gates disabled": {
			mode: flavorassigner.NoFit,
		},
		"multiple-node replacement enabled and fail-fast disabled": {
			multipleNodes: true,
			mode:          flavorassigner.NoFit,
		},
		"multiple-node replacement disabled and fail-fast enabled": {
			failFast:     true,
			mode:         flavorassigner.NoFit,
			wantFailFast: true,
		},
		"both gates enabled": {
			multipleNodes: true,
			failFast:      true,
			mode:          flavorassigner.NoFit,
			wantFailFast:  true,
		},
		"both gates enabled with a fitting replacement": {
			multipleNodes: true,
			failFast:      true,
			mode:          flavorassigner.Fit,
		},
		"both gates enabled with a replacement requiring preemption": {
			multipleNodes: true,
			failFast:      true,
			mode:          flavorassigner.Preempt,
			wantFailFast:  true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.TASReplaceMultipleFailedNodes, tc.multipleNodes)
			features.SetFeatureGateDuringTest(t, features.TASFailedNodeReplacementFailFast, tc.failFast)
			if got := shouldFailFastTASReplacement(wl, tc.mode); got != tc.wantFailFast {
				t.Errorf("shouldFailFastTASReplacement() = %v, want %v", got, tc.wantFailFast)
			}
		})
	}
}

func newTryDeferFailedTASReplacementFixture(t *testing.T) (context.Context, logr.Logger, *Scheduler, *schdcache.Snapshot, *entry, *kueue.Workload) {
	t.Helper()

	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now().Truncate(time.Second)
	topology := *utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	nodes := []corev1.Node{
		*testingnode.MakeNode("x6").
			Label("tas-node", "true").
			Label("replacement", "x6").
			Label(corev1.LabelHostname, "x6").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().Obj(),
	}
	flavor := *utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName(topology.Name).
		Obj()
	clusterQueue := *utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas(flavor.Name).
			Resource(corev1.ResourceCPU, "2").
			Resource(corev1.ResourceMemory, "4Gi").
			Obj()).
		Obj()
	victim := *utiltestingapi.MakeWorkload("victim", "default").
		UID("wl-victim").
		Queue("tas-main").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "2").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "2").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&topology)).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x6"}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), now,
		).
		AdmittedAt(true, now).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadEvicted,
			Status:             metav1.ConditionTrue,
			Reason:             "Preempted",
			Message:            "Preempted to accommodate a workload",
			LastTransitionTime: metav1.NewTime(now),
		}).
		SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
		Obj()
	foo := *utiltestingapi.MakeWorkload("foo", "default").
		UID("wl-foo").
		UnhealthyNodes("x0").
		Queue("tas-main").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			NodeSelector(map[string]string{"replacement": "x6"}).
			Request(corev1.ResourceCPU, "2").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "2").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&topology)).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(), now,
		).
		AdmittedAt(true, now).
		Obj()

	cl := utiltesting.NewClientBuilder().
		WithLists(
			&corev1.NodeList{Items: nodes},
			&kueue.TopologyList{Items: []kueue.Topology{topology}},
			&kueue.WorkloadList{Items: []kueue.Workload{victim, foo}},
		).
		Build()
	cqCache := schdcache.New(cl)
	for i := range nodes {
		cqCache.TASCache().SyncNode(&nodes[i])
	}
	cqCache.AddOrUpdateResourceFlavor(log, &flavor)
	cqCache.AddOrUpdateTopology(log, &topology)
	if err := cqCache.AddClusterQueue(ctx, &clusterQueue); err != nil {
		t.Fatalf("Adding ClusterQueue: %v", err)
	}
	for _, w := range []*kueue.Workload{&victim, &foo} {
		if !cqCache.AddOrUpdateWorkload(ctx, log, w) {
			t.Fatalf("Adding Workload %s", w.Name)
		}
	}
	snapshot, err := cqCache.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Taking snapshot: %v", err)
	}
	qManager := qcache.NewManagerForUnitTests(cl, cqCache)
	scheduler := New(qManager, cqCache, cl, &utiltesting.EventRecorder{}, WithFailedTASReplacementRecoveryTimeout(new(time.Minute)))
	e := &entry{
		Info:                 *workload.NewInfo(log, &foo),
		clusterQueueSnapshot: snapshot.ClusterQueue("tas-main"),
	}
	return ctx, log, scheduler, snapshot, e, &victim
}

// TestTryDeferFailedTASReplacementRestoresVictim verifies that the deferral
// simulation restores the victim workload in the shared snapshot before the
// next scheduler entry can observe it. A full scheduling pass cannot catch
// this: assignments are computed during nomination, before the deferral runs.
func TestTryDeferFailedTASReplacementRestoresVictim(t *testing.T) {
	ctx, log, scheduler, snapshot, e, victim := newTryDeferFailedTASReplacementFixture(t)
	if !scheduler.tryDeferFailedTASReplacement(ctx, log, e, snapshot) {
		t.Fatal("tryDeferFailedTASReplacement() = false, want true")
	}
	if got := snapshot.ClusterQueue("tas-main").Workloads[workload.Key(victim)]; got == nil || len(got.Usage().Quota.Assigned) == 0 {
		t.Fatal("victim is missing or has no usage in the snapshot after deferral; the simulated usage was not restored")
	}
}

func TestTryDeferFailedTASReplacementHonorsGuards(t *testing.T) {
	// Use the real fixture so each guard is exercised without relying on a
	// nil-snapshot panic to fail.
	cases := map[string]struct {
		gate    bool
		timeout time.Duration
		want    bool
	}{
		"enabled": {
			gate:    true,
			timeout: time.Minute,
			want:    true,
		},
		"feature gate disabled": {
			gate:    false,
			timeout: time.Minute,
		},
		"zero recovery timeout": {
			gate: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.TASNodeReplacementDeferFailFastWhenUsefulInflightEvictions, tc.gate)
			ctx, log, scheduler, snapshot, e, _ := newTryDeferFailedTASReplacementFixture(t)
			scheduler.failedTASReplacementRecoveryTimeout = tc.timeout
			if got := scheduler.tryDeferFailedTASReplacement(ctx, log, e, snapshot); got != tc.want {
				t.Fatalf("tryDeferFailedTASReplacement() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestUpdateUnhealthyNodesAfterTASReplacement(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	makeWorkload := func(unhealthy []string, podSets ...kueue.PodSetAssignment) *kueue.Workload {
		return utiltestingapi.MakeWorkload("wl", "default").
			UnhealthyNodes(unhealthy...).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").PodSets(podSets...).Obj(), now).
			AdmittedAt(true, now).
			Obj()
	}
	hostnameAssignment := func(name string, count int32, nodes ...string) kueue.PodSetAssignment {
		ta := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname})
		for _, node := range nodes {
			ta = ta.Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{node}, 1).Obj())
		}
		return utiltestingapi.MakePodSetAssignment(kueue.PodSetReference(name)).
			Count(count).
			TopologyAssignment(ta.Obj()).
			Obj()
	}
	cases := map[string]struct {
		multipleNodes bool
		wl            *kueue.Workload
		want          []kueue.UnhealthyNode
	}{
		"a re-placed group drops every unhealthy node the new assignment left": {
			multipleNodes: true,
			wl: makeWorkload([]string{"x1", "x2"},
				hostnameAssignment("leader", 1, "x3"),
				hostnameAssignment("worker", 2, "x4", "x5")),
			want: nil,
		},
		"a node that is still assigned stays queued for a later pass": {
			multipleNodes: true,
			wl: makeWorkload([]string{"x1", "x2"},
				hostnameAssignment("leader", 1, "x3"),
				hostnameAssignment("worker", 2, "x2", "x4")),
			want: []kueue.UnhealthyNode{{Name: "x2"}},
		},
		"single-node replacement clears the whole field": {
			wl:   makeWorkload([]string{"x1"}, hostnameAssignment("leader", 1, "x2")),
			want: nil,
		},
		"without a hostname-scoped assignment no unhealthy node maps back": {
			multipleNodes: true,
			wl: makeWorkload([]string{"x1", "x2"},
				utiltestingapi.MakePodSetAssignment("leader").
					Count(1).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"cloud.com/block", "cloud.com/rack"}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"b1", "r1"}, 1).Obj()).
						Obj()).
					Obj()),
			want: nil,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.TASReplaceMultipleFailedNodes, tc.multipleNodes)
			updateUnhealthyNodesAfterTASReplacement(logr.Discard(), tc.wl, "x1")
			if diff := cmp.Diff(tc.want, tc.wl.Status.UnhealthyNodes, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Unexpected unhealthy nodes after replacement (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestScheduleForTAS(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	const (
		cpuCredits = "cpu_credits"

		tasBlockLabel = "cloud.com/topology-block"
		tasRackLabel  = "cloud.provider.com/rack"
	)
	defaultSingleNode := []corev1.Node{
		*testingnode.MakeNode("x1").
			Label("tas-node", "true").
			Label(corev1.LabelHostname, "x1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	//        b1                   b2
	//     /      \             /      \
	//    r1       r2          r1       r2
	//  /  |  \     |           |        |
	// x2  x3  x4  x1          x5       x6
	defaultNodes := []corev1.Node{
		*testingnode.MakeNode("b1-r1-x1").
			Label("tas-node", "true").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r2-x2").
			Label("tas-node", "true").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x2").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r2-x3").
			Label("tas-node", "true").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x3").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b1-r2-x4").
			Label("tas-node", "true").
			Label(tasBlockLabel, "b1").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x4").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r2-x5").
			Label("tas-node", "true").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r1").
			Label(corev1.LabelHostname, "x5").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("b2-r2-x6").
			Label("tas-node", "true").
			Label(tasBlockLabel, "b2").
			Label(tasRackLabel, "r2").
			Label(corev1.LabelHostname, "x6").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
				corev1.ResourcePods:   resource.MustParse("40"),
			}).
			Ready().
			Obj(),
	}

	//    r1
	//  /  |  \
	// x1  x2  x3
	nodesWithZeroCapacityInstance := []corev1.Node{
		*testingnode.MakeNode("x1").
			Label("tas-node", "true").
			Label(corev1.LabelHostname, "x1").
			Label(tasRackLabel, "r1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("0"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("x2").
			Label("tas-node", "true").
			Label(corev1.LabelHostname, "x2").
			Label(tasRackLabel, "r1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("x3").
			Label("tas-node", "true").
			Label(corev1.LabelHostname, "x3").
			Label(tasRackLabel, "r1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	defaultSingleLevelTopology := *utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	defaultTwoLevelTopology := *utiltestingapi.MakeTopology("tas-two-level").
		Levels(tasRackLabel, corev1.LabelHostname).
		Obj()
	defaultThreeLevelTopology := *utiltestingapi.MakeTopology("tas-three-level").
		Levels(tasBlockLabel, tasRackLabel, corev1.LabelHostname).
		Obj()
	defaultFlavor := *utiltestingapi.MakeResourceFlavor("default").Obj()
	creditsFlavor := *utiltestingapi.MakeResourceFlavor("credits").Obj()
	defaultTASFlavor := *utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName("tas-single-level").
		Obj()
	defaultTASTwoLevelFlavor := *utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName("tas-two-level").
		Obj()
	defaultTASThreeLevelFlavor := *utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName("tas-three-level").
		Obj()
	defaultFlavorWithTAS := *utiltestingapi.MakeResourceFlavor("default").
		NodeLabel("tas-node", "true").
		TopologyName("tas-single-level").
		Obj()
	defaultClusterQueue := *utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").
			Resource(corev1.ResourceMemory, "50Gi").Obj()).
		Obj()
	splitResourceGroupClusterQueue := *utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("tas-default").
				Resource(corev1.ResourceCPU, "50").Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("default").
				Resource(corev1.ResourceMemory, "50Gi").Obj(),
		).
		Obj()
	defaultProvCheck := *utiltestingapi.MakeAdmissionCheck("prov-check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Condition(metav1.Condition{
			Type:   kueue.AdmissionCheckActive,
			Status: metav1.ConditionTrue,
		}).
		Obj()
	defaultCustomCheck := *utiltestingapi.MakeAdmissionCheck("custom-check").
		ControllerName("custom-admission-check-controller").
		Condition(metav1.Condition{
			Type:   kueue.AdmissionCheckActive,
			Status: metav1.ConditionTrue,
		}).
		Obj()
	clusterQueueWithProvReq := *utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").
			Resource(corev1.ResourceMemory, "50Gi").Obj()).
		AdmissionChecks(kueue.AdmissionCheckReference(defaultProvCheck.Name)).
		Obj()
	clusterQueueWithCustomCheck := *utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").
			Resource(corev1.ResourceMemory, "50Gi").Obj()).
		AdmissionChecks(kueue.AdmissionCheckReference(defaultCustomCheck.Name)).
		Obj()
	defaultCapacityBufferCheck := *utiltestingapi.MakeAdmissionCheck("capacity-buffer-check").
		ControllerName(kueuealpha.CapacityBufferControllerName).
		Condition(metav1.Condition{
			Type:   kueue.AdmissionCheckActive,
			Status: metav1.ConditionTrue,
		}).
		Obj()
	clusterQueueWithCapacityBuffer := *utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").
			Resource(corev1.ResourceMemory, "50Gi").Obj()).
		AdmissionChecks(kueue.AdmissionCheckReference(defaultCapacityBufferCheck.Name)).
		Obj()
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("tas-main", "default").ClusterQueue("tas-main").Obj(),
		*utiltestingapi.MakeLocalQueue("tas-other", "default").ClusterQueue("tas-other").Obj(),
	}
	eventIgnoreMessage := cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")

	singleThreeCPUNode := []corev1.Node{
		*testingnode.MakeNode("x1").
			Label("tas-node", "true").
			Label(corev1.LabelHostname, "x1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("3"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}

	// foo takes a second pass in tas-main holding 3 CPUs, and needs the node that the
	// higher-priority blocker holds in tas-other, which borrows 1 CPU.
	cohortSecondPassClusterQueues := func(mainCPU, lenderCPU string) []kueue.ClusterQueue {
		return []kueue.ClusterQueue{
			*utiltestingapi.MakeClusterQueue("tas-main").
				Cohort("tas-cohort").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					BorrowWithinCohort:  &kueue.BorrowWithinCohort{Policy: kueue.BorrowWithinCohortPolicyNever},
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
					Resource(corev1.ResourceCPU, mainCPU).Obj()).
				AdmissionChecks(kueue.AdmissionCheckReference(defaultProvCheck.Name)).
				Obj(),
			*utiltestingapi.MakeClusterQueue("tas-other").
				Cohort("tas-cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
					Resource(corev1.ResourceCPU, "1").Obj()).
				Obj(),
			*utiltestingapi.MakeClusterQueue("tas-lender").
				Cohort("tas-cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
					Resource(corev1.ResourceCPU, lenderCPU).Obj()).
				Obj(),
		}
	}
	// tas-main borrows 2 CPUs, more than tas-other.
	cohortSecondPassBorrowing := cohortSecondPassClusterQueues("1", "3")
	// tas-main is within its nominal quota, and tas-other borrows.
	cohortSecondPassWithinNominal := cohortSecondPassClusterQueues("3", "1")
	cohortSecondPassWorkloads := []kueue.Workload{
		*utiltestingapi.MakeWorkload("foo", "default").
			Queue("tas-main").
			PodSets(*utiltestingapi.MakePodSet("one", 3).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj()).
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "3").
							Count(3).
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
							Obj(),
					).
					Obj(), now,
			).
			AdmissionCheck(kueue.AdmissionCheckState{
				Name:  "prov-check",
				State: kueue.CheckStateReady,
			}).
			Obj(),
		*utiltestingapi.MakeWorkload("blocker", "default").
			Queue("tas-other").
			Priority(10).
			PodSets(*utiltestingapi.MakePodSet("one", 2).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj()).
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("tas-other").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							Count(2).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
								Obj()).
							Obj(),
					).
					Obj(), now,
			).
			AdmittedAt(true, now).
			Obj(),
	}
	cohortSecondPassWantNewAssignments := map[workload.Reference]kueue.Admission{
		"default/foo": *utiltestingapi.MakeAdmission("tas-main").
			PodSets(
				utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "3").
					Count(3).
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
					Obj(),
			).
			Obj(),
	}
	// Replacement moved the original reservation to x2. The old Pod still
	// belongs to that Workload but remains bound to the recovered x1.
	recoveredNode := testingnode.MakeNode("x1").
		Label("tas-node", "true").
		Label(corev1.LabelHostname, "x1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10"),
		}).Ready()
	replacementNodes := []corev1.Node{
		*recoveredNode.Obj(), *recoveredNode.Clone().Name("x2").Label(corev1.LabelHostname, "x2").Obj(),
	}
	jobGVK := batchv1.SchemeGroupVersion.WithKind("Job")
	replacedPod := testingpod.MakePod("old-pod", "default").UID("old-pod-uid").
		NodeName("x1").NodeSelector(corev1.LabelHostname, "x1").Request(corev1.ResourceCPU, "1").
		Annotation(kueue.WorkloadAnnotation, "original").
		Annotation(kueue.PodSetRequiredTopologyAnnotation, corev1.LabelHostname).
		Label(constants.PodSetLabel, "one").OwnerReferenceWithUID("job", jobGVK, "job-uid").
		StatusPhase(corev1.PodRunning).Finalizer("kueue.x-k8s.io/test").DeletionTimestamp(now)
	replacedWorkloads := []kueue.Workload{
		*utiltestingapi.MakeWorkload("original", "default").Queue("tas-main").
			ControllerReference(jobGVK, "job", "job-uid").
			PodSets(*utiltestingapi.MakePodSet("one", 1).RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
				utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "1").Count(1).
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).Obj()).Obj(),
			).Obj(), now).AdmittedAt(true, now).Obj(),
		*utiltestingapi.MakeWorkload("incoming", "default").Queue("tas-main").
			PodSets(*utiltestingapi.MakePodSet("one", 1).RequiredTopologyRequest(corev1.LabelHostname).
				NodeSelector(map[string]string{corev1.LabelHostname: "x1"}).Request(corev1.ResourceCPU, "1").Obj()).Obj(),
	}
	// Fixtures for a lower-priority unmanaged Pod that holds TAS capacity: each
	// node holds 1 CPU, and the unmanaged Pod holds x2.
	unmanagedRackNode := testingnode.MakeNode("x1").
		Label("tas-node", "true").
		Label(tasRackLabel, "r1").
		Label(corev1.LabelHostname, "x1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("10"),
		}).Ready()
	unmanagedRackNodes := []corev1.Node{
		*unmanagedRackNode.Clone().Obj(), *unmanagedRackNode.Clone().Name("x2").Label(corev1.LabelHostname, "x2").Obj(),
	}
	unmanagedPod := testingpod.MakePod("unmanaged", "default").UID("unmanaged-uid").
		NodeName("x2").Request(corev1.ResourceCPU, "1").
		Annotation(kueue.PodSetUnconstrainedTopologyAnnotation, "true").
		PriorityClass("unmanaged-low").Priority(-50).
		StatusPhase(corev1.PodRunning)
	quotaAndUnmanagedPreemptionClusterQueue := *utiltestingapi.MakeClusterQueue("tas-main").
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "2").Obj()).
		Obj()
	lowWorkload := utiltestingapi.MakeWorkload("low", "default").
		UID("low-uid").
		Queue("tas-main").
		Priority(0).
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(tasRackLabel).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
			utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "1").Count(1).
				TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
					Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).Obj()).Obj(),
		).Obj(), now).
		AdmittedAt(true, now)
	highWorkload := utiltestingapi.MakeWorkload("high", "default").
		UID("high-uid").
		JobUID("high-job-uid").
		Queue("tas-main").
		Priority(100).
		PodSets(*utiltestingapi.MakePodSet("one", 2).
			RequiredTopologyRequest(tasRackLabel).
			Request(corev1.ResourceCPU, "1").
			Obj())
	// The Pod of the preempted Workload low, still terminating on x1.
	preemptedPod := testingpod.MakePod("low-pod", "default").UID("low-pod-uid").
		NodeName("x1").Request(corev1.ResourceCPU, "1").
		Annotation(kueue.WorkloadAnnotation, "low").
		Annotation(kueue.PodSetRequiredTopologyAnnotation, tasRackLabel).
		Label(constants.PodSetLabel, "one").OwnerReferenceWithUID("low", jobGVK, "low-job-uid").
		StatusPhase(corev1.PodRunning).Finalizer("kueue.x-k8s.io/test").DeletionTimestamp(now)
	quotaAndUnmanagedPreemptionEvents := []utiltesting.EventRecord{
		utiltesting.MakeEventRecord("default", "low", "EvictedDueToPreempted", corev1.EventTypeNormal).
			Message("Preempted to accommodate a workload (UID: high-uid, JobUID: high-job-uid) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main").
			Obj(),
		utiltesting.MakeEventRecord("default", "low", "Preempted", corev1.EventTypeNormal).
			Message("Preempted to accommodate a workload (UID: high-uid, JobUID: high-job-uid) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main; preemptor effective priority: 100 (base: 100, boost: 0); preemptee effective priority: 0 (base: 0, boost: 0)").
			Obj(),
		utiltesting.MakeEventRecord("default", "high", "PreemptedWorkload", corev1.EventTypeNormal).
			Message("Preempted workload default/low (UID: low-uid) in ClusterQueue tas-main; preemptor effective priority: 100 (base: 100, boost: 0); preemptee effective priority: 0 (base: 0, boost: 0)").
			Obj(),
		utiltesting.MakeEventRecord("default", "high", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).
			Message("couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 1 more needed. Pending the preemption of 1 workload(s)").
			Obj(),
	}
	cases := map[string]tasScheduleForTASCase{
		// A lower-priority Workload holds x1 and half of the quota. The incoming
		// Workload needs both quota preemption and the unmanaged Pod's node.
		"quota preemption also needs the capacity of a lower-priority unmanaged Pod": {
			nodes:           unmanagedRackNodes,
			tasPods:         []corev1.Pod{*unmanagedPod.Clone().Obj()},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{quotaAndUnmanagedPreemptionClusterQueue},
			workloads:       []kueue.Workload{*lowWorkload.Clone().Obj(), *highWorkload.Clone().Obj()},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/high"}},
			wantEvents:      quotaAndUnmanagedPreemptionEvents,
		},
		"quota preemption does not use the capacity of an unmanaged Pod with the same priority": {
			nodes:                unmanagedRackNodes,
			tasPods:              []corev1.Pod{*unmanagedPod.Clone().PriorityClass("").Priority(0).Obj()},
			topologies:           []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors:      []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:        []kueue.ClusterQueue{quotaAndUnmanagedPreemptionClusterQueue},
			workloads:            []kueue.Workload{*lowWorkload.Clone().Obj(), *highWorkload.Clone().Obj()},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/high"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "high", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: topology "tas-two-level" allows to fit only 1 out of 2 pod(s); all pods must fit in a single "cloud.provider.com/rack" topology domain. Total nodes: 2; excluded: resource "cpu": 1`).
					Obj(),
			},
		},
		"workload waits for the terminating Pod of a preempted Workload while a lower-priority unmanaged Pod holds the other node": {
			nodes:           unmanagedRackNodes,
			tasPods:         []corev1.Pod{*preemptedPod.Clone().Obj(), *unmanagedPod.Clone().Obj()},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{quotaAndUnmanagedPreemptionClusterQueue},
			workloads:       []kueue.Workload{*highWorkload.Clone().Obj()},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/high"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "high", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).
					Message("Workload will fit after bound Pods from released TAS reservations terminate or are deleted").Obj(),
			},
		},
		"workload does not wait for a terminating Pod and an unmanaged Pod when the rack is still too small": {
			nodes:           unmanagedRackNodes,
			tasPods:         []corev1.Pod{*preemptedPod.Clone().Obj(), *unmanagedPod.Clone().Obj()},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "3").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*highWorkload.Clone().
					PodSets(*utiltestingapi.MakePodSet("one", 3).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/high"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "high", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: topology "tas-two-level" doesn't allow to fit any of 3 pod(s); all pods must fit in a single "cloud.provider.com/rack" topology domain. Total nodes: 2; excluded: resource "cpu": 2`).
					Obj(),
			},
		},
		"workload is admitted when an unmanaged Pod alone holds the capacity and an unrelated Pod terminates": {
			nodes: []corev1.Node{
				*unmanagedRackNode.Clone().Obj(),
				*unmanagedRackNode.Clone().Name("x2").Label(corev1.LabelHostname, "x2").Obj(),
				*unmanagedRackNode.Clone().Name("x3").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "x3").Obj(),
			},
			tasPods:         []corev1.Pod{*preemptedPod.Clone().NodeName("x3").Obj(), *unmanagedPod.Clone().Obj()},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{quotaAndUnmanagedPreemptionClusterQueue},
			workloads:       []kueue.Workload{*highWorkload.Clone().Obj()},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/high": *utiltestingapi.MakeAdmission("tas-main").PodSets(
					utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "2").Count(2).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).Obj()).Obj(),
				).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "high", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "high", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"two ClusterQueues do not both preempt for the capacity of the same unmanaged Pod in one cycle": {
			nodes: []corev1.Node{
				*unmanagedRackNode.Clone().Obj(),
				*unmanagedRackNode.Clone().Name("x2").Label(corev1.LabelHostname, "x2").Obj(),
				*unmanagedRackNode.Clone().Name("x3").Label(corev1.LabelHostname, "x3").Obj(),
			},
			tasPods:         []corev1.Pod{*unmanagedPod.Clone().Obj()},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues: []kueue.ClusterQueue{
				quotaAndUnmanagedPreemptionClusterQueue,
				*utiltestingapi.MakeClusterQueue("tas-other").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "2").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*lowWorkload.Clone().Obj(),
				*highWorkload.Clone().Creation(now.Add(-2 * time.Second)).Obj(),
				*utiltestingapi.MakeWorkload("low-other", "default").UID("low-other-uid").
					Queue("tas-other").Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 1).RequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-other").PodSets(
						utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "1").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).Obj()).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("high-other", "default").UID("high-other-uid").JobUID("high-other-job-uid").
					Queue("tas-other").Priority(100).Creation(now.Add(-time.Second)).
					PodSets(*utiltestingapi.MakePodSet("one", 2).RequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			// Booking the first preemptor's usage keeps the second from preempting
			// a Workload for the same unmanaged Pod's capacity.
			wantLeft:             map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/high"}},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{"tas-other": {"default/high-other"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low", "EvictedDueToPreempted", corev1.EventTypeNormal).
					Message("Preempted to accommodate a workload (UID: high-uid, JobUID: high-job-uid) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main").
					Obj(),
				utiltesting.MakeEventRecord("default", "low", "Preempted", corev1.EventTypeNormal).
					Message("Preempted to accommodate a workload (UID: high-uid, JobUID: high-job-uid) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main; preemptor effective priority: 100 (base: 100, boost: 0); preemptee effective priority: 0 (base: 0, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "high", "PreemptedWorkload", corev1.EventTypeNormal).
					Message("Preempted workload default/low (UID: low-uid) in ClusterQueue tas-main; preemptor effective priority: 100 (base: 100, boost: 0); preemptee effective priority: 0 (base: 0, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "high", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).
					Message("couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 1 more needed. Pending the preemption of 1 workload(s)").
					Obj(),
				utiltesting.MakeEventRecord("default", "high-other", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).
					Message("couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 1 more needed").
					Obj(),
			},
		},
		// The other ClusterQueue's Workload holds rack r2, so only rack r1 needs
		// the unmanaged Pod. Waiting for victim and the terminating Pod on x1 is
		// enough there; bystander must not be preempted.
		"workload waits for an evicted Workload and a terminating Pod instead of preempting another Workload while a lower-priority unmanaged Pod holds a node": {
			nodes: []corev1.Node{
				*unmanagedRackNode.Clone().Obj(),
				*unmanagedRackNode.Clone().Name("x2").Label(corev1.LabelHostname, "x2").Obj(),
				*unmanagedRackNode.Clone().Name("x3").Label(corev1.LabelHostname, "x3").Obj(),
				*unmanagedRackNode.Clone().Name("x4").Label(corev1.LabelHostname, "x4").Obj(),
				*unmanagedRackNode.Clone().Name("y1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y1").Obj(),
				*unmanagedRackNode.Clone().Name("y2").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y2").Obj(),
				*unmanagedRackNode.Clone().Name("y3").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y3").Obj(),
			},
			tasPods: []corev1.Pod{
				*preemptedPod.Clone().Name("gone-pod").UID("gone-pod-uid").Annotation(kueue.WorkloadAnnotation, "gone").Obj(),
				*unmanagedPod.Clone().Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "4").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-other").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "3").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("victim", "default").UID("victim-uid").Queue("tas-main").Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 1).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "1").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).Obj()).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: "Preempted",
						Message: "Preempted to accommodate a workload", LastTransitionTime: metav1.NewTime(now)}).
					Condition(metav1.Condition{Type: kueue.WorkloadPreempted, Status: metav1.ConditionTrue, Reason: "InClusterQueue",
						Message: "Preempted to accommodate a workload", LastTransitionTime: metav1.NewTime(now)}).
					Obj(),
				*utiltestingapi.MakeWorkload("bystander", "default").UID("bystander-uid").Queue("tas-main").Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 1).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "1").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).Obj()).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("other", "default").UID("other-uid").Queue("tas-other").Priority(1000).
					PodSets(*utiltestingapi.MakePodSet("one", 3).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-other").PodSets(
						utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "3").Count(3).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y2"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y3"}, 1).Obj()).Obj()).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*highWorkload.Clone().
					PodSets(*utiltestingapi.MakePodSet("one", 3).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/high"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "high", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).
					Message("Workload will fit after bound Pods from released TAS reservations terminate or are deleted").Obj(),
			},
		},
		// Rack r2 holds a Workload that high could preempt. Rack r1 fits high
		// once victim and the terminating Pod on x1 are gone and kube-scheduler
		// preempts the unmanaged Pod, so high waits instead of preempting.
		"workload waits for an evicted Workload and a terminating Pod even when it could preempt a Workload in another rack, while a lower-priority unmanaged Pod holds a node": {
			nodes: []corev1.Node{
				*unmanagedRackNode.Clone().Obj(),
				*unmanagedRackNode.Clone().Name("x2").Label(corev1.LabelHostname, "x2").Obj(),
				*unmanagedRackNode.Clone().Name("x3").Label(corev1.LabelHostname, "x3").Obj(),
				*unmanagedRackNode.Clone().Name("y1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y1").Obj(),
				*unmanagedRackNode.Clone().Name("y2").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y2").Obj(),
				*unmanagedRackNode.Clone().Name("y3").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y3").Obj(),
			},
			tasPods: []corev1.Pod{
				*preemptedPod.Clone().Name("gone-pod").UID("gone-pod-uid").Annotation(kueue.WorkloadAnnotation, "gone").Obj(),
				*unmanagedPod.Clone().Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "6").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("victim", "default").UID("victim-uid").Queue("tas-main").Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 1).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "1").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).Obj()).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: "Preempted",
						Message: "Preempted to accommodate a workload", LastTransitionTime: metav1.NewTime(now)}).
					Condition(metav1.Condition{Type: kueue.WorkloadPreempted, Status: metav1.ConditionTrue, Reason: "InClusterQueue",
						Message: "Preempted to accommodate a workload", LastTransitionTime: metav1.NewTime(now)}).
					Obj(),
				*utiltestingapi.MakeWorkload("bystander", "default").UID("bystander-uid").Queue("tas-main").Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 3).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "3").Count(3).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y2"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y3"}, 1).Obj()).Obj()).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*highWorkload.Clone().
					PodSets(*utiltestingapi.MakePodSet("one", 3).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/high"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "high", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).
					Message("Workload will fit after bound Pods from released TAS reservations terminate or are deleted").Obj(),
			},
		},
		// high preempts the Workload in rack r2, since waiting cannot free rack r1.
		// late cannot preempt the unmanaged Pod, so it fits in rack r1 only if
		// high's plan leaves that Pod omitted.
		"workload preempts a Workload in another rack and does not leave a lower-priority unmanaged Pod omitted when waiting is not enough": {
			nodes: []corev1.Node{
				*unmanagedRackNode.Clone().Obj(),
				*unmanagedRackNode.Clone().Name("x2").Label(corev1.LabelHostname, "x2").Obj(),
				*unmanagedRackNode.Clone().Name("x3").Label(corev1.LabelHostname, "x3").Obj(),
				*unmanagedRackNode.Clone().Name("y1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y1").Obj(),
				*unmanagedRackNode.Clone().Name("y2").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y2").Obj(),
				*unmanagedRackNode.Clone().Name("y3").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y3").Obj(),
			},
			tasPods:         []corev1.Pod{*unmanagedPod.Clone().Obj()},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "5").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-other").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "3").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("bystander", "default").UID("bystander-uid").Queue("tas-main").Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 3).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "3").Count(3).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y2"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y3"}, 1).Obj()).Obj()).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*highWorkload.Clone().
					PodSets(*utiltestingapi.MakePodSet("one", 3).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("late", "default").UID("late-uid").Queue("tas-other").Priority(-100).
					PodSets(*utiltestingapi.MakePodSet("one", 3).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Priority(-100).Obj()).
					Obj(),
			},
			wantLeft:             map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/high"}},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{"tas-other": {"default/late"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "bystander", "EvictedDueToPreempted", corev1.EventTypeNormal).
					Message("Preempted to accommodate a workload (UID: high-uid, JobUID: high-job-uid) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main").
					Obj(),
				utiltesting.MakeEventRecord("default", "bystander", "Preempted", corev1.EventTypeNormal).
					Message("Preempted to accommodate a workload (UID: high-uid, JobUID: high-job-uid) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main; preemptor effective priority: 100 (base: 100, boost: 0); preemptee effective priority: 0 (base: 0, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "high", "PreemptedWorkload", corev1.EventTypeNormal).
					Message("Preempted workload default/bystander (UID: bystander-uid) in ClusterQueue tas-main; preemptor effective priority: 100 (base: 100, boost: 0); preemptee effective priority: 0 (base: 0, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "high", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).
					Message("couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 1 more needed. Pending the preemption of 1 workload(s)").
					Obj(),
				utiltesting.MakeEventRecord("default", "late", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: topology "tas-two-level" allows to fit only 2 out of 3 pod(s); all pods must fit in a single "cloud.provider.com/rack" topology domain. Total nodes: 6; excluded: resource "cpu": 4`).
					Obj(),
			},
		},
		// high can only fit in rack r2, held by a Workload it cannot preempt. late
		// cannot preempt the unmanaged Pod, so it fits only if the planner leaves
		// that Pod omitted after high's search.
		"a Workload with no preemption target does not leave a lower-priority unmanaged Pod omitted for later Workloads": {
			nodes: []corev1.Node{
				*unmanagedRackNode.Clone().Obj(),
				*unmanagedRackNode.Clone().Name("x2").Label(corev1.LabelHostname, "x2").Obj(),
				*unmanagedRackNode.Clone().Name("y1").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y1").Obj(),
				*unmanagedRackNode.Clone().Name("y2").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y2").Obj(),
				*unmanagedRackNode.Clone().Name("y3").Label(tasRackLabel, "r2").Label(corev1.LabelHostname, "y3").Obj(),
			},
			tasPods:         []corev1.Pod{*unmanagedPod.Clone().Obj()},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "3").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-third").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "3").Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-other").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "1").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("blocker", "default").UID("blocker-uid").Queue("tas-main").Priority(200).
					PodSets(*utiltestingapi.MakePodSet("one", 1).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "1").Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).Obj()).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("other", "default").UID("other-uid").Queue("tas-third").Priority(1000).
					PodSets(*utiltestingapi.MakePodSet("one", 3).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-third").PodSets(
						utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "3").Count(3).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y2"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y3"}, 1).Obj()).Obj()).Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*highWorkload.Clone().
					PodSets(*utiltestingapi.MakePodSet("one", 3).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("late", "default").UID("late-uid").Queue("tas-other").Priority(-100).
					PodSets(*utiltestingapi.MakePodSet("one", 1).RequiredTopologyRequest(tasRackLabel).Request(corev1.ResourceCPU, "1").Priority(-100).Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main":  {"default/high"},
				"tas-other": {"default/late"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "high", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).
					Message("couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 1 more needed").
					Obj(),
				utiltesting.MakeEventRecord("default", "late", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: topology "tas-two-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "cloud.provider.com/rack" topology domain. Total nodes: 5; excluded: resource "cpu": 5`).
					Obj(),
			},
		},
		"quota preemption with a lower-priority unmanaged Pod; residual accounting disabled": {
			nodes:           unmanagedRackNodes,
			tasPods:         []corev1.Pod{*unmanagedPod.Clone().Obj()},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{quotaAndUnmanagedPreemptionClusterQueue},
			workloads:       []kueue.Workload{*lowWorkload.Clone().Obj(), *highWorkload.Clone().Obj()},
			featureGates:    map[featuregate.Feature]bool{features.TASResidualPodAccounting: false},
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/high"}},
			wantEvents:      quotaAndUnmanagedPreemptionEvents,
		},
		"workload waits when a recovered node still holds a terminating pod left by failed-node replacement": {
			nodes:           replacementNodes,
			tasPods:         []corev1.Pod{*replacedPod.Obj()},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads:       replacedWorkloads,
			wantLeft:        map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/incoming"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "incoming", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).
					Message("Workload will fit after bound Pods from released TAS reservations terminate or are deleted").Obj(),
			},
		},
		"workload is admitted on a recovered node once the pod left by failed-node replacement is terminal": {
			nodes:           replacementNodes,
			tasPods:         []corev1.Pod{*replacedPod.Clone().StatusPhase(corev1.PodFailed).Obj()},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads:       replacedWorkloads,
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/incoming": *utiltestingapi.MakeAdmission("tas-main").PodSets(
					utiltestingapi.MakePodSetAssignment("one").Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).Obj()).Obj(),
				).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "incoming", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "incoming", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"initial scheduling; one-byte memory request fits on a 2Gi node with vectorized requests disabled": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("2Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("tiny-memory", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceMemory, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/tiny-memory": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceMemory, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "tiny-memory", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "tiny-memory", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.VectorizedResourceRequests: false,
			},
		},
		"initial scheduling; a PodSet whose Pods request nothing gets a free Pod slot": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-main").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
					Resource(corev1.ResourcePods, "10").Obj()).
				Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("no-requests", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/no-requests": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourcePods, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "no-requests", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "no-requests", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		// Verifies TAS reads memory from PodSpec (1.5Gi/pod) not from quota-derived values.
		// Each node has 2Gi memory, so 2 pods cannot fit on a single node.
		"initial scheduling; TAS uses podspec memory for placement": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "1536Mi").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2000m").
						Assignment(corev1.ResourceMemory, "tas-default", "3Gi").
						Count(2).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload with a PodSet of size zero": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("launcher", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 0).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("launcher").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, "tas-default", "0").
							Count(0).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload in CQ with ProvisioningRequest; second pass; baseline scenario": {
			nodes:           defaultSingleNode,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{clusterQueueWithProvReq},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-default", "1000m").
									DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
									Obj(),
							).
							Obj(), now,
					).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStateReady,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			wantClusterQueueACWaitTime: map[string]histogramObservations{
				"tas-main": {Count: 1, Sum: 1},
			},
			wantLocalQueueACWaitTime: map[string]histogramObservations{
				"default/tas-main": {Count: 1, Sum: 1},
			},
		},
		"workload in CQ with ProvisioningRequest; second pass; reports reservation wait time": {
			nodes:           defaultSingleNode,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{clusterQueueWithProvReq},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
								Obj()).
							Obj(),
						now.Add(-30*time.Second),
					).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStateReady,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-main, wait time since reservation was 31s").
					Obj(),
			},
			wantClusterQueueACWaitTime: map[string]histogramObservations{
				"tas-main": {Count: 1, Sum: 31},
			},
			wantLocalQueueACWaitTime: map[string]histogramObservations{
				"default/tas-main": {Count: 1, Sum: 31},
			},
		},
		"workload in CQ with ProvisioningRequest; second pass; multi-resource workload fully consumes quota": {
			// Verifies the second pass does not re-fit a multi-resource
			// workload against quota that already includes its own first-pass
			// reservation.
			nodes:           defaultSingleNode,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "1").
						Resource(corev1.ResourceMemory, "1Gi").Obj()).
					AdmissionChecks(kueue.AdmissionCheckReference(defaultProvCheck.Name)).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "1Gi").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-default", "1000m").
									Assignment(corev1.ResourceMemory, "tas-default", "1Gi").
									DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
									Obj(),
							).
							Obj(), now,
					).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStateReady,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							Assignment(corev1.ResourceMemory, "tas-default", "1Gi").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			wantClusterQueueACWaitTime: map[string]histogramObservations{"tas-main": {Count: 1, Sum: 1}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/tas-main": {Count: 1, Sum: 1}},
		},
		"workload in CQ with ProvisioningRequest; second pass; preempts under a pods quota": {
			// foo only fits on x1 once blocker is gone. Its reservation already counts
			// its Pods; counted twice, they would exceed the pods quota even without
			// blocker, and nothing would be preempted.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "10").
						Resource(corev1.ResourcePods, "8").Obj()).
					AdmissionChecks(kueue.AdmissionCheckReference(defaultProvCheck.Name)).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-default", "3").
									Assignment(corev1.ResourcePods, "tas-default", "3").
									Count(3).
									DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
									Obj(),
							).
							Obj(), now,
					).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStateReady,
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("blocker", "default").
					Queue("tas-main").
					Priority(-1).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-default", "2").
									Assignment(corev1.ResourcePods, "tas-default", "2").
									Count(2).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "3").
							Assignment(corev1.ResourcePods, "tas-default", "3").
							Count(3).
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "blocker", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "blocker", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"workload in CQ with ProvisioningRequest; second pass; preempts when the cpu quota exactly covers the reserved workloads": {
			// Regression test for #18597. foo holds 3 of the 5 CPUs of quota and
			// blocker the other 2. foo's reservation already counts its CPUs; if
			// counted twice, they would not fit even with blocker evicted, so
			// nothing would be preempted.
			nodes:           singleThreeCPUNode,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "5").Obj()).
					AdmissionChecks(kueue.AdmissionCheckReference(defaultProvCheck.Name)).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-default", "3").
									Count(3).
									DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
									Obj(),
							).
							Obj(), now,
					).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStateReady,
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("blocker", "default").
					Queue("tas-main").
					Priority(-1).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-default", "2").
									Count(2).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "3").
							Count(3).
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "blocker", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "blocker", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"workload in CQ with ProvisioningRequest; second pass; does not reclaim within the cohort while its ClusterQueue borrows": {
			nodes:              singleThreeCPUNode,
			admissionChecks:    []kueue.AdmissionCheck{defaultProvCheck},
			topologies:         []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors:    []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:      cohortSecondPassBorrowing,
			workloads:          cohortSecondPassWorkloads,
			wantNewAssignments: cohortSecondPassWantNewAssignments,
			eventCmpOpts:       cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"workload in CQ with ProvisioningRequest; second pass; does not reclaim within the cohort while its ClusterQueue borrows; fair sharing": {
			fairSharing:        &config.FairSharing{},
			nodes:              singleThreeCPUNode,
			admissionChecks:    []kueue.AdmissionCheck{defaultProvCheck},
			topologies:         []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors:    []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:      cohortSecondPassBorrowing,
			workloads:          cohortSecondPassWorkloads,
			wantNewAssignments: cohortSecondPassWantNewAssignments,
			eventCmpOpts:       cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"workload in CQ with ProvisioningRequest; second pass; reclaims within the cohort while its ClusterQueue is within nominal quota": {
			nodes:              singleThreeCPUNode,
			admissionChecks:    []kueue.AdmissionCheck{defaultProvCheck},
			topologies:         []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors:    []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:      cohortSecondPassWithinNominal,
			workloads:          cohortSecondPassWorkloads,
			wantNewAssignments: cohortSecondPassWantNewAssignments,
			eventCmpOpts:       cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "blocker", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "blocker", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"workload in CQ with ProvisioningRequest; second pass; reclaims within the cohort while its ClusterQueue is within nominal quota; fair sharing": {
			fairSharing:        &config.FairSharing{},
			nodes:              singleThreeCPUNode,
			admissionChecks:    []kueue.AdmissionCheck{defaultProvCheck},
			topologies:         []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors:    []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:      cohortSecondPassWithinNominal,
			workloads:          cohortSecondPassWorkloads,
			wantNewAssignments: cohortSecondPassWantNewAssignments,
			eventCmpOpts:       cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "blocker", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "blocker", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; preempts a lower-priority blocker on the spare node when the cpu quota is fully used": {
			// Regression test for #18597. foo runs on x1 and x2, x1 fails, and the
			// rack's spare x3 is held by the lower-priority blocker. The quota of 3
			// CPUs is full; if counted twice, foo's 2 CPUs would not fit even with
			// blocker evicted.
			featureGates: map[featuregate.Feature]bool{features.TASFailedNodeReplacementFailFast: false},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "3").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("blocker", "default").
					Queue("tas-main").
					Priority(-1).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								Count(1).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						Count(2).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "blocker", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "blocker", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"workload in CQ with two TAS flavors, only the second is using Provisioning Admission Check": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-group", "reservation").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("tas-reservation").
					NodeLabel("tas-group", "reservation").
					TopologyName("tas-single-level").
					Obj(),
				*utiltestingapi.MakeResourceFlavor("tas-provisioning").
					NodeLabel("tas-group", "provisioning").
					TopologyName("tas-single-level").
					Obj()},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-reservation").
							Resource(corev1.ResourceCPU, "1").Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-provisioning").
							Resource(corev1.ResourceCPU, "1").Obj()).
					AdmissionCheckStrategy(kueue.AdmissionCheckStrategyRule{
						Name: "prov-check",
						OnFlavors: []kueue.ResourceFlavorReference{
							"tas-provisioning",
						},
					}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-reservation", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"second pass replacement must not take a domain claimed by another workload in the same cycle": {
			// "replaced" keeps its admission while its node is unhealthy, so the
			// second pass looks for a replacement domain. It is processed ahead of
			// the pending "contender", because the classical iterator sorts
			// quota-reserved entries first so they can be considered for a second
			// pass. The replacement takes x2, and contender then has to observe x2
			// as claimed and land on x3 instead. Without recording the replacement's
			// claim, contender is admitted onto the same node and its pod is pinned
			// to a full node for good.
			//
			// Neither state of TASFailedNodeReplacementFailFast prevents this: the
			// fail-fast eviction is guarded on mode != Fit, and a skipped fits check
			// is what leaves the mode at Fit.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("replaced", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("contender", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/replaced": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
				"default/contender": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "contender", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "contender", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"PodSet group; node replacement; the leader stays in the rack of the remaining worker": {
			// The leader and one worker ran on the failed node x1. The other worker on x2
			// pins the group to r1, although r2 is the tighter fit for the leader alone.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x4").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x6").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("leader").
									Assignment(corev1.ResourceCPU, "tas-default", "1").
									Count(1).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("worker").
									Assignment(corev1.ResourceCPU, "tas-default", "2").
									Count(2).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("leader").
							Assignment(corev1.ResourceCPU, "tas-default", "1").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							Count(2).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
		},
		"PodSet group; node replacement; evicted when the rack of the workers has no room for the leader": {
			// The leader ran alone on the failed node x1. The workers on x2 and x3 pin the
			// group to r1, which has no free node, so the Workload is evicted instead of
			// moving the leader to r2.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x6").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x7").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("leader").
									Assignment(corev1.ResourceCPU, "tas-default", "1").
									Count(1).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("worker").
									Assignment(corev1.ResourceCPU, "tas-default", "2").
									Count(2).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("leader").
							Assignment(corev1.ResourceCPU, "tas-default", "1").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							Count(2).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "EvictedDueToNodeFailures", corev1.EventTypeNormal).
					Message("Workload was evicted as there was no replacement for unhealthy node(s): x1").Obj(),
			},
		},
		"PodSet group; node replacement; the workers stay in the rack of the leader": {
			// Both workers ran on the failed node x1, so only the leader on x2 pins the
			// group to r1, although r2 is the tighter fit for the workers alone.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x4").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x5").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x6").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x7").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("leader").
									Assignment(corev1.ResourceCPU, "tas-default", "1").
									Count(1).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("worker").
									Assignment(corev1.ResourceCPU, "tas-default", "2").
									Count(2).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("leader").
							Assignment(corev1.ResourceCPU, "tas-default", "1").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							Count(2).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
		},
		"PodSet group; node replacement; the whole group ran on the failed node and is placed again together": {
			// No Pod of the group remains on a healthy node, so the group is placed again
			// as a whole. Placing the leader alone would pick r2, the tighter fit.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x4").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x5").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x6").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x7").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("leader").
									Assignment(corev1.ResourceCPU, "tas-default", "1").
									Count(1).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("worker").
									Assignment(corev1.ResourceCPU, "tas-default", "2").
									Count(2).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("leader").
							Assignment(corev1.ResourceCPU, "tas-default", "1").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							Count(2).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
		},
		"PodSet group; node replacement; the whole group is placed again with the admitted count of a PodSet with reclaimable Pods": {
			// One worker already succeeded, but the admission still counts it, so the group
			// is placed again with as many workers as the previous assignment held.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x4").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x5").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x6").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x7").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x7").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("leader").
									Assignment(corev1.ResourceCPU, "tas-default", "1").
									Count(1).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("worker").
									Assignment(corev1.ResourceCPU, "tas-default", "2").
									Count(2).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					ReclaimablePods(kueue.ReclaimablePod{Name: "worker", Count: 1}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("leader").
							Assignment(corev1.ResourceCPU, "tas-default", "1").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							Count(2).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
		},
		"PodSet group; node replacement; a worker left on a healthy node pins its own replacement": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x4").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x5").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x6").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 2).
							RequiredTopologyRequest(tasRackLabel).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("leader").
									Assignment(corev1.ResourceCPU, "tas-default", "1").
									Count(1).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("worker").
									Assignment(corev1.ResourceCPU, "tas-default", "2").
									Count(2).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("leader").
							Assignment(corev1.ResourceCPU, "tas-default", "1").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							Count(2).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
		},
		"PodSets without a group; node replacement; a PodSet that lost its only node is placed on its own": {
			// The PodSets are not grouped, so the PodSet on the failed node x1 may move to
			// another rack than the other PodSet.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x4").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x5").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x6").
					Label("tas-node", "true").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("a", 1).
							RequiredTopologyRequest(tasRackLabel).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("b", 2).
							RequiredTopologyRequest(tasRackLabel).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("a").
									Assignment(corev1.ResourceCPU, "tas-default", "1").
									Count(1).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("b").
									Assignment(corev1.ResourceCPU, "tas-default", "2").
									Count(2).
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("a").
							Assignment(corev1.ResourceCPU, "tas-default", "1").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x6"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("b").
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							Count(2).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; another assigned node is cordoned": {
			// x2 is cordoned, so it is missing from the snapshot but not recorded as
			// unhealthy. x1 is still replaced with x4 and the workload is not evicted.
			featureGates: map[featuregate.Feature]bool{features.TASReplaceMultipleFailedNodes: false},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Taints(corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}).
					Ready().
					Unschedulable().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x4").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								Count(3).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "3").
						Count(3).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; another assigned node is cordoned; keeps the stale check for slice requests": {
			// Slices of 2 per rack: x1 and the cordoned x2 in r1, the failed x3 and x4
			// in r2. Ignoring x2 would put x3's replacement on x5 and split a slice (3+1).
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceMultipleFailedNodes:    false,
				features.TASPartialSlices:                 false,
				features.TASFailedNodeReplacementFailFast: false,
			},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Taints(corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}).
					Ready().
					Unschedulable().
					Obj(),
				*testingnode.MakeNode("x3").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					NotReady().
					Obj(),
				*testingnode.MakeNode("x4").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x5").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x5").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x6").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x6").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x3").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						RequiredTopologyRequest(tasBlockLabel).
						SliceSizeTopologyRequest(2).
						SliceRequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								Count(4).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "4").
						Count(4).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: Cannot replace the node, because the existing topologyAssignment is invalid, as it contains the stale domain x2`).
					Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; baseline scenario": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x5"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantTASNodeReplacements: map[string]map[string]int{
				"tas-main": {
					string(metrics.TASNodeReplacementResultReplaced): 1,
				},
			},
		},
		"workload with unhealthyNode annotation; second pass; reclaimable pods keep the admitted count and usage": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x3").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3000m").
								Count(3).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					ReclaimablePods(kueue.ReclaimablePod{Name: "one", Count: 2}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "3000m").
						Count(3).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; preferred; fit in different rack": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						PreferredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "500m").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						Count(2).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; preferred; no fit": {
			featureGates:    map[featuregate.Feature]bool{features.TASFailedNodeReplacementFailFast: false},
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "3000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: topology "tas-three-level" doesn't allow to fit any of 1 pod(s). Total nodes: 6; excluded: resource "cpu": 6`).
					Obj(),
			},
		},
		// Verifies TAS uses full PodSpec resources (CPU+memory) for placement, not just quota-tracked
		// resources.
		"workload with unhealthyNode annotation; second pass; podspec constraints apply": {
			featureGates:    map[featuregate.Feature]bool{features.TASFailedNodeReplacementFailFast: false},
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "2Gi").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x6"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with eight unhealthy nodes; second pass; no fit; FailFast disabled": {
			featureGates: map[featuregate.Feature]bool{
				features.TASReplaceMultipleFailedNodes:    true,
				features.TASFailedNodeReplacementFailFast: false,
			},
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0", "x1", "x2", "x3", "x4", "x5", "x6", "x7").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "3000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: topology "tas-three-level" doesn't allow to fit any of 1 pod(s). Total nodes: 6; excluded: resource "cpu": 6`).
					Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; preferred; no fit; FailFast (not found error on patch)": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			patchStatusErr: apierrors.NewNotFound(schema.GroupResource{}, "test"),
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "3000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; preferred; no fit; FailFast (test error on patch)": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			patchStatusErr: errors.New("test error"),
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "3000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: topology "tas-three-level" doesn't allow to fit any of 1 pod(s). Total nodes: 6; excluded: resource "cpu": 6`).
					Obj(),
			},
		},
		// The second pass looks for a replacement domain for the pod on the
		// unhealthy node x0. Only x6 has enough capacity for the 2-core
		// replacement, but x6 is occupied by a healthy admitted workload that
		// is not being evicted, so there is no in-flight eviction to wait for
		// and the workload is fail-fast evicted.
		"workload with unhealthyNode annotation; second pass; preferred; no fit; FailFast; no in-flight preemption": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("healthy-occupier", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x6"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "EvictedDueToNodeFailures", corev1.EventTypeNormal).
					Message("Workload was evicted as there was no replacement for unhealthy node(s): x0").
					Obj(),
			},
		},
		// The in-flight eviction victim is on x1, which has only 1 core.
		// Simulating its removal does not help: x1 still cannot fit the 2-core
		// replacement and x6 remains occupied by a healthy admitted workload,
		// so the recomputed assignment is still not a fit and the workload is
		// fail-fast evicted.
		"workload with unhealthyNode annotation; second pass; preferred; no fit; FailFast; in-flight preemption in a different domain": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("healthy-occupier", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x6"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("victim", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "EvictedDueToNodeFailures", corev1.EventTypeNormal).
					Message("Workload was evicted as there was no replacement for unhealthy node(s): x0").
					Obj(),
			},
		},
		// The in-flight preemption victim occupies x6, the only node that can
		// fit the 2-core replacement. Simulating its removal frees x6, so the
		// recomputed assignment fits and the workload is requeued with
		// PendingPreemption semantics instead of being fail-fast evicted,
		// keeping its reservation until the eviction completes.
		"workload with unhealthyNode annotation; second pass; preferred; no fit; in-flight preemption frees capacity; deferred": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("victim", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x6"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; required rack; fit": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; required rack for a single node; fit": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x5"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; required rack; no fit": {
			featureGates:    map[featuregate.Feature]bool{features.TASFailedNodeReplacementFailFast: false},
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "SecondPassFailed", corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: topology "tas-three-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "cloud.provider.com/rack" topology domain. Total nodes: 6; excluded: resource "cpu": 1, topologyDomain: 5`).
					Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; two podsets": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("two", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-default", "1000m").
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("two").
									Assignment(corev1.ResourceCPU, "tas-default", "1000m").
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x5"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("two").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
		},
		"workload with unhealthyNode; second pass; slices; baseline": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x2").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						PreferredTopologyRequest(tasBlockLabel).
						SliceSizeTopologyRequest(2).
						SliceRequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").Count(2).
								Assignment(corev1.ResourceCPU, "tas-default", "2000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Count(2).
						Assignment(corev1.ResourceCPU, "tas-default", "2000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode; second pass; slices; unhealthy node hosts incomplete slice": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x2").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 8).
						PreferredTopologyRequest(tasBlockLabel).
						SliceSizeTopologyRequest(8).
						SliceRequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "250m").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").Count(8).
								Assignment(corev1.ResourceCPU, "tas-default", "2000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 4).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 4).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Count(8).
						Assignment(corev1.ResourceCPU, "tas-default", "2000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 4).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 4).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode; second pass; slices; unhealthy node hosts whole slices": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x3").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 12).
						RequiredTopologyRequest(tasBlockLabel).
						SliceSizeTopologyRequest(4).
						SliceRequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "250m").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").Count(12).
								Assignment(corev1.ResourceCPU, "tas-default", "3000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 4).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 4).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 4).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Count(12).
						Assignment(corev1.ResourceCPU, "tas-default", "3000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 4).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 4).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 4).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode; second pass; slices; unhealthy node hosts whole slice and incomplete slice": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 8).
						RequiredTopologyRequest(tasBlockLabel).
						SliceSizeTopologyRequest(2).
						SliceRequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "200m").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").Count(8).
								Assignment(corev1.ResourceCPU, "tas-default", "1600m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 3).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 5).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Count(8).
						Assignment(corev1.ResourceCPU, "tas-default", "1600m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 5).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 3).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode; second pass; slices; unhealthy node hosts the whole workload": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x1").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						RequiredTopologyRequest(tasRackLabel).
						SliceSizeTopologyRequest(2).
						SliceRequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "250m").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").Count(4).
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 4).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Count(4).
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x5"}, 4).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"workload with unhealthyNode; second pass; slices; finds correct slice domain": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x7").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 8).
						PreferredTopologyRequest(tasBlockLabel).
						SliceSizeTopologyRequest(4).
						SliceRequiredTopologyRequest(tasBlockLabel).
						Request(corev1.ResourceCPU, "500m").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").Count(8).
								Assignment(corev1.ResourceCPU, "tas-default", "4000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 2).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x5"}, 2).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x7"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Count(8).
						Assignment(corev1.ResourceCPU, "tas-default", "4000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 2).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x5"}, 2).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x6"}, 2).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"large workload in CQ with ProvisioningRequest; second pass": {
			// In this scenario we test a workload which is using 26 out of 50
			// available units of quota, to make sure we are not double counting
			// the quota in the second pass.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("50"),
						corev1.ResourceMemory: resource.MustParse("50Gi"),
						corev1.ResourcePods:   resource.MustParse("50"),
					}).
					Ready().
					Obj(),
			},
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{clusterQueueWithProvReq},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 26).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-default", "26").
									DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
									Count(26).
									Obj(),
							).
							Obj(), now,
					).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStateReady,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "26").
							Count(26).
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 26).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			wantClusterQueueACWaitTime: map[string]histogramObservations{"tas-main": {Count: 1, Sum: 1}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/tas-main": {Count: 1, Sum: 1}},
		},
		"workload in CQ with ProvisioningRequest when two TAS flavors; second pass": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("y1").
					Label("tas-node-second", "true").
					Label(corev1.LabelHostname, "y1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor,
				*utiltestingapi.MakeResourceFlavor("tas-second").
					NodeLabel("tas-node-second", "true").
					TopologyName("tas-single-level").
					Obj()},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-second").
							Resource(corev1.ResourceCPU, "50").Obj()).
					AdmissionChecks(kueue.AdmissionCheckReference(defaultProvCheck.Name)).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-second", "1000m").
									DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
									Obj(),
							).
							Obj(), now,
					).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStateReady,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-second", "1000m").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			wantClusterQueueACWaitTime: map[string]histogramObservations{"tas-main": {Count: 1, Sum: 1}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/tas-main": {Count: 1, Sum: 1}},
		},
		"workload in CQ with two TAS flavors - one with ProvisioningRequest, one regular; second pass": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("y1").
					Label("tas-node-second", "true").
					Label(corev1.LabelHostname, "y1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor,
				*utiltestingapi.MakeResourceFlavor("tas-second").
					NodeLabel("tas-node-second", "true").
					TopologyName("tas-single-level").
					Obj()},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-second").
							Resource(corev1.ResourceCPU, "50").Obj()).
					AdmissionCheckStrategy(kueue.AdmissionCheckStrategyRule{
						Name: kueue.AdmissionCheckReference(defaultProvCheck.Name),
						OnFlavors: []kueue.ResourceFlavorReference{
							"tas-second",
						},
					}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("two", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-default", "1").
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("two").
									Assignment(corev1.ResourceCPU, "tas-second", "1").
									DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
									Obj(),
							).Obj(), now,
					).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStateReady,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("two").
							Assignment(corev1.ResourceCPU, "tas-second", "1").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Obj()).
							Obj(),
					).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			wantClusterQueueACWaitTime: map[string]histogramObservations{"tas-main": {Count: 1, Sum: 1}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/tas-main": {Count: 1, Sum: 1}},
		},
		"workload in CQ with ProvisioningRequest gets QuotaReserved only; implicit defaulting": {
			nodes:           []corev1.Node{},
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{clusterQueueWithProvReq},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload in CQ with ProvisioningRequest when two TAS flavors; second pass; implicit defaulting": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("y1").
					Label("tas-node-second", "true").
					Label(corev1.LabelHostname, "y1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor,
				*utiltestingapi.MakeResourceFlavor("tas-second").
					NodeLabel("tas-node-second", "true").
					TopologyName("tas-single-level").
					Obj()},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-second").
							Resource(corev1.ResourceCPU, "50").Obj()).
					AdmissionChecks(kueue.AdmissionCheckReference(defaultProvCheck.Name)).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-second", "1000m").
									DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
									Obj(),
							).
							Obj(), now,
					).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStateReady,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-second", "1000m").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			wantClusterQueueACWaitTime: map[string]histogramObservations{"tas-main": {Count: 1, Sum: 1}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/tas-main": {Count: 1, Sum: 1}},
		},
		"workload in CQ with CapacityBuffer gets QuotaReserved only": {
			nodes:           []corev1.Node{},
			featureGates:    map[featuregate.Feature]bool{features.CapacityBufferACC: true},
			admissionChecks: []kueue.AdmissionCheck{defaultCapacityBufferCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{clusterQueueWithCapacityBuffer},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "capacity-buffer-check",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
			},
		},
		// The second pass does not depend on the controller of the check, so this
		// case passes without the CapacityBuffer delay. It guards that a delayed
		// CapacityBuffer workload gets its topology once the check is Ready.
		"workload in CQ with CapacityBuffer; second pass": {
			nodes:           defaultSingleNode,
			featureGates:    map[featuregate.Feature]bool{features.CapacityBufferACC: true},
			admissionChecks: []kueue.AdmissionCheck{defaultCapacityBufferCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{clusterQueueWithCapacityBuffer},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("one").
									Assignment(corev1.ResourceCPU, "tas-default", "1000m").
									DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
									Obj(),
							).
							Obj(), now,
					).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "capacity-buffer-check",
						State: kueue.CheckStateReady,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStateReady).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			wantClusterQueueACWaitTime: map[string]histogramObservations{"tas-main": {Count: 1, Sum: 1}},
			wantLocalQueueACWaitTime:   map[string]histogramObservations{"default/tas-main": {Count: 1, Sum: 1}},
		},
		"workload in CQ with ProvisioningRequest gets QuotaReserved only": {
			nodes:           []corev1.Node{},
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{clusterQueueWithProvReq},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "prov-check",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload in CQ with CapacityBuffer gets TAS assigned when CapacityBufferACC is disabled": {
			nodes:           defaultSingleNode,
			admissionChecks: []kueue.AdmissionCheck{defaultCapacityBufferCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{clusterQueueWithCapacityBuffer},
			featureGates:    map[featuregate.Feature]bool{features.CapacityBufferACC: false},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "capacity-buffer-check",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload with a custom AdmissionCheck gets TAS assigned": {
			nodes:           defaultSingleNode,
			admissionChecks: []kueue.AdmissionCheck{defaultCustomCheck},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{clusterQueueWithCustomCheck},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					AdmissionCheck(kueue.AdmissionCheckState{
						Name:  "custom-check",
						State: kueue.CheckStatePending,
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload which does not specify TAS annotation uses the only TAS flavor": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor, defaultFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload requiring TAS skips the non-TAS flavor": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor, defaultFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "50").Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).
					Message(`Quota reserved in ClusterQueue tas-main, wait time since queued was 9223372037s; Flavors considered: one: default(NoFit;Flavor "default" does not support TopologyAwareScheduling)`).
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-main, wait time since reservation was 0s").Obj(),
			},
		},
		"workload which does not need TAS skips the TAS flavor": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor, defaultFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj(),
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "50").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "default", "1000m").
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).
					Message(`Quota reserved in ClusterQueue tas-main, wait time since queued was 9223372037s; Flavors considered: one: tas-default(NoFit;Flavor "tas-default" supports only TopologyAwareScheduling)`).
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-main, wait time since reservation was 0s").Obj(),
			},
		},
		"unannotated workload is not admitted when another resource group has a non-TAS flavor": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor, defaultFlavor},
			clusterQueues:   []kueue.ClusterQueue{splitResourceGroupClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonNoMatchingFlavor, corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: Flavor "tas-default" supports only TopologyAwareScheduling`).
					Obj(),
			},
		},
		"unannotated workload gets implicit TAS when all flavors across resource groups use TAS": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor, defaultFlavorWithTAS},
			clusterQueues:   []kueue.ClusterQueue{splitResourceGroupClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).
					Message("Quota reserved in ClusterQueue tas-main, wait time since queued was 9223372037s").Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-main, wait time since reservation was 0s").Obj(),
			},
		},
		"workload with mixed PodSets (requiring TAS and not)": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor, defaultFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj(),
						*utiltestingapi.MakeFlavorQuotas("default").
							Resource(corev1.ResourceCPU, "50").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("launcher", 1).
							Request(corev1.ResourceCPU, "500m").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "500m").
							Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("launcher").
							Assignment(corev1.ResourceCPU, "default", "500m").
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, "tas-default", "500m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).
					Message(`Quota reserved in ClusterQueue tas-main, wait time since queued was 9223372037s; Flavors considered: launcher: tas-default(NoFit;Flavor "tas-default" supports only TopologyAwareScheduling)`).
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-main, wait time since reservation was 0s").Obj(),
			},
		},
		"workload required TAS gets scheduled": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload requests topology level which is not present in topology": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest("cloud.com/non-existing").
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonNoMatchingFlavor, "Warning").
					Message(`couldn't assign flavors to pod set one: Flavor "tas-default" does not contain the requested level`).
					Obj(),
			},
		},
		"workload requests topology level which is only present in second flavor": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label("cloud.com/custom-level", "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies: []kueue.Topology{defaultSingleLevelTopology,
				*utiltestingapi.MakeTopology("tas-custom-topology").
					Levels("cloud.com/custom-level").
					Obj(),
			},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor,
				*utiltestingapi.MakeResourceFlavor("tas-custom-flavor").
					NodeLabel("tas-node", "true").
					TopologyName("tas-custom-topology").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-custom-flavor").
							Resource(corev1.ResourceCPU, "50").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest("cloud.com/custom-level").
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-custom-flavor", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"cloud.com/custom-level"}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).
					Message(`Quota reserved in ClusterQueue tas-main, wait time since queued was 9223372037s; Flavors considered: one: tas-default(NoFit;Flavor "tas-default" does not contain the requested level)`).
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-main, wait time since reservation was 0s").Obj(),
			},
		},
		"workload prefers topology level which is not present in topology": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest("cloud.com/non-existing").
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonNoMatchingFlavor, corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: Flavor "tas-default" does not contain the requested level`).
					Obj(),
			},
		},
		"workload prefers topology level which is only present in second flavor": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label("cloud.com/custom-level", "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies: []kueue.Topology{
				defaultSingleLevelTopology,
				*utiltestingapi.MakeTopology("tas-custom-topology").
					Levels("cloud.com/custom-level").
					Obj(),
			},
			resourceFlavors: []kueue.ResourceFlavor{
				defaultTASFlavor,
				*utiltestingapi.MakeResourceFlavor("tas-custom-flavor").
					NodeLabel("tas-node", "true").
					TopologyName("tas-custom-topology").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-custom-flavor").
							Resource(corev1.ResourceCPU, "50").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest("cloud.com/custom-level").
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-custom-flavor", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{"cloud.com/custom-level"}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).
					Message(`Quota reserved in ClusterQueue tas-main, wait time since queued was 9223372037s; Flavors considered: one: tas-default(NoFit;Flavor "tas-default" does not contain the requested level)`).
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-main, wait time since reservation was 0s").Obj(),
			},
		},
		"workload does not get scheduled as it does not fit within the node capacity": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 1 out of 2 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain`).
					Obj(),
			},
		},
		"workload does not get scheduled as the node capacity is already used by another TAS workload": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("bar-admitted", "default").
					Queue("tas-main").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 1; excluded: resource "cpu": 1`).
					Obj(),
			},
		},
		"workload gets scheduled when another admitted workload has a completed podset that released its topology domain": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("bar-admitted", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("driver", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("workers", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("driver").
									Assignment(corev1.ResourceCPU, "tas-default", "1000m").
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("workers").
									Assignment(corev1.ResourceCPU, "tas-default", "1000m").
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					ReclaimablePods(
						kueue.ReclaimablePod{
							Name:  "workers",
							Count: 1,
						},
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload does not get scheduled when ReclaimablePods is disabled even if another admitted workload has a completed podset": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("bar-admitted", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("driver", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("workers", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(
								utiltestingapi.MakePodSetAssignment("driver").
									Assignment(corev1.ResourceCPU, "tas-default", "1000m").
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
										Obj()).
									Obj(),
								utiltestingapi.MakePodSetAssignment("workers").
									Assignment(corev1.ResourceCPU, "tas-default", "1000m").
									TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
										Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
										Obj()).
									Obj(),
							).
							Obj(), now,
					).
					AdmittedAt(true, now).
					ReclaimablePods(
						kueue.ReclaimablePod{
							Name:  "workers",
							Count: 1,
						},
					).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, "Warning").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.ReclaimablePods: false,
			},
		},
		"workload does not get scheduled as the node capacity is already used by a non-TAS pod": {
			nodes: defaultSingleNode,
			pods: []corev1.Pod{
				*testingpod.MakePod("test-pending", "test-ns").NodeName("x1").
					StatusPhase(corev1.PodPending).
					Request(corev1.ResourceCPU, "600m").
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 1; excluded: resource "cpu": 1`).
					Obj(),
			},
		},
		"workload does not get scheduled as node capacity is completely used by non-TAS pod": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("test-pending", "test-ns").NodeName("x1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "1").
					Request(corev1.ResourceMemory, "1Gi").
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 1; excluded: resource "cpu": 1`).
					Obj(),
			},
		},
		"workload gets admitted next to already admitted workload, multiple resources used": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "500m").
						Request(corev1.ResourceMemory, "500Mi").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("bar-admitted", "default").
					Queue("tas-main").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "500m").
								Assignment(corev1.ResourceMemory, "tas-default", "500Mi").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "500m").
						Request(corev1.ResourceMemory, "500Mi").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "500m").
						Assignment(corev1.ResourceMemory, "tas-default", "500Mi").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload with multiple PodSets requesting the same TAS flavor; multiple levels": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("y1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "y1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("launcher", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "7").
							Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, "Warning").
					Message(`couldn't assign flavors to pod set worker: topology "tas-two-level" doesn't allow to fit any of 1 pod(s). Total nodes: 2; excluded: resource "cpu": 2`).
					Obj(),
			},
		},
		"scheduling workload with multiple PodSets requesting TAS flavor and will succeed": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("y1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "y1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "16").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("launcher", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 15).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("launcher").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, "tas-default", "15000m").
							Count(15).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 7).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 8).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"scheduling workload with multiple PodSets requesting higher level topology": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("y1").
					Label("tas-node", "true").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "y1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "16").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("launcher", 1).
							RequiredTopologyRequest(tasRackLabel).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 15).
							RequiredTopologyRequest(tasRackLabel).
							Request(corev1.ResourceCPU, "1").
							Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("launcher").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("worker").
							Assignment(corev1.ResourceCPU, "tas-default", "15000m").
							Count(15).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 7).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 8).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"scheduling workload when the node for another admitted workload is deleted": {
			// Here we have the "bar-admitted" workload, which is admitted and
			// is using the "x1" node, which is deleted. Still, we have the y1
			// node which allows to schedule the "foo" workload.
			nodes: []corev1.Node{
				*testingnode.MakeNode("y1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "y1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("bar-admitted", "default").
					Queue("tas-main").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"scheduling workload on a tainted node when the toleration is on ResourceFlavor": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Taints(corev1.Taint{
						Key:    "example.com/gpu",
						Value:  "present",
						Effect: corev1.TaintEffectNoSchedule,
					}).
					Ready().
					Obj(),
			},
			topologies: []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("tas-default").
					NodeLabel("tas-node", "true").
					Toleration(corev1.Toleration{
						Key:      "example.com/gpu",
						Operator: corev1.TolerationOpExists,
					}).
					TopologyName("tas-single-level").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "50").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		// Two TAS ResourceFlavors share the same physical nodes (same NodeLabel and
		// Topology). tas-flavor-b has an extra NodeTaint that only the pending
		// workload tolerates. Two already-admitted primary workloads have filled
		// x1 (and tas-flavor-a's quota); the pending workload must land on
		// tas-flavor-b on the free node x2.
		"two ResourceFlavors share nodes: pending workload lands on the fallback flavor when the primary flavor is full": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("400m"),
						corev1.ResourceMemory: resource.MustParse("400Mi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("400m"),
						corev1.ResourceMemory: resource.MustParse("400Mi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies: []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("tas-flavor-a").
					NodeLabel("tas-node", "true").
					TopologyName("tas-single-level").
					Obj(),
				*utiltestingapi.MakeResourceFlavor("tas-flavor-b").
					NodeLabel("tas-node", "true").
					Taint(corev1.Taint{
						Key:    "tas-class",
						Value:  "b",
						Effect: corev1.TaintEffectNoSchedule,
					}).
					TopologyName("tas-single-level").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-flavor-a").
							Resource(corev1.ResourceCPU, "400m").
							Resource(corev1.ResourceMemory, "400Mi").Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-flavor-b").
							Resource(corev1.ResourceCPU, "100m").
							Resource(corev1.ResourceMemory, "100Mi").Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyNever,
					}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("primary-admitted-1", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "200m").
						Request(corev1.ResourceMemory, "200Mi").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-flavor-a", "200m").
								Assignment(corev1.ResourceMemory, "tas-flavor-a", "200Mi").
								Count(1).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(
									[]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("primary-admitted-2", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "200m").
						Request(corev1.ResourceMemory, "200Mi").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-flavor-a", "200m").
								Assignment(corev1.ResourceMemory, "tas-flavor-a", "200Mi").
								Count(1).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(
									[]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("pending-wl", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "100m").
						Request(corev1.ResourceMemory, "100Mi").
						Toleration(corev1.Toleration{
							Key:      "tas-class",
							Operator: corev1.TolerationOpEqual,
							Value:    "b",
							Effect:   corev1.TaintEffectNoSchedule,
						}).
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/pending-wl": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-flavor-b", "100m").
						Assignment(corev1.ResourceMemory, "tas-flavor-b", "100Mi").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(
							[]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "pending-wl", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "pending-wl", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		// Multi-PodSet workload across sibling flavors sharing the same nodes: ps-a is pinned
		// to flavor-a (via a flavor-specific taint/toleration pair), ps-b to flavor-b. Each
		// PodSet requests 300m CPU; combined 300+300m > 400m per node, so the two PodSets
		// must land on distinct nodes.
		"multi-PodSet workload across sibling flavors must not self-overlap on shared node": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("400m"),
						corev1.ResourceMemory: resource.MustParse("400Mi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("400m"),
						corev1.ResourceMemory: resource.MustParse("400Mi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies: []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flavor-a").
					NodeLabel("tas-node", "true").
					Taint(corev1.Taint{Key: "example.com/flavor", Value: "a", Effect: corev1.TaintEffectNoSchedule}).
					TopologyName("tas-single-level").
					Obj(),
				*utiltestingapi.MakeResourceFlavor("flavor-b").
					NodeLabel("tas-node", "true").
					Taint(corev1.Taint{Key: "example.com/flavor", Value: "b", Effect: corev1.TaintEffectNoSchedule}).
					TopologyName("tas-single-level").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("flavor-a").
							Resource(corev1.ResourceCPU, "400m").
							Resource(corev1.ResourceMemory, "400Mi").Obj(),
						*utiltestingapi.MakeFlavorQuotas("flavor-b").
							Resource(corev1.ResourceCPU, "400m").
							Resource(corev1.ResourceMemory, "400Mi").Obj(),
					).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("multi-podset-wl", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("ps-a", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "300m").
							Request(corev1.ResourceMemory, "300Mi").
							Toleration(corev1.Toleration{Key: "example.com/flavor", Operator: corev1.TolerationOpEqual, Value: "a", Effect: corev1.TaintEffectNoSchedule}).
							Obj(),
						*utiltestingapi.MakePodSet("ps-b", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "300m").
							Request(corev1.ResourceMemory, "300Mi").
							Toleration(corev1.Toleration{Key: "example.com/flavor", Operator: corev1.TolerationOpEqual, Value: "b", Effect: corev1.TaintEffectNoSchedule}).
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/multi-podset-wl": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("ps-a").
							Assignment(corev1.ResourceCPU, "flavor-a", "300m").
							Assignment(corev1.ResourceMemory, "flavor-a", "300Mi").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
						utiltestingapi.MakePodSetAssignment("ps-b").
							Assignment(corev1.ResourceCPU, "flavor-b", "300m").
							Assignment(corev1.ResourceMemory, "flavor-b", "300Mi").
							Count(1).
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "multi-podset-wl", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "multi-podset-wl", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"TAS workload gets scheduled as trimmed by partial admission": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						SetMinimumCount(1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload does not get scheduled as the node capacity (.status.allocatable['pods']) is already used by non-TAS and TAS workloads": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1000m"),
						corev1.ResourcePods: resource.MustParse("3"),
					}).
					Ready().
					Obj(),
			},
			pods: []corev1.Pod{
				*testingpod.MakePod("test-running", "test-ns").
					NodeName("x1").
					StatusPhase(corev1.PodRunning).
					Request(corev1.ResourceCPU, "300m").
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "300m").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("bar-admitted", "default").
					Queue("tas-main").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "150m").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "150m").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 1; excluded: resource "pods": 1`).
					Obj(),
			},
		},
		"workload with zero value request gets scheduled": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "0").
						Request(corev1.ResourceMemory, "10Mi").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "0").
						Assignment(corev1.ResourceMemory, "tas-default", "10Mi").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload with unhealthyNode annotation; second pass; preferred; no fit when using slices; FailFast": {
			nodes:           defaultNodes,
			admissionChecks: []kueue.AdmissionCheck{defaultProvCheck},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UnhealthyNodes("x0").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						PreferredTopologyRequest(tasBlockLabel).
						SliceSizeTopologyRequest(2).
						SliceRequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").Count(2).
								Assignment(corev1.ResourceCPU, "tas-default", "2000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(), now,
					).
					AdmittedAt(true, now).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Count(2).
						Assignment(corev1.ResourceCPU, "tas-default", "2000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "EvictedDueToNodeFailures", corev1.EventTypeNormal).
					Message("Workload was evicted as there was no replacement for unhealthy node(s): x0").Obj(),
			},
		},
		"does not admit workload when node does not match required affinity": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							RequiredDuringSchedulingIgnoredDuringExecution(
								[]corev1.NodeSelectorTerm{
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{
												Key:      "unused-key",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{"value"},
											},
										},
									},
								},
							).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).Obj(),
			},
		},
		"admits workload when node matches required affinity": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					Label("expected-label", "expected-value").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("1Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							RequiredDuringSchedulingIgnoredDuringExecution(
								[]corev1.NodeSelectorTerm{
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{
												Key:      "expected-label",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{"expected-value"},
											},
										},
									},
								},
							).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Count(1).
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"admits workload when nodes are partially empty; unconstrained": {
			nodes:           nodesWithZeroCapacityInstance,
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 2).
							UnconstrainedTopologyRequest().
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"admits workload when nodes are partially empty; preferred": {
			nodes:           nodesWithZeroCapacityInstance,
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 2).
							PreferredTopologyRequest(tasRackLabel).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"admits workload when nodes are partially empty; required": {
			nodes:           nodesWithZeroCapacityInstance,
			topologies:      []kueue.Topology{defaultTwoLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASTwoLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 2).
							RequiredTopologyRequest(tasRackLabel).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"admits workload with zero-quantity request for resource not in ClusterQueue with TAS": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							PreferredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Request("example.com/gpu", "0").
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(
						utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"workload with Resource Transformation (Retain CPU → cpu_credits)": {
			resourceTransformations: []config.ResourceTransformation{{
				Input:    corev1.ResourceCPU,
				Strategy: new(config.Retain),
				Outputs:  corev1.ResourceList{cpuCredits: resource.MustParse("1")},
			}},
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor, creditsFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas(defaultTASFlavor.Name).
							Resource(corev1.ResourceCPU, "1").Obj(),
					).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas(creditsFlavor.Name).
							Resource("cpu_credits", "1").Obj(),
					).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(defaultTASFlavor.Name), "1000m").
						Assignment(cpuCredits, kueue.ResourceFlavorReference(creditsFlavor.Name), "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).
					Message("Quota reserved in ClusterQueue tas-main, wait time since queued was 9223372037s").Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-main, wait time since reservation was 0s").Obj(),
			},
		},
		"workload with Resource Transformation (Retain CPU → cpu_credits, not enough credits)": {
			resourceTransformations: []config.ResourceTransformation{{
				Input:    corev1.ResourceCPU,
				Strategy: new(config.Retain),
				Outputs:  corev1.ResourceList{cpuCredits: resource.MustParse("1")},
			}},
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor, creditsFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas(defaultTASFlavor.Name).
							Resource(corev1.ResourceCPU, "2").Obj(),
					).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas(creditsFlavor.Name).
							Resource("cpu_credits", "1").Obj(),
					).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonExceedsMaxQuota, corev1.EventTypeWarning).
					Message("couldn't assign flavors to pod set one: insufficient quota for cpu_credits in flavor credits, previously considered podsets requests (0) + current podset request (2) > maximum capacity (1)").
					Obj(),
			},
		},
		"workload with pod requests split across non-TAS and TAS resource groups fails with TAS annotation": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor, defaultFlavor},
			clusterQueues:   []kueue.ClusterQueue{splitResourceGroupClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "1Gi").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonNoMatchingFlavor, corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: Flavor "default" does not support TopologyAwareScheduling`).
					Obj(),
			},
		},
		"workload with pod requests split across non-TAS and TAS resource groups fails without TAS annotation": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor, defaultFlavor},
			clusterQueues:   []kueue.ClusterQueue{splitResourceGroupClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "1Gi").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonNoMatchingFlavor, corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: Flavor "tas-default" supports only TopologyAwareScheduling`).
					Obj(),
			},
		},
		"multi-layer topology: block required with rack and host slices; workload fits": {
			// block → rack → hostname
			//        b1
			//     /      \
			//    r1       r2
			//   /  \     /  \
			// x1(1) x2(4) x3(3) x4(4)
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x3").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r2-x4").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r2").
					Label(corev1.LabelHostname, "x4").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 8).
						RequiredTopologyRequest(tasBlockLabel).
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: tasRackLabel, Size: 4},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: corev1.LabelHostname, Size: 2},
						).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/foo": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").Count(8).
						Assignment(corev1.ResourceCPU, "tas-default", "8000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 4).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 2).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 2).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "foo", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"multi-layer topology: host slice rounding makes rack slice impossible; NoFit": {
			// block → rack → hostname
			//        b1
			//        |
			//       r1
			//      /    \
			//   x1(3)  x2(3)
			nodes: []corev1.Node{
				*testingnode.MakeNode("b1-r1-x1").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("b1-r1-x2").
					Label("tas-node", "true").
					Label(tasBlockLabel, "b1").
					Label(tasRackLabel, "r1").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("3"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 6).
						RequiredTopologyRequest(tasBlockLabel).
						SliceRequiredTopologyConstraints(
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: tasRackLabel, Size: 6},
							kueue.PodsetSliceRequiredTopologyConstraint{Topology: corev1.LabelHostname, Size: 2},
						).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-three-level" doesn't allow to fit; 0/1 slice(s) fit on level cloud.provider.com/rack; 2/3 slice(s) fit on level kubernetes.io/hostname`).
					Obj(),
			},
		},
		"rack-required workload packs smaller block first so subsequent block-required workload fits": {
			nodes:           defaultNodes,
			topologies:      []kueue.Topology{defaultThreeLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASThreeLevelFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			scheduleCycles:  2,
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("rack-wl", "default").
					Queue("tas-main").
					Creation(now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("block-wl", "default").
					Queue("tas-main").
					Creation(now.Add(time.Second)).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						RequiredTopologyRequest(tasBlockLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/rack-wl": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x5"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
				"default/block-wl": *utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Count(4).
						Assignment(corev1.ResourceCPU, "tas-default", "4000m").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x3"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x4"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "rack-wl", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "rack-wl", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "block-wl", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "block-wl", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"elastic replacement scales leader from zero while workers keep count": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").UID("old-uid").
					Queue("tas-main").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(
						*utiltestingapi.MakePodSet("leader", 0).
							Request(corev1.ResourceCPU, "1").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Obj(),
						*utiltestingapi.MakePodSet("workers", 2).
							Request(corev1.ResourceCPU, "2").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("leader").Count(0).
							Assignment(corev1.ResourceCPU, "tas-default", "0").
							Obj(),
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "4").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
								Obj()).
							Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("replacement", "default").UID("replacement-uid").
					Queue("tas-main").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Annotation(kueue.WorkloadSliceNameAnnotation, "old").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).
							Request(corev1.ResourceCPU, "1").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Obj(),
						*utiltestingapi.MakePodSet("workers", 2).
							Request(corev1.ResourceCPU, "2").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/replacement": *utiltestingapi.MakeAdmission("tas-main").PodSets(
					utiltestingapi.MakePodSetAssignment("leader").Count(1).
						Assignment(corev1.ResourceCPU, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Obj()).
						Obj(),
					utiltestingapi.MakePodSetAssignment("workers").Count(2).
						Assignment(corev1.ResourceCPU, "tas-default", "4").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
							Obj()).
						Obj(),
				).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage, cmpopts.SortSlices(utiltesting.SortEvents)},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "old", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "replacement", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "replacement", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"elastic replacement scales leader from zero while workers scale down": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("x2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueue},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").UID("old-uid").
					Queue("tas-main").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					PodSets(
						*utiltestingapi.MakePodSet("leader", 0).
							Request(corev1.ResourceCPU, "2").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Obj(),
						*utiltestingapi.MakePodSet("workers", 4).
							Request(corev1.ResourceCPU, "1").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Obj(),
					).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("leader").Count(0).
							Assignment(corev1.ResourceCPU, "tas-default", "0").
							Obj(),
						utiltestingapi.MakePodSetAssignment("workers").Count(4).
							Assignment(corev1.ResourceCPU, "tas-default", "4").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 4).Obj()).
								Obj()).
							Obj(),
					).Obj(), now).
					AdmittedAt(true, now).
					Obj(),
				*utiltestingapi.MakeWorkload("replacement", "default").UID("replacement-uid").
					Queue("tas-main").
					Annotation(workloadslicing.EnabledAnnotationKey, workloadslicing.EnabledAnnotationValue).
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Annotation(kueue.WorkloadSliceNameAnnotation, "old").
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).
							Request(corev1.ResourceCPU, "2").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Obj(),
						*utiltestingapi.MakePodSet("workers", 3).
							Request(corev1.ResourceCPU, "1").
							UnconstrainedTopologyRequest().
							PodSetGroup("elastic-group").
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/replacement": *utiltestingapi.MakeAdmission("tas-main").PodSets(
					utiltestingapi.MakePodSetAssignment("leader").Count(1).
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x2"}, 1).Obj()).
							Obj()).
						Obj(),
					utiltestingapi.MakePodSetAssignment("workers").Count(3).
						Assignment(corev1.ResourceCPU, "tas-default", "3").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 3).Obj()).
							Obj()).
						Obj(),
				).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage, cmpopts.SortSlices(utiltesting.SortEvents)},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "old", kueue.WorkloadSliceReplaced, corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "replacement", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "replacement", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
	}
	maps.Copy(cases, unmanagedPodPreemptionCases())
	runScheduleForTASCases(t, queues, now, cases)
}

// tasScheduleTestCase is the shared case definition for the TAS preemption and cohort
// scheduling tests. Each test sets only the fields it needs; unused fields keep their
// zero value.
type tasScheduleTestCase struct {
	nodes           []corev1.Node
	pods            []corev1.Pod
	topologies      []kueue.Topology
	cohorts         []kueue.Cohort
	resourceFlavors []kueue.ResourceFlavor
	clusterQueues   []kueue.ClusterQueue
	admissionChecks []kueue.AdmissionCheck
	workloads       []kueue.Workload
	wantWorkloads   []kueue.Workload

	featureGates      map[featuregate.Feature]bool
	enableFairSharing bool
	// fairSharingStrategies overrides the FairSharing preemption strategies; empty keeps the default.
	fairSharingStrategies []config.PreemptionStrategy

	// simulatorOverride allows to set a custom simulator.SchedulerSimulator.
	simulatorOverride func() simulator.SchedulerSimulator

	// prequeuedSecondPasses are the Workloads with a second pass already pending when the cycle runs.
	prequeuedSecondPasses []workload.Reference

	// recoveryTimeout bounds failed TAS replacement deferral in this case.
	// A nil value keeps the default used by normal Kueue configuration.
	recoveryTimeout *time.Duration

	// wantWorkloadsAfterSecondSchedule, when set, is the Workloads after one more cycle,
	// in which the pending second passes run.
	wantWorkloadsAfterSecondSchedule []kueue.Workload

	// wantNewAssignments is a summary of all new admissions in the cache after this cycle.
	wantNewAssignments map[workload.Reference]kueue.Admission
	// wantLeft is the workload keys that are left in the queues after this cycle.
	wantLeft map[kueue.ClusterQueueReference][]workload.Reference
	// wantInadmissibleLeft is the workload keys that are left in the inadmissible state after this cycle.
	wantInadmissibleLeft map[kueue.ClusterQueueReference][]workload.Reference
	// wantEvents asserts on the events, the comparison options are passed by eventCmpOpts
	wantEvents []utiltesting.EventRecord
	// eventCmpOpts are the comparison options for the events
	eventCmpOpts cmp.Options

	// wantSimulatorPreemptions are the Workloads the scheduler must tell the
	// simulator to preempt.
	wantSimulatorPreemptions []workload.Reference

	// failSimulatorPreemption makes that simulator refuse to release Workloads.
	failSimulatorPreemption bool

	// wantSimulatorReleasedTogether are the Workloads that must be out of the simulator
	// at the same moment feasibility runs. A call count cannot tell that apart from a
	// release that happened afterwards.
	wantSimulatorReleasedTogether []workload.Reference

	// checkLogs, when set, enables buffered logging at verbosity 3 and is called
	// after scheduling completes with the captured log entries.
	checkLogs func(t *testing.T, entries ktesting.Log)
}

type simulatorFactoryOverride struct {
	simulator.Factory
	simulatorOverride simulator.SchedulerSimulator
}

func (sfo *simulatorFactoryOverride) NewSimulator(_ context.Context, _ []*corev1.Node, _ *podtracker.Tracker, _ ...simulator.Option) (simulator.SchedulerSimulator, error) {
	return sfo.simulatorOverride, nil
}

// tasScheduleTestConfig carries the per-suite fixtures shared by the TAS preemption
// and cohort scheduling run procedure.
// recordingSimulatorFactory records which Workloads the scheduler asked the simulators to
// preempt, and delegates everything else to the real ones so feasibility is not a
// stand-in.
type recordingSimulatorFactory struct {
	simulatorFactory simulator.Factory
	failPreempt      bool
	recorders        []*recordingSchedulerSimulator
}

func (s *recordingSimulatorFactory) NewSimulator(ctx context.Context, nodes []*corev1.Node, pods *podtracker.Tracker, options ...simulator.Option) (simulator.SchedulerSimulator, error) {
	schedulerSimulator, err := s.simulatorFactory.NewSimulator(ctx, nodes, pods, options...)
	if err != nil {
		return nil, err
	}
	recorder := &recordingSchedulerSimulator{
		SchedulerSimulator: schedulerSimulator,
		failPreempt:        s.failPreempt,
		releasedNow:        sets.New[workload.Reference](),
	}
	s.recorders = append(s.recorders, recorder)
	return recorder, nil
}

// asked returns the Workloads which the scheduler tried to release from any simulator.
func (s *recordingSimulatorFactory) asked() []workload.Reference {
	var asked []workload.Reference
	for _, r := range s.recorders {
		asked = append(asked, r.asked...)
	}
	return asked
}

// releasedTogether returns the most Workloads released out of one simulator at once,
// at the time when feasibility was computed.
func (s *recordingSimulatorFactory) releasedTogether() sets.Set[workload.Reference] {
	var together sets.Set[workload.Reference]
	for _, r := range s.recorders {
		if r.releasedTogether.Len() > together.Len() {
			together = r.releasedTogether
		}
	}
	return together
}

type recordingSchedulerSimulator struct {
	simulator.SchedulerSimulator
	// failPreempt makes PreemptWorkload return an error.
	failPreempt bool
	// asked holds every Workload the scheduler tried to release, released holds the
	// ones it managed to. They differ when failPreempt is set.
	asked            []workload.Reference
	released         int
	reverted         int
	releasedNow      sets.Set[workload.Reference]
	releasedTogether sets.Set[workload.Reference]
}

func (s *recordingSchedulerSimulator) PreemptWorkload(ctx context.Context, wlKey workload.Reference) (func() error, error) {
	s.asked = append(s.asked, wlKey)
	if s.failPreempt {
		return nil, errors.New("simulated failure")
	}
	revert, err := s.SchedulerSimulator.PreemptWorkload(ctx, wlKey)
	if err != nil {
		return nil, err
	}
	s.released++
	s.releasedNow.Insert(wlKey)
	return func() error {
		s.reverted++
		s.releasedNow.Delete(wlKey)
		return revert()
	}, nil
}

func (s *recordingSchedulerSimulator) FindFeasibleNodes(
	ctx context.Context,
	candidates iter.Seq[simulator.Candidate],
	requirements *simulator.PodRequirements,
	stats *simulator.NodeExclusionStats,
) ([]simulator.MatchedCandidate, error) {
	// Feasibility is the moment that matters, so what is released is recorded here
	// rather than when the scheduler asks.
	if s.releasedNow.Len() > s.releasedTogether.Len() {
		s.releasedTogether = s.releasedNow.Clone()
	}
	return s.SchedulerSimulator.FindFeasibleNodes(ctx, candidates, requirements, stats)
}

type tasScheduleTestConfig struct {
	queues []kueue.LocalQueue
	now    time.Time
}

// runTASScheduleTestCases runs the shared "build client → schedule → assert" procedure for
// the TAS preemption and cohort scheduling tests, including the WorkloadRequestUseMergePatch
// on/off double run.
func runTASScheduleTestCases(t *testing.T, cfg tasScheduleTestConfig, cases map[string]tasScheduleTestCase) {
	t.Helper()

	scenarios := []map[featuregate.Feature]bool{
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: false,
			features.TASCacheNodeMatchResults:         true,
			features.TASCachingRemainingResources:     true,
			features.VectorizedResourceRequests:       false,
		},
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: false,
			features.TASCacheNodeMatchResults:         true,
			features.TASCachingRemainingResources:     true,
			features.VectorizedResourceRequests:       true,
		},
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: true,
			features.TASCacheNodeMatchResults:         true,
			features.TASCachingRemainingResources:     true,
			features.VectorizedResourceRequests:       true,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: false,
			features.TASCacheNodeMatchResults:         true,
			features.TASCachingRemainingResources:     true,
			features.VectorizedResourceRequests:       true,
		},
		{
			features.WorkloadRequestUseMergePatch:     true,
			features.UnadmittedWorkloadsObservability: true,
			features.TASCacheNodeMatchResults:         true,
			features.TASCachingRemainingResources:     true,
			features.VectorizedResourceRequests:       true,
		},
		{
			features.WorkloadRequestUseMergePatch:     false,
			features.UnadmittedWorkloadsObservability: false,
			features.TASCacheNodeMatchResults:         false,
			features.TASCachingRemainingResources:     false,
			features.VectorizedResourceRequests:       true,
		},
	}

	for name, tc := range cases {
		for _, scenario := range scenarios {
			t.Run(
				fmt.Sprintf("%s WorkloadRequestUseMergePatch:%t observability:%t cacheMatchResults:%t cachingRemainingResources:%t vectorizedRequests:%t",
					name,
					scenario[features.WorkloadRequestUseMergePatch],
					scenario[features.UnadmittedWorkloadsObservability],
					scenario[features.TASCacheNodeMatchResults],
					scenario[features.TASCachingRemainingResources],
					scenario[features.VectorizedResourceRequests],
				),
				func(t *testing.T) {
					// The recording simulator is installed only when the case enables
					// SchedulerLibraryIntegration, so simulator expectations set without
					// the gate would never be checked.
					hasSimulatorExpectations := tc.failSimulatorPreemption || tc.wantSimulatorPreemptions != nil || tc.wantSimulatorReleasedTogether != nil
					if hasSimulatorExpectations && !tc.featureGates[features.SchedulerLibraryIntegration] {
						t.Fatal("simulator expectations are set, but SchedulerLibraryIntegration is not enabled in featureGates")
					}
					features.SetFeatureGatesDuringTest(t, scenario)
					if len(tc.featureGates) > 0 {
						features.SetFeatureGatesDuringTest(t, tc.featureGates)
					}

					adjustWantWorkloads := func(want []kueue.Workload) []kueue.Workload {
						if want == nil {
							return nil
						}
						adjusted := make([]kueue.Workload, len(want))
						for i := range want {
							adjusted[i] = *want[i].DeepCopy()
						}
						if !scenario[features.UnadmittedWorkloadsObservability] {
							utiltesting.AdjustWorkloadsForDisabledObservabilityInScheduler(adjusted)
						}
						sortWorkloadConditions(adjusted)
						return adjusted
					}
					wantWorkloads := adjustWantWorkloads(tc.wantWorkloads)

					ctx, log := contextWithLogger(t, tc.checkLogs != nil)
					testWls := make([]kueue.Workload, 0, len(tc.workloads))
					for _, wl := range tc.workloads {
						testWls = append(testWls, *wl.DeepCopy())
					}
					clientBuilder := newSchedulerClientBuilder().
						WithLists(
							&kueue.WorkloadList{Items: testWls},
							&kueue.TopologyList{Items: tc.topologies},
							&corev1.PodList{Items: tc.pods},
							&corev1.NodeList{Items: tc.nodes},
							&kueue.LocalQueueList{Items: cfg.queues}).
						WithObjects(
							utiltesting.MakeNamespace("default"),
						).
						WithInterceptorFuncs(interceptor.Funcs{
							SubResourceApply: utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration,
						}).
						WithStatusSubresource(&kueue.Workload{})
					_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
					clientBuilder.WithIndex(&resourcev1.DeviceClass{}, coreindexer.DeviceClassExtendedResourceNameIndex, coreindexer.IndexDeviceClassExtendedResourceName)
					cl := clientBuilder.Build()
					recorder := &utiltesting.EventRecorder{}
					var recordingFactory *recordingSimulatorFactory
					cacheOptions := []schdcache.Option{}
					if tc.featureGates[features.SchedulerLibraryIntegration] {
						var simulatorFactory simulator.Factory
						var err error
						simulatorFactory, err = was.NewWASSimulatorFactory(klog.NewContext(ctx, logr.Discard()), nil)
						if err != nil {
							t.Fatalf("Failed to initialize WAS scheduling simulator: %v", err)
						}
						simulatorFactory = simulatortesting.WrapFactoryForTest(t, simulatorFactory)
						if tc.simulatorOverride != nil {
							simulatorFactory = &simulatorFactoryOverride{
								Factory:           simulatorFactory,
								simulatorOverride: tc.simulatorOverride(),
							}
						}
						recordingFactory = &recordingSimulatorFactory{simulatorFactory: simulatorFactory, failPreempt: tc.failSimulatorPreemption}
						cacheOptions = append(cacheOptions, schdcache.WithSimulatorFactory(recordingFactory))
					}
					if tc.enableFairSharing {
						cacheOptions = append(cacheOptions, schdcache.WithFairSharing(true))
					}
					cqCache := schdcache.New(cl, cacheOptions...)
					fakeClock := testingclock.NewFakeClock(cfg.now)
					qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
					topologyByName := slices.ToMap(tc.topologies, func(i int) (kueue.TopologyReference, kueue.Topology) {
						return kueue.TopologyReference(tc.topologies[i].Name), tc.topologies[i]
					})
					for i := range tc.nodes {
						cqCache.TASCache().SyncNode(&tc.nodes[i])
					}
					for i := range tc.pods {
						cqCache.TrackPod(ctx, &tc.pods[i])
					}
					for i := range tc.admissionChecks {
						cqCache.AddOrUpdateAdmissionCheck(log, &tc.admissionChecks[i])
					}
					for _, flavor := range tc.resourceFlavors {
						cqCache.AddOrUpdateResourceFlavor(log, &flavor)
						if flavor.Spec.TopologyName != nil {
							cqCache.AddOrUpdateTopology(log, new(topologyByName[*flavor.Spec.TopologyName]))
						}
					}
					for _, cohort := range tc.cohorts {
						if err := cqCache.AddOrUpdateCohort(&cohort); err != nil {
							t.Fatalf("Inserting Cohort %s in cache: %v", cohort.Name, err)
						}
					}
					for _, cq := range tc.clusterQueues {
						if err := cqCache.AddClusterQueue(ctx, &cq); err != nil {
							t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
						}
						if err := qManager.AddClusterQueue(ctx, &cq); err != nil {
							t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
						}
						if err := cl.Create(ctx, &cq); err != nil {
							t.Fatalf("couldn't create the cluster queue: %v", err)
						}
					}
					for _, q := range cfg.queues {
						if err := qManager.AddLocalQueue(ctx, &q); err != nil {
							t.Fatalf("Inserting queue %s/%s in manager: %v", q.Namespace, q.Name, err)
						}
					}
					initiallyReservedWorkloads := sets.New[workload.Reference]()
					for _, w := range testWls {
						if workload.HasQuotaReservation(&w) {
							initiallyReservedWorkloads.Insert(workload.Key(&w))
						}
					}
					prequeued := sets.New(tc.prequeuedSecondPasses...)
					for i := range testWls {
						wl := &testWls[i]
						if !prequeued.Has(workload.Key(wl)) {
							continue
						}
						if !qManager.QueueSecondPassIfNeeded(ctx, wl, 0) {
							t.Fatalf("expected workload %s to be queued for a second pass", workload.Key(wl))
						}
						fakeClock.Step(time.Second)
						if !qManager.QueueSecondPassIfNeeded(ctx, wl, 0) {
							t.Fatalf("expected workload %s to be prequeued again for a second pass", workload.Key(wl))
						}
					}
					var fairSharing *config.FairSharing
					if tc.enableFairSharing {
						fairSharing = &config.FairSharing{PreemptionStrategies: tc.fairSharingStrategies}
					}
					recoveryTimeout := 30 * time.Minute
					if tc.recoveryTimeout != nil {
						recoveryTimeout = *tc.recoveryTimeout
					}
					schedulerOpts := []Option{WithFairSharing(fairSharing), WithClock(t, fakeClock), WithPreemptionExpectations(preemptexpectations.New())}
					if recoveryTimeout > 0 {
						schedulerOpts = append(schedulerOpts, WithFailedTASReplacementRecoveryTimeout(new(recoveryTimeout)))
					}
					scheduler := New(qManager, cqCache, cl, recorder, schedulerOpts...)
					wg := sync.WaitGroup{}
					scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
						func() { wg.Add(1) },
						func() { wg.Done() },
					))

					ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
					go qManager.CleanUpOnContext(ctx)
					defer cancel()

					scheduler.schedule(ctx)
					wg.Wait()
					if tc.checkLogs != nil {
						tc.checkLogs(t, log.GetSink().(ktesting.Underlier).GetBuffer().Data())
					}
					snapshot, err := cqCache.Snapshot(ctx)
					if err != nil {
						t.Fatalf("unexpected error while building snapshot: %v", err)
					}

					gotWorkloads := &kueue.WorkloadList{}
					err = cl.List(ctx, gotWorkloads)
					if err != nil {
						t.Fatalf("Unexpected list workloads error: %v", err)
					}

					defaultWorkloadCmpOpts := cmp.Options{
						cmpEquateEmpty,
						cmpopts.IgnoreFields(kueue.Workload{}, "ObjectMeta.ResourceVersion"),
					}

					sortWorkloadConditions(gotWorkloads.Items)
					if diff := cmp.Diff(wantWorkloads, gotWorkloads.Items, defaultWorkloadCmpOpts); diff != "" {
						t.Errorf("Unexpected scheduled workloads (-want,+got):\n%s", diff)
					}

					gotAssignments := make(map[workload.Reference]kueue.Admission)
					for cqName, c := range snapshot.ClusterQueues() {
						for name, w := range c.Workloads {
							if initiallyReservedWorkloads.Has(workload.Key(w.Obj)) {
								continue
							}
							switch {
							case !workload.HasQuotaReservation(w.Obj):
								t.Fatalf("Workload %s is not admitted by a clusterQueue, but it is found as member of clusterQueue %s in the cache", name, cqName)
							case w.Obj.Status.Admission.ClusterQueue != cqName:
								t.Fatalf("Workload %s is admitted by clusterQueue %s, but it is found as member of clusterQueue %s in the cache", name, w.Obj.Status.Admission.ClusterQueue, cqName)
							default:
								gotAssignments[name] = *w.Obj.Status.Admission
							}
						}
					}
					if diff := cmp.Diff(tc.wantNewAssignments, gotAssignments, cmpopts.EquateEmpty()); diff != "" {
						t.Errorf("Unexpected assigned clusterQueues in cache (-want,+got):\n%s", diff)
					}
					qDump := qManager.Dump()
					if diff := cmp.Diff(tc.wantLeft, qDump, cmpDump...); diff != "" {
						t.Errorf("Unexpected elements left in the queue (-want,+got):\n%s", diff)
					}
					qDumpInadmissible := qManager.DumpInadmissible()
					if recordingFactory != nil {
						sortRefs := cmpopts.SortSlices(func(a, b workload.Reference) bool { return a < b })
						gotPreemptions := recordingFactory.asked()
						if diff := cmp.Diff(tc.wantSimulatorPreemptions, gotPreemptions, cmpopts.EquateEmpty(), sortRefs); diff != "" {
							t.Errorf("unexpected preemptions reported to the simulator (-want/+got):\n%s", diff)
						}
						for i, r := range recordingFactory.recorders {
							if r.reverted != r.released {
								t.Errorf("simulator %d: preemptions reverted = %d, want %d: the simulated cluster must be restored", i, r.reverted, r.released)
							}
						}
						if tc.wantSimulatorReleasedTogether != nil {
							gotTogether := sets.List(recordingFactory.releasedTogether())
							if diff := cmp.Diff(tc.wantSimulatorReleasedTogether, gotTogether, cmpopts.EquateEmpty()); diff != "" {
								t.Errorf("unexpected Workloads released from the simulator at once while feasibility was computed (-want/+got):\n%s", diff)
							}
						}
					}
					if diff := cmp.Diff(tc.wantInadmissibleLeft, qDumpInadmissible, cmpDump...); diff != "" {
						t.Errorf("Unexpected elements left in inadmissible workloads (-want,+got):\n%s", diff)
					}
					if tc.wantWorkloadsAfterSecondSchedule != nil {
						fakeClock.Step(time.Second)
						scheduler.schedule(ctx)
						wg.Wait()
						gotWorkloads := &kueue.WorkloadList{}
						if err := cl.List(ctx, gotWorkloads); err != nil {
							t.Fatalf("Unexpected list workloads error: %v", err)
						}
						sortWorkloadConditions(gotWorkloads.Items)
						if diff := cmp.Diff(adjustWantWorkloads(tc.wantWorkloadsAfterSecondSchedule), gotWorkloads.Items, defaultWorkloadCmpOpts); diff != "" {
							t.Errorf("Unexpected workloads after the second schedule (-want,+got):\n%s", diff)
						}
					}
					var wantEvents []utiltesting.EventRecord
					if tc.wantEvents != nil {
						wantEvents = make([]utiltesting.EventRecord, len(tc.wantEvents))
						copy(wantEvents, tc.wantEvents)
						if !scenario[features.UnadmittedWorkloadsObservability] {
							utiltesting.AdjustEventsForDisabledObservabilityInScheduler(wantEvents)
						}
					}
					// Recorded event order is not guaranteed, so sort both sides to keep the
					// assertion deterministic.
					eventCmpOpts := append(tc.eventCmpOpts, cmpopts.SortSlices(utiltesting.SortEvents))
					if diff := cmp.Diff(wantEvents, recorder.RecordedEvents, eventCmpOpts...); diff != "" {
						t.Errorf("unexpected events (-want/+got):\n%s", diff)
					}
				},
			)
		}
	}
}

func contextWithLogger(t *testing.T, surfaceBufferLogs bool) (ctx context.Context, log logr.Logger) {
	t.Helper()
	if surfaceBufferLogs {
		log = ktesting.NewLogger(t, ktesting.NewConfig(ktesting.BufferLogs(true), ktesting.Verbosity(3)))
		ctx = ctrl.LoggerInto(t.Context(), log)
	} else {
		ctx, log = utiltesting.ContextWithLog(t)
	}
	return
}

func TestScheduleForTASPreemption(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	singleNode := testingnode.MakeNode("x1").
		Label("tas-node", "true").
		Label(corev1.LabelHostname, "x1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("5"),
			corev1.ResourceMemory: resource.MustParse("5Gi"),
			corev1.ResourcePods:   resource.MustParse("10"),
		}).
		Ready()
	defaultSingleNode := []corev1.Node{
		*singleNode.DeepCopy(),
	}
	defaultTwoNodes := []corev1.Node{
		*testingnode.MakeNode("x1").
			Label("tas-node", "true").
			Label(corev1.LabelHostname, "x1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("5"),
				corev1.ResourceMemory: resource.MustParse("5Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
		*testingnode.MakeNode("y1").
			Label("tas-node", "true").
			Label(corev1.LabelHostname, "y1").
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("5"),
				corev1.ResourceMemory: resource.MustParse("5Gi"),
				corev1.ResourcePods:   resource.MustParse("10"),
			}).
			Ready().
			Obj(),
	}
	defaultSingleLevelTopology := *utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	defaultTASFlavor := *utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName("tas-single-level").
		Obj()
	defaultClusterQueueWithPreemption := *utiltestingapi.MakeClusterQueue("tas-main").
		Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").
			Resource(corev1.ResourceMemory, "50Gi").Obj()).
		Obj()
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("tas-main", "default").ClusterQueue("tas-main").Obj(),
		*utiltestingapi.MakeLocalQueue("tas-lq-a", "default").ClusterQueue("tas-cq-a").Obj(),
		*utiltestingapi.MakeLocalQueue("tas-lq-b", "default").ClusterQueue("tas-cq-b").Obj(),
		*utiltestingapi.MakeLocalQueue("tas-lq-c", "default").ClusterQueue("tas-cq-c").Obj(),
	}
	eventIgnoreMessage := cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")
	cases := map[string]tasScheduleTestCase{
		"workload preempted due to quota is using deleted Node": {
			// In this scenario the preemption target, based on quota, is a
			// using an already deleted node (z).
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "10").
						Resource(corev1.ResourceMemory, "10Gi").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					UID("low-priority-admitted-uid").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"z1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 10).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 5 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("10"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					UID("low-priority-admitted-uid").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"z1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-priority-admitted", "EvictedDueToPreempted", "Normal").
					Message("Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main").
					Obj(),
				utiltesting.MakeEventRecord("default", "low-priority-admitted", "Preempted", "Normal").
					Message("Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main; preemptor effective priority: 3 (base: 3, boost: 0); preemptee effective priority: 1 (base: 1, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", "Normal").
					Message("Preempted workload default/low-priority-admitted (UID: low-priority-admitted-uid) in ClusterQueue tas-main; preemptor effective priority: 3 (base: 3, boost: 0); preemptee effective priority: 1 (base: 1, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, "Warning").
					Message(`couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 5 more needed. Pending the preemption of 1 workload(s)`).
					Obj(),
			},
		},
		"preemption with a PodSet group whose members are not adjacent": {
			// The assignment lists leader and worker together, so its PodSet order differs from the Workload's.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("50"),
						corev1.ResourceMemory: resource.MustParse("50Gi"),
						corev1.ResourcePods:   resource.MustParse("50"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "4").
						Resource(corev1.ResourceMemory, "10Gi").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(1).
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("other", 2).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low", "default").
					Queue("tas-main").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								Count(4).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 4).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(1).
					PodSets(
						*utiltestingapi.MakePodSet("leader", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("other", 2).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Request(corev1.ResourceMemory, "1Gi").
							Obj(),
						*utiltestingapi.MakePodSet("worker", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							PodSetGroup("g").
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set leader: insufficient unused quota for cpu in flavor tas-default, 2 more needed; couldn't assign flavors to pod set worker: insufficient unused quota for cpu in flavor tas-default, 2 more needed; couldn't assign flavors to pod set other: insufficient unused quota for cpu in flavor tas-default, 4 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{Name: "leader", Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
						kueue.PodSetRequest{Name: "other", Resources: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						}},
						kueue.PodSetRequest{Name: "worker", Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low", "default").
					Queue("tas-main").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								Count(4).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 4).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low", "EvictedDueToPreempted", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "low", "Preempted", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, "Warning").Obj(),
			},
		},
		"preemption frees enough Pods when the ClusterQueue has pods quota": {
			// Preempting low-4 alone frees enough room on the node; only the pods
			// quota needs both to go, so the node must allow more Pods than the quota.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("50"),
						corev1.ResourceMemory: resource.MustParse("50Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "50").
						Resource(corev1.ResourcePods, "7").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 7).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-4", "default").
					Queue("tas-main").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								Assignment(corev1.ResourcePods, "tas-default", "4").
								Count(4).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 4).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-3", "default").
					Queue("tas-main").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								Assignment(corev1.ResourcePods, "tas-default", "3").
								Count(3).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 3).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 7).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for pods in flavor tas-default, 7 more needed. Pending the preemption of 2 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("7"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-3", "default").
					Queue("tas-main").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								Assignment(corev1.ResourcePods, "tas-default", "3").
								Count(3).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 3).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-4", "default").
					Queue("tas-main").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								Assignment(corev1.ResourcePods, "tas-default", "4").
								Count(4).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 4).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-4", "EvictedDueToPreempted", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "low-4", "Preempted", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "low-3", "EvictedDueToPreempted", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "low-3", "Preempted", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, "Warning").Obj(),
			},
		},
		// Verifies TAS uses PodSpec memory (4Gi) for preemption fit, not quota-derived values.
		// Node has 5Gi, incoming workload needs 4Gi, so it must preempt the 2Gi admitted workload.
		"preemption; TAS uses podspec memory for fit": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueWithPreemption},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					UID("low-priority-admitted-uid").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								Assignment(corev1.ResourceMemory, "tas-default", "2Gi").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "2Gi").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "4Gi").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s). Total nodes: 1; excluded: resource "memory": 1. Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("4Gi"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					UID("low-priority-admitted-uid").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								Assignment(corev1.ResourceMemory, "tas-default", "2Gi").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "2Gi").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-priority-admitted", "EvictedDueToPreempted", "Normal").
					Message("Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main").
					Obj(),
				utiltesting.MakeEventRecord("default", "low-priority-admitted", "Preempted", "Normal").
					Message("Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main; preemptor effective priority: 3 (base: 3, boost: 0); preemptee effective priority: 1 (base: 1, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", "Normal").
					Message("Preempted workload default/low-priority-admitted (UID: low-priority-admitted-uid) in ClusterQueue tas-main; preemptor effective priority: 3 (base: 3, boost: 0); preemptee effective priority: 1 (base: 1, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s). Total nodes: 1; excluded: resource "memory": 1. Pending the preemption of 1 workload(s)`).
					Obj(),
			},
		},
		"With pods count usage pressure on nodes: only low priority workload is preempted": {
			// This test case demonstrates the baseline scenario where there
			// is only one low-priority workload and it gets preempted even if node has pods count usage pressure.
			nodes: []corev1.Node{
				*singleNode.Clone().
					StatusAllocatable(corev1.ResourceList{corev1.ResourcePods: resource.MustParse("1")}).
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueWithPreemption},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-priority-waiting", "default").
					UID("wl-high-priority-waiting").
					JobUID("job-high-priority-waiting").
					Queue("tas-main").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					UID("low-priority-admitted-uid").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-priority-waiting", "default").
					UID("wl-high-priority-waiting").
					JobUID("job-high-priority-waiting").
					Queue("tas-main").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s). Total nodes: 1; excluded: resource "cpu": 1. Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					UID("low-priority-admitted-uid").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-high-priority-waiting, JobUID: job-high-priority-waiting) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-high-priority-waiting, JobUID: job-high-priority-waiting) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/high-priority-waiting"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-priority-admitted", "EvictedDueToPreempted", "Normal").
					Message("Preempted to accommodate a workload (UID: wl-high-priority-waiting, JobUID: job-high-priority-waiting) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main").
					Obj(),
				utiltesting.MakeEventRecord("default", "low-priority-admitted", "Preempted", "Normal").
					Message("Preempted to accommodate a workload (UID: wl-high-priority-waiting, JobUID: job-high-priority-waiting) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main; preemptor effective priority: 3 (base: 3, boost: 0); preemptee effective priority: 1 (base: 1, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "high-priority-waiting", "PreemptedWorkload", "Normal").
					Message("Preempted workload default/low-priority-admitted (UID: low-priority-admitted-uid) in ClusterQueue tas-main; preemptor effective priority: 3 (base: 3, boost: 0); preemptee effective priority: 1 (base: 1, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "high-priority-waiting", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s). Total nodes: 1; excluded: resource "cpu": 1. Pending the preemption of 1 workload(s)`).
					Obj(),
			},
		},
		"low priority workload is preempted, mid-priority workload survives": {
			// This test case demonstrates the targets are selected according
			// to priorities, similarly as for regular preemption.
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueWithPreemption},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("mid-priority-admitted", "default").
					Queue("tas-main").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					UID("low-priority-admitted-uid").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s). Total nodes: 1; excluded: resource "cpu": 1. Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					UID("low-priority-admitted-uid").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("mid-priority-admitted", "default").
					Queue("tas-main").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-priority-admitted", "EvictedDueToPreempted", "Normal").
					Message("Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main").
					Obj(),
				utiltesting.MakeEventRecord("default", "low-priority-admitted", "Preempted", "Normal").
					Message("Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main; preemptor effective priority: 3 (base: 3, boost: 0); preemptee effective priority: 1 (base: 1, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", "Normal").
					Message("Preempted workload default/low-priority-admitted (UID: low-priority-admitted-uid) in ClusterQueue tas-main; preemptor effective priority: 3 (base: 3, boost: 0); preemptee effective priority: 1 (base: 1, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s). Total nodes: 1; excluded: resource "cpu": 1. Pending the preemption of 1 workload(s)`).
					Obj(),
			},
		},
		"low priority workload is preempted even though there is enough capacity, but fragmented": {
			// In this test we fill in two nodes 4/5 which leaves 2 units empty.
			// It would be enough to schedule both pods of wl3, one pod per
			// node, but the workload requires to run on a single node, thus
			// the lower priority workload is chosen as target.
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueWithPreemption},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("mid-priority-admitted", "default").
					Queue("tas-main").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					UID("low-priority-admitted-uid").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					UID("wl-foo").
					JobUID("job-foo").
					Queue("tas-main").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 1 out of 2 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					UID("low-priority-admitted-uid").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("mid-priority-admitted", "default").
					Queue("tas-main").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-priority-admitted", "EvictedDueToPreempted", "Normal").
					Message("Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main").
					Obj(),
				utiltesting.MakeEventRecord("default", "low-priority-admitted", "Preempted", "Normal").
					Message("Preempted to accommodate a workload (UID: wl-foo, JobUID: job-foo) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main; preemptor effective priority: 3 (base: 3, boost: 0); preemptee effective priority: 1 (base: 1, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", "PreemptedWorkload", "Normal").
					Message("Preempted workload default/low-priority-admitted (UID: low-priority-admitted-uid) in ClusterQueue tas-main; preemptor effective priority: 3 (base: 3, boost: 0); preemptee effective priority: 1 (base: 1, boost: 0)").
					Obj(),
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 1 out of 2 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Pending the preemption of 1 workload(s)`).
					Obj(),
			},
		},
		"workload with equal priority awaits for other workloads to complete": {
			// In this test case the waiting workload cannot preempt the running
			// workload as they are both with the same priority. Still, the
			// waiting workload does not let the second workload in the queue
			// to get in, as it is awaiting for the running workloads to
			// complete.
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueWithPreemption},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-priority-which-would-fit", "default").
					Queue("tas-main").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("mid-priority-waiting", "default").
					Queue("tas-main").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("mid-priority-admitted", "default").
					Queue("tas-main").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-priority-which-would-fit", "default").
					Queue("tas-main").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("mid-priority-admitted", "default").
					Queue("tas-main").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("mid-priority-waiting", "default").
					Queue("tas-main").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 1 out of 2 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/low-priority-which-would-fit"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/mid-priority-waiting"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "mid-priority-waiting", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 1 out of 2 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain`).
					Obj(),
			},
		},
		"TAS disabled, preemption succeeds even with ResourceFlavor topologyName": {
			// This test verifies that when TopologyAwareScheduling feature gate is disabled,
			// preemption works correctly even if ResourceFlavor has topologyName configured.
			// The fix ensures that WorkloadsTopologyRequests is not called when TAS is disabled,
			// preventing "workload requires Topology, but there is no TAS cache information" errors.
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "3").
						Resource(corev1.ResourceMemory, "3Gi").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-priority", "default").
					UID("wl-high-priority").
					JobUID("job-high-priority").
					Queue("tas-main").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority", "default").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("main").
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-priority", "default").
					UID("wl-high-priority").
					JobUID("job-high-priority").
					Queue("tas-main").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor tas-default, 3 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority", "default").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("main").
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "ByTest",
						Message:            "Admitted by ClusterQueue tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "AdmittedByTest",
						Message:            "Admitted by ClusterQueue tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-high-priority, JobUID: job-high-priority) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-high-priority, JobUID: job-high-priority) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/high-priority"},
			},
			wantInadmissibleLeft: nil,
			eventCmpOpts:         cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-priority", "EvictedDueToPreempted", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "low-priority", "Preempted", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "high-priority", "PreemptedWorkload", "Normal").Obj(),
				utiltesting.MakeEventRecord("default", "high-priority", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, "Warning").Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.TopologyAwareScheduling: false,
			},
		},
		"TAS disabled, a Workload without preemption candidates keeps waiting for quota even with ResourceFlavor topologyName": {
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "3").
						Resource(corev1.ResourceMemory, "3Gi").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-priority", "default").
					Queue("tas-main").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("highest-priority", "default").
					Queue("tas-main").
					Priority(3).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("main").
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-priority", "default").
					Queue("tas-main").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor tas-default, 3 more needed",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "main",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("highest-priority", "default").
					Queue("tas-main").
					Priority(3).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("main").
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("main", 1).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/high-priority"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "high-priority", kueue.WorkloadQuotaReservedReasonWaitingForQuota, "Warning").
					Message("couldn't assign flavors to pod set main: insufficient unused quota for cpu in flavor tas-default, 3 more needed").
					Obj(),
			},
			featureGates: map[featuregate.Feature]bool{
				features.TopologyAwareScheduling: false,
			},
		},
		"preempt in multiple flavors out of which one requires update Fit -> Preempt due to fragmentation": {
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "10").
							Resource(corev1.ResourceMemory, "10Gi").
							Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-cpu", "default").
					UID("wl-low-cpu").JobUID("job-low-cpu").
					Queue("tas-main").Priority(-1000).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "6").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-mem", "default").
					UID("wl-low-mem").JobUID("job-low-mem").
					Queue("tas-main").Priority(-1000).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "20m").
							Assignment(corev1.ResourceMemory, "tas-default", "10Gi").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "10m").
						Request(corev1.ResourceMemory, "5Gi").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("high-priority", "default").
					UID("wl-high-priority").JobUID("job-high-priority").
					Queue("tas-main").Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Request(corev1.ResourceMemory, "5Gi").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("high-priority", "default").
					UID("wl-high-priority").JobUID("job-high-priority").
					Queue("tas-main").Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Request(corev1.ResourceMemory, "5Gi").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for memory in flavor tas-default, 5Gi more needed. Pending the preemption of 2 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("3"),
							corev1.ResourceMemory: resource.MustParse("5Gi"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-cpu", "default").
					UID("wl-low-cpu").JobUID("job-low-cpu").
					Queue("tas-main").Priority(-1000).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "6").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-high-priority, JobUID: job-high-priority) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-high-priority, JobUID: job-high-priority) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-mem", "default").
					UID("wl-low-mem").JobUID("job-low-mem").
					Queue("tas-main").Priority(-1000).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "20m").
							Assignment(corev1.ResourceMemory, "tas-default", "10Gi").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "10m").
						Request(corev1.ResourceMemory, "5Gi").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-high-priority, JobUID: job-high-priority) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-high-priority, JobUID: job-high-priority) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/high-priority"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-cpu", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "low-cpu", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "high-priority", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "low-mem", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "low-mem", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "high-priority", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "high-priority", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{
				eventIgnoreMessage,
			},
		},
		// Same-flavor preemption correctly accounts for sibling-flavor usage on the
		// shared node. x1 has 5 CPU, admitted W1 in flavor-a (1 CPU) plus W2 in
		// flavor-b (3 CPU) share x1 via the same hostname-leaf topology. Pending
		// W3 in flavor-a wants 2 CPU. With the shared-usage aliasing, the
		// preemptor's view of x1 correctly shows 4 CPU used so the admission path
		// selects Preempt mode; classical preemption picks W1 as the same-flavor
		// lower-priority candidate, simulated removal drops tasUsage by 1 CPU
		// (W3 now fits), and W1 is preempted. Without the aliasing, flavor-a's
		// local leaf would only show 1 CPU used, W3 would look immediately
		// admissible, no preemption would fire, and the physical node would be
		// oversubscribed (1 + 3 + 2 = 6 > 5).
		"sibling-flavor usage on the shared node forces same-flavor preemption": {
			nodes:      defaultSingleNode,
			topologies: []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("flavor-a").
					NodeLabel("tas-node", "true").
					Taint(corev1.Taint{Key: "example.com/flavor", Value: "a", Effect: corev1.TaintEffectNoSchedule}).
					TopologyName("tas-single-level").
					Obj(),
				*utiltestingapi.MakeResourceFlavor("flavor-b").
					NodeLabel("tas-node", "true").
					Taint(corev1.Taint{Key: "example.com/flavor", Value: "b", Effect: corev1.TaintEffectNoSchedule}).
					TopologyName("tas-single-level").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("flavor-a").
							Resource(corev1.ResourceCPU, "5").
							Resource(corev1.ResourceMemory, "5Gi").Obj(),
						*utiltestingapi.MakeFlavorQuotas("flavor-b").
							Resource(corev1.ResourceCPU, "5").
							Resource(corev1.ResourceMemory, "5Gi").Obj(),
					).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("w3-pending", "default").
					UID("wl-w3").
					JobUID("job-w3").
					Queue("tas-main").
					Priority(5).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Request(corev1.ResourceMemory, "2Gi").
						Toleration(corev1.Toleration{Key: "example.com/flavor", Operator: corev1.TolerationOpEqual, Value: "a", Effect: corev1.TaintEffectNoSchedule}).
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("w1-low-prio-a", "default").
					UID("wl-w1").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "flavor-a", "1").
								Assignment(corev1.ResourceMemory, "flavor-a", "1Gi").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "1Gi").
						Toleration(corev1.Toleration{Key: "example.com/flavor", Operator: corev1.TolerationOpEqual, Value: "a", Effect: corev1.TaintEffectNoSchedule}).
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("w2-sibling-b", "default").
					UID("wl-w2").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "flavor-b", "3").
								Assignment(corev1.ResourceMemory, "flavor-b", "3Gi").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Request(corev1.ResourceMemory, "3Gi").
						Toleration(corev1.Toleration{Key: "example.com/flavor", Operator: corev1.TolerationOpEqual, Value: "b", Effect: corev1.TaintEffectNoSchedule}).
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("w1-low-prio-a", "default").
					UID("wl-w1").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "flavor-a", "1").
								Assignment(corev1.ResourceMemory, "flavor-a", "1Gi").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "1Gi").
						Toleration(corev1.Toleration{Key: "example.com/flavor", Operator: corev1.TolerationOpEqual, Value: "a", Effect: corev1.TaintEffectNoSchedule}).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-w3, JobUID: job-w3) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-w3, JobUID: job-w3) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("w2-sibling-b", "default").
					UID("wl-w2").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "flavor-b", "3").
								Assignment(corev1.ResourceMemory, "flavor-b", "3Gi").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Request(corev1.ResourceMemory, "3Gi").
						Toleration(corev1.Toleration{Key: "example.com/flavor", Operator: corev1.TolerationOpEqual, Value: "b", Effect: corev1.TaintEffectNoSchedule}).
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("w3-pending", "default").
					UID("wl-w3").
					JobUID("job-w3").
					Queue("tas-main").
					Priority(5).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Request(corev1.ResourceMemory, "2Gi").
						Toleration(corev1.Toleration{Key: "example.com/flavor", Operator: corev1.TolerationOpEqual, Value: "a", Effect: corev1.TaintEffectNoSchedule}).
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s). Total nodes: 1; excluded: resource "cpu": 1. Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("2Gi"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/w3-pending"},
			},
			eventCmpOpts: cmp.Options{
				eventIgnoreMessage,
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "w1-low-prio-a", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "w1-low-prio-a", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "w3-pending", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "w3-pending", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
		},
		"preempting workload recomputes both overlapping preemption targets and TAS topology assignment; both features enabled": {
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("tas-cohort-main").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "0").Obj()).
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-cq-a").
					Cohort("tas-cohort-main").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("5").BorrowingLimit("10").Append().
						Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-cq-b").
					Cohort("tas-cohort-main").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("5").BorrowingLimit("10").Append().
						Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-cq-c").
					Cohort("tas-cohort-main").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("10").Append().
						Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-low-admitted", "default").
					UID("wl-low-admitted-uid").
					Queue("tas-lq-c").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-c").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-mid-admitted", "default").
					UID("wl-mid-admitted-uid").
					Queue("tas-lq-c").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-c").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-high-1", "default").
					UID("wl-high-1-uid").
					JobUID("job-high-1-uid").
					Queue("tas-lq-a").
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Creation(now).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-high-2", "default").
					UID("wl-high-2-uid").
					JobUID("job-high-2-uid").
					Queue("tas-lq-b").
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Creation(now.Add(time.Second)).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl-high-1", "default").
					UID("wl-high-1-uid").
					JobUID("job-high-1-uid").
					Queue("tas-lq-a").
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Creation(now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 2; excluded: resource "cpu": 2. Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-high-2", "default").
					UID("wl-high-2-uid").
					JobUID("job-high-2-uid").
					Queue("tas-lq-b").
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Creation(now.Add(time.Second)).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 2; excluded: resource "cpu": 2. Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-low-admitted", "default").
					UID("wl-low-admitted-uid").
					Queue("tas-lq-c").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-c").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-high-1-uid, JobUID: job-high-1-uid) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-a; preemptee path: /tas-cohort-main/tas-cq-c",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-high-1-uid, JobUID: job-high-1-uid) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-a; preemptee path: /tas-cohort-main/tas-cq-c",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("wl-mid-admitted", "default").
					UID("wl-mid-admitted-uid").
					Queue("tas-lq-c").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-c").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "3").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-high-2-uid, JobUID: job-high-2-uid) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-c",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-high-2-uid, JobUID: job-high-2-uid) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-c",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-a": {"default/wl-high-1"},
				"tas-cq-b": {"default/wl-high-2"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl-low-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-low-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-mid-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-mid-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-high-1", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-high-1", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "wl-high-2", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "wl-high-2", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
		"workload with one PodSet needing preemption and another fitting no node reports TopologyPlacementFailed": {
			// PodSet "one" fits the cpu quota only after preempting the lower-priority
			// workload, while PodSet "two" fits the memory quota but needs more memory
			// than any node has. Preemption cannot help, so the topology failure of
			// "two" is why the workload is not admitted.
			nodes:           defaultSingleNode,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-main").
					Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "5").
						Resource(corev1.ResourceMemory, "50Gi").Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					Priority(3).
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "2").
							Obj(),
						*utiltestingapi.MakePodSet("two", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceMemory, "6Gi").
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-main").
					Priority(3).
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "2").
							Obj(),
						*utiltestingapi.MakePodSet("two", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceMemory, "6Gi").
							Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
						Message:            `couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 1 more needed; couldn't assign flavors to pod set two: topology "tas-single-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 1; excluded: resource "memory": 1`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(
						kueue.PodSetRequest{
							Name: "one",
							Resources: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("2"),
							},
						},
						kueue.PodSetRequest{
							Name: "two",
							Resources: corev1.ResourceList{
								corev1.ResourceMemory: resource.MustParse("6Gi"),
							},
						},
					).
					Obj(),
				*utiltestingapi.MakeWorkload("low-priority-admitted", "default").
					Queue("tas-main").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-main").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "4").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "4").
						Obj()).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-main": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).
					Message(`couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 1 more needed; couldn't assign flavors to pod set two: topology "tas-single-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 1; excluded: resource "memory": 1`).
					Obj(),
			},
		},
		"elastic replacement preempts with quota and topology pressure": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
			nodes: []corev1.Node{*testingnode.MakeNode("x1").
				Label("tas-node", "true").Label(corev1.LabelHostname, "x1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).Ready().Obj()},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-main").
				Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "4").Obj()).Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").UID("old-uid").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).Obj(),
				*utiltestingapi.MakeWorkload("victim", "default").UID("victim-uid").
					Queue("tas-main").Priority(1).
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).Obj(),
				*utiltestingapi.MakeWorkload("replacement", "default").UID("replacement-uid").JobUID("elastic-job").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Annotation(kueue.WorkloadSliceNameAnnotation, "old").
					PodSets(*utiltestingapi.MakePodSet("workers", 4).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").UID("old-uid").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).Obj(),
				*utiltestingapi.MakeWorkload("replacement", "default").UID("replacement-uid").JobUID("elastic-job").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Annotation(kueue.WorkloadSliceNameAnnotation, "old").
					PodSets(*utiltestingapi.MakePodSet("workers", 4).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					Condition(metav1.Condition{
						Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set workers: insufficient unused quota for cpu in flavor tas-default, 2 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{Name: "workers", Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}}).
					Obj(),
				*utiltestingapi.MakeWorkload("victim", "default").UID("victim-uid").
					Queue("tas-main").Priority(1).
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue,
						Reason: "Preempted", Message: "Preempted to accommodate a workload (UID: replacement-uid, JobUID: elastic-job) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main", LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type: kueue.WorkloadPreempted, Status: metav1.ConditionTrue,
						Reason: "InClusterQueue", Message: "Preempted to accommodate a workload (UID: replacement-uid, JobUID: elastic-job) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main", LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/replacement"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "victim", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "victim", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "replacement", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "replacement", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
		"elastic replacement preempts with topology pressure only": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
			nodes: []corev1.Node{*testingnode.MakeNode("x1").
				Label("tas-node", "true").Label(corev1.LabelHostname, "x1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).Ready().Obj()},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-main").
				Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "20").Obj()).Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").UID("old-uid").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).Obj(),
				*utiltestingapi.MakeWorkload("victim", "default").UID("victim-uid").
					Queue("tas-main").Priority(1).
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).Obj(),
				*utiltestingapi.MakeWorkload("replacement", "default").UID("replacement-uid").JobUID("elastic-job").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Annotation(kueue.WorkloadSliceNameAnnotation, "old").
					PodSets(*utiltestingapi.MakePodSet("workers", 4).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").UID("old-uid").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).Obj(),
				*utiltestingapi.MakeWorkload("replacement", "default").UID("replacement-uid").JobUID("elastic-job").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Annotation(kueue.WorkloadSliceNameAnnotation, "old").
					PodSets(*utiltestingapi.MakePodSet("workers", 4).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					Condition(metav1.Condition{
						Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set workers: topology "tas-single-level" doesn't allow to fit any of 2 pod(s). Total nodes: 1; excluded: resource "cpu": 1. Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{Name: "workers", Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}}).
					Obj(),
				*utiltestingapi.MakeWorkload("victim", "default").UID("victim-uid").
					Queue("tas-main").Priority(1).
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue,
						Reason: "Preempted", Message: "Preempted to accommodate a workload (UID: replacement-uid, JobUID: elastic-job) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main", LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type: kueue.WorkloadPreempted, Status: metav1.ConditionTrue,
						Reason: "InClusterQueue", Message: "Preempted to accommodate a workload (UID: replacement-uid, JobUID: elastic-job) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main", LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/replacement"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "victim", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "victim", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "replacement", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "replacement", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
		"elastic replacement preempts with quota pressure only": {
			featureGates: map[featuregate.Feature]bool{
				features.ElasticJobsViaWorkloadSlicesWithTAS: true,
			},
			nodes: []corev1.Node{*testingnode.MakeNode("x1").
				Label("tas-node", "true").Label(corev1.LabelHostname, "x1").
				StatusAllocatable(corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse("20"),
					corev1.ResourcePods: resource.MustParse("10"),
				}).Ready().Obj()},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-main").
				Preemption(kueue.ClusterQueuePreemption{WithinClusterQueue: kueue.PreemptionPolicyLowerPriority}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").Resource(corev1.ResourceCPU, "4").Obj()).Obj()},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").UID("old-uid").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).Obj(),
				*utiltestingapi.MakeWorkload("victim", "default").UID("victim-uid").
					Queue("tas-main").Priority(1).
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).Obj(),
				*utiltestingapi.MakeWorkload("replacement", "default").UID("replacement-uid").JobUID("elastic-job").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Annotation(kueue.WorkloadSliceNameAnnotation, "old").
					PodSets(*utiltestingapi.MakePodSet("workers", 4).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("old", "default").UID("old-uid").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).Obj(),
				*utiltestingapi.MakeWorkload("replacement", "default").UID("replacement-uid").JobUID("elastic-job").
					Queue("tas-main").Priority(10).Annotation(constants.ElasticJobAnnotation, "true").
					Annotation(workloadslicing.WorkloadSliceReplacementFor, "default/old").
					Annotation(kueue.WorkloadSliceNameAnnotation, "old").
					PodSets(*utiltestingapi.MakePodSet("workers", 4).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					Condition(metav1.Condition{
						Type: kueue.WorkloadQuotaReserved, Status: metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set workers: insufficient unused quota for cpu in flavor tas-default, 2 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type: kueue.WorkloadAdmitted, Status: metav1.ConditionFalse,
						Reason: kueue.WorkloadAdmittedReasonNoReservation, Message: "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{Name: "workers", Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}}).
					Obj(),
				*utiltestingapi.MakeWorkload("victim", "default").UID("victim-uid").
					Queue("tas-main").Priority(1).
					PodSets(*utiltestingapi.MakePodSet("workers", 2).
						Request(corev1.ResourceCPU, "1").UnconstrainedTopologyRequest().Obj()).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-main").PodSets(
						utiltestingapi.MakePodSetAssignment("workers").Count(2).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).Obj()).Obj()).Obj(), now).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type: kueue.WorkloadEvicted, Status: metav1.ConditionTrue,
						Reason: "Preempted", Message: "Preempted to accommodate a workload (UID: replacement-uid, JobUID: elastic-job) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main", LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type: kueue.WorkloadPreempted, Status: metav1.ConditionTrue,
						Reason: "InClusterQueue", Message: "Preempted to accommodate a workload (UID: replacement-uid, JobUID: elastic-job) due to prioritization in the ClusterQueue; preemptor path: /tas-main; preemptee path: /tas-main", LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{"tas-main": {"default/replacement"}},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "victim", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "victim", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "replacement", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "replacement", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
	}
	runTASScheduleTestCases(t, tasScheduleTestConfig{
		queues: queues,
		now:    now,
	}, cases)
}

func TestScheduleForTASCohorts(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	defaultNodeX1 := *testingnode.MakeNode("x1").
		Label("tas-node", "true").
		Label(corev1.LabelHostname, "x1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("3"),
			corev1.ResourceMemory: resource.MustParse("5Gi"),
			corev1.ResourcePods:   resource.MustParse("10"),
		}).
		Ready().
		Obj()
	defaultNodeY1 := *testingnode.MakeNode("y1").
		Label("tas-node", "true").
		Label(corev1.LabelHostname, "y1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("5"),
			corev1.ResourceMemory: resource.MustParse("3Gi"),
			corev1.ResourcePods:   resource.MustParse("10"),
		}).
		Ready().
		Obj()
	defaultTwoNodes := []corev1.Node{defaultNodeX1, defaultNodeY1}
	defaultSingleLevelTopology := *utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	defaultTASFlavor := *utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName("tas-single-level").
		Obj()
	defaultClusterQueueA := *utiltestingapi.MakeClusterQueue("tas-cq-a").
		Cohort("tas-cohort-main").
		Preemption(kueue.ClusterQueuePreemption{
			WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
			ReclaimWithinCohort: kueue.PreemptionPolicyAny,
		}).
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "4").
			Resource(corev1.ResourceMemory, "4Gi").Obj()).
		Obj()
	defaultClusterQueueB := *utiltestingapi.MakeClusterQueue("tas-cq-b").
		Cohort("tas-cohort-main").
		Preemption(kueue.ClusterQueuePreemption{
			ReclaimWithinCohort: kueue.PreemptionPolicyAny,
		}).
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "4").
			Resource(corev1.ResourceMemory, "4Gi").Obj()).
		Obj()
	defaultClusterQueueC := *utiltestingapi.MakeClusterQueue("tas-cq-c").
		Cohort("tas-cohort-main").
		Preemption(kueue.ClusterQueuePreemption{
			ReclaimWithinCohort: kueue.PreemptionPolicyAny,
		}).
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "4").
			Resource(corev1.ResourceMemory, "4Gi").Obj()).
		Obj()
	queues := []kueue.LocalQueue{
		*utiltestingapi.MakeLocalQueue("tas-lq-a", "default").ClusterQueue("tas-cq-a").Obj(),
		*utiltestingapi.MakeLocalQueue("tas-lq-b", "default").ClusterQueue("tas-cq-b").Obj(),
		*utiltestingapi.MakeLocalQueue("tas-lq-c", "default").ClusterQueue("tas-cq-c").Obj(),
	}
	eventIgnoreMessage := cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")
	cases := map[string]tasScheduleTestCase{
		"reclaim within cohort; capacity reserved by preempting workload does not allow to schedule last workload; TASRecomputeAssignmentWithinSchedulingCycle enabled": {
			// With recomputation enabled, c1 recomputes its topology assignment and triggers
			// preemption for quota, instead of failing immediately due to its nominated node being taken.
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB, defaultClusterQueueC},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								Count(5).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 3).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a3-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("c1", "default").
					UID("wl-c1").
					JobUID("job-c1").
					Queue("tas-lq-c").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								Count(5).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 3).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-c1, JobUID: job-c1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-c; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-c1, JobUID: job-c1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-c; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a3-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 1 out of 3 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 2; excluded: resource "cpu": 1. Pending the preemption of 2 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("c1", "default").
					UID("wl-c1").
					JobUID("job-c1").
					Queue("tas-lq-c").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s). Total nodes: 2; excluded: resource "cpu": 2. Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
				"tas-cq-c": {"default/c1"},
			},
			wantInadmissibleLeft: nil,
			eventCmpOpts:         cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a2-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a3-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a2-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a3-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "c1", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "c1", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
			},
		},
		"two flavors in cohort; re-evaluation is sticky and does not switch to second flavor; TASRecomputeAssignmentWithinSchedulingCycle enabled": {
			// With recomputation enabled, flavor stickiness is enforced: b1 is forced to stick to
			// tas-flavor-1 and fails topology, instead of incorrectly switching to tas-flavor-2.
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1").
					Label("tas-node", "true").
					Label("tas-flavor", "f1").
					Label(corev1.LabelHostname, "node-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2").
					Label("tas-node", "true").
					Label("tas-flavor", "f2").
					Label(corev1.LabelHostname, "node-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies: []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("tas-flavor-1").
					NodeLabel("tas-flavor", "f1").
					TopologyName("tas-single-level").
					Obj(),
				*utiltestingapi.MakeResourceFlavor("tas-flavor-2").
					NodeLabel("tas-flavor", "f2").
					TopologyName("tas-single-level").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-cq-a").
					Cohort("tas-cohort-main").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor-1").
						Resource(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-cq-b").
					Cohort("tas-cohort-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-flavor-1").Resource(corev1.ResourceCPU, "8").Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-flavor-2").Resource(corev1.ResourceCPU, "8").Obj(),
					).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Creation(now).
					Priority(5).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-flavor-1", "8").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Creation(now).
					Priority(5).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 1; excluded: resource "cpu": 1`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("8"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-flavor-1", "8").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
		"two workloads in cohort nominated to the same node; enough capacity to admit both; TASRecomputeAssignmentWithinSchedulingCycle enabled": {
			// Both workloads nominate the same node. With recomputation enabled, the second workload (b1)
			// recomputes and successfully lands on node-2, allowing both to be admitted.
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-cq-a").
					Cohort("tas-cohort-main").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-cq-b").
					Cohort("tas-cohort-main").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Creation(now).
					Priority(5).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "8").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Creation(now).
					Priority(5).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "8").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-2"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "8").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
				"default/b1": *utiltestingapi.MakeAdmission("tas-cq-b").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "8").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-2"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "Admitted", corev1.EventTypeNormal).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
		"two workloads considered; both overlapping in the initial flavor assignment; TASRecomputeAssignmentWithinSchedulingCycle enabled": {
			// Workloads overlap in initial flavor assignment. With recomputation enabled, they can
			// resolve topology conflicts by re-evaluating node assignments, allowing both to admit.
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
				"default/b1": *utiltestingapi.MakeAdmission("tas-cq-b").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantLeft:     nil,
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"two small workloads considered; there is only space for one of them on the initial node; TASRecomputeAssignmentWithinSchedulingCycle enabled": {
			// Only space for one workload on the initial node. With recomputation enabled, the second
			// workload (b1) recomputes and lands on the other node (y1), admitting both.
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(3).
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 3).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
				"default/b1": *utiltestingapi.MakeAdmission("tas-cq-b").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "3").
						Count(3).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 3).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantLeft:     nil,
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"two workloads nominated onto a node with one Pod slot; the second lands on the other node; TASRecomputeAssignmentWithinSchedulingCycle enabled": {
			// x1 has CPU for both workloads but a single Pod slot, and both are
			// nominated onto it. Once a1 takes the slot, b1 is recomputed onto y1.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("3"),
						corev1.ResourceMemory: resource.MustParse("5Gi"),
						corev1.ResourcePods:   resource.MustParse("1"),
					}).
					Ready().
					Obj(),
				defaultNodeY1,
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
				"default/b1": *utiltestingapi.MakeAdmission("tas-cq-b").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"a workload's two PodSets no longer fit together on their node after another workload is admitted there; TASRecomputeAssignmentWithinSchedulingCycle enabled": {
			// a1 and both PodSets of b1 are nominated onto x1, which fits either
			// workload but not both, so b1 is recomputed and its second PodSet
			// goes to y1.
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("5Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("y1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "y1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("3Gi"),
						corev1.ResourcePods:   resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj(), *utiltestingapi.MakePodSet("two", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj(), *utiltestingapi.MakePodSet("two", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj(), utiltestingapi.MakePodSetAssignment("two").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
				"default/b1": *utiltestingapi.MakeAdmission("tas-cq-b").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj(), utiltestingapi.MakePodSetAssignment("two").
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"preempting workload with targets reserves capacity so that lower priority workload cannot use it; TASRecomputeAssignmentWithinSchedulingCycle enabled": {
			// With recomputation enabled, the preempting workload recomputes its assignment to ensure
			// it correctly reserves capacity, preventing lower priority workloads from using it.
			nodes:           []corev1.Node{defaultNodeY1},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-cq-a").
				Cohort("tas-cohort-main").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
					Resource(corev1.ResourceCPU, "8", "0").
					Resource(corev1.ResourceMemory, "4Gi", "0").Obj()).
				Obj(), defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "default").
					UID("wl-a2").
					JobUID("job-a2").
					Queue("tas-lq-a").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-a2, JobUID: job-a2) due to prioritization in the ClusterQueue; preemptor path: /tas-cohort-main/tas-cq-a; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-a2, JobUID: job-a2) due to prioritization in the ClusterQueue; preemptor path: /tas-cohort-main/tas-cq-a; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "default").
					UID("wl-a2").
					JobUID("job-a2").
					Queue("tas-lq-a").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 3 out of 4 pod(s). Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 3 pod(s). Total nodes: 1; excluded: resource "cpu": 1`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-a": {"default/a2"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a2", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a2", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "a1-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).Obj(),
			},
		},
		"preempting workload without targets reserves capacity so that lower priority workload cannot use it; TASRecomputeAssignmentWithinSchedulingCycle enabled": {
			// Similar to the 'with targets' case, but without explicit preemption targets. Recomputation
			// ensures correct capacity reservation.
			nodes:           []corev1.Node{defaultNodeY1},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-cq-a").
				Cohort("tas-cohort-main").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
					Resource(corev1.ResourceCPU, "8", "0").
					Resource(corev1.ResourceMemory, "4Gi", "0").Obj()).
				Obj(), defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "default").
					Queue("tas-lq-a").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "default").
					Queue("tas-lq-a").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 3 out of 4 pod(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" doesn't allow to fit any of 3 pod(s). Total nodes: 1; excluded: resource "cpu": 1`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
			},
			wantLeft: nil,
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-a": {"default/a2"},
				"tas-cq-b": {"default/b1"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a2", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).Obj(),
			},
		},
		"workload with preemption target recomputes stale TAS assignment in cohort; TASRecomputeAssignmentWithinSchedulingCycle enabled": {
			// b1's nominated node (node-2) is taken by a1. With recomputation enabled, b1 recomputes
			// its assignment to node-3, allowing it to proceed and trigger preemption of b-low-admitted
			// on node-1 for quota.
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-3").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-cq-a").
					Cohort("tas-cohort-main").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-cq-b").
					Cohort("tas-cohort-main").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "2", "0").
						Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-low-admitted", "default").
					UID("wl-b-low").
					JobUID("job-b-low").
					Queue("tas-lq-b").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a1", "default").
					UID("wl-a1").
					JobUID("job-a1").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Creation(now).
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					UID("wl-a1").
					JobUID("job-a1").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("tas-cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Count(1).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-2"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b-low-admitted", "default").
					UID("wl-b-low").
					JobUID("job-b-low").
					Queue("tas-lq-b").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to prioritization in the ClusterQueue; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to prioritization in the ClusterQueue; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Creation(now).
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 1 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-2"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b-low-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b-low-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
		"workload with preemption target recomputes stale TAS assignment in cohort; TASRecomputeAssignmentWithinSchedulingCycle disabled": {
			// b1's nominated node (node-2) is taken by a1. With recomputation disabled, b1 cannot
			// recompute to node-3, failing immediately without triggering preemption for quota.
			featureGates: map[featuregate.Feature]bool{
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
			},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("1"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-3").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-3").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-cq-a").
					Cohort("tas-cohort-main").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-cq-b").
					Cohort("tas-cohort-main").
					Preemption(kueue.ClusterQueuePreemption{
						WithinClusterQueue: kueue.PreemptionPolicyLowerPriority,
					}).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "2", "0").
						Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("b-low-admitted", "default").
					UID("wl-b-low").
					JobUID("job-b-low").
					Queue("tas-lq-b").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a1", "default").
					UID("wl-a1").
					JobUID("job-a1").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Creation(now).
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					UID("wl-a1").
					JobUID("job-a1").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(utiltestingapi.MakeAdmission("tas-cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Count(1).
							Assignment(corev1.ResourceCPU, "tas-default", "2").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-2"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b-low-admitted", "default").
					UID("wl-b-low").
					JobUID("job-b-low").
					Queue("tas-lq-b").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Creation(now).
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-2"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
		"two flavors in cohort; re-evaluation is sticky and does not switch to second flavor; TASRecomputeAssignmentWithinSchedulingCycle disabled": {
			// With recomputation disabled, b1 cannot recompute when node-1 is full,
			// and remains pending on its nominated flavor (tas-flavor-1).
			featureGates: map[featuregate.Feature]bool{
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
			},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1").
					Label("tas-node", "true").
					Label("tas-flavor", "f1").
					Label(corev1.LabelHostname, "node-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2").
					Label("tas-node", "true").
					Label("tas-flavor", "f2").
					Label(corev1.LabelHostname, "node-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies: []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("tas-flavor-1").
					NodeLabel("tas-flavor", "f1").
					TopologyName("tas-single-level").
					Obj(),
				*utiltestingapi.MakeResourceFlavor("tas-flavor-2").
					NodeLabel("tas-flavor", "f2").
					TopologyName("tas-single-level").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-cq-a").
					Cohort("tas-cohort-main").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor-1").
						Resource(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-cq-b").
					Cohort("tas-cohort-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-flavor-1").Resource(corev1.ResourceCPU, "8").Obj(),
						*utiltestingapi.MakeFlavorQuotas("tas-flavor-2").Resource(corev1.ResourceCPU, "8").Obj(),
					).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Creation(now).
					Priority(5).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-flavor-1", "8").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Creation(now).
					Priority(5).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("8"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-flavor-1", "8").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
		"two workloads in cohort nominated to the same node; enough capacity to admit both; TASRecomputeAssignmentWithinSchedulingCycle disabled": {
			// Both workloads nominate the same node. With recomputation disabled, the second workload (b1)
			// cannot recompute when the node is taken, and remains pending.
			featureGates: map[featuregate.Feature]bool{
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
			},
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-cq-a").
					Cohort("tas-cohort-main").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-cq-b").
					Cohort("tas-cohort-main").
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
						Resource(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Creation(now).
					Priority(5).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Queue("tas-lq-a").
					Creation(now.Add(-time.Minute)).
					Priority(10).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "8").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Creation(now).
					Priority(5).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "8").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("8"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "8").
						Count(1).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
		"workload with two PodSets exceeds node pods capacity": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("x1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "x1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("2"),
						corev1.ResourcePods: resource.MustParse("1"),
					}).
					Ready().
					Obj(),
			},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-lq-a").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("two", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("foo", "default").
					Queue("tas-lq-a").
					PodSets(
						*utiltestingapi.MakePodSet("one", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
						*utiltestingapi.MakePodSet("two", 1).
							RequiredTopologyRequest(corev1.LabelHostname).
							Request(corev1.ResourceCPU, "1").
							Obj(),
					).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
						Message:            `couldn't assign flavors to pod set two: topology "tas-single-level" doesn't allow to fit any of 1 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 1; excluded: resource "pods": 1`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}, kueue.PodSetRequest{
						Name: "two",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-a": {"default/foo"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "foo", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
		"workload which requires borrowing gets scheduled": {
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 6).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 6).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(6).
								Assignment(corev1.ResourceCPU, "tas-default", "6").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 5).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "6").
						Count(6).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 5).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).
					Message("Quota reserved in ClusterQueue tas-cq-a, wait time since queued was 9223372037s; Flavors considered: one: tas-default(Fit;borrow=1)").Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-cq-a, wait time since reservation was 0s").Obj(),
			},
		},
		"reclaim within cohort; single borrowing workload gets preempted": {
			// This is a baseline scenario for reclamation within cohort where
			// a single borrowing workload gets preempted.
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								Count(5).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 5).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								Count(5).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 5).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 1 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "a1-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
			},
		},
		"reclaim within cohort; single workload is preempted out three candidates": {
			// In this scenario the CQA is borrowing and has three candidates.
			// The test demonstrates the heuristic to select only a subset of
			// workloads that need to be preempted.
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								Count(5).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 5).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a3-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								Count(5).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 5).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a3-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 3 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
		},
		"reclaim within cohort; preempting with partial admission": {
			// The new workload requires 4 units of CPU and memory on a single
			// node. There is no such node, so it gets schedule after partial
			// admission to 3 units of CPU and memory. It preempts one workload
			// to fit.
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(3).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								Count(5).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 5).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								Count(3).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 3).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						SetMinimumCount(3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(3).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								Count(5).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 5).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								Count(3).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 3).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						SetMinimumCount(3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Request(corev1.ResourceMemory, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for cpu in flavor tas-default, 2 more needed. Pending the preemption of 1 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("4"),
							corev1.ResourceMemory: resource.MustParse("4"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a2-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a2-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
		},
		"reclaim within cohort; capacity reserved by preempting workload does not allow to schedule last workload; TASRecomputeAssignmentWithinSchedulingCycle disabled": {
			// With recomputation disabled, c1 cannot recompute its assignment when its nominated node
			// is taken, failing immediately with a generic 'no longer fits' status.
			featureGates: map[featuregate.Feature]bool{
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
			},
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB, defaultClusterQueueC},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								Count(5).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 3).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a3-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("c1", "default").
					Queue("tas-lq-c").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								Count(5).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 3).Obj()).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a3-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclamation",
						Message:            "Preempted to accommodate a workload (UID: wl-b1, JobUID: job-b1) due to reclamation within the cohort; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					UID("wl-b1").
					JobUID("job-b1").
					Queue("tas-lq-b").
					Priority(3).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 1 out of 3 pod(s); all pods must fit in a single "kubernetes.io/hostname" topology domain. Total nodes: 2; excluded: resource "cpu": 1. Pending the preemption of 2 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("c1", "default").
					Queue("tas-lq-c").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
				"tas-cq-c": {"default/c1"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a2-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a3-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "c1", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "a2-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a3-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
			},
		},
		"two small workloads considered; both get scheduled on different nodes": {
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceMemory, "5").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceMemory, "5").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceMemory, "tas-default", "5").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "5").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
				"default/b1": *utiltestingapi.MakeAdmission("tas-cq-b").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceMemory, "tas-default", "5").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "b1", "QuotaReserved", corev1.EventTypeNormal).
					Message("Quota reserved in ClusterQueue tas-cq-b, wait time since queued was 9223372037s").Obj(),
				utiltesting.MakeEventRecord("default", "b1", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-cq-b, wait time since reservation was 0s").Obj(),
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).
					Message("Quota reserved in ClusterQueue tas-cq-a, wait time since queued was 9223372037s; Flavors considered: one: tas-default(Fit;borrow=1)").Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-cq-a, wait time since reservation was 0s").Obj(),
			},
		},
		"two small workloads considered; both get scheduled on the same node": {
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(2).
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
				"default/b1": *utiltestingapi.MakeAdmission("tas-cq-b").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						Count(2).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 2).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "b1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"two small workloads considered; there is only space for one of them on the initial node; TASRecomputeAssignmentWithinSchedulingCycle disabled": {
			// Only space for one workload on the initial node. With recomputation disabled, the second
			// workload (b1) cannot recompute and remains pending.
			featureGates: map[featuregate.Feature]bool{
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
			},
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "1").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
			},
		},
		"two workloads considered; there is enough space only for the first": {
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(5).
								Assignment(corev1.ResourceCPU, "tas-default", "5").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 5).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 5).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("5"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "5").
						Count(5).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 5).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).
					Message("Workload no longer fits after processing another workload").Obj(),
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).
					Message("Quota reserved in ClusterQueue tas-cq-a, wait time since queued was 9223372037s; Flavors considered: one: tas-default(Fit;borrow=1)").Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).
					Message("Admitted by ClusterQueue tas-cq-a, wait time since reservation was 0s").Obj(),
			},
		},
		"two workloads considered; both overlapping in the initial flavor assignment; TASRecomputeAssignmentWithinSchedulingCycle disabled": {
			// Workloads overlap in initial flavor assignment. With recomputation disabled, they cannot
			// resolve topology conflicts, and the second one remains pending.
			featureGates: map[featuregate.Feature]bool{
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
			},
			nodes:           defaultTwoNodes,
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues:   []kueue.ClusterQueue{defaultClusterQueueA, defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1", "default").
					Priority(2).
					Queue("tas-lq-a").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(1).
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Priority(1).
					Queue("tas-lq-b").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "2").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					}).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/a1": *utiltestingapi.MakeAdmission("tas-cq-a").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "2").
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"preempting workload with targets reserves capacity so that lower priority workload cannot use it; TASRecomputeAssignmentWithinSchedulingCycle disabled": {
			// With recomputation disabled, the preempting workload cannot recompute its assignment,
			// failing to reserve capacity correctly.
			featureGates: map[featuregate.Feature]bool{
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
			},
			nodes:           []corev1.Node{defaultNodeY1},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-cq-a").
				Cohort("tas-cohort-main").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
					Resource(corev1.ResourceCPU, "8", "0").
					Resource(corev1.ResourceMemory, "4Gi", "0").Obj()).
				Obj(), defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "default").
					UID("wl-a2").
					JobUID("job-a2").
					Queue("tas-lq-a").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(1).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-a2, JobUID: job-a2) due to prioritization in the ClusterQueue; preemptor path: /tas-cohort-main/tas-cq-a; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InClusterQueue",
						Message:            "Preempted to accommodate a workload (UID: wl-a2, JobUID: job-a2) due to prioritization in the ClusterQueue; preemptor path: /tas-cohort-main/tas-cq-a; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "default").
					UID("wl-a2").
					JobUID("job-a2").
					Queue("tas-lq-a").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 3 out of 4 pod(s). Pending the preemption of 1 workload(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-a": {"default/a2"},
				"tas-cq-b": {"default/b1"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a1-admitted", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a2", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a2", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "a1-admitted", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"preempting workload without targets reserves capacity so that lower priority workload cannot use it; TASRecomputeAssignmentWithinSchedulingCycle disabled": {
			// Without recomputation, the preempting workload fails to reserve capacity correctly
			// when no explicit targets are set.
			featureGates: map[featuregate.Feature]bool{
				features.TASRecomputeAssignmentWithinSchedulingCycle: false,
			},
			nodes:           []corev1.Node{defaultNodeY1},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-cq-a").
				Cohort("tas-cohort-main").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyLowerPriority,
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
					Resource(corev1.ResourceCPU, "8", "0").
					Resource(corev1.ResourceMemory, "4Gi", "0").Obj()).
				Obj(), defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "default").
					Queue("tas-lq-a").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "default").
					Queue("tas-lq-a").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 3 out of 4 pod(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForQuota,
						Message:            "Workload no longer fits after processing another workload",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("3"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/b1"},
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-a": {"default/a2"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "a2", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord("default", "b1", kueue.WorkloadQuotaReservedReasonWaitingForQuota, corev1.EventTypeWarning).Obj(),
			},
		},
		"preempting workload without targets doesn't reserve capacity when it can always reclaim": {
			nodes:           []corev1.Node{defaultNodeY1},
			topologies:      []kueue.Topology{defaultSingleLevelTopology},
			resourceFlavors: []kueue.ResourceFlavor{defaultTASFlavor},
			clusterQueues: []kueue.ClusterQueue{*utiltestingapi.MakeClusterQueue("tas-cq-a").
				Cohort("tas-cohort-main").
				Preemption(kueue.ClusterQueuePreemption{
					WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
					ReclaimWithinCohort: kueue.PreemptionPolicyAny,
				}).
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
					Resource(corev1.ResourceCPU, "8", "0").
					Resource(corev1.ResourceMemory, "4Gi", "0").Obj()).
				Obj(), defaultClusterQueueB},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "default").
					Queue("tas-lq-a").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("a1-admitted", "default").
					Queue("tas-lq-a").
					Priority(2).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission("tas-cq-a").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, "tas-default", "2").
								Count(2).
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 2).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("a2", "default").
					Queue("tas-lq-a").
					Priority(2).
					PodSets(*utiltestingapi.MakePodSet("one", 4).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed,
						Message:            `couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 3 out of 4 pod(s)`,
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					}).
					Obj(),
				*utiltestingapi.MakeWorkload("b1", "default").
					Queue("tas-lq-b").
					Priority(1).
					PodSets(*utiltestingapi.MakePodSet("one", 3).
						PreferredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionTrue,
						Reason:             "QuotaReserved",
						Message:            "Quota reserved in ClusterQueue tas-cq-b",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionTrue,
						Reason:             "Admitted",
						Message:            "The workload is admitted",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Admission(
						utiltestingapi.MakeAdmission("tas-cq-b").
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Count(3).
								Assignment(corev1.ResourceCPU, "tas-default", "3").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 3).Obj()).
									Obj()).
								Obj()).
							Obj(),
					).
					Obj(),
			},
			wantInadmissibleLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-a": {"default/a2"},
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "b1", "QuotaReserved", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "b1", "Admitted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "a2", kueue.WorkloadQuotaReservedReasonTopologyPlacementFailed, "Warning").
					Message(`couldn't assign flavors to pod set one: topology "tas-single-level" allows to fit only 3 out of 4 pod(s)`).
					Obj(),
			},
			wantNewAssignments: map[workload.Reference]kueue.Admission{
				"default/b1": *utiltestingapi.MakeAdmission("tas-cq-b").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "3").
						Count(3).
						TopologyAssignment(utiltestingapi.MakeTopologyAssignment(utiltas.Levels(&defaultSingleLevelTopology)).
							Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"y1"}, 3).Obj()).
							Obj()).
						Obj()).
					Obj(),
			},
		},
		"preempt in multiple flavors out of which one requires update Fit -> Preempt due to fragmentation": {
			nodes: []corev1.Node{
				*testingnode.MakeNode("node-1").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-1").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
				*testingnode.MakeNode("node-2").
					Label("tas-node", "true").
					Label(corev1.LabelHostname, "node-2").
					StatusAllocatable(corev1.ResourceList{
						corev1.ResourceCPU:  resource.MustParse("8"),
						"example.com/gpu":   resource.MustParse("8"),
						corev1.ResourcePods: resource.MustParse("10"),
					}).
					Ready().
					Obj(),
			},
			cohorts: []kueue.Cohort{
				*utiltestingapi.MakeCohort("tas-cohort-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							Resource(corev1.ResourceCPU, "16").
							Resource("example.com/gpu", "16").
							Obj(),
					).
					Obj(),
			},
			topologies: []kueue.Topology{
				*utiltestingapi.MakeTopology("tas-topology").Levels(corev1.LabelHostname).Obj(),
			},
			resourceFlavors: []kueue.ResourceFlavor{
				*utiltestingapi.MakeResourceFlavor("tas-default").
					NodeLabel("tas-node", "true").
					TopologyName("tas-topology").
					Obj(),
			},
			clusterQueues: []kueue.ClusterQueue{
				*utiltestingapi.MakeClusterQueue("tas-cq-a").
					Cohort("tas-cohort-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("16").Append().
							ResourceQuotaWrapper("example.com/gpu").NominalQuota("0").BorrowingLimit("16").Append().
							Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					Obj(),
				*utiltestingapi.MakeClusterQueue("tas-cq-b").
					Cohort("tas-cohort-main").
					ResourceGroup(
						*utiltestingapi.MakeFlavorQuotas("tas-default").
							ResourceQuotaWrapper(corev1.ResourceCPU).NominalQuota("0").BorrowingLimit("16").Append().
							ResourceQuotaWrapper("example.com/gpu").NominalQuota("0").BorrowingLimit("16").Append().
							Obj(),
					).
					Preemption(kueue.ClusterQueuePreemption{
						ReclaimWithinCohort: kueue.PreemptionPolicyAny,
						WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
						BorrowWithinCohort: &kueue.BorrowWithinCohort{
							Policy: kueue.BorrowWithinCohortPolicyLowerPriority,
						},
					}).
					Obj(),
			},
			workloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-cpu", "default").
					UID("wl-low-cpu").JobUID("job-low-cpu").
					Queue("tas-lq-a").Priority(-1000).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "10").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-2"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("low-gpu", "default").
					UID("wl-low-gpu").JobUID("job-low-gpu").
					Queue("tas-lq-a").Priority(-1000).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "20m").
							Assignment("example.com/gpu", "tas-default", "16").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-2"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "10m").
						Request("example.com/gpu", "8").
						Obj()).
					Obj(),
				*utiltestingapi.MakeWorkload("standard", "default").
					UID("wl-standard").JobUID("job-standard").
					Queue("tas-lq-b").Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Request("example.com/gpu", "8").
						Obj()).
					Obj(),
			},
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("low-cpu", "default").
					UID("wl-low-cpu").JobUID("job-low-cpu").
					Queue("tas-lq-a").Priority(-1000).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "10").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-2"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-standard, JobUID: job-standard) due to reclamation within the cohort while borrowing; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclaimWhileBorrowing",
						Message:            "Preempted to accommodate a workload (UID: wl-standard, JobUID: job-standard) due to reclamation within the cohort while borrowing; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("low-gpu", "default").
					UID("wl-low-gpu").JobUID("job-low-gpu").
					Queue("tas-lq-a").Priority(-1000).
					ReserveQuotaAt(utiltestingapi.MakeAdmission("tas-cq-a").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "20m").
							Assignment("example.com/gpu", "tas-default", "16").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-1"}, 1).Obj()).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"node-2"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(), now).
					AdmittedAt(true, now).
					PodSets(*utiltestingapi.MakePodSet("one", 2).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "10m").
						Request("example.com/gpu", "8").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "Preempted",
						Message:            "Preempted to accommodate a workload (UID: wl-standard, JobUID: job-standard) due to reclamation within the cohort while borrowing; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadPreempted,
						Status:             metav1.ConditionTrue,
						Reason:             "InCohortReclaimWhileBorrowing",
						Message:            "Preempted to accommodate a workload (UID: wl-standard, JobUID: job-standard) due to reclamation within the cohort while borrowing; preemptor path: /tas-cohort-main/tas-cq-b; preemptee path: /tas-cohort-main/tas-cq-a",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{Reason: "Preempted", Count: 1}).
					Obj(),
				*utiltestingapi.MakeWorkload("standard", "default").
					UID("wl-standard").JobUID("job-standard").
					Queue("tas-lq-b").Priority(0).
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						RequiredTopologyRequest(corev1.LabelHostname).
						Request(corev1.ResourceCPU, "5").
						Request("example.com/gpu", "8").
						Obj()).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadQuotaReserved,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads,
						Message:            "couldn't assign flavors to pod set one: insufficient unused quota for example.com/gpu in flavor tas-default, 8 more needed. Pending the preemption of 2 workload(s)",
						LastTransitionTime: metav1.NewTime(now),
					}).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadAdmitted,
						Status:             metav1.ConditionFalse,
						Reason:             kueue.WorkloadAdmittedReasonNoReservation,
						Message:            "The workload has no reservation",
						LastTransitionTime: metav1.NewTime(now),
					}).
					ResourceRequests(kueue.PodSetRequest{
						Name: "one",
						Resources: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("5"),
							"example.com/gpu":  resource.MustParse("8"),
						},
					}).
					Obj(),
			},
			wantLeft: map[kueue.ClusterQueueReference][]workload.Reference{
				"tas-cq-b": {"default/standard"},
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "low-cpu", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "low-cpu", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "low-gpu", "EvictedDueToPreempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "low-gpu", "Preempted", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "standard", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "standard", "PreemptedWorkload", corev1.EventTypeNormal).Obj(),
				utiltesting.MakeEventRecord("default", "standard", kueue.WorkloadQuotaReservedReasonWaitingForPreemptedWorkloads, corev1.EventTypeWarning).Obj(),
			},
			eventCmpOpts: cmp.Options{eventIgnoreMessage},
		},
	}
	runTASScheduleTestCases(t, tasScheduleTestConfig{
		queues: queues,
		now:    now,
	}, cases)
}

func TestPatchWorkloadAdmissionTASNodeReplacement(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	const cqName = "cq"
	topologyAssignment := func(nodes ...string) *kueue.TopologyAssignment {
		assignment := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname})
		for _, node := range nodes {
			assignment.Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{node}, 1).Obj())
		}
		return assignment.Obj()
	}
	admissionFor := func(nodes ...string) *kueue.Admission {
		return utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cqName)).
			PodSets(utiltestingapi.MakePodSetAssignment("one").
				Assignment(corev1.ResourceCPU, "rf", "1").
				TopologyAssignment(topologyAssignment(nodes...)).
				Obj()).
			Obj()
	}
	cases := map[string]struct {
		oldNodes []string
		newNodes []string
		want     int
	}{
		"leaves the unhealthy node": {
			oldNodes: []string{"x0"},
			newNodes: []string{"x1"},
			want:     1,
		},
		"new assignment still uses the unhealthy node": {
			oldNodes: []string{"x0"},
			newNodes: []string{"x0"},
		},
		"unhealthy node was not in the previous assignment": {
			oldNodes: []string{"x1"},
			newNodes: []string{"x2"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			metrics.TASNodeReplacementsTotal.Reset()
			ctx, log := utiltesting.ContextWithLog(t)
			wl := utiltestingapi.MakeWorkload("wl", "default").
				UnhealthyNodes("x0").
				PodSets(*utiltestingapi.MakePodSet("one", 1).Request(corev1.ResourceCPU, "1").Obj()).
				ReserveQuotaAt(admissionFor(tc.oldNodes...), now).
				AdmittedAt(true, now).
				Obj()
			cl := utiltesting.NewClientBuilder().
				WithObjects(wl.DeepCopy()).
				WithStatusSubresource(&kueue.Workload{}).
				Build()
			s := &Scheduler{
				client:   cl,
				clock:    testingclock.NewFakeClock(now),
				recorder: &utiltesting.EventRecorder{},
			}
			if err := s.patchWorkloadAdmission(ctx, log, wl, &schdcache.ClusterQueueSnapshot{}, admissionFor(tc.newNodes...)); err != nil {
				t.Fatalf("patchWorkloadAdmission: %v", err)
			}
			if tc.want == 0 {
				count := promtestutil.CollectAndCount(metrics.TASNodeReplacementsTotal)
				if count != 0 {
					t.Errorf("tas_node_replacements_total series = %d, want 0", count)
				}
				return
			}
			val, err := testutil.GetCounterMetricValue(metrics.TASNodeReplacementsTotal.WithLabelValues(cqName, string(metrics.TASNodeReplacementResultReplaced), roletracker.RoleStandalone))
			if err != nil {
				t.Fatalf("tas_node_replacements_total: %v", err)
			}
			if int(val) != tc.want {
				t.Errorf("tas_node_replacements_total replaced = %d, want %d", int(val), tc.want)
			}
		})
	}
}

func TestScheduleForTASWhenWorkloadModifiedConcurrently(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	const (
		tasBlockLabel = "cloud.com/topology-block"
		tasRackLabel  = "cloud.provider.com/rack"
	)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	topology := utiltestingapi.MakeTopology("topology").
		Levels(tasBlockLabel, tasRackLabel, corev1.LabelHostname).
		Obj()
	rf := utiltestingapi.MakeResourceFlavor("rf").
		NodeLabel("tas-node", "true").
		TopologyName(topology.Name).
		Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas(rf.Name).
				Resource(corev1.ResourceCPU, "1").
				Obj(),
		).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", ns.Name).ClusterQueue(cq.Name).Obj()
	clearedAdmission := utiltestingapi.MakeWorkload("wl", ns.Name).
		ResourceVersion("2").
		UnhealthyNodes("x0").
		Queue("tas-main").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			PreferredTopologyRequest(tasRackLabel).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1000m").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(),
			now,
		).
		AdmittedAt(true, now).
		Obj()
	clearedAdmission.Status.Admission = nil
	testCases := map[string]struct {
		workload          *kueue.Workload
		clearAdmission    bool
		wantWorkloads     []kueue.Workload
		wantEvents        []utiltesting.EventRecord
		wantNoReplacement int
	}{
		"use patch in evictWorkloadAfterFailedTASReplacement": {
			workload: utiltestingapi.MakeWorkload("wl", ns.Name).
				ResourceVersion("1").
				UnhealthyNodes("x0").
				Queue("tas-main").
				PodSets(*utiltestingapi.MakePodSet("one", 1).
					PreferredTopologyRequest(tasRackLabel).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(),
					now,
				).
				AdmittedAt(true, now).
				Obj(),
			wantWorkloads: []kueue.Workload{
				*utiltestingapi.MakeWorkload("wl", ns.Name).
					ResourceVersion("3").
					Queue("tas-main").
					PodSets(*utiltestingapi.MakePodSet("one", 1).
						PreferredTopologyRequest(tasRackLabel).
						Request(corev1.ResourceCPU, "1").
						Obj()).
					ReserveQuotaAt(
						utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
							PodSets(utiltestingapi.MakePodSetAssignment("one").
								Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1000m").
								TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
									Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
									Obj()).
								Obj()).
							Obj(),
						now,
					).
					AdmittedAt(true, now).
					Condition(metav1.Condition{
						Type:               kueue.WorkloadEvicted,
						Status:             metav1.ConditionTrue,
						Reason:             "NodeFailures",
						Message:            "Workload was evicted as there was no replacement for unhealthy node(s): x0",
						LastTransitionTime: metav1.NewTime(now),
					}).
					SchedulingStatsEviction(kueue.WorkloadSchedulingStatsEviction{
						Reason: "NodeFailures",
						Count:  1,
					}).
					Obj(),
			},
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord("default", "wl", "EvictedDueToNodeFailures", corev1.EventTypeNormal).
					Message("Workload was evicted as there was no replacement for unhealthy node(s): x0").
					Obj(),
			},
			wantNoReplacement: 1,
		},
		"reservation is already gone when fail-fast eviction retries": {
			clearAdmission: true,
			workload: utiltestingapi.MakeWorkload("wl", ns.Name).
				ResourceVersion("1").
				UnhealthyNodes("x0").
				Queue("tas-main").
				PodSets(*utiltestingapi.MakePodSet("one", 1).
					PreferredTopologyRequest(tasRackLabel).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, kueue.ResourceFlavorReference(rf.Name), "1000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x0"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(),
					now,
				).
				AdmittedAt(true, now).
				Obj(),
			wantWorkloads:     []kueue.Workload{*clearedAdmission},
			wantNoReplacement: 0,
		},
	}
	for name, tc := range testCases {
		for _, useMergePatch := range []bool{false, true} {
			if tc.clearAdmission && !useMergePatch {
				// Only the merge-patch retry observes the cleared admission.
				continue
			}
			t.Run(fmt.Sprintf("%s when the WorkloadRequestUseMergePatch feature is %t", name, useMergePatch), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
				metrics.TASNodeReplacementsTotal.Reset()
				ctx, log := utiltesting.ContextWithLog(t)
				var patched bool
				clientBuilder := utiltesting.NewClientBuilder().
					WithObjects(ns.DeepCopy(), topology.DeepCopy(), rf.DeepCopy(), cq.DeepCopy(), lq.DeepCopy(), tc.workload.DeepCopy()).
					WithStatusSubresource(&kueue.Workload{}).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" && !patched {
								patched = true
								// Simulate concurrent modification by another controller
								wlCopy := tc.workload.DeepCopy()
								if wlCopy.Labels == nil {
									wlCopy.Labels = make(map[string]string, 1)
								}
								wlCopy.Labels["test.kueue.x-k8s.io/timestamp"] = time.Now().String()
								if tc.clearAdmission {
									// Status is a subresource, so only a status update drops the reservation
									// that the eviction retry will read.
									wlCopy.Status.Admission = nil
									if err := c.Status().Update(ctx, wlCopy); err != nil {
										return err
									}
									return apierrors.NewConflict(kueue.Resource("workloads"), wlCopy.Name, errors.New("the object has been modified"))
								}
								if err := c.Update(ctx, wlCopy); err != nil {
									return err
								}
							}
							return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
						},
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							if subResourceName == "status" && !patched {
								patched = true
								// Simulate concurrent modification by another controller
								wlCopy := tc.workload.DeepCopy()
								if wlCopy.Labels == nil {
									wlCopy.Labels = make(map[string]string, 1)
								}
								wlCopy.Labels["test.kueue.x-k8s.io/timestamp"] = time.Now().String()
								if tc.clearAdmission {
									wlCopy.Status.Admission = nil
								}
								if err := c.Update(ctx, wlCopy); err != nil {
									return err
								}
							}
							return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
						},
					})

				_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
				cl := clientBuilder.Build()
				recorder := &utiltesting.EventRecorder{}
				fakeClock := testingclock.NewFakeClock(now)
				cqCache := schdcache.New(cl)
				qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
				cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
				cqCache.AddOrUpdateTopology(log, topology.DeepCopy())
				if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
					t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
				}
				if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
					t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
				}
				if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
					t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
				}
				if qManager.QueueSecondPassIfNeeded(ctx, tc.workload, 0) {
					fakeClock.Step(time.Second)
				}
				scheduler := New(qManager, cqCache, cl, recorder, WithClock(t, fakeClock), WithPreemptionExpectations(preemptexpectations.New()))
				wg := sync.WaitGroup{}
				scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
					func() { wg.Add(1) },
					func() { wg.Done() },
				))

				ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
				go qManager.CleanUpOnContext(ctx)
				defer cancel()

				scheduler.schedule(ctx)
				wg.Wait()

				gotWorkloads := &kueue.WorkloadList{}
				err := cl.List(ctx, gotWorkloads)
				if err != nil {
					t.Fatalf("Unexpected list workloads error: %v", err)
				}

				opts := cmp.Options{
					cmpopts.EquateEmpty(),
					cmpopts.IgnoreFields(metav1.ObjectMeta{}, "Labels"),
					cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
					cmpopts.SortSlices(func(a, b metav1.Condition) bool { return a.Type < b.Type }),
				}

				// The fake client with patch.Apply cannot reset the UnhealthyNodes field (patch.Merge can).
				// However, other important Status fields (e.g. Conditions) still reflect the change,
				// so we deliberately ignore the UnhealthyNodes field here.
				if !features.Enabled(features.WorkloadRequestUseMergePatch) {
					opts = append(opts, cmpopts.IgnoreFields(kueue.WorkloadStatus{}, "UnhealthyNodes"))
				}

				if diff := cmp.Diff(tc.wantWorkloads, gotWorkloads.Items, opts); diff != "" {
					t.Errorf("Unexpected scheduled workloads (-want,+got):\n%s", diff)
				}

				if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents,
					cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message"),
				); diff != "" {
					t.Errorf("Unexpected events (-want/+got):\n%s", diff)
				}
				if tc.wantNoReplacement == 0 {
					count := promtestutil.CollectAndCount(metrics.TASNodeReplacementsTotal)
					if count != 0 {
						t.Errorf("tas_node_replacements_total series = %d, want 0", count)
					}
				} else {
					val, err := testutil.GetCounterMetricValue(
						metrics.TASNodeReplacementsTotal.WithLabelValues(cq.Name, string(metrics.TASNodeReplacementResultNoReplacement), roletracker.RoleStandalone),
					)
					if err != nil {
						t.Fatalf("tas_node_replacements_total: %v", err)
					}
					if int(val) != tc.wantNoReplacement {
						t.Errorf("tas_node_replacements_total no_replacement = %d, want %d", int(val), tc.wantNoReplacement)
					}
				}
			})
		}
	}
}

// TestSecondPassSkipsWaitForPodsReadyBlock exercises the waitForPodsReady admission
// block against workloads taking a second pass. Such a workload already holds a quota
// reservation and, with pods-ready tracking enabled, is itself among the
// admitted-but-not-ready workloads the block waits on, so the block would trip on the
// very workload it is evaluating and unset that workload's own reservation.
//
// The block leaves no lasting trace of its own: it unsets the reservation and, once the
// wait ends, the admission patch re-establishes it. The workload assertions below
// therefore document the expected end state, while the assertion that actually fails
// without the exemption is the status patch count.
func TestSecondPassSkipsWaitForPodsReadyBlock(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	topology := utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	rf := utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName(topology.Name).
		Obj()
	provCheck := utiltestingapi.MakeAdmissionCheck("prov-check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Condition(metav1.Condition{
			Type:   kueue.AdmissionCheckActive,
			Status: metav1.ConditionTrue,
		}).
		Obj()
	cq := utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").Obj()).
		AdmissionChecks(kueue.AdmissionCheckReference(provCheck.Name)).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("tas-main", ns.Name).ClusterQueue(cq.Name).Obj()
	makeNode := func(name string) corev1.Node {
		return *testingnode.MakeNode(name).
			Label("tas-node", "true").
			Label(corev1.LabelHostname, name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj()
	}
	nodes := []corev1.Node{makeNode("x1"), makeNode("x2")}
	podSet := *utiltestingapi.MakePodSet("one", 1).
		RequiredTopologyRequest(corev1.LabelHostname).
		Request(corev1.ResourceCPU, "1").
		Obj()

	testCases := map[string]struct {
		workload *kueue.Workload
		// verify asserts the outcome specific to the second-pass flavor under test.
		// The shared assertions (reservation retained, exactly one status patch) are
		// applied to every case.
		verify func(t *testing.T, got *kueue.Workload)
	}{
		// A delayed topology assignment enters WorkloadsNotReady as soon as the first
		// pass reserves quota, because the workload's pods do not exist yet.
		"delayed topology assignment": {
			workload: utiltestingapi.MakeWorkload("wl", ns.Name).
				Queue("tas-main").
				PodSets(podSet).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("tas-main").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
							Obj()).
						Obj(),
					now,
				).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "prov-check",
					State: kueue.CheckStateReady,
				}).
				Obj(),
			verify: func(t *testing.T, got *kueue.Workload) {
				t.Helper()
				psa := got.Status.Admission.PodSetAssignments[0]
				if psa.TopologyAssignment == nil || psa.DelayedTopologyRequest == nil ||
					*psa.DelayedTopologyRequest != kueue.DelayedTopologyRequestStateReady {
					t.Errorf("expected the second pass to complete the delayed topology assignment, got assignment %v, delayed state %v",
						psa.TopologyAssignment, psa.DelayedTopologyRequest)
				}
			},
		},
		// A failed-node replacement is already Admitted, so unsetting its reservation
		// also clears its admission - an eviction that never goes through the eviction
		// path.
		"failed node replacement": {
			workload: utiltestingapi.MakeWorkload("wl", ns.Name).
				Queue("tas-main").
				UnhealthyNodes("x1").
				PodSets(podSet).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission("tas-main").
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
								Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
								Obj()).
							Obj()).
						Obj(),
					now,
				).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "prov-check",
					State: kueue.CheckStateReady,
				}).
				AdmittedAt(true, now).
				Obj(),
			verify: func(t *testing.T, got *kueue.Workload) {
				t.Helper()
				if !workload.IsAdmitted(got) {
					t.Error("the admission block cleared the admission of a running workload")
				}
				psa := got.Status.Admission.PodSetAssignments[0]
				if psa.TopologyAssignment == nil {
					t.Fatal("expected the replacement to keep a topology assignment")
				}
				for value := range utiltas.LowestLevelValues(psa.TopologyAssignment) {
					if value == "x1" {
						t.Errorf("expected the replacement to move off the unhealthy node, got %v", psa.TopologyAssignment.Slices)
					}
				}
			},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			var statusPatches int
			clientBuilder := utiltesting.NewClientBuilder().
				WithObjects(ns.DeepCopy(), topology.DeepCopy(), rf.DeepCopy(), cq.DeepCopy(), lq.DeepCopy(), tc.workload.DeepCopy()).
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" {
							statusPatches++
						}
						return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
					SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						if subResourceName == "status" {
							statusPatches++
						}
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
					},
				})
			_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
			cl := clientBuilder.Build()
			recorder := &utiltesting.EventRecorder{}
			fakeClock := testingclock.NewFakeClock(now)
			cqCache := schdcache.New(cl, schdcache.WithPodsReadyTracking(true))
			qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
			for _, node := range nodes {
				cqCache.TASCache().SyncNode(&node)
			}
			cqCache.AddOrUpdateAdmissionCheck(log, provCheck.DeepCopy())
			cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
			cqCache.AddOrUpdateTopology(log, topology.DeepCopy())
			if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
			}
			if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
			}
			if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
				t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
			}
			// Contributes the reserved usage and, with pods-ready tracking on, places
			// the workload in its ClusterQueue's WorkloadsNotReady set.
			storedWl := &kueue.Workload{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(tc.workload), storedWl); err != nil {
				t.Fatalf("Getting workload: %v", err)
			}
			cqCache.AddOrUpdateWorkload(t.Context(), log, storedWl)
			if !qManager.QueueSecondPassIfNeeded(ctx, tc.workload, 0) {
				t.Fatal("expected the workload to be queued for a second pass")
			}
			fakeClock.Step(time.Second)

			scheduler := New(qManager, cqCache, cl, recorder, WithClock(t, fakeClock), WithPreemptionExpectations(preemptexpectations.New()))
			wg := sync.WaitGroup{}
			scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
				func() { wg.Add(1) },
				func() { wg.Done() },
			))

			ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
			defer cancel()
			go cqCache.CleanUpOnContext(ctx)
			go qManager.CleanUpOnContext(ctx)

			scheduler.schedule(ctx)
			wg.Wait()

			var got kueue.Workload
			if err := cl.Get(ctx, client.ObjectKeyFromObject(tc.workload), &got); err != nil {
				t.Fatalf("Getting workload: %v", err)
			}
			if !workload.HasQuotaReservation(&got) {
				t.Fatal("the admission block stripped the second-pass workload's own quota reservation")
			}
			if got.Status.Admission == nil {
				t.Fatal("the admission block cleared the second-pass workload's admission")
			}
			tc.verify(t, &got)
			if statusPatches != 1 {
				t.Errorf("got %d workload status patches, want 1: an extra patch means the admission block stripped and re-established the workload's own reservation", statusPatches)
			}
		})
	}
}

// A second pass that fails while an update has already queued the next one must
// leave the Workload, and its reservation, with the second-pass queue.
// See https://github.com/kubernetes-sigs/kueue/issues/16330.
func TestFailedSecondPassKeepsReservationWhenAlreadyPrequeued(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	topology := utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	rf := utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName(topology.Name).
		Obj()
	provCheck := utiltestingapi.MakeAdmissionCheck("prov-check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Condition(metav1.Condition{
			Type:   kueue.AdmissionCheckActive,
			Status: metav1.ConditionTrue,
		}).
		Obj()
	cqWrapper := utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").Obj()).
		AdmissionChecks(kueue.AdmissionCheckReference(provCheck.Name))
	cq := cqWrapper.Clone().Obj()
	stoppedCQ := cqWrapper.Clone().StopPolicy(kueue.Hold).Obj()
	lq := utiltestingapi.MakeLocalQueue("tas-main", ns.Name).ClusterQueue(cq.Name).Obj()
	// No node is ready, so every second pass fails.
	node := testingnode.MakeNode("x1").
		Label("tas-node", "true").
		Label(corev1.LabelHostname, "x1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("1"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		NotReady().
		Obj()
	podSet := *utiltestingapi.MakePodSet("one", 1).
		RequiredTopologyRequest(corev1.LabelHostname).
		Request(corev1.ResourceCPU, "1").
		Obj()

	failedNodeWorkload := utiltestingapi.MakeWorkload("wl", ns.Name).
		Queue("tas-main").
		UnhealthyNodes("x1").
		PodSets(podSet).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "1000m").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(),
			now,
		).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		}).
		AdmittedAt(true, now).
		Obj()

	delayedWorkload := utiltestingapi.MakeWorkload("wl", ns.Name).
		Queue("tas-main").
		PodSets(podSet).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "1000m").
					DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
					Obj()).
				Obj(),
			now,
		).
		AdmissionCheck(kueue.AdmissionCheckState{
			Name:  "prov-check",
			State: kueue.CheckStateReady,
		}).
		Obj()

	newCase := func(wl *kueue.Workload, clusterQueue *kueue.ClusterQueue, failure string) tasScheduleTestCase {
		failed := utiltesting.MakeEventRecord(ns.Name, "wl", "SecondPassFailed", corev1.EventTypeWarning).Message(failure).Obj()
		return tasScheduleTestCase{
			nodes:                            []corev1.Node{*node},
			topologies:                       []kueue.Topology{*topology},
			resourceFlavors:                  []kueue.ResourceFlavor{*rf},
			clusterQueues:                    []kueue.ClusterQueue{*clusterQueue},
			admissionChecks:                  []kueue.AdmissionCheck{*provCheck},
			workloads:                        []kueue.Workload{*wl},
			prequeuedSecondPasses:            []workload.Reference{workload.Key(wl)},
			wantWorkloads:                    []kueue.Workload{*wl},
			wantWorkloadsAfterSecondSchedule: []kueue.Workload{*wl},
			wantEvents:                       []utiltesting.EventRecord{failed, failed},
		}
	}
	noDomains := "couldn't assign flavors to pod set one: no topology domains at level: kubernetes.io/hostname"
	failedNodeReplacement := newCase(failedNodeWorkload, cq, noDomains)
	// With fail-fast, a failed topology assignment evicts the Workload instead.
	failedNodeReplacement.featureGates = map[featuregate.Feature]bool{features.TASFailedNodeReplacementFailFast: false}

	runTASScheduleTestCases(t, tasScheduleTestConfig{
		queues: []kueue.LocalQueue{*lq},
		now:    now,
	}, map[string]tasScheduleTestCase{
		"delayed topology assignment": newCase(delayedWorkload, cq, noDomains),
		"failed node replacement":     failedNodeReplacement,
		// Reachable with default gates: fail-fast only applies to a nominated pass.
		"failed node replacement in a stopped ClusterQueue": newCase(failedNodeWorkload, stoppedCQ, "ClusterQueue tas-main is inactive"),
	})
}

func TestSecondPassAdmissionWriteFailureKeepsReservation(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	topology := utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	rf := utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName(topology.Name).
		Obj()
	cq := utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").Obj()).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("tas-main", ns.Name).ClusterQueue(cq.Name).Obj()
	makeNode := func(name string) corev1.Node {
		return *testingnode.MakeNode(name).
			Label("tas-node", "true").
			Label(corev1.LabelHostname, name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj()
	}
	nodes := []corev1.Node{makeNode("x1"), makeNode("x2")}
	wl := utiltestingapi.MakeWorkload("wl", ns.Name).
		Queue("tas-main").
		UnhealthyNodes("x1").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "1000m").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(),
			now,
		).
		AdmittedAt(true, now).
		Obj()

	type secondPassFixture struct {
		wl              *kueue.Workload
		cq              *kueue.ClusterQueue
		admissionChecks []*kueue.AdmissionCheck
		// verify checks the workload stored by the retried pass.
		verify func(t *testing.T, got *kueue.Workload, useMergePatch bool)
	}
	failedNodePass := secondPassFixture{
		wl: wl,
		cq: cq,
		verify: func(t *testing.T, got *kueue.Workload, useMergePatch bool) {
			t.Helper()
			gotNodes := sets.New[string]()
			if got.Status.Admission != nil {
				for value := range utiltas.LowestLevelValues(got.Status.Admission.PodSetAssignments[0].TopologyAssignment) {
					gotNodes.Insert(value)
				}
			}
			if diff := cmp.Diff(sets.New("x2"), gotNodes); diff != "" {
				t.Errorf("unexpected nodes in the stored topology assignment (-want,+got):\n%s", diff)
			}
			// The fake client with patch.Apply cannot reset the UnhealthyNodes field (patch.Merge can).
			if useMergePatch && len(got.Status.UnhealthyNodes) != 0 {
				t.Errorf("the stored workload still has unhealthy nodes %v after the replacement", got.Status.UnhealthyNodes)
			}
		},
	}
	// A delayed topology assignment takes its second pass once its ProvisioningRequest check is Ready.
	provCheck := utiltestingapi.MakeAdmissionCheck("prov-check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Condition(metav1.Condition{
			Type:   kueue.AdmissionCheckActive,
			Status: metav1.ConditionTrue,
		}).
		Obj()
	delayedPass := secondPassFixture{
		wl: utiltestingapi.MakeWorkload("wl", ns.Name).
			Queue("tas-main").
			PodSets(*utiltestingapi.MakePodSet("one", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj()).
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
						Obj()).
					Obj(),
				now,
			).
			AdmissionCheck(kueue.AdmissionCheckState{
				Name:  kueue.AdmissionCheckReference(provCheck.Name),
				State: kueue.CheckStateReady,
			}).
			Obj(),
		cq: utiltestingapi.MakeClusterQueue("tas-main").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
				Resource(corev1.ResourceCPU, "50").Obj()).
			AdmissionChecks(kueue.AdmissionCheckReference(provCheck.Name)).
			Obj(),
		admissionChecks: []*kueue.AdmissionCheck{provCheck},
		verify: func(t *testing.T, got *kueue.Workload, _ bool) {
			t.Helper()
			if got.Status.Admission == nil {
				t.Fatal("the stored workload has no admission")
			}
			psa := got.Status.Admission.PodSetAssignments[0]
			if psa.TopologyAssignment == nil || psa.DelayedTopologyRequest == nil ||
				*psa.DelayedTopologyRequest != kueue.DelayedTopologyRequestStateReady {
				t.Errorf("expected the retried pass to complete the delayed topology assignment, got assignment %v, delayed state %v",
					psa.TopologyAssignment, psa.DelayedTopologyRequest)
			}
		},
	}

	cases := map[string]struct {
		secondPass secondPassFixture
		// writeErr fails the first status write; later writes reach the client.
		writeErr   error
		wantEvents []utiltesting.EventRecord
	}{
		"conflict": {
			secondPass: failedNodePass,
			writeErr:   apierrors.NewConflict(kueue.Resource("workloads"), wl.Name, errors.New("the object has been modified")),
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord(ns.Name, wl.Name, "OutdatedScheduleCycle", corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord(ns.Name, wl.Name, "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"internal error": {
			secondPass: failedNodePass,
			writeErr:   apierrors.NewInternalError(errors.New("etcd unavailable")),
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord(ns.Name, wl.Name, "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"conflict on a delayed topology assignment": {
			secondPass: delayedPass,
			writeErr:   apierrors.NewConflict(kueue.Resource("workloads"), wl.Name, errors.New("the object has been modified")),
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord(ns.Name, wl.Name, "OutdatedScheduleCycle", corev1.EventTypeWarning).Obj(),
				utiltesting.MakeEventRecord(ns.Name, wl.Name, "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
		"internal error on a delayed topology assignment": {
			secondPass: delayedPass,
			writeErr:   apierrors.NewInternalError(errors.New("etcd unavailable")),
			wantEvents: []utiltesting.EventRecord{
				utiltesting.MakeEventRecord(ns.Name, wl.Name, "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			},
		},
	}

	for name, tc := range cases {
		for _, useMergePatch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s when the WorkloadRequestUseMergePatch feature is %t", name, useMergePatch), func(t *testing.T) {
				features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
				ctx, log := utiltesting.ContextWithLog(t)
				wl, cq := tc.secondPass.wl, tc.secondPass.cq

				var statusWrites int
				var storedRV string
				clientBuilder := utiltesting.NewClientBuilder().
					WithObjects(ns.DeepCopy(), topology.DeepCopy(), rf.DeepCopy(), cq.DeepCopy(), lq.DeepCopy(), wl.DeepCopy()).
					WithStatusSubresource(&kueue.Workload{}).
					WithInterceptorFuncs(interceptor.Funcs{
						SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" {
								statusWrites++
								// A strict merge patch carries the resourceVersion the pass read, so the apiserver can reject a stale write.
								var body struct {
									Metadata struct {
										ResourceVersion string `json:"resourceVersion"`
									} `json:"metadata"`
								}
								if data, err := patch.Data(obj); err != nil {
									t.Errorf("Reading the status patch: %v", err)
								} else if err := json.Unmarshal(data, &body); err != nil {
									t.Errorf("Parsing the status patch %s: %v", data, err)
								} else if gotRV := body.Metadata.ResourceVersion; gotRV != storedRV {
									t.Errorf("status patch carries resourceVersion %q, want %q: a second-pass write must be strict", gotRV, storedRV)
								}
								if statusWrites == 1 {
									return tc.writeErr
								}
							}
							return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
						},
						SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
							if subResourceName == "status" {
								statusWrites++
								// A strict apply carries the resourceVersion the pass read, so the apiserver can reject a stale write.
								applied, ok := applyConf.(interface{ GetResourceVersion() string })
								if !ok {
									t.Errorf("status apply configuration %T does not expose a resourceVersion", applyConf)
								} else if gotRV := applied.GetResourceVersion(); gotRV != storedRV {
									t.Errorf("status apply carries resourceVersion %q, want %q: a second-pass write must be strict", gotRV, storedRV)
								}
								if statusWrites == 1 {
									return tc.writeErr
								}
							}
							return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
						},
					})
				_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
				cl := clientBuilder.Build()
				storedWl := &kueue.Workload{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), storedWl); err != nil {
					t.Fatalf("Getting workload %s: %v", wl.Name, err)
				}
				storedRV = storedWl.ResourceVersion
				if storedRV == "" {
					t.Fatal("the stored workload has no resourceVersion")
				}
				recorder := &utiltesting.EventRecorder{}
				fakeClock := testingclock.NewFakeClock(now)
				cqCache := schdcache.New(cl)
				qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
				for _, node := range nodes {
					cqCache.TASCache().SyncNode(&node)
				}
				for _, ac := range tc.secondPass.admissionChecks {
					cqCache.AddOrUpdateAdmissionCheck(log, ac.DeepCopy())
				}
				cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
				cqCache.AddOrUpdateTopology(log, topology.DeepCopy())
				if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
					t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
				}
				if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
					t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
				}
				if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
					t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
				}
				cqCache.AddOrUpdateWorkload(t.Context(), log, storedWl.DeepCopy())
				if !qManager.QueueSecondPassIfNeeded(ctx, storedWl, 0) {
					t.Fatal("expected the workload to be queued for a second pass")
				}
				fakeClock.Step(time.Second)
				watcher := &workloadUpdateWatcherRecorder{}
				qManager.AddWorkloadUpdateWatcher(watcher)

				scheduler := New(qManager, cqCache, cl, recorder, WithClock(t, fakeClock), WithPreemptionExpectations(preemptexpectations.New()))
				wg := sync.WaitGroup{}
				scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
					func() { wg.Add(1) },
					func() { wg.Done() },
				))

				ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
				defer cancel()
				go cqCache.CleanUpOnContext(ctx)
				go qManager.CleanUpOnContext(ctx)

				scheduler.schedule(ctx)
				wg.Wait()

				if statusWrites != 1 {
					t.Errorf("got %d workload status writes, want 1: a second-pass write must not retry", statusWrites)
				}
				if cqCache.ClusterQueueEmpty(kueue.ClusterQueueReference(cq.Name)) {
					t.Error("the failed second-pass write dropped the workload's live reservation from the ClusterQueue cache")
				}
				if watcher.oldWl != nil || watcher.newWl != nil {
					t.Error("the failed second-pass write must not notify workload update watchers")
				}
				if diff := cmp.Diff(tc.wantEvents, recorder.RecordedEvents, cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")); diff != "" {
					t.Errorf("unexpected events (-want,+got):\n%s", diff)
				}

				// The failed write left the workload unchanged, so the retried pass must still be able to write the replacement.
				fakeClock.Step(time.Minute)
				scheduler.schedule(ctx)
				wg.Wait()

				if statusWrites != 2 {
					t.Errorf("got %d workload status writes, want 2: the retried second pass must write the replacement", statusWrites)
				}
				if cqCache.ClusterQueueEmpty(kueue.ClusterQueueReference(cq.Name)) {
					t.Error("the retried second pass left the workload's reservation out of the ClusterQueue cache")
				}
				var got kueue.Workload
				if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), &got); err != nil {
					t.Fatalf("Getting workload %s: %v", wl.Name, err)
				}
				tc.secondPass.verify(t, &got, useMergePatch)
			})
		}
	}
}

func TestSecondPassAdmissionWriteNotFoundDropsWorkload(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	topology := utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	rf := utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName(topology.Name).
		Obj()
	cq := utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").Obj()).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("tas-main", ns.Name).ClusterQueue(cq.Name).Obj()
	makeNode := func(name string) corev1.Node {
		return *testingnode.MakeNode(name).
			Label("tas-node", "true").
			Label(corev1.LabelHostname, name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj()
	}
	nodes := []corev1.Node{makeNode("x1"), makeNode("x2")}
	wl := utiltestingapi.MakeWorkload("wl", ns.Name).
		Queue("tas-main").
		UnhealthyNodes("x1").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "1000m").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(),
			now,
		).
		AdmittedAt(true, now).
		Obj()

	for _, useMergePatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("when the WorkloadRequestUseMergePatch feature is %t", useMergePatch), func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.WorkloadRequestUseMergePatch, useMergePatch)
			ctx, log := utiltesting.ContextWithLog(t)

			var statusWrites int
			// Every status write answers NotFound, as if the Workload was deleted while the pass ran.
			notFound := apierrors.NewNotFound(kueue.Resource("workloads"), wl.Name)
			clientBuilder := utiltesting.NewClientBuilder().
				WithObjects(ns.DeepCopy(), topology.DeepCopy(), rf.DeepCopy(), cq.DeepCopy(), lq.DeepCopy(), wl.DeepCopy()).
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" {
							statusWrites++
							return notFound
						}
						return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
					SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						if subResourceName == "status" {
							statusWrites++
							return notFound
						}
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
					},
				})
			_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
			cl := clientBuilder.Build()
			storedWl := &kueue.Workload{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), storedWl); err != nil {
				t.Fatalf("Getting workload %s: %v", wl.Name, err)
			}
			recorder := &utiltesting.EventRecorder{}
			fakeClock := testingclock.NewFakeClock(now)
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
			for _, node := range nodes {
				cqCache.TASCache().SyncNode(&node)
			}
			cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
			cqCache.AddOrUpdateTopology(log, topology.DeepCopy())
			if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
			}
			if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
			}
			if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
				t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
			}
			cqCache.AddOrUpdateWorkload(t.Context(), log, storedWl.DeepCopy())
			if !qManager.QueueSecondPassIfNeeded(ctx, storedWl, 0) {
				t.Fatal("expected the workload to be queued for a second pass")
			}
			fakeClock.Step(time.Second)
			watcher := &workloadUpdateWatcherRecorder{}
			qManager.AddWorkloadUpdateWatcher(watcher)

			scheduler := New(qManager, cqCache, cl, recorder, WithClock(t, fakeClock), WithPreemptionExpectations(preemptexpectations.New()))
			wg := sync.WaitGroup{}
			scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
				func() { wg.Add(1) },
				func() { wg.Done() },
			))

			ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
			defer cancel()
			go cqCache.CleanUpOnContext(ctx)
			go qManager.CleanUpOnContext(ctx)

			scheduler.scheduleIfReady(ctx)
			wg.Wait()

			if statusWrites != 1 {
				t.Errorf("got %d workload status writes, want 1: the deleted workload must not be written again", statusWrites)
			}
			if !cqCache.ClusterQueueEmpty(kueue.ClusterQueueReference(cq.Name)) {
				t.Error("the deleted workload is still in the ClusterQueue cache")
			}
			if watcher.oldWl == nil || watcher.newWl != nil {
				t.Errorf("workload update watchers got old=%v, new=%v; want the workload's removal", watcher.oldWl != nil, watcher.newWl != nil)
			}
			if diff := cmp.Diff([]utiltesting.EventRecord(nil), recorder.RecordedEvents, cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")); diff != "" {
				t.Errorf("unexpected events (-want,+got):\n%s", diff)
			}

			// A deleted workload must not be requeued, so no later pass writes it again.
			fakeClock.Step(time.Minute)
			scheduler.scheduleIfReady(ctx)
			wg.Wait()

			if statusWrites != 1 {
				t.Errorf("got %d workload status writes, want 1: the deleted workload was requeued", statusWrites)
			}
		})
	}
}

func TestSecondPassRestoreKeepsNewerCacheState(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	topology := utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	rf := utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName(topology.Name).
		Obj()
	cq := utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").Obj()).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("tas-main", ns.Name).ClusterQueue(cq.Name).Obj()
	makeNode := func(name string) corev1.Node {
		return *testingnode.MakeNode(name).
			Label("tas-node", "true").
			Label(corev1.LabelHostname, name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj()
	}
	nodes := []corev1.Node{makeNode("x1"), makeNode("x2")}
	wl := utiltestingapi.MakeWorkload("wl", ns.Name).
		Queue("tas-main").
		UnhealthyNodes("x1").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "1000m").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(),
			now,
		).
		AdmittedAt(true, now).
		Obj()

	cases := map[string]struct {
		// duringWrite changes the cache the way a Workload event processed during the status write would.
		duringWrite func(t *testing.T, ctx context.Context, log logr.Logger, cqCache *schdcache.Cache, stored *kueue.Workload, newerRV string)
		// verify checks that restoring the version the pass read did not overwrite that change.
		verify func(t *testing.T, ctx context.Context, cqCache *schdcache.Cache, stored *kueue.Workload, newerRV string)
	}{
		"workload removed during the write": {
			duringWrite: func(t *testing.T, _ context.Context, log logr.Logger, cqCache *schdcache.Cache, stored *kueue.Workload, _ string) {
				if err := cqCache.DeleteWorkload(log, workload.Key(stored)); err != nil {
					t.Errorf("Deleting the workload from the cache: %v", err)
				}
			},
			verify: func(t *testing.T, _ context.Context, cqCache *schdcache.Cache, _ *kueue.Workload, _ string) {
				if !cqCache.ClusterQueueEmpty(kueue.ClusterQueueReference(cq.Name)) {
					t.Error("the failed second-pass write put a removed workload back in the ClusterQueue cache")
				}
			},
		},
		"newer version landed during the write": {
			duringWrite: func(t *testing.T, ctx context.Context, log logr.Logger, cqCache *schdcache.Cache, stored *kueue.Workload, newerRV string) {
				newer := stored.DeepCopy()
				newer.ResourceVersion = newerRV
				newer.Status.UnhealthyNodes = nil
				if !cqCache.AddOrUpdateWorkload(ctx, log, newer) {
					t.Error("Failed to update the workload in the cache")
				}
			},
			verify: func(t *testing.T, ctx context.Context, cqCache *schdcache.Cache, stored *kueue.Workload, newerRV string) {
				snapshot, err := cqCache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("Taking a cache snapshot: %v", err)
				}
				cached, found := snapshot.ClusterQueue(kueue.ClusterQueueReference(cq.Name)).Workloads[workload.Key(stored)]
				if !found {
					t.Fatal("the workload is missing from the ClusterQueue cache")
				}
				if cached.Obj.ResourceVersion != newerRV {
					t.Errorf("the cache holds resourceVersion %q, want the newer %q", cached.Obj.ResourceVersion, newerRV)
				}
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)

			var statusWrites int
			// Set before scheduling; the interceptor runs on the admission goroutine.
			var cqCache *schdcache.Cache
			var newerRV string
			storedWl := &kueue.Workload{}
			conflict := apierrors.NewConflict(kueue.Resource("workloads"), wl.Name, errors.New("the object has been modified"))
			clientBuilder := utiltesting.NewClientBuilder().
				WithObjects(ns.DeepCopy(), topology.DeepCopy(), rf.DeepCopy(), cq.DeepCopy(), lq.DeepCopy(), wl.DeepCopy()).
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						if subResourceName == "status" {
							statusWrites++
							tc.duringWrite(t, ctx, log, cqCache, storedWl, newerRV)
							return conflict
						}
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
					},
				})
			_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
			cl := clientBuilder.Build()
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), storedWl); err != nil {
				t.Fatalf("Getting workload %s: %v", wl.Name, err)
			}
			storedRV, err := strconv.ParseInt(storedWl.ResourceVersion, 10, 64)
			if err != nil {
				t.Fatalf("Parsing the stored resourceVersion %q: %v", storedWl.ResourceVersion, err)
			}
			newerRV = strconv.FormatInt(storedRV+1, 10)
			recorder := &utiltesting.EventRecorder{}
			fakeClock := testingclock.NewFakeClock(now)
			cqCache = schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
			for _, node := range nodes {
				cqCache.TASCache().SyncNode(&node)
			}
			cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
			cqCache.AddOrUpdateTopology(log, topology.DeepCopy())
			if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
			}
			if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
			}
			if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
				t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
			}
			cqCache.AddOrUpdateWorkload(t.Context(), log, storedWl.DeepCopy())
			if !qManager.QueueSecondPassIfNeeded(ctx, storedWl, 0) {
				t.Fatal("expected the workload to be queued for a second pass")
			}
			fakeClock.Step(time.Second)

			scheduler := New(qManager, cqCache, cl, recorder, WithClock(t, fakeClock), WithPreemptionExpectations(preemptexpectations.New()))
			wg := sync.WaitGroup{}
			scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
				func() { wg.Add(1) },
				func() { wg.Done() },
			))

			ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
			defer cancel()
			go cqCache.CleanUpOnContext(ctx)
			go qManager.CleanUpOnContext(ctx)

			scheduler.schedule(ctx)
			wg.Wait()

			if statusWrites != 1 {
				t.Errorf("got %d workload status writes, want 1", statusWrites)
			}
			tc.verify(t, ctx, cqCache, storedWl, newerRV)
		})
	}
}

func TestSecondPassSkipsAssumeWhenWorkloadChangedInCache(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	topology := utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	rf := utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName(topology.Name).
		Obj()
	cq := utiltestingapi.MakeClusterQueue("tas-main").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").Obj()).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("tas-main", ns.Name).ClusterQueue(cq.Name).Obj()
	makeNode := func(name string) corev1.Node {
		return *testingnode.MakeNode(name).
			Label("tas-node", "true").
			Label(corev1.LabelHostname, name).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("1"),
				corev1.ResourcePods: resource.MustParse("10"),
			}).
			Ready().
			Obj()
	}
	nodes := []corev1.Node{makeNode("x1"), makeNode("x2")}
	wl := utiltestingapi.MakeWorkload("wl", ns.Name).
		Queue("tas-main").
		UnhealthyNodes("x1").
		PodSets(*utiltestingapi.MakePodSet("one", 1).
			RequiredTopologyRequest(corev1.LabelHostname).
			Request(corev1.ResourceCPU, "1").
			Obj()).
		ReserveQuotaAt(
			utiltestingapi.MakeAdmission("tas-main").
				PodSets(utiltestingapi.MakePodSetAssignment("one").
					Assignment(corev1.ResourceCPU, "tas-default", "1000m").
					TopologyAssignment(utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname}).
						Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{"x1"}, 1).Obj()).
						Obj()).
					Obj()).
				Obj(),
			now,
		).
		AdmittedAt(true, now).
		Obj()

	type secondPassFixture struct {
		wl              *kueue.Workload
		cq              *kueue.ClusterQueue
		admissionChecks []*kueue.AdmissionCheck
	}
	failedNodePass := secondPassFixture{wl: wl, cq: cq}
	// A delayed topology assignment takes its second pass once its ProvisioningRequest check is Ready.
	provCheck := utiltestingapi.MakeAdmissionCheck("prov-check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Condition(metav1.Condition{
			Type:   kueue.AdmissionCheckActive,
			Status: metav1.ConditionTrue,
		}).
		Obj()
	delayedPass := secondPassFixture{
		wl: utiltestingapi.MakeWorkload("wl", ns.Name).
			Queue("tas-main").
			PodSets(*utiltestingapi.MakePodSet("one", 1).
				RequiredTopologyRequest(corev1.LabelHostname).
				Request(corev1.ResourceCPU, "1").
				Obj()).
			ReserveQuotaAt(
				utiltestingapi.MakeAdmission("tas-main").
					PodSets(utiltestingapi.MakePodSetAssignment("one").
						Assignment(corev1.ResourceCPU, "tas-default", "1000m").
						DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
						Obj()).
					Obj(),
				now,
			).
			AdmissionCheck(kueue.AdmissionCheckState{
				Name:  kueue.AdmissionCheckReference(provCheck.Name),
				State: kueue.CheckStateReady,
			}).
			Obj(),
		cq: utiltestingapi.MakeClusterQueue("tas-main").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
				Resource(corev1.ResourceCPU, "50").Obj()).
			AdmissionChecks(kueue.AdmissionCheckReference(provCheck.Name)).
			Obj(),
		admissionChecks: []*kueue.AdmissionCheck{provCheck},
	}

	releaseReservation := func(t *testing.T, ctx context.Context, log logr.Logger, cl client.Client, cqCache *schdcache.Cache, stored *kueue.Workload) {
		released := stored.DeepCopy()
		workload.UnsetQuotaReservationWithCondition(released, "Evicted", "Evicted by test", now)
		if err := cl.Status().Update(ctx, released); err != nil {
			t.Fatalf("Unsetting the quota reservation: %v", err)
		}
		if err := cqCache.DeleteWorkload(log, workload.Key(released)); err != nil {
			t.Fatalf("Deleting the workload from the cache: %v", err)
		}
	}
	verifyNoQuotaLeft := func(t *testing.T, _ context.Context, cqCache *schdcache.Cache, _ *kueue.Workload) {
		if !cqCache.ClusterQueueEmpty(kueue.ClusterQueueReference(cq.Name)) {
			t.Error("the second pass left quota for a released reservation in the ClusterQueue cache")
		}
	}

	cases := map[string]struct {
		secondPass secondPassFixture
		// update lands a change in the API after the pass read the workload and feeds it to the cache, as the workload controller does.
		update func(t *testing.T, ctx context.Context, log logr.Logger, cl client.Client, cqCache *schdcache.Cache, stored *kueue.Workload)
		// verify checks that the cache still reflects the update rather than this pass's assignment.
		verify func(t *testing.T, ctx context.Context, cqCache *schdcache.Cache, stored *kueue.Workload)
	}{
		"node recovered during the pass": {
			secondPass: failedNodePass,
			update: func(t *testing.T, ctx context.Context, log logr.Logger, cl client.Client, cqCache *schdcache.Cache, stored *kueue.Workload) {
				recovered := stored.DeepCopy()
				recovered.Status.UnhealthyNodes = nil
				if err := cl.Status().Update(ctx, recovered); err != nil {
					t.Fatalf("Clearing the unhealthy nodes: %v", err)
				}
				cqCache.AddOrUpdateWorkload(ctx, log, recovered)
			},
			verify: func(t *testing.T, ctx context.Context, cqCache *schdcache.Cache, stored *kueue.Workload) {
				snapshot, err := cqCache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("Taking a cache snapshot: %v", err)
				}
				cached, found := snapshot.ClusterQueue(kueue.ClusterQueueReference(cq.Name)).Workloads[workload.Key(stored)]
				if !found {
					t.Fatal("the workload is missing from the ClusterQueue cache")
				}
				if cached.Obj.ResourceVersion == stored.ResourceVersion {
					t.Errorf("the cache holds resourceVersion %q read by the pass, want the newer one", cached.Obj.ResourceVersion)
				}
				gotNodes := sets.New[string]()
				for value := range utiltas.LowestLevelValues(cached.Obj.Status.Admission.PodSetAssignments[0].TopologyAssignment) {
					gotNodes.Insert(value)
				}
				if diff := cmp.Diff(sets.New("x1"), gotNodes); diff != "" {
					t.Errorf("the cache holds this pass's assignment instead of the recovered one (-want,+got):\n%s", diff)
				}
			},
		},
		"reservation released during the pass": {
			secondPass: failedNodePass,
			update:     releaseReservation,
			verify:     verifyNoQuotaLeft,
		},
		"delayed topology assignment updated during the pass": {
			secondPass: delayedPass,
			update: func(t *testing.T, ctx context.Context, log logr.Logger, cl client.Client, cqCache *schdcache.Cache, stored *kueue.Workload) {
				// An unrelated status change that leaves the workload waiting for its delayed topology assignment.
				updated := stored.DeepCopy()
				updated.Status.AdmissionChecks[0].Message = "provisioned"
				if err := cl.Status().Update(ctx, updated); err != nil {
					t.Fatalf("Updating the admission check message: %v", err)
				}
				if !workload.NeedsSecondPass(updated) {
					t.Fatal("expected the updated workload to still need its delayed second pass")
				}
				cqCache.AddOrUpdateWorkload(ctx, log, updated)
			},
			verify: func(t *testing.T, ctx context.Context, cqCache *schdcache.Cache, stored *kueue.Workload) {
				snapshot, err := cqCache.Snapshot(ctx)
				if err != nil {
					t.Fatalf("Taking a cache snapshot: %v", err)
				}
				cached, found := snapshot.ClusterQueue(kueue.ClusterQueueReference(cq.Name)).Workloads[workload.Key(stored)]
				if !found {
					t.Fatal("the workload is missing from the ClusterQueue cache")
				}
				if cached.Obj.ResourceVersion == stored.ResourceVersion {
					t.Errorf("the cache holds resourceVersion %q read by the pass, want the newer one", cached.Obj.ResourceVersion)
				}
				if !workload.HasTopologyAssignmentsPending(cached.Obj) {
					t.Errorf("the cache holds this pass's topology assignment instead of the pending one, got %v", cached.Obj.Status.Admission.PodSetAssignments[0])
				}
			},
		},
		"delayed topology assignment released during the pass": {
			secondPass: delayedPass,
			update:     releaseReservation,
			verify:     verifyNoQuotaLeft,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			wl, cq := tc.secondPass.wl, tc.secondPass.cq

			var statusWrites int
			conflict := apierrors.NewConflict(kueue.Resource("workloads"), wl.Name, errors.New("the object has been modified"))
			clientBuilder := utiltesting.NewClientBuilder().
				WithObjects(ns.DeepCopy(), topology.DeepCopy(), rf.DeepCopy(), cq.DeepCopy(), lq.DeepCopy(), wl.DeepCopy()).
				WithStatusSubresource(&kueue.Workload{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if _, ok := obj.(*kueue.Workload); ok && subResourceName == "status" {
							statusWrites++
							return conflict
						}
						return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
					SubResourceApply: func(ctx context.Context, c client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						if subResourceName == "status" {
							statusWrites++
							return conflict
						}
						return utiltesting.TreatSSAAsStrategicMergeForApplyConfiguration(ctx, c, subResourceName, applyConf, opts...)
					},
				})
			_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
			cl := clientBuilder.Build()
			storedWl := &kueue.Workload{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), storedWl); err != nil {
				t.Fatalf("Getting workload %s: %v", wl.Name, err)
			}
			recorder := &utiltesting.EventRecorder{}
			fakeClock := testingclock.NewFakeClock(now)
			cqCache := schdcache.New(cl)
			qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock))
			for _, node := range nodes {
				cqCache.TASCache().SyncNode(&node)
			}
			for _, ac := range tc.secondPass.admissionChecks {
				cqCache.AddOrUpdateAdmissionCheck(log, ac.DeepCopy())
			}
			cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
			cqCache.AddOrUpdateTopology(log, topology.DeepCopy())
			if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
			}
			if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
			}
			if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
				t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
			}
			cqCache.AddOrUpdateWorkload(t.Context(), log, storedWl.DeepCopy())
			if !qManager.QueueSecondPassIfNeeded(ctx, storedWl, 0) {
				t.Fatal("expected the workload to be queued for a second pass")
			}
			// The pass reads the workload when it becomes ready, before the competing update lands.
			fakeClock.Step(time.Second)
			tc.update(t, ctx, log, cl, cqCache, storedWl)

			scheduler := New(qManager, cqCache, cl, recorder, WithClock(t, fakeClock), WithPreemptionExpectations(preemptexpectations.New()))
			wg := sync.WaitGroup{}
			scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
				func() { wg.Add(1) },
				func() { wg.Done() },
			))

			ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
			defer cancel()
			go cqCache.CleanUpOnContext(ctx)
			go qManager.CleanUpOnContext(ctx)

			scheduler.schedule(ctx)
			wg.Wait()

			if statusWrites != 0 {
				t.Errorf("got %d workload status writes, want 0: a pass computed from an outdated workload must not write", statusWrites)
			}
			tc.verify(t, ctx, cqCache, storedWl)
			wantEvents := []utiltesting.EventRecord{
				utiltesting.MakeEventRecord(ns.Name, wl.Name, "SecondPassFailed", corev1.EventTypeWarning).Obj(),
			}
			if diff := cmp.Diff(wantEvents, recorder.RecordedEvents, cmpopts.IgnoreFields(utiltesting.EventRecord{}, "Message")); diff != "" {
				t.Errorf("unexpected events (-want,+got):\n%s", diff)
			}
		})
	}
}
