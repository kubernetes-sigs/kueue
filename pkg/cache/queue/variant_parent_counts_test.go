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
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	testingclock "k8s.io/utils/clock/testing"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	"sigs.k8s.io/kueue/pkg/features"
	"sigs.k8s.io/kueue/pkg/metrics"
	"sigs.k8s.io/kueue/pkg/resources"
	utilqueue "sigs.k8s.io/kueue/pkg/util/queue"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	"sigs.k8s.io/kueue/pkg/workload"
)

func TestVariantParentCountsExcess(t *testing.T) {
	now := time.Now()
	tests := map[string]struct {
		disableConcurrentAdmission bool
		// Each entry is the Parent name of a pending workload; an empty name
		// is a regular Workload.
		active           []string
		inadmissible     []string
		inflight         []string
		wantActive       int
		wantInadmissible int
	}{
		"regular workloads only": {
			active:       []string{"", ""},
			inadmissible: []string{""},
		},
		"all Variants of a Parent active": {
			active:     []string{"a", "a", "a"},
			wantActive: 2,
		},
		"all Variants of a Parent inadmissible": {
			inadmissible:     []string{"a", "a", "a"},
			wantInadmissible: 2,
		},
		"Parent with active and inadmissible Variants counts as active": {
			active:           []string{"a"},
			inadmissible:     []string{"a", "a"},
			wantInadmissible: 2,
		},
		"Parent with an inflight Variant counts as active": {
			inadmissible:     []string{"a", "a"},
			inflight:         []string{"a"},
			wantInadmissible: 2,
		},
		"inflight and active Variants of the same Parent": {
			active:     []string{"a"},
			inflight:   []string{"a"},
			wantActive: 1,
		},
		"two Parents and a regular workload": {
			active:           []string{"a", "a", "b", ""},
			inadmissible:     []string{"b", "b"},
			wantActive:       1,
			wantInadmissible: 2,
		},
		"gate disabled": {
			disableConcurrentAdmission: true,
			active:                     []string{"a", "a"},
			inadmissible:               []string{"a"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, !tc.disableConcurrentAdmission)
			_, log := utiltesting.ContextWithLog(t)
			counts := newVariantParentCounts(nil)
			pending := utiltestingapi.MakeWorkload("", defaultNamespace).Queue("lq").Creation(now)
			for i, parent := range tc.active {
				wl := pending.Clone().Name(fmt.Sprintf("active-%d", i))
				if parent != "" {
					wl.ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parent, "uid-"+parent)
				}
				counts.addActive(workload.NewInfo(log, wl.Obj()))
			}
			for i, parent := range tc.inadmissible {
				wl := pending.Clone().Name(fmt.Sprintf("inadmissible-%d", i))
				if parent != "" {
					wl.ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parent, "uid-"+parent)
				}
				counts.addInadmissible(workload.NewInfo(log, wl.Obj()))
			}
			for i, parent := range tc.inflight {
				// Mirror the Pop flow: the workload leaves the active bucket.
				wl := pending.Clone().Name(fmt.Sprintf("inflight-%d", i))
				if parent != "" {
					wl.ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parent, "uid-"+parent)
				}
				info := workload.NewInfo(log, wl.Obj())
				counts.addActive(info)
				counts.moveActiveToInflight(info)
			}

			gotActive, gotInadmissible := counts.excess()
			if gotActive != tc.wantActive || gotInadmissible != tc.wantInadmissible {
				t.Errorf("excess() = (%d, %d), want (%d, %d)", gotActive, gotInadmissible, tc.wantActive, tc.wantInadmissible)
			}
		})
	}
}

