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
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-base/featuregate"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/constants"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/routine"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	"sigs.k8s.io/kueue/pkg/util/wait"
	"sigs.k8s.io/kueue/pkg/workload"
)

const (
	benchResidualTASNodes           = 400
	benchResidualTASWorkloads       = 2000
	benchResidualTASPodsPerWorkload = 16
)

// BenchmarkSchedulerTASWithBoundPods measures full scheduling cycles when the
// cache tracks bound Pods of 2000 admitted TAS Workloads (16 Pods each).
func BenchmarkSchedulerTASWithBoundPods(b *testing.B) {
	for _, residualAccounting := range []bool{true, false} {
		b.Run(fmt.Sprintf("residualAccounting=%t", residualAccounting), func(b *testing.B) {
			features.SetFeatureGatesDuringTest(b, map[featuregate.Feature]bool{
				features.TopologyAwareScheduling:  true,
				features.TASResidualPodAccounting: residualAccounting,
			})
			runSchedulerBenchWithBoundPods(b)
		})
	}
}

type residualTASBenchEnv struct {
	cqCache   *schdcache.Cache
	qManager  *qcache.Manager
	recorder  *utiltesting.EventRecorder
	scheduler *Scheduler
}

func newResidualTASBenchEnv(objs []client.Object) *residualTASBenchEnv {
	cl := utiltesting.NewClientBuilder(kueue.AddToScheme, corev1.AddToScheme).
		WithObjects(objs...).
		WithIndex(&corev1.LimitRange{}, coreindexer.LimitRangeHasContainerOrPodType, coreindexer.IndexLimitRangeHasContainerOrPodType).
		WithStatusSubresource(&kueue.Workload{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: func(ctx context.Context, client client.Client, subResourceName string, applyConf runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				return nil
			},
			SubResourcePatch: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				return nil
			},
		}).
		Build()

	recorder := &utiltesting.EventRecorder{}
	cqCache := schdcache.New(cl)
	expStore := preemptexpectations.New()
	qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithPreemptionExpectations(expStore))
	scheduler := New(qManager, cqCache, cl, recorder, WithPreemptionExpectations(expStore))
	return &residualTASBenchEnv{
		cqCache:   cqCache,
		qManager:  qManager,
		recorder:  recorder,
		scheduler: scheduler,
	}
}

func (e *residualTASBenchEnv) runLoop(ctx context.Context, b *testing.B, pendingTemplate *kueue.Workload) {
	b.Helper()

	log := ctrl.LoggerFrom(ctx)
	pendingKey := workload.Key(pendingTemplate)
	var wg sync.WaitGroup
	e.scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
		func() { wg.Add(1) },
		func() { wg.Done() },
	))

	if err := e.qManager.AddOrUpdateWorkload(ctx, log, pendingTemplate.DeepCopy()); err != nil {
		b.Fatalf("Failed to enqueue pending Workload: %v", err)
	}

	b.ReportAllocs()
	for b.Loop() {
		sig := e.scheduler.schedule(ctx)
		b.StopTimer()
		wg.Wait()
		removed, err := e.cqCache.ForgetWorkload(log, pendingTemplate)
		if err != nil {
			b.Fatalf("Failed to forget pending Workload from cqCache: %v", err)
		}
		if sig != wait.KeepGoing || removed == nil {
			b.Fatalf("Expected pending Workload to be admitted, got signal=%v admitted=%t", sig, removed != nil)
		}
		e.qManager.DeleteWorkload(log, pendingKey)
		if err := e.qManager.AddOrUpdateWorkload(ctx, log, pendingTemplate.DeepCopy()); err != nil {
			b.Fatalf("Failed to re-enqueue pending Workload: %v", err)
		}
		e.recorder.RecordedEvents = e.recorder.RecordedEvents[:0]
		b.StartTimer()
	}
}

