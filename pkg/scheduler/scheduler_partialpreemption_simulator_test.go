//go:build !exclude_scheduler_library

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
	"maps"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1beta1 "k8s.io/api/scheduling/v1beta1"
	"k8s.io/apimachinery/pkg/api/resource"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/podtracker"
	"sigs.k8s.io/kueue/pkg/cache/scheduler/was"
	"sigs.k8s.io/kueue/pkg/constants"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/controller/jobframework"
	batchjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/resources"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption"
	"sigs.k8s.io/kueue/pkg/scheduler/preemption/policy"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/workload"
)

// TestSimulateOtherPreemptions combines a whole eviction with a shrink from five
// Pods to two. Both quota and node capacity must retain those two Pods, and undo
// must restore the original state.
func TestSimulateOtherPreemptions(t *testing.T) {
	cases := map[string]struct {
		simulatePods bool
		wantNode     string
	}{
		"mixed preemptions":  {simulatePods: true, wantNode: "node"},
		"simulator disabled": {simulatePods: false, wantNode: ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, false)
			ctx, log := utiltesting.ContextWithLog(t)
			now := time.Unix(1700000000, 0)
			wl := utiltestingapi.MakeWorkload("victim", "default").
				ControllerReference(batchv1.SchemeGroupVersion.WithKind("Job"), "job", "job-uid").
				Annotation(constants.PartialPreemptionAnnotation, "true").
				PodSets(*utiltestingapi.MakePodSet("main", 5).Request(corev1.ResourceCPU, "1").PartialPreemptionMinRetainedCount(2).Obj()).
				SimpleReserveQuota("a", "default", now).Obj()
			evicted := utiltestingapi.MakeWorkload("evicted", "default").Request(corev1.ResourceCPU, "3").SimpleReserveQuota("a", "default", now).Obj()
			pod := testingpod.MakePod("", "default").NodeName("node").Request(corev1.ResourceCPU, "1").
				StatusPhase(corev1.PodRunning).Annotation(kueue.WorkloadSliceNameAnnotation, "victim").
				Annotation(kueue.WorkloadAnnotation, "victim").Label(constants.PodSetLabel, "main").
				OwnerReferenceWithUID("job", batchv1.SchemeGroupVersion.WithKind("Job"), "job-uid")
			pods := []*corev1.Pod{
				testingpod.MakePod("evicted", "default").
					UID("evicted").
					NodeName("node").
					Request(corev1.ResourceCPU, "3").
					StatusPhase(corev1.PodRunning).
					Annotation(kueue.WorkloadAnnotation, "evicted").
					Obj(),
				pod.Clone().Name("p0").UID("p0").Annotation(batchv1.JobCompletionIndexAnnotation, "0").Obj(),
				pod.Clone().Name("p1").UID("p1").Annotation(batchv1.JobCompletionIndexAnnotation, "1").Obj(),
				pod.Clone().Name("p2").UID("p2").Annotation(batchv1.JobCompletionIndexAnnotation, "2").Obj(),
				pod.Clone().Name("p3").UID("p3").Annotation(batchv1.JobCompletionIndexAnnotation, "3").Obj(),
				pod.Clone().Name("p4").UID("p4").Annotation(batchv1.JobCompletionIndexAnnotation, "4").Obj(),
			}
			builder := utiltesting.NewClientBuilder().
				WithObjects(wl, evicted, testingjob.MakeJob("job", "default").UID("job-uid").Parallelism(5).Completions(5).CompletionMode(batchv1.IndexedCompletion).Obj()).
				WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
				WithIndex(&corev1.Pod{}, indexer.WorkloadSliceNameKey, indexer.IndexPodWorkloadSliceName)
			tracker := &podtracker.Tracker{}
			for _, p := range pods {
				builder = builder.WithObjects(p)
				tracker.Track(p)
			}
			cl := builder.Build()
			cache := schdcache.New(cl)
			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("default").Obj())
			if err := cache.AddClusterQueue(ctx, utiltestingapi.MakeClusterQueue("a").ResourceGroup(
				*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "8").Obj(),
			).Obj()); err != nil {
				t.Fatal(err)
			}
			snapshot, err := cache.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, true)
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryDeepIntegration, true)
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, kubefeatures.GenericWorkload, true)
			factory, err := was.NewWASSimulatorFactory(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			node := testingnode.MakeNode("node").Label(corev1.LabelHostname, "node").Ready().StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourcePods: resource.MustParse("10"),
			}).Obj()
			sim, err := factory.NewSimulator(ctx, []*corev1.Node{node}, tracker)
			if err != nil {
				t.Fatal(err)
			}
			snapshot.SchedulerSimulator = sim
			if err := sim.AddPodGroup(ctx, &schedulingv1beta1.PodGroup{Name: "incoming", Namespace: "default", Spec: schedulingv1beta1.PodGroupSpec{
				SchedulingPolicy: schedulingv1beta1.PodGroupSchedulingPolicy{Gang: &schedulingv1beta1.GangSchedulingPolicy{MinCount: 1}},
			}}); err != nil {
				t.Fatal(err)
			}
			incoming := testingpod.MakePod("incoming", "default").UID("incoming").Request(corev1.ResourceCPU, "6").SchedulingGroup("incoming").Obj()
			before := sim.ScheduleWorkload(ctx, []*corev1.Pod{incoming})
			if before.Error != nil {
				t.Fatal(before.Error)
			}
			if p := before.PodPlacements[client.ObjectKeyFromObject(incoming)]; p == nil || p.IsSuccess() {
				t.Fatalf("incoming Pod should not fit before shrinking: %+v", p)
			}
			cq := snapshot.ClusterQueue("a")
			beforeWorkloads := maps.Clone(cq.Workloads)
			beforeUsage := maps.Clone(cq.ResourceNode.Usage)
			full := cq.Workloads[workload.Key(wl)]
			reduced := *full
			reduced.TotalRequests = []workload.PodSetResources{*full.TotalRequests[0].ScaledTo(2)}
			targets := preemption.PreemptedWorkloads{workload.Key(wl): {
				WorkloadInfo: full, WorkloadCq: cq, PartialPreemption: &policy.PartialPreemptionTarget{PodSet: "main", RetainedCount: 2, ReducedInfo: &reduced},
			}}
			targets[workload.Key(evicted)] = &preemption.Target{WorkloadInfo: cq.Workloads[workload.Key(evicted)], WorkloadCq: cq}
			manager := jobframework.NewIntegrationManager()
			if err := batchjob.RegisterIntegration(manager); err != nil {
				t.Fatal(err)
			}
			sched := New(nil, cache, cl, &utiltesting.EventRecorder{}, WithPartialPreemptionPodSelector(manager.PodsToReclaim))
			features.SetFeatureGateDuringTest(t, features.SchedulerLibraryIntegration, tc.simulatePods)
			revert := sched.simulateOtherPreemptions(ctx, log, snapshot, targets)
			infoIdentity := cmp.Comparer(func(a, b *workload.Info) bool { return a == b })
			if diff := cmp.Diff(map[workload.Reference]*workload.Info{workload.Key(wl): &reduced}, cq.Workloads, infoIdentity); diff != "" {
				t.Errorf("unexpected simulated workloads (-want,+got):\n%s", diff)
			}
			fr := resources.FlavorResource{Flavor: "default", Resource: corev1.ResourceCPU}
			if diff := cmp.Diff(resources.FlavorResourceQuantities{fr: resources.NewAmount(2000)}, cq.ResourceNode.Usage); diff != "" {
				t.Errorf("unexpected simulated quota (-want,+got):\n%s", diff)
			}
			after := sim.ScheduleWorkload(ctx, []*corev1.Pod{incoming})
			if after.Error != nil {
				t.Fatal(after.Error)
			}
			if diff := cmp.Diff(tc.wantNode, string(after.PodPlacements[client.ObjectKeyFromObject(incoming)].Node)); diff != "" {
				t.Errorf("unexpected placement after preemptions (-want,+got):\n%s", diff)
			}
			tooLarge := testingpod.MakePod("too-large", "default").UID("too-large").Request(corev1.ResourceCPU, "7").SchedulingGroup("incoming").Obj()
			oversized := sim.ScheduleWorkload(ctx, []*corev1.Pod{tooLarge})
			if oversized.Error != nil {
				t.Fatal(oversized.Error)
			}
			if p := oversized.PodPlacements[client.ObjectKeyFromObject(tooLarge)]; p == nil || p.IsSuccess() {
				t.Errorf("retained Pods must still occupy two CPUs: %+v", p)
			}
			revert()
			if diff := cmp.Diff(beforeWorkloads, cq.Workloads, infoIdentity); diff != "" {
				t.Errorf("workloads not restored (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(beforeUsage, cq.ResourceNode.Usage); diff != "" {
				t.Errorf("quota not restored (-want,+got):\n%s", diff)
			}
			probe := testingpod.MakePod("restored", "default").UID("restored").Request(corev1.ResourceCPU, "1").SchedulingGroup("incoming").Obj()
			restored := sim.ScheduleWorkload(ctx, []*corev1.Pod{probe})
			if restored.Error != nil {
				t.Fatal(restored.Error)
			}
			if p := restored.PodPlacements[client.ObjectKeyFromObject(probe)]; p == nil || p.IsSuccess() {
				t.Errorf("all node capacity should be occupied after restoration: %+v", p)
			}
		})
	}
}
