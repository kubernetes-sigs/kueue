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

package concurrentadmission

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	qcache "sigs.k8s.io/kueue/pkg/cache/queue"
	"sigs.k8s.io/kueue/pkg/controller/constants"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
	"sigs.k8s.io/kueue/pkg/workload/concurrentadmission"
)

type delayTestFamily struct {
	r     *variantReconciler
	clock *testingclock.FakeClock
	req   reconcile.Request
}

func newDelayTestFamily(t *testing.T, reservationDelay *int32) *delayTestFamily {
	t.Helper()
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	clk := testingclock.NewFakeClock(time.Now().Truncate(time.Second))
	parent := utiltestingapi.MakeWorkload("job-12345", "ns").UID("parent").
		Creation(clk.Now()).Label(constants.ConcurrentAdmissionParentLabelKey, "true").
		Queue("lq").Request(corev1.ResourceCPU, "1").Obj()
	cq := utiltestingapi.MakeClusterQueue("cq").
		ResourceGroup(*utiltestingapi.MakeFlavorQuotas("reservation").Resource(corev1.ResourceCPU, "1").Obj(),
			*utiltestingapi.MakeFlavorQuotas("on-demand").Resource(corev1.ResourceCPU, "1").Obj()).
		ExplicitVariant("reservation", "reservation").ExplicitVariant("on-demand", "on-demand").Obj()
	cq.Spec.ConcurrentAdmissionPolicy.ExplicitVariants[0].CreateDelaySeconds = reservationDelay
	cq.Spec.ConcurrentAdmissionPolicy.ExplicitVariants[1].CreateDelaySeconds = new(int32(3600))
	lq := utiltestingapi.MakeLocalQueue("lq", "ns").ClusterQueue("cq").Obj()
	cl := utiltesting.NewClientBuilder().WithObjects(parent, cq, lq).WithStatusSubresource(parent).Build()
	qm := qcache.NewManagerForUnitTests(cl, nil)
	if err := qm.AddClusterQueue(t.Context(), cq); err != nil {
		t.Fatal(err)
	}
	if err := qm.AddLocalQueue(t.Context(), lq); err != nil {
		t.Fatal(err)
	}
	r := newVariantReconciler(cl, qm, &utiltesting.EventRecorder{}, nil)
	r.clock = clk
	return &delayTestFamily{r: r, clock: clk, req: reconcile.Request{NamespacedName: client.ObjectKeyFromObject(parent)}}
}

func (f *delayTestFamily) reconcile(t *testing.T, wantWait time.Duration) time.Duration {
	t.Helper()
	res, err := f.r.Reconcile(t.Context(), f.req)
	if err != nil || res.RequeueAfter != wantWait {
		t.Fatalf("Reconcile() = (%v, %v), want RequeueAfter %v and no error", res, err, wantWait)
	}
	return res.RequeueAfter
}

func (f *delayTestFamily) variant(t *testing.T, flavor kueue.ResourceFlavorReference) *kueue.Workload {
	t.Helper()
	list := &kueue.WorkloadList{}
	if err := f.r.client.List(t.Context(), list); err != nil {
		t.Fatal(err)
	}
	for i := range list.Items {
		if concurrentadmission.GetVariantFlavor(&list.Items[i]) == flavor {
			return &list.Items[i]
		}
	}
	return nil
}

func TestVariantCreationDeadline(t *testing.T) {
	for name, restart := range map[string]bool{"no cluster events": false, "controller restarts at minute 30": true} {
		t.Run(name, func(t *testing.T) {
			f := newDelayTestFamily(t, new(int32(0)))
			wait := f.reconcile(t, time.Hour)
			if v := f.variant(t, "reservation"); v == nil || !workload.IsAdmissible(v) {
				t.Fatal("reservation should be eligible at creation")
			}
			if restart {
				f.clock.Step(30 * time.Minute)
				// A new reconciler sees the same API objects, but has no timer from the first one.
				f.r = newVariantReconciler(f.r.client, f.r.queues, &utiltesting.EventRecorder{}, nil)
				f.r.clock = f.clock
				wait = f.reconcile(t, 30*time.Minute)
			}
			if f.variant(t, "on-demand") != nil {
				t.Fatal("on-demand Workload exists before its deadline")
			}
			// Deliver only the timed requeue requested by the controller.
			f.clock.Step(wait)
			f.reconcile(t, 0)
			if v := f.variant(t, "on-demand"); v == nil || !workload.IsAdmissible(v) || len(v.Status.AdmissionChecks) != 0 {
				t.Fatal("on-demand should now be eligible and awaiting admission")
			}
		})
	}
}

func TestCreationAndPreemptionDeadlines(t *testing.T) {
	for name, elapsed := range map[string]time.Duration{
		"preemption due first": 30 * time.Minute,
		"creation due first":   59 * time.Minute,
	} {
		t.Run(name, func(t *testing.T) {
			f := newDelayTestFamily(t, nil)
			f.reconcile(t, time.Hour)
			f.clock.Step(elapsed)
			v := f.variant(t, "reservation")
			if v == nil {
				t.Fatal("missing reservation Variant")
			}
			v.Status.Conditions = append(v.Status.Conditions, blockedOnPreemptionCondition(f.clock.Now()))
			if err := f.r.client.Status().Update(t.Context(), v); err != nil {
				t.Fatal(err)
			}
			f.reconcile(t, min(preemptionTimeout, time.Hour-elapsed))
			if !workload.HasOpenPreemptionGate(f.variant(t, "reservation"), constants.ConcurrentAdmissionPreemptionGate) {
				t.Fatal("reservation should be allowed to preempt during the fallback delay")
			}
		})
	}
}

