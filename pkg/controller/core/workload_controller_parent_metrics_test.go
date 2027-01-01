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
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

// The create and update events count a ConcurrentAdmission Parent under the label values of the Parent Workload, which differ from those of its Variants.
// On startup the create event may be the only event of the Parent, so it alone must record its label values, also for a finished Parent whose Variant status update is still missing.
// An update that turns a queued Workload into a Parent in another LocalQueue must keep them too.
func TestWorkloadEventsCountConcurrentAdmissionParentUnderItsLabels(t *testing.T) {
	variant := utiltestingapi.MakeWorkload("", "ns").
		Queue("lq").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "parent-uid").
		Request(corev1.ResourceCPU, "1")
	parent := utiltestingapi.MakeWorkload("parent", "ns").
		UID("parent-uid").
		ParentVariant().
		Queue("lq").
		Label("team", "c").
		Request(corev1.ResourceCPU, "1")
	demoted := utiltestingapi.MakeWorkload("parent", "ns").UID("parent-uid").Queue("lq").Label("team", "c").Request(corev1.ResourceCPU, "1")
	queued := utiltestingapi.MakeWorkload("parent", "ns").UID("parent-uid").Queue("other-lq").Label("team", "c").Request(corev1.ResourceCPU, "1").Obj()
	// wlEvent is a create event of wl, an update event from old to wl when old is set, or a delete event of wl when deleted is set.
	type wlEvent struct {
		old, wl *kueue.Workload
		deleted bool
	}
	// The ClusterQueue is not active in the scheduler cache, so its pending workloads count as inadmissible.
	countedUnderParent := map[string]float64{metrics.PendingStatusInadmissible + "/c": 1}
	cases := map[string]struct {
		events []wlEvent
		// want are the pending workload series of the ClusterQueue and of "lq", which holds the Variants.
		want map[string]float64
	}{
		"pending Parent created after its Variants": {
			events: []wlEvent{
				{wl: variant.Clone().Name("parent-0").Label("team", "a").Obj()},
				{wl: variant.Clone().Name("parent-1").Label("team", "b").Obj()},
				{wl: parent.Clone().Obj()},
			},
			want: countedUnderParent,
		},
		"finished Parent created after its Variants": {
			events: []wlEvent{
				{wl: variant.Clone().Name("parent-0").Label("team", "a").Obj()},
				{wl: variant.Clone().Name("parent-1").Label("team", "b").Obj()},
				{wl: parent.Clone().Finished().Obj()},
			},
			want: countedUnderParent,
		},
		"queued Workload updated into a Parent in another LocalQueue": {
			events: []wlEvent{
				{wl: queued},
				{old: queued, wl: parent.Clone().Obj()},
				{wl: variant.Clone().Name("parent-0").Label("team", "a").Obj()},
				{wl: variant.Clone().Name("parent-1").Label("team", "b").Obj()},
			},
			want: countedUnderParent,
		},
		// Disabling ConcurrentAdmission for the ClusterQueue removes the Parent marker before it deletes the Variants.
		// The former Parent then counts as a regular Workload, and its Variants count as those of a deleted Parent.
		"Parent that lost its marker while its Variants are pending": {
			events: []wlEvent{
				{wl: parent.Clone().Obj()},
				{wl: variant.Clone().Name("parent-0").Label("team", "a").Obj()},
				{wl: variant.Clone().Name("parent-1").Label("team", "b").Obj()},
				{old: parent.Clone().Obj(), wl: demoted.Clone().Obj()},
			},
			want: map[string]float64{
				metrics.PendingStatusInadmissible + "/c":                                   1,
				metrics.PendingStatusInadmissible + "/" + config.UntrackedCustomLabelValue: 1,
			},
		},
		"former Parent relabeled while its Variants are pending": {
			events: []wlEvent{
				{wl: parent.Clone().Obj()},
				{wl: variant.Clone().Name("parent-0").Label("team", "a").Obj()},
				{wl: variant.Clone().Name("parent-1").Label("team", "b").Obj()},
				{old: parent.Clone().Obj(), wl: demoted.Clone().Obj()},
				{old: demoted.Clone().Obj(), wl: demoted.Clone().Label("team", "b").Obj()},
			},
			want: map[string]float64{
				metrics.PendingStatusInadmissible + "/b":                                   1,
				metrics.PendingStatusInadmissible + "/" + config.UntrackedCustomLabelValue: 1,
			},
		},
		// The delete event forgets the label values of the Parent, so its remaining Variants count under those of a Workload without the custom labels.
		"pending Parent deleted before its Variants": {
			events: []wlEvent{
				{wl: parent.Clone().Obj()},
				{wl: variant.Clone().Name("parent-0").Label("team", "a").Obj()},
				{wl: variant.Clone().Name("parent-1").Label("team", "b").Obj()},
				{wl: parent.Clone().Obj(), deleted: true},
			},
			want: map[string]float64{metrics.PendingStatusInadmissible + "/" + config.UntrackedCustomLabelValue: 1},
		},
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
			preemptionExpectations := preemptexpectations.New()
			queues := qcache.NewManagerForUnitTests(cl, cache,
				qcache.WithCustomLabels(customLabels), qcache.WithPreemptionExpectations(preemptionExpectations))
			r := NewWorkloadReconciler(cl, queues, cache, &utiltesting.EventRecorder{}, WithPreemptionExpectations(preemptionExpectations))
			cq := utiltestingapi.MakeClusterQueue("cq").Obj()
			setupClusterQueue(ctx, t, cl, queues, cache, cq, false)
			for _, lqName := range []string{"lq", "other-lq"} {
				setupLocalQueue(ctx, t, cl, queues, utiltestingapi.MakeLocalQueue(lqName, "ns").ClusterQueue(cq.Name).Obj(), false)
			}
			for _, e := range tc.events {
				switch {
				case e.deleted:
					r.handleDelete(ctx, event.TypedDeleteEvent[*kueue.Workload]{Object: e.wl})
				case e.old != nil:
					r.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{ObjectOld: e.old, ObjectNew: e.wl})
				default:
					r.handleCreate(ctx, event.TypedCreateEvent[*kueue.Workload]{Object: e.wl})
				}
			}

			for gaugeName, series := range map[string]struct {
				points []testingmetrics.MetricDataPoint
				want   map[string]float64
			}{
				"ClusterQueue":     {testingmetrics.CollectFilteredGaugeVec(metrics.PendingWorkloads, map[string]string{"cluster_queue": cq.Name}), tc.want},
				"LocalQueue":       {testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{"name": "lq"}), tc.want},
				"other LocalQueue": {testingmetrics.CollectFilteredGaugeVec(metrics.LocalQueuePendingWorkloads, map[string]string{"name": "other-lq"}), map[string]float64{}},
			} {
				got := make(map[string]float64)
				for _, point := range series.points {
					got[point.Labels["status"]+"/"+point.Labels["custom_team"]] = point.Value
				}
				if diff := cmp.Diff(series.want, got); diff != "" {
					t.Errorf("%s pending workload series (-want,+got):\n%s", gaugeName, diff)
				}
			}
		})
	}
}