func runSchedulerBenchWithBoundPods(b *testing.B) {
	b.Helper()

	log := logr.Discard()
	ctx := ctrl.LoggerInto(b.Context(), log)
	now := time.Now()
	jobGVK := batchv1.SchemeGroupVersion.WithKind("Job")

	topology := utiltestingapi.MakeDefaultOneLevelTopology("topology")
	flavor := utiltestingapi.MakeResourceFlavor("tas-flavor").TopologyName("topology").Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(corev1.ResourceCPU, "100000").Obj()).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", "default").ClusterQueue("cq").Obj()

	// Size each node to hold exactly its admitted Pods plus 1 free CPU, so the
	// 1-CPU pending Pod fits only when bound Pods are not double-counted.
	podsPerNode := (benchResidualTASWorkloads * benchResidualTASPodsPerWorkload) / benchResidualTASNodes
	nodeCPU := strconv.Itoa(podsPerNode + 1)

	nodes := make([]corev1.Node, benchResidualTASNodes)
	objs := make([]client.Object, 0, benchResidualTASNodes+5)
	objs = append(objs, utiltesting.MakeNamespaceWrapper("default").Obj(), topology, flavor, cq, lq)
	for i := range benchResidualTASNodes {
		host := fmt.Sprintf("node-%03d", i)
		nodes[i] = *testingnode.MakeNode(host).
			Label(corev1.LabelHostname, host).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(nodeCPU),
				corev1.ResourcePods: resource.MustParse("110"),
			}).
			Ready().
			Obj()
		objs = append(objs, &nodes[i])
	}

	pendingTemplate := utiltestingapi.MakeWorkload("pending-wl", "default").
		UID("pending-wl-uid").
		Queue("lq").
		OwnerReference(jobGVK, "pending-job", "pending-job-uid").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 1).
			Request(corev1.ResourceCPU, "1").
			RequiredTopologyRequest(corev1.LabelHostname).
			Obj()).
		Obj()
	objs = append(objs, pendingTemplate.DeepCopy())

	env := newResidualTASBenchEnv(objs)
	cqCache := env.cqCache
	qManager := env.qManager
	cqCache.AddOrUpdateTopology(log, topology)
	cqCache.AddOrUpdateResourceFlavor(log, flavor)
	if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
		b.Fatalf("Failed to add ClusterQueue to cqCache: %v", err)
	}
	if err := qManager.AddClusterQueue(ctx, cq); err != nil {
		b.Fatalf("Failed to add ClusterQueue to qManager: %v", err)
	}
	if err := qManager.AddLocalQueue(ctx, lq); err != nil {
		b.Fatalf("Failed to add LocalQueue to qManager: %v", err)
	}
	for i := range nodes {
		cqCache.TASCache().SyncNode(&nodes[i])
	}

	for i := range benchResidualTASWorkloads {
		wlName := fmt.Sprintf("wl-%d", i)
		jobName := fmt.Sprintf("job-%d", i)
		assignment := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname})
		for p := range benchResidualTASPodsPerWorkload {
			host := fmt.Sprintf("node-%03d", (i*benchResidualTASPodsPerWorkload+p)%benchResidualTASNodes)
			podName := fmt.Sprintf("%s-%d", jobName, p)
			pod := testingpod.MakePod(podName, "default").
				UID(podName+"-uid").
				Annotation(kueue.WorkloadAnnotation, wlName).
				Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
				OwnerReferenceWithUID(jobName, jobGVK, jobName+"-uid").
				NodeSelector(corev1.LabelHostname, host).
				NodeName(host).
				Request(corev1.ResourceCPU, "1")
			cqCache.TASCache().UpdateTASPodUsage(pod.Obj(), log)
			assignment.Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{host}, 1).Obj())
		}
		wl := utiltestingapi.MakeWorkload(wlName, "default").
			UID(types.UID(wlName+"-uid")).
			Queue("lq").
			OwnerReference(jobGVK, jobName, jobName+"-uid").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, benchResidualTASPodsPerWorkload).
				Request(corev1.ResourceCPU, "1").
				RequiredTopologyRequest(corev1.LabelHostname).
				Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "tas-flavor", strconv.Itoa(benchResidualTASPodsPerWorkload)).
					Count(benchResidualTASPodsPerWorkload).
					TopologyAssignment(assignment.Obj()).
					Obj()).
				Obj(), now).
			AdmittedAt(true, now)
		if !cqCache.AddOrUpdateWorkload(ctx, log, wl.Obj()) {
			b.Fatalf("Failed to add Workload %s to cqCache", wlName)
		}
	}

	env.runLoop(ctx, b, pendingTemplate)
}

