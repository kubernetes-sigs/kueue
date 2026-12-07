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
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestClassicalAFSPrunesQueueAfterReclaim(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ClassicalPreemptionCandidateOrderCache, true)
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	preemption := kueue.ClusterQueuePreemption{
		WithinClusterQueue:  kueue.PreemptionPolicyLowerPriority,
		ReclaimWithinCohort: kueue.PreemptionPolicyAny,
	}
	f := newStrategyFixture(ctx, t, log, strategyFixtureCfg{
		flavors: []*kueue.ResourceFlavor{utiltestingapi.MakeResourceFlavor("default").Obj()},
		clusterQueues: []*kueue.ClusterQueue{
			utiltestingapi.MakeClusterQueue("a").Cohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "4").Obj()).
				Preemption(preemption).Obj(),
			utiltestingapi.MakeClusterQueue("b").Cohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "1").Obj()).
				Preemption(preemption).Obj(),
			utiltestingapi.MakeClusterQueue("c").Cohort("cohort").
				ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "0").Obj()).
				Preemption(preemption).Obj(),
		},
		admitted: []kueue.Workload{
			*utiltestingapi.MakeWorkload("b1", "").Queue("b1").Request(corev1.ResourceCPU, "1").
				Priority(1).SimpleReserveQuota("b", "default", now).Obj(),
			*utiltestingapi.MakeWorkload("b2", "").Queue("b2").Request(corev1.ResourceCPU, "1").
				Priority(2).SimpleReserveQuota("b", "default", now).Obj(),
			*utiltestingapi.MakeWorkload("c1", "").Queue("c1").Request(corev1.ResourceCPU, "1").
				Priority(3).SimpleReserveQuota("c", "default", now).Obj(),
			*utiltestingapi.MakeWorkload("c2", "").Queue("c2").Request(corev1.ResourceCPU, "1").
				Priority(4).SimpleReserveQuota("c", "default", now).Obj(),
		},
		incoming: utiltestingapi.MakeWorkload("in", "").Request(corev1.ResourceCPU, "3").Priority(100).Obj(),
		targetCQ: "a",
		now:      now,
	})
	f.preemptor.enabledAfs = true
	for _, name := range []string{"b", "c"} {
		for _, w := range f.snapshot.ClusterQueue(kueue.ClusterQueueReference(name)).Workloads {
			usage := float64(10)
			w.LocalQueueFSUsage = &usage
		}
	}
	var got []string
	for strategy := range classicalPreemptionStrategy(ctx, f.preemptor, f.pCtx) {
		for target := range strategy.candidates {
			got = append(got, target.WorkloadInfo.Obj.Name)
		}
		break
	}
	if want := []string{"b1", "c1", "c2"}; !slices.Equal(got, want) {
		t.Errorf("candidates = %v, want %v", got, want)
	}
}
