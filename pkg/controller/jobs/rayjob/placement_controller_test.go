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

package rayjob

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	rayv1 "github.com/ray-project/kuberay/ray-operator/apis/ray/v1"
	rayutils "github.com/ray-project/kuberay/ray-operator/controllers/ray/utils"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	testingclock "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/metrics"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingpod "sigs.k8s.io/kueue/pkg/util/testingjobs/pod"
	testingraycluster "sigs.k8s.io/kueue/pkg/util/testingjobs/raycluster"
	testingrayjob "sigs.k8s.io/kueue/pkg/util/testingjobs/rayjob"
)

type sample struct {
	Count uint64
	Sum   float64
}

type placementSamples struct {
	Held, Seconds                     float64
	Ready, Placed, Evicted, Cancelled sample
}

func checkPlacementMetrics(t *testing.T, m *metrics.RayJobMetrics, want placementSamples) {
	t.Helper()
	families, err := m.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var got placementSamples
	for _, f := range families {
		for _, series := range f.Metric {
			h := series.GetHistogram()
			s := sample{Count: h.GetSampleCount(), Sum: h.GetSampleSum()}
			switch f.GetName() {
			case "kueue_rayjob_partial_placement_held_gpus":
				got.Held = series.GetGauge().GetValue()
			case "kueue_rayjob_partial_placement_held_gpu_seconds_total":
				got.Seconds = series.GetCounter().GetValue()
			case "kueue_rayjob_admitted_until_workers_ready_seconds":
				got.Ready = s
			case "kueue_rayjob_partial_placement_duration_seconds":
				switch series.Label[0].GetValue() {
				case "fully_placed":
					got.Placed = s
				case "evicted":
					got.Evicted = s
				case "cancelled":
					got.Cancelled = s
				}
			}
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("Unexpected metrics (-want +got):\n%s", diff)
	}
}

func TestPlacementAcrossAdmissions(t *testing.T) {
	ctx := t.Context()
	cl := testingclock.NewFakeClock(time.Unix(100, 0))
	job := testingrayjob.MakeJob("job", "ns").Suspend(false).WithWorkerGroups(
		*testingraycluster.MakeWorkerGroup("a", 3).Obj(),
		*testingraycluster.MakeWorkerGroup("b", 1).Obj(),
	).Obj()
	job.UID = "job-uid"
	cluster := testingraycluster.MakeCluster("cluster", job.Namespace).UID("cluster-uid").Obj()
	cluster.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, gvk)}
	job.Status.RayClusterName = cluster.Name
	wl := utiltestingapi.MakeWorkload(GetWorkloadNameForRayJob(job.Name, job.UID), job.Namespace).
		UID("wl").ControllerReference(gvk, job.Name, string(job.UID)).
		Admission(&kueue.Admission{ClusterQueue: "cq"}).AdmittedAt(true, cl.Now())

	c := utiltesting.NewClientBuilder(rayv1.AddToScheme).WithObjects(job, cluster, wl.Obj()).
		WithStatusSubresource(wl.Obj()).WithIndex(&corev1.Pod{}, workerClusterUID, indexWorkerCluster).Build()
	r := &placementReconciler{client: c, clock: cl, started: cl.Now(), metrics: metrics.NewRayJobMetrics(cl), attempts: make(map[client.ObjectKey]*placementAttempt)}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(job)}
	check := func(want placementSamples) {
		t.Helper()
		for range 2 {
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			checkPlacementMetrics(t, r.metrics, want)
		}
	}
	createWorker := func(name, group, gpu string, ready bool) *corev1.Pod {
		t.Helper()
		p := testingpod.MakePod(name, job.Namespace).CreationTimestamp(cl.Now()).NodeName("node").
			OwnerReferenceWithUID(cluster.Name, rayv1.GroupVersion.WithKind("RayCluster"), string(cluster.UID)).
			Label(rayutils.RayNodeTypeLabelKey, string(rayv1.WorkerNode)).Label(rayutils.RayNodeGroupLabelKey, group).
			Request("nvidia.com/gpu", gpu).Obj()
		if ready {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		}
		if err := c.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]ctrl.Request{req}, r.jobForPod(ctx, p)); diff != "" {
			t.Fatalf("Worker event mapped to wrong RayJob (-want +got):\n%s", diff)
		}
		return p
	}
	updateWorkloadStatus := func() {
		t.Helper()
		if err := c.Status().Update(ctx, wl.Obj()); err != nil {
			t.Fatal(err)
		}
	}
	cl.Step(5 * time.Second)
	createWorker("first", "a", "2", true)
	createWorker("second", "a", "3", true)
	createWorker("third", "a", "7", true)
	// An extra Ready worker in a cannot fill the missing slot in b.
	createWorker("surplus", "a", "0", true)
	want := placementSamples{Held: 12}
	check(want)
	cl.Step(10 * time.Minute)
	want.Seconds = 7200
	checkPlacementMetrics(t, r.metrics, want) // No reconcile during the wait.

	last := createWorker("fourth", "b", "4", false)
	want.Held = 0
	want.Placed = sample{1, 600}
	check(want)
	cl.Step(time.Minute)
	check(want) // Startup after binding contributes no GPU-seconds.
	last.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(ctx, last); err != nil {
		t.Fatal(err)
	}
	want.Ready = sample{1, 665}
	check(want)

	// The same workload UID is admitted again; the old pods still exist.
	wl.Conditions().AdmittedAt(true, cl.Now())
	updateWorkloadStatus()
	check(want)
	createWorker("retry", "a", "8", true)
	want.Held = 8
	check(want)
	cl.Step(5 * time.Second)
	wl.EvictedAt(cl.Now())
	updateWorkloadStatus()
	want.Held = 0
	want.Seconds += 40
	want.Evicted = sample{1, 5}
	check(want)

	cl.Step(time.Minute)
	wl.Conditions().AdmittedAt(true, cl.Now())
	updateWorkloadStatus()
	createWorker("last-try", "b", "1", false)
	want.Held = 1
	check(want)
	cl.Step(7 * time.Second)
	if err := c.Delete(ctx, job); err != nil {
		t.Fatal(err)
	}
	want.Held = 0
	want.Seconds += 7
	want.Cancelled = sample{1, 7}
	check(want)
}

func TestHeldGPUsAcrossConcurrentAttempts(t *testing.T) {
	cl := testingclock.NewFakeClock(time.Unix(100, 0))
	r := &placementReconciler{clock: cl, metrics: metrics.NewRayJobMetrics(cl)}
	first, second := &placementAttempt{admitted: cl.Now()}, &placementAttempt{admitted: cl.Now()}
	r.observe(first, placement{anyBound: true, gpus: 4})
	r.observe(second, placement{anyBound: true, gpus: 8})
	cl.Step(10 * time.Second)
	checkPlacementMetrics(t, r.metrics, placementSamples{Held: 12, Seconds: 120})

	// The first job loses its only bound worker; its placement clock keeps
	// running, but only the second job still holds GPUs.
	r.observe(first, placement{})
	cl.Step(5 * time.Second)
	r.observe(second, placement{anyBound: true, allBound: true})
	checkPlacementMetrics(t, r.metrics, placementSamples{Seconds: 160, Placed: sample{1, 15}})
	r.finishPlacement(first, "cancelled", cl.Now())
	checkPlacementMetrics(t, r.metrics, placementSamples{Seconds: 160, Placed: sample{1, 15}, Cancelled: sample{1, 15}})
}