const (
	benchMixedBlocks           = 8
	benchMixedRacksPerBlock    = 8
	benchMixedNodesPerRack     = 8 // 512 GPU nodes total
	benchMixedGPUNodes         = benchMixedBlocks * benchMixedRacksPerBlock * benchMixedNodesPerRack
	benchMixedCPUNodes         = 64
	benchMixedWorkloads        = 512
	benchMixedWorkerPodsPerJob = 8
	benchMixedGPUResourceName  = corev1.ResourceName("nvidia.com/gpu")
	benchNonHostZones          = 4
	benchNonHostBlocksPerZone  = 8
	benchNonHostRacksPerBlock  = 8 // 256 rack domains total
	benchNonHostRacks          = benchNonHostZones * benchNonHostBlocksPerZone * benchNonHostRacksPerBlock
	benchNonHostNodesPerRack   = 4 // 1024 nodes total
	benchNonHostWorkloads      = 1024
	benchNonHostRacksPerJob    = 4
)

// BenchmarkSchedulerTASMixedFlavorJobSetsWithBoundPods measures full scheduling
// cycles on a 512-GPU-node cluster (8 blocks x 8 racks x 8 nodes, ~89% full)
// with 512 admitted JobSet workloads (1 non-TAS CPU driver PodSet + 1 TAS GPU
// worker PodSet of 8 Pods each) and no topologyName changes.
func BenchmarkSchedulerTASMixedFlavorJobSetsWithBoundPods(b *testing.B) {
	for _, residualAccounting := range []bool{true, false} {
		b.Run(fmt.Sprintf("residualAccounting=%t", residualAccounting), func(b *testing.B) {
			features.SetFeatureGatesDuringTest(b, map[featuregate.Feature]bool{
				features.TopologyAwareScheduling:  true,
				features.TASResidualPodAccounting: residualAccounting,
			})
			runSchedulerBenchMixedFlavorJobSets(b)
		})
	}
}

