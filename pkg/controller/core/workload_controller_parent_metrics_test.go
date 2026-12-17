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

package core

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	controllerconstants "sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

// The create and update events count a ConcurrentAdmission Parent under the label values of the Parent Workload, which differ from those of its Variants.
// On startup no later update of the Parent follows its create event, so the create event alone must record its label values, also for a finished Parent whose Variant status update is still missing.
// An update that turns a queued Workload into a Parent in another LocalQueue must keep them too.
func TestWorkloadEventsCountConcurrentAdmissionParentUnderItsLabels(t *testing.T) {
	variant := utiltestingapi.MakeWorkload("", "ns").
		Queue("lq").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1")
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		Queue("lq").
		Label("team", "c").
		Label(controllerconstants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1")
	queued := utiltestingapi.MakeWorkload("parent", "ns").Queue("other-lq").Label("team", "c").Request(corev1.ResourceCPU, "1").Obj()
	// wlEvent is a create event of wl, or an update event from old to wl when old is set.
	type wlEvent struct{ old, wl *kueue.Workload }
	cases := map[string][]wlEvent{
		"pending Parent created after its Variants": {
			{wl: variant.Clone().Name("parent-0").Label("team", "a").Obj()},
			{wl: variant.Clone().Name("parent-1").Label("team", "b").Obj()},
			{wl: parent.Clone().Obj()},
		},
		"finished Parent created after its Variants": {
			{wl: variant.Clone().Name("parent-0").Label("team", "a").Obj()},
			{wl: variant.Clone().Name("parent-1").Label("team", "b").Obj()},
			{wl: parent.Clone().Finished().Obj()},
		},
		"queued Workload updated into a Parent in another LocalQueue": {
			{wl: queued},
			{old: queued, wl: parent.Clone().Obj()},
			{wl: variant.Clone().Name("parent-0").Label("team", "a").Obj()},
			{wl: variant.Clone().Name("parent-1").Label("team", "b").Obj()},
		},
	}
	for name, events := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			customLabels := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
			})
			ctx, _ := utiltesting.ContextWithLog(t)
			cl := utiltesting.NewClientBuilder().Build()
			cache := schdcache.New(cl)
			queues := qcache.NewManagerForUnitTests(cl, cache,
				qcache.WithCustomLabels(customLabels), qcache.WithPreemptionExpectations(preemptexpectations.New()))
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{})
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			setupClusterQueue(ctx, t, cl, queues, cache, cq, false)
			for _, lqName := range []string{"lq", "other-lq"} {
				setupLocalQueue(ctx, t, cl, queues, utiltestingapi.MakeLocalQueue(lqName, "ns").ClusterQueue(cq.Name).Obj(), false)
			}
			for _, e := range events {
				if e.old == nil {
					r.handleCreate(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: e.wl})
				} else {
					r.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: e.old, ObjectNew: e.wl})
				}
			}

			// The ClusterQueue is not active in the scheduler cache, so its pending workloads count as inadmissible.
			counted := map[string]float64{metrics.PendingStatusInadmissible + "/c": 1}
			for gaugeName, tc := range map[string]struct {
				points []testingmetrics.MetricDataPoint
				want   map[string]float64
			}{
				"ClusterQueue":     {testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name}), counted},
				"LocalQueue":       {testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{"name": "lq"}), counted},
				"other LocalQueue": {testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{"name": "other-lq"}), map[string]float64{}},
			} {
				got := make(map[string]float64)
				for _, point := range tc.points {
					got[point.Labels["status"]+"/"+point.Labels["custom_team"]] = point.Value
				}
				if diff := cmp.Diff(tc.want, got); diff != "" {
					t.Errorf("%s pending workload series (-want,+got):\n%s", gaugeName, diff)
				}
			}
		})
	}
}