func TestPendingResourcesCountEachParentOnce(t *testing.T) {
	now := time.Now()
	variant := utiltestingapi.MakeWorkload("", defaultNamespace).
		Queue("lq").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "uid-parent")
	updated := variant.Clone().
		Name("variant-2").
		Creation(now.Add(2*time.Second)).
		Request(corev1.ResourceCPU, "2")
	// Each case starts with three Variants of one Parent requesting 1 CPU each
	// and one regular Workload requesting 2 CPU, all pending.
	tests := map[string]struct {
		do func(logr.Logger, *ClusterQueue)
		// wantCPU and wantCPUGateOff are the pending CPU with the
		// ConcurrentAdmission gate enabled and disabled.
		wantCPU        string
		wantCPUGateOff string
	}{
		"three Variants of one Parent and one regular Workload pending": {
			do:             func(logr.Logger, *ClusterQueue) {},
			wantCPU:        "3",
			wantCPUGateOff: "5",
		},
		"one Variant checked out": {
			do: func(_ logr.Logger, cq *ClusterQueue) {
				cq.Pop()
			},
			wantCPU:        "3",
			wantCPUGateOff: "5",
		},
		"the checked-out Variant requeued as inadmissible": {
			do: func(log logr.Logger, cq *ClusterQueue) {
				cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
			},
			wantCPU:        "3",
			wantCPUGateOff: "5",
		},
		// The Parent's requests are taken from the Variant updated last.
		"one Variant inadmissible and one Variant in the heap updated to request 2 CPU": {
			do: func(log logr.Logger, cq *ClusterQueue) {
				cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
				cq.PushOrUpdate(workload.NewInfo(log, updated.Clone().Obj()))
			},
			wantCPU:        "4",
			wantCPUGateOff: "6",
		},
		// The inflight Variants are the only Variants of the Parent left, and
		// request different CPU.
		"only two checked-out Variants requesting different CPU left": {
			do: func(log logr.Logger, cq *ClusterQueue) {
				popped := cq.Pop()
				cq.requeueIfNotPresent(log, popped, false, RequeueReasonGeneric, "")
				cq.PushOrUpdate(workload.NewInfo(log, updated.Clone().Obj()))
				cq.Delete(log, workload.Key(popped.Obj))
				cq.Pop()
				cq.Pop()
			},
			wantCPU:        "4",
			wantCPUGateOff: "5",
		},
		"all Variants deleted": {
			do: func(log logr.Logger, cq *ClusterQueue) {
				popped := cq.Pop()
				cq.requeueIfNotPresent(log, popped, false, RequeueReasonGeneric, "")
				cq.PushOrUpdate(workload.NewInfo(log, updated.Clone().Obj()))
				cq.Delete(log, workload.Key(popped.Obj))
				cq.Pop()
				cq.Pop()
				cq.Delete(log, workload.NewReference(defaultNamespace, "variant-1"))
				cq.Delete(log, workload.NewReference(defaultNamespace, "variant-2"))
			},
			wantCPU:        "2",
			wantCPUGateOff: "2",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			for _, gateOn := range []bool{true, false} {
				t.Run(fmt.Sprintf("ConcurrentAdmission=%t", gateOn), func(t *testing.T) {
					features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, gateOn)
					ctx, log := utiltesting.ContextWithLog(t)
					cq := newClusterQueueImpl(ctx, nil, defaultOrdering, testingclock.NewFakeClock(now))
					for i := range 3 {
						cq.PushOrUpdate(workload.NewInfo(log, variant.Clone().
							Name(fmt.Sprintf("variant-%d", i)).
							Creation(now.Add(time.Duration(i)*time.Second)).
							Request(corev1.ResourceCPU, "1").
							Obj()))
					}
					cq.PushOrUpdate(workload.NewInfo(log, utiltestingapi.MakeWorkload("regular", defaultNamespace).
						Queue("lq").
						Creation(now.Add(3*time.Second)).
						Request(corev1.ResourceCPU, "2").
						Obj()))
					tc.do(log, cq)
					want := tc.wantCPU
					if !gateOn {
						want = tc.wantCPUGateOff
					}
					wantAmount := resources.AmountFromQuantity(corev1.ResourceCPU, resource.MustParse(want))
					if got := cq.pendingResources()[corev1.ResourceCPU]; !got.Equal(wantAmount) {
						t.Errorf("pending CPU = %sm, want %sm (%s CPU)", got, wantAmount, want)
					}
				})
			}
		})
	}
}

