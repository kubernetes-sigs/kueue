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

package queue

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configapi "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/controller/core/indexer"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestInadmissibleRequeueWorkerRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, _ := utiltesting.ContextWithLog(t)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var reads atomic.Int32
		cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns")).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, delegate client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Namespace); ok {
						read := reads.Add(1)
						if read == 1 {
							return apierrors.NewNotFound(corev1.Resource("namespaces"), key.Name)
						}
						if read == 2 || read == 4 {
							return apierrors.NewServiceUnavailable("injected transient failure")
						}
					}
					return delegate.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r := NewRequeuer()
		defer r.queue.ShutDown()
		m := NewManager(cl, nil, r)
		addInadmissibleTestQueue(ctx, t, m,
			utiltestingapi.MakeClusterQueue("cq").Obj(),
			utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj())
		first := addInadmissibleTestWorkload(ctx, t, m, cl, "cq", utiltestingapi.MakeWorkload("first", "ns").Queue("lq").Obj())
		done := make(chan error, 1)
		go func() { done <- r.Start(ctx) }()
		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("worker shutdown: %v", err)
			}
		}()

		req := requeueRequest{ClusterQueue: "cq"}
		r.notifyClusterQueue("cq")
		time.Sleep(configapi.DefaultInadmissibleWorkloadRequeuerBatchPeriod)
		synctest.Wait()
		if reads.Load() != 1 || r.queue.NumRequeues(req) != 1 {
			t.Fatalf("initial failure: reads=%d, retries=%d", reads.Load(), r.queue.NumRequeues(req))
		}
		time.Sleep(5*time.Second - time.Nanosecond)
		synctest.Wait()
		if reads.Load() != 1 {
			t.Fatalf("retry ran before its backoff expired: reads=%d", reads.Load())
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if reads.Load() != 2 || r.queue.NumRequeues(req) != 2 {
			t.Fatalf("first retry: reads=%d, retries=%d", reads.Load(), r.queue.NumRequeues(req))
		}
		time.Sleep(10*time.Second - time.Nanosecond)
		synctest.Wait()
		if reads.Load() != 2 {
			t.Fatalf("second retry did not back off exponentially: reads=%d", reads.Load())
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if reads.Load() != 3 || r.queue.NumRequeues(req) != 0 {
			t.Fatalf("recovery: reads=%d, retries=%d", reads.Load(), r.queue.NumRequeues(req))
		}
		if m.getClusterQueue("cq").workloads.GetActive(workload.Key(first)) == nil {
			t.Fatal("worker did not recover without a second notification")
		}

		second := addInadmissibleTestWorkload(ctx, t, m, cl, "cq", utiltestingapi.MakeWorkload("second", "ns").Queue("lq").Obj())
		r.notifyClusterQueue("cq")
		time.Sleep(configapi.DefaultInadmissibleWorkloadRequeuerBatchPeriod)
		synctest.Wait()
		if reads.Load() != 4 || r.queue.NumRequeues(req) != 1 {
			t.Fatalf("new failure did not reset backoff: reads=%d, retries=%d", reads.Load(), r.queue.NumRequeues(req))
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if reads.Load() != 5 || r.queue.NumRequeues(req) != 0 || m.getClusterQueue("cq").workloads.GetActive(workload.Key(second)) == nil {
			t.Fatal("new failure did not recover after the initial retry delay")
		}
	})
}

func addInadmissibleTestWorkload(ctx context.Context, t *testing.T, m *Manager, cl client.Client, cqName string, wl *kueue.Workload) *kueue.Workload {
	t.Helper()
	if err := cl.Create(ctx, wl); err != nil {
		t.Fatalf("create Workload: %v", err)
	}
	// An evaluation cycle already happened; the failed Workload goes to inadmissible.
	m.getClusterQueue(kueue.ClusterQueueReference(cqName)).popCycle++
	_, log := utiltesting.ContextWithLog(t)
	m.RequeueWorkload(ctx, workload.NewInfo(log, wl), RequeueReasonGeneric, "")
	if got := m.getClusterQueue(kueue.ClusterQueueReference(cqName)).workloads.GetInadmissible(workload.Key(wl)); got == nil {
		t.Fatalf("Workload %s was not placed in inadmissible", wl.Name)
	}
	return wl
}

