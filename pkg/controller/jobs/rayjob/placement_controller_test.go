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
	"context"
	"errors"
	"sync"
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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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

type placementFixture struct {
	cl      *testingclock.FakeClock
	c       client.WithWatch
	job     *rayv1.RayJob
	cluster *rayv1.RayCluster
	wl      *utiltestingapi.WorkloadWrapper
}

func newPlacementFixture(groups ...rayv1.WorkerGroupSpec) *placementFixture {
	cl := testingclock.NewFakeClock(time.Unix(100, 0))
	job := testingrayjob.MakeJob("job", "ns").Suspend(false).WithWorkerGroups(groups...).Obj()
	job.UID = "job-uid"
	cluster := testingraycluster.MakeCluster("cluster", job.Namespace).UID("cluster-uid").Obj()
	cluster.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(job, gvk)}
	job.Status.RayClusterName = cluster.Name
	wl := utiltestingapi.MakeWorkload(GetWorkloadNameForRayJob(job.Name, job.UID), job.Namespace).
		UID("wl").ControllerReference(gvk, job.Name, string(job.UID)).
		Admission(&kueue.Admission{ClusterQueue: "cq"}).AdmittedAt(true, cl.Now())

	c := utiltesting.NewClientBuilder(rayv1.AddToScheme).WithObjects(job, cluster, wl.Obj()).
		WithStatusSubresource(wl.Obj()).WithIndex(&corev1.Pod{}, workerClusterUID, indexWorkerCluster).Build()
	return &placementFixture{cl: cl, c: c, job: job, cluster: cluster, wl: wl}
}

// A fresh observer has its own process-local registry, as on a real failover.
func startObserver(t *testing.T, r *placementReconciler) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()
	select {
	case <-r.leaderStarted:
	case err := <-done:
		cancel()
		t.Fatalf("starting placement observer: %v", err)
	}
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return stop
}

func (f *placementFixture) check(t *testing.T, r *placementReconciler, want placementSamples) {
	t.Helper()
	for range 2 {
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.job)}); err != nil {
			t.Fatal(err)
		}
		checkPlacementMetrics(t, r.metrics, want)
	}
}

func (f *placementFixture) createWorker(t *testing.T, r *placementReconciler, name, group, gpu string, ready bool) *corev1.Pod {
	t.Helper()
	p := testingpod.MakePod(name, f.job.Namespace).CreationTimestamp(f.cl.Now()).NodeName("node").
		OwnerReferenceWithUID(f.cluster.Name, rayv1.GroupVersion.WithKind("RayCluster"), string(f.cluster.UID)).
		Label(rayutils.RayNodeTypeLabelKey, string(rayv1.WorkerNode)).Label(rayutils.RayNodeGroupLabelKey, group).
		Request("nvidia.com/gpu", gpu).Obj()
	if ready {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	}
	if err := f.c.Create(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]ctrl.Request{{NamespacedName: client.ObjectKeyFromObject(f.job)}}, r.jobForPod(t.Context(), p)); diff != "" {
		t.Fatalf("Worker event mapped to wrong RayJob (-want +got):\n%s", diff)
	}
	return p
}

func TestPlacementAcrossAdmissions(t *testing.T) {
	ctx := t.Context()
	f := newPlacementFixture(*testingraycluster.MakeWorkerGroup("a", 3).Obj(), *testingraycluster.MakeWorkerGroup("b", 1).Obj())
	cl, c, wl := f.cl, f.c, f.wl
	r := newPlacementObserver(c, cl)
	startObserver(t, r)
	updateWorkloadStatus := func() {
		t.Helper()
		current := &kueue.Workload{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(wl.Obj()), current); err != nil {
			t.Fatal(err)
		}
		current.Status = wl.Status
		if err := c.Status().Update(ctx, current); err != nil {
			t.Fatal(err)
		}
	}
	cl.Step(5 * time.Second)
	f.createWorker(t, r, "first", "a", "2", true)
	f.createWorker(t, r, "second", "a", "3", true)
	f.createWorker(t, r, "third", "a", "7", true)
	// An extra Ready worker in a cannot fill the missing slot in b.
	f.createWorker(t, r, "surplus", "a", "0", true)
	want := placementSamples{Held: 12}
	f.check(t, r, want)
	cl.Step(10 * time.Minute)
	want.Seconds = 7200
	checkPlacementMetrics(t, r.metrics, want) // No reconcile during the wait.

	last := f.createWorker(t, r, "fourth", "b", "4", false)
	want.Held = 0
	want.Placed = sample{1, 600}
	f.check(t, r, want)
	cl.Step(time.Minute)
	f.check(t, r, want) // Startup after binding contributes no GPU-seconds.
	last.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(ctx, last); err != nil {
		t.Fatal(err)
	}
	want.Ready = sample{1, 665}
	f.check(t, r, want)

	// The same workload UID is admitted again; the old pods still exist.
	wl.Conditions().AdmittedAt(true, cl.Now())
	updateWorkloadStatus()
	f.check(t, r, want)
	f.createWorker(t, r, "retry", "a", "8", true)
	want.Held = 8
	f.check(t, r, want)
	cl.Step(5 * time.Second)
	wl.EvictedAt(cl.Now())
	updateWorkloadStatus()
	want.Held = 0
	want.Seconds += 40
	want.Evicted = sample{1, 5}
	f.check(t, r, want)

	cl.Step(time.Minute)
	wl.Conditions().AdmittedAt(true, cl.Now())
	updateWorkloadStatus()
	f.createWorker(t, r, "last-try", "b", "1", false)
	want.Held = 1
	f.check(t, r, want)
	cl.Step(7 * time.Second)
	if err := c.Delete(ctx, f.job); err != nil {
		t.Fatal(err)
	}
	want.Held = 0
	want.Seconds += 7
	want.Cancelled = sample{1, 7}
	f.check(t, r, want)
}