func TestPendingCountsEachParentOnce(t *testing.T) {
	tests := map[string]struct {
		disableConcurrentAdmission bool
		wantActive                 int
		wantInadmissible           int
	}{
		"gate enabled": {
			wantActive:       2,
			wantInadmissible: 0,
		},
		"gate disabled": {
			disableConcurrentAdmission: true,
			wantActive:                 3,
			wantInadmissible:           1,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, !tc.disableConcurrentAdmission)
			ctx, log := utiltesting.ContextWithLog(t)
			now := time.Now()
			pending := utiltestingapi.MakeWorkload("", defaultNamespace).Queue("lq").Creation(now)
			cq := newClusterQueueImpl(ctx, nil, defaultOrdering, testingclock.NewFakeClock(now))

			// Three Variants of one Parent and one regular Workload.
			for i := range 3 {
				cq.PushOrUpdate(workload.NewInfo(log, pending.Clone().
					Name(fmt.Sprintf("variant-%d", i)).
					Creation(now.Add(time.Duration(i)*time.Second)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "uid-parent").
					Obj()))
			}
			cq.PushOrUpdate(workload.NewInfo(log, pending.Clone().
				Name("regular").
				Creation(now.Add(3*time.Second)).
				Obj()))

			// Check one Variant out and requeue another one as inadmissible.
			if inflight := cq.Pop(); inflight == nil {
				t.Fatal("expected to pop a workload")
			}
			cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")

			active, inadmissible := cq.Pending()
			if active != tc.wantActive || inadmissible != tc.wantInadmissible {
				t.Errorf("Pending() = (%d, %d), want (%d, %d)", active, inadmissible, tc.wantActive, tc.wantInadmissible)
			}
			if got, want := cq.PendingTotal(), tc.wantActive+tc.wantInadmissible; got != want {
				t.Errorf("PendingTotal() = %d, want %d", got, want)
			}
			// The LocalQueue counts include the inflight Variant in active.
			lqActive, lqInadmissible := cq.PendingInLocalQueue(utilqueue.NewLocalQueueReference(defaultNamespace, "lq"))
			if lqActive != tc.wantActive || lqInadmissible != tc.wantInadmissible {
				t.Errorf("PendingInLocalQueue() = (%d, %d), want (%d, %d)", lqActive, lqInadmissible, tc.wantActive, tc.wantInadmissible)
			}
		})
	}
}