func runSchedulerBenchMixedFlavorJobSets(b *testing.B) {
	b.Helper()

	log := logr.Discard()
	ctx := ctrl.LoggerInto(b.Context(), log)
	now := time.Now()
	jobGVK := batchv1.SchemeGroupVersion.WithKind("Job")

	gpuTopology := utiltestingapi.MakeTopology("gpu-topology").
		Levels(utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultRackTopologyLevel, corev1.LabelHostname).
		Obj()
	cpuFlavor := utiltestingapi.MakeResourceFlavor("cpu-flavor").
		NodeLabel("pool", "cpu").
		Obj()
	gpuFlavor := utiltestingapi.MakeResourceFlavor("gpu-flavor").
		NodeLabel("pool", "gpu").
		TopologyName("gpu-topology").
		Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("cpu-flavor").Resource(corev1.ResourceCPU, "100000").Obj(),
		).
		ResourceGroup(
			*utiltestingapi.MakeFlavorQuotas("gpu-flavor").
				Resource(corev1.ResourceCPU, "100000").
				Resource(benchMixedGPUResourceName, "100000").
				Obj(),
		).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", "default").ClusterQueue("cq").Obj()

	// Size each GPU node to hold its 8 admitted GPU Pods plus 1 free GPU (~89%
	// full), so a 4-GPU pending worker PodSet fits within a rack only when bound
	// worker Pods are not double-counted.
	gpusPerNode := (benchMixedWorkloads * benchMixedWorkerPodsPerJob) / benchMixedGPUNodes
	nodeGPU := strconv.Itoa(gpusPerNode + 1)

	gpuNodes := make([]corev1.Node, benchMixedGPUNodes)
	cpuNodes := make([]corev1.Node, benchMixedCPUNodes)
	objs := make([]client.Object, 0, benchMixedGPUNodes+benchMixedCPUNodes+7)
	objs = append(objs, utiltesting.MakeNamespaceWrapper("default").Obj(), gpuTopology, cpuFlavor, gpuFlavor, cq, lq)
	for i := range benchMixedGPUNodes {
		blockIdx := i / (benchMixedRacksPerBlock * benchMixedNodesPerRack)
		rackIdx := (i / benchMixedNodesPerRack) % benchMixedRacksPerBlock
		host := fmt.Sprintf("gpu-node-%03d", i)
		gpuNodes[i] = *testingnode.MakeNode(host).
			Label("pool", "gpu").
			Label(utiltesting.DefaultBlockTopologyLevel, fmt.Sprintf("block-%02d", blockIdx)).
			Label(utiltesting.DefaultRackTopologyLevel, fmt.Sprintf("rack-%02d-%02d", blockIdx, rackIdx)).
			Label(corev1.LabelHostname, host).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:        resource.MustParse("64"),
				benchMixedGPUResourceName: resource.MustParse(nodeGPU),
				corev1.ResourcePods:       resource.MustParse("110"),
			}).
			Ready().
			Obj()
		objs = append(objs, &gpuNodes[i])
	}
	for i := range benchMixedCPUNodes {
		host := fmt.Sprintf("cpu-node-%02d", i)
		cpuNodes[i] = *testingnode.MakeNode(host).
			Label("pool", "cpu").
			Label(corev1.LabelHostname, host).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("64"),
				corev1.ResourcePods: resource.MustParse("110"),
			}).
			Ready().
			Obj()
		objs = append(objs, &cpuNodes[i])
	}

	pendingTemplate := utiltestingapi.MakeWorkload("pending-jobset", "default").
		UID("pending-jobset-uid").
		Queue("lq").
		OwnerReference(jobGVK, "pending-job", "pending-job-uid").
		PodSets(
			*utiltestingapi.MakePodSet("driver", 1).
				Request(corev1.ResourceCPU, "1").
				Obj(),
			*utiltestingapi.MakePodSet("worker", 4).
				Request(corev1.ResourceCPU, "1").
				Request(benchMixedGPUResourceName, "1").
				RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
				Obj(),
		).
		Obj()
	objs = append(objs, pendingTemplate.DeepCopy())

	env := newResidualTASBenchEnv(objs)
	cqCache := env.cqCache
	qManager := env.qManager
	cqCache.AddOrUpdateTopology(log, gpuTopology)
	cqCache.AddOrUpdateResourceFlavor(log, cpuFlavor)
	cqCache.AddOrUpdateResourceFlavor(log, gpuFlavor)
	if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
		b.Fatalf("Failed to add ClusterQueue to cqCache: %v", err)
	}
	if err := qManager.AddClusterQueue(ctx, cq); err != nil {
		b.Fatalf("Failed to add ClusterQueue to qManager: %v", err)
	}
	if err := qManager.AddLocalQueue(ctx, lq); err != nil {
		b.Fatalf("Failed to add LocalQueue to qManager: %v", err)
	}
	for i := range gpuNodes {
		cqCache.TASCache().SyncNode(&gpuNodes[i])
	}
	for i := range cpuNodes {
		cqCache.TASCache().SyncNode(&cpuNodes[i])
	}

	for i := range benchMixedWorkloads {
		wlName := fmt.Sprintf("jobset-wl-%d", i)
		jobName := fmt.Sprintf("jobset-%d", i)

		driverHost := fmt.Sprintf("cpu-node-%02d", i%benchMixedCPUNodes)
		driverPod := testingpod.MakePod(fmt.Sprintf("%s-driver-0", jobName), "default").
			UID(fmt.Sprintf("%s-driver-0-uid", jobName)).
			Annotation(kueue.WorkloadAnnotation, wlName).
			Label(constants.PodSetLabel, "driver").
			OwnerReferenceWithUID(jobName, jobGVK, jobName+"-uid").
			NodeName(driverHost).
			Request(corev1.ResourceCPU, "1")
		cqCache.TASCache().UpdateNonTASUsage(driverPod.Obj(), log)

		workerAssignment := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname})
		for p := range benchMixedWorkerPodsPerJob {
			host := fmt.Sprintf("gpu-node-%03d", (i*benchMixedWorkerPodsPerJob+p)%benchMixedGPUNodes)
			podName := fmt.Sprintf("%s-worker-%d", jobName, p)
			pod := testingpod.MakePod(podName, "default").
				UID(podName+"-uid").
				Annotation(kueue.WorkloadAnnotation, wlName).
				Label(constants.PodSetLabel, "worker").
				OwnerReferenceWithUID(jobName, jobGVK, jobName+"-uid").
				NodeSelector(corev1.LabelHostname, host).
				NodeName(host).
				Request(corev1.ResourceCPU, "1").
				Request(benchMixedGPUResourceName, "1")
			cqCache.TASCache().UpdateTASPodUsage(pod.Obj(), log)
			workerAssignment.Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{host}, 1).Obj())
		}
		wl := utiltestingapi.MakeWorkload(wlName, "default").
			UID(types.UID(wlName+"-uid")).
			Queue("lq").
			OwnerReference(jobGVK, jobName, jobName+"-uid").
			PodSets(
				*utiltestingapi.MakePodSet("driver", 1).
					Request(corev1.ResourceCPU, "1").
					Obj(),
				*utiltestingapi.MakePodSet("worker", benchMixedWorkerPodsPerJob).
					Request(corev1.ResourceCPU, "1").
					Request(benchMixedGPUResourceName, "1").
					RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
					Obj(),
			).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
				PodSets(
					utiltestingapi.MakePodSetAssignment("driver").
						Assignment(corev1.ResourceCPU, "cpu-flavor", "1").
						Count(1).
						Obj(),
					utiltestingapi.MakePodSetAssignment("worker").
						Assignment(corev1.ResourceCPU, "gpu-flavor", strconv.Itoa(benchMixedWorkerPodsPerJob)).
						Assignment(benchMixedGPUResourceName, "gpu-flavor", strconv.Itoa(benchMixedWorkerPodsPerJob)).
						Count(benchMixedWorkerPodsPerJob).
						TopologyAssignment(workerAssignment.Obj()).
						Obj(),
				).
				Obj(), now).
			AdmittedAt(true, now)
		if !cqCache.AddOrUpdateWorkload(ctx, log, wl.Obj()) {
			b.Fatalf("Failed to add Workload %s to cqCache", wlName)
		}
	}

	env.runLoop(ctx, b, pendingTemplate)
}

