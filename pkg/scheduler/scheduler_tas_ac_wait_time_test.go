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
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/component-base/metrics/testutil"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	schdcache "sigs.k8s.io/kueue/pkg/cache/scheduler"
	tasindexer "sigs.k8s.io/kueue/pkg/controller/tas/indexer"
	"sigs.k8s.io/kueue/pkg/metrics"
	preemptexpectations "sigs.k8s.io/kueue/pkg/scheduler/preemption/expectations"
	"sigs.k8s.io/kueue/pkg/util/roletracker"
	"sigs.k8s.io/kueue/pkg/util/routine"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingnode "sigs.k8s.io/kueue/pkg/util/testingjobs/node"
	"sigs.k8s.io/kueue/pkg/workload"
)

// The second pass of a delayed topology assignment admits a Workload whose quota
// was reserved earlier. The admission checks wait time it reports must be the
// time since that reservation, as the Admitted event already says.
func TestSecondPassReportsAdmissionChecksWaitTime(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	ns := utiltesting.MakeNamespaceWrapper(metav1.NamespaceDefault).Obj()
	topology := utiltestingapi.MakeDefaultOneLevelTopology("tas-single-level")
	rf := utiltestingapi.MakeResourceFlavor("tas-default").
		NodeLabel("tas-node", "true").
		TopologyName(topology.Name).
		Obj()
	provCheck := utiltestingapi.MakeAdmissionCheck("prov-check").
		ControllerName(kueue.ProvisioningRequestControllerName).
		Condition(metav1.Condition{
			Type:   kueue.AdmissionCheckActive,
			Status: metav1.ConditionTrue,
		}).
		Obj()
	cq := utiltestingapi.MakeClusterQueue("ac-wait-cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("tas-default").
			Resource(corev1.ResourceCPU, "50").Obj()).
		AdmissionChecks(kueue.AdmissionCheckReference(provCheck.Name)).
		Obj()
	lq := utiltestingapi.MakeLocalQueue("ac-wait-lq", ns.Name).ClusterQueue(cq.Name).Obj()
	node := testingnode.MakeNode("x1").
		Label("tas-node", "true").
		Label(corev1.LabelHostname, "x1").
		StatusAllocatable(corev1.ResourceList{
			corev1.ResourceCPU:  resource.MustParse("1"),
			corev1.ResourcePods: resource.MustParse("10"),
		}).
		Ready().
		Obj()

	testCases := map[string]struct {
		reservedAgo time.Duration
		wantSeconds float64
	}{
		"provisioning took ten minutes": {
			reservedAgo: 10 * time.Minute,
			// The reservation is 10m old; the scheduler then runs 1s later.
			wantSeconds: 601,
		},
		"check ready right after the reservation": {
			// The scheduler runs 1s after the reservation.
			wantSeconds: 1,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			ctx, log := utiltesting.ContextWithLog(t)
			t.Cleanup(func() {
				metrics.AdmissionChecksWaitTime.DeleteLabelValues(cq.Name, "", roletracker.RoleStandalone)
				metrics.LocalQueueAdmissionChecksWaitTime.DeleteLabelValues(lq.Name, lq.Namespace, "", roletracker.RoleStandalone)
			})

			wl := utiltestingapi.MakeWorkload("wl", ns.Name).
				Queue(kueue.LocalQueueName(lq.Name)).
				PodSets(*utiltestingapi.MakePodSet("one", 1).
					RequiredTopologyRequest(corev1.LabelHostname).
					Request(corev1.ResourceCPU, "1").
					Obj()).
				ReserveQuotaAt(
					utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(cq.Name)).
						PodSets(utiltestingapi.MakePodSetAssignment("one").
							Assignment(corev1.ResourceCPU, "tas-default", "1000m").
							DelayedTopologyRequest(kueue.DelayedTopologyRequestStatePending).
							Obj()).
						Obj(),
					now.Add(-tc.reservedAgo),
				).
				AdmissionCheck(kueue.AdmissionCheckState{
					Name:  "prov-check",
					State: kueue.CheckStateReady,
				}).
				Obj()

			clientBuilder := utiltesting.NewClientBuilder().
				WithObjects(ns.DeepCopy(), topology.DeepCopy(), rf.DeepCopy(), cq.DeepCopy(), lq.DeepCopy(), wl.DeepCopy()).
				WithStatusSubresource(&kueue.Workload{})
			_ = tasindexer.SetupIndexes(ctx, utiltesting.AsIndexer(clientBuilder))
			cl := clientBuilder.Build()
			fakeClock := testingclock.NewFakeClock(now)
			lqMetrics := &metrics.LocalQueueMetricsConfig{Enabled: true, QueueSelector: labels.Everything()}
			cqCache := schdcache.New(cl, schdcache.WithLocalQueueMetrics(lqMetrics))
			qManager := qcache.NewManagerForUnitTests(cl, cqCache, qcache.WithClock(fakeClock), qcache.WithLocalQueueMetrics(lqMetrics))
			cqCache.TASCache().SyncNode(node)
			cqCache.AddOrUpdateAdmissionCheck(log, provCheck.DeepCopy())
			cqCache.AddOrUpdateResourceFlavor(log, rf.DeepCopy())
			cqCache.AddOrUpdateTopology(log, topology.DeepCopy())
			if err := cqCache.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in cache: %v", cq.Name, err)
			}
			if err := qManager.AddClusterQueue(ctx, cq.DeepCopy()); err != nil {
				t.Fatalf("Inserting clusterQueue %s in manager: %v", cq.Name, err)
			}
			if err := qManager.AddLocalQueue(ctx, lq.DeepCopy()); err != nil {
				t.Fatalf("Inserting queue %s/%s in manager: %v", lq.Namespace, lq.Name, err)
			}
			storedWl := &kueue.Workload{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), storedWl); err != nil {
				t.Fatalf("Getting workload: %v", err)
			}
			cqCache.AddOrUpdateWorkload(ctx, log, storedWl)
			if !qManager.QueueSecondPassIfNeeded(ctx, wl, 0) {
				t.Fatal("expected the workload to be queued for a second pass")
			}
			fakeClock.Step(time.Second)

			scheduler := New(qManager, cqCache, cl, &utiltesting.EventRecorder{}, WithClock(t, fakeClock), WithPreemptionExpectations(preemptexpectations.New()))
			wg := sync.WaitGroup{}
			scheduler.setAdmissionRoutineWrapper(routine.NewWrapper(
				func() { wg.Add(1) },
				func() { wg.Done() },
			))

			ctx, cancel := context.WithTimeout(ctx, queueingTimeout)
			defer cancel()
			go cqCache.CleanUpOnContext(ctx)
			go qManager.CleanUpOnContext(ctx)

			scheduler.schedule(ctx)
			wg.Wait()

			var got kueue.Workload
			if err := cl.Get(ctx, client.ObjectKeyFromObject(wl), &got); err != nil {
				t.Fatalf("Getting workload: %v", err)
			}
			if !workload.IsAdmitted(&got) {
				t.Fatal("expected the second pass to admit the workload")
			}

			cqWaitTime := metrics.AdmissionChecksWaitTime.WithLabelValues(cq.Name, "", roletracker.RoleStandalone)
			lqWaitTime := metrics.LocalQueueAdmissionChecksWaitTime.WithLabelValues(lq.Name, lq.Namespace, "", roletracker.RoleStandalone)
			for name, h := range map[string]prometheus.Observer{
				"admission_checks_wait_time_seconds":             cqWaitTime,
				"local_queue_admission_checks_wait_time_seconds": lqWaitTime,
			} {
				count, err := testutil.GetHistogramMetricCount(h)
				if err != nil {
					t.Fatalf("Reading %s count: %v", name, err)
				}
				sum, err := testutil.GetHistogramMetricValue(h)
				if err != nil {
					t.Fatalf("Reading %s sum: %v", name, err)
				}
				if count != 1 || sum != tc.wantSeconds {
					t.Errorf("%s: got %d observations summing to %vs, want 1 observation of %vs", name, count, sum, tc.wantSeconds)
				}
			}
		})
	}
}