func addInadmissibleTestQueue(ctx context.Context, t *testing.T, m *Manager, cq *kueue.ClusterQueue, lq *kueue.LocalQueue) {
	t.Helper()
	if err := m.AddClusterQueue(ctx, cq); err != nil {
		t.Fatalf("add ClusterQueue: %v", err)
	}
	if err := m.AddLocalQueue(ctx, lq); err != nil {
		t.Fatalf("add LocalQueue: %v", err)
	}
}

func TestInadmissibleRequeueCohortPartialProgress(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	reads := map[string]int{}
	cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns-a"), utiltesting.MakeNamespace("ns-b")).
		WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, delegate client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Namespace); ok {
					reads[key.Name]++
					if key.Name == "ns-a" && reads[key.Name] == 1 {
						return apierrors.NewServiceUnavailable("injected failure in first Cohort child")
					}
				}
				return delegate.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := NewRequeuer()
	defer r.queue.ShutDown()
	m := NewManager(cl, nil, r)
	addInadmissibleTestQueue(ctx, t, m,
		utiltestingapi.MakeClusterQueue("cq-a").Cohort("shared").Obj(),
		utiltestingapi.MakeLocalQueue("lq-a", "ns-a").ClusterQueue("cq-a").Obj())
	addInadmissibleTestQueue(ctx, t, m,
		utiltestingapi.MakeClusterQueue("cq-b").Cohort("shared").Obj(),
		utiltestingapi.MakeLocalQueue("lq-b", "ns-b").ClusterQueue("cq-b").Obj())
	addInadmissibleTestWorkload(ctx, t, m, cl, "cq-a", utiltestingapi.MakeWorkload("wl-a", "ns-a").Queue("lq-a").Obj())
	addInadmissibleTestWorkload(ctx, t, m, cl, "cq-a", utiltestingapi.MakeWorkload("wl-a2", "ns-a").Queue("lq-a").Obj())
	wlB := addInadmissibleTestWorkload(ctx, t, m, cl, "cq-b", utiltestingapi.MakeWorkload("wl-b", "ns-b").Queue("lq-b").Obj())

	req := requeueRequest{Cohort: "shared"}
	r.reconcile(ctx, req)
	if got := m.getClusterQueue("cq-b").workloads.GetActive(workload.Key(wlB)); got == nil {
		t.Error("successful Cohort child must advance despite a failing neighbor")
	}
	if diff := cmp.Diff(1, reads["ns-a"]); diff != "" {
		t.Errorf("Namespace reads for ns-a after failure (-want,+got):\n%s", diff)
	}
	active, inadmissible := m.getClusterQueue("cq-a").Pending()
	if diff := cmp.Diff(0, active); diff != "" {
		t.Errorf("Active workloads in cq-a after failure (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(2, inadmissible); diff != "" {
		t.Errorf("Inadmissible workloads in cq-a after failure (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(1, r.queue.NumRequeues(req)); diff != "" {
		t.Errorf("NumRequeues after partial failure (-want,+got):\n%s", diff)
	}
	r.reconcile(ctx, req)
	active, inadmissible = m.getClusterQueue("cq-a").Pending()
	if diff := cmp.Diff(2, active); diff != "" {
		t.Errorf("Active workloads in cq-a after retry (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(0, inadmissible); diff != "" {
		t.Errorf("Inadmissible workloads in cq-a after retry (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(0, r.queue.NumRequeues(req)); diff != "" {
		t.Errorf("NumRequeues after successful retry (-want,+got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]int{"ns-a": 2, "ns-b": 1}, reads); diff != "" {
		t.Errorf("Namespace reads after retry (-want,+got):\n%s", diff)
	}
}

// A Namespace read failure should not retry a Workload whose own backoff has not expired.
func TestInadmissibleRequeueBackoffDoesNotRetry(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	reads := 0
	cl := utiltesting.NewClientBuilder().WithObjects(utiltesting.MakeNamespace("ns")).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, delegate client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Namespace); ok {
					reads++
					return apierrors.NewServiceUnavailable("injected transient failure")
				}
				return delegate.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := NewRequeuer()
	defer r.queue.ShutDown()
	m := NewManager(cl, nil, r)
	addInadmissibleTestQueue(ctx, t, m,
		utiltestingapi.MakeClusterQueue("cq").Obj(),
		utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj())
	wl := addInadmissibleTestWorkload(ctx, t, m, cl, "cq", utiltestingapi.MakeWorkload("in-backoff", "ns").Queue("lq").Obj())
	cq := m.getClusterQueue("cq")
	cq.rwm.Lock()
	pending := cq.workloads.GetInadmissible(workload.Key(wl))
	workload.SetRequeuedCondition(pending.Obj, "Backoff", "waiting", false)
	inBackoff := !cq.backoffWaitingTimeExpired(pending)
	cq.rwm.Unlock()
	if !inBackoff {
		t.Fatal("Workload should be in backoff")
	}
	req := requeueRequest{ClusterQueue: "cq"}
	r.reconcile(ctx, req)
	if reads != 0 || r.queue.NumRequeues(req) != 0 {
		t.Errorf("ineligible Workload should not trigger Namespace Get/retry: reads=%d, retries=%d", reads, r.queue.NumRequeues(req))
	}
	if cq.workloads.GetInadmissible(workload.Key(wl)) == nil {
		t.Error("Workload in backoff must remain inadmissible")
	}
}

// A cache miss should not consume the only requeue signal. The fake client
// models an informer cache that learns about the Namespace after the first pass.
func TestInadmissibleRequeueMissingNamespaceRetries(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	cl := utiltesting.NewFakeClient()
	r := NewRequeuer()
	defer r.queue.ShutDown()
	m := NewManager(cl, nil, r)
	addInadmissibleTestQueue(ctx, t, m,
		utiltestingapi.MakeClusterQueue("cq").Obj(),
		utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj())
	wl := addInadmissibleTestWorkload(ctx, t, m, cl, "cq", utiltestingapi.MakeWorkload("wl", "ns").Queue("lq").Obj())
	req := requeueRequest{ClusterQueue: "cq"}

	r.reconcile(ctx, req)
	if got := r.queue.NumRequeues(req); got != 1 {
		t.Fatalf("Namespace cache miss: NumRequeues = %d, want 1", got)
	}
	if got := m.getClusterQueue("cq").workloads.GetInadmissible(workload.Key(wl)); got == nil {
		t.Fatal("Workload must remain inadmissible until its Namespace is visible")
	}

	if err := cl.Create(ctx, utiltesting.MakeNamespace("ns")); err != nil {
		t.Fatalf("create Namespace in cache: %v", err)
	}
	r.reconcile(ctx, req)
	if got := r.queue.NumRequeues(req); got != 0 {
		t.Errorf("successful cache recovery: NumRequeues = %d, want 0", got)
	}
	if got := m.getClusterQueue("cq").workloads.GetActive(workload.Key(wl)); got == nil {
		t.Error("Workload was not activated after Namespace became visible")
	}
}

func TestInadmissibleRequeueSharedNamespace(t *testing.T) {
	ctx, _ := utiltesting.ContextWithLog(t)
	ns := utiltesting.MakeNamespace("ns")
	reads := 0
	cl := utiltesting.NewClientBuilder().WithObjects(ns).
		WithIndex(&corev1.LimitRange{}, indexer.LimitRangeHasContainerOrPodType, indexer.IndexLimitRangeHasContainerOrPodType).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, delegate client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Namespace); ok {
					reads++
				}
				return delegate.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := NewRequeuer()
	defer r.queue.ShutDown()
	m := NewManager(cl, nil, r)
	m.AddOrUpdateCohort(ctx, utiltestingapi.MakeCohort("child").Parent("root").Obj())
	addInadmissibleTestQueue(ctx, t, m,
		utiltestingapi.MakeClusterQueue("cq-a").Cohort("root").Obj(),
		utiltestingapi.MakeLocalQueue("lq-a", "ns").ClusterQueue("cq-a").Obj())
	addInadmissibleTestQueue(ctx, t, m,
		utiltestingapi.MakeClusterQueue("cq-b").Cohort("child").Obj(),
		utiltestingapi.MakeLocalQueue("lq-b", "ns").ClusterQueue("cq-b").Obj())
	cqB := utiltestingapi.MakeClusterQueue("cq-b").Cohort("child").
		NamespaceSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"team": "blue"}}).Obj()
	if err := m.UpdateClusterQueue(cqB, false); err != nil {
		t.Fatal(err)
	}
	a := addInadmissibleTestWorkload(ctx, t, m, cl, "cq-a", utiltestingapi.MakeWorkload("a", "ns").Queue("lq-a").Obj())
	b := addInadmissibleTestWorkload(ctx, t, m, cl, "cq-b", utiltestingapi.MakeWorkload("b", "ns").Queue("lq-b").Obj())

	req := requeueRequest{Cohort: "root"}
	r.reconcile(ctx, req)
	if diff := cmp.Diff(1, reads); diff != "" {
		t.Errorf("Namespace reads across the cohort tree (-want,+got):\n%s", diff)
	}
	want := map[kueue.ClusterQueueReference][]workload.Reference{"cq-a": {workload.Key(a)}}
	if diff := cmp.Diff(want, m.Dump()); diff != "" {
		t.Errorf("Active workloads before label change (-want,+got):\n%s", diff)
	}

	ns.Labels = map[string]string{"team": "blue"}
	if err := cl.Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	r.reconcile(ctx, req)
	want["cq-b"] = []workload.Reference{workload.Key(b)}
	if diff := cmp.Diff(want, m.Dump()); diff != "" {
		t.Errorf("Active workloads after label change (-want,+got):\n%s", diff)
	}
}

