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
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	"sigs.k8s.io/kueue/pkg/metrics"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	testingmetrics "sigs.k8s.io/kueue/pkg/util/testing/metrics"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
)

func TestReplacedSliceExecutionTimeMetric(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admission := utiltestingapi.MakeAdmission("cq").Obj()
	replaced := utiltestingapi.MakeWorkload("old", "ns").
		ReserveQuotaAt(admission, now.Add(-50*time.Second)).
		AdmittedAt(true, now.Add(-50*time.Second)).
		Condition(metav1.Condition{
			Type:               kueue.WorkloadFinished,
			Status:             metav1.ConditionTrue,
			Reason:             kueue.WorkloadSliceReplaced,
			LastTransitionTime: metav1.NewTime(now),
		}).Obj()
	type histogramResult struct {
		Count uint64
		Sum   float64
	}
	cases := map[string]struct {
		final *kueue.Workload
		want  histogramResult
	}{
		"admitted replacement": {
			final: utiltestingapi.MakeWorkload("new", "ns").
				ReserveQuotaAt(admission, now).
				PastAdmittedTime(50).
				AdmittedAt(true, now).
				FinishedAt(now.Add(30 * time.Second)).Obj(),
			want: histogramResult{Count: 1, Sum: 80},
		},
		"replacement finished before admission": {
			final: utiltestingapi.MakeWorkload("new", "ns").
				ReserveQuotaAt(admission, now).
				PastAdmittedTime(50).
				FinishedAt(now.Add(30 * time.Second)).Obj(),
			want: histogramResult{Count: 1, Sum: 50},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			metrics.ClearClusterQueueMetrics("cq")
			t.Cleanup(func() { metrics.ClearClusterQueueMetrics("cq") })

			reconciler := &WorkloadReconciler{cache: schdcache.New(nil)}
			reconciler.reportFinishedWorkload(logr.Discard(), replaced)
			reconciler.reportFinishedWorkload(logr.Discard(), tc.final)

			observer, err := metrics.ExecutionTimeSeconds.GetMetricWithLabelValues("cq", "", "standalone")
			if err != nil {
				t.Fatalf("Get execution time metric: %v", err)
			}
			var metric dto.Metric
			if err := observer.(prometheus.Metric).Write(&metric); err != nil {
				t.Fatalf("Read execution time metric: %v", err)
			}
			got := histogramResult{Count: metric.GetHistogram().GetSampleCount(), Sum: metric.GetHistogram().GetSampleSum()}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Execution time metric (-want +got):\n%s", diff)
			}
		})
	}
}

// The LocalQueue delete event clears the LocalQueue metrics, so a Workload event
// handled after it must not record them again. The ClusterQueue metric shows that
// the event reached the code that records both.
func TestWorkloadMetricsAfterLocalQueueDeletion(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	admitted := utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
		ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
		AdmittedAt(true, now)
	cases := map[string]struct {
		// oldWorkload, when set, makes the test handle an update event from it to workload.
		oldWorkload        *kueue.Workload
		workload           *kueue.Workload
		clusterQueueMetric *prometheus.CounterVec
		localQueueMetric   *prometheus.CounterVec
	}{
		"admitted": {
			workload: utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").
				ReserveQuotaAt(utiltestingapi.MakeAdmission("cq").Obj(), now).
				Obj(),
			clusterQueueMetric: metrics.AdmittedWorkloadsTotal,
			localQueueMetric:   metrics.LocalQueueAdmittedWorkloadsTotal,
		},
		"finished": {
			oldWorkload:        admitted.Clone().Obj(),
			workload:           admitted.Clone().FinishedAt(now).Obj(),
			clusterQueueMetric: metrics.FinishedWorkloadsTotal,
			localQueueMetric:   metrics.LocalQueueFinishedWorkloadsTotal,
		},
		"deactivated": {
			workload:           admitted.Clone().Active(false).Obj(),
			clusterQueueMetric: metrics.EvictedWorkloadsTotal,
			localQueueMetric:   metrics.LocalQueueEvictedWorkloadsTotal,
		},
	}
	for name, tc := range cases {
		for _, deleteLocalQueue := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, LocalQueue deleted=%t", name, deleteLocalQueue), func(t *testing.T) {
				ctx, _ := utiltesting.ContextWithLog(t)
				lqRef := metrics.LocalQueueReference{Name: "lq", Namespace: "ns"}
				metrics.ClearClusterQueueMetrics("cq")
				metrics.ClearLocalQueueMetrics(lqRef)
				t.Cleanup(func() {
					metrics.ClearClusterQueueMetrics("cq")
					metrics.ClearLocalQueueMetrics(lqRef)
				})

				wl := tc.workload.DeepCopy()
				cq := utiltestingapi.MakeClusterQueue("cq").Active(metav1.ConditionTrue).Obj()
				lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()
				cl := utiltesting.NewClientBuilder().
					WithObjects(cq, wl).
					WithStatusSubresource(wl).
					Build()
				cqCache := schdcache.New(cl)
				qManager := qcache.NewManagerForUnitTests(cl, cqCache)
				if err := cqCache.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Adding ClusterQueue to the scheduler cache: %v", err)
				}
				if err := qManager.AddClusterQueue(ctx, cq); err != nil {
					t.Fatalf("Adding ClusterQueue to the queue manager: %v", err)
				}
				if err := cl.Create(ctx, lq); err != nil {
					t.Fatalf("Creating LocalQueue: %v", err)
				}
				lqReconciler := NewLocalQueueReconciler(cl, qManager, cqCache)
				lqReconciler.Create(event.TypedCreateEvent[*kueue.LocalQueue]{Object: lq})
				wantLocalQueueSeries := 1
				if deleteLocalQueue {
					if err := cl.Delete(ctx, lq); err != nil {
						t.Fatalf("Deleting LocalQueue: %v", err)
					}
					lqReconciler.Delete(event.TypedDeleteEvent[*kueue.LocalQueue]{Object: lq})
					wantLocalQueueSeries = 0
				}

				reconciler := NewWorkloadReconciler(cl, qManager, cqCache, &utiltesting.EventRecorder{})
				if tc.oldWorkload != nil {
					reconciler.handleUpdate(ctx, event.TypedUpdateEvent[*kueue.Workload]{
						ObjectOld: tc.oldWorkload.DeepCopy(),
						ObjectNew: wl,
					})
				} else if _, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(wl)}); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}

				if got := testingmetrics.CollectFilteredGaugeVec(tc.clusterQueueMetric, map[string]string{"cluster_queue": "cq"}); len(got) != 1 {
					t.Fatalf("ClusterQueue series: got %v, want one", got)
				}
				if got := testingmetrics.CollectFilteredGaugeVec(tc.localQueueMetric, map[string]string{"name": "lq", "namespace": "ns"}); len(got) != wantLocalQueueSeries {
					t.Errorf("LocalQueue series: got %v, want %d", got, wantLocalQueueSeries)
				}
			})
		}
	}
}
