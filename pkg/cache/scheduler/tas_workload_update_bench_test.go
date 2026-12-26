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
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/component-base/featuregate"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/constants"
	coreindexer "sigs.k8s.io/kueue/pkg/controller/core/indexer"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
)

const (
	benchUpdateNodes       = 100
	benchUpdatePodsPerNode = 100
	benchUpdatePods        = benchUpdateNodes * benchUpdatePodsPerNode
)

// BenchmarkUpdateTASWorkloadWithBoundPods measures an update of one admitted
// TAS Workload with 10k bound Pods.
func BenchmarkUpdateTASWorkloadWithBoundPods(b *testing.B) {
	for _, residualAccounting := range []bool{true, false} {
		b.Run(fmt.Sprintf("residualAccounting=%t", residualAccounting), func(b *testing.B) {
			features.SetFeatureGatesDuringTest(b, map[featuregate.Feature]bool{
				features.TopologyAwareScheduling:  true,
				features.TASResidualPodAccounting: residualAccounting,
			})
			ctx := b.Context()
			log := logr.Discard()
			now := time.Now()
			jobGVK := batchv1.SchemeGroupVersion.WithKind("Job")

			cl := utiltesting.NewClientBuilder().
				WithIndex(&corev1.LimitRange{}, coreindexer.LimitRangeHasContainerOrPodType, coreindexer.IndexLimitRangeHasContainerOrPodType).
				Build()
			cache := New(cl)
			cache.AddOrUpdateTopology(log, utiltestingapi.MakeDefaultOneLevelTopology("topology"))
			cache.AddOrUpdateResourceFlavor(log, utiltestingapi.MakeResourceFlavor("tas-flavor").TopologyName("topology").Obj())
			cq := utiltestingapi.MakeClusterQueue("cq").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-flavor").Resource(corev1.ResourceCPU, "100000").Obj()).
				Obj()
			if err := cache.AddClusterQueue(ctx, cq); err != nil {
				b.Fatalf("Failed to add ClusterQueue: %v", err)
			}

			assignment := utiltestingapi.MakeTopologyAssignment([]string{corev1.LabelHostname})
			for n := range benchUpdateNodes {
				host := fmt.Sprintf("node-%03d", n)
				assignment.Domain(utiltestingapi.MakeTopologyDomainAssignment([]string{host}, benchUpdatePodsPerNode).Obj())
				for p := range benchUpdatePodsPerNode {
					podName := fmt.Sprintf("job-%d", n*benchUpdatePodsPerNode+p)
					pod := testingpod.MakePod(podName, "default").
						UID(podName+"-uid").
						Annotation(kueue.WorkloadAnnotation, "wl").
						Label(constants.PodSetLabel, string(kueue.DefaultPodSetName)).
						OwnerReferenceWithUID("job", jobGVK, "job-uid").
						NodeSelector(corev1.LabelHostname, host).
						NodeName(host).
						Request(corev1.ResourceCPU, "1").
						Obj()
					cache.tasCache.UpdateTASPodUsage(pod, log)
				}
			}
			wl := utiltestingapi.MakeWorkload("wl", "default").
				UID("wl-uid").
				OwnerReference(jobGVK, "job", "job-uid").
				PodSets(*utiltestingapi.MakePodSet(kueue.DefaultPodSetName, benchUpdatePods).
					Request(corev1.ResourceCPU, "1").
					RequiredTopologyRequest(corev1.LabelHostname).
					Obj()).
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").
					PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).
						Assignment(corev1.ResourceCPU, "tas-flavor", strconv.Itoa(benchUpdatePods)).
						Count(benchUpdatePods).
						TopologyAssignment(assignment.Obj()).
						Obj()).
					Obj(), now).
				AdmittedAt(true, now).
				Obj()
			if !cache.AddOrUpdateWorkload(ctx, log, wl) {
				b.Fatal("Failed to add Workload")
			}
			if usage, _ := cache.tasCache.unreservedTASUsageAndPods(); len(usage) != 0 {
				b.Fatalf("Bound Pods are residual before the benchmark: %v", usage)
			}

			b.ReportAllocs()
			for b.Loop() {
				if !cache.AddOrUpdateWorkload(ctx, log, wl) {
					b.Fatal("Failed to update Workload")
				}
			}
		})
	}
}