func TestReservationAdmittedBeforeFallback(t *testing.T) {
	f := newDelayTestFamily(t, nil)
	f.reconcile(t, time.Hour)
	f.clock.Step(30 * time.Minute)
	reserved := f.variant(t, "reservation")
	if reserved == nil || !workload.IsAdmissible(reserved) {
		t.Fatal("missing eligible reservation Variant")
	}
	// Model the scheduler admitting the reservation when quota frees up.
	w := (&utiltestingapi.WorkloadWrapper{Workload: *reserved}).SimpleReserveQuota("cq", "reservation", f.clock.Now()).AdmittedAt(true, f.clock.Now())
	if err := f.r.client.Status().Update(t.Context(), w.Obj()); err != nil {
		t.Fatal(err)
	}
	wait := f.reconcile(t, 30*time.Minute)
	var parent kueue.Workload
	if err := f.r.client.Get(t.Context(), f.req.NamespacedName, &parent); err != nil {
		t.Fatal(err)
	}
	if !workload.IsAdmitted(&parent) || parent.Status.Admission.PodSetAssignments[0].Flavors[corev1.ResourceCPU] != "reservation" || f.variant(t, "on-demand") != nil {
		t.Fatal("parent should have reserved admission without an on-demand attempt")
	}
	f.clock.Step(wait)
	f.reconcile(t, 0)
	if v := f.variant(t, "on-demand"); v != nil && workload.IsActive(v) {
		t.Fatal("the deadline must not activate a less preferred sibling of the admitted Variant")
	}
}

func TestCreationDelayAfterEviction(t *testing.T) {
	for reason, wantWait := range map[string]time.Duration{
		kueue.WorkloadEvictedByPreemption:      time.Hour,
		kueue.WorkloadEvictedByFlavorMigration: 0,
	} {
		t.Run(reason, func(t *testing.T) {
			f := newDelayTestFamily(t, nil)
			f.reconcile(t, time.Hour)
			f.clock.Step(2 * time.Hour)
			f.reconcile(t, 0)
			v := f.variant(t, "on-demand")
			if v == nil {
				t.Fatal("missing on-demand Variant")
			}
			w := (&utiltestingapi.WorkloadWrapper{Workload: *v}).SimpleReserveQuota("cq", "on-demand", f.clock.Now()).AdmittedAt(true, f.clock.Now())
			if err := f.r.client.Status().Update(t.Context(), w.Obj()); err != nil {
				t.Fatal(err)
			}
			f.reconcile(t, 0)
			w = &utiltestingapi.WorkloadWrapper{Workload: *f.variant(t, "on-demand")}
			workload.SetEvictedCondition(w.Obj(), f.clock.Now(), reason, "evicted")
			if err := f.r.client.Status().Update(t.Context(), w.Obj()); err != nil {
				t.Fatal(err)
			}
			f.reconcile(t, wantWait)
			var parent kueue.Workload
			if err := f.r.client.Get(t.Context(), f.req.NamespacedName, &parent); err != nil {
				t.Fatal(err)
			}
			if !workload.IsEvicted(&parent) || !workload.HasQuotaReservation(&parent) || !workload.IsActive(f.variant(t, "on-demand")) {
				t.Fatal("quota must remain charged while the parent stops")
			}
			if reason == kueue.WorkloadEvictedByFlavorMigration {
				if parent.Status.LastVariantPreemptionTime != nil {
					t.Fatal("sibling migration reset the delay")
				}
				return
			}
			reset := metav1.NewTime(f.clock.Now())
			if !reset.Equal(parent.Status.LastVariantPreemptionTime) {
				t.Fatalf("lastVariantPreemptionTime = %v, want %v", parent.Status.LastVariantPreemptionTime, reset)
			}
			// The job controller releases the parent's quota after the job stops.
			workload.UnsetQuotaReservationWithCondition(&parent, "Pending", "job stopped", f.clock.Now())
			if err := f.r.client.Status().Update(t.Context(), &parent); err != nil {
				t.Fatal(err)
			}
			f.reconcile(t, wantWait)
			v = f.variant(t, "on-demand")
			if workload.IsActive(v) || workload.HasQuotaReservation(v) {
				t.Fatal("preempted fallback should release quota and remain inactive")
			}
			// Even if the preempted Variant disappears, its replacement waits for the new deadline.
			if err := f.r.client.Delete(t.Context(), v); err != nil {
				t.Fatal(err)
			}
			f.clock.Step(30 * time.Minute)
			wait := f.reconcile(t, 30*time.Minute)
			if f.variant(t, "on-demand") != nil {
				t.Fatal("fallback recreated before its reset deadline")
			}
			f.clock.Step(wait)
			f.reconcile(t, 0)
			if v := f.variant(t, "on-demand"); v == nil || !workload.IsAdmissible(v) {
				t.Fatal("fallback should be eligible at the reset deadline")
			}
		})
	}
}