func BenchmarkInadmissibleRequeue(b *testing.B) {
	for _, numNamespaces := range []int{10, 5000} {
		b.Run(fmt.Sprintf("%d-namespaces", numNamespaces), func(b *testing.B) {
			ctx, log := utiltesting.ContextWithLog(b)
			namespaces := make(map[string]*corev1.Namespace, numNamespaces)
			for i := range numNamespaces {
				name := fmt.Sprintf("ns-%d", i)
				namespaces[name] = utiltesting.MakeNamespaceWrapper(name).Label("team", "blue").Obj()
			}
			reads := 0
			cl := utiltesting.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					reads++
					namespaces[key.Name].DeepCopyInto(obj.(*corev1.Namespace))
					return nil
				},
			}).Build()
			r := NewRequeuer()
			defer r.queue.ShutDown()
			m := NewManager(cl, nil, r)
			// Keep the same workloads inadmissible so each pass measures only the scan.
			cq := utiltestingapi.MakeClusterQueue("cq").
				NamespaceSelector(&metav1.LabelSelector{MatchLabels: map[string]string{"team": "red"}}).Obj()
			if err := m.AddClusterQueue(ctx, cq); err != nil {
				b.Fatal(err)
			}
			q := m.getClusterQueue("cq")
			for i := range 5000 {
				wl := utiltestingapi.MakeWorkload(fmt.Sprintf("wl-%d", i), fmt.Sprintf("ns-%d", i%numNamespaces)).Obj()
				q.workloads.InsertInadmissible(workload.Key(wl), workload.NewInfo(log, wl))
			}
			b.ReportAllocs()
			for b.Loop() {
				requeueWorkloadsCQ(ctx, m, "cq")
			}
			b.ReportMetric(float64(reads)/float64(b.N), "reads/op")
		})
	}
}
