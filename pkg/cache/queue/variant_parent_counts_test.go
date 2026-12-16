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
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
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
			counts := newVariantParentCounts(nil, nil)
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

// Without Workload custom labels, the pending counts count each Parent once while ConcurrentAdmission is enabled, and no Parent entries are kept.
func TestPendingCountsEachParentOnce(t *testing.T) {
	tests := map[string]struct {
		disableConcurrentAdmission bool
		// customLabels has no Workload custom label.
		customLabels     []config.ControllerMetricsCustomLabel
		wantActive       int
		wantInadmissible int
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
		"gate enabled with a ClusterQueue custom label only": {
			customLabels: []config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindClusterQueue).Obj(),
			},
			wantActive:       2,
			wantInadmissible: 0,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, !tc.disableConcurrentAdmission)
			t.Cleanup(func() { metrics.InitMetricVectors(nil) })
			ctx, log := utiltesting.ContextWithLog(t)
			now := time.Now()
			pending := utiltestingapi.MakeWorkload("", defaultNamespace).Queue("lq").Creation(now)
			cq := newClusterQueueImpl(ctx, metrics.NewCustomLabels(tc.customLabels), defaultOrdering, testingclock.NewFakeClock(now))
			lqRef := utilqueue.NewLocalQueueReference(defaultNamespace, "lq")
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
			vp, lqc := cq.workloads.variantParents.parentCounts, cq.workloads.localQueueCounts
			// The Variant trackers hold no label set at all, not even one with a zero count.
			if diff := cmp.Diff([]int{0, 0, 0}, []int{
				len(maps.Collect(vp.activeVariants.Iter())) + len(maps.Collect(vp.inadmissibleVariants.Iter())),
				len(vp.parents),
				len(lqc.parentCounts),
			}); diff != "" {
				t.Errorf("After insertion: Variant label sets, Parent entries and LocalQueue parentCounts (-want,+got):\n%s", diff)
			}

			// Check one Variant out and requeue another one as inadmissible.
			if inflight := cq.Pop(); inflight == nil {
				t.Fatal("expected to pop a workload")
			}
			cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
			vp, lqc = cq.workloads.variantParents.parentCounts, cq.workloads.localQueueCounts
			// The Variant trackers hold no label set at all, not even one with a zero count.
			if diff := cmp.Diff([]int{0, 0, 0}, []int{
				len(maps.Collect(vp.activeVariants.Iter())) + len(maps.Collect(vp.inadmissibleVariants.Iter())),
				len(vp.parents),
				len(lqc.parentCounts),
			}); diff != "" {
				t.Errorf("After status changes: Variant label sets, Parent entries and LocalQueue parentCounts (-want,+got):\n%s", diff)
			}

			active, inadmissible := cq.Pending()
			if active != tc.wantActive || inadmissible != tc.wantInadmissible {
				t.Errorf("Pending() = (%d, %d), want (%d, %d)", active, inadmissible, tc.wantActive, tc.wantInadmissible)
			}
			if got, want := cq.PendingTotal(), tc.wantActive+tc.wantInadmissible; got != want {
				t.Errorf("PendingTotal() = %d, want %d", got, want)
			}
			// The LocalQueue counts include the inflight Variant in active.
			lqActive, lqInadmissible := cq.PendingInLocalQueue(lqRef)
			if lqActive != tc.wantActive || lqInadmissible != tc.wantInadmissible {
				t.Errorf("PendingInLocalQueue() = (%d, %d), want (%d, %d)", lqActive, lqInadmissible, tc.wantActive, tc.wantInadmissible)
			}
			// Without Workload custom labels the metrics report Pending(), and the breakdown stays a plain count of the pending workloads.
			// The active count includes the inflight Variant.
			const breakdownActive, breakdownInadmissible = 3, 1
			activeBreakdown, inadmissibleBreakdown := cq.PendingBreakdown()
			if diff := cmp.Diff([]int{breakdownActive, breakdownInadmissible}, []int{activeBreakdown.Total(), inadmissibleBreakdown.Total()}); diff != "" {
				t.Errorf("PendingBreakdown() totals (-want,+got):\n%s", diff)
			}
			lqActiveBreakdown, lqInadmissibleBreakdown := cq.PendingBreakdownInLocalQueue(lqRef)
			if diff := cmp.Diff([]int{breakdownActive, breakdownInadmissible}, []int{lqActiveBreakdown.Total(), lqInadmissibleBreakdown.Total()}); diff != "" {
				t.Errorf("PendingBreakdownInLocalQueue() totals (-want,+got):\n%s", diff)
			}

			for i := range 3 {
				cq.Delete(log, workload.NewReference(defaultNamespace, fmt.Sprintf("variant-%d", i)))
			}
			vp, lqc = cq.workloads.variantParents.parentCounts, cq.workloads.localQueueCounts
			// The Variant trackers hold no label set at all, not even one with a zero count.
			if diff := cmp.Diff([]int{0, 0, 0}, []int{
				len(maps.Collect(vp.activeVariants.Iter())) + len(maps.Collect(vp.inadmissibleVariants.Iter())),
				len(vp.parents),
				len(lqc.parentCounts),
			}); diff != "" {
				t.Errorf("After deletion: Variant label sets, Parent entries and LocalQueue parentCounts (-want,+got):\n%s", diff)
			}
		})
	}
}

