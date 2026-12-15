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
	pendingKey := workload.Key(pendingTemplate)
	objs = append(objs, pendingTemplate.DeepCopy())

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

	scheduler := New(qManager, cqCache, cl, recorder, WithPreemptionExpectations(expStore))
	var wg sync.WaitGroup
	scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
		func() { wg.Add(1) },
		func() { wg.Done() },
	))

	if err := qManager.AddOrUpdateWorkload(ctx, log, pendingTemplate.DeepCopy()); err != nil {
		b.Fatalf("Failed to enqueue pending Workload: %v", err)
	}

	b.ReportAllocs()
	for b.Loop() {
		sig := scheduler.schedule(ctx)
		b.StopTimer()
		wg.Wait()
		removed, err := cqCache.ForgetWorkload(log, pendingTemplate)
		if err != nil {
			b.Fatalf("Failed to forget pending Workload from cqCache: %v", err)
		}
		if sig != wait.KeepGoing || removed == nil {
			b.Fatalf("Expected pending Workload to be admitted, got signal=%v admitted=%t", sig, removed != nil)
		}
		qManager.DeleteWorkload(log, pendingKey)
		if err := qManager.AddOrUpdateWorkload(ctx, log, pendingTemplate.DeepCopy()); err != nil {
			b.Fatalf("Failed to re-enqueue pending Workload: %v", err)
		}
		recorder.RecordedEvents = recorder.RecordedEvents[:0]
		b.StartTimer()
	}
}