// BenchmarkSchedulerTASMultiLevelNonHostnameWithBoundPods measures full
// scheduling cycles on a 3-level non-hostname topology ([zone, block, rack],
// 4 zones x 8 blocks x 8 racks = 256 racks, 1,024 nodes, ~80% full) with 1,024
// admitted workloads spanning 4 racks each and no topologyName changes.
func BenchmarkSchedulerTASMultiLevelNonHostnameWithBoundPods(b *testing.B) {
	for _, residualAccounting := range []bool{true, false} {
		b.Run(fmt.Sprintf("residualAccounting=%t", residualAccounting), func(b *testing.B) {
			features.SetFeatureGatesDuringTest(b, map[featuregate.Feature]bool{
				features.TopologyAwareScheduling:  true,
				features.TASResidualPodAccounting: residualAccounting,
			})
			runSchedulerBenchMultiLevelNonHostname(b)
		})
	}
}

func runSchedulerBenchMultiLevelNonHostname(b *testing.B) {
	b.Helper()

	log := logr.Discard()
	ctx := ctrl.LoggerInto(b.Context(), log)
	now := time.Now()
	jobGVK := batchv1.SchemeGroupVersion.WithKind("Job")

	levels := []string{corev1.LabelTopologyZone, utiltesting.DefaultBlockTopologyLevel, utiltesting.DefaultRackTopologyLevel}
	topology := utiltestingapi.MakeTopology("rack-topology").
		Levels(levels...).
		Obj()
	flavor := utiltestingapi.MakeResourceFlavor("tas-flavor").TopologyName("rack-topology").Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(corev1.ResourceCPU, "100000").Obj()).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("lq", "default").ClusterQueue("cq").Obj()

	totalNodes := benchNonHostRacks * benchNonHostNodesPerRack
	// 1,024 workloads x 4 Pods / 1,024 nodes = 4 CPUs per node used out of 5 (~80% full),
	// leaving 4 free CPUs per rack so a 4-Pod pending Workload fits only when
	// bound Pods are not double-counted.
	podsPerNode := (benchNonHostWorkloads * benchNonHostRacksPerJob) / totalNodes
	nodeCPU := strconv.Itoa(podsPerNode + 1)

	nodes := make([]corev1.Node, totalNodes)
	objs := make([]client.Object, 0, totalNodes+5)
	objs = append(objs, utiltesting.MakeNamespaceWrapper("default").Obj(), topology, flavor, cq, lq)
	for i := range totalNodes {
		rackGlobal := i / benchNonHostNodesPerRack
		zoneIdx := rackGlobal / (benchNonHostBlocksPerZone * benchNonHostRacksPerBlock)
		blockIdx := (rackGlobal / benchNonHostRacksPerBlock) % benchNonHostBlocksPerZone
		rackIdx := rackGlobal % benchNonHostRacksPerBlock
		host := fmt.Sprintf("node-%04d", i)
		nodes[i] = *testingnode.MakeNode(host).
			Label(corev1.LabelTopologyZone, fmt.Sprintf("zone-%d", zoneIdx)).
			Label(utiltesting.DefaultBlockTopologyLevel, fmt.Sprintf("block-%d-%d", zoneIdx, blockIdx)).
			Label(utiltesting.DefaultRackTopologyLevel, fmt.Sprintf("rack-%d-%d-%d", zoneIdx, blockIdx, rackIdx)).
			Label(corev1.LabelHostname, host).
			StatusAllocatable(corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse(nodeCPU),
				corev1.ResourcePods: resource.MustParse("110"),
			}).
			Ready().
			Obj()
		objs = append(objs, &nodes[i])
	}

	pendingTemplate := utiltestingapi.MakeWorkload("pending-rack-wl", "default").
		UID("pending-rack-wl-uid").
		Queue("lq").
		OwnerReference(jobGVK, "pending-rack-job", "pending-rack-job-uid").
		PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, 4).
			Request(corev1.ResourceCPU, "1").
			RequiredTopologyRequest(utiltesting.DefaultRackTopologyLevel).
			Obj()).
		Obj()
	objs = append(objs, pendingTemplate.DeepCopy())

	env := newResidualTASBenchEnv(objs)
	cqCache := env.cqCache
	qManager := env.qManager
	cqCache.AddOrUpdateTopology(log, topology)
	cqCache.AddOrUpdateResourceFlavor(log, flavor)
	if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
		b.Fatalf("Failed to add ClusterQueue to cqCache: %v", err)
	}
	if err := qManager.AddClusterQueue(ctx, cq); err != nil {
		b.Fatalf("Failed to add ClusterQueue to qManager: %v", err)
	}
	if err := qManager.AddLocalQueue(ctx, lq); err != nil {
		b.Fatalf("Failed to add LocalQueue to qManager: %v", err)
	}
	for i := range nodes {
		cqCache.TASCache().SyncNode(&nodes[i])
	}

	for i := range benchNonHostWorkloads {
		wlName := fmt.Sprintf("rack-wl-%d", i)
		jobName := fmt.Sprintf("rack-job-%d", i)
		assignment := utiltestingapi.MakeTopologyAssignment(levels)
		for p := range benchNonHostRacksPerJob {
			rackGlobal := (i*benchNonHostRacksPerJob + p) % benchNonHostRacks
			zoneIdx := rackGlobal / (benchNonHostBlocksPerZone * benchNonHostRacksPerBlock)
			blockIdx := (rackGlobal / benchNonHostRacksPerBlock) % benchNonHostBlocksPerZone
			rackIdx := rackGlobal % benchNonHostRacksPerBlock
			nodeIdx := rackGlobal*benchNonHostNodesPerRack + (i+p)%benchNonHostNodesPerRack
			host := fmt.Sprintf("node-%04d", nodeIdx)
			podName := fmt.Sprintf("%s-%d", jobName, p)
			pod := testingpod.MakePod(podName, "default").
				UID(podName+"-uid").
				Annotation(kueue.WorkloadAnnotation, wlName).
				Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
				OwnerReferenceWithUID(jobName, jobGVK, jobName+"-uid").
				NodeName(host).
				Request(corev1.ResourceCPU, "1")
			cqCache.TASCache().UpdateTASPodUsage(pod.Obj(), log)
			assignment.Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{
				fmt.Sprintf("zone-%d", zoneIdx),
				fmt.Sprintf("block-%d-%d", zoneIdx, blockIdx),
				fmt.Sprintf("rack-%d-%d-%d", zoneIdx, blockIdx, rackIdx),
			}, 1).Obj())
		}
		wl := utiltestingapi.MakeWorkload(wlName, "default").
			UID(types.UID(wlName+"-uid")).
			Queue("lq").
			OwnerReference(jobGVK, jobName, jobName+"-uid").
			PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, benchNonHostRacksPerJob).
				Request(corev1.ResourceCPU, "1").
				RequiredTopologyRequest(utiltesting.DefaultBlockTopologyLevel).
				Obj()).
			ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
					Assignment(corev1.ResourceCPU, "tas-flavor", strconv.Itoa(benchNonHostRacksPerJob)).
					Count(benchNonHostRacksPerJob).
					TopologyAssignment(assignment.Obj()).
					Obj()).
				Obj(), now).
			AdmittedAt(true, now)
		if !cqCache.AddOrUpdateWorkload(ctx, log, wl.Obj()) {
			b.Fatalf("Failed to add Workload %s to cqCache", wlName)
		}
	}

	env.runLoop(ctx, b, pendingTemplate)
}