func TestPendingBreakdownCountsEachParentOnce(t *testing.T) {
	now := time.Now()
	lqRef := utilqueue.NewLocalQueueReference(defaultNamespace, "lq")
	parentKind := kueue.SchemeGroupVersion.WithKind("Workload")
	wl := utiltestingapi.MakeWorkload("", defaultNamespace).Queue("lq")

	tests := map[string]struct {
		disableConcurrentAdmission bool
		// parentTeam is the team label of the Parent Workload "parent", "a" when empty.
		// The Parents "parent-a" and "parent-b" carry the team labels "a" and "b".
		parentTeam string
		// unknownParents leaves the label values of every Parent unknown, as before the queue manager sees the Parent Workloads.
		unknownParents bool
		// workloads are pushed in order.
		workloads []*kueue.Workload
		// inflight is the number of workloads that are then popped and kept inflight.
		inflight int
		// inadmissible is the number of workloads that are then popped and requeued as inadmissible.
		inadmissible int
		// releaseInflight then forgets the last inflight workload, as after its admission.
		releaseInflight bool
		// deleted are the names of the workloads that are then deleted.
		deleted []string
		// updates are then pushed in order, at the end.
		updates          []*kueue.Workload
		wantActive       map[string]int
		wantInadmissible map[string]int
		// wantPendingActive and wantPendingInadmissible are the totals that Pending() reports.
		wantPendingActive       int
		wantPendingInadmissible int
	}{
		"active, inflight and inadmissible Variants of one Parent": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2*time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("regular").Label("team", "b").Creation(now.Add(3 * time.Second)).Obj(),
			},
			inflight:          1,
			inadmissible:      1,
			wantActive:        map[string]int{"a": 1, "b": 1},
			wantPendingActive: 2,
		},
		"active and inadmissible Variants of one Parent and a regular Workload": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("regular").Label("team", "b").Creation(now.Add(2 * time.Second)).Obj(),
			},
			inadmissible:      1,
			wantActive:        map[string]int{"a": 1, "b": 1},
			wantPendingActive: 2,
		},
		"deleting the Variants while a regular Workload stays pending": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("regular").Label("team", "b").Creation(now.Add(2 * time.Second)).Obj(),
			},
			inadmissible:      1,
			deleted:           []string{"variant-0", "variant-1"},
			wantActive:        map[string]int{"b": 1},
			wantPendingActive: 1,
		},
		"adding Variants of another Parent after deleting the last Variant": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("regular").Label("team", "b").Creation(now.Add(2 * time.Second)).Obj(),
			},
			inadmissible: 1,
			deleted:      []string{"variant-0", "variant-1"},
			updates: []*kueue.Workload{
				wl.Clone().Name("variant-2").Label("team", "b").Creation(now.Add(3*time.Second)).ControllerReference(parentKind, "parent-b", "uid-parent-b").Obj(),
				wl.Clone().Name("variant-3").Label("team", "b").Creation(now.Add(4*time.Second)).ControllerReference(parentKind, "parent-b", "uid-parent-b").Obj(),
			},
			wantActive:        map[string]int{"b": 2},
			wantPendingActive: 2,
		},
		"Parent with an inflight Variant counts as active": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inflight:          1,
			inadmissible:      1,
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"all Variants of one Parent inadmissible": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2*time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inadmissible:            3,
			wantInadmissible:        map[string]int{"a": 1},
			wantPendingInadmissible: 1,
		},
		"Variants of two Parents with different labels": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-a-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent-a", "uid-parent-a").Obj(),
				wl.Clone().Name("variant-b-0").Label("team", "b").Creation(now).ControllerReference(parentKind, "parent-b", "uid-parent-b").Obj(),
				wl.Clone().Name("variant-a-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent-a", "uid-parent-a").Obj(),
				wl.Clone().Name("variant-b-1").Label("team", "b").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent-b", "uid-parent-b").Obj(),
			},
			wantActive:        map[string]int{"a": 1, "b": 1},
			wantPendingActive: 2,
		},
		"Variants of one Parent with different labels": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-2").Label("team", "b").Creation(now.Add(2*time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			// Both Variants with the label value a are checked out.
			inflight:          2,
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"Parent with an active Variant does not count its inadmissible label": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "b").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inadmissible:      1,
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"Parent with an inflight Variant does not count its inadmissible label": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "b").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inflight:          1,
			inadmissible:      1,
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"inadmissible Variants of one Parent with different labels": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "b").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inadmissible:            2,
			wantInadmissible:        map[string]int{"a": 1},
			wantPendingInadmissible: 1,
		},
		"label update on an active Variant": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-2").Label("team", "b").Creation(now.Add(2*time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			updates: []*kueue.Workload{
				wl.Clone().Name("variant-1").Label("team", "b").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"label update on an inadmissible Variant": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-2").Label("team", "b").Creation(now.Add(2*time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inadmissible: 3,
			updates: []*kueue.Workload{
				wl.Clone().Name("variant-1").Label("team", "b").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			wantInadmissible:        map[string]int{"a": 1},
			wantPendingInadmissible: 1,
		},
		"Parent counts under its own label that no Variant carries": {
			parentTeam: "b",
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inadmissible:      1,
			wantActive:        map[string]int{"b": 1},
			wantPendingActive: 1,
		},
		"label update of every active Variant leaves the Parent under its own label": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "b").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			updates: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "b").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"label update of every inadmissible Variant leaves the Parent under its own label": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "b").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inadmissible: 2,
			updates: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "b").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			wantInadmissible:        map[string]int{"a": 1},
			wantPendingInadmissible: 1,
		},
		"deleting Variants down to the last one": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2*time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inadmissible:      1,
			deleted:           []string{"variant-0", "variant-1"},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"deleting a regular Workload with the label of pending Variants": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("regular").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
			},
			deleted:           []string{"regular"},
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"deleting an active Variant while a regular Workload has its label": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("regular").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
			},
			deleted:           []string{"variant-0"},
			wantActive:        map[string]int{"a": 2},
			wantPendingActive: 2,
		},
		"deleting an inadmissible Variant while a regular Workload has its label": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("regular").Label("team", "a").Creation(now.Add(2 * time.Second)).Obj(),
			},
			inadmissible:            3,
			deleted:                 []string{"variant-0"},
			wantInadmissible:        map[string]int{"a": 2},
			wantPendingInadmissible: 2,
		},
		// The team label is not set on a Workload without it, so an unknown Parent counts under the untracked value.
		"unknown Parent with active Variants": {
			unknownParents: true,
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "b").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("regular").Label("team", "b").Creation(now.Add(2 * time.Second)).Obj(),
			},
			deleted:           []string{"variant-0"},
			wantActive:        map[string]int{config.UntrackedCustomLabelValue: 1, "b": 1},
			wantPendingActive: 2,
		},
		"unknown Parent with inadmissible Variants": {
			unknownParents: true,
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "b").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inadmissible:            2,
			wantInadmissible:        map[string]int{config.UntrackedCustomLabelValue: 1},
			wantPendingInadmissible: 1,
		},
		"deleting the last Variant": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2*time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inadmissible: 1,
			deleted:      []string{"variant-0", "variant-1", "variant-2"},
		},
		"removing inflight Variants": {
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2*time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
			},
			inflight:          1,
			releaseInflight:   true,
			wantActive:        map[string]int{"a": 1},
			wantPendingActive: 1,
		},
		"gate disabled": {
			disableConcurrentAdmission: true,
			workloads: []*kueue.Workload{
				wl.Clone().Name("variant-0").Label("team", "a").Creation(now).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-1").Label("team", "a").Creation(now.Add(time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("variant-2").Label("team", "a").Creation(now.Add(2*time.Second)).ControllerReference(parentKind, "parent", "uid-parent").Obj(),
				wl.Clone().Name("regular").Label("team", "b").Creation(now.Add(3 * time.Second)).Obj(),
			},
			inflight:                1,
			inadmissible:            1,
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
			cl := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b").Obj(),
			})
			parents := newParentLabels()
			if !tc.unknownParents {
				parentTeam := tc.parentTeam
				if parentTeam == "" {
					parentTeam = "a"
				}
				for name, team := range map[string]string{"parent": parentTeam, "parent-a": "a", "parent-b": "b"} {
					parents.store(cl, wl.Clone().Name(name).Label("team", team).Obj())
				}
			}
			cq := newClusterQueueImpl(ctx, cl, defaultOrdering, testingclock.NewFakeClock(now), withParentLabels(parents))
			for _, w := range tc.workloads {
				cq.PushOrUpdate(workload.NewInfo(log, w))
			}
			var inflight *workload.Info
			for range tc.inflight {
				if inflight = cq.Pop(); inflight == nil {
					t.Fatal("expected to pop a workload")
				}
			}
			for range tc.inadmissible {
				wInfo := cq.Pop()
				if wInfo == nil {
					t.Fatal("expected to pop a workload")
				}
				cq.requeueIfNotPresent(log, wInfo, false, RequeueReasonGeneric, "")
			}
			if tc.releaseInflight {
				cq.forgetInflight(workload.Key(inflight.Obj))
			}
			for _, name := range tc.deleted {
				cq.Delete(log, workload.NewReference(defaultNamespace, name))
			}
			for _, w := range tc.updates {
				cq.PushOrUpdate(workload.NewInfo(log, w))
			}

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
			vp, lqc := cq.workloads.variantParents, cq.workloads.localQueueCounts
			// Nothing is left behind once no workload is pending.
			if pendingActive+pendingInadmissible == 0 {
				if diff := cmp.Diff(0, len(vp.parentCounts.parents)); diff != "" {
					t.Errorf("Leftover Parent entries (-want,+got):\n%s", diff)
				}
			}
			// All workloads are in one LocalQueue, which has Parent counts exactly while the ClusterQueue counts a pending Variant.
			var wantLQParentCounts []utilqueue.LocalQueueReference
			if len(vp.active)+len(vp.inadmissible)+len(vp.inflight) > 0 {
				wantLQParentCounts = []utilqueue.LocalQueueReference{lqRef}
			}
			if diff := cmp.Diff(wantLQParentCounts, slices.Collect(maps.Keys(lqc.parentCounts)), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("LocalQueues with Parent counts (-want,+got):\n%s", diff)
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
	cl := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{teamLabel})
	parents := newParentLabels()
	parents.store(cl, utiltestingapi.MakeWorkload("parent", defaultNamespace).Queue("lq").Label("team", "a").Obj())
	cq := newClusterQueueImpl(ctx, cl, defaultOrdering, testingclock.NewFakeClock(now), withParentLabels(parents))
	lqRef := utilqueue.NewLocalQueueReference(defaultNamespace, "lq")
	parentKey := workload.NewReference(defaultNamespace, "parent")
	variant := utiltestingapi.MakeWorkload("", defaultNamespace).
		Queue("lq").
		Label("team", "a").
		ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "uid-parent")
	cq.PushOrUpdate(workload.NewInfo(log, variant.Clone().Name("variant-0").Creation(now).Obj()))

	const iterations = 200
	var wg sync.WaitGroup
	wg.Go(func() {
		for range iterations {
			cq.refreshParent(parentKey, lqRef)
		}
	})
	wg.Go(func() {
		for i := range iterations {
			name := fmt.Sprintf("variant-%d", i+1)
			cq.PushOrUpdate(workload.NewInfo(log, variant.Clone().Name(name).Creation(now.Add(time.Duration(i+1)*time.Second)).Obj()))
			cq.Delete(log, workload.NewReference(defaultNamespace, name))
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

// Changes that leave a Parent without pending Variants leave no entry for it, and no Parent count other than the zero counts that clear its series.
// The label set of an unknown Parent is the untracked value, because "" is not a tracked value.
func TestParentCountsLeaveNoEntryWithoutPendingVariants(t *testing.T) {
	type step struct {
		// refresh recounts the Parent instead of tracking or untracking the Variant.
		refresh bool
		// untrack untracks the Variant instead of tracking it.
		untrack bool
		active  bool
	}
	cases := map[string]struct {
		steps            []step
		wantActive       map[string]int
		wantInadmissible map[string]int
	}{
		"untrack without a track": {
			steps: []step{{untrack: true, active: true}},
		},
		"refresh without a pending Variant": {
			steps: []step{{refresh: true}},
		},
		"untrack in a status the Variant was not tracked in": {
			steps: []step{
				{active: true},
				{untrack: true},
				{untrack: true, active: true},
			},
			wantActive: map[string]int{config.UntrackedCustomLabelValue: 0},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
			_, log := utiltesting.ContextWithLog(t)
			counts := newParentCounts(metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
				utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a").Obj(),
			}), nil)
			variant := workload.NewInfo(log, utiltestingapi.MakeWorkload("variant-0", defaultNamespace).
				Queue("lq").
				Label("team", "a").
				ControllerReference(kueue.SchemeGroupVersion.WithKind("Workload"), "parent", "uid-parent").
				Obj())
			for _, s := range tc.steps {
				switch {
				case s.refresh:
					counts.refresh(workload.NewReference(defaultNamespace, "parent"))
				case s.untrack:
					counts.untrack(s.active, variant)
				default:
					counts.track(s.active, variant)
				}
			}
			if diff := cmp.Diff(0, len(counts.parents)); diff != "" {
				t.Errorf("Parent entries (-want,+got):\n%s", diff)
			}
			// The zero counts are compared too, because a total does not show them.
			if diff := cmp.Diff(tc.wantActive, allCounts(counts.activeParents), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Active Parents (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantInadmissible, allCounts(counts.inadmissibleParents), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("Inadmissible Parents (-want,+got):\n%s", diff)
			}
		})
	}
}

// allCounts returns the counts of tracker keyed by the label values joined with commas, zero counts included.
func allCounts(tracker *metrics.LabelValsTracker) map[string]int {
	result := make(map[string]int)
	for vals, count := range tracker.Iter() {
		result[strings.Join(vals.OrderedList(), ",")] = count
	}
	return result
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

// Without Variants, the LocalQueue breakdown allocates no more than one copy of each tracker, as before ConcurrentAdmission Parents were counted.
// The bound is relative to copyNonZero, so it does not depend on the Go version or the race detector.
func TestPendingBreakdownInLocalQueueWithoutVariantsCopiesOnce(t *testing.T) {
	features.SetFeatureGateDuringTest(t, features.ConcurrentAdmission, true)
	t.Cleanup(func() { metrics.InitMetricVectors(nil) })
	ctx, log := utiltesting.ContextWithLog(t)
	now := time.Now()
	cl := metrics.NewCustomLabels([]config.ControllerMetricsCustomLabel{
		utiltestingapi.MakeCustomLabel("team").SourceLabelKey("team").SourceKind(config.SourceKindWorkload).TrackedValues("a", "b", "c").Obj(),
	})
	cq := newClusterQueueImpl(ctx, cl, defaultOrdering, testingclock.NewFakeClock(now))
	lqRef := utilqueue.NewLocalQueueReference(defaultNamespace, "lq")
	wl := utiltestingapi.MakeWorkload("", defaultNamespace).Queue("lq")
	cq.PushOrUpdate(workload.NewInfo(log, wl.Clone().Name("regular-a").Label("team", "a").Creation(now).Obj()))
	cq.PushOrUpdate(workload.NewInfo(log, wl.Clone().Name("regular-b").Label("team", "b").Creation(now.Add(time.Second)).Obj()))
	cq.PushOrUpdate(workload.NewInfo(log, wl.Clone().Name("regular-c").Label("team", "c").Creation(now.Add(2*time.Second)).Obj()))
	cq.requeueIfNotPresent(log, cq.Pop(), false, RequeueReasonGeneric, "")
	c := cq.workloads.localQueueCounts
	if _, found := c.parentCounts[lqRef]; found {
		t.Fatal("Unexpected LocalQueue Parent counts without Variants")
	}

	oneCopy := testing.AllocsPerRun(100, func() {
		copyNonZero(c.active[lqRef])
		copyNonZero(c.inadmissible[lqRef])
	})
	breakdown := testing.AllocsPerRun(100, func() {
		c.pendingBreakdownInLocalQueue(lqRef)
	})
	if breakdown > oneCopy {
		t.Errorf("pendingBreakdownInLocalQueue() allocates %v times per call, want at most %v of one copy of each tracker", breakdown, oneCopy)
	}
}