func TestHeldGPUsAcrossConcurrentAttempts(t *testing.T) {
	cl := testingclock.NewFakeClock(time.Unix(100, 0))
	r := &placementReconciler{clock: cl, metrics: metrics.NewRayJobMetrics(cl)}
	first, second := &placementAttempt{admitted: cl.Now()}, &placementAttempt{admitted: cl.Now()}
	r.observe(first, placement{anyBound: true, gpus: 4}, cl.Now())
	r.observe(second, placement{anyBound: true, gpus: 8}, cl.Now())
	cl.Step(10 * time.Second)
	checkPlacementMetrics(t, r.metrics, placementSamples{Held: 12, Seconds: 120})

	// The first job loses its only bound worker; its placement clock keeps
	// running, but only the second job still holds GPUs.
	r.observe(first, placement{}, cl.Now())
	cl.Step(5 * time.Second)
	r.observe(second, placement{anyBound: true, allBound: true}, cl.Now())
	checkPlacementMetrics(t, r.metrics, placementSamples{Seconds: 160, Placed: sample{1, 15}})
	r.finishPlacement(first, "cancelled", cl.Now())
	checkPlacementMetrics(t, r.metrics, placementSamples{Seconds: 160, Placed: sample{1, 15}, Cancelled: sample{1, 15}})
}

func TestStandbyDoesNotReplayReadiness(t *testing.T) {
	f := newPlacementFixture(*testingraycluster.MakeWorkerGroup("workers", 2).Obj())
	leader := newPlacementObserver(f.c, f.cl)
	standby := newPlacementObserver(f.c, f.cl)
	stop := startObserver(t, leader)
	f.createWorker(t, leader, "one", "workers", "4", true)
	f.check(t, leader, placementSamples{Held: 4})
	stop()

	// The attempt was known to the old leader, but it never observed readiness.
	f.cl.Step(5 * time.Second)
	f.createWorker(t, standby, "two", "workers", "4", true)
	f.cl.Step(time.Hour - 5*time.Second)
	startObserver(t, standby)
	f.check(t, standby, placementSamples{})
}

func TestRestartDuringWorkerReplacement(t *testing.T) {
	for name, alreadyReady := range map[string]bool{"after full binding": false, "after readiness": true} {
		t.Run(name, func(t *testing.T) {
			f := newPlacementFixture(*testingraycluster.MakeWorkerGroup("workers", 2).Obj())
			leader := newPlacementObserver(f.c, f.cl)
			stop := startObserver(t, leader)
			f.cl.Step(5 * time.Second)
			f.createWorker(t, leader, "one", "workers", "4", true)
			replaced := f.createWorker(t, leader, "two", "workers", "4", alreadyReady)
			want := placementSamples{Placed: sample{Count: 1}}
			if alreadyReady {
				want.Ready = sample{1, 5}
			}
			f.check(t, leader, want)
			stop()

			if err := f.c.Delete(t.Context(), replaced); err != nil {
				t.Fatal(err)
			}
			f.cl.Step(time.Minute)
			next := newPlacementObserver(f.c, f.cl)
			startObserver(t, next)
			f.check(t, next, placementSamples{})
			f.cl.Step(10 * time.Minute)
			f.createWorker(t, next, "replacement", "workers", "4", true)
			want = placementSamples{}
			if !alreadyReady {
				want.Ready = sample{1, 665}
			}
			f.check(t, next, want)
		})
	}
}

