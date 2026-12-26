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
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/cache/hierarchy"
	kueuemetrics "sigs.k8s.io/kueue/pkg/metrics"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	metricstesting "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

// TestInfoMetricsFollowTree applies random changes to the Cohorts and
// ClusterQueues, and after each one compares the info metrics with the tree.
func TestInfoMetricsFollowTree(t *testing.T) {
	_, log := utiltesting.ContextWithLog(t)
	for seed := range int64(200) {
		rng := rand.New(rand.NewSource(seed))
		kueuemetrics.InitMetricVectors(nil)
		ctx := t.Context()
		cache := New(utiltesting.NewFakeClient())
		cohortName := func() kueue.CohortReference {
			if i := rng.Intn(7); i > 0 {
				return kueue.CohortReference(fmt.Sprintf("c%d", i))
			}
			return ""
		}
		for step := range 40 {
			var op string
			switch rng.Intn(6) {
			case 0, 1, 2:
				name, parent := cohortName(), cohortName()
				if name == "" || name == parent {
					continue
				}
				op = fmt.Sprintf("set cohort %s parent %q", name, parent)
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort(name).Parent(parent).Obj()); err != nil && !errors.Is(err, ErrCohortHasCycle) {
					t.Fatal(err)
				}
			case 3:
				name := cohortName()
				op = fmt.Sprintf("delete cohort %s", name)
				cache.DeleteCohort(name)
			case 4:
				cq := utiltestingapi.MakeClusterQueue(fmt.Sprintf("q%d", rng.Intn(5))).Cohort(cohortName()).Obj()
				op = fmt.Sprintf("set clusterQueue %s cohort %q", cq.Name, cq.Spec.CohortName)
				if cache.hm.ClusterQueue(kueue.ClusterQueueReference(cq.Name)) == nil {
					_ = cache.AddClusterQueue(ctx, cq)
				} else {
					_ = cache.UpdateClusterQueue(log, cq)
				}
			case 5:
				cq := utiltestingapi.MakeClusterQueue(fmt.Sprintf("q%d", rng.Intn(5))).Obj()
				op = "delete clusterQueue " + cq.Name
				cache.DeleteClusterQueue(cq)
			}

			check := func(kind, name string, vec *prometheus.GaugeVec, label string, exists, mayBeMissing bool, parent, root kueue.CohortReference) {
				t.Helper()
				got := metricstesting.CollectFilteredGaugeVec(vec, map[string]string{label: name})
				if len(got) == 0 && (!exists || mayBeMissing) {
					return
				}
				if !exists || len(got) != 1 || got[0].Labels["parent_cohort"] != string(parent) || got[0].Labels["root_cohort"] != string(root) {
					t.Errorf("seed %d step %d (%s): %s %s exists=%t parent=%q root=%q, but the metric is %v", seed, step, op, kind, name, exists, parent, root, got)
				}
			}
			for i := 1; i < 7; i++ {
				name := fmt.Sprintf("c%d", i)
				ch := cache.hm.Cohort(kueue.CohortReference(name))
				if ch == nil {
					check("cohort", name, kueuemetrics.CohortInfo, "cohort", false, false, "", "")
				} else if !hierarchy.HasCycle(ch) {
					var parent kueue.CohortReference
					if ch.HasParent() {
						parent = ch.Parent().Name
					}
					// Cohorts without an API object are not always reported.
					check("cohort", name, kueuemetrics.CohortInfo, "cohort", true, !ch.IsExplicit(), parent, ch.getRootUnsafe().Name)
				}
			}
			for i := range 5 {
				name := fmt.Sprintf("q%d", i)
				cq := cache.hm.ClusterQueue(kueue.ClusterQueueReference(name))
				switch {
				case cq == nil:
					check("clusterQueue", name, kueuemetrics.ClusterQueueInfo, "cluster_queue", false, false, "", "")
				case !cq.HasParent():
					check("clusterQueue", name, kueuemetrics.ClusterQueueInfo, "cluster_queue", true, false, "", "")
				case !hierarchy.HasCycle(cq.Parent()):
					check("clusterQueue", name, kueuemetrics.ClusterQueueInfo, "cluster_queue", true, false, cq.Parent().Name, cq.Parent().getRootUnsafe().Name)
				}
			}
		}
	}
	kueuemetrics.InitMetricVectors(nil)
}

// BenchmarkAddOrUpdateCohortUnchanged measures the update that each ClusterQueue
// status change triggers for the ancestors of the ClusterQueue.
func BenchmarkAddOrUpdateCohortUnchanged(b *testing.B) {
	for _, cqs := range []int{100, 500, 1000} {
		b.Run(fmt.Sprintf("clusterQueues=%d", cqs), func(b *testing.B) {
			kueuemetrics.InitMetricVectors(nil)
			b.Cleanup(func() { kueuemetrics.InitMetricVectors(nil) })
			cache := New(utiltesting.NewFakeClient())
			child := utiltestingapi.MakeCohort("child0").Parent("root").Obj()
			for i := range 5 {
				if err := cache.AddOrUpdateCohort(utiltestingapi.MakeCohort(kueue.CohortReference(fmt.Sprintf("child%d", i))).Parent("root").Obj()); err != nil {
					b.Fatal(err)
				}
			}
			for i := range cqs {
				cq := utiltestingapi.MakeClusterQueue(fmt.Sprintf("cq%d", i)).
					Cohort(kueue.CohortReference(fmt.Sprintf("child%d", i%5))).
					ResourceGroup(*utiltestingapi.MakeFlavorQuotas("default").Resource(corev1.ResourceCPU, "10").Obj()).
					Obj()
				if err := cache.AddClusterQueue(b.Context(), cq); err != nil {
					b.Fatal(err)
				}
			}
			for b.Loop() {
				if err := cache.AddOrUpdateCohort(child); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