func TestPendingBreakdownCountsEachParentOnce(t *testing.T) {
	teamLabel := utiltestingapi.MakeCustomLabel("team").
		SourceLabelKey("team").
		SourceKind(config.SourceKindWorkload).
		TrackedValues("a", "b").
		Obj()
	lqRef := utilqueue.NewLocalQueueReference(defaultNamespace, "lq")
	// pushVariant pushes a Variant of parentName, or a regular Workload when parentName is empty, with the team label set to team.
	pushVariant := func(log logr.Logger, cq *ClusterQueue, now time.Time, name, parentName, team string) {
		wl := utiltestingapi.MakeWorkload(name, defaultNamespace).Queue("lq").Creation(now).Label("team", team)
		if parentName != "" {
			wl.ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parentName, "uid-"+parentName)
		}
		cq.PushOrUpdate(workload.NewInfo(log, wl.Obj()))
	}
	// requeueInadmissible pops the next workload and requeues it as inadmissible.
	requeueInadmissible := func(log logr.Logger, cq *ClusterQueue) {
		wInfo := cq.Pop()
		if wInfo == nil {
			t.Fatal("expected to pop a workload")
		}
		cq.requeueIfNotPresent(log, wInfo, false, RequeueReasonGeneric, "")
	}

	tests := map[string]struct {
		disableConcurrentAdmission bool
		ops                        func(logr.Logger, *ClusterQueue, time.Time)
		wantActive                 map[string]int
		wantInadmissible           map[string]int
		// wantPendingActive and wantPendingInadmissible are the totals that Pending() reports.
		wantPendingActive       int
		wantPendingInadmissible int
	}{
		"active, inflight and inadmissible Variants of one Parent": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				for i := range 3 {
					pushVariant(log, cq, now.Add(time.Duration(i)*time.Second), fmt.Sprintf("variant-%d", i), "parent", "a")
				}
				pushVariant(log, cq, now.Add(3*time.Second), "regular", "", "b")
				// Check one Variant out and requeue another one as inadmissible.
				if inflight := cq.Pop(); inflight == nil {
					t.Fatal("expected to pop a workload")
				}
				cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
			},
			wantActive:        map[string]int{"a": 1, "b": 1},
			wantPendingActive: 2,
		},
		"Parent with an inflight Variant counts as active": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				for i := range 2 {
					pushVariant(log, cq, now.Add(time.Duration(i)*time.Second), fmt.Sprintf("variant-%d", i), "parent", "a")
				}
				if inflight := cq.Pop(); inflight == nil {
					t.Fatal("expected to pop a workload")
				}
				cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
			},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"all Variants of one Parent inadmissible": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				for i := range 3 {
					pushVariant(log, cq, now.Add(time.Duration(i)*time.Second), fmt.Sprintf("variant-%d", i), "parent", "a")
				}
				for range 3 {
					cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
				}
			},
			wantInadmissible:        map[string]int{"a": 1},
			wantPendingInadmissible: 1,
		},
		"Variants of two Parents with different labels": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				for i := range 2 {
					pushVariant(log, cq, now.Add(time.Duration(i)*time.Second), fmt.Sprintf("variant-a-%d", i), "parent-a", "a")
					pushVariant(log, cq, now.Add(time.Duration(i)*time.Second), fmt.Sprintf("variant-b-%d", i), "parent-b", "b")
				}
			},
			wantActive:        map[string]int{"a": 1, "b": 1},
			wantPendingActive: 2,
		},
		"Variants of one Parent with different labels": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "a")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "a")
				pushVariant(log, cq, now.Add(2*time.Second), "variant-2", "parent", "b")
				// Check both Variants with the label value a out.
				for range 2 {
					if inflight := cq.Pop(); inflight == nil {
						t.Fatal("expected to pop a workload")
					}
				}
			},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"Parent with an active Variant does not count its inadmissible label": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "b")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "a")
				requeueInadmissible(log, cq)
			},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"Parent with an inflight Variant does not count its inadmissible label": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "a")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "b")
				if inflight := cq.Pop(); inflight == nil {
					t.Fatal("expected to pop a workload")
				}
				requeueInadmissible(log, cq)
			},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"inadmissible Variants of one Parent with different labels": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "a")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "b")
				for range 2 {
					requeueInadmissible(log, cq)
				}
			},
			wantInadmissible:        map[string]int{"a": 1},
			wantPendingInadmissible: 1,
		},
		"label update on an active Variant": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "a")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "a")
				pushVariant(log, cq, now.Add(2*time.Second), "variant-2", "parent", "b")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "b")
			},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"label update on an inadmissible Variant": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "a")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "a")
				pushVariant(log, cq, now.Add(2*time.Second), "variant-2", "parent", "b")
				for range 3 {
					requeueInadmissible(log, cq)
				}
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "b")
			},
			wantInadmissible:        map[string]int{"a": 1},
			wantPendingInadmissible: 1,
		},
		"deleting Variants down to the last one": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				for i := range 3 {
					pushVariant(log, cq, now.Add(time.Duration(i)*time.Second), fmt.Sprintf("variant-%d", i), "parent", "a")
				}
				requeueInadmissible(log, cq)
				cq.Delete(log, workload.NewReference(defaultNamespace, "variant-0"))
				cq.Delete(log, workload.NewReference(defaultNamespace, "variant-1"))
			},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"deleting a regular Workload with the label of pending Variants": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "a")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "a")
				pushVariant(log, cq, now.Add(2*time.Second), "regular", "", "a")
				cq.Delete(log, workload.NewReference(defaultNamespace, "regular"))
			},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"deleting an active Variant while a regular Workload has its label": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "a")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "a")
				pushVariant(log, cq, now.Add(2*time.Second), "regular", "", "a")
				cq.Delete(log, workload.NewReference(defaultNamespace, "variant-0"))
			},
			wantActive:        map[string]int{"a": 2},
			wantPendingActive: 2,
		},
		"deleting an inadmissible Variant while a regular Workload has its label": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "a")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "a")
				pushVariant(log, cq, now.Add(2*time.Second), "regular", "", "a")
				for range 3 {
					requeueInadmissible(log, cq)
				}
				cq.Delete(log, workload.NewReference(defaultNamespace, "variant-0"))
			},
			wantInadmissible:        map[string]int{"a": 2},
			wantPendingInadmissible: 2,
		},
		"deleting the last active Variant with the smallest label of an unknown Parent": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "a")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "b")
				cq.Delete(log, workload.NewReference(defaultNamespace, "variant-0"))
			},
			wantActive:        map[string]int{"b": 1},
			wantPendingActive: 1,
		},
		"deleting the last inadmissible Variant with the smallest label of an unknown Parent": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				pushVariant(log, cq, now, "variant-0", "parent", "a")
				pushVariant(log, cq, now.Add(time.Second), "variant-1", "parent", "b")
				for range 2 {
					requeueInadmissible(log, cq)
				}
				cq.Delete(log, workload.NewReference(defaultNamespace, "variant-0"))
			},
			wantInadmissible:        map[string]int{"b": 1},
			wantPendingInadmissible: 1,
		},
		"deleting the last Variant": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				for i := range 3 {
					pushVariant(log, cq, now.Add(time.Duration(i)*time.Second), fmt.Sprintf("variant-%d", i), "parent", "a")
				}
				requeueInadmissible(log, cq)
				for i := range 3 {
					cq.Delete(log, workload.NewReference(defaultNamespace, fmt.Sprintf("variant-%d", i)))
				}
			},
		},
		"removing inflight Variants": {
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				for i := range 3 {
					pushVariant(log, cq, now.Add(time.Duration(i)*time.Second), fmt.Sprintf("variant-%d", i), "parent", "a")
				}
				// Check one Variant out and release it, as after its admission.
				inflight := cq.Pop()
				if inflight == nil {
					t.Fatal("expected to pop a workload")
				}
				cq.forgetInflight(workload.Key(inflight.Obj))
			},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"gate disabled": {
			disableConcurrentAdmission: true,
			ops: func(log logr.Logger, cq *ClusterQueue, now time.Time) {
				for i := range 3 {
					pushVariant(log, cq, now.Add(time.Duration(i)*time.Second), fmt.Sprintf("variant-%d", i), "parent", "a")
				}
				pushVariant(log, cq, now.Add(3*time.Second), "regular", "", "b")
				if inflight := cq.Pop(); inflight == nil {
					t.Fatal("expected to pop a workload")
				}
				cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
			},
			wantActive:              map[string]int{"a": 2, "b": 1},
			wantInadmissible:        map[string]int{"a": 1},
			wantPendingActive:       3,
			wantPendingInadmissible: 1,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, !tc.disableConcurrentAdmission)
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			now := time.Now()
			cl := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{teamLabel})
			cq := newClusterQueueImpl(ctx, cl, defaultOrdering, testingclock.NewFakeClock(now))
			tc.ops(log, cq, now)

			wantActive, wantInadmissible := tc.wantActive, tc.wantInadmissible
			if wantActive == nil {
				wantActive = map[string]int{}
			}
			if wantInadmissible == nil {
				wantInadmissible = map[string]int{}
			}
			active, inadmissible := cq.PendingBreakdown()
			if diff := cmp.Diff(wantActive, nonZeroCounts(active)); diff != "" {
				t.Errorf("PendingBreakdown() active (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(wantInadmissible, nonZeroCounts(inadmissible)); diff != "" {
				t.Errorf("PendingBreakdown() inadmissible (-want,+got):\n%s", diff)
			}
			pendingActive, pendingInadmissible := cq.Pending()
			if diff := cmp.Diff([]int{tc.wantPendingActive, tc.wantPendingInadmissible}, []int{pendingActive, pendingInadmissible}); diff != "" {
				t.Errorf("Pending() (-want,+got):\n%s", diff)
			}
			// The per-label counts add up to the totals.
			if diff := cmp.Diff([]int{pendingActive, pendingInadmissible}, []int{active.Total(), inadmissible.Total()}); diff != "" {
				t.Errorf("PendingBreakdown() totals differ from Pending() (-want,+got):\n%s", diff)
			}
			// Nothing is left behind once no workload is pending.
			if pendingActive+pendingInadmissible == 0 {
				vp, lqc := cq.workloads.variantParents, cq.workloads.localQueueCounts
				leftover := len(vp.activeLabels) + len(vp.inadmissibleLabels) + len(vp.inflightLabels) + len(lqc.activeVariantLabels) + len(lqc.inadmissibleVariantLabels)
				if diff := cmp.Diff(0, leftover); diff != "" {
					t.Errorf("Leftover per-Parent label trackers (-want,+got):\n%s", diff)
				}
				if diff := cmp.Diff(0, len(lqc.tallies)); diff != "" {
					t.Errorf("Leftover LocalQueue tallies (-want,+got):\n%s", diff)
				}
			}
			lqActive, lqInadmissible := cq.PendingBreakdownInLocalQueue(lqRef)
			if diff := cmp.Diff(wantActive, nonZeroCounts(lqActive)); diff != "" {
				t.Errorf("PendingBreakdownInLocalQueue() active (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(wantInadmissible, nonZeroCounts(lqInadmissible)); diff != "" {
				t.Errorf("PendingBreakdownInLocalQueue() inadmissible (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestLocalQueueTallyFollowsPendingVariants(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	teamLabel := utiltestingapi.MakeCustomLabel("team").
		SourceLabelKey("team").
		SourceKind(config.SourceKindWorkload).
		TrackedValues("a", "b").
		Obj()
	cl := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{teamLabel})
	cq := newClusterQueueImpl(ctx, cl, defaultOrdering, testingclock.NewFakeClock(now))
	lqRef := utilqueue.NewLocalQueueReference(defaultNamespace, "lq")
	push := func(offset time.Duration, name, parentName, team string) {
		wl := utiltestingapi.MakeWorkload(name, defaultNamespace).Queue("lq").Creation(now.Add(offset)).Label("team", team)
		if parentName != "" {
			wl.ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), parentName, "uid-"+parentName)
		}
		cq.PushOrUpdate(workload.NewInfo(log, wl.Obj()))
	}
	check := func(step string, wantTally bool, wantActive, wantInadmissible map[string]int) {
		t.Helper()
		_, gotTally := cq.workloads.localQueueCounts.tallies[lqRef]
		if diff := cmp.Diff(wantTally, gotTally); diff != "" {
			t.Errorf("%s: LocalQueue tally present (-want,+got):\n%s", step, diff)
		}
		active, inadmissible := cq.PendingBreakdownInLocalQueue(lqRef)
		if diff := cmp.Diff(wantActive, nonZeroCounts(active)); diff != "" {
			t.Errorf("%s: PendingBreakdownInLocalQueue() active (-want,+got):\n%s", step, diff)
		}
		if diff := cmp.Diff(wantInadmissible, nonZeroCounts(inadmissible)); diff != "" {
			t.Errorf("%s: PendingBreakdownInLocalQueue() inadmissible (-want,+got):\n%s", step, diff)
		}
	}

	// Two Variants of one Parent, one of them inadmissible, and a regular Workload.
	push(0, "variant-0", "parent", "a")
	push(time.Second, "variant-1", "parent", "a")
	push(2*time.Second, "regular", "", "b")
	cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
	check("with Variants", true, map[string]int{"a": 1, "b": 1}, map[string]int{})

	// Deleting the last Variant drops the tally, while the regular Workload stays pending.
	cq.Delete(log, workload.NewReference(defaultNamespace, "variant-0"))
	cq.Delete(log, workload.NewReference(defaultNamespace, "variant-1"))
	check("after deleting the Variants", false, map[string]int{"b": 1}, map[string]int{})

	// New Variants recreate the tally, which counts each Parent once.
	push(3*time.Second, "variant-2", "parent-b", "b")
	push(4*time.Second, "variant-3", "parent-b", "b")
	check("after adding Variants again", true, map[string]int{"b": 2}, map[string]int{})
}