func TestTakeoverOfPartialPlacement(t *testing.T) {
	for name, tracked := range map[string]bool{"previously observed": true, "unknown admission history": false} {
		t.Run(name, func(t *testing.T) {
			f := newPlacementFixture(*testingraycluster.MakeWorkerGroup("workers", 2).Obj())
			leader := newPlacementObserver(f.c, f.cl)
			stop := startObserver(t, leader)
			f.createWorker(t, leader, "one", "workers", "4", true)
			if tracked {
				f.check(t, leader, placementSamples{Held: 4})
			}
			stop()

			f.cl.Step(time.Hour)
			next := newPlacementObserver(f.c, f.cl)
			startObserver(t, next)
			var want placementSamples
			if tracked {
				want.Held = 4
			}
			f.check(t, next, want)
			f.cl.Step(10 * time.Second)
			f.createWorker(t, next, "two", "workers", "4", true)
			if tracked {
				want = placementSamples{Seconds: 40, Placed: sample{1, 10}, Ready: sample{1, 3610}}
			}
			f.check(t, next, want)
		})
	}
}

func TestWorkerPlacementInLeadershipStartSecond(t *testing.T) {
	f := newPlacementFixture(*testingraycluster.MakeWorkerGroup("workers", 1).Obj())
	f.cl.Step(100 * time.Millisecond)
	r := newPlacementObserver(f.c, f.cl)
	startObserver(t, r)

	f.cl.Step(400 * time.Millisecond)
	f.wl.Conditions().AdmittedAt(true, f.cl.Now())
	if err := f.c.Status().Update(t.Context(), f.wl.Obj()); err != nil {
		t.Fatal(err)
	}
	f.createWorker(t, r, "worker", "workers", "4", true)
	f.check(t, r, placementSamples{Placed: sample{Count: 1}, Ready: sample{1, 0.5}})
}

func TestSuspensionWithRejectedCheckpoint(t *testing.T) {
	f := newPlacementFixture(*testingraycluster.MakeWorkerGroup("workers", 2).Obj())
	r := newPlacementObserver(f.c, f.cl)
	startObserver(t, r)
	f.createWorker(t, r, "one", "workers", "4", true)
	f.check(t, r, placementSamples{Held: 4})

	f.cl.Step(5 * time.Second)
	f.job.Spec.Suspend = true
	if err := f.c.Update(t.Context(), f.job); err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("checkpoint rejected")
	r.client = interceptor.NewClient(f.c, interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return rejected
		},
	})
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.job)}
	if _, err := r.Reconcile(t.Context(), req); !errors.Is(err, rejected) {
		t.Fatalf("reconcile error = %v; want %v", err, rejected)
	}
	f.cl.Step(time.Minute)
	checkPlacementMetrics(t, r.metrics, placementSamples{Seconds: 20})

	r.client = f.c
	f.job.Spec.Suspend = false
	if err := f.c.Update(t.Context(), f.job); err != nil {
		t.Fatal(err)
	}
	f.check(t, r, placementSamples{Seconds: 20, Cancelled: sample{1, 5}})
}

func TestReplacementAfterCheckpointError(t *testing.T) {
	for name, committed := range map[string]bool{"lost response": true, "rejected patch": false} {
		t.Run(name, func(t *testing.T) {
			f := newPlacementFixture(*testingraycluster.MakeWorkerGroup("workers", 2).Obj())
			r := newPlacementObserver(f.c, f.cl)
			startObserver(t, r)
			f.createWorker(t, r, "one", "workers", "4", true)
			f.check(t, r, placementSamples{Held: 4})

			f.cl.Step(5 * time.Second)
			writeErr := errors.New("checkpoint write error")
			r.client = interceptor.NewClient(f.c, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
					if committed {
						if err := c.Patch(ctx, obj, p, opts...); err != nil {
							return err
						}
					}
					return writeErr
				},
			})
			last := f.createWorker(t, r, "two", "workers", "4", false)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.job)}
			if _, err := r.Reconcile(t.Context(), req); !errors.Is(err, writeErr) {
				t.Fatalf("reconcile error = %v; want %v", err, writeErr)
			}

			f.cl.Step(time.Minute)
			checkPlacementMetrics(t, r.metrics, placementSamples{Seconds: 20})
			r.client = f.c
			if err := f.c.Delete(t.Context(), last); err != nil {
				t.Fatal(err)
			}
			want := placementSamples{Seconds: 20}
			if !committed {
				want.Placed = sample{1, 5}
			}
			f.check(t, r, want)
			var wl kueue.Workload
			if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(f.wl.Obj()), &wl); err != nil {
				t.Fatal(err)
			}
			if got := wl.Annotations[placementAnnotation]; got != "wl/1970-01-01T00:01:40Z/placed" {
				t.Errorf("checkpoint after worker loss = %q; want placement persisted", got)
			}
			f.cl.Step(time.Minute)
			f.createWorker(t, r, "replacement", "workers", "4", true)
			want.Ready = sample{1, 125}
			f.check(t, r, want)
		})
	}
}
