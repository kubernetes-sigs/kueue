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

// The create events seen on startup count a ConcurrentAdmission Parent under the label values of the Parent Workload, which differ from those of its Variants.
// No later update of the Parent follows, so only the create events record its label values.
func TestWorkloadCreateCountsConcurrentAdmissionParentUnderItsLabels(t *testing.T) {
	cases := map[string]struct {
		parentFinished bool
	}{
		"pending Parent": {},
		// The Parent finished, while the status update of a Variant is still missing.
		"finished Parent": {parentFinished: true},
	}
	for name, tc := range cases {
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
			lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
			setupLocalQueue(ctx, t, cl, queues, lq, false)

			for name, team := range map[string]string{"parent-0": "a", "parent-1": "b"} {
				variant := utiltestingapi.MakeWorkload(name, "ns").
					Queue("lq").
					Label("team", team).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
					Request(corev1.ResourceCPU, "1").
					Obj()
				r.handleCreate(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: variant})
			}
			parent := utiltestingapi.MakeWorkload("parent", "ns").
				Queue("lq").
				Label("team", "c").
				Label(controllerconstants.ConcurrentAdmissionParentLabelKey, "true").
				Request(corev1.ResourceCPU, "1")
			if tc.parentFinished {
				parent.Finished()
			}
			r.handleCreate(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: parent.Obj()})

			// The ClusterQueue is not active in the scheduler cache, so its pending workloads count as inadmissible.
			want := map[string]float64{metrics.PendingStatusInadmissible + "/c": 1}
			for gaugeName, points := range map[string][]testingmetrics.MetricDataPoint{
				"ClusterQueue": testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name}),
				"LocalQueue":   testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{"name": lq.Name, "namespace": lq.Namespace}),
			} {
				got := make(map[string]float64)
				for _, point := range points {
					got[point.Labels["status"]+"/"+point.Labels["custom_team"]] = point.Value
				}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("%s pending workload series (-want,+got):\n%s", gaugeName, diff)
				}
			}
		})
	}
}

// An update that turns a queued Workload into a ConcurrentAdmission Parent in another LocalQueue keeps its label values.
// Its Variants, created afterwards with other label values, count under the label values of the Parent.
func TestWorkloadUpdateIntoConcurrentAdmissionParentKeepsItsLabels(t *testing.T) {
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
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue(cq.Name).Obj()
	setupLocalQueue(ctx, t, cl, queues, lq, false)
	otherLQ := utiltestingapi.MakeLocalQueue("other-lq", "ns").ClusterQueue(cq.Name).Obj()
	setupLocalQueue(ctx, t, cl, queues, otherLQ, false)

	queued := utiltestingapi.MakeWorkload("parent", "ns").
		Queue("other-lq").
		Label("team", "c").
		Request(corev1.ResourceCPU, "1").
		Obj()
	r.handleCreate(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: queued})
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		Queue("lq").
		Label("team", "c").
		Label(controllerconstants.ConcurrentAdmissionParentLabelKey, "true").
		Request(corev1.ResourceCPU, "1").
		Obj()
	r.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: queued, ObjectNew: parent})
	for name, team := range map[string]string{"parent-0": "a", "parent-1": "b"} {
		variant := utiltestingapi.MakeWorkload(name, "ns").
			Queue("lq").
			Label("team", team).
			ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
			Request(corev1.ResourceCPU, "1").
			Obj()
		r.handleCreate(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: variant})
	}

	// The ClusterQueue is not active in the scheduler cache, so its pending workloads count as inadmissible.
	for gaugeName, tc := range map[string]struct {
		points []testingmetrics.MetricDataPoint
		want   map[string]float64
	}{
		"ClusterQueue": {
			points: testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name}),
			want:   map[string]float64{metrics.PendingStatusInadmissible + "/c": 1},
		},
		"LocalQueue": {
			points: testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{"name": lq.Name, "namespace": lq.Namespace}),
			want:   map[string]float64{metrics.PendingStatusInadmissible + "/c": 1},
		},
		"other LocalQueue": {
			points: testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{"name": otherLQ.Name, "namespace": otherLQ.Namespace}),
			want:   map[string]float64{},
		},
	} {
		got := make(map[string]float64)
		for _, point := range tc.points {
			got[point.Labels["status"]+"/"+point.Labels["custom_team"]] = point.Value
		}
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("%s pending workload series (-want,+got):\n%s", gaugeName, diff)
		}
	}
}