func TestPendingBreakdownWithoutWorkloadCustomLabels(t *testing.T) {
	clusterQueueLabel := utiltestingapi.MakeCustomLabel("team").
		SourceLabelKey("team").
		SourceKind(config.SourceKindClusterQueue).
		Obj()
	tests := map[string]struct {
		customLabels []config.ControllerMetricsCustomLabel
	}{
		"no custom labels": {},
		"ClusterQueue custom label only": {
			customLabels: []config.ControllerMetricsCustomLabel{clusterQueueLabel},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			now := time.Now()
			cq := newClusterQueueImpl(ctx, metrics.NewCustomLabels(tc.customLabels), defaultOrdering, testingclock.NewFakeClock(now))
			lqRef := utilqueue.NewLocalQueueReference(defaultNamespace, "lq")

			// Three Variants of one Parent and a regular Workload; one Variant is inflight and one inadmissible.
			pending := utiltestingapi.MakeWorkload("", defaultNamespace).Queue("lq")
			for i := range 3 {
				cq.PushOrUpdate(workload.NewInfo(log, pending.Clone().
					Name(fmt.Sprintf("variant-%d", i)).
					Creation(now.Add(time.Duration(i)*time.Second)).
					ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "uid-parent").
					Obj()))
			}
			cq.PushOrUpdate(workload.NewInfo(log, pending.Clone().
				Name("regular").
				Creation(now.Add(3*time.Second)).
				Obj()))
			if inflight := cq.Pop(); inflight == nil {
				t.Fatal("expected to pop a workload")
			}
			cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")

			tally := cq.workloads.variantParents.tally
			if diff := cmp.Diff(0, tally.activeVariants.Total()+tally.inadmissibleVariants.Total()); diff != "" {
				t.Errorf("ClusterQueue tally Variants (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(0, len(tally.counted)); diff != "" {
				t.Errorf("ClusterQueue tally Parents (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(0, len(cq.workloads.localQueueCounts.tallies)); diff != "" {
				t.Errorf("LocalQueue tallies (-want,+got):\n%s", diff)
			}
			// Without Workload custom labels the metrics report Pending(), and the breakdown stays a plain count of the pending workloads.
			// The active count includes the inflight Variant.
			const wantActive, wantInadmissible = 3, 1
			active, inadmissible := cq.PendingBreakdown()
			if diff := cmp.Diff([]int{wantActive, wantInadmissible}, []int{active.Total(), inadmissible.Total()}); diff != "" {
				t.Errorf("PendingBreakdown() totals (-want,+got):\n%s", diff)
			}
			lqActive, lqInadmissible := cq.PendingBreakdownInLocalQueue(lqRef)
			if diff := cmp.Diff([]int{wantActive, wantInadmissible}, []int{lqActive.Total(), lqInadmissible.Total()}); diff != "" {
				t.Errorf("PendingBreakdownInLocalQueue() totals (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestRefreshParentConcurrentWithQueueOperations runs a Parent refresh, as after a Parent label change, next to direct ClusterQueue mutations and breakdown reads that don't hold the Manager lock.
// Run it with -race: the refresh relies on the locks of the per-Parent counts, not on ClusterQueue.rwm.
func TestRefreshParentConcurrentWithQueueOperations(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	teamLabel := utiltestingapi.MakeCustomLabel("team").
		SourceLabelKey("team").
		SourceKind(config.SourceKindWorkload).
		TrackedValues("a", "b").
		Obj()
	cq := newClusterQueueImpl(ctx, metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{teamLabel}), defaultOrdering, testingclock.NewFakeClock(now))
	lqRef := utilqueue.NewLocalQueueReference(defaultNamespace, "lq")
	parentKey := workload.NewReference(defaultNamespace, "parent")
	push := func(i int) {
		cq.PushOrUpdate(workload.NewInfo(log, utiltestingapi.MakeWorkload(fmt.Sprintf("variant-%d", i), defaultNamespace).
			Queue("lq").
			Creation(now.Add(time.Duration(i)*time.Second)).
			ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "uid-parent").
			Label("team", "a").
			Obj()))
	}
	push(0)

	const iterations = 200
	var wg sync.WaitGroup
	wg.Go(func() {
		for range iterations {
			cq.refreshParent(parentKey)
		}
	})
	wg.Go(func() {
		for i := range iterations {
			push(i + 1)
			cq.Delete(log, workload.NewReference(defaultNamespace, fmt.Sprintf("variant-%d", i+1)))
		}
	})
	wg.Go(func() {
		for range iterations {
			cq.PendingBreakdown()
			cq.PendingBreakdownInLocalQueue(lqRef)
		}
	})
	wg.Wait()

	active, _ := cq.PendingBreakdownInLocalQueue(lqRef)
	if diff := cmp.Diff(map[string]int{"a": 1}, nonZeroCounts(active)); diff != "" {
		t.Errorf("PendingBreakdownInLocalQueue() active (-want,+got):\n%s", diff)
	}
}

// nonZeroCounts returns the counts of tracker keyed by the label values joined with commas, without the label values whose count is zero.
func nonZeroCounts(tracker *metrics.LabelValsTracker) map[string]int {
	result := make(map[string]int)
	for vals, count := range tracker.Iter() {
		if count != 0 {
			result[strings.Join(vals.OrderedList(), ",")] = count
		}
	}
	return result
}
